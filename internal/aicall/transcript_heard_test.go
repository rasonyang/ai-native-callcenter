// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/provider"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// heardMarkCall is a drive-loop call whose recorder writes through the real
// transcript actor, so a test sees the rows exactly as the drive loop orders
// them.
func heardMarkCall(t *testing.T, flowJSON string) (*claimsHarness, *fakeTranscripts, uuid.UUID) {
	t.Helper()
	callID := uuid.Must(uuid.NewV7())
	var transcripts *fakeTranscripts
	h := newClaimsHarnessSetup(t, provider.QwenProfile(), flowJSON, "zh", "",
		Config{BargeGuard: -1, NoInput: -1}, func(c *claimsHarness) {
			c.recorder, transcripts, _ = recorderWithTranscript(t, callID, time.Now())
			c.actions.recorder = c.recorder
		})
	return h, transcripts, callID
}

func botLine(transcripts *fakeTranscripts, callID uuid.UUID, text string) (store.TranscriptLine, bool) {
	for _, line := range transcripts.get(callID) {
		if line.Speaker == store.SpeakerBot && line.Content["text"] == text {
			return line, true
		}
	}
	return store.TranscriptLine{}, false
}

func awaitBotHeard(t *testing.T, transcripts *fakeTranscripts, callID uuid.UUID, text, heard string) store.TranscriptLine {
	t.Helper()
	waitFor(t, "the bot row's heard mark", func() bool {
		line, ok := botLine(transcripts, callID, text)
		return ok && line.Content["heard"] == heard
	})
	line, _ := botLine(transcripts, callID, text)
	return line
}

// A phase's line replacing a turn is not an unmarked line: the part of the
// replaced turn the caller had heard is on its row.
func TestAPhaseLineReplacingATurnMarksWhatWasHeard(t *testing.T) {
	flowJSON := strings.Replace(phaseLineFlow, `"initialNode": "welcome"`, `"initialNode": "offer"`, 1)
	h, transcripts, callID := heardMarkCall(t, flowJSON)
	h.leg.manual()
	const words = "I was still answering when the phase moved."

	h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	h.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: pcmTone(200)}
	h.leg.awaitQueued(t, 2)
	h.leg.play(3)
	h.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: words, IsFinal: true}
	h.awaitBotRow(t, transcripts, callID, words)
	if !h.o.sayPhaseLine(h.session, h.runtime, h.actions, h.actions.log) {
		t.Fatal("the phase's line was not asked for")
	}
	waitFor(t, "the phase's line to be asked for", func() bool { return len(h.model.spokenLines()) == 1 })

	h.model.events <- provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSystem}
	line := awaitBotHeard(t, transcripts, callID, words, "PARTIAL")
	if line.Content["playedMs"] != int32(60) {
		t.Errorf("playedMs = %v, want 60", line.Content["playedMs"])
	}
}

// An ordinary barge-in while the response is still open is PARTIAL. The
// provider's confirmation afterwards only confirms the cancel; it is not a
// second, unheard replacement. Both orders of the final transcript hold.
func TestABargeInWhileTheResponseIsOpenMarksThePlayedPart(t *testing.T) {
	for name, finalFirst := range map[string]bool{
		"the final before the cut": true,
		"the final after the cut":  false,
	} {
		t.Run(name, func(t *testing.T) {
			h, transcripts, callID := heardMarkCall(t, claimsFlow)
			h.leg.manual()
			const words = "two seconds of answer"
			final := provider.Event{Type: provider.EventTypeOutputTranscript, Text: words, IsFinal: true}

			h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
			h.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: pcmTone(2000)}
			h.leg.awaitQueued(t, 31)
			h.leg.play(30) // 600 ms heard; the rest is still queued.
			if finalFirst {
				h.model.events <- final
				h.awaitBotRow(t, transcripts, callID, words)
			}
			h.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted}
			h.model.events <- provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech}
			if !finalFirst {
				h.model.events <- final
			}

			line := awaitBotHeard(t, transcripts, callID, words, "PARTIAL")
			if line.Content["playedMs"] != int32(600) {
				t.Errorf("playedMs = %v, want 600", line.Content["playedMs"])
			}
			settle()
			line, _ = botLine(transcripts, callID, words)
			if line.Content["heard"] != "PARTIAL" || line.Content["playedMs"] != int32(600) {
				t.Errorf("after the provider's confirmation the row reads %v, want PARTIAL 600", line.Content)
			}
		})
	}
}

