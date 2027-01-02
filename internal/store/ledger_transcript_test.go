// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
)

// speech_start_ms rides through every transcript page mode: the console opens
// the newest page, tails forward from it and pages backwards, and a mode that
// drops the column shows the caller's words at arrival time only (#587).
func TestTranscriptSpeechStartReadsThroughEveryPageMode(t *testing.T) {
	ledger, _, _ := workspaceStore(t)
	ctx := context.Background()
	callID := uuid.Must(uuid.NewV7())
	start := int32(3200)

	for seq := 1; seq <= 3; seq++ {
		line := TranscriptLine{
			Seq:         seq,
			OccurredAt:  time.Date(2026, time.May, 1, 9, 0, seq, 0, time.UTC),
			Speaker:     SpeakerCustomer,
			Kind:        TranscriptKindText,
			Content:     map[string]any{"text": fmt.Sprintf("line %d", seq)},
			OffsetMs:    seq * 1000,
			Source:      TranscriptSourceModel,
			UtteranceID: fmt.Sprintf("speech-start-%d", seq),
		}
		if seq == 2 {
			line.SpeechStartMs = &start
		}
		if err := ledger.InsertTranscriptLine(ctx, callID, line); err != nil {
			t.Fatalf("InsertTranscriptLine(%d): %v", seq, err)
		}
	}

	assertSpeechStart := func(t *testing.T, lines []TranscriptLine) {
		t.Helper()
		if len(lines) < 2 {
			t.Fatalf("got %d lines, want at least 2", len(lines))
		}
		if lines[1].SpeechStartMs == nil || *lines[1].SpeechStartMs != start {
			t.Fatalf("seq 2 speechStartMs = %v, want %d", lines[1].SpeechStartMs, start)
		}
	}

	t.Run("ListTranscriptSince", func(t *testing.T) {
		lines, err := ledger.ListTranscriptSince(ctx, callID, 0, 10)
		if err != nil {
			t.Fatal(err)
		}
		assertSpeechStart(t, lines)
	})

	t.Run("ListTranscriptBefore latest page", func(t *testing.T) {
		lines, err := ledger.ListTranscriptBefore(ctx, callID, nil, 10)
		if err != nil {
			t.Fatal(err)
		}
		assertSpeechStart(t, lines)
	})

	t.Run("ListTranscriptBefore beforeSeq page", func(t *testing.T) {
		beforeSeq := int64(3)
		lines, err := ledger.ListTranscriptBefore(ctx, callID, &beforeSeq, 10)
		if err != nil {
			t.Fatal(err)
		}
		assertSpeechStart(t, lines)
	})
}

// A heard mark is a jsonb patch, not a second row: PARTIAL carries playedMs,
// and a later NONE never leaves that stale key behind. Two bot lines can carry
// one turn, and two bot sessions of one call can restart their turn numbers,
// when every utterance id is unique per call. Needs AICC_TEST_DATABASE_URL.
func TestMarkTranscriptHeardAndTwoBotLinesOfOneTurn(t *testing.T) {
	ledger, _, _ := workspaceStore(t)
	ctx := context.Background()
	callID := uuid.Must(uuid.NewV7())
	origin := time.Date(2026, time.May, 1, 9, 0, 0, 0, time.UTC)
	insert := func(seq int, utteranceID, text string, turn int) {
		t.Helper()
		if err := ledger.InsertTranscriptLine(ctx, callID, TranscriptLine{
			Seq: seq, OccurredAt: origin.Add(time.Duration(seq) * time.Second),
			Speaker: SpeakerBot, Kind: TranscriptKindText,
			Content:     map[string]any{"text": text, "turn": turn},
			OffsetMs:    seq * 1000,
			Source:      TranscriptSourceModel,
			UtteranceID: utteranceID,
		}); err != nil {
			t.Fatalf("InsertTranscriptLine(%d): %v", seq, err)
		}
	}
	insert(1, "bot-1-1-1", "the first session's greeting", 1)
	insert(2, "bot-2-1-1", "the second session's greeting", 1)
	insert(3, "bot-1-7-1", "the first final", 7)
	insert(4, "bot-1-7-2", "the second final", 7)

	lines, err := ledger.ListTranscript(ctx, callID)
	if err != nil {
		t.Fatalf("ListTranscript: %v", err)
	}
	if len(lines) != 4 {
		t.Fatalf("stored %d bot lines, want 4", len(lines))
	}
	if lines[0].UtteranceID == lines[1].UtteranceID {
		t.Errorf("two bot sessions share utterance id %q", lines[0].UtteranceID)
	}
	if lines[2].Content["turn"] != lines[3].Content["turn"] {
		t.Errorf("the two finals' turns read %v and %v, want the same",
			lines[2].Content["turn"], lines[3].Content["turn"])
	}

	played := int32(420)
	if err := ledger.MarkTranscriptHeard(ctx, callID, 3, "PARTIAL", &played); err != nil {
		t.Fatalf("MarkTranscriptHeard(PARTIAL): %v", err)
	}
	lines, err = ledger.ListTranscript(ctx, callID)
	if err != nil {
		t.Fatalf("ListTranscript: %v", err)
	}
	if lines[2].Content["heard"] != "PARTIAL" || lines[2].Content["playedMs"] != float64(420) {
		t.Errorf("PARTIAL row reads %v, want heard=PARTIAL playedMs=420", lines[2].Content)
	}
	if _, ok := lines[3].Content["heard"]; ok {
		t.Errorf("the turn's second line reads %v, want no mark from the first line's", lines[3].Content)
	}

	if err := ledger.MarkTranscriptHeard(ctx, callID, 3, "NONE", nil); err != nil {
		t.Fatalf("MarkTranscriptHeard(NONE): %v", err)
	}
	lines, err = ledger.ListTranscript(ctx, callID)
	if err != nil {
		t.Fatalf("ListTranscript: %v", err)
	}
	if lines[2].Content["heard"] != "NONE" {
		t.Errorf("NONE row reads %v, want heard=NONE", lines[2].Content)
	}
	if _, ok := lines[2].Content["playedMs"]; ok {
		t.Errorf("NONE row reads %v, want the stale playedMs removed", lines[2].Content)
	}

	if last, err := ledger.LastTranscriptSeq(ctx, callID); err != nil || last != 4 {
		t.Errorf("LastTranscriptSeq(populated) = (%d, %v), want (4, nil)", last, err)
	}
	if last, err := ledger.LastTranscriptSeq(ctx, uuid.Must(uuid.NewV7())); err != nil || last != 0 {
		t.Errorf("LastTranscriptSeq(empty) = (%d, %v), want (0, nil)", last, err)
	}
}
