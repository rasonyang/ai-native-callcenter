// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/media"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

// Issue #1245: on a campaign call the customer speaks over the last
// closingTailAck of the closing line. They are heard out before the call ends.

const (
	framesPerSecond  = 50
	heardOutLog      = "hearing them out before the call ends"
	noRequestLog     = "over the last of the closing line; running the armed action now"
	stillSpeakingLog = "has said more since; hearing them out further"
	requestAnswer    = "Okay, we won't call you again."
	// answerFrames is the length of requestAnswer.
	answerFrames = framesPerSecond
)

// tailCall is a campaign call whose closing line has been generated, on a leg
// that is a real queue: what the customer hears is what play lets out.
type tailCall struct {
	*leadRig
	cut *cutRig
	// sentAtCut is how many frames had been queued when the customer spoke.
	sentAtCut int
	// frameBytes is the model audio that makes one frame on the leg.
	frameBytes int
}

// tailFlow is closingRequestFlow with hangup offered in the closing phase, and
// with isDeclared false that phase declares no lead: record_lead with LOW is
// then taken in it.
func tailFlow(t *testing.T, isDeclared bool) string {
	t.Helper()
	old, tools := `"isTerminal": true,
			"lead": {"intent": "NONE"}}`, `"isTerminal": true, "tools": ["hangup"]`
	if isDeclared {
		tools += `, "lead": {"intent": "NONE"}`
	}
	if strings.Count(closingRequestFlow, old) != 1 {
		t.Fatal("the closing phase is not as expected")
	}
	return strings.Replace(closingRequestFlow, old, tools+"}", 1)
}

// closingTailOn is a call of opts that has closed on a refusal, its closing line
// of line frames generated and left frames of it still to play.
func closingTailOn(t *testing.T, opts leadRigOptions, line, left int) *tailCall {
	t.Helper()
	return closingTailAfter(t, opts, "I don't need it.", nil, line, left)
}

// closingTailAfter is closingTailOn for a call that words have closed; before,
// when set, runs ahead of the line's turn.
func closingTailAfter(t *testing.T, opts leadRigOptions, words string, before func(*leadRig), line, left int) *tailCall {
	t.Helper()
	opts.lang = "en"
	if opts.flow == "" {
		opts.flow = tailFlow(t, true)
	}
	r, cut := closedRig(t, opts, words, "decline", cutLine)
	c := &tailCall{leadRig: r, cut: cut, frameBytes: qwenFrameBytes}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the call's log:\n%s", c.logs.String())
		}
	})
	if opts.profile.Name == provider.OpenAIProfile().Name {
		c.frameBytes = media.FrameSamples // it speaks the leg's own G.711
	}
	r.leg.manual()
	if before != nil {
		before(r)
	}
	r.started()
	c.audio(line)
	c.saysWords(cutLine)
	r.ended()
	cut.await(t, "the line to finish generating", r.actions.isLineSpokenForTest)
	r.leg.play(line - left)
	return c
}

// cutTail is closingTailOn, with the customer's words (item u2) beginning there.
func cutTail(t *testing.T, line, left int) *tailCall {
	t.Helper()
	c := closingTailOn(t, leadRigOptions{}, line, left)
	c.cutsIn(t)
	return c
}

func (c *tailCall) cutsIn(t *testing.T) {
	t.Helper()
	c.sentAtCut = len(c.leg.sentFrames())
	c.speechStarted("u2")
	waitLong(t, "the customer to be heard out", func() bool { return c.logs.count(heardOutLog) == 1 })
}

// audio is frames of the model's speech, in pieces as an engine sends it: each
// call's buffers grow to the largest piece, and a run keeps many calls.
func (c *tailCall) audio(frames int) {
	const piece = 5
	for ; frames > 0; frames -= piece {
		c.send(provider.Event{Type: provider.EventTypeAudioDelta, Audio: make([]byte, c.frameBytes*min(frames, piece))})
	}
}

func (c *tailCall) saysWords(text string) {
	c.send(provider.Event{Type: provider.EventTypeOutputTranscript, Text: text, IsFinal: true})
}

// says ends the customer's utterance item with words; no final for none.
func (c *tailCall) says(item, words string) {
	c.speechStopped(item)
	if words != "" {
		c.final(item, words)
	}
}

// answersTheRequest is the turn the tool's answer asked for, heard to its end.
func (c *tailCall) answersTheRequest(t *testing.T) {
	t.Helper()
	c.started()
	c.audio(answerFrames)
	c.saysWords(requestAnswer)
	c.ended()
	waitLong(t, "the answer to be queued", func() bool { return c.leg.Pending() == answerFrames })
	if c.isFinished() {
		t.Error("the call ended before the answer was heard")
	}
	c.leg.play(answerFrames)
}

func (c *tailCall) setCap(d time.Duration) {
	c.actions.mu.Lock()
	c.actions.graceCap = d
	c.actions.mu.Unlock()
}

