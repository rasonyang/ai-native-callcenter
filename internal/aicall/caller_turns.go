// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"strings"
	"sync"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/calleeshape"
	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
)

// This file is the session's half of the lead guard (#612, lead_guard.go): for
// a tool call that would record the customer's interest, which caller utterance
// it answers, whether that utterance began before the caller had heard the
// opening to its final clause (#598), and the utterance's final transcript.
//
// The link is the same on every engine, because no provider names on a tool
// call the caller item it answers. A response answers what the caller had said
// when it began: the latest utterance that had ended by then (speech_stopped,
// which the Realtime engines send before the commit their response follows, and
// doubao sends right after the final transcript), or, on a session that holds
// speech (openai, backchannel_hold.go), the latest one whose turn was asked for
// (AnswerCallerTurn): a held utterance is not answered until its words are
// known, and a declined acknowledgement never is. The snapshot is taken as the
// response starts (beginTurn) and rides on each of its TOOL_CALLs, as the cut
// of #403 does, so a later response answering a tool result still answers the
// caller's words that led to it.
//
// The final transcript is matched to the utterance by item id where the wire
// gives one and the ids agree; otherwise, as for a dialect whose speech events
// carry none, it is the oldest utterance still waiting for one. A final that
// matches no utterance (an engine that reports transcripts and no speech) is an
// utterance of its own, already over.

// maxCallerTurns is how many recent utterances the session keeps. A tool call
// answers the latest; a few more cover finals that arrive out of order.
const maxCallerTurns = 8

// openingCutWindow is how long before a speech start an engine's own cut of the
// opening, or one judged an echo, may come and still be that speech's. An
// engine with turn detection of its own (qwen, grok, doubao, gateway) cancels
// the turn the moment it hears the caller and reports the speech after it, in
// the same moment.
const openingCutWindow = time.Second

// callerTurn is one caller utterance as the lead guard knows it. Its fields
// are guarded by callerTurns.mu; seq and done never change.
type callerTurn struct {
	// seq numbers the utterances of the call from 1.
	seq    int
	itemID string
	// isStopped says the speech ended (speech_stopped). isAnswerAsked says,
	// on a session that holds speech, that its turn was asked for.
	isStopped     bool
	isAnswerAsked bool
	// isDeclined says it was an acknowledgement or a greeting the session held
	// and declined: no turn answers it.
	isDeclined bool
	// isOpeningUnheard says it began over the call's opening line, its replay,
	// or while a cut opening was owed, before the caller had heard the
	// opening's final clause (isOverUnheardOpening, noteOpeningCut).
	isOpeningUnheard bool
	// isEcho says it began with a cut, or with speech that was held or that the
	// barge-in guard ignored, judged to be the bot's own echo (#1259,
	// noteProviderEcho, noteEcho): it is no answer to anything.
	isEcho bool
	// afterTurn is the bot turn that was the latest when it began: the one the
	// caller was answering (value_guard.go).
	afterTurn int
	// The final transcript, when it came, and when.
	isFinal bool
	text    string
	finalAt time.Time
	// isWaitSpent says a tool call has already waited leadFinalWait for the
	// final and it did not come: a later one does not wait again.
	isWaitSpent bool
	// done closes when the final arrives.
	done chan struct{}
}

