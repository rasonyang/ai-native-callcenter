// SPDX-License-Identifier: Apache-2.0

package gemini

import (
	"bytes"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

const (
	started   = provider.EventTypeResponseStarted
	done      = provider.EventTypeResponseDone
	audio     = provider.EventTypeAudioDelta
	words     = provider.EventTypeOutputTranscript
	heard     = provider.EventTypeInputTranscript
	cut       = provider.EventTypeInterrupted
	speech    = provider.EventTypeSpeechStarted
	speechEnd = provider.EventTypeSpeechStopped
	toolCall  = provider.EventTypeToolCall
)

//
// A turn.
//

// A normal turn is one start and one end: the audio and the words are mapped
// as they come, the finished line is announced once before the end, and the
// usage that rides turnComplete goes to the quota once, whichever turn is
// current by then.
func TestANormalTurn(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	meter := &fakeMeter{}
	session := startedSession(t, f, provider.WithMeter(meter))

	f.send(audioFrame(pcm(1, 480), "Hello, "))
	f.send(audioFrame(pcm(2, 960), "this is NovaNet."))
	f.send(`{}`)
	f.send(generationCompleteFrame)
	f.send(turnCompleteFrame)

	got := expectSequence(t, f, session, started, audio, words, audio, words, words, done)
	if !bytes.Equal(got[1].Audio, pcm(1, 480)) || !bytes.Equal(got[3].Audio, pcm(2, 960)) {
		t.Error("the audio did not arrive as the service sent it")
	}
	if got[2].Text != "Hello, " || got[2].IsFinal || got[4].Text != "this is NovaNet." || got[4].IsFinal {
		t.Errorf("the fragments are %q and %q, each only its own words", got[2].Text, got[4].Text)
	}
	if got[5].Text != "Hello, this is NovaNet." || !got[5].IsFinal {
		t.Errorf("the finished line is %q (final %v)", got[5].Text, got[5].IsFinal)
	}
	if spent := meter.spent(); len(spent) != 1 || spent[0] != 240 {
		t.Errorf("the quota was told %v, want the response's 240 tokens once", spent)
	}
}

// Several audio parts in one frame are one chunk of speech.
func TestSeveralAudioPartsOfAFrameAreOneChunk(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	two := `{"serverContent":{"modelTurn":{"parts":[` +
		`{"inlineData":{"mimeType":"audio/pcm;rate=24000","data":"AQE="}},` +
		`{"inlineData":{"mimeType":"audio/pcm;rate=24000","data":"AgI="}}]}}}`
	f.send(two)
	f.send(generationCompleteFrame)

	got := expectSequence(t, f, session, started, audio, done)
	if !bytes.Equal(got[1].Audio, []byte{1, 1, 2, 2}) {
		t.Errorf("the chunk is %v", got[1].Audio)
	}
}

// turnComplete can come first. One turn is one ending, whichever of the two
// finds it open.
func TestTurnCompleteBeforeGenerationCompleteStillEndsOnce(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	f.send(audioFrame(pcm(1, 480), "Hi."))
	f.send(turnCompleteFrame)
	f.send(generationCompleteFrame)

	expectSequence(t, f, session, started, audio, words, words, done)
}

// The service can send turnComplete before the last audio frame of the turn.
// That frame is the end of the sentence, so it is played; it is not a second
// turn, and it ends nothing a second time. What follows something said to the
// service is a turn of its own again.
func TestTurnCompleteBeforeTheLastAudioFrame(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	f.send(audioFrame(pcm(1, 480), "Your order has shipped."))
	f.send(turnCompleteFrame)
	f.send(audioFrame(pcm(9, 480), "words of the tail"))
	f.send(generationCompleteFrame)

	// Said to the service: the caller speaks, and the next reply is a new turn.
	f.send(activityStartFrame)
	f.send(activityEndFrame)
	f.send(audioFrame(pcm(3, 480), "Anything else?"))
	f.send(generationCompleteFrame)

	got := expectSequence(t, f, session,
		started, audio, words, words, done, // the turn, announced once
		audio,             // its tail: audio, no turn
		words,             // its late words: a fragment, no turn
		speech, speechEnd, // the caller
		started, audio, words, words, done) // the next turn
	if !bytes.Equal(got[5].Audio, pcm(9, 480)) {
		t.Error("the tail audio was not passed on")
	}
}

// A frame that carries nothing, an empty serverContent, a resumption update and
// a key this client does not know are not events; the unknown key is logged
// once however often it comes.
func TestEmptyFramesAndAnUnknownFrameAreIgnored(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session, logs := testSession(t, f)
	start(t, session, testConfig())

	f.send(`{}`)
	f.send("{\n  \"serverContent\": {}\n}\n")
	f.send(`{"sessionResumptionUpdate":{"newHandle":"x","resumable":true}}`)
	f.send(`{"someFutureThing":{"a":1}}`)
	f.send(`{"someFutureThing":{"a":2}}`)
	f.send(`{"serverContent":{"outputTranscription":{}}}`)
	f.send(`not json at all`)

	expectSequence(t, f, session)
	if got := strings.Count(logs.String(), "someFutureThing"); got != 1 {
		t.Errorf("the unknown key was logged %d times, want once", got)
	}
}

//
// The caller.
//

// voiceActivity is the caller starting and stopping; the transcript is one
// whole utterance, final.
func TestCallerSpeechIsMappedFromVoiceActivity(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	beforeStart := time.Now()
	f.send(activityStartFrame)
	awaitEvent(t, session, speech)
	afterStart := time.Now()
	f.send(callerWordsFrame("Where is my order"))
	heardEvent := awaitEvent(t, session, heard)
	f.send(activityEndFrame)
	awaitEvent(t, session, speechEnd)

	if heardEvent.Text != "Where is my order" || !heardEvent.IsFinal {
		t.Errorf("the transcript is %q (final %v)", heardEvent.Text, heardEvent.IsFinal)
	}
	if heardEvent.StartedAt.Before(beforeStart.Add(-time.Second)) || heardEvent.StartedAt.After(afterStart.Add(time.Second)) {
		t.Errorf("StartedAt = %v, want the voice-activity start between %v and %v",
			heardEvent.StartedAt, beforeStart, afterStart)
	}

	// A transcript with no activity start carries no invented one.
	f.send(callerWordsFrame("no start reported"))
	heardEvent = awaitEvent(t, session, heard)
	if !heardEvent.StartedAt.IsZero() {
		t.Errorf("StartedAt = %v without a voice-activity start, want zero", heardEvent.StartedAt)
	}
}

// A voice-activity start that gets no transcript (a cough, line noise, an
// empty transcription) is not an utterance. The next transcript carries its
// own start, not the stray one's: a start from before the bot's turn would
// stamp the line as said before it, and the actor marks it as transcribed
// after a reaction that came before it was said (#587).
func TestAStartWithNoTranscriptDoesNotShiftTheNextStart(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)
	var now atomic.Int64
	session.clock = func() time.Time { return time.Unix(0, now.Load()).UTC() }

	noise := time.Unix(1_700_000_000, 0).UTC()
	now.Store(noise.UnixNano())
	f.send(activityStartFrame)
	awaitEvent(t, session, speech)
	f.send(activityEndFrame)
	awaitEvent(t, session, speechEnd)

	// A bot turn in between: the stray start is before it, the utterance after.
	f.send(audioFrame(pcm(1, 480), "Your order is on its way."))
	f.send(generationCompleteFrame)
	f.send(turnCompleteFrame)
	expectEvents(t, session, started, audio, words, words, done)

	said := noise.Add(4 * time.Second)
	now.Store(said.UnixNano())
	f.send(activityStartFrame)
	awaitEvent(t, session, speech)
	f.send(activityEndFrame)
	awaitEvent(t, session, speechEnd)
	f.send(callerWordsFrame("No"))
	heardEvent := awaitEvent(t, session, heard)

	if !heardEvent.StartedAt.Equal(said) {
		t.Errorf("StartedAt = %v, want the utterance's own start %v, not the stray start %v",
			heardEvent.StartedAt, said, noise)
	}
}

