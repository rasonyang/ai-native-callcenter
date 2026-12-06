// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
)

// openJudgedByDuration opens a store that judges the listed leads and every
// call of at least minDuration (AICC_LEAD_JUDGE_MIN_DURATION).
func openJudgedByDuration(t *testing.T, intents campaign.LeadJudgeIntents, minDuration time.Duration) *judgeEnv {
	t.Helper()
	e := openAttempts(t)
	e.st.LeadJudgeIntents, e.st.LeadJudgeMinDuration = intents, minDuration
	e.ledger, e.attempts = e.st.Ledger(), e.st.Attempts()
	sub, err := e.st.Webhooks().Create(context.Background(), WebhookSubscriptionWrite{
		Name: "crm", URL: "https://crm.example.com/hook", IsEnabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &judgeEnv{attemptEnv: e, judges: e.st.LeadJudgements(), hook: sub.SubscriptionID}
}

// billed sets the CDR's billed seconds, answer to end.
func billed(sec int) func(*CDR) { return func(c *CDR) { c.BillSec = sec } }

// A bot-only campaign call is owed a judgement when its declared lead is
// listed or it lasted long enough, whatever it declared, and never twice.
func TestALongCallIsOwedAJudgementWhateverItDeclared(t *testing.T) {
	e := openJudgedByDuration(t, highOnly, 20*time.Second)
	_, contacts := e.campaign(t, "Long", "20", 10, nil)

	for i, c := range []struct {
		name     string
		lead     campaign.LeadIntent
		sec      int
		isOwed   bool
		declared campaign.LeadIntent
	}{
		{"no lead, 25 s", "", 25, true, campaign.LeadNone},
		{"no lead, exactly 20 s", "", 20, true, campaign.LeadNone},
		{"no lead, 19 s", "", 19, false, ""},
		{"NONE, 30 s", campaign.LeadNone, 30, true, campaign.LeadNone},
		{"LOW, 30 s", campaign.LeadLow, 30, true, campaign.LeadLow},
		{"HIGH, 5 s: its lead is listed", campaign.LeadHigh, 5, true, campaign.LeadHigh},
		{"MEDIUM, 5 s: not listed, too short", campaign.LeadMedium, 5, false, ""},
		{"MEDIUM, 30 s: not listed, long", campaign.LeadMedium, 30, true, campaign.LeadMedium},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := e.call(t, contacts[i], c.lead, billed(c.sec))
			got := e.attempt(t, a.CallID)
			if (got.LeadVerdict == campaign.VerdictPending) != c.isOwed || got.DeclaredLeadIntent != c.declared {
				t.Errorf("attempt = %q declared %q, want owed %v declared %q", got.LeadVerdict, got.DeclaredLeadIntent, c.isOwed, c.declared)
			}
			// The attempt keeps the lead the flow recorded, none included.
			if got.LeadIntent != c.lead {
				t.Errorf("lead = %q, want %q kept", got.LeadIntent, c.lead)
			}
			f := e.lastFinished(t, a.CallID)
			if f.IsLeadJudgementOwed != c.isOwed || f.DeclaredLeadIntent != c.declared {
				t.Errorf("finish: owed %v declared %q, want %v %q", f.IsLeadJudgementOwed, f.DeclaredLeadIntent, c.isOwed, c.declared)
			}
			d := e.delivery(t, a.CallID)
			if c.isOwed != isAbout(d.dueIn, campaign.LeadJudgeHold) {
				t.Errorf("delivery due in %s, owed %v: the hold applies to every judged call", d.dueIn, c.isOwed)
			}
		})
	}
	t.Run("a call handed to an agent is never judged, however long", func(t *testing.T) {
		a := e.call(t, contacts[8], "", func(c *CDR) {
			billed(120)(c)
			agent := uuid.Must(uuid.NewV7())
			c.QueueID, c.AgentIDs, c.PrimaryAgentID, c.TalkSec = &e.queueID, []uuid.UUID{agent}, &agent, 60
			c.Legs = append(c.Legs, Leg{Kind: "QUEUE", Label: "follow-up"}, Leg{Kind: "AGENT", Label: "wei"})
		})
		if got := e.attempt(t, a.CallID); got.LeadVerdict != "" || got.DeclaredLeadIntent != "" {
			t.Errorf("attempt = %q declared %q", got.LeadVerdict, got.DeclaredLeadIntent)
		}
	})
	t.Run("the rule off judges only the listed leads", func(t *testing.T) {
		e.st.LeadJudgeMinDuration = 0
		e.ledger, e.attempts = e.st.Ledger(), e.st.Attempts()
		a := e.call(t, contacts[9], "", billed(300))
		if got := e.attempt(t, a.CallID); got.LeadVerdict != "" {
			t.Errorf("a long call with no lead was judged with the rule off: %q", got.LeadVerdict)
		}
	})
}

