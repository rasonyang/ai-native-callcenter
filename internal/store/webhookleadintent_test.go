// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
)

// A subscription narrowed by leadIntent (#1178) is decided by the lead a call
// ends up with, which for a judged call is the verdict's.

func (e *judgeEnv) leadHook(t *testing.T, leads ...campaign.LeadIntent) uuid.UUID {
	t.Helper()
	sub, err := e.st.Webhooks().Create(context.Background(), WebhookSubscriptionWrite{
		Name: "sales", URL: "https://crm.example.com/sales", IsEnabled: true, Filter: WebhookFilter{LeadIntent: leads},
	})
	if err != nil {
		t.Fatal(err)
	}
	return sub.SubscriptionID
}

// told is the lead of each delivery the subscription has for the call, by
// revision.
func (e *judgeEnv) told(t *testing.T, hook, callID uuid.UUID) []campaign.LeadIntent {
	t.Helper()
	list, err := e.st.Webhooks().Deliveries(context.Background(), hook, 100)
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(list, func(a, b WebhookDelivery) int { return int(a.Revision - b.Revision) })
	leads := []campaign.LeadIntent{}
	for _, d := range list {
		if d.CallID == callID {
			leads = append(leads, payloadOf(t, d).LeadIntent)
		}
	}
	return leads
}

func (e *judgeEnv) wantTold(t *testing.T, name string, hook, callID uuid.UUID, want ...campaign.LeadIntent) {
	t.Helper()
	if got := e.told(t, hook, callID); !slices.Equal(got, want) {
		t.Errorf("%s was queued %v, want %v", name, got, want)
	}
}

func (e *judgeEnv) verdict(t *testing.T, callID uuid.UUID, v campaign.LeadVerdict) {
	t.Helper()
	var cause campaign.LeadVerdictCause
	if v == campaign.VerdictNotJudged {
		cause = campaign.CauseTimedOut
	}
	if _, applied, err := e.judges.ApplyLeadVerdict(context.Background(), callID, v, "why", cause); err != nil || !applied {
		t.Fatalf("apply %s: applied %v, %v", v, applied, err)
	}
}

// claim takes every delivery that is due and returns those of the call, by
// subscription.
func (e *judgeEnv) claim(t *testing.T, callID uuid.UUID) map[uuid.UUID]WebhookDelivery {
	t.Helper()
	due, err := claimQueued(context.Background(), e.st.Webhooks())
	if err != nil {
		t.Fatal(err)
	}
	out := map[uuid.UUID]WebhookDelivery{}
	for _, d := range due {
		if d.CallID == callID {
			out[d.SubscriptionID] = d
		}
	}
	return out
}

// fuller writes a later CDR of a call judgeEnv.call made.
func (e *judgeEnv) fuller(t *testing.T, callID uuid.UUID) {
	t.Helper()
	start := ny(t, "2026-06-01 10:00")
	cdr := cdrOf(callID, "NORMAL_CLEARING", CDRStatusAnswered, true, start, start.Add(2*time.Minute))
	cdr.Legs = append(cdr.Legs, Leg{Kind: "BOT", Label: "bot", DurationSec: 115})
	if err := e.ledger.InsertCDR(context.Background(), cdr); err != nil {
		t.Fatal(err)
	}
}

func TestALeadFilterIsDecidedByTheVerdict(t *testing.T) {
	e := openJudgedByDuration(t, bothLeads, 30*time.Second)
	high, medium := e.leadHook(t, campaign.LeadHigh), e.leadHook(t, campaign.LeadMedium)
	cases := []struct {
		declared campaign.LeadIntent
		verdict  campaign.LeadVerdict
		final    campaign.LeadIntent
	}{
		{campaign.LeadHigh, campaign.VerdictConfirmed, campaign.LeadHigh},
		{campaign.LeadHigh, campaign.VerdictUndecided, campaign.LeadMedium},
		{campaign.LeadHigh, campaign.VerdictRefused, campaign.LeadNone},
		{campaign.LeadHigh, campaign.VerdictMachine, campaign.LeadNone},
		{campaign.LeadHigh, campaign.VerdictNoEvidence, campaign.LeadNone},
		{campaign.LeadHigh, campaign.VerdictNotJudged, campaign.LeadHigh},
		{campaign.LeadMedium, campaign.VerdictRefused, campaign.LeadNone},
		{"", campaign.VerdictConfirmed, campaign.LeadMedium},
		{"", campaign.VerdictRefused, ""},
	}
	_, contacts := e.campaign(t, "Filtered", "7", len(cases), nil)
	for i, k := range cases {
		t.Run(string(k.declared)+" judged "+string(k.verdict), func(t *testing.T) {
			a := e.call(t, contacts[i], k.declared, billed(60))
			if got := e.attempt(t, a.CallID); got.LeadVerdict != campaign.VerdictPending {
				t.Fatalf("the call is %q, want it judged", got.LeadVerdict)
			}
			e.verdict(t, a.CallID, k.verdict)

			for _, h := range []struct {
				hook uuid.UUID
				lead campaign.LeadIntent
			}{{high, campaign.LeadHigh}, {medium, campaign.LeadMedium}} {
				var want []campaign.LeadIntent
				if k.final == h.lead {
					want = append(want, h.lead)
				}
				e.wantTold(t, string(h.lead), h.hook, a.CallID, want...)
			}
			e.wantTold(t, "no filter", e.hook, a.CallID, k.final)
		})
	}
}

