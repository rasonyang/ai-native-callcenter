// SPDX-License-Identifier: Apache-2.0

package gemini

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

//
// A turn this side asks for is a turn the model owes.
//
// The opening, a cue and a line are each watched from the moment they are sent,
// as a tool result is: a service that takes the request and never answers is
// given up on, and the call hears so (an abandoned response) rather than
// sitting in dead air. What is not watched is anything nobody asked for: a
// caller who says nothing, a gate that has not opened, a tool that runs long.
//

// answerTheOpening gives the model's reply to the opening, so what follows is
// about the turn under test.
func answerTheOpening(t *testing.T, f *fakeLive, session *Session) {
	t.Helper()
	f.send(audioFrame(pcm(1, 480), "Hello."))
	f.send(generationCompleteFrame)
	f.send(turnCompleteFrame)
	expectEvents(t, session, started, audio, words, words, done)
}

func TestAnOpeningTheModelNeverAnswersIsGivenUp(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := stallSession(t, f)

	events := expectEvents(t, session, started, provider.EventTypeError, done)
	if !events[2].IsAbandoned || events[1].IsFatal {
		t.Errorf("the owed opening ended as %+v after %+v", events[2], events[1])
	}
	if events[0].IsSpokenLine {
		t.Error("an opening that is not a line was marked as one")
	}
}

func TestACueTheModelNeverAnswersIsGivenUp(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := stallSession(t, f)
	answerTheOpening(t, f, session)

	if err := session.SendUserText("The caller pressed 2."); err != nil {
		t.Fatal(err)
	}
	events := expectEvents(t, session, started, provider.EventTypeError, done)
	if !events[2].IsAbandoned || events[0].IsSpokenLine {
		t.Errorf("the owed cue ended as %+v, started as %+v", events[2], events[0])
	}
}

// A line that is given up on is still the line: the call decides what to do
// about a closing line that was never said, and needs to know it was one.
func TestALineTheModelNeverSaysIsGivenUpAsALine(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := stallSession(t, f)
	answerTheOpening(t, f, session)

	if err := session.SpeakText("We are closing.", true); err != nil {
		t.Fatal(err)
	}
	events := expectEvents(t, session, started, provider.EventTypeError, done)
	if !events[0].IsSpokenLine || !events[2].IsAbandoned {
		t.Errorf("the owed line ended as %+v, started as %+v", events[2], events[0])
	}
}

// A line said once a turn has ended and never answered is given up once: nothing
// is owed after that, so nothing more is reported.
func TestALineSaidAfterATurnIsGivenUpOnce(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := stallSession(t, f)
	answerTheOpening(t, f, session)

	if err := session.SpeakText("Please hold.", false); err != nil {
		t.Fatal(err)
	}
	expectEvents(t, session, started, provider.EventTypeError, done)
	time.Sleep(3 * session.firstAudioDeadline)
	expectSequence(t, f, session)
}

// A cue that replaces a turn in progress is the turn owed once the replaced one
// has ended: the end of the old turn does not switch the watch off.
func TestACueReplacingATurnIsStillWatched(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := stallSession(t, f)

	f.send(audioFrame(pcm(1, 480), "Your order"))
	expectEvents(t, session, started, audio, words)
	if err := session.SendUserText("The caller pressed 2."); err != nil {
		t.Fatal(err)
	}
	f.send(interruptedFrame)
	f.send(turnCompleteFrame)
	events := expectEvents(t, session, words, cut, started, provider.EventTypeError, done)
	if !events[4].IsAbandoned {
		t.Errorf("the cue's turn ended as %+v", events[4])
	}
}

// A caller who says nothing is not a stall: nothing was asked of the model.
func TestACallerWhoDoesNotSpeakIsNotAStall(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := stallSession(t, f)
	answerTheOpening(t, f, session)

	time.Sleep(3 * session.firstAudioDeadline)
	expectSequence(t, f, session)
}

// A caller who starts speaking over a turn that was asked for has the floor:
// what the model owed that turn is not what the caller is waiting for.
func TestACallerSpeakingEndsTheWatchOnATurnAskedFor(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := stallSession(t, f)
	answerTheOpening(t, f, session)

	if err := session.SendUserText("The caller pressed 2."); err != nil {
		t.Fatal(err)
	}
	f.send(activityStartFrame)
	expectEvents(t, session, speech)
	time.Sleep(3 * session.firstAudioDeadline)
	expectSequence(t, f, session)
}

// The gate holds the opening back until the media path is up: until it opens
// nothing has been asked, so there is nothing to give up on.
func TestAHeldOpeningGateIsNotAStall(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session, _ := testSession(t, f)
	session.firstAudioDeadline = 250 * time.Millisecond
	session.deltaStallDeadline = 250 * time.Millisecond
	gate := make(chan struct{})
	cfg := testConfig()
	cfg.OpeningGate = gate

	result := make(chan error, 1)
	go func() { result <- session.Start(t.Context(), cfg) }()
	expectEvents(t, session, provider.EventTypeSessionReady)

	time.Sleep(3 * session.firstAudioDeadline)
	if got := untilBarrier(t, f, session); len(got) != 0 {
		t.Fatalf("a held gate produced %v", typesOf(got))
	}
	close(gate)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}

