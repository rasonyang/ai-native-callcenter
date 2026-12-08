// SPDX-License-Identifier: Apache-2.0

package provider

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// #798: qwen refuses a response on a conversation with no caller message
// ("Cannot create response: conversation has no messages or no user message").
// After the opening's direction has been taken out (W-Q11) and a callee who
// never spoke, the conversation holds none, so a mid-call line asked for with
// the override alone was refused and the call went silent. The line's
// direction now goes in as a caller message for that one turn, and is taken
// out when the turn ends. A refused or expired request is reported.

const noUserMessage = "Cannot create response: conversation has no messages or no user message."

// startSilentCalleeCall starts a qwen call with an opening line, plays the
// opening out and waits until its direction has been taken out of the
// conversation: the callee has said nothing, so no caller message is left.
func startSilentCalleeCall(t *testing.T, onRequest func(f *fakeProvider, n int)) (*fakeProvider, *Realtime) {
	t.Helper()
	f := newFakeProvider(t, func(f *fakeProvider, message map[string]any) {
		announceItems(f, message)
		if message["type"] == "response.create" && onRequest != nil {
			onRequest(f, len(f.messagesOfType("response.create")))
		}
	})
	session := testSession(t, f, QwenProfile())
	cfg := qwenConfig()
	cfg.OpeningText = "您好，我是测试助手，请问您方便吗？"
	if err := session.Start(t.Context(), cfg); err != nil {
		t.Fatalf("start: %v", err)
	}
	awaitEvent(t, session, EventTypeSessionReady)
	awaitDirectionNamed(t, session)
	finishTheOpeningTurn(t, f, session)
	f.awaitMessages("conversation.item.delete", 1)
	return f, session
}

// awaitAgainItemNamed waits until the client has learned the provider's name
// for the direction it put in the conversation for a line.
func awaitAgainItemNamed(t *testing.T, session *Realtime) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		session.mu.Lock()
		isNamed := session.againItemID != ""
		session.mu.Unlock()
		if isNamed {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the client never learned the id of the line's direction")
}

func TestALineOnAConversationWithNoCallerMessageCarriesItsDirectionAndTakesItOut(t *testing.T) {
	f, session := startSilentCalleeCall(t, nil)

	if err := session.SpeakText("请问您还在线吗？", false); err != nil {
		t.Fatalf("speak: %v", err)
	}
	requests := f.awaitMessages("response.create", 2)
	items := f.messagesOfType("conversation.item.create")
	if len(items) != 2 {
		t.Fatalf("the client sent %d items, want the opening's and the line's", len(items))
	}
	assertLineIsAlsoInTheConversation(t, f, items, requests, "请问您还在线吗？")

	awaitAgainItemNamed(t, session)
	f.send(map[string]any{"type": "response.created"})
	awaitEvent(t, session, EventTypeResponseStarted)
	f.send(map[string]any{"type": "response.done", "response": map[string]any{"status": "completed"}})
	awaitEvent(t, session, EventTypeResponseDone)

	deletes := f.awaitMessages("conversation.item.delete", 2)
	if id := deletes[1]["item_id"]; id != "user_2" {
		t.Errorf("the line's direction was taken out as %v, want user_2", id)
	}

	// The conversation is empty of caller messages again: the next line
	// carries its direction the same way.
	if err := session.SpeakText("您好，请问还有什么可以帮您？", false); err != nil {
		t.Fatalf("speak again: %v", err)
	}
	f.awaitMessages("response.create", 3)
	f.awaitMessages("conversation.item.create", 3)
}