// assertEnded checks the call ends in the closing phase by the flow's own
// ending, with these leads, that the customer heard frames of audio after they
// cut in, and that neither the line nor anything else was asked for.
func (c *tailCall) assertEnded(t *testing.T, frames int, leads ...string) {
	t.Helper()
	waitLong(t, "the call to end", c.isFinished)
	waitLong(t, "drive to return", func() bool {
		select {
		case <-c.done:
			return true
		default:
			return false
		}
	})
	cdr := c.awaitEnd(t)
	if ops := c.sw.recorded(); cdr.HangupCause != "NORMAL_CLEARING" || !cdr.IsContained ||
		!slices.Contains(ops, "set chan-9 aicc_bot_finished=FLOW_END") {
		t.Errorf("hangup cause = %s, contained = %v, switch commands %q; want the flow's own ending",
			cdr.HangupCause, cdr.IsContained, ops)
	}
	if got := c.leads.intents(); !slices.Equal(got, leads) {
		t.Errorf("leads written = %v, want %v", got, leads)
	}
	if got := len(c.leg.sentFrames()) - c.sentAtCut; got != frames {
		t.Errorf("the customer heard %d frames after they cut in, want %d", got, frames)
	}
	if asked := c.model.spokenLines(); len(asked) != 0 {
		t.Errorf("the line was asked for again: %q", asked)
	}
	if cues := c.model.recordedUserText(); len(cues) != 0 {
		t.Errorf("the model was cued: %q", cues)
	}
	if c.node() != "not_interested" {
		t.Errorf("the call ended in %s", c.node())
	}
}

// The customer's words over the end of the line and what the model makes of
// them, over lines of three lengths and with three lengths left.
func TestACustomerWhoSpeaksOverTheLastOfTheLineIsHeardOut(t *testing.T) {
	stop := [2]string{"classify", `{"value":"stop"}`}
	record := closingRequestRoutes["record_lead"]
	cases := map[string]struct {
		lead func(t *testing.T, c *tailCall)
		// frames is what they hear after the cut; leads follow the NONE of the
		// closing phase; log says why the call ended.
		frames int
		leads  []string
		log    string
		cap    time.Duration
	}{
		"a request through the slot tool": {func(t *testing.T, c *tailCall) {
			c.asksNotToBeCalled(t, stop[0], stop[1])
			c.answersTheRequest(t)
		}, answerFrames, []string{"DO_NOT_CALL"}, "the answer to them ends the call", 0},
		"a request through record_lead": {func(t *testing.T, c *tailCall) {
			c.asksNotToBeCalled(t, record[0], record[1])
			c.answersTheRequest(t)
		}, answerFrames, []string{"DO_NOT_CALL"}, "the answer to them ends the call", 0},
		"audio and the request in one response": {func(t *testing.T, c *tailCall) {
			c.says("u2", "Don't call me again.")
			c.started()
			c.audio(30)
			c.saysWords("Okay, we won't.")
			c.call("fc_2", stop[0], stop[1])
			c.audio(10)
			c.ended()
			c.slowResult(t, 2)
			c.answersTheRequest(t)
		}, answerFrames, []string{"DO_NOT_CALL"}, "the answer to them ends the call", 0},
		"a hangup and then the request in one response": {func(t *testing.T, c *tailCall) {
			c.says("u2", "Bye, and don't call me again.")
			c.started()
			c.call("fc_2", flow.ToolHangup, goodbyeHangup)
			c.call("fc_3", stop[0], stop[1])
			c.ended()
			c.slowResult(t, 3)
			c.answersTheRequest(t)
		}, answerFrames, []string{"DO_NOT_CALL"}, "the answer to them ends the call", 0},
		"a response with audio and no tool": {func(t *testing.T, c *tailCall) {
			c.says("u2", "What does it cost?")
			c.started()
			c.audio(40)
			c.saysWords("It costs ten a month.")
			c.ended()
		}, 0, nil, noRequestLog, 0},
		"another lead": {func(t *testing.T, c *tailCall) {
			c.says("u2", "It was too dear.")
			c.started()
			c.call("fc_2", flow.ToolRecordLead, `{"intent":"LOW","notes":"Too dear."}`)
			c.ended()
		}, 0, []string{"LOW"}, noRequestLog, 0},
		"a hangup": {func(t *testing.T, c *tailCall) {
			c.says("u2", "Okay, bye.")
			c.started()
			c.call("fc_2", flow.ToolHangup, goodbyeHangup)
			c.ended()
		}, 0, nil, noRequestLog, 0},
		"a bare acknowledgement": {func(t *testing.T, c *tailCall) {
			c.says("u2", "mm-hm")
		}, 0, nil, "was only an acknowledgement", 0},
		"noise, with no transcript and no response": {func(t *testing.T, c *tailCall) {
			c.says("u2", "")
		}, 0, nil, "heard out to the cap", time.Second},
		"speech that goes on past the cap": {func(t *testing.T, c *tailCall) {
		}, 0, nil, "heard out to the cap", time.Second},
	}
	for _, line := range []int{75, 125, 300} {
		for _, left := range []int{75, 35, 5} {
			for name, tc := range cases {
				t.Run(fmt.Sprintf("line %d ms/left %d ms/%s", line*20, left*20, name), func(t *testing.T) {
					t.Parallel()
					opts, want := leadRigOptions{}, []string{"NONE"}
					if slices.Contains(tc.leads, "LOW") {
						opts.flow, want = tailFlow(t, false), nil
					}
					c := closingTailOn(t, opts, line, left)
					if tc.cap != 0 {
						c.setCap(tc.cap)
					}
					cutAt := time.Now()
					c.cutsIn(t)
					tc.lead(t, c)
					c.assertEnded(t, tc.frames, append(want, tc.leads...)...)
					took := time.Since(cutAt)
					if took < tc.cap {
						t.Errorf("the call ended %v after the cut, before the cap of %v", took, tc.cap)
					}
					if !strings.Contains(c.logs.String(), tc.log) {
						t.Errorf("no %q in the log:\n%s", tc.log, c.logs.String())
					}
				})
			}
		}
	}
}

