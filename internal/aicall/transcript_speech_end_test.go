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
// The times here are fixed in the past rather than produced by sleeping: what
// the actor compares is the times the events carry, so a test that waits for
// the scheduler measures the machine instead of the rule. The response's start
// is also the session's own start, so these tests fail when the session stamps
// the moment it handles the event instead of the time the event reports.
//

// at returns a time offset from a base a minute in the past, so every stamp is
// before "now" however slow the machine is.
func at(base time.Time, offset time.Duration) time.Time { return base.Add(offset) }

func TestAResponseStartedDuringSpeechDoesNotMarkTheLateTranscript(t *testing.T) {
	h, transcripts, callID := transcriptLagDriveCall(t)

	base := time.Now().UTC().Add(-time.Minute)
	spokenAt := base
	spokenUntil := at(base, 200*time.Millisecond)

	h.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: "u-1"}
	// The response that answers an earlier sentence, created while the caller
	// is still speaking this one.
	h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted,
		StartedAt: at(base, 80*time.Millisecond)}
	h.model.events <- transcriptLagToolCall()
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

	base := time.Now().UTC().Add(-time.Minute)
	h.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: "u-1"}
	h.model.events <- provider.Event{Type: provider.EventTypeSpeechStopped, ItemID: "u-1"}
	// The response to those words, created after the caller finished.
	h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted,
		StartedAt: at(base, 300*time.Millisecond)}
	h.model.events <- transcriptLagToolCall()
	h.model.events <- provider.Event{Type: provider.EventTypeInputTranscript,
		ItemID: "u-1", Text: transcriptLagCallerWords, IsFinal: true,
		StartedAt: base, EndedAt: at(base, 200*time.Millisecond)}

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

	base := time.Now().UTC().Add(-time.Minute)
	h.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: "u-1"}
	h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted,
		StartedAt: at(base, 80*time.Millisecond)}
	h.model.events <- transcriptLagToolCall()
	h.model.events <- provider.Event{Type: provider.EventTypeInputTranscript,
		ItemID: "u-1", Text: transcriptLagCallerWords, IsFinal: true, StartedAt: base}

	caller := transcriptLagCallerLine(t, awaitTranscriptLagRows(t, transcripts, callID))
	if caller.Content["isTranscribedLate"] != true {
		t.Errorf("no speech end was reported, so the start decides and the line is marked; content = %v",
			caller.Content)
	}
}
