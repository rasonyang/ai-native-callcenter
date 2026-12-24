// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/media"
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

// tone is audio the caller can hear.
func (r *unplayedOpeningRig) tone() {
	r.model.events <- provider.Event{Type: provider.EventTypeAudioDelta,
		Audio: toneBytes(25 * 2 * media.RateProviderOut / 50)}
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
// later response made a call of its own, which runs. The first response's
// cancellation may be reported under the later turn's number, or not at all.
func TestACallOfAReplacedOpeningIsRefused(t *testing.T) {
	for _, tc := range []struct{ isCallerFirst, hasOwnCall, isCancelReported bool }{
		{true, false, true}, {true, true, true}, {true, false, false}, {true, true, false},
		{false, false, true}, {false, true, true}, {false, false, false}, {false, true, false},
	} {
		isCallerFirst, hasOwnCall := tc.isCallerFirst, tc.hasOwnCall
		name := map[bool]string{true: "listens first", false: "does not listen first"}[isCallerFirst]
		if hasOwnCall {
			name += ", the later turn calls a tool"
		}
		if !tc.isCancelReported {
			name += ", no cancellation"
		}
		t.Run(name, func(t *testing.T) {
			r := newLateCallRig(t, isCallerFirst, true)
			r.started()
			r.call("fc_1", flow.ToolRecordLead, `{"intent":"NONE","notes":"replaced"}`)
			r.started()
			if tc.isCancelReported {
				r.model.events <- provider.Event{Type: provider.EventTypeInterrupted,
					InterruptedBy: provider.InterruptReasonSpeech}
			}
			r.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: r.opening, IsFinal: true}
			r.tone()
			if hasOwnCall {
				r.call("fc_2", flow.ToolRecordLead, noInterestArgs)
			}
			r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
			if isCallerFirst {
				r.greet()
				r.awaitLine(replacedCallNotRun)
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
			r.tone()
			r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
			// A call after it: once it is answered, that reply's end has
			// been judged.
			r.started()
			r.call("fc_3", flow.ToolRecordLead, noInterestArgs)
			r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
			waitLong(t, "the last answer", func() bool { return len(r.model.recordedToolResults()) == 2 })
			if r.record(unbackedClaimLog) != nil {
				t.Error("the reply to the later turn's own tool result was judged as an unbacked claim")
			}
		})
	}
}

// Whichever comes first, the late call or the end of the grace, the refusal
// goes once, not before the grace has ended, and the opening is said once.
func TestALateOpeningCallAndTheEndOfTheGrace(t *testing.T) {
	t.Run("the grace ends first", func(t *testing.T) {
		r := newLateCallRig(t, true, true)
		r.started()
		r.abandoned()
		r.greet()
		r.awaitLine(unplayedOpeningOwed)
		r.play(slots('n', 800))
		r.awaitReplay()
		r.call("fc_1", flow.ToolRecordLead, noInterestArgs)
		r.awaitCalls(openingAskedSent, quietAnswerSent)
		r.assertOpeningCallsRefused("fc_1")
		r.assertNoLead()
		if got := r.refusals(); len(got) != 0 {
			t.Errorf("the replay was judged again: refused for %v", got)
		}
	})
	t.Run("no wait between them", func(t *testing.T) {
		r := newLateCallRig(t, true, true)
		r.started()
		r.abandoned()
		r.call("fc_1", flow.ToolRecordLead, noInterestArgs)
		r.greet()
		r.play(slots('n', 800))
		r.awaitLine("caller-first grace ended")
		r.awaitReplay()
		waitLong(t, "the refusal", func() bool { return len(r.quiet.quietResults()) > 0 })
		settle()
		// The grace can end before drive reads the late call, and the
		// refusal then follows the opening.
		if got := r.model.recordedCalls(); len(got) != 2 {
			t.Errorf("the model was asked %v, want one refusal and the opening once", got)
		}
		r.assertOpeningCallsRefused("fc_1")
		if r.lineAt("caller-first grace ended") > r.lineAt(openingCallsAnswered) {
			t.Error("the refusal was sent before the grace ended")
		}
		r.assertNoLead()
	})
}

// An opening the caller spoke over is not owed. A late call of it is refused,
// and adds no replay.
func TestALateOpeningCallOwesNoReplayOfItsOwn(t *testing.T) {
	r := newLateCallRig(t, false, true)
	r.started()
	r.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: "u1"}
	r.abandoned()
	r.call("fc_1", flow.ToolRecordLead, noInterestArgs)
	r.awaitCalls(quietAnswerSent)
	r.assertOpeningCallsRefused("fc_1")
	if got := r.model.spokenLines(); len(got) != 0 {
		t.Errorf("said %q, want nothing: the opening was not owed", got)
	}
}

