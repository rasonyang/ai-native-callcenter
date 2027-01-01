// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/provider"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

//
// A tool call belongs to the response that made it, not to the moment its
// frame arrived. Through the drive loop, the same stored order — TOOL_CALL
// before the caller's late transcript — is a reaction only when that response
// began after the caller's speech did (#587).
//

const transcriptLagCallerWords = "I already told you no."

// transcriptLagDriveCall starts a drive-loop call whose recorder writes through
// a real transcript actor, with record_lead offered as on a campaign call.
func transcriptLagDriveCall(t *testing.T) (*claimsHarness, *fakeTranscripts, uuid.UUID) {
	t.Helper()
	callID := uuid.Must(uuid.NewV7())
	var transcripts *fakeTranscripts
	h := newClaimsHarnessSetup(t, provider.OpenAIProfile(), claimsFlow, "en", "",
		Config{BargeGuard: -1, NoInput: -1}, func(c *claimsHarness) {
			c.recorder, transcripts, _ = recorderWithTranscript(t, callID, time.Now())
			c.actions.recorder = c.recorder
			c.runtime.OfferRecordLead(t.Context())
		})
	return h, transcripts, callID
}

func transcriptLagToolCall() provider.Event {
	return provider.Event{Type: provider.EventTypeToolCall, ToolCallID: "fc_lead",
		ToolName: "record_lead", ToolArgs: `{"intent":"LOW","notes":"the caller declined"}`}
}

// awaitTranscriptLagRows waits for the tool row and the caller row in receipt
// order, then returns the transcript as it stands.
func awaitTranscriptLagRows(t *testing.T, transcripts *fakeTranscripts, callID uuid.UUID) []store.TranscriptLine {
	t.Helper()
	var lines []store.TranscriptLine
	waitFor(t, "the tool and caller rows", func() bool {
		lines = transcripts.get(callID)
		hasTool, hasCaller := false, false
		for _, line := range lines {
			hasTool = hasTool || line.Kind == store.TranscriptKindToolCall
			hasCaller = hasCaller || line.Speaker == store.SpeakerCustomer && line.Content["text"] == transcriptLagCallerWords
		}
		return hasTool && hasCaller
	})
	return lines
}

func transcriptLagCallerLine(t *testing.T, lines []store.TranscriptLine) store.TranscriptLine {
	t.Helper()
	for _, line := range lines {
		if line.Speaker == store.SpeakerCustomer && line.Content["text"] == transcriptLagCallerWords {
			return line
		}
	}
	t.Fatalf("the caller's row is missing from %+v", lines)
	return store.TranscriptLine{}
}

func TestAToolCallOfAResponseStartedAfterSpeechMarksTheLateTranscript(t *testing.T) {
	h, transcripts, callID := transcriptLagDriveCall(t)

	spokenAt := time.Now().UTC()
	h.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: "u-late"}
	h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	h.model.events <- transcriptLagToolCall()
	h.model.events <- provider.Event{Type: provider.EventTypeInputTranscript,
		ItemID: "u-late", Text: transcriptLagCallerWords, IsFinal: true, StartedAt: spokenAt}

	caller := transcriptLagCallerLine(t, awaitTranscriptLagRows(t, transcripts, callID))
	if caller.Content["isTranscribedLate"] != true {
		t.Errorf("the response began after the speech, but the late transcript is not marked; content = %v",
			caller.Content)
	}
	if caller.SpeechStartMs == nil {
		t.Error("the caller's speaking time did not reach the stored line")
	}
}

func TestAToolCallOfAResponseStartedBeforeSpeechDoesNotMarkTheLateTranscript(t *testing.T) {
	h, transcripts, callID := transcriptLagDriveCall(t)

	h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	waitFor(t, "the response to start", func() bool { return h.session.currentTurn() == 1 })
	h.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: pcmTone(200)}
	spokenAt := time.Now().UTC()
	h.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: "u-late"}
	h.model.events <- transcriptLagToolCall()
	h.model.events <- provider.Event{Type: provider.EventTypeInputTranscript,
		ItemID: "u-late", Text: transcriptLagCallerWords, IsFinal: true, StartedAt: spokenAt}

	caller := transcriptLagCallerLine(t, awaitTranscriptLagRows(t, transcripts, callID))
	if caller.Content["isTranscribedLate"] != nil {
		t.Errorf("the response began before the speech, but the late transcript is marked; content = %v",
			caller.Content)
	}
	if caller.SpeechStartMs == nil {
		t.Error("the caller's speaking time did not reach the stored line")
	}
}

