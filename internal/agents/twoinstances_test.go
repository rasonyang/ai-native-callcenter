// SPDX-License-Identifier: Apache-2.0

package agents_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/rasonyang/ai-native-callcenter/internal/agents"
	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/esl"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
	"github.com/rasonyang/ai-native-callcenter/internal/testdb"
)

// Two application instances on one database (#983): two agents.Service, each
// with its own connection pool, its own switch and its own event stream, the
// way two processes have them. Needs AICC_TEST_DATABASE_URL.

// instance is one application process as these tests need it.
type instance struct {
	name  string
	svc   *agents.Service
	store *heldStore
	sw    *switchStub
	pub   *stream
}

// floor is the shared database and the two instances on it.
type floor struct {
	db       *pgxpool.Pool
	one, two *instance
}

// creating lets one test at a time create and migrate its database: a scratch
// database is named after the clock, and goose keeps its settings in package
// variables.
var creating sync.Mutex

func newFloor(t *testing.T) *floor {
	t.Helper()
	ctx := context.Background()
	creating.Lock()
	defer creating.Unlock()
	dsn := testdb.ScratchDSN(t, "twoinst")
	open := func() *store.Store {
		st, err := store.Open(ctx, dsn, 6)
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		t.Cleanup(st.Close)
		return st
	}
	first, second := open(), open()
	if err := first.Migrate(ctx, nil, nil); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return &floor{db: first.Pool, one: newInstance("instance 1", first), two: newInstance("instance 2", second)}
}

func newInstance(name string, st *store.Store) *instance {
	i := &instance{name: name, store: &heldStore{AgentStore: st.Agents()}, sw: &switchStub{}, pub: &stream{}}
	i.svc = agents.NewService(i.store, i.sw, i.pub)
	return i
}

func (f *floor) both() []*instance { return []*instance{f.one, f.two} }

func (f *floor) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := f.db.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func (f *floor) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := f.db.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}

// agent seeds an account and its agent identity, bound to extension when one
// is given.
func (f *floor) agent(t *testing.T, username, extension string) uuid.UUID {
	t.Helper()
	userID, agentID := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	f.exec(t, `INSERT INTO users (id, username, password_hash, display_name, role)
	           VALUES ($1, $2, 'x', $3, 'AGENT')`, userID, username, strings.ToUpper(username))
	var extID *uuid.UUID
	if extension != "" {
		id := uuid.Must(uuid.NewV7())
		extID = &id
		f.exec(t, `INSERT INTO extensions (id, number, password) VALUES ($1, $2, 'x')`, id, extension)
	}
	f.exec(t, `INSERT INTO agents (id, user_id, callcenter_name, default_extension_id)
	           VALUES ($1, $2, $3, $4)`, agentID, userID, "agent-"+username, extID)
	return agentID
}

// waitBlocked returns once a statement on this database waits for a lock
// another transaction holds.
func (f *floor) waitBlocked(t *testing.T, done <-chan error) (isBlocked bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("the change that should wait or finish failed: %v", err)
			}
			return false
		default:
		}
		if f.count(t, `SELECT count(*) FROM pg_stat_activity
		               WHERE datname = current_database() AND wait_event_type = 'Lock'`) > 0 {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the other instance's change neither finished nor waited")
	return false
}

// switchStub is one instance's switch: up, and remembering what it was told.
type switchStub struct {
	mu       sync.Mutex
	statuses []string // "name status", in order
	onStatus func(name, status string)
}

func (s *switchStub) SetCallcenterAgentStatus(name, status string) error {
	s.mu.Lock()
	s.statuses = append(s.statuses, name+" "+status)
	hook := s.onStatus
	s.mu.Unlock()
	if hook != nil {
		hook(name, status)
	}
	return nil
}

// statusOf is the last status the switch was given for an agent.
func (s *switchStub) statusOf(name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, line := range slices.Backward(s.statuses) {
		if status, ok := strings.CutPrefix(line, name+" "); ok {
			return status
		}
	}
	return ""
}

func (s *switchStub) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statuses = nil
}

func (*switchStub) AddCallcenterAgent(string) error                      { return nil }
func (*switchStub) DeleteCallcenterAgent(string) error                   { return nil }
func (*switchStub) DeleteCallcenterTier(string, string) error            { return nil }
func (*switchStub) CallcenterTiers() (map[string][]string, error)        { return nil, nil }
func (*switchStub) CallcenterAgents() ([]string, error)                  { return nil, nil }
func (*switchStub) SetCallcenterAgentContact(string, string, bool) error { return nil }
func (*switchStub) SetCallcenterAgentWrapUp(string, int) error           { return nil }
func (*switchStub) SetCallcenterAgentMaxNoAnswer(string, int) error      { return nil }
func (*switchStub) SetCallcenterAgentNoAnswerDelay(string, int) error    { return nil }
func (*switchStub) SetCallcenterAgentRejectDelay(string, int) error      { return nil }
func (*switchStub) SetCallcenterAgentBusyDelay(string, int) error        { return nil }
func (*switchStub) ClearCallcenterAgentHoldOff(string) error             { return nil }
func (*switchStub) IsUp() bool                                           { return true }

// stream records one instance's events with who they were addressed to.
type stream struct {
	mu   sync.Mutex
	sent []sent
}

type sent struct {
	ev    events.Event
	scope events.Scope
}

func (s *stream) Publish(_ context.Context, ev events.Event, scope events.Scope) events.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, sent{ev, scope})
	return ev
}

func (s *stream) all() []sent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.sent)
}

