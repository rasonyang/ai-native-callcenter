// SPDX-License-Identifier: Apache-2.0

package events

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// fakeClock is a manually advanced clock for expiry tests. Timers fire when
// Advance passes their deadline; callbacks run outside the clock lock so they
// can take the hub lock.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
}

type fakeTimer struct {
	clock   *fakeClock
	at      time.Time
	f       func()
	stopped bool
	fired   bool
}

func (t *fakeTimer) Stop() bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	if t.stopped || t.fired {
		return false
	}
	t.stopped = true
	return true
}

func newFakeClock(now time.Time) *fakeClock {
	return &fakeClock{now: now}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) AfterFunc(d time.Duration, f func()) Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTimer{clock: c, at: c.now.Add(d), f: f}
	c.timers = append(c.timers, t)
	return t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	due := c.takeDueLocked()
	c.mu.Unlock()
	for _, f := range due {
		f()
	}
}

// SetNow moves the clock without firing timers, for the case where a publish
// arrives after the deadline before the expiry callback has run.
func (c *fakeClock) SetNow(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = now
}

func (c *fakeClock) takeDueLocked() []func() {
	var due []func()
	kept := c.timers[:0]
	for _, t := range c.timers {
		if t.stopped || t.fired {
			continue
		}
		if !t.at.After(c.now) {
			t.fired = true
			due = append(due, t.f)
			continue
		}
		kept = append(kept, t)
	}
	c.timers = kept
	return due
}

func newFakeHub(now time.Time) (*Hub, *fakeClock) {
	r := &fakeReserver{}
	h := NewHub(NewSequence(r, "events"))
	fc := newFakeClock(now)
	h.clock = fc
	return h, fc
}

func sessionSub(userID, sessionID uuid.UUID) Subscriber {
	return Subscriber{
		UserID:        userID,
		SeesEveryCall: true,
		Credential:    Credential{Kind: CredentialSession, ID: sessionID},
	}
}

func keySub(keyID uuid.UUID) Subscriber {
	return Subscriber{
		UserID:        keyID,
		SeesEveryCall: true,
		Credential:    Credential{Kind: CredentialKey, ID: keyID},
	}
}

// Ending one session's stream must leave another session of the same account
// streaming: two tabs of one person are two sessions, and signing out of one
// does not sign out the other.
func TestEndSessionClosesOnlyThatSessionsStream(t *testing.T) {
	t.Parallel()
	h, _ := newTestHub()
	user := uuid.Must(uuid.NewV7())
	otherUser := uuid.Must(uuid.NewV7())
	first, second := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())

	subFirst, _, _ := h.Subscribe(sessionSub(user, first), 0)
	defer subFirst.Close()
	subSecond, _, _ := h.Subscribe(sessionSub(user, second), 0)
	defer subSecond.Close()
	subOther, _, _ := h.Subscribe(sessionSub(otherUser, uuid.Must(uuid.NewV7())), 0)
	defer subOther.Close()

	h.EndSession(first)

	if !subFirst.Stopped() {
		t.Error("the signed-out session's stream was not stopped")
	}
	if _, open := <-subFirst.C; open {
		t.Error("the signed-out session's channel was not closed")
	}
	if subSecond.Stopped() {
		t.Error("the account's other session was stopped by one session's sign-out")
	}
	if subOther.Stopped() {
		t.Error("another account's session was stopped by this sign-out")
	}
	if got := h.SubscriberCount(); got != 2 {
		t.Errorf("SubscriberCount = %d, want 2", got)
	}

	ev := h.Publish(context.Background(), Event{Type: TypeSystemLink}, Scope{IsBroadcast: true})
	select {
	case got := <-subSecond.C:
		if got.Seq != ev.Seq {
			t.Errorf("second session received seq %d, want %d", got.Seq, ev.Seq)
		}
	case <-time.After(time.Second):
		t.Error("the account's other session did not receive the event")
	}
	select {
	case got := <-subOther.C:
		if got.Seq != ev.Seq {
			t.Errorf("other account received seq %d, want %d", got.Seq, ev.Seq)
		}
	case <-time.After(time.Second):
		t.Error("another account's session did not receive the event")
	}
}