//
// A cut.
//

// The caller speaks over the model. interrupted and the voiceActivity start
// arrive in either order, and the call is told once of each: it must see one
// cut and one start, and the turnComplete with usage that follows ends nothing.
func TestInterruptedWithAudioDelivered(t *testing.T) {
	cases := map[string][]string{
		"start first":       {activityStartFrame, interruptedFrame},
		"interrupted first": {interruptedFrame, activityStartFrame},
	}
	for name, order := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFakeLive(t, acceptSetup)
			meter := &fakeMeter{}
			session := startedSession(t, f, provider.WithMeter(meter))

			f.send(audioFrame(pcm(1, 480), "Your order is on"))
			for _, frame := range order {
				f.send(frame)
			}
			f.send(`{"serverContent":{"turnComplete":true},"usageMetadata":` + recordedInterruptedUsage + `}`)

			want := []provider.EventType{started, audio, words, words, cut, speech}
			if order[0] == activityStartFrame {
				want = []provider.EventType{started, audio, words, speech, words, cut}
			}
			got := expectSequence(t, f, session, want...)
			var interrupted provider.Event
			for _, event := range got {
				if event.Type == cut {
					interrupted = event
				}
			}
			if interrupted.InterruptedBy != provider.InterruptReasonSpeech {
				t.Errorf("the cut was reported as %q, want the caller's", interrupted.InterruptedBy)
			}
			if spent := meter.spent(); len(spent) != 1 || spent[0] != 468 {
				t.Errorf("the quota was told %v, want the cut turn's 468 tokens once", spent)
			}
		})
	}
}

