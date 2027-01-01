// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pressly/goose/v3"
)

// 00057 adds the owner a campaign's Start or last Resume writes. A database
// that already holds campaigns in every status gets no owner on any of them,
// and an instance with no id keeps admitting the RUNNING one while an instance
// with an id admits none of them.
func TestMigrationLeavesExistingCampaignsWithNoOwner(t *testing.T) {
	dsn := scratchDB(t)
	db := openScratch(t, dsn)
	gooseFor(t)
	ctx := context.Background()
	if err := goose.UpToContext(ctx, db, "migrations", 56); err != nil {
		t.Fatalf("migrating to 56 failed: %v", err)
	}

	didID := uuid.Must(uuid.NewV7())
	if _, err := db.ExecContext(ctx, `INSERT INTO dids (id, number, language, allow_inbound, allow_outbound)
	      VALUES ($1, '95304', 'en', false, true)`, didID); err != nil {
		t.Fatalf("seed did: %v", err)
	}
	ids := map[string]uuid.UUID{}
	for _, status := range []string{"DRAFT", "RUNNING", "PAUSED", "COMPLETED", "CANCELLED"} {
		id := uuid.Must(uuid.NewV7())
		ids[status] = id
		var pauseReason any
		var finishedAt any
		switch status {
		case "PAUSED":
			pauseReason = "MANUAL"
		case "COMPLETED", "CANCELLED":
			finishedAt = time.Now()
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO campaigns (id, name, did_id, status, pause_reason,
		          time_zone, calling_window, max_concurrent, ring_timeout_sec, retry_policy, finished_at)
		      VALUES ($1, $2, $3, $4, $5, 'UTC', '{}', 1, 30, '{}', $6)`,
			id, "before-"+status, didID, status, pauseReason, finishedAt); err != nil {
			t.Fatalf("seed %s campaign: %v", status, err)
		}
	}

	if err := goose.UpToContext(ctx, db, "migrations", 57); err != nil {
		t.Fatalf("migrating a database that already holds campaigns failed: %v", err)
	}
	for status, id := range ids {
		var owner *string
		if err := db.QueryRowContext(ctx, `SELECT owner_instance_id FROM campaigns WHERE id = $1`, id).Scan(&owner); err != nil {
			t.Fatalf("read %s campaign's owner: %v", status, err)
		}
		if owner != nil {
			t.Errorf("the %s campaign has owner %q, want NULL: no existing row may be rewritten", status, *owner)
		}
	}

	// The store reads the schema of today, which has columns later than 57.
	if err := goose.UpContext(ctx, db, "migrations"); err != nil {
		t.Fatalf("migrating to the latest failed: %v", err)
	}
	st, err := Open(ctx, dsn, 4)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(st.Close)
	idsOf := func(instanceID string) map[uuid.UUID]bool {
		t.Helper()
		other := *st
		other.InstanceID = instanceID
		rows, err := other.Dialer().RunningCampaigns(ctx)
		if err != nil {
			t.Fatalf("running campaigns for %q: %v", instanceID, err)
		}
		out := map[uuid.UUID]bool{}
		for _, c := range rows {
			out[c.ID] = true
		}
		return out
	}
	if got := idsOf(""); len(got) != 1 || !got[ids["RUNNING"]] {
		t.Errorf("an instance with no id admits %v, want only the RUNNING campaign %s", got, ids["RUNNING"])
	}
	if got := idsOf("sw1"); len(got) != 0 {
		t.Errorf("an instance with an id admits %v, want none of the old campaigns", got)
	}
}
