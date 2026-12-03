// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
)

// redialMachines asks for the redial of a machine-answered call on top of the
// default policy.
func redialMachines(c *campaign.Campaign) {
	c.RetryPolicy.RetryOutcomes = append(c.RetryPolicy.RetryOutcomes, campaign.OutcomeMachineAnswered)
}

// machineCall runs one answered campaign call that a bot served: the lead it
// records (none when empty), then its CDR, marked with kind (unmarked when
// empty), ending at end.
func (e *attemptEnv) machineCall(t *testing.T, ct campaign.Contact, lead campaign.LeadIntent, kind string, start, end time.Time) campaign.Attempt {
	t.Helper()
	ctx := context.Background()
	a := e.begin(t, ct, start)
	if lead != "" {
		if ok, err := e.attempts.SetLead(ctx, a.CallID, lead, "synthetic notes"); err != nil || !ok {
			t.Fatalf("set lead: %v %v", ok, err)
		}
	}
	if err := e.ledger.InsertCDR(ctx, markedCDR(a.CallID, kind, start, end)); err != nil {
		t.Fatal(err)
	}
	return a
}

// markedCDR is an answered campaign call's record with a BOT leg, carrying the
// bot's machine mark when kind is not empty.
func markedCDR(callID uuid.UUID, kind string, start, end time.Time) CDR {
	cdr := cdrOf(callID, "NORMAL_CLEARING", CDRStatusAnswered, true, start, end)
	cdr.Legs = append(cdr.Legs, Leg{Kind: "BOT", Label: "bot", DurationSec: int(end.Sub(start).Seconds()) - 5})
	cdr.UserData = map[string]any{"name": "synthetic"}
	if kind != "" {
		cdr.UserData[CDRUserDataMachineKind] = kind
	}
	return cdr
}

