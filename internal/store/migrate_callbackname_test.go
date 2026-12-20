// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"database/sql"
	"testing"

	"github.com/pressly/goose/v3"
)

// 00056 adds callbacks.caller_name, nullable with no default (#135). A
// database that already holds callbacks keeps them with no name; the Down
// removes the column, and the Up runs again cleanly. After that a row can
// carry the caller's name.
//
// The helpers come from migrate_test.go: scratchDB, openScratch and gooseFor.
func TestMigrationAddsTheCallerNameToCallbacks(t *testing.T) {
	dsn := scratchDB(t)
	db := openScratch(t, dsn)
	gooseFor(t)
	ctx := context.Background()

	if err := goose.UpToContext(ctx, db, "migrations", 55); err != nil {
		t.Fatalf("migrating to 55 failed: %v", err)
	}

	old := []struct {
		id, phone, message string
	}{
		{"11111111-1111-1111-1111-111111111111", "13800138000", "宽带报修，请明天回电"},
		{"22222222-2222-2222-2222-222222222222", "13900139000", "Please call me back"},
	}
	for _, row := range old {
		if _, err := db.ExecContext(ctx,
			`INSERT INTO callbacks (id, phone_number, message) VALUES ($1, $2, $3)`,
			row.id, row.phone, row.message); err != nil {
			t.Fatalf("seed callback %s: %v", row.id, err)
		}
	}

	if err := goose.UpToContext(ctx, db, "migrations", 56); err != nil {
		t.Fatalf("migrating a database that holds callbacks to 56 failed: %v", err)
	}
	oldRowsHaveNoName := func(stage string) {
		t.Helper()
		for _, row := range old {
			var name sql.NullString
			if err := db.QueryRowContext(ctx,
				`SELECT caller_name FROM callbacks WHERE id = $1`, row.id).Scan(&name); err != nil {
				t.Fatalf("%s: read callback %s: %v", stage, row.id, err)
			}
			if name.Valid {
				t.Errorf("%s: old callback %s has caller_name %q, want NULL", stage, row.id, name.String)
			}
		}
	}
	oldRowsHaveNoName("up")

	if err := goose.DownToContext(ctx, db, "migrations", 55); err != nil {
		t.Fatalf("rolling 00056 back failed: %v", err)
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM callbacks`).Scan(&count); err != nil {
		t.Fatalf("count callbacks after rolling back: %v", err)
	}
	if count != len(old) {
		t.Errorf("after rolling back, %d callbacks remain, want %d", count, len(old))
	}
	var leftover sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT caller_name FROM callbacks LIMIT 1`).Scan(&leftover); err == nil {
		t.Error("caller_name still exists after rolling 00056 back")
	}

	if err := goose.UpToContext(ctx, db, "migrations", 56); err != nil {
		t.Fatalf("re-applying 00056 failed: %v", err)
	}
	oldRowsHaveNoName("up again")

	const namedID = "33333333-3333-3333-3333-333333333333"
	if _, err := db.ExecContext(ctx,
		`INSERT INTO callbacks (id, phone_number, message, caller_name) VALUES ($1, '13700137000', '宽带报修', '张伟')`,
		namedID); err != nil {
		t.Fatalf("insert a callback with a caller name: %v", err)
	}
	var got string
	if err := db.QueryRowContext(ctx,
		`SELECT caller_name FROM callbacks WHERE id = $1`, namedID).Scan(&got); err != nil {
		t.Fatalf("read the named callback: %v", err)
	}
	if got != "张伟" {
		t.Errorf("caller_name = %q, want 张伟", got)
	}
}
