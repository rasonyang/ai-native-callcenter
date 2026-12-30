// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/agents"
	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/esl"
	"github.com/rasonyang/ai-native-callcenter/internal/outbound"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
)

// A switch sync that failed repairs itself while the link is up (#483). These
// run the real agent service, catalog and adapter against a mod_callcenter that
// remembers what it was told, on the clock of a synctest bubble.

// heldAgent is what mod_callcenter holds about one agent.
type heldAgent struct {
	contact, status string
	// settings are the guards and the wrap-up time, by the switch's names.
	settings map[string]string
}

// callcenterModule answers callcenter_config as mod_callcenter does, with the
// replies of the development switch.
type callcenterModule struct {
	mu     sync.Mutex
	agents map[string]heldAgent
	tiers  map[string]string // "queue agent" to "level|position"
	// commands is every callcenter_config command, the ones that failed included.
	commands []string
	// notReadyFor is how many commands are answered as by a switch without the
	// module; -1 is all of them.
	notReadyFor int
	// downAfter is how many commands get through before the link is gone; -1 is
	// all of them.
	downAfter int
	// refuse answers a command with a failure, when it returns one.
	refuse func(cmd string) string
	// latency is how long a command takes.
	latency time.Duration
	// members are the rows of the callers in each queue.
	members map[string]string
	// after is run once a command has been answered.
	after func(cmd string)
	// canLoad is whether the switch finds a queue in its configuration, which
	// holds the enabled ones only.
	canLoad func(queue string) bool
	// loaded is the queues in memory. One stays there, disabled or not, until it
	// is unloaded.
	loaded map[string]bool
}

func newCallcenterModule() *callcenterModule {
	m := &callcenterModule{downAfter: -1, canLoad: func(string) bool { return true }}
	m.forget()
	return m
}

// forget is a restart of the switch.
func (m *callcenterModule) forget() {
	m.agents, m.tiers, m.loaded = map[string]heldAgent{}, map[string]string{}, map[string]bool{}
}

// hasQueue finds a queue as get_queue does: in memory, or else by loading it.
func (m *callcenterModule) hasQueue(name string) bool {
	if !m.loaded[name] && m.canLoad(name) {
		m.loaded[name] = true
	}
	return m.loaded[name]
}

func (m *callcenterModule) IsUp() bool                   { return true }
func (m *callcenterModule) BgAPI(string) (string, error) { return "job", nil }

func (m *callcenterModule) API(cmd string) (string, error) {
	time.Sleep(m.latency)
	m.mu.Lock()
	defer m.mu.Unlock()
	args, ok := strings.CutPrefix(cmd, "callcenter_config ")
	if strings.HasPrefix(cmd, "uuid_getvar ") {
		return "_undef_", nil
	}
	if !ok {
		return "+OK\n", nil
	}
	m.commands = append(m.commands, args)
	switch {
	case m.downAfter == 0:
		return "", esl.ErrDown
	case m.downAfter > 0:
		m.downAfter--
	}
	if m.after != nil {
		defer m.after(args)
	}
	if m.notReadyFor != 0 {
		m.notReadyFor = max(m.notReadyFor-1, -1)
		return "-ERR callcenter_config Command not found!\n", nil
	}
	if m.refuse != nil {
		if reply := m.refuse(args); reply != "" {
			return reply, nil
		}
	}
	return m.answer(args), nil
}

func (m *callcenterModule) answer(args string) string {
	f := strings.Fields(args)
	switch {
	case args == "agent list":
		out := "name|instance_id|uuid|type|contact|status|state\n"
		for name, a := range m.agents {
			out += fmt.Sprintf("%s|single_box||callback|%s|%s|Waiting\n", name, a.contact, a.status)
		}
		return out + "+OK\n"
	case args == "tier list":
		out := "queue|agent|state|level|position\n"
		for tier, numbers := range m.tiers {
			out += strings.ReplaceAll(tier, " ", "|") + "|Ready|" + numbers + "\n"
		}
		return out + "+OK\n"
	case strings.HasPrefix(args, "agent add "):
		if _, ok := m.agents[f[2]]; ok {
			return "-ERR Agent already exist!\n"
		}
		m.agents[f[2]] = heldAgent{status: "Logged Out", settings: map[string]string{}}
	case strings.HasPrefix(args, "agent del "):
		delete(m.agents, f[2])
	case strings.HasPrefix(args, "agent set "):
		a, ok := m.agents[f[3]]
		if !ok {
			return "-ERR Agent not found!\n"
		}
		value := strings.Trim(strings.Join(f[4:], " "), "'")
		switch f[2] {
		case "contact":
			a.contact = value
		case "status":
			a.status = value
		default:
			a.settings[f[2]] = value
		}
		m.agents[f[3]] = a
	case strings.HasPrefix(args, "tier add "):
		tier := f[2] + " " + f[3]
		if !m.hasQueue(f[2]) { // before it looks at the agent
			return "-ERR Queue not found!\n"
		}
		if _, ok := m.agents[f[3]]; !ok {
			return "-ERR Agent not found!\n"
		}
		if _, ok := m.tiers[tier]; ok {
			return "-ERR Tier already exist!\n"
		}
		m.tiers[tier] = f[4] + "|" + f[5]
	case strings.HasPrefix(args, "tier set "):
		tier := f[3] + " " + f[4]
		if !m.hasQueue(f[3]) {
			return "-ERR Agent not found!\n" // sic
		}
		level, position, ok := strings.Cut(m.tiers[tier], "|")
		if !ok {
			return "-ERR Unknown Error!\n"
		}
		if f[2] == "level" {
			level = f[5]
		} else {
			position = f[5]
		}
		m.tiers[tier] = level + "|" + position
	case strings.HasPrefix(args, "tier del "):
		delete(m.tiers, f[2]+" "+f[3])
	case args == "queue list":
		out := "name|strategy|moh_sound\n"
		for name := range m.loaded {
			out += name + "|longest-idle-agent|\n"
		}
		return out + "+OK\n"
	case strings.HasPrefix(args, "queue unload "):
		delete(m.loaded, f[2])
	case strings.HasPrefix(args, "queue reload "):
		delete(m.loaded, f[2])
		m.hasQueue(f[2])
	case strings.HasPrefix(args, "queue list members "):
		return m.members[f[3]] + "+OK\n"
	default:
		return "-ERR Invalid!\n"
	}
	return "+OK\n"
}

// sent is the commands so far, and set changes the switch under its lock.
func (m *callcenterModule) sent() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.commands)
}

