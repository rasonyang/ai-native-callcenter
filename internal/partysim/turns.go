// SPDX-License-Identifier: Apache-2.0

package partysim

import (
	"math"
	"sync"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/media"
)

// Trigger says when a turn starts, relative to what the party heard.
type Trigger string

const (
	// TriggerBotQuiet fires afterMs after the last audible frame, once at
	// least one audible frame was heard since the turn became current.
	TriggerBotQuiet Trigger = "BOT_QUIET"
	// TriggerBotSpeaking fires afterMs after the start of the first audible
	// run that begins after the turn became current.
	TriggerBotSpeaking Trigger = "BOT_SPEAKING"
	// TriggerElapsed fires afterMs after the turn became current.
	TriggerElapsed Trigger = "ELAPSED"
)

// Turn is one turn of a conversation: when it starts and what it plays.
// Exactly one of ToneMs, Samples and IsHangup is set.
type Turn struct {
	When    Trigger
	AfterMs int
	// ToneMs is the length of a tone turn, played at the conversation's
	// frequency. It hands out ToneMs / 20 frames.
	ToneMs int
	// Samples is the loaded 8 kHz mono audio of a file or text turn.
	Samples []int16
	// IsHangup marks a hang-up turn, which plays no audio.
	IsHangup bool
}

// TurnRecord is what the record keeps of one turn that started.
type TurnRecord struct {
	FiredAfterInviteMs          float64  `json:"firedAfterInviteMs"`
	FirstFrameSentAfterInviteMs *float64 `json:"firstFrameSentAfterInviteMs,omitempty"`
	LastFrameSentAfterInviteMs  *float64 `json:"lastFrameSentAfterInviteMs,omitempty"`
}

// Conversation is one call's party: the turns in order, the audio of each,
// and the measurement of what was heard. Every method takes the time as an
// argument; the zero of the record's times is the time passed to
// NewConversation.
type Conversation struct {
	law         media.Law
	frequencyHz int
	zero        time.Time

	mu      sync.Mutex
	turns   []turnState
	heard   Downlink
	kept    *KeptAudio
	started bool
	// current is the index of the turn that is current, or -1 when there is
	// none (before media starts, or after the last turn).
	current int

	// State of the current turn's trigger, reset when another turn becomes
	// current.
	currentAt           time.Time
	audibleSinceCurrent bool
	lastAudibleAt       time.Time
	runFound            bool
	runStartAt          time.Time

	// sentTurn and sentInTurn map each non-nil frame that left, in order, to
	// the turn that queued it.
	sentTurn   int
	sentInTurn int
}

type turnState struct {
	turn   Turn
	frames [][]byte
	fired  bool
	handed int
	record TurnRecord
}

// NewConversation prepares a call's party. turns are in playing order,
// Samples are already loaded, law is the negotiated codec, zero is the zero
// of every record stamp and keepDownlink keeps the audio it hears as a WAV
// (KeptWAV).
func NewConversation(turns []Turn, law media.Law, frequencyHz int, zero time.Time, keepDownlink bool) *Conversation {
	if frequencyHz <= 0 {
		frequencyHz = 440
	}
	c := &Conversation{law: law, frequencyHz: frequencyHz, zero: zero, current: -1}
	if keepDownlink {
		c.kept = NewKeptAudio(law)
	}
	c.turns = make([]turnState, len(turns))
	for i, turn := range turns {
		var frames [][]byte
		switch {
		case turn.IsHangup:
		case turn.ToneMs > 0:
			frames = toneFrames(law, frequencyHz, turn.ToneMs/20)
		default:
			frames = encodeFrames(law, turn.Samples)
		}
		c.turns[i] = turnState{turn: turn, frames: frames}
	}
	return c
}

// Start marks media start: the first turn becomes current at at.
func (c *Conversation) Start(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.started {
		return
	}
	c.started = true
	if len(c.turns) == 0 {
		return
	}
	c.current = 0
	c.currentAt = at
	c.resetTrigger()
}

// Hear folds one received frame, handled at at, into the measurement and the
// current turn's trigger.
func (c *Conversation) Hear(frame []byte, at time.Time) {
	rms := FrameRMS(c.law, frame)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.kept != nil {
		c.kept.AddFrame(frame, c.millis(at))
	}
	c.heard.AddFrame(at.Sub(c.zero), rms)
	if rms <= SilenceRMS {
		return
	}
	ms := c.millis(at)
	runsBefore := len(c.heard.AudioRuns)
	c.heard.AddAudio(ms)
	newRun := len(c.heard.AudioRuns) > runsBefore
	if c.current < 0 || c.current >= len(c.turns) {
		return
	}
	ts := &c.turns[c.current]
	if ts.fired {
		return
	}
	c.audibleSinceCurrent = true
	c.lastAudibleAt = at
	if ts.turn.When == TriggerBotSpeaking && !c.runFound && newRun && !at.Before(c.currentAt) {
		c.runFound = true
		c.runStartAt = at
	}
}

