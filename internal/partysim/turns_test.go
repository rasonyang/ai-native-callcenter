// SPDX-License-Identifier: Apache-2.0

package partysim

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/media"
)

var testBase = time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

func atMs(n float64) time.Time {
	return testBase.Add(time.Duration(n * float64(time.Millisecond)))
}

func loudFrame() []byte {
	samples := make([]int16, media.FrameSamples)
	for i := range samples {
		samples[i] = int16(8000 * math.Sin(2*math.Pi*440*float64(i)/media.RateTelephone))
	}
	return media.LawMu.Encode(nil, samples)
}

func silentFrame() []byte { return media.SilenceFrame(media.LawMu) }

func TestElapsedFiresOnTheFirstTickAtOrAfterItsMoment(t *testing.T) {
	c := NewConversation([]Turn{{When: TriggerElapsed, AfterMs: 100, ToneMs: 20}}, media.LawMu, 440, testBase, false)
	c.Start(testBase)
	for d := 0; d < 100; d += 20 {
		if f, h := c.Tick(atMs(float64(d))); f != nil || h {
			t.Fatalf("tick at %d ms fired before the 100 ms moment: frame %v hangup %v", d, f != nil, h)
		}
	}
	if f, h := c.Tick(atMs(100)); f == nil || h {
		t.Fatal("tick at the 100 ms moment did not fire the turn")
	}
}

func TestBotQuietFiresOnTheFirstTickAtOrAfterItsMoment(t *testing.T) {
	c := NewConversation([]Turn{{When: TriggerBotQuiet, AfterMs: 100, ToneMs: 20}}, media.LawMu, 440, testBase, false)
	c.Start(testBase)
	if f, _ := c.Tick(atMs(0)); f != nil {
		t.Fatal("fired before any audible frame")
	}
	if f, _ := c.Tick(atMs(20)); f != nil {
		t.Fatal("fired before any audible frame")
	}
	c.Hear(loudFrame(), atMs(40))
	for d := 60; d < 140; d += 20 {
		if f, h := c.Tick(atMs(float64(d))); f != nil || h {
			t.Fatalf("tick at %d ms fired before the 140 ms moment", d)
		}
	}
	if f, h := c.Tick(atMs(140)); f == nil || h {
		t.Fatal("tick at the 140 ms moment did not fire the turn")
	}
}

func TestBotSpeakingFiresOnTheFirstTickAtOrAfterItsMoment(t *testing.T) {
	c := NewConversation([]Turn{{When: TriggerBotSpeaking, AfterMs: 100, ToneMs: 20}}, media.LawMu, 440, testBase, false)
	c.Start(testBase)
	c.Hear(silentFrame(), atMs(10))
	if f, _ := c.Tick(atMs(20)); f != nil {
		t.Fatal("fired on a silent frame")
	}
	c.Hear(loudFrame(), atMs(40))
	for d := 60; d < 140; d += 20 {
		if f, h := c.Tick(atMs(float64(d))); f != nil || h {
			t.Fatalf("tick at %d ms fired before the 140 ms moment", d)
		}
	}
	if f, h := c.Tick(atMs(140)); f == nil || h {
		t.Fatal("tick at the 140 ms moment did not fire the turn")
	}
}

func TestBotQuietNeverFiresWhileAudibleOnEveryFrame(t *testing.T) {
	c := NewConversation([]Turn{{When: TriggerBotQuiet, AfterMs: 100, ToneMs: 20}}, media.LawMu, 440, testBase, false)
	c.Start(testBase)
	loud := loudFrame()
	var last time.Time
	for d := 0; d <= 60_000; d += 20 {
		last = atMs(float64(d))
		c.Hear(loud, last)
		if f, h := c.Tick(last); f != nil || h {
			t.Fatalf("fired at %d ms while audible on every frame", d)
		}
	}
	for d := 20; d < 100; d += 20 {
		if f, _ := c.Tick(last.Add(time.Duration(d) * time.Millisecond)); f != nil {
			t.Fatalf("fired %d ms after the last audible frame, before the 100 ms quiet", d)
		}
	}
	if f, _ := c.Tick(last.Add(100 * time.Millisecond)); f == nil {
		t.Fatal("did not fire 100 ms after the last audible frame")
	}
}

func TestBotQuietNeverFiresWithoutAudibleSinceTheTurnBecameCurrent(t *testing.T) {
	turns := []Turn{
		{When: TriggerElapsed, AfterMs: 0, ToneMs: 40}, // two frames
		{When: TriggerBotQuiet, AfterMs: 100, ToneMs: 20},
	}
	c := NewConversation(turns, media.LawMu, 440, testBase, false)
	c.Start(testBase)
	// Audible while the first turn is current, long before the second turn
	// becomes current at 20 ms.
	c.Hear(loudFrame(), atMs(0))
	c.Hear(loudFrame(), atMs(10))
	if f, _ := c.Tick(atMs(0)); f == nil {
		t.Fatal("the first turn's first frame was not handed out")
	}
	if f, _ := c.Tick(atMs(20)); f == nil {
		t.Fatal("the first turn's last frame was not handed out")
	}
	// No audible frame has been heard since the second turn became current.
	for d := 40; d <= 5000; d += 20 {
		if f, h := c.Tick(atMs(float64(d))); f != nil || h {
			t.Fatalf("fired at %d ms without an audible frame since the turn became current", d)
		}
	}
}