// Whatever lead the closing phase has declared, the request replaces it, and a
// goodbye leaves it as it was.
func TestTheRequestReplacesAnyLeadOfTheClosingPhase(t *testing.T) {
	for lead, words := range map[string]string{"LOW": "Maybe next year.", "HIGH": "Yes, please send me the offer."} {
		spec := strings.Replace(tailFlow(t, true), `{"intent": "NONE"}`, `{"intent": "`+lead+`"}`, 1)
		for name, route := range closingRequestRoutes {
			t.Run(lead+"/a request through "+name, func(t *testing.T) {
				c := closingTailAfter(t, leadRigOptions{flow: spec}, words, nil, 125, 25)
				c.cutsIn(t)
				c.asksNotToBeCalled(t, route[0], route[1])
				c.answersTheRequest(t)
				c.assertEnded(t, answerFrames, lead, "DO_NOT_CALL")
			})
		}
		t.Run(lead+"/a goodbye", func(t *testing.T) {
			c := closingTailAfter(t, leadRigOptions{flow: spec}, words, nil, 125, 25)
			c.cutsIn(t)
			c.says("u2", "Okay, bye.")
			c.started()
			c.ended()
			c.assertEnded(t, 0, lead)
		})
	}
}

// The customer speaks again before the response to their first words has ended,
// or as it ends: the call goes on listening, and the request is taken.
func TestSpeechAgainWhileHeardOutIsHeardToo(t *testing.T) {
	cuts := map[string]func(c *tailCall){
		"the engine cancels the response": func(c *tailCall) {
			c.started()
			c.audio(10)
			c.send(provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech})
			c.speechStarted("u3")
		},
		"the response ends under the speech": func(c *tailCall) {
			c.started()
			c.audio(10)
			c.speechStarted("u3")
			c.ended()
		},
		"over a hangup": func(c *tailCall) {
			c.started()
			c.call("fc_h", flow.ToolHangup, goodbyeHangup)
			waitLong(t, "the hangup to be answered", func() bool { return len(c.model.recordedToolResults()) == 2 })
			c.speechStarted("u3")
			c.ended()
		},
		"the speech began before the response": func(c *tailCall) {
			c.speechStarted("u3")
			c.started()
			c.ended()
		},
	}
	for name, speakAgain := range cuts {
		t.Run(name, func(t *testing.T) {
			c := cutTail(t, 125, 25)
			due := c.cut.capDue()
			c.says("u2", "Okay.. well")
			speakAgain(c)
			c.says("u3", "And don't call me again.")
			c.started()
			c.call("fc_2", "classify", `{"value":"stop"}`)
			c.ended()
			waitLong(t, "the request to be recorded", func() bool { return len(c.leads.intents()) == 2 })
			c.slowResult(t, 2)
			if got := c.cut.capDue(); !got.Equal(due) {
				t.Errorf("speech moved the cap by %v", got.Sub(due))
			}
			c.answersTheRequest(t)
			c.assertEnded(t, answerFrames, "NONE", "DO_NOT_CALL")
		})
	}
}

// The end of a response is judged by what the customer had said when it began: one
// that was cancelled, or that a later turn has already followed, ends nothing.
func TestOnlyACompleteAnswerToAllTheySaidEndsTheWait(t *testing.T) {
	c := cutTail(t, 125, 25)
	c.says("u2", "Okay.. well")
	c.started()
	waitLong(t, "the response to begin", func() bool { return c.session.callerTurnAnswered() != nil && c.cut.isResponding() })
	first, answered := c.session.currentTurn(), c.session.callerTurnAnswered()
	c.actions.onTurnEnd(Event{Turn: first, IsInterrupted: true, answered: answered})
	if !c.actions.isArmed() {
		t.Error("a cancelled response ended the call")
	}
	c.speechStarted("u3")
	c.speechStopped("u3")
	c.started()
	waitLong(t, "the next response to begin", func() bool { return c.session.currentTurn() == first+1 })
	c.actions.onTurnEnd(Event{Turn: first, answered: answered})
	if !c.actions.isArmed() {
		t.Error("the response to their first words ended the call after they had spoken again")
	}
	if !c.session.isMutedTurn(first) || !c.session.isMutedTurn(first+1) {
		t.Error("the words of a response nobody heard count as heard")
	}
	c.session.unmute()
	c.started()
	waitLong(t, "a turn to be heard", func() bool { return c.session.currentTurn() == first+2 })
	if !c.session.isMutedTurn(first) || !c.session.isMutedTurn(first+1) || c.session.isMutedTurn(first+2) {
		t.Error("lifting the mute changed which turns were heard")
	}
}