// Tick is called on each 20 ms tick at at. It answers with the frame to send
// and whether to hang up. A hang-up is reported once, on the tick it fires.
func (c *Conversation) Tick(at time.Time) (frame []byte, isHangup bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.started || c.current < 0 || c.current >= len(c.turns) {
		return nil, false
	}
	ts := &c.turns[c.current]
	if !ts.fired {
		if !c.triggerReached(ts, at) {
			return nil, false
		}
		ts.fired = true
		ts.record.FiredAfterInviteMs = c.millis(at)
		if ts.turn.IsHangup {
			c.current = -1
			return nil, true
		}
		if len(ts.frames) == 0 {
			c.advance(at)
			return nil, false
		}
	}
	if ts.handed >= len(ts.frames) {
		c.advance(at)
		return nil, false
	}
	frame = ts.frames[ts.handed]
	ts.handed++
	if ts.handed == len(ts.frames) {
		c.advance(at)
	}
	return frame, false
}

// FrameSent records every non-nil frame that left the send loop, at its send
// time. It maps the frames, in order, to the turns that queued them.
func (c *Conversation) FrameSent(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for c.sentTurn < len(c.turns) {
		ts := &c.turns[c.sentTurn]
		if c.sentInTurn < len(ts.frames) {
			ms := c.millis(at)
			if ts.record.FirstFrameSentAfterInviteMs == nil {
				v := ms
				ts.record.FirstFrameSentAfterInviteMs = &v
			}
			v := ms
			ts.record.LastFrameSentAfterInviteMs = &v
			c.sentInTurn++
			if c.sentInTurn == len(ts.frames) {
				c.sentTurn++
				c.sentInTurn = 0
			}
			return
		}
		c.sentTurn++
		c.sentInTurn = 0
	}
}

// Turns answers with the record of every turn that started, in order.
func (c *Conversation) Turns() []TurnRecord {
	_, turns := c.Snapshot()
	return turns
}

// Heard answers with a snapshot of the received audio's measurement.
func (c *Conversation) Heard() Downlink {
	heard, _ := c.Snapshot()
	return heard
}

// KeptWAV answers with the 8 kHz mono 16-bit WAV of the audio handled, sample
// 0 at the conversation's zero (the INVITE), or nil when no frame was handled.
func (c *Conversation) KeptWAV() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.kept == nil {
		return nil
	}
	return c.kept.WAV()
}

// Snapshot answers with the heard audio and the turn records from one reading
// of the conversation's state.
func (c *Conversation) Snapshot() (Downlink, []TurnRecord) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.heard
	out.Energy = append([]EnergyBucket{}, c.heard.Energy...)
	out.AudioRuns = append([]AudioRun{}, c.heard.AudioRuns...)
	if c.heard.FirstAudioAfterAnswerMs != nil {
		v := *c.heard.FirstAudioAfterAnswerMs
		out.FirstAudioAfterAnswerMs = &v
	}
	turns := []TurnRecord{}
	for i := range c.turns {
		if !c.turns[i].fired {
			continue
		}
		turns = append(turns, copyTurnRecord(c.turns[i].record))
	}
	return out, turns
}

func copyTurnRecord(r TurnRecord) TurnRecord {
	out := TurnRecord{FiredAfterInviteMs: r.FiredAfterInviteMs}
	if r.FirstFrameSentAfterInviteMs != nil {
		v := *r.FirstFrameSentAfterInviteMs
		out.FirstFrameSentAfterInviteMs = &v
	}
	if r.LastFrameSentAfterInviteMs != nil {
		v := *r.LastFrameSentAfterInviteMs
		out.LastFrameSentAfterInviteMs = &v
	}
	return out
}

// triggerReached reports whether the current turn's trigger is due at at.
func (c *Conversation) triggerReached(ts *turnState, at time.Time) bool {
	var moment time.Time
	switch ts.turn.When {
	case TriggerElapsed:
		moment = c.currentAt.Add(ms(ts.turn.AfterMs))
	case TriggerBotQuiet:
		if !c.audibleSinceCurrent {
			return false
		}
		moment = c.lastAudibleAt.Add(ms(ts.turn.AfterMs))
	case TriggerBotSpeaking:
		if !c.runFound {
			return false
		}
		moment = c.runStartAt.Add(ms(ts.turn.AfterMs))
	default:
		return false
	}
	return !at.Before(moment)
}

func (c *Conversation) advance(at time.Time) {
	c.current++
	if c.current >= len(c.turns) {
		c.current = -1
		return
	}
	c.currentAt = at
	c.resetTrigger()
}

func (c *Conversation) resetTrigger() {
	c.audibleSinceCurrent = false
	c.lastAudibleAt = time.Time{}
	c.runFound = false
	c.runStartAt = time.Time{}
}

func (c *Conversation) millis(at time.Time) float64 {
	return float64(at.Sub(c.zero)) / float64(time.Millisecond)
}

func ms(n int) time.Duration { return time.Duration(n) * time.Millisecond }

func toneFrames(law media.Law, frequencyHz, n int) [][]byte {
	if n <= 0 {
		return nil
	}
	samples := make([]int16, n*media.FrameSamples)
	for i := range samples {
		samples[i] = int16(8000 * math.Sin(2*math.Pi*float64(frequencyHz)*float64(i)/media.RateTelephone))
	}
	return encodeFrames(law, samples)
}

func encodeFrames(law media.Law, samples []int16) [][]byte {
	if len(samples) == 0 {
		return nil
	}
	n := (len(samples) + media.FrameSamples - 1) / media.FrameSamples
	frames := make([][]byte, n)
	for i := range n {
		chunk := make([]int16, media.FrameSamples)
		copy(chunk, samples[i*media.FrameSamples:min((i+1)*media.FrameSamples, len(samples))])
		frames[i] = law.Encode(nil, chunk)
	}
	return frames
}