//
// A line that never started.
//

// A line asked for and not begun, then the caller speaks: the model's answer is
// to the caller, and is not the line.
func TestALineThatNeverStartedIsNotTheNextTurn(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	if err := session.SpeakText("Please hold.", false); err != nil {
		t.Fatal(err)
	}
	f.send(activityStartFrame)
	f.send(activityEndFrame)
	f.send(audioFrame(pcm(1, 480), "Yes?"))
	f.send(turnCompleteFrame)

	got := expectSequence(t, f, session, speech, speechEnd, started, audio, words, words, done)
	if got[2].IsSpokenLine {
		t.Error("the answer to the caller was marked as the line that was asked for")
	}
}

// A cue sent after a line replaces the ask: the turn that follows is the cue's.
func TestACueAfterALineIsNotTheLine(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	if err := session.SpeakText("Please hold.", false); err != nil {
		t.Fatal(err)
	}
	if err := session.SendUserText("The caller pressed 2."); err != nil {
		t.Fatal(err)
	}
	f.send(audioFrame(pcm(1, 480), "Pressing 2."))
	f.send(turnCompleteFrame)

	got := expectSequence(t, f, session, started, audio, words, words, done)
	if got[0].IsSpokenLine {
		t.Error("the cue's turn was marked as a line")
	}
}

// A second line replaces the first: one turn, one line.
func TestALaterLineReplacesTheAskForTheEarlierOne(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	if err := session.SpeakText("Please hold.", false); err != nil {
		t.Fatal(err)
	}
	if err := session.SpeakText("We are closing.", true); err != nil {
		t.Fatal(err)
	}
	f.send(audioFrame(pcm(1, 480), "We are closing."))
	f.send(turnCompleteFrame)

	got := expectSequence(t, f, session, started, audio, words, words, done)
	if !got[0].IsSpokenLine {
		t.Error("the line that was asked for last is not marked as one")
	}
}

//
// Calls the service cancels one at a time.
//

// Two calls wait; one is answered and held for the other; the service cancels
// the other. The answer that was held is sent then, or it is never sent.
func TestCancellingOneOfSeveralCallsSendsTheHeldResults(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	f.send(toolCallFrame("fc_1", "lookup_order", `{}`))
	f.send(toolCallFrame("fc_2", "lookup_order", `{}`))
	expectEvents(t, session, started, toolCall, done, started, toolCall, done)

	if err := session.SendToolResult("fc_1", `"one"`); err != nil {
		t.Fatal(err)
	}
	if got := f.barrier(t, session); len(got) != 2 {
		t.Fatalf("a result went out before the other call was settled: %v", f.kinds())
	}
	f.send(toolCancellationFrame("fc_2"))

	frames := f.awaitFrames(4) // setup, opening, barrier, the held result
	var response struct {
		ToolResponse struct {
			FunctionResponses []struct {
				ID string `json:"id"`
			} `json:"functionResponses"`
		} `json:"toolResponse"`
	}
	if err := json.Unmarshal(frames[3], &response); err != nil || len(response.ToolResponse.FunctionResponses) != 1 ||
		response.ToolResponse.FunctionResponses[0].ID != "fc_1" {
		t.Errorf("the frame after the cancellation is %s, want fc_1's result alone", frames[3])
	}
	// What the model owes now is the answer to it.
	if !session.isAnswerOwed.Load() {
		t.Error("the model is not owed an answer to the result that was sent")
	}
}

// Cancelling the last unanswered call that had no answer held sends nothing.
func TestCancellingEveryCallSendsNothing(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	f.send(toolCallFrame("fc_1", "lookup_order", `{}`))
	expectEvents(t, session, started, toolCall, done)
	f.send(toolCancellationFrame("fc_1"))
	if got := f.barrier(t, session); len(got) != 2 {
		t.Errorf("a cancelled call sent %v", f.kinds())
	}
}

//
// A result for a call that was withdrawn.
//

// The flow ran the tool and the model never saw the result: said once, with the
// tool's name, however often the result is offered, and never an error.
func TestAResultForAWithdrawnCallIsLoggedOnceWithTheToolsName(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session, logs := testSession(t, f)
	start(t, session, testConfig())
	f.awaitFrames(2)

	f.send(toolCallFrame("fc_1", "lookup_order", `{}`))
	expectEvents(t, session, started, toolCall, done)
	f.send(activityStartFrame)
	f.send(toolCancellationFrame("fc_1"))
	f.send(interruptedFrame)
	expectEvents(t, session, speech)
	untilBarrier(t, f, session)

	for i := 0; i < 2; i++ {
		if err := session.SendToolResult("fc_1", `"x"`); err != nil {
			t.Fatalf("a result for a withdrawn call returned %v, want nil", err)
		}
	}
	if got := f.barrier(t, session); len(got) != 2 {
		t.Errorf("a result for a withdrawn call was sent: %v", f.kinds())
	}
	lines := 0
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, "the model never saw its result") {
			lines++
			if !strings.Contains(line, "tool=lookup_order") {
				t.Errorf("the line does not name the tool: %s", line)
			}
		}
	}
	if lines != 1 {
		t.Errorf("%d lines were logged for the withdrawn call, want 1", lines)
	}
}
