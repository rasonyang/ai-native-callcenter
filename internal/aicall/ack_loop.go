// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"log/slog"
	"strings"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
)

// ackLoopLimit is how many consecutive acknowledgement-cut caller turns in one
// phase that the bot answers without a tool running close the call through
// global.closingTarget (#635).
//
// Only utterances that cut audible playback on a self-cutting engine and whose
// final transcript judgeCut classified as an acknowledgement (cutFinalAck)
// count. Cooperating callers who wait for the bot to finish and answer yes/no
// questions with "是的", "对", "可以" or "好的" never open a cut and are never
// counted. Five consecutive cut-and-reply exchanges leave room for occasional
// backchannel cuts while bounding a tight loop well before maxDurationSec.
const ackLoopLimit = 5

// ackLoopFloorWait is how long a decided acknowledgement-loop ending waits for
// the bot and any open caller utterance to give up the floor before forcing
// the closing line: the time limit's wait (actionGraceCap). Unlike
// assistantFloorWait, it is armed once and not re-armed on further cuts, so a
// callee who keeps cutting every reply cannot push the ending out forever.
const ackLoopFloorWait = actionGraceCap

// ackLoopWatch counts consecutive acknowledgement-cut caller turns in one phase
// that the bot answers with no tool running (#635), owned by drive's goroutine.
//
// A turn cut short by the caller still counts once it answered an
// acknowledgement cut and ran no tool, because on a self-cutting engine a
// callee who cuts every bot turn with "好的。" keeps IsInterrupted true (or
// flushes playback before PLAYBACK_DONE) forever. However, when the limit is
// reached on a cut or a barge-in, the watch never closes before reading the
// cutting utterance's final transcript: substantive words reset the run so a
// cooperating caller is answered, and only a confirmed acknowledgement or blank
// cut decides the ending.
//
// What resets the run: substantive caller words (any non-cut reply with words
// or a cut judged as words), a keypress, a genuine NO_INPUT silence, any bot
// turn that is not answering an acknowledgement cut (dead-air cue, claim
// re-ask, etc.), an allowed tool that actually runs (refused tools do not reset
// it), or a phase change. An acknowledgement held and declined on openai
// (Event.IsBackchannel) never reaches this watch because the bot never answers
// it.
type ackLoopWatch struct {
	// node is the phase the current run belongs to; a phase change resets it.
	node string
	// count is the consecutive acknowledgement-cut caller turns in node that
	// the bot answered with no tool running.
	count int
	// isAckCutAwaitingReply says the latest caller turn was an acknowledgement
	// cut (cutFinalAck) and no spoken bot reply turn has accounted for it yet.
	isAckCutAwaitingReply bool
	// isToolReplyNext says the next bot turn answers a tool result rather than
	// the caller; cleared when that turn ends, is cut, or when the tool batch
	// was answered without asking for a turn (onToolReplyNotComing).
	isToolReplyNext bool
	// isRefusalReplyNext says the next bot turn answers a refused tool call
	// from a spoken turn that already counted the acknowledgement cut, so that
	// follow-up turn does not break the consecutive run.
	isRefusalReplyNext bool
	// crossedInTurn is a completed turn with audio that reached ackLoopLimit
	// and whose PLAYBACK_DONE decides the ending if nobody cuts it first.
	// 0 is none.
	crossedInTurn int
	// awaitingCutTurn is the turn that reached ackLoopLimit and was cut before
	// playback finished: the watch waits for the cutting utterance's final
	// transcript (cutTurn >= awaitingCutTurn) to confirm an acknowledgement or
	// blank cut, or reset on words. 0 is none.
	awaitingCutTurn int
	// lastCutTurn and lastCutFinal remember the most recent cut verdict seen on
	// CUSTOMER_SAID so an out-of-order final that arrived ahead of TURN_DONE or
	// BARGE_IN settles awaitingCutTurn at once.
	lastCutTurn  int
	lastCutFinal cutFinalKind

	// isWaiting says the ending has been decided and is waiting for the floor
	// to come free (PLAYBACK_DONE or NO_INPUT), bounded by due.
	isWaiting    bool
	waitingCount int
	due          <-chan time.Time
}

func newAckLoopWatch(node string) ackLoopWatch {
	return ackLoopWatch{node: node}
}

func (w *ackLoopWatch) reset() {
	w.count = 0
	w.isAckCutAwaitingReply = false
	w.isRefusalReplyNext = false
	w.crossedInTurn = 0
	w.awaitingCutTurn = 0
}

func (w *ackLoopWatch) syncNode(node string) {
	if node == w.node {
		return
	}
	w.node = node
	w.reset()
}

