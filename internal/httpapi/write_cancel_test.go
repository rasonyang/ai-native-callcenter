// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/config"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/testdb"
)

// A mutating request whose client leaves still finishes its write and records
// it; a read whose client leaves is still cancelled. These run on real
// PostgreSQL through the real router, with a lock held from a second
// connection to hold the query in flight until the test releases it.

// newWriteFixture builds the real server over a migrated scratch database,
// with only the dependencies these writes need. The admin session is written
// directly: these tests are about the router's context and the audit trail,
// not about signing in, and the shared fixture's sign-in is expensive under
// the stress load.
func newWriteFixture(t *testing.T, opts ...func(*store.Store, *Deps)) *fixture {
	t.Helper()
	dsn := testdb.ScratchDSN(t, "writecancel")
	ctx := context.Background()
	st, err := store.Open(ctx, dsn, 4)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(st.Close)
	if err := st.Migrate(ctx, nil, nil); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	cfg := config.Config{SessionCookie: "aicc_session", SessionTTL: time.Hour}
	deps := Deps{
		Auth:     auth.NewService(st.Queries, cfg.SessionTTL),
		Ledger:   st.Ledger(),
		Auditor:  st.Ledger(),
		Contacts: st.Contacts(),
		Campaigns: campaign.NewService(st.Campaigns(), nil, campaign.Env{
			DefaultCountryCode: "86",
		}).WithPlacer(canPlace(true)),
		Flows: st.Flows(),
		Keys:  APIKeys{APIKeyStore: st.APIKeys()},
	}
	for _, opt := range opts {
		opt(st, &deps)
	}
	srv := New(cfg, deps)
	return &fixture{t: t, srv: srv, st: st}
}

// seedAdminSession creates an admin account and a session row directly,
// returning the session cookie value. The router's own authenticate middleware
// resolves it against the database like any other session.
func seedAdminSession(t *testing.T, st *store.Store) string {
	t.Helper()
	ctx := context.Background()
	userID := uuid.Must(uuid.NewV7())
	if _, err := st.Pool.Exec(ctx, `
		INSERT INTO users (id, username, password_hash, display_name, role, status)
		VALUES ($1, 'root', 'unused', 'root', 'ADMIN', 'ACTIVE')`, userID); err != nil {
		t.Fatalf("create admin user: %v", err)
	}
	token := "write-cancel-test-session"
	hash := sha256.Sum256([]byte(token))
	if _, err := st.Pool.Exec(ctx, `
		INSERT INTO sessions (id, user_id, token_hash, expires_at)
		VALUES ($1, $2, $3, $4)`,
		uuid.Must(uuid.NewV7()), userID, hash[:], time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("create admin session: %v", err)
	}
	return token
}

// holdTableLock takes an exclusive lock on table from a second connection and
// returns the function that releases it. The returned function is safe to call
// more than once and runs again at cleanup.
func holdTableLock(t *testing.T, f *fixture, table string) func() {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, f.st.Pool.Config().ConnString())
	if err != nil {
		t.Fatalf("connect lock holder: %v", err)
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		_ = conn.Close(ctx)
		t.Fatalf("begin lock holder: %v", err)
	}
	if _, err := tx.Exec(ctx, "LOCK TABLE "+table+" IN ACCESS EXCLUSIVE MODE"); err != nil {
		_ = tx.Rollback(ctx)
		_ = conn.Close(ctx)
		t.Fatalf("lock %s: %v", table, err)
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			_ = tx.Rollback(context.Background())
			_ = conn.Close(context.Background())
		})
	}
	t.Cleanup(release)
	return release
}

// waitForBlockedQuery waits until PostgreSQL reports a query waiting on the
// table's lock, so the test cancels or releases only once the write or read is
// actually in flight.
func waitForBlockedQuery(t *testing.T, f *fixture, table string) {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(10 * time.Second)
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		var waiting int
		err := f.st.Pool.QueryRow(ctx, `
			SELECT count(*)
			FROM pg_locks l
			JOIN pg_class c ON c.oid = l.relation
			WHERE NOT l.granted
			  AND c.relname = $1
			  AND c.relnamespace = 'public'::regnamespace`, table).Scan(&waiting)
		if err != nil {
			t.Fatalf("observe pg_locks on %s: %v", table, err)
		}
		if waiting > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no query blocked on %s within 10s", table)
		}
		<-ticker.C
	}
}

type inflightRequest struct {
	rec    *httptest.ResponseRecorder
	cancel context.CancelFunc
	done   <-chan struct{}
}

// startRequest serves one request through router in a goroutine with a context
// the test can cancel, the way a client closing its connection cancels the
// server request.
func startRequest(t *testing.T, router http.Handler, method, path, cookie, body string) *inflightRequest {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	var req *http.Request
	if body == "" {
		req = httptest.NewRequestWithContext(ctx, method, path, nil)
	} else {
		req = httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: "aicc_session", Value: cookie})
		if method != http.MethodGet {
			req.Header.Set(csrfHeader, "1")
		}
	}
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		router.ServeHTTP(rec, req)
	}()
	return &inflightRequest{rec: rec, cancel: cancel, done: done}
}

