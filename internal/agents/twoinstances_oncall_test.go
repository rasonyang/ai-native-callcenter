// SPDX-License-Identifier: Apache-2.0

package agents_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/agents"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
)

// #1006: an agent's own sign-out is refused while they are on a call, whichever
// instance carries the call and whichever serves the request. Needs
// AICC_TEST_DATABASE_URL.

// onCallFloor is a floor of two named instances with Wei signed in and ready.
func onCallFloor(t *testing.T) (*floor, uuid.UUID) {
	t.Helper()
	f := newFloor(t)
	ctx := t.Context()
	f.one.svc.InstanceID, f.two.svc.InstanceID = "one", "two"
	id := f.agent(t, "wei", "1001")
	f.one.svc.ObserveDevice(ctx, "1001", agents.SignalRegistered)
	if _, err := f.one.svc.Login(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.one.svc.Ready(ctx, id); err != nil {
		t.Fatal(err)
	}
	return f, id
}

// storedCall names the instances stored as carrying a call of the agent's, in
// order and separated by commas, or is empty.
func (f *floor) storedCall(t *testing.T, id uuid.UUID) string {
	t.Helper()
	var stored string
	if err := f.db.QueryRow(context.Background(),
		`SELECT array_to_string(ARRAY(SELECT unnest(on_call_instance_ids) ORDER BY 1), ',') FROM agent_states WHERE agent_id = $1`, id).Scan(&stored); err != nil {
		t.Fatalf("read the stored call: %v", err)
	}
	return stored
}

func requireSignOut(t *testing.T, on *instance, id uuid.UUID, want error) {
	t.Helper()
	if _, err := on.svc.SignOut(t.Context(), id); !errors.Is(err, want) {
		t.Errorf("SignOut() through %s error = %v, want %v", on.name, err, want)
	}
}

func TestASignOutIsRefusedForACallTheOtherInstanceCarries(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		carrier func(f *floor) (carrier, server *instance)
	}{
		{"carried by the second, served by the first", func(f *floor) (*instance, *instance) { return f.two, f.one }},
		{"carried by the first, served by the second", func(f *floor) (*instance, *instance) { return f.one, f.two }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, id := onCallFloor(t)
			carrier, server := tc.carrier(f)
			c := newCall(t, carrier)
			c.offer(t, "1001")

			before := presence(t, server, id)
			requireSignOut(t, server, id, agents.ErrOnCall)
			requireSignOut(t, carrier, id, agents.ErrOnCall)
			after := presence(t, server, id)
			if after.CurrentState() != before.CurrentState() || !after.EnteredAt.Equal(before.EnteredAt) ||
				after.ExtensionNumber != before.ExtensionNumber {
				t.Errorf("presence after the refusals = %+v, want it as before: %+v", after, before)
			}
			for _, inst := range f.both() {
				if n := inst.pub.countOf(events.TypeAgentLoggedOut); n != 0 {
					t.Errorf("%s published %d AGENT_LOGGED_OUT", inst.name, n)
				}
			}

			c.talkAndHangUp(t)
			if got := f.storedCall(t, id); got != "" {
				t.Errorf("stored call after the hangup = %q, want none", got)
			}
			requireSignOut(t, server, id, nil)
		})
	}
}

func TestTheForceSignOutReleasesAnAgentOfAnInstanceThatWentAway(t *testing.T) {
	t.Parallel()
	f, id := onCallFloor(t)
	ctx := t.Context()
	newCall(t, f.two).offer(t, "1001")
	requireSignOut(t, f.one, id, agents.ErrOnCall)

	// Instance 2 is heard of no more, and its leg never ends.
	if _, err := f.one.svc.Logout(ctx, id); err != nil {
		t.Fatalf("Logout() through instance 1: %v", err)
	}
	if _, err := f.one.svc.Login(ctx, id); err != nil {
		t.Fatal(err)
	}
	requireSignOut(t, f.one, id, nil)
}

