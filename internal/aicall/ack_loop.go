// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"log/slog"
	"strings"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
)

// ackLoopLimit is how many consecutive acknowledgement-only caller turns in one
// phase that the bot answers without a tool running close the call through
// global.closingTarget (#635).
//
// A callee who answers every bot turn with a bare acknowledgement ("好的。",
// "嗯", "mm-hmm", "okay") — cutting the bot on self-cutting engines or replying
// after playback on any engine — never triggers NO_INPUT, and on a cut loop
// neither IsInterrupted turns nor flushed tails advance maxTurnsWithoutTool.
// Five consecutive exchanges leave room for legitimate multi-step explanations
// where the caller only nods along before answering or triggering a tool, while
// bounding a stuck loop well before maxDurationSec.
const ackLoopLimit = 5

// isAcknowledgementOnly reports whether a final caller transcript consists
// solely of one or more acknowledgements from the call language's built-in
// list (backchannel.go): "嗯", "好的。", "嗯，好的", "mm-hmm", "okay". Blank
// text, questions and any other words return false.
func isAcknowledgementOnly(language, text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	return classifyBackchannel(language, trimmed) == verdictAck || isAckRun(language, trimmed)
}

// ackLoopWatch counts consecutive acknowledgement-only caller turns in one
// phase that the bot answers with no tool running (#635), owned by drive's
// goroutine.
//
// Unlike turnsWithoutToolWatch, a turn cut short by the caller counts once it
// followed an acknowledgement-only caller turn and ran no tool: on a
// self-cutting engine a callee who cuts every bot turn with "好的。" would
// otherwise keep IsInterrupted true (or flush playback before PLAYBACK_DONE)
// forever.
//
// What resets the run: substantive caller words, a keypress, a tool that
// actually ran (refused tools do not reset it), or a phase change. An
// acknowledgement held and declined on openai (Event.IsBackchannel) never
// reaches this watch because the bot never answers it.
type ackLoopWatch struct {
	language string
	// node is the phase the current run belongs to; a phase change resets it.
	node string
	// count is the consecutive acknowledgement-only caller turns in node that
	// the bot answered with no tool running.
	count int
	// isAckAwaitingReply says the latest caller turn with words was an
	// acknowledgement and no bot reply turn has accounted for it yet.
	isAckAwaitingReply bool
	// isToolReplyNext says the next bot turn answers a tool result rather than
	// the caller; cleared when that turn ends, is cut, or when the tool batch
	// was answered without asking for a turn (onToolReplyNotComing).
	isToolReplyNext bool
	// crossedInTurn is a completed turn with audio that reached ackLoopLimit
	// and whose PLAYBACK_DONE or BARGE_IN closes the call. 0 is none.
	crossedInTurn int
}

func newAckLoopWatch(language, node string) ackLoopWatch {
	return ackLoopWatch{language: language, node: node}
}

func (w *ackLoopWatch) reset() {
	w.count = 0
	w.isAckAwaitingReply = false
	w.crossedInTurn = 0
}

func (w *ackLoopWatch) syncNode(node string) {
	if node == w.node {
		return
	}
	w.node = node
	w.reset()
}

// onCallerSpoke records a final non-backchannel caller transcript. Blank text
// is ignored; an acknowledgement marks the next tool-less bot reply as part of
// the run; any other words reset the run.
func (w *ackLoopWatch) onCallerSpoke(node, text string) {
	w.syncNode(node)
	if strings.TrimSpace(text) == "" {
		return
	}
	if isAcknowledgementOnly(w.language, text) {
		w.isAckAwaitingReply = true
		return
	}
	w.reset()
}

// onCallerKeyed resets the run when the caller presses a key.
func (w *ackLoopWatch) onCallerKeyed() {
	w.reset()
}

// onToolReplyNotComing clears isToolReplyNext when a tool batch was answered
// quietly without asking the model for a turn, so the caller's next reply
// counts.
func (w *ackLoopWatch) onToolReplyNotComing() {
	w.isToolReplyNext = false
}

// onTurnDone accounts for one finished or cut bot turn and reports whether the
// acknowledgement-only loop bound has been reached and should close the call
// immediately (because the turn was cut or played no audio, so no
// PLAYBACK_DONE will follow). When the bound is reached on a completed turn
// with audio, crossedInTurn is armed for PLAYBACK_DONE or BARGE_IN instead so
// the bot is not cut off mid-sentence.
func (w *ackLoopWatch) onTurnDone(turn int, isToolRan, isCut, isDropped, isMuted, isPhaseLine, hasAudio bool,
	engine *flow.Engine) (closeNow bool) {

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
		w.isAckAwaitingReply = false
		w.isToolReplyNext = false
		return false
	case w.isToolReplyNext:
		w.isToolReplyNext = false
		if !isCut {
			// A completed reply to a tool result absorbs any late caller
			// transcript from before the tool call, as in Engine.OnBotTurnDone.
			w.isAckAwaitingReply = false
		}
		return false
	case w.isAckAwaitingReply:
		w.isAckAwaitingReply = false
		w.count++
	}
	w.crossedInTurn = 0
	if w.count < ackLoopLimit {
		return false
	}
	if isCut || !hasAudio {
		return true
	}
	w.crossedInTurn = turn
	return false
}

// onBargeIn reports whether a barge-in cut the crossing turn whose playback
// the close was waiting for.
func (w *ackLoopWatch) onBargeIn(turn int) bool {
	if w.crossedInTurn == 0 || w.crossedInTurn != turn {
		return false
	}
	w.crossedInTurn = 0
	return true
}

// onPlaybackDone reports whether the crossing turn finished playing to the
// caller.
func (w *ackLoopWatch) onPlaybackDone(turn int) bool {
	if w.crossedInTurn == 0 || w.crossedInTurn != turn {
		return false
	}
	w.crossedInTurn = 0
	return true
}

// closeForAckLoop moves the call to global.closingTarget after a run of
// acknowledgement-only caller turns answered without a tool call (#635).
//
// Through a closing target with an announce, the session is sealed after the
// closing line (Session.sealAfterClosingLine) and the ending is locked, so any
// automatic reply the provider started for the callee's latest acknowledgement
// is muted and a callee who cuts the closing line with another acknowledgement
// ends the call at once instead of restarting it. A closing target with no
// announce seals and ends in silence through afterMove (#739).
func (o *Orchestrator) closeForAckLoop(w *ackLoopWatch, afterTurn int,
	isLimitWaiting, isAssistantWaiting bool, session *Session, runtime *flow.Runtime,
	actions *callActions, log *slog.Logger) bool {

	if isLimitWaiting || isAssistantWaiting ||
		actions.isArmed() || actions.isEndingDecided() || actions.isSettlingHandover() ||
		session.isClosed() || runtime.Engine().IsTerminal() {
		return false
	}
	count := w.count
	moved := runtime.CloseAtAcknowledgementLoop(count)
	if moved == "" {
		return false
	}
	w.reset()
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