// The caller speaks when nothing of a turn was delivered: no turn was opened, so
// there is nothing to cut and nothing is invented. The start is still the
// caller's, which is what makes the call flush what it still plays.
func TestInterruptedWithNoAudioDelivered(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	f.send(activityStartFrame)
	f.send(interruptedFrame)
	f.send(turnCompleteFrame)

	expectSequence(t, f, session, speech)
}

// Words alone open no turn: there is nothing to cut, and nothing is invented.
func TestInterruptedOverWordsAlone(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	f.send(activityStartFrame)
	f.send(wordsFrame("Let me"))
	f.send(interruptedFrame)
	f.send(wordsFrame(" check"))
	f.send(turnCompleteFrame)

	expectSequence(t, f, session, speech)
}

// Whatever follows a cut is one ending, however many boundary frames come.
func TestACutTurnIsEndedOnce(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	f.send(audioFrame(pcm(1, 480), "Well"))
	f.send(interruptedFrame)
	f.send(interruptedFrame)
	f.send(generationCompleteFrame)
	f.send(turnCompleteFrame)

	expectSequence(t, f, session, started, audio, words, words, cut)
}

// After a cut nothing of that turn is wanted, but the reply to what the caller
// said is: it opens a turn of its own.
func TestTheReplyAfterACutIsANewTurn(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	f.send(audioFrame(pcm(1, 480), "Well"))
	f.send(activityStartFrame)
	f.send(interruptedFrame)
	f.send(turnCompleteFrame)
	f.send(activityEndFrame)
	f.send(callerWordsFrame("Stop"))
	f.send(audioFrame(pcm(2, 480), "Sure."))
	f.send(generationCompleteFrame)

	expectSequence(t, f, session,
		started, audio, words, speech, words, cut,
		speechEnd, heard,
		started, audio, words, words, done)
}

//
// Tools. They are BLOCKING: the service holds the turn open until the result.
//

// A call is a TOOL_CALL that ends the turn it was made in, because the words
// that answer the result must be a turn of their own (events.go). The result is
// one toolResponse, and the first output after it opens that turn.
func TestABlockingToolCallAnswered(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	f.send(audioFrame(pcm(1, 480), "Let me check."))
	f.send(toolCallFrame("fc_1", "lookup_order", `{"order_id":"A-1001"}`))
	got := expectEvents(t, session, started, audio, words, toolCall, words, done)
	call := got[3]
	if call.ToolCallID != "fc_1" || call.ToolName != "lookup_order" || call.ToolArgs != `{"order_id":"A-1001"}` {
		t.Errorf("the call is %+v", call)
	}

	if err := session.SendToolResult("fc_1", `{"status":"shipped"}`); err != nil {
		t.Fatal(err)
	}
	want, _ := buildToolResponse([]toolResult{{ID: "fc_1", Name: "lookup_order", Output: `{"status":"shipped"}`}})
	if got := f.awaitFrames(3)[2]; !bytes.Equal(got, want) {
		t.Errorf("the result is\n%s\nwant\n%s", got, want)
	}

	// The held turn goes on: its words are a new turn, ended once.
	f.send(audioFrame(pcm(2, 480), "It has shipped."))
	f.send(generationCompleteFrame)
	f.send(turnCompleteFrame)
	expectSequence(t, f, session, started, audio, words, words, done)
}

