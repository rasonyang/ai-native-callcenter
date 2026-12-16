// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"log/slog"
	"slices"
	"strings"
	"sync"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/obs"
)

// The line of a non-terminal phase, checked (#797). A phase's announce is a
// line said as written, but a Realtime engine only says it as best it can: on
// qwen the model sometimes says something else, or part of it, or reads the
// direction aloud (direction_leak.go). A closing line has been checked since
// #262 (callActions.onTurnDone); the opening is judged by its words (#715,
// judgeOpeningWords). A line of a phase the call goes on from had no check at
// all, and a missed one left the caller without the offer, the question or the
// notice the flow had moved on to say.
//
// phaseLineWatch follows the line asked for through sayPhaseLine. The turn that
// says it is the first spoken-line turn to start after the ask (Session.
// SpeakPhaseLine marks it; a line the provider asks for again after a turn that
// called a tool and said nothing, W-Q10, is the same line's turn, and the
// session follows it, so the watch never asks on top of it). At that turn's end
// its words (cut at a direction's wording, by the gate) are judged against the
// rendered line by the opening's rule (judgeLineWords); a turn with no
// transcript counts as said when it played. A line that was not said is asked
// for once more, with the same text, after the caller has heard the turn (its
// PLAYBACK_DONE), or at once when it played nothing. Not when:
//
//   - the caller cut the turn (a barge-in, the provider's cancellation for
//     speech, a keypress), or spoke, pressed a key or finished an utterance
//     while it was being made or before it was heard: that is the caller's
//     turn to answer (#758 owns what is owed after a cut);
//   - the flow left the phase, an ending is armed or under way, or the session
//     is sealed.
//
// Once per line. A second turn that does not say it is logged at WARN, and
// nothing more is done: a third request would only drag the call out.
//
// The re-asked turn is the same line, not another reply. The engine counts a
// reply toward maxTurnsWithoutTool only while the caller's words await one
// (OnBotTurnDone), and the first line turn has already consumed that, so the
// re-ask adds nothing; the claim watch judges both turns alike.
type phaseLineWatch struct {
	mu sync.Mutex
	// isActive says a line was asked for and not yet settled.
	isActive bool
	// node is the phase the line belongs to, line the text as rendered when it
	// was first asked for.
	node, line string
	// isReasked says the line has been asked for once more.
	isReasked bool
	// waitTurn is the line turn that was not said and whose playback the
	// re-ask waits for, zero for none.
	waitTurn int
	// saidTurn is the line turn whose words were the line's and whose playback
	// its outcome waits for (SAID is only counted once the caller has heard
	// the turn), zero for none.
	saidTurn int
}

// asked starts watching a line that has just been asked for, replacing any
// earlier one.
func (w *phaseLineWatch) asked(node, line string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.isActive, w.node, w.line, w.isReasked, w.waitTurn, w.saidTurn = true, node, line, false, 0, 0
}

// current is what is being watched.
func (w *phaseLineWatch) current() (node, line string, isReasked, isActive bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.node, w.line, w.isReasked, w.isActive
}

// finish ends the watch.
func (w *phaseLineWatch) finish() {
	w.mu.Lock()
	w.isActive, w.waitTurn, w.saidTurn = false, 0, 0
	w.mu.Unlock()
}

// waitFor says the re-ask waits for turn's playback.
func (w *phaseLineWatch) waitFor(turn int) {
	w.mu.Lock()
	w.waitTurn = turn
	w.mu.Unlock()
}

// takeWait reports whether turn is the one the re-ask waits for, and clears it.
func (w *phaseLineWatch) takeWait(turn int) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.isActive || w.waitTurn == 0 || w.waitTurn != turn {
		return false
	}
	w.waitTurn = 0
	return true
}

// isWaiting reports whether the watch waits for a turn's playback: a re-ask for
// a turn that did not say the line, or the outcome of one that did.
func (w *phaseLineWatch) isWaiting() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.isActive && (w.waitTurn != 0 || w.saidTurn != 0)
}

// holdSaid says the outcome waits for turn's playback.
func (w *phaseLineWatch) holdSaid(turn int) {
	w.mu.Lock()
	w.saidTurn = turn
	w.mu.Unlock()
}

// takeSaid reports whether turn is the one whose outcome waits for its
// playback, and whether the line it said was the one asked for once more.
func (w *phaseLineWatch) takeSaid(turn int) (isReasked, ok bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.isActive || w.saidTurn == 0 || w.saidTurn != turn {
		return false, false
	}
	w.saidTurn = 0
	return w.isReasked, true
}

