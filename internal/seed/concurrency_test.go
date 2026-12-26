// SPDX-License-Identifier: Apache-2.0

package seed

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/testdb"
)

// Two demo seeds started together leave exactly the rows of one demo seed,
// because the startup lock makes the second wait and then find the work done.
func TestTwoDemoSeedsStartedTogetherLeaveOneSeed(t *testing.T) {
	ctx := context.Background()
	// One fixed clock for both the baseline and the concurrent seeds: Demo's
	// history leaves out calls that have not happened yet, so row counts made
	// seconds apart would depend on the time of day.
	now := time.Date(2026, 8, 14, 17, 0, 0, 0, time.UTC)

	baseline := seededStore(t)
	if err := demoAt(ctx, baseline, quietLog(), DefaultPassword, now); err != nil {
		t.Fatalf("baseline seed: %v", err)
	}
	want := seedRows(t, baseline)

	dsn := testdb.ScratchDSN(t, "seedtogether")
	const n = 2
	stores := make([]*store.Store, n)
	for i := range stores {
		st, err := store.Open(ctx, dsn, 4)
		if err != nil {
			t.Fatalf("open store %d: %v", i, err)
		}
		stores[i] = st
		t.Cleanup(st.Close)
	}
	start := make(chan struct{})
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i, st := range stores {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs[i] = st.Migrate(ctx, nil, func(ctx context.Context) error {
				return demoAt(ctx, st, quietLog(), DefaultPassword, now)
			})
		}()
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("seed %d: %v", i, err)
		}
	}
	if t.Failed() {
		return
	}
	got := seedRows(t, stores[0])
	for table, wantN := range want {
		if got[table] != wantN {
			t.Errorf("%s: %d rows after two seeds together, want %d from one seed", table, got[table], wantN)
		}
	}
}

func seedRows(t *testing.T, st *store.Store) map[string]int {
	t.Helper()
	out := map[string]int{}
	for _, table := range []string{"cdrs", "agent_state_logs", "queue_events"} {
		var n int
		if err := st.Pool.QueryRow(context.Background(), "SELECT count(*) FROM "+table).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		out[table] = n
	}
	return out
}
