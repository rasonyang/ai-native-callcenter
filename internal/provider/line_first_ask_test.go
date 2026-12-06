// SPDX-License-Identifier: Apache-2.0

package provider

import (
	"sync"
	"testing"
)

// #797: on a profile with NeedsDirectedLineInConversation (qwen) a line that
// does not end the call is put in the conversation as a caller message on its
// first ask too, ahead of the request carrying it as the override, and the item
// is taken out when the line's turn ends (W-Q1, W-Q10). A closing line keeps
// its item. A line asked while a tool call is waiting for its output (the wait
// line, #286) keeps the override alone.

// startUnansweredQwenCall starts a qwen call, plays its opening out and leaves
// every later request unanswered unless created names it by number. The
// short bound makes an unanswered request expire within the test.
func startUnansweredQwenCall(t *testing.T, created ...int) (*fakeProvider, *Realtime) {
	t.Helper()
	var mu sync.Mutex
	var requests int
	f := newFakeProvider(t, func(f *fakeProvider, message map[string]any) {
		announceItems(f, message)
		if message["type"] != "response.create" {
			return
		}
		mu.Lock()
		requests++
		n := requests
		mu.Unlock()
		for _, number := range append([]int{1}, created...) {
			if n == number {
				f.send(map[string]any{"type": "response.created"})
			}
		}
	})
	session := testSession(t, f, QwenProfile())
	session.responseCreatedDeadline = unansweredDeadline
	if err := session.Start(t.Context(), qwenConfig()); err != nil {
		t.Fatalf("start: %v", err)
	}
	awaitEvent(t, session, EventTypeSessionReady)
	f.awaitMessage("response.create")
	awaitEvent(t, session, EventTypeResponseStarted)
	f.send(map[string]any{"type": "response.done",
		"response": map[string]any{"status": "completed"}})
	awaitEvent(t, session, EventTypeResponseDone)
	f.awaitMessages("conversation.item.create", 1)
	return f, session
}

func deletedItemIDs(f *fakeProvider) []string {
	var ids []string
	for _, message := range f.messagesOfType("conversation.item.delete") {
		ids = append(ids, message["item_id"].(string))
	}
	return ids
}

func assertDeleted(t *testing.T, f *fakeProvider, want ...string) {
	t.Helper()
	deletes := f.awaitMessages("conversation.item.delete", len(want))
	for i, message := range deletes {
		if message["item_id"] != want[i] {
			t.Errorf("deleted %v, want %v", deletedItemIDs(f), want)
			return
		}
	}
}

func TestAFirstAskLineIsPutInTheConversationAndTakenOutWhenItsTurnEnds(t *testing.T) {
	f, session := startQwenCall(t)

	if err := session.SpeakText("您的网速已升级到500兆。", false); err != nil {
		t.Fatalf("speak: %v", err)
	}
	requests := f.awaitMessages("response.create", 2)
	items := f.awaitMessages("conversation.item.create", 2)
	assertLineIsAlsoInTheConversation(t, f, items, requests, "您的网速已升级到500兆。")

	awaitAgainItemNamed(t, session)
	createAndEndTurn(t, f, session)
	assertDeleted(t, f, "user_2")

	// The next line is asked the same way and takes out its own item only.
	if err := session.SpeakText("还有什么可以帮您？", false); err != nil {
		t.Fatalf("speak again: %v", err)
	}
	f.awaitMessages("response.create", 3)
	f.awaitMessages("conversation.item.create", 3)
	awaitAgainItemNamed(t, session)
	createAndEndTurn(t, f, session)
	assertDeleted(t, f, "user_2", "user_3")
}

func TestAClosingLineKeepsItsItemAfterItsTurn(t *testing.T) {
	f, session := startQwenCall(t)
	if err := session.SpeakText("感谢来电，再见。", true); err != nil {
		t.Fatalf("speak: %v", err)
	}
	f.awaitMessages("response.create", 2)
	f.awaitMessages("conversation.item.create", 2)
	createAndEndTurn(t, f, session)
	f.awaitMessages("conversation.item.delete", 0)
}

func TestOnlyAProfileThatNeedsItPutsAFirstAskLineInTheConversation(t *testing.T) {
	f, session, _ := startLineCall(t, OpenAIProfile(), "en")
	if err := session.SpeakText("Your speed is now 500 megabits.", false); err != nil {
		t.Fatalf("speak: %v", err)
	}
	f.awaitMessages("response.create", 2)
	f.awaitMessages("conversation.item.create", 0)
}