// takeAnySaid is takeSaid for whichever turn it is.
func (w *phaseLineWatch) takeAnySaid() (isReasked, ok bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.isActive || w.saidTurn == 0 {
		return false, false
	}
	w.saidTurn = 0
	return w.isReasked, true
}

// reasked records that the line was asked for once more.
func (w *phaseLineWatch) reasked() {
	w.mu.Lock()
	w.isReasked, w.waitTurn = true, 0
	w.mu.Unlock()
}

// onPhaseLineTurnDone judges the TURN_DONE of the turn the session took for the
// phase line. madeToolCall says the turn called a tool and the consumer was
// handed the call; event.isLineReasked says the provider has already asked for
// the line again after it (the Realtime client withholds a line turn's call and
// asks again before it reports the turn's end). Either way the turn did not say
// the line and the provider asks for it again itself, so the watch asks nothing
// and waits for that turn, which counts as the one ask more: a miss there is
// the last.
func (o *Orchestrator) onPhaseLineTurnDone(event Event, madeToolCall bool, session *Session,
	runtime *flow.Runtime, actions *callActions, log *slog.Logger) {

	w := &actions.phaseLine
	node, line, isReasked, isActive := w.current()
	if !isActive {
		return
	}
	providerName := o.cfg.Profile.Name
	log = log.With("node", node, "turn", event.Turn)
	if madeToolCall || event.isLineReasked {
		log.Info("the turn asked to say the phase's line made a tool call; waiting for the line the provider asks again",
			"isLineReasked", event.isLineReasked)
		w.reasked()
		return
	}
	if (event.IsInterrupted && !event.IsDropped) || event.isCallerActed {
		w.finish()
		obs.RecordPhaseLine(obs.PhaseLineCut, providerName)
		log.Info("the phase's line was cut or spoken over; not judged")
		return
	}
	words := judgeLineWords(line, event.soFar.text, event.isTextCut)
	isSaid := !event.IsDropped && (words == openingWordsSaid || (words == openingWordsNone && event.HasAudio))
	if isSaid {
		if !event.HasAudio {
			// Nothing to hear: the outcome is known.
			o.recordPhaseLineSaid(w, isReasked)
			return
		}
		// Counted when the caller has heard the turn: one who cuts it, or
		// speaks over it, is CUT, and nothing else (onPhaseLinePlaybackDone).
		w.holdSaid(event.Turn)
		return
	}
	if isReasked {
		w.finish()
		obs.RecordPhaseLine(obs.PhaseLineNotSaid, providerName)
		log.Warn("the phase line was not said", "words", words.String(), "hasAudio", event.HasAudio)
		return
	}
	if why := o.phaseLineExcluded(node, session, runtime, actions); why != "" {
		w.finish()
		obs.RecordPhaseLine(obs.PhaseLineSkipped, providerName)
		log.Info("the phase's line was not said, and is not asked for again", "why", why)
		return
	}
	if !event.HasAudio {
		// Nothing was played: nobody has anything to hear first. Unless
		// something else is being made already: a turn the model went on to, or
		// a line another path asked for, and a request of ours would cut it off
		// or replace it.
		if session.isTurnGenerating() {
			w.finish()
			obs.RecordPhaseLine(obs.PhaseLineSkipped, providerName)
			log.Info("the phase's line was not said, and is not asked for again", "why", "a turn is being made")
			return
		}
		o.askPhaseLineAgain(session, runtime, actions, log, words)
		return
	}
	log.Info("the turn asked to say the phase's line did not say it; "+
		"the line is asked for once more when the caller has heard the turn",
		"words", words.String())
	w.waitFor(event.Turn)
}

// recordPhaseLineSaid ends the watch with the line said.
func (o *Orchestrator) recordPhaseLineSaid(w *phaseLineWatch, isReasked bool) {
	w.finish()
	outcome := obs.PhaseLineSaid
	if isReasked {
		outcome = obs.PhaseLineSaidAgain
	}
	obs.RecordPhaseLine(outcome, o.cfg.Profile.Name)
}