// An acknowledgement whose verdict comes once they have begun to speak again
// does not end the call.
func TestAnAcknowledgementFollowedByMoreSpeechIsNotTheEnd(t *testing.T) {
	c := cutTail(t, 125, 25)
	c.speechStopped("u2")
	c.speechStarted("u3")
	c.final("u2", "mm-hm")
	c.says("u3", "Don't call me again.")
	c.started()
	c.call("fc_2", "classify", `{"value":"stop"}`)
	c.ended()
	c.slowResult(t, 2)
	c.answersTheRequest(t)
	c.assertEnded(t, answerFrames, "NONE", "DO_NOT_CALL")
}

// The transcript of an acknowledgement can come after the request made behind it
// has been recorded: the answer to the request is heard all the same.
func TestALateAcknowledgementDoesNotCutOffTheAnswerToTheRequest(t *testing.T) {
	c := cutTail(t, 125, 25)
	c.speechStopped("u2")
	c.speechStarted("u3")
	c.says("u3", "Don't call me again.")
	c.started()
	c.call("fc_2", "classify", `{"value":"stop"}`)
	c.ended()
	c.slowResult(t, 2)
	c.final("u2", "mm-hm")
	c.answersTheRequest(t)
	c.assertEnded(t, answerFrames, "NONE", "DO_NOT_CALL")
}

// Speech after the first response has ended finds the call over.
func TestSpeechAfterTheResponseHasEndedFindsTheCallOver(t *testing.T) {
	c := cutTail(t, 125, 25)
	c.says("u2", "Okay, bye.")
	c.started()
	c.ended()
	<-c.done
	c.session.handleModelEvent(provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: "u3"})
	c.assertEnded(t, 0, "NONE")
}

// Speech over the answer to the request: over its last words the call ends, as
// its lead is DO_NOT_CALL already; earlier, the answer to it is heard. Neither
// moves the cap.
func TestSpeechOverTheAnswerToTheRequest(t *testing.T) {
	for _, left := range []int{25, 100} {
		t.Run(fmt.Sprintf("left %d ms", left*20), func(t *testing.T) {
			c := cutTail(t, 125, 25)
			due := c.cut.capDue()
			c.asksNotToBeCalled(t, "classify", `{"value":"stop"}`)
			c.started()
			c.audio(150)
			c.saysWords(requestAnswer)
			c.ended()
			c.cut.await(t, "the answer to be generated", c.actions.isLineSpokenForTest)
			c.leg.play(150 - left)
			c.speechStarted("u3")
			want := 150
			if left > 75 {
				waitLong(t, "the cut to be counted", func() bool { return c.cut.interruptions() == 2 })
				c.says("u3", "Thank you.")
				c.started()
				c.audio(10)
				c.saysWords("Goodbye.")
				c.ended()
				waitLong(t, "the reply to be queued", func() bool { return c.leg.Pending() == 10 })
				c.leg.play(10)
				want += 10
			}
			c.assertEnded(t, want, "NONE", "DO_NOT_CALL")
			if got := c.cut.capDue(); !got.Equal(due) {
				t.Errorf("speech moved the cap by %v", got.Sub(due))
			}
		})
	}
}

// An answer dropped unheard is not followed by the line: the cap ends the call.
func TestAnUnheardAnswerAfterTheTailIsNotFollowedByTheLine(t *testing.T) {
	c := closingTailOn(t, leadRigOptions{profile: talkProfile(provider.QwenProfile(), true)}, 125, 25)
	c.setCap(2 * time.Second)
	c.cutsIn(t)
	c.asksNotToBeCalled(t, "classify", `{"value":"stop"}`)
	for _, e := range talkTurn([]string{"Current phase:\n", "Say nothing and call no tool."}, 5, 1) {
		c.send(e)
	}
	c.assertEnded(t, 0, "NONE", "DO_NOT_CALL")
}

// However often the customer cut in before, the cap starts again when they
// speak over the last of the line.
func TestTheCapStartsAgainAfterEarlierInterruptions(t *testing.T) {
	c := closingTailOn(t, leadRigOptions{}, 150, 100)
	for n := 1; n <= 2; n++ {
		c.speechStarted(fmt.Sprintf("m%d", n))
		waitLong(t, "the cut to be counted", func() bool { return c.cut.interruptions() == n })
		c.says(fmt.Sprintf("m%d", n), "But why?")
		c.started()
		c.audio(150)
		c.saysWords(cutLine)
		c.ended()
		c.cut.await(t, "the line to be said again", c.actions.isLineSpokenForTest)
		c.leg.play(50)
	}
	due := c.cut.capDue()
	c.leg.play(75)
	c.cutsIn(t)
	if got := c.cut.capDue(); !got.After(due) {
		t.Error("the cap did not start again")
	}
}

