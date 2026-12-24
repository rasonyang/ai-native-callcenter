// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/pressly/goose/v3"
)

// 00059 stores which instance carries an agent's call. A database with agents
// in every state keeps them as they are, with no call stored for any.
func TestMigrationAddsNoStoredCallToAnyAgentState(t *testing.T) {
	dsn := scratchDB(t)
	db := openScratch(t, dsn)
	gooseFor(t)
	ctx := context.Background()
	if err := goose.UpToContext(ctx, db, "migrations", 58); err != nil {
		t.Fatalf("migrating to 58 failed: %v", err)
	}

	callID := uuid.Must(uuid.NewV7())
	rows := []struct {
		name, state  string
		reason, ext  *string
		wrapUp, last *uuid.UUID
	}{
		{name: "out", state: "LOGGED_OUT"},
		{name: "ready", state: "READY", ext: new("1001")},
		{name: "break", state: "NOT_READY", reason: new("BREAK"), ext: new("1002")},
		{name: "wrapup", state: "NOT_READY", reason: new("AFTER_CALL_WORK"), ext: new("1003"), wrapUp: &callID, last: &callID},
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
		if _, err := db.ExecContext(ctx, `INSERT INTO agent_states
		      (agent_id, state, reason, extension_number, wrap_up_call_id, last_wrap_up_call_id)
		      VALUES ($1, $2, $3, $4, $5, $6)`, agentID, r.state, r.reason, r.ext, r.wrapUp, r.last); err != nil {
			t.Fatalf("seed state %s: %v", r.name, err)
		}
	}

	check := func(when string) {
		t.Helper()
		for _, r := range rows {
			var isSame bool
			if err := db.QueryRowContext(ctx, `SELECT state = $2 AND reason IS NOT DISTINCT FROM $3
			        AND extension_number IS NOT DISTINCT FROM $4 AND wrap_up_call_id IS NOT DISTINCT FROM $5
			        AND last_wrap_up_call_id IS NOT DISTINCT FROM $6
			      FROM agent_states WHERE agent_id = $1`,
				ids[r.name], r.state, r.reason, r.ext, r.wrapUp, r.last).Scan(&isSame); err != nil || !isSame {
				t.Errorf("%s: the %s row changed (%v)", when, r.name, err)
			}
		}
	}
	upAndCheck := func(when string) {
		t.Helper()
		if err := goose.UpToContext(ctx, db, "migrations", 59); err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		check(when)
		var stored int
		if err := db.QueryRowContext(ctx,
			`SELECT count(*) FROM agent_states WHERE on_call_instance_id IS NOT NULL`).Scan(&stored); err != nil || stored != 0 {
			t.Errorf("%s: %d rows have a stored call (%v), want none", when, stored, err)
		}
	}

	upAndCheck("up")
	// A call stored when the migration is taken back goes with the column.
	if _, err := db.ExecContext(ctx, `UPDATE agent_states SET on_call_instance_id = 'one' WHERE agent_id = $1`,
		ids["ready"]); err != nil {
		t.Fatal(err)
	}
	if err := goose.DownToContext(ctx, db, "migrations", 58); err != nil {
		t.Fatalf("down: %v", err)
	}
	check("down")
	upAndCheck("up again")
}

// 00061 turns the one stored instance into a set. A stored id is carried over in
// both directions, and nothing else in a row changes.
func TestMigrationCarriesTheStoredCallIntoTheSet(t *testing.T) {
	dsn := scratchDB(t)
	db := openScratch(t, dsn)
	gooseFor(t)
	ctx := context.Background()
	if err := goose.UpToContext(ctx, db, "migrations", 60); err != nil {
		t.Fatalf("migrating to 60 failed: %v", err)
	}

	stored := map[uuid.UUID]string{}
	for i, row := range []string{
		`'LOGGED_OUT', NULL, NULL, NULL, NULL`,
		`'READY', NULL, '1001', NULL, NULL`,
		`'NOT_READY', 'BREAK', '1002', NULL, gen_random_uuid()`,
		`'NOT_READY', 'AFTER_CALL_WORK', '1003', gen_random_uuid(), gen_random_uuid()`,
	} {
		for _, instance := range []string{"", "one"} {
			userID, agentID := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
			name := fmt.Sprintf("agent-%d%s", i, instance)
			stored[agentID] = instance
			for _, seed := range []struct {
				sql  string
				args []any
			}{
				{`INSERT INTO users (id, username, password_hash, display_name, role) VALUES ($1, $2::text, 'x', $2::text, 'AGENT')`,
					[]any{userID, name}},
				{`INSERT INTO agents (id, user_id, callcenter_name) VALUES ($1, $2, $3)`, []any{agentID, userID, name}},
				{`INSERT INTO agent_states (agent_id, on_call_instance_id, entered_at,
				      state, reason, extension_number, wrap_up_call_id, last_wrap_up_call_id)
				  VALUES ($1, NULLIF($2, ''), now() - interval '1 hour', ` + row + `)`, []any{agentID, instance}},
			} {
				if _, err := db.ExecContext(ctx, seed.sql, seed.args...); err != nil {
					t.Fatalf("seed %s: %v", name, err)
				}
			}
		}
	}

	// rest is every row without the column the migration changes.
	rest := func() string {
		t.Helper()
		var out string
		if err := db.QueryRowContext(ctx, `SELECT jsonb_agg(to_jsonb(s) - 'on_call_instance_id' - 'on_call_instance_ids'
		      ORDER BY agent_id)::text FROM agent_states s`).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := rest()
	check := func(when, column string) {
		t.Helper()
		if after := rest(); after != before {
			t.Errorf("%s: the rows changed:\n got %s\nwant %s", when, after, before)
		}
		for agentID, want := range stored {
			var got string
			if err := db.QueryRowContext(ctx, `SELECT `+column+` FROM agent_states WHERE agent_id = $1`,
				agentID).Scan(&got); err != nil || got != want {
				t.Errorf("%s: stored call = %q (%v), want %q", when, got, err, want)
			}
		}
	}
	const set, single = `array_to_string(on_call_instance_ids, ',')`, `COALESCE(on_call_instance_id, '')`
	for _, step := range []struct {
		when, column string
		migrate      func() error
	}{
		{"up", set, func() error { return goose.UpToContext(ctx, db, "migrations", 61) }},
		{"down", single, func() error { return goose.DownToContext(ctx, db, "migrations", 60) }},
		{"up again", set, func() error { return goose.UpToContext(ctx, db, "migrations", 61) }},
	} {
		if err := step.migrate(); err != nil {
			t.Fatalf("%s: %v", step.when, err)
		}
		check(step.when, step.column)
	}

	// A row that names two instances keeps one of them on the way down.
	if _, err := db.ExecContext(ctx, `UPDATE agent_states SET on_call_instance_ids = '{one,two}'`); err != nil {
		t.Fatal(err)
	}
	if err := goose.DownToContext(ctx, db, "migrations", 60); err != nil {
		t.Fatalf("down with two instances: %v", err)
	}
	var kept int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM agent_states
	      WHERE on_call_instance_id IN ('one', 'two')`).Scan(&kept); err != nil || kept != len(stored) {
		t.Errorf("down with two instances: %d rows keep one (%v), want %d", kept, err, len(stored))
	}
}