// callerTurns is the session's record of the call's recent utterances.
// mu is a leaf: nothing else is locked while it is held.
type callerTurns struct {
	mu   sync.Mutex
	list []*callerTurn
	seq  int
	// openingCutAt is when an engine's own cut of the opening, before its
	// final clause, came with no utterance under way: the speech start that
	// follows within openingCutWindow began over the unheard opening.
	openingCutAt time.Time
	// echoCutAt is the same for an engine's own cut judged an echo.
	echoCutAt time.Time
	// machineCategory is the kind of machine that marked the call as answered
	// by one (obs.Machine*): its wording (machine_wording.go), or the
	// assistant-shape rule (assistant_shape.go), whichever came first; empty
	// while it is not marked. Set once and never cleared.
	machineCategory string
	// shapeLines are the call's words in order, for the assistant-shape rule
	// (#743, assistant_shape.go): a callee line per final caller transcript
	// with words, a bot line per final bot transcript of a turn not muted,
	// at most maxShapeLines, kept only on a call the rule judges. Only ever
	// appended. assistantHit is the rule's hit, nil until it fired; set once
	// and never cleared, and nothing more is kept once it is set.
	shapeLines   []calleeshape.Line
	assistantHit *assistantHit
	// isOpeningHeard says the caller has heard the call's opening line, or its
	// replay, to its final clause at least once (#715): one of them played to
	// the caller in full, with audio and not muted (noteOpeningHeard), or was
	// cut inside its final clause (cutInFinalClause: noteOpeningCut, and a
	// speech start dated there, isOverUnheardOpening). Only a turn whose own
	// words are the opening's counts, or one with no transcript to judge
	// (opening_words.go): a turn the session took for the opening or the
	// replay that said something else never does. No other bot line sets it
	// and no caller transcript does. False at the start; set once and never
	// cleared.
	isOpeningHeard bool
	// isLaterTurnHeard says the caller has heard some of a turn of the bot's
	// that was neither the opening nor its replay (noteLaterTurnLocked). Set
	// once and never cleared.
	isLaterTurnHeard bool
}

// noteLaterTurnLocked records the turn in progress as a later one the caller
// has heard (isLaterTurnHeard): an audible frame of it was played, it was not
// muted, and the session did not take it for the opening or its replay. It is
// asked as the next turn starts and when the call has ended. The caller holds
// Session.mu.
func (s *Session) noteLaterTurnLocked() {
	if !s.turnPlayedLocked() || s.isOpeningTurnLocked(s.turnSeq) || s.isMutedTurnLocked(s.turnSeq) {
		return
	}
	s.ct.mu.Lock()
	s.ct.isLaterTurnHeard = true
	s.ct.mu.Unlock()
}

// openingAtEnd is what became of the call's opening line, asked once the call
// has ended: every pump has returned and the leg sends nothing more, so what
// is still queued on it was never heard (#1180). Heard is isOpeningHeard, the
// lead guard's own rule. Unheard, the call went on past the opening if the
// caller heard some of a later turn, and otherwise ended during it.
func (s *Session) openingAtEnd() campaign.BotOpening {
	if !s.hasOpeningLine() {
		return campaign.BotOpeningNone
	}
	if s.isOpeningHeard() {
		return campaign.BotOpeningHeard
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.noteLaterTurnLocked()
	s.ct.mu.Lock()
	defer s.ct.mu.Unlock()
	if s.ct.isLaterTurnHeard {
		return campaign.BotOpeningSpokenOver
	}
	return campaign.BotOpeningLeftDuring
}

// markOpeningHeard records that the caller has heard the opening to its final
// clause (isOpeningHeard). It takes only mu, a leaf, so it may be called with
// Session.mu or bc.mu held.
func (c *callerTurns) markOpeningHeard() {
	c.mu.Lock()
	c.isOpeningHeard = true
	c.mu.Unlock()
}

// hasHeardOpening is callerTurns.isOpeningHeard as recorded so far. It takes
// only mu, a leaf, so it may be called with bc.mu held.
func (c *callerTurns) hasHeardOpening() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.isOpeningHeard
}

// isOpeningHeard reports whether the caller has heard the opening, or its
// replay, to its final clause at least once (callerTurns.isOpeningHeard).
// A call with no opening line never has. An opening whose audio has all left
// the queue by now counts, though no playback marker has said so yet
// (settleOpeningTail).
func (s *Session) isOpeningHeard() bool {
	s.settleOpeningTail()
	s.ct.mu.Lock()
	defer s.ct.mu.Unlock()
	return s.ct.isOpeningHeard
}

