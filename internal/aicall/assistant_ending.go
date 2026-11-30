// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"context"
	"log/slog"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/obs"
)

// The ending of a call a phone's call assistant answered by playing the
// customer (#743, owner decision 2026-11-30). Marking such a call does not
// shorten it: the flow's own machine tool never fires on it, and it runs its
// whole question path. So when the session's rule recognises one
// (assistant_shape.go) the call is ended, through global.closingTarget and the
// same terminal path as any other ending: the target's announce is said, or a
// target with none ends in silence (#739, afterMove), and the ending is then
// locked like the time limit's, so nothing the model does replaces it. Only
// this rule ends a call: one marked by wording alone (#409) runs on as before.
//
// The ending never cuts in on a reply. It acts at once when the bot does not
// hold the floor, else at the next PLAYBACK_DONE or NO_INPUT with the floor
// free. A backstop ends a floor that is stuck: assistantFloorWait after the
// hit, or after the last progress the bot made with the floor, and never
// sooner than the audio queued for the caller plus lineDrainMargin. Progress
// is a turn begun, audio queued or played, or a turn asked for
// (Session.floorProgress): a long reply, or a lookup and its answer, keeps the
// ending waiting for as long as it goes on; a response open, or a turn owed,
// with none of that for the whole wait is what the backstop is for. There a
// closing line pre-empts, and a target with no line seals the call and ends it
// once what is queued has played (endOnceHeard), its cap the bound.
//
// Through a target with a line, the line is the last thing the callee hears
// (Session.sealAfterClosingLine, endForAssistant): every other turn after it is
// muted and its words kept out of the transcript, nothing but the line is asked
// for, the ending runs when the line has played whatever a muted turn is doing
// (callActions.runLineEnding), and a callee who cuts the line ends the call at
// once, unanswered (onBargeIn). Every other ending with a line keeps answering a
// caller who talks over it.
//
// It changes nothing over an ending under way (the call closed, an ending armed
// or decided, a terminal phase): that ending stands. A transfer under way (one
// armed, or a handover settling) is not final until the switch has run it: if
// it never runs and the conversation resumes (resumeAfterFailedHandover), the
// recognised call is ended then, as at the hit. A flow without a closing
// target has nowhere to end the call: it is marked and runs on. Either way,
// and whatever became of the call, the rule's hit has already withdrawn a
// HIGH or MEDIUM lead the call stored (callActions.withdrawInterest, made
// again as drive exits, so a hit drive never saw, or one whose withdrawal
// failed, is withdrawn too); from then on the lead guard refuses every tool
// call that would record one, over the ending too (lead_guard.go), no move
// stores one (callActions.RecordLead), and the opening is not said again
// (canSayOpeningAgainWithin).
//
// One count per recognised call (aicc_bot_assistant_shape_calls_total{rule,
// outcome, provider}), when what becomes of it is decided; a call that ends
// while its ending still waits for the floor or for a transfer to settle, or
// before drive saw the hit, counts as one whose ending was already under way.
//
// The call's record is a machine-answered call's (owner decision 2026-11-30):
// the session's mark reaches the row as userData.botMachineKind
// CUSTOMER_PLAYING_ASSISTANT (unless wording marked the call first), and a
// campaign attempt is MACHINE_ANSWERED under #664's rules. #664 keeps a marked
// call ANSWERED when its attempt holds a HIGH or MEDIUM lead; the withdrawal
// leaves it none, so a recognised call is MACHINE_ANSWERED unless every
// withdrawal write failed.

// assistantFloorWait is how long the ending waits for progress from a bot that
// holds the floor before it takes the floor as stuck: the time limit's wait
// (actionGraceCap).
const assistantFloorWait = actionGraceCap

// assistantEnding is drive's state for the ending, owned by drive.
type assistantEnding struct {
	// hit is the rule's hit, nil until a final's event carried it (or drive
	// exits and finds one the session made, onCallEndedForAssistant).
	hit *assistantHit
	// isWaiting says the ending waits for the floor; due is its backstop,
	// and progress the floor as it stood when the backstop was set.
	isWaiting bool
	due       <-chan time.Time
	progress  floorProgress
	// isTransferPending says the ending was left to a transfer under way,
	// which may never run (resumeAfterFailedHandover); nothing is counted
	// until it is settled.
	isTransferPending bool
	// isCounted says the call's one count has been made.
	isCounted bool
}