// Calls on both sides of the abandonment, and two after it, are answered in
// call order.
func TestEveryCallOfAnAbandonedOpeningIsAnswered(t *testing.T) {
	for _, hasEarlyCall := range []bool{true, false} {
		for _, isCallerFirst := range []bool{true, false} {
			name := map[bool]string{true: "one before and one after", false: "two after"}[hasEarlyCall] +
				map[bool]string{true: ", listens first", false: ""}[isCallerFirst]
			t.Run(name, func(t *testing.T) {
				r := newLateCallRig(t, isCallerFirst, true)
				r.started()
				if hasEarlyCall {
					r.call("fc_1", flow.ToolRecordLead, noInterestArgs)
					r.abandoned()
				} else {
					r.abandoned()
					r.call("fc_1", flow.ToolRecordLead, noInterestArgs)
				}
				r.call("fc_2", noteSlotTool, noteArgs)
				want := []string{quietAnswerSent, quietAnswerSent, openingAskedSent}
				if isCallerFirst {
					r.greet()
					r.awaitLine(unplayedOpeningOwed)
					waitLong(t, "both calls to be refused", func() bool { return len(r.notRunTurns()) == 2 })
					r.endGraceWithNothingSent()
				} else if hasEarlyCall {
					want = []string{quietAnswerSent, openingAskedSent, quietAnswerSent}
				} else {
					want = []string{openingAskedSent, quietAnswerSent, quietAnswerSent}
				}
				r.awaitCalls(want...)
				r.assertOpeningCallsRefused("fc_1", "fc_2")
				r.awaitReplay()
				r.assertNoLead()
			})
		}
	}
}

// A model that cannot answer without a turn is answered the ordinary way.
func TestALateOpeningCallOnAModelWithoutAQuietAnswer(t *testing.T) {
	for _, isCallerFirst := range []bool{true, false} {
		t.Run(map[bool]string{true: "listens first", false: "does not listen first"}[isCallerFirst], func(t *testing.T) {
			r := newLateCallRig(t, isCallerFirst, false)
			r.started()
			r.abandoned()
			want := []string{openingAskedSent, answerSent}
			if isCallerFirst {
				r.call("fc_1", flow.ToolRecordLead, noInterestArgs)
				r.greet()
				r.awaitLine(openingCallNotRun)
				r.endGraceWithNothingSent()
				want = []string{answerSent, openingAskedSent}
			} else {
				r.awaitReplay()
				r.call("fc_1", flow.ToolRecordLead, noInterestArgs)
			}
			r.awaitCalls(want...)
			if got := r.model.recordedToolResults(); len(got) != 1 || got[0].id != "fc_1" {
				t.Errorf("answered %v, want fc_1 once", got)
			}
			r.awaitReplay()
			r.assertNoLead()
		})
	}
}

// An opening that was heard after all runs its calls, the late one included:
// the first call, made before any audio, does not decide it once the response
// has ended.
func TestALateCallOfAHeardOpeningRuns(t *testing.T) {
	r := newLateCallRig(t, false, true)
	r.started()
	r.call("fc_1", flow.ToolRecordLead, noInterestArgs)
	r.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: r.opening}
	r.tone()
	r.abandoned()
	r.call("fc_2", flow.ToolRecordLead, noInterestArgs)
	waitLong(t, "both calls to run", func() bool { return len(r.leads.intents()) == 2 })
	waitLong(t, "both answers", func() bool { return len(r.model.recordedToolResults()) == 2 })
	if r.record(openingCallNotRun) != nil {
		t.Error("a call of a heard opening was refused")
	}
}

