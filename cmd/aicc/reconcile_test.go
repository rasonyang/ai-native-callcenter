// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/outbound"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
)

type fakeAdopter struct {
	mu    sync.Mutex
	calls int
	// failures is how many calls fail before one succeeds; -1 never succeeds.
	failures int
	live     []telephony.LiveChannel
	// onHold is told of each pass over the queue calls.
	onHold func()
}

func (f *fakeAdopter) AdoptLiveChannels(context.Context) ([]telephony.LiveChannel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.failures < 0 || f.calls <= f.failures {
		return nil, errors.New("switch said no")
	}
	return f.live, nil
}

func (f *fakeAdopter) HoldQueueCalls(context.Context) {
	if f.onHold != nil {
		f.onHold()
	}
}

func (f *fakeAdopter) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

type fakeRecovery struct {
	mu         sync.Mutex
	recovered  int
	marked     int
	sawBotFunc bool
	cold       []bool
	order      []string
	// unreadPasses is how many passes leave a channel unread; -1 all of them.
	unreadPasses int
}

func (f *fakeRecovery) HasUnreadChannels() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.unreadPasses < 0 || f.recovered <= f.unreadPasses
}

func (f *fakeRecovery) Recover(_ context.Context, _ []telephony.LiveChannel,
	hasBot func(uuid.UUID) bool, isColdStart bool) outbound.RecoveryReport {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recovered++
	f.sawBotFunc = hasBot != nil
	f.cold = append(f.cold, isColdStart)
	f.order = append(f.order, "recover")
	return outbound.RecoveryReport{}
}

func (f *fakeRecovery) MarkReconciled() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.marked++
	f.order = append(f.order, "open")
}

func (f *fakeRecovery) markCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.marked
}

// errorCounter counts ERROR records.
type errorCounter struct{ n atomic.Int32 }

