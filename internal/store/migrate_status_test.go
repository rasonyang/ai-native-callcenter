// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"testing"
)

// MigrationStatus is what `aicc doctor` runs against a live deployment, so the
// property that matters most is that asking changes nothing — above all on a
// database nobody has migrated, where goose's own readers would create the
// version table.

func statusStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(context.Background(), scratchDB(t), 2)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(st.Close)
	return st
}

func versionTableExists(t *testing.T, st *Store) bool {
	t.Helper()
	var exists bool
	if err := st.Pool.QueryRow(context.Background(),
		`SELECT to_regclass('goose_db_version') IS NOT NULL`).Scan(&exists); err != nil {
		t.Fatalf("look for goose_db_version: %v", err)
	}
	return exists
}

func TestAnUnmigratedDatabaseIsPendingAndLeftUntouched(t *testing.T) {
	st := statusStore(t)

	state, err := st.MigrationStatus(context.Background())
	if err != nil {
		t.Fatalf("migration status: %v", err)
	}
	if state.DBVersion != 0 || !state.HasPending || state.LatestVersion == 0 {
		t.Fatalf("want 0/<latest> pending, got %+v", state)
	}
	if versionTableExists(t, st) {
		t.Fatal("asking for the status created goose_db_version")
	}
}

func TestAMigratedDatabaseIsCurrent(t *testing.T) {
	st := statusStore(t)
	ctx := context.Background()
	if err := st.Migrate(ctx, nil, nil); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	state, err := st.MigrationStatus(ctx)
	if err != nil {
		t.Fatalf("migration status: %v", err)
	}
	if state.HasPending || state.DBVersion != state.LatestVersion || state.DBVersion == 0 {
		t.Fatalf("want current and nothing pending, got %+v", state)
	}
}

// A database a newer binary migrated is ahead of this one. That is not
// pending — there is nothing this binary could apply — and the version says
// by how much.
func TestADatabaseANewerBinaryMigratedIsAheadNotPending(t *testing.T) {
	st := statusStore(t)
	ctx := context.Background()
	if err := st.Migrate(ctx, nil, nil); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if _, err := st.Pool.Exec(ctx,
		`INSERT INTO goose_db_version (version_id, is_applied) VALUES (99999, true)`); err != nil {
		t.Fatalf("record a future migration: %v", err)
	}

	state, err := st.MigrationStatus(ctx)
	if err != nil {
		t.Fatalf("migration status: %v", err)
	}
	if state.HasPending || state.DBVersion != 99999 || state.LatestVersion >= state.DBVersion {
		t.Fatalf("want ahead and nothing pending, got %+v", state)
	}
}

func statusStoreAt(t *testing.T, dsn string) *Store {
	t.Helper()
	st, err := Open(context.Background(), dsn, 2)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(st.Close)
	return st
}

func versionTableCount(t *testing.T, st *Store) int {
	t.Helper()
	var n int
	if err := st.Pool.QueryRow(context.Background(),
		`SELECT count(*) FROM pg_tables WHERE tablename = 'goose_db_version'`).Scan(&n); err != nil {
		t.Fatalf("count version tables: %v", err)
	}
	return n
}

// When goose_db_version lives further down the search_path, MigrationStatus
// must still report its real version — current or ahead — without creating a
// second table in the first schema.
func TestMigrationStatusFindsTheVersionTableAnywhereOnTheSearchPath(t *testing.T) {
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

			if c.before != "" {
				run(c.before)
			}
			installed := statusStoreAt(t, dsnWithSearchPath(t, dsn, c.installPath))
			if err := installed.Migrate(ctx, nil, nil); err != nil {
				t.Fatalf("migrate with search_path %q: %v", c.installPath, err)
			}
			run(c.after)

			st := statusStoreAt(t, dsnWithSearchPath(t, dsn, c.atPath))
			state, err := st.MigrationStatus(ctx)
			if err != nil {
				t.Fatalf("migration status: %v", err)
			}
			if state.HasPending || state.DBVersion != state.LatestVersion || state.DBVersion == 0 {
				t.Errorf("want current (%d) and nothing pending, got %+v", state.LatestVersion, state)
			}
			if tables := versionTableCount(t, st); tables != 1 {
				t.Errorf("%d version tables after asking, want 1", tables)
			}

			if _, err := installed.Pool.Exec(ctx,
				`INSERT INTO goose_db_version (version_id, is_applied) VALUES (99999, true)`); err != nil {
				t.Fatalf("record a future migration: %v", err)
			}
			ahead, err := st.MigrationStatus(ctx)
			if err != nil {
				t.Fatalf("migration status (ahead): %v", err)
			}
			if ahead.HasPending || ahead.DBVersion != 99999 || ahead.DBVersion <= ahead.LatestVersion {
				t.Errorf("want ahead (99999 > %d) and nothing pending, got %+v", ahead.LatestVersion, ahead)
			}
			if tables := versionTableCount(t, st); tables != 1 {
				t.Errorf("%d version tables after asking (ahead), want 1", tables)
			}
		})
	}
}

// On an unmigrated database with another schema in front of public, asking
// must still report version 0 pending and leave no version table in any schema.
func TestAnUnmigratedDatabaseWithAnotherSchemaFirstIsLeftUntouched(t *testing.T) {
	ctx := context.Background()
	dsn := scratchDB(t)
	db := openScratch(t, dsn)
	if _, err := db.ExecContext(ctx, `CREATE SCHEMA x`); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	st := statusStoreAt(t, dsnWithSearchPath(t, dsn, `x,public`))

	state, err := st.MigrationStatus(ctx)
	if err != nil {
		t.Fatalf("migration status: %v", err)
	}
	if state.DBVersion != 0 || !state.HasPending || state.LatestVersion == 0 {
		t.Errorf("want 0/<latest> pending, got %+v", state)
	}
	if tables := versionTableCount(t, st); tables != 0 {
		t.Errorf("%d version tables created on an unmigrated database, want 0", tables)
	}
}