// settleOpeningTail records the opening as heard when its tail, queued when
// it finished generating (Session.isOpeningTailQueued), has all left the leg's
// queue: no more frames are waiting than later turns queued behind it. Its own
// playback marker can miss that, because a turn that starts while the opening
// still plays (the response a tool result asks for while the replay is heard)
// makes the marker stale; the flush that ends the tail without it being heard
// is judged in stopPlaybackLocked.
func (s *Session) settleOpeningTail() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.isOpeningTailQueued || s.leg.Pending() > s.framesBehindOpening {
		return
	}
	s.isOpeningTailQueued = false
	if s.openingWordsLocked(s.openingTailTurn) != openingWordsOther {
		s.ct.markOpeningHeard()
	}
}

// openingTail is a moment in the opening's (or replay's) queued rest while it
// waits behind a later turn: which turn said it, and how much of it has played
// and has not.
type openingTail struct {
	turn             int
	played, unplayed time.Duration
}

// openingTailLocked places a moment in the opening's queued rest, given the
// frames in the leg's queue then, or taken out of it by a flush. ok is false
// when the turn in progress is the opening's or a replay's, which is dated as
// itself, or the rest has all played. The caller holds mu.
func (s *Session) openingTailLocked(queued int) (tail openingTail, ok bool) {
	if !s.isOpeningTailQueued || s.isOpeningTurnLocked(s.turnSeq) || queued <= s.framesBehindOpening {
		return openingTail{}, false
	}
	left := queued - s.framesBehindOpening
	return openingTail{
		turn:     s.openingTailTurn,
		played:   time.Duration(max(s.openingTailFrames-left, 0)*frameDurationMs) * time.Millisecond,
		unplayed: time.Duration(left*frameDurationMs) * time.Millisecond,
	}, true
}

// noteCallerStarted records a caller utterance starting. It is called before
// anything acts on the speech (a barge-in flushes the audio it is dated by).
func (s *Session) noteCallerStarted(itemID string) {
	isUnheard := s.isOverUnheardOpening()
	afterTurn := s.currentTurn()
	now := time.Now()
	s.ct.mu.Lock()
	defer s.ct.mu.Unlock()
	if !s.ct.openingCutAt.IsZero() {
		isUnheard = isUnheard || now.Sub(s.ct.openingCutAt) <= openingCutWindow
		s.ct.openingCutAt = time.Time{}
	}
	isEcho := now.Sub(s.ct.echoCutAt) <= openingCutWindow
	s.ct.echoCutAt = time.Time{}
	s.ct.seq++
	s.ct.add(&callerTurn{seq: s.ct.seq, itemID: itemID, isOpeningUnheard: isUnheard, isEcho: isEcho,
		afterTurn: afterTurn, done: make(chan struct{})})
}

// noteEcho marks an utterance whose speech cut the bot by the session's own
// barge-in, was ignored inside its guard, or is held, as the bot's echo.
func (s *Session) noteEcho(itemID string) {
	s.ct.mu.Lock()
	defer s.ct.mu.Unlock()
	t := s.ct.byID(itemID)
	if t == nil {
		// A wire with no ids: the speech has just started.
		t = s.ct.list[len(s.ct.list)-1]
	}
	t.isEcho = true
}

// noteProviderEcho marks the utterance that began with an engine's own cut of
// turn, judged an echo: the one under way; or, when the engine tells of the cut
// only once its reply to those words has begun (isCurrent false), the one that
// reply answers, if it was said over the turn cut; or the next to start
// (echoCutAt), on an engine that cuts before it reports the speech.
func (s *Session) noteProviderEcho(turn int, isCurrent bool) {
	answered := s.callerTurnAnswered()
	s.ct.mu.Lock()
	defer s.ct.mu.Unlock()
	switch n := len(s.ct.list); {
	case n > 0 && !s.ct.list[n-1].isStopped:
		s.ct.list[n-1].isEcho = true
	case !isCurrent && answered != nil && answered.afterTurn == turn:
		answered.isEcho = true
	default:
		s.ct.echoCutAt = time.Now()
	}
}

// isEchoTurn reports whether an utterance began as an echo (callerTurn.isEcho).
func (s *Session) isEchoTurn(t *callerTurn) bool {
	s.ct.mu.Lock()
	defer s.ct.mu.Unlock()
	return t.isEcho
}