// A call that matches both triggers is one judgement: owed once at its first
// CDR, and a later CDR for the same call owes nothing more and moves nothing.
func TestACallMatchingBothRulesIsOwedExactlyOnce(t *testing.T) {
	ctx := context.Background()
	e := openJudgedByDuration(t, highOnly, 20*time.Second)
	_, contacts := e.campaign(t, "Both", "21", 1, nil)

	a := e.call(t, contacts[0], campaign.LeadHigh, billed(40))
	if f := e.lastFinished(t, a.CallID); !f.IsLeadJudgementOwed || f.DeclaredLeadIntent != campaign.LeadHigh {
		t.Fatalf("first CDR: %+v, want the judgement owed once", f)
	}
	var n int
	count := func() {
		t.Helper()
		if err := e.st.Pool.QueryRow(ctx, `SELECT count(*) FROM campaign_attempts WHERE call_id = $1
			AND lead_verdict = 'PENDING' AND declared_lead_intent = 'HIGH'`, a.CallID).Scan(&n); err != nil || n != 1 {
			t.Fatalf("%d pending judgements for the call, want 1 (%v)", n, err)
		}
	}
	count()
	pending, err := e.judges.PendingLeadJudgements(ctx, 10)
	if err != nil || len(pending) != 1 || pending[0].CallID != a.CallID || !pending[0].IsDeclaredLead() {
		t.Fatalf("pending = %+v, %v, want the call once", pending, err)
	}
	var deadline time.Time
	if err := e.st.Pool.QueryRow(ctx, `SELECT lead_judge_deadline_at FROM campaign_attempts WHERE call_id = $1`, a.CallID).Scan(&deadline); err != nil {
		t.Fatal(err)
	}

	// A fuller CDR, still long, still listed.
	start := ny(t, "2026-06-01 10:00")
	cdr := cdrOf(a.CallID, "NORMAL_CLEARING", CDRStatusAnswered, true, start, start.Add(2*time.Minute))
	cdr.BillSec = 110
	cdr.Legs = append(cdr.Legs, Leg{Kind: "BOT", Label: "bot", DurationSec: 115})
	if err := e.ledger.InsertCDR(ctx, cdr); err != nil {
		t.Fatal(err)
	}
	count()
	var again time.Time
	if err := e.st.Pool.QueryRow(ctx, `SELECT lead_judge_deadline_at FROM campaign_attempts WHERE call_id = $1`, a.CallID).Scan(&again); err != nil || !again.Equal(deadline) {
		t.Errorf("the deadline moved from %s to %s (%v)", deadline, again, err)
	}
	select {
	case f := <-e.finished:
		if f.IsLeadJudgementOwed {
			t.Error("the fuller CDR said a judgement is owed again")
		}
	default:
	}

	// Settled, a later CDR owes nothing either.
	if _, applied, err := e.judges.ApplyLeadVerdict(ctx, a.CallID, campaign.VerdictConfirmed, "ok", ""); err != nil || !applied {
		t.Fatalf("apply: %v %v", applied, err)
	}
	cdr.BillSec = 115
	if err := e.ledger.InsertCDR(ctx, cdr); err != nil {
		t.Fatal(err)
	}
	if got := e.attempt(t, a.CallID); got.LeadVerdict != campaign.VerdictConfirmed {
		t.Errorf("after a later CDR: %q, want CONFIRMED kept", got.LeadVerdict)
	}
}

