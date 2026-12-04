// SPDX-License-Identifier: Apache-2.0

package gemini

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

//
// How a session ends.
//
// A call is released on the strength of which way it ended, and each is checked
// for the same things: the events the call saw (one fatal error where there is
// one, exactly one CLOSED, the channel closed once), nothing written after the
// end, and nothing left running.
//

// The ordinary end: the caller hung up and the application closed the session.
func TestTheCallerHangsUp(t *testing.T) {
	defer noGoroutinesLeft(t)()

	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	if err := session.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	events := drainEvents(t, session)
	if countOf(events, provider.EventTypeClosed) != 1 || countOf(events, provider.EventTypeError) != 0 {
		t.Errorf("the call saw %v, want exactly one CLOSED and no error", typesOf(events))
	}
	if got := session.outcome(); got != outcomeCleanClose {
		t.Errorf("the session ended as %q, want %q", got, outcomeCleanClose)
	}
}

// A transfer closes the session in the middle of a sentence. The turn that was
// open is not reported as anything: the call is over.
func TestClosingDuringAnOpenTurn(t *testing.T) {
	defer noGoroutinesLeft(t)()

	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	f.send(audioFrame(pcm(1, 480), "Your order"))
	expectEvents(t, session, started, audio, words)
	_ = session.Close(t.Context())

	events := drainEvents(t, session)
	if countOf(events, provider.EventTypeClosed) != 1 || countOf(events, done)+countOf(events, cut) != 0 {
		t.Errorf("the call saw %v after the close", typesOf(events))
	}
}