func (s *stream) countOf(typ events.Type) int {
	n := 0
	for _, e := range s.all() {
		if e.ev.Type == typ {
			n++
		}
	}
	return n
}

// The roster of the issue: 60 agents across 8 queues, in every state, with
// changes and registrations served by either instance.
func TestTwoInstancesShowTheSameRoster(t *testing.T) {
	t.Parallel()
	f := newFloor(t)
	ctx := t.Context()

	reasons := []agents.Reason{agents.ReasonBreak, agents.ReasonLunch, agents.ReasonTraining,
		agents.ReasonSystem, agents.ReasonSupervisor}
	queues := make([]uuid.UUID, 8)
	for i := range queues {
		queues[i] = uuid.Must(uuid.NewV7())
		f.exec(t, `INSERT INTO queues (id, name, ext_number, display_name) VALUES ($1, $2, $3, $2)`,
			queues[i], fmt.Sprintf("queue-%d", i), fmt.Sprint(7001+i))
	}
	want := map[uuid.UUID][2]string{} // state, reason
	for n := range 60 {
		by, other := f.one, f.two
		if n%2 == 1 {
			by, other = f.two, f.one
		}
		extension := fmt.Sprint(1001 + n)
		if n == 59 {
			extension = ""
		}
		id := f.agent(t, fmt.Sprintf("a%02d", n), extension)
		f.exec(t, `INSERT INTO queue_agents (queue_id, agent_id) VALUES ($1, $2)`, queues[n%8], id)
		must := func(_ agents.Presence, err error) {
			t.Helper()
			if err != nil {
				t.Fatalf("agent %d: %v", n, err)
			}
		}
		state, reason := agents.StateLoggedOut, agents.Reason("")
		switch {
		case n == 59: // no extension: cannot sign in
		case n == 58: // suspended
			f.exec(t, `UPDATE users SET status = $2 WHERE username = $1`, "a58", auth.StatusSuspended)
		case n%6 == 0: // signed out, their phone registered
			other.svc.ObserveDevice(ctx, extension, agents.SignalRegistered)
		case n%6 == 1:
			by.svc.ObserveDevice(ctx, extension, agents.SignalRegistered)
			must(other.svc.Login(ctx, id))
			must(by.svc.Ready(ctx, id))
			state = agents.StateReady
		case n%6 == 2:
			must(by.svc.Login(ctx, id))
			must(other.svc.StartWrapUp(ctx, id, uuid.Must(uuid.NewV7())))
			state, reason = agents.StateNotReady, agents.ReasonAfterCallWork
		case n%6 == 3: // signed in and nothing since
			must(by.svc.Login(ctx, id))
			state, reason = agents.StateNotReady, agents.ReasonLogin
		case n%6 == 4: // the phone went away under a READY agent
			by.svc.ObserveDevice(ctx, extension, agents.SignalRegistered)
			must(by.svc.Login(ctx, id))
			must(other.svc.Ready(ctx, id))
			other.svc.ObserveDevice(ctx, extension, agents.SignalUnregistered)
			state, reason = agents.StateNotReady, agents.ReasonDeviceLost
		default:
			must(by.svc.Login(ctx, id))
			reason = reasons[n/6%len(reasons)]
			must(other.svc.NotReady(ctx, id, reason))
			state = agents.StateNotReady
		}
		want[id] = [2]string{string(state), string(reason)}
	}

	var rosters [2][]agents.RosterEntry
	for i, inst := range f.both() {
		rows, err := inst.svc.Roster(ctx)
		if err != nil {
			t.Fatalf("%s: Roster() error = %v", inst.name, err)
		}
		if len(rows) != 60 {
			t.Fatalf("%s: roster has %d rows, want 60", inst.name, len(rows))
		}
		for _, row := range rows {
			if got := [2]string{string(row.State), string(row.Reason)}; got != want[row.AgentID] {
				t.Errorf("%s: %s is %v, want %v", inst.name, row.Username, got, want[row.AgentID])
			}
		}
		rosters[i] = rows
	}
	for i := range rosters[0] {
		// Nobody is on a call, so every field is compared, the two that belong
		// to the instance carrying the call included.
		if a, b := fmt.Sprintf("%+v", flat(rosters[0][i])), fmt.Sprintf("%+v", flat(rosters[1][i])); a != b {
			t.Errorf("the rosters differ on row %d:\n instance 1: %s\n instance 2: %s", i, a, b)
		}
	}
}

// flat is a roster row with its pointers replaced by what they point at.
func flat(r agents.RosterEntry) map[string]any {
	id := func(v *uuid.UUID) string {
		if v == nil {
			return ""
		}
		return v.String()
	}
	out := map[string]any{
		"wrapUpCallId": id(r.WrapUpCallID), "currentCallId": id(r.CurrentCallID), "defaultExtensionId": id(r.DefaultExtensionID),
		"enteredAt": r.EnteredAt.UTC().Format(time.RFC3339Nano),
	}
	r.WrapUpCallID, r.CurrentCallID, r.DefaultExtensionID, r.EnteredAt = nil, nil, nil, time.Time{}
	out["rest"] = r
	return out
}

