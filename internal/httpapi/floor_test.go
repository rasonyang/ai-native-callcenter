// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/agents"
	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/outbound"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
)

// floor is a small call center on the real router, call registry, ledger and
// database: two queues, the people who staff them, and one call of every kind
// that decides who may see it (#979). Only the switch is missing; its events
// are fed to the coordinator by hand.
type floor struct {
	*fixture
	t     *testing.T
	hub   *events.Hub
	pub   *keepingHub
	coord *telephony.Coordinator
	sw    *lockedSwitch
	desk  *floorDesk
	out   *floorDialer

	admin  string // the administrator's session
	q1, q2 uuid.UUID
	flowID uuid.UUID

	at          time.Time
	queueEvents int
	streams     []*httpStream
	steps       int
	// ids are the calls by the names used in the expectations below.
	ids map[string]uuid.UUID
}

// The calls on the floor. Each is there for a different reason to be seen, or
// not to be.
const (
	callQ1           = "Q1 answered by A1"
	callQ2           = "Q2 answered by A3"
	callCrossed      = "Q1, then transferred to Q2 and answered by A3"
	callOutbound     = "outbound, dialled by A2"
	callInternal     = "A1 calling A3"
	callAbandoned    = "abandoned in Q1"
	callBot          = "an AI call that stayed with the bot"
	callBotToQ2      = "an AI call handed over to Q2"
	callCampaign     = "a campaign call nobody answered"
	callNobodysPhone = "from a phone nobody is signed in at"
	// Two calls that tell apart what the ten above do not: a call one team is
	// involved in only by a leg that has ended, and one it is involved in only
	// by an agent who also staffs the other queue.
	callHandedOn = "dialled by A2, then transferred to A3"
	callQ2ByA4   = "Q2 answered by A4"
)

var everyCall = []string{
	callQ1, callQ2, callCrossed, callOutbound, callInternal, callAbandoned,
	callBot, callBotToQ2, callCampaign, callNobodysPhone, callHandedOn, callQ2ByA4,
}

// A phone of the floor's that nobody is signed in at.
const unstaffedPhone = "1990"

// keepingHub is the hub, and a record of what the floor published to it.
type keepingHub struct {
	*events.Hub
	mu   sync.Mutex
	sent []events.Event
}

func (h *keepingHub) Publish(ctx context.Context, ev events.Event, scope events.Scope) events.Event {
	h.mu.Lock()
	defer h.mu.Unlock()
	ev = h.Hub.Publish(ctx, ev, scope)
	h.sent = append(h.sent, ev)
	return ev
}

// count is how many events of a type have been sent.
func (h *keepingHub) count(typ events.Type) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, ev := range h.sent {
		if ev.Type == typ {
			n++
		}
	}
	return n
}

// lockedSwitch records what reaches the switch.
type lockedSwitch struct {
	mu   sync.Mutex
	sent []string
}

func (s *lockedSwitch) API(cmd string) (string, error) { s.record(cmd); return "+OK", nil }
func (s *lockedSwitch) BgAPI(cmd string) (string, error) {
	s.record(cmd)
	return uuid.NewString(), nil
}
func (s *lockedSwitch) IsUp() bool { return true }
func (s *lockedSwitch) record(cmd string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, cmd)
}

// drain returns what was sent since the last call.
func (s *lockedSwitch) drain() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.sent
	s.sent = nil
	return out
}

// floorDesk is presence: everybody is signed in at their own phone but S4, who
// has one and is signed in nowhere, as a supervisor who takes no calls is.
type floorDesk struct {
	stubAgents
	people []floorPerson

	mu        sync.Mutex
	loggedOut []uuid.UUID
}

type floorPerson struct {
	name, phone, cookie string
	userID, agentID     uuid.UUID
	isAway              bool
}

func (d *floorDesk) byPhone(ext string) (floorPerson, bool) {
	i := slices.IndexFunc(d.people, func(p floorPerson) bool { return p.phone == ext })
	if i < 0 {
		return floorPerson{}, false
	}
	return d.people[i], true
}