func TestAnInstanceThatCameBackClearsTheCallsItNoLongerHolds(t *testing.T) {
	t.Parallel()
	f, id := onCallFloor(t)
	ctx := t.Context()
	newCall(t, f.two).offer(t, "1001")
	// Ben's call is instance 1's, and none of instance 2's business.
	ben := f.agent(t, "ben", "1002")
	f.one.svc.ObserveDevice(ctx, "1002", agents.SignalRegistered)
	if _, err := f.one.svc.Login(ctx, ben); err != nil {
		t.Fatal(err)
	}
	f.one.svc.SetOnCall(ctx, ben, true, uuid.Must(uuid.NewV7()), "ben")

	// A reconcile of an instance that still holds the call keeps it.
	f.two.svc.ClearEndedCalls(ctx)
	requireSignOut(t, f.one, id, agents.ErrOnCall)

	restarted := agents.NewService(f.two.store, f.two.sw, f.two.pub)
	restarted.InstanceID = "two"
	restarted.ClearEndedCalls(ctx)
	requireSignOut(t, f.one, id, nil)
	requireSignOut(t, f.two, ben, agents.ErrOnCall)
}

func TestACallThatEndsLateLeavesTheOtherInstancesCall(t *testing.T) {
	t.Parallel()
	f, id := onCallFloor(t)
	ctx := t.Context()
	old, next := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	f.two.svc.SetOnCall(ctx, id, true, old, "old")
	f.one.svc.SetOnCall(ctx, id, true, next, "next")
	f.two.svc.SetOnCall(ctx, id, false, old, "old")

	if got := f.storedCall(t, id); got != "one" {
		t.Errorf("stored call = %q, want instance one's", got)
	}
	requireSignOut(t, f.two, id, agents.ErrOnCall)
}

// The agent stays on a call until their last leg ends, in the stored call as in
// memory: a busy phone is still rung, and that leg ends at once.
func TestASecondLegDoesNotEndTheCallTheOtherInstanceCarries(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// which of the two legs ends first, with what, and which is left
		first, cause, last string
		// the availability changes the first ending announces: the roster
		// names another call only when the oldest leg went
		announced int
	}{
		{"a second leg refused as busy", "second", "USER_BUSY", "agent", 0},
		{"the first leg ending while the second is still up", "agent", "NORMAL_CLEARING", "second", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, id := onCallFloor(t)
			c := newCall(t, f.two)
			c.offer(t, "1001")
			c.channel(t, "CHANNEL_CREATE", "second", "outbound", map[string]string{"variable_dialed_user": "1001"})
			before := f.two.pub.countOf(events.TypeAgentAvailability)

			c.channel(t, "CHANNEL_HANGUP_COMPLETE", tc.first, "outbound", map[string]string{"Hangup-Cause": tc.cause})
			if got := f.storedCall(t, id); got != "two" {
				t.Errorf("stored call with a leg still up = %q, want instance two's", got)
			}
			requireSignOut(t, f.one, id, agents.ErrOnCall)
			requireSignOut(t, f.two, id, agents.ErrOnCall)
			if got := f.two.pub.countOf(events.TypeAgentAvailability) - before; got != tc.announced {
				t.Errorf("AGENT_AVAILABILITY published %d times, want %d", got, tc.announced)
			}

			c.channel(t, "CHANNEL_HANGUP_COMPLETE", tc.last, "outbound", nil)
			if got := f.storedCall(t, id); got != "" {
				t.Errorf("stored call after the last leg = %q, want none", got)
			}
			requireSignOut(t, f.one, id, nil)
		})
	}
}

// A leg is counted by its channel: one reported twice still ends once.
func TestALegReportedTwiceEndsOnce(t *testing.T) {
	t.Parallel()
	f, id := onCallFloor(t)
	ctx := t.Context()
	callID := uuid.Must(uuid.NewV7())
	f.two.svc.SetOnCall(ctx, id, true, callID, "leg")
	f.two.svc.SetOnCall(ctx, id, true, callID, "leg")
	f.two.svc.SetOnCall(ctx, id, false, callID, "leg")

	if got := f.storedCall(t, id); got != "" {
		t.Errorf("stored call = %q, want none", got)
	}
	requireSignOut(t, f.one, id, nil)
}

