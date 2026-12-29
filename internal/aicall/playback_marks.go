// SPDX-License-Identifier: Apache-2.0

package aicall

import "time"

// PlaybackMark is one bot line's playback at a flush of the leg's queue:
// how many milliseconds of that line had gone out, and whether any audible
// frame of it had. Only a line the flush actually cut gets one; a line whose
// frames had all gone out carries no mark (#579).
type PlaybackMark struct {
	Turn       int
	LineInTurn int
	PlayedMs   int
	IsUnheard  bool
}

// playbackFlush is what one ClearTx measured. playedMs and hadQueued are the
// current turn's, for the provider trim and the event the flush reports;
// marks are every line the flush cut, for the transcript.
type playbackFlush struct {
	playedMs  int
	hadQueued bool
	cleared   int
	marks     []PlaybackMark
	// openingTail is where the flush cut the opening's queued rest behind a
	// later turn, nil when it did not.
	openingTail *openingTail
	// earlier is the turn the flush cut when the turn in progress had nothing
	// left in the queue: the latest one that had, and how much of it had gone
	// out. Nil otherwise.
	earlier *earlierCut
}

type earlierCut struct {
	turn   int
	played time.Duration
	// isComplete says its response had finished, so its whole length is known.
	isComplete bool
}

type txFrameMeta struct {
	turn    int
	line    int
	audible bool
}

type botOutputLineRef struct {
	turn int
	line int
	// startedAt is the turn's response start, kept with the line because its
	// final transcript can arrive after another response has begun (#587).
	startedAt time.Time
}

type playbackLineStats struct {
	turn          int
	line          int
	queued        int
	played        int
	flushed       int
	audiblePlayed bool
	// cut says the flush settled the line unheard or part-heard: either it
	// took speech out of the queue before the line's audio was complete, or
	// the line's final was already known and no frame of it had ever been
	// queued when the turn was cut.
	cut bool
}

// botLineForAudioLocked is the turn and line ordinal an output item's audio
// belongs to. The Realtime wire names the item; once audio of one has arrived,
// its later transcript resolves to the same turn even when another response
// has begun (#579). Where a protocol carries no item id the wire exposes no
// line boundary inside a turn — doubao's final can precede its audio — so the
// turn is one line for playback marks. The caller holds mu.
func (s *Session) botLineForAudioLocked(itemID string) botOutputLineRef {
	if itemID == "" {
		return botOutputLineRef{turn: s.turnSeq, line: 1, startedAt: s.turnStartedAt}
	}
	if line, ok := s.botItemLines[itemID]; ok {
		return line
	}
	s.nextBotLine++
	if s.botItemLines == nil {
		s.botItemLines = map[string]botOutputLineRef{}
	}
	line := botOutputLineRef{turn: s.turnSeq, line: s.nextBotLine, startedAt: s.turnStartedAt}
	s.botItemLines[itemID] = line
	return line
}

// botTranscriptLine assigns a transcript event's turn and line ordinal and
// says whether the line is already known to have been unheard at its turn's
// cut.
func (s *Session) botTranscriptLine(itemID string, isFinal bool) (line botOutputLineRef, isLineUnheard bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	line = s.botLineForAudioLocked(itemID)
	if isFinal {
		if s.turnLinesSeen == nil {
			s.turnLinesSeen = map[int]map[int]bool{}
		}
		if s.turnLinesSeen[line.turn] == nil {
			s.turnLinesSeen[line.turn] = map[int]bool{}
		}
		s.turnLinesSeen[line.turn][line.line] = true
	}
	return line, isFinal && s.cutLineUnheardLocked(line.turn, line.line)
}

// rememberCutLinesLocked snapshots which lines of each flushed turn were
// known at the cut — whether they already had audio in the leg's queue epoch
// or only their final had arrived. A final that arrives later and is not in
// the snapshot is a line nobody heard, however much of an earlier line of the
// same turn played. Only the first flush of a turn decides this: later
// cancellations are the same cut catching up. The caller holds mu.
func (s *Session) rememberCutLinesLocked(stats map[botOutputLineKey]*playbackLineStats, includeCurrent bool) {
	if s.cutLineFrames == nil {
		s.cutLineFrames = map[int]map[int]bool{}
	}
	turns := map[int]bool{}
	if includeCurrent {
		turns[s.turnSeq] = true
	}
	for key := range stats {
		turns[key.turn] = true
	}
	for turn := range turns {
		if _, ok := s.cutLineFrames[turn]; ok {
			continue
		}
		lines := map[int]bool{}
		for key := range stats {
			if key.turn == turn {
				lines[key.line] = true
			}
		}
		for line := range s.turnLinesSeen[turn] {
			lines[line] = true
		}
		s.cutLineFrames[turn] = lines
	}
}

// cutLineUnheardLocked reports whether a final arriving after its turn's
// flush belongs to a line no frame of which was ever queued before the cut.
// The caller holds mu.
func (s *Session) cutLineUnheardLocked(turn, line int) bool {
	lines, cut := s.cutLineFrames[turn]
	return cut && !lines[line]
}

type botOutputLineKey struct {
	turn int
	line int
}

// noteTxPlayedLocked moves one frame that left the leg's queue unflushed into
// the line's played total. The caller holds mu.
func (s *Session) noteTxPlayedLocked(frame txFrameMeta) {
	key := botOutputLineKey{turn: frame.turn, line: frame.line}
	played := s.txPlayed[key]
	played.played++
	played.audiblePlayed = played.audiblePlayed || frame.audible
	if s.txPlayed == nil {
		s.txPlayed = map[botOutputLineKey]playbackLineStats{}
	}
	s.txPlayed[key] = played
}