// Each change is served by the other instance than the one before, and both
// give the same answer after each.
func TestAChangeThroughOneInstanceIsReadOnTheOther(t *testing.T) {
	t.Parallel()
	f := newFloor(t)
	ctx := t.Context()
	id := f.agent(t, "wei", "1001")
	f.two.svc.ObserveDevice(ctx, "1001", agents.SignalRegistered)

	steps := []struct {
		name   string
		change func() (agents.Presence, error)
		state  agents.State
		reason agents.Reason
		ext    string
	}{
		{"sign-in through 1", func() (agents.Presence, error) { return f.one.svc.Login(ctx, id) },
			agents.StateNotReady, agents.ReasonLogin, "1001"},
		{"NOT_READY through 2", func() (agents.Presence, error) { return f.two.svc.NotReady(ctx, id, agents.ReasonLunch) },
			agents.StateNotReady, agents.ReasonLunch, "1001"},
		{"READY through 1", func() (agents.Presence, error) { return f.one.svc.Ready(ctx, id) },
			agents.StateReady, "", "1001"},
		{"sign-out through 2", func() (agents.Presence, error) { return f.two.svc.Logout(ctx, id) },
			agents.StateLoggedOut, "", ""},
		{"sign-in through 1 again", func() (agents.Presence, error) { return f.one.svc.Login(ctx, id) },
			agents.StateNotReady, agents.ReasonLogin, "1001"},
	}
	for _, step := range steps {
		if _, err := step.change(); err != nil {
			t.Errorf("%s: %v", step.name, err)
			continue
		}
		var enteredAt [2]time.Time
		for i, inst := range f.both() {
			p := presence(t, inst, id)
			if p.CurrentState() != step.state || p.Reason != step.reason || p.ExtensionNumber != step.ext {
				t.Errorf("%s: %s says %s(%s) at %q, want %s(%s) at %q", step.name, inst.name,
					p.CurrentState(), p.Reason, p.ExtensionNumber, step.state, step.reason, step.ext)
			}
			rows, err := inst.svc.Roster(ctx)
			if err != nil || len(rows) != 1 {
				t.Fatalf("%s: roster = %d rows, %v", inst.name, len(rows), err)
			}
			if rows[0].State != step.state || rows[0].Reason != step.reason || rows[0].Extension != step.ext {
				t.Errorf("%s: %s's roster says %s(%s) at %q", step.name, inst.name,
					rows[0].State, rows[0].Reason, rows[0].Extension)
			}
			if !rows[0].EnteredAt.Equal(p.EnteredAt) {
				t.Errorf("%s: %s entered at %s by the roster and %s by the presence", step.name, inst.name,
					rows[0].EnteredAt, p.EnteredAt)
			}
			enteredAt[i] = p.EnteredAt
		}
		if !enteredAt[0].Equal(enteredAt[1]) {
			t.Errorf("%s: enteredAt is %s on instance 1 and %s on instance 2", step.name, enteredAt[0], enteredAt[1])
		}
	}
}

// Instance 1 signs the agent out while instance 2 sets them READY. Whichever
// was decided first, the agent ends signed out, as on one instance.
func TestASignOutIsNotUndoneByAReadyDecidedOnTheOtherInstance(t *testing.T) {
	t.Parallel()
	signedIn := func(t *testing.T) (*floor, uuid.UUID) {
		f := newFloor(t)
		ctx := t.Context()
		id := f.agent(t, "wei", "1001")
		for _, inst := range f.both() {
			inst.svc.ObserveDevice(ctx, "1001", agents.SignalRegistered)
		}
		if _, err := f.one.svc.Login(ctx, id); err != nil {
			t.Fatal(err)
		}
		if err := f.two.svc.Restore(ctx); err != nil {
			t.Fatal(err)
		}
		return f, id
	}
	signedOutOnBoth := func(t *testing.T, f *floor, id uuid.UUID) {
		t.Helper()
		if n := f.count(t, `SELECT count(*) FROM agent_states WHERE agent_id = $1 AND state = 'LOGGED_OUT'`, id); n != 1 {
			t.Error("the stored state is not LOGGED_OUT")
		}
		for _, inst := range f.both() {
			if p := presence(t, inst, id); !p.IsLoggedOut() {
				t.Errorf("%s says %s(%s), want LOGGED_OUT", inst.name, p.CurrentState(), p.Reason)
			}
		}
	}

	t.Run("READY has read the state when the sign-out arrives", func(t *testing.T) {
		t.Parallel()
		f, id := signedIn(t)
		read, release := f.two.store.holdNextChange()
		readyDone, logoutDone := make(chan error, 1), make(chan error, 1)
		go func() { _, err := f.two.svc.Ready(t.Context(), id); readyDone <- err }()
		<-read
		go func() { _, err := f.one.svc.Logout(t.Context(), id); logoutDone <- err }()
		isBlocked := f.waitBlocked(t, logoutDone)
		close(release)
		if err := <-readyDone; err != nil {
			t.Errorf("Ready() error = %v", err)
		}
		if isBlocked {
			if err := <-logoutDone; err != nil {
				t.Errorf("Logout() error = %v", err)
			}
		}
		signedOutOnBoth(t, f, id)
	})

	t.Run("the sign-out has read the state when READY arrives", func(t *testing.T) {
		t.Parallel()
		f, id := signedIn(t)
		read, release := f.one.store.holdNextChange()
		readyDone, logoutDone := make(chan error, 1), make(chan error, 1)
		go func() { _, err := f.one.svc.Logout(t.Context(), id); logoutDone <- err }()
		<-read
		go func() { _, err := f.two.svc.Ready(t.Context(), id); readyDone <- err }()
		isBlocked := f.waitBlocked(t, readyDone)
		close(release)
		if err := <-logoutDone; err != nil {
			t.Errorf("Logout() error = %v", err)
		}
		if !isBlocked {
			t.Error("READY was accepted while the sign-out was being decided")
		} else if err := <-readyDone; !errors.Is(err, agents.ErrNotLoggedIn) {
			t.Errorf("Ready() after the sign-out error = %v, want ErrNotLoggedIn", err)
		}
		signedOutOnBoth(t, f, id)
	})
}

