// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

// Issue #1234: "I don't need it" closes a campaign call, and "don't call again"
// follows while the closing line is still to be said, or is being said.

// closingRequestFlow classifies with a slot tool listed on its one talking
// phase, as a flow whose closing phases list no tools does.
const closingRequestFlow = `{
	"id": "closing-request",
	"specVersion": "v2",
	"initialNode": "offer",
	"global": {"persona": "You renew plans.", "closingTarget": "not_interested"},
	"tools": {
		"classify": {"kind": "slot", "slot": "answer", "description": "Record the decision.",
			"enum": ["decline", "stop"]}
	},
	"nodes": {
		"offer": {
			"instruction": "Offer the renewal.",
			"tools": ["classify"],
			"transitions": [
				{"on": "TOOL_RESULT", "tool": "classify", "condition": {"slot": "answer", "op": "EQ", "value": "decline"}, "target": "not_interested"},
				{"on": "TOOL_RESULT", "tool": "classify", "condition": {"slot": "answer", "op": "EQ", "value": "stop"}, "target": "do_not_call"}
			]
		},
		"not_interested": {"instruction": "Close.", "announce": "` + cutLine + `", "isTerminal": true,
			"lead": {"intent": "NONE"}},
		"do_not_call": {"instruction": "Close.", "announce": "We will not call you again.", "isTerminal": true,
			"lead": {"intent": "DO_NOT_CALL", "notes": "Asked not to be called."}}
	}
}`

// closingRequestRig is a campaign call that has just closed on a refusal, with
// the model about to say the closing line.
func closingRequestRig(t *testing.T) (*leadRig, *cutRig) {
	t.Helper()
	return closingRequestRigOn(t, closingRequestFlow)
}

func closingRequestRigOn(t *testing.T, flowJSON string) (*leadRig, *cutRig) {
	t.Helper()
	return closedRig(t, leadRigOptions{flow: flowJSON, lang: "en"}, "I don't need it.", "decline", cutLine)
}

// closedRig is a campaign call that words, classified as value, have just
// closed in a phase whose line is line.
func closedRig(t *testing.T, opts leadRigOptions, words, value, line string) (*leadRig, *cutRig) {
	t.Helper()
	r := newLeadRig(t, opts)
	r.actions.mu.Lock()
	r.actions.graceCap = time.Minute
	r.actions.mu.Unlock()
	r.callerSpoke("u1")
	r.final("u1", words)
	r.started()
	r.call("fc_1", "classify", `{"value":"`+value+`"}`)
	r.ended()
	if out := r.slowResult(t, 1); !strings.Contains(out, line) {
		t.Fatalf("tool result = %s, want the closing line in it", out)
	}
	cut := &cutRig{logs: r.logs, toolPath: &toolPath{session: r.session, leg: r.leg, model: r.model,
		actions: r.actions, engine: r.runtime.Engine(), done: r.done}}
	cut.await(t, "the ending to be armed", r.actions.isArmed)
	return r, cut
}

// slowResult is result with the bound of waitLong: the answer can take seconds
// on a busy machine. It also waits until the session has noted that the answer
// asks for a turn, which comes after the send: the fake would otherwise finish
// that turn first.
func (r *leadRig) slowResult(t *testing.T, n int) string {
	t.Helper()
	waitLong(t, "the tool call to be answered", func() bool { return len(r.model.recordedToolResults()) >= n })
	waitLong(t, "the answer's turn to be noted", func() bool {
		r.session.mu.Lock()
		defer r.session.mu.Unlock()
		return !r.session.turnOwedUntil.IsZero()
	})
	return r.result(t, n)
}

// asksNotToBeCalled is the caller's second sentence, answered by a response
// that reports it with tool.
func (r *leadRig) asksNotToBeCalled(t *testing.T, tool, args string) {
	t.Helper()
	r.speechStopped("u2")
	r.final("u2", "Don't call me again.")
	r.started()
	r.call("fc_2", tool, args)
	r.ended()
	if out := r.slowResult(t, 2); out != `{"ok":"1"}` {
		t.Errorf("tool result = %s, want ok and nothing to say", out)
	}
}

// assertEndedOnTheLine checks the call ended by the closing phase's ending, in
// that phase, with the leads written in order, and that the platform asked for
// the line in no turn of its own: the model says it, once, off the first
// tool's answer.
func (r *leadRig) assertEndedOnTheLine(t *testing.T, leads ...string) {
	t.Helper()
	waitLong(t, "the call to end", func() bool {
		select {
		case <-r.done:
			return true
		default:
			return false
		}
	})
	cdr := r.awaitEnd(t)
	if ops := r.sw.recorded(); cdr.HangupCause != "NORMAL_CLEARING" || !cdr.IsContained ||
		!slices.Contains(ops, "set chan-9 aicc_bot_finished=FLOW_END") {
		t.Errorf("hangup cause = %s, contained = %v, switch commands %q; want the flow's own ending",
			cdr.HangupCause, cdr.IsContained, ops)
	}
	if got := r.leads.intents(); !slices.Equal(got, leads) {
		t.Errorf("leads written = %v, want %v", got, leads)
	}
	if r.node() != "not_interested" {
		t.Errorf("the call ended in %s", r.node())
	}
	if asked := r.model.spokenLines(); len(asked) != 0 {
		t.Errorf("the line was asked for again: %q", asked)
	}
	if cues := r.model.recordedUserText(); len(cues) != 0 {
		t.Errorf("the model was cued: %q", cues)
	}
	if n := len(r.model.recordedToolResults()); n != len(leads) {
		t.Errorf("%d tool answers, want %d", n, len(leads))
	}
}

