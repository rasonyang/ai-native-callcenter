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
	r := newLeadRig(t, leadRigOptions{flow: closingRequestFlow, lang: "en"})
	r.actions.mu.Lock()
	r.actions.graceCap = time.Minute
	r.actions.mu.Unlock()
	r.callerSpoke("u1")
	r.final("u1", "I don't need it.")
	r.started()
	r.call("fc_1", "classify", `{"value":"decline"}`)
	r.ended()
	if out := r.slowResult(t, 1); !strings.Contains(out, cutLine) {
		t.Fatalf("tool result = %s, want the closing line in it", out)
	}
	cut := &cutRig{logs: r.logs, toolPath: &toolPath{session: r.session, leg: r.leg, model: r.model,
		actions: r.actions, engine: r.runtime.Engine(), done: r.done}}
	cut.await(t, "the ending to be armed", r.actions.isArmed)
	return r, cut
}

// slowResult is result with the bound of waitLong: the answer can take seconds
// on a busy machine.
func (r *leadRig) slowResult(t *testing.T, n int) string {
	t.Helper()
	waitLong(t, "the tool call to be answered", func() bool { return len(r.model.recordedToolResults()) >= n })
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

// Within closingTailAck of its end the call ends at once, as before: nothing
// is left to report the request.
func TestADoNotCallRequestInTheTailOfTheClosingLineEndsTheCall(t *testing.T) {
	r, cut := closingRequestRig(t)
	cut.lineTurn(t, shortLineFrames, shortLineFrames, cutLine)
	r.leg.holdFrames(int((closingTailAck - 500*time.Millisecond) / (20 * time.Millisecond)))
	r.speechStarted("u2")
	r.assertEndedOnTheLine(t, "NONE")
	if !strings.Contains(r.logs.String(), "caller spoke after the closing line; running the armed action now") {
		t.Errorf("the call did not end on the caller's words:\n%s", r.logs.String())
	}
}