// What a verdict does to a call that declared no HIGH or MEDIUM lead: CONFIRMED
// makes it MEDIUM, every other verdict leaves it as declared (and, for a call
// that declared none, with no lead at all); no callback is filed; the
// attempt's outcome and its contact's redial state do not move.
func TestAVerdictOnACallThatDeclaredNoLead(t *testing.T) {
	ctx := context.Background()
	e := openJudgedByDuration(t, highOnly, 20*time.Second)
	c, contacts := e.campaign(t, "NoLead", "22", 8, redialMachines)

	for i, k := range []struct {
		name     string
		declared campaign.LeadIntent // what the flow recorded
		verdict  campaign.LeadVerdict
		cause    campaign.LeadVerdictCause
		lead     campaign.LeadIntent // the attempt's lead after the verdict
		contact  campaign.LeadIntent
	}{
		{"CONFIRMED on none", "", campaign.VerdictConfirmed, "", campaign.LeadMedium, campaign.LeadMedium},
		{"CONFIRMED on LOW", campaign.LeadLow, campaign.VerdictConfirmed, "", campaign.LeadMedium, campaign.LeadMedium},
		{"UNDECIDED on none", "", campaign.VerdictUndecided, "", "", ""},
		{"REFUSED on none", "", campaign.VerdictRefused, "", "", ""},
		{"MACHINE on none", "", campaign.VerdictMachine, "", "", ""},
		{"NO_EVIDENCE on none", "", campaign.VerdictNoEvidence, "", "", ""},
		{"NOT_JUDGED on none", "", campaign.VerdictNotJudged, campaign.CauseRateLimited, "", ""},
		{"REFUSED on LOW", campaign.LeadLow, campaign.VerdictRefused, "", campaign.LeadLow, campaign.LeadLow},
	} {
		t.Run(k.name, func(t *testing.T) {
			a := e.call(t, contacts[i], k.declared, billed(45))
			before := e.attempt(t, a.CallID)
			ctBefore := e.contact(t, c, contacts[i].ID)
			lead, applied, err := e.judges.ApplyLeadVerdict(ctx, a.CallID, k.verdict, "reason", k.cause)
			wantReturned := k.lead
			if wantReturned == "" {
				wantReturned = campaign.LeadNone
			}
			if err != nil || !applied {
				t.Fatalf("apply = %s %v %v", lead, applied, err)
			}
			// The lead the verdict leaves, as the API says it (NONE for a call
			// that holds no lead).
			if lead != wantReturned && !(k.declared == "" && lead == campaign.LeadNone) {
				t.Errorf("returned lead = %s, want %s", lead, wantReturned)
			}
			got := e.attempt(t, a.CallID)
			wantDeclared := k.declared
			if wantDeclared == "" {
				wantDeclared = campaign.LeadNone
			}
			if got.LeadVerdict != k.verdict || got.LeadIntent != k.lead || got.DeclaredLeadIntent != wantDeclared ||
				got.LeadVerdictCause != k.cause {
				t.Errorf("attempt = %s lead %q declared %q cause %q", got.LeadVerdict, got.LeadIntent, got.DeclaredLeadIntent, got.LeadVerdictCause)
			}
			if got.Outcome != before.Outcome || got.Outcome != campaign.OutcomeAnswered {
				t.Errorf("outcome %s -> %s, want ANSWERED kept", before.Outcome, got.Outcome)
			}
			ct := e.contact(t, c, contacts[i].ID)
			if ct.LeadIntent != k.contact || ct.Status != ctBefore.Status || ct.Attempts != ctBefore.Attempts ||
				ct.LastOutcome != ctBefore.LastOutcome {
				t.Errorf("contact = lead %q %s/%d/%s, was %s/%d/%s, want lead %q", ct.LeadIntent, ct.Status, ct.Attempts, ct.LastOutcome,
					ctBefore.Status, ctBefore.Attempts, ctBefore.LastOutcome, k.contact)
			}
			if n := e.callbacks(t, a.CallID); n != 0 {
				t.Errorf("%d callbacks: the judge never creates a HIGH lead", n)
			}
			d := e.delivery(t, a.CallID)
			if d.dueIn > time.Second || d.verdict != k.verdict || d.lead != k.lead || d.declared != wantDeclared || d.cause != k.cause {
				t.Errorf("delivery due in %s: %s lead %q declared %q cause %q", d.dueIn, d.verdict, d.lead, d.declared, d.cause)
			}
			cdr, err := e.ledger.GetCDR(ctx, a.CallID)
			if err != nil || cdr.LeadVerdict != k.verdict || cdr.LeadIntent != k.lead || cdr.DeclaredLeadIntent != wantDeclared ||
				cdr.LeadVerdictCause != k.cause {
				t.Errorf("GET CDR = %s lead %q declared %q cause %q, %v", cdr.LeadVerdict, cdr.LeadIntent, cdr.DeclaredLeadIntent, cdr.LeadVerdictCause, err)
			}
		})
	}
}

// A call that declared none and whose deadline passes stays without a lead and
// says why it was not judged.
func TestAnExpiredJudgementOfACallWithNoLeadStaysWithoutOne(t *testing.T) {
	ctx := context.Background()
	e := openJudgedByDuration(t, highOnly, 20*time.Second)
	c, contacts := e.campaign(t, "Expire", "23", 1, nil)
	a := e.call(t, contacts[0], "", billed(50))
	e.rewind(t, a.CallID, campaign.LeadJudgeHold+time.Second)
	if expired, err := e.judges.ExpireLeadJudgements(ctx, 10); err != nil || len(expired) != 1 {
		t.Fatalf("expired = %v, %v", expired, err)
	}
	got := e.attempt(t, a.CallID)
	if got.LeadVerdict != campaign.VerdictNotJudged || got.LeadIntent != "" || got.DeclaredLeadIntent != campaign.LeadNone ||
		got.LeadVerdictCause != campaign.CauseDeadlinePassed {
		t.Errorf("attempt = %s lead %q declared %q cause %q", got.LeadVerdict, got.LeadIntent, got.DeclaredLeadIntent, got.LeadVerdictCause)
	}
	if ct := e.contact(t, c, contacts[0].ID); ct.LeadIntent != "" {
		t.Errorf("contact lead = %q, want none", ct.LeadIntent)
	}
	if d := e.delivery(t, a.CallID); d.verdict != campaign.VerdictNotJudged || d.cause != campaign.CauseDeadlinePassed || d.lead != "" {
		t.Errorf("held delivery = %s cause %q lead %q", d.verdict, d.cause, d.lead)
	}
	cdr, err := e.ledger.GetCDR(ctx, a.CallID)
	if err != nil || cdr.LeadVerdict != campaign.VerdictNotJudged || cdr.LeadVerdictCause != campaign.CauseDeadlinePassed {
		t.Errorf("GET CDR = %s cause %q, %v", cdr.LeadVerdict, cdr.LeadVerdictCause, err)
	}
}