func (m *callcenterModule) set(change func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	change()
}

// rosterAgent is one agent of the database.
type rosterAgent struct {
	profile  agents.Profile
	presence agents.Presence
	queues   map[int]catalog.TierNumbers
}

type (
	agentRows   = agents.Store
	catalogRows = catalog.Store
)

// syncRoster is the database of the issue: 50 agents in mixed states on 10
// queues.
type syncRoster struct {
	agentRows
	catalogRows
	byID map[uuid.UUID]*rosterAgent
	// profileErr is returned once for each agent in it.
	profileErr map[uuid.UUID]error
	order      []*rosterAgent

	// mu guards queues, which an update changes while a pass reads them.
	mu     sync.Mutex
	queues []catalog.Queue
}

const (
	syncAgents = 50
	// Everyone from here on has not signed in, and the last five have no phone.
	firstSignedOut, firstWithoutPhone = 30, 45
)

func newSyncRoster() *syncRoster {
	r := &syncRoster{byID: map[uuid.UUID]*rosterAgent{}}
	for q := range 10 {
		r.queues = append(r.queues, catalog.Queue{ID: uuid.New(), Name: fmt.Sprintf("queue-%d", q), IsEnabled: true})
	}
	for i := range syncAgents {
		a := &rosterAgent{
			profile: agents.Profile{AgentID: uuid.New(), CallcenterName: fmt.Sprintf("agent-%02d", i),
				ExtensionNumber: fmt.Sprintf("10%02d", i), IsAutoAnswer: i%2 == 0},
			// Nobody staffs queue 9.
			queues: map[int]catalog.TierNumbers{i % 9: {Level: 1 + i%3, Position: 1 + i}},
		}
		switch p := &a.presence; {
		case i < 10:
			p.State, p.IsRegistered, p.IsDeviceInService = agents.StateReady, true, true
		case i < 20:
			p.State, p.Reason = agents.StateNotReady, agents.ReasonBreak
		case i < firstSignedOut:
			p.State = agents.StateReady // at a phone that is gone
		default:
			p.State = agents.StateLoggedOut
		}
		if i < firstSignedOut {
			a.presence.ExtensionNumber = a.profile.ExtensionNumber
		}
		if i >= firstWithoutPhone {
			a.profile.ExtensionNumber = ""
		}
		r.byID[a.profile.AgentID] = a
		r.order = append(r.order, a)
	}
	for _, q := range []int{3, 4, 5} { // and queue 0
		r.order[0].queues[q] = catalog.TierNumbers{Level: 2, Position: q}
	}
	return r
}

func (r *syncRoster) SignedInAgents(context.Context) (ids []uuid.UUID, _ error) {
	for _, a := range r.order {
		if !a.presence.IsLoggedOut() {
			ids = append(ids, a.profile.AgentID)
		}
	}
	return ids, nil
}

func (r *syncRoster) AgentProfile(_ context.Context, id uuid.UUID) (agents.Profile, error) {
	if err := r.profileErr[id]; err != nil {
		delete(r.profileErr, id)
		return agents.Profile{}, err
	}
	return r.byID[id].profile, nil
}

func (r *syncRoster) LoadPresence(_ context.Context, id uuid.UUID) (agents.Presence, error) {
	return r.byID[id].presence, nil
}

func (r *syncRoster) Roster(context.Context) (rows []agents.RosterEntry, _ error) {
	for _, a := range r.order {
		rows = append(rows, agents.RosterEntry{AgentID: a.profile.AgentID, CallcenterName: a.profile.CallcenterName, State: a.presence.State})
	}
	return rows, nil
}

func (r *syncRoster) ListQueues(context.Context) ([]catalog.Queue, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.queues), nil
}

func (r *syncRoster) UpdateQueue(_ context.Context, q catalog.Queue) (catalog.Queue, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queues[slices.IndexFunc(r.queues, func(old catalog.Queue) bool { return old.ID == q.ID })] = q
	return q, nil
}

func (r *syncRoster) isEnabled(queue string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.ContainsFunc(r.queues, func(q catalog.Queue) bool { return q.Name == queue && q.IsEnabled })
}

func (r *syncRoster) ChangePresence(_ context.Context, id uuid.UUID, _ string, apply func(*agents.Presence) error) (agents.Presence, error) {
	p := &r.byID[id].presence
	err := apply(p)
	return *p, err
}

func (r *syncRoster) ListQueueAgents(_ context.Context, queueID uuid.UUID) (out []catalog.QueueAgent, _ error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	q := slices.IndexFunc(r.queues, func(q catalog.Queue) bool { return q.ID == queueID })
	for _, a := range r.order {
		if n, ok := a.queues[q]; ok {
			out = append(out, catalog.QueueAgent{AgentID: a.profile.AgentID, Level: n.Level, Position: n.Position})
		}
	}
	return out, nil
}

func (r *syncRoster) CallcenterName(_ context.Context, id uuid.UUID) (string, error) {
	return r.byID[id].profile.CallcenterName, nil
}

type syncFixture struct {
	*wiringFixture
	sw      *callcenterModule
	roster  *syncRoster
	logs    *syncLog
	agents  *agents.Service
	catalog *catalog.Service
}

// syncLog is the default logger's output, written by several goroutines.
type syncLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *syncLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

// lines are the log lines so far that hold every one of parts.
func (l *syncLog) lines(parts ...string) (out []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for line := range strings.Lines(l.buf.String()) {
		if !slices.ContainsFunc(parts, func(p string) bool { return !strings.Contains(line, p) }) {
			out = append(out, line)
		}
	}
	return out
}

