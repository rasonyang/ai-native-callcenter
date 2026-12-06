// SPDX-License-Identifier: Apache-2.0

package gemini

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/provider/wsconn"
)

//
// The uplink.
//
// This service takes audio as fast as it is given, so the cadence is not what is
// under test; what is, is that SendAudio never blocks the media path and that a
// stalled socket costs old frames, not the call. The tests drive the pacer a
// tick at a time rather than sleep through real ones.
//

// pacedSession is a started session whose pacer only moves when the test says
// so. tick delivers one tick and waits for the pacer to finish with it, which is
// what makes every assertion below exact rather than eventual.
func pacedSession(t *testing.T, f *fakeLive, tune func(*Session)) (*Session, func(), chan<- time.Time) {
	t.Helper()

	session, _ := testSession(t, f)
	ticks := make(chan time.Time)
	paced := make(chan struct{})
	session.ticks = ticks
	session.paced = paced
	if tune != nil {
		tune(session)
	}
	start(t, session, testConfig())

	tick := func() {
		t.Helper()
		select {
		case ticks <- time.Now():
		case <-time.After(5 * time.Second):
			t.Fatal("the pacer never took the tick")
		}
		select {
		case <-paced:
		case <-time.After(5 * time.Second):
			t.Fatal("the pacer never finished the tick")
		}
	}
	return session, tick, ticks
}

// frameOf is one 20 ms frame of caller audio at 8 kHz, marked so a test can tell
// which one reached the wire.
func frameOf(marker byte) []byte {
	frame := make([]byte, 320)
	frame[0] = marker
	return frame
}

// markerOf reads back the marker frameOf put into a realtimeInput frame.
func markerOf(frame []byte) byte {
	var decoded struct {
		RealtimeInput struct {
			Audio struct{ Data string }
		}
	}
	if err := json.Unmarshal(frame, &decoded); err != nil {
		return 0
	}
	data, err := base64.StdEncoding.DecodeString(decoded.RealtimeInput.Audio.Data)
	if err != nil || len(data) == 0 {
		return 0
	}
	return data[0]
}

// Caller audio goes up as a realtimeInput frame, a frame to a tick.
func TestCallerAudioIsSentAsRealtimeInput(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session, tick, _ := pacedSession(t, f, nil)

	for _, marker := range []byte{1, 2} {
		if err := session.SendAudio(frameOf(marker)); err != nil {
			t.Fatal(err)
		}
		tick()
	}
	frames := f.awaitFrames(4)
	for i, marker := range []byte{1, 2} {
		want := appendAudioFrame(nil, frameOf(marker))
		if !bytes.Equal(frames[2+i], want) {
			t.Errorf("audio frame %d is\n%s\nwant\n%s", i, frames[2+i], want)
		}
	}
	if kinds := f.kinds(); kinds[2] != "realtimeInput" {
		t.Errorf("the frames are %v", kinds)
	}
}

// The caller's frame is copied: the converter writes the next one into the same
// buffer.
func TestTheCallersBufferIsNotKept(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session, tick, _ := pacedSession(t, f, nil)

	buffer := frameOf(5)
	if err := session.SendAudio(buffer); err != nil {
		t.Fatal(err)
	}
	buffer[0] = 99
	tick()
	if got, want := f.awaitFrames(3)[2], appendAudioFrame(nil, frameOf(5)); !bytes.Equal(got, want) {
		t.Errorf("the queued frame followed the buffer it was copied from: %s", got)
	}
}