// A final output transcript can arrive after the next response has begun.
// It still belongs to the response whose audio item it names, so its production
// start is that response's start — not the next response's — when the actor
// decides whether the caller's late transcript was answered before it was said.
func TestALateBotFinalKeepsItsOwnResponseStart(t *testing.T) {
	h, transcripts, callID := transcriptLagDriveCall(t)
	const botWords = "the answer already underway"

	h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	waitFor(t, "the first response to start", func() bool { return h.session.currentTurn() == 1 })
	h.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, ItemID: "first-item", Audio: pcmTone(200)}
	spokenAt := time.Now().UTC()
	h.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: "u-late"}
	h.model.events <- provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech}
	h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	waitFor(t, "the second response to start", func() bool { return h.session.currentTurn() == 2 })
	h.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript,
		ItemID: "first-item", Text: botWords, IsFinal: true}
	h.model.events <- provider.Event{Type: provider.EventTypeInputTranscript,
		ItemID: "u-late", Text: transcriptLagCallerWords, IsFinal: true, StartedAt: spokenAt}

	var lines []store.TranscriptLine
	waitFor(t, "the first turn's bot row and the caller row", func() bool {
		lines = transcripts.get(callID)
		hasBot, hasCaller := false, false
		for _, line := range lines {
			hasBot = hasBot || line.Speaker == store.SpeakerBot && line.Content["text"] == botWords
			hasCaller = hasCaller || line.Speaker == store.SpeakerCustomer && line.Content["text"] == transcriptLagCallerWords
		}
		return hasBot && hasCaller
	})
	var bot store.TranscriptLine
	for _, line := range lines {
		if line.Speaker == store.SpeakerBot && line.Content["text"] == botWords {
			bot = line
		}
	}
	if bot.Content["turn"] != 1 {
		t.Errorf("the late bot final's turn = %v, want 1", bot.Content["turn"])
	}
	caller := transcriptLagCallerLine(t, lines)
	if caller.Content["isTranscribedLate"] != nil {
		t.Errorf("the cut response began before the speech, but the late transcript is marked; content = %v",
			caller.Content)
	}
}

// The recorder's own path carries the two times into the actor's judgement:
// the caller's speech time becomes speechStartMs, and the response start —
// not the tool frame's arrival — decides whether the same receipt order is
// late.
func TestTheRecorderCarriesSpeechAndResponseStartsIntoTheTranscript(t *testing.T) {
	for name, responseAfterSpeech := range map[string]bool{
		"the response started after the speech":  true,
		"the response started before the speech": false,
	} {
		t.Run(name, func(t *testing.T) {
			callID := uuid.Must(uuid.NewV7())
			answeredAt := time.Now().Add(-10 * time.Second)
			recorder, transcripts, flush := recorderWithTranscript(t, callID, answeredAt)
			spokenAt := answeredAt.Add(2 * time.Second)
			responseStartedAt := spokenAt.Add(-time.Second)
			if responseAfterSpeech {
				responseStartedAt = spokenAt.Add(time.Second)
			}

			recorder.toolCallAt("record_lead", `{"intent":"LOW"}`, responseStartedAt)
			recorder.sayAt(store.SpeakerCustomer, transcriptLagCallerWords, spokenAt, time.Time{})
			flush()

			lines := transcripts.get(callID)
			if len(lines) != 2 {
				t.Fatalf("stored %d lines, want 2", len(lines))
			}
			caller := lines[1]
			if caller.SpeechStartMs == nil || *caller.SpeechStartMs != 2000 {
				t.Errorf("speechStartMs = %v, want 2000", caller.SpeechStartMs)
			}
			marked := caller.Content["isTranscribedLate"] == true
			if marked != responseAfterSpeech {
				t.Errorf("isTranscribedLate = %v, want %v; content = %v", marked, responseAfterSpeech, caller.Content)
			}
		})
	}
}
