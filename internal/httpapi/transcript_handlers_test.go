// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
)

const (
	transcriptLongEN = "I have been trying to reach someone about the billing adjustment for three weeks and every transfer asks me to repeat the entire order history from the start, so please check the case log and confirm what happens next."
	transcriptLongZH = "我已经连续三个星期联系客服处理这笔账单调整了，每次转接都要我把整个订单经过重新说一遍，请你先核对一下工单记录并确认接下来怎么处理。"
)

// seedMixedTranscript writes n synthetic lines (seq 1..n) mixing zh, en,
// mixed-language text, one-word utterances, multi-hundred-character utterances,
// bot TOOL_CALL and TOOL_RESULT entries, and CUSTOMER / BOT / HUMAN_AGENT lines.
func seedMixedTranscript(t *testing.T, l *store.LedgerStore, callID, agentID uuid.UUID, n int) {
	t.Helper()
	ctx := context.Background()
	origin := time.Date(2026, time.May, 1, 10, 0, 0, 0, time.UTC)
	for seq := 1; seq <= n; seq++ {
		line := store.TranscriptLine{
			Seq:         seq,
			OccurredAt:  origin.Add(time.Duration(seq) * time.Second),
			OffsetMs:    seq * 1000,
			Source:      store.TranscriptSourceASR,
			UtteranceID: fmt.Sprintf("u-%d", seq),
		}
		switch seq % 10 {
		case 0:
			line.Speaker = store.SpeakerCustomer
			line.Kind = store.TranscriptKindText
			line.Language = "zh"
			line.Content = map[string]any{"text": "好"}
		case 1:
			line.Speaker = store.SpeakerCustomer
			line.Kind = store.TranscriptKindText
			line.Language = "en"
			line.Content = map[string]any{"text": "Okay"}
		case 2:
			line.Speaker = store.SpeakerCustomer
			line.Kind = store.TranscriptKindText
			line.Language = "zh"
			line.Content = map[string]any{"text": fmt.Sprintf("#%d 我在 home 查了 invoice 状态还是 pending", seq)}
		case 3:
			line.Speaker = store.SpeakerCustomer
			line.Kind = store.TranscriptKindText
			line.Language = "en"
			line.Content = map[string]any{"text": fmt.Sprintf("#%d %s %s", seq, transcriptLongEN, transcriptLongEN)}
		case 4:
			line.Speaker = store.SpeakerCustomer
			line.Kind = store.TranscriptKindText
			line.Language = "zh"
			line.Content = map[string]any{"text": fmt.Sprintf("#%d %s%s", seq, transcriptLongZH, transcriptLongZH)}
		case 5:
			line.Speaker = store.SpeakerBot
			line.Kind = store.TranscriptKindToolCall
			line.Source = store.TranscriptSourceModel
			line.Content = map[string]any{"name": fmt.Sprintf("lookup_case_%d", seq), "args": `{"caseId":"C-100"}`}
		case 6:
			line.Speaker = store.SpeakerBot
			line.Kind = store.TranscriptKindToolResult
			line.Source = store.TranscriptSourceModel
			line.Content = map[string]any{"name": fmt.Sprintf("lookup_case_%d", seq), "output": `{"ok":true}`}
		case 7:
			line.Speaker = store.SpeakerBot
			line.Kind = store.TranscriptKindText
			line.Source = store.TranscriptSourceModel
			line.Language = "en"
			line.Content = map[string]any{"text": fmt.Sprintf("#%d Let me transfer you to an agent.", seq)}
		case 8:
			line.Speaker = store.SpeakerHumanAgent
			line.Kind = store.TranscriptKindText
			line.AgentID = &agentID
			line.Language = "zh"
			line.Content = map[string]any{"text": fmt.Sprintf("#%d 您好，我来为您处理，请稍等。", seq)}
		default:
			line.Speaker = store.SpeakerHumanAgent
			line.Kind = store.TranscriptKindText
			line.AgentID = &agentID
			line.Language = "en"
			line.Content = map[string]any{"text": fmt.Sprintf("#%d Checking your ticket right now.", seq)}
		}
		if err := l.InsertTranscriptLine(ctx, callID, line); err != nil {
			t.Fatalf("InsertTranscriptLine(%d): %v", seq, err)
		}
	}
}

