// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"log/slog"
	"strings"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
)

// ackLoopLimit is how many acknowledgement cuts in a row, with no progress
// between them, decide to end the call through global.closingTarget (#635).
//
// A cut counts when it stopped the bot's audible playback on a self-cutting
// engine and judgeCut found its final transcript to be a bare acknowledgement
// or a run of them. An answer spoken over the end of the bot's question ("好的"
// said as "请问您还有别的事吗？" finishes) cuts it and is counted: the loop this
// bounds is made of exactly such cuts, the bot's closing question cut in its
// final clause after generation had ended, again and again, so where a cut
// falls in the turn cannot tell a cooperating yes from that loop. For a
// cooperating caller the run starts over at an answer given after the bot has
// finished, any other words, a keypress, or a tool call that succeeds or moves
// the call (ackLoopWatch), so only five overlapping bare acknowledgements in a
// row, with none of those between them, end a call. Five leave room for an
// occasional backchannel cut while ending a tight loop well before
// maxDurationSec.
const ackLoopLimit = 5

// ackLoopFloorWait is how long a decided acknowledgement-loop ending waits for
// the floor before it forces the closing line: the time limit's wait
// (actionGraceCap). It is armed once and never again, so a callee who cuts
// every reply cannot push the ending out.
const ackLoopFloorWait = actionGraceCap

// ackLoopWatch counts the acknowledgement cuts of a run (#635); drive's
// goroutine owns it.
//
// Progress starts the run over and gives up an ending that waits (startOver):
// caller words (a cut judged as words, or any other final with words in it, a
// cooperating "好的" said after the bot finished included), a keypress, an
// allowed tool call that succeeded or moved the call
// (toolBatch.hasToolProgress). A NO_INPUT silence starts the run over too, but
// takes an ending that waits. A blank final neither counts
// nor resets. A phase change comes with one of these, or is a move into a
// terminal phase, where no ending is decided or taken.
//
// At ackLoopLimit the ending is decided but not taken: it waits (isWaiting), so
// the reply to the last cut can still run a tool and the caller can still say
// something. It is taken with the floor free (isAckLoopFloorBusy) at a
// PLAYBACK_DONE or at a final that is no progress, at a NO_INPUT, or at due,
// its backstop.
type ackLoopWatch struct {
	count     int
	isWaiting bool
	due       <-chan time.Time
}

// reset starts the run over, where no ending waits or the one that waited is
// taken.
func (w *ackLoopWatch) reset() { *w = ackLoopWatch{} }

// startOver starts the run over for progress (CALLER_WORDS, DIGIT, TOOL), or
// for an ending that cannot be taken (OTHER_ENDING: another ending is in
// charge, or there is nowhere to go). An ending that waits is given up, and the
// log says so and why.
func (w *ackLoopWatch) startOver(reason string, runtime *flow.Runtime, log *slog.Logger) {
	if w.isWaiting {
		log.Info("acknowledgement-cut loop ending given up; the run starts over",
			"reason", reason, "node", runtime.Engine().NodeID(), "turns", w.count)
	}
	w.reset()
}

// onCallerFinal records a final caller transcript; isAckCut says judgeCut found
// it to be an acknowledgement that cut the bot. It reports whether the final is
// words, progress drive starts the run over for (startOver), and otherwise
// whether the ending is decided now and, while one waits, whether this final
// leaves it to be taken.
func (w *ackLoopWatch) onCallerFinal(text string, isAckCut bool) (isProgress, isDecided, isTakeable bool) {
	switch {
	case isAckCut:
		w.count++
	case strings.TrimSpace(text) != "":
		return true, false, false
	}
	return false, !w.isWaiting && w.count >= ackLoopLimit, w.isWaiting
}

// isAckLoopFloorBusy reports whether a waiting acknowledgement-loop ending goes
// on waiting: the bot holds the floor, or the caller is speaking or has said
// what drive has not read (finalsRead), which may be a question (a cut's words
// included).
func isAckLoopFloorBusy(session *Session, finalsRead int64) bool {
	return session.isHoldingTheFloor() || session.isAwaitingCallerWords(finalsRead)
}

// decideAckLoopEnding decides to end the call through global.closingTarget and
// waits for the floor, bounded by ackLoopFloorWait (#635). With another ending
// in charge, or nowhere to go, the run starts over instead.
func (o *Orchestrator) decideAckLoopEnding(w *ackLoopWatch, isLimitWaiting, isAssistantWaiting bool,
	session *Session, runtime *flow.Runtime, actions *callActions, log *slog.Logger) {

	if isLimitWaiting || isAssistantWaiting ||
		actions.isArmed() || actions.isEndingDecided() || actions.isSettlingHandover() ||
		session.isClosed() || runtime.Engine().IsTerminal() ||
		runtime.Engine().Spec().Global.ClosingTarget == "" {
		w.reset()
		return
	}
	log.Info("acknowledgement-cut loop reached its limit; the ending waits for the floor",
		"node", runtime.Engine().NodeID(), "turns", w.count)
	w.isWaiting = true
	w.due = o.after(max(ackLoopFloorWait, session.queuedPlayout()+lineDrainMargin))
}

// onAckLoopFloorWaitDue is the backstop of a decided acknowledgement-loop
// ending: if the floor is still busy (a callee who cuts every reply, so no
// PLAYBACK_DONE comes), the closing line is forced.
func (o *Orchestrator) onAckLoopFloorWaitDue(w *ackLoopWatch, finalsRead int64,
	isLimitWaiting, isAssistantWaiting bool, session *Session, runtime *flow.Runtime,
	actions *callActions, log *slog.Logger) {

	isForced := isAckLoopFloorBusy(session, finalsRead)
	if isForced {
		log.Warn("the floor stayed busy past the wait for an acknowledgement-loop ending; closing the call anyway",
			"node", runtime.Engine().NodeID(), "turns", w.count)
	}
	o.endForAckLoop(w, isForced, session.currentTurn(), isLimitWaiting, isAssistantWaiting,
		session, runtime, actions, log)
}

// endForAckLoop moves the call to global.closingTarget after a run of
// acknowledgement cuts (#635), unless another ending is in charge or there is
// nowhere to go, which gives the ending up; the run starts over either way.
//
// Through a closing target with an announce, the session is sealed after the
// closing line (Session.sealAfterClosingLine) and the ending is locked, so any
// automatic reply the provider started for a late acknowledgement is muted, and
// whatever the callee says over the closing line once it has started ends the
// call at once, unanswered (callActions.onBargeIn): another acknowledgement
// cannot restart it, and a question there is not answered either. A closing
// target with no announce seals and ends in silence through afterMove (#739).
func (o *Orchestrator) endForAckLoop(w *ackLoopWatch, isForced bool, afterTurn int,
	isLimitWaiting, isAssistantWaiting bool, session *Session, runtime *flow.Runtime,
	actions *callActions, log *slog.Logger) bool {

	count := w.count
	moved := ""
	if !(isLimitWaiting || isAssistantWaiting ||
		actions.isArmed() || actions.isEndingDecided() || actions.isSettlingHandover() ||
		session.isClosed() || runtime.Engine().IsTerminal()) {
		moved = runtime.CloseAtAcknowledgementLoop(count)
	}
	if moved == "" {
		w.startOver("OTHER_ENDING", runtime, log)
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
