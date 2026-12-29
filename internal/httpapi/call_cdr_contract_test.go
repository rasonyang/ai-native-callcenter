// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/agents"
	"github.com/rasonyang/ai-native-callcenter/internal/esl"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
)

type contractAgentLookup struct {
	ext     string
	agentID uuid.UUID
}

func (l contractAgentLookup) AgentAtExtension(_ context.Context, ext string) (uuid.UUID, bool) {
	if ext == l.ext {
		return l.agentID, true
	}
	return uuid.Nil, false
}

func (l contractAgentLookup) AgentByCallcenterName(context.Context, string) (uuid.UUID, bool) {
	return uuid.Nil, false
}
func (l contractAgentLookup) BenchForNoAnswer(context.Context, uuid.UUID)                   {}
func (l contractAgentLookup) SetOnCall(context.Context, uuid.UUID, bool, uuid.UUID, string) {}
func (l contractAgentLookup) BeginAfterCallWork(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) {
}

type contractQueueDir struct {
	name    string
	queueID uuid.UUID
}

func (q contractQueueDir) QueueIDByName(_ context.Context, name string) (uuid.UUID, bool) {
	if name == q.name {
		return q.queueID, true
	}
	return uuid.Nil, false
}

type wrapUpStubAgents struct {
	stubAgents
	agentID      uuid.UUID
	wrapUpCallID *uuid.UUID
}

func (a *wrapUpStubAgents) WrapUpCall(_ context.Context, agentID uuid.UUID) (uuid.UUID, bool, error) {
	if agentID == a.agentID && a.wrapUpCallID != nil {
		return *a.wrapUpCallID, true, nil
	}
	return uuid.Nil, false, nil
}

func (a *wrapUpStubAgents) EndWrapUp(_ context.Context, agentID, _ uuid.UUID) (agents.Presence, error) {
	if agentID == a.agentID {
		a.wrapUpCallID = nil
	}
	return agents.Presence{}, nil
}

func eslWithVars(vars map[string]string) *esl.Event {
	headers := make(map[string]string, len(vars))
	for k, v := range vars {
		headers["variable_"+k] = v
	}
	return esl.NewEvent(headers, "")
}