// Two agents bound to one extension cannot exist by the configuration's own
// constraint, so the constraint is dropped here: what is tested is that the
// sign-in itself admits one of them.
func TestOneOfTwoSignInsAtOneExtensionWins(t *testing.T) {
	t.Parallel()
	f := newFloor(t)
	first, second := f.agent(t, "wei", "1001"), f.agent(t, "ben", "1002")
	f.exec(t, `DROP INDEX uq_agents_default_extension`)
	f.exec(t, `UPDATE agents SET default_extension_id = (SELECT default_extension_id FROM agents WHERE id = $1)
	           WHERE id = $2`, first, second)

	read, release := f.one.store.holdNextChange()
	firstDone, secondDone := make(chan error, 1), make(chan error, 1)
	go func() { _, err := f.one.svc.Login(t.Context(), first); firstDone <- err }()
	<-read
	go func() { _, err := f.two.svc.Login(t.Context(), second); secondDone <- err }()
	isBlocked := f.waitBlocked(t, secondDone)
	close(release)
	if err := <-firstDone; err != nil {
		t.Errorf("the first sign-in: %v", err)
	}
	if !isBlocked {
		t.Error("the second sign-in was accepted while the first was being decided")
	} else if err := <-secondDone; !errors.Is(err, agents.ErrExtensionInUse) {
		t.Errorf("the second sign-in: error = %v, want ErrExtensionInUse", err)
	}
	if n := f.count(t, `SELECT count(*) FROM agent_states WHERE extension_number = '1001' AND state <> 'LOGGED_OUT'`); n != 1 {
		t.Errorf("%d agents are signed in at 1001, want 1", n)
	}
}

// call drives a queue delivery on one instance's switch through the real
// Coordinator.
type call struct {
	coord  *telephony.Coordinator
	callID uuid.UUID
	vars   map[string]string
}

func newCall(t *testing.T, on *instance) *call {
	t.Helper()
	registry := telephony.NewRegistry(on.pub)
	t.Cleanup(registry.Shutdown)
	callID := uuid.Must(uuid.NewV7())
	return &call{coord: telephony.NewCoordinator(registry, nil, on.svc, on.pub), callID: callID,
		vars: map[string]string{"variable_aicc_call_id": callID.String()}}
}

func (c *call) channel(t *testing.T, name, channel, direction string, extra map[string]string) {
	t.Helper()
	headers := map[string]string{
		"Event-Name": name, "Unique-ID": channel, "Call-Direction": direction,
		"Caller-Caller-ID-Number": "13800138000", "Caller-Destination-Number": "95012",
		"Hangup-Cause": "NORMAL_CLEARING", "Caller-Context": "public",
	}
	for k, v := range extra {
		headers[k] = v
	}
	ev, ok := telephony.Normalize(esl.NewEvent(headers, ""))
	if !ok {
		t.Fatalf("%s does not normalize", name)
	}
	c.coord.Handle(t.Context(), ev)
}

// offer is the caller on the line and the agent's phone ringing.
func (c *call) offer(t *testing.T, extension string) {
	t.Helper()
	c.channel(t, "CHANNEL_CREATE", "caller", "inbound", c.vars)
	c.channel(t, "CHANNEL_ANSWER", "caller", "inbound", c.vars)
	c.channel(t, "CHANNEL_CREATE", "agent", "outbound", map[string]string{
		"variable_dialed_user": extension, "variable_cc_member_session_uuid": "caller"})
}

func (c *call) talkAndHangUp(t *testing.T) {
	t.Helper()
	c.channel(t, "CHANNEL_ANSWER", "agent", "outbound", c.vars)
	bridge := map[string]string{"Other-Leg-Unique-ID": "caller"}
	for k, v := range c.vars {
		bridge[k] = v
	}
	c.channel(t, "CHANNEL_BRIDGE", "agent", "outbound", bridge)
	c.channel(t, "CHANNEL_HANGUP_COMPLETE", "agent", "outbound", c.vars)
}

