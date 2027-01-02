// SPDX-License-Identifier: Apache-2.0

package transcript

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/testdb"
)

// Against PostgreSQL, InsertTranscriptLine is ON CONFLICT DO NOTHING on
// uq_transcripts_call_id_seq. A new actor opened after a restart for a call
// that already has stored lines must continue their sequence so no line is
// silently dropped (#1267). Needs AICC_TEST_DATABASE_URL.
func TestActorContinuesSeqAfterRestartAgainstDatabase(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.ScratchDSN(t, "transcriptseq"), 4)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(st.Close)
	if err := st.Migrate(ctx, nil, nil); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	callID := uuid.Must(uuid.NewV7())
	answeredAt := time.Now().UTC().Add(-time.Minute)

	firstReg := NewRegistry(st.Ledger(), &fakePub{}, discard())
	first := firstReg.For(callID, events.CallTypeInbound, answeredAt)
	for i := 1; i <= 8; i++ {
		first.Post(Line{
			Speaker: store.SpeakerCustomer, Kind: store.TranscriptKindText,
			Text: fmt.Sprintf("before %d", i), Source: store.TranscriptSourceASR,
			UtteranceID: fmt.Sprintf("before-%d", i), IsFinal: true,
		})
	}
	firstReg.Close(callID)

	pub := &fakePub{}
	secondReg := NewRegistry(st.Ledger(), pub, discard())
	second := secondReg.For(callID, events.CallTypeInbound, answeredAt)
	second.Post(Line{
		Speaker: store.SpeakerCustomer, Kind: store.TranscriptKindText,
		Text: "after 1", Source: store.TranscriptSourceASR,
		UtteranceID: "after-1", IsFinal: true,
	})
	second.Post(Line{
		Speaker: store.SpeakerHumanAgent, Kind: store.TranscriptKindText,
		Text: "after 2", Source: store.TranscriptSourceASR,
		UtteranceID: "after-2", IsFinal: true,
	})
	secondReg.Close(callID)

	lines, err := st.Ledger().ListTranscript(ctx, callID)
	if err != nil {
		t.Fatalf("ListTranscript: %v", err)
	}
	if len(lines) != 10 {
		t.Fatalf("stored %d lines, want 10 (none dropped on conflict)", len(lines))
	}
	for i, l := range lines {
		if l.Seq != i+1 {
			t.Errorf("line %d has seq %d, want %d", i, l.Seq, i+1)
		}
	}
	if lines[8].Content["text"] != "after 1" || lines[9].Content["text"] != "after 2" {
		t.Errorf("post-restart texts = %v, %v, want after 1, after 2",
			lines[8].Content["text"], lines[9].Content["text"])
	}
}