// onPhaseLinePlaybackDone asks for the line once more when the caller has heard
// the turn that did not say it.
func (o *Orchestrator) onPhaseLinePlaybackDone(event Event, session *Session,
	runtime *flow.Runtime, actions *callActions, log *slog.Logger) {

	w := &actions.phaseLine
	if event.isPhaseLine {
		if isReasked, ok := w.takeSaid(event.Turn); ok {
			o.recordPhaseLineSaid(w, isReasked)
			return
		}
	}
	if !event.isPhaseLine || !w.takeWait(event.Turn) {
		return
	}
	node, _, _, _ := w.current()
	providerName := o.cfg.Profile.Name
	log = log.With("node", node, "turn", event.Turn)
	if why := o.phaseLineExcluded(node, session, runtime, actions); why != "" {
		w.finish()
		obs.RecordPhaseLine(obs.PhaseLineSkipped, providerName)
		log.Info("the phase's line was not said, and is not asked for again", "why", why)
		return
	}
	if session.isTurnGenerating() {
		// Something else is being said already: it is the caller's answer or
		// another line, and asking over it would cut it off.
		w.finish()
		obs.RecordPhaseLine(obs.PhaseLineSkipped, providerName)
		log.Info("the phase's line was not said, and is not asked for again", "why", "a turn is being made")
		return
	}
	o.askPhaseLineAgain(session, runtime, actions, log, openingWordsOther)
}

// onPhaseLineCallerActed ends a re-ask that waits for the caller to hear a
// turn: the caller spoke, pressed a key or cut it, and what they said is the
// next turn's to answer.
func (o *Orchestrator) onPhaseLineCallerActed(actions *callActions, log *slog.Logger) {
	w := &actions.phaseLine
	if !w.isWaiting() {
		return
	}
	node, _, _, _ := w.current()
	w.finish()
	obs.RecordPhaseLine(obs.PhaseLineCut, o.cfg.Profile.Name)
	log.Info("the caller acted before the phase's line turn was heard out; counted as cut, nothing asked", "node", node)
}

// onPhaseLineOtherTurnDone ends a re-ask that waits for the playback of a turn
// when another turn has ended first: the floor has moved on.
func (o *Orchestrator) onPhaseLineOtherTurnDone(actions *callActions, log *slog.Logger) {
	w := &actions.phaseLine
	if !w.isWaiting() {
		return
	}
	node, _, _, _ := w.current()
	if isReasked, ok := w.takeAnySaid(); ok {
		// A turn that said the line, with no cut seen: counted as said.
		o.recordPhaseLineSaid(w, isReasked)
		return
	}
	w.finish()
	obs.RecordPhaseLine(obs.PhaseLineSkipped, o.cfg.Profile.Name)
	log.Info("another turn ended before the phase's line was asked for again; not asked",
		"node", node, "why", "the floor moved on")
}

// phaseLineExcluded says why a line that was not said must not be asked for
// again, empty when it may be.
func (o *Orchestrator) phaseLineExcluded(node string, session *Session, runtime *flow.Runtime,
	actions *callActions) string {

	switch {
	case runtime.Engine().NodeID() != node:
		return "the flow left the phase"
	case actions.IsEndingUnderway():
		return "an ending is armed or under way"
	case session.isSealedNow():
		return "the session is sealed"
	case session.isClosed():
		return "the call is closed"
	}
	return ""
}

// askPhaseLineAgain asks for the line once more, once.
func (o *Orchestrator) askPhaseLineAgain(session *Session, runtime *flow.Runtime, actions *callActions,
	log *slog.Logger, words lineWords) {

	w := &actions.phaseLine
	_, line, _, _ := w.current()
	providerName := o.cfg.Profile.Name
	if err := session.SpeakPhaseLine(line); err != nil {
		w.finish()
		obs.RecordPhaseLine(obs.PhaseLineSkipped, providerName)
		log.Warn("could not ask for the phase's line again", "error", err)
		return
	}
	w.reasked()
	obs.RecordPhaseLine(obs.PhaseLineAskedAgain, providerName)
	log.Info("the turn asked to say the phase's line did not say it; asking for it once more",
		"words", words.String())
}

// isFlowLineWords reports whether a final BOT_SAID of the phase line's turn
// says the line the watch is on, by the rule that judges the turn (judgeLineWords):
// then its words are the flow's, and neither the claim watch nor the farewell
// watch judges them, as for a wait line. A turn judged to have said something
// else is the model's own words and is judged as any. Logged once per call and
// turn.
func (o *Orchestrator) isFlowLineWords(event Event, w *phaseLineWatch, log *slog.Logger) bool {
	_, line, _, isActive := w.current()
	if !isActive || judgeLineWords(line, event.Text, false) != openingWordsSaid {
		return false
	}
	log.Info("the words of the phase's line turn are the flow's line; not judged as the model's own claim or goodbye",
		"turn", event.Turn)
	return true
}

// phaseLineTally is a call's mid-call announces of non-terminal phases as
// step 0 of #758 counts them, for the call's one "ai phase lines" log line.
// Guarded by backchannelState.mu.
type phaseLineTally struct {
	started           int
	heard             int
	cuts              int
	beforeFinalClause int
	inFinalClause     int
	ack               int
	greeting          int
	other             int
	blank             int
	missing           int
	// lastHeardSeq is the highest phaseLineSeq counted as heard in full, so
	// one started announce counts as heard at most once.
	lastHeardSeq int
	// nodes lists the distinct nodes that started a mid-call announce on this
	// call, in the order they were first started.
	nodes []string
}

