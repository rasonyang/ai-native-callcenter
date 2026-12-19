// SPDX-License-Identifier: Apache-2.0

package calleesim

import (
	"context"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/media"
)

func TestBurstSourceSoundsOnlyInsideItsBursts(t *testing.T) {
	src := newBurstSource(media.LawMu, 300, []Burst{{AtMs: 100, DurationMs: 60}, {AtMs: 500, DurationMs: 20}})
	for _, c := range []struct {
		at   time.Duration
		want bool
	}{
		{0, false}, {99 * time.Millisecond, false},
		{100 * time.Millisecond, true}, {159 * time.Millisecond, true}, {160 * time.Millisecond, false},
		{499 * time.Millisecond, false}, {500 * time.Millisecond, true}, {520 * time.Millisecond, false},
		{time.Hour, false},
	} {
		frame := src.frameAt(c.at)
		if got := frame != nil; got != c.want {
			t.Errorf("at %v: a frame was sent = %v, want %v", c.at, got, c.want)
			continue
		}
		if frame != nil && frameRMS(media.LawMu, frame) <= silenceRMS {
			t.Errorf("at %v: the burst's frame is silent", c.at)
		}
	}
}

func TestBurstsScenarioIsValidated(t *testing.T) {
	good := Behaviour{Uplink: Uplink{Kind: UplinkBursts, Bursts: []Burst{{AtMs: 0, DurationMs: 20}}}}
	if err := good.validate(); err != nil {
		t.Fatalf("a valid BURSTS uplink was refused: %v", err)
	}
	for name, up := range map[string]Uplink{
		"no bursts":        {Kind: UplinkBursts},
		"negative at":      {Kind: UplinkBursts, Bursts: []Burst{{AtMs: -1, DurationMs: 20}}},
		"zero duration":    {Kind: UplinkBursts, Bursts: []Burst{{AtMs: 0}}},
		"bursts on a tone": {Kind: UplinkTone, Bursts: []Burst{{AtMs: 0, DurationMs: 20}}},
	} {
		b := Behaviour{Uplink: up}
		if err := b.validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestAudioRunsSplitOnAPauseAndIgnoreJitter(t *testing.T) {
	var d Downlink
	for _, at := range []float64{1000, 1020, 1040, 1130, 1150} { // 90 ms gap: one run
		d.addAudio(at)
	}
	for _, at := range []float64{1400, 1420} { // 250 ms gap: a new run
		d.addAudio(at)
	}
	want := []AudioRun{
		{StartAfterInviteMs: 1000, EndAfterInviteMs: 1150, Frames: 5},
		{StartAfterInviteMs: 1400, EndAfterInviteMs: 1420, Frames: 2},
	}
	if len(d.AudioRuns) != len(want) {
		t.Fatalf("runs = %+v, want %+v", d.AudioRuns, want)
	}
	for i := range want {
		if d.AudioRuns[i] != want[i] {
			t.Errorf("run %d = %+v, want %+v", i, d.AudioRuns[i], want[i])
		}
	}
}

// A callee with a BURSTS uplink sends its tone where the scenario says, timed
// from the moment media started, which the record states.
func TestBurstsUplinkIsTimedFromMediaStart(t *testing.T) {
	sim := startSim(t, loopback, scenarioOf(t, map[string][]Behaviour{"1": {{
		Uplink: Uplink{Kind: UplinkBursts, Bursts: []Burst{{AtMs: 300, DurationMs: 1500}}},
	}}}), nil)
	uac := newUAC(t, loopback, sim.Addr(), "1")
	uac.invite()
	uac.waitFinal()
	uac.ack()

	// Wait until at least 20 loud frames were heard and 20 quiet frames
	// followed the last loud one. Requiring the loud count here keeps a 1 s
	// feed() hold mid-burst from ending the wait early on its silence padding.
	var loud, quietTail int
	count := func() {
		loud, quietTail = 0, 0
		for i, f := range uac.uplinkFrames() {
			if f.rms > silenceRMS {
				loud++
				quietTail = 0
			} else if i > 0 {
				quietTail++
			}
		}
	}
	if !within(5*time.Second, func() bool {
		count()
		return loud >= 20 && quietTail >= 20
	}) {
		t.Fatalf("loud frames = %d, quiet tail = %d after a 5 s drain, want at least 20 loud frames and 20 quiet frames after the last loud one", loud, quietTail)
	}
	rec := only(t, sim.Report())
	if rec.UplinkStartedAfterInviteMs == nil {
		t.Fatal("the record does not say when the uplink started")
	}
	// The first frame sent is the burst's, not the silence the session sent
	// before it: it cannot leave before the burst is due at 300 ms.
	if sent := rec.UplinkFirstFrameSentAfterInviteMs; sent == nil {
		t.Error("the record does not say when the first uplink frame was sent")
	} else if gap := *sent - *rec.UplinkStartedAfterInviteMs; gap < 300 {
		t.Errorf("the first uplink frame was sent %.1f ms after the uplink started, before the burst due at 300 ms", gap)
	}
	count()
	// 1500 ms of tone is 75 frames; feed() decides each from the clock, so a
	// tick the runtime dropped is a frame never sent, but it never sends more
	// than one frame per tick. The two extra frames above 75 cover the edges.
	if loud > 1500/20+2 {
		t.Errorf("loud frames = %d, want at most %d for a 1500 ms burst", loud, 1500/20+2)
	}
}

func TestDownlinkAudioRunsAreRecorded(t *testing.T) {
	sim := startSim(t, loopback, scenarioOf(t, map[string][]Behaviour{"1": {{}}}), nil)
	uac := newUAC(t, loopback, sim.Addr(), "1")
	uac.invite()
	final := uac.waitFinal()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, toneSent := uac.sendDownlink(ctx, remoteRTP(t, final), 300*time.Millisecond, 500*time.Millisecond)
	// A sender starved of CPU can pause for more than a run's 100 ms gap, so
	// how the audio splits into runs is not asserted here (the unit test above
	// owns that); the runs together must cover the tone frames the sender
	// actually got onto the socket, after the silence.
	var runs []AudioRun
	frames := func() (n int) {
		for _, r := range runs {
			n += r.Frames
		}
		return n
	}
	want := max(1, toneSent*4/5)
	if !within(5*time.Second, func() bool {
		runs = only(t, sim.Report()).Downlink.AudioRuns
		return frames() >= want
	}) {
		t.Fatalf("runs hold %d frames after a 5 s drain, want at least %d of the %d tone frames sent", frames(), want, toneSent)
	}
	first, last := runs[0], runs[len(runs)-1]
	// Floors, not ceilings: the first tone frame is frame 16, so it cannot
	// leave before 300 ms after the INVITE (tick 16 is at 320 ms); and the
	// last frame the runs hold is at least tone frame F, which left no earlier
	// than tick 15+F, so its EndAfterInviteMs is at least 300 + 20*F.
	if first.StartAfterInviteMs < 300 {
		t.Errorf("first run starts at %.1f ms after the INVITE, want at least 300 ms (the 300 ms of silence)", first.StartAfterInviteMs)
	}
	if wantEnd := float64(300 + 20*frames()); last.EndAfterInviteMs < wantEnd {
		t.Errorf("last run ends at %.1f ms after the INVITE, want at least %.0f ms for the %d frames held", last.EndAfterInviteMs, wantEnd, frames())
	}
}
