// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/agents"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
	"github.com/rasonyang/ai-native-callcenter/internal/testdb"
)

// What a switch connect does to the stored phones (#983), with the real
// presence service on a real database: the phones the switch no longer lists
// are not registered any more, unless something newer is known of them.

type sweepFloor struct {
	*wiringFixture
	st     *store.Store
	svc    *agents.Service // this instance's
	other  *agents.Service // another instance on the same database
	stream *sweepStream
}

type sweepStream struct {
	mu   sync.Mutex
	sent []events.Event
}

func (s *sweepStream) Publish(_ context.Context, ev events.Event, _ events.Scope) events.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, ev)
	return ev
}

func (s *sweepStream) countOf(typ events.Type) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, ev := range s.sent {
		if ev.Type == typ {
			n++
		}
	}
	return n
}

// deafSwitch takes every command.
type deafSwitch struct{}

func (deafSwitch) SetCallcenterAgentStatus(string, string) error        { return nil }
func (deafSwitch) AddCallcenterAgent(string) error                      { return nil }
func (deafSwitch) DeleteCallcenterAgent(string) error                   { return nil }
func (deafSwitch) DeleteCallcenterTier(string, string) error            { return nil }
func (deafSwitch) CallcenterTiers() (map[string][]string, error)        { return nil, nil }
func (deafSwitch) CallcenterAgents() ([]string, error)                  { return nil, nil }
func (deafSwitch) SetCallcenterAgentContact(string, string, bool) error { return nil }
func (deafSwitch) SetCallcenterAgentWrapUp(string, int) error           { return nil }
func (deafSwitch) SetCallcenterAgentMaxNoAnswer(string, int) error      { return nil }
func (deafSwitch) SetCallcenterAgentNoAnswerDelay(string, int) error    { return nil }
func (deafSwitch) SetCallcenterAgentRejectDelay(string, int) error      { return nil }
func (deafSwitch) SetCallcenterAgentBusyDelay(string, int) error        { return nil }
func (deafSwitch) ClearCallcenterAgentHoldOff(string) error             { return nil }
func (deafSwitch) IsUp() bool                                           { return true }

// betweenThePasses does something after the quiet pass and before the loud one.
type betweenThePasses struct {
	*fakeCoordinator
	do func()
}

func (b betweenThePasses) ReconcileWaiting(context.Context) { b.do() }

func newSweepFloor(t *testing.T) *sweepFloor {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.ScratchDSN(t, "sweep"), 6)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(st.Close)
	if err := st.Migrate(ctx, nil, nil); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	f := &sweepFloor{wiringFixture: newWiringFixture(t), st: st, stream: &sweepStream{}}
	f.svc = agents.NewService(st.Agents(), deafSwitch{}, f.stream)
	f.other = agents.NewService(st.Agents(), deafSwitch{}, &sweepStream{})
	f.comp.Agents = f.svc
	f.comp.SwitchSync = newSwitchSync(f.svc, f.catalog, f.comp.Log)
	f.regs = nil
	return f
}

