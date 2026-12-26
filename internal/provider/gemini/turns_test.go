// SPDX-License-Identifier: Apache-2.0

package gemini

import (
	"strings"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

//
// Where a turn begins and where it ends.
//
// The service ends a turn twice and says nothing when one begins, so a turn is
// opened only by audio or a call, and ended by this client at the first ending
// it can trust. These tests are the rules that keep the second ending of one
// turn from ending the next, and keep a stray transcript from inventing one.
//

// slowEnd is a session whose turns wait a long time for their own end, so a
// test that sends frames one after the other is never raced by the hold's
// timer: such a turn ends on the service's turnComplete, a stimulus, or the
// test says otherwise.
func slowEnd(t *testing.T, f *fakeLive, hold time.Duration) *Session {
	t.Helper()
	session, _ := testSession(t, f)
	session.endHold = hold
	start(t, session, testConfig())
	f.awaitFrames(2)
	return session
}

// A frame of words with no audio opens nothing: not a turn, not an event.
func TestWordsAloneOpenNoTurn(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	f.send(activityStartFrame)
	f.send(activityEndFrame)
	f.send(wordsFrame("Let me "))
	f.send(wordsFrame("check."))

	expectSequence(t, f, session, speech, speechEnd)
}

// What the model's transcript says ahead of its first audio belongs to the turn
// that audio opens, in order, behind the turn's start.
func TestWordsAheadOfTheFirstAudioJoinTheTurnItOpens(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	f.send(activityStartFrame)
	f.send(activityEndFrame)
	f.send(wordsFrame("Let me "))
	f.send(wordsFrame("check."))
	f.send(audioFrame(pcm(1, 480), " Done."))
	f.send(generationCompleteFrame)
	f.send(turnCompleteFrame)

	got := expectSequence(t, f, session, speech, speechEnd, started, words, audio, words, words, done)
	if got[3].Text != "Let me check." || got[3].IsFinal {
		t.Errorf("the words held ahead were %q (final %v)", got[3].Text, got[3].IsFinal)
	}
	if got[6].Text != "Let me check. Done." || !got[6].IsFinal {
		t.Errorf("the finished line is %q", got[6].Text)
	}
}

// Words that belonged to something said before the caller spoke again are not
// carried into the answer to the caller.
func TestHeldWordsDoNotSurviveWhatTheCallerSays(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	f.send(activityStartFrame)
	f.send(activityEndFrame)
	f.send(wordsFrame("stale words"))
	f.send(callerWordsFrame("Hello?"))
	f.send(audioFrame(pcm(1, 480), "Yes?"))
	f.send(turnCompleteFrame)

	got := expectSequence(t, f, session, speech, speechEnd, heard, started, audio, words, words, done)
	if got[6].Text != "Yes?" {
		t.Errorf("the finished line is %q, want only the answer's own words", got[6].Text)
	}
}

// After a call ended its turn, the words the service sends for it open nothing:
// a phantom turn would make the reply to the result the second turn of one
// answer.
func TestWordsAfterAToolCallOpenNoTurn(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	f.send(audioFrame(pcm(1, 480), ""))
	f.send(toolCallFrame("fc_1", "lookup_order", `{}`))
	f.send(wordsFrame("Let me check."))
	expectSequence(t, f, session, started, audio, toolCall, done)

	if err := session.SendToolResult("fc_1", `"shipped"`); err != nil {
		t.Fatal(err)
	}
	f.send(audioFrame(pcm(2, 480), "It shipped."))
	f.send(generationCompleteFrame)
	f.send(turnCompleteFrame)
	got := expectSequence(t, f, session, started, audio, words, words, done)
	if got[3].Text != "It shipped." {
		t.Errorf("the reply's line is %q", got[3].Text)
	}
}

// After a cut, the rest of the cut turn's words open nothing either.
func TestWordsAfterACutOpenNoTurn(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	f.send(audioFrame(pcm(1, 480), "Hello"))
	f.send(activityStartFrame)
	f.send(interruptedFrame)
	f.send(wordsFrame(" there"))
	f.send(turnCompleteFrame)

	expectSequence(t, f, session, started, audio, words, speech, words, cut)
}

// The words of a turn that has ended arrive late: they are that turn's, a
// fragment and not a turn of their own.
func TestLateWordsOfAnEndedTurnAreItsOwn(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := slowEnd(t, f, 30*time.Millisecond)

	f.send(audioFrame(pcm(1, 480), "Hello"))
	f.send(generationCompleteFrame)
	expectEvents(t, session, started, audio, words, words, done) // ended by the bound
	f.send(wordsFrame(" world"))
	f.send(turnCompleteFrame)

	got := expectSequence(t, f, session, words)
	if got[0].Text != " world" || got[0].IsFinal {
		t.Errorf("the late words are %q (final %v), want a fragment", got[0].Text, got[0].IsFinal)
	}
}

// The audio of a turn that ended by the bound arrives late: with nothing said
// since, it is that turn's tail, passed on without a turn of its own. (For a
// turn that ended on its turnComplete: TestTurnCompleteBeforeTheLastAudioFrame.)
func TestLateAudioOfAnEndedTurnIsItsTail(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := slowEnd(t, f, 30*time.Millisecond)

	f.send(audioFrame(pcm(1, 480), "Hello"))
	f.send(generationCompleteFrame)
	expectEvents(t, session, started, audio, words, words, done) // ended by the bound
	f.send(audioFrame(pcm(2, 480), ""))
	f.send(turnCompleteFrame)

	expectSequence(t, f, session, audio)
}

// asksOverACall is everything that can be said to the service while the call fc_1
// waits for its result.
var asksOverACall = []struct {
	name   string
	say    func(session *Session) error
	isLine bool
}{
	{"a line", func(s *Session) error { return s.SpeakText("Goodbye", true) }, true},
	{"a cue", func(s *Session) error { return s.SendUserText("The caller pressed 2.") }, false},
	{"a tool result", func(s *Session) error { return s.SendToolResult("fc_1", `"shipped"`) }, false},
}

// Whatever is said to the service on the end of a turn is answered in a turn of
// its own, never in the tail of the one that ended. The turn ends here on its
// turnComplete alone, while a call made before it still waits for its result.
func TestWhatIsSaidOnTheEndOfATurnHasItsOwnTurn(t *testing.T) {
	for _, c := range asksOverACall {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeLive(t, acceptSetup)
			session := slowEnd(t, f, 5*time.Second)

			f.send(toolCallFrame("fc_1", "lookup_order", `{}`))
			f.send(audioFrame(pcm(1, 480), "One moment."))
			f.send(turnCompleteFrame)
			expectEvents(t, session, started, toolCall, done, started, audio, words, words, done)
			if err := c.say(session); err != nil {
				t.Fatal(err)
			}
			f.awaitFrames(3) // the answer follows what was said
			f.send(audioFrame(pcm(2, 480), "Goodbye"))
			f.send(turnCompleteFrame)

			got := expectSequence(t, f, session, started, audio, words, words, done)
			if got[0].IsSpokenLine != c.isLine {
				t.Errorf("the turn is marked as a spoken line: %v, want %v", got[0].IsSpokenLine, c.isLine)
			}
		})
	}
}

