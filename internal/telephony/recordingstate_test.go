// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
	r := newStateRig(t)
	callID := uuid.Must(uuid.NewV7())
	r.spool(t, callID)
	// The first process writes the row and dies before it books anything.
	dying, _ := r.assembler(nil)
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
			isStarted := registry.RecordingStartOf(callID)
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