// Leading silence is not something heard. When only silence has been sent and
// the audible frames are still queued, the cut's row follows the session's
// isUnheard judgement rather than counting those silent milliseconds.
func TestACutAfterOnlyLeadingSilenceIsHeardAsNone(t *testing.T) {
	h, transcripts, callID := heardMarkCall(t, claimsFlow)
	h.leg.manual()
	const words = "a line behind its leading silence"

	h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	h.model.events <- provider.Event{Type: provider.EventTypeAudioDelta,
		Audio: append(pcmSilence(80), pcmTone(100)...)}
	h.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: words, IsFinal: true}
	h.leg.awaitQueued(t, 8)
	h.leg.play(2) // 40 ms, all leading silence; the audible frames remain queued.
	h.model.events <- provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech}

	line := awaitBotHeard(t, transcripts, callID, words, "NONE")
	if _, ok := line.Content["playedMs"]; ok {
		t.Errorf("unheard line reads %v, want no playedMs", line.Content)
	}
}

// A cancellation of the previous turn can arrive after the next turn has
// begun. No cut event belongs to the old turn then, so its final carries the
// NONE mark into the row directly.
func TestAStaleCancellationWritesTheUnheardFinalAsNone(t *testing.T) {
	h, transcripts, callID := heardMarkCall(t, claimsFlow)
	const words = "the first turn nobody heard"

	h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	h.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: words, IsFinal: true}
	h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	h.model.events <- provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech}

	line := awaitBotHeard(t, transcripts, callID, words, "NONE")
	if _, ok := line.Content["playedMs"]; ok {
		t.Errorf("unheard line reads %v, want no playedMs", line.Content)
	}
}

// MuteTurn raises no provider cancellation. Its flush is still a replacement
// of the turn, so a line already stored is marked with what had played.
func TestAMutedTurnMarksThePartAlreadyPlayed(t *testing.T) {
	h, transcripts, callID := heardMarkCall(t, claimsFlow)
	h.leg.manual()
	const words = "a line the ending muted"

	h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	h.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: pcmTone(200)}
	h.leg.awaitQueued(t, 2)
	h.leg.play(3)
	h.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: words, IsFinal: true}
	h.awaitBotRow(t, transcripts, callID, words)

	h.session.MuteTurn(1, "test")
	line := awaitBotHeard(t, transcripts, callID, words, "PARTIAL")
	if line.Content["playedMs"] != int32(60) {
		t.Errorf("playedMs = %v, want 60", line.Content["playedMs"])
	}
}

// The provider's confirmation of a cancel cutIn already reported is not a
// second replacement: its empty queue is the flush cutIn itself performed.
func TestAProviderConfirmationDoesNotReplaceAReportedBargeIn(t *testing.T) {
	session, leg, model := startBridge(t, provider.QwenProfile())
	awaitBridgeEvent(t, session, EventTypeReady)
	leg.manual()

	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: pcmTone(2000)}
	leg.awaitQueued(t, 31)
	leg.play(30)
	model.events <- provider.Event{Type: provider.EventTypeSpeechStarted}
	cut := awaitBridgeEvent(t, session, EventTypeBargeIn)
	if cut.Played != 600*time.Millisecond {
		t.Fatalf("the cut played %s, want 600ms", cut.Played)
	}

	model.events <- provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech}
	// The final is behind the confirmation in the provider's own order, so its
	// event proves the confirmation has been handled: a replacement it raised
	// would already be ahead of the final on this stream.
	model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: "the late final", IsFinal: true}
	deadline := time.After(2 * time.Second)
	for {
		select {
		case event, ok := <-session.Events():
			if !ok {
				return
			}
			if event.Type == EventTypeTurnReplaced {
				t.Fatalf("the provider's confirmation raised %s for a cut already reported as %s",
					EventTypeTurnReplaced, EventTypeBargeIn)
			}
			if event.Type == EventTypeBotSaid {
				return
			}
		case <-deadline:
			t.Fatal("the final after the provider's confirmation never arrived")
		}
	}
}
