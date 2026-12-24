// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rasonyang/ai-native-callcenter/internal/calleesim"
	"github.com/rasonyang/ai-native-callcenter/internal/transcribe"
)

// toneWAV is an 8 kHz mono 16-bit WAV with one loud stretch of 200 ms from
// 200 ms to 400 ms: ten 160-sample frames in all.
func toneWAV() []byte {
	const frames = 100
	samples := make([]int16, frames*160)
	for i := 10; i < 20; i++ {
		for j := 0; j < 160; j++ {
			if j%2 == 0 {
				samples[i*160+j] = 8000
			} else {
				samples[i*160+j] = -8000
			}
		}
	}
	return transcribe.EncodeWAV(samples, 8000)
}

func TestHearOnAWAVPrintsAndWritesJSON(t *testing.T) {
	dir := t.TempDir()
	wavPath := filepath.Join(dir, "kept.wav")
	if err := os.WriteFile(wavPath, toneWAV(), 0o644); err != nil {
		t.Fatal(err)
	}
	line := "感谢您的时间,打扰了,祝您生活愉快,再见。"
	rec := &fakeBatchRecognizer{replies: []transcribe.BatchResult{{Text: line}}}
	outPath := filepath.Join(dir, "heard.json")
	var buf bytes.Buffer
	err := Hear(context.Background(), HearOptions{
		WAVPath:  wavPath,
		Language: "zh",
		Lines:    []string{line, "您好，能听到我说话吗？"},
		OutPath:  outPath,
	}, rec, &buf)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("printed %d lines, want one per stretch and one per line (3):\n%s", len(lines), buf.String())
	}
	for _, want := range []string{"stretch 1:", "text", line, "200.0", "380.0", "1 run"} {
		if !strings.Contains(lines[0], want) {
			t.Errorf("stretch line %q lacks %q", lines[0], want)
		}
	}
	if !strings.Contains(lines[1], "tellings 1") || !strings.Contains(lines[1], "isLastSaid true") {
		t.Errorf("first line report %q lacks its tellings or last verdict", lines[1])
	}
	if !strings.Contains(lines[2], "tellings 0") || !strings.Contains(lines[2], "isLastSaid false") {
		t.Errorf("second line report %q lacks its tellings or last verdict", lines[2])
	}

	data, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	var rep HearReport
	if err := json.Unmarshal(data, &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Language != "zh" || len(rep.Stretches) != 1 || len(rep.Lines) != 2 {
		t.Fatalf("report = %+v", rep)
	}
	st := rep.Stretches[0]
	if st.StartAfterInviteMs != 200 || st.EndAfterInviteMs != 380 || st.Runs != 1 || st.Text != line {
		t.Errorf("stretch = %+v, want 200..380 ms, 1 run, the line's text", st)
	}
	if len(st.Says) != 1 || st.Says[0] != line {
		t.Errorf("stretch says = %q, want the closing line", st.Says)
	}
	if rep.Lines[0].Tellings != 1 || !rep.Lines[0].IsLastSaid || len(rep.Lines[0].WordsAfter) != 0 {
		t.Errorf("first line report = %+v, want one telling, last, no words after", rep.Lines[0])
	}
	if rep.Lines[1].Tellings != 0 || rep.Lines[1].IsLastSaid {
		t.Errorf("second line report = %+v, want no telling and not last", rep.Lines[1])
	}
}

func TestHearReadsTheDialogsKeptAudioFromARecord(t *testing.T) {
	dir := t.TempDir()
	wavPath := filepath.Join(dir, "kept.wav")
	if err := os.WriteFile(wavPath, toneWAV(), 0o644); err != nil {
		t.Fatal(err)
	}
	recordPath := filepath.Join(dir, "report.json")
	rep := calleesim.Report{Dialogs: []calleesim.DialogRecord{
		{CallID: "other-call", Number: "1"},
		{
			CallID: "the-call", Number: "2",
			DownlinkAudioFile: wavPath,
			Downlink: calleesim.Downlink{AudioRuns: []calleesim.AudioRun{
				{StartAfterInviteMs: 200, EndAfterInviteMs: 380, Frames: 10},
			}},
		},
	}}
	if err := rep.WriteFile(recordPath); err != nil {
		t.Fatal(err)
	}
	rec := &fakeBatchRecognizer{replies: []transcribe.BatchResult{{Text: "好的"}}}
	var buf bytes.Buffer
	err := Hear(context.Background(), HearOptions{
		RecordPath: recordPath,
		CallID:     "the-call",
		Language:   "zh",
		Lines:      []string{"好的"},
	}, rec, &buf)
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.reqs) != 1 {
		t.Fatalf("recognition requests = %d, want 1", len(rec.reqs))
	}
	if !strings.Contains(buf.String(), `text "好的"`) {
		t.Errorf("output %q lacks the recognised text", buf.String())
	}
	if !strings.Contains(buf.String(), "tellings 1") {
		t.Errorf("output %q lacks the line's telling", buf.String())
	}
}