// newSyncFixture is a composition over the real services. The tests that use it
// read the default logger, so none is parallel.
func newSyncFixture(t *testing.T) *syncFixture {
	t.Helper()
	f := &syncFixture{wiringFixture: newWiringFixture(t), sw: newCallcenterModule(), roster: newSyncRoster(), logs: &syncLog{}}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(f.logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	adapter := telephony.NewAdapter(f.sw, "aicc.test")
	agentSvc := agents.NewService(f.roster, adapter, nil)
	catalogSvc := catalog.NewService(f.roster, adapter, f.roster)
	f.agents, f.catalog = agentSvc, catalogSvc
	f.sw.canLoad = f.roster.isEnabled
	f.comp.Log = slog.Default()
	f.comp.Agents, f.comp.Catalog = quietPhones{agentSvc}, catalogSvc
	f.comp.SwitchSync = newSwitchSync(f.comp.Agents, f.comp.Catalog, f.comp.Log)
	catalogSvc.OnTiersDue = f.comp.SwitchSync.onTiersDue
	f.comp.connect()
	return f
}

// quietPhones leaves out what a connect does with the phones: the roster has
// their states already.
type quietPhones struct{ *agents.Service }

func (quietPhones) ReleaseAgentsWithoutPhones(context.Context)                 {}
func (quietPhones) NoteDevice(context.Context, string, bool, bool) error       { return nil }
func (quietPhones) BeginPhoneSweep(context.Context) (time.Time, error)         { return time.Time{}, nil }
func (quietPhones) ObserveDevice(context.Context, string, agents.DeviceSignal) {}
func (quietPhones) NoteMissingPhones(context.Context, time.Time, []string) ([]string, error) {
	return nil, nil
}

// differences is how the switch differs from the database: every signed-in
// agent's status, contact, guards and tiers, and nobody else. The tiers of a
// disabled queue are left to the test.
func (f *syncFixture) differences() (out []string) {
	f.sw.mu.Lock()
	defer f.sw.mu.Unlock()
	agentsWant, tiersWant := map[string]heldAgent{}, map[string]string{}
	for _, a := range f.roster.order[:firstSignedOut] {
		contact := "{leg_timeout=30}"
		if a.profile.IsAutoAnswer {
			contact = "{leg_timeout=30,sip_auto_answer=true}"
		}
		agentsWant[a.profile.CallcenterName] = heldAgent{
			contact: contact + "user/" + a.profile.ExtensionNumber + "@aicc.test",
			status:  a.presence.CallcenterStatus(),
			settings: map[string]string{"wrap_up_time": "0", "max_no_answer": "2",
				"no_answer_delay_time": "60", "reject_delay_time": "60", "busy_delay_time": "60"},
		}
		for q, n := range a.queues {
			tiersWant[f.roster.queues[q].Name+" "+a.profile.CallcenterName] = fmt.Sprintf("%d|%d", n.Level, n.Position)
		}
	}
	for name, want := range agentsWant {
		if got := f.sw.agents[name]; got.contact != want.contact || got.status != want.status || !maps.Equal(got.settings, want.settings) {
			out = append(out, fmt.Sprintf("%s: the switch holds %+v, want %+v", name, got, want))
		}
	}
	for name := range f.sw.agents {
		if _, ok := agentsWant[name]; !ok {
			out = append(out, name+" is on the switch and not signed in")
		}
	}
	isDisabled := func(tier, _ string) bool {
		queue, _, _ := strings.Cut(tier, " ")
		return slices.ContainsFunc(f.roster.queues, func(q catalog.Queue) bool { return q.Name == queue && !q.IsEnabled })
	}
	tiers := maps.Clone(f.sw.tiers)
	maps.DeleteFunc(tiers, isDisabled)
	maps.DeleteFunc(tiersWant, isDisabled)
	if !maps.Equal(tiers, tiersWant) {
		out = append(out, fmt.Sprintf("the switch holds the tiers %v, want %v", tiers, tiersWant))
	}
	return out
}

func (f *syncFixture) wantConverged(t *testing.T) {
	t.Helper()
	diff := f.differences()
	for i, d := range diff {
		if i == 3 {
			t.Errorf("and %d more", len(diff)-i)
			break
		}
		t.Error(d)
	}
}

// about is the commands that name agent-NN, and others the ones that name
// another.
func about(commands []string, name string) (about, others []string) {
	for _, cmd := range commands {
		switch {
		case strings.Contains(cmd, name):
			about = append(about, cmd)
		case strings.Contains(cmd, "agent-"):
			others = append(others, cmd)
		}
	}
	return about, others
}

func TestASwitchThatIsNotReadyIsSyncedOnceItIs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSyncFixture(t)
		f.sw.notReadyFor = 30
		f.link.connected(t.Context())
		if n := len(f.sw.sent()); n != 1 {
			t.Errorf("a switch that is not ready was sent %d commands on the connect, want 1", n)
		}
		if f.coordinator.waitingReconciled != 0 {
			t.Error("a switch that is not ready was asked who waits in every queue")
		}
		time.Sleep(time.Hour)
		f.wantConverged(t)
		if got := f.logs.lines("Command not found"); len(got) != 1 {
			t.Errorf("%d log lines about a switch that is not ready, want 1: %q", len(got), got)
		}
		if got := f.logs.lines("switch sync done after"); len(got) != 1 {
			t.Errorf("%d log lines about the repair, want 1: %q", len(got), got)
		}
		if len(f.comp.SwitchSync.lineDue) != 1 {
			t.Error("nobody is told to read the waiting line, which the connect left out")
		}
		n := len(f.sw.sent())
		time.Sleep(time.Hour)
		if got := f.sw.sent()[n:]; len(got) != 0 {
			t.Errorf("a switch that is in sync was sent %q", got)
		}
	})
}

// Control: the next connect repaired it before as well.
func TestALinkLostInTheMiddleOfASyncIsSyncedByTheNextConnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSyncFixture(t)
		f.sw.downAfter = 15*8 + 3 // in the middle of the sixteenth agent
		f.link.connected(t.Context())
		f.link.lost()
		n := len(f.sw.sent())
		time.Sleep(time.Hour)
		if got := f.sw.sent()[n:]; len(got) != 0 {
			t.Errorf("sent %q on a link that is lost", got)
		}

		f.sw.set(func() { f.sw.forget(); f.sw.downAfter = -1 })
		f.link.connected(t.Context())
		f.wantConverged(t)
	})
}

// The agent is On Break at a phone that is not registered, so nothing else in a
// connect gives the switch their status.
func TestOneFailedStepIsMadeAgainForThatAgentAlone(t *testing.T) {
	const agent = "agent-17"
	for name, step := range map[string]string{
		"the status":  "agent set status agent-17",
		"the contact": "agent set contact agent-17",
		"a guard":     "agent set busy_delay_time agent-17",
		// The switch then refuses the tier as for an agent who is signed out.
		"the agent itself": "agent add agent-17",
		"a tier":           "tier add queue-8 agent-17",
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newSyncFixture(t)
				failures := 1
				f.sw.refuse = func(cmd string) string {
					if failures > 0 && strings.HasPrefix(cmd, step) {
						failures--
						return "-ERR Unknown Error!\n"
					}
					return ""
				}
				f.link.connected(t.Context())
				first := len(f.sw.sent())
				time.Sleep(time.Hour)
				f.wantConverged(t)

				again, others := about(f.sw.sent()[first:], agent)
				if len(again) == 0 || len(others) != 0 {
					t.Errorf("sent again %q for the agent that failed and %q for others, want only the first", again, others)
				}
				if got := f.logs.lines("not synced to the switch", agent+": ", "Unknown Error!"); len(got) != 1 {
					t.Errorf("%d log lines name the agent and the reason, want 1: %q", len(got), got)
				}
				if got := f.logs.lines("synced to the switch after a retry", agent); len(got) != 1 {
					t.Errorf("%d log lines about the repair, want 1: %q", len(got), got)
				}
			})
		})
	}
}