// onAssistantRecognised takes the rule's hit off a final's event (nil does
// nothing; the session makes one per call): it withdraws the call's interest,
// then ends the call, waits for the floor, or leaves the call as it is.
func (o *Orchestrator) onAssistantRecognised(ctx context.Context, hit *assistantHit, e *assistantEnding,
	session *Session, runtime *flow.Runtime, actions *callActions, log *slog.Logger) {

	if hit == nil || e.hit != nil {
		return
	}
	e.hit = hit
	actions.withdrawInterest(ctx)
	o.decideAssistantEnding(e, session, runtime, actions, log)
}

// decideAssistantEnding ends a recognised call now, waits for the floor, or
// leaves the call as it is (isAssistantEndingRefused).
func (o *Orchestrator) decideAssistantEnding(e *assistantEnding, session *Session, runtime *flow.Runtime,
	actions *callActions, log *slog.Logger) {

	if o.isAssistantEndingRefused(e, session, runtime, actions, log) {
		return
	}
	if session.isHoldingTheFloor() {
		log.Info("a call assistant playing the customer was recognised; waiting for the bot to finish its turn",
			"rule", e.hit.rule)
		e.isWaiting = true
		o.armAssistantBackstop(e, session)
		return
	}
	o.endForAssistant(e, false, session.currentTurn(), session, runtime, actions, log)
}

// armAssistantBackstop (re)starts the backstop from now, with the floor's
// progress as it stands: assistantFloorWait, or longer when more audio than
// that is queued for the caller (its playout plus lineDrainMargin, as the
// closing line's cap is moved out).
func (o *Orchestrator) armAssistantBackstop(e *assistantEnding, session *Session) {
	e.progress = session.floorProgress()
	e.due = o.after(max(assistantFloorWait, session.queuedPlayout()+lineDrainMargin))
}

// endForAssistant ends a recognised call through the flow's closing target,
// and reports whether it did. isForced says the bot held a stuck floor to the
// backstop. afterTurn is the last turn before the moment it acts, which a
// closing phase that says nothing seals the call after (afterMove): the turn
// of the PLAYBACK_DONE or the NO_INPUT it waited for, or the turn in progress
// when it acts at once or at the backstop. An ending under way, or a flow with
// no closing target, leaves the call as it is (isAssistantEndingRefused).
func (o *Orchestrator) endForAssistant(e *assistantEnding, isForced bool, afterTurn int, session *Session,
	runtime *flow.Runtime, actions *callActions, log *slog.Logger) bool {

	e.isWaiting, e.due = false, nil
	if o.isAssistantEndingRefused(e, session, runtime, actions, log) {
		return false
	}
	moved := runtime.CloseAtAssistantAnswered()
	if moved == "" {
		// Not reached: the refusal above checked the closing target and the
		// terminal phase. Counted as a flow with nowhere to go.
		o.countAssistantEnding(e, obs.AssistantShapeOutcomeNoClosingTarget)
		log.Warn("a call assistant playing the customer was recognised, but the flow did not move to its "+
			"closing target; the call runs on", "rule", e.hit.rule, "node", runtime.Engine().NodeID())
		return false
	}
	log.Warn("a call assistant playing the customer answered; ending the call through the flow's closing target",
		"rule", e.hit.rule, "node", moved, "isSilent", runtime.Engine().IsSilentTerminal(), "isForced", isForced)
	// A closing phase with a line makes the line the last thing the caller
	// hears (Session.sealAfterClosingLine): every turn after it is muted, none
	// is asked for, and the ending runs when the line has played.
	if !runtime.Engine().IsSilentTerminal() {
		session.sealAfterClosingLine(afterTurn)
	}
	// A closing phase with no line of its own seals the call and ends it once
	// what is queued has played (afterMove, endOnceHeard), a stuck floor
	// included: its turn plays on unmuted, and the ending's cap bounds it.
	if !o.afterMove(moved, afterTurn, session, runtime, actions, log) {
		// The closing phase's line could not be asked for. What is said is
		// the target's, so no goodbye of the model's is asked for instead.
		log.Warn("could not ask for the closing phase's line; ending the call now", "node", moved)
		actions.runArmedNow()
	}
	actions.lockEnding()
	o.countAssistantEnding(e, obs.AssistantShapeOutcomeEnded)
	return true
}