func decodeTranscriptPage(t *testing.T, body []byte) api.CallTranscript {
	t.Helper()
	var page api.CallTranscript
	if err := json.Unmarshal(body, &page); err != nil {
		t.Fatalf("decode CallTranscript: %v\nbody: %.300s", err, body)
	}
	return page
}

func assertSeqRange(t *testing.T, items []api.TranscriptLine, wantFirst, wantLast int) {
	t.Helper()
	if wantFirst == 0 && wantLast == 0 {
		if len(items) != 0 {
			t.Fatalf("got %d items (first seq %d), want empty", len(items), items[0].Seq)
		}
		return
	}
	wantLen := wantLast - wantFirst + 1
	if len(items) != wantLen {
		first, last := 0, 0
		if len(items) > 0 {
			first, last = items[0].Seq, items[len(items)-1].Seq
		}
		t.Fatalf("got %d items (seq %d..%d), want %d (seq %d..%d)", len(items), first, last, wantLen, wantFirst, wantLast)
	}
	for i, item := range items {
		wantSeq := wantFirst + i
		if item.Seq != wantSeq {
			t.Fatalf("items[%d].Seq = %d, want %d (ascending)", i, item.Seq, wantSeq)
		}
	}
}

func TestGetCallTranscriptPaginationAndBoundaries(t *testing.T) {
	f := newFixture(t)
	admin := f.seedAdmin()
	_, secret := f.issueKey(admin, string(api.ScopeHistoryReadOwn), string(api.ScopeHistoryReadAll))

	longCallID := uuid.Must(uuid.NewV7())
	seedMixedTranscript(t, f.st.Ledger(), longCallID, f.agent.agentID, 1200)

	emptyCallID := uuid.Must(uuid.NewV7())
	exactCallID := uuid.Must(uuid.NewV7())
	seedMixedTranscript(t, f.st.Ledger(), exactCallID, f.agent.agentID, 50)

	type pageCheck struct {
		name         string
		callID       uuid.UUID
		query        string
		wantFirst    int
		wantLast     int
		wantNextSeq  int64
		checkContent func(t *testing.T, items []api.TranscriptLine)
	}

	checks := []pageCheck{
		{
			name:        "newest page of 1200-line call returns 701..1200 ascending",
			callID:      longCallID,
			query:       "?isLatestPage=true",
			wantFirst:   701,
			wantLast:    1200,
			wantNextSeq: 1200,
			checkContent: func(t *testing.T, items []api.TranscriptLine) {
				// Spot-check mixed speakers, kinds, and long content inside the page.
				if items[4].Kind != api.TranscriptKindTOOLCALL || items[4].Speaker != api.SpeakerBOT {
					t.Errorf("seq 705: got speaker=%s kind=%s, want BOT TOOL_CALL", items[4].Speaker, items[4].Kind)
				}
				if items[5].Kind != api.TranscriptKindTOOLRESULT {
					t.Errorf("seq 706: got kind=%s, want TOOL_RESULT", items[5].Kind)
				}
				if items[7].Speaker != api.SpeakerHUMANAGENT || items[7].AgentID == nil {
					t.Errorf("seq 708: got speaker=%s agentId=%v, want HUMAN_AGENT with agentId", items[7].Speaker, items[7].AgentID)
				}
				if text, _ := items[2].Content["text"].(string); !strings.Contains(text, transcriptLongEN) {
					t.Errorf("seq 703: long English text missing")
				}
				if text, _ := items[3].Content["text"].(string); !strings.Contains(text, transcriptLongZH) {
					t.Errorf("seq 704: long Chinese text missing")
				}
			},
		},
		{
			name:        "page before 701 returns 201..700 ascending",
			callID:      longCallID,
			query:       "?beforeSeq=701",
			wantFirst:   201,
			wantLast:    700,
			wantNextSeq: 700,
		},
		{
			name:        "page before 201 returns 1..200 ascending",
			callID:      longCallID,
			query:       "?beforeSeq=201",
			wantFirst:   1,
			wantLast:    200,
			wantNextSeq: 200,
		},
		{
			name:        "page before 1 is empty",
			callID:      longCallID,
			query:       "?beforeSeq=1",
			wantFirst:   0,
			wantLast:    0,
			wantNextSeq: 0,
		},
		{
			name:        "limit=1 on latest page",
			callID:      longCallID,
			query:       "?isLatestPage=true&limit=1",
			wantFirst:   1200,
			wantLast:    1200,
			wantNextSeq: 1200,
		},
		{
			name:        "limit=1 on beforeSeq",
			callID:      longCallID,
			query:       "?beforeSeq=701&limit=1",
			wantFirst:   700,
			wantLast:    700,
			wantNextSeq: 700,
		},
		{
			name:        "max limit=1000 on latest page",
			callID:      longCallID,
			query:       "?isLatestPage=true&limit=1000",
			wantFirst:   201,
			wantLast:    1200,
			wantNextSeq: 1200,
		},
		{
			name:        "max limit=1000 on beforeSeq",
			callID:      longCallID,
			query:       "?beforeSeq=1101&limit=1000",
			wantFirst:   101,
			wantLast:    1100,
			wantNextSeq: 1100,
		},
		{
			name:        "beforeSeq above highest seq returns newest limit lines",
			callID:      longCallID,
			query:       "?beforeSeq=999999",
			wantFirst:   701,
			wantLast:    1200,
			wantNextSeq: 1200,
		},
		{
			name:        "beforeSeq above int32 max returns newest limit lines",
			callID:      longCallID,
			query:       "?beforeSeq=3000000000",
			wantFirst:   701,
			wantLast:    1200,
			wantNextSeq: 1200,
		},
		{
			name:        "empty call latest page",
			callID:      emptyCallID,
			query:       "?isLatestPage=true",
			wantFirst:   0,
			wantLast:    0,
			wantNextSeq: 0,
		},
		{
			name:        "empty call beforeSeq",
			callID:      emptyCallID,
			query:       "?beforeSeq=50",
			wantFirst:   0,
			wantLast:    0,
			wantNextSeq: 0,
		},
		{
			name:        "empty call sinceSeq keeps cursor",
			callID:      emptyCallID,
			query:       "?sinceSeq=5",
			wantFirst:   0,
			wantLast:    0,
			wantNextSeq: 5,
		},
		{
			name:        "call with exactly limit lines on latest page",
			callID:      exactCallID,
			query:       "?isLatestPage=true&limit=50",
			wantFirst:   1,
			wantLast:    50,
			wantNextSeq: 50,
		},
		{
			name:        "sinceSeq default keeps oldest-first behavior",
			callID:      longCallID,
			query:       "",
			wantFirst:   1,
			wantLast:    500,
			wantNextSeq: 500,
		},
		{
			name:        "sinceSeq=500 returns 501..1000",
			callID:      longCallID,
			query:       "?sinceSeq=500",
			wantFirst:   501,
			wantLast:    1000,
			wantNextSeq: 1000,
		},
		{
			name:        "sinceSeq=1200 returns empty and keeps cursor",
			callID:      longCallID,
			query:       "?sinceSeq=1200",
			wantFirst:   0,
			wantLast:    0,
			wantNextSeq: 1200,
		},
		{
			name:        "sinceSeq=0 with isLatestPage=true is allowed",
			callID:      longCallID,
			query:       "?sinceSeq=0&isLatestPage=true&limit=10",
			wantFirst:   1191,
			wantLast:    1200,
			wantNextSeq: 1200,
		},
		{
			name:        "sinceSeq=0 with beforeSeq is allowed",
			callID:      longCallID,
			query:       "?sinceSeq=0&beforeSeq=701&limit=10",
			wantFirst:   691,
			wantLast:    700,
			wantNextSeq: 700,
		},
		{
			name:        "isLatestPage=false with sinceSeq>0 is allowed",
			callID:      longCallID,
			query:       "?isLatestPage=false&sinceSeq=10&limit=5",
			wantFirst:   11,
			wantLast:    15,
			wantNextSeq: 15,
		},
		{
			name:        "isLatestPage=false with beforeSeq is allowed",
			callID:      longCallID,
			query:       "?isLatestPage=false&beforeSeq=10&limit=5",
			wantFirst:   5,
			wantLast:    9,
			wantNextSeq: 9,
		},
	}

	for _, tc := range checks {
		t.Run(tc.name, func(t *testing.T) {
			f := f.in(t)
			path := "/calls/" + tc.callID.String() + "/transcript" + tc.query

			sessionResp := f.do(call{method: http.MethodGet, path: path, cookie: admin})
			if sessionResp.status != http.StatusOK {
				t.Fatalf("session: status %d (%s), body %.200s", sessionResp.status, sessionResp.code, sessionResp.body)
			}
			keyResp := f.do(call{method: http.MethodGet, path: path, bearer: secret})
			if keyResp.status != http.StatusOK {
				t.Fatalf("api key: status %d (%s), body %.200s", keyResp.status, keyResp.code, keyResp.body)
			}
			if string(sessionResp.body) != string(keyResp.body) {
				t.Fatalf("session and API key returned different bodies for %s", path)
			}

			page := decodeTranscriptPage(t, sessionResp.body)
			assertSeqRange(t, page.Items, tc.wantFirst, tc.wantLast)
			if page.NextSinceSeq != tc.wantNextSeq {
				t.Errorf("nextSinceSeq = %d, want %d", page.NextSinceSeq, tc.wantNextSeq)
			}
			if tc.checkContent != nil {
				tc.checkContent(t, page.Items)
			}
		})
	}

	badRequests := []struct {
		name  string
		query string
	}{
		{"sinceSeq>0 and beforeSeq", "?sinceSeq=1&beforeSeq=701"},
		{"sinceSeq>0 and isLatestPage=true", "?sinceSeq=1&isLatestPage=true"},
		{"beforeSeq and isLatestPage=true", "?beforeSeq=701&isLatestPage=true"},
		{"all three set", "?sinceSeq=1&beforeSeq=701&isLatestPage=true"},
		{"beforeSeq below minimum (0)", "?beforeSeq=0"},
		{"beforeSeq below minimum (-1)", "?beforeSeq=-1"},
	}

	for _, tc := range badRequests {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			f := f.in(t)
			path := "/calls/" + longCallID.String() + "/transcript" + tc.query
			for _, cred := range []struct {
				label string
				req   call
			}{
				{"session", call{method: http.MethodGet, path: path, cookie: admin}},
				{"api key", call{method: http.MethodGet, path: path, bearer: secret}},
			} {
				got := f.do(cred.req)
				if got.status != http.StatusBadRequest || got.code != string(CodeValidationFailed) {
					t.Errorf("%s (%s): status %d (%s), want 400 VALIDATION_FAILED; body %.200s",
						cred.label, tc.query, got.status, got.code, got.body)
				}
			}
		})
	}
}

