// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
)

// A queue is called what it is called (C1).
func TestAQueueNameCarriesNoDomain(t *testing.T) {
	t.Parallel()
	a := NewAdapter(nil, "aicc.demo")
	if got := a.QueueName("support-en"); got != "support-en" {
		t.Fatalf("QueueName = %q, want the name itself", got)
	}
}

func TestParseCallcenterAgentsReadsNamesFromTheListing(t *testing.T) {
	t.Parallel()
	out := "name|instance_id|uuid|type|contact|status|state|max_no_answer\n" +
		"agent-wei|single_box||callback|{leg_timeout=30}user/1008@aicc.test|Available|Waiting|2\n" +
		"agent-wei2|single_box||callback||Logged Out|Waiting|2\n" +
		"malformed row without a delimiter\n" +
		"+OK\n"
	got := parseCallcenterAgents(out)
	want := []string{"agent-wei", "agent-wei2"}
	if len(got) != len(want) {
		t.Fatalf("parseCallcenterAgents() = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("name %d = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestParseTiersSkipsTheHeaderAndTheStatusLine(t *testing.T) {
	t.Parallel()
	out := "queue|agent|state|level|position\n" +
		"support-en@aicc.demo|agent-wei|Ready|1|2\n" +
		"malformed|row\n" +
		"+OK\n"
	tiers := parseTiers(out)
	if len(tiers) != 1 {
		t.Fatalf("parsed %d tiers, want 1: %+v", len(tiers), tiers)
	}
	got := tiers[0]
	if got.Queue != "support-en@aicc.demo" || got.Agent != "agent-wei" ||
		got.Level != 1 || got.Position != 2 {
		t.Errorf("tier = %+v", got)
	}
}

// Exercise both entry points through the real adapter: a fake SwitchControl
// returning bare names would hide the very bug this test must catch.
//
// Not parallel: it reads the default logger.
func TestQueueStaffingRepairsDomainQualifiedTiers(t *testing.T) {
	const queue = "support-zh"
	const legacy = queue + "@192.0.2.10"
	const agent = "agent-ben"
	queueID, agentID := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	bareRow := Tier{Queue: queue, Agent: agent, Level: 2, Position: 5}
	legacyRow := Tier{Queue: legacy, Agent: agent, Level: 1, Position: 3}
	add := "callcenter_config tier add support-zh agent-ben 2 5"
	del := "callcenter_config tier del support-zh@192.0.2.10 agent-ben"

	for _, reconnect := range []bool{false, true} {
		path := "sign-in"
		if reconnect {
			path = "reconnect"
		}
		for _, tc := range []struct {
			name           string
			rows           []Tier
			staffed        bool
			commands       []string
			added, removed int
		}{
			{"only qualified", []Tier{legacyRow}, true, []string{add, del}, 1, 1},
			{"both names", []Tier{legacyRow, bareRow}, true, []string{del}, 0, 1},
			{"no longer staffed", []Tier{legacyRow}, false, []string{del}, 0, 1},
			{"only bare", []Tier{bareRow}, true, nil, 0, 0},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				// All calls are synchronous; no socket or background goroutine.
				rows := slices.Clone(tc.rows)
				var commands []string
				commander := &fakeCommander{up: true, replyFor: func(cmd string) (string, error) {
					switch cmd {
					case "callcenter_config tier list":
						var out strings.Builder
						out.WriteString("queue|agent|state|level|position\n")
						for _, row := range rows {
							fmt.Fprintf(&out, "%s|%s|Ready|%d|%d\n", row.Queue, row.Agent, row.Level, row.Position)
						}
						out.WriteString("+OK\n")
						return out.String(), nil
					case add:
						commands = append(commands, cmd)
						rows = append(rows, bareRow)
					case del:
						commands = append(commands, cmd)
						rows = slices.DeleteFunc(rows, func(row Tier) bool {
							return row.Queue == legacy && row.Agent == agent
						})
					default:
						return "", fmt.Errorf("unexpected switch command: %s", cmd)
					}
					return "+OK", nil
				}}
				store := &tierStaffingStore{queue: catalog.Queue{ID: queueID, Name: queue, IsEnabled: true}}
				if tc.staffed {
					store.members = []catalog.QueueAgent{{AgentID: agentID, Level: bareRow.Level, Position: bareRow.Position}}
				}
				logs := captureLogs(t)
				svc := catalog.NewService(store, NewAdapter(commander, "aicc.demo"), tierStaffingNames{})
				if reconnect {
					svc.SyncTiers(context.Background(), nil)
				} else {
					svc.ReconcileAgentTiers(context.Background(), agentID)
				}
				if !slices.Equal(commands, tc.commands) {
					t.Errorf("commands = %q, want %q", commands, tc.commands)
				}
				var want []Tier
				if tc.staffed {
					want = []Tier{bareRow}
				}
				if !slices.Equal(rows, want) {
					t.Errorf("switch tiers = %+v, want %+v", rows, want)
				}
				counts := fmt.Sprintf("added=%d removed=%d", tc.added, tc.removed)
				if !strings.Contains(logs.String(), counts) || strings.Contains(logs.String(), "isVerified=false") {
					t.Errorf("log must report verified %s: %s", counts, logs.String())
				}
			})
		}
	}
}

type tierStaffingStore struct {
	catalog.Store
	queue   catalog.Queue
	members []catalog.QueueAgent
	// afterRead, when set, runs once, between a read of the staffing and its
	// answer.
	afterRead func()
}

func (s *tierStaffingStore) ListQueues(context.Context) ([]catalog.Queue, error) {
	return []catalog.Queue{s.queue}, nil
}

func (s *tierStaffingStore) ListQueueAgents(context.Context, uuid.UUID) ([]catalog.QueueAgent, error) {
	members := s.members
	if f := s.afterRead; f != nil {
		s.afterRead = nil
		f()
	}
	return members, nil
}

type tierStaffingNames struct{}

func (tierStaffingNames) CallcenterName(context.Context, uuid.UUID) (string, error) {
	return "agent-ben", nil
}

func (s *tierStaffingStore) QueueByID(context.Context, uuid.UUID) (catalog.Queue, error) {
	return s.queue, nil
}

func (s *tierStaffingStore) SetQueueAgent(_ context.Context, _, agentID uuid.UUID, level, position int) error {
	s.members = []catalog.QueueAgent{{AgentID: agentID, Level: level, Position: position}}
	return nil
}

func (s *tierStaffingStore) RemoveQueueAgent(context.Context, uuid.UUID, uuid.UUID) error {
	s.members = nil
	return nil
}

// fakeCallcenter remembers its tiers and answers as mod_callcenter does, with
// the replies read from the development switch. It is synchronous.
type fakeCallcenter struct {
	fakeCommander
	rows []Tier
	// isAgentUnknown is a switch the agent has not signed in on.
	isAgentUnknown bool
	// setReply, when set, answers `tier set` and changes nothing. With
	// setReplyKey it does so for that number only.
	setReply, setReplyKey string
	// afterList, when set, runs once, between a listing and its answer.
	afterList func()
	// commands is every command but the listing.
	commands []string
}

func newFakeCallcenter(rows ...Tier) *fakeCallcenter {
	f := &fakeCallcenter{rows: rows}
	f.up = true
	f.replyFor = f.answer
	return f
}

func (f *fakeCallcenter) answer(cmd string) (string, error) {
	if cmd == "callcenter_config tier list" {
		var out strings.Builder
		out.WriteString("queue|agent|state|level|position\n")
		for _, row := range f.rows {
			fmt.Fprintf(&out, "%s|%s|Ready|%d|%d\n", row.Queue, row.Agent, row.Level, row.Position)
		}
		if g := f.afterList; g != nil {
			f.afterList = nil
			g()
		}
		return out.String() + "+OK\n", nil
	}
	f.commands = append(f.commands, cmd)
	at := func(queue, agent string) int {
		return slices.IndexFunc(f.rows, func(row Tier) bool { return row.Queue == queue && row.Agent == agent })
	}
	var row Tier
	if n, _ := fmt.Sscanf(cmd, "callcenter_config tier add %s %s %d %d",
		&row.Queue, &row.Agent, &row.Level, &row.Position); n == 4 {
		switch {
		case f.isAgentUnknown:
			return "-ERR Agent not found!\n", nil
		case at(row.Queue, row.Agent) >= 0:
			return "-ERR Tier already exist!\n", nil
		}
		f.rows = append(f.rows, row)
		return "+OK\n", nil
	}
	if n, _ := fmt.Sscanf(cmd, "callcenter_config tier del %s %s", &row.Queue, &row.Agent); n == 2 {
		f.rows = slices.DeleteFunc(f.rows, func(r Tier) bool { return r.Queue == row.Queue && r.Agent == row.Agent })
		return "+OK\n", nil
	}
	var key, queue, agent string
	var value int
	if n, _ := fmt.Sscanf(cmd, "callcenter_config tier set %s %s %s %d", &key, &queue, &agent, &value); n == 4 {
		if f.setReply != "" && (f.setReplyKey == "" || f.setReplyKey == key) {
			return f.setReply, nil
		}
		i := at(queue, agent)
		switch {
		case i < 0:
			return "-ERR Unknown Error!\n", nil
		case key == "level":
			f.rows[i].Level = value
		case key == "position":
			f.rows[i].Position = value
		}
		return "+OK\n", nil
	}
	return "", fmt.Errorf("unexpected switch command: %s", cmd)
}

const (
	benAdd         = "callcenter_config tier add support-zh agent-ben "
	benSetLevel    = "callcenter_config tier set level support-zh agent-ben "
	benSetPosition = "callcenter_config tier set position support-zh agent-ben "
)

func benAt(level, position int) Tier {
	return Tier{Queue: "support-zh", Agent: "agent-ben", Level: level, Position: position}
}

// The numbers the API was given reach a switch that already holds the tier, in
// the PUT, and at the next sign-in or reconnect when the switch was away (#1102).
//
// Not parallel: it reads the default logger.
func TestChangedTierNumbersReachTheSwitch(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name            string
		held            []Tier
		isAgentUnknown  bool
		level, position int
		// set is the corrections, on every path; added is a tier that was not
		// there.
		set     []string
		isAdded bool
	}{
		{name: "level", held: []Tier{benAt(1, 1)}, level: 3, position: 1, set: []string{benSetLevel + "3"}},
		{name: "position", held: []Tier{benAt(1, 1)}, level: 1, position: 5, set: []string{benSetPosition + "5"}},
		{name: "both", held: []Tier{benAt(1, 1)}, level: 3, position: 5,
			set: []string{benSetLevel + "3", benSetPosition + "5"}},
		{name: "control: the same numbers", held: []Tier{benAt(2, 5)}, level: 2, position: 5},
		{name: "control: a new tier", level: 2, position: 5, isAdded: true},
		{name: "control: an agent the switch does not know", isAgentUnknown: true, level: 2, position: 5},
	} {
		for _, path := range []string{"PUT", "sign-in", "reconnect"} {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				sw := newFakeCallcenter(slices.Clone(tc.held)...)
				sw.isAgentUnknown = tc.isAgentUnknown
				sw.up = path == "PUT"
				store := &tierStaffingStore{queue: catalog.Queue{ID: uuid.New(), Name: "support-zh", IsEnabled: true}}
				agentID := uuid.New()
				svc := catalog.NewService(store, NewAdapter(sw, "aicc.demo"), tierStaffingNames{})
				logs := captureLogs(t)

				if err := svc.StaffQueue(ctx, store.queue.ID, agentID, tc.level, tc.position); err != nil {
					t.Fatalf("StaffQueue: %v", err)
				}
				if path != "PUT" && len(sw.sent) != 0 {
					t.Fatalf("a switch that is down was sent %q", sw.sent)
				}
				sw.up = true
				switch path {
				case "sign-in":
					svc.ReconcileAgentTiers(ctx, agentID)
				case "reconnect":
					svc.SyncTiers(ctx, nil)
				}

				add := fmt.Sprintf("%s%d %d", benAdd, tc.level, tc.position)
				var commands []string
				if path == "PUT" || len(tc.held) == 0 {
					commands = append(commands, add)
				}
				commands = append(commands, tc.set...)
				if !slices.Equal(sw.commands, commands) {
					t.Errorf("commands = %q, want %q", sw.commands, commands)
				}
				var want []Tier
				if !tc.isAgentUnknown {
					want = []Tier{benAt(tc.level, tc.position)}
				}
				if !slices.Equal(sw.rows, want) {
					t.Errorf("the switch holds %+v, want %+v", sw.rows, want)
				}
				if path == "PUT" {
					return
				}
				counts := "added=0 removed=0"
				if tc.isAdded {
					counts = "added=1 removed=0"
				}
				if !strings.Contains(logs.String(), counts) {
					t.Errorf("want %q in the log: %s", counts, logs)
				}
				if got := strings.Contains(logs.String(), "corrected=1"); got != (len(tc.set) > 0) {
					t.Errorf("corrected = %v, want %v: %s", got, len(tc.set) > 0, logs)
				}
				if got := strings.Contains(logs.String(), "deferredUntilSignIn=1"); got != tc.isAgentUnknown {
					t.Errorf("deferred = %v, want %v: %s", got, tc.isAgentUnknown, logs)
				}
				if strings.Contains(logs.String(), "failed=1") {
					t.Errorf("counted as failed: %s", logs)
				}
			})
		}
	}
}