// isAssistantEndingRefused reports whether a recognised call is left as it is,
// logging why and counting it: an ending is already under way, or the flow has
// no closing target. A transfer under way is counted once it has settled
// (isTransferPending).
func (o *Orchestrator) isAssistantEndingRefused(e *assistantEnding, session *Session, runtime *flow.Runtime,
	actions *callActions, log *slog.Logger) bool {

	isClosed, isDecided := session.isClosed(), actions.isEndingDecided()
	isArmed, isTransfer := actions.armedState()
	isTerminal, isSettling := runtime.Engine().IsTerminal(), actions.isSettlingHandover()
	switch {
	case !isClosed && (isSettling || (isArmed && isTransfer)):
		e.isTransferPending = true
		log.Info("a call assistant playing the customer was recognised while the caller is being put through; "+
			"this changes nothing unless the transfer never runs", "rule", e.hit.rule,
			"isSettlingHandover", isSettling)
		return true
	case isClosed || isArmed || isDecided || isTerminal:
		o.countAssistantEnding(e, obs.AssistantShapeOutcomeEndingUnderway)
		log.Info("a call assistant playing the customer was recognised while the call is already ending; "+
			"this changes nothing", "rule", e.hit.rule, "isArmed", isArmed, "isEndingDecided", isDecided,
			"isTerminal", isTerminal, "isClosed", isClosed)
		return true
	case runtime.Engine().Spec().Global.ClosingTarget == "":
		o.countAssistantEnding(e, obs.AssistantShapeOutcomeNoClosingTarget)
		log.Warn("a call assistant playing the customer was recognised, but the flow has no closing target; "+
			"the call is marked and runs on", "rule", e.hit.rule, "node", runtime.Engine().NodeID())
		return true
	}
	return false
}

// onAssistantFloorWaitDue is the backstop of an ending waiting for the floor.
// A floor that came free is taken as at a PLAYBACK_DONE; one the bot made
// progress with since the backstop was set keeps the ending waiting, the
// backstop moved out; one with no progress is stuck, and the call is ended
// anyway.
func (o *Orchestrator) onAssistantFloorWaitDue(e *assistantEnding, session *Session, runtime *flow.Runtime,
	actions *callActions, log *slog.Logger) {

	e.due = nil
	if !e.isWaiting {
		return
	}
	switch {
	case !session.isHoldingTheFloor():
		o.endForAssistant(e, false, session.currentTurn(), session, runtime, actions, log)
	case session.floorProgress() != e.progress:
		log.Info("a call assistant's ending is still waiting: the bot is still taking its turn",
			"rule", e.hit.rule)
		o.armAssistantBackstop(e, session)
	default:
		log.Warn("the bot held the floor with no progress for the whole wait for a call assistant's ending; "+
			"ending the call anyway", "rule", e.hit.rule)
		o.endForAssistant(e, true, session.currentTurn(), session, runtime, actions, log)
	}
}

// onHandoverFailedForAssistant ends a recognised call whose ending was left to
// a transfer that never ran, now that the conversation has resumed
// (resumeAfterFailedHandover): as at the hit, waiting for the floor.
func (o *Orchestrator) onHandoverFailedForAssistant(e *assistantEnding, session *Session, runtime *flow.Runtime,
	actions *callActions, log *slog.Logger) {

	if e.hit == nil || !e.isTransferPending {
		return
	}
	e.isTransferPending = false
	log.Info("the transfer a call assistant's ending was left to never ran; ending the call", "rule", e.hit.rule)
	o.decideAssistantEnding(e, session, runtime, actions, log)
}

// onCallEndedForAssistant runs as drive exits. A hit the session made that
// drive never saw (its final came as drive was blocked and the call ended,
// so its event was dropped) is taken now; the call's interest is withdrawn
// again, which is a no-op once done, so a hit whose withdrawal the call's
// end cut short still leaves no lead above LOW; and a recognised call not
// counted yet (its ending still waited, for the floor or a transfer, or never
// was decided) counts as one whose ending was under way.
func (o *Orchestrator) onCallEndedForAssistant(ctx context.Context, e *assistantEnding, session *Session,
	actions *callActions, log *slog.Logger) {

	if e.hit == nil {
		hit, ok := session.assistantShapeHit()
		if !ok {
			return
		}
		e.hit = &hit
		log.Info("the call ended before a call assistant's ending could be decided", "rule", hit.rule)
	}
	actions.withdrawInterest(ctx)
	if e.isCounted {
		return
	}
	log.Info("the call ended while a call assistant's ending waited", "rule", e.hit.rule,
		"isTransferPending", e.isTransferPending)
	o.countAssistantEnding(e, obs.AssistantShapeOutcomeEndingUnderway)
}

// countAssistantEnding makes the call's one count of the rule's hit.
func (o *Orchestrator) countAssistantEnding(e *assistantEnding, outcome string) {
	if e.isCounted {
		return
	}
	e.isCounted = true
	obs.RecordAssistantShapeCall(e.hit.rule, outcome, o.cfg.Profile.Name)
}