// transcriptCallList is a CallService whose live registry holds the snapshots
// a test places in it. CallsForAgent still returns nothing, so the live call
// cases prove the transcript ownership rule reads every party, not only an
// active leg.
type transcriptCallList struct {
	stubCalls
	all []telephony.Snapshot
}

func (c transcriptCallList) AllCalls() []telephony.Snapshot { return c.all }

// TestAgentReadsFinishedTranscripts is the ownership rule for the transcript
// after the owner decision of 2026-12-15: history:read:own reaches a call the
// agent's identity was on, live or finished, and a colleague's call or one the
// ledger does not hold is 403 NOT_CALL_PARTY. A key acting for the agent gets
// the same two answers.
func TestAgentReadsFinishedTranscripts(t *testing.T) {
	f := newFixture(t)
	admin := f.seedAdmin()
	_, ownKey := f.issueKey(admin, string(api.ScopeHistoryReadOwn))

	own := seedReadableCDR(t, f, store.CDR{
		PrimaryAgentID: &f.agent.agentID,
		AgentIDs:       []uuid.UUID{f.agent.agentID},
	})
	seedMixedTranscript(t, f.st.Ledger(), own, f.agent.agentID, 12)
	colleague := seedReadableCDR(t, f, store.CDR{
		PrimaryAgentID: &f.other.agentID,
		AgentIDs:       []uuid.UUID{f.other.agentID},
	})
	seedMixedTranscript(t, f.st.Ledger(), colleague, f.other.agentID, 4)
	missing := uuid.Must(uuid.NewV7())

	path := func(id uuid.UUID) string {
		return "/calls/" + id.String() + "/transcript?isLatestPage=true"
	}
	get := func(who call) reply {
		t.Helper()
		who.method = http.MethodGet
		return f.do(who)
	}

	ownReply := get(call{path: path(own), cookie: f.agent.cookie})
	if ownReply.status != http.StatusOK {
		t.Fatalf("agent GET own finished transcript = %d (%s), want 200: %.300s",
			ownReply.status, ownReply.code, ownReply.body)
	}
	ownPage := decodeTranscriptPage(t, ownReply.body)
	assertSeqRange(t, ownPage.Items, 1, 12)
	if ownPage.State != api.TranscriptionStateENDED {
		t.Errorf("own finished call state = %s, want ENDED", ownPage.State)
	}
	if ownPage.IsLive {
		t.Error("own finished call reported isLive=true")
	}

	for _, tc := range []struct {
		name string
		req  call
	}{
		{"colleague's finished call", call{path: path(colleague), cookie: f.agent.cookie}},
		{"missing call", call{path: path(missing), cookie: f.agent.cookie}},
		{"key acting for agent on colleague's call",
			call{path: path(colleague), bearer: ownKey, actAs: f.agent.agentID.String()}},
	} {
		got := get(tc.req)
		if got.status != http.StatusForbidden || got.code != string(CodeNotCallParty) {
			t.Errorf("agent GET %s = %d (%s), want 403 NOT_CALL_PARTY: %.300s",
				tc.name, got.status, got.code, got.body)
		}
	}

	byKey := get(call{path: path(own), bearer: ownKey, actAs: f.agent.agentID.String()})
	if byKey.status != http.StatusOK {
		t.Fatalf("key acting for agent GET own finished transcript = %d (%s), want 200: %.300s",
			byKey.status, byKey.code, byKey.body)
	}
	if string(byKey.body) != string(ownReply.body) {
		t.Error("key acting for the agent and the agent's session got different transcript bodies")
	}
}

