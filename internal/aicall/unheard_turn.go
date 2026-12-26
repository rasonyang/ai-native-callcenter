// SPDX-License-Identifier: Apache-2.0

package aicall

// A turn the caller heard none of (#754).
//
// A provider with turn detection of its own (qwen) sometimes starts a response
// and cancels it before any sound of it reaches the caller. Its final
// transcript is reported all the same, as a BOT_SAID, and without more it would
// be judged as words the bot said: an unbacked goodbye in the CDR, a closing
// line counted as said, a goodbye for the farewell watch.
//
// The session knows the fact: the turn ended cancelled (an Interrupted event
// for the turn in progress, or the session's own barge-in flush) and no audible
// frame of it was played, that is sent toward the caller (turnPlayedLocked).
// Queued is not played: the provider delivers audio faster than real time, so
// at a cut the leg's queue holds the model's leading silence and audible frames
// behind it, and a flush takes them unsent (live call, qwen: 40 ms of silence
// sent, audible frames queued behind it, the cut, and the goodbye was
// reported). A frame is audible when its level reaches audibleFloorMeanSquare.
// Audio the tool-talk gate or the caller-first hold kept back was never queued,
// and a cut flushes it. The session says so on the final (Event.isUnheard), and
// the orchestrator keeps the transcript row and skips every judgement of the
// words. The two orders of the events both hold:
//
//   - The final first (the usual one: a transcript is reported before its
//     response ends). A final of a turn no audible frame of which has been
//     played, and which has not ended, is held here (pendingFinals) and
//     published when the turn's fate is known: at once when an audible frame
//     of it has been sent (checked at each audio delta), flagged unheard when
//     the turn is cancelled or flushed without one, or abandoned by the
//     provider's watchdog with none queued either, as heard when the turn ends
//     any other way (a response that ends having sent only silence, or nothing
//     yet, included), a new turn begins that the old one cannot be still open
//     for, or the model session closes. The hold is bounded by the response:
//     the provider's watchdog ends a response that never does (an abandoned
//     response ends through endResponse).
//   - The cancellation first: the turn is remembered (unheardTurn), and a
//     final that lands later is flagged on arrival.
//
// The accounting survives flushes: txEpochQueued counts the frames queued since
// the leg's queue was last cleared, turnAudibleSeq is the place of the turn's
// first audible frame among them, and the frames sent are those queued less
// those still pending, the source of a cut's played time. A frame of an earlier
// turn's tail ahead of the turn's own counts only as ahead of it.
//
// A turn an audible frame of which was played is the consumer's: it is judged,
// a cut that played part of it included. Open edge: a response that
// has ended (the final is out as heard) before its first audible frame was
// sent, and is cut in that window, is judged as heard.

// audibleFloorMeanSquare is the level, as the mean square of a frame's linear
// samples (media.Law.MeanSquare), below which a queued frame is silence: 256,
// an RMS of 16 of 32768, about -66 dBFS. True digital silence and the 0-1
// amplitude seen live are far below it; so is A-law's idle code, which decodes
// to +-8. Speech is not: quiet speech down the line sits tens of dB above. It
// is deliberately far under the caller-first listener's floor (-40 dBFS,
// listenFloorMeanSquare), which asks whether a callee is voicing, not whether
// a sound can be heard at all.
const audibleFloorMeanSquare int64 = 256