// With no verdict in time the declared lead stands, and the held delivery goes
// out as it was queued.
func TestALeadFilterAtTheDeadlineFollowsTheDeclaredLead(t *testing.T) {
	ctx := context.Background()
	e := openJudged(t, bothLeads)
	high, medium := e.leadHook(t, campaign.LeadHigh), e.leadHook(t, campaign.LeadMedium)
	_, contacts := e.campaign(t, "Late", "8", 1, nil)
	a := e.call(t, contacts[0], campaign.LeadHigh, nil)

	e.rewind(t, a.CallID, campaign.LeadJudgeHold+time.Second)
	if expired, err := e.judges.ExpireLeadJudgements(ctx, 10); err != nil || len(expired) != 1 {
		t.Fatalf("expired = %v, %v", expired, err)
	}
	e.wantTold(t, "HIGH", high, a.CallID, campaign.LeadHigh)
	e.wantTold(t, "MEDIUM", medium, a.CallID)
	sent, ok := e.claim(t, a.CallID)[high]
	if !ok {
		t.Fatal("the held delivery was not handed out at its bound")
	}
	if got := payloadOf(t, sent); got.LeadVerdict != campaign.VerdictNotJudged {
		t.Errorf("verdict = %s, want NOT_JUDGED", got.LeadVerdict)
	}
}

func TestALeadFilterWithTheJudgeOff(t *testing.T) {
	ctx := context.Background()
	e := openJudged(t, nil)
	high := e.leadHook(t, campaign.LeadHigh)
	both := e.leadHook(t, campaign.LeadHigh, campaign.LeadMedium)
	none := e.leadHook(t, campaign.LeadNone)
	_, contacts := e.campaign(t, "Off", "9", 4, nil)
	for i, k := range []struct {
		lead                       campaign.LeadIntent
		isHigh, isEither, isNoLead bool
	}{
		{campaign.LeadHigh, true, true, false},
		{campaign.LeadMedium, false, true, false},
		{campaign.LeadNone, false, false, true},
		{"", false, false, false}, // holds no lead, which is not NONE
	} {
		a := e.call(t, contacts[i], k.lead, nil)
		for _, h := range []struct {
			name string
			hook uuid.UUID
			want bool
		}{{"HIGH", high, k.isHigh}, {"HIGH and MEDIUM", both, k.isEither}, {"NONE", none, k.isNoLead}} {
			if got := len(e.told(t, h.hook, a.CallID)); (got == 1) != h.want || got > 1 {
				t.Errorf("a %q call: %s has %d deliveries, want one: %v", k.lead, h.name, got, h.want)
			}
		}
	}

	// A call of no campaign holds no lead.
	plain := uuid.Must(uuid.NewV7())
	start := ny(t, "2026-06-01 10:00")
	if err := e.ledger.InsertCDR(ctx, cdrOf(plain, "NORMAL_CLEARING", CDRStatusAnswered, true, start, start.Add(time.Minute))); err != nil {
		t.Fatal(err)
	}
	e.wantTold(t, "HIGH and MEDIUM", both, plain)
}