// The model's own goodbye with a hangup, over a line counted as said, is the last
// of the line too: a request over its last words is answered.
func TestARequestOverTheLastOfAGoodbyeIsAnswered(t *testing.T) {
	c := closingTailOn(t, leadRigOptions{}, 300, 100)
	c.speechStarted("m1")
	waitLong(t, "the cut in the final sentence", func() bool { return c.logs.count("counting it as said") == 1 })
	c.says("m1", "No, thank you.")
	c.started()
	c.audio(100)
	c.saysWords("Okay, goodbye.")
	c.leg.awaitQueued(t, 100)
	c.call("fc_2", flow.ToolHangup, goodbyeHangup)
	c.slowResult(t, 2)
	c.ended()
	c.cut.await(t, "the goodbye to be generated", c.actions.isLineSpokenForTest)
	c.leg.play(75)
	c.cutsIn(t)
	c.says("u2", "Don't call me again.")
	c.started()
	c.call("fc_3", "classify", `{"value":"stop"}`)
	c.ended()
	c.slowResult(t, 3)
	// That response's playback ends at once, and is not the goodbye's.
	c.actions.onPlaybackDone(c.session.currentTurn(), false)
	if !c.actions.isArmed() {
		t.Error("the call ended before the answer")
	}
	c.answersTheRequest(t)
	c.assertEnded(t, answerFrames, "NONE", "DO_NOT_CALL")
}

// Silence while the customer is heard out asks for nothing, and the time limit
// changes nothing: the cap ends the call, with its own reason.
func TestSilenceAndTheTimeLimitAddNothingWhileHeardOut(t *testing.T) {
	clock := &manualClock{}
	c := closingTailOn(t, leadRigOptions{clock: clock,
		budget: sessionBudget{wrapUpAfter: time.Minute, limitAfter: 2 * time.Minute}}, 125, 25)
	c.setCap(2 * time.Second)
	c.cutsIn(t)
	c.says("u2", "")
	c.session.emit(Event{Type: EventTypeNoInput, Turn: c.session.currentTurn()})
	c.session.emit(Event{Type: EventTypeNoInput, IsCallerUnanswered: true, Text: "Hello?"})
	clock.fire(t, time.Minute)
	clock.fire(t, 2*time.Minute)
	waitLong(t, "the time limit to be looked at", func() bool {
		return c.logs.count("call reached its time limit, but it is already ending") == 1
	})
	c.assertEnded(t, 0, "NONE")
}

// The customer hangs up while they are heard out: the call ends as theirs.
func TestACustomerWhoHangsUpWhileHeardOutEndsTheCall(t *testing.T) {
	c := cutTail(t, 125, 25)
	c.leg.Stop()
	c.awaitEnd(t)
	if c.isFinished() || c.actions.isArmed() {
		t.Errorf("the call ended as the bot's: %q", c.sw.recorded())
	}
}

// A response that had begun, and been queued, before the cut was handled is not
// heard; the one after the request is.
func TestAResponseAlreadyBegunIsMutedFromTheCutOn(t *testing.T) {
	c := closingTailOn(t, leadRigOptions{}, 125, 5)
	c.actions.disarm() // the session alone: nothing ends the call
	line := c.session.currentTurn()
	c.started()
	c.audio(30)
	c.leg.awaitQueued(t, 35)
	c.session.muteAfter(line)
	if n := c.leg.Pending(); n != 0 {
		t.Errorf("%d frames of it are still to be heard", n)
	}
	before := len(c.leg.sentFrames())
	c.audio(30)
	c.ended()
	c.session.unmute()
	if !c.session.isMutedTurn(line + 1) {
		t.Error("lifting the mute made the muted turn's words heard")
	}
	c.started()
	c.audio(7)
	waitLong(t, "the next turn to be heard", func() bool { return len(c.leg.sentFrames()) > before })
	if got := len(c.leg.sentFrames()) - before; got != 7 || c.session.isMutedTurn(line+2) {
		t.Errorf("%d frames queued after the mute, want the 7 of the next turn", got)
	}
}

// The playback end of the line, published as they cut in, does not end the call.
func TestThePlaybackEndOfTheCutLineDoesNotEndTheWait(t *testing.T) {
	c := cutTail(t, 125, 1)
	c.actions.onPlaybackDone(c.session.currentTurn(), true)
	if !c.actions.isArmed() {
		t.Error("the call ended on the line's playback while the customer was speaking")
	}
}

// One frame more than closingTailAck left is an interruption, as before.
func TestOneFrameMoreThanTheTailIsAnInterruption(t *testing.T) {
	c := closingTailOn(t, leadRigOptions{}, 125, 76)
	c.sentAtCut = len(c.leg.sentFrames())
	c.speechStarted("u2")
	waitLong(t, "the interruption to be counted", func() bool { return c.cut.interruptions() == 1 })
	if c.logs.count(heardOutLog) != 0 {
		t.Error("the customer is heard out as over the last of the line")
	}
	c.asksNotToBeCalled(t, "classify", `{"value":"stop"}`)
	c.answersTheRequest(t)
	c.assertEnded(t, answerFrames, "NONE", "DO_NOT_CALL")
}

