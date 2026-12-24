// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pressly/goose/v3"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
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

// A row written while its call was up says when the call ends at the latest.
// The wait for its recording counts from there, then from the real end once
// that is seen, on whichever instance reads it.
func TestTheWaitCountsFromTheCallsEndNotFromARowWrittenWhileItWasUp(t *testing.T) {
	handedOn := time.Now().Truncate(time.Millisecond)
	// provisional is a row written as the call is handed on, with a switch
	// maximum of an hour; read reads it the given time after that.
	provisional := func(t *testing.T) (callID uuid.UUID, ledger *LedgerStore,
		read func(*LedgerStore, time.Duration) string, st *Store) {

		t.Helper()
		st, ctx := liveStore(t)
		ledger = st.Ledger()
		callID = uuid.Must(uuid.NewV7())
		row := aCDR(callID, handedOn, 30)
		row.IsRecordingStarted, row.CallEndsByAt = true, handedOn.Add(time.Hour)
		if err := ledger.InsertCDR(ctx, row); err != nil {
			t.Fatal(err)
		}
		read = func(l *LedgerStore, after time.Duration) string {
			t.Helper()
			l.SetClock(func() time.Time { return handedOn.Add(after) })
			got, err := l.GetCDR(ctx, callID)
			if err != nil {
				t.Fatal(err)
			}
			return got.RecordingState
		}
		return callID, ledger, read, st
	}
	type at struct {
		after time.Duration
		want  string
	}
	check := func(t *testing.T, ledger *LedgerStore, read func(*LedgerStore, time.Duration) string, reads ...at) {
		t.Helper()
		for _, r := range reads {
			if got := read(ledger, r.after); got != r.want {
				t.Errorf("%s after the hand-over = %s, want %s", r.after, got, r.want)
			}
		}
	}

	t.Run("no final row ever comes", func(t *testing.T) {
		_, ledger, read, st := provisional(t)
		reads := []at{{0, "PENDING"}, {11 * time.Minute, "PENDING"}, {70 * time.Minute, "PENDING"},
			{70*time.Minute + time.Millisecond, "FAILED"}}
		check(t, ledger, read, reads...)
		// Another instance, or this one restarted, knows nothing of the call
		// and answers the same.
		check(t, st.Ledger(), read, reads...)
	})

	t.Run("the call is seen to end", func(t *testing.T) {
		callID, ledger, read, _ := provisional(t)
		if err := ledger.MarkCallEnded(context.Background(), callID, handedOn.Add(30*time.Minute)); err != nil {
			t.Fatal(err)
		}
		check(t, ledger, read, at{40 * time.Minute, "PENDING"}, at{40*time.Minute + time.Millisecond, "FAILED"})
	})

	t.Run("the final row replaces it", func(t *testing.T) {
		callID, ledger, read, _ := provisional(t)
		final := aCDR(callID, handedOn.Add(30*time.Minute), 30)
		if err := ledger.InsertCDR(context.Background(), final); err != nil {
			t.Fatal(err)
		}
		check(t, ledger, read, at{40 * time.Minute, "PENDING"}, at{40*time.Minute + time.Millisecond, "FAILED"})
	})
}