// A fuller CDR while the verdict is awaited keeps the one held delivery, and
// the verdict still decides it.
func TestAFullerCDRBeforeTheVerdictLeavesTheLeadFilterToTheVerdict(t *testing.T) {
	e := openJudged(t, bothLeads)
	high := e.leadHook(t, campaign.LeadHigh)
	_, contacts := e.campaign(t, "Fuller", "6", 2, nil)
	for i, k := range []struct {
		verdict campaign.LeadVerdict
		want    []campaign.LeadIntent
	}{
		{campaign.VerdictConfirmed, []campaign.LeadIntent{campaign.LeadHigh}},
		{campaign.VerdictRefused, nil},
	} {
		a := e.call(t, contacts[i], campaign.LeadHigh, nil)
		e.fuller(t, a.CallID)
		e.wantTold(t, "HIGH, held", high, a.CallID, campaign.LeadHigh)
		e.verdict(t, a.CallID, k.verdict)
		e.wantTold(t, "HIGH, "+string(k.verdict), high, a.CallID, k.want...)
	}
}

// A subscription already sent the call hears of every later revision, whatever
// its lead: nothing is dropped once a delivery was attempted (#1042).
func TestALeadFilterKeepsTheRevisionsOfACallAlreadySent(t *testing.T) {
	ctx := context.Background()
	e := openJudged(t, bothLeads)
	high := e.leadHook(t, campaign.LeadHigh)
	_, contacts := e.campaign(t, "Sent", "5", 1, nil)
	a := e.call(t, contacts[0], campaign.LeadHigh, nil)

	// The delivery goes out while the judgement is still in time.
	if _, err := e.st.Pool.Exec(ctx, `UPDATE webhook_deliveries SET next_attempt_at = now() WHERE call_id = $1`, a.CallID); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.claim(t, a.CallID)[high]; !ok {
		t.Fatal("the delivery was not handed out")
	}
	e.verdict(t, a.CallID, campaign.VerdictRefused)
	e.wantTold(t, "HIGH", high, a.CallID, campaign.LeadHigh, campaign.LeadNone)

	// The correction has not gone out yet: a fuller CDR replaces it and does
	// not drop it.
	e.fuller(t, a.CallID)
	e.wantTold(t, "HIGH after a fuller CDR", high, a.CallID, campaign.LeadHigh, campaign.LeadNone)
}

// A call the filter did not match when it was recorded is queued for the first
// time by its verdict, with every other key still applied.
func TestAVerdictThatRaisesALeadStillAppliesTheOtherKeys(t *testing.T) {
	ctx := context.Background()
	e := openJudgedByDuration(t, bothLeads, 30*time.Second)
	c, contacts := e.campaign(t, "Raised", "3", 1, nil)
	hookOn := func(campaignID uuid.UUID) uuid.UUID {
		t.Helper()
		sub, err := e.st.Webhooks().Create(ctx, WebhookSubscriptionWrite{
			Name: "sales", URL: "https://crm.example.com/sales", IsEnabled: true,
			Filter: WebhookFilter{CampaignID: []uuid.UUID{campaignID}, LeadIntent: []campaign.LeadIntent{campaign.LeadMedium}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return sub.SubscriptionID
	}
	onThis, onAnother := hookOn(c.ID), hookOn(uuid.Must(uuid.NewV7()))

	a := e.call(t, contacts[0], "", billed(60))
	e.wantTold(t, "this campaign, before the verdict", onThis, a.CallID)
	e.verdict(t, a.CallID, campaign.VerdictConfirmed)
	e.wantTold(t, "this campaign", onThis, a.CallID, campaign.LeadMedium)
	e.wantTold(t, "another campaign", onAnother, a.CallID)
}

// The application stops between the call and its verdict. The next one settles
// the judgement from the database, and the call is sent once or not at all.
func TestALeadFilterAcrossARestart(t *testing.T) {
	before := openJudged(t, bothLeads)
	high := before.leadHook(t, campaign.LeadHigh)
	_, contacts := before.campaign(t, "Restart", "4", 2, nil)
	confirmed := before.call(t, contacts[0], campaign.LeadHigh, nil)
	refused := before.call(t, contacts[1], campaign.LeadHigh, nil)

	st, err := Open(context.Background(), before.st.Pool.Config().ConnString(), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	env := *before.attemptEnv
	env.st, env.ledger, env.attempts = st, st.Ledger(), st.Attempts()
	e := &judgeEnv{attemptEnv: &env, judges: st.LeadJudgements(), hook: before.hook}

	e.verdict(t, confirmed.CallID, campaign.VerdictConfirmed)
	e.verdict(t, refused.CallID, campaign.VerdictRefused)
	e.wantTold(t, "HIGH", high, confirmed.CallID, campaign.LeadHigh)
	e.wantTold(t, "HIGH", high, refused.CallID)
	if sent := e.claim(t, confirmed.CallID); sent[high].AttemptCount != 1 {
		t.Errorf("the confirmed call was not handed out: %+v", sent)
	}
}