// A tool result sent while a turn is open is answered in a turn of its own, also
// when the end of the open turn is read after it, or while it is being sent.
func TestAResultSentInAnOpenTurnIsAnsweredInItsOwnTurn(t *testing.T) {
	endings := []struct {
		name   string
		before []string // sent ahead of the result, and not waited for
		after  []string
	}{
		{"turnComplete alone", nil, []string{turnCompleteFrame}},
		{"generationComplete then turnComplete", nil, []string{generationCompleteFrame, turnCompleteFrame}},
		{"turnComplete on its way as the result is sent", []string{turnCompleteFrame}, nil},
	}
	for _, ending := range endings {
		t.Run(ending.name, func(t *testing.T) {
			f := newFakeLive(t, acceptSetup)
			session := slowEnd(t, f, 5*time.Second)

			f.send(toolCallFrame("fc_1", "lookup_order", `{}`))
			f.send(audioFrame(pcm(1, 480), "One moment."))
			expectEvents(t, session, started, toolCall, done, started, audio, words)
			for _, frame := range ending.before {
				f.send(frame)
			}
			if err := session.SendToolResult("fc_1", `"shipped"`); err != nil {
				t.Fatal(err)
			}
			for _, frame := range ending.after {
				f.send(frame)
			}
			f.send(audioFrame(pcm(2, 480), "It shipped."))
			f.send(turnCompleteFrame)

			expectSequence(t, f, session, words, done, started, audio, words, words, done)
		})
	}
}

