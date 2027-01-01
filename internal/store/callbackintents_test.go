// SPDX-License-Identifier: Apache-2.0

package store

// Which calls file a callback, for each of the three values a campaign's
// callbackLeadIntents can have (design 10 section 11, #1179). What each case
// must file is written out in the tables, never asked of the code.

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
)

type callbackSetting struct {
	name    string
	intents []campaign.LeadIntent // nil: the default
}

var callbackSettings = [3]callbackSetting{
	{"HIGH", nil},
	{"MEDIUM", []campaign.LeadIntent{campaign.LeadMedium}},
	{"HIGH and MEDIUM", []campaign.LeadIntent{campaign.LeadHigh, campaign.LeadMedium}},
}

const noLead = campaign.LeadIntent("")

// filed fails unless the call has the one callback wanted (none when lead is
// empty): on the follow-up queue, for the contact's number, with the lead's
// notes as its message and the lead it was filed for. That callback was
// announced once, as the list returns it, and no other was (#1232).
func (e *judgeEnv) filed(t *testing.T, stage string, callID uuid.UUID, number string, lead campaign.LeadIntent, message string) {
	t.Helper()
	list, _, err := e.ledger.ListCallbacks(context.Background(), "", &callID, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	var announced []Callback
	for _, cb := range e.announced {
		if cb.CallID != nil && *cb.CallID == callID {
			announced = append(announced, cb)
		}
	}
	if got, want := jsonOf(t, announced), jsonOf(t, list); got != want {
		t.Errorf("%s: announced %s, want what the list returns: %s", stage, got, want)
	}
	if lead == noLead {
		if len(list) != 0 {
			t.Errorf("%s: filed %+v, want no callback", stage, list)
		}
		return
	}
	if len(list) != 1 {
		t.Errorf("%s: %d callbacks, want one for %s", stage, len(list), lead)
		return
	}
	cb := list[0]
	if cb.QueueID == nil || *cb.QueueID != e.queueID || cb.PhoneNumber != number || cb.Message != message ||
		cb.LeadIntent != string(lead) || cb.Status != CallbackStatusOpen {
		t.Errorf("%s: callback = %+v, want %s for %s on queue %s with message %q", stage, cb, lead, number, e.queueID, message)
	}
}

// jsonOf is the callbacks as an event or GET /callbacks carries them.
func jsonOf(t *testing.T, list []Callback) string {
	t.Helper()
	if len(list) == 0 {
		return "none"
	}
	b, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// revise writes the call's CDR again with another length, so the finish routine
// runs once more.
func (e *judgeEnv) revise(t *testing.T, callID uuid.UUID, length time.Duration) {
	t.Helper()
	start := ny(t, "2026-06-01 10:00")
	cdr := cdrOf(callID, "NORMAL_CLEARING", CDRStatusAnswered, true, start, start.Add(length))
	cdr.BillSec = cdr.BotSec
	cdr.Legs = append(cdr.Legs, Leg{Kind: "BOT", Label: "bot", DurationSec: cdr.BotSec})
	if err := e.ledger.InsertCDR(context.Background(), cdr); err != nil {
		t.Fatal(err)
	}
}

// openSetting is a store that judges HIGH, MEDIUM and every call of 20 seconds
// (or nothing), with one running campaign of that setting.
func openSetting(t *testing.T, isJudged bool, s callbackSetting, contacts int) (*judgeEnv, campaign.Campaign, []campaign.Contact) {
	t.Helper()
	var judged campaign.LeadJudgeIntents
	if isJudged {
		judged = bothLeads
	}
	e := openJudged(t, judged)
	if isJudged {
		e.st.LeadJudgeMinDuration = 20 * time.Second
		e.ledger, e.attempts = e.st.Ledger(), e.st.Attempts()
	}
	c, list := e.campaign(t, s.name, "5", contacts, func(c *campaign.Campaign) { c.CallbackLeadIntents = s.intents })
	return e, c, list
}

func TestWithTheJudgeOffADeclaredLeadTheCampaignChoseFilesOneCallback(t *testing.T) {
	const high, medium = campaign.LeadHigh, campaign.LeadMedium
	cases := []struct {
		declared campaign.LeadIntent
		want     [3]campaign.LeadIntent // per callbackSettings
	}{
		{high, [3]campaign.LeadIntent{high, noLead, high}},
		{medium, [3]campaign.LeadIntent{noLead, medium, medium}},
		{campaign.LeadLow, [3]campaign.LeadIntent{}},
		{campaign.LeadNone, [3]campaign.LeadIntent{}},
		{campaign.LeadDoNotCall, [3]campaign.LeadIntent{}},
		{noLead, [3]campaign.LeadIntent{}},
	}
	for i, s := range callbackSettings {
		t.Run(s.name, func(t *testing.T) {
			e, _, contacts := openSetting(t, false, s, len(cases))
			for k, tc := range cases {
				t.Run("declared "+string(tc.declared), func(t *testing.T) {
					a := e.call(t, contacts[k], tc.declared, nil)
					e.filed(t, "at the CDR", a.CallID, a.Number, tc.want[i], "send the offer")
					e.revise(t, a.CallID, 2*time.Minute)
					e.revise(t, a.CallID, 3*time.Minute)
					e.filed(t, "after two revisions", a.CallID, a.Number, tc.want[i], "send the offer")
				})
			}
		})
	}
}

func TestOnAJudgedCallTheFinalLeadFilesTheCallback(t *testing.T) {
	const high, medium, low = campaign.LeadHigh, campaign.LeadMedium, campaign.LeadLow
	// The deadline passing, which the sweep settles.
	const deadline = campaign.LeadVerdict("")
	cases := []struct {
		declared campaign.LeadIntent
		verdict  campaign.LeadVerdict
		want     [3]campaign.LeadIntent // per callbackSettings
	}{
		{high, campaign.VerdictConfirmed, [3]campaign.LeadIntent{high, noLead, high}},
		{high, campaign.VerdictUndecided, [3]campaign.LeadIntent{noLead, medium, medium}},
		{high, campaign.VerdictRefused, [3]campaign.LeadIntent{}},
		{high, campaign.VerdictMachine, [3]campaign.LeadIntent{}},
		{high, campaign.VerdictNoEvidence, [3]campaign.LeadIntent{}},
		{high, campaign.VerdictNotJudged, [3]campaign.LeadIntent{high, noLead, high}},
		{high, deadline, [3]campaign.LeadIntent{high, noLead, high}},

		{medium, campaign.VerdictConfirmed, [3]campaign.LeadIntent{noLead, medium, medium}},
		{medium, campaign.VerdictUndecided, [3]campaign.LeadIntent{noLead, medium, medium}},
		{medium, campaign.VerdictRefused, [3]campaign.LeadIntent{}},
		{medium, campaign.VerdictMachine, [3]campaign.LeadIntent{}},
		{medium, campaign.VerdictNoEvidence, [3]campaign.LeadIntent{}},
		{medium, campaign.VerdictNotJudged, [3]campaign.LeadIntent{noLead, medium, medium}},
		{medium, deadline, [3]campaign.LeadIntent{noLead, medium, medium}},

		{noLead, campaign.VerdictConfirmed, [3]campaign.LeadIntent{noLead, medium, medium}},
		{noLead, campaign.VerdictUndecided, [3]campaign.LeadIntent{}},
		{noLead, deadline, [3]campaign.LeadIntent{}},
		{low, campaign.VerdictConfirmed, [3]campaign.LeadIntent{noLead, medium, medium}},
		{low, campaign.VerdictRefused, [3]campaign.LeadIntent{}},
		{low, deadline, [3]campaign.LeadIntent{}},
		{campaign.LeadDoNotCall, campaign.VerdictConfirmed, [3]campaign.LeadIntent{}},
	}
	ctx := context.Background()
	for i, s := range callbackSettings {
		t.Run(s.name, func(t *testing.T) {
			e, _, contacts := openSetting(t, true, s, len(cases))
			for k, tc := range cases {
				t.Run("declared "+string(tc.declared)+" verdict "+string(tc.verdict), func(t *testing.T) {
					a := e.call(t, contacts[k], tc.declared, func(c *CDR) { c.BillSec = 55 })
					if got := e.attempt(t, a.CallID).LeadVerdict; got != campaign.VerdictPending {
						t.Fatalf("the call's verdict is %q, want it PENDING", got)
					}
					e.filed(t, "while PENDING", a.CallID, a.Number, noLead, "")
					e.revise(t, a.CallID, 2*time.Minute)
					e.filed(t, "revised while PENDING", a.CallID, a.Number, noLead, "")

					switch tc.verdict {
					case deadline:
						e.rewind(t, a.CallID, campaign.LeadJudgeDeadline+time.Second)
						if _, err := e.judges.ExpireLeadJudgements(ctx, 100); err != nil {
							t.Fatal(err)
						}
					default:
						var cause campaign.LeadVerdictCause
						if tc.verdict == campaign.VerdictNotJudged {
							cause = campaign.CauseModelError
						}
						if _, ok, err := e.judges.ApplyLeadVerdict(ctx, a.CallID, tc.verdict, "why", cause); err != nil || !ok {
							t.Fatalf("apply: %v %v", ok, err)
						}
					}
					// The judge's reason is never the message: a call with no
					// lead has no notes.
					message := "send the offer"
					if tc.declared == noLead {
						message = ""
					}
					e.filed(t, "after the verdict", a.CallID, a.Number, tc.want[i], message)
					e.revise(t, a.CallID, 3*time.Minute)
					e.revise(t, a.CallID, 4*time.Minute)
					e.filed(t, "revised twice after it", a.CallID, a.Number, tc.want[i], message)
				})
			}
		})
	}
}

// An attempt finished early (a restart's UNKNOWN, a placement failure) gets its
// lead and its real CDR afterwards (#559): that revision files the callback.
func TestAnAttemptFinishedEarlyStillFilesItsMediumCallback(t *testing.T) {
	ctx := context.Background()
	start := ny(t, "2026-06-01 10:00")
	for _, isJudged := range []bool{false, true} {
		name := "judge off"
		if isJudged {
			name = "judge on"
		}
		t.Run(name, func(t *testing.T) {
			e, _, contacts := openSetting(t, isJudged, callbackSettings[2], 2)
			for k, early := range []string{"UNKNOWN", "placement failure"} {
				a := e.begin(t, contacts[k], start)
				if k == 0 {
					if _, err := e.attempts.Finish(ctx, a.CallID, campaign.Ending{Outcome: campaign.OutcomeUnknown, EndedAt: start.Add(time.Second)}); err != nil {
						t.Fatal(err)
					}
				} else if err := e.ledger.InsertCDR(ctx, placementCDR(a.CallID, "NORMAL_TEMPORARY_FAILURE", start, start.Add(time.Second))); err != nil {
					t.Fatal(err)
				}
				if ok, err := e.attempts.SetLead(ctx, a.CallID, campaign.LeadMedium, "send the offer"); err != nil || !ok {
					t.Fatalf("%s: set lead: %v %v", early, ok, err)
				}
				e.filed(t, early+", before the real CDR", a.CallID, a.Number, noLead, "")
				e.revise(t, a.CallID, 2*time.Minute)
				if isJudged {
					e.filed(t, early+", while PENDING", a.CallID, a.Number, noLead, "")
					if _, ok, err := e.judges.ApplyLeadVerdict(ctx, a.CallID, campaign.VerdictUndecided, "why", ""); err != nil || !ok {
						t.Fatalf("%s: apply: %v %v", early, ok, err)
					}
				}
				e.filed(t, early+", after the real CDR", a.CallID, a.Number, campaign.LeadMedium, "send the offer")
			}
		})
	}
}

// The setting is read when a callback would be filed: a call in flight and one
// still being judged follow the new value, a lead that was final before files
// nothing, and a callback already filed stays.
func TestAChangedSettingDecidesForTheLeadsThatBecomeFinalAfterIt(t *testing.T) {
	ctx := context.Background()
	high := []campaign.LeadIntent{campaign.LeadHigh}
	both := []campaign.LeadIntent{campaign.LeadHigh, campaign.LeadMedium}
	set := func(t *testing.T, e *judgeEnv, id uuid.UUID, intents []campaign.LeadIntent) {
		t.Helper()
		c, err := campaign.NewService(e.cs, nil, campaign.Env{}).Update(ctx, id, campaign.Patch{CallbackLeadIntents: intents})
		if err != nil || c.Status != campaign.StatusRunning {
			t.Fatalf("change the setting of a RUNNING campaign: %s %v", c.Status, err)
		}
	}
	verdict := func(t *testing.T, e *judgeEnv, callID uuid.UUID, v campaign.LeadVerdict) {
		t.Helper()
		if _, ok, err := e.judges.ApplyLeadVerdict(ctx, callID, v, "why", ""); err != nil || !ok {
			t.Fatalf("apply %s: %v %v", v, ok, err)
		}
	}
	// threeCalls are one finished and judged, one being judged and one in
	// flight, each of a declared MEDIUM lead, when the setting changes.
	threeCalls := func(t *testing.T, e *judgeEnv, contacts []campaign.Contact) (finished, judging, flying campaign.Attempt) {
		t.Helper()
		finished = e.call(t, contacts[0], campaign.LeadMedium, nil)
		verdict(t, e, finished.CallID, campaign.VerdictConfirmed)
		judging = e.call(t, contacts[1], campaign.LeadMedium, nil)
		flying = e.begin(t, contacts[2], ny(t, "2026-06-01 10:00"))
		if ok, err := e.attempts.SetLead(ctx, flying.CallID, campaign.LeadMedium, "send the offer"); err != nil || !ok {
			t.Fatal(ok, err)
		}
		return finished, judging, flying
	}

	t.Run("HIGH to both", func(t *testing.T) {
		e, c, contacts := openSetting(t, true, callbackSettings[0], 3)
		finished, judging, flying := threeCalls(t, e, contacts)
		set(t, e, c.ID, both)
		e.filed(t, "finished before, at the change", finished.CallID, finished.Number, noLead, "")
		verdict(t, e, judging.CallID, campaign.VerdictUndecided)
		e.filed(t, "being judged at the change", judging.CallID, judging.Number, campaign.LeadMedium, "send the offer")
		e.revise(t, flying.CallID, time.Minute)
		verdict(t, e, flying.CallID, campaign.VerdictConfirmed)
		e.filed(t, "in flight at the change", flying.CallID, flying.Number, campaign.LeadMedium, "send the offer")
		e.filed(t, "finished before, later on", finished.CallID, finished.Number, noLead, "")
		// Accepted: a CDR revised after the change follows the new setting.
		e.revise(t, finished.CallID, 2*time.Minute)
		e.filed(t, "finished before, its CDR revised after", finished.CallID, finished.Number, campaign.LeadMedium, "send the offer")
	})
	t.Run("both to HIGH", func(t *testing.T) {
		e, c, contacts := openSetting(t, true, callbackSettings[2], 3)
		finished, judging, flying := threeCalls(t, e, contacts)
		e.filed(t, "finished before", finished.CallID, finished.Number, campaign.LeadMedium, "send the offer")
		set(t, e, c.ID, high)
		verdict(t, e, judging.CallID, campaign.VerdictConfirmed)
		e.filed(t, "being judged at the change", judging.CallID, judging.Number, noLead, "")
		e.revise(t, flying.CallID, time.Minute)
		verdict(t, e, flying.CallID, campaign.VerdictConfirmed)
		e.filed(t, "in flight at the change", flying.CallID, flying.Number, noLead, "")
		e.revise(t, finished.CallID, 2*time.Minute)
		e.filed(t, "the callback already filed", finished.CallID, finished.Number, campaign.LeadMedium, "send the offer")
	})
}

// An ending without a CDR, and one read back from the ledger after a restart,
// run the same finish routine, so the callback they file is announced too.
func TestACallbackFiledWithoutItsCDRsWriteIsAnnounced(t *testing.T) {
	ctx := context.Background()
	start := ny(t, "2026-06-01 10:00")
	e, _, contacts := openSetting(t, false, callbackSettings[0], 2)
	lead := func(k int) campaign.Attempt {
		t.Helper()
		a := e.begin(t, contacts[k], start)
		if ok, err := e.attempts.SetLead(ctx, a.CallID, campaign.LeadHigh, "send the offer"); err != nil || !ok {
			t.Fatalf("set lead: %v %v", ok, err)
		}
		return a
	}

	a := lead(0)
	if _, err := e.attempts.Finish(ctx, a.CallID, campaign.Ending{Outcome: campaign.OutcomeUnknown, EndedAt: start.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	e.filed(t, "finished without a CDR", a.CallID, a.Number, campaign.LeadHigh, "send the offer")

	// A CDR that is in the ledger while its attempt is still DIALING.
	b := lead(1)
	if _, err := e.st.Pool.Exec(ctx, `INSERT INTO cdrs (call_id, started_at, ended_at, call_type, from_number, to_number, status, hangup_cause)
		VALUES ($1, $2, $3, 'OUTBOUND', '95099', $4, 'ANSWERED', 'NORMAL_CLEARING')`,
		b.CallID, start, start.Add(time.Minute), b.Number); err != nil {
		t.Fatal(err)
	}
	if found, err := e.attempts.FinishFromLedger(ctx, b.CallID); err != nil || !found {
		t.Fatalf("finish from the ledger: %v %v", found, err)
	}
	e.filed(t, "finished from the ledger", b.CallID, b.Number, campaign.LeadHigh, "send the offer")
}

// A callback whose transaction is rolled back was never filed, so nothing is
// announced. Writing the delivery comes after the callback, and fails here.
func TestACallbackRolledBackIsNotAnnounced(t *testing.T) {
	ctx := context.Background()
	start := ny(t, "2026-06-01 10:00")
	e, _, contacts := openSetting(t, true, callbackSettings[2], 2)
	judging := e.call(t, contacts[0], campaign.LeadHigh, func(c *CDR) { c.BillSec = 55 })
	flying := e.begin(t, contacts[1], start)
	if ok, err := e.attempts.SetLead(ctx, flying.CallID, campaign.LeadHigh, "send the offer"); err != nil || !ok {
		t.Fatalf("set lead: %v %v", ok, err)
	}
	if _, err := e.st.Pool.Exec(ctx, `ALTER TABLE webhook_deliveries ADD CONSTRAINT refused CHECK (false) NOT VALID`); err != nil {
		t.Fatal(err)
	}

	if _, _, err := e.judges.ApplyLeadVerdict(ctx, judging.CallID, campaign.VerdictConfirmed, "why", ""); err == nil {
		t.Fatal("the verdict was written, want its deliveries refused")
	}
	e.filed(t, "the verdict rolled back", judging.CallID, judging.Number, noLead, "")

	// With the judge off the CDR files the callback itself.
	e.st.LeadJudgeIntents, e.st.LeadJudgeMinDuration = nil, 0
	cdr := cdrOf(flying.CallID, "NORMAL_CLEARING", CDRStatusAnswered, true, start, start.Add(time.Minute))
	if err := e.st.Ledger().InsertCDR(ctx, cdr); err == nil {
		t.Fatal("the CDR was written, want its delivery refused")
	}
	e.filed(t, "the CDR rolled back", flying.CallID, flying.Number, noLead, "")
}

// The stored callback is what the event stream sends when its last attempt
// settles, so the lead is in its JSON too, and only when there is one.
func TestASettledCallbackCarriesItsLead(t *testing.T) {
	ctx := context.Background()
	e, _, contacts := openSetting(t, false, callbackSettings[2], 1)
	var announced []Callback
	e.st.OnCallbackSettled = func(cb Callback) { announced = append(announced, cb) }
	ledger := e.st.Ledger()
	a := e.call(t, contacts[0], campaign.LeadMedium, nil)
	list, _, err := ledger.ListCallbacks(ctx, "", &a.CallID, 1, 0)
	if err != nil || len(list) != 1 {
		t.Fatalf("callbacks = %+v, %v", list, err)
	}
	taken, err := ledger.InsertCallback(ctx, nil, nil, "+8613800138000", "call me", "")
	if err != nil {
		t.Fatal(err)
	}
	holder := uuid.Must(uuid.NewV7())
	now := ny(t, "2026-06-01 12:00")
	for _, tc := range []struct {
		id   uuid.UUID
		want any
	}{{list[0].ID, "MEDIUM"}, {taken.ID, nil}} {
		announced = nil
		call := uuid.Must(uuid.NewV7())
		if _, err := ledger.ClaimCallback(ctx, tc.id, holder); err != nil {
			t.Fatal(err)
		}
		if _, err := ledger.MarkCallbackAttempt(ctx, tc.id, call, holder); err != nil {
			t.Fatal(err)
		}
		if err := ledger.InsertCDR(ctx, CDR{CallID: call, StartedAt: now, EndedAt: now.Add(time.Minute), CallType: "OUTBOUND",
			FromNumber: "1001", ToNumber: "13800138000", Status: CDRStatusNoAnswer, HangupCause: "NO_ANSWER"}); err != nil {
			t.Fatal(err)
		}
		if len(announced) != 1 {
			t.Fatalf("announced %+v, want one callback", announced)
		}
		raw, err := json.Marshal(announced[0])
		if err != nil {
			t.Fatal(err)
		}
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatal(err)
		}
		if body["leadIntent"] != tc.want {
			t.Errorf("leadIntent = %v in %s, want %v", body["leadIntent"], raw, tc.want)
		}
	}
}
