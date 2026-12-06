// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/media"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

//
// The silence limit (#798, AICC_BOT_SILENCE_LIMIT): neither side audible for
// the limit ends the call as SILENCE_LIMIT, with no line asked for.
//

const testSilenceLimit = 30 * time.Second

type silenceHarness struct {
	*limitHarness
	clock *manualClock
}

func newSilenceHarness(t *testing.T) *silenceHarness {
	t.Helper()
	h := &silenceHarness{limitHarness: newLimitHarness(t, limitSetup{hasClosingTarget: true}), clock: &manualClock{}}
	h.o.cfg.SilenceLimit = testSilenceLimit
	h.o.budgetAfter = h.clock.after
	return h
}

// silentFor makes the call's last activity d ago: nothing audible, nothing said.
func (h *silenceHarness) silentFor(d time.Duration) {
	h.session.silence.botAudibleEnd.Store(0)
	h.session.silence.callerActive.Store(0)
	h.session.silence.reset(time.Now().Add(-d))
}

func (h *silenceHarness) due() <-chan time.Time {
	return h.o.onSilenceDue(context.Background(), testSilenceLimit, h.session, h.actions, h.recorder, h.log)
}

func (h *silenceHarness) queuedFrames() int {
	h.session.mu.Lock()
	defer h.session.mu.Unlock()
	return h.session.framesQueued
}

func (h *silenceHarness) isHungUp() bool { return h.session.isClosed() }

func silenceLimitCount(t *testing.T) int64 {
	t.Helper()
	return readCounter(t, "aicc_bot_silence_limit_calls_total", "provider")["openai"]
}

func (h *silenceHarness) wantHungUpAsSilence(t *testing.T, before int64) {
	t.Helper()
	if !h.isHungUp() {
		t.Fatal("the call was not hung up")
	}
	if got := h.sw.variable("aicc_bot_finished"); got != "SILENCE_LIMIT" {
		t.Errorf("aicc_bot_finished = %q, want SILENCE_LIMIT", got)
	}
	if h.recorder.hangupCause != hangupCauseSilenceLimit || !h.recorder.isSilenceLimited {
		t.Errorf("recorder cause = %q, limited = %v", h.recorder.hangupCause, h.recorder.isSilenceLimited)
	}
	if !h.actions.isEndingDecided() {
		t.Error("the ending was not locked")
	}
	if got := silenceLimitCount(t) - before; got != 1 {
		t.Errorf("silence limit counter rose by %d, want 1", got)
	}
	if cues := h.model.recordedUserText(); len(cues) != 0 {
		t.Errorf("cues sent = %v; the limit asks the model for nothing", cues)
	}
}

// Both sides silent for the limit, through drive: the call is hung up and no
// line is asked for.
func TestSilenceLimitHangsUpASilentCallThroughDrive(t *testing.T) {
	h := newSilenceHarness(t)
	before := silenceLimitCount(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.o.drive(t.Context(), h.session, h.runtime, h.actions, h.recorder,
			sessionBudget{wrapUpAfter: 240 * time.Second, limitAfter: 300 * time.Second, floorWait: actionGraceCap}, h.log)
	}()

	waitUntil(t, "the silence look", func() bool { return h.clock.hasWait(testSilenceLimit) })
	h.silentFor(testSilenceLimit + time.Second)
	h.clock.fire(t, testSilenceLimit)

	waitUntil(t, "the hangup", h.isHungUp)
	h.wantHungUpAsSilence(t, before)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("drive did not return after the hangup")
	}
}

func (c *manualClock) hasWait(d time.Duration) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, w := range c.waits {
		if w.d == d {
			return true
		}
	}
	return false
}

