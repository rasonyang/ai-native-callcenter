// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/provider"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

//
// A turn the caller heard none of (#754), through the drive loop: the words of
// a response the provider cancelled before any audio reached the leg are a
// transcript row and nothing else. Whichever of the transcript and the
// cancellation is reported first.
//

const unheardGoodbye = "好的，再见。"

// unheardCall is a call on the claims harness with a real transcript actor.
func unheardCall(t *testing.T) (*claimsHarness, *fakeTranscripts, uuid.UUID) {
	t.Helper()
	callID := uuid.Must(uuid.NewV7())
	var transcripts *fakeTranscripts
	h := newClaimsHarnessSetup(t, provider.QwenProfile(), claimsFlow, "zh", "",
		Config{BargeGuard: -1, NoInput: -1}, func(c *claimsHarness) {
			c.recorder, transcripts, _ = recorderWithTranscript(t, callID, time.Now())
			c.actions.recorder = c.recorder
		})
	return h, transcripts, callID
}

func (h *claimsHarness) awaitBotRow(t *testing.T, transcripts *fakeTranscripts, callID uuid.UUID, text string) {
	t.Helper()
	waitFor(t, "the bot's row in the transcript", func() bool {
		for _, line := range transcripts.get(callID) {
			if line.Speaker == store.SpeakerBot && line.Content["text"] == text {
				return true
			}
		}
		return false
	})
}

// finishUnheard ends the call and returns the row the bot writes.
func (h *claimsHarness) finishUnheard(t *testing.T) store.CDR {
	t.Helper()
	settle()
	h.leg.Stop()
	return h.awaitEnd(t)
}

func TestAnUnheardGoodbyeIsARowAndNoClaimInEitherOrder(t *testing.T) {
	cancelled := provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech}
	final := provider.Event{Type: provider.EventTypeOutputTranscript, Text: unheardGoodbye, IsFinal: true}
	started := provider.Event{Type: provider.EventTypeResponseStarted}
	for name, order := range map[string][]provider.Event{
		"the final first":        {started, final, cancelled},
		"the cancellation first": {started, cancelled, final},
	} {
		t.Run(name, func(t *testing.T) {
			h, transcripts, callID := unheardCall(t)
			for _, event := range order {
				h.model.events <- event
			}
			h.awaitBotRow(t, transcripts, callID, unheardGoodbye)
			cdr := h.finishUnheard(t)
			if len(cdr.UnbackedClaims) != 0 {
				t.Errorf("unbackedClaims = %v, want none: nobody heard the goodbye", cdr.UnbackedClaims)
			}
			if n := h.logs.count(unbackedClaimLog); n != 0 {
				t.Errorf("logged %d unbacked claims, want none", n)
			}
		})
	}
}

// The same words in a turn that played are judged as ever.
func TestTheSameGoodbyeInATurnThatPlayedIsStillAClaim(t *testing.T) {
	h, transcripts, callID := unheardCall(t)
	h.turn(unheardGoodbye, "", "")
	h.awaitBotRow(t, transcripts, callID, unheardGoodbye)
	cdr := h.finishUnheard(t)
	if !slices.Equal(cdr.UnbackedClaims, []string{store.UnbackedClaimFarewell}) {
		t.Errorf("unbackedClaims = %v, want [FAREWELL]", cdr.UnbackedClaims)
	}
}

// A cut that played part of the turn is the barge-in it always was.
func TestAGoodbyeCutAfterSomeAudioIsJudgedAsBefore(t *testing.T) {
	h, transcripts, callID := unheardCall(t)
	h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	h.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: pcmTone(200)}
	h.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: unheardGoodbye, IsFinal: true}
	h.model.events <- provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech}
	h.awaitBotRow(t, transcripts, callID, unheardGoodbye)
	cdr := h.finishUnheard(t)
	if !slices.Equal(cdr.UnbackedClaims, []string{store.UnbackedClaimFarewell}) {
		t.Errorf("unbackedClaims = %v, want [FAREWELL] as before", cdr.UnbackedClaims)
	}
}

// An owed closing line is not counted as said by words nobody heard.
func TestUnheardWordsAreNotHeldAgainstAnOwedClosingLine(t *testing.T) {
	for name, finalFirst := range map[string]bool{"the final first": true, "the cancellation first": false} {
		t.Run(name, func(t *testing.T) {
			h, _ := batchPath(t, "zh")
			line := owedLines["zh"]
			final := provider.Event{Type: provider.EventTypeOutputTranscript, Text: line, IsFinal: true}
			cancelled := provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech}
			h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
			if finalFirst {
				h.model.events <- final
				h.model.events <- cancelled
			} else {
				h.model.events <- cancelled
				h.model.events <- final
			}
			settle()
			h.actions.mu.Lock()
			held := len(h.actions.said)
			h.actions.mu.Unlock()
			if held != 0 {
				t.Errorf("%d turns' words held against the closing line, want none", held)
			}
		})
	}
}

