// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"strings"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/calleeshape"
	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/obs"
)

// A call assistant that plays the customer (#743). A phone's call assistant
// can answer a campaign call and never say it is one: it greets like a person
// and then asks one product question after another, often the same ones again.
// It says none of the wording of #409 (machine_wording.go), every question is a
// legitimate tool call, and the model answers each one, so the call runs its
// whole question path and records a lead nobody gave. What gives it away is
// the shape of its side of the call, which internal/calleeshape counts: the
// same long sentence said again word for word, or a run of long question turns
// with almost no short reply.
//
// This file is the session's half: on a Chinese call the platform placed to a
// customer (Config.IsPlacedToCustomer, the gate of #409; a call in any other
// language is never judged, because the rule's lines were calibrated on
// Chinese calls only), the call's words are kept in order and, after every
// final caller transcript, the rule is judged on the call so far: a verbatim
// repeat (calleeshape.Repetition, said in two turns the bot spoke between)
// first, else the assistant shape under inCallShapeLimits. The first hit is the
// call's only one: it is remembered, it marks the call as answered by a machine
// (obs.MachineCustomerPlayingAssistant, unless wording marked it first), and
// nothing more is judged. It is made before the final is told to any wait for
// it (noteCallerFinal), so a lead guard waiting for this utterance judges it
// marked, and it rides on the final's CUSTOMER_SAID to the orchestrator
// (Event.assistantShape), which ends the call (assistant_ending.go). The rule
// runs on a call wording has already marked too: only this rule ends a call.
//
// The words are the ones the stored transcript shows, as closely as the session
// can tell: a callee line for every final caller transcript with words, an
// acknowledgement the session held and declined included (it is recorded as
// the caller's words), and a bot line for every final bot transcript of a turn
// that is not muted when it is emitted (emit sites: the OutputTranscript case
// and emitDueBotFinals). Keypresses never reach here: they are no transcript,
// and calleeshape would not count their rows anyway. One known divergence: a
// bot turn muted after its final was emitted (drive mutes the turn that made a
// move into a closing phase with a line) counts here as a line between two
// callee turns and is left out of the stored rows. A bot line only separates
// callee turns into stretches; its words are not kept.

// inCallShapeLimits are the assistant shape's lines in the call. They were
// chosen from an in-call replay recorded on #743 (each rule evaluated after
// every callee transcript row, on the call up to that row, over one
// deployment's answered Chinese campaign calls), on which no person-labelled
// call fired at any prefix. They differ on purpose from the post-call judge's
// 6 turns and 4 questions (internal/leadjudge): the judge reads the finished
// transcript and decides only the lead, while this rule fires on a call as it
// grows and ends it, and the lower minimums fire earlier in the call. The
// median of 10 and the one short reply after the two greeting turns are the
// judge's. Provisional, as the judge's are: they await more field data.
var inCallShapeLimits = calleeshape.ShapeLimits{
	MinTurns:        5,
	MinQuestions:    3,
	MinMedian:       10,
	MaxShortReplies: 1,
	GreetingTurns:   2,
}

// maxShapeLines bounds the words a call keeps for the rule: its first lines,
// the callee's and the bot's together. A call that has not shown the shape by
// then is not judged further; nothing more is kept.
const maxShapeLines = 400

// assistantHit is what the rule saw when it recognised the call: the rule that
// decided (obs.AssistantShapeRule*), the callee turn it fired on (from 1), and
// the counts of the call so far. Never the callee's words.
type assistantHit struct {
	rule       string
	calleeTurn int
	// turns, questions, medianTurn and shortReplies are the shape's counts
	// (calleeshape.AssistantShape under inCallShapeLimits): the short replies
	// leave the greeting turns out.
	turns, questions, medianTurn, shortReplies int
	// repeatTimes and sentenceLength are the repetition's
	// (calleeshape.Repetition): 0 and 0 when no sentence was said again.
	repeatTimes, sentenceLength int
}

// judgeAssistantShape judges the call's words so far (lines, in order) for a
// call assistant playing the customer: a verbatim repeat first, then the
// assistant shape. Pure; it runs off the frame path, once per final caller
// transcript.
func judgeAssistantShape(lines []calleeshape.Line) (assistantHit, bool) {
	turns := calleeshape.TurnsOf(lines, flow.LangZH)
	isShape, n, questions, median, shortReplies := calleeshape.AssistantShape(turns, flow.LangZH, inCallShapeLimits)
	times, size := calleeshape.Repetition(turns)
	hit := assistantHit{calleeTurn: n, turns: n, questions: questions, medianTurn: median,
		shortReplies: shortReplies, repeatTimes: times, sentenceLength: size}
	switch {
	case times >= 2:
		hit.rule = obs.AssistantShapeRuleRepetition
	case isShape:
		hit.rule = obs.AssistantShapeRuleShape
	default:
		return assistantHit{}, false
	}
	return hit, true
}