func TestAChangeThatIsNotASignOutLeavesTheStoredCall(t *testing.T) {
	t.Parallel()
	f, id := onCallFloor(t)
	ctx := t.Context()
	newCall(t, f.two).offer(t, "1001")

	if _, err := f.one.svc.NotReady(ctx, id, agents.ReasonBreak); err != nil {
		t.Fatal(err)
	}
	if _, err := f.one.svc.Ready(ctx, id); err != nil {
		t.Fatal(err)
	}
	if got := f.storedCall(t, id); got != "two" {
		t.Errorf("stored call after NOT_READY and READY = %q, want instance two's", got)
	}
	requireSignOut(t, f.one, id, agents.ErrOnCall)
}

// beforeChange is a store that runs a hook between a change being asked for and
// its transaction.
type beforeChange struct {
	*heldStore
	hook func()
}

func (b beforeChange) ChangePresence(ctx context.Context, id uuid.UUID, signInAt string,
	apply func(*agents.Presence) error) (agents.Presence, error) {
	b.hook()
	return b.heldStore.ChangePresence(ctx, id, signInAt, apply)
}

// The stored call is read on the locked row: one that begins while the sign-out
// is on its way refuses it.
func TestACallThatBeginsBeforeTheSignOutsTransactionRefusesIt(t *testing.T) {
	t.Parallel()
	f, id := onCallFloor(t)
	ctx := t.Context()
	var once bool
	svc := agents.NewService(beforeChange{heldStore: f.one.store, hook: func() {
		if once {
			return
		}
		once = true
		f.two.svc.SetOnCall(ctx, id, true, uuid.Must(uuid.NewV7()), "leg")
	}}, f.one.sw, f.one.pub)
	svc.InstanceID = "one"

	if _, err := svc.SignOut(ctx, id); !errors.Is(err, agents.ErrOnCall) {
		t.Errorf("SignOut() error = %v, want ErrOnCall", err)
	}
	if !once {
		t.Fatal("setup: the hook did not run")
	}
}

// A signed-out agent with a leg somewhere is told they are signed out.
func TestASignedOutAgentWithACallElsewhereIsNotLoggedIn(t *testing.T) {
	t.Parallel()
	f, id := onCallFloor(t)
	ctx := t.Context()
	if _, err := f.one.svc.Logout(ctx, id); err != nil {
		t.Fatal(err)
	}
	f.two.svc.SetOnCall(ctx, id, true, uuid.Must(uuid.NewV7()), "leg")
	requireSignOut(t, f.one, id, agents.ErrNotLoggedIn)
	requireSignOut(t, f.two, id, agents.ErrNotLoggedIn)
}

func TestAnInstanceWithNoIDStoresNoCall(t *testing.T) {
	t.Parallel()
	f, id := onCallFloor(t)
	f.one.svc.InstanceID = ""
	f.one.svc.SetOnCall(t.Context(), id, true, uuid.Must(uuid.NewV7()), "leg")
	if got := f.storedCall(t, id); got != "" {
		t.Errorf("stored call = %q, want none", got)
	}
	requireSignOut(t, f.one, id, agents.ErrOnCall)
}

