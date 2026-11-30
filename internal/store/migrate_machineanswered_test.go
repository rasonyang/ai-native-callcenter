// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/pressly/goose/v3"
)

// The twelve outcomes before 00053, written down rather than read from the
// code, so the fixture is the old shape whatever the code says now.
var outcomesBefore53 = []string{
	"ANSWERED", "BOT_FAILED", "OVERFLOW", "NO_ANSWER", "BUSY", "REJECTED", "UNKNOWN",
	"TRANSIENT", "LINE_REJECTED", "ORIGINATE_FAILED", "INVALID_NUMBER", "DNC_SKIPPED",
}

// 00053 gives a call the platform marked as answered by a machine an outcome
// of its own, on a database that already holds attempts and contacts of every
// earlier outcome: each row keeps its outcome, both CHECKs take
// MACHINE_ANSWERED and still refuse a made-up outcome, and no stored retry
// policy is changed (an upgrade places no extra call). Going down rewrites a
// MACHINE_ANSWERED attempt and contact to ANSWERED, the old outcome with the
// same budget and the same touch, and takes the value out of every retry
// policy, from retryOutcomes and from intervalSec, or PostgreSQL would refuse
// the narrower constraints and the previous release would refuse the policy.
func TestMigrationAddsTheMachineAnsweredOutcome(t *testing.T) {
	dsn := scratchDB(t)
	db := openScratch(t, dsn)
	gooseFor(t)
	ctx := context.Background()
	if err := goose.UpToContext(ctx, db, "migrations", 52); err != nil {
		t.Fatalf("migrating to 52 failed: %v", err)
	}

	exec := func(q string, args ...any) error {
		_, err := db.ExecContext(ctx, q, args...)
		return err
	}
	must := func(q string, args ...any) {
		t.Helper()
		if err := exec(q, args...); err != nil {
			t.Fatalf("seed: %v\n%s", err, q)
		}
	}
	didID := uuid.Must(uuid.NewV7())
	must(`INSERT INTO dids (id, number, language, allow_inbound, allow_outbound)
	      VALUES ($1, '95306', 'zh', false, true)`, didID)
	defaultPolicy := `{"maxAttempts": 3, "maxSystemRetries": 5,
		"retryOutcomes": ["NO_ANSWER", "BUSY", "REJECTED", "UNKNOWN", "TRANSIENT", "LINE_REJECTED", "ORIGINATE_FAILED"],
		"intervalSec": {"NO_ANSWER": 7200, "BUSY": 1800, "REJECTED": 86400, "UNKNOWN": 86400},
		"transientBackoff": {"baseSec": 300, "factor": 3, "capSec": 14400}}`
	campaignWith := func(name, policy string) uuid.UUID {
		t.Helper()
		id := uuid.Must(uuid.NewV7())
		must(`INSERT INTO campaigns (id, name, did_id, status, time_zone, calling_window, max_concurrent, ring_timeout_sec, retry_policy)
		      VALUES ($1, $2, $3, 'RUNNING', 'Asia/Shanghai', '{}', 1, 30, $4::jsonb)`, id, name, didID, policy)
		return id
	}
	campaignID := campaignWith("the default policy", defaultPolicy)
	bareID := campaignWith("an old policy with no list", `{}`)

	policyOf := func(id uuid.UUID) map[string]any {
		t.Helper()
		var raw []byte
		if err := db.QueryRowContext(ctx, `SELECT retry_policy FROM campaigns WHERE id = $1`, id).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("retry_policy %s: %v", raw, err)
		}
		return out
	}
	before := map[uuid.UUID]map[string]any{campaignID: policyOf(campaignID), bareID: policyOf(bareID)}

	// One contact per earlier outcome, holding it as its last outcome, with
	// one attempt that ended so.
	contact := func(n int, last string) (uuid.UUID, error) {
		id := uuid.Must(uuid.NewV7())
		number := fmt.Sprintf("+86138000530%02d", n)
		return id, exec(`INSERT INTO campaign_contacts (id, campaign_id, number_e164, number_raw, status, attempts, last_outcome)
		      VALUES ($1, $2, $3, $3, 'DONE', 1, $4)`, id, campaignID, number, last)
	}
	attempt := func(contactID uuid.UUID, outcome string, touched bool) (uuid.UUID, error) {
		id := uuid.Must(uuid.NewV7())
		return id, exec(`INSERT INTO campaign_attempts (id, campaign_id, campaign_contact_id, number_e164, call_id, leg_id,
		          state, outcome, hangup_cause, finished_at, is_touched)
		      SELECT $1, $2, $3, number_e164, $4, $5, 'FINISHED', $6, 'NORMAL_CLEARING', now(), $7
		      FROM campaign_contacts WHERE id = $3`,
			id, campaignID, contactID, uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7()), outcome, touched)
	}
	isTouchedBefore := func(o string) bool {
		return slices.Contains([]string{"ANSWERED", "BOT_FAILED", "OVERFLOW", "NO_ANSWER", "BUSY", "REJECTED", "UNKNOWN"}, o)
	}
	oldContacts := map[uuid.UUID]string{}
	oldAttempts := map[uuid.UUID]string{}
	for i, o := range outcomesBefore53 {
		ct, err := contact(i, o)
		if err != nil {
			t.Fatalf("52 refused the last outcome %s: %v", o, err)
		}
		oldContacts[ct] = o
		at, err := attempt(ct, o, isTouchedBefore(o))
		if err != nil {
			t.Fatalf("52 refused the attempt outcome %s: %v", o, err)
		}
		oldAttempts[at] = o
	}
	machine, err := contact(90, "ANSWERED")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := attempt(machine, "MACHINE_ANSWERED", true); err == nil {
		t.Fatal("52 accepted an attempt outcome it should not know")
	}
	if err := exec(`UPDATE campaign_contacts SET last_outcome = 'MACHINE_ANSWERED' WHERE id = $1`, machine); err == nil {
		t.Fatal("52 accepted a last outcome it should not know")
	}

	if err := goose.UpToContext(ctx, db, "migrations", 53); err != nil {
		t.Fatalf("migrating a database that already holds attempts failed: %v", err)
	}
	checkOld := func(when string) {
		t.Helper()
		for id, want := range oldAttempts {
			var got string
			var touched bool
			if err := db.QueryRowContext(ctx, `SELECT outcome, is_touched FROM campaign_attempts WHERE id = $1`, id).Scan(&got, &touched); err != nil {
				t.Fatal(err)
			}
			if got != want || touched != isTouchedBefore(want) {
				t.Errorf("%s: an existing %s attempt reads %s (touched %v)", when, want, got, touched)
			}
		}
		for id, want := range oldContacts {
			var got string
			if err := db.QueryRowContext(ctx, `SELECT last_outcome FROM campaign_contacts WHERE id = $1`, id).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Errorf("%s: an existing contact with last outcome %s reads %s", when, want, got)
			}
		}
	}
	checkOld("migrated up")
	for id, want := range before {
		if got := policyOf(id); !equalJSON(got, want) {
			t.Errorf("migrated up: a stored policy changed from %v to %v; no policy is given the redial", want, got)
		}
	}

	// The new outcome is accepted where it belongs, a made-up one still is not,
	// and a campaign asks for the redial in its own policy.
	marked, err := attempt(machine, "MACHINE_ANSWERED", true)
	if err != nil {
		t.Fatalf("53 refused MACHINE_ANSWERED on an attempt: %v", err)
	}
	if err := exec(`UPDATE campaign_contacts SET last_outcome = 'MACHINE_ANSWERED', status = 'ACTIVE', attempts = 1 WHERE id = $1`, machine); err != nil {
		t.Fatalf("53 refused MACHINE_ANSWERED as a last outcome: %v", err)
	}
	if _, err := attempt(machine, "MACHINE_HEARD", true); err == nil {
		t.Error("53 accepted a made-up outcome")
	}
	if err := exec(`UPDATE campaign_contacts SET last_outcome = 'MACHINE_HEARD' WHERE id = $1`, machine); err == nil {
		t.Error("53 accepted a made-up last outcome")
	}
	redial := `{"maxAttempts": 3, "maxSystemRetries": 5,
		"retryOutcomes": ["NO_ANSWER", "MACHINE_ANSWERED", "BUSY", "REJECTED", "UNKNOWN", "TRANSIENT", "LINE_REJECTED", "ORIGINATE_FAILED"],
		"intervalSec": {"NO_ANSWER": 7200, "BUSY": 1800, "REJECTED": 86400, "UNKNOWN": 86400, "MACHINE_ANSWERED": 10800},
		"transientBackoff": {"baseSec": 300, "factor": 3, "capSec": 14400}}`
	redialID := campaignWith("redials machines", redial)
	intervalOnlyID := campaignWith("an interval and no redial", `{"maxAttempts": 2, "retryOutcomes": ["NO_ANSWER"],
		"intervalSec": {"NO_ANSWER": 3600, "MACHINE_ANSWERED": 7200}}`)

	if err := goose.DownToContext(ctx, db, "migrations", 52); err != nil {
		t.Fatalf("rolling 00053 back with MACHINE_ANSWERED rows in place failed: %v", err)
	}
	checkOld("rolled back")
	var outcome string
	var touched bool
	if err := db.QueryRowContext(ctx, `SELECT outcome, is_touched FROM campaign_attempts WHERE id = $1`, marked).Scan(&outcome, &touched); err != nil {
		t.Fatal(err)
	}
	if outcome != "ANSWERED" || !touched {
		t.Errorf("the rolled-back attempt reads %q (touched %v), want a touched ANSWERED", outcome, touched)
	}
	var last, status string
	var attempts int
	if err := db.QueryRowContext(ctx, `SELECT last_outcome, status, attempts FROM campaign_contacts WHERE id = $1`, machine).
		Scan(&last, &status, &attempts); err != nil {
		t.Fatal(err)
	}
	if last != "ANSWERED" || status != "ACTIVE" || attempts != 1 {
		t.Errorf("the rolled-back contact reads %q, %s, %d attempts; want ANSWERED, still ACTIVE, 1", last, status, attempts)
	}
	got := policyOf(redialID)
	if outcomes := jsonStrings(got["retryOutcomes"]); !slices.Equal(outcomes,
		[]string{"NO_ANSWER", "BUSY", "REJECTED", "UNKNOWN", "TRANSIENT", "LINE_REJECTED", "ORIGINATE_FAILED"}) {
		t.Errorf("the rolled-back policy retries %v, want MACHINE_ANSWERED gone and the order kept", outcomes)
	}
	if intervals, _ := got["intervalSec"].(map[string]any); !slices.Equal(slices.Sorted(maps.Keys(intervals)),
		[]string{"BUSY", "NO_ANSWER", "REJECTED", "UNKNOWN"}) || intervals["NO_ANSWER"] != float64(7200) {
		t.Errorf("the rolled-back policy's intervals are %v, want MACHINE_ANSWERED gone and the rest kept", intervals)
	}
	if got["maxAttempts"] != float64(3) || got["transientBackoff"] == nil {
		t.Errorf("the rolled-back policy lost a field: %v", got)
	}
	only := policyOf(intervalOnlyID)
	if intervals, _ := only["intervalSec"].(map[string]any); len(intervals) != 1 || intervals["NO_ANSWER"] != float64(3600) {
		t.Errorf("a policy with only the interval: %v, want MACHINE_ANSWERED's interval gone", only["intervalSec"])
	}
	if outcomes := jsonStrings(only["retryOutcomes"]); !slices.Equal(outcomes, []string{"NO_ANSWER"}) {
		t.Errorf("a policy with only the interval retries %v, want it left as [NO_ANSWER]", outcomes)
	}
	for id, want := range before {
		if got := policyOf(id); !equalJSON(got, want) {
			t.Errorf("rolled back: a policy that never named the outcome changed from %v to %v", want, got)
		}
	}
	if _, err := attempt(machine, "MACHINE_ANSWERED", true); err == nil {
		t.Error("the rollback left a CHECK that accepts MACHINE_ANSWERED")
	}

	if err := goose.UpToContext(ctx, db, "migrations", 53); err != nil {
		t.Fatalf("migrating forward again failed: %v", err)
	}
	checkOld("migrated forward again")
}

// jsonStrings reads a JSON array of strings; anything else is nil.
func jsonStrings(v any) []string {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, e := range arr {
		s, _ := e.(string)
		out = append(out, s)
	}
	return out
}

// equalJSON compares two decoded JSON values.
func equalJSON(a, b any) bool {
	x, err1 := json.Marshal(a)
	y, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && string(x) == string(y)
}
