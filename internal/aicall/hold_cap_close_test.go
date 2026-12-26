// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"context"
	"slices"
	"testing"
	"time"
)

// These tests are about the end of a call and the hold's caps (#1100): the
// stream closes only once a cap that is running has returned, and does not
// wait for one that has not fired.

// startOverOpening is startHold on a call whose opening line is playing.
func startOverOpening(t *testing.T) *holdRig {
	t.Helper()
	r := startHold(t, "zh", Config{BargeGuard: -1, NoInput: -1})
	r.session.cfg.Session.OpeningText = openingLine
	r.botSpeaks()
	return r
}

// greets says a greeting over the opening and waits until the session has it.
func (r *holdRig) greets(t *testing.T) {
	t.Helper()
	r.started("item-1")
	r.partial("item-1", "喂")
	waitFor(t, "the greeting to be held", func() bool {
		u := r.utterance("item-1")
		return u != nil && u.text == "喂"
	})
}

// utterance is a copy of the tracked utterance, nil when there is none.
func (r *holdRig) utterance(item string) *utterance {
	r.session.bc.mu.Lock()
	defer r.session.bc.mu.Unlock()
	u := r.session.bc.find(item)
	if u == nil {
		return nil
	}
	found := *u
	return &found
}

// untilClosed reads the stream until it closes and returns what it carried.
func untilClosed(t *testing.T, session *Session) (events []Event) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case event, ok := <-session.Events():
			if !ok {
				return events
			}
			events = append(events, event)
		case <-deadline:
			t.Fatalf("the stream did not close (saw %v)", typesOf(events))
		}
	}
}

// waited is closed once Session.Wait has returned.
func waited(session *Session) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		session.Wait()
		close(done)
	}()
	return done
}

// assertWaitReturns fails when the session still counts something.
func assertWaitReturns(t *testing.T, session *Session) {
	t.Helper()
	select {
	case <-waited(session):
	case <-time.After(10 * time.Second):
		t.Fatal("Wait did not return")
	}
}

// A cap that is taking the floor while the call closes is a publisher: the
// stream stays open, and Wait waits, until it has returned.
func TestTheStreamStaysOpenUntilARunningCapHasReturned(t *testing.T) {
	r := startHold(t, "en", Config{BargeGuard: -1, NoInput: -1})
	capRuns, letCapReturn := make(chan struct{}), make(chan struct{})
	r.model.mu.Lock()
	r.model.onInterrupt = func() {
		close(capRuns)
		<-letCapReturn
	}
	r.model.mu.Unlock()
	r.botSpeaks()
	r.started("item-1")
	waitFor(t, "the cap to be armed", func() bool { return r.clock.pending() == 1 })

	go r.clock.advance(holdCap)
	select {
	case <-capRuns:
	case <-time.After(10 * time.Second):
		t.Fatal("the cap never took the floor")
	}
	r.session.Close(context.Background())

	isWaitOver := waited(r.session)
	stillOpen := time.After(300 * time.Millisecond)
	for isOpen := true; isOpen; {
		select {
		case _, ok := <-r.session.Events():
			if !ok {
				close(letCapReturn)
				t.Fatal("the stream closed under a cap that was still running")
			}
		case <-isWaitOver:
			close(letCapReturn)
			t.Fatal("Wait returned while a cap was still running")
		case <-stillOpen:
			isOpen = false
		}
	}

	close(letCapReturn)
	untilClosed(t, r.session)
	select {
	case <-isWaitOver:
	case <-time.After(10 * time.Second):
		t.Fatal("Wait did not return after the cap had")
	}
}

