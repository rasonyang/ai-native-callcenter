// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/recording"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/testdb"
)

// What a CDR says about its recording while the recording is on its way, on a
// real ledger and a spool (#538). Set AICC_TEST_DATABASE_URL (see
// internal/testdb) and these run; without it they skip.

type stateRig struct {
	st      *store.Store
	storage *spoolStorage
	metrics *metricsCapture
}

func newStateRig(t *testing.T) *stateRig {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.ScratchDSN(t, "recordingstate"), 4)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(st.Close)
	if err := st.Migrate(ctx, nil, nil); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return &stateRig{st: st, storage: &spoolStorage{root: t.TempDir()}, metrics: &metricsCapture{}}
}

// assembler is one application process on the rig's ledger and spool. Its
// clock is the returned one, moved by hand.
func (r *stateRig) assembler(storage RecordingStorage) (*CDRAssembler, *time.Time) {
	now := time.Now()
	a := NewCDRAssembler(r.st.Ledger(), staticQueues{}, storage, slog.New(&logCapture{}))
	a.flushWait = 0
	a.SetRecordingMetrics(r.metrics)
	a.now = func() time.Time { return now }
	return a, &now
}

// finishRecorded ends a recorded call now.
func finishRecorded(a *CDRAssembler, callID uuid.UUID) {
	ended := time.Now()
	a.CallFinished(Snapshot{CallID: callID, CallType: events.CallTypeInbound,
		CreatedAt: ended.Add(-time.Minute), EndedAt: &ended, IsRecordingStarted: true})
}

func (r *stateRig) spool(t *testing.T, callID uuid.UUID) {
	t.Helper()
	full := filepath.Join(r.storage.root, filepath.FromSlash(
		recording.Key(time.Now().Add(-time.Minute), callID.String())))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, make([]byte, 64044), 0o644); err != nil {
		t.Fatal(err)
	}
}

// state reads the row, waiting for it to appear: the assembler writes it on its
// own goroutine.
func (r *stateRig) state(t *testing.T, callID uuid.UUID) string {
	t.Helper()
	var got store.CDR
	waitFor(t, func() bool {
		var err error
		got, err = r.st.Ledger().GetCDR(context.Background(), callID)
		return err == nil
	})
	return got.RecordingState
}

// endedEarlier moves the row's end back, which to a reader is the clock moved
// on.
func (r *stateRig) endedEarlier(t *testing.T, callID uuid.UUID, by time.Duration) {
	t.Helper()
	if _, err := r.st.Pool.Exec(context.Background(),
		`UPDATE cdrs SET ended_at = ended_at - make_interval(secs => $2) WHERE call_id = $1`,
		callID, by.Seconds()); err != nil {
		t.Fatal(err)
	}
}

func TestACallWhoseFileIsMissingReadsPendingThenFailed(t *testing.T) {
	r := newStateRig(t)
	a, now := r.assembler(r.storage)
	callID := uuid.Must(uuid.NewV7())

	finishRecorded(a, callID)
	waitFor(t, func() bool { return r.metrics.total() == 1 })
	if got := r.state(t, callID); got != "PENDING" {
		t.Errorf("first read = %s, want PENDING", got)
	}
	r.endedEarlier(t, callID, 11*time.Minute)
	if got := r.state(t, callID); got != "FAILED" {
		t.Errorf("after the bound = %s, want FAILED", got)
	}

	// The file turns up late: the sweep books it and the object wins.
	r.spool(t, callID)
	*now = now.Add(time.Hour)
	a.SweepSpool(context.Background())
	if got := r.state(t, callID); got != "STORED" {
		t.Errorf("stored after the bound = %s, want STORED", got)
	}
}

func TestACallTheStoreRefusesUntilTheSweepGivesUpReadsFailedAndCanStillBeStored(t *testing.T) {
	r := newStateRig(t)
	r.storage.ingestErr = errors.New("connection refused")
	a, now := r.assembler(r.storage)
	callID := uuid.Must(uuid.NewV7())
	r.spool(t, callID)

	finishRecorded(a, callID)
	waitFor(t, func() bool { return r.storage.ingestCount() == 1 })
	if got := r.state(t, callID); got != "PENDING" {
		t.Errorf("first read = %s, want PENDING", got)
	}
	// The hangup's own claim is let go a moment after its attempt; a pass that
	// finds it held tries nothing, so passes run until the sweep has made every
	// attempt it has.
	waitFor(t, func() bool {
		*now = now.Add(2 * time.Hour)
		a.SweepSpool(context.Background())
		return r.storage.ingestCount() == 1+spoolMaxAttempts
	})
	*now = now.Add(2 * time.Hour)
	a.SweepSpool(context.Background())
	if got := r.storage.ingestCount(); got != 1+spoolMaxAttempts {
		t.Fatalf("attempts = %d, want the sweep to have given up at %d", got, 1+spoolMaxAttempts)
	}
	r.endedEarlier(t, callID, 11*time.Minute)
	if got := r.state(t, callID); got != "FAILED" {
		t.Errorf("after the bound = %s, want FAILED", got)
	}

	// The store is back and the application restarted, which resets the
	// sweep's count.
	r.storage.mu.Lock()
	r.storage.ingestErr = nil
	r.storage.mu.Unlock()
	restarted, later := r.assembler(r.storage)
	*later = later.Add(time.Hour)
	restarted.SweepSpool(context.Background())
	if got := r.state(t, callID); got != "STORED" {
		t.Errorf("stored after the bound = %s, want STORED", got)
	}
}