func TestAStepThatKeepsFailingIsNamedOnceAndHoldsBackNobody(t *testing.T) {
	for name, step := range map[string]string{
		"a status": "agent set status agent-17",
		"a tier":   "tier add queue-8 agent-17",
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newSyncFixture(t)
				f.sw.refuse = func(cmd string) string {
					if strings.HasPrefix(cmd, step) {
						return "-ERR Unknown Error!\n"
					}
					return ""
				}
				f.link.connected(t.Context())
				first, warned := len(f.sw.sent()), len(f.logs.lines("agent-17"))
				time.Sleep(time.Hour)

				for _, d := range f.differences() {
					if !strings.HasPrefix(d, "agent-17: ") && !strings.HasPrefix(d, "the switch holds the tiers") {
						t.Error(d)
					}
				}
				if got := f.logs.lines("not synced to the switch", "agents=1", "agent-17: ", "Unknown Error!"); len(got) != 1 {
					t.Errorf("%d log lines name the agent, want 1: %q", len(got), got)
				}
				if got := f.logs.lines("agent-17"); len(got) != warned {
					t.Errorf("the tries logged %q", got[warned:])
				}
				// Every 30 s at the most, and it does not stop.
				tries := 0
				for _, cmd := range f.sw.sent()[first:] {
					if strings.HasPrefix(cmd, step) {
						tries++
					}
				}
				if tries < 115 || tries > 125 {
					t.Errorf("%d tries in an hour, want one every 30 s", tries)
				}

				f.sw.set(func() { f.sw.refuse = nil })
				time.Sleep(time.Minute)
				f.wantConverged(t)
				if got := f.logs.lines("synced to the switch after a retry", "agent-17"); len(got) != 1 {
					t.Errorf("%d log lines about the repair, want 1: %q", len(got), got)
				}
			})
		})
	}
}

// Both halves of an agent can fail, and the one line gives both reasons.
func TestTheLogLineHoldsEveryReason(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSyncFixture(t)
		f.sw.refuse = func(cmd string) string {
			switch {
			case strings.HasPrefix(cmd, "agent set status agent-17"):
				return "-ERR Unknown Error!\n"
			case strings.HasPrefix(cmd, "tier add queue-8 agent-17"):
				return "-ERR DB Error!\n"
			}
			return ""
		}
		f.link.connected(t.Context())
		if got := f.logs.lines("not synced to the switch", "agent-17: ", "Unknown Error!", "DB Error!"); len(got) != 1 {
			t.Errorf("%d log lines with both reasons, want 1: %q", len(got), f.logs.lines("agent-17"))
		}
	})
}

// An agent whose profile could not be read has no name yet: the line has the id.
func TestAnAgentThatCouldNotBeReadIsNamedByID(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSyncFixture(t)
		id := f.roster.order[17].profile.AgentID
		f.roster.profileErr = map[uuid.UUID]error{id: errors.New("connection refused")}
		f.link.connected(t.Context())
		if got := f.logs.lines("not synced to the switch", id.String(), "connection refused"); len(got) != 1 {
			t.Errorf("%d log lines name the agent, want 1: %q", len(got), got)
		}
		time.Sleep(time.Hour)
		f.wantConverged(t)
	})
}

// The module is loaded twice while a pass runs. The pass ends first, the load
// that was overtaken makes none, and nobody hears of a failure the last pass
// has already repaired. On the real clock: a bubble's does not move while one
// goroutine waits for another's lock.
func TestSyncsNeverOverlap(t *testing.T) {
	f := newSyncFixture(t)
	f.sw.latency = 100 * time.Microsecond
	failures := 1
	f.sw.refuse = func(cmd string) string {
		if failures > 0 && strings.HasPrefix(cmd, "agent set status agent-05") {
			failures--
			return "-ERR Unknown Error!\n"
		}
		return ""
	}
	f.sw.after = func(cmd string) {
		if cmd == "agent add agent-10 callback" {
			f.sw.after = nil
			f.comp.SwitchSync.onCallcenterLoaded(t.Context())
			f.comp.SwitchSync.onCallcenterLoaded(t.Context())
		}
	}
	f.link.connected(t.Context())
	added := func() (names []string) {
		for _, cmd := range f.sw.sent() {
			if name, ok := strings.CutPrefix(cmd, "agent add "); ok {
				names = append(names, name)
			}
		}
		return names
	}
	for end := time.Now().Add(10 * time.Second); (len(added()) < 2*firstSignedOut || len(f.differences()) > 0) && time.Now().Before(end); {
		time.Sleep(5 * time.Millisecond)
	}
	// The pass lock is free once the last pass has ended.
	f.comp.SwitchSync.pass.Lock()
	defer f.comp.SwitchSync.pass.Unlock()
	f.wantConverged(t)
	got := added()
	if len(got) != 2*firstSignedOut || !slices.IsSorted(got[:firstSignedOut]) || !slices.IsSorted(got[firstSignedOut:]) {
		t.Errorf("the agents were sent in the order %q, want two passes, one after the other", got)
	}
	if got := f.logs.lines("Unknown Error!"); len(got) != 0 {
		t.Errorf("a pass that was overtaken logged %q", got)
	}
}

// Control: it guards against a retry left over from the link before.
func TestALinkThatComesBackBetweenTwoTriesIsSyncedOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSyncFixture(t)
		f.sw.notReadyFor = -1
		f.link.connected(t.Context())
		time.Sleep(10 * time.Second)

		f.link.lost()
		f.sw.set(func() { f.sw.notReadyFor = 0 })
		n := len(f.sw.sent())
		f.link.connected(t.Context())
		time.Sleep(time.Hour)
		f.wantConverged(t)
		passes := 0
		for _, cmd := range f.sw.sent()[n:] {
			if cmd == "agent add agent-00 callback" {
				passes++
			}
		}
		if passes != 1 {
			t.Errorf("%d passes after the link came back, want 1", passes)
		}
	})
}