// A correction the switch refuses, or accepts and does not make, is not
// reported as made. The PUT answers as it does for any switch fault, and the
// next pass applies the numbers.
//
// Not parallel: it reads the default logger.
func TestATierCorrectionThatDidNotHappenIsReported(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, setReply, setReplyKey, counts string
	}{
		{"refused", "-ERR Unknown Error!\n", "", "corrected=0 failed=1"},
		// The reply for a queue the switch has not loaded. For `tier add` it
		// means an agent to wait for.
		{"queue not loaded", "-ERR Agent not found!\n", "", "corrected=0 failed=1"},
		{"accepted and not made", "+OK\n", "", "corrected=0 failed=0"},
		{"accepted and half made", "+OK\n", "position", "corrected=0 failed=0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sw := newFakeCallcenter(benAt(1, 1))
			sw.setReply, sw.setReplyKey = tc.setReply, tc.setReplyKey
			store := &tierStaffingStore{queue: catalog.Queue{ID: uuid.New(), Name: "support-zh", IsEnabled: true}}
			svc := catalog.NewService(store, NewAdapter(sw, "aicc.demo"), tierStaffingNames{})

			logs := captureLogs(t)
			if err := svc.StaffQueue(ctx, store.queue.ID, uuid.New(), 3, 5); err != nil {
				t.Errorf("StaffQueue: %v, want the stored change to stand", err)
			}
			if !strings.Contains(logs.String(), "tier not applied on the switch") {
				t.Errorf("the PUT logged no warning: %s", logs)
			}

			sw.rows = []Tier{benAt(1, 1)}
			logs = captureLogs(t)
			svc.SyncTiers(ctx, nil)
			if !strings.Contains(logs.String(), tc.counts) {
				t.Errorf("want %q in the log: %s", tc.counts, logs)
			}
			if got := strings.Contains(logs.String(), "tier not corrected"); got != strings.Contains(tc.counts, "failed=1") {
				t.Errorf("failure logged = %v: %s", got, logs)
			}

			if got := strings.Contains(logs.String(), `msg="tier still differs on the switch" queue=support-zh`); got != (tc.setReply == "+OK\n") {
				t.Errorf("the tier that did not change named = %v: %s", got, logs)
			}

			sw.setReply = ""
			svc.SyncTiers(ctx, nil)
			if want := []Tier{benAt(3, 5)}; !slices.Equal(sw.rows, want) {
				t.Errorf("after the next pass the switch holds %+v, want %+v", sw.rows, want)
			}
		})
	}
}