// A socket that stops taking writes for seconds costs the oldest audio, never
// the media path and never the call. While the write is stuck the queue fills to
// its depth and drops the oldest; when the socket comes back everything that
// waited goes out in order on one tick, and the session still carries events.
func TestAStalledSocketDropsTheOldestAndTheCallSurvives(t *testing.T) {
	defer noGoroutinesLeft(t)()

	f := newFakeLive(t, acceptSetup)
	var mu sync.Mutex
	var written []byte
	entered := make(chan struct{})
	release := make(chan struct{})
	var session *Session
	session, tick, ticks := pacedSession(t, f, func(s *Session) {
		s.uplinkWrite = func(frame []byte) error {
			mu.Lock()
			isFirst := len(written) == 0
			written = append(written, markerOf(frame))
			mu.Unlock()
			if isFirst {
				close(entered)
				<-release
			}
			return s.sendFrame(frame)
		}
	})
	_ = tick

	if err := session.SendAudio(frameOf(1)); err != nil {
		t.Fatal(err)
	}
	ticks <- time.Now()
	<-entered

	// The write is stuck. The media path keeps handing frames over, and none of
	// it blocks.
	const pushed = 150
	finished := make(chan error, 1)
	go func() {
		for marker := 2; marker < 2+pushed; marker++ {
			if err := session.SendAudio(frameOf(byte(marker))); err != nil {
				finished <- err
				return
			}
		}
		finished <- nil
	}()
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SendAudio blocked behind a stalled socket")
	}

	// The call is not stalled with it: what the service says still arrives.
	f.send(audioFrame(pcm(1, 480), "Still here."))
	f.send(generationCompleteFrame)
	expectEvents(t, session, started, audio, words, words, done)

	close(release)
	select {
	case <-session.paced:
	case <-time.After(5 * time.Second):
		t.Fatal("the stuck write never finished")
	}
	tickAgain := func() {
		ticks <- time.Now()
		<-session.paced
	}
	tickAgain()

	// The first frame that was in the write, then the newest queueDepth frames,
	// in order.
	mu.Lock()
	got := append([]byte(nil), written...)
	mu.Unlock()
	if len(got) != 1+queueDepth {
		t.Fatalf("%d frames were written, want the stuck one and %d more", len(got), queueDepth)
	}
	if got[0] != 1 {
		t.Errorf("the first frame written is %d, want 1", got[0])
	}
	oldest := byte(2 + pushed - queueDepth)
	for i := 0; i < queueDepth; i++ {
		if got[1+i] != oldest+byte(i) {
			t.Fatalf("frame %d written is %d, want %d (the oldest were dropped, the rest in order)",
				1+i, got[1+i], oldest+byte(i))
		}
	}
	if stats := session.pacer.Stats(); stats.FramesDropped != pushed-queueDepth {
		t.Errorf("%d frames dropped, want %d", stats.FramesDropped, pushed-queueDepth)
	}
	f.awaitFrames(2 + 1 + queueDepth)

	_ = session.Close(t.Context())
	drainEvents(t, session)
}

// A close that finds a write stuck does not wait for it for ever: it ends the
// session on its own bound, and the stuck write is the only thing left, which
// ends when the socket does.
func TestCloseDoesNotWaitForeverOnAStuckWrite(t *testing.T) {
	defer noGoroutinesLeft(t)()

	f := newFakeLive(t, acceptSetup)
	entered := make(chan struct{})
	release := make(chan struct{})
	session, _, ticks := pacedSession(t, f, func(s *Session) {
		s.uplinkWrite = func([]byte) error {
			close(entered)
			<-release
			return wsconn.ErrSessionClosed
		}
	})
	if err := session.SendAudio(frameOf(1)); err != nil {
		t.Fatal(err)
	}
	ticks <- time.Now()
	<-entered

	closed := make(chan struct{})
	go func() {
		_ = session.Close(t.Context())
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("Close waited for ever on a stuck write")
	}
	close(release)
	drainEvents(t, session)
}

// A write that failed is the caller's to hear about, once. The read loop reports
// the connection itself, so the pacer does not report it twice.
func TestAFailedWriteSurfacesOnTheNextSendAudio(t *testing.T) {
	defer noGoroutinesLeft(t)()

	f := newFakeLive(t, acceptSetup)
	session, tick, _ := pacedSession(t, f, nil)

	session.conn.Close()
	if err := session.SendAudio(frameOf(1)); err != nil && !errors.Is(err, wsconn.ErrSessionClosed) {
		t.Fatalf("the first send after the socket died returned %v", err)
	}
	tick()
	if err := session.SendAudio(frameOf(2)); !errors.Is(err, wsconn.ErrSessionClosed) {
		t.Errorf("the next send returned %v, want what the write failed with", err)
	}
	_ = session.Close(t.Context())
	drainEvents(t, session)
}

// Audio before the session is up, and once it is stopping, has nowhere to go.
func TestNoAudioIsTakenBeforeStartOrOnceStopping(t *testing.T) {
	defer noGoroutinesLeft(t)()

	f := newFakeLive(t, acceptSetup)
	session, _ := testSession(t, f)
	if err := session.SendAudio(frameOf(1)); !errors.Is(err, wsconn.ErrSessionClosed) {
		t.Errorf("audio before Start returned %v", err)
	}
	start(t, session, testConfig())

	if err := session.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := session.SendAudio(frameOf(2)); !errors.Is(err, wsconn.ErrSessionClosed) {
		t.Errorf("audio after Close returned %v, want the closed sentinel", err)
	}
	drainEvents(t, session)
	for _, kind := range f.kinds() {
		if kind == "realtimeInput" {
			t.Errorf("audio reached the service: %v", f.kinds())
		}
	}
}

// Everything else the call actor sends is refused once the session is stopping.
func TestNothingIsSentOnceStopping(t *testing.T) {
	defer noGoroutinesLeft(t)()

	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)
	_ = session.Close(t.Context())

	for name, err := range map[string]error{
		"SendUserText":       session.SendUserText("hello"),
		"SpeakText":          session.SpeakText("hello", false),
		"UpdateInstructions": session.UpdateInstructions("hello"),
	} {
		if !errors.Is(err, wsconn.ErrSessionClosed) {
			t.Errorf("%s after Close returned %v", name, err)
		}
	}
	drainEvents(t, session)
	if got := f.kinds(); len(got) != 2 {
		t.Errorf("frames followed the close: %v", got)
	}
}
