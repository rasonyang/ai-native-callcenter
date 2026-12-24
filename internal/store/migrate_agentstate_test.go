// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/pressly/goose/v3"
)

// 00058 stores the call an agent last wrapped up and what was last heard of a
// phone. A database with agents in every state keeps them as they are, and an
// agent in after-call work can still file it.
func TestMigrationKeepsAgentStatesAndTheWrapUpUnderWay(t *testing.T) {
	dsn := scratchDB(t)
	db := openScratch(t, dsn)
	gooseFor(t)
	ctx := context.Background()
	if err := goose.UpToContext(ctx, db, "migrations", 57); err != nil {
		t.Fatalf("migrating to 57 failed: %v", err)
	}

	callID := uuid.Must(uuid.NewV7())
	rows := []struct {
		name, state string
		reason, ext *string
		wrapUp      *uuid.UUID
	}{
		{name: "out", state: "LOGGED_OUT"},
		{name: "ready", state: "READY", ext: new("1001")},
		{name: "break", state: "NOT_READY", reason: new("BREAK"), ext: new("1002")},
		{name: "lost", state: "NOT_READY", reason: new("DEVICE_LOST"), ext: new("1003")},
		{name: "wrapup", state: "NOT_READY", reason: new("AFTER_CALL_WORK"), ext: new("1004"), wrapUp: &callID},
	}
	ids := map[string]uuid.UUID{}
	for _, r := range rows {
		userID, agentID := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
		ids[r.name] = agentID
		if _, err := db.ExecContext(ctx, `INSERT INTO users (id, username, password_hash, display_name, role)
		      VALUES ($1, $2, 'x', 'agent', 'AGENT')`, userID, r.name); err != nil {
			t.Fatalf("seed user %s: %v", r.name, err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO agents (id, user_id, callcenter_name) VALUES ($1, $2, $3)`,
			agentID, userID, "agent-"+r.name); err != nil {
			t.Fatalf("seed agent %s: %v", r.name, err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO agent_states (agent_id, state, reason, extension_number, wrap_up_call_id)
		      VALUES ($1, $2, $3, $4, $5)`, agentID, r.state, r.reason, r.ext, r.wrapUp); err != nil {
			t.Fatalf("seed state %s: %v", r.name, err)
		}
	}

	check := func(when string) {
		t.Helper()
		for _, r := range rows {
			var isSame bool
			if err := db.QueryRowContext(ctx, `SELECT state = $2 AND reason IS NOT DISTINCT FROM $3
			        AND extension_number IS NOT DISTINCT FROM $4 AND wrap_up_call_id IS NOT DISTINCT FROM $5
			      FROM agent_states WHERE agent_id = $1`,
				ids[r.name], r.state, r.reason, r.ext, r.wrapUp).Scan(&isSame); err != nil || !isSame {
				t.Errorf("%s: the %s row changed (%v)", when, r.name, err)
			}
		}
	}
	upAndCheck := func(when string) {
		t.Helper()
		if err := goose.UpToContext(ctx, db, "migrations", 58); err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		check(when)
		for _, r := range rows {
			var last *uuid.UUID
			if err := db.QueryRowContext(ctx, `SELECT last_wrap_up_call_id FROM agent_states WHERE agent_id = $1`,
				ids[r.name]).Scan(&last); err != nil {
				t.Fatal(err)
			}
			if (last == nil) != (r.wrapUp == nil) || (last != nil && *last != *r.wrapUp) {
				t.Errorf("%s: the %s row's last wrap-up call is %v, want %v", when, r.name, last, r.wrapUp)
			}
		}
		var phones int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM extension_devices`).Scan(&phones); err != nil || phones != 0 {
			t.Errorf("%s: %d phones are known (%v), want none until a switch mentions one", when, phones, err)
		}
	}

	upAndCheck("up")
	if err := goose.DownToContext(ctx, db, "migrations", 57); err != nil {
		t.Fatalf("down: %v", err)
	}
	check("down")
	upAndCheck("up again")
}
