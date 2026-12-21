// SPDX-License-Identifier: Apache-2.0

package calleesim

import (
	"context"
	"net"
	"strings"
	"testing"

	"github.com/rasonyang/ai-native-callcenter/internal/partysim"
)

type cacheTestEngine struct {
	defaults map[string]string
}

func (e *cacheTestEngine) Name() string  { return "fake" }
func (e *cacheTestEngine) Model() string { return "fake-1" }

func (e *cacheTestEngine) Voice(language, voice string) (string, bool) {
	def, ok := e.defaults[language]
	if !ok {
		return "", false
	}
	if voice == "" {
		voice = def
	}
	return voice, true
}

func (e *cacheTestEngine) Synthesize(_ context.Context, _, _, _ string) ([]byte, error) {
	return wavBytes(make([]int16, 800)), nil
}

func TestTextTurnsLoadFromTheCacheInZhAndEn(t *testing.T) {
	dir := t.TempDir()
	eng := &cacheTestEngine{defaults: map[string]string{"zh": "Cherry", "en": "Nova"}}
	turns := []Turn{
		{When: "ELAPSED", AfterMs: 0, Text: "喂？", Language: "zh"},
		{When: "ELAPSED", AfterMs: 0, Text: "OK", Language: "en"},
		{When: "ELAPSED", AfterMs: 0, Text: "No thanks", Language: "en", Voice: "Alloy"},
	}
	var texts []partysim.Text
	for _, turn := range turns {
		texts = append(texts, partysim.Text{Text: turn.Text, Language: turn.Language, Voice: turn.Voice})
	}
	res, err := partysim.Render(context.Background(), []partysim.Engine{eng}, dir, texts)
	if err != nil {
		t.Fatal(err)
	}
	if res.Rendered != len(turns) {
		t.Fatalf("render = %+v, want %d rendered", res, len(turns))
	}
	scenario := scenarioOf(t, map[string][]Behaviour{
		"1": {{Uplink: Uplink{Kind: UplinkTurns, Turns: turns}}},
	})
	sim, err := New(Config{
		Addr: net.JoinHostPort(loopback, "0"), AudioDir: dir,
		Engines: []partysim.Engine{eng}, Scenario: scenario,
	})
	if err != nil {
		t.Fatalf("a scenario whose text audio is cached did not start: %v", err)
	}
	t.Cleanup(func() { sim.conn.Close() })
	for _, spec := range []struct{ lang, voice, text string }{
		{"zh", "", "喂？"},
		{"en", "", "OK"},
		{"en", "Alloy", "No thanks"},
	} {
		path, _, err := partysim.TextAudioPath([]partysim.Engine{eng}, dir, spec.lang, spec.voice, spec.text)
		if err != nil {
			t.Fatal(err)
		}
		samples, err := readWAV(path)
		if err != nil {
			t.Errorf("%s/%s/%s: the written cache file does not load as the simulator's WAV: %v", spec.lang, spec.voice, spec.text, err)
		}
		if len(samples) != 800 {
			t.Errorf("%s/%s/%s: %d samples, want 800", spec.lang, spec.voice, spec.text, len(samples))
		}
		if got := len(sim.wav[path]); got != 800 {
			t.Errorf("%s/%s/%s: New loaded %d samples, want 800", spec.lang, spec.voice, spec.text, got)
		}
	}
}

func TestAMissingTextAudioInEnFailsWithTheResolvedVoice(t *testing.T) {
	eng := &cacheTestEngine{defaults: map[string]string{"zh": "Cherry", "en": "Nova"}}
	scenario := scenarioOf(t, map[string][]Behaviour{
		"1": {{Uplink: Uplink{Kind: UplinkTurns, Turns: []Turn{
			{When: "ELAPSED", AfterMs: 0, Text: "Hello?", Language: "en"},
		}}}},
	})
	_, err := New(Config{
		Addr: net.JoinHostPort(loopback, "0"), AudioDir: t.TempDir(),
		Engines: []partysim.Engine{eng}, Scenario: scenario,
	})
	if err == nil {
		t.Fatal("a scenario naming a text whose audio is not cached started")
	}
	if !strings.Contains(err.Error(), "Hello?") || !strings.Contains(err.Error(), "Nova") {
		t.Errorf("error %q does not name the text and the resolved voice", err.Error())
	}
}

func TestATextlessScenarioStartsWithoutACacheDirectory(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	scenario := scenarioOf(t, map[string][]Behaviour{
		"1": {{Uplink: Uplink{Kind: UplinkTone}}},
	})
	sim, err := New(Config{Addr: net.JoinHostPort(loopback, "0"), Scenario: scenario})
	if err != nil {
		t.Fatalf("a scenario with no text turn needs no cache directory: %v", err)
	}
	t.Cleanup(func() { sim.conn.Close() })
	if sim.audioDir != "" {
		t.Errorf("audioDir = %q, want it left unresolved for a scenario with no text turn", sim.audioDir)
	}
}
