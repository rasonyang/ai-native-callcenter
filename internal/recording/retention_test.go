// SPDX-License-Identifier: Apache-2.0

package recording

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

type fakeLedger struct {
	due    []Expired
	marked []uuid.UUID
	markFn func(uuid.UUID) error
}

func (f *fakeLedger) ExpiredRecordings(context.Context, int, int) ([]Expired, error) {
	return f.due, nil
}

func (f *fakeLedger) MarkRecordingDeleted(_ context.Context, id uuid.UUID) error {
	if f.markFn != nil {
		if err := f.markFn(id); err != nil {
			return err
		}
	}
	f.marked = append(f.marked, id)
	return nil
}

type fakeStorage struct {
	deleted  []string
	deleteFn func(string) error
}

func (fakeStorage) Backend() string { return "FS" }
func (fakeStorage) Bucket() string  { return "" }
func (fakeStorage) Ingest(context.Context, string) (int64, error) {
	return 0, nil
}

func (fakeStorage) Release(context.Context, string) error { return nil }
func (fakeStorage) Pending(context.Context, time.Time) ([]string, error) {
	return nil, nil
}

func (fakeStorage) Open(context.Context, string) (io.ReadSeekCloser, int64, error) {
	return nil, 0, nil
}

func (f *fakeStorage) Delete(_ context.Context, key string) error {
	if f.deleteFn != nil {
		if err := f.deleteFn(key); err != nil {
			return err
		}
	}
	f.deleted = append(f.deleted, key)
	return nil
}

func quiet() *slog.Logger { return slog.New(slog.DiscardHandler) }

func due(n int) ([]Expired, []uuid.UUID) {
	var out []Expired
	var ids []uuid.UUID
	for i := range n {
		id := uuid.Must(uuid.NewV7())
		ids = append(ids, id)
		out = append(out, Expired{ID: id, Key: string(rune('a'+i)) + ".wav"})
	}
	return out, ids
}

// Zero keeps everything. A deployment upgrading into this feature must not
// start deleting audio because nobody chose a number.
func TestRetentionOfZeroDeletesNothing(t *testing.T) {
	t.Parallel()
	rows, _ := due(3)
	ledger := &fakeLedger{due: rows}
	storage := &fakeStorage{}
	sweeper := NewSweeper(ledger, storage, 0, quiet())

	if sweeper.IsEnabled() {
		t.Error("a retention of zero reports itself enabled")
	}
	// Run returns immediately rather than ticking; Sweep is what would delete.
	sweeper.Run(context.Background())
	if len(storage.deleted) != 0 || len(ledger.marked) != 0 {
		t.Errorf("deleted %v and marked %v with retention off",
			storage.deleted, ledger.marked)
	}
}

// A process restarted more often than the sweep period must still make
// progress: Run sweeps before its first hour passes, and logs the count.
func TestRunSweepsImmediatelyAtStartup(t *testing.T) {
	t.Parallel()
	rows, ids := due(2)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	ledger := &cancelLedger{fakeLedger: fakeLedger{due: rows}, cancel: cancel}
	storage := &fakeStorage{}

	NewSweeper(ledger, storage, 30, log).Run(ctx)

	if len(storage.deleted) != 2 || len(ledger.marked) != 2 || ledger.marked[0] != ids[0] {
		t.Errorf("deleted %v marked %v at startup", storage.deleted, ledger.marked)
	}
	if got := logs.String(); !strings.Contains(got, "recordings deleted by retention") ||
		!strings.Contains(got, "count=2") {
		t.Errorf("log = %q", got)
	}
}

type cancelLedger struct {
	fakeLedger
	cancel context.CancelFunc
}

func (l *cancelLedger) ExpiredRecordings(ctx context.Context, days, limit int) ([]Expired, error) {
	l.cancel()
	return l.fakeLedger.ExpiredRecordings(ctx, days, limit)
}

// An object that is already gone is not a failure: it is the state the sweep
// was trying to reach, and the row still needs its mark. This is what repairs
// a sweep that died between the delete and the stamp.
func TestAnAlreadyMissingObjectStillMarksTheRow(t *testing.T) {
	t.Parallel()
	rows, ids := due(1)
	ledger := &fakeLedger{due: rows}
	storage := &fakeStorage{deleteFn: func(string) error { return fs.ErrNotExist }}

	n, err := NewSweeper(ledger, storage, 30, quiet()).Sweep(context.Background())
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if n != 1 || len(ledger.marked) != 1 || ledger.marked[0] != ids[0] {
		t.Errorf("deleted=%d marked=%v — a recording whose audio was already gone "+
			"stays due for ever, and every sweep retries it", n, ledger.marked)
	}
}

// One unreachable object must not stop the rest. A sweep that gives up on the
// first failure never gets past it, and the queue behind it grows for ever.
func TestOneFailureDoesNotStopTheSweep(t *testing.T) {
	t.Parallel()
	rows, _ := due(3)
	ledger := &fakeLedger{due: rows}
	storage := &fakeStorage{deleteFn: func(key string) error {
		if key == "b.wav" {
			return errors.New("that one is unreachable")
		}
		return nil
	}}

	n, err := NewSweeper(ledger, storage, 30, quiet()).Sweep(context.Background())
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if n != 2 {
		t.Errorf("deleted %d of 3, want the two that could be deleted", n)
	}
	if len(ledger.marked) != 2 {
		t.Errorf("marked %d rows, want 2 — the failed one must stay due", len(ledger.marked))
	}
}
