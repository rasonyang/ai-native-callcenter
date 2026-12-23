// SPDX-License-Identifier: Apache-2.0

package events

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

const (
	// ringCapacity bounds the replay buffer used by Last-Event-ID resume.
	ringCapacity = 65536
	// subscriberBuffer is how far one slow client may lag before it is
	// disconnected. The publisher must never block on a subscriber.
	subscriberBuffer = 64
)

// CredentialKind tells the two things that can open a stream apart.
type CredentialKind string

const (
	// CredentialSession is a browser session cookie; ID is the session row.
	CredentialSession CredentialKind = "SESSION"
	// CredentialKey is an API key; ID is the key row.
	CredentialKey CredentialKind = "API_KEY"
)

// Credential is the one session or API key a stream was opened with. Ending
// that credential ends its streams and no others — in particular, one
// session's sign-out leaves another session of the same account streaming.
type Credential struct {
	Kind CredentialKind
	ID   uuid.UUID
}

// Subscriber describes who is listening, so the hub can scope delivery from
// the authenticated identity rather than from client-supplied filters.
type Subscriber struct {
	UserID uuid.UUID
	// AgentID is set when the user is an agent (nil for pure supervisors).
	AgentID *uuid.UUID
	// SeesEveryCall grants the unrestricted view: every call's events, not
	// only this subscriber's own.
	//
	// It is a resolved capability, deliberately not a role. The httpapi
	// package decides it from the subject's scopes (calls:read:all) and hands
	// the answer over; this package has no business knowing that a product
	// with roles exists, and when it did — as IsSupervisor — a rule about
	// authorization lived where the authorization code could not see it.
	SeesEveryCall bool
	// Supervised, when set, admits what belongs to these agents and queues:
	// their own events, and every event of a call one of them is or was
	// involved in. Resolved by the httpapi package like SeesEveryCall, and
	// fixed for the life of the stream: a staffing change ends the stream
	// (EndSupervising) rather than editing it.
	Supervised *Supervised
	// QueueIDs are the queues this agent staffs.
	QueueIDs []uuid.UUID
	// Types, when non-empty, narrows delivery further at client request.
	Types []Type
	// Credential is the session or API key that opened this stream. The hub
	// closes subscriptions by it when that credential ends: sign-out,
	// password reset, suspension, revocation or expiry.
	Credential Credential
	// ExpiresAt is when that credential stops being accepted; zero means it
	// has no expiry (an API key today). The hub closes the subscription at
	// that time, known here when the stream opens.
	ExpiresAt time.Time
}

// Subscription is an active stream. C yields envelopes until Close.
type Subscription struct {
	C      <-chan Event
	ch     chan Event
	hub    *Hub
	who    Subscriber
	closed bool
	timer  Timer
	// stopped is set when the credential behind the stream ended (revoked,
	// expired or its sessions ended). Unlike Dropped, the handler must not
	// drain buffered frames after it: nothing may be delivered once the
	// credential no longer holds.
	stopped atomic.Bool
	// Dropped reports that the subscriber fell too far behind and the
	// stream was truncated; the handler ends the response so the browser
	// reconnects and resyncs.
	Dropped bool
}

// Hub fans events out to subscribers and keeps a replay ring.
//
// Delivery is non-blocking: a subscriber whose buffer is full is dropped
// rather than allowed to stall publication.
type Hub struct {
	seq   *Sequence
	clock Clock

	mu   sync.RWMutex
	subs map[*Subscription]struct{}
	// ring holds each event with the scope it was published under. Replay has
	// to answer the same question delivery did — may this subscriber see it? —
	// and the scope is the only thing that answers it, so the ring cannot hold
	// the envelope alone.
	ring   []ringEntry
	ringAt int   // next write position
	oldest int64 // oldest seq still replayable, 0 when the ring is empty

	// OnDropped is called when a subscriber is disconnected for lagging.
	OnDropped func(Subscriber)
}

// NewHub builds a Hub that stamps events with seq.
func NewHub(seq *Sequence) *Hub {
	return NewHubWithClock(seq, systemClock{})
}

// NewHubWithClock is NewHub with the source of time that credential expiry is
// measured by.
func NewHubWithClock(seq *Sequence, clock Clock) *Hub {
	return &Hub{
		seq:   seq,
		clock: clock,
		subs:  make(map[*Subscription]struct{}),
		ring:  make([]ringEntry, 0, ringCapacity),
	}
}