// A call that ends with a cap armed ends at once, on the real timer: the cap is
// stopped, not waited for.
func TestACapThatHasNotFiredDoesNotHoldTheEndOfTheCallUp(t *testing.T) {
	for _, tt := range []struct {
		name string
		// hold brings the call to the armed cap the case is about.
		hold func(t *testing.T) *holdRig
	}{
		{"an utterance", func(t *testing.T) *holdRig {
			r := startHold(t, "en", Config{BargeGuard: -1, NoInput: -1})
			r.session.holdAfter = nil
			r.botSpeaks()
			r.started("item-1")
			waitFor(t, "the cap to be armed", func() bool {
				u := r.utterance("item-1")
				return u != nil && u.stopCap != nil
			})
			return r
		}},
		{"the second cap of a greeting", func(t *testing.T) *holdRig {
			r := startOverOpening(t)
			r.greets(t)
			// The second cap goes on the real timer.
			r.session.bc.mu.Lock()
			r.session.holdAfter = nil
			r.session.bc.mu.Unlock()
			r.clock.advance(holdCap)
			if u := r.utterance("item-1"); u == nil || !u.isCapExtended {
				t.Fatal("the second cap was not armed")
			}
			return r
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// Dated before the cap is armed: a stream that waits for the cap
			// cannot close within holdCap of it.
			began := time.Now()
			r := tt.hold(t)
			closed := time.Now()
			r.session.Close(context.Background())
			events := untilClosed(t, r.session)
			t.Logf("the stream closed %v after Close", time.Since(closed))
			if took := time.Since(began); took >= holdCap {
				t.Errorf("the stream closed %v after the speech began: it waited for the cap", took)
			}
			for _, e := range events {
				if e.Type == EventTypeBargeIn || e.Type == EventTypeCallerSpeech {
					t.Errorf("the cap published %s on a call that had ended", e.Type)
				}
			}
			assertWaitReturns(t, r.session)
		})
	}
}

// Close cannot miss a cap that is being armed at that moment: here the timer
// runs already, and the session has not got its stop function yet.
func TestACapBeingArmedWhileTheCallClosesIsStopped(t *testing.T) {
	for _, tt := range []struct {
		name string
		arm  func(t *testing.T, r *holdRig)
		// caps is how many caps are armed before the one the call closes on.
		caps int
	}{
		{"an utterance", func(_ *testing.T, r *holdRig) { r.started("item-1") }, 0},
		{"the second cap of a greeting", func(t *testing.T, r *holdRig) {
			r.greets(t)
			go r.clock.advance(holdCap)
		}, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := startOverOpening(t)
			timerRuns, letArmGoOn := make(chan struct{}), make(chan struct{})
			armed := 0
			r.session.holdAfter = func(d time.Duration, f func()) func() bool {
				stop := r.clock.after(d, f)
				if armed++; armed > tt.caps {
					close(timerRuns)
					<-letArmGoOn
				}
				return stop
			}
			tt.arm(t, r)
			select {
			case <-timerRuns:
			case <-time.After(10 * time.Second):
				t.Fatal("the cap was never armed")
			}
			go r.session.Close(context.Background())
			<-r.session.done
			settle() // Close looks for the caps now, or waits to
			close(letArmGoOn)

			untilClosed(t, r.session)
			assertWaitReturns(t, r.session)
			if n := r.clock.pending(); n != 0 {
				t.Errorf("%d caps outlive the call", n)
			}
		})
	}
}

// Once the call is closed nothing arms a cap: nobody would stop it.
func TestNoCapIsArmedOnceTheCallIsClosed(t *testing.T) {
	t.Run("an utterance", func(t *testing.T) {
		r := startOverOpening(t)
		waitFor(t, "the bot to be heard", r.session.isAudible)
		r.session.Close(context.Background())
		untilClosed(t, r.session)
		r.session.onSpeechStarted("item-1")
		if r.utterance("item-1") == nil {
			t.Fatal("the speech never reached the hold")
		}
		if n := r.clock.pending(); n != 0 {
			t.Errorf("%d caps armed on a closed call", n)
		}
	})
	t.Run("the second cap of a greeting", func(t *testing.T) {
		r := startOverOpening(t)
		r.greets(t)
		r.session.bc.mu.Lock()
		u := r.session.bc.find("item-1")
		r.session.bc.mu.Unlock()
		r.session.Close(context.Background())
		untilClosed(t, r.session)
		// The first cap had passed its own check of a closed call before Close.
		r.session.onGreetingCap(u)
		if n := r.clock.pending(); n != 0 {
			t.Errorf("%d caps armed on a closed call", n)
		}
	})
}