// A call with no arguments goes up as an empty object, not nothing.
func TestAToolCallWithoutArguments(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	f.send(`{"toolCall":{"functionCalls":[{"name":"hangup","id":"fc_2"}]}}`)
	got := expectEvents(t, session, started, toolCall, done)
	if got[1].ToolArgs != "{}" {
		t.Errorf("the arguments are %q", got[1].ToolArgs)
	}
}

// The service sends one call to a frame. Calls answered together go in one
// frame, in the order they were made, whatever order the results arrive in.
func TestTwoCallsOfOneTurnAnsweredTogether(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	f.send(toolCallFrame("fc_1", "lookup_order", `{"order_id":"A-1"}`))
	f.send(toolCallFrame("fc_2", "lookup_order", `{"order_id":"B-2"}`))
	expectEvents(t, session, started, toolCall, done, started, toolCall, done)

	if err := session.SendToolResult("fc_2", `"two"`); err != nil {
		t.Fatal(err)
	}
	if got := f.barrier(t, session); len(got) != 2 {
		t.Fatalf("a result went out while a call of the turn was unanswered: %v", f.kinds())
	}
	if err := session.SendToolResult("fc_1", `"one"`); err != nil {
		t.Fatal(err)
	}
	want, _ := buildToolResponse([]toolResult{
		{ID: "fc_1", Name: "lookup_order", Output: `"one"`},
		{ID: "fc_2", Name: "lookup_order", Output: `"two"`},
	})
	// setup, opening, the barrier above, and the one result.
	got := f.awaitFrames(4)
	if !bytes.Equal(got[3], want) {
		t.Errorf("the result is\n%s\nwant\n%s", got[3], want)
	}
	if kinds := f.kinds(); kinds[3] != "toolResponse" || len(kinds) != 4 {
		t.Errorf("the frames are %v", kinds)
	}
}

// A call that arrives after the first was answered is answered by itself.
func TestACallThatArrivesAfterTheFirstWasAnswered(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	f.send(toolCallFrame("fc_1", "lookup_order", `{}`))
	expectEvents(t, session, started, toolCall, done)
	if err := session.SendToolResult("fc_1", `"one"`); err != nil {
		t.Fatal(err)
	}
	f.send(toolCallFrame("fc_2", "lookup_order", `{}`))
	expectEvents(t, session, started, toolCall, done)
	if err := session.SendToolResult("fc_2", `"two"`); err != nil {
		t.Fatal(err)
	}
	f.awaitFrames(4)
	if kinds := f.kinds(); kinds[2] != "toolResponse" || kinds[3] != "toolResponse" || len(kinds) != 4 {
		t.Errorf("the frames are %v", kinds)
	}
}

// The caller speaks over a call that is waiting: the service cancels it, cuts
// the turn it held and does not make the call again. The turn that made the call
// was over already, so the call sees the caller and nothing else, and the result
// that arrives for the cancelled id is dropped, not sent.
func TestAToolCallCancelledByCallerSpeech(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	f.send(toolCallFrame("fc_1", "lookup_order", `{}`))
	expectEvents(t, session, started, toolCall, done)

	f.send(toolCancellationFrame("fc_1"))
	f.send(activityStartFrame)
	f.send(interruptedFrame)
	f.send(turnCompleteFrame)
	expectSequence(t, f, session, speech)

	if err := session.SendToolResult("fc_1", `"late"`); err != nil {
		t.Errorf("a result for a cancelled call is not a failure of the call: %v", err)
	}
	if got := f.barrier(t, session); len(got) != 2 {
		t.Errorf("a result for a cancelled call went out: %v", f.kinds())
	}
}

// A cancellation that has not reached us yet is no different: a user turn of
// ours settles the pending call at once, and its result is dropped.
func TestAUserTurnWithACallPendingCancelsIt(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	f.send(toolCallFrame("fc_1", "lookup_order", `{}`))
	expectEvents(t, session, started, toolCall, done)

	if err := session.SendUserText("The caller pressed 1."); err != nil {
		t.Fatal(err)
	}
	if err := session.SendToolResult("fc_1", `"late"`); err != nil {
		t.Errorf("a result for a cancelled call is not a failure of the call: %v", err)
	}
	if got := f.barrier(t, session); len(got) != 3 {
		t.Errorf("a result for a cancelled call went out: %v", f.kinds())
	}
}

