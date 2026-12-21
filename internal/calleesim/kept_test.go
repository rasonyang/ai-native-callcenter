// SPDX-License-Identifier: Apache-2.0

package calleesim

import (
	"context"
	"io"
	"log/slog"
	"math"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/partysim"
)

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

// TestKeptAudioOverSockets sends a silent lead, a tone, three seconds with no
// frame and a second tone, and checks the file the callee kept against the
// record's runs for both measurement paths: a TURNS dialog (the conversation's
// own kept audio) and a SILENCE dialog (the dialog's own).
func TestKeptAudioOverSockets(t *testing.T) {
	const (
		answerMs     = 300
		leadMs       = 400
		firstToneMs  = 400
		gap          = 3 * time.Second
		secondToneMs = 600
	)
	for _, tc := range []struct {
		name     string
		uplink   Uplink
		byeAfter *int
	}{
		{
			name: "TURNS",
			uplink: Uplink{Kind: UplinkTurns, Turns: []Turn{
				// A short tone after the first stretch makes the hang-up turn
				// current before the second tone; BOT_SPEAKING then waits for
				// that second run and hangs up after it.
				{When: "BOT_QUIET", AfterMs: 100, ToneMs: intp(20)},
				{When: "BOT_SPEAKING", AfterMs: 700, IsHangup: true},
			}},
		},
		{
			name:     "SILENCE",
			uplink:   Uplink{Kind: UplinkSilence},
			byeAfter: intp(7000),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			sim := startSim(t, loopback, scenarioOf(t, map[string][]Behaviour{
				"1": {{
					FinalAfterMs:   answerMs,
					ByeAfterMs:     tc.byeAfter,
					IsDownlinkKept: true,
					Uplink:         tc.uplink,
				}},
			}), func(c *Config) { c.OutDir = dir })

			uac := newUAC(t, loopback, sim.Addr(), "1")
			uac.invite()
			final := uac.waitFinal()
			if final.status != 200 {
				t.Fatalf("final = %d, want 200", final.status)
			}
			remote := remoteRTP(t, final)
			ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
			defer cancel()
			uac.sendDownlink(ctx, remote, leadMs*time.Millisecond, firstToneMs*time.Millisecond)
			time.Sleep(gap)
			uac.sendDownlink(ctx, remote, 0, secondToneMs*time.Millisecond)

			var rec DialogRecord
			if !within(20*time.Second, func() bool {
				rep := sim.Report()
				if len(rep.Dialogs) != 1 {
					return false
				}
				rec = rep.Dialogs[0]
				return rec.End != nil && rec.DownlinkAudioFile != ""
			}) {
				t.Fatalf("the dialog did not end and name its kept audio file: %+v", rec)
			}

			// One snapshot holds the record and the runs the file is checked
			// against.
			if len(rec.Downlink.AudioRuns) != 2 {
				t.Fatalf("runs = %+v, want 2", rec.Downlink.AudioRuns)
			}
			if got := filepath.Dir(rec.DownlinkAudioFile); got != dir {
				t.Errorf("kept audio path %q is in %q, want the run directory %q", rec.DownlinkAudioFile, got, dir)
			}
			wav, err := os.ReadFile(rec.DownlinkAudioFile)
			if err != nil {
				t.Fatalf("read kept audio: %v", err)
			}
			if len(wav) < 44 || string(wav[0:4]) != "RIFF" || string(wav[8:12]) != "WAVE" {
				t.Fatalf("kept file is not a RIFF/WAVE file")
			}
			if tag := uint16(wav[20]) | uint16(wav[21])<<8; tag != 1 {
				t.Errorf("format tag = %d, want 1 (PCM)", tag)
			}
			if channels := uint16(wav[22]) | uint16(wav[23])<<8; channels != 1 {
				t.Errorf("channels = %d, want 1", channels)
			}
			if rate := uint32(wav[24]) | uint32(wav[25])<<8 | uint32(wav[26])<<16 | uint32(wav[27])<<24; rate != 8000 {
				t.Errorf("rate = %d, want 8000", rate)
			}
			if bits := uint16(wav[34]) | uint16(wav[35])<<8; bits != 16 {
				t.Errorf("bits = %d, want 16", bits)
			}
			samples, err := readWAV(rec.DownlinkAudioFile)
			if err != nil {
				t.Fatalf("read kept WAV: %v", err)
			}
			first, second := rec.Downlink.AudioRuns[0], rec.Downlink.AudioRuns[1]
			firstStart := int(math.Round(first.StartAfterInviteMs * 8))
			firstEnd := int(math.Round(first.EndAfterInviteMs*8)) + mediaFrameSamples
			secondStart := int(math.Round(second.StartAfterInviteMs * 8))
			secondEnd := int(math.Round(second.EndAfterInviteMs*8)) + mediaFrameSamples
			if secondEnd > len(samples) {
				t.Fatalf("kept audio has %d samples, does not reach the second run's end (%d)", len(samples), secondEnd)
			}
			for i, span := range [][2]int{{firstStart, firstEnd}, {secondStart, secondEnd}} {
				if span[0] < 0 || span[1] > len(samples) || span[0] >= span[1] {
					t.Fatalf("run %d span %v is outside the %d samples", i, span, len(samples))
				}
				if rms := samplesRMS(samples[span[0]:span[1]]); rms <= partysim.SilenceRMS {
					t.Errorf("run %d's span (%d..%d) is %.1f, want above SilenceRMS %d", i, span[0], span[1], rms, partysim.SilenceRMS)
				}
			}
			if firstStart <= 0 {
				t.Fatalf("the first run starts at sample %d, want a silent lead before it", firstStart)
			}
			if rms := samplesRMS(samples[:firstStart]); rms > partysim.SilenceRMS {
				t.Errorf("samples before the first run are %.1f, want at or below SilenceRMS %d", rms, partysim.SilenceRMS)
			}
			if secondStart <= firstEnd {
				t.Fatalf("the second run starts at sample %d, not after the first run's end %d", secondStart, firstEnd)
			}
			if rms := samplesRMS(samples[firstEnd:secondStart]); rms > partysim.SilenceRMS {
				t.Errorf("samples between the two runs are %.1f, want at or below SilenceRMS %d", rms, partysim.SilenceRMS)
			}
		})
	}
}

