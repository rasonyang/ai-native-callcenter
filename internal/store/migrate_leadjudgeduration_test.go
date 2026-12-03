// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"database/sql"
	"testing"

	"github.com/google/uuid"
	"github.com/pressly/goose/v3"
)

// 00054 lets a call that declared any lead, or none, be judged, and records why
// a verdict is NOT_JUDGED: rows written before it keep every value; the new
// CHECKs refuse a cause that does not go with its verdict; and the rollback
// puts a judge-created lead back as the flow recorded it before it rewrites
// rows the old CHECK would refuse.
func TestMigrationLetsAnyDeclaredLeadBeJudgedAndRollsBack(t *testing.T) {
	dsn := scratchDB(t)
	db := openScratch(t, dsn)
	gooseFor(t)
	ctx := context.Background()
	if err := goose.UpToContext(ctx, db, "migrations", 53); err != nil {
		t.Fatalf("migrating to 53 failed: %v", err)
	}

	didID, campaignID := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("seed: %v\n%s", err, q)
		}
	}
	exec(`INSERT INTO dids (id, number, language, allow_inbound, allow_outbound)
	      VALUES ($1, '95305', 'zh', false, true)`, didID)
	exec(`INSERT INTO campaigns (id, name, did_id, status, time_zone, calling_window, max_concurrent, ring_timeout_sec, retry_policy)
	      VALUES ($1, 'old', $2, 'RUNNING', 'Asia/Shanghai', '{}', 1, 30, '{}')`, campaignID, didID)

	type row struct {
		attempt, contact uuid.UUID
	}
	newAttempt := func(n string, lead, declared, verdict *string) row {
		t.Helper()
		r := row{uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())}
		exec(`INSERT INTO campaign_contacts (id, campaign_id, number_e164, number_raw, status, lead_intent)
		      VALUES ($1, $2, $3, $3, 'DONE', $4)`, r.contact, campaignID, "+86138000000"+n, lead)
		var deadline any
		if verdict != nil {
			deadline = "2026-06-01T10:00:00Z"
		}
		exec(`INSERT INTO campaign_attempts (id, campaign_id, campaign_contact_id, number_e164, call_id, leg_id,
		          state, outcome, finished_at, is_touched, lead_intent, declared_lead_intent, lead_verdict, lead_judge_deadline_at)
		      VALUES ($1, $2, $3, $4, $5, $6, 'FINISHED', 'ANSWERED', now(), true, $7, $8, $9, $10)`,
			r.attempt, campaignID, r.contact, "+86138000000"+n, uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7()),
			lead, declared, verdict, deadline)
		exec(`UPDATE campaign_contacts SET last_attempt_id = $2, last_call_id = (SELECT call_id FROM campaign_attempts WHERE id = $2)
		      WHERE id = $1`, r.contact, r.attempt)
		return r
	}
	old := newAttempt("21", ptr("HIGH"), ptr("HIGH"), ptr("NOT_JUDGED"))
	if err := goose.UpToContext(ctx, db, "migrations", 54); err != nil {
		t.Fatalf("migrating a database that already holds judgements failed: %v", err)
	}
	read := func(id uuid.UUID) (lead, declared, verdict, cause sql.NullString) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `SELECT lead_intent, declared_lead_intent, lead_verdict, lead_verdict_cause
		        FROM campaign_attempts WHERE id = $1`, id).Scan(&lead, &declared, &verdict, &cause); err != nil {
			t.Fatal(err)
		}
		return
	}
	if lead, declared, verdict, cause := read(old.attempt); lead.String != "HIGH" || declared.String != "HIGH" ||
		verdict.String != "NOT_JUDGED" || cause.Valid {
		t.Errorf("an old NOT_JUDGED row: %v %v %v %v, want HIGH HIGH NOT_JUDGED and no cause", lead, declared, verdict, cause)
	}

	// Any declared lead, and the cause with NOT_JUDGED alone.
	for _, d := range []string{"HIGH", "MEDIUM", "LOW", "NONE", "DO_NOT_CALL"} {
		exec(`UPDATE campaign_attempts SET declared_lead_intent = $2 WHERE id = $1`, old.attempt, d)
	}
	refused := func(what, q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err == nil {
			t.Errorf("%s was accepted", what)
		}
	}
	refused("an unknown declared lead", `UPDATE campaign_attempts SET declared_lead_intent = 'URGENT' WHERE id = $1`, old.attempt)
	for _, c := range []string{"RATE_LIMITED", "TIMED_OUT", "MODEL_ERROR", "DEADLINE_PASSED"} {
		exec(`UPDATE campaign_attempts SET lead_verdict_cause = $2 WHERE id = $1`, old.attempt, c)
	}
	refused("an unknown cause", `UPDATE campaign_attempts SET lead_verdict_cause = 'BORED' WHERE id = $1`, old.attempt)
	refused("a cause on a CONFIRMED verdict", `UPDATE campaign_attempts SET lead_verdict = 'CONFIRMED',
		lead_verdict_cause = 'TIMED_OUT' WHERE id = $1`, old.attempt)
	exec(`UPDATE campaign_attempts SET lead_verdict_cause = NULL, declared_lead_intent = 'HIGH' WHERE id = $1`, old.attempt)

	// A judge-created lead, a judged call that stayed without one, and a
	// judged LOW, as the new code writes them.
	created := newAttempt("22", ptr("MEDIUM"), ptr("NONE"), ptr("CONFIRMED"))
	stayed := newAttempt("23", nil, ptr("NONE"), ptr("NOT_JUDGED"))
	low := newAttempt("24", ptr("LOW"), ptr("LOW"), ptr("REFUSED"))

	if err := goose.DownToContext(ctx, db, "migrations", 53); err != nil {
		t.Fatalf("rolling back with rows in place: %v", err)
	}
	// The cause column is gone with the rollback.
	read = func(id uuid.UUID) (lead, declared, verdict, cause sql.NullString) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `SELECT lead_intent, declared_lead_intent, lead_verdict
		        FROM campaign_attempts WHERE id = $1`, id).Scan(&lead, &declared, &verdict); err != nil {
			t.Fatal(err)
		}
		return
	}
	if lead, declared, verdict, _ := read(old.attempt); lead.String != "HIGH" || declared.String != "HIGH" || verdict.String != "NOT_JUDGED" {
		t.Errorf("a HIGH judgement after the rollback: %v %v %v, want kept", lead, declared, verdict)
	}
	for name, r := range map[string]row{"created": created, "stayed": stayed, "low": low} {
		_, declared, verdict, _ := read(r.attempt)
		if declared.Valid || verdict.Valid {
			t.Errorf("%s: judgement left after the rollback: %v %v", name, declared, verdict)
		}
	}
	if lead, _, _, _ := read(created.attempt); lead.Valid {
		t.Errorf("a judge-created lead is still on its attempt: %v", lead)
	}
	if lead, _, _, _ := read(low.attempt); lead.String != "LOW" {
		t.Errorf("the declared LOW lead after the rollback: %v, want LOW", lead)
	}
	var contactLead sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT lead_intent FROM campaign_contacts WHERE id = $1`, created.contact).Scan(&contactLead); err != nil || contactLead.Valid {
		t.Errorf("the contact kept the judge's lead: %v, %v", contactLead, err)
	}
	if err := goose.UpToContext(ctx, db, "migrations", 54); err != nil {
		t.Fatalf("migrating again: %v", err)
	}
}