// Two writers of one agent's staffing overlap. Whatever their order, the switch
// ends with what the database holds.
func TestOverlappingStaffingWritesLeaveTheSwitchAsTheDatabase(t *testing.T) {
	t.Parallel()
	type fixture struct {
		svc              *catalog.Service
		store            *tierStaffingStore
		sw               *fakeCallcenter
		queueID, agentID uuid.UUID
	}
	put := func(level, position int) func(*fixture) error {
		return func(f *fixture) error {
			return f.svc.StaffQueue(context.Background(), f.queueID, f.agentID, level, position)
		}
	}
	unstaff := func(f *fixture) error {
		return f.svc.UnstaffQueue(context.Background(), f.queueID, f.agentID)
	}
	signIn := func(f *fixture) error {
		f.svc.ReconcileAgentTiers(context.Background(), f.agentID)
		return nil
	}
	reconnect := func(f *fixture) error {
		f.svc.SyncTiers(context.Background(), nil)
		return nil
	}
	for _, tc := range []struct {
		name string
		// second starts inside first: after first read the switch's tiers when
		// isAfterList is set, else after it read the database.
		first, second func(*fixture) error
		isAfterList   bool
	}{
		{"a PUT during a sign-in", signIn, put(3, 1), false},
		{"a PUT during a reconnect", reconnect, put(3, 1), false},
		{"a PUT during a PUT", put(2, 1), put(1, 5), true},
		{"an unstaffing during a sign-in", signIn, unstaff, false},
		{"an unstaffing during a reconnect", reconnect, unstaff, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := &fixture{sw: newFakeCallcenter(benAt(1, 1)), queueID: uuid.New(), agentID: uuid.New()}
			f.store = &tierStaffingStore{
				queue:   catalog.Queue{ID: f.queueID, Name: "support-zh", IsEnabled: true},
				members: []catalog.QueueAgent{{AgentID: f.agentID, Level: 1, Position: 1}},
			}
			f.svc = catalog.NewService(f.store, NewAdapter(f.sw, "aicc.demo"), tierStaffingNames{})

			done := make(chan error, 1)
			overlap := func() {
				finished := make(chan struct{})
				go func() {
					defer close(finished)
					done <- tc.second(f)
				}()
				// A second writer that does not wait for the first is through
				// well before this. One that waits can only finish after it, so
				// the time decides what the test can catch, never whether
				// correct code passes.
				select {
				case <-finished:
				case <-time.After(200 * time.Millisecond):
				}
			}
			if tc.isAfterList {
				f.sw.afterList = overlap
			} else {
				f.store.afterRead = overlap
			}
			if err := tc.first(f); err != nil {
				t.Errorf("the first writer: %v", err)
			}
			if err := <-done; err != nil {
				t.Errorf("the second writer: %v", err)
			}

			var want []Tier
			for _, m := range f.store.members {
				want = append(want, benAt(m.Level, m.Position))
			}
			if !slices.Equal(f.sw.rows, want) {
				t.Errorf("the switch holds %+v, the database %+v; commands %q", f.sw.rows, want, f.sw.commands)
			}
		})
	}
}
