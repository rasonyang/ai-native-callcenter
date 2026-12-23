// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

// Migrate itself, as the server runs it, rather than goose's package functions.

func migratedStore(t *testing.T) *Store {
	t.Helper()
	st := lockStore(t, scratchDB(t))
	if err := st.Migrate(context.Background(), nil, nil); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return st
}

// Two different databases: the startup lock serialises processes on one
// database and says nothing about these two. Under -race, a goose package
// variable that either writes is a report.
func TestTwoMigrationsAtOnce(t *testing.T) {
	for i := range 2 {
		st := lockStore(t, scratchDB(t))
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			if err := st.Migrate(context.Background(), nil, nil); err != nil {
				t.Fatalf("migrate: %v", err)
			}
		})
	}
}

// A migration below the database's version that was never applied is not
// slipped in behind the later ones: the server refuses to start.
func TestMigrateRefusesAMissingOlderMigration(t *testing.T) {
	st := migratedStore(t)
	ctx := context.Background()
	if _, err := st.Pool.Exec(ctx, `DELETE FROM goose_db_version WHERE version_id = 5`); err != nil {
		t.Fatalf("forget a migration: %v", err)
	}
	before, _ := appliedMigrations(t, st)

	err := st.Migrate(ctx, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("want the missing migration refused, got %v", err)
	}
	if after, _ := appliedMigrations(t, st); after != before {
		t.Errorf("%d migrations recorded after the refusal, want %d", after, before)
	}
}

// The server refuses a database a newer binary migrated before goose runs
// (checkSchema, cmd/aicc), but the commands that call Migrate with no hooks
// have no such check: on one, Migrate changes nothing and is no error.
func TestMigrateLeavesADatabaseANewerBinaryMigratedAlone(t *testing.T) {
	st := migratedStore(t)
	ctx := context.Background()
	if _, err := st.Pool.Exec(ctx,
		`INSERT INTO goose_db_version (version_id, is_applied) VALUES (99999, true)`); err != nil {
		t.Fatalf("record a future migration: %v", err)
	}
	before, _ := appliedMigrations(t, st)

	if err := st.Migrate(ctx, nil, nil); err != nil {
		t.Fatalf("migrate a database that is ahead: %v", err)
	}
	if after, _ := appliedMigrations(t, st); after != before {
		t.Errorf("%d migrations recorded, want %d", after, before)
	}
}

// searchPathLayout describes a database where goose_db_version is installed in
// one schema and later reached further down the search_path.
type searchPathLayout struct {
	name                string
	before, after       string // run before the first Migrate and after it
	installPath, atPath string // search_path of each; empty is the default
}

var searchPathLayouts = []searchPathLayout{
	{name: "a schema named after the role", after: `CREATE SCHEMA AUTHORIZATION CURRENT_USER`},
	{name: "another schema put first", after: `CREATE SCHEMA x`, atPath: `x,public`},
	{name: "a later schema that needs quoting", before: `CREATE SCHEMA "Aicc-Prod"`,
		after: `CREATE SCHEMA x`, installPath: `"Aicc-Prod"`, atPath: `x,"Aicc-Prod"`},
}

func dsnWithSearchPath(t *testing.T, dsn, searchPath string) string {
	t.Helper()
	if searchPath == "" {
		return dsn
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	q := u.Query()
	q.Set("search_path", searchPath)
	u.RawQuery = q.Encode()
	return u.String()
}

// The version table is read unqualified, wherever the search_path finds it. A
// migration has to look for it the same way: one that looked in the first
// schema only would create a second table there and replay from the start.
func TestMigrateFindsTheVersionTableAnywhereOnTheSearchPath(t *testing.T) {
	for _, c := range searchPathLayouts {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			dsn := scratchDB(t)
			db := openScratch(t, dsn)
			run := func(statement string) {
				if _, err := db.ExecContext(ctx, statement); err != nil {
					t.Fatalf("%s: %v", statement, err)
				}
			}
			migrate := func(searchPath string) {
				if err := lockStore(t, dsnWithSearchPath(t, dsn, searchPath)).Migrate(ctx, nil, nil); err != nil {
					t.Fatalf("migrate with search_path %q: %v", searchPath, err)
				}
			}

			if c.before != "" {
				run(c.before)
			}
			migrate(c.installPath)
			run(c.after)
			migrate(c.atPath)

			var tables int
			if err := db.QueryRowContext(ctx,
				`SELECT count(*) FROM pg_tables WHERE tablename = 'goose_db_version'`).Scan(&tables); err != nil {
				t.Fatalf("count version tables: %v", err)
			}
			if tables != 1 {
				t.Errorf("%d version tables, want the one it was installed with", tables)
			}
		})
	}
}