func (d *floorDesk) AgentAtExtension(_ context.Context, ext string) (uuid.UUID, bool) {
	p, ok := d.byPhone(ext)
	if p.isAway {
		return uuid.Nil, false
	}
	return p.agentID, ok
}
func (d *floorDesk) DeviceAtExtension(_ context.Context, ext string) (bool, bool, bool, error) {
	_, ok := d.byPhone(ext)
	isPhone := ok || ext == unstaffedPhone
	return isPhone, isPhone, isPhone, nil
}
func (d *floorDesk) Presence(_ context.Context, agentID uuid.UUID) (agents.Presence, error) {
	for _, p := range d.people {
		if p.agentID == agentID && !p.isAway {
			return agents.Presence{ExtensionNumber: p.phone}, nil
		}
	}
	return agents.Presence{}, nil
}
func (d *floorDesk) BoundExtensionFor(_ context.Context, agentID uuid.UUID) (string, error) {
	for _, p := range d.people {
		if p.agentID == agentID {
			return p.phone, nil
		}
	}
	return "", nil
}
func (d *floorDesk) Roster(context.Context) ([]agents.RosterEntry, error) {
	rows := make([]agents.RosterEntry, len(d.people))
	for i, p := range d.people {
		rows[i] = agents.RosterEntry{AgentID: p.agentID, UserID: p.userID, Username: p.name, Extension: p.phone}
	}
	return rows, nil
}
func (d *floorDesk) Logout(_ context.Context, agentID uuid.UUID) (agents.Presence, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.loggedOut = append(d.loggedOut, agentID)
	return agents.Presence{}, nil
}

// drainLoggedOut returns who was signed out since the last call.
func (d *floorDesk) drainLoggedOut() []uuid.UUID {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := d.loggedOut
	d.loggedOut = nil
	return out
}

func (*floorDesk) AgentByCallcenterName(context.Context, string) (uuid.UUID, bool) {
	return uuid.Nil, false
}
func (*floorDesk) BenchForNoAnswer(context.Context, uuid.UUID)                         {}
func (*floorDesk) SetOnCall(context.Context, uuid.UUID, bool, uuid.UUID, string)       {}
func (*floorDesk) BeginAfterCallWork(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) {}

// floorDialer records the phones agent calls are placed from.
type floorDialer struct {
	stubOutbound
	from []string
}

func (d *floorDialer) Dial(_ context.Context, req outbound.AgentDialRequest) (uuid.UUID, error) {
	d.from = append(d.from, req.AgentExtension)
	return uuid.Must(uuid.NewV7()), nil
}

// floorAudio is the object store: every recording is the same second of it.
type floorAudio struct{}

type audioFile struct{ *bytes.Reader }

func (audioFile) Close() error { return nil }

func (floorAudio) Open(context.Context, string) (io.ReadSeekCloser, int64, error) {
	data := []byte("RIFF-synthetic")
	return audioFile{bytes.NewReader(data)}, int64(len(data)), nil
}

// floorQueues resolves the switch's queue names.
type floorQueues struct{ st *store.Store }

func (q floorQueues) Queues(ctx context.Context) ([]telephony.QueueSummary, error) {
	rows, err := q.st.Catalog().ListQueues(ctx)
	out := make([]telephony.QueueSummary, len(rows))
	for i, row := range rows {
		out[i] = telephony.QueueSummary{ID: row.ID, Name: row.Name, DisplayName: row.DisplayName}
	}
	return out, err
}
func (q floorQueues) QueueByName(ctx context.Context, name string) (telephony.QueueSummary, bool) {
	rows, _ := q.Queues(ctx)
	i := slices.IndexFunc(rows, func(row telephony.QueueSummary) bool { return row.Name == name })
	if i < 0 {
		return telephony.QueueSummary{}, false
	}
	return rows[i], true
}
func (q floorQueues) QueueIDByName(ctx context.Context, name string) (uuid.UUID, bool) {
	row, ok := q.QueueByName(ctx, name)
	return row.ID, ok
}