func TestBotSpeakingIgnoresARunAlreadyGoingOnAndShortGapsInsideARun(t *testing.T) {
	turns := []Turn{
		{When: TriggerElapsed, AfterMs: 0, ToneMs: 40}, // two frames
		{When: TriggerBotSpeaking, AfterMs: 100, ToneMs: 20},
	}
	c := NewConversation(turns, media.LawMu, 440, testBase, false)
	c.Start(testBase)
	loud := loudFrame()
	// A run begins while the first turn is current.
	c.Hear(loud, atMs(0))
	if f, _ := c.Tick(atMs(0)); f == nil {
		t.Fatal("the first turn's first frame was not handed out")
	}
	c.Hear(loud, atMs(10))
	if f, _ := c.Tick(atMs(20)); f == nil {
		t.Fatal("the first turn's last frame was not handed out")
	}
	// The second turn is now current. The run going on continues, also across
	// a gap shorter than AudioRunGapMs (50 to 120 ms is 70 ms).
	c.Hear(loud, atMs(50))
	for d := 40; d <= 100; d += 20 {
		if f, h := c.Tick(atMs(float64(d))); f != nil || h {
			t.Fatalf("fired at %d ms on the run that was already going on", d)
		}
	}
	c.Hear(loud, atMs(120))
	for d := 120; d <= 480; d += 20 {
		if f, h := c.Tick(atMs(float64(d))); f != nil || h {
			t.Fatalf("fired at %d ms on a gap of 70 ms inside the run", d)
		}
	}
	// A new run starts at 500 ms, after the 380 ms gap.
	c.Hear(loud, atMs(500))
	for d := 520; d < 600; d += 20 {
		if f, h := c.Tick(atMs(float64(d))); f != nil || h {
			t.Fatalf("fired at %d ms before 100 ms into the new run", d)
		}
	}
	if f, h := c.Tick(atMs(600)); f == nil || h {
		t.Fatal("did not fire 100 ms after the new run began")
	}
	heard := c.Heard()
	if len(heard.AudioRuns) != 2 || heard.AudioRuns[0].StartAfterInviteMs != 0 || heard.AudioRuns[1].StartAfterInviteMs != 500 {
		t.Fatalf("heard runs = %+v, want two runs starting at 0 and 500 ms", heard.AudioRuns)
	}
}

func TestTurnsRunInOrderOneAtATimeWithTheirFrameCounts(t *testing.T) {
	samples := make([]int16, 400) // two and a half frames: three frames, last padded
	turns := []Turn{
		{When: TriggerElapsed, AfterMs: 0, ToneMs: 60},       // 3 frames
		{When: TriggerElapsed, AfterMs: 0, ToneMs: 40},       // 2 frames
		{When: TriggerElapsed, AfterMs: 0, Samples: samples}, // 3 frames
		{When: TriggerElapsed, AfterMs: 20, ToneMs: 20},      // 1 frame
	}
	c := NewConversation(turns, media.LawMu, 440, testBase, false)
	c.Start(testBase)
	wantTicks := []int{0, 20, 40, 60, 80, 100, 120, 140, 160}
	gotTicks := []int{}
	for d := 0; d <= 780; d += 20 {
		f, h := c.Tick(atMs(float64(d)))
		if h {
			t.Fatalf("hang-up reported at %d ms in a scenario with no hang-up turn", d)
		}
		if f != nil {
			gotTicks = append(gotTicks, d)
		}
	}
	if len(gotTicks) != len(wantTicks) {
		t.Fatalf("frames handed out at %v, want %v", gotTicks, wantTicks)
	}
	for i := range wantTicks {
		if gotTicks[i] != wantTicks[i] {
			t.Fatalf("frames handed out at %v, want %v", gotTicks, wantTicks)
		}
	}
	if got := len(c.Turns()); got != 4 {
		t.Fatalf("turn records = %d, want 4", got)
	}
}