// A leg's start and end are consumed while the agent's row is held, and this
// instance refuses all the same once it is free.
func TestALegIsConsumedWhileTheStoredCallCannotBeWritten(t *testing.T) {
	t.Parallel()
	f, id := onCallFloor(t)
	ctx := t.Context()
	ben := f.agent(t, "ben", "1002")
	if _, err := f.one.svc.Login(ctx, ben); err != nil {
		t.Fatal(err)
	}
	f.one.svc.SetOnCall(ctx, ben, true, uuid.Must(uuid.NewV7()), "ben")

	tx, err := f.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM agent_states FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	consumed := make(chan struct{})
	go func() {
		defer close(consumed)
		f.one.svc.SetOnCall(ctx, id, true, uuid.Must(uuid.NewV7()), "leg")
		f.one.svc.SetOnCall(ctx, ben, false, uuid.Must(uuid.NewV7()), "ben")
	}()
	select {
	case <-consumed:
	case <-time.After(30 * time.Second):
		t.Fatal("the switch events stopped on the agent's row")
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	requireSignOut(t, f.one, id, agents.ErrOnCall)
}

// heldClear is a store that stops a reconcile's clear before it runs.
type heldClear struct {
	*heldStore
	reached, release chan struct{}
}

func (h heldClear) ClearCallsExcept(ctx context.Context, instanceID string, onCall []uuid.UUID) error {
	close(h.reached)
	<-h.release
	return h.heldStore.ClearCallsExcept(ctx, instanceID, onCall)
}

// A retried reconcile runs beside the switch events: a leg that begins while it
// clears keeps its stored call.
func TestACallThatBeginsDuringAReconcileIsKept(t *testing.T) {
	t.Parallel()
	f, id := onCallFloor(t)
	ctx := t.Context()
	held := heldClear{heldStore: f.two.store, reached: make(chan struct{}), release: make(chan struct{})}
	svc := agents.NewService(held, f.two.sw, f.two.pub)
	svc.InstanceID = "two"

	cleared, begun := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(cleared)
		svc.ClearEndedCalls(ctx)
	}()
	select {
	case <-held.reached:
	case <-time.After(30 * time.Second):
		t.Fatal("the reconcile cleared nothing")
	}
	go func() {
		defer close(begun)
		svc.SetOnCall(ctx, id, true, uuid.Must(uuid.NewV7()), "leg")
	}()
	// The leg's write either waits for the clear or is done before it.
	select {
	case <-begun:
	case <-time.After(500 * time.Millisecond):
	}
	close(held.release)
	<-cleared
	<-begun
	if got := f.storedCall(t, id); got != "two" {
		t.Errorf("stored call = %q, want instance two's", got)
	}
}

// busyPhone is Wei talking to a customer on one instance while Maria's call to
// 1001, through the other's switch, finds the phone busy.
func busyPhone(t *testing.T) (f *floor, id uuid.UUID, talk *call) {
	t.Helper()
	f, id = onCallFloor(t)
	ctx := t.Context()
	maria := f.agent(t, "maria", "1002")
	f.two.svc.ObserveDevice(ctx, "1002", agents.SignalRegistered)
	if _, err := f.two.svc.Login(ctx, maria); err != nil {
		t.Fatal(err)
	}
	talk = newCall(t, f.one)
	talk.offer(t, "1001")
	talk.channel(t, "CHANNEL_ANSWER", "agent", "outbound", talk.vars)

	ring := newCall(t, f.two)
	own := map[string]string{"variable_aicc_extension": "1002", "Caller-Context": "aicc"}
	offered := map[string]string{"variable_dialed_user": "1001", "variable_aicc_parent_channel": "maria",
		"variable_aicc_call_type": "INTERNAL", "Caller-Context": "aicc"}
	ring.channel(t, "CHANNEL_CREATE", "maria", "inbound", own)
	ring.channel(t, "CHANNEL_CREATE", "wei", "outbound", offered)
	requireStored(t, f, id, "with the second leg ringing", "one,two")
	offered["Hangup-Cause"] = "USER_BUSY"
	ring.channel(t, "CHANNEL_HANGUP_COMPLETE", "wei", "outbound", offered)
	requireStored(t, f, id, "after the busy leg", "one")
	requireStored(t, f, maria, "for the caller of the busy phone", "two")
	return f, id, talk
}

func requireStored(t *testing.T, f *floor, id uuid.UUID, when, want string) {
	t.Helper()
	if got := f.storedCall(t, id); got != want {
		t.Errorf("stored calls %s = %q, want %q", when, got, want)
	}
}

// #1049: a busy phone is still rung, through another switch too, and that leg
// ends while the conversation goes on.
func TestABusyPhoneOnTheOtherInstanceDoesNotEndTheCall(t *testing.T) {
	t.Parallel()
	for _, through := range []string{"one", "two"} {
		t.Run("signed out through "+through, func(t *testing.T) {
			t.Parallel()
			f, id, talk := busyPhone(t)
			requireSignOut(t, f.one, id, agents.ErrOnCall)
			requireSignOut(t, f.two, id, agents.ErrOnCall)

			talk.talkAndHangUp(t)
			requireStored(t, f, id, "after the customer hung up", "")
			if p := presence(t, f.two, id); !p.IsInWrapUp() || p.WrapUpCallID == nil || *p.WrapUpCallID != talk.callID {
				t.Errorf("after the call the agent is %s(%s) for %v, want after-call work for %s",
					p.CurrentState(), p.Reason, p.WrapUpCallID, talk.callID)
			}
			server := map[string]*instance{"one": f.one, "two": f.two}[through]
			requireSignOut(t, server, id, nil)
		})
	}
}