// Publish stamps ev with the next sequence number and fans it out.
// It never fails and never blocks.
func (h *Hub) Publish(ctx context.Context, ev Event, scope Scope) Event {
	id, _ := h.seq.Next(ctx)
	ev.Version = Version
	ev.Seq = id
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = nowFunc()
	}

	h.mu.Lock()
	h.appendRing(ev, scope)
	now := h.clock.Now()
	var dropped []*Subscription
	for sub := range h.subs {
		// A timer may be late under load; an event published at or after the
		// credential's expiry must not be delivered either way.
		if !sub.who.ExpiresAt.IsZero() && !now.Before(sub.who.ExpiresAt) {
			sub.stopped.Store(true)
			h.removeLocked(sub)
			continue
		}
		if !sub.who.wants(ev, scope) {
			continue
		}
		select {
		case sub.ch <- ev:
		default:
			sub.Dropped = true
			dropped = append(dropped, sub)
		}
	}
	for _, sub := range dropped {
		h.removeLocked(sub)
	}
	h.mu.Unlock()

	if h.OnDropped != nil {
		for _, sub := range dropped {
			h.OnDropped(sub.who)
		}
	}
	return ev
}

// Subscribe registers who and replays everything after lastEventID.
//
// Registration and replay happen under one lock, so no event can slip between
// the replayed history and the live tail. resetNeeded reports that the ring
// does not hold the requested resume point, because it has aged out or this
// process never issued it: the caller must emit SYSTEM_RESET and the client
// must resync from snapshots.
func (h *Hub) Subscribe(who Subscriber, lastEventID int64) (sub *Subscription, replay []Event, resetNeeded bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	sub = &Subscription{ch: make(chan Event, subscriberBuffer), hub: h, who: who}
	sub.C = sub.ch

	if !who.ExpiresAt.IsZero() {
		remaining := who.ExpiresAt.Sub(h.clock.Now())
		if remaining <= 0 {
			// Already expired: hand back a closed subscription so the handler
			// ends at once and never writes a frame.
			sub.stopped.Store(true)
			sub.closed = true
			close(sub.ch)
			return sub, nil, false
		}
		sub.timer = h.clock.AfterFunc(remaining, func() { h.expire(sub) })
	}
	h.subs[sub] = struct{}{}

	if lastEventID <= 0 {
		return sub, nil, false
	}
	// Membership, not range: processes take ids from one counter in blocks, so
	// another's id can sort inside this ring. By equality, because Publish takes
	// an id before the lock and the ring need not be in id order.
	if !slices.ContainsFunc(h.ring, func(e ringEntry) bool { return e.ev.Seq == lastEventID }) {
		return sub, nil, true
	}
	for _, entry := range h.snapshotLocked() {
		// The scope is the one the event was published under, not an empty
		// one: a resuming subscriber must be told exactly what a connected
		// subscriber would have been told, or reconnecting becomes a way to
		// read other people's calls.
		if entry.ev.Seq > lastEventID && who.wants(entry.ev, entry.scope) {
			replay = append(replay, entry.ev)
		}
	}
	return sub, replay, false
}

// Close removes the subscription; it is safe to call more than once.
func (s *Subscription) Close() {
	if s == nil {
		return
	}
	s.hub.mu.Lock()
	defer s.hub.mu.Unlock()
	s.hub.removeLocked(s)
}

// Stopped reports that the credential behind this stream ended, so the
// handler must not write any frame — including one already buffered.
func (s *Subscription) Stopped() bool { return s != nil && s.stopped.Load() }

// EndSession closes every stream opened with the given browser session. Other
// sessions of the same account are untouched.
func (h *Hub) EndSession(sessionID uuid.UUID) {
	if h == nil || sessionID == uuid.Nil {
		return
	}
	h.endMatching(func(sub *Subscription) bool {
		return sub.who.Credential.Kind == CredentialSession &&
			sub.who.Credential.ID == sessionID
	})
}

// EndSessionsForUser closes every stream opened with a browser session of the
// given account — a password reset or a suspension. API-key streams are not
// sessions and are not reached by it.
func (h *Hub) EndSessionsForUser(userID uuid.UUID) {
	if h == nil || userID == uuid.Nil {
		return
	}
	h.endMatching(func(sub *Subscription) bool {
		return sub.who.Credential.Kind == CredentialSession && sub.who.UserID == userID
	})
}

// EndKey closes every stream opened with the given API key.
func (h *Hub) EndKey(keyID uuid.UUID) {
	if h == nil || keyID == uuid.Nil {
		return
	}
	h.endMatching(func(sub *Subscription) bool {
		return sub.who.Credential.Kind == CredentialKey && sub.who.Credential.ID == keyID
	})
}

// EndSessionsForUserSeeingEveryCall closes the streams opened with a browser
// session of the given account that were granted every call. Narrower streams
// of the same account are untouched.
func (h *Hub) EndSessionsForUserSeeingEveryCall(userID uuid.UUID) {
	if h == nil || userID == uuid.Nil {
		return
	}
	h.endMatching(func(sub *Subscription) bool {
		return sub.who.Credential.Kind == CredentialSession &&
			sub.who.UserID == userID && sub.who.SeesEveryCall
	})
}

// EndKeySeeingEveryCall closes the streams opened with the given API key that
// were granted every call. Streams of the same key that were not are untouched.
func (h *Hub) EndKeySeeingEveryCall(keyID uuid.UUID) {
	if h == nil || keyID == uuid.Nil {
		return
	}
	h.endMatching(func(sub *Subscription) bool {
		return sub.who.Credential.Kind == CredentialKey &&
			sub.who.Credential.ID == keyID && sub.who.SeesEveryCall
	})
}