// A password change or suspension ends every session of that account; an API
// key is a different credential and stays streaming.
func TestEndSessionsForUserClosesAllSessionsAndNoKey(t *testing.T) {
	t.Parallel()
	h, _ := newTestHub()
	user := uuid.Must(uuid.NewV7())
	otherUser := uuid.Must(uuid.NewV7())
	keyID := uuid.Must(uuid.NewV7())

	subA, _, _ := h.Subscribe(sessionSub(user, uuid.Must(uuid.NewV7())), 0)
	defer subA.Close()
	subB, _, _ := h.Subscribe(sessionSub(user, uuid.Must(uuid.NewV7())), 0)
	defer subB.Close()
	subOther, _, _ := h.Subscribe(sessionSub(otherUser, uuid.Must(uuid.NewV7())), 0)
	defer subOther.Close()
	subKey, _, _ := h.Subscribe(keySub(keyID), 0)
	defer subKey.Close()

	h.EndSessionsForUser(user)

	for name, sub := range map[string]*Subscription{"first session": subA, "second session": subB} {
		if !sub.Stopped() {
			t.Errorf("%s was not stopped", name)
		}
		if _, open := <-sub.C; open {
			t.Errorf("%s channel was not closed", name)
		}
	}
	if subOther.Stopped() {
		t.Error("another account's session was stopped")
	}
	if subKey.Stopped() {
		t.Error("an API key stream was stopped by ending sessions of a user")
	}
	if got := h.SubscriberCount(); got != 2 {
		t.Errorf("SubscriberCount = %d, want 2", got)
	}
}

func TestEndKeyClosesOnlyThatKeysStream(t *testing.T) {
	t.Parallel()
	h, _ := newTestHub()
	keyA, keyB := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	user := uuid.Must(uuid.NewV7())

	subA, _, _ := h.Subscribe(keySub(keyA), 0)
	defer subA.Close()
	subB, _, _ := h.Subscribe(keySub(keyB), 0)
	defer subB.Close()
	subSession, _, _ := h.Subscribe(sessionSub(user, uuid.Must(uuid.NewV7())), 0)
	defer subSession.Close()

	h.EndKey(keyA)

	if !subA.Stopped() {
		t.Error("the revoked key's stream was not stopped")
	}
	if _, open := <-subA.C; open {
		t.Error("the revoked key's channel was not closed")
	}
	if subB.Stopped() {
		t.Error("another key's stream was stopped")
	}
	if subSession.Stopped() {
		t.Error("a session stream was stopped by key revocation")
	}
	if got := h.SubscriberCount(); got != 2 {
		t.Errorf("SubscriberCount = %d, want 2", got)
	}
}

// Narrowing a user's role ends only the account's session streams that see
// every call: narrower streams of the same account, another account's streams
// and API-key streams stay.
func TestEndSessionsForUserSeeingEveryCallClosesOnlyThose(t *testing.T) {
	t.Parallel()
	h, _ := newTestHub()
	user := uuid.Must(uuid.NewV7())
	otherUser := uuid.Must(uuid.NewV7())
	keyID := uuid.Must(uuid.NewV7())

	subA, _, _ := h.Subscribe(sessionSub(user, uuid.Must(uuid.NewV7())), 0)
	defer subA.Close()
	subB, _, _ := h.Subscribe(sessionSub(user, uuid.Must(uuid.NewV7())), 0)
	defer subB.Close()
	narrow := sessionSub(user, uuid.Must(uuid.NewV7()))
	narrow.SeesEveryCall = false
	subNarrow, _, _ := h.Subscribe(narrow, 0)
	defer subNarrow.Close()
	subOther, _, _ := h.Subscribe(sessionSub(otherUser, uuid.Must(uuid.NewV7())), 0)
	defer subOther.Close()
	subKey, _, _ := h.Subscribe(keySub(keyID), 0)
	defer subKey.Close()

	h.EndSessionsForUserSeeingEveryCall(user)

	for name, sub := range map[string]*Subscription{"first broad session": subA, "second broad session": subB} {
		if !sub.Stopped() {
			t.Errorf("%s was not stopped", name)
		}
		if _, open := <-sub.C; open {
			t.Errorf("%s channel was not closed", name)
		}
	}
	for name, sub := range map[string]*Subscription{
		"the narrower session":      subNarrow,
		"another account's session": subOther,
		"an API key":                subKey,
	} {
		if sub.Stopped() {
			t.Errorf("%s was stopped", name)
		}
	}
	if got := h.SubscriberCount(); got != 3 {
		t.Errorf("SubscriberCount = %d, want 3", got)
	}

	ev := h.Publish(context.Background(), Event{Type: TypeSystemLink}, Scope{IsBroadcast: true})
	for name, sub := range map[string]*Subscription{
		"the narrower session":      subNarrow,
		"another account's session": subOther,
		"an API key":                subKey,
	} {
		select {
		case got := <-sub.C:
			if got.Seq != ev.Seq {
				t.Errorf("%s received seq %d, want %d", name, got.Seq, ev.Seq)
			}
		case <-time.After(time.Second):
			t.Errorf("%s did not receive the event", name)
		}
	}
}