func TestARestartBetweenTheHangupAndTheBookingReadsPendingThenStored(t *testing.T) {
	r := newStateRig(t)
	callID := uuid.Must(uuid.NewV7())
	r.spool(t, callID)
	// The first process writes the row and dies before it books anything: its
	// storage never has the file.
	dying, _ := r.assembler(&spoolStorage{root: t.TempDir()})
	finishRecorded(dying, callID)
	if got := r.state(t, callID); got != "PENDING" {
		t.Errorf("first read = %s, want PENDING", got)
	}

	restarted, later := r.assembler(r.storage)
	*later = later.Add(time.Hour)
	restarted.SweepSpool(context.Background())
	if got := r.state(t, callID); got != "STORED" {
		t.Errorf("after the sweep = %s, want STORED", got)
	}
}

// With no recording storage there will be no recording, so there is nothing to
// wait for.
func TestWithoutRecordingStorageACallReadsNone(t *testing.T) {
	r := newStateRig(t)
	a, _ := r.assembler(nil)
	callID := uuid.Must(uuid.NewV7())
	finishRecorded(a, callID)
	if got := r.state(t, callID); got != "NONE" {
		t.Errorf("first read = %s, want NONE", got)
	}
	r.endedEarlier(t, callID, time.Hour)
	if got := r.state(t, callID); got != "NONE" {
		t.Errorf("an hour on = %s, want NONE", got)
	}
}

// The reader a bot session takes at its start answers when the session ends,
// which is when the registry has let go of the call, and also when the session
// started before the registry held the call.
func TestTheRecordingStartReaderOutlivesTheCall(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		isTrackedFirst bool
	}{{"taken while the call is tracked", true}, {"taken before the call is tracked", false}} {
		t.Run(tc.name, func(t *testing.T) {
			registry := NewRegistry(nil)
			t.Cleanup(registry.Shutdown)
			callID := uuid.Must(uuid.NewV7())
			create := func() {
				if _, err := registry.CreateCall(t.Context(), callID, events.CallTypeInbound, "en",
					true, time.Now()); err != nil {
					t.Fatal(err)
				}
				if err := registry.BindChannel("rec-chan", callID); err != nil {
					t.Fatal(err)
				}
				if err := registry.Do(callID, func(c *Call) {
					c.AddParty("rec-chan", "+15550100", time.Now())
				}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.isTrackedFirst {
				create()
			}
			isStarted, _ := registry.RecordingFactsOf(callID)
			if !tc.isTrackedFirst {
				create()
			}
			if isStarted() {
				t.Fatal("a call that has not started recording says it has")
			}
			registry.Dispatch(SwitchEvent{Kind: KindRecordStart, ChannelID: "rec-chan", OccurredAt: time.Now()})
			waitFor(t, isStarted)
			registry.Dispatch(SwitchEvent{Kind: KindChannelHangup, ChannelID: "rec-chan", OccurredAt: time.Now()})
			waitFor(t, func() bool { return !registry.IsLive(callID) })
			if !isStarted() {
				t.Error("the reader forgot the start once the registry let go of the call")
			}
		})
	}
}

// How long a call may still be up: the switch's maximum from now until the call
// finishes, then not at all. A call the registry does not hold cannot be told
// to have finished.
func TestTheCallEndReaderSaysHowLongTheCallMayStillBeUp(t *testing.T) {
	t.Parallel()
	registry := NewRegistry(nil)
	t.Cleanup(registry.Shutdown)
	registry.MaxCallSpan = time.Hour
	callID := uuid.Must(uuid.NewV7())
	now := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)

	_, endsBy := registry.RecordingFactsOf(callID)
	if got := endsBy(now); !got.Equal(now.Add(time.Hour)) {
		t.Errorf("a call not held yet ends by %s, want an hour from now", got)
	}
	if _, err := registry.CreateCall(t.Context(), callID, events.CallTypeInbound, "en", true, now); err != nil {
		t.Fatal(err)
	}
	if err := registry.BindChannel("end-chan", callID); err != nil {
		t.Fatal(err)
	}
	if err := registry.Do(callID, func(c *Call) { c.AddParty("end-chan", "+15550100", now) }); err != nil {
		t.Fatal(err)
	}
	if got := endsBy(now); !got.Equal(now.Add(time.Hour)) {
		t.Errorf("a live call ends by %s, want an hour from now", got)
	}
	registry.Dispatch(SwitchEvent{Kind: KindChannelHangup, ChannelID: "end-chan", OccurredAt: now})
	waitFor(t, func() bool { return !registry.IsLive(callID) })
	if got := endsBy(now); !got.IsZero() {
		t.Errorf("a finished call ends by %s, want no time", got)
	}
}