// A call transferred away from the agent is still readable to them: while it
// is live the agent's party is released and no CDR exists yet, and after it
// ends the ledger lists both agents.
func TestTransferredCallStaysReadableWhileLiveAndAfter(t *testing.T) {
	f := newFixture(t)

	live := uuid.Must(uuid.NewV7())
	seedMixedTranscript(t, f.st.Ledger(), live, f.agent.agentID, 4)
	colleagueLive := uuid.Must(uuid.NewV7())
	f.srv.calls = transcriptCallList{all: []telephony.Snapshot{
		{
			CallID: live,
			State:  telephony.CallRunning,
			Parties: []telephony.PartySnapshot{
				{PartyID: uuid.Must(uuid.NewV7()), State: telephony.PartyReleased, AgentID: &f.agent.agentID},
				{PartyID: uuid.Must(uuid.NewV7()), State: telephony.PartyTalking, AgentID: &f.other.agentID},
			},
		},
		{
			CallID: colleagueLive,
			State:  telephony.CallRunning,
			Parties: []telephony.PartySnapshot{
				{PartyID: uuid.Must(uuid.NewV7()), State: telephony.PartyTalking, AgentID: &f.other.agentID},
			},
		},
	}}

	liveReply := f.do(call{
		method: http.MethodGet,
		path:   "/calls/" + live.String() + "/transcript?isLatestPage=true",
		cookie: f.agent.cookie,
	})
	if liveReply.status != http.StatusOK {
		t.Fatalf("agent GET transferred live transcript = %d (%s), want 200: %.300s",
			liveReply.status, liveReply.code, liveReply.body)
	}
	livePage := decodeTranscriptPage(t, liveReply.body)
	assertSeqRange(t, livePage.Items, 1, 4)
	if !livePage.IsLive {
		t.Error("transferred live call reported isLive=false")
	}

	// A live call the agent has no party on is refused from the registry
	// without waiting for a ledger row.
	notOnIt := f.do(call{
		method: http.MethodGet,
		path:   "/calls/" + colleagueLive.String() + "/transcript?isLatestPage=true",
		cookie: f.agent.cookie,
	})
	if notOnIt.status != http.StatusForbidden || notOnIt.code != string(CodeNotCallParty) {
		t.Errorf("agent GET live colleague's transcript = %d (%s), want 403 NOT_CALL_PARTY: %.300s",
			notOnIt.status, notOnIt.code, notOnIt.body)
	}

	ended := seedReadableCDR(t, f, store.CDR{
		PrimaryAgentID: &f.other.agentID,
		AgentIDs:       []uuid.UUID{f.agent.agentID, f.other.agentID},
	})
	seedMixedTranscript(t, f.st.Ledger(), ended, f.other.agentID, 5)
	endedReply := f.do(call{
		method: http.MethodGet,
		path:   "/calls/" + ended.String() + "/transcript?isLatestPage=true",
		cookie: f.agent.cookie,
	})
	if endedReply.status != http.StatusOK {
		t.Fatalf("agent GET transferred finished transcript = %d (%s), want 200: %.300s",
			endedReply.status, endedReply.code, endedReply.body)
	}
	endedPage := decodeTranscriptPage(t, endedReply.body)
	assertSeqRange(t, endedPage.Items, 1, 5)
	if endedPage.State != api.TranscriptionStateENDED {
		t.Errorf("transferred finished call state = %s, want ENDED", endedPage.State)
	}
}

