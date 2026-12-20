// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"errors"
	"io/fs"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pressly/goose/v3"
)

func lockStore(t *testing.T, dsn string) *Store {
	t.Helper()
	st, err := Open(context.Background(), dsn, 4)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(st.Close)
	return st
}

func acquire(t *testing.T, st *Store, id string) *InstanceLock {
	t.Helper()
	lock, err := st.AcquireInstanceLock(context.Background(), id)
	if err != nil {
		t.Fatalf("AcquireInstanceLock(%q): %v", id, err)
	}
	return lock
}

func TestInstanceLockWithAndWithoutIDs(t *testing.T) {
	dsn := scratchDB(t)
	ctx := context.Background()

	t.Run("two ids both hold", func(t *testing.T) {
		one, two := lockStore(t, dsn), lockStore(t, dsn)
		l1 := acquire(t, one, "sw1")
		defer l1.Release(ctx)
		l2 := acquire(t, two, "sw2")
		defer l2.Release(ctx)
	})

	t.Run("the same id twice is refused", func(t *testing.T) {
		one, two := lockStore(t, dsn), lockStore(t, dsn)
		l1 := acquire(t, one, "sw1")
		defer l1.Release(ctx)
		l2, err := two.AcquireInstanceLock(ctx, "sw1")
		if err == nil {
			l2.Release(ctx)
			t.Fatal("a second process with the same id acquired the lock")
		}
		if !errors.Is(err, ErrInstanceLocked) {
			t.Errorf("error %v is not ErrInstanceLocked", err)
		}
		if !strings.Contains(err.Error(), `"sw1"`) {
			t.Errorf("refusal message %q does not name the id", err)
		}
	})

	t.Run("no id twice is refused", func(t *testing.T) {
		one, two := lockStore(t, dsn), lockStore(t, dsn)
		l1 := acquire(t, one, "")
		defer l1.Release(ctx)
		l2, err := two.AcquireInstanceLock(ctx, "")
		if err == nil {
			l2.Release(ctx)
			t.Fatal("a second process with no id acquired the exclusive lock")
		}
		if !errors.Is(err, ErrInstanceLocked) {
			t.Errorf("error %v is not ErrInstanceLocked", err)
		}
	})

	t.Run("no id against an id is refused in both orders", func(t *testing.T) {
		one, two := lockStore(t, dsn), lockStore(t, dsn)

		l1 := acquire(t, one, "sw1")
		if l2, err := two.AcquireInstanceLock(ctx, ""); err == nil {
			l2.Release(ctx)
			t.Fatal("no id ran beside an instance id")
		} else if !errors.Is(err, ErrInstanceLocked) {
			t.Errorf("no id beside an id: error %v is not ErrInstanceLocked", err)
		}
		l1.Release(ctx)

		l2 := acquire(t, two, "sw1")
		if l3, err := one.AcquireInstanceLock(ctx, ""); err == nil {
			l3.Release(ctx)
			t.Fatal("no id ran beside an instance id")
		} else if !errors.Is(err, ErrInstanceLocked) {
			t.Errorf("no id beside an id: error %v is not ErrInstanceLocked", err)
		}
		l2.Release(ctx)

		l1 = acquire(t, one, "")
		if l3, err := two.AcquireInstanceLock(ctx, "sw2"); err == nil {
			l3.Release(ctx)
			t.Fatal("an instance id ran beside an exclusive no-id lock")
		} else if !errors.Is(err, ErrInstanceLocked) || !strings.Contains(err.Error(), `"sw2"`) {
			t.Errorf("an id beside no id: want ErrInstanceLocked naming the id, got %v", err)
		}
		l1.Release(ctx)
	})

	t.Run("after a release the id can be taken again", func(t *testing.T) {
		one, two := lockStore(t, dsn), lockStore(t, dsn)
		l1 := acquire(t, one, "sw1")
		l1.Release(ctx)
		l2 := acquire(t, two, "sw1")
		l2.Release(ctx)
	})

	t.Run("a failed per-id lock releases the shared one", func(t *testing.T) {
		one, two, three := lockStore(t, dsn), lockStore(t, dsn), lockStore(t, dsn)
		l1 := acquire(t, one, "sw1")
		if l2, err := two.AcquireInstanceLock(ctx, "sw1"); err == nil {
			l2.Release(ctx)
			t.Fatal("the same id was acquired twice")
		}
		l1.Release(ctx)
		// If the failed attempt had kept the shared lock, the exclusive no-id
		// lock would be refused after the holder released.
		l3 := acquire(t, three, "")
		l3.Release(ctx)
	})
}

// A server with AICC_DATABASE_MAX_CONNS=2 must still start: the instance lock
// holds one pooled connection, the startup lock uses one of its own, and the
// schema check and goose take the remaining pooled connection.
func TestMigrateWorksWithAPoolOfTwoWhileTheInstanceLockIsHeld(t *testing.T) {
	for _, id := range []string{"", "sw1"} {
		name := "no id"
		if id != "" {
			name = "id " + id
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			st, err := Open(ctx, scratchDB(t), 2)
			if err != nil {
				t.Fatalf("open store with maxConns 2: %v", err)
			}
			t.Cleanup(st.Close)
			lock, err := st.AcquireInstanceLock(ctx, id)
			if err != nil {
				t.Fatalf("acquire instance lock: %v", err)
			}
			t.Cleanup(func() { lock.Release(context.Background()) })
			err = st.Migrate(ctx,
				func(ctx context.Context) error {
					state, err := st.MigrationStatus(ctx)
					if err != nil {
						return err
					}
					if state.LatestVersion == 0 {
						return errors.New("no migrations embedded")
					}
					return nil
				}, nil)
			if err != nil {
				t.Fatalf("Migrate with maxConns 2: %v", err)
			}
			state, err := st.MigrationStatus(ctx)
			if err != nil {
				t.Fatalf("migration status: %v", err)
			}
			if state.HasPending || state.DBVersion != state.LatestVersion {
				t.Fatalf("migration did not complete: %+v", state)
			}
		})
	}
}

