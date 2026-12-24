// SPDX-License-Identifier: Apache-2.0

package agents

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
)

// A roster read while a sign-in is in flight, stored but not yet answered, must
// report the sign-in and leave it standing.
func TestARosterDuringLoginLeavesTheSignInStanding(t *testing.T) {
	t.Parallel()
	svc, hooked, _, _, agentID := newHookedService(t)
	ctx := context.Background()
	noteDevice(t, svc, "1001", true, true)

	saveEntered, releaseSave := make(chan struct{}), make(chan struct{})
	hooked.afterSave = func(call int) {
		if call == 1 {
			close(saveEntered)
			<-releaseSave
		}
	}

	loginDone := make(chan error, 1)
	go func() {
		_, err := svc.Login(ctx, agentID)
		loginDone <- err
	}()
	<-saveEntered

	rows, err := svc.Roster(ctx)
	if err != nil {
		t.Fatalf("Roster() error = %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("roster has %d rows, want 1", len(rows))
	}
	row := rows[0]
	if row.State != StateNotReady || row.Reason != ReasonLogin ||
		row.Extension != "1001" || row.EnteredAt.IsZero() ||
		row.Availability != AvailNotReady {
		t.Errorf("roster during sign-in = %+v, want the NOT_READY(LOGIN) row", row)
	}

	close(releaseSave)
	select {
	case err := <-loginDone:
		if err != nil {
			t.Fatalf("Login() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Login did not finish after the save hook released")
	}

	if p := presenceOf(t, svc, agentID); p.CurrentState() != StateNotReady {
		t.Errorf("presence after roster during Login = %+v, want NOT_READY", p)
	}
	if _, err := svc.Ready(ctx, agentID); err != nil {
		t.Errorf("Ready() after Login error = %v, want nil", err)
	}
}

// A roster read while Ready is in flight, stored but not yet answered, must
// report READY and leave it standing.
func TestARosterDuringReadyLeavesReadyStanding(t *testing.T) {
	t.Parallel()
	svc, hooked, _, _, agentID := newHookedService(t)
	ctx := context.Background()
	noteDevice(t, svc, "1001", true, true)

	saveEntered, releaseSave := make(chan struct{}), make(chan struct{})
	hooked.afterSave = func(call int) {
		if call == 2 {
			close(saveEntered)
			<-releaseSave
		}
	}
	if _, err := svc.Login(ctx, agentID); err != nil {
		t.Fatalf("Login() error = %v", err)
	}

	readyDone := make(chan error, 1)
	go func() {
		_, err := svc.Ready(ctx, agentID)
		readyDone <- err
	}()
	<-saveEntered

	rows, err := svc.Roster(ctx)
	if err != nil {
		t.Fatalf("Roster() error = %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("roster has %d rows, want 1", len(rows))
	}
	row := rows[0]
	if row.State != StateReady || row.Availability != AvailReady {
		t.Errorf("roster during Ready = %+v, want the READY row", row)
	}

	close(releaseSave)
	select {
	case err := <-readyDone:
		if err != nil {
			t.Fatalf("Ready() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Ready did not finish after the save hook released")
	}

	if p := presenceOf(t, svc, agentID); p.CurrentState() != StateReady {
		t.Errorf("presence after roster during Ready = %+v, want READY", p)
	}
}

// The other ordering: Roster is asked for before the transition starts and
// reads its rows after it finishes. The new state must win in the returned row.
func TestARosterReadBeforeReadyReportsReady(t *testing.T) {
	t.Parallel()
	svc, hooked, _, _, agentID := newHookedService(t)
	ctx := context.Background()
	noteDevice(t, svc, "1001", true, true)
	if _, err := svc.Login(ctx, agentID); err != nil {
		t.Fatalf("Login() error = %v", err)
	}

	readEntered, releaseRead := make(chan struct{}), make(chan struct{})
	hooked.onRoster = func() {
		close(readEntered)
		<-releaseRead
	}

	type result struct {
		rows []RosterEntry
		err  error
	}
	rosterDone := make(chan result, 1)
	go func() {
		rows, err := svc.Roster(ctx)
		rosterDone <- result{rows: rows, err: err}
	}()
	select {
	case <-readEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("Roster did not reach its read hook")
	}

	if _, err := svc.Ready(ctx, agentID); err != nil {
		close(releaseRead)
		t.Fatalf("Ready() while Roster paused error = %v", err)
	}
	close(releaseRead)

	select {
	case got := <-rosterDone:
		if got.err != nil {
			t.Fatalf("Roster() error = %v", got.err)
		}
		if len(got.rows) != 1 {
			t.Fatalf("roster has %d rows, want 1", len(got.rows))
		}
		row := got.rows[0]
		if row.State != StateReady || row.Availability != AvailReady {
			t.Errorf("roster read before Ready = %+v, want READY", row)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Roster did not finish after the read hook released")
	}
	if p := presenceOf(t, svc, agentID); p.CurrentState() != StateReady {
		t.Errorf("presence after Ready during paused Roster = %+v, want READY", p)
	}
}

// An agent this process has never heard of, or has only read once, must not
// make the roster return an empty state: the stored row supplies everything
// about where the agent stands, and reading it leaves nothing in memory.
func TestARosterReportsStoredStateForAgentsMemoryDoesNotKnow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	enteredAt := time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)
	callID := uuid.Must(uuid.NewV7())

	nothingInMemory := func(t *testing.T, svc *Service, agentID uuid.UUID) {
		t.Helper()
		svc.mu.Lock()
		defer svc.mu.Unlock()
		if _, present := svc.onCall[agentID]; present {
			t.Error("Roster inserted an agent memory had not seen")
		}
		if len(svc.lastAtExtension) != 0 {
			t.Errorf("Roster wrote the stored row into memory: %v", svc.lastAtExtension)
		}
	}
	tests := []struct {
		name  string
		seed  func(t *testing.T, svc *Service, agentID uuid.UUID)
		check func(t *testing.T, svc *Service, agentID uuid.UUID)
	}{
		{
			name:  "not in memory",
			seed:  func(*testing.T, *Service, uuid.UUID) {},
			check: nothingInMemory,
		},
		{
			name: "zero-value presence",
			seed: func(t *testing.T, svc *Service, agentID uuid.UUID) {
				_ = presenceOf(t, svc, agentID)
			},
			check: nothingInMemory,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			svc, store, _, _, agentID := newHookedService(t)
			noteDevice(t, svc, "1001", true, true)
			store.mu.Lock()
			store.presence[agentID] = Presence{
				State: StateNotReady, Reason: ReasonBreak,
				ExtensionNumber: "1001", EnteredAt: enteredAt,
				WrapUpCallID: &callID,
			}
			store.mu.Unlock()
			tc.seed(t, svc, agentID)

			rows, err := svc.Roster(ctx)
			if err != nil {
				t.Fatalf("Roster() error = %v", err)
			}
			if len(rows) != 1 {
				t.Fatalf("roster has %d rows, want 1", len(rows))
			}
			row := rows[0]
			if row.State != StateNotReady || row.Reason != ReasonBreak ||
				row.Extension != "1001" || !row.EnteredAt.Equal(enteredAt) ||
				row.WrapUpCallID == nil || *row.WrapUpCallID != callID ||
				row.Availability != AvailNotReady {
				t.Errorf("roster row = %+v, want the stored NOT_READY(BREAK) row", row)
			}
			tc.check(t, svc, agentID)
		})
	}
}

// A zero-value placeholder can still hold observed call facts, which the
// database row never carries; using the row for state must keep them.
func TestARosterKeepsObservedCallFactsOnAZeroValuePresence(t *testing.T) {
	t.Parallel()
	svc, store, _, _, agentID := newHookedService(t)
	ctx := context.Background()
	noteDevice(t, svc, "1001", true, true)
	enteredAt := time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)
	store.mu.Lock()
	store.presence[agentID] = Presence{
		State: StateNotReady, Reason: ReasonBreak,
		ExtensionNumber: "1001", EnteredAt: enteredAt,
	}
	store.mu.Unlock()
	_ = presenceOf(t, svc, agentID)
	callID := uuid.Must(uuid.NewV7())
	svc.SetOnCall(ctx, agentID, true, callID, "leg")

	rows, err := svc.Roster(ctx)
	if err != nil {
		t.Fatalf("Roster() error = %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("roster has %d rows, want 1", len(rows))
	}
	row := rows[0]
	if row.State != StateNotReady || row.Reason != ReasonBreak ||
		row.Extension != "1001" || !row.EnteredAt.Equal(enteredAt) {
		t.Errorf("roster row state fields = %+v, want the stored NOT_READY(BREAK) row", row)
	}
	if !row.IsOnCall || row.CurrentCallID == nil || *row.CurrentCallID != callID ||
		row.Availability != AvailOnCall {
		t.Errorf("roster row call facts = %+v, want the observed on-call facts", row)
	}
}

// Two calls that merge leave one id, and the roster names it: a supervisor
// listens in by the id it hands them. The leg is the same leg, so one ending
// takes the agent off the call.
func TestARosterNamesTheCallAMergeKept(t *testing.T) {
	t.Parallel()
	svc, _, _, _, agentID := newHookedService(t)
	ctx := context.Background()
	absorbed, kept := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	svc.SetOnCall(ctx, agentID, true, absorbed, "leg")
	svc.SetOnCall(ctx, agentID, true, kept, "leg")
	rows, err := svc.Roster(ctx)
	if err != nil || len(rows) != 1 {
		t.Fatalf("Roster() = %d rows, error %v, want 1 row", len(rows), err)
	}
	if got := rows[0].CurrentCallID; got == nil || *got != kept {
		t.Errorf("currentCallId = %v, want the kept call %s", got, kept)
	}
	svc.SetOnCall(ctx, agentID, false, kept, "leg")
	rows, err = svc.Roster(ctx)
	if err != nil || len(rows) != 1 {
		t.Fatalf("Roster() = %d rows, error %v, want 1 row", len(rows), err)
	}
	if rows[0].IsOnCall || rows[0].CurrentCallID != nil {
		t.Errorf("after the leg ended the roster still has the agent on %v", rows[0].CurrentCallID)
	}
}

// A roster read while after-call work is in flight, stored but not yet
// answered, must report NOT_READY(AFTER_CALL_WORK) with its call id.
func TestARosterDuringWrapUpReportsTheLiveWrapUpCallID(t *testing.T) {
	t.Parallel()
	svc, hooked, _, _, agentID := newHookedService(t)
	ctx := context.Background()
	noteDevice(t, svc, "1001", true, true)

	saveEntered, releaseSave := make(chan struct{}), make(chan struct{})
	hooked.afterSave = func(call int) {
		if call == 3 {
			close(saveEntered)
			<-releaseSave
		}
	}
	if _, err := svc.Login(ctx, agentID); err != nil {
		t.Fatalf("Login() error = %v", err)
	}
	if _, err := svc.Ready(ctx, agentID); err != nil {
		t.Fatalf("Ready() error = %v", err)
	}

	callID := uuid.Must(uuid.NewV7())
	wrapUpDone := make(chan error, 1)
	go func() {
		_, err := svc.StartWrapUp(ctx, agentID, callID)
		wrapUpDone <- err
	}()
	<-saveEntered

	rows, err := svc.Roster(ctx)
	if err != nil {
		t.Fatalf("Roster() error = %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("roster has %d rows, want 1", len(rows))
	}
	row := rows[0]
	if row.State != StateNotReady || row.Reason != ReasonAfterCallWork {
		t.Errorf("roster during wrap-up = %+v, want NOT_READY(AFTER_CALL_WORK)", row)
	}
	if row.WrapUpCallID == nil || *row.WrapUpCallID != callID {
		t.Errorf("roster wrapUpCallId = %v, want %s", row.WrapUpCallID, callID)
	}

	close(releaseSave)
	select {
	case err := <-wrapUpDone:
		if err != nil {
			t.Fatalf("StartWrapUp() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("StartWrapUp did not finish after the save hook released")
	}
}