// isShapeJudged reports whether this call is judged for a call assistant
// playing the customer: placed to a customer, in Chinese.
func (s *Session) isShapeJudged() bool {
	return s.cfg.IsPlacedToCustomer && flow.Lang(s.cfg.Session.Language) == flow.LangZH
}

// noteAssistantShape keeps one final caller transcript for the rule and judges
// the call so far, returning the hit when this final made it, nil otherwise. A
// hit marks the call as answered by a machine unless it is marked already,
// logs one line and counts the mark once; from then on nothing is kept or
// judged. Called from noteCallerFinal before the final is told to any wait
// for it, and only ever from the provider's event loop, so no two judgements
// run at once.
func (s *Session) noteAssistantShape(text string) *assistantHit {
	if !s.isShapeJudged() || strings.TrimSpace(text) == "" {
		return nil
	}
	s.ct.mu.Lock()
	if s.ct.assistantHit != nil || len(s.ct.shapeLines) >= maxShapeLines {
		s.ct.mu.Unlock()
		return nil
	}
	s.ct.shapeLines = append(s.ct.shapeLines, calleeshape.Line{IsCallee: true, Text: text})
	// Lines are only ever appended: the prefix read outside the lock is never
	// written again.
	lines := s.ct.shapeLines
	s.ct.mu.Unlock()

	hit, ok := judgeAssistantShape(lines)
	if !ok {
		return nil
	}
	s.ct.mu.Lock()
	if s.ct.assistantHit != nil {
		s.ct.mu.Unlock()
		return nil
	}
	s.ct.assistantHit = &hit
	isFirstMark := s.ct.machineCategory == ""
	if isFirstMark {
		s.ct.machineCategory = obs.MachineCustomerPlayingAssistant
	}
	category := s.ct.machineCategory
	s.ct.mu.Unlock()

	s.log.Info("a call assistant playing the customer was recognised; the call is marked as answered "+
		"by a machine and records no interest from here on",
		"rule", hit.rule, "calleeTurn", hit.calleeTurn, "turns", hit.turns, "questions", hit.questions,
		"medianTurn", hit.medianTurn, "shortRepliesAfterGreeting", hit.shortReplies,
		"repeatTimes", hit.repeatTimes, "sentenceLength", hit.sentenceLength,
		"minTurns", inCallShapeLimits.MinTurns, "minQuestions", inCallShapeLimits.MinQuestions,
		"minMedian", inCallShapeLimits.MinMedian, "maxShortReplies", inCallShapeLimits.MaxShortReplies,
		"greetingTurns", inCallShapeLimits.GreetingTurns, "minRepeatedSize", calleeshape.MinRepeatedSize,
		"category", category, "isMarkedByThisRule", isFirstMark)
	if isFirstMark {
		obs.RecordMachineAnswered(category, s.providerName)
	}
	return &hit
}

// noteBotLine keeps a bot line for the rule, where a final BOT_SAID of a turn
// that is not muted now is about to be emitted (see the top of this file for
// the one divergence from the stored rows). Only its place counts, so its
// words are not kept. It takes Session.mu and then callerTurns.mu, so it is
// called with neither held.
func (s *Session) noteBotLine(said Event) {
	if !said.IsFinal || strings.TrimSpace(said.Text) == "" || !s.isShapeJudged() || s.isMutedTurn(said.Turn) {
		return
	}
	s.ct.mu.Lock()
	defer s.ct.mu.Unlock()
	if s.ct.assistantHit != nil || len(s.ct.shapeLines) >= maxShapeLines {
		return
	}
	s.ct.shapeLines = append(s.ct.shapeLines, calleeshape.Line{})
}

// assistantShapeHit is the rule's hit on this call, and whether there is one
// (noteAssistantShape). Set once and never cleared.
func (s *Session) assistantShapeHit() (assistantHit, bool) {
	s.ct.mu.Lock()
	defer s.ct.mu.Unlock()
	if s.ct.assistantHit == nil {
		return assistantHit{}, false
	}
	return *s.ct.assistantHit, true
}

// isAssistantRecognised reports whether the rule has recognised this call
// (assistantShapeHit): from then on the call has nothing to say the opening
// again for (canSayOpeningAgainWithin, isOfferUnheard).
func (s *Session) isAssistantRecognised() bool {
	_, ok := s.assistantShapeHit()
	return ok
}

// floorProgress is what the bot has done with the floor, as the
// assistant-shape ending's backstop compares it (assistant_ending.go): the
// turn in progress, the frames it has queued, the frames still waiting to be
// played, and when the turn asked for last expires. Any change between two
// looks is progress; none is a floor that is stuck.
type floorProgress struct {
	turn, queued, pending int
	owedUntil             time.Time
}

// floorProgress is the floor as it stands now.
func (s *Session) floorProgress() floorProgress {
	s.mu.Lock()
	defer s.mu.Unlock()
	return floorProgress{turn: s.turnSeq, queued: s.framesQueued, pending: s.leg.Pending(),
		owedUntil: s.turnOwedUntil}
}