// isOverUnheardOpening reports whether caller speech starting now begins
// before the caller has heard the opening to its final clause: the opening
// line or its replay is being made or heard and has not reached its final
// clause, dated as #610 dates a cut of it (cutInFinalClause on the rendered
// line, from the played and unplayed audio; a line still being made, or not
// yet audible, is never in its final clause). A line whose rest is queued
// behind a later turn is dated the same way, against that rest
// (openingTailLocked). The clause and not the sentence
// (#598): an opening of a short greeting and then one long sentence that
// carries the offer and ends in the question has its final sentence start
// after the greeting, and words there have heard none of the offer. On an
// engine that cuts by itself, speech while a cut opening is owed
// (bc.isOpeningOwed: it was cut before it played in full and nothing has
// answered it since) and not yet heard to its final clause begins over it too:
// a cut in that clause leaves it owed until the words are in, and heard all the
// same.
// The cut itself dates the same utterance by the same clause
// (noteOpeningCut), so both of rule A's inputs agree. Speech that starts in the
// final clause finds the opening heard to it, and the call records so
// (isOpeningHeard, #715).
func (s *Session) isOverUnheardOpening() bool {
	s.mu.Lock()
	turn := s.turnSeq
	isLine := s.isOpeningTurnLocked(s.turnSeq)
	pending := s.leg.Pending()
	isLive := isLine && (s.isResponding || s.isBotSpeaking || (s.framesQueued > 0 && pending > 0))
	isDated := !s.isResponding && s.framesQueued > 0
	played := time.Duration(max(s.framesQueued-pending, 0)*frameDurationMs) * time.Millisecond
	unplayed := time.Duration(pending*frameDurationMs) * time.Millisecond
	if tail, ok := s.openingTailLocked(pending); ok {
		turn, isLive, isDated = tail.turn, true, true
		played, unplayed = tail.played, tail.unplayed
	}
	s.mu.Unlock()
	if isLive {
		if !isDated {
			return true
		}
		_, isHeard := cutInFinalClause(s.cfg.Session.OpeningText, played, unplayed)
		if isHeard && s.isOpeningSaidIn(turn) {
			s.ct.markOpeningHeard()
		}
		return !isHeard
	}
	if s.isHolding() {
		return false
	}
	// Owed or not, an opening since heard is not spoken over unheard.
	if s.isOpeningHeard() {
		return false
	}
	s.bc.mu.Lock()
	defer s.bc.mu.Unlock()
	return s.bc.isOpeningOwed
}

// noteOpeningCut is told of a cut over the opening (openCut, an engine that
// cuts by itself), with bc.mu held. A cut before the opening's final clause
// (openingHeardToItsEnd, as isOverUnheardOpening dates a speech start) marks
// the utterance under way as begun over the unheard opening; with none under
// way, the engine cut before it reported the speech, and the next speech start
// is marked (openingCutWindow). A cut inside the final clause finds the opening
// heard to it, and the call records so (isOpeningHeard, #715); nothing clears
// that.
func (s *Session) noteOpeningCut(cut *openCut) {
	// Another turn cut while the opening is owed, the opening since heard:
	// nothing was spoken over unheard.
	if !cut.isOpeningLine && s.ct.hasHeardOpening() {
		return
	}
	if _, isHeard := s.openingHeardToItsEnd(cut); isHeard {
		if cut.words != openingWordsOther {
			s.ct.markOpeningHeard()
		}
		return
	}
	s.ct.mu.Lock()
	defer s.ct.mu.Unlock()
	if n := len(s.ct.list); n > 0 && !s.ct.list[n-1].isStopped {
		s.ct.list[n-1].isOpeningUnheard = true
		return
	}
	s.ct.openingCutAt = time.Now()
}

func (s *Session) noteCallerStopped(itemID string) {
	s.ct.mu.Lock()
	defer s.ct.mu.Unlock()
	t := s.ct.byID(itemID)
	if t == nil {
		t = s.ct.oldest(func(t *callerTurn) bool { return !t.isStopped })
	}
	if t != nil {
		t.isStopped = true
	}
}

