// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"

	"github.com/rasonyang/ai-native-callcenter/internal/aicall"
	"github.com/rasonyang/ai-native-callcenter/internal/media"
	"github.com/rasonyang/ai-native-callcenter/internal/partysim"
	"github.com/rasonyang/ai-native-callcenter/internal/transcribe"
)

// StretchGapMs is the longest pause between two audible runs that still joins
// them into one recognition request: #853 found a gap of 1000 ms to mean the
// bot has finished its line. Consecutive runs are joined across gaps under it.
const StretchGapMs = 1000

// Stretch is one recognised stretch of what a party heard: consecutive audible
// runs joined across gaps under StretchGapMs, with its start and end on the
// simulator's clock (milliseconds after the INVITE), how many runs it joins,
// and its text (empty for no words).
type Stretch struct {
	StartAfterInviteMs float64 `json:"startAfterInviteMs"`
	EndAfterInviteMs   float64 `json:"endAfterInviteMs"`
	Runs               int     `json:"runs"`
	Text               string  `json:"text"`
}

// HearStretches cuts wav at runs into stretches and asks rec to recognise
// each one, in one request per stretch. language is the only language hint.
// A stretch the recogniser heard no words in has an empty Text, not an error.
func HearStretches(ctx context.Context, rec transcribe.BatchRecognizer, wav []byte, runs []partysim.AudioRun, language string) ([]Stretch, error) {
	samples, err := mono8kSamples(wav)
	if err != nil {
		return nil, err
	}
	stretches := StretchesForRuns(runs)
	for i := range stretches {
		st := &stretches[i]
		start := int(math.Round(st.StartAfterInviteMs * 8))
		end := int(math.Round(st.EndAfterInviteMs*8)) + media.FrameSamples
		if start < 0 || start >= len(samples) {
			return nil, fmt.Errorf("stretch %d (%.1f-%.1f ms): start sample %d is outside the kept audio (%d samples)",
				i+1, st.StartAfterInviteMs, st.EndAfterInviteMs, start, len(samples))
		}
		if end > len(samples) {
			end = len(samples)
		}
		clip := transcribe.EncodeWAV(samples[start:end], 8000)
		res, err := rec.Recognize(ctx, transcribe.BatchRequest{
			WAV:           clip,
			SampleRate:    8000,
			LanguageHints: []string{language},
		})
		if err != nil {
			return nil, stretchRecogniseError(i, *st, err)
		}
		if res.NoSpeech {
			st.Text = ""
		} else {
			st.Text = res.Text
		}
	}
	return stretches, nil
}

// StretchesForRuns joins consecutive audible runs across gaps under
// StretchGapMs. It carries no text yet: HearStretches fills it.
func StretchesForRuns(runs []partysim.AudioRun) []Stretch {
	stretches := []Stretch{}
	for _, run := range runs {
		if n := len(stretches); n > 0 && run.StartAfterInviteMs-stretches[n-1].EndAfterInviteMs < StretchGapMs {
			stretches[n-1].EndAfterInviteMs = run.EndAfterInviteMs
			stretches[n-1].Runs++
			continue
		}
		stretches = append(stretches, Stretch{
			StartAfterInviteMs: run.StartAfterInviteMs,
			EndAfterInviteMs:   run.EndAfterInviteMs,
			Runs:               1,
		})
	}
	return stretches
}

var urlPattern = regexp.MustCompile(`https?://[^\s"']+`)

// stretchRecogniseError names the stretch's times and the vendor's code, and
// never a URL: a BatchError's status and code are enough, and its message is
// left out so nothing a response body or transport error carries can leak an
// endpoint.
func stretchRecogniseError(index int, st Stretch, err error) error {
	var be *transcribe.BatchError
	if errors.As(err, &be) {
		detail := fmt.Sprintf("batch recognition http %d", be.Status)
		if be.Code != "" {
			detail += " " + be.Code
		}
		return fmt.Errorf("stretch %d (%.1f-%.1f ms): %s", index+1, st.StartAfterInviteMs, st.EndAfterInviteMs, detail)
	}
	msg := urlPattern.ReplaceAllString(err.Error(), "<url>")
	return fmt.Errorf("stretch %d (%.1f-%.1f ms): batch recognition failed: %s", index+1, st.StartAfterInviteMs, st.EndAfterInviteMs, msg)
}

// mono8kSamples reads an 8 kHz mono 16-bit PCM WAV.
func mono8kSamples(wav []byte) ([]int16, error) {
	pcm, err := transcribe.ParseWAV(wav)
	if err != nil {
		return nil, err
	}
	if pcm.Rate != 8000 {
		return nil, fmt.Errorf("the WAV is %d Hz, want 8000 Hz", pcm.Rate)
	}
	if len(pcm.Channels) != 1 {
		return nil, fmt.Errorf("the WAV has %d channels, want 1", len(pcm.Channels))
	}
	return pcm.Channels[0], nil
}

// RunsFromWAV measures the audible runs of an 8 kHz mono 16-bit WAV by the
// simulator's rule: 160-sample frames from sample 0, above SilenceRMS, joined
// within AudioRunGapMs. Each frame's stamp is its start on the INVITE clock.
func RunsFromWAV(wav []byte) ([]partysim.AudioRun, error) {
	samples, err := mono8kSamples(wav)
	if err != nil {
		return nil, err
	}
	var heard partysim.Downlink
	for i := 0; i < len(samples); i += media.FrameSamples {
		end := min(i+media.FrameSamples, len(samples))
		if samplesRMS(samples[i:end]) > partysim.SilenceRMS {
			heard.AddAudio(float64(i) / 8)
		}
	}
	return heard.AudioRuns, nil
}

// samplesRMS is the root-mean-square level of 16-bit PCM samples.
func samplesRMS(samples []int16) float64 {
	if len(samples) == 0 {
		return 0
	}
	var sum float64
	for _, v := range samples {
		sum += float64(v) * float64(v)
	}
	return math.Sqrt(sum / float64(len(samples)))
}

// Tellings counts the stretches that say line.
func Tellings(stretches []Stretch, line string) int {
	n := 0
	for _, st := range stretches {
		if aicall.IsLineSaid(line, st.Text) {
			n++
		}
	}
	return n
}

// IsLastSaid reports whether the last stretch that has words says line. A
// trailing stretch with no words is passed over.
func IsLastSaid(stretches []Stretch, line string) bool {
	for i := len(stretches) - 1; i >= 0; i-- {
		if stretches[i].Text != "" {
			return aicall.IsLineSaid(line, stretches[i].Text)
		}
	}
	return false
}

// WordsAfter returns the stretches with words that start after afterMs.
func WordsAfter(stretches []Stretch, afterMs float64) []Stretch {
	out := []Stretch{}
	for _, st := range stretches {
		if st.Text != "" && st.StartAfterInviteMs > afterMs {
			out = append(out, st)
		}
	}
	return out
}

// saysLines lists the lines among lines that the stretch says.
func saysLines(st Stretch, lines []string) []string {
	out := []string{}
	for _, line := range lines {
		if aicall.IsLineSaid(line, st.Text) {
			out = append(out, line)
		}
	}
	return out
}

// lastTellingEnd is the end of the last stretch that says line, and ok is
// false when no stretch says it.
func lastTellingEnd(stretches []Stretch, line string) (endMs float64, ok bool) {
	for _, st := range stretches {
		if aicall.IsLineSaid(line, st.Text) {
			endMs, ok = st.EndAfterInviteMs, true
		}
	}
	return endMs, ok
}