// The switch goes down between the list of its agents and the removal.
func TestNothingIsRemovedFromASwitchThatIsNotReady(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSyncFixture(t)
		f.sw.agents["agent-left"] = heldAgent{}
		f.sw.after = func(cmd string) {
			if cmd == "agent list" {
				f.sw.notReadyFor, f.sw.after = 3, nil
			}
		}
		f.link.connected(t.Context())
		if got := f.sw.sent(); slices.ContainsFunc(got, func(c string) bool { return strings.HasPrefix(c, "agent del") }) {
			t.Errorf("an agent was removed on the answer of a switch that is not ready: %q", got[len(got)-3:])
		}
		time.Sleep(time.Hour)
		f.wantConverged(t) // agent-left is gone
	})
}

// A removal the switch refuses once is made again.
func TestAStaleAgentThatWasNotRemovedIsRemovedLater(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSyncFixture(t)
		f.sw.agents["agent-left"] = heldAgent{}
		failures := 1
		f.sw.refuse = func(cmd string) string {
			if failures > 0 && cmd == "agent del agent-left" {
				failures--
				return "-ERR Unknown Error!\n"
			}
			return ""
		}
		f.link.connected(t.Context())
		first := len(f.sw.sent())
		time.Sleep(time.Hour)
		f.wantConverged(t)
		if _, others := about(f.sw.sent()[first:], "agent-left"); len(others) != 0 {
			t.Errorf("sent %q for other agents", others)
		}
	})
}

// The switch holds an agent Available who has signed out without it hearing so.
func TestASignOutTheSwitchMissedReachesIt(t *testing.T) {
	for name, tc := range map[string]struct {
		again    func(*syncFixture, context.Context)
		failures int
	}{
		"a load of the module": {again: func(f *syncFixture, ctx context.Context) { f.comp.SwitchSync.onCallcenterLoaded(ctx) }},
		"the next connect":     {again: func(f *syncFixture, ctx context.Context) { f.link.lost(); f.link.connected(ctx) }},
		"refused once more":    {again: func(f *syncFixture, ctx context.Context) { f.comp.SwitchSync.onCallcenterLoaded(ctx) }, failures: 1},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newSyncFixture(t)
				f.sw.refuse = func(cmd string) string {
					if tc.failures > 0 && cmd == "agent set status agent-05 'Logged Out'" {
						tc.failures--
						return "-ERR Unknown Error!\n"
					}
					return ""
				}
				f.link.connected(t.Context())
				f.wantConverged(t)
				f.roster.order[5].presence.State = agents.StateLoggedOut
				tc.again(f, t.Context())
				time.Sleep(time.Hour)
				f.wantConverged(t)
				if tc.failures != 0 {
					t.Error("the switch was never told")
				}
			})
		})
	}
}

// The switch answers +OK to a tier command and does nothing for it.
func TestATierCommandWithoutEffectIsMadeAgain(t *testing.T) {
	for _, command := range []string{"tier add queue-8 agent-17", "tier del queue-9 agent-17"} {
		t.Run(command, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newSyncFixture(t)
				f.sw.tiers["queue-9 agent-17"] = "1|1"
				ignored := 1
				f.sw.refuse = func(cmd string) string {
					if ignored > 0 && strings.HasPrefix(cmd, command) {
						ignored--
						return "+OK\n"
					}
					return ""
				}
				f.link.connected(t.Context())
				if got := f.logs.lines("not synced to the switch", "agent-17: "); len(got) != 1 {
					t.Errorf("%d log lines name the agent, want 1: %q", len(got), got)
				}
				time.Sleep(time.Hour)
				f.wantConverged(t)
			})
		})
	}
}

// A reload with the link up: the module comes back without what it was told.
func TestALoadOfTheModuleSyncsTheSwitch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSyncFixture(t)
		f.link.connected(t.Context())
		f.sw.set(func() { f.sw.forget(); f.sw.notReadyFor = 1 })
		f.comp.SwitchSync.onCallcenterLoaded(t.Context())
		time.Sleep(time.Hour)
		f.wantConverged(t)
	})
}

// eventSocket is the event socket of a FreeSWITCH: it answers commands from the
// module and sends the events given to it.
type eventSocket struct {
	conn net.Conn
	mu   sync.Mutex
}

func (s *eventSocket) write(headers, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fmt.Fprintf(s.conn, "%s\nContent-Length: %d\n\n%s", headers, len(body), body)
}

func (s *eventSocket) serve(module *callcenterModule) {
	in := bufio.NewScanner(s.conn)
	for in.Scan() {
		if cmd, ok := strings.CutPrefix(in.Text(), "api "); ok {
			reply, _ := module.API(cmd)
			s.write("Content-Type: api/response", reply)
		} else if in.Text() != "" {
			s.write("Content-Type: command/reply\nReply-Text: +OK accepted", "")
		}
	}
}

func (s *eventSocket) event(headers ...string) {
	s.write("Content-Type: text/event-plain", strings.Join(headers, "\n")+"\n\n")
}

// dial connects a real link to the module. It returns once the connect hooks
// have run.
func (f *syncFixture) dial(t *testing.T) (*esl.Link, *eventSocket) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	link := esl.NewLink(listener.Addr().String(), "x", telephony.Subscriptions)
	link.OnConnect(f.link.connected)
	hooksRan := make(chan struct{})
	link.OnConnect(func(context.Context) { close(hooksRan) })
	go link.Run(t.Context())
	conn, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	socket := &eventSocket{conn: conn}
	fmt.Fprint(conn, "Content-Type: auth/request\n\n")
	go socket.serve(f.sw)
	select {
	case <-hooksRan:
	case <-time.After(10 * time.Second):
		t.Fatal("the connect hooks did not return")
	}
	return link, socket
}

// Control: it guards against a retry that waits inside the connect hook. The
// module never loads, so the sync is always between two tries.
func TestEventsAreDeliveredWhileASyncWaits(t *testing.T) {
	f := newSyncFixture(t)
	f.sw.notReadyFor = -1
	link, socket := f.dial(t)
	socket.event("Event-Name: CUSTOM", "Event-Subclass: sofia%3A%3Aregister", "username: 1001")
	select {
	case ev := <-link.Events():
		if got, ok := telephony.Normalize(ev); !ok || got.Kind != telephony.KindDeviceRegistered {
			t.Errorf("the link delivered %+v, want the registration", got)
		}
	case <-time.After(10 * time.Second):
		t.Error("no event was delivered while the sync waits")
	}
}

