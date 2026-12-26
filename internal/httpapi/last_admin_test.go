// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// #1101: two administrators suspend each other at once, through the real route
// and a real database. Both rows are held until both requests wait for them,
// so both are past authentication and neither has written.
func TestTwoAdministratorsWhoSuspendEachOtherAtOnceLeaveOne(t *testing.T) {
	f, hub := fixtureWithHub(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	type admin struct {
		userID         uuid.UUID
		name, cookie   string
		stream         *httpStream
		suspendedReply chan reply // the answer to the request that suspends this one
	}
	admins := []*admin{{name: "ada"}, {name: "ben"}}
	for _, a := range admins {
		acct, err := f.st.Accounts().Provision(ctx, store.NewAccount{
			Username: a.name, PasswordHash: fixturePasswordHash(), DisplayName: a.name,
			Role: string(auth.RoleAdmin),
		})
		if err != nil {
			t.Fatalf("provision %s: %v", a.name, err)
		}
		a.userID, a.cookie = acct.UserID, f.signIn(a.name)
		a.stream = openHTTPStream(t, f.server.URL, call{cookie: a.cookie})
		a.suspendedReply = make(chan reply, 1)
	}
	waitForSubscribers(t, hub, 2)

	tx, err := f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM users WHERE role = 'ADMIN' FOR UPDATE`); err != nil {
		t.Fatalf("hold the administrators: %v", err)
	}
	for i, target := range admins {
		by := admins[1-i]
		go func() {
			target.suspendedReply <- f.do(call{method: http.MethodPut,
				path: "/users/" + target.userID.String(), cookie: by.cookie,
				body: map[string]string{"username": target.name, "displayName": target.name,
					"role": "ADMIN", "status": "SUSPENDED"}})
		}()
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		var waiting int
		if err := f.st.Pool.QueryRow(ctx, `
			SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND $1::int = ANY(pg_blocking_pids(pid))`,
			tx.Conn().PgConn().PID()).Scan(&waiting); err != nil {
			t.Fatalf("read the waiting sessions: %v", err)
		}
		if waiting == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d requests wait for the administrators' rows, want 2", waiting)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("let the requests go: %v", err)
	}

	var suspended, refused []*admin
	for _, a := range admins {
		switch r := <-a.suspendedReply; {
		case r.status == http.StatusOK:
			suspended = append(suspended, a)
		case r.status == http.StatusConflict && r.code == "LAST_ADMIN":
			refused = append(refused, a)
		default:
			t.Errorf("suspend %s: status %d (%s): %.200s", a.name, r.status, r.code, r.body)
		}
	}
	if len(suspended) != 1 || len(refused) != 1 {
		t.Fatalf("%d answered 200 and %d answered 409 LAST_ADMIN, want one of each", len(suspended), len(refused))
	}

	// The refused change touches nothing of the account it was about: its
	// session and its open stream go on. The other one's have ended.
	suspended[0].stream.waitClosed(t)
	publishBroadcast(hub, events.TypeCallbackCreated)
	refused[0].stream.waitLine(t, "CALLBACK_CREATED")
	if got := f.do(call{method: http.MethodGet, path: "/auth/me", cookie: refused[0].cookie}); got.status != http.StatusOK {
		t.Errorf("the refused account's session answers %d (%s), want 200", got.status, got.code)
	}
	if got := f.do(call{method: http.MethodGet, path: "/auth/me", cookie: suspended[0].cookie}); got.status == http.StatusOK {
		t.Error("the suspended account's session still answers 200")
	}
}