// Controls: the same cut ends these calls at once.
func TestTheLastOfTheLineEndsOtherCallsAtOnce(t *testing.T) {
	const atOnce = "caller spoke after the closing line; running the armed action now"
	t.Run("a campaign call whose lead is DO_NOT_CALL", func(t *testing.T) {
		const ownLine = "We will not call you again."
		r, cut := closedRig(t, leadRigOptions{flow: closingRequestFlow, lang: "en"}, "Don't call me again.", "stop", ownLine)
		cut.lineTurn(t, shortLineFrames, 25, ownLine)
		r.speechStarted("u2")
		waitLong(t, "the call to end", r.isFinished)
		if r.logs.count(atOnce) != 1 {
			t.Errorf("it did not end at once:\n%s", r.logs.String())
		}
	})
	// The line is the last thing a call sealed after it says or asks for (#743),
	// so no response would end a wait.
	sealed := func(t *testing.T, profile provider.Profile, frameBytes int) *tailCall {
		r := newShapeRig(t, leadRigOptions{profile: profile})
		c := &tailCall{leadRig: r, frameBytes: frameBytes}
		c.setCap(time.Minute)
		r.assistantUpToItsLastTurn()
		r.lastAssistantFinal()
		waitLong(t, "the closing line to be asked for", func() bool { return len(r.model.spokenLines()) == 1 })
		waitLong(t, "the ending to be locked", r.actions.isEndingDecided)
		r.leg.manual()
		r.send(provider.Event{Type: provider.EventTypeResponseStarted, IsSpokenLine: true})
		c.audio(125)
		c.saysWords("再见。")
		r.ended()
		waitLong(t, "the line to finish generating", r.actions.isLineSpokenForTest)
		r.leg.play(100)
		return c
	}
	endsUnheard := func(t *testing.T, c *tailCall) {
		t.Helper()
		waitLong(t, "the call to end", c.isFinished)
		if c.logs.count(heardOutLog) != 0 {
			t.Errorf("the callee of a sealed call was heard out:\n%s", c.logs.String())
		}
	}
	t.Run("a sealed call on an engine that cuts by itself", func(t *testing.T) {
		c := sealed(t, provider.Profile{}, qwenFrameBytes)
		c.speechStarted("a6")
		endsUnheard(t, c)
	})
	t.Run("a sealed call on an engine whose client holds speech", func(t *testing.T) {
		c := sealed(t, provider.OpenAIProfile(), media.FrameSamples)
		c.holdsSpeech(t, "a6")
		c.leg.play(25)
		endsUnheard(t, c)
	})
	t.Run("an armed transfer", func(t *testing.T) {
		h := newClaimsHarness(t)
		h.turn("", flow.ToolTransferToAgent, `{"queue":"support","reason":"AGENT","summary":"asked for a person"}`)
		h.awaitToolResults(t, 1)
		h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
		h.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: make([]byte, qwenFrameBytes*50)}
		h.leg.holdFrames(25)
		h.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
		waitLong(t, "the line to be generated", h.actions.isLineSpokenForTest)
		h.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted}
		waitLong(t, "the transfer", func() bool { return h.sw.indexOf("transfer chan-9→7001") >= 0 })
		if h.logs.count(atOnce) != 1 {
			t.Errorf("it did not run at once:\n%s", h.logs.String())
		}
	})
}

// heldTail is a call on an engine whose client holds speech, the customer's
// utterances items held when the line has played out. before is closingTailAfter's.
func heldTail(t *testing.T, before func(*leadRig), items ...string) *tailCall {
	t.Helper()
	c := closingTailAfter(t, leadRigOptions{profile: provider.OpenAIProfile()}, "I don't need it.", before, 125, 25)
	c.holdsSpeech(t, items...)
	c.leg.play(25)
	waitLong(t, "the customer to be heard out", func() bool { return c.logs.count(heardOutLog) == 1 })
	return c
}

// holdsSpeech has the customer say items under the line. Their words decide,
// not the hold's own clock, which a busy machine could reach first.
func (c *tailCall) holdsSpeech(t *testing.T, items ...string) {
	t.Helper()
	c.session.holdAfter = func(time.Duration, func()) func() bool { return func() bool { return true } }
	c.sentAtCut = len(c.leg.sentFrames())
	for _, item := range items {
		c.speechStarted(item)
	}
	waitLong(t, "the speech to be held", func() bool {
		c.session.bc.mu.Lock()
		defer c.session.bc.mu.Unlock()
		held := 0
		for _, u := range c.session.bc.utterances {
			if u.state == utteranceHeld {
				held++
			}
		}
		return held == len(items)
	})
}

// On an engine whose client holds speech the line plays out under the customer
// (openai): they are heard out from there.
func TestHeldSpeechOverTheLastOfTheLineIsHeardOut(t *testing.T) {
	start := func(t *testing.T) *tailCall { return heldTail(t, nil, "u2") }
	t.Run("a request", func(t *testing.T) {
		c := start(t)
		c.asksNotToBeCalled(t, "classify", `{"value":"stop"}`)
		c.answersTheRequest(t)
		c.assertEnded(t, answerFrames, "NONE", "DO_NOT_CALL")
	})
	t.Run("an acknowledgement", func(t *testing.T) {
		c := start(t)
		c.says("u2", "mm-hm")
		c.assertEnded(t, 0, "NONE")
		if n := c.logs.count("were only an acknowledgement; running the armed action now"); n != 1 {
			t.Errorf("the call did not end on the acknowledgement:\n%s", c.logs.String())
		}
	})
	t.Run("an acknowledgement and then a request", func(t *testing.T) {
		c := start(t)
		c.speechStopped("u2")
		c.speechStarted("u3")
		c.final("u2", "mm-hm")
		c.says("u3", "Don't call me again.")
		c.started()
		c.call("fc_2", "classify", `{"value":"stop"}`)
		c.ended()
		c.slowResult(t, 2)
		c.answersTheRequest(t)
		c.assertEnded(t, answerFrames, "NONE", "DO_NOT_CALL")
	})
}

