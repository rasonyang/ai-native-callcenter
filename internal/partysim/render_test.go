// SPDX-License-Identifier: Apache-2.0

package partysim

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type fakeEngine struct {
	name, model string
	defaults    map[string]string
	rate        int

	mu    sync.Mutex
	calls map[string]int
}

func newFakeEngine(name, model string, defaults map[string]string, rate int) *fakeEngine {
	return &fakeEngine{name: name, model: model, defaults: defaults, rate: rate, calls: map[string]int{}}
}

func (f *fakeEngine) Name() string  { return f.name }
func (f *fakeEngine) Model() string { return f.model }

func (f *fakeEngine) Voice(language, voice string) (string, bool) {
	def, ok := f.defaults[language]
	if !ok {
		return "", false
	}
	if voice == "" {
		voice = def
	}
	return voice, true
}

func (f *fakeEngine) Synthesize(_ context.Context, text, language, voice string) ([]byte, error) {
	f.mu.Lock()
	f.calls[language+"|"+voice+"|"+text]++
	f.mu.Unlock()
	samples := make([]int16, f.rate/10)
	return testWAV(samples, f.rate), nil
}

func (f *fakeEngine) totalCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		n += c
	}
	return n
}

func (f *fakeEngine) callCount(language, voice, text string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[language+"|"+voice+"|"+text]
}

func TestRenderCachesTextsAndAsksTheEngineOncePerText(t *testing.T) {
	eng := newFakeEngine("fake", "fake-1", map[string]string{"zh": "Cherry", "en": "Nova"}, 24000)
	dir := t.TempDir()
	texts := []Text{
		{Text: "喂？", Language: "zh"},
		{Text: "喂？", Language: "zh", Voice: "Cherry"}, // same cache file as the default voice
		{Text: "喂？", Language: "zh", Voice: "Serena"}, // another voice is another file
		{Text: "Hello?", Language: "en"},
	}
	res, err := Render(context.Background(), []Engine{eng}, dir, texts)
	if err != nil {
		t.Fatal(err)
	}
	if res.Rendered != 3 || res.Cached != 0 {
		t.Fatalf("first render = %+v, want 3 rendered and 0 cached (the duplicate voice shares one file)", res)
	}
	if got := eng.totalCalls(); got != 3 {
		t.Fatalf("engine calls = %d, want 3", got)
	}
	if got := eng.callCount("zh", "Cherry", "喂？"); got != 1 {
		t.Errorf("Cherry calls for 喂？ = %d, want 1", got)
	}
	if got := eng.callCount("zh", "Serena", "喂？"); got != 1 {
		t.Errorf("Serena calls for 喂？ = %d, want 1", got)
	}
	if got := eng.callCount("en", "Nova", "Hello?"); got != 1 {
		t.Errorf("Nova calls for Hello? = %d, want 1", got)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 {
		t.Fatalf("cache holds %d files, want 3", len(entries))
	}
	for _, want := range []struct{ lang, voice, text string }{
		{"zh", "Cherry", "喂？"},
		{"zh", "Serena", "喂？"},
		{"en", "Nova", "Hello?"},
	} {
		name := CacheFileName("fake", "fake-1", want.voice, want.lang, want.text)
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("%s/%s/%s: %v", want.lang, want.voice, want.text, err)
		}
		samples, rate, err := readWAVSamples(data)
		if err != nil {
			t.Fatalf("written WAV does not load: %v", err)
		}
		if rate != 8000 || len(samples) != 2400/3 {
			t.Errorf("%s/%s/%s: got %d samples at %d Hz, want %d at 8000", want.lang, want.voice, want.text, len(samples), rate, 2400/3)
		}
	}
	if base := CacheFileName("fake", "fake-1", "Cherry", "zh", "喂？"); base == CacheFileName("fake", "fake-1", "Cherry", "zh", "好的") ||
		base == CacheFileName("fake", "fake-1", "Serena", "zh", "喂？") ||
		base == CacheFileName("fake", "fake-2", "Cherry", "zh", "喂？") ||
		base == CacheFileName("other", "fake-1", "Cherry", "zh", "喂？") ||
		base == CacheFileName("fake", "fake-1", "Cherry", "en", "喂？") {
		t.Error("a cache file name did not change with every one of engine, model, voice, language and text")
	}

	res, err = Render(context.Background(), []Engine{eng}, dir, texts)
	if err != nil {
		t.Fatal(err)
	}
	if res.Rendered != 0 || res.Cached != 3 {
		t.Fatalf("second render = %+v, want 0 rendered and 3 cached", res)
	}
	if got := eng.totalCalls(); got != 3 {
		t.Fatalf("engine calls after the second render = %d, want 3: the cache held every text", got)
	}
}

