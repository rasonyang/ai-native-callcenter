// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"strings"
	"testing"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

//
// A tool batch whose response the caller heard none of (#789).
//
// closeToolBatch sends the held answers quietly only when the response spoke:
// audio queued, or cut after something audible was played. A turn the session
// judged unheard (unheard_turn.go, #754) is closed as a response that said
// nothing: the held answers go the ordinary way, with a turn asked for, and
// the close logs one line with the turn and how many answers were held.
//

const unheardBatchLog = "a tool batch was closed on an unheard turn"

// unheardAudioForm is one way a response reaches its end before any audible
// frame was played. play is how many of its five frames go out; a nil audio
// queues nothing.
type unheardAudioForm struct {
	name  string
	audio []byte
	play  int
}

var unheardAudioForms = []unheardAudioForm{
	{"(b) cancelled with no audio", nil, 0},
	{"(b) cancelled with only silent frames", pcmSilence(100), 5},
	{"(b) cancelled with audible frames queued and none sent", pcmTone(100), 0},
}

// queueUnheardAudio sends the form's audio, if any, and plays what it says to.
func queueUnheardAudio(t *testing.T, h *quietHarness, form unheardAudioForm) {
	t.Helper()
	if form.audio == nil {
		return
	}
	h.leg.manual()
	h.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: form.audio}
	h.leg.awaitQueued(t, 5)
	if form.play > 0 {
		h.leg.play(form.play)
	}
}

// assertOnlyOrdinaryAnswer checks the model got exactly one answer for the call,
// the ordinary way, and nothing else asked for a turn.
func assertOnlyOrdinaryAnswer(t *testing.T, h *quietHarness, id string) {
	t.Helper()
	results := h.model.recordedToolResults()
	if len(results) != 1 || results[0].id != id {
		t.Errorf("results = %v, want one ordinary answer for %s", results, id)
	}
	if got := h.quiet.quietResults(); len(got) != 0 {
		t.Errorf("quiet results = %v, want none", got)
	}
	if n := len(h.model.recordedUserText()); n != 0 {
		t.Errorf("%d cues sent, want none", n)
	}
	if got := h.model.spokenLines(); len(got) != 0 {
		t.Errorf("spoken lines = %v, want none", got)
	}
	if sends := h.sends(); !strings.HasSuffix(sends, "SendToolResult") {
		t.Errorf("sends = %s, want exactly the one answer, asking for a turn", sends)
	}
}

func TestASlotToolBatchOnAnUnheardTurnIsSentTheOrdinaryWay(t *testing.T) {
	t.Run("(a) control: the response spoke and ended", func(t *testing.T) {
		h := newQuietHarness(t, quietFlow, true, quietConfig())

		h.started()
		h.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: pcmTone(100)}
		h.toolCall("fc_1", "ask", `{"value":"how much is it"}`)
		h.ended()
		h.awaitResults(t, 1)
		settle()
		if got := h.sends(); got != "SendToolResultQuietly" {
			t.Errorf("sends = %s, want the quiet answer", got)
		}
		if n := h.logs.count(unheardBatchLog); n != 0 {
			t.Errorf("logged %d unheard batches, want none", n)
		}
	})

	for _, form := range unheardAudioForms {
		t.Run(form.name, func(t *testing.T) {
			h := newQuietHarness(t, quietFlow, true, quietConfig())

			h.started()
			queueUnheardAudio(t, h, form)
			h.toolCall("fc_1", "ask", `{"value":"how much is it"}`)
			h.model.events <- provider.Event{Type: provider.EventTypeInterrupted,
				InterruptedBy: provider.InterruptReasonSpeech}
			h.awaitResults(t, 1)
			settle()
			assertOnlyOrdinaryAnswer(t, h, "fc_1")
			logs := h.logs.String()
			if n := h.logs.count(unheardBatchLog); n != 1 {
				t.Errorf("logged %d unheard batches, want once:\n%s", n, logs)
			}
			if !strings.Contains(logs, "turn=1") || !strings.Contains(logs, "held=1") {
				t.Errorf("the unheard batch line lacks the turn and the held count:\n%s", logs)
			}
		})
	}

	t.Run("(c) control: cut after an audible frame was played", func(t *testing.T) {
		h := newQuietHarness(t, quietFlow, true, quietConfig())
		h.leg.manual()

		h.started()
		h.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: pcmTone(100)}
		h.leg.awaitQueued(t, 5)
		h.leg.play(5)
		h.toolCall("fc_1", "ask", `{"value":"how much is it"}`)
		h.model.events <- provider.Event{Type: provider.EventTypeInterrupted,
			InterruptedBy: provider.InterruptReasonSpeech}
		h.awaitResults(t, 1)
		settle()
		if got := h.sends(); got != "Interrupt,SendToolResultQuietly" {
			t.Errorf("sends = %s, want the quiet answer", got)
		}
		if n := h.logs.count(unheardBatchLog); n != 0 {
			t.Errorf("logged %d unheard batches, want none", n)
		}
	})
}