// pruneTxFramesLocked reconciles the frame metadata with how many frames the
// leg still holds. txFrames is in the same FIFO order; once pending of them
// remain, every earlier one has gone out. The caller holds mu.
func (s *Session) pruneTxFramesLocked(pending int) {
	sent := max(len(s.txFrames)-max(pending, 0), 0)
	for _, frame := range s.txFrames[:sent] {
		s.noteTxPlayedLocked(frame)
	}
	copy(s.txFrames, s.txFrames[sent:])
	s.txFrames = s.txFrames[:len(s.txFrames)-sent]
}

// measureFlushLocked accounts for the frames ClearTx removed. txFrames is the
// leg queue's contents in FIFO order after the frames already sent are moved
// into txPlayed; what remains is exactly what the flush cut. The caller holds
// mu.
func (s *Session) measureFlushLocked(cleared int, endsTheTurn bool) playbackFlush {
	s.pruneTxFramesLocked(cleared)
	lastTurn := s.turnSeq
	if n := len(s.txFrames); n > 0 {
		lastTurn = s.txFrames[n-1].turn
	}
	stats := map[botOutputLineKey]*playbackLineStats{}
	var order []botOutputLineKey
	lineStats := func(key botOutputLineKey) *playbackLineStats {
		line := stats[key]
		if line == nil {
			line = &playbackLineStats{turn: key.turn, line: key.line}
			stats[key] = line
			order = append(order, key)
		}
		return line
	}
	for key, played := range s.txPlayed {
		line := lineStats(key)
		line.played += played.played
		line.audiblePlayed = played.audiblePlayed
	}
	for _, frame := range s.txFrames {
		key := botOutputLineKey{turn: frame.turn, line: frame.line}
		line := lineStats(key)
		line.flushed++
		// A finished line's trailing silence is not speech the caller missed:
		// once the response has finished, only a flushed audible frame proves
		// the cut fell inside the line. Before then the line cannot be known
		// to be complete, so any flushed frame counts (#579).
		if frame.audible || !s.audioCompleteTurns[frame.turn] {
			line.cut = true
		}
	}
	// A final already known at the cut but with no frame ever queued is a
	// line nobody heard. It has no audio in the flush, so the frame scan alone
	// cannot report it (#579). Only the turns the flush cuts are scanned: the
	// current one when this flush cuts it, and any older turn whose tail was
	// in the queue. endsTheTurn is false both for a stale cancellation and for
	// a mute whose generation may continue; only the mute is a cut of the
	// current turn.
	includeCurrent := endsTheTurn || s.mutedTurn == s.turnSeq
	impacted := map[int]bool{}
	if includeCurrent {
		impacted[s.turnSeq] = true
	}
	for key := range stats {
		impacted[key.turn] = true
	}
	for turn := range impacted {
		if _, alreadyCut := s.cutLineFrames[turn]; alreadyCut {
			// The first flush of the turn decided which lines were known at its
			// cut. A later cancellation of the same cut has no new audio epoch:
			// treating every remembered final as audioless would mark a line that
			// had played in full as NONE (#579).
			continue
		}
		for lineOrdinal := range s.turnLinesSeen[turn] {
			key := botOutputLineKey{turn: turn, line: lineOrdinal}
			if _, hasAudio := stats[key]; !hasAudio {
				lineStats(key).cut = true
			}
		}
	}
	for _, line := range stats {
		line.queued = line.played + line.flushed
	}
	s.txFrames = s.txFrames[:0]
	clear(s.txPlayed)

	turnStats := map[int]playbackLineStats{}
	for _, key := range order {
		line := stats[key]
		turn := turnStats[key.turn]
		turn.queued += line.queued
		turn.played += line.played
		turn.flushed += line.flushed
		turn.audiblePlayed = turn.audiblePlayed || line.audiblePlayed
		turnStats[key.turn] = turn
	}
	s.rememberCutLinesLocked(stats, includeCurrent)

	current := turnStats[s.turnSeq]
	flush := playbackFlush{
		playedMs:  current.played * frameDurationMs,
		hadQueued: current.queued > 0,
		cleared:   cleared,
	}
	if lastTurn != s.turnSeq {
		flush.earlier = &earlierCut{turn: lastTurn,
			played:     time.Duration(turnStats[lastTurn].played*frameDurationMs) * time.Millisecond,
			isComplete: s.audioCompleteTurns[lastTurn]}
	}
	for _, key := range order {
		line := stats[key]
		if !line.cut {
			continue
		}
		flush.marks = append(flush.marks, PlaybackMark{
			Turn:       line.turn,
			LineInTurn: line.line,
			PlayedMs:   line.played * frameDurationMs,
			IsUnheard:  !line.audiblePlayed,
		})
	}
	return flush
}

// reportPlaybackMarks hands a flush's transcript marks to the listener the
// orchestrator installed. It runs outside the playback lock: posting must
// never block a media path, and the transcript actor itself never blocks its
// callers.
func (s *Session) reportPlaybackMarks(marks []PlaybackMark) {
	if len(marks) != 0 && s.cfg.OnPlaybackMarks != nil {
		s.cfg.OnPlaybackMarks(marks)
	}
}
