// SPDX-License-Identifier: Apache-2.0

package provider

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/rasonyang/ai-native-callcenter/internal/media"
)

// These two tests check against the real provider what qwen-findings W-Q21
// rests on (#798). They cost money, so they are skipped unless
// AICC_LIVE_PROVIDER_TEST and the profile's key are set. Confirmed on
// qwen-audio-3.1-realtime-flash on 2026-12-04.
//
//	AICC_LIVE_PROVIDER_TEST=1 go test -count=1 -run 'TestLiveQwen(RefusesALine|LineWithNoCaller)' -v ./internal/provider/
//
// A call whose callee has said nothing holds one caller message, the opening's
// direction, and the client deletes it when the opening's turn ends (W-Q11).

// TestLiveQwenRefusesALineWithNoCallerMessage drives the raw wire, one session,
// without the client. After the opening turn and the deletion of its direction
// an override-only response.create (what SpeakText sends for a line that is not
// closing) is refused with "conversation has no messages or no user message".
// Then caller audio committed by server VAD is announced as a conversation item
// with role "user", before its transcription, which is what the client's
// tracker of caller messages reads.
func TestLiveQwenRefusesALineWithNoCallerMessage(t *testing.T) {
	profile := liveProfile(QwenProfile())
	requireLive(t, profile)
	hdr := http.Header{}
	hdr.Set("Authorization", "Bearer "+os.Getenv(profile.APIKeyEnv))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	conn, _, err := websocket.DefaultDialer.DialContext(ctx, profile.endpointURL(), hdr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	frames := make(chan map[string]any, 1000)
	go func() {
		defer close(frames)
		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(raw, &m) == nil {
				frames <- m
			}
		}
	}()
	send := func(v any) {
		if err := conn.WriteJSON(v); err != nil {
			t.Fatalf("send: %v", err)
		}
	}
	typ := func(m map[string]any) string { s, _ := m["type"].(string); return s }
	// pump reads frames until stop says so or d elapses, and returns them.
	pump := func(d time.Duration, stop func(m map[string]any) bool) []map[string]any {
		var got []map[string]any
		timeout := time.After(d)
		for {
			select {
			case <-timeout:
				return got
			case m, ok := <-frames:
				if !ok {
					return got
				}
				got = append(got, m)
				if stop(m) {
					return got
				}
			}
		}
	}
	isType := func(want string) func(map[string]any) bool {
		return func(m map[string]any) bool { return typ(m) == want }
	}
	isUserItem := func(m map[string]any) bool {
		if typ(m) != "conversation.item.created" && typ(m) != "conversation.item.added" {
			return false
		}
		it, _ := m["item"].(map[string]any)
		return it["role"] == "user"
	}

	pump(10*time.Second, isType("session.created"))
	send(map[string]any{"type": "session.update", "session": map[string]any{
		"modalities":          []string{"text", "audio"},
		"input_audio_format":  "pcm",
		"output_audio_format": "pcm",
		"voice":               profile.Voice,
		"instructions":        "你是一名电话客服。只用简短的中文回答。",
		"turn_detection":      map[string]any{"type": "server_vad", "silence_duration_ms": 500},
	}})
	pump(10*time.Second, isType("session.updated"))

	direction := SayExactly("您好，这里是示例宽带客服，请问有什么可以帮您？", "zh")
	send(userTextItem(direction))
	var itemID string
	pump(10*time.Second, func(m map[string]any) bool {
		if isUserItem(m) {
			it, _ := m["item"].(map[string]any)
			itemID, _ = it["id"].(string)
			return true
		}
		return false
	})
	if itemID == "" {
		t.Fatal("the opening's direction was not announced as a user item")
	}
	send(map[string]any{"type": "response.create", "response": map[string]any{"instructions": direction}})
	pump(30*time.Second, isType("response.done"))
	send(map[string]any{"type": "conversation.item.delete", "item_id": itemID})
	pump(10*time.Second, func(m map[string]any) bool {
		return typ(m) == "conversation.item.deleted" || typ(m) == "error"
	})

	// The line, with the override alone.
	send(speakRequest(SayExactly("请问您还在吗？如果方便，可以简单说一句。", "zh"), false))
	refused := false
	pump(15*time.Second, func(m map[string]any) bool {
		if typ(m) == "error" {
			b, _ := json.Marshal(m)
			refused = strings.Contains(string(b), "no user message")
		}
		return typ(m) == "error" || typ(m) == "response.created"
	})
	if !refused {
		t.Errorf("a line with the override alone and no caller message was not refused with %q", "no user message")
	}

	// Caller audio committed by server VAD.
	input, _ := profile.FormatsFor(media.LawMu)
	clip := readMidClip(t, input, "q_hello_zh")
	encode := midEncoder(input)
	silence := encode(make([]byte, 640))
	frame := len(silence)
	push := func(b []byte) {
		send(map[string]any{"type": "input_audio_buffer.append", "audio": base64.StdEncoding.EncodeToString(b)})
	}
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for i := 0; i < 10; i++ {
		<-tick.C
		push(silence)
	}
	for off := 0; off+frame <= len(clip); off += frame {
		<-tick.C
		push(clip[off : off+frame])
	}
	for i := 0; i < 150; i++ {
		<-tick.C
		push(silence)
	}
	var seen []map[string]any
	pump(8*time.Second, func(m map[string]any) bool {
		seen = append(seen, m)
		return isUserItem(m)
	})
	var user map[string]any
	for _, m := range seen {
		if isUserItem(m) {
			user, _ = m["item"].(map[string]any)
		}
		if typ(m) == "conversation.item.input_audio_transcription.completed" && user == nil {
			t.Errorf("the transcription came before the user item")
		}
	}
	if user == nil {
		t.Fatal("committed caller audio was not announced as a user item")
	}
	if user["type"] != "message" {
		t.Errorf("the user item's type is %v, want message", user["type"])
	}
	content, _ := user["content"].([]any)
	if len(content) == 0 {
		t.Fatalf("the user item has no content: %v", user)
	}
	part, _ := content[0].(map[string]any)
	if part["type"] != "input_audio" {
		t.Errorf("the user item's content type is %v, want input_audio", part["type"])
	}
}

