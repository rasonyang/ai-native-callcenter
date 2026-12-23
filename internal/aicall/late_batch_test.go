// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"strings"
	"testing"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

// #998: what the late calls of one response mean to each other, and to what was
// owed before they arrived.

const (
	maybeArgs          = `{"value":"maybe"}`
	replacedCallNotRun = "the opening's own tool call is not run: its response was replaced before it ended"
	// The two claims a refusal may make about what the caller heard.
	heardNothingClaim = "has not heard anything"
	heardAnswerClaim  = "The caller has heard your answer"
)

// resultOf is the answer the model was given to the call, either way.
func (h *quietHarness) resultOf(t *testing.T, id string) string {
	t.Helper()
	find := func() (string, bool) {
		for _, result := range h.allResults() {
			if result.id == id {
				return result.output, true
			}
		}
		return "", false
	}
	waitFor(t, "the answer to "+id, func() bool { _, ok := find(); return ok })
	output, _ := find()
	return output
}

// Two late calls of one response are judged in the phase that response was made
// in, as two in time are: the first one's move does not refuse the second.
func TestLateCallsOfOneResponseAreJudgedInItsPhase(t *testing.T) {
	h := newQuietHarness(t, quietFlow, true, quietConfig())
	h.abandonedAnswer(guardAnswers["en"].statement)
	h.toolCall("fc_1", "classify", maybeArgs)
	h.toolCall("fc_2", "note", noteArgs)
	for _, id := range []string{"fc_1", "fc_2"} {
		if got := h.resultOf(t, id); !strings.Contains(got, `"ok":"1"`) {
			t.Errorf("%s was answered %s, want it run", id, got)
		}
	}
}

// The next response's call is judged in the phase the late calls moved to.
func TestTheNextResponsesCallIsJudgedInThePhaseTheLateCallsMovedTo(t *testing.T) {
	h := newQuietHarness(t, quietFlow, true, quietConfig())
	h.abandonedAnswer(guardAnswers["en"].statement)
	h.toolCall("fc_1", "classify", maybeArgs)
	h.started()
	h.toolCall("fc_2", "note", noteArgs)
	h.ended()
	if got := h.resultOf(t, "fc_2"); !strings.Contains(got, `"ok":"0"`) {
		t.Errorf("fc_2 was answered %s: the phase the call is in has no note", got)
	}
}

// The end of a later response that made no call ends the late calls' phase too:
// what the call is offered from then on is the current phase's.
func TestTheNextResponsesEndEndsTheLateCallsPhase(t *testing.T) {
	// offer may transfer, plain may not.
	withTransfer := strings.Replace(quietFlow, `"tools": ["note", "ask", "classify"],`,
		`"tools": ["note", "ask", "classify", "transfer_to_agent"],`, 1)
	h := newQuietHarness(t, withTransfer, true, quietConfig())
	h.abandonedAnswer(guardAnswers["en"].statement)
	h.toolCall("fc_1", "classify", maybeArgs)
	h.resultOf(t, "fc_1")
	h.turn("好的，我马上为您转接人工客服。", "", "")
	cue := h.awaitUserTexts(t, 1)[0]
	if strings.Contains(cue, flow.ToolTransferToAgent) {
		t.Errorf("the cue offers a tool of the phase the call has left: %q", cue)
	}
}

// A call in time is waiting for the reply to its result when a late call of the
// same response is closed without a turn: that reply is still a tool's, and
// what it says is backed.
func TestALateCallKeepsTheReplyOwedToOneInTime(t *testing.T) {
	h := newQuietHarness(t, quietFlow, true, quietConfig())
	// Move to listen, where the caller speaks next.
	h.answered(guardAnswers["en"].question, [2]string{"ask", `{"value":"how much is it"}`})
	h.awaitSends(t, quietAnswerSent)

	h.started()
	h.said(guardAnswers["en"].statement)
	h.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: pcmTone(300)}
	h.toolCall("fc_message", flow.ToolTakeMessage, `{"message":"call me back"}`)
	h.model.events <- provider.Event{Type: provider.EventTypeResponseDone, IsAbandoned: true}
	h.toolCall("fc_note", "note", noteArgs)
	h.resultOf(t, "fc_note")

	h.turn("已为您记录留言。", "", "")
	// A call after it: once it is answered, that reply's end has been judged.
	h.turn("", "note", noteArgs)
	h.resultOf(t, "fc_note")
	waitFor(t, "the last answer", func() bool { return len(h.allResults()) == 4 })
	if h.logs.count(unbackedClaimLog) != 0 {
		t.Errorf("the reply to the message's result was judged as an unbacked claim:\n%s", h.logs.String())
	}
}

// A replaced opening's call is refused at the end of a later turn, which may
// well have been heard: neither the refusal nor the log says nothing was.
func TestAReplacedOpeningsRefusalSaysNothingOfWhatWasHeard(t *testing.T) {
	r := newLateCallRig(t, false, true)
	r.started()
	r.call("fc_1", flow.ToolRecordLead, noInterestArgs)
	r.started()
	r.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: r.opening, IsFinal: true}
	r.tone()
	r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
	waitLong(t, "the refusal", func() bool { return len(r.quiet.quietResults()) > 0 })
	got := r.quiet.quietResults()[0].output
	for _, claim := range []string{heardNothingClaim, "还没有听到"} {
		if strings.Contains(got, claim) {
			t.Errorf("the refusal says the caller heard nothing: %s", got)
		}
	}
	if r.record(openingCallNotRun) != nil || r.record(replacedCallNotRun) == nil {
		t.Error("the log does not say the response was replaced, or says nothing of the opening was heard")
	}
}

// The caller cut the answer a hangup came with, and the hangup arrives after:
// neither its refusal nor the next dead air's cue says they heard the answer.
func TestALateRefusedHangupOfACutAnswerDoesNotSayItWasHeard(t *testing.T) {
	refused := func(t *testing.T, cut func(h *quietHarness)) {
		h := newGuardHarnessWith(t, provider.QwenProfile(), guardFlow, "en", true, quietConfig())
		cut(h)
		h.toolCall("fc_h", flow.ToolHangup, goodbyeHangup)
		got := h.resultOf(t, "fc_h")
		if !strings.Contains(got, refusalSentQuietly["en"]) {
			t.Errorf("answered %s, want the refusal that asks for no turn", got)
		}
		if strings.Contains(got, heardAnswerClaim) {
			t.Errorf("the refusal says the caller heard the answer: %s", got)
		}
		h.session.emit(Event{Type: EventTypeNoInput})
		if cue := h.awaitUserTexts(t, 1)[0]; cue == anythingElseCue("en") {
			t.Errorf("a dead air after the cut got the anything-else cue: %q", cue)
		}
	}
	t.Run("cut while it was made", func(t *testing.T) {
		refused(t, func(h *quietHarness) {
			h.started()
			h.said(guardAnswers["en"].statement)
			h.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: pcmTone(300)}
			h.model.events <- provider.Event{Type: provider.EventTypeInterrupted,
				InterruptedBy: provider.InterruptReasonSpeech}
		})
	})
	t.Run("cut over its playback tail", func(t *testing.T) {
		refused(t, func(h *quietHarness) {
			h.abandonedAnswer(guardAnswers["en"].statement)
			waitFor(t, "the response's end to be read", func() bool { return len(h.model.events) == 0 })
			settle()
			h.session.emit(Event{Type: EventTypeBargeIn, Turn: 1})
		})
	})
}
