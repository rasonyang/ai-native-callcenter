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

	flush := h.session.MuteTurn(1, "test")
	h.recorder.markPlaybackMarks(flush.marks)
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

// A line whose frames had all gone out before the flush was not cut: neither
// a late mute nor the provider's cancellation turns it into a PARTIAL line.
func TestALinePlayedToItsEndGetsNoHeardMark(t *testing.T) {
	for name, cut := range map[string]func(h *claimsHarness){
		"muted after the queue drained": func(h *claimsHarness) {
			flush := h.session.MuteTurn(1, "test")
			h.recorder.markPlaybackMarks(flush.marks)
		},
		"cancelled after the queue drained": func(h *claimsHarness) {
			h.model.events <- provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSystem}
		},
		"cut and confirmed after the queue drained": func(h *claimsHarness) {
			h.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted}
			h.model.events <- provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, transcripts, callID := heardMarkCall(t, claimsFlow)
			h.leg.manual()
			const words = "the whole line reached the caller"

			h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
			h.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, ItemID: "line-1", Audio: pcmTone(200)}
			h.leg.awaitQueued(t, 10)
			h.leg.play(10)
			h.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, ItemID: "line-1", Text: words, IsFinal: true}
			h.awaitBotRow(t, transcripts, callID, words)

			cut(h)
			settle()
			line, ok := botLine(transcripts, callID, words)
			if !ok {
				t.Fatal("the bot line was not stored")
			}
			if _, ok := line.Content["heard"]; ok {
				t.Errorf("fully played line reads %v, want no heard mark", line.Content)
			}
		})
	}
}

// The leg's queue is FIFO across turn boundaries. A barge-in that cuts a new
// turn also reports the older turn's tail still queued ahead of it.
func TestABargeInMarksThePreviousTurnsTail(t *testing.T) {
	h, transcripts, callID := heardMarkCall(t, claimsFlow)
	h.leg.manual()
	const first = "the long answer already playing"
	const second = "the answer queued behind it"

	h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	h.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, ItemID: "turn-1-line", Audio: pcmTone(2000)}
	h.leg.awaitQueued(t, 100)
	h.leg.play(10) // 200 ms of turn 1; 1800 ms remains ahead of turn 2.
	h.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, ItemID: "turn-1-line", Text: first, IsFinal: true}
	h.awaitBotRow(t, transcripts, callID, first)
	h.model.events <- provider.Event{Type: provider.EventTypeResponseDone}

	h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	h.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, ItemID: "turn-2-line", Audio: pcmTone(200)}
	h.leg.awaitQueued(t, 100)
	h.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, ItemID: "turn-2-line", Text: second, IsFinal: true}
	h.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted}
	h.model.events <- provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech}

	line := awaitBotHeard(t, transcripts, callID, first, "PARTIAL")
	if line.Content["playedMs"] != int32(200) {
		t.Errorf("the previous turn's playedMs = %v, want 200", line.Content["playedMs"])
	}
	line = awaitBotHeard(t, transcripts, callID, second, "NONE")
	if _, ok := line.Content["playedMs"]; ok {
		t.Errorf("the queued new turn reads %v, want no playedMs", line.Content)
	}
}

// A silent ending's seal uses the same flush as a mute. Its result is a
// transcript mark too, not a line left looking as though no cut was recorded.
func TestASealFlushMarksWhatWasHeard(t *testing.T) {
	for name, seal := range map[string]func(*Session){
		"after the arming turn":         func(s *Session) { s.sealAfter(0) },
		"after the closing line's turn": func(s *Session) { s.sealAfterClosingLine(0) },
	} {
		t.Run(name, func(t *testing.T) {
			h, transcripts, callID := heardMarkCall(t, claimsFlow)
			h.leg.manual()
			const words = "the line the ending cut short"

			h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
			h.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, ItemID: "sealed-line", Audio: pcmTone(200)}
			h.leg.awaitQueued(t, 10)
			h.leg.play(3)
			h.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, ItemID: "sealed-line", Text: words, IsFinal: true}
			h.awaitBotRow(t, transcripts, callID, words)

			seal(h.session)
			line := awaitBotHeard(t, transcripts, callID, words, "PARTIAL")
			if line.Content["playedMs"] != int32(60) {
				t.Errorf("sealed line playedMs = %v, want 60", line.Content["playedMs"])
			}
		})
	}
}

