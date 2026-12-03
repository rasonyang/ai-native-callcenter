// SPDX-License-Identifier: Apache-2.0

package leadjudge

import (
	"context"
	"errors"
	"runtime"
	"testing"
)

// waitFor yields until cond holds; the gate has no clock, so a waiter that is
// not yet queued is the only thing to wait for.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for i := 0; i < 1_000_000 && !cond(); i++ {
		runtime.Gosched()
	}
	if !cond() {
		t.Fatalf("never happened: %s", what)
	}
}

// start queues one waiter and returns the channel its grant arrives on.
func start(t *testing.T, g *gate, ctx context.Context, isDeclared bool) <-chan func() {
	t.Helper()
	before := g.waiting()
	got := make(chan func(), 1)
	go func() {
		rel, err := g.acquire(ctx, isDeclared)
		if err != nil {
			close(got)
			return
		}
		got <- rel
	}()
	waitFor(t, "the waiter is queued or granted", func() bool { return g.waiting() > before || len(got) > 0 })
	return got
}

// A freed slot goes to a declared lead before any waiter judged only for its
// duration, whoever came first, and in arrival order within a class.
func TestAFreedSlotGoesToDeclaredLeadsFirstThenInArrivalOrder(t *testing.T) {
	t.Parallel()
	g := newGate(1)
	holder, err := g.acquire(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	// Queue order: duration, duration, declared, declared.
	d1 := start(t, g, context.Background(), false)
	d2 := start(t, g, context.Background(), false)
	h1 := start(t, g, context.Background(), true)
	h2 := start(t, g, context.Background(), true)

	next := func(want <-chan func(), name string) {
		t.Helper()
		var rel func()
		select {
		case rel = <-want:
		default:
			waitFor(t, name+" is granted", func() bool { return len(want) > 0 })
			rel = <-want
		}
		for _, other := range []<-chan func(){d1, d2, h1, h2} {
			if other != want && len(other) > 0 {
				t.Fatalf("%s was granted ahead of its turn", name)
			}
		}
		rel()
	}
	holder()
	next(h1, "first declared")
	next(h2, "second declared")
	next(d1, "first duration-only")
	next(d2, "second duration-only")
	if g.waiting() != 0 || g.free != 1 {
		t.Errorf("waiting %d free %d after everyone ran", g.waiting(), g.free)
	}
}

// A slot is never taken back, and a freed one with nobody waiting is free again.
func TestTheGateNeverHoldsMoreSlotsThanItHas(t *testing.T) {
	t.Parallel()
	g := newGate(2)
	a, _ := g.acquire(context.Background(), false)
	b, _ := g.acquire(context.Background(), true)
	w := start(t, g, context.Background(), true)
	if len(w) != 0 {
		t.Fatal("a third waiter was granted two slots")
	}
	a()
	waitFor(t, "the waiter takes the freed slot", func() bool { return len(w) > 0 })
	b()
	(<-w)()
	if g.free != 2 {
		t.Errorf("free = %d, want 2", g.free)
	}
}

// A waiter whose context ends leaves the queue without a slot, and one granted
// at the moment its context ends passes the slot on.
func TestAWaiterLeavesWhenItsContextEnds(t *testing.T) {
	t.Parallel()
	g := newGate(1)
	holder, _ := g.acquire(context.Background(), true)
	ctx, cancel := context.WithCancel(context.Background())
	gone := make(chan error, 1)
	go func() {
		_, err := g.acquire(ctx, false)
		gone <- err
	}()
	waitFor(t, "the waiter is queued", func() bool { return g.waiting() == 1 })
	cancel()
	if err := <-gone; !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want the context's", err)
	}
	if g.waiting() != 0 {
		t.Errorf("%d waiters remain", g.waiting())
	}
	holder()
	if g.free != 1 {
		t.Errorf("free = %d, want 1: a waiter that left must not keep the slot", g.free)
	}
	// A context that is over takes no slot, even a free one.
	if _, err := g.acquire(ctx, false); err == nil {
		t.Error("acquired on an ended context")
	}
	if g.free != 1 {
		t.Errorf("free = %d after an acquire on an ended context, want 1", g.free)
	}
}