const mediaFrameSamples = 160

// A dialog refused with 486, one cancelled while ringing and one whose
// behaviour does not ask keep no audio and name no file.
func TestNoKeptAudioWithoutMediaOrRequest(t *testing.T) {
	t.Run("refused with 486", func(t *testing.T) {
		dir := t.TempDir()
		sim := startSim(t, loopback, scenarioOf(t, map[string][]Behaviour{
			"1": {{FinalStatus: 486, IsDownlinkKept: true}},
		}), func(c *Config) { c.OutDir = dir })
		uac := newUAC(t, loopback, sim.Addr(), "1")
		uac.invite()
		if final := uac.waitFinal(); final.status != 486 {
			t.Fatalf("final = %d, want 486", final.status)
		}
		rec := only(t, sim.Report())
		if rec.DownlinkAudioFile != "" {
			t.Errorf("a refused dialog named a kept audio file: %q", rec.DownlinkAudioFile)
		}
		assertDirEmpty(t, dir)
	})

	t.Run("cancelled while ringing", func(t *testing.T) {
		dir := t.TempDir()
		sim := startSim(t, loopback, scenarioOf(t, map[string][]Behaviour{
			"1": {{Provisionals: []Provisional{{Status: 180}}, FinalAfterMs: 5000, IsDownlinkKept: true}},
		}), func(c *Config) { c.OutDir = dir })
		uac := newUAC(t, loopback, sim.Addr(), "1")
		uac.invite()
		uac.waitResponse(180, "INVITE")
		uac.cancel()
		uac.waitResponse(200, "CANCEL")
		uac.waitResponse(487, "INVITE")
		rec := only(t, sim.Report())
		if rec.End == nil || rec.End.Method != EndedWithCancel {
			t.Fatalf("end = %+v", rec.End)
		}
		if rec.DownlinkAudioFile != "" {
			t.Errorf("a cancelled dialog named a kept audio file: %q", rec.DownlinkAudioFile)
		}
		assertDirEmpty(t, dir)
	})

	t.Run("behaviour does not ask", func(t *testing.T) {
		dir := t.TempDir()
		sim := startSim(t, loopback, scenarioOf(t, map[string][]Behaviour{
			"1": {{FinalAfterMs: 300, Uplink: Uplink{Kind: UplinkSilence}}},
		}), func(c *Config) { c.OutDir = dir })
		uac := newUAC(t, loopback, sim.Addr(), "1")
		uac.invite()
		final := uac.waitFinal()
		if final.status != 200 {
			t.Fatalf("final = %d, want 200", final.status)
		}
		remote := remoteRTP(t, final)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		uac.sendDownlink(ctx, remote, 0, 200*time.Millisecond)
		if !within(5*time.Second, func() bool {
			r := sim.Report()
			return len(r.Dialogs) == 1 && r.Dialogs[0].Downlink.Frames > 0
		}) {
			t.Fatal("the simulator counted no downlink frame")
		}
		uac.bye()
		uac.waitResponse(200, "BYE")
		rec := only(t, sim.Report())
		if rec.End == nil || rec.End.By != EndedByCaller {
			t.Fatalf("end = %+v", rec.End)
		}
		if rec.DownlinkAudioFile != "" {
			t.Errorf("a dialog that did not ask named a kept audio file: %q", rec.DownlinkAudioFile)
		}
		assertDirEmpty(t, dir)
	})
}

func assertDirEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Errorf("the run directory holds %s, want no kept audio file", strings.Join(names, ", "))
	}
}

// A scenario that asks for kept audio on a simulator with no -out directory
// is refused at New, naming the number.
func TestKeptAudioWithoutADirectoryIsRefused(t *testing.T) {
	const number = "18688886672"
	_, err := New(Config{
		Addr: net.JoinHostPort(loopback, "0"),
		Scenario: scenarioOf(t, map[string][]Behaviour{
			number: {{IsDownlinkKept: true}},
		}),
	})
	if err == nil {
		t.Fatal("a scenario asking for kept audio started with no -out directory")
	}
	if !strings.Contains(err.Error(), number) {
		t.Errorf("error %q does not name the number %s", err.Error(), number)
	}
}

// A dialog Serve ends at shutdown has its file written before Serve returns.
func TestKeptAudioIsWrittenWhenServeEndsADialog(t *testing.T) {
	dir := t.TempDir()
	sim, err := New(Config{
		Addr: net.JoinHostPort(loopback, "0"),
		Scenario: scenarioOf(t, map[string][]Behaviour{
			"1": {{FinalAfterMs: 0, IsDownlinkKept: true, Uplink: Uplink{Kind: UplinkSilence}}},
		}),
		OutDir: dir,
		Log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- sim.Serve(ctx) }()

	uac := newUAC(t, loopback, sim.Addr(), "1")
	uac.invite()
	final := uac.waitFinal()
	if final.status != 200 {
		t.Fatalf("final = %d, want 200", final.status)
	}
	remote := remoteRTP(t, final)
	sctx, scancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer scancel()
	uac.sendDownlink(sctx, remote, 0, 400*time.Millisecond)
	if !within(5*time.Second, func() bool {
		r := sim.Report()
		return len(r.Dialogs) == 1 && r.Dialogs[0].Downlink.Frames >= 10
	}) {
		t.Fatal("the simulator counted fewer than 10 downlink frames")
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after cancel")
	}
	// No polling: the file and its name are complete when Serve returns.
	rec := only(t, sim.Report())
	if rec.DownlinkAudioFile == "" {
		t.Fatalf("Serve ended the dialog without naming its kept audio file: %+v", rec)
	}
	if _, err := readWAV(rec.DownlinkAudioFile); err != nil {
		t.Fatalf("kept audio after Serve: %v", err)
	}
	if len(rec.Downlink.AudioRuns) == 0 {
		t.Fatal("the dialog recorded no audio run")
	}
}
