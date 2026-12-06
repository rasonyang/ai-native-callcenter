// SPDX-License-Identifier: Apache-2.0

package provider

import "testing"

// #797: the end of a line's turn that called a tool and said nothing is
// reported with IsLineAskedAgain when the client has already asked for the line
// again, so the consumer does not ask on top of it. The request is made before
// the turn's end is reported, so the flag is the consumer's only way to know.

// endLineTurnWithACall has the fake create a line's turn that calls tool and
// says nothing, ends it, and returns the event that reports its end.
func endLineTurnWithACall(t *testing.T, f *fakeProvider, session *Realtime, tool, callID string) Event {
	t.Helper()
	f.send(map[string]any{"type": "response.created"})
	awaitEvent(t, session, EventTypeResponseStarted)
	itemID := "item_" + callID
	f.send(map[string]any{"type": "response.output_item.added",
		"item": map[string]any{"id": itemID, "type": "function_call", "call_id": callID}})
	f.send(map[string]any{"type": "response.function_call_arguments.done",
		"item_id": itemID, "call_id": callID, "name": tool, "arguments": `{}`})
	f.send(map[string]any{"type": "response.done", "response": map[string]any{
		"status": statusCompleted,
		"output": []any{map[string]any{"id": itemID, "type": "function_call", "call_id": callID}},
	}})
	for {
		event := nextEvent(t, session)
		if event.Type == EventTypeResponseDone || event.Type == EventTypeInterrupted {
			return event
		}
	}
}

func TestTheEndOfALineTurnSaysWhetherTheLineWasAskedAgain(t *testing.T) {
	t.Run("asked again", func(t *testing.T) {
		f, session, _ := startLineCall(t, QwenProfile(), "en")
		if err := session.SpeakText(phaseLine, false); err != nil {
			t.Fatal(err)
		}
		f.awaitMessages("response.create", 2)
		done := endLineTurnWithACall(t, f, session, "hangup", "fc_1")
		if done.Type != EventTypeResponseDone || !done.IsLineAskedAgain {
			t.Errorf("end = %+v, want a RESPONSE_DONE flagged as the line asked again", done)
		}
		f.awaitMessages("response.create", 3)
		// The turn that answers the second ask is reported as such, and its own
		// end, heard, is not flagged.
		awaitAgainDirectionNamed(t, session)
		f.send(map[string]any{"type": "response.created"})
		if started := awaitEvent(t, session, EventTypeResponseStarted); !started.IsSpokenLine || !started.IsLineAskedAgain {
			t.Errorf("the second turn is %+v", started)
		}
		f.send(map[string]any{"type": "response.audio.delta", "delta": "AAAA"})
		awaitEvent(t, session, EventTypeAudioDelta)
		f.send(map[string]any{"type": "response.done", "response": map[string]any{"status": statusCompleted}})
		if end := awaitEvent(t, session, EventTypeResponseDone); end.IsLineAskedAgain {
			t.Error("the end of the line asked again, heard, is flagged")
		}
	})
	t.Run("a heard turn", func(t *testing.T) {
		f, session, _ := startLineCall(t, QwenProfile(), "en")
		if err := session.SpeakText(phaseLine, false); err != nil {
			t.Fatal(err)
		}
		f.awaitMessages("response.create", 2)
		f.send(map[string]any{"type": "response.created"})
		awaitEvent(t, session, EventTypeResponseStarted)
		f.send(map[string]any{"type": "response.audio.delta", "delta": "AAAA"})
		awaitEvent(t, session, EventTypeAudioDelta)
		f.send(map[string]any{"type": "response.done", "response": map[string]any{"status": statusCompleted}})
		if end := awaitEvent(t, session, EventTypeResponseDone); end.IsLineAskedAgain {
			t.Error("a heard turn's end is flagged")
		}
	})
	t.Run("a cut turn", func(t *testing.T) {
		f, session, _ := startLineCall(t, QwenProfile(), "en")
		if err := session.SpeakText(phaseLine, false); err != nil {
			t.Fatal(err)
		}
		f.awaitMessages("response.create", 2)
		f.send(map[string]any{"type": "response.created"})
		awaitEvent(t, session, EventTypeResponseStarted)
		f.send(map[string]any{"type": "response.done", "response": map[string]any{"status": statusCancelled}})
		for {
			event := nextEvent(t, session)
			if event.Type == EventTypeResponseDone && event.IsLineAskedAgain {
				t.Fatal("a cut turn's end is flagged")
			}
			if event.Type == EventTypeInterrupted {
				break
			}
		}
	})
	t.Run("a second ask given up", func(t *testing.T) {
		f, session, _ := startLineCall(t, QwenProfile(), "en")
		if err := session.SpeakText(phaseLine, false); err != nil {
			t.Fatal(err)
		}
		f.awaitMessages("response.create", 2)
		if done := endLineTurnWithACall(t, f, session, "hangup", "fc_1"); !done.IsLineAskedAgain {
			t.Fatal("the first end is not flagged")
		}
		f.awaitMessages("response.create", 3)
		awaitAgainDirectionNamed(t, session)
		done := endLineTurnWithACall(t, f, session, "hangup", "fc_2")
		if done.Type != EventTypeResponseDone || done.IsLineAskedAgain {
			t.Errorf("end = %+v, want a RESPONSE_DONE not flagged: nothing is asked for a third time", done)
		}
	})
}