func TestSilenceLimitIsNotDueBeforeTheLimit(t *testing.T) {
	h := newSilenceHarness(t)
	h.silentFor(testSilenceLimit - 5*time.Second)
	if next := h.due(); next == nil {
		t.Fatal("no next look; the call was ended early")
	}
	if h.isHungUp() {
		t.Fatal("hung up before the limit")
	}
	if !h.clock.hasWaitBetween(4*time.Second, 6*time.Second) {
		t.Errorf("waits = %v, want a look in about 5 s", h.clock.waits)
	}
}

func (c *manualClock) hasWaitBetween(lo, hi time.Duration) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, w := range c.waits {
		if w.d >= lo && w.d <= hi {
			return true
		}
	}
	return false
}

// Audible bot audio moves the start of the silence: a frame queued now ends a
// moment from now, and the clock counts from there.
func TestSilenceLimitCountsAudibleBotAudioFromWhereItEnds(t *testing.T) {
	h := newSilenceHarness(t)
	h.silentFor(testSilenceLimit + 10*time.Second)

	h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	h.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: audibleFrame()}
	waitUntil(t, "the frame to be queued", func() bool {
		return time.Since(h.session.silence.lastActivity()) < time.Second
	})
	if next := h.due(); next == nil || h.isHungUp() {
		t.Fatal("the call was ended within the limit of audible bot audio")
	}
}

// A frame that is only the law's silence is not a sign of life: a provider
// streaming digital silence does not keep the call.
func TestSilenceLimitIgnoresDigitalSilenceFromTheBot(t *testing.T) {
	h := newSilenceHarness(t)
	before := silenceLimitCount(t)
	h.silentFor(testSilenceLimit + time.Second)

	h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	quiet := make([]byte, media.FrameSamples)
	for i := range quiet {
		quiet[i] = media.LawMu.Silence()
	}
	h.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: quiet}
	waitUntil(t, "the silent frame to be queued", func() bool { return h.queuedFrames() > 0 })

	if next := h.due(); next != nil {
		t.Fatal("the call went on over digital silence")
	}
	h.wantHungUpAsSilence(t, before)
}

// A line that plays until t resets the clock to t, not to when it was queued.
func TestSilenceLimitCountsFromTheEndOfAPlayingLine(t *testing.T) {
	h := newSilenceHarness(t)
	h.silentFor(2 * testSilenceLimit)
	h.session.silence.noteBotAudible(time.Now().Add(20 * time.Second))
	next := h.due()
	if next == nil || h.isHungUp() {
		t.Fatal("ended while a line was still playing")
	}
	// 20 s of line left plus the limit: the next look is the whole limit and
	// more away.
	if !h.clock.hasWaitBetween(testSilenceLimit+15*time.Second, testSilenceLimit+21*time.Second) {
		t.Errorf("waits = %v, want a look about the limit after the line ends", h.clock.waits)
	}
}

func TestSilenceLimitIsResetByEachKindOfCallerActivity(t *testing.T) {
	for _, tc := range []struct {
		name string
		do   func(h *silenceHarness)
	}{
		{"speech starting", func(h *silenceHarness) {
			h.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: "i1"}
		}},
		{"speech stopping", func(h *silenceHarness) {
			h.model.events <- provider.Event{Type: provider.EventTypeSpeechStopped, ItemID: "i1"}
		}},
		{"a final transcript with words", func(h *silenceHarness) {
			h.session.noteCallerFinal("i1", "hello there", false)
		}},
		{"a keypress", func(h *silenceHarness) {
			h.session.leg.(*fakeLeg).digits <- "5"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newSilenceHarness(t)
			h.silentFor(testSilenceLimit + 10*time.Second)
			tc.do(h)
			waitUntil(t, "the activity to be noted", func() bool {
				return time.Since(h.session.silence.lastActivity()) < time.Second
			})
			if next := h.due(); next == nil || h.isHungUp() {
				t.Fatal("the call was ended right after the caller did something")
			}
		})
	}
}

func TestSilenceLimitIgnoresABlankTranscript(t *testing.T) {
	h := newSilenceHarness(t)
	h.silentFor(testSilenceLimit + time.Second)
	h.session.noteCallerFinal("i1", "   ", false)
	if h.session.silence.callerActive.Load() != 0 {
		t.Error("a blank final counted as caller activity")
	}
}