// #733: the opening's response is one tool call and nothing else. The
// application does not run the call: it answers it without asking for a turn
// (the answer would bring a turn of the model's own ahead of the opening), and
// then asks for the opening as a line. The answer asks for nothing, and the
// line, on a conversation that holds no caller message, carries its direction
// there, so qwen takes the request.
func TestAToolOnlyOpeningAnsweredQuietlyIsThenSaidAsALineWithItsDirection(t *testing.T) {
	const opening = "您好，我是测试助手，请问您方便吗？"
	f := newFakeProvider(t, announceItems)
	session := testSession(t, f, QwenProfile())
	cfg := qwenConfig()
	cfg.OpeningText = opening
	cfg.Tools = append(cfg.Tools, ToolSpec{Name: "record_lead", Description: "Record the lead.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"intent":{"type":"string"}}}`)})
	if err := session.Start(t.Context(), cfg); err != nil {
		t.Fatalf("start: %v", err)
	}
	awaitEvent(t, session, EventTypeSessionReady)
	awaitDirectionNamed(t, session)
	f.awaitMessages("response.create", 1)
	f.send(map[string]any{"type": "response.created"})
	awaitEvent(t, session, EventTypeResponseStarted)
	const callID, itemID = "call_1", "item_call_1"
	f.send(map[string]any{"type": "response.output_item.added",
		"item": map[string]any{"id": itemID, "type": "function_call", "call_id": callID}})
	f.send(map[string]any{"type": "response.function_call_arguments.done",
		"item_id": itemID, "call_id": callID, "name": "record_lead", "arguments": `{"intent":"NONE"}`})
	f.send(map[string]any{"type": "response.done", "response": map[string]any{"status": statusCompleted,
		"output": []any{map[string]any{"id": itemID, "type": "function_call", "call_id": callID}}}})
	if call := awaitEvent(t, session, EventTypeToolCall); call.ToolCallID != callID {
		t.Fatalf("the opening's call was handed out as %q, want %q", call.ToolCallID, callID)
	}
	awaitEvent(t, session, EventTypeResponseDone)
	// The opening's direction is taken out as its turn ends: the conversation
	// holds no caller message.
	f.awaitMessages("conversation.item.delete", 1)

	if err := session.SendToolResultQuietly(callID, `{"ok":"0","error":"not carried out"}`); err != nil {
		t.Fatalf("send quietly: %v", err)
	}
	awaitOutputs(t, f, 1)
	f.awaitMessages("response.create", 1)

	if err := session.SpeakText(opening, false); err != nil {
		t.Fatalf("speak: %v", err)
	}
	requests := f.awaitMessages("response.create", 2)
	items := f.messagesOfType("conversation.item.create")
	if len(items) != 3 {
		t.Fatalf("the client sent %d items, want the opening's direction, the call's answer and the line's direction",
			len(items))
	}
	assertLineIsAlsoInTheConversation(t, f, items, requests, opening)
}

func TestALineAfterTheCalleeSpokeIsPutInTheConversationForItsTurnOnly(t *testing.T) {
	f, session := startSilentCalleeCall(t, nil)
	f.send(map[string]any{"type": "conversation.item.created", "item": map[string]any{
		"id": "caller_1", "type": "message", "role": "user",
		"content": []any{map[string]any{"type": "input_audio"}}}})
	// The client names the item from its read loop; give it the frame.
	deadline := time.Now().Add(2 * time.Second)
	for !session.holdsUserItem() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	if err := session.SpeakText("请稍等，我帮您查一下。", false); err != nil {
		t.Fatalf("speak: %v", err)
	}
	f.awaitMessages("response.create", 2)
	if items := f.messagesOfType("conversation.item.create"); len(items) != 2 {
		t.Errorf("the client sent %d items, want the opening's and the line's (#797)", len(items))
	}
}

func TestAnOpenAILineNeverCarriesADirectionItem(t *testing.T) {
	f := newFakeProvider(t, announceItems)
	session := testSession(t, f, OpenAIProfile())
	cfg := basicConfig()
	cfg.OpeningText = "Hello, this is a test call."
	if err := session.Start(t.Context(), cfg); err != nil {
		t.Fatalf("start: %v", err)
	}
	awaitEvent(t, session, EventTypeSessionReady)
	finishTheOpeningTurn(t, f, session)

	if err := session.SpeakText("Are you still there?", false); err != nil {
		t.Fatalf("speak: %v", err)
	}
	f.awaitMessages("response.create", 2)
	f.awaitMessages("conversation.item.create", 0)
}

// The client believed the conversation held a caller message and it did not
// (an item the provider never announced): the refusal is not reported, the
// line is asked once more with its direction in the conversation.
func TestALineRefusedForNoCallerMessageIsAskedOnceMoreWithItsDirection(t *testing.T) {
	f := newFakeProvider(t, func(f *fakeProvider, message map[string]any) {
		acceptSession(f, message)
		// The provider never names the cue, and refuses the line's bare request.
		if message["type"] == "response.create" && len(f.messagesOfType("response.create")) == 2 &&
			len(f.messagesOfType("conversation.item.create")) == 1 {
			f.send(map[string]any{"type": "error", "error": map[string]any{
				"type": "invalid_request_error", "code": "invalid_value", "message": noUserMessage}})
		}
	})
	// A profile that refuses an empty conversation but does not put every
	// line in the conversation, so the refusal is the only way to the item.
	profile := QwenProfile()
	profile.NeedsDirectedLineInConversation = false
	session := testSession(t, f, profile)
	if err := session.Start(t.Context(), qwenConfig()); err != nil {
		t.Fatalf("start: %v", err)
	}
	awaitEvent(t, session, EventTypeSessionReady)
	finishTheOpeningTurn(t, f, session)
	// The client believes the cue is a caller message: it was sent, and a
	// provider that names it would have said so.
	session.noteUserItem("cue")

	if err := session.SpeakText("请问您还在线吗？", false); err != nil {
		t.Fatalf("speak: %v", err)
	}
	requests := f.awaitMessages("response.create", 3)
	items := f.messagesOfType("conversation.item.create")
	if len(items) != 2 {
		t.Fatalf("the client sent %d items, want the cue and the retry's", len(items))
	}
	assertLineIsAlsoInTheConversation(t, f, items, requests, "请问您还在线吗？")
	if session.holdsUserItem() {
		t.Error("the client still believes the conversation holds a caller message")
	}
	for {
		select {
		case event := <-session.Events():
			if event.Type == EventTypeError {
				t.Fatalf("the refusal was reported although the retry answers it: %+v", event)
			}
			continue
		default:
		}
		break
	}
}

func TestARefusedResponseRequestIsReported(t *testing.T) {
	f := newFakeProvider(t, func(f *fakeProvider, message map[string]any) {
		acceptSession(f, message)
		if message["type"] == "response.create" && len(f.messagesOfType("response.create")) == 2 {
			f.send(map[string]any{"type": "error", "error": map[string]any{
				"type": "invalid_request_error", "code": "invalid_value", "message": "the request is not valid"}})
		}
	})
	session := testSession(t, f, OpenAIProfile())
	if err := session.Start(t.Context(), basicConfig()); err != nil {
		t.Fatalf("start: %v", err)
	}
	awaitEvent(t, session, EventTypeSessionReady)
	finishTheOpeningTurn(t, f, session)

	if err := session.SpeakText("Are you still there?", false); err != nil {
		t.Fatalf("speak: %v", err)
	}
	event := awaitEvent(t, session, EventTypeError)
	if event.IsFatal || !event.IsResponseNotMade {
		t.Errorf("error event = %+v, want a recoverable one that says the response was not made", event)
	}
}

// An error that is not the answer to a request in flight says nothing about a
// turn.
func TestAnErrorWithNoRequestInFlightIsNotAResponseNotMade(t *testing.T) {
	f := newFakeProvider(t, acceptSession)
	session := testSession(t, f, OpenAIProfile())
	if err := session.Start(t.Context(), basicConfig()); err != nil {
		t.Fatalf("start: %v", err)
	}
	awaitEvent(t, session, EventTypeSessionReady)
	finishTheOpeningTurn(t, f, session)

	f.send(map[string]any{"type": "error", "error": map[string]any{
		"type": "invalid_request_error", "code": "invalid_value", "message": "something else"}})
	event := awaitEvent(t, session, EventTypeError)
	if event.IsResponseNotMade {
		t.Error("an error with nothing requested was reported as a response not made")
	}
}

// A request the provider never creates, nor its retry, is given up, and the
// consumer is told from the timer's goroutine.
func TestARequestGivenUpIsReported(t *testing.T) {
	f, session, _ := startUnansweredCall(t, OpenAIProfile(), basicConfig(), nil)

	if err := session.SpeakText("Are you still there?", false); err != nil {
		t.Fatalf("speak: %v", err)
	}
	// The request, then its retry, both dropped.
	f.awaitMessages("response.create", 3)
	event := awaitEvent(t, session, EventTypeError)
	if event.IsFatal || !event.IsResponseNotMade || !strings.Contains(event.Text, "never created") {
		t.Errorf("error event = %+v, want a recoverable one that says the response was not made", event)
	}
}
