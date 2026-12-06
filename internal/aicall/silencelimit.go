// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/obs"
)

// The silence limit (#798, AICC_BOT_SILENCE_LIMIT) is the one bound on dead
// air that no flow, no provider and no turn bookkeeping can disarm: a call
// with neither side audible for that long is hung up, whatever the flow's
// NO_INPUT rules, its dead-air watch or its time limit are doing. The clocks
// under it all depend on a turn being made or played; this one reads only what
// the caller could hear and what the caller did.
//
// The call's last activity is the latest of
//   - the end of the latest audible bot frame handed to the leg (so a line that
//     plays until t counts until t, and a turn that was generated but never
//     queued, or held, counts for nothing),
//   - the caller's latest speech start or stop, final transcript with words or
//     keypress, and
//   - the clock's start (drive's, after the session started) or its latest
//     reset.
//
// Each is a single atomic store: the frame path stays at 0 allocs/op, and a
// flush does not clear them (a flushed turn was audible when it was queued).
// A flush does not shorten the queued audio's end either, which can overstate
// the bot's audible time by the queue's depth, a few seconds at most.

// silenceClock is a Session's record of the call's activity.
type silenceClock struct {
	// Unix nanoseconds; zero is never.
	botAudibleEnd atomic.Int64
	callerActive  atomic.Int64
	resetAt       atomic.Int64
}

// noteBotAudible records that audible bot audio is queued until end.
func (c *silenceClock) noteBotAudible(end time.Time) { c.botAudibleEnd.Store(end.UnixNano()) }

// noteCaller records caller activity now.
func (c *silenceClock) noteCaller() { c.callerActive.Store(time.Now().UnixNano()) }

// reset starts the clock over from at.
func (c *silenceClock) reset(at time.Time) { c.resetAt.Store(at.UnixNano()) }

// lastActivity is the latest of the recorded instants; zero when none.
func (c *silenceClock) lastActivity() time.Time {
	last := max(c.botAudibleEnd.Load(), c.callerActive.Load(), c.resetAt.Load())
	if last == 0 {
		return time.Time{}
	}
	return time.Unix(0, last)
}

// noteCallerActivity records that the caller did something: spoke, was
// transcribed with words, or pressed a key (#798).
func (s *Session) noteCallerActivity() { s.silence.noteCaller() }

// silentSince is the instant the call's current silence began. A call still
// listening for the callee's greeting (#594) is not silent: it counts as
// active now.
func (s *Session) silentSince(now time.Time) time.Time {
	if s.isListening.Load() {
		s.silence.reset(now)
		return now
	}
	return s.silence.lastActivity()
}

// onSilenceDue runs when the silence timer fires. It returns the channel of
// the next look, or nil once the call is being ended (or is over).
//
// The limit is not a goodbye: no line is asked for, because the line path may
// be what is broken. The call is hung up through the same stamp and close the
// time limit's plain hangup uses, and the ending is locked so nothing the model
// says afterwards replaces it. It never runs over an armed ending (it has its
// own cap), a transfer being settled or an ending already decided; it looks
// again a full limit later with the clock restarted, so the span another
// ending took is not counted as silence.
func (o *Orchestrator) onSilenceDue(ctx context.Context, limit time.Duration,
	session *Session, actions *callActions, recorder *callRecorder,
	log *slog.Logger) <-chan time.Time {

	if session.isClosed() {
		return nil
	}
	now := time.Now()
	if actions.isArmed() || actions.isEndingDecided() || actions.isSettlingHandover() {
		session.silence.reset(now)
		return o.after(limit)
	}
	since := session.silentSince(now)
	if silent := now.Sub(since); silent < limit {
		return o.after(limit - silent)
	}

	log.Warn("neither side has been audible for the silence limit; hanging up",
		"silentMs", now.Sub(since).Milliseconds(), "limitMs", limit.Milliseconds())
	if recorder != nil {
		recorder.markSilenceLimit()
	}
	actions.lockEnding()
	actions.markFinished(hangupCauseSilenceLimit)
	obs.RecordSilenceLimit(o.cfg.Profile.Name)
	session.Close(context.WithoutCancel(ctx))
	return nil
}