// The cases where the earlier leg ends first are a control: they pass on a
// single stored id too.
func TestASignOutWaitsForTheLastLegOnTheLastInstance(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		earlier       string
		isLaterEnding bool // the later leg ends first
	}{
		{"begun on one, the later leg ends first", "one", true},
		{"begun on two, the later leg ends first", "two", true},
		{"begun on one, the earlier leg ends first", "one", false},
		{"begun on two, the earlier leg ends first", "two", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, id := onCallFloor(t)
			ctx := t.Context()
			first, last, left := f.two, f.one, "one"
			if (tc.earlier == "one") != tc.isLaterEnding {
				first, last, left = f.one, f.two, "two"
			}
			legs := map[*instance]*call{f.one: newCall(t, f.one), f.two: newCall(t, f.two)}
			if tc.earlier == "one" {
				legs[f.one].offer(t, "1001")
				legs[f.two].offer(t, "1001")
			} else {
				legs[f.two].offer(t, "1001")
				legs[f.one].offer(t, "1001")
			}
			requireSignOut(t, f.one, id, agents.ErrOnCall)
			requireSignOut(t, f.two, id, agents.ErrOnCall)

			legs[first].channel(t, "CHANNEL_HANGUP_COMPLETE", "agent", "outbound", nil)
			requireStored(t, f, id, "with one leg left", left)
			requireSignOut(t, f.one, id, agents.ErrOnCall)
			requireSignOut(t, f.two, id, agents.ErrOnCall)

			legs[last].channel(t, "CHANNEL_HANGUP_COMPLETE", "agent", "outbound", nil)
			requireStored(t, f, id, "after the last leg", "")
			requireSignOut(t, f.one, id, nil)
			if _, err := f.one.svc.Login(ctx, id); err != nil {
				t.Fatal(err)
			}
			requireSignOut(t, f.two, id, nil)
		})
	}
}

// The older of two legs ending stores the call of the newer one: the instance
// is still named once, and until its last leg has ended.
func TestAnInstanceWithTwoLegsIsStoredOnceAndUntilTheLastEnds(t *testing.T) {
	t.Parallel()
	f, id := onCallFloor(t)
	c := newCall(t, f.one)
	c.offer(t, "1001")
	c.channel(t, "CHANNEL_CREATE", "second", "outbound", map[string]string{"variable_dialed_user": "1001"})
	other := newCall(t, f.two)
	other.offer(t, "1001")

	c.channel(t, "CHANNEL_HANGUP_COMPLETE", "agent", "outbound", nil)
	requireStored(t, f, id, "after the older leg on one", "one,two")
	other.channel(t, "CHANNEL_HANGUP_COMPLETE", "agent", "outbound", nil)
	requireStored(t, f, id, "after the leg on two", "one")
	requireSignOut(t, f.two, id, agents.ErrOnCall)

	c.channel(t, "CHANNEL_HANGUP_COMPLETE", "second", "outbound", nil)
	requireStored(t, f, id, "after the last leg", "")
	requireSignOut(t, f.two, id, nil)
}

// A later call elsewhere does not release the agent from an instance that went
// away with a leg up: its return does, or a supervisor.
func TestALaterCallDoesNotClearTheInstanceThatWentAway(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		release func(t *testing.T, f *floor, id uuid.UUID)
	}{
		{"it comes back to an empty switch", func(t *testing.T, f *floor, _ uuid.UUID) {
			restart(f.two).ClearEndedCalls(t.Context())
		}},
		{"a supervisor signs the agent out", func(t *testing.T, f *floor, id uuid.UUID) {
			if _, err := f.one.svc.Logout(t.Context(), id); err != nil {
				t.Fatal(err)
			}
			if _, err := f.one.svc.Login(t.Context(), id); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, id := onCallFloor(t)
			newCall(t, f.two).offer(t, "1001")
			c := newCall(t, f.one)
			c.offer(t, "1001")
			c.talkAndHangUp(t)
			requireSignOut(t, f.one, id, agents.ErrOnCall)

			tc.release(t, f, id)
			requireStored(t, f, id, "after the release", "")
			requireSignOut(t, f.one, id, nil)
		})
	}
}