// The cancellation of an older response, reported after the next one began,
// ends a turn under the open one's number. A call of the open response is not
// late for that: its answer is held for the response's end as any other. A
// control: it passes before #998, and fails when lateness is worked out from
// turn numbers.
func TestALateCancellationOfAnOlderTurnDoesNotMakeACallLate(t *testing.T) {
	h := newQuietHarness(t, quietFlow, true, quietConfig())
	h.started()
	h.started()
	h.model.events <- provider.Event{Type: provider.EventTypeInterrupted,
		InterruptedBy: provider.InterruptReasonSpeech}
	h.said(guardAnswers["en"].statement)
	h.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: pcmTone(300)}
	h.toolCall("fc_1", "ask", `{"value":"how much is it"}`)
	settle()
	if got := h.sends(); got != "" {
		t.Errorf("sends before the response ended = %s, want none", got)
	}
	h.ended()
	h.awaitSends(t, quietAnswerSent)
}

// A call is late when no response is open, not when an older response's end or
// cancellation has been seen: a cancellation reported after the next response
// began takes one off the count and no more.
func TestOnlyACallWithNoResponseOpenIsLate(t *testing.T) {
	session, model := openingCall(t)
	started := provider.Event{Type: provider.EventTypeResponseStarted}
	call := provider.Event{Type: provider.EventTypeToolCall, ToolCallID: "fc_1", ToolName: "hangup", ToolArgs: "{}"}
	model.events <- started
	model.events <- started
	model.events <- provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech}
	model.events <- call
	if event := awaitBridgeEvent(t, session, EventTypeToolCall); event.isLate {
		t.Error("a call of the open response is late after an older one was cancelled")
	}
	model.events <- provider.Event{Type: provider.EventTypeResponseDone, IsAbandoned: true}
	model.events <- call
	if event := awaitBridgeEvent(t, session, EventTypeToolCall); !event.isLate {
		t.Error("a call that arrives after its response ended is not late")
	}
}

// abandonedAnswer is a response that was answering the caller, heard in part,
// which the watchdog gave up.
func (h *quietHarness) abandonedAnswer(text string) {
	h.started()
	h.said(text)
	h.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: pcmTone(300)}
	h.model.events <- provider.Event{Type: provider.EventTypeResponseDone, IsAbandoned: true}
}

// A late call's held answer is not left for some later turn's end: its batch is
// closed at once, on what the response's end said.
func TestALateSlotCallIsNotHeld(t *testing.T) {
	t.Run("the response was heard", func(t *testing.T) {
		h := newQuietHarness(t, quietFlow, true, quietConfig())
		h.abandonedAnswer(guardAnswers["en"].statement)
		h.toolCall("fc_1", "ask", `{"value":"how much is it"}`)
		h.awaitSends(t, quietAnswerSent)
	})
	t.Run("the response played nothing", func(t *testing.T) {
		h := newQuietHarness(t, quietFlow, true, quietConfig())
		h.started()
		h.model.events <- provider.Event{Type: provider.EventTypeResponseDone, IsAbandoned: true}
		h.toolCall("fc_1", "ask", `{"value":"how much is it"}`)
		h.awaitSends(t, answerSent)
	})
}

// A late hangup that the answer guard refuses goes as one in time does: at
// once, without a turn, and the next dead air is owed the anything-else cue.
func TestALateRefusedHangupIsNotHeld(t *testing.T) {
	h := newGuardHarnessWith(t, provider.QwenProfile(), guardFlow, "en", true, quietConfig())
	h.abandonedAnswer(guardAnswers["en"].statement)
	h.toolCall("fc_h", flow.ToolHangup, goodbyeHangup)
	h.awaitSends(t, quietAnswerSent)
	h.session.emit(Event{Type: EventTypeNoInput})
	if got := h.awaitUserTexts(t, 1)[0]; got != anythingElseCue("en") {
		t.Errorf("cue = %q, want the anything-else cue", got)
	}
}