var closingRequestRoutes = map[string][2]string{
	"the slot tool": {"classify", `{"value":"stop"}`},
	"record_lead":   {flow.ToolRecordLead, `{"intent":"DO_NOT_CALL","notes":"Asked not to be called."}`},
}

// As on the live call: the response that was to say the line is cancelled by
// the second sentence before any of it is heard.
func TestADoNotCallRequestBeforeTheClosingLineStartsIsRecorded(t *testing.T) {
	for name, route := range closingRequestRoutes {
		t.Run(name, func(t *testing.T) {
			r, cut := closingRequestRig(t)
			r.started()
			r.send(provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech})
			r.speechStarted("u2")
			r.asksNotToBeCalled(t, route[0], route[1])
			cut.lineTurn(t, shortLineFrames, shortLineFrames, cutLine)
			r.leg.holdFrames(0)
			r.assertEndedOnTheLine(t, "NONE", "DO_NOT_CALL")
		})
	}
}

// With more than closingTailAck of the line left the caller is answered, and
// the ending waits for that answer.
func TestADoNotCallRequestOverTheClosingLineIsRecorded(t *testing.T) {
	for name, route := range closingRequestRoutes {
		t.Run(name, func(t *testing.T) {
			r, cut := closingRequestRig(t)
			cut.lineTurn(t, shortLineFrames, shortLineFrames, cutLine)
			r.leg.holdFrames(shortLineFrames * 2 / 3) // 2 s
			r.speechStarted("u2")
			cut.await(t, "the interruption to be counted", func() bool { return cut.interruptions() == 1 })
			r.leg.holdFrames(0)
			r.asksNotToBeCalled(t, route[0], route[1])
			cut.say(shortLineFrames, 0, cutLine)
			r.assertEndedOnTheLine(t, "NONE", "DO_NOT_CALL")
		})
	}
}

// The caller cut the line to ask it, and the model's answer to the request is
// the last thing they hear: the line is not asked for after it. In both, the
// request comes in a response with no audio of its own, as on qwen.
func TestTheClosingLineIsNotSaidAgainAfterADoNotCallRequestOverIt(t *testing.T) {
	cuts := map[string]func(t *testing.T, r *leadRig, cut *cutRig){
		"finished": func(t *testing.T, r *leadRig, cut *cutRig) {
			cut.lineTurn(t, shortLineFrames, shortLineFrames, cutLine)
			cut.interrupt(t, shortLineFrames*2/3, 1)
		},
		"still generated": func(t *testing.T, r *leadRig, cut *cutRig) {
			cut.generating(t, shortLineFrames/3, generatingTail)
			cut.cutFrom(t, true, 1)
			r.leg.holdFrames(0)
		},
	}
	for when, cutIn := range cuts {
		for name, route := range closingRequestRoutes {
			t.Run(when+"/"+name, func(t *testing.T) {
				r, cut := closingRequestRig(t)
				cutIn(t, r, cut)
				r.asksNotToBeCalled(t, route[0], route[1])
				cut.say(1, 0, "Okay, we won't bother you again.")
				r.assertEndedOnTheLine(t, "NONE", "DO_NOT_CALL")
			})
		}
	}
}

// A line the caller has not cut is still owed after the request: an answer that
// is not the line is followed by it.
func TestADoNotCallRequestBeforeTheClosingLineLeavesTheLineOwed(t *testing.T) {
	r, cut := closingRequestRig(t)
	r.started()
	r.send(provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech})
	r.speechStarted("u2")
	r.asksNotToBeCalled(t, "classify", `{"value":"stop"}`)
	cut.say(1, 0, "Okay, we won't bother you again.")
	waitLong(t, "the line to be asked for", func() bool { return len(r.model.spokenLines()) == 1 })
	if r.isFinished() {
		t.Error("the call ended before the line was said")
	}
}

// assertNotSaidAgain checks the call ends on the model's answer, with the leads
// written and the line never asked for.
func (r *leadRig) assertNotSaidAgain(t *testing.T, leads ...string) {
	t.Helper()
	waitLong(t, "the call to end or the line to be asked for", func() bool {
		return r.isFinished() || len(r.model.spokenLines()) > 0
	})
	if asked := r.model.spokenLines(); len(asked) != 0 {
		t.Errorf("the line was asked for again: %q", asked)
	}
	if got := r.leads.intents(); !slices.Equal(got, leads) {
		t.Errorf("leads written = %v, want %v", got, leads)
	}
}

