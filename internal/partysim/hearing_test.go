// SPDX-License-Identifier: Apache-2.0

package partysim

import "testing"

func TestAudioRunsSplitOnAPauseAndIgnoreJitter(t *testing.T) {
	var d Downlink
	for _, at := range []float64{1000, 1020, 1040, 1130, 1150} { // 90 ms gap: one run
		d.AddAudio(at)
	}
	for _, at := range []float64{1400, 1420} { // 250 ms gap: a new run
		d.AddAudio(at)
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

func TestEnergyBucketsAverageAndPeak(t *testing.T) {
	var d Downlink
	d.AddFrame(1200*1000000, 10)
	d.AddFrame(1240*1000000, 30)
	if d.Frames != 2 || len(d.Energy) != 1 {
		t.Fatalf("frames = %d, buckets = %+v", d.Frames, d.Energy)
	}
	b := d.Energy[0]
	if b.StartMs != 1200 || b.Frames != 2 || b.MeanRMS != 20 || b.PeakRMS != 30 {
		t.Errorf("bucket = %+v, want start 1200, 2 frames, mean 20, peak 30", b)
	}
}