// EndSessionsForUserSupervising closes the streams opened with a browser
// session of the given account that were granted a supervised set.
func (h *Hub) EndSessionsForUserSupervising(userID uuid.UUID) {
	if h == nil || userID == uuid.Nil {
		return
	}
	h.endMatching(func(sub *Subscription) bool {
		return sub.who.Credential.Kind == CredentialSession &&
			sub.who.UserID == userID && sub.who.Supervised != nil
	})
}

// EndKeySupervising closes the streams opened with the given API key that were
// granted a supervised set.
func (h *Hub) EndKeySupervising(keyID uuid.UUID) {
	if h == nil || keyID == uuid.Nil {
		return
	}
	h.endMatching(func(sub *Subscription) bool {
		return sub.who.Credential.Kind == CredentialKey &&
			sub.who.Credential.ID == keyID && sub.who.Supervised != nil
	})
}

// EndSupervising closes every stream whose supervised set holds the queue or
// the agent: who staffs what has changed, and the set was resolved before it
// did. The client reconnects and is scoped afresh.
func (h *Hub) EndSupervising(queueID, agentID uuid.UUID) {
	if h == nil {
		return
	}
	h.endMatching(func(sub *Subscription) bool {
		set := sub.who.Supervised
		return set != nil && (set.CoversQueue(queueID) || set.CoversAgent(agentID))
	})
}

func (h *Hub) endMatching(match func(*Subscription) bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for sub := range h.subs {
		if match(sub) {
			sub.stopped.Store(true)
			h.removeLocked(sub)
		}
	}
}

// expire closes a subscription whose credential reached its expiry time.
func (h *Hub) expire(sub *Subscription) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if sub.closed {
		return
	}
	sub.stopped.Store(true)
	h.removeLocked(sub)
}

// OldestSeq reports the oldest replayable sequence number, 0 when empty.
func (h *Hub) OldestSeq() int64 {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.oldest
}

// SubscriberCount reports how many streams are attached.
func (h *Hub) SubscriberCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.subs)
}

func (h *Hub) removeLocked(sub *Subscription) {
	if sub.closed {
		return
	}
	sub.closed = true
	delete(h.subs, sub)
	if sub.timer != nil {
		sub.timer.Stop()
		sub.timer = nil
	}
	close(sub.ch)
}

// ringEntry is a published event and the scope that decided who received it.
type ringEntry struct {
	ev    Event
	scope Scope
}

func (h *Hub) appendRing(ev Event, scope Scope) {
	entry := ringEntry{ev: ev, scope: scope}
	if len(h.ring) < ringCapacity {
		h.ring = append(h.ring, entry)
	} else {
		h.ring[h.ringAt] = entry
		h.ringAt = (h.ringAt + 1) % ringCapacity
	}
	if len(h.ring) < ringCapacity {
		h.oldest = h.ring[0].ev.Seq
	} else {
		h.oldest = h.ring[h.ringAt].ev.Seq
	}
}

// snapshotLocked returns ring contents in sequence order.
func (h *Hub) snapshotLocked() []ringEntry {
	if len(h.ring) < ringCapacity {
		return h.ring
	}
	out := make([]ringEntry, 0, ringCapacity)
	out = append(out, h.ring[h.ringAt:]...)
	out = append(out, h.ring[:h.ringAt]...)
	return out
}

// wants reports whether this subscriber should receive ev.
//
// Default-deny. Every branch below is a reason to deliver; falling off the end
// means nobody named this subscriber and the answer is no. The previous
// version ended in `return true` for an event with no scope set, which made an
// undecided audience indistinguishable from a deliberate broadcast — and an
// undecided audience is exactly what a caller who forgot to set one produces.
func (s Subscriber) wants(ev Event, scope Scope) bool {
	if len(s.Types) > 0 && !containsType(s.Types, ev.Type) {
		return false
	}
	// The unrestricted view, which is the same line calls:read:all draws in
	// the REST handlers.
	if s.SeesEveryCall {
		return true
	}
	if scope.IsBroadcast {
		return true
	}
	if s.AgentID != nil && containsID(scope.AgentIDs, *s.AgentID) {
		return true
	}
	if scope.QueueID != nil && containsID(s.QueueIDs, *scope.QueueID) {
		return true
	}
	if s.Supervised != nil {
		return slices.ContainsFunc(scope.AgentIDs, s.Supervised.CoversAgent) ||
			scope.QueueID != nil && s.Supervised.CoversQueue(*scope.QueueID) ||
			s.Supervised.Covers(scope.Involved)
	}
	return false
}

func containsType(list []Type, v Type) bool { return slices.Contains(list, v) }

func containsID(list []uuid.UUID, v uuid.UUID) bool { return slices.Contains(list, v) }
