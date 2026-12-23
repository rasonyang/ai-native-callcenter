// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

// #998: a tool call of the opening's own response that the orchestrator cannot
// judge at that response's TURN_DONE: it arrives after it (the response was
// given up and finished the call later), or the response was replaced before
// its end was reported.

const (
	// noteSlotTool is a slot tool added to the seed campaign flow's entry phase.
	noteSlotTool = "note"
	noteArgs     = `{"value":"busy"}`
)

// slotCampaignFlowJSON is the seed campaign flow with noteSlotTool in its
// entry phase.
func slotCampaignFlowJSON(t *testing.T, isCallerFirst bool) []byte {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(seedCampaignFlowJSON(t, isCallerFirst), &doc); err != nil {
		t.Fatal(err)
	}
	doc["tools"] = map[string]any{noteSlotTool: map[string]any{
		"kind": "slot", "slot": noteSlotTool, "description": "Record a note."}}
	doc["nodes"].(map[string]any)["talk"].(map[string]any)["tools"] = []any{noteSlotTool}
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func newLateCallRig(t *testing.T, isCallerFirst, isQuiet bool) *unplayedOpeningRig {
	t.Helper()
	return newUnplayedOpeningRig(t, unplayedOpeningCall{isNotCallerFirst: !isCallerFirst, isQuiet: isQuiet,
		noInput: -1, flowJSON: slotCampaignFlowJSON(t, isCallerFirst)})
}

func (r *unplayedOpeningRig) call(id, tool, args string) {
	r.model.events <- provider.Event{Type: provider.EventTypeToolCall, ToolCallID: id, ToolName: tool, ToolArgs: args}
}

// abandoned is the watchdog giving up the response in progress.
func (r *unplayedOpeningRig) abandoned() {
	r.model.events <- provider.Event{Type: provider.EventTypeResponseDone, IsAbandoned: true}
}

func (r *unplayedOpeningRig) started() {
	r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
}

// greet is the callee's greeting, which ends the wait to open: what the pump
// holds is released inside the grace.
func (r *unplayedOpeningRig) greet() {
	r.t.Helper()
	waitLong(r.t, "the pump to hold the opening", func() bool { return len(r.model.events) == 0 })
	r.play(scenario(slots('n', 800), slots('v', 400), slots('n', 300)))
}

// endGraceWithNothingSent plays the grace to its end, checking nothing goes to
// the model before it.
func (r *unplayedOpeningRig) endGraceWithNothingSent() {
	r.t.Helper()
	r.play(slots('n', 780))
	if r.record("caller-first grace ended") != nil {
		r.t.Fatal("the grace ended before 800 ms")
	}
	r.assertNothingSentYet("in the grace")
	r.play("n")
}

// awaitCalls waits for the model to have been asked want, in order, and checks
// nothing more follows.
func (r *unplayedOpeningRig) awaitCalls(want ...string) {
	r.t.Helper()
	waitLong(r.t, "the model's requests", func() bool { return len(r.model.recordedCalls()) >= len(want) })
	settle()
	if got := r.model.recordedCalls(); !slices.Equal(got, want) {
		r.t.Errorf("the model was asked %v, want %v", got, want)
	}
}

const (
	quietAnswerSent  = "SendToolResultQuietly"
	answerSent       = "SendToolResult"
	openingAskedSent = "SpeakText"
)

// Route 1: the abandoned opening finishes a call after it has ended. It is not
// run; its refusal goes once the call may send to the model, ahead of an
// opening still owed; the opening is said once.
func TestACallThatArrivesAfterTheAbandonedOpeningIsRefused(t *testing.T) {
	for _, tool := range []struct{ name, args string }{
		{flow.ToolRecordLead, noInterestArgs},
		{noteSlotTool, noteArgs},
	} {
		t.Run(tool.name+", listens first", func(t *testing.T) {
			r := newLateCallRig(t, true, true)
			r.started()
			r.abandoned()
			r.call("fc_1", tool.name, tool.args)
			r.greet()
			r.awaitLine(openingCallNotRun)
			r.endGraceWithNothingSent()
			r.awaitReplay()
			r.awaitCalls(quietAnswerSent, openingAskedSent)
			r.assertOpeningCallsRefused("fc_1")
			r.awaitToolRows("TOOL_CALL "+tool.name, "TOOL_RESULT "+tool.name)
			r.assertNoLead()
		})
		t.Run(tool.name+", does not listen first", func(t *testing.T) {
			r := newLateCallRig(t, false, true)
			r.started()
			r.abandoned()
			// The replay is asked for at the abandoned response's end.
			r.awaitReplay()
			r.call("fc_1", tool.name, tool.args)
			r.awaitCalls(openingAskedSent, quietAnswerSent)
			r.assertOpeningCallsRefused("fc_1")
			r.awaitToolRows("TOOL_CALL "+tool.name, "TOOL_RESULT "+tool.name)
			r.assertNoLead()
			if got := r.refusals(); len(got) != 0 {
				t.Errorf("the replay was judged again: refused for %v", got)
			}
		})
	}
}

// Route 2: the opening's response is replaced before its end is reported, so no
// TURN_DONE carries its turn. Its call is refused at the next one, also when the
// later response made a call of its own, which runs.
func TestACallOfAReplacedOpeningIsRefused(t *testing.T) {
	for _, isCallerFirst := range []bool{true, false} {
		for _, hasOwnCall := range []bool{false, true} {
			name := map[bool]string{true: "listens first", false: "does not listen first"}[isCallerFirst]
			if hasOwnCall {
				name += ", the later turn calls a tool"
			}
			t.Run(name, func(t *testing.T) {
				r := newLateCallRig(t, isCallerFirst, true)
				r.started()
				r.call("fc_1", flow.ToolRecordLead, `{"intent":"NONE","notes":"replaced"}`)
				r.started()
				r.model.events <- provider.Event{Type: provider.EventTypeInterrupted,
					InterruptedBy: provider.InterruptReasonSpeech}
				r.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: r.opening, IsFinal: true}
				r.model.events <- audioDelta()
				if hasOwnCall {
					r.call("fc_2", flow.ToolRecordLead, noInterestArgs)
				}
				r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
				if isCallerFirst {
					r.greet()
					r.awaitLine(openingCallNotRun)
					r.play(slots('n', 800))
				}
				waitLong(t, "the refusal", func() bool { return len(r.quiet.quietResults()) > 0 })
				settle()
				if got := r.quiet.quietResults(); len(got) != 1 || got[0].id != "fc_1" {
					t.Errorf("answered quietly %v, want the refusal of fc_1 alone", got)
				}
				if got := r.model.spokenLines(); len(got) != 0 {
					t.Errorf("said %q: a replaced response owes no replay", got)
				}
				if !hasOwnCall {
					r.assertNoLead()
					return
				}
				if got := r.leads.intents(); len(got) != 1 {
					t.Errorf("leads written = %v, want the later turn's alone", got)
				}
				if got := r.model.recordedToolResults(); len(got) != 1 || got[0].id != "fc_2" {
					t.Errorf("answered with a turn %v, want fc_2 alone", got)
				}
				// The next turn replies to fc_2's result, which backs what it
				// says: the refusal of the replaced call says nothing about it.
				r.started()
				r.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript,
					Text: "好的，我帮您转接人工客服。", IsFinal: true}
				r.model.events <- audioDelta()
				r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
				settle()
				if r.record(unbackedClaimLog) != nil {
					t.Error("the reply to the later turn's own tool result was judged as an unbacked claim")
				}
			})
		}
	}
}
