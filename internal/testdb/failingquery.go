// SPDX-License-Identifier: Apache-2.0

package testdb

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// FailingQuery makes one named query fail while it is on, before the query
// reaches the server. Every other query runs.
type FailingQuery struct {
	atomic.Bool
	marker string
}

// TraceQueryStart implements pgx.QueryTracer: the query runs on the context it
// returns.
func (f *FailingQuery) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	if !f.Load() || !strings.Contains(q.SQL, f.marker) {
		return ctx
	}
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	return ctx
}

// TraceQueryEnd implements pgx.QueryTracer.
func (f *FailingQuery) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// PoolWithFailingQuery opens a pool on dsn whose sqlc query of the given name
// can be made to fail.
func PoolWithFailingQuery(t testing.TB, dsn, name string) (*pgxpool.Pool, *FailingQuery) {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse the database url: %v", err)
	}
	failing := &FailingQuery{marker: "-- name: " + name + " "}
	cfg.ConnConfig.Tracer = failing
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("open a pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool, failing
}