// noteCallerAnswerAsked records, on a session that holds speech, that the
// caller's turn for the utterance was asked for (AnswerCallerTurn). Speech the
// session never saw start is an utterance of its own.
func (s *Session) noteCallerAnswerAsked(itemID string) {
	afterTurn := s.currentTurn()
	s.ct.mu.Lock()
	defer s.ct.mu.Unlock()
	t := s.ct.byID(itemID)
	if t == nil && itemID == "" {
		t = s.ct.oldest(func(t *callerTurn) bool { return !t.isAnswerAsked && !t.isDeclined })
	}
	if t == nil {
		s.ct.seq++
		t = &callerTurn{seq: s.ct.seq, itemID: itemID, afterTurn: afterTurn, done: make(chan struct{})}
		s.ct.add(t)
	}
	t.isStopped, t.isAnswerAsked = true, true
}

// noteCallerDeclined records that the session declined an utterance it held
// (an acknowledgement, or a greeting over the opening): no turn answers it.
func (s *Session) noteCallerDeclined(itemID string) {
	s.ct.mu.Lock()
	defer s.ct.mu.Unlock()
	t := s.ct.byID(itemID)
	if t == nil && itemID == "" {
		t = s.ct.oldest(func(t *callerTurn) bool { return !t.isDeclined && !t.isAnswerAsked })
	}
	if t != nil {
		t.isDeclined = true
	}
}

// noteCallerFinal records an utterance's final transcript; isDeclined says the
// session declined it as an acknowledgement. A final that matches no utterance
// still waiting for one is an utterance of its own, already over; a second
// final for an utterance that has one changes nothing. Every final is first
// judged for a machine's wording (#409), and then, with the call so far, for a
// call assistant playing the customer (#743, assistant_shape.go), so the call
// is marked before a wait for this final ends. It returns that rule's hit when
// this final made it, for the final's event to carry, nil otherwise.
func (s *Session) noteCallerFinal(itemID, text string, isDeclined bool) *assistantHit {
	if strings.TrimSpace(text) != "" {
		s.noteCallerActivity()
	}
	s.noteMachineWording(text)
	hit := s.noteAssistantShape(text)
	afterTurn := s.currentTurn()
	s.ct.mu.Lock()
	defer s.ct.mu.Unlock()
	t := s.ct.byID(itemID)
	if t != nil && t.isFinal {
		return hit
	}
	if t == nil {
		t = s.ct.oldest(func(t *callerTurn) bool { return !t.isFinal })
	}
	if t == nil {
		s.ct.seq++
		t = &callerTurn{seq: s.ct.seq, itemID: itemID, isStopped: true, isAnswerAsked: !isDeclined,
			afterTurn: afterTurn, done: make(chan struct{})}
		s.ct.add(t)
	}
	t.isFinal, t.text, t.finalAt = true, text, time.Now()
	t.isDeclined = t.isDeclined || isDeclined
	close(t.done)
	return hit
}

// callerTurnOfFinal is the utterance a final transcript not recorded yet
// belongs to, matched as noteCallerFinal matches it; nil for none.
func (s *Session) callerTurnOfFinal(itemID string) *callerTurn {
	s.ct.mu.Lock()
	defer s.ct.mu.Unlock()
	if t := s.ct.byID(itemID); t != nil {
		return t
	}
	return s.ct.oldest(func(t *callerTurn) bool { return !t.isFinal })
}

// answeredCallerTurnLocked is the utterance a response starting now answers
// (see the top of this file), nil when the caller has said nothing it could.
// The caller holds mu.
func (s *Session) answeredCallerTurnLocked() *callerTurn {
	isHolding := s.isHolding()
	s.ct.mu.Lock()
	defer s.ct.mu.Unlock()
	for i := len(s.ct.list) - 1; i >= 0; i-- {
		t := s.ct.list[i]
		if t.isDeclined {
			continue
		}
		if (isHolding && t.isAnswerAsked) || (!isHolding && t.isStopped) {
			return t
		}
	}
	return nil
}