func TestARefusedHangupBatchOnAnUnheardTurnAsksForATurn(t *testing.T) {
	answer := guardAnswers["en"]

	t.Run("(a) control: the response spoke and ended", func(t *testing.T) {
		h := newGuardHarness(t, provider.QwenProfile(), "en", true)

		h.started()
		for _, piece := range answer.before {
			h.delta(piece)
		}
		h.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: pcmTone(100)}
		h.toolCall("fc_h", flow.ToolHangup, goodbyeHangup)
		h.said(answer.statement)
		h.ended()
		h.awaitResults(t, 1)
		settle()
		if got := h.quiet.quietResults(); len(got) != 1 || !strings.Contains(got[0].output, refusalSentQuietly["en"]) {
			t.Errorf("quiet results = %v, want the quiet refusal", got)
		}
		if !strings.Contains(h.logs.String(), "endsInQuestion=false isQuiet=true") {
			t.Errorf("the close was not logged as quiet:\n%s", h.logs.String())
		}
		if n := h.logs.count(unheardBatchLog); n != 0 {
			t.Errorf("logged %d unheard batches, want none", n)
		}
	})

	for _, form := range unheardAudioForms {
		t.Run(form.name, func(t *testing.T) {
			h := newGuardHarness(t, provider.QwenProfile(), "en", true)

			h.started()
			for _, piece := range answer.before {
				h.delta(piece)
			}
			queueUnheardAudio(t, h, form)
			h.toolCall("fc_h", flow.ToolHangup, goodbyeHangup)
			h.said(answer.statement)
			h.model.events <- provider.Event{Type: provider.EventTypeInterrupted,
				InterruptedBy: provider.InterruptReasonSpeech}
			h.awaitResults(t, 1)
			settle()
			assertOnlyOrdinaryAnswer(t, h, "fc_h")
			results := h.model.recordedToolResults()
			if len(results) != 1 || !strings.Contains(results[0].output, refusalAsksForATurn["en"]) ||
				strings.Contains(results[0].output, refusalSentQuietly["en"]) {
				t.Errorf("result = %v, want the refusal that asks whether anything else is needed", results)
			}
			logs := h.logs.String()
			if !strings.Contains(logs, "endsInQuestion=false isQuiet=false") {
				t.Errorf("the close was not logged as not quiet:\n%s", logs)
			}
			if n := h.logs.count(unheardBatchLog); n != 1 {
				t.Errorf("logged %d unheard batches, want once:\n%s", n, logs)
			}
			if !strings.Contains(logs, "turn=1") || !strings.Contains(logs, "held=1") {
				t.Errorf("the unheard batch line lacks the turn and the held count:\n%s", logs)
			}
			// The anything-else cue is owed only to a quiet refusal: a dead
			// air here gets the silent-caller cue.
			h.session.emit(Event{Type: EventTypeNoInput})
			waitFor(t, "the dead-air cue", func() bool { return len(h.model.recordedUserText()) == 1 })
			if got := h.model.recordedUserText()[0]; !isSilentCallerCue(got) {
				t.Errorf("cue = %q, want the silent-caller cue", got)
			}
			if strings.Contains(h.logs.String(), anythingElseLog) {
				t.Errorf("the anything-else cue was owed:\n%s", h.logs.String())
			}
		})
	}

	t.Run("(c) control: cut after an audible frame was played", func(t *testing.T) {
		h := newGuardHarness(t, provider.QwenProfile(), "en", true)
		h.leg.manual()

		h.started()
		for _, piece := range answer.before {
			h.delta(piece)
		}
		h.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: pcmTone(100)}
		h.leg.awaitQueued(t, 5)
		h.leg.play(5)
		h.toolCall("fc_h", flow.ToolHangup, goodbyeHangup)
		h.said(answer.statement)
		h.model.events <- provider.Event{Type: provider.EventTypeInterrupted,
			InterruptedBy: provider.InterruptReasonSpeech}
		h.awaitResults(t, 1)
		settle()
		if got := h.sends(); got != "Interrupt,SendToolResultQuietly" {
			t.Errorf("sends = %s, want the quiet refusal", got)
		}
		if !strings.Contains(h.logs.String(), "endsInQuestion=false isQuiet=true") {
			t.Errorf("the close was not logged as quiet:\n%s", h.logs.String())
		}
		if n := h.logs.count(unheardBatchLog); n != 0 {
			t.Errorf("logged %d unheard batches, want none", n)
		}
	})
}

// A watchdog-abandoned response that queued only silence is a turn nobody
// heard: its held answer is sent the ordinary way, with a turn asked for.
func TestAnAbandonedTurnWithOnlySilenceAndAHeldAnswerAsksForATurn(t *testing.T) {
	h := newQuietHarness(t, quietFlow, true, quietConfig())

	h.started()
	h.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: pcmSilence(100)}
	h.toolCall("fc_1", "ask", `{"value":"how much is it"}`)
	h.model.events <- provider.Event{Type: provider.EventTypeResponseDone, IsAbandoned: true}
	h.awaitResults(t, 1)
	settle()
	assertOnlyOrdinaryAnswer(t, h, "fc_1")
	logs := h.logs.String()
	if n := h.logs.count(unheardBatchLog); n != 1 {
		t.Errorf("logged %d unheard batches, want once:\n%s", n, logs)
	}
	if !strings.Contains(logs, "turn=1") || !strings.Contains(logs, "held=1") {
		t.Errorf("the unheard batch line lacks the turn and the held count:\n%s", logs)
	}
}
