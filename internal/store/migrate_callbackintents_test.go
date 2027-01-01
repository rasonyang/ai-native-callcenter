// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/pressly/goose/v3"
)

// 00064 on a database that already holds campaigns in every status and
// callbacks in every status: every campaign files for HIGH, every callback of a
// campaign call was filed for HIGH, the one whose attempt no longer reads HIGH
// included, and a callback the bot took has no lead. Up, down and up again.
func TestMigrationGivesEveryCampaignAndItsCallbacksHigh(t *testing.T) {
	dsn := scratchDB(t)
	db := openScratch(t, dsn)
	gooseFor(t)
	ctx := context.Background()
	if err := goose.UpToContext(ctx, db, "migrations", 63); err != nil {
		t.Fatalf("migrating to 63 failed: %v", err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("seed: %v\n%s", err, q)
		}
	}
	id := func() uuid.UUID { return uuid.Must(uuid.NewV7()) }

	didID := id()
	exec(`INSERT INTO dids (id, number, language, allow_inbound, allow_outbound)
	      VALUES ($1, '95301', 'en', false, true)`, didID)
	campaigns := map[string]uuid.UUID{}
	// What each callback must read afterwards; "" is NULL.
	want := map[uuid.UUID]string{}
	n := 0
	for _, status := range []string{"DRAFT", "RUNNING", "PAUSED", "COMPLETED", "CANCELLED"} {
		campaignID := id()
		campaigns[status] = campaignID
		var pause *string
		if status == "PAUSED" {
			manual := "MANUAL"
			pause = &manual
		}
		exec(`INSERT INTO campaigns (id, name, did_id, status, pause_reason, time_zone, calling_window, max_concurrent, ring_timeout_sec, retry_policy, finished_at)
		      VALUES ($1, $2, $3, $4::text, $5, 'UTC', '{}', 1, 30, '{}', CASE WHEN $4::text IN ('COMPLETED', 'CANCELLED') THEN now() END)`, campaignID, status, didID, status, pause)
		if status == "DRAFT" {
			continue
		}
		for _, filed := range []struct{ status, lead string }{
			{"OPEN", "HIGH"}, {"CLAIMED", "HIGH"}, {"DONE", "HIGH"}, {"DISMISSED", "HIGH"}, {"OPEN", "NONE"},
		} {
			n++
			number := fmt.Sprintf("+8613800138%03d", n)
			contactID, callID, callbackID := id(), id(), id()
			exec(`INSERT INTO campaign_contacts (id, campaign_id, number_e164, number_raw, status) VALUES ($1, $2, $3, $3, 'DONE')`,
				contactID, campaignID, number)
			exec(`INSERT INTO campaign_attempts (id, campaign_id, campaign_contact_id, number_e164, call_id, leg_id,
			          state, outcome, is_touched, lead_intent, started_at, finished_at)
			      VALUES ($1, $2, $3, $4, $5, $6, 'FINISHED', 'ANSWERED', true, $7, now(), now())`,
				id(), campaignID, contactID, number, callID, id(), filed.lead)
			exec(`INSERT INTO callbacks (id, call_id, phone_number, message, status) VALUES ($1, $2, $3, 'notes', $4)`,
				callbackID, callID, number, filed.status)
			want[callbackID] = "HIGH"
		}
	}
	taken, callless := id(), id()
	exec(`INSERT INTO callbacks (id, call_id, phone_number, message) VALUES ($1, $2, '+8613800138900', 'call me')`, taken, id())
	exec(`INSERT INTO callbacks (id, phone_number, message) VALUES ($1, '+8613800138901', 'call me')`, callless)
	want[taken], want[callless] = "", ""

	check := func(stage string) {
		t.Helper()
		for status, campaignID := range campaigns {
			var got string
			if err := db.QueryRowContext(ctx, `SELECT array_to_string(callback_lead_intents, ',') FROM campaigns WHERE id = $1`,
				campaignID).Scan(&got); err != nil || got != "HIGH" {
				t.Errorf("%s: the %s campaign reads %q (%v), want HIGH", stage, status, got, err)
			}
		}
		for callbackID, lead := range want {
			var got *string
			if err := db.QueryRowContext(ctx, `SELECT lead_intent FROM callbacks WHERE id = $1`, callbackID).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if deref(got) != lead || (got == nil) != (lead == "") {
				t.Errorf("%s: callback %s reads %q, want %q", stage, callbackID, deref(got), lead)
			}
		}
	}
	if err := goose.UpToContext(ctx, db, "migrations", 64); err != nil {
		t.Fatalf("migrating a database that already holds campaigns failed: %v", err)
	}
	check("up")

	for _, bad := range []string{`'{}'`, `NULL`, `'{NULL}'`, `'{HIGH,NULL}'`, `'{LOW}'`, `'{HIGH,DO_NOT_CALL}'`, `'{high}'`} {
		if _, err := db.ExecContext(ctx, `UPDATE campaigns SET callback_lead_intents = `+bad); err == nil {
			t.Errorf("the database accepted callback_lead_intents = %s", bad)
		}
	}
	for _, good := range []string{`'{MEDIUM}'`, `'{HIGH,MEDIUM}'`} {
		exec(`UPDATE campaigns SET callback_lead_intents = ` + good)
	}
	for _, bad := range []string{"LOW", "NONE", "DO_NOT_CALL", ""} {
		if _, err := db.ExecContext(ctx, `UPDATE callbacks SET lead_intent = $1 WHERE id = $2`, bad, taken); err == nil {
			t.Errorf("the database accepted a callback of a %q lead", bad)
		}
	}

	if err := goose.DownToContext(ctx, db, "migrations", 63); err != nil {
		t.Fatalf("rolling 00064 back with values in place failed: %v", err)
	}
	if err := goose.UpToContext(ctx, db, "migrations", 64); err != nil {
		t.Fatalf("migrating forward again failed: %v", err)
	}
	check("up again")
}