// TestLiveQwenLineWithNoCallerMessageCarriesItsDirection drives the client, one
// session. The opening is said and its direction deleted, so the call holds no
// caller message (holdsUserItem false). A line asked for by SpeakText then has
// a turn with audio whose transcript is the line, so the client sent its
// direction as a temporary caller message; the direction is gone after the
// turn, so the tracker is false again. Once the caller speaks it holds one.
func TestLiveQwenLineWithNoCallerMessageCarriesItsDirection(t *testing.T) {
	profile := liveProfile(QwenProfile())
	requireLive(t, profile)
	tap := &liveLogTap{}
	input, output := profile.FormatsFor(media.LawMu)
	const opening = "您好，这里是示例宽带客服，请问有什么可以帮您？"
	const line = "请问您还在吗？如果方便，可以简单说一句。"
	c := openLiveCall(t, profile, slog.New(tap), SessionConfig{
		Instructions: "你是一名电话客服。只用简短的中文回答。",
		OpeningText:  opening,
		Language:     "zh",
		Turn:         DefaultTurnDetection(),
		InputFormat:  input,
		OutputFormat: output,
	})
	defer c.close(t)
	c.expectReply(t, "opening")
	waitFor := func(d time.Duration, cond func() bool) bool {
		deadline := time.Now().Add(d)
		for time.Now().Before(deadline) {
			if cond() {
				return true
			}
			time.Sleep(100 * time.Millisecond)
		}
		return cond()
	}
	// The opening's direction is taken out when its turn ends.
	if !waitFor(5*time.Second, func() bool { return !c.session.holdsUserItem() }) {
		t.Fatal("the call holds a caller message before the caller spoke")
	}

	if err := c.session.SpeakText(line, false); err != nil {
		t.Fatalf("speak: %v", err)
	}
	r := c.expectReply(t, "the line")
	if r.audio == 0 {
		t.Errorf("the line's turn carried no audio")
	}
	if !strings.Contains(midNormalize(r.text), midNormalize(line)) {
		t.Errorf("the line was not said as written: %q", r.text)
	}
	if !waitFor(5*time.Second, func() bool { return !c.session.holdsUserItem() }) {
		t.Errorf("the line's temporary direction stayed in the conversation")
	}

	c.say(readMidClip(t, input, "q_hello_zh"))
	if !waitFor(15*time.Second, func() bool { return c.session.holdsUserItem() }) {
		t.Errorf("the client did not see the caller's message")
	}
}
