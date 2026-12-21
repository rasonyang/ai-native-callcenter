// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode"

	"github.com/rasonyang/ai-native-callcenter/internal/aicall"
	"github.com/rasonyang/ai-native-callcenter/internal/partysim"
	"github.com/rasonyang/ai-native-callcenter/internal/transcribe"
)

type fakeBatchRecognizer struct {
	reqs    []transcribe.BatchRequest
	replies []transcribe.BatchResult
	errs    []error
}

func (f *fakeBatchRecognizer) Model() string { return "fake-batch" }

func (f *fakeBatchRecognizer) Recognize(_ context.Context, req transcribe.BatchRequest) (transcribe.BatchResult, error) {
	f.reqs = append(f.reqs, req)
	i := len(f.reqs) - 1
	if i < len(f.errs) && f.errs[i] != nil {
		return transcribe.BatchResult{}, f.errs[i]
	}
	if i < len(f.replies) {
		return f.replies[i], nil
	}
	return transcribe.BatchResult{}, nil
}

func TestHearStretchesJoinsRunsUnderOneSecondAndSplitsAtOneSecond(t *testing.T) {
	wav := transcribe.EncodeWAV(make([]int16, 3*8000), 8000)
	runs := []partysim.AudioRun{
		{StartAfterInviteMs: 300, EndAfterInviteMs: 500, Frames: 11},
		{StartAfterInviteMs: 800, EndAfterInviteMs: 900, Frames: 6},    // 300 ms gap: joined
		{StartAfterInviteMs: 1900, EndAfterInviteMs: 2100, Frames: 11}, // 1000 ms gap: split
		{StartAfterInviteMs: 2500, EndAfterInviteMs: 2600, Frames: 6},  // 400 ms gap: joined
	}
	rec := &fakeBatchRecognizer{replies: []transcribe.BatchResult{
		{Text: "first"}, {Text: "second"},
	}}
	stretches, err := HearStretches(context.Background(), rec, wav, runs, "zh")
	if err != nil {
		t.Fatal(err)
	}
	if len(stretches) != 2 {
		t.Fatalf("stretches = %+v, want 2", stretches)
	}
	want := []Stretch{
		{StartAfterInviteMs: 300, EndAfterInviteMs: 900, Runs: 2, Text: "first"},
		{StartAfterInviteMs: 1900, EndAfterInviteMs: 2600, Runs: 2, Text: "second"},
	}
	for i := range want {
		if stretches[i] != want[i] {
			t.Errorf("stretch %d = %+v, want %+v", i, stretches[i], want[i])
		}
	}
	if len(rec.reqs) != 2 {
		t.Errorf("recognition requests = %d, want one per stretch (2)", len(rec.reqs))
	}
}

func TestHearStretchesClipsExactSamplesAndParameters(t *testing.T) {
	samples := make([]int16, 12000)
	for i := range samples {
		samples[i] = int16(i%30000) - 15000
	}
	wav := transcribe.EncodeWAV(samples, 8000)
	runs := []partysim.AudioRun{
		{StartAfterInviteMs: 100, EndAfterInviteMs: 200, Frames: 6},
		{StartAfterInviteMs: 1200, EndAfterInviteMs: 1300, Frames: 6},
	}
	rec := &fakeBatchRecognizer{replies: []transcribe.BatchResult{{Text: "one"}, {Text: "two"}}}
	stretches, err := HearStretches(context.Background(), rec, wav, runs, "en")
	if err != nil {
		t.Fatal(err)
	}
	if len(stretches) != 2 || len(rec.reqs) != 2 {
		t.Fatalf("stretches = %d, requests = %d, want 2 and 2", len(stretches), len(rec.reqs))
	}
	for i, run := range runs {
		req := rec.reqs[i]
		if req.SampleRate != 8000 {
			t.Errorf("request %d sample rate = %d, want 8000", i, req.SampleRate)
		}
		if !slices.Equal(req.LanguageHints, []string{"en"}) {
			t.Errorf("request %d language hints = %v, want [en]", i, req.LanguageHints)
		}
		pcm, err := transcribe.ParseWAV(req.WAV)
		if err != nil {
			t.Fatalf("request %d clip: %v", i, err)
		}
		if pcm.Rate != 8000 || len(pcm.Channels) != 1 {
			t.Errorf("request %d clip is %d Hz with %d channel(s), want 8000 Hz mono", i, pcm.Rate, len(pcm.Channels))
		}
		start := int(run.StartAfterInviteMs * 8)
		end := int(run.EndAfterInviteMs*8) + 160
		if want := samples[start:end]; !slices.Equal(pcm.Channels[0], want) {
			t.Errorf("request %d clip has %d samples, want the %d from sample %d to %d", i, len(pcm.Channels[0]), len(want), start, end)
		}
	}
}

