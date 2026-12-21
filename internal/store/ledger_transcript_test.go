// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// ListTranscriptBefore returns the newest page (beforeSeq == nil) and earlier
// pages (seq < *beforeSeq) in ascending seq order, while ListTranscriptSince
// keeps its forward-cursor semantics. Needs AICC_TEST_DATABASE_URL.
func TestTranscriptBackwardAndLatestPaging(t *testing.T) {
	ledger, _, _ := workspaceStore(t)
	ctx := context.Background()

	longEN := "I have been trying to get this invoice corrected for three weeks and every time I call I have to repeat the whole timeline again, so please check the notes and confirm the resolution."
	longZH := "我已经连续三个星期联系你们更正这张账单了，每次打电话都要把整个经过重新讲一遍，请你先核对备注并确认最终的处理方案。"

	agentID := uuid.Must(uuid.NewV7())
	seed := func(callID uuid.UUID, n int) {
		t.Helper()
		origin := time.Date(2026, time.May, 1, 9, 0, 0, 0, time.UTC)
		for seq := 1; seq <= n; seq++ {
			line := TranscriptLine{
				Seq:         seq,
				OccurredAt:  origin.Add(time.Duration(seq) * time.Second),
				OffsetMs:    seq * 1000,
				Source:      TranscriptSourceASR,
				UtteranceID: fmt.Sprintf("u-%d", seq),
			}
			switch seq % 10 {
			case 0:
				line.Speaker, line.Kind, line.Language = SpeakerCustomer, TranscriptKindText, "zh"
				line.Content = map[string]any{"text": "好"}
			case 1:
				line.Speaker, line.Kind, line.Language = SpeakerCustomer, TranscriptKindText, "en"
				line.Content = map[string]any{"text": "Okay"}
			case 2:
				line.Speaker, line.Kind, line.Language = SpeakerCustomer, TranscriptKindText, "zh"
				line.Content = map[string]any{"text": fmt.Sprintf("#%d 我在 home 查了 invoice 状态", seq)}
			case 3:
				line.Speaker, line.Kind, line.Language = SpeakerCustomer, TranscriptKindText, "en"
				line.Content = map[string]any{"text": fmt.Sprintf("#%d %s %s", seq, longEN, longEN)}
			case 4:
				line.Speaker, line.Kind, line.Language = SpeakerCustomer, TranscriptKindText, "zh"
				line.Content = map[string]any{"text": fmt.Sprintf("#%d %s%s", seq, longZH, longZH)}
			case 5:
				line.Speaker, line.Kind, line.Source = SpeakerBot, TranscriptKindToolCall, TranscriptSourceModel
				line.Content = map[string]any{"name": fmt.Sprintf("lookup_case_%d", seq), "args": `{"id":"1"}`}
			case 6:
				line.Speaker, line.Kind, line.Source = SpeakerBot, TranscriptKindToolResult, TranscriptSourceModel
				line.Content = map[string]any{"name": fmt.Sprintf("lookup_case_%d", seq), "output": `{"ok":true}`}
			case 7:
				line.Speaker, line.Kind, line.Source, line.Language = SpeakerBot, TranscriptKindText, TranscriptSourceModel, "en"
				line.Content = map[string]any{"text": fmt.Sprintf("#%d Transferring you now.", seq)}
			case 8:
				line.Speaker, line.Kind, line.AgentID, line.Language = SpeakerHumanAgent, TranscriptKindText, &agentID, "zh"
				line.Content = map[string]any{"text": fmt.Sprintf("#%d 您好，马上帮您核对。", seq)}
			default:
				line.Speaker, line.Kind, line.AgentID, line.Language = SpeakerHumanAgent, TranscriptKindText, &agentID, "en"
				line.Content = map[string]any{"text": fmt.Sprintf("#%d Checking your ticket.", seq)}
			}
			if err := ledger.InsertTranscriptLine(ctx, callID, line); err != nil {
				t.Fatalf("InsertTranscriptLine(%d): %v", seq, err)
			}
		}
	}

	longCall := uuid.Must(uuid.NewV7())
	seed(longCall, 1200)
	emptyCall := uuid.Must(uuid.NewV7())
	exactCall := uuid.Must(uuid.NewV7())
	seed(exactCall, 500)

	assertRange := func(t *testing.T, lines []TranscriptLine, first, last int) {
		t.Helper()
		if first == 0 && last == 0 {
			if len(lines) != 0 {
				t.Fatalf("got %d lines (first %d), want empty", len(lines), lines[0].Seq)
			}
			return
		}
		want := last - first + 1
		if len(lines) != want {
			t.Fatalf("got %d lines, want %d (%d..%d)", len(lines), want, first, last)
		}
		for i, line := range lines {
			if line.Seq != first+i {
				t.Fatalf("lines[%d].Seq = %d, want %d (ascending)", i, line.Seq, first+i)
			}
		}
	}
	int64Ptr := func(v int64) *int64 { return &v }

	t.Run("newest page of 1200-line call returns 701..1200 ascending", func(t *testing.T) {
		lines, err := ledger.ListTranscriptBefore(ctx, longCall, nil, 500)
		if err != nil {
			t.Fatal(err)
		}
		assertRange(t, lines, 701, 1200)
		if text, _ := lines[2].Content["text"].(string); !strings.Contains(text, longEN) {
			t.Errorf("seq 703 missing long EN text")
		}
		if text, _ := lines[3].Content["text"].(string); !strings.Contains(text, longZH) {
			t.Errorf("seq 704 missing long ZH text")
		}
		if lines[4].Kind != TranscriptKindToolCall || lines[5].Kind != TranscriptKindToolResult {
			t.Errorf("tool kinds = (%s, %s)", lines[4].Kind, lines[5].Kind)
		}
	})

	t.Run("backward pages walk 701 -> 201 -> 1 -> empty", func(t *testing.T) {
		p1, err := ledger.ListTranscriptBefore(ctx, longCall, int64Ptr(701), 500)
		if err != nil {
			t.Fatal(err)
		}
		assertRange(t, p1, 201, 700)

		p2, err := ledger.ListTranscriptBefore(ctx, longCall, int64Ptr(201), 500)
		if err != nil {
			t.Fatal(err)
		}
		assertRange(t, p2, 1, 200)

		p3, err := ledger.ListTranscriptBefore(ctx, longCall, int64Ptr(1), 500)
		if err != nil {
			t.Fatal(err)
		}
		assertRange(t, p3, 0, 0)
	})

	t.Run("boundaries: limit 1, limit 1000, high beforeSeq, empty call, exact limit call", func(t *testing.T) {
		oneLatest, err := ledger.ListTranscriptBefore(ctx, longCall, nil, 1)
		if err != nil {
			t.Fatal(err)
		}
		assertRange(t, oneLatest, 1200, 1200)

		oneBefore, err := ledger.ListTranscriptBefore(ctx, longCall, int64Ptr(701), 1)
		if err != nil {
			t.Fatal(err)
		}
		assertRange(t, oneBefore, 700, 700)

		maxLatest, err := ledger.ListTranscriptBefore(ctx, longCall, nil, 1000)
		if err != nil {
			t.Fatal(err)
		}
		assertRange(t, maxLatest, 201, 1200)

		maxBefore, err := ledger.ListTranscriptBefore(ctx, longCall, int64Ptr(1101), 1000)
		if err != nil {
			t.Fatal(err)
		}
		assertRange(t, maxBefore, 101, 1100)

		aboveHighest, err := ledger.ListTranscriptBefore(ctx, longCall, int64Ptr(999999), 500)
		if err != nil {
			t.Fatal(err)
		}
		assertRange(t, aboveHighest, 701, 1200)

		aboveInt32, err := ledger.ListTranscriptBefore(ctx, longCall, int64Ptr(math.MaxInt32+10), 500)
		if err != nil {
			t.Fatal(err)
		}
		assertRange(t, aboveInt32, 701, 1200)

		emptyLatest, err := ledger.ListTranscriptBefore(ctx, emptyCall, nil, 500)
		if err != nil {
			t.Fatal(err)
		}
		assertRange(t, emptyLatest, 0, 0)

		emptyBefore, err := ledger.ListTranscriptBefore(ctx, emptyCall, int64Ptr(10), 500)
		if err != nil {
			t.Fatal(err)
		}
		assertRange(t, emptyBefore, 0, 0)

		exactLatest, err := ledger.ListTranscriptBefore(ctx, exactCall, nil, 500)
		if err != nil {
			t.Fatal(err)
		}
		assertRange(t, exactLatest, 1, 500)
	})

	t.Run("ListTranscriptSince keeps forward cursor behavior", func(t *testing.T) {
		first, err := ledger.ListTranscriptSince(ctx, longCall, 0, 500)
		if err != nil {
			t.Fatal(err)
		}
		assertRange(t, first, 1, 500)

		second, err := ledger.ListTranscriptSince(ctx, longCall, 500, 500)
		if err != nil {
			t.Fatal(err)
		}
		assertRange(t, second, 501, 1000)

		tail, err := ledger.ListTranscriptSince(ctx, longCall, 1200, 500)
		if err != nil {
			t.Fatal(err)
		}
		assertRange(t, tail, 0, 0)
	})
}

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
}