// Whatever is said while generationComplete is being read is answered in a turn
// of its own. The words of that frame go out before its end is looked at, so
// what is said on them lands before, during or after that, and the turn it was
// said over ends as a cut or as finished accordingly.
func TestWhatIsSaidAsGenerationCompletesHasItsOwnTurn(t *testing.T) {
	for _, c := range asksOverACall {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeLive(t, acceptSetup)
			session := slowEnd(t, f, 5*time.Second)

			f.send(toolCallFrame("fc_1", "lookup_order", `{}`))
			f.send(strings.TrimSuffix(audioFrame(pcm(1, 480), "One moment."), "}}") + `,"generationComplete":true}}`)
			expectEvents(t, session, started, toolCall, done, started, audio, words)
			if err := c.say(session); err != nil {
				t.Fatal(err)
			}
			f.awaitFrames(3) // the answer follows what was said
			f.send(turnCompleteFrame)
			expectEvents(t, session, words)
			if end := nextEvent(t, session); end.Type != done && end.Type != cut {
				t.Fatalf("the turn ended with %s", end.Type)
			}
			f.send(audioFrame(pcm(2, 480), "Goodbye"))
			f.send(turnCompleteFrame)

			got := expectSequence(t, f, session, started, audio, words, words, done)
			if got[0].IsSpokenLine != c.isLine {
				t.Errorf("the turn is marked as a spoken line: %v, want %v", got[0].IsSpokenLine, c.isLine)
			}
		})
	}
}

// A line said while a finished turn waits for its own end ends that turn, and
// has a turn of its own.
func TestALineSaidWhileAFinishedTurnWaitsHasItsOwnTurn(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := slowEnd(t, f, 5*time.Second)

	f.send(audioFrame(pcm(1, 480), "Anything"))
	f.send(generationCompleteFrame)
	f.send(wordsFrame(" else?")) // read after generationComplete: the turn waits
	expectEvents(t, session, started, audio, words, words)
	if err := session.SpeakText("Goodbye", true); err != nil {
		t.Fatal(err)
	}
	expectEvents(t, session, words, done)
	f.send(audioFrame(pcm(2, 480), "Goodbye"))

	got := expectEvents(t, session, started, audio, words)
	if !got[0].IsSpokenLine {
		t.Error("the turn that says the line is not marked as one")
	}
}

// A turn that was fenced has no tail: audio that arrives after its end is not
// passed on as the rest of what the caller stopped.
func TestAudioAfterAFencedTurnIsNotItsTail(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := slowEnd(t, f, 5*time.Second)

	f.send(audioFrame(pcm(1, 480), "Your order"))
	expectEvents(t, session, started, audio, words)
	if err := session.Interrupt(provider.InterruptReasonDTMF, 100); err != nil {
		t.Fatal(err)
	}
	f.send(turnCompleteFrame)
	f.send(audioFrame(pcm(2, 480), ""))

	expectEvents(t, session, words, cut, started, audio)
}

//
// A turn's own end.
//

// Words that trail the audio and come between generationComplete and
// turnComplete are in the turn's final transcript, announced before its end:
// the consumer judges the turn on that line when it ends.
func TestWordsBetweenTheTwoEndingsAreInTheFinalLine(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := slowEnd(t, f, 5*time.Second)

	f.send(audioFrame(pcm(1, 480), "Hello"))
	f.send(generationCompleteFrame)
	f.send(wordsFrame(" world"))
	f.send(turnCompleteFrame)

	got := expectSequence(t, f, session, started, audio, words, words, words, done)
	if got[4].Text != "Hello world" || !got[4].IsFinal {
		t.Errorf("the finished line is %q (final %v)", got[4].Text, got[4].IsFinal)
	}
}

// The end of a finished turn is not held without a bound: with no turnComplete
// it ends when the bound passes, and the turnComplete that comes later is the
// ended turn's, swallowed.
func TestATurnWhoseOwnEndNeverComesStillEnds(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := slowEnd(t, f, 30*time.Millisecond)

	f.send(audioFrame(pcm(1, 480), "Hello"))
	f.send(generationCompleteFrame)
	got := expectEvents(t, session, started, audio, words, words, done)
	if got[4].IsAbandoned {
		t.Error("a turn that finished generating was reported as given up")
	}
}

// What is said to the service ends the finished turn at once, ahead of what is
// said: the turn does not wait out its bound for an answer to something new.
func TestACallerStartingEndsTheFinishedTurnAhead(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := slowEnd(t, f, 5*time.Second)

	f.send(audioFrame(pcm(1, 480), "Hello"))
	f.send(generationCompleteFrame)
	f.send(activityStartFrame)

	expectSequence(t, f, session, started, audio, words, words, done, speech)
}