// The CDR is written off the call actor after the call leaves the registry,
// leaving a short gap where neither holds it. A refetch in that gap waits for
// the row instead of answering 403 for a call the agent was on.
func TestTranscriptCDRWaitsForALateRow(t *testing.T) {
	callID := uuid.Must(uuid.NewV7())
	reads, waits := 0, 0
	got, err := retryMissingCDR(
		context.Background(),
		func(context.Context) (store.CDR, error) {
			reads++
			if reads < 3 {
				return store.CDR{}, pgx.ErrNoRows
			}
			return store.CDR{CallID: callID}, nil
		},
		func(context.Context, time.Duration) error {
			waits++
			return nil
		},
	)
	if err != nil {
		t.Fatalf("retryMissingCDR = %v, want the late row", err)
	}
	if got.CallID != callID || reads != 3 || waits != 2 {
		t.Errorf("retryMissingCDR = (call %s, %d reads, %d waits), want (%s, 3, 2)",
			got.CallID, reads, waits, callID)
	}
}

// A storage error is a verdict about the database, not a row still to come:
// it goes back at once and is not retried.
func TestTranscriptCDRDoesNotRetryAStorageError(t *testing.T) {
	storageDown := errors.New("storage down")
	reads, waits := 0, 0
	_, err := retryMissingCDR(
		context.Background(),
		func(context.Context) (store.CDR, error) {
			reads++
			return store.CDR{}, storageDown
		},
		func(context.Context, time.Duration) error {
			waits++
			return nil
		},
	)
	if !errors.Is(err, storageDown) {
		t.Errorf("retryMissingCDR error = %v, want storageDown", err)
	}
	if reads != 1 || waits != 0 {
		t.Errorf("reads=%d waits=%d, want 1 read and no wait", reads, waits)
	}
}
