// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"log/slog"

	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

// A bot turn that played nothing (#798).
//
// The dead-air watch (watchPlayback) is armed by the marker a turn's
// ResponseDone hands the playback watcher, and by nothing else: a flush or a
// new turn invalidates the watch, and after a NO_INPUT the watcher waits only
// for the next marker. A turn that ended any other way left it unarmed for the
// rest of the call: one cancelled by the provider or to make room for a line
// (no marker, by design: the cut turn is no PLAYBACK_DONE), and one whose
// request the provider refused or never created (no turn at all). A flow whose
// NO_INPUT move says a line, on an engine that then refuses or drops it, sat in
// silence until maxDurationSec.
//
// So such a turn counts as silence continuing: watchAfterNothingPlayed hands
// the watcher a marker that publishes no PLAYBACK_DONE (the armed-ending rules
// of #465 and #493 depend on a cut turn never having one) and arms the watch,
// once the queue has drained, from the idle generation read at the same moment
// as the flush's bump. A turn that begins, or caller speech, makes it stale.
//
// An opening of which nothing was played (no audible frame queued or sent, by
// the test of unheard_turn.go) is said again once (SayUnplayedOpeningAgain).
//
// On a call that listens first (#594) the opening's TURN_DONE is released at
// the end of the wait for the callee's greeting, while the uplink still
// listens for its grace, in which nothing is asked of the model. The replay is
// then owed (owedOpening) until the grace ends (Session.listeningUntil), and
// judged again at that moment on the same terms (#857). The dead-air watch the
// opening's end arms cannot fire first: the shortest timeout a deployment
// takes (2 s) is longer than the grace's cap (1.5 s), and the replay's turn
// makes the watch stale. Every refusal of the replay writes one line with its
// reason (replayRefusal).

// watchAfterNothingPlayed arms the dead-air watch for a bot turn that ended
// with nothing played, or whose request was refused. It does nothing while a
// turn is being made, or while a caller utterance is open: the watch belongs to
// the silence that follows, and speech is not silence. Never blocks.
func (s *Session) watchAfterNothingPlayed(why string) {
	if s.isClosed() {
		return
	}
	s.mu.Lock()
	if s.isResponding || s.ct.hasOpenUtterance() {
		s.mu.Unlock()
		return
	}
	marker := playbackMarker{generation: s.drainGeneration, turn: s.turnSeq, isSilent: true,
		idleGeneration: s.idleGeneration}
	s.mu.Unlock()
	select {
	case s.playbackDone <- marker:
		s.log.Info("a bot turn played nothing; the dead-air watch is armed again", "why", why,
			"turn", marker.turn)
	default:
		s.log.Warn("playback watcher is behind; a turn that played nothing was not tracked")
	}
}

// hasOpenUtterance reports whether a caller utterance has started and not yet
// stopped. mu is a leaf.
func (c *callerTurns) hasOpenUtterance() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, t := range c.list {
		if !t.isStopped {
			return true
		}
	}
	return false
}

// isOpeningUnplayedLocked reports whether the turn in progress, ending now, is
// the opening or its replay and nothing of it was played: no audible frame was
// queued or sent (turnPlayedLocked, turnAudibleSeq), the caller did not speak
// or key over it (a cut by the caller is #610's), it made no tool call (the
// tool's result answers it) and it was not muted. The caller holds mu.
func (s *Session) isOpeningUnplayedLocked() bool {
	return s.isOpeningTurnLocked(s.turnSeq) && s.mutedTurn != s.turnSeq && s.turnToolCalls == 0 &&
		!s.turnCallerActed && !s.turnPlayedLocked() && s.turnAudibleSeq == 0
}

// replayRefusal is why the opening is not said again, as the line that
// refuses a replay names it (#857); empty is no refusal.
type replayRefusal string

const (
	replayNotRefused replayRefusal = ""
	// The orchestrator's (openingReplayRefusal): the flow has left its entry
	// phase, an ending is armed or under way, the call has been recognised as
	// a call assistant playing the customer (#743), or the replay budget is
	// spent.
	replayLeftEntryPhase replayRefusal = "LEFT_ENTRY_PHASE"
	replayEnding         replayRefusal = "ENDING"
	replayAssistantShape replayRefusal = "ASSISTANT_SHAPE"
	replayBudgetSpent    replayRefusal = "REPLAY_SPENT"
	// The session's besides (SayUnplayedOpeningAgain), and a call that ended
	// while the replay was owed (owedOpening).
	replayNoOpening      replayRefusal = "NO_OPENING"
	replayCallEnded      replayRefusal = "CALL_ENDED"
	replayStillListening replayRefusal = "LISTENING"
)

// unplayedOpeningRefused is the line that refuses the replay of an opening
// that played nothing, one per refusal, with its reason.
const unplayedOpeningRefused = "the opening played nothing, but it is not said again"

// SayUnplayedOpeningAgain says the opening once more, on the call's one
// replay of it, when its turn played nothing. The orchestrator has judged that
// the flow is still in the entry phase, no ending is armed or under way and the
// call no longer listens for the callee (sayUnplayedOpening). It reports why
// the line is not on its way, empty when it is: the call has no opening
// (NO_OPENING) or is over (CALL_ENDED), still listens (LISTENING: nothing is
// asked of the model then; the orchestrator owes the line until it stops), an
// ending is armed (ENDING), or the opening has already been said again on any
// path (REPLAY_SPENT: the replay budget, the dropped-opening replay's once, a
// replay waiting for the model's reply to a cut or for its turn). The caller
// logs the refusal. It does not mark the opening heard: that takes the audio
// playing.
func (s *Session) SayUnplayedOpeningAgain(turn int) replayRefusal {
	text := s.cfg.Session.OpeningText
	switch {
	case text == "":
		return replayNoOpening
	case s.isClosed():
		return replayCallEnded
	case s.isListening.Load():
		return replayStillListening
	case s.cfg.IsEndingArmed != nil && s.cfg.IsEndingArmed():
		return replayEnding
	}
	s.mu.Lock()
	if s.openingReplays >= 1 || s.talk.isOpeningResaid || s.isReplayWaiting || s.isReplayOwed {
		s.mu.Unlock()
		return replayBudgetSpent
	}
	s.openingReplays++
	s.talk.isOpeningResaid = true
	s.mu.Unlock()
	s.clearOpeningOwed()
	s.log.Info("the opening played nothing; saying it again", "turn", turn)
	s.sayOpening(text)
	return replayNotRefused
}

// owedOpening is an opening that played nothing while the call still listened
// for the callee (#857), drive's own: from the TURN_DONE that found it until
// the call stops listening, when due closes (Session.listeningUntil) and the
// replay is judged again. due is nil when nothing is owed.
type owedOpening struct {
	turn int
	due  <-chan struct{}
}

// onCallEnded writes the refusal of an opening still owed when the call ends:
// the call ended before it stopped listening, and the line was never asked for.
func (w *owedOpening) onCallEnded(log *slog.Logger) {
	if w.due != nil {
		log.Info(unplayedOpeningRefused, "turn", w.turn, "reason", string(replayCallEnded))
	}
}

// isSilentCancel reports whether a provider's cancellation of a turn is
// one the silence after it is watched for: this client's own (a line making
// room), or the provider's on speech when none of the turn was queued (nothing
// was heard, so nobody was talked over; the speech that follows, if any, makes
// the watch stale). A keypress and a cut of audible speech are the caller
// taking the floor.
func isSilentCancel(by provider.InterruptReason, hadQueued bool) bool {
	return by == provider.InterruptReasonSystem || (by == provider.InterruptReasonSpeech && !hadQueued)
}
