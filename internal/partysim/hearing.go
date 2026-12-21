// SPDX-License-Identifier: Apache-2.0

// Package partysim holds the conversation of the party at the other end of a
// call: the turns that follow the other side, each turn's audio, and the
// measurement of what was heard. It has no signalling and no clock of its own.
package partysim

import (
	"math"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/media"
)

// SilenceRMS is the linear level at or below which a frame counts as silence.
// G.711 silence decodes to zero, and a quiet line stays well under this; the
// quietest audible thing a scenario plays is far above it.
const SilenceRMS = 50

// AudioRunGapMs is the longest pause between two frames above silence that
// still belongs to one run: five frames, more than the jitter of a bridged
// path and less than any pause in speech a test would look for.
const AudioRunGapMs = 100

// energyWindowMs is the width of one energy bucket.
const energyWindowMs = 100

// FrameRMS is the root-mean-square level of one G.711 frame.
func FrameRMS(law media.Law, frame []byte) float64 {
	if len(frame) == 0 {
		return 0
	}
	var sum float64
	for _, s := range law.Decode(nil, frame) {
		sum += float64(s) * float64(s)
	}
	return math.Sqrt(sum / float64(len(frame)))
}

// Downlink is the audio the other side sent.
type Downlink struct {
	Frames int `json:"frames"`
	// Energy has one bucket per 100 ms window that held a frame, counted from
	// the INVITE.
	Energy []EnergyBucket `json:"energy"`
	// FirstAudioAfterAnswerMs runs from the answer to the first frame above
	// silence handled after it; absent when there was none. Its stamp is taken
	// when the simulator handles the frame, which on a starved simulator is
	// later than the frame's arrival.
	FirstAudioAfterAnswerMs *float64 `json:"firstAudioAfterAnswerMs,omitempty"`
	// AudioRuns are the stretches of frames above silence, in order, on the
	// monotonic clock counted from the INVITE: a run goes on while the next
	// such frame is handled within AudioRunGapMs of the last one. One
	// continuous line of speech is one run. The stamps are taken when the
	// simulator handles each frame; on a starved simulator a frame is handled
	// later than it arrived.
	AudioRuns []AudioRun `json:"audioRuns"`
}

// AudioRun is one stretch of audio above silence.
type AudioRun struct {
	// StartAfterInviteMs is when the run's first frame was handled and
	// EndAfterInviteMs when its last was, both stamped when the simulator
	// handles the frame, on its monotonic clock counted from the INVITE; on a
	// starved simulator that is later than the frame arrived.
	StartAfterInviteMs float64 `json:"startAfterInviteMs"`
	EndAfterInviteMs   float64 `json:"endAfterInviteMs"`
	Frames             int     `json:"frames"`
}

// EnergyBucket is the level of the frames received in one window.
type EnergyBucket struct {
	StartMs int     `json:"startMs"`
	Frames  int     `json:"frames"`
	MeanRMS float64 `json:"meanRms"`
	PeakRMS float64 `json:"peakRms"`

	sum float64
}

// AddFrame folds one received frame into the energy buckets.
func (d *Downlink) AddFrame(sinceInvite time.Duration, rms float64) {
	d.Frames++
	start := int(sinceInvite.Milliseconds()) / energyWindowMs * energyWindowMs
	if n := len(d.Energy); n == 0 || d.Energy[n-1].StartMs != start {
		d.Energy = append(d.Energy, EnergyBucket{StartMs: start})
	}
	b := &d.Energy[len(d.Energy)-1]
	b.Frames++
	b.sum += rms
	b.MeanRMS = b.sum / float64(b.Frames)
	if rms > b.PeakRMS {
		b.PeakRMS = rms
	}
}

// AddAudio folds one frame above silence, which was handled at afterInviteMs,
// into the runs.
func (d *Downlink) AddAudio(afterInviteMs float64) {
	if n := len(d.AudioRuns); n > 0 && afterInviteMs-d.AudioRuns[n-1].EndAfterInviteMs <= AudioRunGapMs {
		d.AudioRuns[n-1].EndAfterInviteMs = afterInviteMs
		d.AudioRuns[n-1].Frames++
		return
	}
	d.AudioRuns = append(d.AudioRuns, AudioRun{StartAfterInviteMs: afterInviteMs, EndAfterInviteMs: afterInviteMs, Frames: 1})
}