func newFloor(t *testing.T) *floor {
	t.Helper()
	w := &floor{t: t, sw: &lockedSwitch{}, desk: &floorDesk{}, out: &floorDialer{},
		ids: map[string]uuid.UUID{}, flowID: uuid.Must(uuid.NewV7()),
		at: time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)}
	var reg *telephony.Registry
	w.fixture = newFixtureWithStore(t, func(st *store.Store, d *Deps) {
		w.hub = d.Hub
		w.pub = &keepingHub{Hub: d.Hub}
		queues := floorQueues{st}
		reg = telephony.NewRegistry(w.pub)
		w.coord = telephony.NewCoordinator(reg, telephony.NewAdapter(w.sw, "aicc.test"), w.desk, w.pub)
		w.coord.AttachQueues(queues)
		w.coord.AttachCDR(telephony.NewCDRAssembler(st.Ledger(), queues, nil, slog.Default()))
		d.Calls = w.coord
		d.Agents = w.desk
		d.Outbound = w.out
		d.Recordings = floorAudio{}
		d.PostCall = fakeTranscriber{run: store.CallTranscription{Status: store.TranscriptionPending}}
		d.Catalog = catalog.NewService(st.Catalog(), nil, st.Catalog())
	})
	t.Cleanup(reg.Shutdown)
	w.admin = w.seedAdmin()

	w.q1 = w.queue("after-sales", "7101", "售后支持 After-sales")
	w.q2 = w.queue("billing", "7102", "账单咨询 Billing")
	for i, p := range []struct {
		name, display string
		role          auth.Role
		queues        []uuid.UUID
	}{
		{"A1", "陈晓 Chen Xiao", auth.RoleAgent, []uuid.UUID{w.q1}},
		{"A2", "李娜 Li Na", auth.RoleAgent, []uuid.UUID{w.q1}},
		{"A3", "Maria Lopez", auth.RoleAgent, []uuid.UUID{w.q2}},
		{"A4", "周凯 Kai Zhou", auth.RoleAgent, []uuid.UUID{w.q1, w.q2}},
		{"A5", "Tom Reed", auth.RoleAgent, nil},
		{"S1", "王主管 Supervisor Wang", auth.RoleSupervisor, []uuid.UUID{w.q1}},
		{"S2", "Supervisor Hall", auth.RoleSupervisor, []uuid.UUID{w.q2}},
		{"S3", "赵主管 Supervisor Zhao", auth.RoleSupervisor, []uuid.UUID{w.q1, w.q2}},
		{"S4", "Supervisor Unstaffed", auth.RoleSupervisor, nil},
	} {
		cookie, acct := w.accountAndSession(strings.ToLower(p.name), p.role, 1100+10*i)
		person := floorPerson{name: p.name, isAway: p.name == "S4", cookie: cookie, userID: acct.UserID, agentID: *acct.AgentID}
		if err := w.st.Pool.QueryRow(context.Background(),
			`SELECT e.number FROM extensions e JOIN agents a ON a.default_extension_id = e.id WHERE a.id = $1`,
			person.agentID).Scan(&person.phone); err != nil {
			t.Fatalf("read %s's phone: %v", p.name, err)
		}
		w.exec(`UPDATE users SET display_name = $2 WHERE id = $1`, acct.UserID, p.display)
		for _, q := range p.queues {
			w.staff(q, person.agentID)
		}
		w.desk.people = append(w.desk.people, person)
	}
	// S5 is a supervisor with no agent, which an account whose agent was
	// removed is.
	cookie, acct := w.accountAndSession("s5", auth.RoleSupervisor, 1190)
	w.exec(`DELETE FROM agents WHERE id = $1`, *acct.AgentID)
	w.desk.people = append(w.desk.people, floorPerson{name: "S5", cookie: cookie, userID: acct.UserID, phone: "-"})
	return w
}

func (w *floor) queue(name, ext, display string) uuid.UUID {
	id := uuid.Must(uuid.NewV7())
	w.exec(`INSERT INTO queues (id, name, ext_number, display_name) VALUES ($1, $2, $3, $4)`, id, name, ext, display)
	return id
}

// staff puts an agent on a queue the way another process would: in the
// database, with nobody told.
func (w *floor) staff(queueID, agentID uuid.UUID) {
	w.exec(`INSERT INTO queue_agents (queue_id, agent_id) VALUES ($1, $2)`, queueID, agentID)
}

func (w *floor) person(name string) floorPerson {
	i := slices.IndexFunc(w.desk.people, func(p floorPerson) bool { return p.name == name })
	if i < 0 {
		w.t.Fatalf("nobody called %s", name)
	}
	return w.desk.people[i]
}

// in is the floor as seen from a subtest (fixture.in).
func (w *floor) in(t *testing.T) *floor {
	g := *w
	g.t, g.fixture = t, w.fixture.in(t)
	return &g
}