// Narrowing a key's scopes ends only that key's streams that see every call:
// its narrower streams, another key's streams and session streams stay.
func TestEndKeySeeingEveryCallClosesOnlyThose(t *testing.T) {
	t.Parallel()
	h, _ := newTestHub()
	keyA, keyB := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	user := uuid.Must(uuid.NewV7())

	subBroad, _, _ := h.Subscribe(keySub(keyA), 0)
	defer subBroad.Close()
	narrow := keySub(keyA)
	narrow.SeesEveryCall = false
	subNarrow, _, _ := h.Subscribe(narrow, 0)
	defer subNarrow.Close()
	subOther, _, _ := h.Subscribe(keySub(keyB), 0)
	defer subOther.Close()
	subSession, _, _ := h.Subscribe(sessionSub(user, uuid.Must(uuid.NewV7())), 0)
	defer subSession.Close()

	h.EndKeySeeingEveryCall(keyA)

	if !subBroad.Stopped() {
		t.Error("the narrowed key's broad stream was not stopped")
	}
	if _, open := <-subBroad.C; open {
		t.Error("the narrowed key's broad channel was not closed")
	}
	for name, sub := range map[string]*Subscription{
		"the same key's narrower stream": subNarrow,
		"another key's stream":           subOther,
		"a session stream":               subSession,
	} {
		if sub.Stopped() {
			t.Errorf("%s was stopped", name)
		}
	}
	if got := h.SubscriberCount(); got != 3 {
		t.Errorf("SubscriberCount = %d, want 3", got)
	}

	ev := h.Publish(context.Background(), Event{Type: TypeSystemLink}, Scope{IsBroadcast: true})
	for name, sub := range map[string]*Subscription{
		"the same key's narrower stream": subNarrow,
		"another key's stream":           subOther,
		"a session stream":               subSession,
	} {
		select {
		case got := <-sub.C:
			if got.Seq != ev.Seq {
				t.Errorf("%s received seq %d, want %d", name, got.Seq, ev.Seq)
			}
		case <-time.After(time.Second):
			t.Errorf("%s did not receive the event", name)
		}
	}
}

// The expiry time is known when the stream opens, and the hub ends the stream
// at that deadline without any request having to ask again.
func TestSubscriptionEndsAtItsExpiry(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	h, fc := newFakeHub(start)
	user := uuid.Must(uuid.NewV7())
	who := sessionSub(user, uuid.Must(uuid.NewV7()))
	who.ExpiresAt = start.Add(5 * time.Minute)

	sub, _, _ := h.Subscribe(who, 0)
	defer sub.Close()

	before := h.Publish(context.Background(), Event{Type: TypeSystemLink}, Scope{IsBroadcast: true})
	select {
	case got := <-sub.C:
		if got.Seq != before.Seq {
			t.Errorf("received seq %d before expiry, want %d", got.Seq, before.Seq)
		}
	case <-time.After(time.Second):
		t.Fatal("did not receive an event before expiry")
	}

	fc.Advance(4 * time.Minute)
	if sub.Stopped() {
		t.Error("the stream stopped before its expiry")
	}

	fc.Advance(time.Minute)
	if !sub.Stopped() {
		t.Error("the stream did not stop at its expiry")
	}
	if _, open := <-sub.C; open {
		t.Error("the expired stream's channel was not closed")
	}
	if got := h.SubscriberCount(); got != 0 {
		t.Errorf("SubscriberCount = %d, want 0 after expiry", got)
	}

	h.Publish(context.Background(), Event{Type: TypeSystemLink}, Scope{IsBroadcast: true})
	select {
	case ev, open := <-sub.C:
		if open {
			t.Errorf("an event published after expiry was delivered: %+v", ev)
		}
	default:
		t.Error("the expired stream's channel did not stay closed")
	}
}