// An id the service never made, or one already answered, is an error and sends
// nothing.
func TestAResultForAnUnknownOrAnsweredCall(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	if err := session.SendToolResult("fc_nope", `{}`); err == nil {
		t.Error("a result for a call nobody made was accepted")
	}
	f.send(toolCallFrame("fc_1", "lookup_order", `{}`))
	expectEvents(t, session, started, toolCall, done)
	if err := session.SendToolResult("fc_1", `{}`); err != nil {
		t.Fatal(err)
	}
	if err := session.SendToolResult("fc_1", `{}`); err == nil {
		t.Error("a call was answered twice")
	}
	if got := f.barrier(t, session); len(got) != 3 {
		t.Errorf("the frames are %v", f.kinds())
	}
}

// A model that answers a result with nothing at all is reported as the empty
// turn it was, not left for the watchdog.
func TestAResultAnsweredWithNothing(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	f.send(toolCallFrame("fc_1", "lookup_order", `{}`))
	expectEvents(t, session, started, toolCall, done)
	if err := session.SendToolResult("fc_1", `{}`); err != nil {
		t.Fatal(err)
	}
	f.send(generationCompleteFrame)
	f.send(turnCompleteFrame)

	expectSequence(t, f, session, started, done)
}

// A call made in a turn that was stopped is not run: the caller no longer hears
// that turn.
func TestAToolCallInAStoppedTurnIsNotRun(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	f.send(audioFrame(pcm(1, 480), "Let me"))
	expectEvents(t, session, started, audio, words)
	if err := session.Interrupt(provider.InterruptReasonSystem, 40); err != nil {
		t.Fatal(err)
	}
	f.send(toolCallFrame("fc_1", "lookup_order", `{}`))
	f.send(generationCompleteFrame)

	expectSequence(t, f, session, words, cut)
	if err := session.SendToolResult("fc_1", `{}`); err != nil {
		t.Errorf("the dropped call's result is not a failure: %v", err)
	}
	if got := f.barrier(t, session); len(got) != 2 {
		t.Errorf("a result for a call that was never run went out: %v", f.kinds())
	}
}

//
// Instructions mid-call.
//

// A phase move re-pins the instructions and answers the call: the two frames go
// out in that order, so the reply follows the new phase (measured 4 of 4).
func TestAContextUpdateBeforeAToolResponse(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	f.send(toolCallFrame("fc_1", "lookup_order", `{}`))
	expectEvents(t, session, started, toolCall, done)
	if err := session.UpdateInstructions("Phase two."); err != nil {
		t.Fatal(err)
	}
	if err := session.SendToolResult("fc_1", `{"ok":1}`); err != nil {
		t.Fatal(err)
	}
	f.awaitFrames(4)
	if kinds := f.kinds(); kinds[2] != "contextUpdate" || kinds[3] != "toolResponse" || len(kinds) != 4 {
		t.Errorf("the frames are %v", kinds)
	}
}

// An update while a reply is being generated is one frame, and changes nothing about the turn being said: it is not a
// cut and not a cue.
func TestAContextUpdateWhileAReplyIsGenerated(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	f.send(audioFrame(pcm(1, 480), "Your order"))
	expectEvents(t, session, started, audio, words)
	if err := session.UpdateInstructions("Phase two."); err != nil {
		t.Fatal(err)
	}
	f.send(audioFrame(pcm(2, 480), " has shipped."))
	f.send(generationCompleteFrame)

	expectSequence(t, f, session, audio, words, words, done)
	if kinds := f.barrier(t, session); len(kinds) != 3 || f.kinds()[2] != "contextUpdate" {
		t.Errorf("the frames are %v", f.kinds())
	}
}

//
// What this side says over the model.
//