// callName is the name of a call id, for a failure a person can read.
func (w *floor) callName(id string) string {
	for name, known := range w.ids {
		if known.String() == id {
			return name
		}
	}
	return id
}

// ---------------------------------------------------------------------------
// The switch, saying what happens.
// ---------------------------------------------------------------------------

func (w *floor) say(ev telephony.SwitchEvent) {
	w.at = w.at.Add(time.Second)
	ev.OccurredAt = w.at
	w.coord.Handle(context.Background(), ev)
}

func (w *floor) caller(call string) string { return w.ids[call].String() + "-caller" }

// begins opens a call with its first leg.
func (w *floor) begins(call string, ev telephony.SwitchEvent, vars map[string]string) string {
	w.settle()
	id := uuid.Must(uuid.NewV7())
	w.ids[call] = id
	ev.Kind, ev.ChannelID = telephony.KindChannelCreate, w.caller(call)
	all := map[string]string{"aicc_call_id": id.String()}
	for k, v := range vars {
		all[k] = v
	}
	ev.Raw = eslWithVars(all)
	w.say(ev)
	return ev.ChannelID
}

func (w *floor) answers(channel string) {
	w.say(telephony.SwitchEvent{Kind: telephony.KindChannelAnswer, ChannelID: channel})
}

func (w *floor) hangsUp(channel string, bot telephony.BotShare) {
	w.say(telephony.SwitchEvent{Kind: telephony.KindChannelHangup, ChannelID: channel,
		HangupCause: "NORMAL_CLEARING", BilledSec: 10, Bot: bot})
}

// dialsIn is a caller reaching the switch from outside.
func (w *floor) dialsIn(call, from string) string {
	ch := w.begins(call, telephony.SwitchEvent{Direction: telephony.DirectionInbound, Context: "public",
		ANI: from, DestinationNumber: "95001", CallTypeHint: "INBOUND"}, nil)
	w.answers(ch)
	return ch
}

// joins puts a caller in a queue.
func (w *floor) joins(ch, queue string) {
	w.queueEvents++
	w.say(telephony.SwitchEvent{Kind: telephony.KindQueueMemberJoined, ChannelID: ch, MemberChannelID: ch,
		Queue: queue, JoinedAt: w.at})
}

func (w *floor) leaves(ch, queue, cause string) {
	w.queueEvents++
	w.say(telephony.SwitchEvent{Kind: telephony.KindQueueMemberLeft, ChannelID: ch, MemberChannelID: ch,
		Queue: queue, Cause: cause, JoinedAt: w.at.Add(-time.Second), LeftAt: w.at})
}

// isAnsweredBy rings a person's phone with the caller, who picks up.
func (w *floor) isAnsweredBy(ch, name string) string {
	leg := ch + "-" + name
	w.say(telephony.SwitchEvent{Kind: telephony.KindChannelCreate, ChannelID: leg, MemberChannelID: ch,
		Direction: telephony.DirectionOutbound, DestinationNumber: w.person(name).phone,
		Raw: eslWithVars(map[string]string{"dialed_user": w.person(name).phone})})
	w.answers(leg)
	w.say(telephony.SwitchEvent{Kind: telephony.KindChannelBridge, ChannelID: leg, OtherChannelID: ch})
	return leg
}

// isServedBy is isAnsweredBy for a caller in a queue, which lets go of them.
func (w *floor) isServedBy(ch, queue, name string) {
	w.isAnsweredBy(ch, name)
	w.queueEvents++
	w.say(telephony.SwitchEvent{Kind: telephony.KindQueueBridgeStart, ChannelID: ch, MemberChannelID: ch,
		Queue: queue, JoinedAt: w.at})
}

// dialsOut is a phone of the floor's placing a call.
func (w *floor) dialsOut(call, phone, to, callType string) string {
	ch := w.begins(call, telephony.SwitchEvent{Direction: telephony.DirectionInbound, Context: "aicc",
		ANI: phone, DestinationNumber: to, CallTypeHint: callType}, map[string]string{"aicc_extension": phone})
	answer := telephony.SwitchEvent{Kind: telephony.KindChannelAnswer, ChannelID: ch,
		Direction: telephony.DirectionInbound, Raw: eslWithVars(map[string]string{"aicc_extension": phone})}
	if callType == "OUTBOUND" {
		answer.LegDID = "95001" // the number the call goes out from (aicc_outbound.lua)
	}
	w.say(answer)
	return ch
}

