// SPDX-License-Identifier: Apache-2.0

package agents

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"
)

// EndWrapUp is the completion of after-call work: READY when the agent was
// still in it, and no opinion at all when they were not.
func TestEndWrapUpReturnsToReadyOnlyFromWrapUp(t *testing.T) {
	t.Parallel()
	store := newFakeStore()
	agentID := uuid.Must(uuid.NewV7())
	store.profiles[agentID] = Profile{AgentID: agentID, CallcenterName: "agent-1001", ExtensionNumber: "1001"}
	svc := NewService(store, &fakeSwitch{up: true}, &fakePublisher{})
	ctx := context.Background()

	// The phone the agent is signed in at, as the switch reports it. Ending
	// after-call work returns them to READY, which needs one.
	noteDevice(t, svc, "1001", true, true)
	if _, err := svc.Login(ctx, agentID); err != nil {
		t.Fatal(err)
	}
	callID := uuid.Must(uuid.NewV7())
	if _, err := svc.StartWrapUp(ctx, agentID, callID); err != nil {
		t.Fatal(err)
	}
	p, err := svc.EndWrapUp(ctx, agentID, callID)
	if err != nil {
		t.Fatalf("EndWrapUp() error = %v", err)
	}
	if p.State != StateReady || p.WrapUpCallID != nil {
		t.Errorf("after EndWrapUp presence = %+v, want READY with the wrap-up cleared", p)
	}

	// The agent chose lunch; completing a wrap-up must not drag them back.
	if _, err := svc.StartWrapUp(ctx, agentID, callID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.NotReady(ctx, agentID, ReasonLunch); err != nil {
		t.Fatal(err)
	}
	p, err = svc.EndWrapUp(ctx, agentID, callID)
	if err != nil {
		t.Fatalf("EndWrapUp() error = %v", err)
	}
	if p.State != StateNotReady || p.Reason != ReasonLunch {
		t.Errorf("presence = %s(%s), want the agent's own choice to stand", p.State, p.Reason)
	}

	// Control: after-call work that names no call is ended by a filing of the
	// last one that did.
	if _, err := svc.StartWrapUp(ctx, agentID, uuid.Nil); err != nil {
		t.Fatal(err)
	}
	if p, err = svc.EndWrapUp(ctx, agentID, callID); err != nil || p.State != StateReady {
		t.Errorf("EndWrapUp() with no call named = %s(%s), %v, want READY", p.State, p.Reason, err)
	}
}

// The event says what happened: an agent has entered after-call work and is
// not taking calls, which is what a wallboard needs to hear.
func TestStartingWrapUpAnnouncesTheAgentIsNotReady(t *testing.T) {
	t.Parallel()
	store := newFakeStore()
	pub := &fakePublisher{}
	agentID := uuid.Must(uuid.NewV7())
	store.profiles[agentID] = Profile{AgentID: agentID, CallcenterName: "agent-1001", ExtensionNumber: "1001"}
	svc := NewService(store, &fakeSwitch{up: true}, pub)
	ctx := context.Background()

	if _, err := svc.Login(ctx, agentID); err != nil {
		t.Fatal(err)
	}
	callID := uuid.Must(uuid.NewV7())
	if _, err := svc.StartWrapUp(ctx, agentID, callID); err != nil {
		t.Fatalf("StartWrapUp() error = %v", err)
	}

	last := pub.events[len(pub.events)-1]
	if last.Type != "AGENT_NOT_READY" {
		t.Errorf("published %s, want AGENT_NOT_READY", last.Type)
	}
	if last.Payload["reason"] != string(ReasonAfterCallWork) {
		t.Errorf("reason = %v, want AFTER_CALL_WORK", last.Payload["reason"])
	}
	if last.Payload["wrapUpCallId"] != callID {
		t.Errorf("wrapUpCallId = %v, want the call being wrapped up (%s)",
			last.Payload["wrapUpCallId"], callID)
	}
}

// openedWrapUps records the after-call records the service asked the ledger to
// open, which is the invariant this model rests on.
type openedWrapUps struct {
	mu     sync.Mutex
	opened [][2]uuid.UUID
	err    error
}

func (o *openedWrapUps) OpenWrapUp(_ context.Context, callID, agentID uuid.UUID) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.err != nil {
		return o.err
	}
	o.opened = append(o.opened, [2]uuid.UUID{callID, agentID})
	return nil
}

func (o *openedWrapUps) all() [][2]uuid.UUID {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([][2]uuid.UUID(nil), o.opened...)
}

// A finished call always has an after-call record, opened when the work
// begins rather than when somebody remembers to file one. Without it, "nobody
// wrote this call up" and "the agent is still typing" are the same absence,
// and no report can tell them apart.
func TestAfterCallWorkOpensItsRecordAtOnce(t *testing.T) {
	t.Parallel()
	store := newFakeStore()
	agentID := uuid.Must(uuid.NewV7())
	store.profiles[agentID] = Profile{AgentID: agentID, CallcenterName: "agent-1001", ExtensionNumber: "1001"}
	ledger := &openedWrapUps{}
	svc := NewService(store, &fakeSwitch{up: true}, &fakePublisher{})
	svc.AttachWrapUps(ledger)
	ctx := context.Background()

	if _, err := svc.Login(ctx, agentID); err != nil {
		t.Fatal(err)
	}
	callID := uuid.Must(uuid.NewV7())
	if _, err := svc.StartWrapUp(ctx, agentID, callID); err != nil {
		t.Fatal(err)
	}

	opened := ledger.all()
	if len(opened) != 1 || opened[0] != [2]uuid.UUID{callID, agentID} {
		t.Fatalf("opened %v, want one record for the call that just ended (%s)", opened, callID)
	}
}