// A call marked as answered by a machine whose flow declared no lead stays
// MACHINE_ANSWERED after the judge reads it: a declared NONE is not interest.
func TestADeclaredNoneDoesNotMakeAMachineCallAnswered(t *testing.T) {
	ctx := context.Background()
	e := openJudgedByDuration(t, highOnly, 20*time.Second)
	_, contacts := e.campaign(t, "Machine", "24", 1, redialMachines)
	a := e.call(t, contacts[0], "", func(c *CDR) {
		billed(40)(c)
		c.UserData = map[string]any{CDRUserDataMachineKind: "VOICEMAIL"}
	})
	if got := e.attempt(t, a.CallID); got.Outcome != campaign.OutcomeMachineAnswered || got.LeadVerdict != campaign.VerdictPending {
		t.Fatalf("attempt = %s %q, want MACHINE_ANSWERED judged", got.Outcome, got.LeadVerdict)
	}
	if _, applied, err := e.judges.ApplyLeadVerdict(ctx, a.CallID, campaign.VerdictMachine, "voicemail", ""); err != nil || !applied {
		t.Fatalf("apply: %v %v", applied, err)
	}
	start := ny(t, "2026-06-01 10:00")
	if err := e.ledger.InsertCDR(ctx, markedCDR(a.CallID, "VOICEMAIL", start, start.Add(2*time.Minute))); err != nil {
		t.Fatal(err)
	}
	if got := e.attempt(t, a.CallID); got.Outcome != campaign.OutcomeMachineAnswered {
		t.Errorf("revised outcome = %s, want MACHINE_ANSWERED", got.Outcome)
	}
}

// Calls judged for a declared HIGH or MEDIUM lead are listed before calls
// judged only for their duration, each by deadline.
func TestPendingJudgementsListDeclaredLeadsFirst(t *testing.T) {
	ctx := context.Background()
	e := openJudgedByDuration(t, highOnly, 20*time.Second)
	_, contacts := e.campaign(t, "Order", "25", 4, nil)
	longA := e.call(t, contacts[0], "", billed(30))
	high := e.call(t, contacts[1], campaign.LeadHigh, billed(30))
	longB := e.call(t, contacts[2], campaign.LeadLow, billed(30))
	medium := e.call(t, contacts[3], campaign.LeadMedium, billed(30))
	// Make the deadlines run oldest first in the order the calls were made, so
	// the duration-only call longA is the soonest of all.
	for i, a := range []campaign.Attempt{longA, high, longB, medium} {
		if _, err := e.st.Pool.Exec(ctx, `UPDATE campaign_attempts SET lead_judge_deadline_at = now() + make_interval(secs => $2)
			WHERE call_id = $1`, a.CallID, 10+i); err != nil {
			t.Fatal(err)
		}
	}
	pending, err := e.judges.PendingLeadJudgements(ctx, 10)
	if err != nil || len(pending) != 4 {
		t.Fatalf("pending = %+v, %v", pending, err)
	}
	var got []uuid.UUID
	for _, p := range pending {
		got = append(got, p.CallID)
	}
	want := []uuid.UUID{high.CallID, medium.CallID, longA.CallID, longB.CallID}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("order = %v, want declared HIGH, MEDIUM then the duration-only calls", got)
		}
	}
	if !pending[0].IsDeclaredLead() || !pending[1].IsDeclaredLead() || pending[2].IsDeclaredLead() || pending[3].IsDeclaredLead() {
		t.Errorf("classes = %+v", pending)
	}
	if pending[2].DeclaredLeadIntent != campaign.LeadNone || pending[3].DeclaredLeadIntent != campaign.LeadLow {
		t.Errorf("declared leads of the duration-only calls: %q %q", pending[2].DeclaredLeadIntent, pending[3].DeclaredLeadIntent)
	}
}