// Two calls that turn out to be one keep the fact that a recording started on
// either half, and a row already written under the kept id is told.
func TestAMergedCallKeepsThatARecordingStarted(t *testing.T) {
	t.Parallel()
	registry := NewRegistry(nullPublisher{})
	t.Cleanup(registry.Shutdown)
	var mu sync.Mutex
	var noted []uuid.UUID
	registry.OnRecordingStarted = func(callID uuid.UUID) {
		mu.Lock()
		defer mu.Unlock()
		noted = append(noted, callID)
	}
	finished := make(chan Snapshot, 2)
	registry.OnCallFinished = func(s Snapshot) { finished <- s }
	c := NewCoordinator(registry, nil, oneAgent{}, nullPublisher{})
	ctx := t.Context()

	// A call an agent dials by hand: their leg, recorded from the dialplan, and
	// the trunk leg arrive as two calls that the bridge makes one.
	phone := map[string]string{"Caller-Context": "aicc", "variable_aicc_extension": agentExtension}
	c.Handle(ctx, raw("CHANNEL_CREATE", "phone-chan", "inbound", phone))
	c.Handle(ctx, raw("RECORD_START", "phone-chan", "inbound", phone))
	absorbed, ok := registry.CallForChannel("phone-chan")
	if !ok {
		t.Fatal("the agent's leg is on no call")
	}
	c.Handle(ctx, raw("CHANNEL_CREATE", "trunk-chan", "outbound", nil))
	c.Handle(ctx, raw("CHANNEL_BRIDGE", "phone-chan", "inbound",
		merged(phone, map[string]string{"Other-Leg-Unique-ID": "trunk-chan"})))
	kept, ok := registry.CallForChannel("phone-chan")
	if !ok || kept == absorbed {
		t.Fatalf("the two legs did not become one call: kept %s, absorbed %s", kept, absorbed)
	}
	isStarted, _ := registry.RecordingFactsOf(kept)
	waitFor(t, isStarted)
	mu.Lock()
	isNoted := slices.Contains(noted, kept)
	mu.Unlock()
	if !isNoted {
		t.Errorf("the recording was never noted under the kept id: %v", noted)
	}

	c.Handle(ctx, raw("CHANNEL_HANGUP_COMPLETE", "trunk-chan", "outbound", nil))
	c.Handle(ctx, raw("CHANNEL_HANGUP_COMPLETE", "phone-chan", "inbound", phone))
	select {
	case snap := <-finished:
		if snap.CallID != kept || !snap.IsRecordingStarted {
			t.Errorf("finished %s isRecordingStarted=%v, want %s true", snap.CallID, snap.IsRecordingStarted, kept)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the call never finished")
	}
}

// unflaggingLedger takes every write but the recorded flag.
type unflaggingLedger struct{ *store.LedgerStore }

func (unflaggingLedger) MarkRecorded(context.Context, uuid.UUID) error {
	return errors.New("the database is unavailable")
}

// A stored recording reads STORED however its booking and its row interleaved:
// the flag's one write failing, or the object booked before the row exists.
func TestAStoredRecordingReadsStoredWhateverOrderItWasBookedIn(t *testing.T) {
	for _, tc := range []struct {
		name          string
		isBookedFirst bool
	}{{"the flag's write fails", false}, {"booked before the row exists", true}} {
		t.Run(tc.name, func(t *testing.T) {
			r := newStateRig(t)
			var ledger CDRLedger = r.st.Ledger()
			if !tc.isBookedFirst {
				ledger = unflaggingLedger{r.st.Ledger()}
			}
			a := NewCDRAssembler(ledger, staticQueues{}, r.storage, slog.New(&logCapture{}))
			a.flushWait = 0
			a.SetRecordingMetrics(r.metrics)
			later := time.Now().Add(10 * time.Minute)
			a.now = func() time.Time { return later }
			callID := uuid.Must(uuid.NewV7())
			r.spool(t, callID)

			if tc.isBookedFirst {
				a.SweepSpool(t.Context())
				// The bot's row, written afterwards, knows nothing of the object.
				now := time.Now()
				if err := r.st.Ledger().InsertCDR(t.Context(), store.CDR{CallID: callID, StartedAt: now,
					AnsweredAt: now, EndedAt: now, CallType: "INBOUND", Status: store.CDRStatusAnswered,
					IsRecordingStarted: true}); err != nil {
					t.Fatal(err)
				}
			} else {
				finishRecorded(a, callID)
				waitFor(t, func() bool { return r.metrics.total() == 1 })
			}
			for range 5 {
				a.SweepSpool(t.Context())
			}

			ledgerAfter := r.st.Ledger()
			ledgerAfter.SetClock(func() time.Time { return time.Now().Add(time.Hour) })
			waitFor(t, func() bool {
				got, err := ledgerAfter.GetCDR(t.Context(), callID)
				return err == nil && got.HasRecording && got.RecordingState == "STORED"
			})
		})
	}
}