func TestHearStretchesNoSpeechIsAnEmptyText(t *testing.T) {
	wav := transcribe.EncodeWAV(make([]int16, 8000), 8000)
	runs := []partysim.AudioRun{{StartAfterInviteMs: 300, EndAfterInviteMs: 400, Frames: 6}}
	rec := &fakeBatchRecognizer{replies: []transcribe.BatchResult{{NoSpeech: true}}}
	stretches, err := HearStretches(context.Background(), rec, wav, runs, "zh")
	if err != nil {
		t.Fatalf("NoSpeech returned an error: %v", err)
	}
	if len(stretches) != 1 || stretches[0].Text != "" {
		t.Errorf("stretches = %+v, want one with empty text", stretches)
	}
}

func TestHearStretchesFailureNamesTimesAndVendorCodeWithoutKey(t *testing.T) {
	wav := transcribe.EncodeWAV(make([]int16, 8000), 8000)
	runs := []partysim.AudioRun{{StartAfterInviteMs: 300, EndAfterInviteMs: 400, Frames: 6}}
	t.Run("vendor error", func(t *testing.T) {
		rec := &fakeBatchRecognizer{errs: []error{
			&transcribe.BatchError{Status: 401, Code: "InvalidApiKey", Message: "bad key test-secret-key"},
		}}
		_, err := HearStretches(context.Background(), rec, wav, runs, "zh")
		if err == nil {
			t.Fatal("a failed recognition returned no error")
		}
		for _, want := range []string{"300", "400", "InvalidApiKey"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q lacks %q (the stretch's times and the vendor's code)", err.Error(), want)
			}
		}
		for _, secret := range []string{"test-secret-key", "http://", "https://"} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("error %q contains %q", err.Error(), secret)
			}
		}
	})
	t.Run("transport error with URL", func(t *testing.T) {
		rec := &fakeBatchRecognizer{errs: []error{
			&urlErrorStub{"Post https://provider.example/api failed"},
		}}
		_, err := HearStretches(context.Background(), rec, wav, runs, "zh")
		if err == nil {
			t.Fatal("a failed recognition returned no error")
		}
		if !strings.Contains(err.Error(), "300") || !strings.Contains(err.Error(), "400") {
			t.Errorf("error %q lacks the stretch's times", err.Error())
		}
		if strings.Contains(err.Error(), "https://") {
			t.Errorf("error %q prints a URL", err.Error())
		}
	})
}

type urlErrorStub struct{ s string }

func (e *urlErrorStub) Error() string { return e.s }

func TestRunsFromWAVFollowsTheSimulatorRule(t *testing.T) {
	const frames = 120
	samples := make([]int16, frames*160)
	for i := 0; i < frames; i++ {
		if (i >= 20 && i < 30) || (i >= 55 && i < 70) {
			for j := 0; j < 160; j++ {
				if j%2 == 0 {
					samples[i*160+j] = 8000
				} else {
					samples[i*160+j] = -8000
				}
			}
		}
	}
	runs, err := RunsFromWAV(transcribe.EncodeWAV(samples, 8000))
	if err != nil {
		t.Fatal(err)
	}
	want := []partysim.AudioRun{
		{StartAfterInviteMs: 400, EndAfterInviteMs: 580, Frames: 10},
		{StartAfterInviteMs: 1100, EndAfterInviteMs: 1380, Frames: 15},
	}
	if len(runs) != len(want) {
		t.Fatalf("runs = %+v, want %+v", runs, want)
	}
	for i := range want {
		if runs[i] != want[i] {
			t.Errorf("run %d = %+v, want %+v", i, runs[i], want[i])
		}
	}
}