// publishBotFinal emits a final BOT_SAID, or holds it while the turn's fate is
// unknown, or flags it as the words of a turn nobody heard.
func (s *Session) publishBotFinal(said Event) {
	s.mu.Lock()
	switch {
	case said.Turn != 0 && said.Turn == s.unheardTurn:
		said.isUnheard = true
	case said.Turn != 0 && said.Turn == s.turnSeq && s.endedTurn != said.Turn && !s.turnPlayedLocked():
		s.pendingFinals = append(s.pendingFinals, said)
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	s.deliverBotFinal(said)
}

// deliverBotFinal is the one place a final BOT_SAID goes out. Words nobody
// heard are no line of the bot's for the shape rule either.
func (s *Session) deliverBotFinal(said Event) {
	if !said.isUnheard {
		s.noteBotLine(said)
	}
	s.emit(said)
}

// pendingFate says what ended the wait of the finals held for a turn.
type pendingFate int

const (
	// fateAudible: an audible frame of the turn was sent toward the caller, so it
	// is heard (in part at least) and judged as ever.
	fateAudible pendingFate = iota
	// fateEnded: the turn's response ended some other way than a cancellation.
	fateEnded
	// fateCancelled: the turn in progress was cancelled by the provider or cut
	// for a line.
	fateCancelled
	// fateStaleCancelled: a cancellation of the turn before the one in
	// progress, reported after the newer one began.
	fateStaleCancelled
	// fateAbandoned: the provider gave the response up (its watchdog) and
	// cancelled it. It is unheard when no audible frame of it was queued or
	// sent: one queued will still play, and is heard.
	fateAbandoned
	// fateNewTurn: a turn began; a final of a turn older than the one before
	// it can wait for nothing more.
	fateNewTurn
	// fateClosed: the model session closed.
	fateClosed
)

// settlePendingFinals publishes the finals held for turns whose fate is now
// known, in the order they arrived. It marks the turn ended (and unheard) when
// the fate says so. Called with no lock held.
func (s *Session) settlePendingFinals(fate pendingFate) (isUnheard bool) {
	s.mu.Lock()
	switch fate {
	case fateEnded:
		s.endedTurn = s.turnSeq
	case fateCancelled:
		s.endedTurn = s.turnSeq
		if !s.turnPlayedLocked() {
			s.unheardTurn = s.turnSeq
			isUnheard = true
		}
	case fateAbandoned:
		s.endedTurn = s.turnSeq
		if !s.turnPlayedLocked() && s.turnAudibleSeq == 0 {
			s.unheardTurn = s.turnSeq
			isUnheard = true
		}
	case fateStaleCancelled:
		isUnheard = s.prevTurn != 0 && !s.prevTurnHadAudio
	}
	var due []Event
	kept := s.pendingFinals[:0]
	for _, said := range s.pendingFinals {
		switch {
		case fate == fateStaleCancelled && said.Turn == s.prevTurn:
			said.isUnheard = isUnheard
			due = append(due, said)
		case fate == fateStaleCancelled:
			kept = append(kept, said)
		case fate == fateAudible && (said.Turn != s.turnSeq || !s.turnPlayedLocked()):
			kept = append(kept, said)
		case (fate == fateCancelled || fate == fateAbandoned) && said.Turn == s.turnSeq:
			said.isUnheard = isUnheard
			due = append(due, said)
		case fate == fateNewTurn && said.Turn >= s.prevTurn:
			kept = append(kept, said)
		default:
			due = append(due, said)
		}
	}
	clear(s.pendingFinals[len(kept):])
	s.pendingFinals = kept
	s.mu.Unlock()
	for _, said := range due {
		s.deliverBotFinal(said)
	}
	return isUnheard
}

// isTurnUnheard reports whether the turn was cancelled, or abandoned, with no
// audible frame played.
func (s *Session) isTurnUnheard(turn int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return turn != 0 && turn == s.unheardTurn
}

// turnPlayedLocked reports whether an audible frame of the turn in progress has
// been sent toward the caller: queued is not played, because the provider
// delivers audio faster than real time and a flush takes what is still waiting.
// The frames sent since the last flush are those queued less those still
// pending, the same source as the played time of a cut (stopPlaybackLocked),
// and a frame of an earlier turn's tail ahead of the turn's own counts in
// that order, never as the turn's audio. Once true it stays true for the
// turn. The caller holds mu.
func (s *Session) turnPlayedLocked() bool {
	if s.isTurnPlayed {
		return true
	}
	if s.turnAudibleSeq > 0 && s.txEpochQueued-s.leg.Pending() >= s.turnAudibleSeq {
		s.isTurnPlayed = true
	}
	return s.isTurnPlayed
}

// settleTurnPlayedAtFlushLocked settles the turn's audible frame when the leg's
// queue is cleared: it was sent if the frames that left the queue unflushed
// reach it, and is lost otherwise (the turn queued it, the caller never heard
// it). The count restarts, as the queue is empty. cleared is what ClearTx
// reported. The caller holds mu.
func (s *Session) settleTurnPlayedAtFlushLocked(cleared int) {
	if !s.isTurnPlayed && s.turnAudibleSeq > 0 {
		if s.txEpochQueued-cleared >= s.turnAudibleSeq {
			s.isTurnPlayed = true
		} else {
			s.turnAudibleSeq = 0
		}
	}
	s.txEpochQueued = 0
}