// oneWaiting is the listing of a caller who waits in queue 3.
func oneWaiting() map[string]string {
	return map[string]string{"queue-3": fmt.Sprintf(
		"queue-3|single_box|member-uuid|caller-1|1001|1001|%d|%[1]d|0|0|0|0|0||single_box|Waiting|50\n", time.Now().Unix())}
}

// A caller joined while the link was down. The connect meets a switch that is not
// ready, and the module loads a moment later.
func TestTheWaitingLineIsReadOnceTheSyncGetsThrough(t *testing.T) {
	f := newSyncFixture(t)
	f.sw.notReadyFor = 1
	f.sw.members = oneWaiting()
	registry := telephony.NewRegistry(nullPub{})
	t.Cleanup(registry.Shutdown)
	coordinator := telephony.NewCoordinator(registry, telephony.NewAdapter(f.sw, "aicc.test"), nil, nullPub{})
	coordinator.AttachQueues(oneQueue{})

	link, socket := f.dial(t)
	go dispatchSwitchEvents(t.Context(), link, coordinator, nil, &outbound.Service{}, f.comp.SwitchSync)
	if n := len(coordinator.AllWaitingCalls()); n != 0 {
		t.Fatalf("%d callers wait before the switch is ready, want 0", n)
	}
	socket.event("Event-Name: MODULE_LOAD", "type: api", "name: callcenter_config")
	for end := time.Now().Add(10 * time.Second); len(coordinator.AllWaitingCalls()) == 0 && time.Now().Before(end); {
		time.Sleep(5 * time.Millisecond)
	}
	if n := len(coordinator.AllWaitingCalls()); n != 1 {
		t.Errorf("%d callers wait, want the one the switch holds", n)
	}
}

type oneQueue struct{}

var queue3 = telephony.QueueSummary{ID: uuid.New(), Name: "queue-3"}

func (oneQueue) QueueByName(_ context.Context, name string) (telephony.QueueSummary, bool) {
	return queue3, name == queue3.Name
}

func (oneQueue) Queues(context.Context) ([]telephony.QueueSummary, error) {
	return []telephony.QueueSummary{queue3}, nil
}

// The events of one reload, as the switch sends them, are one sync.
func TestAReloadOfTheModuleWithTheLinkUpIsOneSync(t *testing.T) {
	f := newSyncFixture(t)
	link, socket := f.dial(t)
	go dispatchSwitchEvents(t.Context(), link, nil, nil, &outbound.Service{}, f.comp.SwitchSync)
	f.wantConverged(t)

	f.sw.set(f.sw.forget)
	socket.event("Event-Name: MODULE_LOAD", "type: api", "name: db")
	for _, i := range []string{"type: application\nname: callcenter_track", "type: application\nname: callcenter",
		"type: api\nname: callcenter_break", "type: api\nname: callcenter_config", "type: json_api\nname: callcenter_config"} {
		socket.event("Event-Name: MODULE_LOAD", i)
	}
	for end := time.Now().Add(10 * time.Second); len(f.differences()) > 0 && time.Now().Before(end); {
		time.Sleep(5 * time.Millisecond)
	}
	f.wantConverged(t)
	passes := 0
	for _, cmd := range f.sw.sent() {
		if cmd == "agent add agent-00 callback" {
			passes++
		}
	}
	if passes != 2 {
		t.Errorf("%d passes, want one for the connect and one for the reload", passes)
	}
}

// Queue 3 is staffed by four agents who are signed in, agent-00 among them, who
// staffs three more queues, and by three who never were (#1182).
const queue3Tiers = "agent-00 2|3, agent-03 1|4, agent-12 1|13, agent-21 1|22"

// enable changes queue 3 through the API's own service.
func (f *syncFixture) enable(t *testing.T, isEnabled bool) {
	t.Helper()
	queues, _ := f.roster.ListQueues(t.Context())
	q := queues[3]
	q.IsEnabled = isEnabled
	if _, err := f.catalog.UpdateQueue(t.Context(), q); err != nil {
		t.Fatalf("UpdateQueue() error = %v", err)
	}
}

// disabledFromTheStart is queue 3 disabled before the first connect.
func (f *syncFixture) disabledFromTheStart() { f.roster.queues[3].IsEnabled = false }

// queue3 is the tiers the switch holds for queue 3.
func (f *syncFixture) queue3() string {
	f.sw.mu.Lock()
	defer f.sw.mu.Unlock()
	var out []string
	for tier, numbers := range f.sw.tiers {
		if agent, ok := strings.CutPrefix(tier, "queue-3 "); ok {
			out = append(out, agent+" "+numbers)
		}
	}
	slices.Sort(out)
	return strings.Join(out, ", ")
}

func (f *syncFixture) wantQueue3(t *testing.T, want string) {
	t.Helper()
	if got := f.queue3(); got != want {
		t.Errorf("the switch holds the tiers %q for queue 3, want %q", got, want)
	}
}

// wantQuiet waits an hour, in which the switch is to be sent nothing: no retry
// is running, and none begins.
func (f *syncFixture) wantQuiet(t *testing.T) {
	t.Helper()
	n := len(f.sw.sent())
	time.Sleep(time.Hour)
	if got := f.sw.sent()[n:]; len(got) != 0 {
		t.Errorf("the switch was sent %d commands in an hour, want none; the first are %q", len(got), got[:min(len(got), 4)])
	}
}

// wantNamed is how many log lines name agents as out of step.
func (f *syncFixture) wantNamed(t *testing.T, want int) {
	t.Helper()
	if got := f.logs.lines("not synced to the switch"); len(got) != want {
		t.Errorf("%d log lines name agents out of step, want %d: %q", len(got), want, got)
	}
}

func TestATierOfADisabledQueueIsNoFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSyncFixture(t)
		f.disabledFromTheStart()
		f.link.connected(t.Context())
		f.wantConverged(t)
		f.wantQuiet(t)
		f.wantNamed(t, 0)
		f.wantQueue3(t, "")
	})
}