// callerTurnAnswered is the utterance the turn in progress answers
// (beginTurn's snapshot).
func (s *Session) callerTurnAnswered() *callerTurn {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.turnAnswers
}

// callerFinal is what is known of an utterance's final transcript now, and
// whether it began over the unheard opening.
func (s *Session) callerFinal(t *callerTurn) (text string, isFinal bool, finalAt time.Time, isOpeningUnheard bool) {
	s.ct.mu.Lock()
	defer s.ct.mu.Unlock()
	return t.text, t.isFinal, t.finalAt, t.isOpeningUnheard
}

// callerLine is one caller utterance as the value guard reads it.
type callerLine struct {
	// text is its final transcript, empty while there is none.
	text string
	// afterTurn is callerTurn.afterTurn.
	afterTurn int
}

// callerLinesUpTo are the utterances kept up to and including t, the latest
// first, without the acknowledgements the session declined.
func (s *Session) callerLinesUpTo(t *callerTurn) []callerLine {
	s.ct.mu.Lock()
	defer s.ct.mu.Unlock()
	var lines []callerLine
	for i := len(s.ct.list) - 1; i >= 0; i-- {
		if u := s.ct.list[i]; u.seq <= t.seq && !u.isDeclined {
			lines = append(lines, callerLine{text: u.text, afterTurn: u.afterTurn})
		}
	}
	return lines
}

// awaitCallerFinal waits for an utterance's final transcript, at most
// leadFinalWait, and reports how long it waited. It does not wait when the
// final is in, or when a wait for it has already run out: the caller's words
// are then not coming in time for anything. A wait that runs out is recorded
// so; a session closing ends the wait.
func (s *Session) awaitCallerFinal(t *callerTurn) (waited time.Duration) {
	s.ct.mu.Lock()
	isSettled := t.isFinal || t.isWaitSpent
	s.ct.mu.Unlock()
	if isSettled {
		return 0
	}
	began := time.Now()
	select {
	case <-t.done:
	case <-s.finalWaitChan(leadFinalWait):
		s.ct.mu.Lock()
		t.isWaitSpent = true
		s.ct.mu.Unlock()
	case <-s.done:
	}
	return time.Since(began)
}

// spendFinalWaitAfterCut records that the cut the utterance's response
// answers was already waited for, cutVerdictWait, and no final came: the
// words are not coming in time, and the guard does not wait for them again.
func (s *Session) spendFinalWaitAfterCut(t *callerTurn, cut *openCut) {
	s.bc.mu.Lock()
	isOver := cut.isWaitOver
	s.bc.mu.Unlock()
	if !isOver {
		return
	}
	s.ct.mu.Lock()
	t.isWaitSpent = true
	s.ct.mu.Unlock()
}

// finalWaitChan is the final wait's clock: time.After, replaced by a test.
func (s *Session) finalWaitChan(d time.Duration) <-chan time.Time {
	if s.finalWait != nil {
		return s.finalWait(d)
	}
	return time.After(d)
}

// add appends an utterance and forgets the oldest past maxCallerTurns.
func (c *callerTurns) add(t *callerTurn) {
	c.list = append(c.list, t)
	if n := len(c.list); n > maxCallerTurns {
		c.list = append(c.list[:0], c.list[n-maxCallerTurns:]...)
	}
}

// byID is the latest utterance with the item id, nil for an empty id or none.
// An id the session knows is that utterance's and no other's.
func (c *callerTurns) byID(itemID string) *callerTurn {
	if itemID == "" {
		return nil
	}
	for i := len(c.list) - 1; i >= 0; i-- {
		if c.list[i].itemID == itemID {
			return c.list[i]
		}
	}
	return nil
}

// oldest is the oldest utterance an event with no usable id may apply to (ok):
// a wire with no ids, or ids that do not agree. Nil when none does.
func (c *callerTurns) oldest(ok func(*callerTurn) bool) *callerTurn {
	for _, t := range c.list {
		if ok(t) {
			return t
		}
	}
	return nil
}