// A call the bot marked is MACHINE_ANSWERED, through the database, whatever the
// kind. A campaign that has not asked for the redial leaves the contact DONE,
// as before; one that has keeps it ACTIVE, one of maxAttempts spent, due 2 h
// after the call, a LOW lead included and kept on the contact.
func TestAMarkedCallIsMachineAnsweredAndItsRedialIsTheCampaignsChoice(t *testing.T) {
	ctx := context.Background()
	e := openAttempts(t)
	start := ny(t, "2026-06-01 10:00")
	end := start.Add(40 * time.Second)

	off, offContacts := e.campaign(t, "no redial", "81", 1, nil)
	a := e.machineCall(t, offContacts[0], "", "VOICEMAIL", start, end)
	got, err := e.attempts.Get(ctx, a.CallID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome != campaign.OutcomeMachineAnswered || !got.IsTouched || got.State != campaign.AttemptFinished {
		t.Errorf("attempt = %+v, want a touched, finished MACHINE_ANSWERED", got)
	}
	ct := e.contact(t, off, offContacts[0].ID)
	if ct.Status != campaign.ContactDone || ct.Attempts != 1 || ct.SystemFailures != 0 || ct.NextAttemptAt != nil ||
		ct.LastOutcome != campaign.OutcomeMachineAnswered {
		t.Errorf("without the redial: contact = %+v, want DONE, 1 attempt, no next attempt, last outcome MACHINE_ANSWERED", ct)
	}

	on, onContacts := e.campaign(t, "redial", "82", 4, redialMachines)
	for i, tt := range []struct {
		kind string
		lead campaign.LeadIntent
	}{
		{"CALL_ASSISTANT", ""},
		{"CARRIER_ANNOUNCEMENT", campaign.LeadLow},
		{"VOICEMAIL", campaign.LeadNone},
		{"CUSTOMER_PLAYING_ASSISTANT", ""},
	} {
		a := e.machineCall(t, onContacts[i], tt.lead, tt.kind, start, end)
		if got, _ := e.attempts.Get(ctx, a.CallID); got.Outcome != campaign.OutcomeMachineAnswered || got.LeadIntent != tt.lead {
			t.Errorf("%s with lead %q: attempt = %+v, want MACHINE_ANSWERED with the lead as written", tt.kind, tt.lead, got)
		}
		ct := e.contact(t, on, onContacts[i].ID)
		want := end.Add(2 * time.Hour)
		if ct.Status != campaign.ContactActive || ct.Attempts != 1 || ct.LastOutcome != campaign.OutcomeMachineAnswered ||
			ct.NextAttemptAt == nil || !ct.NextAttemptAt.Equal(want) || ct.LeadIntent != tt.lead {
			t.Errorf("%s with lead %q: contact = %+v, want ACTIVE with 1 attempt, due at %v, lead kept", tt.kind, tt.lead, ct, want)
		}
	}
}

// A call the in-call rule recognised as a call assistant playing the customer
// (#743) is marked CUSTOMER_PLAYING_ASSISTANT, and the rule withdrew the
// MEDIUM lead the call had stored before its record was written: the attempt's
// lead set to NONE with no notes, as callActions.withdrawInterest writes it.
// The attempt is MACHINE_ANSWERED, not kept ANSWERED by an interest it no
// longer holds; no callback is filed, and its contact is DONE, or redialled
// when the campaign asks for it.
func TestARecognisedAssistantWhoseLeadWasWithdrawnIsMachineAnswered(t *testing.T) {
	ctx := context.Background()
	e := openAttempts(t)
	start := ny(t, "2026-06-01 10:00")
	end := start.Add(70 * time.Second)
	for _, tt := range []struct {
		name, prefix string
		edit         func(*campaign.Campaign)
		wantStatus   campaign.ContactStatus
	}{
		{"no redial", "89", nil, campaign.ContactDone},
		{"redial", "90", redialMachines, campaign.ContactActive},
	} {
		c, contacts := e.campaign(t, tt.name, tt.prefix, 1, tt.edit)
		a := e.begin(t, contacts[0], start)
		for _, lead := range []struct {
			intent campaign.LeadIntent
			notes  string
		}{{campaign.LeadMedium, "synthetic notes"}, {campaign.LeadNone, ""}} {
			if ok, err := e.attempts.SetLead(ctx, a.CallID, lead.intent, lead.notes); err != nil || !ok {
				t.Fatalf("%s: set lead %s: %v %v", tt.name, lead.intent, ok, err)
			}
		}
		if err := e.ledger.InsertCDR(ctx, markedCDR(a.CallID, "CUSTOMER_PLAYING_ASSISTANT", start, end)); err != nil {
			t.Fatal(err)
		}
		got, err := e.attempts.Get(ctx, a.CallID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Outcome != campaign.OutcomeMachineAnswered || got.LeadIntent != campaign.LeadNone || got.State != campaign.AttemptFinished {
			t.Errorf("%s: attempt = %+v, want a finished MACHINE_ANSWERED with lead NONE", tt.name, got)
		}
		ct := e.contact(t, c, contacts[0].ID)
		if ct.Status != tt.wantStatus || ct.LastOutcome != campaign.OutcomeMachineAnswered || ct.LeadIntent != campaign.LeadNone || ct.Attempts != 1 {
			t.Errorf("%s: contact = %+v, want %s, last outcome MACHINE_ANSWERED, lead NONE, 1 attempt", tt.name, ct, tt.wantStatus)
		}
		if (ct.NextAttemptAt != nil) != (tt.wantStatus == campaign.ContactActive) {
			t.Errorf("%s: next attempt %v, want one only with the redial", tt.name, ct.NextAttemptAt)
		}
		if n := e.callbacksOf(t, a.CallID); n != 0 {
			t.Errorf("%s: %d callbacks, want none", tt.name, n)
		}
	}
}

// A CDR already in the ledger, read back from jsonb, carries the mark too.
func TestAMarkReadBackFromTheLedgerIsMachineAnswered(t *testing.T) {
	ctx := context.Background()
	e := openAttempts(t)
	c, contacts := e.campaign(t, "ledger", "83", 1, redialMachines)
	start := ny(t, "2026-06-01 10:00")
	a := e.begin(t, contacts[0], start)
	if _, err := e.st.Pool.Exec(ctx, `INSERT INTO cdrs (call_id, started_at, answered_at, ended_at, call_type, from_number,
		    to_number, status, hangup_cause, bot_sec, user_data)
		VALUES ($1, $2, $3, $4, 'OUTBOUND', '95099', '+8613000000083', 'ANSWERED', 'NORMAL_CLEARING', 30, $5::jsonb)`,
		a.CallID, start, start.Add(5*time.Second), start.Add(35*time.Second), `{"botMachineKind": "CARRIER_ANNOUNCEMENT"}`); err != nil {
		t.Fatal(err)
	}
	if found, err := e.attempts.FinishFromLedger(ctx, a.CallID); err != nil || !found {
		t.Fatalf("FinishFromLedger = %v, %v", found, err)
	}
	if got, _ := e.attempts.Get(ctx, a.CallID); got.Outcome != campaign.OutcomeMachineAnswered {
		t.Errorf("finished from the ledger = %+v, want MACHINE_ANSWERED", got)
	}
	if ct := e.contact(t, c, contacts[0].ID); ct.Status != campaign.ContactActive || ct.NextAttemptAt == nil {
		t.Errorf("contact = %+v, want ACTIVE with a redial", ct)
	}
}

// A marked attempt that holds a HIGH or MEDIUM lead is a customer who showed
// interest: it stays ANSWERED and its contact is DONE, even on a campaign that
// redials machines, and a HIGH lead files its callback as ever.
func TestAMarkedAttemptHoldingAnInterestLeadStaysAnswered(t *testing.T) {
	ctx := context.Background()
	e := openAttempts(t)
	c, contacts := e.campaign(t, "interest", "84", 2, redialMachines)
	start := ny(t, "2026-06-01 10:00")
	end := start.Add(time.Minute)
	for i, lead := range []campaign.LeadIntent{campaign.LeadMedium, campaign.LeadHigh} {
		a := e.machineCall(t, contacts[i], lead, "CALL_ASSISTANT", start, end)
		got, _ := e.attempts.Get(ctx, a.CallID)
		if got.Outcome != campaign.OutcomeAnswered || got.LeadIntent != lead {
			t.Errorf("lead %s: attempt = %+v, want ANSWERED with the lead kept", lead, got)
		}
		ct := e.contact(t, c, contacts[i].ID)
		if ct.Status != campaign.ContactDone || ct.NextAttemptAt != nil || ct.LastOutcome != campaign.OutcomeAnswered ||
			ct.LeadIntent != lead || ct.Attempts != 1 {
			t.Errorf("lead %s: contact = %+v, want DONE, no next attempt, last outcome ANSWERED, the lead kept", lead, ct)
		}
		wantCallbacks := 0
		if lead == campaign.LeadHigh {
			wantCallbacks = 1
		}
		if n := e.callbacksOf(t, a.CallID); n != wantCallbacks {
			t.Errorf("lead %s: %d callbacks, want %d", lead, n, wantCallbacks)
		}
	}
}

// A CDR with no mark is classified as before: ANSWERED, the contact DONE, on a
// campaign that redials machines too. A mark that is not a string is no mark.
func TestACDRWithNoMarkClassifiesAsBefore(t *testing.T) {
	ctx := context.Background()
	e := openAttempts(t)
	c, contacts := e.campaign(t, "unmarked", "85", 3, redialMachines)
	start := ny(t, "2026-06-01 10:00")
	end := start.Add(time.Minute)
	for i, edit := range []func(*CDR){
		nil,
		func(cdr *CDR) { cdr.UserData = map[string]any{"botReason": "FLOW_INSTRUCTED"} },
		func(cdr *CDR) { cdr.UserData = map[string]any{CDRUserDataMachineKind: 7} },
	} {
		a := e.begin(t, contacts[i], start)
		cdr := markedCDR(a.CallID, "", start, end)
		if edit != nil {
			edit(&cdr)
		}
		if err := e.ledger.InsertCDR(ctx, cdr); err != nil {
			t.Fatal(err)
		}
		if got, _ := e.attempts.Get(ctx, a.CallID); got.Outcome != campaign.OutcomeAnswered {
			t.Errorf("record %d: attempt = %+v, want ANSWERED", i, got)
		}
		if ct := e.contact(t, c, contacts[i].ID); ct.Status != campaign.ContactDone || ct.NextAttemptAt != nil {
			t.Errorf("record %d: contact = %+v, want DONE and no next attempt", i, ct)
		}
	}
}

// The last allowed attempt: with the redial on and maxAttempts spent the
// contact is EXHAUSTED, as after a NO_ANSWER.
func TestAMarkedCallOnTheLastAllowedAttemptExhaustsTheContact(t *testing.T) {
	e := openAttempts(t)
	c, contacts := e.campaign(t, "last", "86", 1, func(c *campaign.Campaign) {
		redialMachines(c)
		c.RetryPolicy.MaxAttempts = 2
	})
	start := ny(t, "2026-06-01 10:00")
	e.machineCall(t, contacts[0], "", "VOICEMAIL", start, start.Add(30*time.Second))
	ct := e.contact(t, c, contacts[0].ID)
	if ct.Status != campaign.ContactActive || ct.NextAttemptAt == nil {
		t.Fatalf("first attempt: contact = %+v, want ACTIVE", ct)
	}
	// The redial, placed at its time.
	second := *ct.NextAttemptAt
	e.machineCall(t, ct, "", "VOICEMAIL", second, second.Add(30*time.Second))
	ct = e.contact(t, c, contacts[0].ID)
	if ct.Status != campaign.ContactExhausted || ct.Attempts != 2 || ct.NextAttemptAt != nil || ct.LastOutcome != campaign.OutcomeMachineAnswered {
		t.Errorf("last attempt: contact = %+v, want EXHAUSTED with 2 attempts and no next attempt", ct)
	}
}

// A verdict that lowers a marked call's HIGH lead after the call settled does
// not reopen its contact: the flow's declared interest keeps the attempt
// ANSWERED when a fuller record revises it later.
func TestAVerdictAfterTheMarkDoesNotReopenTheContact(t *testing.T) {
	ctx := context.Background()
	e := openJudged(t, bothLeads)
	c, contacts := e.campaign(t, "judged", "87", 1, redialMachines)
	start := ny(t, "2026-06-01 10:00")
	a := e.call(t, contacts[0], campaign.LeadHigh, func(cdr *CDR) {
		cdr.UserData = map[string]any{CDRUserDataMachineKind: "CALL_ASSISTANT"}
	})
	if got := e.attempt(t, a.CallID); got.Outcome != campaign.OutcomeAnswered || got.LeadVerdict != campaign.VerdictPending {
		t.Fatalf("attempt = %+v, want ANSWERED with its judgement owed", got)
	}
	lead, applied, err := e.judges.ApplyLeadVerdict(ctx, a.CallID, campaign.VerdictMachine, "a call assistant", "")
	if err != nil || !applied {
		t.Fatalf("ApplyLeadVerdict = %v %v %v", lead, applied, err)
	}
	if lead == campaign.LeadHigh || lead == campaign.LeadMedium {
		t.Fatalf("the verdict left %s; the test needs one that lowers the lead", lead)
	}
	// A fuller record of the same call, ending later, revises the attempt.
	revised := markedCDR(a.CallID, "CALL_ASSISTANT", start, start.Add(2*time.Minute))
	if err := e.ledger.InsertCDR(ctx, revised); err != nil {
		t.Fatal(err)
	}
	if got := e.attempt(t, a.CallID); got.Outcome != campaign.OutcomeAnswered || got.LeadIntent != lead {
		t.Errorf("revised attempt = %+v, want ANSWERED with the verdict's lead %s", got, lead)
	}
	if ct := e.contact(t, c, contacts[0].ID); ct.Status != campaign.ContactDone || ct.NextAttemptAt != nil || ct.Attempts != 1 {
		t.Errorf("contact = %+v, want DONE with no next attempt, counted once", ct)
	}
}

// A machine-answered attempt is a dial of the number for the daily dial cap
// and a touch for the frequency limit, as an answered one is.
func TestAMachineAnsweredAttemptIsADialForTheCap(t *testing.T) {
	ctx := context.Background()
	e := openAttempts(t)
	st := e.st
	a, cts := e.campaign(t, "cap", "88", 1, redialMachines)
	rawAttempt(t, st, a, cts[0], campaign.OutcomeMachineAnswered, ny(t, "2026-06-01 09:00"))
	rawAttempt(t, st, a, cts[0], campaign.OutcomeMachineAnswered, ny(t, "2026-06-01 11:00"))
	got, err := st.Dialer().DialsToday(ctx, []string{cts[0].Number}, []time.Time{ny(t, "2026-06-01 00:00")}, ny(t, "2026-06-01 15:00"))
	if err != nil {
		t.Fatal(err)
	}
	if want := []int{2}; !equalInts(got, want) {
		t.Errorf("dials today = %v, want %v", got, want)
	}
	var touched int
	if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM campaign_attempts WHERE campaign_contact_id = $1 AND is_touched`,
		cts[0].ID).Scan(&touched); err != nil {
		t.Fatal(err)
	}
	if touched != 2 {
		t.Errorf("%d touched attempts, want 2", touched)
	}
}