// onCallerSpoke records a final non-backchannel caller transcript together with
// the cut verdict judgeCut made on it (cutFinalNone when it judged no cut).
//
// It reports decideNow=true when the watch was waiting on the verdict of the
// cut that ended the ackLoopLimit-th reply and this final confirms that cut was
// an acknowledgement or blank. Any substantive words (including any non-cut
// caller reply with words) reset the run.
func (w *ackLoopWatch) onCallerSpoke(node, text string, cutFinal cutFinalKind, cutTurn int) (decideNow bool) {
	if w.isWaiting {
		return false
	}
	w.syncNode(node)
	if cutTurn != 0 && cutTurn >= w.lastCutTurn {
		w.lastCutTurn, w.lastCutFinal = cutTurn, cutFinal
	}
	switch cutFinal {
	case cutFinalAck:
		if w.awaitingCutTurn != 0 && cutTurn >= w.awaitingCutTurn {
			w.awaitingCutTurn = 0
			return true
		}
		w.isAckCutAwaitingReply = true
		return false
	case cutFinalBlank:
		if w.awaitingCutTurn != 0 && cutTurn >= w.awaitingCutTurn {
			w.awaitingCutTurn = 0
			return true
		}
		return false
	case cutFinalWords:
		w.reset()
		return false
	default:
		// Non-cut caller utterance (or a cut that replays the opening). Blank
		// non-cut finals are ignored; any words answer the finished bot and
		// reset the run.
		if strings.TrimSpace(text) == "" {
			return false
		}
		w.reset()
		return false
	}
}

// onCallerKeyed resets the run when the caller presses a key.
func (w *ackLoopWatch) onCallerKeyed() {
	if w.isWaiting {
		return
	}
	w.reset()
}

// onNoInput resets the run on a genuine silence (when not already waiting for
// the floor to close), so acknowledgements spread across silences never add up.
func (w *ackLoopWatch) onNoInput() {
	if w.isWaiting {
		return
	}
	w.reset()
}

// onToolReplyNotComing clears isToolReplyNext when a tool batch was answered
// quietly without asking the model for a turn, so the caller's next reply
// counts.
func (w *ackLoopWatch) onToolReplyNotComing() {
	w.isToolReplyNext = false
}

// onTurnDone accounts for one finished or cut bot turn and reports whether the
// acknowledgement-cut loop ending should be decided now.
//
// When ackLoopLimit is reached on a cut turn, decideNow is true only if the
// cutting utterance's final transcript has already arrived as an
// acknowledgement or blank; otherwise awaitingCutTurn waits for that final so
// substantive words can still reset the run. When ackLoopLimit is reached on a
// completed turn with audio, crossedInTurn waits for PLAYBACK_DONE or BARGE_IN.
func (w *ackLoopWatch) onTurnDone(turn int, isToolRan, isToolRefused, isCut, isDropped, isMuted, isPhaseLine, hasAudio bool,
	engine *flow.Engine) (decideNow bool) {

	if w.isWaiting {
		return false
	}
	w.syncNode(engine.NodeID())
	if engine.IsTerminal() || engine.Spec().Global.ClosingTarget == "" {
		w.reset()
		return false
	}
	switch {
	case isToolRan:
		w.reset()
		w.isToolReplyNext = true
		return false
	case isDropped:
		return false
	case isMuted || isPhaseLine:
		w.isAckCutAwaitingReply = false
		w.isToolReplyNext = false
		w.isRefusalReplyNext = false
		return false
	case w.awaitingCutTurn != 0:
		// Waiting for the final transcript of the cut that ended the limit
		// turn; keep the state until that final settles it.
		return false
	case w.isToolReplyNext:
		w.isToolReplyNext = false
		if !isCut {
			// A completed reply to a tool result absorbs any late caller
			// transcript from before the tool call, as in Engine.OnBotTurnDone.
			w.isAckCutAwaitingReply = false
		}
		return false
	case w.isAckCutAwaitingReply:
		if isToolRefused && !hasAudio && !isCut {
			// A bare refused tool call (e.g. hangup refused by
			// RefuseAsAcknowledgement) spoke nothing to the caller; leave the
			// acknowledgement cut pending for the spoken reply that answers
			// the refusal.
			return false
		}
		w.isAckCutAwaitingReply = false
		w.count++
		w.isRefusalReplyNext = isToolRefused
	case w.isRefusalReplyNext:
		w.isRefusalReplyNext = false
		return false
	default:
		// Any other bot turn (dead-air cue, claim re-ask, opening turn) breaks
		// a consecutive run of acknowledgement cuts.
		w.reset()
		return false
	}
	w.crossedInTurn = 0
	if w.count < ackLoopLimit {
		return false
	}
	if isCut {
		return w.settleCutAtLimit(turn)
	}
	if !hasAudio {
		return true
	}
	w.crossedInTurn = turn
	return false
}

// settleCutAtLimit resolves a cut of the ackLoopLimit-th reply turn: if that
// cut's final transcript has already arrived, an acknowledgement or blank
// decides the ending now (words already reset the run in onCallerSpoke);
// otherwise awaitingCutTurn waits for the final.
func (w *ackLoopWatch) settleCutAtLimit(turn int) bool {
	if w.lastCutTurn >= turn {
		return w.lastCutFinal == cutFinalAck || w.lastCutFinal == cutFinalBlank
	}
	w.awaitingCutTurn = turn
	return false
}

