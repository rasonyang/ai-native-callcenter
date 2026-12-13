// SPDX-License-Identifier: Apache-2.0

package mockprovider_test

import (
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/rasonyang/ai-native-callcenter/internal/media"
	"github.com/rasonyang/ai-native-callcenter/internal/mockprovider"
)

func TestParseVADValidatesTheFile(t *testing.T) {
	for data, ok := range map[string]bool{
		`{"utterances":[{"text":"喂","speakSec":1,"toolName":"t","toolArgs":{"a":1}}]}`: true,
		`{"utterances":[]}`:                   false,
		`{"utterances":[{"text":""}]}`:        false,
		`{"utterances":[{"text":"喂","x":1}]}`: false,
	} {
		if _, err := mockprovider.ParseVAD([]byte(data)); (err == nil) != ok {
			t.Errorf("%s: error %v, want ok %v", data, err, ok)
		}
	}
}

// What the greeting-cut case (#596) needs of a provider that cuts by itself:
// speech cancels the turn being made, the utterance's end earns a reply whose
// tool call comes first and then its scripted transcript, the application's
// cancel of that reply settles it, and the line it then asks for is made.
// Turns come only from speech and requests, never from a timer.
func TestVADModeCutsTheTurnAndAnswersTheUtterance(t *testing.T) {
	vad, err := mockprovider.ParseVAD([]byte(`{"utterances": [
		{"text": "喂？", "speakSec": 1, "toolName": "set_intent", "toolArgs": {"value": "yes"}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	server := mockprovider.New(mockprovider.Config{
		VAD: vad, FirstAudio: 50 * time.Millisecond, TurnAudio: 2 * time.Second,
		TurnEvery: 10 * time.Millisecond, Log: quietLog(),
	})
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()
	conn := uplinkSession(t, ts.URL)
	events := make(chan map[string]any, 1024)
	go func() {
		for {
			var event map[string]any
			if conn.ReadJSON(&event) != nil {
				close(events)
				return
			}
			events <- event
		}
	}()
	next := func(want string) map[string]any {
		t.Helper()
		timeout := time.After(5 * time.Second)
		for {
			select {
			case event, ok := <-events:
				if !ok {
					t.Fatalf("the session closed before %s", want)
				}
				if event["type"] == want {
					return event
				}
			case <-timeout:
				t.Fatalf("no %s", want)
			}
		}
	}
	responseOf := func(event map[string]any) (id, status string) {
		r, _ := event["response"].(map[string]any)
		id, _ = r["id"].(string)
		status, _ = r["status"].(string)
		return id, status
	}
	// An utterance is loud frames, then the 300 ms of silence that end it,
	// sent once the turn it cut has settled.
	frames := func(frame []byte, n int) {
		for range n {
			appendAudio(t, conn, frame)
		}
	}

	next("session.created")
	select {
	case event := <-events:
		t.Fatalf("a turn on a timer: %v", event)
	case <-time.After(100 * time.Millisecond):
	}

	send(t, conn, map[string]any{"type": "response.create", "response": map[string]any{"instructions": "opening"}})
	next("response.output_audio.delta")
	frames(toneFrame(media.LawMu), 3)
	next("input_audio_buffer.speech_started")
	if id, status := responseOf(next("response.done")); id != "resp_1" || status != "cancelled" {
		t.Fatalf("the turn the speech cut ended %s %s, want resp_1 cancelled", id, status)
	}
	frames(media.SilenceFrame(media.LawMu), 15)
	if id, _ := responseOf(next("response.created")); id != "resp_2" {
		t.Fatalf("the reply is %s, want resp_2", id)
	}
	if call := next("response.function_call_arguments.done"); call["name"] != "set_intent" || call["arguments"] != `{"value": "yes"}` {
		t.Fatalf("the reply's call: %v", call)
	}
	if got := next("conversation.item.input_audio_transcription.completed")["transcript"]; got != "喂？" {
		t.Fatalf("transcript %v", got)
	}

	// The application refuses the call, mutes the reply and asks for the
	// opening again, which it sends once the reply is settled.
	send(t, conn, map[string]any{"type": "conversation.item.create", "item": map[string]any{
		"type": "function_call_output", "call_id": "call_resp_2", "output": `{"ok":"0"}`}})
	send(t, conn, map[string]any{"type": "response.cancel"})
	if id, status := responseOf(next("response.done")); id != "resp_2" || status != "cancelled" {
		t.Fatalf("the cancelled reply ended %s %s, want resp_2 cancelled", id, status)
	}
	send(t, conn, map[string]any{"type": "response.create", "response": map[string]any{"instructions": "opening"}})
	if id, _ := responseOf(next("response.created")); id != "resp_3" {
		t.Fatalf("the replay is %s, want resp_3", id)
	}
	next("response.output_audio.delta")

	// An utterance past the end of the file is answered with its last entry.
	frames(toneFrame(media.LawMu), 3)
	if id, status := responseOf(next("response.done")); id != "resp_3" || status != "cancelled" {
		t.Fatalf("the replay the speech cut ended %s %s, want resp_3 cancelled", id, status)
	}
	frames(media.SilenceFrame(media.LawMu), 15)
	if got := next("conversation.item.input_audio_transcription.completed")["transcript"]; got != "喂？" {
		t.Fatalf("second transcript %v", got)
	}

	got := sessionStats(t, ts.URL)[0]
	want := mockprovider.SessionStat{
		ResponseInstructions: []string{"opening", "opening"},
		ToolOutputs:          []string{`{"ok":"0"}`},
		VADCancels:           2,
		VADTexts:             []string{"喂？", "喂？"},
	}
	if !reflect.DeepEqual(got.ResponseInstructions, want.ResponseInstructions) || !reflect.DeepEqual(got.ToolOutputs, want.ToolOutputs) ||
		got.VADCancels != want.VADCancels || !reflect.DeepEqual(got.VADTexts, want.VADTexts) {
		t.Errorf("session record %+v, want %+v", got, want)
	}
}

func send(t *testing.T, conn *websocket.Conn, event map[string]any) {
	t.Helper()
	data, _ := json.Marshal(event)
	if err := conn.WriteMessage(websocket.TextMessage, data); err != nil {
		t.Fatal(err)
	}
}