// Seeing a call end says nothing about a row that was not written while the
// call was up.
func TestARowWrittenAsItsCallEndedKeepsItsOwnEnd(t *testing.T) {
	st, ctx := liveStore(t)
	ledger := st.Ledger()
	callID := uuid.Must(uuid.NewV7())
	if err := ledger.InsertCDR(ctx, aCDR(callID, time.Now(), 30)); err != nil {
		t.Fatal(err)
	}
	if err := ledger.MarkCallEnded(ctx, callID, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	got, err := ledger.GetCDR(ctx, callID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.CallEndsByAt.IsZero() {
		t.Errorf("a final row was given a call end of its own: %s", got.CallEndsByAt)
	}
}

// A stored object counts whether or not the row was flagged for it: the flag is
// not written again when its write fails, and matches no row when the object is
// booked first.
func TestAStoredObjectCountsWithoutTheRowsFlag(t *testing.T) {
	for _, tc := range []struct {
		name          string
		isBookedFirst bool
	}{{"the row is never flagged", false}, {"the object is booked before the row exists", true}} {
		t.Run(tc.name, func(t *testing.T) {
			st, ctx := liveStore(t)
			ledger := st.Ledger()
			sub, err := st.Webhooks().Create(ctx, WebhookSubscriptionWrite{
				Name: "crm", URL: "https://crm.example.com/cdr", IsEnabled: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			callID := uuid.Must(uuid.NewV7())
			// Long past the wait, so that only the object can say STORED.
			row := aCDR(callID, time.Now().Add(-time.Hour), 30)
			row.IsRecordingStarted = true
			book := func() {
				t.Helper()
				if _, err := ledger.InsertRecording(ctx, Recording{CallID: callID, Backend: "FS",
					ObjectKey: callID.String() + ".wav", SizeBytes: 16044, DurationSec: 1}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.isBookedFirst {
				book()
			}
			if err := ledger.InsertCDR(ctx, row); err != nil {
				t.Fatal(err)
			}
			if !tc.isBookedFirst {
				book()
			}

			check := func(where string, got CDR) {
				t.Helper()
				if !got.HasRecording || got.RecordingState != "STORED" {
					t.Errorf("%s: hasRecording=%v recordingState=%s, want true STORED",
						where, got.HasRecording, got.RecordingState)
				}
			}
			one, err := ledger.GetCDR(ctx, callID)
			if err != nil {
				t.Fatal(err)
			}
			check("one call", one)
			page, err := ledger.ListCDRs(ctx, CDRFilter{})
			if err != nil || len(page.Items) != 1 {
				t.Fatalf("list = %d items, %v", len(page.Items), err)
			}
			check("the listing", page.Items[0])
			batch, err := ledger.ExportCDRs(CDRFilter{}).Next(ctx)
			if err != nil || len(batch) != 1 {
				t.Fatalf("export = %d items, %v", len(batch), err)
			}
			check("the export", batch[0])

			if !tc.isBookedFirst {
				return
			}
			queued, err := st.Webhooks().Deliveries(ctx, sub.SubscriptionID, 10)
			if err != nil || len(queued) != 1 {
				t.Fatalf("%d deliveries, %v", len(queued), err)
			}
			if got := deliveredRecording(t, st, callID); !got[0].HasRecording || got[0].RecordingState != "STORED" {
				t.Errorf("delivery = %+v, want hasRecording and STORED", got[0])
			}
		})
	}
}

// The delivery a lead judgement releases is rebuilt from the row, and counts
// the stored object the same way.
func TestAJudgedDeliveryCountsAStoredObjectWithoutTheRowsFlag(t *testing.T) {
	e := openJudged(t, bothLeads)
	_, contacts := e.campaign(t, "Recorded", "7", 1, nil)
	ctx := context.Background()
	a := e.call(t, contacts[0], campaign.LeadHigh, nil)
	if _, err := e.ledger.InsertRecording(ctx, Recording{CallID: a.CallID, Backend: "FS",
		ObjectKey: a.CallID.String() + ".wav", SizeBytes: 16044, DurationSec: 1}); err != nil {
		t.Fatal(err)
	}
	if _, applied, err := e.judges.ApplyLeadVerdict(ctx, a.CallID, campaign.VerdictConfirmed,
		"yes", ""); err != nil || !applied {
		t.Fatalf("apply: %v, %v", applied, err)
	}
	got := deliveredRecording(t, e.st, a.CallID)
	if len(got) != 1 || !got[0].HasRecording || got[0].RecordingState != "STORED" {
		t.Errorf("released delivery = %+v, want hasRecording and STORED", got)
	}
}