// The numbers in the database are other ones by now, which the switch would
// refuse for a queue it cannot load. They are applied once it can.
func TestATierTheSwitchHoldsForADisabledQueueStays(t *testing.T) {
	for name, again := range map[string]func(*syncFixture, context.Context){
		"over a connect":            func(f *syncFixture, ctx context.Context) { f.link.lost(); f.link.connected(ctx) },
		"over a load of the module": func(f *syncFixture, ctx context.Context) { f.comp.SwitchSync.onCallcenterLoaded(ctx) },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newSyncFixture(t)
				f.link.connected(t.Context())
				f.wantQueue3(t, queue3Tiers)
				f.enable(t, false)
				time.Sleep(time.Minute)
				f.roster.order[3].queues[3] = catalog.TierNumbers{Level: 3, Position: 9}

				again(f, t.Context())
				time.Sleep(time.Minute)
				f.wantQuiet(t)
				f.wantNamed(t, 0)
				f.wantQueue3(t, queue3Tiers)

				f.enable(t, true)
				time.Sleep(time.Minute)
				f.wantConverged(t)
				f.wantQuiet(t)
			})
		})
	}
}

func TestAnAgentOnADisabledQueueIsNamedForTheRealFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSyncFixture(t)
		f.disabledFromTheStart()
		failures := 1
		f.sw.refuse = func(cmd string) string {
			if failures > 0 && strings.HasPrefix(cmd, "agent set status agent-12") {
				failures--
				return "-ERR Unknown Error!\n"
			}
			return ""
		}
		f.link.connected(t.Context())
		if got := f.logs.lines("not synced to the switch", "agents=1", "agent-12: ", "Unknown Error!"); len(got) != 1 ||
			strings.Contains(got[0], "Queue not found!") {
			t.Errorf("the lines that name the agent are %q, want one, with the refused status alone", got)
		}
		time.Sleep(time.Minute)
		if got := f.logs.lines("synced to the switch after a retry", "agent-12"); len(got) != 1 {
			t.Errorf("%d log lines about the repair, want 1: %q", len(got), got)
		}
		f.wantConverged(t)
		f.wantQuiet(t)
		f.wantNamed(t, 1)
	})
}

func TestEnablingAQueueAddsItsMissingTiers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSyncFixture(t)
		f.disabledFromTheStart()
		f.link.connected(t.Context())
		// The retry of an earlier sync would add them by accident.
		f.wantQuiet(t)

		n := len(f.sw.sent())
		f.enable(t, true)
		time.Sleep(time.Minute)
		f.wantConverged(t)
		f.wantQueue3(t, queue3Tiers)
		if got := f.logs.lines("tiers added to the switch for enabled queues", "queue-3", "added=4"); len(got) != 1 {
			t.Errorf("%d log lines about the added tiers, want 1: %q", len(got), got)
		}
		for _, cmd := range f.sw.sent()[n:] {
			if cmd != "tier list" && !strings.Contains(cmd, "queue-3") {
				t.Errorf("sent %q, which is not about the queue", cmd)
			}
		}
		f.wantQuiet(t)
		f.wantNamed(t, 0)

		if _, err := f.agents.Login(t.Context(), f.roster.order[30].profile.AgentID); err != nil {
			t.Fatalf("Login() error = %v", err)
		}
		f.wantQueue3(t, queue3Tiers+", agent-30 1|31")
	})
}

func TestAQueueEnabledWhileTheSwitchIsAwayGetsItsTiersWithTheNextPass(t *testing.T) {
	t.Run("the link is down", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newSyncFixture(t)
			f.disabledFromTheStart()
			f.link.connected(t.Context())
			f.link.lost()
			f.sw.set(func() { f.sw.downAfter = 0 })
			f.enable(t, true)
			time.Sleep(time.Minute)
			f.sw.set(func() { f.sw.downAfter = -1 })
			f.link.connected(t.Context())
			f.wantConverged(t)
			f.wantQuiet(t)
		})
	})
	t.Run("the switch is not ready", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newSyncFixture(t)
			f.disabledFromTheStart()
			f.sw.notReadyFor = -1
			f.link.connected(t.Context())
			time.Sleep(10 * time.Second)
			f.enable(t, true)
			time.Sleep(10 * time.Second)
			f.sw.set(func() { f.sw.notReadyFor = 0 })
			time.Sleep(time.Minute)
			f.wantConverged(t)
			f.wantQuiet(t)
		})
	})
}

func TestATierRefusedAtTheEnablingIsAddedLater(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSyncFixture(t)
		f.disabledFromTheStart()
		f.link.connected(t.Context())
		f.wantQuiet(t)
		failures := 1
		f.sw.set(func() {
			f.sw.refuse = func(cmd string) string {
				if failures > 0 && strings.HasPrefix(cmd, "tier add queue-3 agent-12") {
					failures--
					return "-ERR Unknown Error!\n"
				}
				return ""
			}
		})
		f.enable(t, true)
		time.Sleep(time.Minute)
		f.wantConverged(t)
		f.wantQuiet(t)
		if got := f.logs.lines("not synced to the switch", "agents=1", "agent-12: ", "Unknown Error!"); len(got) != 1 {
			t.Errorf("%d log lines name the agent, want 1: %q", len(got), got)
		}
		if got := f.logs.lines("synced to the switch after a retry", "agent-12"); len(got) != 1 {
			t.Errorf("%d log lines about the repair, want 1: %q", len(got), got)
		}
	})
}

// What an earlier sync still has to do is not lost to the enabling, nor the
// other way round.
func TestEnablingAQueueKeepsWhatIsStillToRepair(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSyncFixture(t)
		f.disabledFromTheStart()
		f.sw.refuse = func(cmd string) string {
			if strings.HasPrefix(cmd, "agent set status agent-17") || strings.HasPrefix(cmd, "tier add queue-7 agent-16") {
				return "-ERR Unknown Error!\n"
			}
			return ""
		}
		f.link.connected(t.Context())
		time.Sleep(10*time.Minute + time.Second) // between two tries
		f.enable(t, true)
		time.Sleep(time.Second)
		f.wantQueue3(t, queue3Tiers)
		n := len(f.sw.sent())
		time.Sleep(time.Minute)
		if got, _ := about(f.sw.sent()[n:], "queue-3"); len(got) != 0 {
			t.Errorf("the tries for other agents sent %q as well", got)
		}
		f.sw.set(func() { f.sw.refuse = nil })
		time.Sleep(time.Minute)
		f.wantConverged(t)
		f.wantQuiet(t)
		f.wantNamed(t, 1)

		// The delay begins anew with the next failure.
		failures := 1
		f.sw.set(func() {
			delete(f.sw.tiers, "queue-3 agent-12")
			f.sw.refuse = func(cmd string) string {
				if failures > 0 && strings.HasPrefix(cmd, "tier add queue-3 agent-12") {
					failures--
					return "-ERR Unknown Error!\n"
				}
				return ""
			}
		})
		f.enable(t, true)
		time.Sleep(2 * time.Second)
		f.wantConverged(t)
	})
}

