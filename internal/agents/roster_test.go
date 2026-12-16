// SPDX-License-Identifier: Apache-2.0

package agents

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
)

// A roster read while a sign-in is being persisted must report the in-flight
// sign-in and leave it standing: the stored row still says LOGGED_OUT, and
// copying it back would reject the agent's Ready as "not logged in".
func TestARosterDuringLoginLeavesTheSignInStanding(t *testing.T) {
	t.Parallel()
	svc, hooked, _, _, agentID := newHookedService(t)
	ctx := context.Background()
	svc.NoteDevice("1001", true, true)

	saveEntered, releaseSave := make(chan struct{}), make(chan struct{})
	hooked.saveHook = func(call int) error {
		if call == 1 {
			close(saveEntered)
			<-releaseSave
		}
		return nil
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
		t.Errorf("roster during sign-in = %+v, want the live NOT_READY(LOGIN) row", row)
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

	if p := svc.Presence(agentID); p.CurrentState() != StateNotReady {
		t.Errorf("presence after roster during Login = %+v, want NOT_READY", p)
	}
	if _, err := svc.Ready(ctx, agentID); err != nil {
		t.Errorf("Ready() after Login error = %v, want nil", err)
	}
}

// A roster read while Ready is being persisted must report READY and leave it
// standing: the stored row still says NOT_READY.
func TestARosterDuringReadyLeavesReadyStanding(t *testing.T) {
	t.Parallel()
	svc, hooked, _, _, agentID := newHookedService(t)
	ctx := context.Background()
	svc.NoteDevice("1001", true, true)

	saveEntered, releaseSave := make(chan struct{}), make(chan struct{})
	hooked.saveHook = func(call int) error {
		if call == 2 {
			close(saveEntered)
			<-releaseSave
		}
		return nil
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
		t.Errorf("roster during Ready = %+v, want the live READY row", row)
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

	if p := svc.Presence(agentID); p.CurrentState() != StateReady {
		t.Errorf("presence after roster during Ready = %+v, want READY", p)
	}
}

// The other ordering: Roster reads its stored rows before the transition
// starts and takes the lock after it finishes. The live state must still win,
// both in memory and in the returned row.
func TestARosterReadBeforeReadyReportsReady(t *testing.T) {
	t.Parallel()
	svc, hooked, _, _, agentID := newHookedService(t)
	ctx := context.Background()
	svc.NoteDevice("1001", true, true)
	if _, err := svc.Login(ctx, agentID); err != nil {
		t.Fatalf("Login() error = %v", err)
	}

	readEntered, releaseRead := make(chan struct{}), make(chan struct{})
	hooked.afterRoster = func() {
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
	if p := svc.Presence(agentID); p.CurrentState() != StateReady {
		t.Errorf("presence after Ready during paused Roster = %+v, want READY", p)
	}
}

// Memory with no entry, or only a zero-value placeholder from an earlier
// read, must not make the roster return an empty state: the stored row still
// supplies everything about where the agent stands.
func TestARosterReportsStoredStateForAgentsMemoryDoesNotKnow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	enteredAt := time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)
	callID := uuid.Must(uuid.NewV7())

	tests := []struct {
		name  string
		seed  func(svc *Service, agentID uuid.UUID)
		check func(t *testing.T, svc *Service, agentID uuid.UUID)
	}{
		{
			name: "not in memory",
			seed: func(*Service, uuid.UUID) {},
			check: func(t *testing.T, svc *Service, agentID uuid.UUID) {
				t.Helper()
				svc.mu.Lock()
				_, present := svc.live[agentID]
				svc.mu.Unlock()
				if present {
					t.Error("Roster inserted an agent memory had not seen")
				}
			},
		},
		{
			name: "zero-value presence",
			seed: func(svc *Service, agentID uuid.UUID) {
				_ = svc.Presence(agentID)
			},
			check: func(t *testing.T, svc *Service, agentID uuid.UUID) {
				t.Helper()
				svc.mu.Lock()
				p := svc.live[agentID]
				var state State
				if p != nil {
					state = p.State
				}
				svc.mu.Unlock()
				if state != "" {
					t.Errorf("Roster wrote the stored row into the zero-value presence: %q", state)
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			svc, store, _, _, agentID := newHookedService(t)
			svc.NoteDevice("1001", true, true)
			store.mu.Lock()
			store.presence[agentID] = Presence{
				State: StateNotReady, Reason: ReasonBreak,
				ExtensionNumber: "1001", EnteredAt: enteredAt,
				WrapUpCallID: &callID,
			}
			store.mu.Unlock()
			tc.seed(svc, agentID)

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
	svc.NoteDevice("1001", true, true)
	enteredAt := time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)
	store.mu.Lock()
	store.presence[agentID] = Presence{
		State: StateNotReady, Reason: ReasonBreak,
		ExtensionNumber: "1001", EnteredAt: enteredAt,
	}
	store.mu.Unlock()
	_ = svc.Presence(agentID)
	callID := uuid.Must(uuid.NewV7())
	svc.SetOnCall(ctx, agentID, true, callID)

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

// A roster read while after-call work is being persisted must report the live
// NOT_READY(AFTER_CALL_WORK) with its call id, not the stored READY row.
func TestARosterDuringWrapUpReportsTheLiveWrapUpCallID(t *testing.T) {
	t.Parallel()
	svc, hooked, _, _, agentID := newHookedService(t)
	ctx := context.Background()
	svc.NoteDevice("1001", true, true)

	saveEntered, releaseSave := make(chan struct{}), make(chan struct{})
	hooked.saveHook = func(call int) error {
		if call == 3 {
			close(saveEntered)
			<-releaseSave
		}
		return nil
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
