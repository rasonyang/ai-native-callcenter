// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// seedReadableCDR inserts one finished call directly, the way the ledger
// stores it, and returns the call's id.
func seedReadableCDR(t *testing.T, f *fixture, cdr store.CDR) uuid.UUID {
	t.Helper()
	if cdr.CallID == uuid.Nil {
		cdr.CallID = uuid.Must(uuid.NewV7())
	}
	if cdr.StartedAt.IsZero() {
		cdr.StartedAt = time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Second)
	}
	if cdr.EndedAt.IsZero() {
		cdr.EndedAt = cdr.StartedAt.Add(2 * time.Minute)
	}
	if cdr.CallType == "" {
		cdr.CallType = "INBOUND"
	}
	if cdr.FromNumber == "" {
		cdr.FromNumber = "18600000000"
	}
	if cdr.ToNumber == "" {
		cdr.ToNumber = "95001"
	}
	if cdr.Status == "" {
		cdr.Status = store.CDRStatusAnswered
	}
	if err := f.st.Ledger().InsertCDR(context.Background(), cdr); err != nil {
		t.Fatalf("seed CDR %s: %v", cdr.CallID, err)
	}
	return cdr.CallID
}

// TestWhoCanReadOneFinishedCall is the whole authorization table of getCDR
// (#933): an agent reads the calls on /cdrs/mine — their own answered call,
// one they were only rung for, and one they transferred — with the same
// transcript and recordings a supervisor sees; a colleague's call and an id
// the ledger does not hold are both 403, also for a supervisor who covers
// neither (#979); an administrator keeps 200 and 404; and a key with history:read:own acts only for the agent named
// in X-AICC-Agent-ID.
func TestWhoCanReadOneFinishedCall(t *testing.T) {
	f := newFixture(t, func(d *Deps) { d.Calls = stubCalls{} })
	admin := f.seedAdmin()
	supervisor := f.seedSupervisor("sofia", 1020)
	_, allKey := f.issueKey(admin, string(api.ScopeHistoryReadAll))
	_, ownKey := f.issueKey(admin, string(api.ScopeHistoryReadOwn))

	mineAnswered := seedReadableCDR(t, f, store.CDR{
		PrimaryAgentID: &f.agent.agentID,
		AgentIDs:       []uuid.UUID{f.agent.agentID},
		UserData:       map[string]any{"accountId": "ACC-2204"},
		Legs: []store.Leg{
			{Kind: "BOT", Label: "novanet_support", DurationSec: 26},
			{Kind: "QUEUE", Label: "support-en", DurationSec: 12},
			{Kind: "AGENT", Label: "1000", DurationSec: 88},
		},
	})
	seedMixedTranscript(t, f.st.Ledger(), mineAnswered, f.agent.agentID, 200)
	for _, name := range []string{"first", "second"} {
		if _, err := f.st.Ledger().InsertRecording(context.Background(), store.Recording{
			CallID: mineAnswered, Backend: "S3", ObjectKey: mineAnswered.String() + "-" + name + ".wav",
			SizeBytes: 64000, DurationSec: 120, Format: "WAV",
		}); err != nil {
			t.Fatalf("seed recording %s: %v", name, err)
		}
	}
	f.exec(`UPDATE cdrs SET has_recording = true WHERE call_id = $1`, mineAnswered)

	rungOnly := seedReadableCDR(t, f, store.CDR{
		Status:         store.CDRStatusNoAnswer,
		MissedReason:   "AGENTS_DID_NOT_ANSWER",
		PrimaryAgentID: &f.agent.agentID,
		AgentIDs:       []uuid.UUID{f.agent.agentID},
	})

	// A transferred call: both agents were on it, and the journey names both
	// agent legs in the order they took the caller.
	transferred := seedReadableCDR(t, f, store.CDR{
		PrimaryAgentID: &f.other.agentID,
		AgentIDs:       []uuid.UUID{f.agent.agentID, f.other.agentID},
		Legs: []store.Leg{
			{Kind: "BOT", Label: "novanet_support", DurationSec: 20},
			{Kind: "QUEUE", Label: "support-en", DurationSec: 10},
			{Kind: "AGENT", Label: "1000", DurationSec: 60},
			{Kind: "QUEUE", Label: "support-en", DurationSec: 5},
			{Kind: "AGENT", Label: "1010", DurationSec: 90},
		},
	})

	colleague := seedReadableCDR(t, f, store.CDR{
		PrimaryAgentID: &f.other.agentID,
		AgentIDs:       []uuid.UUID{f.other.agentID},
	})
	missing := uuid.Must(uuid.NewV7())

	path := func(id uuid.UUID) string { return "/cdrs/" + id.String() }
	get := func(who call) reply {
		t.Helper()
		who.method = http.MethodGet
		return f.do(who)
	}

	// The list and the detail draw the same line: the rung-only and
	// transferred calls are on the agent's list, and the colleague's is not.
	mine := get(call{path: "/cdrs/mine?limit=100", cookie: f.agent.cookie})
	if mine.status != http.StatusOK {
		t.Fatalf("GET /cdrs/mine = %d (%s): %.300s", mine.status, mine.code, mine.body)
	}
	var minePage struct {
		Items []struct {
			CallID uuid.UUID `json:"callId"`
		} `json:"items"`
	}
	if err := json.Unmarshal(mine.body, &minePage); err != nil {
		t.Fatalf("decode /cdrs/mine: %v", err)
	}
	listed := map[uuid.UUID]bool{}
	for _, item := range minePage.Items {
		listed[item.CallID] = true
	}
	for _, want := range []uuid.UUID{mineAnswered, rungOnly, transferred} {
		if !listed[want] {
			t.Errorf("GET /cdrs/mine does not list %s, which the agent was on", want)
		}
	}
	if listed[colleague] {
		t.Errorf("GET /cdrs/mine lists the colleague's call %s", colleague)
	}

	// An agent's own answered call: the same CDRDetail a supervisor reads,
	// including all 200 mixed transcript lines and both recordings.
	own := get(call{path: path(mineAnswered), cookie: f.agent.cookie})
	if own.status != http.StatusOK {
		t.Fatalf("agent GET own call = %d (%s): %.300s", own.status, own.code, own.body)
	}
	var detail api.CDRDetail
	if err := json.Unmarshal(own.body, &detail); err != nil {
		t.Fatalf("decode own call: %v", err)
	}
	if detail.CDR.CallID != mineAnswered {
		t.Errorf("callId = %s, want %s", detail.CDR.CallID, mineAnswered)
	}
	if len(detail.Transcript) != 200 {
		t.Fatalf("transcript = %d lines, want 200", len(detail.Transcript))
	}
	var sawZH, sawEN, sawMixed, sawOneWordZH, sawOneWordEN, sawToolCall, sawToolResult bool
	for _, line := range detail.Transcript {
		text, _ := line.Content["text"].(string)
		if line.Language != nil {
			switch *line.Language {
			case "zh":
				sawZH = sawZH || strings.ContainsRune(text, '好') || strings.ContainsRune(text, '您')
			case "en":
				sawEN = sawEN || strings.Contains(text, transcriptLongEN)
			}
		}
		if strings.Contains(text, "我在 home 查了 invoice") {
			sawMixed = true
		}
		if text == "好" {
			sawOneWordZH = true
		}
		if text == "Okay" {
			sawOneWordEN = true
		}
		if line.Kind == api.TranscriptKindTOOLCALL {
			sawToolCall = true
		}
		if line.Kind == api.TranscriptKindTOOLRESULT {
			sawToolResult = true
		}
	}
	if !sawZH {
		t.Error("no Chinese transcript line")
	}
	if !sawEN {
		t.Error("no English transcript line")
	}
	if !sawMixed {
		t.Error("no mixed-language transcript line")
	}
	if !sawOneWordZH || !sawOneWordEN {
		t.Errorf("one-word lines: zh=%v en=%v, want both", sawOneWordZH, sawOneWordEN)
	}
	if !sawToolCall || !sawToolResult {
		t.Errorf("tool lines: call=%v result=%v, want both", sawToolCall, sawToolResult)
	}
	if len(detail.Recordings) != 2 {
		t.Errorf("recordings = %d, want 2", len(detail.Recordings))
	}
	if detail.CDR.UserData == nil || (*detail.CDR.UserData)["accountId"] != "ACC-2204" {
		t.Errorf("userData.accountId = %v, want ACC-2204", detail.CDR.UserData)
	}

	// A call the agent was only rung for is still theirs to read.
	if got := get(call{path: path(rungOnly), cookie: f.agent.cookie}); got.status != http.StatusOK {
		t.Errorf("agent GET rung-only call = %d (%s), want 200: %.300s", got.status, got.code, got.body)
	}

	// Both agents on a transferred call read it, and the journey names both
	// agent legs in order.
	for _, who := range []struct {
		name   string
		agent  seeded
		labels []string
	}{
		{"transferring agent", f.agent, []string{"1000", "1010"}},
		{"receiving agent", f.other, []string{"1000", "1010"}},
	} {
		got := get(call{path: path(transferred), cookie: who.agent.cookie})
		if got.status != http.StatusOK {
			t.Errorf("%s GET transferred call = %d (%s), want 200: %.300s", who.name, got.status, got.code, got.body)
			continue
		}
		var d api.CDRDetail
		if err := json.Unmarshal(got.body, &d); err != nil {
			t.Fatalf("%s decode transferred call: %v", who.name, err)
		}
		var agentLabels []string
		for _, leg := range d.CDR.Legs {
			if leg.Kind == api.LegKindAGENT {
				agentLabels = append(agentLabels, leg.Label)
			}
		}
		if strings.Join(agentLabels, ",") != strings.Join(who.labels, ",") {
			t.Errorf("%s journey agent legs = %v, want %v in order", who.name, agentLabels, who.labels)
		}
	}

	// A colleague's real id and an id the ledger never held are the same 403
	// to the agent.
	notMine := get(call{path: path(colleague), cookie: f.agent.cookie})
	missingAsAgent := get(call{path: path(missing), cookie: f.agent.cookie})
	if notMine.status != http.StatusForbidden || notMine.code != string(CodeForbidden) {
		t.Errorf("agent GET colleague call = %d (%s), want 403 FORBIDDEN: %.300s", notMine.status, notMine.code, notMine.body)
	}
	if missingAsAgent.status != http.StatusForbidden || missingAsAgent.code != string(CodeForbidden) {
		t.Errorf("agent GET missing call = %d (%s), want 403 FORBIDDEN: %.300s", missingAsAgent.status, missingAsAgent.code, missingAsAgent.body)
	}
	if !bytes.Equal(notMine.body, missingAsAgent.body) {
		t.Errorf("an agent can tell a colleague's call from a missing one:\ncolleague: %s\nmissing:   %s", notMine.body, missingAsAgent.body)
	}
	if got := get(call{path: "/cdrs/not-a-uuid", cookie: f.agent.cookie}); got.status != http.StatusBadRequest {
		t.Errorf("agent GET malformed id = %d (%s), want 400: %.300s", got.status, got.code, got.body)
	}

	// A key with history:read:own gives the same answers as the agent's
	// session only when it names the agent; without the header it has no
	// agent to read for.
	for _, tc := range []struct {
		name string
		id   uuid.UUID
	}{{"own call", mineAnswered}, {"transferred call", transferred}, {"colleague's call", colleague}, {"missing call", missing}} {
		bySession := get(call{path: path(tc.id), cookie: f.agent.cookie})
		byKey := get(call{path: path(tc.id), bearer: ownKey, actAs: f.agent.agentID.String()})
		if byKey.status != bySession.status || byKey.code != bySession.code || !bytes.Equal(byKey.body, bySession.body) {
			t.Errorf("own-scoped key as %s differs on %s: session %d (%s), key %d (%s)",
				f.agent.name, tc.name, bySession.status, bySession.code, byKey.status, byKey.code)
		}
	}
	noHeader := get(call{path: path(mineAnswered), bearer: ownKey})
	if noHeader.status != http.StatusForbidden || noHeader.code != string(CodeAgentRequired) {
		t.Errorf("own-scoped key without X-AICC-Agent-ID = %d (%s), want 403 AGENT_REQUIRED: %.300s",
			noHeader.status, noHeader.code, noHeader.body)
	}

	// A key with history:read:all reads any call, as a supervisor or an
	// administrator does, and also reaches another operation whose contract
	// names history:read:own: the all scope widens the own scope.
	for _, who := range []struct {
		name string
		req  call
	}{
		{"administrator", call{path: path(colleague), cookie: admin}},
		{"all-scope key", call{path: path(colleague), bearer: allKey}},
	} {
		if got := get(who.req); got.status != http.StatusOK {
			t.Errorf("%s GET any call = %d (%s), want 200: %.300s", who.name, got.status, got.code, got.body)
		}
	}
	for name, id := range map[string]uuid.UUID{"a colleague's": colleague, "a missing": missing} {
		if got := get(call{path: path(id), cookie: supervisor}); got.status != http.StatusForbidden || got.code != string(CodeForbidden) {
			t.Errorf("supervisor GET %s call = %d (%s), want 403 FORBIDDEN: %.300s", name, got.status, got.code, got.body)
		}
	}
	recordingsByAll := get(call{path: "/calls/" + mineAnswered.String() + "/recordings", bearer: allKey})
	if recordingsByAll.status != http.StatusOK {
		t.Errorf("all-scoped key GET recordings = %d (%s), want 200: %.300s",
			recordingsByAll.status, recordingsByAll.code, recordingsByAll.body)
	} else {
		var page struct {
			Items []api.Recording `json:"items"`
		}
		if err := json.Unmarshal(recordingsByAll.body, &page); err != nil || len(page.Items) != 2 {
			t.Errorf("all-scoped key GET recordings: %d items, err %v; want 2", len(page.Items), err)
		}
	}
	for _, who := range []struct {
		name string
		req  call
	}{
		{"administrator", call{path: path(missing), cookie: admin}},
		{"all-scope key", call{path: path(missing), bearer: allKey}},
	} {
		if got := get(who.req); got.status != http.StatusNotFound || got.code != string(CodeNotFound) {
			t.Errorf("%s GET missing call = %d (%s), want 404 NOT_FOUND: %.300s", who.name, got.status, got.code, got.body)
		}
	}
	for _, who := range []struct {
		name string
		req  call
	}{
		{"supervisor", call{path: "/cdrs/not-a-uuid", cookie: supervisor}},
		{"administrator", call{path: "/cdrs/not-a-uuid", cookie: admin}},
	} {
		if got := get(who.req); got.status != http.StatusBadRequest {
			t.Errorf("%s GET malformed id = %d (%s), want 400: %.300s", who.name, got.status, got.code, got.body)
		}
	}

	// A storage failure is not an ownership verdict: the agent's session and
	// an own-scoped key get 500 STORAGE_DOWN, never the 403 that says "not
	// one of your calls".
	f.exec("ALTER TABLE cdrs RENAME TO cdrs_unavailable")
	for _, who := range []struct {
		name string
		req  call
	}{
		{"agent session", call{path: path(mineAnswered), cookie: f.agent.cookie}},
		{"own-scoped key as agent", call{path: path(mineAnswered), bearer: ownKey, actAs: f.agent.agentID.String()}},
	} {
		got := get(who.req)
		if got.status != http.StatusInternalServerError || got.code != string(CodeStorageDown) {
			t.Errorf("%s GET call during storage failure = %d (%s), want 500 STORAGE_DOWN: %.300s",
				who.name, got.status, got.code, got.body)
		}
	}
}