// Two final lines of one turn are two transcript lines for playback too: a
// cut partway through the first marks it PARTIAL and the second NONE, whether
// the second final was already stored or lands only after the cut.
func TestTwoFinalsOfOneTurnAreMarkedPerLine(t *testing.T) {
	for _, tc := range []struct {
		name             string
		secondFinalEarly bool
	}{
		{"both finals stored before the cut", true},
		{"the second final lands after the cut", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, transcripts, callID := heardMarkCall(t, claimsFlow)
			h.leg.manual()
			const first = "the first final of the turn"
			const second = "the second final of the turn"

			h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
			h.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, ItemID: "line-1", Audio: pcmTone(400)}
			h.leg.awaitQueued(t, 20)
			h.leg.play(10) // the cut falls 200 ms into the first line.
			h.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, ItemID: "line-1", Text: first, IsFinal: true}
			h.awaitBotRow(t, transcripts, callID, first)
			h.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, ItemID: "line-2", Audio: pcmTone(400)}
			h.leg.awaitQueued(t, 30)
			if tc.secondFinalEarly {
				h.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, ItemID: "line-2", Text: second, IsFinal: true}
				h.awaitBotRow(t, transcripts, callID, second)
			}

			h.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted}
			h.model.events <- provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech}
			if !tc.secondFinalEarly {
				h.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, ItemID: "line-2", Text: second, IsFinal: true}
			}

			line := awaitBotHeard(t, transcripts, callID, first, "PARTIAL")
			if line.Content["playedMs"] != int32(200) {
				t.Errorf("the first final's playedMs = %v, want 200", line.Content["playedMs"])
			}
			line = awaitBotHeard(t, transcripts, callID, second, "NONE")
			if _, ok := line.Content["playedMs"]; ok {
				t.Errorf("the second final reads %v, want no playedMs", line.Content)
			}
		})
	}
}

// MuteTurn is called by the orchestrator's drive loop, the same goroutine
// that drains the session's event stream. It must report playback to the
// listener, not emit into that stream: with the stream full, an emit is the
// drive loop waiting on itself.
func TestMuteTurnDoesNotEmitIntoTheDriveLoopsEventStream(t *testing.T) {
	session, _, model := startBridge(t, provider.QwenProfile())
	awaitBridgeEvent(t, session, EventTypeReady)
	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: pcmTone(200)}
	waitFor(t, "the muted turn to have queued audio", func() bool {
		session.mu.Lock()
		defer session.mu.Unlock()
		return session.turnSeq == 1 && session.framesQueued > 0
	})

	for len(session.events) < cap(session.events) {
		session.events <- Event{Type: EventTypeNoInput}
	}
	done := make(chan playbackFlush, 1)
	go func() { done <- session.MuteTurn(1, "test") }()
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("MuteTurn blocked on the event stream it is called from")
	}
	for len(session.events) > 0 {
		<-session.events
	}
}

// A keypress cut is reported before the provider is asked to cancel: the
// confirmation can be handled while Interrupt is still in flight, and it must
// not become a second replacement for the turn.
func TestAKeypressCutReportedBeforeInterruptIsNotReplacedByItsConfirmation(t *testing.T) {
	session, leg, model := startBridge(t, provider.QwenProfile())
	leg.manual()
	awaitBridgeEvent(t, session, EventTypeReady)

	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: pcmTone(2000)}
	leg.awaitQueued(t, 31)
	leg.play(30)

	injected := make(chan struct{})
	letInterruptReturn := make(chan struct{})
	model.mu.Lock()
	model.onInterrupt = func() {
		model.events <- provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonDTMF}
		close(injected)
		<-letInterruptReturn
	}
	model.mu.Unlock()

	leg.digits <- "1"
	select {
	case <-injected:
	case <-time.After(2 * time.Second):
		t.Fatal("the keypress never asked the provider to cancel")
	}
	// The confirmation is processed while Interrupt is still blocked. Its end
	// of the turn is what proves it has been handled.
	waitFor(t, "the provider confirmation during Interrupt", func() bool {
		session.mu.Lock()
		defer session.mu.Unlock()
		return session.openTurns == 0
	})
	close(letInterruptReturn)

	deadline := time.After(2 * time.Second)
	for {
		select {
		case event := <-session.Events():
			if event.Type == EventTypeTurnReplaced {
				t.Fatalf("the provider's confirmation became a second replacement: %+v", event)
			}
			if event.Type == EventTypeDigit {
				return
			}
		case <-deadline:
			t.Fatal("the keypress cut never reached the event stream")
		}
	}
}