// seedFlowAnnounces is the opening and closing lines of one seed flow in
// zh and en, read from the flow file as the deployment publishes it.
type seedFlowAnnounces struct {
	flow             string
	opening, closing map[string]string
}

type seedFlowFile struct {
	InitialNode string `json:"initialNode"`
	Global      struct {
		ClosingTarget string `json:"closingTarget"`
	} `json:"global"`
	Nodes map[string]struct {
		Announce map[string]string `json:"announce"`
	} `json:"nodes"`
}

func loadSeedFlowAnnounces(t *testing.T, flow string) seedFlowAnnounces {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "seed", "flows", flow+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var spec seedFlowFile
	if err := json.Unmarshal(data, &spec); err != nil {
		t.Fatalf("%s: %v", flow, err)
	}
	out := seedFlowAnnounces{
		flow:    flow,
		opening: spec.Nodes[spec.InitialNode].Announce,
		closing: spec.Nodes[spec.Global.ClosingTarget].Announce,
	}
	for lang := range map[string]bool{"zh": true, "en": true} {
		if out.opening[lang] == "" || out.closing[lang] == "" {
			t.Fatalf("%s has no %s opening or closing announce", flow, lang)
		}
	}
	return out
}

func seedFlowsAnnounces(t *testing.T) []seedFlowAnnounces {
	t.Helper()
	flows := []string{"campaign_lead_followup", "novanet_support", "lead_qualification", "early_collections"}
	out := make([]seedFlowAnnounces, len(flows))
	for i, flow := range flows {
		out[i] = loadSeedFlowAnnounces(t, flow)
	}
	return out
}

func stripPunctuation(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPunct(r) || unicode.IsSpace(r) || unicode.IsSymbol(r) {
			return -1
		}
		return r
	}, s)
}

func firstSentence(line string) string {
	runes := []rune(line)
	for i, r := range runes {
		switch {
		case r == '。' || r == '？' || r == '?':
			return string(runes[:i+1])
		case r == '.' && (i+1 == len(runes) || unicode.IsSpace(runes[i+1])):
			return string(runes[:i+1])
		}
	}
	return line
}