func appliedMigrations(t *testing.T, st *Store) (int, map[int64]int) {
	t.Helper()
	rows, err := st.Pool.Query(context.Background(),
		`SELECT version_id, count(*) FROM goose_db_version WHERE is_applied AND version_id > 0 GROUP BY version_id`)
	if err != nil {
		t.Fatalf("read goose_db_version: %v", err)
	}
	defer rows.Close()
	total := 0
	perVersion := map[int64]int{}
	for rows.Next() {
		var version int64
		var n int
		if err := rows.Scan(&version, &n); err != nil {
			t.Fatalf("scan goose_db_version: %v", err)
		}
		total += n
		perVersion[version] = n
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	return total, perVersion
}

func assertEachMigrationRecordedOnce(t *testing.T, st *Store) {
	t.Helper()
	files, err := fs.Glob(migrationFS, "migrations/*.sql")
	if err != nil {
		t.Fatalf("list migrations: %v", err)
	}
	total, perVersion := appliedMigrations(t, st)
	if total != len(files) {
		t.Errorf("%d migration rows recorded, want %d (one per migration file)", total, len(files))
	}
	for version, n := range perVersion {
		if n != 1 {
			t.Errorf("migration %d recorded %d times, want once", version, n)
		}
	}
}

func concurrentMigrate(t *testing.T, dsn string) {
	t.Helper()
	const goroutines = 8
	ctx := context.Background()
	stores := make([]*Store, goroutines)
	for i := range stores {
		st, err := Open(ctx, dsn, 4)
		if err != nil {
			t.Fatalf("open store %d: %v", i, err)
		}
		stores[i] = st
		t.Cleanup(st.Close)
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, goroutines)
	for i, st := range stores {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs[i] = st.Migrate(ctx, nil, nil)
		}()
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("goroutine %d: Migrate returned %v", i, err)
		}
	}
}

func TestStartupLockSerialisesConcurrentMigrateOnAnEmptyDatabase(t *testing.T) {
	dsn := scratchDB(t)
	concurrentMigrate(t, dsn)
	st := lockStore(t, dsn)
	assertEachMigrationRecordedOnce(t, st)
}

func TestStartupLockSerialisesConcurrentMigrateOnPreviousVersionWithRows(t *testing.T) {
	dsn := scratchDB(t)
	ctx := context.Background()
	st := lockStore(t, dsn)
	state, err := st.MigrationStatus(ctx)
	if err != nil {
		t.Fatalf("migration status: %v", err)
	}
	if state.LatestVersion < 2 {
		t.Fatalf("latest migration version is %d, need one below it", state.LatestVersion)
	}
	previous := state.LatestVersion - 1
	db := openScratch(t, dsn)
	gooseFor(t)
	if err := goose.UpToContext(ctx, db, "migrations", previous); err != nil {
		t.Fatalf("migrate to previous version %d: %v", previous, err)
	}
	userID := uuid.Must(uuid.NewV7())
	if _, err := db.ExecContext(ctx,
		`INSERT INTO users (id, username, password_hash, display_name, role)
		 VALUES ($1, 'pre-existing', 'hash', 'Pre Existing', 'ADMIN')`, userID); err != nil {
		t.Fatalf("insert pre-existing row: %v", err)
	}

	concurrentMigrate(t, dsn)

	var n int
	if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM users WHERE username = 'pre-existing'`).Scan(&n); err != nil {
		t.Fatalf("read pre-existing row: %v", err)
	}
	if n != 1 {
		t.Errorf("pre-existing row count = %d, the migration lost it", n)
	}
	assertEachMigrationRecordedOnce(t, st)
}

// Migrate's lock wait ends when the context ends rather than hanging until the
// holder stops.
func TestStartupLockWaitsUntilTheContextEnds(t *testing.T) {
	dsn := scratchDB(t)
	ctx := context.Background()
	holder := lockStore(t, dsn)
	if err := holder.Migrate(ctx, nil, nil); err != nil {
		t.Fatalf("migrate the scratch database first: %v", err)
	}
	conn, err := holder.Pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire connection: %v", err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", startupLockKey); err != nil {
		t.Fatalf("hold startup lock: %v", err)
	}
	defer func() { _, _ = conn.Exec(ctx, "SELECT pg_advisory_unlock($1)", startupLockKey) }()

	waitCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	waiter := lockStore(t, dsn)
	start := time.Now()
	err = waiter.Migrate(waitCtx, nil, nil)
	if err == nil {
		t.Fatal("Migrate succeeded while the startup lock was held")
	}
	if waitCtx.Err() == nil {
		t.Errorf("Migrate returned %v before the context ended", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("Migrate took %s to give up on a 200ms context", elapsed)
	}
}