// reaches is the carrier leg of a call a phone placed.
func (w *floor) reaches(ch, number string) string {
	leg := ch + "-far"
	w.say(telephony.SwitchEvent{Kind: telephony.KindChannelCreate, ChannelID: leg, ParentChannelID: ch,
		Direction: telephony.DirectionOutbound, DestinationNumber: number, Raw: eslWithVars(nil)})
	w.answers(leg)
	w.say(telephony.SwitchEvent{Kind: telephony.KindChannelBridge, ChannelID: leg, OtherChannelID: ch})
	return leg
}

// dialsTheBot is a caller on a number the bot answers. As on a real switch,
// the channel's first event does not say so yet: the dialplan stamps the DID
// before it answers.
func (w *floor) dialsTheBot(call, from string) (caller, bot string) {
	const did = "95001"
	caller = w.begins(call, telephony.SwitchEvent{Direction: telephony.DirectionInbound, Context: "public",
		ANI: from, DestinationNumber: did, CallTypeHint: "INBOUND"}, nil)
	w.say(telephony.SwitchEvent{Kind: telephony.KindChannelAnswer, ChannelID: caller,
		Direction: telephony.DirectionInbound, LegDID: did, Raw: eslWithVars(map[string]string{"aicc_did": did})})
	bot = caller + "-bot"
	w.say(telephony.SwitchEvent{Kind: telephony.KindChannelCreate, ChannelID: bot, ParentChannelID: caller,
		Direction: telephony.DirectionOutbound, ANI: from, DestinationNumber: did, LegDID: did,
		Raw: eslWithVars(map[string]string{"aicc_did": did})})
	w.answers(bot)
	w.say(telephony.SwitchEvent{Kind: telephony.KindChannelBridge, ChannelID: caller, OtherChannelID: bot})
	return caller, bot
}

// listen opens a stream the floor waits for between calls: a subscriber may lag
// only so far before the hub drops it, and this one must miss nothing.
func (w *floor) listen(as call) *httpStream {
	w.t.Helper()
	before := w.hub.SubscriberCount()
	s := openHTTPStream(w.t, w.server.URL, as)
	waitForSubscribers(w.t, w.hub, before+1)
	w.streams = append(w.streams, s)
	return s
}

// resume is listen for a client that last received the event before seq.
func (w *floor) resume(as call, seq int64) *httpStream {
	w.t.Helper()
	before := w.hub.SubscriberCount()
	s := openHTTPStreamAfter(w.t, w.server.URL, as, strconv.FormatInt(seq-1, 10))
	waitForSubscribers(w.t, w.hub, before+1)
	return s
}

// settle waits until every listener has received what was published so far.
func (w *floor) settle() {
	w.t.Helper()
	w.steps++
	marker := fmt.Sprintf("step-%d.", w.steps)
	publishMarker(w.hub, marker)
	for _, s := range w.streams {
		w.await(s, marker)
	}
}

// await is waitLine for a stream with a lot to say, such as a replay: it gives
// up when nothing has arrived for a while, not when the marker is far behind.
func (w *floor) await(s *httpStream, marker string) {
	w.t.Helper()
	for {
		select {
		case line, ok := <-s.lines:
			if !ok {
				w.t.Fatalf("stream closed before %q", marker)
			}
			if strings.Contains(line, marker) {
				return
			}
		case <-time.After(5 * time.Second):
			w.t.Fatalf("nothing on the stream for 5 s before %q", marker)
		}
	}
}