// The goodbye of a turn that queued only silence before it was cut is a row and
// no claim, in either order; the same turn with a tone in it is judged as before.
func TestAGoodbyeOverSilenceOnlyIsARowAndNoClaimInEitherOrder(t *testing.T) {
	final := provider.Event{Type: provider.EventTypeOutputTranscript, Text: unheardGoodbye, IsFinal: true}
	started := provider.Event{Type: provider.EventTypeResponseStarted}
	cut := provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech}
	for _, tt := range []struct {
		name  string
		audio []byte
		claim bool
	}{{"silence", pcmSilence(100), false}, {"tone", pcmTone(100), true}} {
		audio := provider.Event{Type: provider.EventTypeAudioDelta, Audio: tt.audio}
		for name, order := range map[string][]provider.Event{
			"the final first":        {started, audio, final, cut},
			"the cancellation first": {started, audio, cut, final},
		} {
			t.Run(tt.name+"/"+name, func(t *testing.T) {
				h, transcripts, callID := unheardCall(t)
				for _, event := range order {
					h.model.events <- event
				}
				h.awaitBotRow(t, transcripts, callID, unheardGoodbye)
				cdr := h.finishUnheard(t)
				if got := len(cdr.UnbackedClaims) > 0; got != tt.claim {
					t.Errorf("unbackedClaims = %v, want a claim: %v", cdr.UnbackedClaims, tt.claim)
				}
			})
		}
	}
}

func TestSilenceOnlyWordsAreNotHeldAgainstAnOwedClosingLine(t *testing.T) {
	h, _ := batchPath(t, "zh")
	h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	h.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: pcmSilence(100)}
	h.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: owedLines["zh"], IsFinal: true}
	h.model.events <- provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech}
	settle()
	h.actions.mu.Lock()
	held := len(h.actions.said)
	h.actions.mu.Unlock()
	if held != 0 {
		t.Errorf("%d turns' words held against the closing line, want none", held)
	}
}

// The 6714 shape through the drive loop: a silent lead-in went out, audible
// frames wait behind it, the provider cancels. A row, no claim, nothing held
// against an owed closing line; the same cut after an audible frame went out
// is the claim it was.
func TestAGoodbyeCutBeforeItsFirstAudibleFrameWasSentIsARowAndNoClaim(t *testing.T) {
	final := provider.Event{Type: provider.EventTypeOutputTranscript, Text: unheardGoodbye, IsFinal: true}
	cut := provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech}
	for _, tt := range []struct {
		name  string
		sent  int
		claim bool
	}{{"lead-in only", 2, false}, {"an audible frame sent", 5, true}} {
		t.Run(tt.name, func(t *testing.T) {
			h, transcripts, callID := unheardCall(t)
			h.leg.manual()
			h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
			h.model.events <- provider.Event{Type: provider.EventTypeAudioDelta,
				Audio: append(pcmSilence(80), pcmTone(100)...)}
			h.model.events <- final
			h.leg.awaitQueued(t, 8)
			h.leg.play(tt.sent)
			h.model.events <- cut
			h.awaitBotRow(t, transcripts, callID, unheardGoodbye)
			cdr := h.finishUnheard(t)
			if got := len(cdr.UnbackedClaims) > 0; got != tt.claim {
				t.Errorf("unbackedClaims = %v, want a claim: %v", cdr.UnbackedClaims, tt.claim)
			}
		})
	}
}

func TestQueuedButUnsentAudibleWordsAreNotHeldAgainstAnOwedClosingLine(t *testing.T) {
	h, _ := batchPath(t, "zh")
	h.leg.manual()
	h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	h.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: append(pcmSilence(80), pcmTone(100)...)}
	h.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: owedLines["zh"], IsFinal: true}
	h.leg.awaitQueued(t, 8)
	h.leg.play(2)
	h.model.events <- provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech}
	settle()
	h.actions.mu.Lock()
	held := len(h.actions.said)
	h.actions.mu.Unlock()
	if held != 0 {
		t.Errorf("%d turns' words held against the closing line, want none", held)
	}
}