func (e *errorCounter) Enabled(context.Context, slog.Level) bool { return true }
func (e *errorCounter) WithAttrs([]slog.Attr) slog.Handler       { return e }
func (e *errorCounter) WithGroup(string) slog.Handler            { return e }
func (e *errorCounter) Handle(_ context.Context, r slog.Record) error {
	if r.Level == slog.LevelError {
		e.n.Add(1)
	}
	return nil
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func linkUp() bool { return true }

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// Recovery settles what was adopted, and only then is outbound opened.
func TestOutboundOpensOnlyAfterTheChannelsAreSettled(t *testing.T) {
	t.Parallel()
	adopter, rec := &fakeAdopter{}, &fakeRecovery{}
	reconcileLive(adopter, rec, func(uuid.UUID) bool { return false }, linkUp, quiet(), time.Millisecond, noStoredCalls)(t.Context())

	if adopter.callCount() != 1 || rec.recovered != 1 || rec.marked != 1 {
		t.Fatalf("adopt=%d recover=%d open=%d", adopter.callCount(), rec.recovered, rec.marked)
	}
	if rec.order[0] != "recover" || rec.order[1] != "open" {
		t.Errorf("order = %v, want recover then open", rec.order)
	}
	if !rec.sawBotFunc {
		t.Error("recovery was not told how to ask whether a bot session exists")
	}
}

// The queue calls are gone over once a reconcile has succeeded and settled its
// channels, not after one that failed.
func TestTheQueueCallsAreHeldAtTheEndOfASuccessfulReconcile(t *testing.T) {
	t.Parallel()
	adopter, rec := &fakeAdopter{failures: 1}, &fakeRecovery{}
	held := make(chan int, 2)
	adopter.onHold = func() { held <- rec.markCount() }

	reconcileLive(adopter, rec, nil, linkUp, quiet(), time.Millisecond, noStoredCalls)(t.Context())

	select {
	case marked := <-held:
		if marked != 1 {
			t.Errorf("the pass ran after %d settled reconciles, want 1", marked)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no pass ran after the reconcile succeeded")
	}
}

// A listing that cannot be had does not hold the link's hooks: the hook returns
// and a retry runs with backoff. The gate opens on the first success, and not
// before; every failure is an ERROR.
func TestAFailedListingIsRetriedUntilItWorksAndOutboundOpensOnlyThen(t *testing.T) {
	t.Parallel()
	adopter, rec := &fakeAdopter{failures: 3}, &fakeRecovery{}
	errs := &errorCounter{}
	hook := reconcileLive(adopter, rec, nil, linkUp, slog.New(errs), time.Millisecond, noStoredCalls)

	start := time.Now()
	hook(t.Context())
	if time.Since(start) > time.Second {
		t.Fatal("the hook blocked on retries; the link would never start delivering events")
	}
	if rec.markCount() != 0 && adopter.callCount() <= 3 {
		t.Fatal("outbound opened before the listing could be read")
	}
	eventually(t, "the gate to open", func() bool { return rec.markCount() == 1 })
	if adopter.callCount() != 4 {
		t.Errorf("attempts = %d, want 3 failures then a success", adopter.callCount())
	}
	if got := errs.n.Load(); got != 3 {
		t.Errorf("%d ERROR records, want one per failure (3)", got)
	}
}

// No fail-open: for as long as the switch cannot be read, nothing is admitted.
func TestOutboundStaysClosedForAsLongAsTheSwitchCannotBeRead(t *testing.T) {
	t.Parallel()
	adopter, rec := &fakeAdopter{failures: -1}, &fakeRecovery{}
	hook := reconcileLive(adopter, rec, nil, linkUp, quiet(), time.Millisecond, noStoredCalls)
	ctx, cancel := context.WithCancel(t.Context())
	hook(ctx)

	eventually(t, "many retries", func() bool { return adopter.callCount() >= 6 })
	cancel()
	if rec.markCount() != 0 {
		t.Errorf("outbound opened (%d) while the switch could not be read", rec.markCount())
	}
}

// The retry stops when the link does: a new connect starts its own.
func TestTheRetryStopsWhenTheLinkGoesDown(t *testing.T) {
	t.Parallel()
	var up atomic.Bool
	up.Store(true)
	adopter, rec := &fakeAdopter{failures: -1}, &fakeRecovery{}
	reconcileLive(adopter, rec, nil, up.Load, quiet(), time.Millisecond, noStoredCalls)(t.Context())
	eventually(t, "a retry", func() bool { return adopter.callCount() >= 3 })

	up.Store(false)
	time.Sleep(30 * time.Millisecond)
	settled := adopter.callCount()
	time.Sleep(50 * time.Millisecond)
	if got := adopter.callCount(); got != settled {
		t.Errorf("retries continued with the link down: %d -> %d", settled, got)
	}
}

// A newer connect supersedes an older connect's retries.
func TestANewerConnectSupersedesOlderRetries(t *testing.T) {
	t.Parallel()
	adopter, rec := &fakeAdopter{failures: 2}, &fakeRecovery{}
	hook := reconcileLive(adopter, rec, nil, linkUp, quiet(), 50*time.Millisecond, noStoredCalls)
	hook(t.Context()) // fails, schedules a retry
	hook(t.Context()) // fails again, supersedes it
	eventually(t, "the gate", func() bool { return rec.markCount() >= 1 })
	time.Sleep(150 * time.Millisecond)
	if rec.markCount() != 1 {
		t.Errorf("opened %d times, want once: the older retry should have given way", rec.markCount())
	}
}

// Only the first success after the process started may end a call for want of
// a bot session, even when that success came after failures.
func TestOnlyTheFirstSuccessIsAColdStart(t *testing.T) {
	t.Parallel()
	adopter, rec := &fakeAdopter{failures: 1}, &fakeRecovery{}
	hook := reconcileLive(adopter, rec, nil, linkUp, quiet(), time.Millisecond, noStoredCalls)
	hook(t.Context())
	eventually(t, "the first success", func() bool { return rec.markCount() == 1 })
	hook(t.Context())
	hook(t.Context())

	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.cold) != 3 || !rec.cold[0] || rec.cold[1] || rec.cold[2] {
		t.Errorf("cold flags = %v, want [true false false]", rec.cold)
	}
}

// A channel the cold pass could not read brings another pass by itself, with the
// link up and outbound open, and none follows once every channel is read.
func TestAnUnreadChannelIsReadAgainWithoutAReconnect(t *testing.T) {
	t.Parallel()
	adopter, rec := &fakeAdopter{}, &fakeRecovery{unreadPasses: 2}
	reconcileLive(adopter, rec, nil, linkUp, quiet(), 20*time.Millisecond, noStoredCalls)(t.Context())
	if adopter.callCount() != 1 || rec.markCount() != 1 {
		t.Fatalf("after the hook: adopt=%d open=%d, want outbound open after the first pass",
			adopter.callCount(), rec.markCount())
	}
	eventually(t, "the pass that reads the channel", func() bool { return adopter.callCount() == 3 })
	time.Sleep(150 * time.Millisecond) // the next would come after 80 ms
	if got := adopter.callCount(); got != 3 {
		t.Errorf("%d passes, want none after the one that read every channel", got)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if !slices.Equal(rec.cold, []bool{true, false, false}) {
		t.Errorf("cold flags = %v, want only the first pass cold", rec.cold)
	}
}

// With the link down the next connect is the later pass.
func TestTheRetryForAnUnreadChannelStopsWhenTheLinkGoesDown(t *testing.T) {
	t.Parallel()
	var up atomic.Bool
	up.Store(true)
	adopter, rec := &fakeAdopter{}, &fakeRecovery{unreadPasses: -1}
	reconcileLive(adopter, rec, nil, up.Load, quiet(), time.Millisecond, noStoredCalls)(t.Context())
	eventually(t, "a later pass", func() bool { return adopter.callCount() >= 3 })

	up.Store(false)
	time.Sleep(30 * time.Millisecond)
	settled := adopter.callCount()
	time.Sleep(100 * time.Millisecond)
	if got := adopter.callCount(); got != settled {
		t.Errorf("passes continued with the link down: %d -> %d", settled, got)
	}
}

// The reconcile runs on every connect, not only the first, and last.
func TestTheReconcileRunsOnEveryConnect(t *testing.T) {
	t.Parallel()
	f := newWiringFixture(t)
	adopter, rec := &fakeAdopter{}, &fakeRecovery{}
	f.comp.Reconcile = reconcileLive(adopter, rec, nil, linkUp, quiet(), time.Millisecond, noStoredCalls)
	f.comp.connect()

	f.link.connected(t.Context())
	f.link.lost()
	f.link.connected(t.Context())
	f.link.lost()
	f.link.connected(t.Context())

	if adopter.callCount() != 3 || rec.recovered != 3 {
		t.Errorf("three connects ran adopt=%d recover=%d, want 3 each", adopter.callCount(), rec.recovered)
	}
}

// A composition without one connects as before.
func TestNoReconcileHookMeansNoExtraConnectHook(t *testing.T) {
	t.Parallel()
	with, without := newWiringFixture(t), newWiringFixture(t)
	with.comp.Reconcile = func(context.Context) {}
	with.comp.connect()
	without.comp.connect()
	if len(with.link.onConnect) != len(without.link.onConnect)+1 {
		t.Errorf("hooks with=%d without=%d", len(with.link.onConnect), len(without.link.onConnect))
	}
}

// noStoredCalls is the clear of stored agent calls for the tests that are not
// about it.
func noStoredCalls(context.Context) {}

// The stored calls are cleared once the switch's channels have been read and
// settled, and never on a listing that failed: the instance does not yet know
// which calls it carries.
func TestTheEndedCallsAreClearedOnlyAfterASuccessfulReconcile(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		failures int
		clears   int
	}{
		{"the listing fails", -1, 0},
		{"the listing succeeds", 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			adopter, rec := &fakeAdopter{failures: tc.failures}, &fakeRecovery{}
			// Read on the goroutine that runs the hook, so nothing is waited for.
			clears := 0
			hook := reconcileLive(adopter, rec, nil, linkUp, quiet(), time.Hour, func(context.Context) {
				clears++
				if rec.markCount() != 1 {
					t.Error("cleared before the channels were settled")
				}
			})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel() // ends the retry of the failing listing
			hook(ctx)
			if clears != tc.clears {
				t.Errorf("%d clears, want %d", clears, tc.clears)
			}
		})
	}
}