// A customer who asks again over the line is heard the same way when the lead
// is kept already, and it is not written twice: the call closed on the request
// itself, or the request came before the line and is repeated over it.
func TestARepeatedDoNotCallRequestOverTheClosingLineDropsItToo(t *testing.T) {
	const ownLine = "We will not call you again."
	for name, route := range closingRequestRoutes {
		t.Run("the call closed on the request/"+name, func(t *testing.T) {
			r, cut := closedRig(t, leadRigOptions{flow: closingRequestFlow, lang: "en"}, "Don't call me again.", "stop", ownLine)
			cut.lineTurn(t, shortLineFrames, shortLineFrames, ownLine)
			cut.interrupt(t, shortLineFrames*2/3, 1)
			r.asksNotToBeCalled(t, route[0], route[1])
			cut.say(1, 0, "Understood, I am sorry.")
			r.assertNotSaidAgain(t, "DO_NOT_CALL")
		})
		t.Run("asked before the line/"+name, func(t *testing.T) {
			r, cut := closingRequestRig(t)
			r.started()
			r.send(provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech})
			r.speechStarted("u2")
			r.asksNotToBeCalled(t, route[0], route[1])
			cut.lineTurn(t, shortLineFrames, shortLineFrames, cutLine)
			cut.interrupt(t, shortLineFrames*2/3, 1)
			r.started()
			r.call("fc_3", route[0], route[1])
			r.ended()
			r.slowResult(t, 3)
			cut.say(1, 0, "Understood, I am sorry.")
			r.assertNotSaidAgain(t, "NONE", "DO_NOT_CALL")
		})
	}
}

// An answer the caller hears nothing of is no answer: the line is asked for at
// once, and the call ends on it, not in silence at the cap.
func TestAnUnheardAnswerToADoNotCallRequestLeavesTheLineToBeSaid(t *testing.T) {
	r, cut := closedRig(t, leadRigOptions{flow: closingRequestFlow, lang: "en",
		profile: talkProfile(provider.QwenProfile(), true)}, "I don't need it.", "decline", cutLine)
	cut.lineTurn(t, shortLineFrames, shortLineFrames, cutLine)
	cut.interrupt(t, shortLineFrames*2/3, 1)
	r.asksNotToBeCalled(t, "classify", `{"value":"stop"}`)
	for _, e := range talkTurn([]string{"Current phase:\n", "Say nothing and call no tool."}, 5, 1) {
		r.send(e)
	}
	waitLong(t, "the line to be asked for", func() bool { return len(r.model.spokenLines()) == 1 })
	cut.say(1, 0, cutLine)
	waitLong(t, "the call to end", r.isFinished)
	if asked := r.model.spokenLines(); len(asked) != 1 {
		t.Errorf("the line was asked for %d times, want once", len(asked))
	}
}

// Any other lead recorded over the cut line leaves the line owed, as before.
func TestAnotherLeadOverTheClosingLineLeavesTheLineOwed(t *testing.T) {
	flowJSON := strings.Replace(closingRequestFlow, `"isTerminal": true,
			"lead": {"intent": "NONE"}}`, `"isTerminal": true}`, 1)
	if flowJSON == closingRequestFlow {
		t.Fatal("the closing phase still declares a lead")
	}
	r, cut := closingRequestRigOn(t, flowJSON)
	cut.lineTurn(t, shortLineFrames, shortLineFrames, cutLine)
	cut.interrupt(t, shortLineFrames*2/3, 1)
	r.speechStopped("u2")
	r.final("u2", "It was too dear.")
	r.started()
	r.call("fc_2", flow.ToolRecordLead, `{"intent":"LOW","notes":"Too dear."}`)
	r.ended()
	r.slowResult(t, 2)
	cut.say(1, 0, "I understand.")
	waitLong(t, "the line to be asked for", func() bool { return len(r.model.spokenLines()) == 1 })
	if r.isFinished() {
		t.Error("the call ended before the line was said again")
	}
}

// Within closingTailAck of its end the line is over, and the request is still
// heard (#1245): it is recorded, and the call ends on the answer to it.
func TestADoNotCallRequestInTheTailOfTheClosingLineEndsTheCall(t *testing.T) {
	r, cut := closingRequestRig(t)
	cut.lineTurn(t, shortLineFrames, shortLineFrames, cutLine)
	r.leg.holdFrames(int((closingTailAck - 500*time.Millisecond) / (20 * time.Millisecond)))
	r.speechStarted("u2")
	r.asksNotToBeCalled(t, "classify", `{"value":"stop"}`)
	if r.isFinished() {
		t.Error("the call ended before the request was answered")
	}
	cut.say(1, 0, "Okay, we won't bother you again.")
	r.assertEndedOnTheLine(t, "NONE", "DO_NOT_CALL")
	if logs := r.logs.String(); strings.Contains(logs, "running the armed action now") ||
		!strings.Contains(logs, "the answer to them ends the call") {
		t.Errorf("the call did not end on the answer to the request:\n%s", logs)
	}
}
