// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"context"
	"log/slog"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
)

// The opening's own tool calls (#733).
//
// The response that is to say the opening (or its replay) can make a tool
// call instead of speaking: live, qwen answered the opening's request with
// record_lead and no audio, so the callee heard nothing, the lead was written
// before anyone had said a word, and the call's result was the only answer the
// model got, so the opening was never said.
//
// A call of that response made before any of it was audible (no audible frame
// queued or sent, by the test of unheard_turn.go) waits for the response's end
// (Session.toolCallSoFar, Event.isOpeningCall), and so does every later call of
// it. At its TURN_DONE the response is judged once more
// (Event.isOpeningCallRefused): if still nothing of it was audible, none of
// those calls runs, whatever the tool. Each writes its TOOL_CALL row and one
// log line, and is answered with a refusal (flow.Runtime.RefuseWhileOpening),
// written as its TOOL_RESULT row when it is sent. Then the opening is said
// through the line path, on the paths that say an opening that played nothing
// (owedOpening, settleOpening): the refusals first, without asking for a turn
// (provider.QuietToolAnswerer), so the line is said with them in the
// conversation and nothing the model improvises in reply to them is asked for.
// On a call that still listens for the callee, the refusals and the line wait
// until it stops: nothing is sent to the model meanwhile (#594, #857).
//
// A model that cannot answer without a turn (doubao, gemini) is answered the
// ordinary way, and the opening's line asked for right after it pre-empts the
// turn that answer brings, as a line pre-empts any turn. Neither engine is
// known to reach this: doubao says its opening itself and reports tool calls
// in turns of their own, and gemini is given no tools during the opening.
//
// A response that became audible after its first call (it spoke after calling)
// runs its held calls at its TURN_DONE, in order, as they would have run: it is
// not a response that said nothing. A call made after the response was already
// audible runs at once, as before: the opening was said.
//
// Two calls have no TURN_DONE of their own to wait for (#998), and are refused
// all the same:
//
//   - One that arrives after its response has ended (Event.isLate: the watchdog
//     gave the response up and the provider finished the call later), when
//     nothing of the response was audible. It is refused at once, on the same
//     path. Whether the opening is owed was settled at that TURN_DONE: the call
//     adds an answer, never a replay.
//   - One held for a response that was replaced before its end was reported. It
//     is refused at the next TURN_DONE of a later turn, and owes no replay. That
//     turn may well have been heard, so its refusal (flow.Runtime.
//     RefuseReplacedOpening) and its log line say the response was replaced,
//     not that nothing was heard.

// isTurnInaudibleLocked reports whether no audible frame of the turn in
// progress has been queued or sent toward the caller so far (unheard_turn.go):
// none was queued, or the one that was has been flushed unsent. The caller
// holds mu.
func (s *Session) isTurnInaudibleLocked() bool {
	return !s.turnPlayedLocked() && s.turnAudibleSeq == 0
}

// isOpeningCallRefusedLocked reports whether the turn in progress, ending now,
// held its tool calls as the opening's own (isOpeningCallHeld) and is still
// one nothing of which was audible: none of them is run. The caller holds mu.
func (s *Session) isOpeningCallRefusedLocked() bool {
	return s.turnToolCalls > 0 && s.isOpeningCallHeld && s.isTurnInaudibleLocked()
}

// holdOpeningCall keeps a tool call of the opening's own response for the
// response's end (Event.isOpeningCall). Nothing runs and nothing is answered.
func (w *owedOpening) holdOpeningCall(event Event, log *slog.Logger) {
	w.held = append(w.held, event)
	log.Info("the opening's own response made a tool call before anything of it was heard; "+
		"it waits for the response's end", "tool", event.ToolName, "turn", event.Turn)
}

// settleOpeningCalls judges the held calls at a TURN_DONE (done). Those of the
// response that ended are refused when nothing of it was audible, run in order
// otherwise. Those of an earlier turn are refused: their response was replaced
// before its end was reported (#998). A refused call is in the transcript as a
// TOOL_CALL row at once and its refusal waits in w for the opening to be
// settled (settleOpening). It reports how many were refused, and how many of
// those are calls of the turn that ended.
func (o *Orchestrator) settleOpeningCalls(ctx context.Context, w *owedOpening, done Event,
	batch *toolBatch, guard *answerGuard, session *Session, runtime *flow.Runtime,
	actions *callActions, recorder *callRecorder, log *slog.Logger) (refused, refusedOfTurn int) {

	held := w.held
	w.held = nil
	for _, event := range held {
		isOfTurn := event.Turn == done.Turn
		if isOfTurn && !done.isOpeningCallRefused {
			// The response was heard after all: its calls run as they came.
			event.isOpeningCall = false
			o.answerToolCall(ctx, event, batch, guard, session, runtime, actions, recorder, log)
			continue
		}
		w.refuseOpeningCall(event, !isOfTurn, runtime, recorder, log)
		refused++
		if isOfTurn {
			refusedOfTurn++
		}
	}
	return refused, refusedOfTurn
}

// refuseOpeningCall refuses one of the opening's own calls: its TOOL_CALL row
// and its line now, its answer when the opening is settled (settleOpening).
// isReplaced says its response was replaced before its end was reported.
func (w *owedOpening) refuseOpeningCall(event Event, isReplaced bool, runtime *flow.Runtime,
	recorder *callRecorder, log *slog.Logger) {

	recorder.toolCallAt(event.ToolName, event.ToolArgs, event.TurnStartedAt)
	msg := "the opening's own tool call is not run: nothing of the opening was heard"
	refuse := runtime.RefuseWhileOpening
	if isReplaced {
		msg = "the opening's own tool call is not run: its response was replaced before it ended"
		refuse = runtime.RefuseReplacedOpening
	}
	log.Info(msg, "tool", event.ToolName, "turn", event.Turn, "node", runtime.Engine().NodeID())
	w.refusals = append(w.refusals, heldAnswer{id: event.ToolCallID, tool: event.ToolName,
		output: refuse(event.ToolName)})
}

// answerOpeningCalls sends the refusals of the opening's own calls, in the
// order the calls came, before the opening is said again: without asking for a
// turn where the model can (answerWithoutATurn's first way), else the ordinary
// way, whose turn the line asked for next pre-empts. Each is written as its
// TOOL_RESULT row as it goes.
func (o *Orchestrator) answerOpeningCalls(refusals []heldAnswer, session *Session,
	recorder *callRecorder, log *slog.Logger) {

	if len(refusals) == 0 {
		return
	}
	isQuiet := session.CanAnswerQuietly()
	log.Info("the opening's own tool calls are answered with a refusal", "calls", len(refusals),
		"isQuiet", isQuiet)
	for _, answer := range refusals {
		recorder.toolResult(answer.tool, answer.output, "")
		if isQuiet {
			if err := session.AnswerToolQuietly(answer.id, answer.output); err != nil {
				log.Warn("could not answer a tool call quietly", "tool", answer.tool, "error", err)
			}
			continue
		}
		if err := session.AnswerTool(answer.id, answer.output); err != nil {
			log.Warn("could not answer a tool call", "tool", answer.tool, "error", err)
		}
	}
}
