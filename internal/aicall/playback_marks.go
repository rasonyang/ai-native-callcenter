// SPDX-License-Identifier: Apache-2.0

package aicall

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

// playbackFlush is what one ClearTx measured. playedMs, hadQueued and
// audiblePlayed are the current turn's, for the provider trim and the event
// the flush reports; marks are every line the flush cut, for the transcript.
type playbackFlush struct {
	playedMs      int
	hadQueued     bool
	cleared       int
	audiblePlayed bool
	marks         []PlaybackMark
}

type txFrameMeta struct {
	turn    int
	line    int
	audible bool
}

type botOutputItemKey struct {
	turn   int
	itemID string
}

type playbackLineStats struct {
	turn          int
	line          int
	queued        int
	played        int
	flushed       int
	audiblePlayed bool
	// cut says the flush settled the line unheard or part-heard: either it
	// took frames of the line out of the queue, or the line's final was already
	// known and no frame of it had ever been queued when the turn was cut.
	cut bool
}

// botLineForAudioLocked is the line ordinal an output item's audio belongs
// to. The Realtime wire names the item; where a protocol does not, audio
// after a final is the next line, while audio before the first final is the
// first. The fallback cannot be exact — the transcript/audio order differs by
// engine — but the item id is exact where the protocol carries one. The
// caller holds mu.
func (s *Session) botLineForAudioLocked(itemID string) int {
	if itemID != "" {
		key := botOutputItemKey{turn: s.turnSeq, itemID: itemID}
		if line, ok := s.botItemLines[key]; ok {
			return line
		}
		s.nextBotLine++
		if s.botItemLines == nil {
			s.botItemLines = map[botOutputItemKey]int{}
		}
		s.botItemLines[key] = s.nextBotLine
		return s.nextBotLine
	}
	if s.fallbackBotLine == 0 {
		s.nextBotLine++
		s.fallbackBotLine = s.nextBotLine
	}
	return s.fallbackBotLine
}

// botLineForTranscriptLocked is the line ordinal an output transcript belongs
// to. A final without an item id closes its fallback line: the next audio or
// final is another line. The caller holds mu.
func (s *Session) botLineForTranscriptLocked(itemID string, isFinal bool) int {
	if itemID != "" {
		return s.botLineForAudioLocked(itemID)
	}
	line := s.botLineForAudioLocked("")
	if isFinal {
		s.fallbackBotLine = 0
	}
	return line
}

// botTranscriptLine assigns a transcript event's line ordinal and says
// whether the line is already known to have been unheard at its turn's cut.
func (s *Session) botTranscriptLine(itemID string, isFinal bool) (line int, isLineUnheard bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	line = s.botLineForTranscriptLocked(itemID, isFinal)
	if isFinal {
		if s.turnLinesSeen == nil {
			s.turnLinesSeen = map[int]map[int]bool{}
		}
		if s.turnLinesSeen[s.turnSeq] == nil {
			s.turnLinesSeen[s.turnSeq] = map[int]bool{}
		}
		s.turnLinesSeen[s.turnSeq][line] = true
	}
	return line, isFinal && s.cutLineUnheardLocked(s.turnSeq, line)
}

// rememberCutLinesLocked snapshots which lines of each flushed turn were
// known at the cut — whether they already had audio in the leg's queue epoch
// or only their final had arrived. A final that arrives later and is not in
// the snapshot is a line nobody heard, however much of an earlier line of the
// same turn played. Only the first flush of a turn decides this: later
// cancellations are the same cut catching up. The caller holds mu.
func (s *Session) rememberCutLinesLocked(stats map[botOutputLineKey]*playbackLineStats) {
	if s.cutLineFrames == nil {
		s.cutLineFrames = map[int]map[int]bool{}
	}
	turns := map[int]bool{s.turnSeq: true}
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
func (s *Session) measureFlushLocked(cleared int) playbackFlush {
	s.pruneTxFramesLocked(cleared)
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
		line.cut = true
	}
	// A final already known at the cut but with no frame ever queued is a
	// line nobody heard. It has no audio in the flush, so the frame scan alone
	// cannot report it (#579). Only the turns the flush touches are scanned:
	// the current turn, and any older turn whose tail was in the queue.
	impacted := map[int]bool{s.turnSeq: true}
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
	s.rememberCutLinesLocked(stats)

	current := turnStats[s.turnSeq]
	flush := playbackFlush{
		playedMs:      current.played * frameDurationMs,
		hadQueued:     current.queued > 0,
		cleared:       cleared,
		audiblePlayed: s.isTurnPlayed,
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
