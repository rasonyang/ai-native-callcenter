// SPDX-License-Identifier: Apache-2.0

package leadjudge

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/testdb"
	"github.com/rasonyang/ai-native-callcenter/internal/textllm"
)

// countingModel answers one fixed verdict and counts the requests it got.
type countingModel struct {
	requests atomic.Int64
}

func (m *countingModel) Complete(context.Context, textllm.Request) (string, error) {
	m.requests.Add(1)
	return `{"verdict":"CONFIRMED","reason":"The callee agreed."}`, nil
}

// Two judges on one database, one per instance: a judgement owed for a
// campaign sw1 owns is requested by sw1 only.
func TestAJudgementIsRequestedOnlyByTheInstanceThatOwnsTheCampaign(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.ScratchDSN(t, "leadjudgeowner"), 8)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	if err := st.Migrate(ctx, nil, nil); err != nil {
		t.Fatal(err)
	}
	st.LeadJudgeIntents = campaign.LeadJudgeIntents{campaign.LeadHigh}
	st.LeadJudgeMinDuration = 0
	st.InstanceID = "sw1"

	didID := uuid.Must(uuid.NewV7())
	if _, err := st.Pool.Exec(ctx, `INSERT INTO dids (id, number, language, allow_inbound, allow_outbound)
	      VALUES ($1, '95099', 'en', false, true)`, didID); err != nil {
		t.Fatal(err)
	}
	campaigns := st.Campaigns()
	c, err := campaigns.Create(ctx, campaign.Campaign{
		ID: uuid.Must(uuid.NewV7()), Name: "owned by sw1", DIDID: didID, TimeZone: "UTC",
		CallingWindow: campaign.CallingWindow{
			Days:   []string{"MON", "TUE", "WED", "THU", "FRI", "SAT", "SUN"},
			Ranges: []campaign.TimeRange{{Start: "00:00", End: "23:59"}},
		},
		MaxConcurrent: 1, RingTimeoutSec: 30, RetryPolicy: campaign.DefaultRetryPolicy(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := campaigns.ImportContacts(ctx, c.ID, []campaign.NewContact{{
		ID: uuid.Must(uuid.NewV7()), Number: "+8613800138000", NumberRaw: "+8613800138000",
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := campaigns.Start(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	contacts, _, err := campaigns.ListContacts(ctx, c.ID, campaign.ContactFilter{Limit: 10})
	if err != nil || len(contacts) != 1 {
		t.Fatalf("contacts = %v, %v", contacts, err)
	}
	start := time.Now().Add(-time.Minute)
	attempts := st.Attempts()
	att, err := attempts.Begin(ctx, contacts[0].ID, start)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := attempts.SetLead(ctx, att.CallID, campaign.LeadHigh, "wants a callback"); err != nil || !ok {
		t.Fatalf("set lead = %v, %v", ok, err)
	}
	ledger := st.Ledger()
	for i, line := range []store.TranscriptLine{
		{Speaker: store.SpeakerBot, Kind: store.TranscriptKindText, Content: map[string]any{"text": "Would you like the plan?"}},
		{Speaker: store.SpeakerCustomer, Kind: store.TranscriptKindText, Content: map[string]any{"text": "Yes, please sign me up."}},
	} {
		line.Seq, line.OccurredAt, line.Source = i+1, start.Add(time.Duration(i)*time.Second), store.TranscriptSourceModel
		if err := ledger.InsertTranscriptLine(ctx, att.CallID, line); err != nil {
			t.Fatal(err)
		}
	}
	if err := ledger.InsertCDR(ctx, store.CDR{
		CallID: att.CallID, StartedAt: start, AnsweredAt: start.Add(2 * time.Second),
		EndedAt: start.Add(time.Minute), CallType: "OUTBOUND", FromNumber: "95099",
		ToNumber: contacts[0].Number, DID: "95099", Status: store.CDRStatusAnswered,
		HangupCause: "NORMAL_CLEARING", BotSec: 55,
		Legs: []store.Leg{{Kind: "TRUNK", Label: "customer"}, {Kind: "BOT", Label: "bot", DurationSec: 55}},
	}); err != nil {
		t.Fatal(err)
	}
	j1 := st.LeadJudgements()
	if pending, err := j1.PendingLeadJudgements(ctx, 10); err != nil || len(pending) != 1 || pending[0].CallID != att.CallID {
		t.Fatalf("pending for sw1 before judging = %v, %v; want call %s", pending, err, att.CallID)
	}
	st.InstanceID = "sw2"
	j2 := st.LeadJudgements()
	if pending, err := j2.PendingLeadJudgements(ctx, 10); err != nil || len(pending) != 0 {
		t.Fatalf("pending for sw2 = %v, %v; want none", pending, err)
	}

	// The other instance scans first: with its own filter it finds nothing,
	// and with the owner filter gone it would request the judgement here.
	m2 := &countingModel{}
	s2 := newTestService(j2, m2)
	s2.sweep()
	s2.Wait()
	if got := m2.requests.Load(); got != 0 {
		t.Fatalf("sw2 made %d request(s) for sw1's campaign, want none", got)
	}

	m1 := &countingModel{}
	s1 := newTestService(j1, m1)
	s1.sweep()
	s1.Wait()
	s1.Stop()
	s2.Stop()
	if got := m1.requests.Load(); got != 1 {
		t.Errorf("sw1 made %d request(s), want 1", got)
	}
	if got := m2.requests.Load(); got != 0 {
		t.Errorf("sw2 made %d request(s), want none", got)
	}
	j, err := j1.LeadJudgement(ctx, att.CallID)
	if err != nil || j.Verdict != campaign.VerdictConfirmed {
		t.Errorf("judgement after the scan = %+v, %v; want CONFIRMED", j, err)
	}
}
