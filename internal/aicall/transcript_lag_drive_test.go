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
			recorder.sayAt(store.SpeakerCustomer, transcriptLagCallerWords, spokenAt)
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