func TestSilenceLimitWaitsOutAnArmedEnding(t *testing.T) {
	h := newSilenceHarness(t)
	h.silentFor(testSilenceLimit + time.Second)
	h.actions.arm(context.Background(), func() {})
	if next := h.due(); next == nil || h.isHungUp() {
		t.Fatal("ended over an armed ending")
	}
	// The span the other ending took is not silence: the clock started over.
	if since := time.Since(h.session.silence.lastActivity()); since > time.Second {
		t.Errorf("clock was not restarted: last activity %s ago", since)
	}
	if !h.clock.hasWait(testSilenceLimit) {
		t.Errorf("waits = %v, want a full limit's look", h.clock.waits)
	}
}

func TestSilenceLimitWaitsOutASettlingHandover(t *testing.T) {
	h := newSilenceHarness(t)
	h.silentFor(testSilenceLimit + time.Second)
	h.actions.mu.Lock()
	h.actions.isHandingOver = true
	h.actions.mu.Unlock()
	if next := h.due(); next == nil || h.isHungUp() {
		t.Fatal("ended over a transfer being settled")
	}
}

func TestSilenceLimitWaitsOutAnEndingAlreadyDecided(t *testing.T) {
	h := newSilenceHarness(t)
	h.silentFor(testSilenceLimit + time.Second)
	h.actions.lockEnding()
	if next := h.due(); next == nil || h.isHungUp() {
		t.Fatal("ended over an ending already decided")
	}
}

func TestSilenceLimitWaitsOutTheCallerFirstListen(t *testing.T) {
	h := newSilenceHarness(t)
	h.silentFor(testSilenceLimit + time.Second)
	h.session.isListening.Store(true)
	if next := h.due(); next == nil || h.isHungUp() {
		t.Fatal("ended while the call was still listening for the callee's greeting")
	}
	h.session.isListening.Store(false)
	if since := time.Since(h.session.silence.lastActivity()); since > time.Second {
		t.Errorf("the clock was not restarted at the listen: last activity %s ago", since)
	}
}

// It runs once: a second look after the hangup finds the call over and does
// not count it again.
func TestSilenceLimitRunsOnce(t *testing.T) {
	h := newSilenceHarness(t)
	before := silenceLimitCount(t)
	h.silentFor(testSilenceLimit + time.Second)
	if next := h.due(); next != nil {
		t.Fatal("a next look after the hangup")
	}
	if next := h.due(); next != nil {
		t.Fatal("a next look on a closed call")
	}
	h.wantHungUpAsSilence(t, before)
}

// The call is never contained and its cause is the silence limit, in the row
// the bot writes.
func TestSilenceLimitCallIsNotContainedAndCarriesItsCause(t *testing.T) {
	ledger := &fakeLedger{}
	recorder := newStartedRecorder(uuid.Must(uuid.NewV7()), time.Now().Add(-time.Minute), nil)
	recorder.markHangup()
	recorder.markSilenceLimit()
	recorder.finish(ledger, &callFacts{callType: callTypeInbound, did: "95001"}, discard())
	rows := ledger.rows()
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
	cdr := rows[0]
	if cdr.HangupCause != "SILENCE_LIMIT" {
		t.Errorf("hangupCause = %q, want SILENCE_LIMIT", cdr.HangupCause)
	}
	if cdr.IsContained {
		t.Error("a call hung up for silence was counted as contained")
	}
	if cdr.Status != store.CDRStatusAnswered {
		t.Errorf("status = %s, want ANSWERED", cdr.Status)
	}
}

// audibleFrame is one frame of loud PCMU: any byte but the law's silence and
// its near neighbours.
func audibleFrame() []byte {
	frame := make([]byte, media.FrameSamples)
	for i := range frame {
		frame[i] = 0x10
	}
	return frame
}