// restart is the instance's process started again: the same id, no calls.
func restart(on *instance) *agents.Service {
	svc := agents.NewService(on.store, on.sw, on.pub)
	svc.InstanceID = on.svc.InstanceID
	return svc
}

func TestAReconcileRemovesOnlyItsOwnInstance(t *testing.T) {
	t.Parallel()
	f, id := onCallFloor(t)
	ctx := t.Context()
	maria := f.agent(t, "maria", "1002")
	if _, err := f.one.svc.Login(ctx, maria); err != nil {
		t.Fatal(err)
	}
	for _, inst := range f.both() {
		for _, agent := range []uuid.UUID{id, maria} {
			inst.svc.SetOnCall(ctx, agent, true, uuid.Must(uuid.NewV7()), agent.String())
		}
	}

	restart(f.two).ClearEndedCalls(ctx)
	for _, agent := range []uuid.UUID{id, maria} {
		requireStored(t, f, agent, "after the reconcile", "one")
		requireSignOut(t, f.two, agent, agents.ErrOnCall)
	}
}

// A control: what the row says about the instance that is asked is left to its
// memory, which after a restart has no call.
func TestAnInstanceDoesNotRefuseForItsOwnStoredCall(t *testing.T) {
	t.Parallel()
	f, id := onCallFloor(t)
	f.two.svc.SetOnCall(t.Context(), id, true, uuid.Must(uuid.NewV7()), "leg")
	if _, err := restart(f.two).SignOut(t.Context(), id); err != nil {
		t.Errorf("SignOut() error = %v, want none", err)
	}
}

// Two instances write one agent's row at the same moment: both wait for it, and
// the second works on what the first one wrote. Storing while the other clears is
// a control: it passes on a single stored id too.
func TestTwoInstancesWriteTheStoredCallsAtOnce(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, before, want string
		one, two           func(ctx context.Context, s *heldStore, id uuid.UUID) error
	}{
		{"both store", "", "one,two", save("one"), save("two")},
		{"one stores while the other clears", "two", "one", save("one"), clearCall("two")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, id := onCallFloor(t)
			ctx := t.Context()
			if tc.before != "" {
				if err := f.two.store.SaveCall(ctx, id, tc.before); err != nil {
					t.Fatal(err)
				}
			}
			tx, err := f.db.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			if _, err := tx.Exec(ctx, `SELECT 1 FROM agent_states WHERE agent_id = $1 FOR UPDATE`, id); err != nil {
				t.Fatal(err)
			}
			written := make(chan error, 2)
			go func() { written <- tc.one(ctx, f.one.store, id) }()
			go func() { written <- tc.two(ctx, f.two.store, id) }()
			deadline := time.Now().Add(30 * time.Second)
			for f.count(t, `SELECT count(*) FROM pg_stat_activity
			                WHERE datname = current_database() AND wait_event_type = 'Lock'`) < 2 {
				if time.Now().After(deadline) {
					t.Fatal("setup: the two writes do not both wait for the row")
				}
				time.Sleep(5 * time.Millisecond)
			}
			if err := tx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := <-written; err != nil {
					t.Fatal(err)
				}
			}
			requireStored(t, f, id, "after both writes", tc.want)
		})
	}
}

func save(instanceID string) func(context.Context, *heldStore, uuid.UUID) error {
	return func(ctx context.Context, s *heldStore, id uuid.UUID) error { return s.SaveCall(ctx, id, instanceID) }
}

func clearCall(instanceID string) func(context.Context, *heldStore, uuid.UUID) error {
	return func(ctx context.Context, s *heldStore, id uuid.UUID) error { return s.ClearCall(ctx, id, instanceID) }
}