// A call made while a finished turn waits for its end is a turn of its own: a
// call is never the tail of anything, and a hangup armed in the call's turn
// runs on the playback of a later one.
func TestACallEndsAFinishedTurnAheadOfItself(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := slowEnd(t, f, 5*time.Second)

	f.send(audioFrame(pcm(1, 480), "One moment."))
	f.send(generationCompleteFrame)
	f.send(toolCallFrame("fc_1", "lookup_order", `{}`))

	expectSequence(t, f, session, started, audio, words, words, done, started, toolCall, done)
}

//
// The turnComplete of a turn that already ended.
//

// A turn that ends at its generation, because the bound ran out, still gets its
// turnComplete from the service. When a line has been said meanwhile, that one
// must not end the line in half.
func TestALateTurnCompleteDoesNotEndTheLineThatReplacedTheTurn(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := slowEnd(t, f, 30*time.Millisecond)

	f.send(audioFrame(pcm(1, 480), "Anything else?"))
	f.send(generationCompleteFrame)
	expectEvents(t, session, started, audio, words, words, done)

	if err := session.SpeakText("Goodbye", true); err != nil {
		t.Fatal(err)
	}
	f.send(audioFrame(pcm(2, 480), "Good"))
	f.send(turnCompleteFrame) // the first turn's own end, late
	f.send(audioFrame(pcm(3, 480), "bye"))
	f.send(generationCompleteFrame)
	f.send(turnCompleteFrame)

	got := expectSequence(t, f, session, started, audio, words, audio, words, words, done)
	if !got[0].IsSpokenLine {
		t.Error("the turn that says the line is not marked as one")
	}
	if got[5].Text != "Goodbye" {
		t.Errorf("the line that was said is %q, want all of it in one turn", got[5].Text)
	}
}

// A turn that was cut owes its turnComplete as well: the reply to the caller
// that began first is not ended by it.
func TestACutTurnsTurnCompleteDoesNotEndTheNextTurn(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := slowEnd(t, f, 5*time.Second)

	f.send(audioFrame(pcm(1, 480), "Your order"))
	f.send(activityStartFrame)
	f.send(interruptedFrame)
	f.send(activityEndFrame)
	f.send(audioFrame(pcm(2, 480), "Sure,"))
	f.send(turnCompleteFrame) // the cut turn's own end
	f.send(audioFrame(pcm(3, 480), "go on."))
	f.send(generationCompleteFrame)
	f.send(turnCompleteFrame)

	got := expectSequence(t, f, session,
		started, audio, words, speech, words, cut, speechEnd,
		started, audio, words, audio, words, words, done)
	if got[12].Text != "Sure,go on." {
		t.Errorf("the reply is %q, want one turn with both halves", got[12].Text)
	}
}

// The turn a tool call ended owes no turnComplete until the reply to its result
// ends, and a call the caller cancels owes the one that closes the cancelled
// turn: it is swallowed, and the next turn is whole.
func TestACancelledCallsTurnCompleteDoesNotEndTheNextTurn(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := slowEnd(t, f, 5*time.Second)

	f.send(toolCallFrame("fc_1", "lookup_order", `{}`))
	f.send(activityStartFrame)
	f.send(toolCancellationFrame("fc_1"))
	f.send(interruptedFrame)
	f.send(activityEndFrame)
	f.send(audioFrame(pcm(2, 480), "Sorry,"))
	f.send(turnCompleteFrame) // the cancelled call's turn, ended
	f.send(audioFrame(pcm(3, 480), "go on."))
	f.send(generationCompleteFrame)
	f.send(turnCompleteFrame)

	got := expectSequence(t, f, session, started, toolCall, done, speech, speechEnd,
		started, audio, words, audio, words, words, done)
	if got[10].Text != "Sorry,go on." {
		t.Errorf("the reply is %q, want one turn with both halves", got[10].Text)
	}
}

