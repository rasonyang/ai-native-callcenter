// SPDX-License-Identifier: Apache-2.0

package leadjudge

import (
	"container/list"
	"context"
	"sync"
)

// gate limits the requests in flight to a fixed number of slots and decides
// who gets a freed one: a waiter for a call with a declared lead goes before
// any waiter judged only for its duration, so the load the duration rule adds
// can never cost a declared HIGH or MEDIUM lead its verdict (#791). Within a
// class the order is first come, first served. A slot already held is never
// taken back.
type gate struct {
	mu    sync.Mutex
	free  int
	first list.List // *waiter of declared leads, oldest first
	rest  list.List // *waiter of calls judged for their duration alone
}

type waiter struct {
	granted chan struct{} // closed, under the gate's lock, when the slot is handed over
	elem    *list.Element
	isFirst bool
}

func newGate(slots int) *gate { return &gate{free: slots} }

// acquire returns a release function once a slot is the caller's, or ctx's
// error, with no slot held, when ctx ends first. isDeclared is the call's class.
func (g *gate) acquire(ctx context.Context, isDeclared bool) (release func(), err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	g.mu.Lock()
	if g.free > 0 {
		g.free--
		g.mu.Unlock()
		return g.release, nil
	}
	w := &waiter{granted: make(chan struct{}), isFirst: isDeclared}
	q := &g.rest
	if isDeclared {
		q = &g.first
	}
	w.elem = q.PushBack(w)
	g.mu.Unlock()

	select {
	case <-w.granted:
		return g.release, nil
	case <-ctx.Done():
		g.mu.Lock()
		select {
		case <-w.granted:
			// The slot was handed over as the context ended: pass it on.
			g.mu.Unlock()
			g.release()
		default:
			if w.isFirst {
				g.first.Remove(w.elem)
			} else {
				g.rest.Remove(w.elem)
			}
			g.mu.Unlock()
		}
		return nil, ctx.Err()
	}
}

// release hands the slot to the oldest waiter of the first class that has one,
// or frees it.
func (g *gate) release() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, q := range []*list.List{&g.first, &g.rest} {
		if e := q.Front(); e != nil {
			close(q.Remove(e).(*waiter).granted)
			return
		}
	}
	g.free++
}

// waiting is the number of waiters, for tests.
func (g *gate) waiting() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.first.Len() + g.rest.Len()
}