func TestAWaitLineKeepsTheOverrideAloneWhileACallIsUnanswered(t *testing.T) {
	f, session := startQwenCall(t)

	f.send(map[string]any{"type": "response.created"})
	awaitEvent(t, session, EventTypeResponseStarted)
	f.send(map[string]any{"type": "response.output_item.added",
		"item": map[string]any{"id": "item_c1", "type": "function_call", "call_id": "c1"}})
	f.send(map[string]any{"type": "response.function_call_arguments.done",
		"item_id": "item_c1", "call_id": "c1", "name": "lookup", "arguments": `{}`})
	awaitEvent(t, session, EventTypeToolCall)
	f.send(map[string]any{"type": "response.done", "response": map[string]any{
		"status": statusCompleted,
		"output": []any{map[string]any{"id": "item_c1", "type": "function_call", "call_id": "c1"}},
	}})
	awaitEvent(t, session, EventTypeResponseDone)

	if err := session.SpeakText("请稍等，我查一下。", false); err != nil {
		t.Fatalf("speak: %v", err)
	}
	f.awaitMessages("response.create", 2)
	f.awaitMessages("conversation.item.create", 1)
	createAndEndTurn(t, f, session)
	f.awaitMessages("conversation.item.delete", 0)

	// Once the call is answered, a line is a first-ask line again.
	session.mu.Lock()
	session.mu.Unlock()
	if err := session.sendToolOutput("c1", `{"ok":1}`); err != nil {
		t.Fatalf("send output: %v", err)
	}
	if err := session.SpeakText("查到了，您的网速已升级。", false); err != nil {
		t.Fatalf("speak: %v", err)
	}
	f.awaitMessages("response.create", 3)
	f.awaitMessages("conversation.item.create", 3)
}

func TestALineSupersededWhileItRunsTakesItsItemOutAndNeverAsksForTheWaitingOne(t *testing.T) {
	f, session := startQwenCall(t)

	if err := session.SpeakText("第一句。", false); err != nil {
		t.Fatalf("speak: %v", err)
	}
	f.awaitMessages("response.create", 2)
	awaitAgainItemNamed(t, session)
	f.send(map[string]any{"type": "response.created"})
	awaitEvent(t, session, EventTypeResponseStarted)

	// Two newer lines while the first runs: only the last is asked for, and
	// the one dropped never got an item.
	if err := session.SpeakText("第二句。", false); err != nil {
		t.Fatalf("speak: %v", err)
	}
	if err := session.SpeakText("第三句。", false); err != nil {
		t.Fatalf("speak: %v", err)
	}
	f.awaitMessages("conversation.item.create", 2)
	f.send(map[string]any{"type": "response.done", "response": map[string]any{"status": statusCancelled}})
	awaitEvent(t, session, EventTypeInterrupted)

	requests := f.awaitMessages("response.create", 3)
	items := f.awaitMessages("conversation.item.create", 3)
	if got := textOf(t, items[2]); got != nested(t, requests[2], "response", "instructions") {
		t.Errorf("the third line's item carries %q", got)
	}
	assertDeleted(t, f, "user_2")
	awaitAgainItemNamed(t, session)
	createAndEndTurn(t, f, session)
	assertDeleted(t, f, "user_2", "user_3")
}

func TestARetriedFirstAskLineNeverGetsASecondItem(t *testing.T) {
	f, session := startUnansweredQwenCall(t, 3)

	if err := session.SpeakText("您的网速已升级。", false); err != nil {
		t.Fatalf("speak: %v", err)
	}
	f.awaitMessages("response.create", 3)
	f.awaitMessages("conversation.item.create", 2)
	awaitAgainItemNamed(t, session)
	endTurn(t, f, session)
	assertDeleted(t, f, "user_2")
}

func TestALineThatSupersedesAnExpiredOneTakesTheExpiredOnesItemOut(t *testing.T) {
	f, session := startUnansweredQwenCall(t, 3)

	if err := session.SpeakText("第一句。", false); err != nil {
		t.Fatalf("speak: %v", err)
	}
	f.awaitMessage("response.create")
	f.awaitMessages("conversation.item.create", 2)
	awaitAgainItemNamed(t, session)
	// Asked for while the first is on its way: waits, then goes out when the
	// first request expires, in its place.
	if err := session.SpeakText("第二句。", true); err != nil {
		t.Fatalf("speak: %v", err)
	}
	f.awaitMessages("response.create", 3)
	f.awaitMessages("conversation.item.create", 3)
	assertDeleted(t, f, "user_2")
}

func TestAFirstAskLineNeverCreatedTwiceLeavesNoItemBehind(t *testing.T) {
	f, session := startUnansweredQwenCall(t)

	if err := session.SpeakText("您的网速已升级。", false); err != nil {
		t.Fatalf("speak: %v", err)
	}
	f.awaitMessages("response.create", 3)
	f.awaitMessages("conversation.item.create", 2)
	assertDeleted(t, f, "user_2")
}

// createAndEndTurn has the fake create the response the client asked for, then
// end it.
func createAndEndTurn(t *testing.T, f *fakeProvider, session *Realtime) {
	t.Helper()
	f.send(map[string]any{"type": "response.created"})
	endTurn(t, f, session)
}