func TestRenderRefusesLanguageNoEngineRenders(t *testing.T) {
	eng := newFakeEngine("fake", "fake-1", map[string]string{"zh": "Cherry"}, 24000)
	_, err := Render(context.Background(), []Engine{eng}, t.TempDir(), []Text{{Text: "Hello?", Language: "en"}})
	if err == nil {
		t.Fatal("a text in a language no engine renders was accepted")
	}
	if !strings.Contains(err.Error(), `"en"`) {
		t.Errorf("error %q does not name the language", err.Error())
	}
	if got := eng.totalCalls(); got != 0 {
		t.Errorf("engine was called %d time(s) for an unrenderable language", got)
	}
}

func TestRenderRealisticTextsInZhAndEn(t *testing.T) {
	eng := newFakeEngine("fake", "fake-1", map[string]string{"zh": "Cherry", "en": "Nova"}, 24000)
	zh := []string{
		"喂？",
		"好的",
		"不需要，谢谢。",
		"这个套餐的合约期一共是多长时间呢？",
		"订单号是 R M A 一 零 零 二",
	}
	en := []string{
		"Hello?",
		"OK",
		"No thanks, I'm not interested.",
		"How long is the contract for this plan, and what does it include?",
		"It's R, M, A, one, zero, zero, two",
	}
	var texts []Text
	for _, s := range zh {
		texts = append(texts, Text{Text: s, Language: "zh"})
	}
	for _, s := range en {
		texts = append(texts, Text{Text: s, Language: "en"})
	}
	dir := t.TempDir()
	res, err := Render(context.Background(), []Engine{eng}, dir, texts)
	if err != nil {
		t.Fatal(err)
	}
	if res.Rendered != len(texts) || res.Cached != 0 {
		t.Fatalf("first render = %+v, want %d rendered", res, len(texts))
	}
	if got := eng.totalCalls(); got != len(texts) {
		t.Fatalf("engine calls = %d, want %d", got, len(texts))
	}
	for _, tc := range append(append([]Text{}, texts[:len(zh)]...), texts[len(zh):]...) {
		voice := "Cherry"
		if tc.Language == "en" {
			voice = "Nova"
		}
		path, resolved, err := TextAudioPath([]Engine{eng}, dir, tc.Language, tc.Voice, tc.Text)
		if err != nil || resolved != voice {
			t.Fatalf("TextAudioPath(%q, %q) = %q, %v", tc.Language, tc.Text, resolved, err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		samples, rate, err := readWAVSamples(data)
		if err != nil {
			t.Fatalf("%q: written WAV does not load: %v", tc.Text, err)
		}
		if rate != 8000 || len(samples) != 2400/3 {
			t.Errorf("%q: got %d samples at %d Hz, want %d at 8000", tc.Text, len(samples), rate, 2400/3)
		}
	}
	res, err = Render(context.Background(), []Engine{eng}, dir, texts)
	if err != nil {
		t.Fatal(err)
	}
	if res.Rendered != 0 || res.Cached != len(texts) {
		t.Fatalf("second render = %+v, want 0 rendered and %d cached", res, len(texts))
	}
	if got := eng.totalCalls(); got != len(texts) {
		t.Fatalf("engine calls after second render = %d, want %d", got, len(texts))
	}
}