// callsBegin puts every call on the floor, and leaves it there.
func (w *floor) callsBegin() {
	w.isServedBy(w.queued(callQ1, "13800000001", "after-sales"), "after-sales", "A1")
	w.isServedBy(w.queued(callQ2, "13800000002", "billing"), "billing", "A3")

	crossed := w.queued(callCrossed, "13800000003", "after-sales")
	w.leaves(crossed, "after-sales", "Terminated")
	w.joins(crossed, "billing")
	w.isServedBy(crossed, "billing", "A3")

	w.reaches(w.dialsOut(callOutbound, w.person("A2").phone, "13800000004", "OUTBOUND"), "13800000004")
	w.isAnsweredBy(w.dialsOut(callInternal, w.person("A1").phone, w.person("A3").phone, "INTERNAL"), "A3")
	w.queued(callAbandoned, "13800000006", "after-sales")

	w.dialsTheBot(callBot, "13800000007")
	caller, bot := w.dialsTheBot(callBotToQ2, "13800000008")
	w.hangsUp(bot, telephony.BotShare{Sec: 5, FlowID: &w.flowID, DID: "95001", Queue: "billing",
		IsStamped: true, IsSessionStarted: true})
	w.joins(caller, "billing")

	w.begins(callCampaign, telephony.SwitchEvent{Direction: telephony.DirectionOutbound, ANI: "95001",
		DestinationNumber: "13800000009", LegDID: "95001", CallTypeHint: "OUTBOUND", PlacedBy: telephony.PlacedByDialAI},
		map[string]string{"aicc_did": "95001"})

	w.reaches(w.dialsOut(callNobodysPhone, unstaffedPhone, "13800000010", "OUTBOUND"), "13800000010")

	placer := w.dialsOut(callHandedOn, w.person("A2").phone, "13800000011", "OUTBOUND")
	far := w.reaches(placer, "13800000011")
	w.hangsUp(placer, telephony.BotShare{})
	w.isAnsweredBy(far, "A3")

	w.isServedBy(w.queued(callQ2ByA4, "13800000012", "billing"), "billing", "A4")
}

func (w *floor) queued(call, from, queue string) string {
	ch := w.dialsIn(call, from)
	w.joins(ch, queue)
	return ch
}

