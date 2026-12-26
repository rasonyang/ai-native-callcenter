// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/rasonyang/ai-native-callcenter/internal/agents"
	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/sipsession"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/store/queries"
	"github.com/rasonyang/ai-native-callcenter/internal/testdb"
)

// #1113: PUT /users/{userId} never answers 503 for a change that is saved.
// Through the real route on a real PostgreSQL, where only the read of the
// account fails.
func TestAnEditWhoseAccountCannotBeReadBackIsNotSaved(t *testing.T) {
	ctx := context.Background()
	var failing *testdb.FailingQuery
	var agentSvc *agents.Service
	f := newFixtureWithStore(t, func(st *store.Store, d *Deps) {
		pool, q := testdb.PoolWithFailingQuery(t, st.Pool.Config().ConnString(), "GetAccount")
		failing = q
		d.Accounts = (&store.Store{Pool: pool, Queries: queries.New(pool)}).Accounts()
		sw := &logoutSwitchRecorder{}
		agentSvc = agents.NewService(st.Agents(), sw, d.Hub)
		d.Agents = agentSvc
		d.Catalog = catalog.NewService(st.Catalog(), nil, st.Catalog())
		d.SIPSessions = sipsession.New(st.SIPSessions(), agentSvc, sw, sipsession.Config{
			SIPDomain: "aicc.test", WSSURL: "wss://aicc.test:7443/", Profile: "internal",
		}, nil, nil)
	})
	admin := f.seedAdmin()
	id := f.agent.agentID
	extension, err := agentSvc.BoundExtensionFor(ctx, id)
	if err != nil {
		t.Fatalf("bound extension: %v", err)
	}
	for _, path := range []string{"/agent/sip-session", "/agent/login", "/agent/ready"} {
		if path == "/agent/login" {
			agentSvc.ObserveDevice(ctx, extension, agents.SignalRegistered)
		}
		if got := f.do(call{method: http.MethodPost, path: path, cookie: f.agent.cookie}); got.status != http.StatusOK {
			t.Fatalf("POST %s: status %d: %.200s", path, got.status, got.body)
		}
	}
	put := func(username, role, status string) reply {
		return f.do(call{method: http.MethodPut, path: "/users/" + f.agent.userID.String(), cookie: admin,
			body: map[string]string{"username": username, "displayName": "mina", "role": role, "status": status}})
	}
	stateIs := func(when, username, role, status string, isSignedIn bool) {
		t.Helper()
		account, err := f.st.Accounts().Get(ctx, f.agent.userID)
		if err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		if account.Username != username || account.Role != role || account.Status != status {
			t.Errorf("%s: the account is %s %s %s, want %s %s %s", when,
				account.Username, account.Role, account.Status, username, role, status)
		}
		if p := storedPresence(t, agentSvc, id); p.IsLoggedOut() == isSignedIn {
			t.Errorf("%s: signed in = %v, want %v", when, !p.IsLoggedOut(), isSignedIn)
		}
		_, err = f.st.SIPSessions().Get(ctx, id)
		if err != nil && !errors.Is(err, store.ErrNoSIPSession) {
			t.Fatalf("%s: read the phone credential: %v", when, err)
		}
		if (err == nil) != isSignedIn {
			t.Errorf("%s: has a phone credential = %v, want %v", when, err == nil, isSignedIn)
		}
	}

	failing.Store(true)
	got := put("mina", "AGENT", "SUSPENDED")
	expectStorageDown(t, "suspend", got.status, got.body)
	stateIs("after the suspension that failed", "mina", "AGENT", "ACTIVE", true)
	got = put("wilhelmina", "SUPERVISOR", "ACTIVE")
	expectStorageDown(t, "a new username and role", got.status, got.body)
	stateIs("after the edit that failed", "mina", "AGENT", "ACTIVE", true)
	failing.Store(false)

	// Control: an edit that succeeds answers the new values with the phone.
	got = put("wilhelmina", "SUPERVISOR", "ACTIVE")
	var user api.User
	if err := json.Unmarshal(got.body, &user); err != nil || got.status != http.StatusOK {
		t.Fatalf("a new username and role: %d %.200s (%v), want 200", got.status, got.body, err)
	}
	if user.Username != "wilhelmina" || user.Role != "SUPERVISOR" || user.AgentID == nil || *user.AgentID != id ||
		user.ExtensionNumber == nil || *user.ExtensionNumber != extension {
		t.Errorf("the answer is %.300s, want the new values, agent %s and phone %s", got.body, id, extension)
	}
	stateIs("after the edit", "wilhelmina", "SUPERVISOR", "ACTIVE", true)

	if got := put("wilhelmina", "SUPERVISOR", "SUSPENDED"); got.status != http.StatusOK {
		t.Fatalf("suspend: %d %.200s, want 200", got.status, got.body)
	}
	stateIs("after the suspension", "wilhelmina", "SUPERVISOR", "SUSPENDED", false)
}