// TestCallAndCDRResponsesMatchTheContract drives a real AI outbound call
// through the states that fill every party and CDR field — bot conversation,
// handover to a queue, answer by an agent at an extension, hold and retrieve
// so bridges carries two spans, then release — and reads it live through
// GET /calls and GET /calls/mine and afterwards through GET /agent/wrap-up,
// GET /cdrs, GET /cdrs/mine and GET /cdrs/{callId} against PostgreSQL (#848).
func TestCallAndCDRResponsesMatchTheContract(t *testing.T) {
	ctx := context.Background()
	spec := loadOpenAPISpec(t)

	var (
		reg       *telephony.Registry
		coord     *telephony.Coordinator
		assembler *telephony.CDRAssembler
		agentRef  = &contractAgentLookup{ext: "1000"}
		queueRef  = &contractQueueDir{name: "support-en"}
		agentSvc  = &wrapUpStubAgents{}
	)

	f := newFixtureWithStore(t, func(st *store.Store, deps *Deps) {
		reg = telephony.NewRegistry(deps.Hub)
		// GET /calls/mine asks the switch about the legs; here all are up.
		coord = telephony.NewCoordinator(reg, telephony.NewAdapter(&floorSwitch{}, "aicc.test"), agentRef, deps.Hub)
		assembler = telephony.NewCDRAssembler(st.Ledger(), queueRef, nil, slog.Default())
		coord.AttachCDR(assembler)
		deps.Calls = coord
		deps.Agents = agentSvc
	})
	t.Cleanup(func() {
		if reg != nil {
			reg.Shutdown()
		}
	})

	// Point the lookup at the seeded agent ("mina", extension 1000) and seed
	// the queue so CDRAssembler resolves queueId.
	agentRef.agentID = f.agent.agentID
	agentSvc.agentID = f.agent.agentID

	queueID := uuid.Must(uuid.NewV7())
	if _, err := f.st.Pool.Exec(ctx, `
		INSERT INTO queues (id, name, ext_number, display_name)
		VALUES ($1, 'support-en', '7001', 'Support EN')
	`, queueID); err != nil {
		t.Fatalf("seed queue: %v", err)
	}
	queueRef.queueID = queueID

	admin := f.seedAdmin()
	_, adminKey := f.issueKey(admin, "calls:read:all", "history:read:own", "history:read:all", "reports:read", "quality:review")

	callID := uuid.Must(uuid.NewV7())
	flowID := uuid.Must(uuid.NewV7())
	custCh := uuid.Must(uuid.NewV7()).String()
	botCh := uuid.Must(uuid.NewV7()).String()
	agentCh := uuid.Must(uuid.NewV7()).String()
	t0 := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Second)

	// 1. Customer leg of an AI outbound call created, rings, and answers.
	coord.Handle(ctx, telephony.SwitchEvent{
		Kind:              telephony.KindChannelCreate,
		OccurredAt:        t0,
		ChannelID:         custCh,
		Direction:         telephony.DirectionOutbound,
		ANI:               "3125550199",
		DestinationNumber: "+13125550167",
		CallTypeHint:      "OUTBOUND",
		LegDID:            "3125550199",
		PlacedBy:          "DIAL_AI",
		PlacedCallID:      callID,
		UserData:          map[string]any{"accountId": "ACC-2204"},
		Raw: eslWithVars(map[string]string{
			"aicc_call_id":  callID.String(),
			"aicc_language": "en",
			"aicc_did":      "3125550199",
		}),
	})
	coord.Handle(ctx, telephony.SwitchEvent{
		Kind:          telephony.KindChannelAnswer,
		OccurredAt:    t0.Add(12 * time.Second),
		ChannelID:     custCh,
		RingStartedAt: t0.Add(2 * time.Second),
	})

	// 2. Bot leg joins, answers, bridges to the customer, then hands over to
	// support-en and hangs up (populating isBotLeg, releaseCause, billedSec
	// and bridges on the released bot party).
	coord.Handle(ctx, telephony.SwitchEvent{
		Kind:              telephony.KindChannelCreate,
		OccurredAt:        t0.Add(13 * time.Second),
		ChannelID:         botCh,
		ParentChannelID:   custCh,
		Direction:         telephony.DirectionOutbound,
		ANI:               "+13125550167",
		DestinationNumber: "3125550199",
		LegDID:            "3125550199",
		Raw: eslWithVars(map[string]string{
			"aicc_call_id":  callID.String(),
			"aicc_did":      "3125550199",
			"aicc_language": "en",
		}),
	})
	coord.Handle(ctx, telephony.SwitchEvent{
		Kind:       telephony.KindChannelAnswer,
		OccurredAt: t0.Add(14 * time.Second),
		ChannelID:  botCh,
	})
	coord.Handle(ctx, telephony.SwitchEvent{
		Kind:           telephony.KindChannelBridge,
		OccurredAt:     t0.Add(14 * time.Second),
		ChannelID:      custCh,
		OtherChannelID: botCh,
	})
	coord.Handle(ctx, telephony.SwitchEvent{
		Kind:           telephony.KindChannelUnbridge,
		OccurredAt:     t0.Add(40 * time.Second),
		ChannelID:      custCh,
		OtherChannelID: botCh,
	})
	coord.Handle(ctx, telephony.SwitchEvent{
		Kind:        telephony.KindChannelHangup,
		OccurredAt:  t0.Add(40 * time.Second),
		ChannelID:   botCh,
		HangupCause: "NORMAL_CLEARING",
		BilledSec:   26,
		Bot: telephony.BotShare{
			Sec:              26,
			FlowID:           &flowID,
			FlowSlug:         "novanet_support",
			DID:              "3125550199",
			Queue:            "support-en",
			Summary:          "Customer requested a technician.",
			Reason:           "caller asked for a person",
			IsStamped:        true,
			IsSessionStarted: true,
		},
	})

	// 3. Customer joins support-en; agent at extension 1000 answers and
	// bridges, then holds and retrieves once so bridges has two spans on the
	// agent leg (and three on the customer leg).
	coord.Handle(ctx, telephony.SwitchEvent{
		Kind:       telephony.KindQueueMemberJoined,
		OccurredAt: t0.Add(40 * time.Second),
		ChannelID:  custCh,
		Queue:      "support-en",
		JoinedAt:   t0.Add(40 * time.Second),
	})
	coord.Handle(ctx, telephony.SwitchEvent{
		Kind:              telephony.KindChannelCreate,
		OccurredAt:        t0.Add(50 * time.Second),
		ChannelID:         agentCh,
		MemberChannelID:   custCh,
		Direction:         telephony.DirectionOutbound,
		ANI:               "+13125550167",
		DestinationNumber: "1000",
		Raw: eslWithVars(map[string]string{
			"aicc_call_id":   callID.String(),
			"aicc_extension": "1000",
			"dialed_user":    "1000",
		}),
	})
	coord.Handle(ctx, telephony.SwitchEvent{
		Kind:       telephony.KindChannelAnswer,
		OccurredAt: t0.Add(55 * time.Second),
		ChannelID:  agentCh,
	})
	coord.Handle(ctx, telephony.SwitchEvent{
		Kind:       telephony.KindQueueBridgeStart,
		OccurredAt: t0.Add(56 * time.Second),
		ChannelID:  custCh,
		Queue:      "support-en",
		JoinedAt:   t0.Add(40 * time.Second),
	})
	coord.Handle(ctx, telephony.SwitchEvent{
		Kind:           telephony.KindChannelBridge,
		OccurredAt:     t0.Add(56 * time.Second),
		ChannelID:      agentCh,
		OtherChannelID: custCh,
	})
	// Hold + retrieve once: unbridge closes span 1, re-bridge opens span 2.
	coord.Handle(ctx, telephony.SwitchEvent{
		Kind:           telephony.KindChannelUnbridge,
		OccurredAt:     t0.Add(80 * time.Second),
		ChannelID:      agentCh,
		OtherChannelID: custCh,
	})
	coord.Handle(ctx, telephony.SwitchEvent{
		Kind:       telephony.KindChannelHold,
		OccurredAt: t0.Add(80 * time.Second),
		ChannelID:  agentCh,
	})
	coord.Handle(ctx, telephony.SwitchEvent{
		Kind:       telephony.KindChannelUnhold,
		OccurredAt: t0.Add(90 * time.Second),
		ChannelID:  agentCh,
	})
	coord.Handle(ctx, telephony.SwitchEvent{
		Kind:           telephony.KindChannelBridge,
		OccurredAt:     t0.Add(90 * time.Second),
		ChannelID:      agentCh,
		OtherChannelID: custCh,
	})

	// Confirm the in-memory domain snapshot actually holds all four fields
	// (#848) before reading it over HTTP: without this, an empty field could
	// make the wire check pass trivially.
	liveSnaps := coord.AllCalls()
	if len(liveSnaps) != 1 {
		t.Fatalf("live calls = %d, want 1", len(liveSnaps))
	}
	var sawBot, sawAgent, sawCust bool
	for _, p := range liveSnaps[0].Parties {
		switch p.ChannelID {
		case botCh:
			sawBot = true
			if !p.IsBotLeg || p.ReleaseCause != "NORMAL_CLEARING" || p.BilledSec != 26 || len(p.Bridges) != 1 {
				t.Fatalf("bot party did not populate internal fields: %+v", p)
			}
		case agentCh:
			sawAgent = true
			if p.ExtensionNumber != "1000" || p.AgentID == nil || *p.AgentID != f.agent.agentID || len(p.Bridges) != 2 {
				t.Fatalf("agent party did not populate extension/bridges: %+v", p)
			}
		case custCh:
			sawCust = true
			if len(p.Bridges) != 3 {
				t.Fatalf("customer party bridges = %d, want 3 (bot + 2 agent spans)", len(p.Bridges))
			}
		}
	}
	if !sawBot || !sawAgent || !sawCust {
		t.Fatalf("expected customer, bot and agent parties; got %+v", liveSnaps[0].Parties)
	}

	// 4. Read the live call through GET /calls and GET /calls/mine.
	for _, tc := range []struct {
		name string
		req  call
		path string
	}{
		{"GET /calls", call{method: http.MethodGet, path: "/calls", bearer: adminKey}, "/calls"},
		{"GET /calls/mine", call{method: http.MethodGet, path: "/calls/mine", cookie: f.agent.cookie}, "/calls/mine"},
	} {
		got := f.do(tc.req)
		if got.status != http.StatusOK {
			t.Fatalf("%s status = %d (%s): %s", tc.name, got.status, got.code, got.body)
		}
		assertResponseMatchesContract(t, spec, http.MethodGet, tc.path, http.StatusOK, got.body)

		var list struct {
			Items []struct {
				Parties []map[string]any `json:"parties"`
			} `json:"items"`
		}
		if err := json.Unmarshal(got.body, &list); err != nil || len(list.Items) != 1 {
			t.Fatalf("%s decode: %v (items=%d); body=%s", tc.name, err, len(list.Items), got.body)
		}
		foundAgentExt := false
		for _, party := range list.Items[0].Parties {
			for _, forbidden := range []string{"releaseCause", "bridges", "billedSec"} {
				if _, present := party[forbidden]; present {
					t.Errorf("%s sent undeclared party field %q: %s", tc.name, forbidden, got.body)
				}
			}
			if party["channelId"] == agentCh {
				if ext, _ := party["extensionNumber"].(string); ext != "1000" {
					t.Errorf("%s agent party extensionNumber = %v, want 1000", tc.name, party["extensionNumber"])
				}
				foundAgentExt = true
			}
		}
		if !foundAgentExt {
			t.Errorf("%s did not include agent party %s", tc.name, agentCh)
		}
	}

	// 5. Release both remaining legs so CDRAssembler writes the ledger row.
	coord.Handle(ctx, telephony.SwitchEvent{
		Kind:        telephony.KindChannelHangup,
		OccurredAt:  t0.Add(140 * time.Second),
		ChannelID:   agentCh,
		HangupCause: "NORMAL_CLEARING",
		BilledSec:   85,
	})
	coord.Handle(ctx, telephony.SwitchEvent{
		Kind:          telephony.KindChannelHangup,
		OccurredAt:    t0.Add(140 * time.Second),
		ChannelID:     custCh,
		HangupCause:   "NORMAL_CLEARING",
		BilledSec:     128,
		SIPStatus:     200,
		EndedBy:       telephony.EndedByPeer,
		RingStartedAt: t0.Add(2 * time.Second),
	})

	// Wait for CDRAssembler's retirement goroutine to persist the row.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := f.st.Ledger().GetCDR(ctx, callID); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("CDR for %s was not written in time", callID)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Attach a transcript line, a recording, and an AI-drafted wrap-up.
	if err := f.st.Ledger().InsertTranscriptLine(ctx, callID, store.TranscriptLine{
		Seq:        1,
		OccurredAt: t0.Add(15 * time.Second),
		Speaker:    "CUSTOMER",
		Kind:       "TEXT",
		Content:    map[string]any{"text": "Hello, I need a technician."},
		OffsetMs:   1000,
		Language:   "en",
		Source:     "MODEL",
	}); err != nil {
		t.Fatalf("InsertTranscriptLine: %v", err)
	}
	rec, err := f.st.Ledger().InsertRecording(ctx, store.Recording{
		CallID:      callID,
		Backend:     "FS",
		ObjectKey:   callID.String() + ".wav",
		SizeBytes:   16000,
		DurationSec: 128,
		Format:      "WAV",
	})
	if err != nil {
		t.Fatalf("InsertRecording: %v", err)
	}
	if err := f.st.Ledger().OpenWrapUp(ctx, callID, f.agent.agentID); err != nil {
		t.Fatalf("OpenWrapUp: %v", err)
	}
	draftCode := "RESOLVED"
	if _, saved, err := f.st.Ledger().SaveWrapUpDraft(ctx, callID, f.agent.agentID, &draftCode, "Drafted summary."); err != nil || !saved {
		t.Fatalf("SaveWrapUpDraft: saved=%v err=%v", saved, err)
	}

	// 6. Check GET /agent/wrap-up while wrap-up is active: must carry callId
	// and never leak agentId.
	agentSvc.wrapUpCallID = &callID
	gotCurrentWrapUp := f.do(call{method: http.MethodGet, path: "/agent/wrap-up", cookie: f.agent.cookie})
	if gotCurrentWrapUp.status != http.StatusOK {
		t.Fatalf("GET /agent/wrap-up status = %d (%s): %s", gotCurrentWrapUp.status, gotCurrentWrapUp.code, gotCurrentWrapUp.body)
	}
	assertResponseMatchesContract(t, spec, http.MethodGet, "/agent/wrap-up", http.StatusOK, gotCurrentWrapUp.body)
	var currentWU map[string]any
	if err := json.Unmarshal(gotCurrentWrapUp.body, &currentWU); err != nil {
		t.Fatalf("decode current wrap-up: %v", err)
	}
	if currentWU["callId"] != callID.String() {
		t.Errorf("GET /agent/wrap-up callId = %v, want %s", currentWU["callId"], callID)
	}
	if _, leaked := currentWU["agentId"]; leaked {
		t.Errorf("GET /agent/wrap-up leaked undeclared agentId: %s", gotCurrentWrapUp.body)
	}

	// 7. Confirm the wrap-up through POST /agent/wrap-up.
	confirm := f.do(call{
		method: http.MethodPost,
		path:   "/agent/wrap-up",
		cookie: f.agent.cookie,
		body:   map[string]string{"dispositionCode": "RESOLVED", "note": "Scheduled technician visit."},
	})
	if confirm.status != http.StatusOK {
		t.Fatalf("POST /agent/wrap-up status = %d (%s): %s", confirm.status, confirm.code, confirm.body)
	}

	// 8. Read the finished call through GET /cdrs, GET /cdrs/mine and
	// GET /cdrs/{callId}, and verify every response against the contract.
	checkWrapUp := func(t *testing.T, label string, wu map[string]any) {
		t.Helper()
		if wu == nil {
			t.Fatalf("%s: expected wrapUp to be present", label)
		}
		if _, leaked := wu["callId"]; leaked {
			t.Errorf("%s leaked undeclared wrapUp.callId: %v", label, wu)
		}
		if wu["agentId"] != f.agent.agentID.String() {
			t.Errorf("%s wrapUp.agentId = %v, want %s", label, wu["agentId"], f.agent.agentID)
		}
		if confirmed, _ := wu["isConfirmed"].(bool); !confirmed {
			t.Errorf("%s wrapUp.isConfirmed = %v, want true", label, wu["isConfirmed"])
		}
	}

	for _, tc := range []struct {
		name string
		req  call
		path string
	}{
		{"GET /cdrs", call{method: http.MethodGet, path: "/cdrs", bearer: adminKey}, "/cdrs"},
		{"GET /cdrs/mine", call{method: http.MethodGet, path: "/cdrs/mine", cookie: f.agent.cookie}, "/cdrs/mine"},
	} {
		got := f.do(tc.req)
		if got.status != http.StatusOK {
			t.Fatalf("%s status = %d (%s): %s", tc.name, got.status, got.code, got.body)
		}
		assertResponseMatchesContract(t, spec, http.MethodGet, tc.path, http.StatusOK, got.body)
		var page struct {
			Items []struct {
				CallID string         `json:"callId"`
				WrapUp map[string]any `json:"wrapUp"`
			} `json:"items"`
		}
		if err := json.Unmarshal(got.body, &page); err != nil || len(page.Items) == 0 {
			t.Fatalf("%s decode: %v; body=%s", tc.name, err, got.body)
		}
		var found bool
		for _, item := range page.Items {
			if item.CallID == callID.String() {
				found = true
				checkWrapUp(t, tc.name, item.WrapUp)
			}
		}
		if !found {
			t.Fatalf("%s did not return call %s", tc.name, callID)
		}
	}

	gotDetail := f.do(call{method: http.MethodGet, path: "/cdrs/" + callID.String(), bearer: adminKey})
	if gotDetail.status != http.StatusOK {
		t.Fatalf("GET /cdrs/{callId} status = %d (%s): %s", gotDetail.status, gotDetail.code, gotDetail.body)
	}
	assertResponseMatchesContract(t, spec, http.MethodGet, "/cdrs/{callId}", http.StatusOK, gotDetail.body)
	var detail struct {
		CDR struct {
			WrapUp map[string]any `json:"wrapUp"`
		} `json:"cdr"`
	}
	if err := json.Unmarshal(gotDetail.body, &detail); err != nil {
		t.Fatalf("decode GET /cdrs/{callId}: %v", err)
	}
	checkWrapUp(t, "GET /cdrs/{callId}", detail.CDR.WrapUp)

	// 9. Also exercise the DB-backed endpoints of the remaining non-api.*
	// groups (dispositions, reports, reviews) against real rows.
	gotReview := f.do(call{
		method: http.MethodPost,
		path:   "/recordings/" + rec.ID.String() + "/reviews",
		cookie: admin,
		body:   map[string]any{"scores": map[string]int{"greeting": 95}, "totalScore": 95, "notes": "Good"},
	})
	if gotReview.status != http.StatusCreated {
		t.Fatalf("POST /recordings/{recordingId}/reviews status = %d (%s): %s", gotReview.status, gotReview.code, gotReview.body)
	}
	assertResponseMatchesContract(t, spec, http.MethodPost, "/recordings/{recordingId}/reviews", http.StatusCreated, gotReview.body)

	for _, tc := range []struct {
		req  call
		path string
	}{
		{call{method: http.MethodGet, path: "/dispositions", cookie: f.agent.cookie}, "/dispositions"},
		{call{method: http.MethodGet, path: "/reports/me", cookie: f.agent.cookie}, "/reports/me"},
		{call{method: http.MethodGet, path: "/reports/overview", bearer: adminKey}, "/reports/overview"},
		{call{method: http.MethodGet, path: "/reports/queues", bearer: adminKey}, "/reports/queues"},
		{call{method: http.MethodGet, path: "/reports/daily", bearer: adminKey}, "/reports/daily"},
		{call{method: http.MethodGet, path: "/calls/" + callID.String() + "/recordings", bearer: adminKey}, "/calls/{callId}/recordings"},
		{call{method: http.MethodGet, path: "/calls/" + callID.String() + "/reviews", bearer: adminKey}, "/calls/{callId}/reviews"},
	} {
		got := f.do(tc.req)
		if got.status != http.StatusOK {
			t.Fatalf("GET %s status = %d (%s): %s", tc.path, got.status, got.code, got.body)
		}
		assertResponseMatchesContract(t, spec, http.MethodGet, tc.path, http.StatusOK, got.body)
	}
}
