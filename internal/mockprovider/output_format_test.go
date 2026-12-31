// SPDX-License-Identifier: Apache-2.0

package mockprovider_test

import (
	"encoding/base64"
	"math"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/media"
	"github.com/rasonyang/ai-native-callcenter/internal/mockprovider"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

// The qwen profile declares its output in the flat dialect, "pcm" with no
// rate. Its client must hear the mock's tone at 440 Hz and for the whole turn
// (#1223), whichever mode makes the turn.

func TestTheQwenClientHearsTheToneInDefaultMode(t *testing.T) {
	http := httptest.NewServer(mockprovider.New(mockprovider.Config{
		FirstAudio: 20 * time.Millisecond, TurnAudio: 100 * time.Millisecond,
		DeltaAudio: 20 * time.Millisecond, TurnEvery: time.Hour, Log: quietLog(),
	}))
	t.Cleanup(http.Close)
	_, events := dialProfile(t, http.URL, provider.QwenProfile())
	wantTone(t, turnAudio(t, events), 100*time.Millisecond)
}

func TestTheQwenClientHearsTheToneInScenarioMode(t *testing.T) {
	_, url := scenarioServer(t, `{"scripts":[{"name":"speak","steps":[
	  {"op":"SPEAK","durationSec":0.1},
	  {"op":"END_SESSION"}]}]}`)
	_, events := dialProfile(t, url, provider.QwenProfile())
	wantTone(t, turnAudio(t, events), 100*time.Millisecond)
}

func TestTheQwenClientHearsTheToneInVADMode(t *testing.T) {
	vad, err := mockprovider.ParseVAD([]byte(`{"utterances":[{"text":"hello","speakSec":0.1}]}`))
	if err != nil {
		t.Fatal(err)
	}
	// The opening turn is the client's own response.create. A later utterance
	// can cancel that turn, so this case measures the opening turn.
	http := httptest.NewServer(mockprovider.New(mockprovider.Config{
		VAD: vad, FirstAudio: 20 * time.Millisecond, TurnAudio: 100 * time.Millisecond,
		DeltaAudio: 20 * time.Millisecond, Log: quietLog(),
	}))
	t.Cleanup(http.Close)
	_, events := dialProfile(t, http.URL, provider.QwenProfile())
	wantTone(t, turnAudio(t, events), 100*time.Millisecond)
}

// What each declaration is answered with, read off the wire: 20 ms is 160
// bytes of µ-law, and two bytes a sample of PCM16.
func TestTheDeclaredOutputFormatSelectsTheAudio(t *testing.T) {
	ga := func(format map[string]any) map[string]any {
		return map[string]any{"audio": map[string]any{"output": map[string]any{"format": format}}}
	}
	for name, c := range map[string]struct {
		session map[string]any
		rate    int // 0 is µ-law
	}{
		"flat pcm":        {map[string]any{"output_audio_format": "pcm"}, media.RateProviderOut},
		"flat pcm16":      {map[string]any{"output_audio_format": "pcm16"}, media.RateProviderOut},
		"flat g711_ulaw":  {map[string]any{"output_audio_format": "g711_ulaw"}, 0},
		"flat undeclared": {map[string]any{"input_audio_format": "pcm"}, 0},
		"GA pcm":          {ga(map[string]any{"type": "audio/pcm"}), media.RateProviderOut},
		"GA pcm at 16000": {ga(map[string]any{"type": "audio/pcm", "rate": 16000}), 16000},
		"GA pcmu":         {ga(map[string]any{"type": "audio/pcmu"}), 0},
	} {
		t.Run(name, func(t *testing.T) {
			http := httptest.NewServer(mockprovider.New(mockprovider.Config{
				FirstAudio: 10 * time.Millisecond, TurnAudio: 20 * time.Millisecond,
				DeltaAudio: 20 * time.Millisecond, TurnEvery: time.Hour, Log: quietLog(),
			}))
			defer http.Close()
			conn := uplinkSession(t, http.URL)
			if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			send(t, conn, map[string]any{"type": "session.update", "session": c.session})
			send(t, conn, map[string]any{"type": "response.create"})
			var event struct {
				Type  string `json:"type"`
				Delta string `json:"delta"`
			}
			for event.Type != "response.output_audio.delta" {
				if err := conn.ReadJSON(&event); err != nil {
					t.Fatalf("no audio: %v", err)
				}
			}
			audio, err := base64.StdEncoding.DecodeString(event.Delta)
			if err != nil {
				t.Fatal(err)
			}
			rate, samples := media.RateTelephone, []int16(nil)
			want := 20 * media.RateTelephone / 1000
			if c.rate == 0 {
				samples = media.LawMu.Decode(nil, audio)
			} else {
				rate, want = c.rate, 2*20*c.rate/1000
				samples = media.BytesToPCM16(nil, audio)
			}
			if len(audio) != want {
				t.Errorf("a 20 ms delta is %d bytes, want %d", len(audio), want)
			}
			if hz := toneHz(samples, rate); math.Abs(hz-440) > 25 {
				t.Errorf("the tone is %.0f Hz, want 440", hz)
			}
		})
	}
}

// turnAudio is the audio of the first turn that speaks, as the client
// delivers it.
func turnAudio(t *testing.T, events <-chan provider.Event) []byte {
	t.Helper()
	var audio []byte
	deadline := time.After(5 * time.Second)
	for {
		select {
		case event, ok := <-events:
			if !ok {
				t.Fatalf("the session ended before the turn did; %d bytes of audio", len(audio))
			}
			switch event.Type {
			case provider.EventTypeAudioDelta:
				audio = append(audio, event.Audio...)
			case provider.EventTypeResponseDone:
				return audio
			case provider.EventTypeError:
				t.Fatalf("provider error: %v", event.Err)
			}
		case <-deadline:
			t.Fatalf("no turn completed; %d bytes of audio", len(audio))
		}
	}
}

// wantTone reads audio as the application does, PCM16 at the provider rate.
func wantTone(t *testing.T, audio []byte, length time.Duration) {
	t.Helper()
	if want := int(length.Milliseconds()) * media.RateProviderOut * 2 / 1000; len(audio) != want {
		t.Errorf("the turn is %d bytes of audio, want %d", len(audio), want)
	}
	if hz := toneHz(media.BytesToPCM16(nil, audio), media.RateProviderOut); math.Abs(hz-440) > 25 {
		t.Errorf("the tone is %.0f Hz, want 440", hz)
	}
}

// toneHz is a tone's frequency by its zero crossings, two a cycle.
func toneHz(samples []int16, rate int) float64 {
	crossings := 0
	for i := 1; i < len(samples); i++ {
		if (samples[i] < 0) != (samples[i-1] < 0) {
			crossings++
		}
	}
	return float64(crossings) * float64(rate) / float64(2*len(samples))
}