// Closing twice is closing once: the hangup path and the transfer path both
// reach it, and they race.
func TestClosingIsIdempotent(t *testing.T) {
	defer noGoroutinesLeft(t)()

	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	for range 3 {
		if err := session.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	events := drainEvents(t, session)
	if got := countOf(events, provider.EventTypeClosed); got != 1 {
		t.Errorf("the call saw %d CLOSED events, want one (%v)", got, typesOf(events))
	}
}

// Close with no Start is nothing to do, and a Start after it does not bring a
// session up.
func TestCloseBeforeStart(t *testing.T) {
	defer noGoroutinesLeft(t)()

	f := newFakeLive(t, acceptSetup)
	session, _ := testSession(t, f)
	for range 2 {
		if err := session.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if err := session.Start(t.Context(), testConfig()); !errors.Is(err, errClosedDuringStart) {
		t.Fatalf("Start after Close returned %v", err)
	}
}

// Close while Start is waiting for the service to answer the setup ends the
// wait at once, with nothing left running.
func TestCloseDuringStart(t *testing.T) {
	defer noGoroutinesLeft(t)()

	f := newFakeLive(t, nil)
	session, _ := testSession(t, f)

	started := make(chan error, 1)
	go func() { started <- session.Start(t.Context(), testConfig()) }()
	f.awaitFrames(1)

	if err := session.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-started:
		if !errors.Is(err, errClosedDuringStart) {
			t.Errorf("Start returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start was still waiting after Close")
	}
	drainEvents(t, session)
}

// Close while Start is waiting for its opening gate does the same.
func TestCloseWhileWaitingForTheGate(t *testing.T) {
	defer noGoroutinesLeft(t)()

	f := newFakeLive(t, acceptSetup)
	session, _ := testSession(t, f)
	cfg := testConfig()
	cfg.OpeningGate = make(chan struct{})

	started := make(chan error, 1)
	go func() { started <- session.Start(t.Context(), cfg) }()
	expectEvents(t, session, provider.EventTypeSessionReady)

	_ = session.Close(t.Context())
	select {
	case err := <-started:
		if err == nil {
			t.Error("Start succeeded on a session that was closed")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start was still waiting after Close")
	}
	drainEvents(t, session)
}

// A close from the goroutine that drains the events does not wait on itself.
func TestCloseFromTheConsumersGoroutine(t *testing.T) {
	defer noGoroutinesLeft(t)()

	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)
	f.hangUp()

	finished := make(chan struct{})
	go func() {
		defer close(finished)
		for event := range session.Events() {
			if event.Type == provider.EventTypeError {
				_ = session.Close(context.Background())
			}
		}
	}()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("a Close called while draining events never returned")
	}
}

// The service ending the connection unasked is a failure, polite or not: the
// conversation cannot be rebuilt, so the call is released through the ordinary
// fatal path (no reconnect, no resumption).
func TestTheServerEndsTheConnectionUnasked(t *testing.T) {
	for name, closeIt := range map[string]func(*fakeLive){
		"a polite close": func(f *fakeLive) { f.closeWith(websocket.CloseNormalClosure, "") },
		"going away":     func(f *fakeLive) { f.closeWith(websocket.CloseGoingAway, "restart") },
		"a dropped link": func(f *fakeLive) { f.hangUp() },
	} {
		t.Run(name, func(t *testing.T) {
			defer noGoroutinesLeft(t)()

			f := newFakeLive(t, acceptSetup)
			session := startedSession(t, f)
			closeIt(f)

			failure := awaitEvent(t, session, provider.EventTypeError)
			if !failure.IsFatal {
				t.Error("the connection ended under us and the call was told it could continue")
			}
			_ = session.Close(t.Context())
			events := drainEvents(t, session)
			if got := countOf(events, provider.EventTypeClosed); got != 1 {
				t.Errorf("the call saw %d CLOSED events, want one (%v)", got, typesOf(events))
			}
			if got := countOf(events, provider.EventTypeError); got != 0 {
				t.Errorf("the call saw %d more errors for one broken session", got)
			}
		})
	}
}

// A close frame mid-turn is the whole error channel: the turn is not reported as
// finished, the failure is fatal and carries the code and the service's words,
// and CLOSED is last.
func TestA1007MidTurn(t *testing.T) {
	defer noGoroutinesLeft(t)()

	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	f.send(audioFrame(pcm(1, 480), "Your order"))
	expectEvents(t, session, started, audio, words)
	f.closeWith(websocket.CloseInvalidFramePayloadData, "Unknown name \"foo\" at 'context_update'")

	events := drainEvents(t, session)
	if got := typesOf(events); len(got) != 2 || got[0] != provider.EventTypeError || got[1] != provider.EventTypeClosed {
		t.Fatalf("the call saw %v, want the fatal error and CLOSED", got)
	}
	if !events[0].IsFatal || !strings.Contains(events[0].Text, "1007") || !strings.Contains(events[0].Text, "context_update") {
		t.Errorf("the failure is %+v", events[0])
	}
	var closeError *websocket.CloseError
	if !errors.As(events[0].Err, &closeError) || closeError.Code != websocket.CloseInvalidFramePayloadData {
		t.Errorf("the error does not carry the close frame: %v", events[0].Err)
	}
	if got := session.outcome(); got != "REJECTED(1007)" {
		t.Errorf("the session ended as %q", got)
	}
	_ = session.Close(t.Context())
}

// A refusal mid-call that says the quota is spent is told to the meter, as it
// would be at the start.
func TestAQuotaRefusalMidCallReachesTheMeter(t *testing.T) {
	defer noGoroutinesLeft(t)()

	f := newFakeLive(t, acceptSetup)
	meter := &fakeMeter{}
	session := startedSession(t, f, provider.WithMeter(meter))

	f.closeWith(websocket.CloseInvalidFramePayloadData, "Quota exceeded for this project")
	drainEvents(t, session)
	if got := meter.refused(); len(got) != 1 {
		t.Errorf("the meter was told %v, want one refusal", got)
	}
	_ = session.Close(t.Context())
}

// goAway is logged once with the time left and is not an event: it was never
// seen in 20 minutes, and what ends the call is the connection ending, which
// follows.
func TestGoAwayIsLoggedOnceThenTheCloseEndsTheCall(t *testing.T) {
	defer noGoroutinesLeft(t)()

	f := newFakeLive(t, acceptSetup)
	session, logs := testSession(t, f)
	start(t, session, testConfig())

	f.send(`{"goAway":{"timeLeft":"30s"}}`)
	f.send(`{"goAway":{"timeLeft":"20s"}}`)
	expectSequence(t, f, session)
	if got := strings.Count(logs.String(), "timeLeft=30s"); got != 1 || strings.Contains(logs.String(), "timeLeft=20s") {
		t.Errorf("goAway was logged %d times (want once, with the first time left):\n%s", got, logs.String())
	}

	f.closeWith(websocket.CloseNormalClosure, "")
	events := drainEvents(t, session)
	if got := typesOf(events); len(got) != 2 || got[0] != provider.EventTypeError || !events[0].IsFatal ||
		got[1] != provider.EventTypeClosed {
		t.Errorf("after goAway and the close the call saw %v", got)
	}
	_ = session.Close(t.Context())
}

// A socket that has stopped taking writes (the server stops reading and the
// kernel's buffers fill) blocks a write for the connection's write timeout. The
// call is being hung up on: Close returns within its own bound whatever the
// write is doing, and nothing is written after it.
func TestCloseDoesNotWaitForAStalledWrite(t *testing.T) {
	defer noGoroutinesLeft(t)()

	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)
	f.stopReading()

	// Fill the buffers: a writer that sends large frames until one blocks.
	big := strings.Repeat("x", 1<<20)
	var sent atomic.Int64
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for session.UpdateInstructions(big) == nil {
			sent.Add(1)
		}
	}()
	// Blocked is no progress over a stretch of time that a loopback write of a
	// megabyte takes a thousandth of.
	for stable, last := 0, int64(-1); stable < 5; {
		time.Sleep(100 * time.Millisecond)
		if now := sent.Load(); now == last {
			stable++
		} else {
			stable, last = 0, now
		}
	}

	began := time.Now()
	if err := session.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(began); took > closeTimeout+time.Second {
		t.Errorf("Close took %v with a write blocked, want about %v at most", took, closeTimeout)
	}
	if err := session.UpdateInstructions("late"); err == nil {
		t.Error("a frame was accepted after Close")
	}

	// The write ends once the server reads again; the writer sees the end.
	f.resumeReading()
	select {
	case <-writerDone:
	case <-time.After(10 * time.Second):
		t.Fatal("the writer never ended")
	}
	drainEvents(t, session)
}