// readyAgent is an agent READY at a phone last heard of an hour ago.
func (f *sweepFloor) readyAgent(t *testing.T, username, extension string) uuid.UUID {
	t.Helper()
	ctx := t.Context()
	userID, extID, agentID := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO users (id, username, password_hash, display_name, role) VALUES ($1, $2, 'x', 'agent', 'AGENT')`, []any{userID, username}},
		{`INSERT INTO extensions (id, number, password) VALUES ($1, $2, 'x')`, []any{extID, extension}},
		{`INSERT INTO agents (id, user_id, callcenter_name, default_extension_id) VALUES ($1, $2, $3, $4)`,
			[]any{agentID, userID, "agent-" + username, extID}},
	} {
		if _, err := f.st.Pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("%s: %v", q.sql, err)
		}
	}
	f.svc.ObserveDevice(ctx, extension, agents.SignalRegistered)
	if _, err := f.svc.Login(ctx, agentID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Ready(ctx, agentID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.Pool.Exec(ctx, `UPDATE extension_devices SET updated_at = now() - interval '1 hour'
	      WHERE extension_number = $1`, extension); err != nil {
		t.Fatal(err)
	}
	return agentID
}

// check reads one agent and their phone through both instances.
func (f *sweepFloor) check(t *testing.T, agentID uuid.UUID, extension string, wantRegistered bool, want agents.State, reason agents.Reason) {
	t.Helper()
	for name, svc := range map[string]*agents.Service{"this instance": f.svc, "the other": f.other} {
		p, err := svc.Presence(t.Context(), agentID)
		if err != nil {
			t.Fatal(err)
		}
		if p.CurrentState() != want || p.Reason != reason {
			t.Errorf("%s: the agent at %s is %s(%s), want %s(%s)", name, extension, p.CurrentState(), p.Reason, want, reason)
		}
		isRegistered, _, isKnown, err := svc.DeviceAtExtension(t.Context(), extension)
		if err != nil {
			t.Fatal(err)
		}
		if isRegistered != wantRegistered || !isKnown {
			t.Errorf("%s: phone %s registered=%v known=%v, want registered=%v", name, extension, isRegistered, isKnown, wantRegistered)
		}
	}
}

func (f *sweepFloor) logRows(t *testing.T, agentID uuid.UUID, reason agents.Reason) (n int) {
	t.Helper()
	if err := f.st.Pool.QueryRow(t.Context(), `SELECT count(*) FROM agent_state_logs WHERE agent_id = $1 AND reason = $2`,
		agentID, reason).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestAPhoneTheSwitchNoLongerListsIsNotRegistered(t *testing.T) {
	f := newSweepFloor(t)
	gone, here := f.readyAgent(t, "wei", "1001"), f.readyAgent(t, "ben", "1002")
	f.regs = []telephony.Registration{{Extension: "1002", IsReachable: true}}

	f.comp.onSwitchConnected(t.Context())

	f.check(t, gone, "1001", false, agents.StateNotReady, agents.ReasonDeviceLost)
	f.check(t, here, "1002", true, agents.StateReady, "")
	if n := f.logRows(t, gone, agents.ReasonDeviceLost); n != 1 {
		t.Errorf("%d DEVICE_LOST rows, want 1", n)
	}
	if n := f.stream.countOf(events.TypeDeviceUnregistered); n != 1 {
		t.Errorf("DEVICE_UNREGISTERED published %d times, want once", n)
	}

	// The next connect finds nothing new to say.
	f.comp.onSwitchConnected(t.Context())
	if n := f.stream.countOf(events.TypeDeviceUnregistered); n != 1 {
		t.Errorf("DEVICE_UNREGISTERED published %d times after a second connect, want once", n)
	}
}

// Another switch takes the phone's REGISTER, or its refresh, after this one
// was asked and before its answer is acted on.
func TestAPhoneObservedSinceTheSweepBeganIsLeftAlone(t *testing.T) {
	f := newSweepFloor(t)
	id := f.readyAgent(t, "wei", "1001")
	f.comp.Registrations = func() ([]telephony.Registration, error) {
		f.other.ObserveDevice(t.Context(), "1001", agents.SignalRegistered)
		return nil, nil
	}

	f.comp.onSwitchConnected(t.Context())

	f.check(t, id, "1001", true, agents.StateReady, "")
	if n := f.stream.countOf(events.TypeDeviceUnregistered); n != 0 {
		t.Errorf("DEVICE_UNREGISTERED published %d times for a phone that is registered", n)
	}
}

// A phone that registered again between the marking and the loud pass has
// nothing announced about it, and is not marked gone a second time.
func TestAPhoneBackBeforeTheLoudPassIsNotAnnouncedAsGone(t *testing.T) {
	f := newSweepFloor(t)
	id := f.readyAgent(t, "wei", "1001")
	f.comp.Coordinator = betweenThePasses{f.coordinator, func() {
		f.other.ObserveDevice(t.Context(), "1001", agents.SignalRegistered)
	}}

	f.comp.onSwitchConnected(t.Context())

	f.check(t, id, "1001", true, agents.StateReady, "")
	if n := f.stream.countOf(events.TypeDeviceUnregistered); n != 0 {
		t.Errorf("DEVICE_UNREGISTERED published %d times for a phone that is registered", n)
	}
}

func TestAFailedReadOfTheRegistrationsMarksNothing(t *testing.T) {
	f := newSweepFloor(t)
	id := f.readyAgent(t, "wei", "1001")
	f.regsErr = errors.New("-ERR not connected")

	f.comp.onSwitchConnected(t.Context())

	f.check(t, id, "1001", true, agents.StateReady, "")
	if n := f.stream.countOf(events.TypeDeviceUnregistered); n != 0 {
		t.Errorf("DEVICE_UNREGISTERED published %d times on a failed read", n)
	}
}

// A switch that answers with no registrations has said every phone is gone.
func TestAnEmptyListMarksEveryOlderPhone(t *testing.T) {
	f := newSweepFloor(t)
	extensions := []string{"1001", "1002", "1003"}
	var ids []uuid.UUID
	for _, extension := range extensions {
		ids = append(ids, f.readyAgent(t, "a"+extension, extension))
	}
	// A phone bound to nobody is one of them.
	if err := f.svc.NoteDevice(t.Context(), "1099", true, true); err != nil {
		t.Fatal(err)
	}

	f.comp.onSwitchConnected(t.Context())

	for i, id := range ids {
		f.check(t, id, extensions[i], false, agents.StateNotReady, agents.ReasonDeviceLost)
	}
	if isRegistered, _, _, err := f.svc.DeviceAtExtension(t.Context(), "1099"); err != nil || isRegistered {
		t.Errorf("the phone bound to nobody is registered=%v, %v, want false", isRegistered, err)
	}
	var named []string
	f.stream.mu.Lock()
	for _, ev := range f.stream.sent {
		if ev.Type == events.TypeDeviceUnregistered {
			named = append(named, ev.AgentID.String())
		}
	}
	f.stream.mu.Unlock()
	for _, id := range ids {
		if n := len(slices.DeleteFunc(slices.Clone(named), func(s string) bool { return s != id.String() })); n != 1 {
			t.Errorf("DEVICE_UNREGISTERED published %d times for %s, want once", n, id)
		}
	}
}
