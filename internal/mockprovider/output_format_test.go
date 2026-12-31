// SPDX-License-Identifier: Apache-2.0

package mockprovider_test

import (
	"encoding/base64"
	"encoding/json"
	"math"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/rasonyang/ai-native-callcenter/internal/media"
	"github.com/rasonyang/ai-native-callcenter/internal/mockprovider"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

// checkTurn asserts that a turn's deltas, each 100 ms, are what a client that
// decodes them at the given rate (0 is µ-law) hears as a 440 Hz tone of the
// given length. The pitch is what tells a wrong format from a right one: its
// audio is as loud and as steady.
func checkTurn(t *testing.T, deltas [][]byte, rate int, length time.Duration) {
	t.Helper()
	var samples []int16
	for i, delta := range deltas {
		want := rate / 10 * 2
		if rate == 0 {
			want = media.RateTelephone / 10
		}
		if len(delta) != want {
			t.Errorf("delta %d is %d bytes, want %d for 100 ms", i, len(delta), want)
		}
		if rate == 0 {
			samples = append(samples, media.LawMu.Decode(nil, delta)...)
		} else {
			samples = append(samples, media.BytesToPCM16(nil, delta)...)
		}
	}
	if rate == 0 {
		rate = media.RateTelephone
	}
	seconds := float64(len(samples)) / float64(rate)
	if seconds != length.Seconds() {
		t.Errorf("the turn lasts %.3f s, want %.3f s", seconds, length.Seconds())
	}
	crossings := 0
	for i := 1; i < len(samples); i++ {
		if (samples[i-1] < 0) != (samples[i] < 0) {
			crossings++
		}
	}
	if hz := float64(crossings) / 2 / seconds; math.Abs(hz-440) > 5 {
		t.Errorf("the tone is %.0f Hz, want 440 Hz", hz)
	}
}

// The qwen profile declares its output in the flat dialect, as "pcm" with no
// rate, and decodes PCM16 at 24 kHz. In each mode the application's own client
// hears the whole turn at the right pitch (#1223).
func TestAQwenSessionHearsTheWholeTurnAt440Hz(t *testing.T) {
	const length = time.Second
	scenario, err := mockprovider.ParseScenario([]byte(
		`{"scripts":[{"name":"speak","steps":[{"op":"SPEAK","durationSec":1},{"op":"END_SESSION"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	vad, err := mockprovider.ParseVAD([]byte(`{"utterances":[{"text":"hello","speakSec":1}]}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		cfg  mockprovider.Config
	}{
		{"default", mockprovider.Config{TurnAudio: length}},
		{"SPEAK", mockprovider.Config{Scenario: scenario}},
		{"VAD", mockprovider.Config{VAD: vad, TurnAudio: 100 * time.Millisecond}},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.cfg.FirstAudio, c.cfg.TurnEvery, c.cfg.Log = 10*time.Millisecond, time.Hour, quietLog()
			ts := httptest.NewServer(mockprovider.New(c.cfg))
			defer ts.Close()

			t.Setenv("ALIYUN_API_KEY", "not-a-key")
			profile := provider.ApplyOverride(provider.QwenProfile(), provider.Override{
				Endpoint: "ws" + strings.TrimPrefix(ts.URL, "http") + "/api-ws/v1/realtime",
			})
			session, err := provider.New(profile, quietLog())
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close(t.Context())
			input, output := profile.FormatsFor(media.LawMu)
			if err := session.Start(t.Context(), provider.SessionConfig{
				Instructions: "say something", Language: "en", InputFormat: input, OutputFormat: output,
			}); err != nil {
				t.Fatal(err)
			}
			turn := func() (deltas [][]byte) {
				t.Helper()
				deadline := time.After(10 * time.Second)
				for {
					select {
					case event := <-session.Events():
						switch event.Type {
						case provider.EventTypeAudioDelta:
							deltas = append(deltas, event.Audio)
						case provider.EventTypeResponseDone:
							return deltas
						case provider.EventTypeError:
							t.Fatalf("provider error: %v", event.Err)
						}
					case <-deadline:
						t.Fatalf("the turn did not end; %d deltas so far", len(deltas))
					}
				}
			}

			if c.cfg.VAD != nil {
				// The opening first, then an utterance: a loud frame and the
				// 300 ms of silence that end it.
				turn()
				loud := make([]int16, input.RateHz/50)
				for i := range loud {
					loud[i] = 8000
				}
				silence := make([]byte, 2*len(loud))
				for i := range 16 {
					frame := silence
					if i == 0 {
						frame = media.PCM16ToBytes(nil, loud)
					}
					if err := session.SendAudio(frame); err != nil {
						t.Fatal(err)
					}
				}
			}
			checkTurn(t, turn(), output.RateHz, length)
		})
	}
}