func TestHangUpTurnReportsOnceOnItsTick(t *testing.T) {
	turns := []Turn{
		{When: TriggerElapsed, AfterMs: 0, ToneMs: 40}, // two frames
		{When: TriggerBotQuiet, AfterMs: 100, IsHangup: true},
	}
	c := NewConversation(turns, media.LawMu, 440, testBase, false)
	c.Start(testBase)
	if f, _ := c.Tick(atMs(0)); f == nil {
		t.Fatal("first frame not handed out")
	}
	if f, _ := c.Tick(atMs(20)); f == nil {
		t.Fatal("last frame not handed out")
	}
	// The hang-up turn is current at 20 ms; with no audible frame since, it
	// never fires.
	for d := 40; d <= 1000; d += 20 {
		if _, h := c.Tick(atMs(float64(d))); h {
			t.Fatalf("hang-up reported at %d ms without an audible frame since it became current", d)
		}
	}
	c.Hear(loudFrame(), atMs(1000))
	for d := 1020; d < 1100; d += 20 {
		if _, h := c.Tick(atMs(float64(d))); h {
			t.Fatalf("hang-up reported at %d ms before the 1100 ms moment", d)
		}
	}
	if f, h := c.Tick(atMs(1100)); f != nil || !h {
		t.Fatalf("tick at the 1100 ms moment = frame %v, hangup %v; want hang-up only", f != nil, h)
	}
	for d := 1120; d <= 1300; d += 20 {
		if f, h := c.Tick(atMs(float64(d))); f != nil || h {
			t.Fatalf("tick at %d ms repeated the hang-up or a frame", d)
		}
	}
	recs := c.Turns()
	if len(recs) != 2 {
		t.Fatalf("turn records = %d, want 2", len(recs))
	}
	if recs[1].FiredAfterInviteMs != 1100 || recs[1].FirstFrameSentAfterInviteMs != nil || recs[1].LastFrameSentAfterInviteMs != nil {
		t.Errorf("hang-up record = %+v, want fired at 1100 ms with no sent stamps", recs[1])
	}
	data, err := json.Marshal(recs[1])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "firstFrameSentAfterInviteMs") || strings.Contains(string(data), "lastFrameSentAfterInviteMs") {
		t.Errorf("hang-up record JSON = %s, want no sent stamps", data)
	}
}

func TestTurnRecordStamps(t *testing.T) {
	turns := []Turn{
		{When: TriggerElapsed, AfterMs: 0, ToneMs: 60}, // 3 frames
		{When: TriggerElapsed, AfterMs: 0, ToneMs: 20}, // 1 frame
	}
	c := NewConversation(turns, media.LawMu, 440, testBase, false)
	c.Start(testBase)
	if f, _ := c.Tick(atMs(0)); f == nil {
		t.Fatal("frame 1 not handed out")
	}
	recs := c.Turns()
	if len(recs) != 1 || recs[0].FiredAfterInviteMs != 0 {
		t.Fatalf("after firing: %+v", recs)
	}
	if recs[0].FirstFrameSentAfterInviteMs != nil || recs[0].LastFrameSentAfterInviteMs != nil {
		t.Fatalf("sent stamps appeared before any frame left: %+v", recs[0])
	}
	c.FrameSent(atMs(60))
	recs = c.Turns()
	if recs[0].FirstFrameSentAfterInviteMs == nil || *recs[0].FirstFrameSentAfterInviteMs != 60 ||
		recs[0].LastFrameSentAfterInviteMs == nil || *recs[0].LastFrameSentAfterInviteMs != 60 {
		t.Fatalf("after the first sent frame: %+v", recs[0])
	}
	if f, _ := c.Tick(atMs(20)); f == nil {
		t.Fatal("frame 2 not handed out")
	}
	if f, _ := c.Tick(atMs(40)); f == nil {
		t.Fatal("frame 3 not handed out")
	}
	if f, _ := c.Tick(atMs(60)); f == nil {
		t.Fatal("turn 2's frame not handed out")
	}
	c.FrameSent(atMs(80))
	c.FrameSent(atMs(100))
	c.FrameSent(atMs(120))
	recs = c.Turns()
	if len(recs) != 2 {
		t.Fatalf("turn records = %d, want 2", len(recs))
	}
	for i, r := range recs {
		if r.FirstFrameSentAfterInviteMs == nil || r.LastFrameSentAfterInviteMs == nil {
			t.Fatalf("turn %d has no sent stamps: %+v", i, r)
		}
		if r.FiredAfterInviteMs > *r.FirstFrameSentAfterInviteMs {
			t.Errorf("turn %d fired at %v ms, after its first sent frame at %v ms", i, r.FiredAfterInviteMs, *r.FirstFrameSentAfterInviteMs)
		}
		if *r.LastFrameSentAfterInviteMs < *r.FirstFrameSentAfterInviteMs {
			t.Errorf("turn %d last sent frame %v ms before first %v ms", i, *r.LastFrameSentAfterInviteMs, *r.FirstFrameSentAfterInviteMs)
		}
	}
	if *recs[0].FirstFrameSentAfterInviteMs != 60 || *recs[0].LastFrameSentAfterInviteMs != 100 {
		t.Errorf("turn 0 sent stamps = %v..%v, want 60..100", *recs[0].FirstFrameSentAfterInviteMs, *recs[0].LastFrameSentAfterInviteMs)
	}
	if *recs[1].FirstFrameSentAfterInviteMs != 120 || *recs[1].LastFrameSentAfterInviteMs != 120 {
		t.Errorf("turn 1 sent stamps = %v..%v, want 120..120", *recs[1].FirstFrameSentAfterInviteMs, *recs[1].LastFrameSentAfterInviteMs)
	}
	data, err := json.Marshal(recs)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"firedAfterInviteMs"`, `"firstFrameSentAfterInviteMs"`, `"lastFrameSentAfterInviteMs"`} {
		if !strings.Contains(string(data), key) {
			t.Errorf("record JSON %s lacks %s", data, key)
		}
	}
}