// A response the provider's watchdog gave up answered nothing: the provider's
// next one is waited for, inside the same cap.
func TestAnAbandonedResponseIsNotTheEndOfTheWait(t *testing.T) {
	abandoned := provider.Event{Type: provider.EventTypeResponseDone, IsAbandoned: true}
	t.Run("the next one reports the request", func(t *testing.T) {
		c := cutTail(t, 125, 25)
		due := c.cut.capDue()
		c.says("u2", "Don't call me again.")
		c.started()
		c.send(abandoned)
		c.started()
		c.call("fc_2", "classify", `{"value":"stop"}`)
		c.ended()
		c.slowResult(t, 2)
		if got := c.cut.capDue(); !got.Equal(due) {
			t.Errorf("the abandoned response moved the cap by %v", got.Sub(due))
		}
		c.answersTheRequest(t)
		c.assertEnded(t, answerFrames, "NONE", "DO_NOT_CALL")
	})
	t.Run("the next one reports none", func(t *testing.T) {
		c := cutTail(t, 125, 25)
		c.says("u2", "Okay, bye.")
		c.started()
		c.send(abandoned)
		c.started()
		c.ended()
		c.assertEnded(t, 0, "NONE")
	})
	t.Run("none follows", func(t *testing.T) {
		c := closingTailOn(t, leadRigOptions{}, 125, 25)
		c.setCap(time.Second)
		c.cutsIn(t)
		c.says("u2", "Don't call me again.")
		c.started()
		c.send(abandoned)
		c.assertEnded(t, 0, "NONE")
		if c.logs.count("heard out to the cap") != 1 {
			t.Errorf("the cap did not end the call:\n%s", c.logs.String())
		}
	})
}

// A tool call that was refused, or whose lead was not saved, is answered, and
// the model's next response may report the request after all.
func TestARefusedToolCallIsNotTheEndOfTheWait(t *testing.T) {
	refused := map[string][2]string{
		"a value the tool does not know": {"classify", `{"value":"do_not_call"}`},
		"a lead that was not saved":      {flow.ToolRecordLead, `{"intent":"LOW","notes":"Too dear."}`},
	}
	for name, first := range refused {
		// record_lead takes a LOW only in a closing phase that declares no lead.
		isDeclared := first[0] != flow.ToolRecordLead
		var leads []string
		if isDeclared {
			leads = []string{"NONE"}
		}
		start := func(t *testing.T) *tailCall {
			c := closingTailOn(t, leadRigOptions{flow: tailFlow(t, isDeclared)}, 125, 25)
			c.cutsIn(t)
			if !isDeclared {
				c.leads.failNext()
			}
			c.says("u2", "Don't call me again.")
			c.started()
			c.call("fc_2", first[0], first[1])
			c.ended()
			if out := c.slowResult(t, 2); flow.IsToolOutputOK(out) {
				t.Fatalf("the tool's answer = %s, want a refusal", out)
			}
			return c
		}
		t.Run(name+"/then the request", func(t *testing.T) {
			c := start(t)
			c.started()
			c.call("fc_3", "classify", `{"value":"stop"}`)
			c.ended()
			c.slowResult(t, 3)
			c.answersTheRequest(t)
			c.assertEnded(t, answerFrames, append(leads, "DO_NOT_CALL")...)
		})
		t.Run(name+"/then no request", func(t *testing.T) {
			c := start(t)
			c.started()
			c.audio(20)
			c.saysWords("Goodbye.")
			c.ended()
			c.assertEnded(t, 0, leads...)
		})
	}
	// A do-not-call request that was not saved is no refusal: the platform owes
	// it (#1248), and the customer hears the answer to it.
	t.Run("a request that was not saved", func(t *testing.T) {
		c := cutTail(t, 125, 25)
		c.leads.failNext()
		route := closingRequestRoutes["record_lead"]
		c.asksNotToBeCalled(t, route[0], route[1])
		c.answersTheRequest(t)
		c.assertEnded(t, answerFrames, "NONE", "DO_NOT_CALL")
	})
	t.Run("a hangup the closing phase does not list", func(t *testing.T) {
		c := closingTailOn(t, leadRigOptions{flow: closingRequestFlow}, 125, 25)
		c.cutsIn(t)
		c.says("u2", "Okay, bye.")
		c.started()
		c.call("fc_2", flow.ToolHangup, goodbyeHangup)
		c.ended()
		c.assertEnded(t, 0, "NONE")
		if c.logs.count("tool refused by the current phase") != 1 {
			t.Errorf("the hangup was not refused:\n%s", c.logs.String())
		}
	})
	t.Run("a hangup beside it", func(t *testing.T) {
		c := cutTail(t, 125, 25)
		c.says("u2", "Don't call me again.")
		c.started()
		c.call("fc_2", "classify", `{"value":"do_not_call"}`)
		c.call("fc_3", flow.ToolHangup, goodbyeHangup)
		c.ended()
		c.slowResult(t, 3)
		c.started()
		c.call("fc_4", "classify", `{"value":"stop"}`)
		c.ended()
		c.slowResult(t, 4)
		c.answersTheRequest(t)
		c.assertEnded(t, answerFrames, "NONE", "DO_NOT_CALL")
	})
}