// Even if the expiry callback has not run yet, a publish at or after the
// credential's deadline must not deliver an event to it.
func TestPublishAtExpiryDeliversNothingAndClosesTheStream(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	h, fc := newFakeHub(start)
	who := sessionSub(uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7()))
	who.ExpiresAt = start.Add(time.Minute)

	sub, _, _ := h.Subscribe(who, 0)
	defer sub.Close()
	fc.SetNow(start.Add(time.Minute))

	h.Publish(context.Background(), Event{Type: TypeSystemLink}, Scope{IsBroadcast: true})

	if !sub.Stopped() {
		t.Error("a publish at the expiry deadline did not stop the stream")
	}
	select {
	case ev, open := <-sub.C:
		if open {
			t.Errorf("delivered %+v at the expiry deadline", ev)
		}
	default:
		t.Error("the expired stream was not closed")
	}
	if got := h.SubscriberCount(); got != 0 {
		t.Errorf("SubscriberCount = %d, want 0", got)
	}
}

func TestAlreadyExpiredSubscriptionClosesImmediately(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	h, _ := newFakeHub(start)
	who := sessionSub(uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7()))
	who.ExpiresAt = start.Add(-time.Second)

	sub, replay, reset := h.Subscribe(who, 0)
	defer sub.Close()
	if !sub.Stopped() {
		t.Error("an already-expired subscription was not stopped")
	}
	if _, open := <-sub.C; open {
		t.Error("an already-expired subscription was left open")
	}
	if replay != nil || reset {
		t.Errorf("already-expired subscription returned replay=%v reset=%v", replay, reset)
	}
	if got := h.SubscriberCount(); got != 0 {
		t.Errorf("SubscriberCount = %d, want 0", got)
	}
}

// The hub is concurrent by contract: publish, subscribe/close, credential
// ending and expiry all take the lock from different goroutines. Run under
// -race this is the assertion that no path leaves a channel open, closed twice
// or mutated without synchronisation.
func TestConcurrentPublishEndSubscribeAndExpiry(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	h, fc := newFakeHub(start)
	ctx := context.Background()

	users := []uuid.UUID{uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())}
	sessions := make([]uuid.UUID, 6)
	for i := range sessions {
		sessions[i] = uuid.Must(uuid.NewV7())
	}
	keys := []uuid.UUID{uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())}

	var wg sync.WaitGroup
	const publishers, rounds = 4, 80
	for p := range publishers {
		wg.Add(1)
		go func(p int) {
			defer wg.Done()
			for i := range rounds {
				ev := Event{Type: TypeSystemLink}
				if (p+i)%2 == 0 {
					ev.Type = TypeQueueCount
				}
				h.Publish(ctx, ev, Scope{IsBroadcast: true})
			}
		}(p)
	}

	for w := range 4 {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := range rounds {
				idx := (w + i) % len(sessions)
				who := sessionSub(users[idx%len(users)], sessions[idx])
				if i%3 == 0 {
					who.ExpiresAt = fc.Now().Add(time.Duration(i%5) * time.Second)
				}
				if i%4 == 0 {
					who = keySub(keys[idx%len(keys)])
				}
				sub, _, _ := h.Subscribe(who, 0)
				if i%2 == 0 {
					sub.Close()
					continue
				}
				select {
				case <-sub.C:
				default:
				}
				switch i % 3 {
				case 0:
					h.EndSession(sessions[idx])
				case 1:
					h.EndKey(keys[idx%len(keys)])
				default:
					h.EndSessionsForUser(users[idx%len(users)])
				}
			}
		}(w)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for range rounds / 2 {
			fc.Advance(time.Second)
		}
	}()

	wg.Wait()
	for _, session := range sessions {
		h.EndSession(session)
	}
	for _, key := range keys {
		h.EndKey(key)
	}
	for _, user := range users {
		h.EndSessionsForUser(user)
	}
	if got := h.SubscriberCount(); got != 0 {
		t.Errorf("SubscriberCount = %d after ending every credential, want 0", got)
	}
}
