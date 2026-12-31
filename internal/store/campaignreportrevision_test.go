// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pressly/goose/v3"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
)

// reportOf is the campaign's report around the test's day.
func (e *attemptEnv) reportOf(t *testing.T, c campaign.Campaign, day time.Time) campaign.Report {
	t.Helper()
	from, to := day.AddDate(0, 0, -1), day.AddDate(0, 0, 1)
	r, err := e.cs.Report(context.Background(), c.ID, campaign.ReportFilter{From: &from, To: &to, Zone: day.Location()})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// A revised record moves its call from one count to another, once: the outcome
// with everything counted under it, the opening alone, and the side alone. The
// same record again moves nothing.
func TestARevisedCDRMovesItsCallInTheReportOnce(t *testing.T) {
	ctx := context.Background()
	e := openAttempts(t)
	c, contacts := e.campaign(t, "Report revisions", "9", 1, nil)
	start := ny(t, "2026-06-01 10:00")
	a := e.begin(t, contacts[0], start)

	answered := func(after time.Duration, opening, side string) CDR {
		cdr := cdrOf(a.CallID, "NORMAL_CLEARING", CDRStatusAnswered, true, start, start.Add(after))
		// Written later, and as long: only what the case names is different.
		cdr.BotSec = 8
		if opening != "" {
			cdr.UserData = map[string]any{CDRUserDataBotOpening: opening}
		}
		if side != "" {
			cdr.Tech = map[string]any{CDRTechEndedBy: side}
		}
		return cdr
	}
	noAnswer := cdrOf(a.CallID, "NO_ANSWER", CDRStatusNoAnswer, false, start, start.Add(5*time.Second))
	noAnswer.Tech = map[string]any{"sipStatus": 480}

	for _, step := range []struct {
		name       string
		cdr        CDR
		unanswered *campaign.UnansweredKey
		answered   campaign.AnsweredKey
		opening    campaign.BotOpening
		// announced: the attempt was written again.
		announced bool
	}{
		{"not answered", noAnswer, &campaign.UnansweredKey{Outcome: campaign.OutcomeNoAnswer, HangupCause: "NO_ANSWER", SIPStatus: 480},
			campaign.AnsweredKey{}, "", true},
		{"answered after all", answered(20*time.Second, "", ""), nil, campaign.AnsweredKey{Outcome: campaign.OutcomeAnswered, Band: 1}, "", true},
		{"the opening alone", answered(21*time.Second, "LEFT_DURING", ""), nil,
			campaign.AnsweredKey{Outcome: campaign.OutcomeAnswered, Band: 1}, campaign.BotOpeningLeftDuring, true},
		{"the side alone", answered(22*time.Second, "LEFT_DURING", "PEER"), nil,
			campaign.AnsweredKey{Outcome: campaign.OutcomeAnswered, Band: 1, EndedBy: campaign.EndedByPeer}, campaign.BotOpeningLeftDuring, true},
		{"the same again", answered(23*time.Second, "LEFT_DURING", "PEER"), nil,
			campaign.AnsweredKey{Outcome: campaign.OutcomeAnswered, Band: 1, EndedBy: campaign.EndedByPeer}, campaign.BotOpeningLeftDuring, false},
	} {
		before := len(e.finished)
		if err := e.ledger.InsertCDR(ctx, step.cdr); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if got := len(e.finished) - before; (got == 1) != step.announced {
			t.Errorf("%s: %d finishes announced, want one: %v", step.name, got, step.announced)
		}
		r := e.reportOf(t, c, start)
		if step.unanswered != nil {
			if len(r.Answered) != 0 || len(r.Unanswered) != 1 || r.Unanswered[0] != (campaign.UnansweredCount{UnansweredKey: *step.unanswered, Count: 1}) {
				t.Errorf("%s: unanswered %+v, answered %+v", step.name, r.Unanswered, r.Answered)
			}
			continue
		}
		if len(r.Unanswered) != 0 || len(r.Answered) != 1 || r.Answered[0] != (campaign.AnsweredCount{AnsweredKey: step.answered, Count: 1}) {
			t.Errorf("%s: unanswered %+v, answered %+v, want only %+v", step.name, r.Unanswered, r.Answered, step.answered)
		}
		if len(r.Openings) != 1 || r.Openings[step.opening] != 1 {
			t.Errorf("%s: openings %v, want one %q", step.name, r.Openings, step.opening)
		}
		total := 0
		for _, d := range r.Days {
			for _, n := range d.AttemptsByOutcome {
				total += n
			}
		}
		if total != 1 {
			t.Errorf("%s: the days hold %d calls, want 1", step.name, total)
		}
	}
}

// The bot writes the row of a call it finishes and cannot say who hung up; the
// switch says it afterwards, on the row and on the attempt together. A row that
// says already keeps what it says, and no attempt is finished by it.
func TestTheSwitchSaysWhichSideEndedACallTheBotFinished(t *testing.T) {
	ctx := context.Background()
	e := openAttempts(t)
	c, contacts := e.campaign(t, "Sides", "9", 3, nil)
	start := ny(t, "2026-06-01 10:00")
	side := func(callID uuid.UUID) (cdr, attempt string) {
		t.Helper()
		if err := e.st.Pool.QueryRow(ctx, `SELECT COALESCE(c.tech ->> 'endedBy', ''), COALESCE(a.ended_by, '')
			FROM campaign_attempts a LEFT JOIN cdrs c USING (call_id) WHERE a.call_id = $1`, callID).Scan(&cdr, &attempt); err != nil {
			t.Fatal(err)
		}
		return cdr, attempt
	}

	bots := e.machineCall(t, contacts[0], "", "", start, start.Add(30*time.Second))
	if cdr, attempt := side(bots.CallID); cdr != "" || attempt != "" {
		t.Fatalf("the bot's own row says %q, its attempt %q", cdr, attempt)
	}
	for _, said := range []string{"PEER", "PLATFORM"} { // the second time it is said already
		if err := e.ledger.MarkCallEndedBy(ctx, bots.CallID, said); err != nil {
			t.Fatal(err)
		}
		if cdr, attempt := side(bots.CallID); cdr != "PEER" || attempt != "PEER" {
			t.Errorf("after the switch said %s: row %q, attempt %q, want PEER on both", said, cdr, attempt)
		}
	}
	if r := e.reportOf(t, c, start); len(r.Answered) != 1 || r.Answered[0].EndedBy != campaign.EndedByPeer {
		t.Errorf("the report = %+v, want one call ended by the other side", r.Answered)
	}

	// The platform's own row said PLATFORM.
	other := e.begin(t, contacts[1], start)
	row := cdrOf(other.CallID, "NO_ANSWER", CDRStatusNoAnswer, false, start, start.Add(30*time.Second))
	row.Tech = map[string]any{CDRTechEndedBy: "PLATFORM"}
	if err := e.ledger.InsertCDR(ctx, row); err != nil {
		t.Fatal(err)
	}
	if err := e.ledger.MarkCallEndedBy(ctx, other.CallID, "PEER"); err != nil {
		t.Fatal(err)
	}
	if cdr, attempt := side(other.CallID); cdr != "PLATFORM" || attempt != "PLATFORM" {
		t.Errorf("a row that said PLATFORM now says %q, its attempt %q", cdr, attempt)
	}

	// No row yet: nothing is written, and the attempt stays in progress.
	open := e.begin(t, contacts[2], start)
	if err := e.ledger.MarkCallEndedBy(ctx, open.CallID, "PEER"); err != nil {
		t.Fatal(err)
	}
	if cdr, attempt := side(open.CallID); cdr != "" || attempt != "" {
		t.Errorf("a call with no row: %q, %q", cdr, attempt)
	}
}

// A contact's own business data may carry a value under the bot's key. It is
// no opening, and it does not stop the record from being written.
func TestABusinessValueUnderTheOpeningsKeyIsNotAnOpening(t *testing.T) {
	ctx := context.Background()
	e := openAttempts(t)
	c, contacts := e.campaign(t, "Business data", "9", 1, nil)
	start := ny(t, "2026-06-01 10:00")
	a := e.begin(t, contacts[0], start)
	cdr := cdrOf(a.CallID, "NORMAL_CLEARING", CDRStatusAnswered, true, start, start.Add(30*time.Second))
	cdr.UserData = map[string]any{CDRUserDataBotOpening: "the spring opening of our store"}
	if err := e.ledger.InsertCDR(ctx, cdr); err != nil {
		t.Fatal(err)
	}
	if r := e.reportOf(t, c, start); len(r.Openings) != 1 || r.Openings[""] != 1 {
		t.Errorf("openings = %v, want one that is not known", r.Openings)
	}
}

// 00063 gives an old attempt the side its call record has and invents nothing:
// a record without one, no record, and a call in progress stay not known, and
// no attempt gets an opening. It rolls back and applies again.
func TestMigrationGivesAttemptsTheSideTheirRecordHas(t *testing.T) {
	dsn := scratchDB(t)
	db := openScratch(t, dsn)
	gooseFor(t)
	ctx := context.Background()
	if err := goose.UpToContext(ctx, db, "migrations", 62); err != nil {
		t.Fatalf("migrating to 62 failed: %v", err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("seed: %v\n%s", err, q)
		}
	}
	id := func() uuid.UUID { return uuid.Must(uuid.NewV7()) }
	flow, did, camp, contact := id(), id(), id(), id()
	exec(`INSERT INTO flows (id, slug, name, draft_spec) VALUES ($1, 'f', 'F', '{}')`, flow)
	exec(`INSERT INTO dids (id, number, flow_id, language) VALUES ($1, '95099', $2, 'en')`, did, flow)
	exec(`INSERT INTO campaigns (id, name, did_id, time_zone, calling_window, max_concurrent, ring_timeout_sec, retry_policy)
	      VALUES ($1, 'old', $2, 'UTC', '{}', 1, 30, '{}')`, camp, did)
	exec(`INSERT INTO campaign_contacts (id, campaign_id, number_e164, number_raw) VALUES ($1, $2, '+12015550100', '+12015550100')`, contact, camp)

	// tech is the record's; nil is no record.
	str := func(s string) *string { return &s }
	cases := []struct {
		name, state string
		tech        *string
		want        string
		callID      uuid.UUID
	}{
		{"the far side hung up", "FINISHED", str(`{"endedBy": "PEER", "sipStatus": 486}`), "PEER", id()},
		{"the platform hung up", "FINISHED", str(`{"endedBy": "PLATFORM"}`), "PLATFORM", id()},
		{"a record that does not say", "FINISHED", str(`{"sipStatus": 200}`), "", id()},
		{"a value that is neither", "FINISHED", str(`{"endedBy": "SOMEBODY"}`), "", id()},
		{"no record", "FINISHED", nil, "", id()},
		{"a call in progress", "DIALING", str(`{"endedBy": "PEER"}`), "", id()},
	}
	for _, c := range cases {
		if c.tech != nil {
			// The bot's word about the opening is not in an old record; a
			// business value under its key is nothing to go by.
			exec(`INSERT INTO cdrs (call_id, started_at, ended_at, call_type, status, hangup_cause, tech, user_data)
			      VALUES ($1, now() - interval '1 minute', now(), 'OUTBOUND', 'ANSWERED', 'NORMAL_CLEARING', $2::jsonb, '{"botOpening": "HEARD"}')`,
				c.callID, *c.tech)
		}
		if c.state == "FINISHED" {
			exec(`INSERT INTO campaign_attempts (id, campaign_id, campaign_contact_id, number_e164, call_id, leg_id, state, outcome, finished_at)
			      VALUES ($1, $2, $3, '+12015550100', $4, $5, 'FINISHED', 'ANSWERED', now())`, id(), camp, contact, c.callID, id())
		} else {
			exec(`INSERT INTO campaign_attempts (id, campaign_id, campaign_contact_id, number_e164, call_id, leg_id)
			      VALUES ($1, $2, $3, '+12015550100', $4, $5)`, id(), camp, contact, c.callID, id())
		}
	}

	check := func(when string) {
		t.Helper()
		for _, c := range cases {
			var side, opening *string
			if err := db.QueryRowContext(ctx, `SELECT ended_by, bot_opening FROM campaign_attempts WHERE call_id = $1`, c.callID).
				Scan(&side, &opening); err != nil {
				t.Fatalf("%s: %s: %v", when, c.name, err)
			}
			if deref(side) != c.want || (side == nil) != (c.want == "") {
				t.Errorf("%s: %s: ended_by = %q, want %q", when, c.name, deref(side), c.want)
			}
			if opening != nil {
				t.Errorf("%s: %s: bot_opening = %q, want none", when, c.name, *opening)
			}
		}
	}
	if err := goose.UpToContext(ctx, db, "migrations", 63); err != nil {
		t.Fatalf("migrating a database that holds attempts failed: %v", err)
	}
	check("up")
	if _, err := db.ExecContext(ctx, `UPDATE campaign_attempts SET bot_opening = 'MAYBE' WHERE state = 'FINISHED'`); err == nil {
		t.Error("the database takes an opening that is none of the four")
	}
	if err := goose.DownToContext(ctx, db, "migrations", 62); err != nil {
		t.Fatalf("rolling 00063 back failed: %v", err)
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM campaign_attempts`).Scan(&n); err != nil || n != len(cases) {
		t.Errorf("%d attempts after rolling back, want %d (%v)", n, len(cases), err)
	}
	if err := goose.UpToContext(ctx, db, "migrations", 63); err != nil {
		t.Fatalf("applying 00063 again failed: %v", err)
	}
	check("up again")
}
