// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/rasonyang/ai-native-callcenter/internal/calleesim"
	"github.com/rasonyang/ai-native-callcenter/internal/partysim"
	"github.com/rasonyang/ai-native-callcenter/internal/transcribe"
)

// HearOptions is one aicc-e2e hear request: one dialog of a saved simulator
// report (-record/-call) or any 8 kHz mono 16-bit WAV (-wav).
type HearOptions struct {
	RecordPath string
	CallID     string
	WAVPath    string
	Language   string
	Lines      []string
	OutPath    string
}

// StretchReport is a stretch and the given lines it says.
type StretchReport struct {
	Stretch
	Says []string `json:"says"`
}

// LineReport is one given line judged against all the stretches.
type LineReport struct {
	Line       string    `json:"line"`
	Tellings   int       `json:"tellings"`
	IsLastSaid bool      `json:"isLastSaid"`
	WordsAfter []Stretch `json:"wordsAfter"`
}

// HearReport is what hear prints and writes as JSON.
type HearReport struct {
	Language  string          `json:"language"`
	Stretches []StretchReport `json:"stretches"`
	Lines     []LineReport    `json:"lines"`
}

// Hear runs one hear request: it recognises the audio's stretches, judges the
// given lines, prints one line per stretch and one per line, and writes the
// same report as JSON to opts.OutPath when set. It never includes the
// provider key, endpoint or a URL in its output or errors.
func Hear(ctx context.Context, opts HearOptions, rec transcribe.BatchRecognizer, out io.Writer) error {
	if opts.Language == "" {
		return errors.New("-language is required")
	}
	var (
		wav  []byte
		runs []partysim.AudioRun
		err  error
	)
	switch {
	case opts.RecordPath != "" && opts.WAVPath != "":
		return errors.New("give -record with -call, or -wav, not both")
	case opts.RecordPath == "" && opts.WAVPath == "":
		return errors.New("give -record with -call, or -wav")
	case opts.RecordPath != "":
		if opts.CallID == "" {
			return errors.New("-call is required with -record")
		}
		wav, runs, err = recordedAudio(opts.RecordPath, opts.CallID)
		if err != nil {
			return err
		}
	case opts.WAVPath != "":
		if opts.CallID != "" {
			return errors.New("-call goes with -record, not -wav")
		}
		wav, err = os.ReadFile(opts.WAVPath)
		if err != nil {
			return fmt.Errorf("read WAV: %w", err)
		}
		runs, err = RunsFromWAV(wav)
		if err != nil {
			return fmt.Errorf("measure the WAV's runs: %w", err)
		}
	}

	stretches, err := HearStretches(ctx, rec, wav, runs, opts.Language)
	if err != nil {
		return err
	}
	rep := buildHearReport(stretches, opts.Language, opts.Lines)
	if opts.OutPath != "" {
		if err := writeJSON(opts.OutPath, rep); err != nil {
			return err
		}
	}
	printHearReport(out, rep)
	return nil
}

// recordedAudio reads one dialog's kept WAV and runs from a saved simulator
// report.
func recordedAudio(recordPath, callID string) ([]byte, []partysim.AudioRun, error) {
	data, err := os.ReadFile(recordPath)
	if err != nil {
		return nil, nil, fmt.Errorf("read record: %w", err)
	}
	var rep calleesim.Report
	if err := json.Unmarshal(data, &rep); err != nil {
		return nil, nil, fmt.Errorf("parse record: %w", err)
	}
	for i := range rep.Dialogs {
		d := &rep.Dialogs[i]
		if d.CallID != callID {
			continue
		}
		if d.DownlinkAudioFile == "" {
			return nil, nil, fmt.Errorf("dialog %q has no kept downlink audio", callID)
		}
		wav, err := os.ReadFile(d.DownlinkAudioFile)
		if err != nil {
			return nil, nil, fmt.Errorf("read the dialog's kept audio: %w", err)
		}
		return wav, d.Downlink.AudioRuns, nil
	}
	return nil, nil, fmt.Errorf("the record has no dialog with callId %q", callID)
}

func buildHearReport(stretches []Stretch, language string, lines []string) HearReport {
	rep := HearReport{Language: language, Stretches: []StretchReport{}, Lines: []LineReport{}}
	for _, st := range stretches {
		rep.Stretches = append(rep.Stretches, StretchReport{Stretch: st, Says: saysLines(st, lines)})
	}
	for _, line := range lines {
		lr := LineReport{
			Line:       line,
			Tellings:   Tellings(stretches, line),
			IsLastSaid: IsLastSaid(stretches, line),
			WordsAfter: []Stretch{},
		}
		if end, ok := lastTellingEnd(stretches, line); ok {
			lr.WordsAfter = WordsAfter(stretches, end)
		}
		rep.Lines = append(rep.Lines, lr)
	}
	return rep
}

func printHearReport(out io.Writer, rep HearReport) {
	for i, st := range rep.Stretches {
		fmt.Fprintf(out, "stretch %d: %.1f-%.1f ms, %d run(s), text %s, says %s\n",
			i+1, st.StartAfterInviteMs, st.EndAfterInviteMs, st.Runs, strconv.Quote(st.Text), quoteList(st.Says))
	}
	for _, lr := range rep.Lines {
		fmt.Fprintf(out, "line %s: tellings %d, isLastSaid %v, wordsAfter %s\n",
			strconv.Quote(lr.Line), lr.Tellings, lr.IsLastSaid, stretchList(lr.WordsAfter))
	}
}

func quoteList(items []string) string {
	if len(items) == 0 {
		return "none"
	}
	quoted := make([]string, len(items))
	for i, item := range items {
		quoted[i] = strconv.Quote(item)
	}
	return strings.Join(quoted, ", ")
}

func stretchList(stretches []Stretch) string {
	if len(stretches) == 0 {
		return "none"
	}
	parts := make([]string, len(stretches))
	for i, st := range stretches {
		parts[i] = fmt.Sprintf("%.1f-%.1f ms %s", st.StartAfterInviteMs, st.EndAfterInviteMs, strconv.Quote(st.Text))
	}
	return strings.Join(parts, "; ")
}