// A line pre-empts the turn in progress: what was being said is replaced, so
// the audio that arrives before the service has taken the line is not played,
// and the turn the line starts is the line.
func TestSpeakTextPreemptsATurnInProgress(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	f.send(audioFrame(pcm(1, 480), "Your order is"))
	expectEvents(t, session, started, audio, words)

	if err := session.SpeakText("We are closing.", true); err != nil {
		t.Fatal(err)
	}
	want, _ := buildTextTurn(provider.SayExactly("We are closing.", "en"))
	if got := f.awaitFrames(3)[2]; !bytes.Equal(got, want) {
		t.Errorf("the line is\n%s\nwant\n%s", got, want)
	}

	f.send(audioFrame(pcm(8, 480), "on its way"))
	f.send(interruptedFrame)
	f.send(turnCompleteFrame)
	f.send(audioFrame(pcm(2, 480), "We are closing."))
	f.send(generationCompleteFrame)
	f.send(turnCompleteFrame)

	got := expectSequence(t, f, session, words, cut, started, audio, words, words, done)
	if got[1].InterruptedBy != provider.InterruptReasonSystem {
		t.Errorf("the replaced turn was reported as cut by %q, want the application", got[1].InterruptedBy)
	}
	if !got[2].IsSpokenLine {
		t.Error("the turn that says the line is not marked as one")
	}
}

// Only the turn a line asked for is marked as the line.
func TestOnlyTheTurnOfALineIsAspokenLine(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	if err := session.SpeakText("One moment.", false); err != nil {
		t.Fatal(err)
	}
	f.send(audioFrame(pcm(1, 480), "One moment."))
	f.send(generationCompleteFrame)
	f.send(activityStartFrame)
	f.send(activityEndFrame)
	f.send(audioFrame(pcm(2, 480), "Yes?"))
	f.send(generationCompleteFrame)

	got := expectSequence(t, f, session,
		started, audio, words, words, done, speech, speechEnd, started, audio, words, words, done)
	if !got[0].IsSpokenLine || got[7].IsSpokenLine {
		t.Errorf("IsSpokenLine is %v then %v, want true then false", got[0].IsSpokenLine, got[7].IsSpokenLine)
	}
}

// A line that does not end the call is not said over a call waiting for its
// result: the turn would cancel the call and cost the conversation its answer.
// A closing line is, because the conversation is over.
func TestALineOverAPendingToolCall(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	f.send(toolCallFrame("fc_1", "lookup_order", `{}`))
	expectEvents(t, session, started, toolCall, done)

	if err := session.SpeakText("One moment.", false); err != ErrLineOverToolCall {
		t.Fatalf("a wait line over a call returned %v", err)
	}
	if got := f.barrier(t, session); len(got) != 2 {
		t.Fatalf("a line went out over a pending call: %v", f.kinds())
	}
	// The call is still answerable.
	if err := session.SendToolResult("fc_1", `{}`); err != nil {
		t.Fatalf("the refused line cost the call its result: %v", err)
	}

	f.send(toolCallFrame("fc_2", "lookup_order", `{}`))
	expectEvents(t, session, started, toolCall, done)
	if err := session.SpeakText("Goodbye.", true); err != nil {
		t.Fatalf("a closing line was refused: %v", err)
	}
	if err := session.SendToolResult("fc_2", `{}`); err != nil {
		t.Errorf("the withdrawn call's result is not a failure: %v", err)
	}
}

// Interrupt for each reason. The caller's own speech needs nothing from this
// side. A keypress or an application decision has no cancel to send, so the turn
// is fenced and ends as the cut it was, with that reason; nothing goes on the
// wire for any of them.
func TestInterruptForEachReason(t *testing.T) {
	t.Run("speech", func(t *testing.T) {
		f := newFakeLive(t, acceptSetup)
		session := startedSession(t, f)

		f.send(audioFrame(pcm(1, 480), "Well"))
		expectEvents(t, session, started, audio, words)
		if err := session.Interrupt(provider.InterruptReasonSpeech, 100); err != nil {
			t.Fatal(err)
		}
		// Not fenced: the service reports the cut itself, and what it produced
		// meanwhile still belongs to the turn.
		f.send(audioFrame(pcm(2, 480), " then"))
		f.send(generationCompleteFrame)
		expectSequence(t, f, session, audio, words, words, done)
		if got := f.barrier(t, session); len(got) != 2 {
			t.Errorf("the frames are %v", f.kinds())
		}
	})
	for _, reason := range []provider.InterruptReason{provider.InterruptReasonDTMF, provider.InterruptReasonSystem} {
		t.Run(string(reason), func(t *testing.T) {
			f := newFakeLive(t, acceptSetup)
			session := startedSession(t, f)

			f.send(audioFrame(pcm(1, 480), "Well"))
			expectEvents(t, session, started, audio, words)
			if err := session.Interrupt(reason, 100); err != nil {
				t.Fatal(err)
			}
			if err := session.Interrupt(reason, 100); err != nil {
				t.Fatal(err)
			}
			f.send(audioFrame(pcm(2, 480), " then"))
			f.send(generationCompleteFrame)

			got := expectSequence(t, f, session, words, cut)
			if got[1].InterruptedBy != reason {
				t.Errorf("the turn was reported cut by %q, want %q", got[1].InterruptedBy, reason)
			}
			if got := f.barrier(t, session); len(got) != 2 {
				t.Errorf("an interrupt put a frame on the wire: %v", f.kinds())
			}
		})
	}
	t.Run("no turn open", func(t *testing.T) {
		f := newFakeLive(t, acceptSetup)
		session := startedSession(t, f)

		for _, reason := range []provider.InterruptReason{
			provider.InterruptReasonSpeech, provider.InterruptReasonDTMF, provider.InterruptReasonSystem} {
			if err := session.Interrupt(reason, -1); err != nil {
				t.Fatal(err)
			}
		}
		// Nothing was fenced: the next turn is whole.
		f.send(audioFrame(pcm(1, 480), "Hello."))
		f.send(generationCompleteFrame)
		expectSequence(t, f, session, started, audio, words, words, done)
	})
}