// callsEnd hangs up every leg, waits for the ledger and each call's CALL_CDR,
// and gives each call what a finished call has: a recording, a transcript line
// and a transcription.
func (w *floor) callsEnd() {
	w.t.Helper()
	ctx := context.Background()
	w.leaves(w.caller(callAbandoned), "after-sales", "Cancel")
	w.leaves(w.caller(callBotToQ2), "billing", "Cancel")
	for _, name := range everyCall {
		w.settle()
		for _, snap := range w.coord.AllCalls() {
			if snap.CallID != w.ids[name] {
				continue
			}
			for _, p := range snap.Parties {
				if p.IsActive() {
					share := telephony.BotShare{}
					if p.IsBotLeg {
						share = telephony.BotShare{FlowID: &w.flowID, DID: "95001", IsSessionStarted: true}
					}
					w.hangsUp(p.ChannelID, share)
				}
			}
		}
	}
	// The bot writes the row of the call it kept.
	if err := w.st.Ledger().InsertCDR(ctx, store.CDR{CallID: w.ids[callBot], CallType: "INBOUND",
		StartedAt: w.at.Add(-20 * time.Second), EndedAt: w.at, FromNumber: "13800000007", ToNumber: "95001",
		DID: "95001", FlowID: &w.flowID, BotSec: 12, TotalSec: 20, BillSec: 10, Status: "ANSWERED"}); err != nil {
		w.t.Fatalf("write the bot's row: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		var rows, moves int
		if err := w.st.Pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM cdrs), (SELECT count(*) FROM queue_events)`).
			Scan(&rows, &moves); err != nil {
			w.t.Fatal(err)
		}
		// CALL_CDR follows the row, so the last of them comes after it (#1063).
		told := w.pub.count(events.TypeCallCDR)
		if rows == len(everyCall) && moves == w.queueEvents && told == len(everyCall) {
			break
		}
		if time.Now().After(deadline) {
			w.t.Fatalf("the ledger holds %d calls and %d queue events, and %d CALL_CDR were sent; want %d, %d and %d",
				rows, moves, told, len(everyCall), w.queueEvents, len(everyCall))
		}
		time.Sleep(10 * time.Millisecond)
	}
	w.exec(`UPDATE cdrs SET campaign_id = gen_random_uuid() WHERE call_id = $1`, w.ids[callCampaign])
	for _, name := range everyCall {
		id := w.ids[name]
		rec, err := w.st.Ledger().InsertRecording(ctx, store.Recording{CallID: id, Backend: "FS",
			ObjectKey: id.String() + ".wav", SizeBytes: 16, DurationSec: 1, Format: "WAV"})
		if err != nil {
			w.t.Fatalf("recording: %v", err)
		}
		if err := w.st.Ledger().InsertTranscriptLine(ctx, id, store.TranscriptLine{Seq: 1, OccurredAt: w.at,
			Speaker: "CUSTOMER", Kind: "TEXT", Content: map[string]any{"text": "你好"}, Language: "zh", Source: "MODEL"}); err != nil {
			w.t.Fatalf("transcript: %v", err)
		}
		if _, err := w.st.Ledger().EnqueueTranscription(ctx, id, rec.ID, 1); err != nil {
			w.t.Fatalf("transcription: %v", err)
		}
	}
}

func (w *floor) recordingOf(name string) string {
	var id uuid.UUID
	if err := w.st.Pool.QueryRow(context.Background(), `SELECT id FROM recordings WHERE call_id = $1`,
		w.ids[name]).Scan(&id); err != nil {
		w.t.Fatalf("recording of %s: %v", name, err)
	}
	return id.String()
}

// ---------------------------------------------------------------------------
// What a subject is told.
// ---------------------------------------------------------------------------

// named lists the calls of a page by name, in the floor's order.
func (w *floor) named(got reply) []string {
	w.t.Helper()
	var page struct {
		Items []struct {
			CallID string `json:"callId"`
		} `json:"items"`
	}
	if err := json.Unmarshal(got.body, &page); err != nil || got.status != http.StatusOK {
		w.t.Fatalf("status %d (%s): %.300s", got.status, got.code, got.body)
	}
	out := []string{}
	for _, item := range page.Items {
		out = append(out, w.callName(item.CallID))
	}
	return inFloorOrder(out)
}

func inFloorOrder(names []string) []string {
	slices.SortFunc(names, func(a, b string) int {
		return slices.Index(everyCall, a) - slices.Index(everyCall, b)
	})
	return names
}

// told is one event as a subscriber received it.
type told struct {
	Seq      int64          `json:"seq"`
	Type     events.Type    `json:"type"`
	CallID   string         `json:"callId"`
	PartyID  string         `json:"partyId"`
	AgentID  string         `json:"agentId"`
	QueueID  string         `json:"queueId"`
	Payload  map[string]any `json:"payload"`
	callName string
}

// heard is every event a listener has received.
func (w *floor) heard(s *httpStream) []told {
	w.t.Helper()
	w.settle()
	var out []told
	for _, line := range strings.Split(s.transcript(), "\n") {
		raw, ok := strings.CutPrefix(line, "data:")
		if !ok {
			continue
		}
		var ev told
		if err := json.Unmarshal([]byte(raw), &ev); err != nil {
			w.t.Fatalf("event %q: %v", raw, err)
		}
		if ev.Type == "" || ev.Type == events.TypeSystemLink {
			continue
		}
		if ev.CallID != "" {
			ev.callName = w.callName(ev.CallID)
		}
		out = append(out, ev)
	}
	return out
}

// ids names the events for a comparison whose failure can be read.
func ids(evs []told) []string {
	out := make([]string, len(evs))
	for i, ev := range evs {
		out[i] = fmt.Sprintf("%d %s %s", ev.Seq, ev.Type, ev.callName)
	}
	return out
}

// readsOf is every read of one finished call, and the status a subject that
// may see it gets.
func (w *floor) readsOf(name string) map[string]int {
	w.t.Helper()
	id, rec := w.ids[name].String(), w.recordingOf(name)
	return map[string]int{
		"/cdrs/" + id:                     http.StatusOK,
		"/calls/" + id + "/queue-events":  http.StatusOK,
		"/calls/" + id + "/recordings":    http.StatusOK,
		"/recordings/" + rec + "/audio":   http.StatusOK,
		"/calls/" + id + "/transcript":    http.StatusOK,
		"/calls/" + id + "/transcription": http.StatusOK,
		"/calls/" + id + "/reviews":       http.StatusOK,
	}
}

func rosterNames(t *testing.T, got reply) []string {
	t.Helper()
	var page struct {
		Items []struct {
			Username string `json:"username"`
		} `json:"items"`
	}
	if err := json.Unmarshal(got.body, &page); err != nil || got.status != http.StatusOK {
		t.Fatalf("roster: status %d (%s): %.300s", got.status, got.code, got.body)
	}
	out := []string{}
	for _, row := range page.Items {
		out = append(out, row.Username)
	}
	slices.Sort(out)
	return out
}