// A turn this client replaced with a cue ends as the cut it is, and the
// turnComplete the service sends for it later does not end the cue's turn.
func TestAReplacedTurnsTurnCompleteDoesNotEndTheCuesTurn(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := slowEnd(t, f, 5*time.Second)

	f.send(audioFrame(pcm(1, 480), "Your order"))
	expectEvents(t, session, started, audio, words)
	if err := session.SendUserText("The caller pressed 2."); err != nil {
		t.Fatal(err)
	}
	f.send(interruptedFrame)
	f.send(audioFrame(pcm(2, 480), "Pressing 2,"))
	f.send(turnCompleteFrame) // the replaced turn's own end
	f.send(audioFrame(pcm(3, 480), "here is the menu."))
	f.send(generationCompleteFrame)
	f.send(turnCompleteFrame)

	got := expectSequence(t, f, session, words, cut, started, audio, words, audio, words, words, done)
	if got[1].InterruptedBy != provider.InterruptReasonSystem {
		t.Errorf("the replaced turn was cut by %q", got[1].InterruptedBy)
	}
	if got[7].Text != "Pressing 2,here is the menu." {
		t.Errorf("the cue's reply is %q", got[7].Text)
	}
}

// A turnComplete that no turn waits for (the first of a session, a second one)
// does nothing.
func TestAStrayTurnCompleteEndsNothing(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	f.send(activityStartFrame)
	f.send(turnCompleteFrame)
	f.send(audioFrame(pcm(1, 480), "Hi."))
	f.send(turnCompleteFrame)
	f.send(turnCompleteFrame)

	expectSequence(t, f, session, speech, started, audio, words, words, done)
}

//
// Half a sample.
//

// A half sample held when a turn is replaced is not the first half of one of
// the next turn: every path that fences or abandons a turn forgets it.
func TestAHalfSampleIsForgottenWhenATurnIsFencedOrAbandoned(t *testing.T) {
	cases := map[string]func(t *testing.T, session *Session, f *fakeLive){
		"a keypress": func(t *testing.T, session *Session, f *fakeLive) {
			t.Helper()
			if err := session.Interrupt(provider.InterruptReasonDTMF, 100); err != nil {
				t.Fatal(err)
			}
			f.send(generationCompleteFrame) // the fenced turn ends
		},
		"a cue": func(t *testing.T, session *Session, f *fakeLive) {
			t.Helper()
			if err := session.SendUserText("The caller pressed 2."); err != nil {
				t.Fatal(err)
			}
			f.send(interruptedFrame)
		},
		"a cut": func(t *testing.T, session *Session, f *fakeLive) {
			t.Helper()
			f.send(activityStartFrame)
			f.send(interruptedFrame)
			f.send(activityEndFrame)
		},
	}
	for name, end := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFakeLive(t, acceptSetup)
			session := slowEnd(t, f, 5*time.Second)

			f.send(audioFrame([]byte{1, 2, 3}, "Your")) // 3 is half a sample
			expectEvents(t, session, started, audio, words)
			end(t, session, f)
			f.send(turnCompleteFrame)
			f.send(audioFrame([]byte{8, 8}, "Next."))
			f.send(generationCompleteFrame)
			f.send(turnCompleteFrame)

			var next []byte
			for _, event := range untilBarrier(t, f, session) {
				if event.Type == audio {
					next = event.Audio
				}
			}
			if len(next) != 2 || next[0] != 8 || next[1] != 8 {
				t.Errorf("the next turn's audio is %v: a byte of the replaced turn was carried into it", next)
			}
		})
	}
}

func TestTheHalfSampleOfAnAbandonedTurnIsForgotten(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := stallSession(t, f)

	f.send(audioFrame([]byte{1, 2, 3}, "Your"))
	expectEvents(t, session, started, audio, words, words, provider.EventTypeError, done)
	f.send(generationCompleteFrame) // the boundary of the abandoned turn
	f.send(audioFrame([]byte{8, 8}, "Next."))
	f.send(generationCompleteFrame)
	f.send(turnCompleteFrame)

	var next []byte
	for _, event := range untilBarrier(t, f, session) {
		if event.Type == audio {
			next = event.Audio
		}
	}
	if len(next) != 2 || next[0] != 8 {
		t.Errorf("the next turn's audio is %v: a byte of the abandoned turn was carried into it", next)
	}
}

// A frame that carries audio and the cut together delivers its audio to the turn
// it cuts; it does not open a turn after the cut.
func TestAudioInTheFrameThatCutsBelongsToTheCutTurn(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := slowEnd(t, f, 5*time.Second)

	f.send(audioFrame(pcm(1, 480), "Your"))
	f.send(strings.TrimSuffix(audioFrame(pcm(2, 480), ""), "}}") + `,"interrupted":true}}`)
	f.send(turnCompleteFrame)

	expectSequence(t, f, session, started, audio, words, audio, words, cut)
}