// A keypress is interrupt then cue. The cue pre-empts for real, and the turn
// is still reported as the keypress's.
func TestAKeypressKeepsItsReasonThroughTheCue(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	f.send(audioFrame(pcm(1, 480), "Well"))
	expectEvents(t, session, started, audio, words)
	if err := session.Interrupt(provider.InterruptReasonDTMF, 100); err != nil {
		t.Fatal(err)
	}
	if err := session.SendUserText("The caller pressed 2."); err != nil {
		t.Fatal(err)
	}
	f.send(interruptedFrame)
	f.send(turnCompleteFrame)

	got := expectSequence(t, f, session, words, cut)
	if got[1].InterruptedBy != provider.InterruptReasonDTMF {
		t.Errorf("the turn was reported cut by %q, want the keypress", got[1].InterruptedBy)
	}
}

// The end of the caller's speech rides with the final transcript when the
// engine reports it, so a response that began mid-sentence is not read as the
// answer to the sentence (#1060). A transcript that beats ACTIVITY_END carries
// no end, and the start decides as it did for #587.
func TestCallerTranscriptCarriesTheEndOfTheSpeech(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)
	var now atomic.Int64
	session.clock = func() time.Time { return time.Unix(0, now.Load()).UTC() }

	start := time.Unix(1_700_000_000, 0).UTC()
	now.Store(start.UnixNano())
	f.send(activityStartFrame)
	awaitEvent(t, session, speech)
	now.Store(start.Add(2 * time.Second).UnixNano())
	f.send(activityEndFrame)
	awaitEvent(t, session, speechEnd)
	now.Store(start.Add(3 * time.Second).UnixNano())
	f.send(callerWordsFrame("Where is my order"))
	heardEvent := awaitEvent(t, session, heard)

	if !heardEvent.StartedAt.Equal(start) {
		t.Errorf("StartedAt = %v, want %v", heardEvent.StartedAt, start)
	}
	if want := start.Add(2 * time.Second); !heardEvent.EndedAt.Equal(want) {
		t.Errorf("EndedAt = %v, want %v", heardEvent.EndedAt, want)
	}

	// A transcript that arrives before the engine says the caller stopped.
	now.Store(start.Add(10 * time.Second).UnixNano())
	f.send(callerWordsFrame("and another thing"))
	heardEvent = awaitEvent(t, session, heard)
	if !heardEvent.EndedAt.IsZero() {
		t.Errorf("EndedAt = %v on a transcript that beat ACTIVITY_END, want zero", heardEvent.EndedAt)
	}

	// The stop that arrives after it belongs to no transcript and is not
	// carried by the next one.
	now.Store(start.Add(11 * time.Second).UnixNano())
	f.send(activityEndFrame)
	awaitEvent(t, session, speechEnd)
	now.Store(start.Add(12 * time.Second).UnixNano())
	f.send(callerWordsFrame("one more"))
	heardEvent = awaitEvent(t, session, heard)
	if !heardEvent.EndedAt.IsZero() {
		t.Errorf("EndedAt = %v carried from an earlier utterance's stop, want zero", heardEvent.EndedAt)
	}
}
