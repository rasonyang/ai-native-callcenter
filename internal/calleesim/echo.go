// SPDX-License-Identifier: Apache-2.0

package calleesim

import (
	"math"
	"sync"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/media"
	"github.com/rasonyang/ai-native-callcenter/internal/voice"
)

// echoPath is the callee's loudspeaker: what the callee hears comes back in
// what it sends, later and quieter (Uplink.Echo). The receive loop feeds it
// (hear), the feed loop sends through it (send), and the send loop's tap asks
// it whose a frame was (isOwnFrame). All methods are safe on a nil path, which
// returns nothing.
type echoPath struct {
	law    media.Law
	delay  time.Duration
	gain   float64
	openAt time.Time // the echo is silent before it

	mu sync.Mutex
	// heard are the frames not sent back yet. The first waits until it is delay
	// old; from then on one leaves per tick, which the arrival jitter does not
	// move, but none a whole frame early: a frame lost on the way leaves a gap
	// and not a shorter delay.
	heard     []heardFrame
	isRunning bool
	// own says, for each frame queued on the session and not yet sent, whether
	// it carries the behaviour's own audio.
	own []bool
}

type heardFrame struct {
	samples []int16
	at      time.Time
}

func newEchoPath(law media.Law, echo *Echo, start time.Time) *echoPath {
	if echo == nil {
		return nil
	}
	return &echoPath{law: law, delay: ms(echo.DelayMs), gain: math.Pow(10, echo.LevelDb/20),
		openAt: start.Add(ms(echo.AfterMs))}
}

// hear takes one received frame; it keeps none of it.
func (e *echoPath) hear(frame []byte, at time.Time) {
	if e == nil {
		return
	}
	samples := e.law.Decode(nil, frame)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.heard = append(e.heard, heardFrame{samples: samples, at: at})
}

// send queues the tick's frame, nil for none, with the echo that is due mixed
// into it.
func (e *echoPath) send(session *voice.RTPSession, frame []byte, now time.Time) {
	if e == nil {
		if frame != nil {
			session.Send(frame)
		}
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	isOwn := frame != nil
	if frame = e.mixLocked(frame, now); frame != nil && session.Send(frame) {
		e.own = append(e.own, isOwn)
	}
}

func (e *echoPath) mixLocked(frame []byte, now time.Time) []byte {
	if len(e.heard) == 0 {
		e.isRunning = false
		return frame
	}
	due := e.heard[0].at.Add(e.delay)
	if e.isRunning {
		due = due.Add(-voice.FrameDuration)
	}
	if now.Before(due) {
		return frame
	}
	e.isRunning = true
	echo := e.heard[0].samples
	e.heard = e.heard[1:]
	if now.Before(e.openAt) {
		return frame
	}
	mixed := make([]int16, media.FrameSamples)
	if frame != nil {
		e.law.Decode(mixed[:0], frame)
	}
	for i := range min(len(mixed), len(echo)) {
		sum := float64(mixed[i]) + e.gain*float64(echo[i])
		mixed[i] = int16(max(math.MinInt16, min(math.MaxInt16, math.Round(sum))))
	}
	return e.law.Encode(nil, mixed)
}

// isOwnFrame reports whether the frame the send loop has just sent carries the
// behaviour's own audio rather than the echo alone. Called once per frame.
func (e *echoPath) isOwnFrame() bool {
	if e == nil {
		return true
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.own) == 0 {
		return false
	}
	isOwn := e.own[0]
	e.own = e.own[1:]
	return isOwn
}