func (t *phaseLineTally) addStarted(node string) {
	t.started++
	if node != "" && !slices.Contains(t.nodes, node) {
		t.nodes = append(t.nodes, node)
	}
}

func (t *phaseLineTally) addHeard(seq int) bool {
	if seq <= 0 || seq <= t.lastHeardSeq {
		return false
	}
	t.lastHeardSeq = seq
	t.heard++
	return true
}

func (t *phaseLineTally) addCut(position, utterance string) {
	t.cuts++
	switch position {
	case obs.PhaseLineCutInFinalClause:
		t.inFinalClause++
	default:
		t.beforeFinalClause++
	}
	switch utterance {
	case obs.PhaseLineCutAck:
		t.ack++
	case obs.PhaseLineCutGreeting:
		t.greeting++
	case obs.PhaseLineCutOther:
		t.other++
	case obs.PhaseLineCutBlank:
		t.blank++
	case obs.PhaseLineCutMissing:
		t.missing++
	}
}

// notePhaseLineStarted records one mid-call announce started through
// sayPhaseLine (#758, step 0).
func (s *Session) notePhaseLineStarted(node string) {
	s.bc.mu.Lock()
	s.bc.phaseLines.addStarted(node)
	s.bc.mu.Unlock()
	obs.RecordPhaseLineStarted(s.cfg.FlowSlug, node, s.providerName)
}

// notePhaseLineHeard records one mid-call announce heard by the caller to its
// end (PLAYBACK_DONE with audio, not muted, words judged as the line or
// absent), at most once per start (#758, step 0).
func (s *Session) notePhaseLineHeard(node string, seq int) {
	s.bc.mu.Lock()
	ok := s.bc.phaseLines.addHeard(seq)
	s.bc.mu.Unlock()
	if !ok {
		return
	}
	obs.RecordPhaseLineHeard(s.cfg.FlowSlug, node, s.providerName)
}

// phaseLineCutPosition reports whether cut fell before or inside the final
// clause of line (#758, step 0), by the same rule as openingHeardToItsEnd:
// only a cut after generation finished is dated by cutInFinalClause; a cut
// while still generating is always BEFORE_FINAL_CLAUSE.
func phaseLineCutPosition(line string, cut Event) string {
	if !cut.IsGenerating {
		if _, ok := cutInFinalClause(line, cut.Played, cut.Unplayed); ok {
			return obs.PhaseLineCutInFinalClause
		}
	}
	return obs.PhaseLineCutBeforeFinalClause
}

// classifyPhaseLineCutUtterance classifies the final transcript of an
// utterance that cut a mid-call phase announce, for counting only (#758, step
// 0). It does not change cut.verdict: outside the opening, a greeting still
// carries cutVerdictContent so tool-refusal behaviour is untouched.
func classifyPhaseLineCutUtterance(language, text string, isAck bool) string {
	if text == "" {
		return obs.PhaseLineCutBlank
	}
	if isAck {
		return obs.PhaseLineCutAck
	}
	if classifyGreeting(language, text) == verdictGreeting {
		return obs.PhaseLineCutGreeting
	}
	return obs.PhaseLineCutOther
}

// finishPhaseLines logs the call's mid-call phase announces in one "ai phase
// lines" line when the call had any (#758, step 0), after finishTurnCuts has
// settled any open cut as MISSING.
func (s *Session) finishPhaseLines() {
	s.bc.mu.Lock()
	t := s.bc.phaseLines
	nodes := slices.Clone(t.nodes)
	s.bc.mu.Unlock()
	if t.started+t.heard+t.cuts == 0 {
		return
	}
	args := []any{
		"started", t.started, "heard", t.heard, "cuts", t.cuts,
		"cutsBeforeFinalClause", t.beforeFinalClause, "cutsInFinalClause", t.inFinalClause,
		"cutsAck", t.ack, "cutsGreeting", t.greeting, "cutsOther", t.other,
		"cutsBlank", t.blank, "cutsMissing", t.missing,
		"nodes", strings.Join(nodes, ","),
	}
	if s.cfg.FlowSlug != "" {
		args = append(args, "flow", s.cfg.FlowSlug)
	}
	if s.cfg.CampaignID != "" {
		args = append(args, "campaignId", s.cfg.CampaignID)
	}
	s.log.Info("ai phase lines", args...)
}