// Another agent has failed for so long that the tries are 30 s apart.
func TestATierRefusedAtTheEnablingDoesNotWaitForAnOlderFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSyncFixture(t)
		f.disabledFromTheStart()
		failures := 1
		f.sw.refuse = func(cmd string) string {
			switch {
			case strings.HasPrefix(cmd, "agent set status agent-17"):
				return "-ERR Unknown Error!\n"
			case failures > 0 && strings.HasPrefix(cmd, "tier add queue-3 agent-12"):
				failures--
				return "-ERR Unknown Error!\n"
			}
			return ""
		}
		f.link.connected(t.Context())
		time.Sleep(10*time.Minute + 2*time.Second) // just after a try
		f.enable(t, true)
		time.Sleep(2 * time.Second)
		f.wantQueue3(t, queue3Tiers)
	})
}

// waitingInQueue3 disables queue 3 with a caller in it, for whom the switch
// keeps it loaded.
func (f *syncFixture) waitingInQueue3(t *testing.T) {
	t.Helper()
	f.sw.set(func() { f.sw.members = oneWaiting() })
	f.enable(t, false)
	if slices.Contains(f.sw.sent(), "queue unload queue-3") {
		t.Fatal("the queue was unloaded under its caller")
	}
}

func TestASignInWithDisabledQueues(t *testing.T) {
	signIn := func(t *testing.T, f *syncFixture) {
		t.Helper()
		if _, err := f.agents.Login(t.Context(), f.roster.order[30].profile.AgentID); err != nil {
			t.Fatalf("Login() error = %v", err)
		}
	}
	// agent-30 staffs queue 4 as well, which is disabled from the start. The
	// switch holds a tier of queue 3 with older numbers, and none of queue 4.
	t.Run("not loaded", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newSyncFixture(t)
			f.disabledFromTheStart()
			f.roster.queues[4].IsEnabled = false
			f.roster.order[30].queues[4] = catalog.TierNumbers{Level: 1, Position: 1}
			f.link.connected(t.Context())
			f.sw.set(func() { f.sw.tiers["queue-3 agent-30"] = "2|7" })
			n := len(f.sw.sent())
			signIn(t, f)
			f.wantQueue3(t, "agent-30 2|7")
			for _, cmd := range f.sw.sent()[n:] {
				if strings.HasPrefix(cmd, "tier ") && cmd != "tier list" {
					t.Errorf("sent %q for a queue the switch cannot load", cmd)
				}
			}
			f.wantQuiet(t)
		})
	})
	t.Run("loaded for a waiting caller", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newSyncFixture(t)
			f.link.connected(t.Context())
			f.waitingInQueue3(t)
			signIn(t, f)
			f.wantQueue3(t, queue3Tiers+", agent-30 1|31")
			f.wantQuiet(t)
		})
	})
}

// The first reading of the loaded queues fails, and says nothing about them.
func TestASyncGivesALoadedDisabledQueueItsTiers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSyncFixture(t)
		f.link.connected(t.Context())
		f.waitingInQueue3(t)
		failures := 1
		f.sw.set(func() {
			delete(f.sw.tiers, "queue-3 agent-12")
			f.sw.tiers["queue-3 agent-03"] = "3|9"
			f.sw.refuse = func(cmd string) string {
				if failures > 0 && cmd == "queue list" {
					failures--
					return "-ERR Unknown Error!\n"
				}
				return ""
			}
		})
		f.link.lost()
		f.link.connected(t.Context())
		time.Sleep(time.Minute)
		f.wantQueue3(t, queue3Tiers)
		f.wantQuiet(t)
	})
}

// A run that has ended may still be on its way out when the next one is told.
func TestARunThatHasEndedLeavesTheSignalToTheNext(t *testing.T) {
	f := newSyncFixture(t)
	for range 20 { // a select takes either of two ready channels
		s := newSwitchSync(f.comp.Agents, f.comp.Catalog, f.comp.Log)
		ended, tiersDue := s.supersede(t.Context())
		_, next := s.supersede(t.Context())
		s.onTiersDue()
		s.follow(ended, tiersDue, unsynced{})
		if len(next) != 1 {
			t.Fatal("the run that has ended took the signal")
		}
	}
}

// Control: the queue is enabled, and the switch cannot load it.
func TestAnEnabledQueueTheSwitchCannotLoadIsTriedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSyncFixture(t)
		f.sw.canLoad = func(queue string) bool { return queue != "queue-3" }
		f.link.connected(t.Context())
		// Those who never signed in fail as well: the switch looks at the queue first.
		if got := f.logs.lines("not synced to the switch", "agents=7", "agent-03: ", "agent-30: ", "Queue not found!"); len(got) != 1 {
			t.Errorf("%d log lines name the agents of the queue, want 1: %q", len(got), f.logs.lines("not synced to the switch"))
		}
		time.Sleep(time.Hour)
		tries := 0
		for _, cmd := range f.sw.sent() {
			if strings.HasPrefix(cmd, "tier add queue-3 agent-03") {
				tries++
			}
		}
		if tries < 115 || tries > 130 {
			t.Errorf("%d tries in an hour, want one every 30 s", tries)
		}
		f.sw.set(func() { f.sw.canLoad = f.roster.isEnabled })
		time.Sleep(time.Minute)
		f.wantConverged(t)
	})
}

// The queue changes when the pass has read the staffing and is at its first
// tier. The last state is the one that counts.
func TestAQueueChangedWhileAPassRuns(t *testing.T) {
	for name, isEnabled := range map[string]bool{"enabled": true, "disabled": false} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newSyncFixture(t)
				f.roster.queues[3].IsEnabled = !isEnabled
				isChanged := make(chan struct{})
				f.sw.after = func(cmd string) {
					if strings.HasPrefix(cmd, "tier add ") {
						f.sw.after = nil
						f.roster.queues[3].IsEnabled = isEnabled
						go func() { f.enable(t, isEnabled); close(isChanged) }()
					}
				}
				f.link.connected(t.Context())
				<-isChanged
				time.Sleep(time.Minute)
				f.wantConverged(t)
				f.wantQuiet(t)
				if isEnabled {
					f.wantQueue3(t, queue3Tiers)
				}
			})
		})
	}
}