// An acknowledgement after the customer's words settles nothing about them:
// the response to the words does, before the acknowledgement or after it.
func TestAnAcknowledgementAfterTheWordsLeavesThemToBeAnswered(t *testing.T) {
	t.Run("a request", func(t *testing.T) {
		c := heldTail(t, nil, "u2", "u3")
		c.says("u2", "Don't call me again.")
		c.says("u3", "okay")
		waitLong(t, "the acknowledgement to be declined", func() bool { return c.session.isDeclinedForTest("u3") })
		c.started()
		c.call("fc_2", "classify", `{"value":"stop"}`)
		c.ended()
		c.slowResult(t, 2)
		c.answersTheRequest(t)
		c.assertEnded(t, answerFrames, "NONE", "DO_NOT_CALL")
	})
	t.Run("no request", func(t *testing.T) {
		c := heldTail(t, nil, "u2", "u3")
		c.says("u2", "I have one already.")
		c.says("u3", "okay")
		waitLong(t, "the acknowledgement to be declined", func() bool { return c.session.isDeclinedForTest("u3") })
		c.started()
		c.ended()
		c.assertEnded(t, 0, "NONE")
	})
	t.Run("declined once the words are answered", func(t *testing.T) {
		c := heldTail(t, nil, "u2", "u3")
		c.says("u2", "I have one already.")
		c.started()
		c.ended()
		waitLong(t, "the response to be judged", func() bool { return c.logs.count(stillSpeakingLog) == 1 })
		if c.isFinished() {
			t.Fatal("the call ended while the customer was speaking")
		}
		c.says("u3", "okay")
		c.assertEnded(t, 0, "NONE")
	})
}

// Speech that never got a final transcript, before the line, says nothing of
// whether the customer is speaking now.
func TestAnEarlierUtteranceWithNoTranscriptDoesNotHoldTheCall(t *testing.T) {
	failed := func(r *leadRig) { r.callerSpoke("failed") }
	t.Run("an engine that cuts by itself", func(t *testing.T) {
		c := closingTailAfter(t, leadRigOptions{}, "I don't need it.", failed, 125, 25)
		c.cutsIn(t)
		c.says("u2", "mm-hm")
		c.assertEnded(t, 0, "NONE")
		if c.logs.count("was only an acknowledgement") != 1 {
			t.Errorf("the call did not end on the acknowledgement:\n%s", c.logs.String())
		}
	})
	t.Run("an engine whose client holds speech", func(t *testing.T) {
		c := heldTail(t, failed, "u2")
		c.says("u2", "mm-hm")
		c.assertEnded(t, 0, "NONE")
		if c.logs.count("were only an acknowledgement; running the armed action now") != 1 {
			t.Errorf("the call did not end on the acknowledgement:\n%s", c.logs.String())
		}
	})
}

// Words held under the line whose transcript comes as its last frame leaves the
// queue have the floor by the line's playback end, and are heard out all the same.
func TestWordsKnownAsTheLineEndsAreHeardOut(t *testing.T) {
	c := closingTailOn(t, leadRigOptions{profile: provider.OpenAIProfile()}, 125, 25)
	c.holdsSpeech(t, "u2")
	c.speechStopped("u2")
	c.leg.play(25)
	c.final("u2", "Don't call me again.")
	waitLong(t, "the customer to be heard out", func() bool { return c.logs.count(heardOutLog) == 1 })
	c.started()
	c.call("fc_2", "classify", `{"value":"stop"}`)
	c.ended()
	c.slowResult(t, 2)
	c.answersTheRequest(t)
	c.assertEnded(t, answerFrames, "NONE", "DO_NOT_CALL")
}

// On an engine that cuts by itself, speech that did not cut the line (the
// barge-in guard ignored it) does not hold the call when the line has played.
func TestSpeechThatDidNotCutTheLineDoesNotHoldTheCall(t *testing.T) {
	c := closingTailOn(t, leadRigOptions{}, 125, 25)
	c.session.noteCallerStarted("u2")
	c.sentAtCut = len(c.leg.sentFrames())
	c.leg.play(25)
	c.assertEnded(t, 0, "NONE")
	if c.logs.count(heardOutLog) != 0 {
		t.Errorf("the customer was heard out:\n%s", c.logs.String())
	}
}

func (s *Session) isDeclinedForTest(item string) bool {
	s.ct.mu.Lock()
	defer s.ct.mu.Unlock()
	u := s.ct.byID(item)
	return u != nil && u.isDeclined
}
