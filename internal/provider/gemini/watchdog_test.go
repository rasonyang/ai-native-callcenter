// SPDX-License-Identifier: Apache-2.0

package gemini

import (
	"bytes"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

// The watchdog's deadlines are fields so these tests wait for tens of
// milliseconds, not the seconds a real call measures them in; nothing here
// depends on a healthy turn finishing inside one.
func stallSession(t *testing.T, f *fakeLive) *Session {
	t.Helper()
	session, _ := testSession(t, f)
	session.firstAudioDeadline = 250 * time.Millisecond
	session.deltaStallDeadline = 250 * time.Millisecond
	start(t, session, testConfig())
	f.awaitFrames(2)
	return session
}

// A turn that stops partway is closed out with what arrived: a recoverable
// error, then the end of the turn marked as given up. What the service goes on
// to send for it is not played, and the next turn is whole.
func TestATurnTheServiceAbandonsIsClosedOut(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := stallSession(t, f)

	f.send(audioFrame(pcm(1, 480), "Your order"))
	events := expectEvents(t, session, started, audio, words, words, provider.EventTypeError, done)
	if events[3].Text != "Your order" || !events[3].IsFinal {
		t.Errorf("the words that arrived were not announced before the end: %+v", events[3])
	}
	if events[4].IsFatal {
		t.Error("an abandoned turn was reported as fatal")
	}
	if !events[5].IsAbandoned {
		t.Error("the turn's end does not say it was given up")
	}

	// Late frames of the turn it gave up are not wanted; a boundary ends that.
	f.send(audioFrame(pcm(2, 480), "late"))
	f.send(generationCompleteFrame)
	f.send(audioFrame(pcm(3, 480), "Next."))
	f.send(generationCompleteFrame)
	expectSequence(t, f, session, started, audio, words, words, done)
}

// A result the model never answers is reported as the turn it owed: started and
// given up in one breath, so the call sees one start and one end.
func TestAResultTheModelNeverAnswersIsGivenUp(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := stallSession(t, f)

	f.send(toolCallFrame("fc_1", "lookup_order", `{}`))
	expectEvents(t, session, started, toolCall, done)
	if err := session.SendToolResult("fc_1", `{}`); err != nil {
		t.Fatal(err)
	}
	events := expectEvents(t, session, started, provider.EventTypeError, done)
	if !events[2].IsAbandoned || events[1].IsFatal {
		t.Errorf("the owed turn ended as %+v after %+v", events[2], events[1])
	}
}

// While a call waits for its result the model owes nothing: the turn that made
// it is over, so the watchdog has nothing to watch however long the tool runs.
func TestAToolRunningLongIsNotAStall(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := stallSession(t, f)

	f.send(toolCallFrame("fc_1", "lookup_order", `{}`))
	expectEvents(t, session, started, toolCall, done)
	time.Sleep(3 * session.firstAudioDeadline)

	if err := session.SendToolResult("fc_1", `{}`); err != nil {
		t.Fatal(err)
	}
	f.send(audioFrame(pcm(1, 480), "Done."))
	f.send(generationCompleteFrame)
	expectSequence(t, f, session, started, audio, words, words, done)
}

// The first audio of a turn that took a while to come is not a stall once it
// has come: the audio re-arms the watch, and the end disarms it.
func TestAHealthyTurnIsNotAbandoned(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := stallSession(t, f)

	for i := 0; i < 3; i++ {
		f.send(audioFrame(pcm(byte(i), 480), "Part."))
	}
	f.send(generationCompleteFrame)
	got := expectSequence(t, f, session, started,
		audio, words, audio, words, audio, words, words, done)
	if got[len(got)-1].IsAbandoned {
		t.Error("a healthy turn was reported as given up")
	}
	if !bytes.Equal(got[1].Audio, pcm(0, 480)) {
		t.Error("audio was altered")
	}
}

// TestTheDefaultFirstAudioDeadlineCoversASlowTextTurn pins the measurement the
// constant comes from: answers to text turns were seen taking up to 13.9 s, and
// a deadline under that abandons a healthy turn.
func TestTheDefaultFirstAudioDeadlineCoversASlowTextTurn(t *testing.T) {
	if firstAudioTimeout < 15*time.Second {
		t.Errorf("first audio deadline %v is shorter than a healthy slow answer (13.9 s measured)",
			firstAudioTimeout)
	}
}