func TestLineHelpersOnTheSeedFlowsLines(t *testing.T) {
	flows := seedFlowsAnnounces(t)
	for _, f := range flows {
		for kind, lines := range map[string]map[string]string{"opening": f.opening, "closing": f.closing} {
			for lang, line := range lines {
				name := f.flow + "/" + kind + "/" + lang
				t.Run(name, func(t *testing.T) {
					if !aicall.IsLineSaid(line, line) {
						t.Errorf("the line as written does not say itself: %q", line)
					}
					if !aicall.IsLineSaid(line, stripPunctuation(line)) {
						t.Errorf("the line without punctuation is not said: %q", line)
					}
					if strings.Contains(line, "星讯") {
						misheard := strings.ReplaceAll(line, "星讯", "新讯")
						if !aicall.IsLineSaid(line, misheard) {
							t.Errorf("one character misheard (新讯 for 星讯) is not said: %q", line)
						}
					}
					if strings.Contains(line, "NovaNet") {
						spaced := strings.ReplaceAll(line, "NovaNet", "Nova Net")
						if !aicall.IsLineSaid(line, spaced) {
							t.Errorf("\"Nova Net\" for \"NovaNet\" is not said: %q", line)
						}
					}
					if strings.Contains(line, "6666") {
						another := strings.ReplaceAll(line, "6666", "六六六六")
						if lang == "zh" {
							// The Chinese opening's final clause is short, so the
							// numeral variant is judged on the line without
							// punctuation, where the whole line is the clause.
							if !aicall.IsLineSaid(stripPunctuation(line), stripPunctuation(another)) {
								t.Errorf("the numeral 6666 written 六六六六 is not said: %q", line)
							}
						} else if !aicall.IsLineSaid(line, another) {
							t.Errorf("the numeral 6666 written 六六六六 is not said: %q", line)
						}
					}
					if f.flow == "campaign_lead_followup" && kind == "opening" && lang == "zh" {
						another := strings.NewReplacer("八折", "8折", "一百分钟", "100分钟").Replace(line)
						if !aicall.IsLineSaid(line, another) {
							t.Errorf("the numerals written as digits are not said: %q", line)
						}
					}
				})
			}
		}
	}

	t.Run("a line check does not say an opening", func(t *testing.T) {
		for _, f := range flows {
			for lang, line := range f.opening {
				check := "Hello, can you hear me?"
				if lang == "zh" {
					check = "您好，能听到我说话吗？"
				}
				if aicall.IsLineSaid(line, check) {
					t.Errorf("%s/%s: a line check says the opening %q", f.flow, lang, line)
				}
				if n := Tellings([]Stretch{{Text: check}}, line); n != 0 {
					t.Errorf("%s/%s: a line check is counted as %d telling(s)", f.flow, lang, n)
				}
			}
		}
	})

	t.Run("the first sentence alone says that sentence and not the opening", func(t *testing.T) {
		checked := 0
		for _, f := range flows {
			for lang, line := range f.opening {
				first := firstSentence(line)
				if first == line {
					continue
				}
				checked++
				if !aicall.IsLineSaid(first, first) {
					t.Errorf("%s/%s: the first sentence %q does not say itself", f.flow, lang, first)
				}
				if aicall.IsLineSaid(line, first) {
					t.Errorf("%s/%s: the first sentence alone says the opening %q", f.flow, lang, line)
				}
				if n := Tellings([]Stretch{{Text: first}}, line); n != 0 {
					t.Errorf("%s/%s: a stretch with only the first sentence counts as %d telling(s) of the opening", f.flow, lang, n)
				}
			}
		}
		if checked == 0 {
			t.Fatal("no opening had more than one sentence")
		}
	})

	t.Run("two lines in one stretch say both", func(t *testing.T) {
		f := flows[0]
		both := f.opening["zh"] + f.closing["zh"]
		st := []Stretch{{Text: both}}
		for _, line := range []string{f.opening["zh"], f.closing["zh"]} {
			if n := Tellings(st, line); n != 1 {
				t.Errorf("one stretch with two lines gives %d telling(s) of %q", n, line)
			}
		}
	})

	t.Run("a cut telling and a whole one count one", func(t *testing.T) {
		line := flows[0].opening["zh"]
		runes := []rune(line)
		cut := string(runes[:len(runes)/2])
		if n := Tellings([]Stretch{{Text: cut}, {Text: line}}, line); n != 1 {
			t.Errorf("a cut telling and a whole one count %d, want 1", n)
		}
	})

	t.Run("IsLastSaid passes over a trailing stretch with no words and fails on other words", func(t *testing.T) {
		line := flows[0].closing["zh"]
		if !IsLastSaid([]Stretch{{Text: line}, {Text: ""}}, line) {
			t.Error("IsLastSaid does not pass over a trailing stretch with no words")
		}
		if IsLastSaid([]Stretch{{Text: line}, {Text: "好的"}}, line) {
			t.Error("IsLastSaid passes on a trailing stretch with other words")
		}
		if IsLastSaid([]Stretch{{Text: ""}}, line) {
			t.Error("IsLastSaid says a line when no stretch has words")
		}
	})

	t.Run("WordsAfter leaves out stretches with no words", func(t *testing.T) {
		stretches := []Stretch{
			{StartAfterInviteMs: 100, Text: "before"},
			{StartAfterInviteMs: 200, Text: "after"},
			{StartAfterInviteMs: 300, Text: ""},
		}
		got := WordsAfter(stretches, 100)
		if len(got) != 1 || got[0].Text != "after" || got[0].StartAfterInviteMs != 200 {
			t.Errorf("WordsAfter = %+v, want only the stretch with words starting at 200 ms", got)
		}
	})
}