// onBargeIn handles a barge-in over the crossing turn whose playback the close
// was waiting for: instead of closing on unread words, it waits for the cutting
// utterance's final transcript (or settles immediately if it already arrived).
func (w *ackLoopWatch) onBargeIn(turn int) (decideNow bool) {
	if w.isWaiting || w.crossedInTurn == 0 || w.crossedInTurn != turn {
		return false
	}
	w.crossedInTurn = 0
	return w.settleCutAtLimit(turn)
}

// onPlaybackDone reports whether the crossing turn finished playing to the
// caller without being cut.
func (w *ackLoopWatch) onPlaybackDone(turn int) bool {
	if w.isWaiting || w.crossedInTurn == 0 || w.crossedInTurn != turn {
		return false
	}
	w.crossedInTurn = 0
	return true
}

// decideAckLoopEnding ends the call through global.closingTarget once the floor
// is free, or arms a bounded wait for PLAYBACK_DONE or NO_INPUT when the bot
// holds the floor or a caller utterance is open (#635).
func (o *Orchestrator) decideAckLoopEnding(w *ackLoopWatch, isLimitWaiting, isAssistantWaiting bool,
	session *Session, runtime *flow.Runtime, actions *callActions, log *slog.Logger) bool {

	if w.isWaiting {
		return false
	}
	if isLimitWaiting || isAssistantWaiting ||
		actions.isArmed() || actions.isEndingDecided() || actions.isSettlingHandover() ||
		session.isClosed() || runtime.Engine().IsTerminal() ||
		runtime.Engine().Spec().Global.ClosingTarget == "" {
		w.reset()
		return false
	}
	if session.isHoldingTheFloor() || session.hasOpenUtterance() {
		log.Info("acknowledgement-cut loop reached its limit; waiting for the floor before closing",
			"node", runtime.Engine().NodeID(), "turns", w.count)
		w.isWaiting = true
		w.waitingCount = w.count
		w.due = o.after(max(ackLoopFloorWait, session.queuedPlayout()+lineDrainMargin))
		return false
	}
	return o.endForAckLoop(w, false, session.currentTurn(), isLimitWaiting, isAssistantWaiting,
		session, runtime, actions, log)
}

// onAckLoopFloorWaitDue is the backstop for a decided acknowledgement-loop
// ending waiting for the floor: if the floor stayed busy past ackLoopFloorWait
// (for example, a callee cutting every bot reply so PLAYBACK_DONE never fires),
// force the closing line anyway.
func (o *Orchestrator) onAckLoopFloorWaitDue(w *ackLoopWatch, isLimitWaiting, isAssistantWaiting bool,
	session *Session, runtime *flow.Runtime, actions *callActions, log *slog.Logger) {

	w.due = nil
	if !w.isWaiting {
		return
	}
	if !session.isHoldingTheFloor() && !session.hasOpenUtterance() {
		o.endForAckLoop(w, false, session.currentTurn(), isLimitWaiting, isAssistantWaiting,
			session, runtime, actions, log)
		return
	}
	log.Warn("the floor stayed busy past the wait for an acknowledgement-loop ending; closing the call anyway",
		"node", runtime.Engine().NodeID(), "turns", w.waitingCount)
	o.endForAckLoop(w, true, session.currentTurn(), isLimitWaiting, isAssistantWaiting,
		session, runtime, actions, log)
}

// endForAckLoop moves the call to global.closingTarget after a run of
// acknowledgement-cut caller turns answered without a tool call (#635).
//
// Through a closing target with an announce, the session is sealed after the
// closing line (Session.sealAfterClosingLine) and the ending is locked, so any
// automatic reply the provider started for a late acknowledgement is muted and
// a callee who cuts the closing line with another acknowledgement ends the call
// at once instead of restarting it. A closing target with no announce seals and
// ends in silence through afterMove (#739).
func (o *Orchestrator) endForAckLoop(w *ackLoopWatch, isForced bool, afterTurn int,
	isLimitWaiting, isAssistantWaiting bool, session *Session, runtime *flow.Runtime,
	actions *callActions, log *slog.Logger) bool {

	count := w.count
	if w.isWaiting && w.waitingCount > 0 {
		count = w.waitingCount
	}
	w.isWaiting, w.due, w.waitingCount = false, nil, 0
	if isLimitWaiting || isAssistantWaiting ||
		actions.isArmed() || actions.isEndingDecided() || actions.isSettlingHandover() ||
		session.isClosed() || runtime.Engine().IsTerminal() {
		w.reset()
		return false
	}
	moved := runtime.CloseAtAcknowledgementLoop(count)
	if moved == "" {
		w.reset()
		return false
	}
	w.reset()
	log.Info("closing call after repeated acknowledgement cuts",
		"node", moved, "turns", count, "isSilent", runtime.Engine().IsSilentTerminal(), "isForced", isForced)
	if !runtime.Engine().IsSilentTerminal() {
		session.sealAfterClosingLine(afterTurn)
	}
	if !o.afterMove(moved, afterTurn, session, runtime, actions, log) {
		log.Warn("could not ask for the closing phase's line after an acknowledgement loop; ending the call now",
			"node", moved)
		actions.runArmedNow()
	}
	actions.lockEnding()
	return true
}
