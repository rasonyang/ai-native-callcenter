// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"log/slog"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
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
// the test of unheard_turn.go) is said again once (SayUnplayedOpeningAgain),
// one whose response made only tool calls included: those calls are not run,
// and their refusals are answered before the line (opening_calls.go, #733).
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
// queued or sent (isTurnInaudibleLocked), the caller did not speak or key over
// it (a cut by the caller is #610's), no tool call it made ran (the tool's
// result answers it; the calls of a turn nothing of which was audible are not
// run, #733) and it was not muted. The caller holds mu.
func (s *Session) isOpeningUnplayedLocked() bool {
	return s.isOpeningTurnLocked(s.turnSeq) && s.mutedTurn != s.turnSeq &&
		(s.turnToolCalls == 0 || s.isOpeningCallHeld) && !s.turnCallerActed && s.isTurnInaudibleLocked()
}

// replayRefusal is why the opening is not said again, as the line that
// refuses a replay names it (#857); empty is no refusal.
type replayRefusal string

const (
	replayNotRefused replayRefusal = ""
	// The orchestrator's (openingReplayRefusal): the flow has left its entry
	// phase, an ending is armed or under way, the call has been recognised as
	// a call assistant playing the customer (#743), or the replay budget is
	// spent. REPLAY_SPENT also says that an opening that played nothing has
	// used its once (SayUnplayedOpeningAgain).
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

// SayUnplayedOpeningAgain says the opening once more when its turn played
// nothing. It stands in for a turn nobody heard, so it spends none of the
// budget for a cut (openingReplays, #1016), as the replay of a dropped opening
// does not (sayDroppedOpeningAgain): once per call, shared with that one. It
// is not said when the budget for a cut has been drawn on. The orchestrator
// has judged that the flow is still in the entry phase, no ending is armed or
// under way and the call no longer listens for the callee, and has answered
// the opening's own calls (settleOpening). It reports why the line is not on
// its way, empty when it is: the call has no opening
// (NO_OPENING) or is over (CALL_ENDED), still listens (LISTENING: nothing is
// asked of the model then; the orchestrator owes the line until it stops), an
// ending is armed (ENDING), or the opening has already been said again on any
// path (REPLAY_SPENT: a cut's replay, the once of this and the
// dropped-opening replay, a replay waiting for the model's reply to a cut or
// for its turn). The caller logs the refusal. It does not mark the opening heard: that takes the audio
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
	s.talk.isOpeningResaid = true
	s.isUnplayedResaid = true
	s.mu.Unlock()
	s.clearOpeningOwed()
	s.log.Info("the opening played nothing; saying it again", "turn", turn)
	s.sayOpening(text)
	return replayNotRefused
}

// owedOpening is what an opening that played nothing leaves the orchestrator
// to do, drive's own: the answers to the calls its response made, which were
// not run (refusals, #733, opening_calls.go), then its replay, on the #798
// path (isUnplayed) or as a turn dropped as tool talk (isDropped,
// Session.sayDroppedOpeningAgain). turn is the opening's turn. All of it is
// settled at the turn's TURN_DONE (settleOpening) unless the call still
// listens for the callee (#857): then it is owed until due closes
// (Session.listeningUntil) and settled then. due is nil when nothing is owed.
// held are the calls of the opening's own response still waiting for its end
// (opening_calls.go), which decides whether they run.
type owedOpening struct {
	turn                  int
	due                   <-chan struct{}
	isUnplayed, isDropped bool
	refusals              []heldAnswer
	held                  []Event
}

// onCallEnded writes the refusal of an opening still owed when the call ends:
// the call ended before it stopped listening, and the line was never asked for.
func (w *owedOpening) onCallEnded(log *slog.Logger) {
	if w.due != nil && (w.isUnplayed || w.isDropped) {
		log.Info(unplayedOpeningRefused, "turn", w.turn, "reason", string(replayCallEnded))
	}
}

// unplayedOpeningOwedLine is the line that owes the replay of an opening that
// played nothing until the call stops listening for the callee.
const unplayedOpeningOwedLine = "the opening played nothing; it is owed until the call stops listening for the callee"

// settleOpening does what an opening that played nothing left owed (w): the
// answers to its own calls first, then its replay. The replay of #798
// (isUnplayed) is said once more only while the flow is still in its entry
// phase, no ending is armed or under way, the call has not been recognised as
// a call assistant, and the opening has not been said again
// (Session.SayUnplayedOpeningAgain); the replay of a dropped turn
// (isDropped) on the session's own terms (Session.sayDroppedOpeningAgain). A
// replay that plays nothing too is not said again: the dead-air watch takes
// over.
//
// A call that still listens for the callee (#594) asks nothing of the model
// and sends it nothing, a tool's answer included, so everything is owed until
// it stops (w.due): drive calls this again then, and the replay's terms are
// judged again (#857). The terms are judged first, so a replay refused while
// the call listens is refused at once. The answers go before the line: the
// line is said with them in the conversation, and on a provider that refuses a
// line while a call waits for its answer (gemini) it could not be said at all.
// Each refusal of the replay writes one line with its reason.
func (o *Orchestrator) settleOpening(w *owedOpening, session *Session, runtime *flow.Runtime,
	actions *callActions, recorder *callRecorder, log *slog.Logger) {

	if w.isUnplayed {
		if refusal := o.openingReplayRefusal(session, runtime, actions, 1); refusal != replayNotRefused {
			log.Info(unplayedOpeningRefused, "turn", w.turn, "reason", string(refusal),
				"node", runtime.Engine().NodeID())
			w.isUnplayed = false
		}
	}
	if !w.isUnplayed && !w.isDropped && len(w.refusals) == 0 {
		w.due = nil
		return
	}
	if until := session.listeningUntil(); until != nil {
		if w.due == nil {
			if w.isUnplayed || w.isDropped {
				log.Info(unplayedOpeningOwedLine, "turn", w.turn, "isDropped", w.isDropped)
			}
			if len(w.refusals) > 0 {
				log.Info("the answers to the opening's own calls wait until the call stops listening for the callee",
					"turn", w.turn, "calls", len(w.refusals))
			}
		}
		w.due = until
		return
	}
	w.due = nil
	o.answerOpeningCalls(w.refusals, session, recorder, log)
	w.refusals = nil
	if w.isUnplayed {
		w.isUnplayed = false
		if refusal := session.SayUnplayedOpeningAgain(w.turn); refusal != replayNotRefused {
			log.Info(unplayedOpeningRefused, "turn", w.turn, "reason", string(refusal),
				"node", runtime.Engine().NodeID())
		}
	}
	if w.isDropped {
		w.isDropped = false
		session.sayDroppedOpeningAgain(w.turn)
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