// What a session declares decides what it is sent: linear output in either
// dialect is PCM16 at the declared rate, 24 kHz when none is named, and
// anything else is µ-law. The updates are sent in order before the turn is
// asked for; one with instructions alone, which the application sends in the
// middle of a call, leaves the format as it was.
func TestASessionIsSentTheOutputFormatItDeclares(t *testing.T) {
	const instructionsAlone = `{"instructions":"now say something else"}`
	ts := httptest.NewServer(mockprovider.New(mockprovider.Config{
		FirstAudio: 10 * time.Millisecond, TurnAudio: time.Second, TurnEvery: time.Hour, Log: quietLog(),
	}))
	defer ts.Close()
	for _, c := range []struct {
		name    string
		updates []string
		rate    int // 0 is µ-law
	}{
		{"flat pcm", []string{`{"output_audio_format":"pcm"}`}, 24000},
		{"flat pcm16", []string{`{"output_audio_format":"pcm16"}`}, 24000},
		{"flat pcm, then instructions alone", []string{`{"output_audio_format":"pcm"}`, instructionsAlone}, 24000},
		{"flat pcm16, then instructions alone", []string{`{"output_audio_format":"pcm16"}`, instructionsAlone}, 24000},
		{"flat g711_ulaw", []string{`{"output_audio_format":"g711_ulaw"}`}, 0},
		{"flat g711_alaw", []string{`{"output_audio_format":"g711_alaw"}`}, 0},
		{"no format", []string{instructionsAlone}, 0},
		{"no update", nil, 0},
		{"GA audio/pcm", []string{`{"audio":{"output":{"format":{"type":"audio/pcm"}}}}`}, 24000},
		{"GA audio/pcm at 16 kHz", []string{`{"audio":{"output":{"format":{"type":"audio/pcm","rate":16000}}}}`}, 16000},
		{"GA audio/pcmu", []string{`{"audio":{"output":{"format":{"type":"audio/pcmu"}}}}`}, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			conn := uplinkSession(t, ts.URL)
			if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
				t.Fatal(err)
			}
			for _, update := range c.updates {
				if err := conn.WriteMessage(websocket.TextMessage,
					[]byte(`{"type":"session.update","session":`+update+`}`)); err != nil {
					t.Fatal(err)
				}
			}
			send(t, conn, map[string]any{"type": "response.create"})
			var deltas [][]byte
			for {
				_, data, err := conn.ReadMessage()
				if err != nil {
					t.Fatalf("reading: %v", err)
				}
				var event struct{ Type, Delta string }
				if err := json.Unmarshal(data, &event); err != nil {
					t.Fatal(err)
				}
				if event.Type == "response.done" {
					break
				}
				if event.Type == "response.output_audio.delta" {
					delta, err := base64.StdEncoding.DecodeString(event.Delta)
					if err != nil {
						t.Fatal(err)
					}
					deltas = append(deltas, delta)
				}
			}
			checkTurn(t, deltas, c.rate, time.Second)
		})
	}
}