// assertWriteSurvivesDisconnect blocks one mutating request on a table lock,
// cancels its client, releases the lock, and asserts that the handler answered
// 201, the row exists and the audit row exists.
func assertWriteSurvivesDisconnect(t *testing.T, f *fixture, admin, table, path, body,
	action, rowSQL string, rowArgs ...any) {
	t.Helper()
	release := holdTableLock(t, f, table)
	req := startRequest(t, f.srv.router(), http.MethodPost, path, admin, body)
	waitForBlockedQuery(t, f, table)

	req.cancel()
	// A handler still on the client's context returns here; wait for it so the
	// release cannot complete the write under a 2xx answer. A detached handler
	// stays blocked, bounded by the 30-second middleware timeout.
	select {
	case <-req.done:
	case <-time.After(300 * time.Millisecond):
	}
	release()

	select {
	case <-req.done:
	case <-time.After(10 * time.Second):
		t.Fatal("the write did not finish after the lock was released")
	}
	if req.rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201: %s", req.rec.Code, req.rec.Body)
	}
	var rows int
	if err := f.st.Pool.QueryRow(context.Background(), rowSQL, rowArgs...).Scan(&rows); err != nil {
		t.Fatalf("read the written row: %v", err)
	}
	if rows != 1 {
		t.Errorf("written rows = %d, want 1", rows)
	}
	var audits int
	if err := f.st.Pool.QueryRow(context.Background(),
		`SELECT count(*) FROM audit_logs WHERE action = $1`, action).Scan(&audits); err != nil {
		t.Fatalf("read the audit rows: %v", err)
	}
	if audits != 1 {
		t.Errorf("audit rows = %d, want 1 for %s", audits, action)
	}
}

func TestAContactWriteOutlivesTheClient(t *testing.T) {
	f := newWriteFixture(t)
	admin := seedAdminSession(t, f.st)
	assertWriteSurvivesDisconnect(t, f, admin,
		"contacts", "/api/v1/contacts", `{"phoneNumber":"+8613900000281","name":"Walkaway"}`,
		"POST /api/v1/contacts",
		`SELECT count(*) FROM contacts WHERE phone_number = $1`, "+8613900000281")
}

func TestACatalogWriteOutlivesTheClient(t *testing.T) {
	f := newWriteFixture(t, func(st *store.Store, d *Deps) {
		d.Catalog = catalog.NewService(st.Catalog(), nil, st.Catalog())
	})
	admin := seedAdminSession(t, f.st)
	assertWriteSurvivesDisconnect(t, f, admin,
		"extensions", "/api/v1/extensions", `{"number":"1099","password":"secret1"}`,
		"POST /api/v1/extensions",
		`SELECT count(*) FROM extensions WHERE number = $1`, "1099")
}

func TestACampaignWriteOutlivesTheClient(t *testing.T) {
	f := newWriteFixture(t)
	admin := seedAdminSession(t, f.st)
	didID, _ := campaignDID(t, f.st, "95081", false)
	body, err := json.Marshal(campaignBody(didID, nil))
	if err != nil {
		t.Fatal(err)
	}
	assertWriteSurvivesDisconnect(t, f, admin,
		"campaigns", "/api/v1/campaigns", string(body),
		"POST /api/v1/campaigns",
		`SELECT count(*) FROM campaigns WHERE name = $1`, "Autumn follow-up")
}

func TestABlockedReadIsCancelledWhenTheClientLeaves(t *testing.T) {
	f := newWriteFixture(t)
	admin := seedAdminSession(t, f.st)
	release := holdTableLock(t, f, "contacts")
	req := startRequest(t, f.srv.router(), http.MethodGet, "/api/v1/contacts", admin, "")
	waitForBlockedQuery(t, f, "contacts")

	req.cancel()
	select {
	case <-req.done:
	case <-time.After(5 * time.Second):
		release()
		t.Fatal("a blocked read kept running after its client left")
	}
	release()
	if req.rec.Code == http.StatusOK {
		t.Errorf("the cancelled read answered %d, want an error", req.rec.Code)
	}
}

func TestAWriteStillBlockedEndsAtTheTimeout(t *testing.T) {
	t.Parallel()
	const budget = 80 * time.Millisecond
	ctxErr := make(chan error, 1)
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
		ctxErr <- r.Context().Err()
	})
	// The router mounts mutatingRequestContext before middleware.Timeout, so
	// Timeout is inside it and still bounds the detached context.
	handler := mutatingRequestContext(middleware.Timeout(budget)(next))

	req := httptest.NewRequest(http.MethodPost, "/api/v1/contacts", nil)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(rec, req)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the write outlived the middleware timeout")
	}
	select {
	case err := <-ctxErr:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("handler context error = %v, want DeadlineExceeded", err)
		}
	default:
		t.Fatal("the handler never saw its context end")
	}
	if rec.Code != http.StatusGatewayTimeout {
		t.Errorf("status = %d, want 504", rec.Code)
	}
}