// A queue on switch 2 rings an agent who signed in through instance 1, at an
// extension where instance 2 last knew somebody else.
func TestAQueueLegOnTheOtherInstancesSwitchHasItsAgent(t *testing.T) {
	t.Parallel()
	f := newFloor(t)
	ctx := t.Context()
	before := f.agent(t, "ben", "1001")
	if _, err := f.two.svc.Login(ctx, before); err != nil {
		t.Fatal(err)
	}
	if _, err := f.one.svc.Logout(ctx, before); err != nil {
		t.Errorf("Logout() through instance 1: %v", err)
	}
	id := f.agent(t, "wei", "")
	f.exec(t, `UPDATE agents SET default_extension_id = NULL WHERE id = $1`, before)
	f.exec(t, `UPDATE agents SET default_extension_id = (SELECT id FROM extensions WHERE number = '1001') WHERE id = $1`, id)
	f.one.svc.ObserveDevice(ctx, "1001", agents.SignalRegistered)
	if _, err := f.one.svc.Login(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.one.svc.Ready(ctx, id); err != nil {
		t.Fatal(err)
	}

	c := newCall(t, f.two)
	c.offer(t, "1001")
	rings := 0
	for _, e := range f.two.pub.all() {
		if e.ev.Type != events.TypePartyRinging {
			continue
		}
		rings++
		if len(e.scope.AgentIDs) != 1 || e.scope.AgentIDs[0] != id {
			t.Errorf("PARTY_RINGING addressed to %v, want the agent alone", e.scope.AgentIDs)
		}
	}
	if rings != 1 {
		t.Errorf("%d PARTY_RINGING on instance 2's stream, want 1", rings)
	}
	if p := presence(t, f.two, id); p.Availability() != agents.AvailOnCall ||
		p.CurrentCallID == nil || *p.CurrentCallID != c.callID {
		t.Errorf("instance 2 says %s on call %v, want ON_CALL on %s", p.Availability(), p.CurrentCallID, c.callID)
	}
	if p := presence(t, f.one, id); p.IsOnCall {
		t.Error("instance 1 claims a call it does not carry")
	}

	c.talkAndHangUp(t)
	for _, inst := range f.both() {
		p := presence(t, inst, id)
		if !p.IsInWrapUp() || p.IsOnCall || p.WrapUpCallID == nil || *p.WrapUpCallID != c.callID {
			t.Errorf("%s says %s(%s) for %v, want after-call work for %s", inst.name,
				p.CurrentState(), p.Reason, p.WrapUpCallID, c.callID)
		}
	}
}

// The call of the last wrap-up is answered by either instance, also after the
// agent has moved on, and forgotten at sign-out.
func TestTheLastWrapUpCallIsTheSameOnBothInstances(t *testing.T) {
	t.Parallel()
	f := newFloor(t)
	ctx := t.Context()
	id := f.agent(t, "wei", "1001")
	f.one.svc.ObserveDevice(ctx, "1001", agents.SignalRegistered)
	if _, err := f.one.svc.Login(ctx, id); err != nil {
		t.Fatal(err)
	}
	callID := uuid.Must(uuid.NewV7())
	f.two.svc.BeginAfterCallWork(ctx, id, callID, uuid.Nil)

	check := func(when string, want bool) {
		t.Helper()
		for _, inst := range f.both() {
			got, ok := wrapUpCall(t, inst, id)
			if ok != want || (want && got != callID) {
				t.Errorf("%s: %s answers (%s, %v), want (%s, %v)", when, inst.name, got, ok, callID, want)
			}
		}
	}
	check("in after-call work", true)
	if p, err := f.one.svc.EndWrapUp(ctx, id, callID); err != nil || p.CurrentState() != agents.StateReady {
		t.Errorf("EndWrapUp() through instance 1 = %s, %v, want READY", p.CurrentState(), err)
	}
	check("back in READY", true)
	if _, err := f.two.svc.Logout(ctx, id); err != nil {
		t.Errorf("Logout() through instance 2: %v", err)
	}
	check("signed out", false)
}

// One phone, whose events appear on both switches: both instances agree at
// each step, and the agent is released once.
func TestARegistrationIsOneFactForBothInstances(t *testing.T) {
	t.Parallel()
	f := newFloor(t)
	ctx := t.Context()
	id := f.agent(t, "wei", "1001")

	agree := func(when string, wantRegistered bool) {
		t.Helper()
		for _, inst := range f.both() {
			isRegistered, _, isKnown := device(t, inst, "1001")
			if isRegistered != wantRegistered || !isKnown {
				t.Errorf("%s: %s says registered=%v known=%v, want %v", when, inst.name, isRegistered, isKnown, wantRegistered)
			}
			rows, err := inst.svc.Roster(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if rows[0].IsRegistered != wantRegistered {
				t.Errorf("%s: %s's roster says registered=%v, want %v", when, inst.name, rows[0].IsRegistered, wantRegistered)
			}
		}
	}

	f.one.svc.ObserveDevice(ctx, "1001", agents.SignalRegistered)
	agree("the REGISTER on switch 1", true)
	if _, err := f.two.svc.Login(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.two.svc.Ready(ctx, id); err != nil {
		t.Errorf("READY through instance 2 at a phone switch 1 registered: %v", err)
	}
	f.two.svc.ObserveDevice(ctx, "1001", agents.SignalRegistered)
	agree("the refresh on switch 2", true)

	f.one.svc.ObserveDevice(ctx, "1001", agents.SignalUnregistered)
	agree("the expiry on switch 1", false)
	// Switch 2 gives the same registration up as well.
	f.two.svc.ObserveDevice(ctx, "1001", agents.SignalUnregistered)
	agree("the expiry on switch 2", false)

	for _, inst := range f.both() {
		if p := presence(t, inst, id); p.CurrentState() != agents.StateNotReady || p.Reason != agents.ReasonDeviceLost {
			t.Errorf("%s says %s(%s), want NOT_READY(DEVICE_LOST)", inst.name, p.CurrentState(), p.Reason)
		}
	}
	if n := f.count(t, `SELECT count(*) FROM agent_state_logs WHERE agent_id = $1 AND reason = 'DEVICE_LOST'`, id); n != 1 {
		t.Errorf("%d DEVICE_LOST rows in the log, want 1", n)
	}
	if n := f.one.pub.countOf(events.TypeAgentNotReady) + f.two.pub.countOf(events.TypeAgentNotReady); n != 1 {
		t.Errorf("%d AGENT_NOT_READY on the two streams, want 1", n)
	}
}

// What a switch connect mirrors is what the database holds, not what this
// instance last knew.
func TestASwitchReconnectMirrorsTheStoredStatus(t *testing.T) {
	t.Parallel()
	f := newFloor(t)
	ctx := t.Context()
	id := f.agent(t, "wei", "1001")
	for _, inst := range f.both() {
		inst.svc.ObserveDevice(ctx, "1001", agents.SignalRegistered)
	}
	if _, err := f.one.svc.Login(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := f.two.svc.Restore(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.one.svc.Ready(ctx, id); err != nil {
		t.Fatal(err)
	}
	f.two.sw.reset()
	f.two.svc.SyncSwitch(ctx, nil)
	if got := f.two.sw.statusOf("agent-wei"); got != "Available" {
		t.Errorf("switch 2 was told %q, want the Available instance 1 wrote", got)
	}
}

// Two agents are mirrored to switch 2 and instance 1 changes the second while
// the first is being mirrored: the switch gets the change, not the list the
// pass began with.
func TestAChangeDuringASwitchSyncIsMirrored(t *testing.T) {
	t.Parallel()
	f := newFloor(t)
	ctx := t.Context()
	ids := map[string]uuid.UUID{
		"agent-wei": f.agent(t, "wei", "1001"),
		"agent-ben": f.agent(t, "ben", "1002"),
	}
	f.one.svc.ObserveDevice(ctx, "1001", agents.SignalRegistered)
	f.one.svc.ObserveDevice(ctx, "1002", agents.SignalRegistered)
	for _, id := range ids {
		if _, err := f.one.svc.Login(ctx, id); err != nil {
			t.Fatal(err)
		}
	}

	var changed string
	f.two.sw.onStatus = func(name, _ string) {
		if changed != "" {
			return
		}
		changed = "agent-ben"
		if name == changed {
			changed = "agent-wei"
		}
		if _, err := f.one.svc.Ready(ctx, ids[changed]); err != nil {
			t.Errorf("Ready() through instance 1: %v", err)
		}
	}
	f.two.svc.SyncSwitch(ctx, nil)
	if got := f.two.sw.statusOf(changed); got != "Available" {
		t.Errorf("switch 2 was told %q for %s, want the Available instance 1 wrote meanwhile", got, changed)
	}
}

// The switch echoes the status it is given, and the echo is read against the
// stored presence: what is mirrored is already committed.
func TestAStatusIsStoredBeforeItIsMirrored(t *testing.T) {
	t.Parallel()
	f := newFloor(t)
	ctx := t.Context()
	id := f.agent(t, "wei", "1001")
	f.one.svc.ObserveDevice(ctx, "1001", agents.SignalRegistered)

	stored := func() (state string) {
		if err := f.db.QueryRow(ctx, `SELECT state FROM agent_states WHERE agent_id = $1`, id).Scan(&state); err != nil {
			t.Errorf("read the stored state: %v", err)
		}
		return state
	}
	var want agents.State
	mirrored := 0
	f.one.sw.onStatus = func(_, status string) {
		mirrored++
		if got := stored(); got != string(want) {
			t.Errorf("the switch was told %q while the stored state was %s, want %s", status, got, want)
		}
	}
	for _, step := range []struct {
		change func(context.Context, uuid.UUID) (agents.Presence, error)
		state  agents.State
	}{
		{f.one.svc.Login, agents.StateNotReady},
		{f.one.svc.Ready, agents.StateReady},
		{f.one.svc.Logout, agents.StateLoggedOut},
	} {
		want = step.state
		if _, err := step.change(ctx, id); err != nil {
			t.Fatalf("to %s: %v", step.state, err)
		}
	}
	if mirrored < 3 {
		t.Errorf("the switch was given %d statuses, want one per change", mirrored)
	}
}

// refuse makes the database refuse every write of one table.
func (f *floor) refuse(t *testing.T, table string) {
	t.Helper()
	f.exec(t, `CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS
	           $$ BEGIN RAISE EXCEPTION 'refused by the test'; END $$`)
	f.exec(t, `CREATE TRIGGER refuse BEFORE INSERT OR UPDATE ON `+table+` FOR EACH ROW EXECUTE FUNCTION refuse()`)
}

func TestAChangeTheDatabaseRefusesLeavesEverythingAsItWas(t *testing.T) {
	t.Parallel()
	f := newFloor(t)
	ctx := t.Context()
	id := f.agent(t, "wei", "1001")
	f.one.svc.ObserveDevice(ctx, "1001", agents.SignalRegistered)
	if _, err := f.one.svc.Login(ctx, id); err != nil {
		t.Fatal(err)
	}
	before, events := presence(t, f.one, id), len(f.one.pub.all())
	f.one.sw.reset()
	f.refuse(t, "agent_states")

	if _, err := f.one.svc.Ready(ctx, id); !errors.Is(err, agents.ErrStorage) {
		t.Errorf("Ready() error = %v, want ErrStorage", err)
	}
	if after := presence(t, f.one, id); after.CurrentState() != before.CurrentState() ||
		after.Reason != before.Reason || !after.EnteredAt.Equal(before.EnteredAt) {
		t.Errorf("presence = %+v, want it as it was, %+v", after, before)
	}
	if got := f.one.sw.statusOf("agent-wei"); got != "" {
		t.Errorf("the switch was told %q", got)
	}
	if n := len(f.one.pub.all()); n != events {
		t.Errorf("%d events published", n-events)
	}
	if n := f.count(t, `SELECT count(*) FROM agent_state_logs WHERE agent_id = $1`, id); n != 1 {
		t.Errorf("%d history rows, want the sign-in's alone", n)
	}
}

// History is for reporting: a row of it that cannot be written does not cost
// the agent their change.
func TestAChangeGoesThroughWithoutItsHistoryRow(t *testing.T) {
	t.Parallel()
	f := newFloor(t)
	ctx := t.Context()
	id := f.agent(t, "wei", "1001")
	f.refuse(t, "agent_state_logs")
	if _, err := f.one.svc.Login(ctx, id); err != nil {
		t.Errorf("Login() error = %v", err)
	}
	if p := presence(t, f.two, id); p.CurrentState() != agents.StateNotReady || p.ExtensionNumber != "1001" {
		t.Errorf("instance 2 says %s at %q, want NOT_READY at 1001", p.CurrentState(), p.ExtensionNumber)
	}
}

// A database that stops answering: a leg still rings the agent this instance
// last knew at the phone, a queue's name for them still resolves, and the one
// goroutine that consumes switch events goes on.
func TestALegStillHasItsAgentWhileTheDatabaseIsAway(t *testing.T) {
	t.Parallel()
	f := newFloor(t)
	ctx := t.Context()
	id := f.agent(t, "wei", "1001")
	f.one.svc.ObserveDevice(ctx, "1001", agents.SignalRegistered)
	if _, err := f.one.svc.Login(ctx, id); err != nil {
		t.Fatal(err)
	}
	// Instance 2 knows the agent from its start alone.
	if err := f.two.svc.Restore(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.two.svc.AgentByCallcenterName(ctx, "agent-wei"); !ok {
		t.Fatal("setup: the name does not resolve")
	}

	// Every query on these tables waits until the test ends.
	tx, err := f.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `LOCK TABLE agents, agent_states, extension_devices IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}

	for _, inst := range f.both() {
		consumed := make(chan struct{})
		go func() {
			defer close(consumed)
			newCall(t, inst).offer(t, "1001")
			inst.svc.ObserveDevice(ctx, "1001", agents.SignalUnregistered)
		}()
		select {
		case <-consumed:
		case <-time.After(30 * time.Second):
			t.Fatalf("%s: the switch-event path stopped on the database", inst.name)
		}
		var rung []uuid.UUID
		for _, e := range inst.pub.all() {
			if e.ev.Type == events.TypePartyRinging {
				rung = append(rung, e.scope.AgentIDs...)
			}
		}
		if len(rung) != 1 || rung[0] != id {
			t.Errorf("%s: PARTY_RINGING went to %v, want the agent last known at the phone", inst.name, rung)
		}
	}
	if got, ok := f.two.svc.AgentByCallcenterName(ctx, "agent-wei"); !ok || got != id {
		t.Errorf("AgentByCallcenterName() = %s, %v, want the last answer", got, ok)
	}
}

// An agent's row held by somebody else's change, as by an instance that hangs
// inside one: the goroutine that consumes switch events, which every call waits
// behind, gives up on the agent and goes on. The next event is acted on once
// the row is free.
func TestAHeldAgentDoesNotStopTheSwitchEvents(t *testing.T) {
	t.Parallel()
	f := newFloor(t)
	ctx := t.Context()
	svc := f.one.svc
	refresh := func(_ uuid.UUID, extension string) { svc.ObserveDevice(ctx, extension, agents.SignalRegistered) }
	unregister := func(_ uuid.UUID, extension string) { svc.ObserveDevice(ctx, extension, agents.SignalUnregistered) }
	noAnswer := func(id uuid.UUID, _ string) { svc.BenchForNoAnswer(ctx, id) }
	legEnded := func(id uuid.UUID, _ string) {
		svc.BeginAfterCallWork(ctx, id, uuid.Must(uuid.NewV7()), uuid.Nil)
	}
	cases := []struct {
		name, username, extension string
		isReady                   bool
		event                     func(id uuid.UUID, extension string)
		want                      agents.Reason // once the row is free; empty is READY
	}{
		{"a refresh, NOT_READY", "wei", "1001", false, refresh, agents.ReasonLogin},
		{"a refresh, READY", "maria", "1002", true, refresh, ""},
		{"an unregister, READY", "ben", "1003", true, unregister, agents.ReasonDeviceLost},
		{"a no-answer, NOT_READY", "li", "1004", false, noAnswer, agents.ReasonLogin},
		{"a no-answer, READY", "ana", "1005", true, noAnswer, agents.ReasonSystem},
		{"a leg that ended, READY", "tom", "1006", true, legEnded, agents.ReasonAfterCallWork},
	}
	ids := make([]uuid.UUID, len(cases))
	for i, tc := range cases {
		ids[i] = f.agent(t, tc.username, tc.extension)
		svc.ObserveDevice(ctx, tc.extension, agents.SignalRegistered)
		if _, err := svc.Login(ctx, ids[i]); err != nil {
			t.Fatal(err)
		}
		if tc.isReady {
			if _, err := svc.Ready(ctx, ids[i]); err != nil {
				t.Fatal(err)
			}
		}
	}

	tx, err := f.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM agent_states FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	consumed := make([]chan struct{}, len(cases))
	for i, tc := range cases {
		consumed[i] = make(chan struct{})
		go func() {
			defer close(consumed[i])
			tc.event(ids[i], tc.extension)
		}()
	}
	waited, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	for i, tc := range cases {
		select {
		case <-consumed[i]:
			continue
		case <-waited.Done():
		}
		select {
		case <-consumed[i]:
		default:
			t.Errorf("%s: the switch-event path stopped on the agent's row", tc.name)
		}
	}
	if t.Failed() {
		return
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	for i, tc := range cases {
		tc.event(ids[i], tc.extension)
		if p := presence(t, f.two, ids[i]); p.Reason != tc.want || (p.CurrentState() == agents.StateReady) != (tc.want == "") {
			t.Errorf("%s, the row free again: %s(%s), want reason %q", tc.name, p.CurrentState(), p.Reason, tc.want)
		}
	}
}

// A restart of one instance while the other serves the floor: the agents who
// moved on since its list was read are left alone.
func TestARestartKeepsTheSignInsOfTheOtherInstance(t *testing.T) {
	t.Parallel()
	f := newFloor(t)
	ctx := t.Context()
	kept, stray := f.agent(t, "wei", "1001"), f.agent(t, "ben", "1002")
	for _, id := range []uuid.UUID{kept, stray} {
		if _, err := f.two.svc.Login(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	f.exec(t, `UPDATE agent_states SET extension_number = '1009' WHERE agent_id = $1`, stray)
	if err := f.one.svc.Restore(ctx); err != nil {
		t.Fatalf("Restore() error = %v", err)
	}
	for _, inst := range f.both() {
		if p := presence(t, inst, kept); p.CurrentState() != agents.StateNotReady || p.ExtensionNumber != "1001" {
			t.Errorf("%s says %s at %q, want the sign-in kept", inst.name, p.CurrentState(), p.ExtensionNumber)
		}
		if p := presence(t, inst, stray); !p.IsLoggedOut() {
			t.Errorf("%s says %s at %q, want LOGGED_OUT: that is not their phone", inst.name, p.CurrentState(), p.ExtensionNumber)
		}
	}
}

// A sign-in and a delete of the same agent, on two instances: each waits for
// the other's rows and neither is refused by the database.
func TestADeleteWaitsForASignInOnTheOtherInstance(t *testing.T) {
	t.Parallel()
	f := newFloor(t)
	id := f.agent(t, "wei", "1001")
	// They have been signed in before: their row exists.
	if _, err := f.one.svc.Login(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.one.svc.Logout(t.Context(), id); err != nil {
		t.Fatal(err)
	}

	read, release := f.one.store.holdNextChange()
	loginDone, deleteDone := make(chan error, 1), make(chan error, 1)
	go func() { _, err := f.one.svc.Login(t.Context(), id); loginDone <- err }()
	<-read
	go func() { deleteDone <- f.two.svc.DeleteAgent(t.Context(), id) }()
	if !f.waitBlocked(t, deleteDone) {
		t.Error("the delete went through while the sign-in was being decided")
	}
	close(release)
	// Signed in before the delete, or told that there is no such agent any more.
	if err := <-loginDone; err != nil && !errors.Is(err, agents.ErrUnknownAgent) {
		t.Errorf("Login() error = %v", err)
	}
	if err := <-deleteDone; err != nil {
		t.Errorf("DeleteAgent() error = %v", err)
	}
}

// movesOn is a store whose agents are changed right after its roster was read.
type movesOn struct {
	*heldStore
	after func()
}

func (m movesOn) Roster(ctx context.Context) ([]agents.RosterEntry, error) {
	rows, err := m.heldStore.Roster(ctx)
	m.after()
	return rows, err
}

// An instance starts, finds an agent at a phone that is not theirs, and
// meanwhile the other instance signs them out and in where they belong. What
// was read is over, and the new sign-in stands.
func TestARestartLeavesASignInMadeMeanwhile(t *testing.T) {
	t.Parallel()
	f := newFloor(t)
	ctx := t.Context()
	id := f.agent(t, "wei", "1001")
	if _, err := f.two.svc.Login(ctx, id); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `UPDATE agent_states SET extension_number = '1009' WHERE agent_id = $1`, id)

	starting := agents.NewService(movesOn{f.one.store, func() {
		if _, err := f.two.svc.Logout(ctx, id); err != nil {
			t.Errorf("Logout() through the other instance: %v", err)
		}
		if _, err := f.two.svc.Login(ctx, id); err != nil {
			t.Errorf("Login() through the other instance: %v", err)
		}
	}}, f.one.sw, f.one.pub)
	if err := starting.Restore(ctx); err != nil {
		t.Fatalf("Restore() error = %v", err)
	}
	if p := presence(t, f.two, id); p.CurrentState() != agents.StateNotReady || p.ExtensionNumber != "1001" {
		t.Errorf("the agent is %s at %q, want the new sign-in at 1001", p.CurrentState(), p.ExtensionNumber)
	}
}

// The phone registers through the other switch while this instance is still
// dealing with its loss: the agent has a phone and is not taken out of routing.
func TestAnAgentWhosePhoneIsBackIsNotReleased(t *testing.T) {
	t.Parallel()
	f := newFloor(t)
	ctx := t.Context()
	id := f.agent(t, "wei", "1001")
	f.one.svc.ObserveDevice(ctx, "1001", agents.SignalRegistered)
	if _, err := f.one.svc.Login(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.one.svc.Ready(ctx, id); err != nil {
		t.Fatal(err)
	}
	// The loss is stored and is being mirrored.
	var once sync.Once
	f.one.sw.onStatus = func(string, string) {
		once.Do(func() { f.two.svc.ObserveDevice(ctx, "1001", agents.SignalRegistered) })
	}
	f.one.svc.ObserveDevice(ctx, "1001", agents.SignalUnregistered)
	for _, inst := range f.both() {
		if p := presence(t, inst, id); p.CurrentState() != agents.StateReady || !p.IsRegistered {
			t.Errorf("%s says %s(%s), registered=%v, want READY at a registered phone",
				inst.name, p.CurrentState(), p.Reason, p.IsRegistered)
		}
	}
}
