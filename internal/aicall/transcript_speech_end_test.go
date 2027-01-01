// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

//
// The end of the caller's speech, not its start, decides whether a reaction
// can be an answer to it (#1060). A response that began between the caller's
// first and last word answers something else, however late the transcript of
// those words arrives. Where the engine reports no end, the start still
// decides, as it did for #587.
//

func TestAResponseStartedDuringSpeechDoesNotMarkTheLateTranscript(t *testing.T) {
	h, transcripts, callID := transcriptLagDriveCall(t)

	spokenAt := time.Now().UTC()
	h.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: "u-1"}
	time.Sleep(80 * time.Millisecond)
	// The response that answers an earlier sentence, created while the caller
	// is still speaking this one.
	h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	h.model.events <- transcriptLagToolCall()
	time.Sleep(80 * time.Millisecond)
	spokenUntil := time.Now().UTC()
	h.model.events <- provider.Event{Type: provider.EventTypeSpeechStopped, ItemID: "u-1"}
	h.model.events <- provider.Event{Type: provider.EventTypeInputTranscript,
		ItemID: "u-1", Text: transcriptLagCallerWords, IsFinal: true,
		StartedAt: spokenAt, EndedAt: spokenUntil}

	caller := transcriptLagCallerLine(t, awaitTranscriptLagRows(t, transcripts, callID))
	if caller.Content["isTranscribedLate"] != nil {
		t.Errorf("the response began while the caller was speaking, so the late transcript is marked; content = %v",
			caller.Content)
	}
	if caller.SpeechStartMs == nil {
		t.Error("the caller's speaking time did not reach the stored line")
	}
}

func TestAResponseStartedAfterSpeechEndMarksTheLateTranscript(t *testing.T) {
	h, transcripts, callID := transcriptLagDriveCall(t)

	spokenAt := time.Now().UTC()
	h.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: "u-1"}
	time.Sleep(40 * time.Millisecond)
	spokenUntil := time.Now().UTC()
	h.model.events <- provider.Event{Type: provider.EventTypeSpeechStopped, ItemID: "u-1"}
	time.Sleep(40 * time.Millisecond)
	// The response to those words, created after the caller finished.
	h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	h.model.events <- transcriptLagToolCall()
	h.model.events <- provider.Event{Type: provider.EventTypeInputTranscript,
		ItemID: "u-1", Text: transcriptLagCallerWords, IsFinal: true,
		StartedAt: spokenAt, EndedAt: spokenUntil}

	caller := transcriptLagCallerLine(t, awaitTranscriptLagRows(t, transcripts, callID))
	if caller.Content["isTranscribedLate"] != true {
		t.Errorf("the response began after the caller finished, but the late transcript is not marked; content = %v",
			caller.Content)
	}
}

// A doubao call, and a Gemini transcript that beats ACTIVITY_END, carry no end.
// The start then decides, exactly as before #1060.
func TestWithoutASpeechEndTheStartStillDecides(t *testing.T) {
	h, transcripts, callID := transcriptLagDriveCall(t)

	spokenAt := time.Now().UTC()
	h.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: "u-1"}
	time.Sleep(80 * time.Millisecond)
	h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	h.model.events <- transcriptLagToolCall()
	h.model.events <- provider.Event{Type: provider.EventTypeInputTranscript,
		ItemID: "u-1", Text: transcriptLagCallerWords, IsFinal: true, StartedAt: spokenAt}

	caller := transcriptLagCallerLine(t, awaitTranscriptLagRows(t, transcripts, callID))
	if caller.Content["isTranscribedLate"] != true {
		t.Errorf("no speech end was reported, so the start decides and the line is marked; content = %v",
			caller.Content)
	}
}
