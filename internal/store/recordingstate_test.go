// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pressly/goose/v3"
)

// A row's recordingState is derived from the fact that a recording started,
// whether an object is stored, and how long ago the call ended (#538).
func TestRecordingStateIsDerivedFromTheFactTheObjectAndTheClock(t *testing.T) {
	ended := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	for _, age := range []struct {
		name    string
		elapsed time.Duration
		isOver  bool
	}{
		{"as the call ends", 0, false},
		{"just before the bound", 10*time.Minute - time.Millisecond, false},
		{"at the bound", 10 * time.Minute, false},
		{"just after the bound", 10*time.Minute + time.Millisecond, true},
		{"a day later", 24 * time.Hour, true},
	} {
		waiting := "PENDING"
		if age.isOver {
			waiting = "FAILED"
		}
		for _, tc := range []struct {
			isStarted, hasRecording bool
			want                    string
		}{
			{false, false, "NONE"},
			{false, true, "STORED"},
			{true, false, waiting},
			{true, true, "STORED"},
		} {
			got := recordingStateAt(tc.isStarted, tc.hasRecording, ended, ended.Add(age.elapsed))
			if got != tc.want {
				t.Errorf("%s: started=%v hasRecording=%v: %s, want %s",
					age.name, tc.isStarted, tc.hasRecording, got, tc.want)
			}
		}
	}
}