// An agent whose phone went away while they were writing up the call still
// files it, and the filing is still accepted. What they cannot be is READY —
// so the wrap-up ends in NOT_READY(DEVICE_LOST), which is where a device-loss
// release would have put them anyway.
//
// Refusing the completion instead would show the agent a rejection for work
// the ledger has already recorded, and leave them held in a wrap-up that is
// over.
func TestEndingWrapUpWithNoPhoneLandsInDeviceLostRatherThanFailing(t *testing.T) {
	t.Parallel()
	store := newFakeStore()
	agentID := uuid.Must(uuid.NewV7())
	store.profiles[agentID] = Profile{AgentID: agentID, CallcenterName: "agent-1001", ExtensionNumber: "1001"}
	svc := NewService(store, &fakeSwitch{up: true}, &fakePublisher{})
	ctx := context.Background()

	noteDevice(t, svc, "1001", true, true)
	if _, err := svc.Login(ctx, agentID); err != nil {
		t.Fatal(err)
	}
	callID := uuid.Must(uuid.NewV7())
	if _, err := svc.StartWrapUp(ctx, agentID, callID); err != nil {
		t.Fatal(err)
	}
	// The browser tab closed while the note was being typed.
	svc.ObserveDevice(ctx, "1001", SignalUnregistered)

	p, err := svc.EndWrapUp(ctx, agentID, callID)
	if err != nil {
		t.Fatalf("EndWrapUp() error = %v, want the completion to be accepted", err)
	}
	if p.CurrentState() != StateNotReady || p.Reason != ReasonDeviceLost {
		t.Errorf("presence = %s(%s), want NOT_READY(DEVICE_LOST)", p.CurrentState(), p.Reason)
	}
	if p.WrapUpCallID != nil {
		t.Error("the after-call work is over; the presence still names its call")
	}
}

type recordedDrafts struct {
	mu    sync.Mutex
	drafs [][2]uuid.UUID
	// parties is the leg each draft was told had just ended.
	parties []uuid.UUID
}

func (r *recordedDrafts) DraftWrapUp(callID, agentID, partyID uuid.UUID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.drafs = append(r.drafs, [2]uuid.UUID{callID, agentID})
	r.parties = append(r.parties, partyID)
}

func (r *recordedDrafts) all() [][2]uuid.UUID {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][2]uuid.UUID(nil), r.drafs...)
}

// The draft job starts once the record it will be written onto is open, for
// the call that just ended and the agent who ended it; and it does not start
// when the record could not be opened, because there is nowhere to write it.
func TestTheDraftStartsOnlyOnceTheRecordIsOpen(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		openErr error
		want    int
	}{
		{"the record opens", nil, 1},
		{"the record cannot be opened", errors.New("the database is down"), 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			store := newFakeStore()
			agentID := uuid.Must(uuid.NewV7())
			store.profiles[agentID] = Profile{AgentID: agentID, CallcenterName: "agent-1001", ExtensionNumber: "1001"}
			drafts := &recordedDrafts{}
			svc := NewService(store, &fakeSwitch{up: true}, &fakePublisher{})
			svc.AttachWrapUps(&openedWrapUps{err: c.openErr})
			svc.AttachDrafter(drafts)
			ctx := context.Background()
			if _, err := svc.Login(ctx, agentID); err != nil {
				t.Fatal(err)
			}
			callID := uuid.Must(uuid.NewV7())
			p, err := svc.StartWrapUp(ctx, agentID, callID)
			if err != nil || !p.IsInWrapUp() {
				t.Fatalf("StartWrapUp() = %+v, %v; after-call work must begin either way", p, err)
			}
			got := drafts.all()
			if len(got) != c.want {
				t.Fatalf("drafts started = %v, want %d", got, c.want)
			}
			if c.want == 1 && got[0] != [2]uuid.UUID{callID, agentID} {
				t.Errorf("draft for %v, want call %s agent %s", got[0], callID, agentID)
			}
		})
	}
}

// The switch path knows which party was the agent's leg and hands it to the
// draft job, so the agent's part of the transcript does not depend on the
// agent having spoken; the path with no leg to name hands over nothing.
func TestTheDraftIsToldWhichLegJustEnded(t *testing.T) {
	t.Parallel()
	store := newFakeStore()
	agentID := uuid.Must(uuid.NewV7())
	store.profiles[agentID] = Profile{AgentID: agentID, CallcenterName: "agent-1001", ExtensionNumber: "1001"}
	drafts := &recordedDrafts{}
	svc := NewService(store, &fakeSwitch{up: true}, &fakePublisher{})
	svc.AttachWrapUps(&openedWrapUps{})
	svc.AttachDrafter(drafts)
	ctx := context.Background()
	if _, err := svc.Login(ctx, agentID); err != nil {
		t.Fatal(err)
	}
	party := uuid.Must(uuid.NewV7())
	callID := uuid.Must(uuid.NewV7())
	svc.BeginAfterCallWork(ctx, agentID, callID, party)
	if _, err := svc.EndWrapUp(ctx, agentID, callID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.StartWrapUp(ctx, agentID, uuid.Must(uuid.NewV7())); err != nil {
		t.Fatal(err)
	}
	drafts.mu.Lock()
	defer drafts.mu.Unlock()
	if len(drafts.parties) != 2 || drafts.parties[0] != party || drafts.parties[1] != uuid.Nil {
		t.Errorf("parties handed to the draft job = %v, want [%s, nil]", drafts.parties, party)
	}
}