// However a cap ends, it gives its count back exactly once: the stream of the
// call closes, Wait returns, and no cap is left to come due afterwards.
func TestEveryWayACapEndsLetsTheCallEnd(t *testing.T) {
	takesTheFloor := func(t *testing.T, r *holdRig) {
		eventsUntil(t, r.session, EventTypeCallerSpeech, nil)
	}
	for _, tt := range []struct {
		name string
		end  func(t *testing.T, r *holdRig)
	}{
		{"the call closes", func(*testing.T, *holdRig) {}},
		{"it fires", func(t *testing.T, r *holdRig) {
			r.clock.advance(holdCap)
			takesTheFloor(t, r)
		}},
		{"words in a partial", func(t *testing.T, r *holdRig) {
			r.partial("item-1", "等一下")
			takesTheFloor(t, r)
		}},
		{"words in the final", func(t *testing.T, r *holdRig) {
			r.final("item-1", "等一下")
			eventsUntil(t, r.session, EventTypeCustomerSaid, isFinalWords)
		}},
		{"an acknowledgement", func(t *testing.T, r *holdRig) {
			r.final("item-1", "嗯")
			eventsUntil(t, r.session, EventTypeCustomerSaid, isFinalWords)
		}},
		{"a keypress", func(t *testing.T, r *holdRig) {
			r.leg.digits <- "1"
			eventsUntil(t, r.session, EventTypeDigit, nil)
		}},
		{"a keypress and then it fires", func(t *testing.T, r *holdRig) {
			r.leg.digits <- "1"
			eventsUntil(t, r.session, EventTypeDigit, nil)
			r.clock.advance(holdCap)
			takesTheFloor(t, r)
		}},
		{"a greeting, and the call closes on its second cap", func(t *testing.T, r *holdRig) {
			r.partial("item-1", "喂")
			waitFor(t, "the greeting", func() bool { return r.utterance("item-1").text == "喂" })
			r.clock.advance(holdCap)
			if r.clock.pending() != 1 {
				t.Fatal("the second cap was not armed")
			}
		}},
		{"a greeting declined at its second cap", func(t *testing.T, r *holdRig) {
			r.partial("item-1", "喂")
			waitFor(t, "the greeting", func() bool { return r.utterance("item-1").text == "喂" })
			r.clock.advance(holdCap)
			r.clock.advance(holdCap)
			if got := r.model.declines(); !slices.Equal(got, []string{"item-1"}) {
				t.Fatalf("declined %v, want item-1", got)
			}
		}},
		{"a greeting, and words before its second cap", func(t *testing.T, r *holdRig) {
			r.partial("item-1", "喂")
			waitFor(t, "the greeting", func() bool { return r.utterance("item-1").text == "喂" })
			r.clock.advance(holdCap)
			r.partial("item-1", "，请问你是哪位")
			takesTheFloor(t, r)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := startOverOpening(t)
			r.started("item-1")
			waitFor(t, "the cap to be armed", func() bool { return r.clock.pending() == 1 })
			tt.end(t, r)

			r.session.Close(context.Background())
			for _, e := range untilClosed(t, r.session) {
				if e.Type == EventTypeBargeIn || e.Type == EventTypeCallerSpeech {
					t.Errorf("%s was published as the call closed", e.Type)
				}
			}
			assertWaitReturns(t, r.session)
			if n := r.clock.pending(); n != 0 {
				t.Errorf("%d caps outlive the call", n)
			}
		})
	}
}