// deliveredRecording is what each queued delivery of a call says about its
// recording, oldest revision first.
func deliveredRecording(t *testing.T, st *Store, callID uuid.UUID) (out []struct {
	HasRecording   bool   `json:"hasRecording"`
	RecordingState string `json:"recordingState"`
}) {
	t.Helper()
	rows, err := st.Pool.Query(context.Background(),
		`SELECT payload FROM webhook_deliveries WHERE call_id = $1 ORDER BY revision`, callID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var payload []byte
		if err := rows.Scan(&payload); err != nil {
			t.Fatal(err)
		}
		out = append(out, struct {
			HasRecording   bool   `json:"hasRecording"`
			RecordingState string `json:"recordingState"`
		}{})
		if err := json.Unmarshal(payload, &out[len(out)-1]); err != nil {
			t.Fatal(err)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// Once a row knows that a recording started, a fuller row that does not carry
// the fact keeps it, and the delivery of that correction says what the row says
// (#538).
func TestARecordingStartSurvivesALaterWriteThatDoesNotCarryIt(t *testing.T) {
	st, ctx := liveStore(t)
	ledger := st.Ledger()
	sub, err := st.Webhooks().Create(ctx, WebhookSubscriptionWrite{
		Name: "crm", URL: "https://crm.example.com/cdr", IsEnabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	callID := uuid.Must(uuid.NewV7())
	ended := time.Now().Add(-time.Minute).Truncate(time.Millisecond)
	// write replaces the row with one that ends later; its delivery is settled
	// so that the next one is a revision of its own.
	write := func(endedAfter time.Duration, isStarted bool) {
		t.Helper()
		row := aCDR(callID, ended.Add(endedAfter), 30)
		row.IsRecordingStarted = isStarted
		if err := ledger.InsertCDR(ctx, row); err != nil {
			t.Fatal(err)
		}
		queued, err := st.Webhooks().Deliveries(ctx, sub.SubscriptionID, 10)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range queued {
			if d.Status == DeliveryPending {
				if err := st.Webhooks().MarkDelivered(ctx, d.DeliveryID, 0, 200); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	read := func() string {
		t.Helper()
		got, err := ledger.GetCDR(ctx, callID)
		if err != nil {
			t.Fatal(err)
		}
		return got.RecordingState
	}

	write(0, true)
	if got := read(); got != "PENDING" {
		t.Fatalf("a row written with the fact reads %s, want PENDING", got)
	}
	write(time.Second, false)
	if got := read(); got != "PENDING" {
		t.Errorf("after a later write without the fact the row reads %s, want PENDING", got)
	}
	if err := ledger.MarkRecorded(ctx, callID); err != nil {
		t.Fatal(err)
	}
	write(2*time.Second, false)
	if got := read(); got != "STORED" {
		t.Errorf("after the object was stored the row reads %s, want STORED", got)
	}

	got := deliveredRecording(t, st, callID)
	want := []struct {
		hasRecording bool
		state        string
	}{{false, "PENDING"}, {false, "PENDING"}, {true, "STORED"}}
	if len(got) != len(want) {
		t.Fatalf("deliveries = %d, want %d", len(got), len(want))
	}
	for i, w := range want {
		if got[i].HasRecording != w.hasRecording || got[i].RecordingState != w.state {
			t.Errorf("revision %d says hasRecording=%v recordingState=%s, want %v %s",
				i+1, got[i].HasRecording, got[i].RecordingState, w.hasRecording, w.state)
		}
	}
}

// A recording that starts after the row was written is noted on it; a call with
// no row is left without one.
func TestARecordingStartIsNotedOnARowAlreadyWritten(t *testing.T) {
	st, ctx := liveStore(t)
	ledger := st.Ledger()
	callID := uuid.Must(uuid.NewV7())

	if err := ledger.MarkRecordingStarted(ctx, callID); err != nil {
		t.Fatalf("a call with no row yet: %v", err)
	}
	if isWritten, err := ledger.HasCDR(ctx, callID); err != nil || isWritten {
		t.Fatalf("noting a start made a row: %v, %v", isWritten, err)
	}
	if err := ledger.InsertCDR(ctx, aCDR(callID, time.Now(), 30)); err != nil {
		t.Fatal(err)
	}
	read := func() string {
		t.Helper()
		got, err := ledger.GetCDR(ctx, callID)
		if err != nil {
			t.Fatal(err)
		}
		return got.RecordingState
	}
	if got := read(); got != "NONE" {
		t.Fatalf("a row with no recording reads %s, want NONE", got)
	}
	if err := ledger.MarkRecordingStarted(ctx, callID); err != nil {
		t.Fatal(err)
	}
	if got := read(); got != "PENDING" {
		t.Errorf("after the recording started the row reads %s, want PENDING", got)
	}
}

// Rows written before 00060 have no fact: STORED when an object was stored,
// otherwise NONE, however recently they ended.
func TestMigrationLeavesEarlierCallsStoredOrNone(t *testing.T) {
	dsn := scratchDB(t)
	db := openScratch(t, dsn)
	gooseFor(t)
	ctx := context.Background()

	if err := goose.UpToContext(ctx, db, "migrations", 59); err != nil {
		t.Fatalf("migrating to 59 failed: %v", err)
	}
	stored, plain := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	for id, hasRecording := range map[uuid.UUID]bool{stored: true, plain: false} {
		if _, err := db.ExecContext(ctx, `
			INSERT INTO cdrs (call_id, started_at, ended_at, call_type, status, has_recording)
			VALUES ($1, now() - interval '1 minute', now(), 'OUTBOUND', 'ANSWERED', $2)`,
			id, hasRecording); err != nil {
			t.Fatalf("seed a call: %v", err)
		}
	}
	if err := goose.UpToContext(ctx, db, "migrations", 60); err != nil {
		t.Fatalf("migrating a database holding calls failed: %v", err)
	}
	st, err := Open(ctx, dsn, 2)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	for id, want := range map[uuid.UUID]string{stored: "STORED", plain: "NONE"} {
		got, err := st.Ledger().GetCDR(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.RecordingState != want {
			t.Errorf("hasRecording=%v reads %s, want %s", got.HasRecording, got.RecordingState, want)
		}
	}
	if err := goose.DownToContext(ctx, db, "migrations", 59); err != nil {
		t.Fatalf("rolling 60 back failed: %v", err)
	}
}
