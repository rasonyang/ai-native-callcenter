// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/agents"
	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/config"
	"github.com/rasonyang/ai-native-callcenter/internal/outbound"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
)

type auditRow struct {
	actorID    *uuid.UUID
	subject    store.AuditSubject
	action     string
	targetKind string
	targetID   string
	detail     map[string]any
	ip         string
}

type fakeAuditor struct {
	mu   sync.Mutex
	rows []auditRow
}

func (f *fakeAuditor) Audit(_ context.Context, who store.AuditSubject,
	action, targetKind, targetID string, detail map[string]any, ip string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows = append(f.rows, auditRow{who.ActorID, who, action, targetKind, targetID, detail, ip})
	return nil
}

func (f *fakeAuditor) all() []auditRow {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]auditRow(nil), f.rows...)
}

// trailServer builds a router shaped like the real one — auditTrail wrapping a
// route tree — with a fixed identity standing in for the session.
func trailServer(auditor *fakeAuditor, identity auth.Identity, trusted ...netip.Prefix) http.Handler {
	s := &Server{auditor: auditor, trustedProxies: trusted}
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			next.ServeHTTP(w, req.WithContext(contextWithIdentity(req.Context(), identity)))
		})
	})
	r.Use(s.auditTrail)
	r.Post("/api/v1/queues/{queueId}/agents", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
	})
	r.Post("/api/v1/auth/change-password", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	r.Post("/api/v1/rejected", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	})
	r.Get("/api/v1/read-only", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	return r
}

func TestAuditTrail(t *testing.T) {
	t.Parallel()
	userID := uuid.Must(uuid.NewV7())
	identity := auth.Identity{UserID: userID, Role: auth.RoleAdmin}

	t.Run("a successful mutation is recorded with actor, action and target", func(t *testing.T) {
		auditor := &fakeAuditor{}
		server := trailServer(auditor, identity)

		queueID := uuid.Must(uuid.NewV7())
		req := httptest.NewRequest(http.MethodPost,
			"/api/v1/queues/"+queueID.String()+"/agents", strings.NewReader(`{"agentId":"x"}`))
		server.ServeHTTP(httptest.NewRecorder(), req)

		rows := auditor.all()
		if len(rows) != 1 {
			t.Fatalf("recorded %d rows, want 1", len(rows))
		}
		row := rows[0]
		if row.actorID == nil || *row.actorID != userID {
			t.Errorf("actor = %v, want the signed-in user", row.actorID)
		}
		if row.action != "POST /api/v1/queues/{queueId}/agents" {
			t.Errorf("action = %q, want the route pattern", row.action)
		}
		if row.targetKind != "queue" || row.targetID != queueID.String() {
			t.Errorf("target = %s/%s", row.targetKind, row.targetID)
		}
		if request, _ := row.detail["request"].(string); !strings.Contains(request, "agentId") {
			t.Errorf("detail lost the request body: %v", row.detail)
		}
	})

	// The row says where the action came from, and behind a trusted proxy
	// that is the client the proxy names, not the proxy (#918).
	t.Run("the row carries the client address", func(t *testing.T) {
		for _, tt := range []struct {
			name    string
			trusted []netip.Prefix
			want    string
		}{
			{"with no trusted proxy, the peer", nil, "127.0.0.1"},
			{"behind a trusted proxy, the client it names",
				[]netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}, "203.0.113.9"},
		} {
			auditor := &fakeAuditor{}
			server := trailServer(auditor, identity, tt.trusted...)
			req := httptest.NewRequest(http.MethodPost,
				"/api/v1/queues/"+uuid.Must(uuid.NewV7()).String()+"/agents", strings.NewReader(`{}`))
			req.RemoteAddr = "127.0.0.1:40000"
			req.Header.Set("X-Forwarded-For", "203.0.113.9")
			server.ServeHTTP(httptest.NewRecorder(), req)
			if rows := auditor.all(); len(rows) != 1 || rows[0].ip != tt.want {
				t.Errorf("%s: rows = %+v, want one with ip %s", tt.name, rows, tt.want)
			}
		}
	})

	t.Run("credentials never reach the trail", func(t *testing.T) {
		auditor := &fakeAuditor{}
		server := trailServer(auditor, identity)

		req := httptest.NewRequest(http.MethodPost,
			"/api/v1/auth/change-password", strings.NewReader(`{"password":"secret"}`))
		server.ServeHTTP(httptest.NewRecorder(), req)

		rows := auditor.all()
		if len(rows) != 1 {
			t.Fatalf("recorded %d rows", len(rows))
		}
		if rows[0].detail != nil {
			t.Errorf("an auth request's body was recorded: %v", rows[0].detail)
		}
	})

	t.Run("a rejected request is not an action", func(t *testing.T) {
		auditor := &fakeAuditor{}
		server := trailServer(auditor, identity)

		req := httptest.NewRequest(http.MethodPost, "/api/v1/rejected", strings.NewReader(`{}`))
		server.ServeHTTP(httptest.NewRecorder(), req)

		if rows := auditor.all(); len(rows) != 0 {
			t.Errorf("a 400 was audited: %+v", rows)
		}
	})

	t.Run("reads are never audited", func(t *testing.T) {
		auditor := &fakeAuditor{}
		server := trailServer(auditor, identity)

		req := httptest.NewRequest(http.MethodGet, "/api/v1/read-only", nil)
		server.ServeHTTP(httptest.NewRecorder(), req)

		if rows := auditor.all(); len(rows) != 0 {
			t.Errorf("a GET was audited: %+v", rows)
		}
	})

	t.Run("the handler still reads the body the trail already read", func(t *testing.T) {
		auditor := &fakeAuditor{}
		s := &Server{auditor: auditor}
		r := chi.NewRouter()
		r.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				next.ServeHTTP(w, req.WithContext(contextWithIdentity(req.Context(), identity)))
			})
		})
		r.Use(s.auditTrail)

		var seen string
		r.Post("/api/v1/echo", func(w http.ResponseWriter, req *http.Request) {
			body := make([]byte, 64)
			n, _ := req.Body.Read(body)
			seen = string(body[:n])
			w.WriteHeader(http.StatusOK)
		})

		req := httptest.NewRequest(http.MethodPost, "/api/v1/echo", strings.NewReader(`{"k":"v"}`))
		r.ServeHTTP(httptest.NewRecorder(), req)

		if seen != `{"k":"v"}` {
			t.Errorf("the handler saw %q — the trail consumed the body", seen)
		}
	})
}

// Every mutating route in the real router must live inside the audited tree.
// This test is what makes coverage structural: adding a POST route outside it
// turns this red, not a review comment.
func TestEveryMutatingRouteIsUnderTheAuditTrail(t *testing.T) {
	t.Parallel()
	server := New(config.Config{Env: "dev"}, Deps{
		Auth: &auth.Service{},
		// Non-nil markers so every conditional route group registers.
		Agents:      stubAgents{},
		Calls:       stubCalls{},
		Catalog:     stubCatalog{},
		Ledger:      stubLedger(t),
		Contacts:    stubContacts{},
		DNC:         stubDNC{},
		TestNumbers: stubTestNumbers{},
		Campaigns:   stubCampaigns{},
		Outbound:    stubOutbound{},
	})
	router := server.router()

	// The audit trail wraps everything behind the session; the only mutating
	// route outside it is login, which authenticates rather than acts.
	exempt := map[string]bool{
		"POST /api/v1/auth/login": true,
	}

	// Method values for the same method share one code pointer, so the trail
	// can be recognized in a route's middleware chain.
	trail := reflect.ValueOf(server.auditTrail).Pointer()

	walked := map[string]bool{} // route -> is under the trail
	err := chi.Walk(router, func(method, route string, _ http.Handler, middlewares ...func(http.Handler) http.Handler) error {
		if !isMutating(method) {
			return nil
		}
		key := method + " " + strings.ReplaceAll(route, "/*", "")
		for _, mw := range middlewares {
			if reflect.ValueOf(mw).Pointer() == trail {
				walked[key] = true
				return nil
			}
		}
		walked[key] = false
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// A wiring regression that skips whole route groups must not read as
	// "everything covered".
	if len(walked) < 20 {
		t.Fatalf("walk saw only %d mutating routes — a route group did not register", len(walked))
	}

	var uncovered []string
	for key, underTrail := range walked {
		switch {
		case exempt[key] && underTrail:
			t.Errorf("%s is listed as exempt but is audited — drop the stale exemption", key)
		case !exempt[key] && !underTrail:
			uncovered = append(uncovered, key)
		}
	}
	if len(uncovered) > 0 {
		t.Errorf("mutating routes outside the audited tree:\n  %s",
			strings.Join(uncovered, "\n  "))
	}
	for key := range exempt {
		if _, ok := walked[key]; !ok {
			t.Errorf("exempt route %s no longer exists", key)
		}
	}
}

// Stubs: enough presence to make every conditional route group register.
type stubAgents struct{}

func (stubAgents) MirrorAgent(context.Context, uuid.UUID) {}

func (stubAgents) Login(context.Context, uuid.UUID) (agents.Presence, error) {
	return agents.Presence{}, nil
}
func (stubAgents) Logout(context.Context, uuid.UUID) (agents.Presence, error) {
	return agents.Presence{}, nil
}
func (stubAgents) SignOut(context.Context, uuid.UUID) (agents.Presence, error) {
	return agents.Presence{}, nil
}
func (stubAgents) Ready(context.Context, uuid.UUID) (agents.Presence, error) {
	return agents.Presence{}, nil
}
func (stubAgents) NotReady(context.Context, uuid.UUID, agents.Reason) (agents.Presence, error) {
	return agents.Presence{}, nil
}
func (stubAgents) Presence(context.Context, uuid.UUID) (agents.Presence, error) {
	return agents.Presence{}, nil
}
func (stubAgents) CallcenterNameFor(context.Context, uuid.UUID) string          { return "" }
func (stubAgents) BoundExtensionFor(context.Context, uuid.UUID) (string, error) { return "", nil }

// A phone the switch has never mentioned, which is what an extension nobody
// named looks like. Stubs that want a reachable one override this.
func (stubAgents) DeviceAtExtension(context.Context, string) (bool, bool, bool, error) {
	return false, false, false, nil
}

func (stubAgents) AgentAtExtension(context.Context, string) (uuid.UUID, bool) { return uuid.Nil, false }

func (stubAgents) Roster(context.Context) ([]agents.RosterEntry, error) { return nil, nil }
func (stubAgents) CreateAgent(context.Context, agents.AgentConfig) (agents.AgentConfig, error) {
	return agents.AgentConfig{}, nil
}
func (stubAgents) UpdateAgent(context.Context, agents.AgentConfig) (agents.AgentConfig, error) {
	return agents.AgentConfig{}, nil
}
func (stubAgents) DeleteAgent(context.Context, uuid.UUID) error { return nil }
func (stubAgents) EndWrapUp(context.Context, uuid.UUID) (agents.Presence, error) {
	return agents.Presence{}, nil
}
func (stubAgents) WrapUpCall(context.Context, uuid.UUID) (uuid.UUID, bool, error) {
	return uuid.Nil, false, nil
}

type stubCalls struct{}

func (stubCalls) Answer(context.Context, uuid.UUID, uuid.UUID) error   { return nil }
func (stubCalls) Hold(context.Context, uuid.UUID, uuid.UUID) error     { return nil }
func (stubCalls) Retrieve(context.Context, uuid.UUID, uuid.UUID) error { return nil }
func (stubCalls) Mute(context.Context, uuid.UUID, uuid.UUID) error     { return nil }
func (stubCalls) Unmute(context.Context, uuid.UUID, uuid.UUID) error   { return nil }
func (stubCalls) Hangup(context.Context, uuid.UUID, uuid.UUID) error   { return nil }
func (stubCalls) EndCall(context.Context, uuid.UUID) error             { return nil }
func (stubCalls) Monitor(context.Context, uuid.UUID, uuid.UUID, string, string) error {
	return nil
}
func (stubCalls) EndMonitoring(context.Context, string) {}
func (stubCalls) SendDTMF(context.Context, uuid.UUID, uuid.UUID, string) error {
	return nil
}
func (stubCalls) Transfer(context.Context, uuid.UUID, uuid.UUID, string) error {
	return nil
}
func (stubCalls) CallsForAgent(uuid.UUID) []telephony.Snapshot { return nil }
func (stubCalls) CheckLegs(context.Context, uuid.UUID)         {}
func (stubCalls) AllCalls() []telephony.Snapshot               { return nil }
func (stubCalls) WaitingCalls([]uuid.UUID) []telephony.WaitingCall {
	return nil
}
func (stubCalls) AllWaitingCalls() []telephony.WaitingCall { return nil }
func (stubCalls) PatchUserData(uuid.UUID, uuid.UUID, map[string]any) (
	map[string]any, telephony.UserDataChange, error) {
	return nil, telephony.UserDataChange{}, telephony.ErrCallNotFound
}

type stubCatalog struct{}

func (stubCatalog) ExtensionPassword(context.Context, uuid.UUID) (string, error) {
	return "", nil
}

func (stubCatalog) Extensions(context.Context) ([]catalog.Extension, error) { return nil, nil }
func (stubCatalog) CreateExtension(context.Context, catalog.Extension) (catalog.Extension, error) {
	return catalog.Extension{}, nil
}
func (stubCatalog) UpdateExtension(context.Context, catalog.Extension) (catalog.Extension, error) {
	return catalog.Extension{}, nil
}
func (stubCatalog) DeleteExtension(context.Context, uuid.UUID) error { return nil }
func (stubCatalog) Queues(context.Context) ([]catalog.Queue, error)  { return nil, nil }
func (stubCatalog) CreateQueue(context.Context, catalog.Queue, int, int) (catalog.Queue, error) {
	return catalog.Queue{}, nil
}
func (stubCatalog) UpdateQueue(context.Context, catalog.Queue) (catalog.Queue, error) {
	return catalog.Queue{}, nil
}
func (stubCatalog) DeleteQueue(context.Context, uuid.UUID) error { return nil }
func (stubCatalog) ReloadQueues(context.Context) (catalog.QueueReload, error) {
	return catalog.QueueReload{Reloaded: []string{}, Unloaded: []string{}, Kept: []string{}}, nil
}
func (stubCatalog) QueueAgents(context.Context, uuid.UUID) ([]catalog.QueueAgent, error) {
	return nil, nil
}
func (stubCatalog) StaffQueue(context.Context, uuid.UUID, uuid.UUID, int, int) error { return nil }
func (stubCatalog) UnstaffQueue(context.Context, uuid.UUID, uuid.UUID) error         { return nil }

func stubLedger(t *testing.T) *store.LedgerStore {
	t.Helper()
	// The walk only needs the route groups to register; nothing is called.
	return &store.LedgerStore{}
}

func (stubCatalog) DIDs(context.Context) ([]catalog.DID, error) { return nil, nil }
func (stubCatalog) CreateDID(context.Context, catalog.DID) (catalog.DID, error) {
	return catalog.DID{}, nil
}
func (stubCatalog) UpdateDID(context.Context, catalog.DID) (catalog.DID, error) {
	return catalog.DID{}, nil
}
func (stubCatalog) DeleteDID(context.Context, uuid.UUID) error { return nil }

type stubContacts struct{}

func (stubContacts) List(context.Context, store.ContactFilter) ([]store.Contact, int64, error) {
	return nil, 0, nil
}
func (stubContacts) Create(context.Context, store.ContactWrite, *uuid.UUID) (store.Contact, error) {
	return store.Contact{}, nil
}
func (stubContacts) Update(context.Context, uuid.UUID, store.ContactWrite, *uuid.UUID) (store.Contact, error) {
	return store.Contact{}, nil
}
func (stubContacts) Delete(context.Context, uuid.UUID) error { return nil }

type stubOutbound struct{}

func (stubOutbound) Dial(context.Context, outbound.AgentDialRequest) (uuid.UUID, error) {
	return uuid.Nil, nil
}
func (stubOutbound) DialAI(context.Context, outbound.AIDialRequest) (uuid.UUID, error) {
	return uuid.Nil, nil
}

// The audit trail stored request bodies verbatim, and one of those bodies is a
// phone's SIP registration password. Four rows in the development database hold
// one in clear text — enough to register as that extension and take its calls.
//
// The guard that was there is a path prefix covering /auth/, which is where
// passwords were when it was written. It said nothing about POST /extensions.
// A read path over this table would have turned a dormant leak into a
// browsable one, which is why this is fixed with W4 rather than after it.
func TestTheAuditTrailKeepsNoSecrets(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		body string
		want []string
		gone []string
	}{
		{
			name: "an extension's SIP password",
			body: `{"number":"1099","password":"vc-probe-pass","displayName":"VC Probe"}`,
			want: []string{"1099", "VC Probe", "[redacted]"},
			gone: []string{"vc-probe-pass"},
		},
		{
			name: "any spelling of it",
			body: `{"newPassword":"a","apiKeyId":"b","refreshToken":"c","clientSecret":"d"}`,
			gone: []string{`"a"`, `"b"`, `"c"`, `"d"`},
		},
		{
			name: "nested, because userData carries whatever the caller put there",
			body: `{"to":"13900000000","userData":{"ref":"A-1","password":"deep"}}`,
			want: []string{"13900000000", "A-1", "[redacted]"},
			gone: []string{"deep"},
		},
		{
			name: "a phone's digest, which only a response carries today",
			body: `{"a1Hash":"0123456789abcdef","account":"1001"}`,
			want: []string{`"account":"1001"`},
			gone: []string{"0123456789abcdef"},
		},
		{
			name: "inside an array",
			body: `{"items":[{"name":"x","token":"zzz-leaked"}]}`,
			want: []string{"[redacted]"},
			gone: []string{"zzz-leaked"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := redactSecrets([]byte(tc.body))
			if !ok {
				t.Fatalf("body was dropped: %s", tc.body)
			}
			for _, keep := range tc.want {
				if !strings.Contains(got, keep) {
					t.Errorf("lost %q from the audit detail: %s", keep, got)
				}
			}
			for _, secret := range tc.gone {
				if strings.Contains(got, secret) {
					t.Errorf("secret %s survived into the audit detail: %s", secret, got)
				}
			}
		})
	}

	// A body that cannot be inspected is not stored. There is no such write
	// endpoint in the contract, and a body we cannot read is one we cannot
	// vouch for.
	for _, body := range []string{``, `not json`, `["a","b"]`, `"scalar"`} {
		if _, ok := redactSecrets([]byte(body)); ok {
			t.Errorf("stored a body it could not inspect: %q", body)
		}
	}
}

// storeAuditor writes the way the real store does: pgx refuses to start a
// query on a context that is already done, so an insert on a cancelled request
// context fails with that context's error. With stall set it is a database
// that never answers, holding the insert until the context gives up.
type storeAuditor struct {
	fakeAuditor
	stall bool

	mu    sync.Mutex
	calls []error   // what each Audit call returned, recorded before it returns
	done  chan bool // optional: one send per call, true when the row was written
}

func (f *storeAuditor) Audit(ctx context.Context, who store.AuditSubject,
	action, targetKind, targetID string, detail map[string]any, ip string) error {
	if f.stall {
		<-ctx.Done()
	}
	err := ctx.Err()
	if err == nil {
		err = f.fakeAuditor.Audit(ctx, who, action, targetKind, targetID, detail, ip)
	}
	f.mu.Lock()
	f.calls = append(f.calls, err)
	f.mu.Unlock()
	if f.done != nil {
		f.done <- err == nil
	}
	return err
}

func (f *storeAuditor) results() []error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]error(nil), f.calls...)
}

// auditedRoute mounts one audited POST, shaped like the real tree, for a
// request made by ac. The handler answers 201 and then runs after, which is
// where a test makes the client go away.
func auditedRoute(s *Server, ac AuthContext, after func(w http.ResponseWriter, r *http.Request)) http.Handler {
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			next.ServeHTTP(w, req.WithContext(contextWithAuth(req.Context(), ac)))
		})
	})
	r.Use(s.auditTrail)
	r.Post("/api/v1/queues/{queueId}/agents", func(w http.ResponseWriter, req *http.Request) {
		w.WriteHeader(http.StatusCreated)
		if after != nil {
			after(w, req)
		}
	})
	return r
}

// The two credentials a request can carry. They are equals, and an audit row
// has to survive the client for both.
func auditIdentities() []struct {
	name string
	ac   AuthContext
	want store.AuditSubject
} {
	userID, keyID, agentID := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	return []struct {
		name string
		ac   AuthContext
		want store.AuditSubject
	}{
		{
			name: "a session",
			ac: AuthContext{Kind: SubjectUser, SubjectID: userID, SubjectName: "alice",
				User: auth.Identity{UserID: userID, Username: "alice", Role: auth.RoleAdmin}},
			want: store.AuditSubject{Kind: "USER", ID: &userID, Name: "alice", ActorID: &userID},
		},
		{
			name: "an API key acting for an agent",
			ac:   AuthContext{Kind: SubjectKey, SubjectID: keyID, SubjectName: "crm-sync", AgentID: agentID},
			want: store.AuditSubject{Kind: "API_KEY", ID: &keyID, Name: "crm-sync", AgentID: &agentID},
		},
	}
}

func checkAuditRow(t *testing.T, rows []auditRow, want store.AuditSubject, queueID uuid.UUID) {
	t.Helper()
	if len(rows) != 1 {
		t.Fatalf("recorded %d rows, want 1: the action happened and nobody knows who did it", len(rows))
	}
	row := rows[0]
	if !reflect.DeepEqual(row.subject, want) {
		t.Errorf("subject = %+v, want %+v", row.subject, want)
	}
	if row.action != "POST /api/v1/queues/{queueId}/agents" {
		t.Errorf("action = %q, want the route pattern", row.action)
	}
	if row.targetKind != "queue" || row.targetID != queueID.String() {
		t.Errorf("target = %s/%s, want queue/%s", row.targetKind, row.targetID, queueID)
	}
	if request, _ := row.detail["request"].(string); !strings.Contains(request, "agentId") {
		t.Errorf("detail lost the request body: %v", row.detail)
	}
}

// #273: the row was written on the request's context after the handler had
// answered, so a client that had already gone (a navigation, an aborted
// fetch, a closed tab) cancelled the insert, and an action that took effect
// left no record of who took it.
func TestAnAuditRowOutlivesTheClient(t *testing.T) {
	t.Parallel()
	for _, id := range auditIdentities() {
		t.Run(id.name, func(t *testing.T) {
			t.Parallel()
			auditor := &storeAuditor{}
			ctx, hangUp := context.WithCancel(context.Background())
			defer hangUp()
			// The client goes away the moment it has its answer.
			server := auditedRoute(&Server{auditor: auditor}, id.ac,
				func(http.ResponseWriter, *http.Request) { hangUp() })

			queueID := uuid.Must(uuid.NewV7())
			req := httptest.NewRequestWithContext(ctx, http.MethodPost,
				"/api/v1/queues/"+queueID.String()+"/agents", strings.NewReader(`{"agentId":"x"}`))
			rec := httptest.NewRecorder()
			server.ServeHTTP(rec, req)

			if rec.Code != http.StatusCreated {
				t.Fatalf("status = %d, want 201", rec.Code)
			}
			if req.Context().Err() == nil {
				t.Fatal("the request context was not cancelled; the test proves nothing")
			}
			if errs := auditor.results(); len(errs) != 1 || errs[0] != nil {
				t.Fatalf("audit writes returned %v, want one success", errs)
			}
			checkAuditRow(t, auditor.all(), id.want, queueID)
		})
	}
}

// The same, over a real connection: the client reads the answer's headers and
// hangs up, the server notices the connection close, and only then does the
// trail write.
func TestAnAuditRowOutlivesAClosedConnection(t *testing.T) {
	t.Parallel()
	id := auditIdentities()[0]
	auditor := &storeAuditor{done: make(chan bool, 1)}
	server := httptest.NewServer(auditedRoute(&Server{auditor: auditor}, id.ac,
		func(w http.ResponseWriter, r *http.Request) {
			w.(http.Flusher).Flush()
			// Hold the answer open until the server has seen the client go,
			// so the trail runs on a request context that is already done.
			<-r.Context().Done()
		}))
	defer server.Close()

	queueID := uuid.Must(uuid.NewV7())
	ctx, hangUp := context.WithCancel(context.Background())
	defer hangUp()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		server.URL+"/api/v1/queues/"+queueID.String()+"/agents", strings.NewReader(`{"agentId":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d, want 201", resp.StatusCode)
	}
	hangUp() // closes the connection before the body is read
	_ = resp.Body.Close()

	select {
	case written := <-auditor.done:
		if !written {
			t.Fatalf("the audit write failed after the client hung up: %v", auditor.results())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the trail never wrote after the client hung up")
	}
	checkAuditRow(t, auditor.all(), id.want, queueID)
}

// failureLog counts "audit write failed" lines for one path.
type failureLog struct {
	path  string
	mu    sync.Mutex
	lines []slog.Record
}

func (l *failureLog) Enabled(context.Context, slog.Level) bool { return true }
func (l *failureLog) WithAttrs([]slog.Attr) slog.Handler       { return l }
func (l *failureLog) WithGroup(string) slog.Handler            { return l }
func (l *failureLog) Handle(_ context.Context, r slog.Record) error {
	if r.Message != "audit write failed" {
		return nil
	}
	ours := false
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "path" && a.Value.String() == l.path {
			ours = true
		}
		return true
	})
	if ours {
		l.mu.Lock()
		l.lines = append(l.lines, r.Clone())
		l.mu.Unlock()
	}
	return nil
}

func (l *failureLog) records() []slog.Record {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]slog.Record(nil), l.lines...)
}

// Outliving the client must not mean outliving everything: a database that
// stops answering gets a bounded wait, the request goroutine is handed back,
// and the lost row is said once, loudly, with who it would have named.
//
// Not parallel: it swaps the default logger, which parallel tests would
// otherwise write into. The handler also keeps only this test's path.
func TestAStalledAuditStoreIsGivenUpOn(t *testing.T) {
	id := auditIdentities()[1]
	queueID := uuid.Must(uuid.NewV7())
	path := "/api/v1/queues/" + queueID.String() + "/agents"

	logged := &failureLog{path: path}
	prev := slog.Default()
	slog.SetDefault(slog.New(logged))
	defer slog.SetDefault(prev)

	auditor := &storeAuditor{stall: true}
	server := auditedRoute(&Server{auditor: auditor, auditTimeout: 50 * time.Millisecond}, id.ac, nil)

	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"agentId":"x"}`))
	rec := httptest.NewRecorder()
	served := make(chan struct{})
	go func() {
		defer close(served)
		server.ServeHTTP(rec, req)
	}()
	select {
	case <-served:
	case <-time.After(2 * time.Second): // well under the 5 s default: the override took
		t.Fatal("the trail held the request past its audit timeout")
	}

	if rec.Code != http.StatusCreated {
		t.Errorf("status = %d, want the handler's 201: a lost row is not a failed action", rec.Code)
	}
	// Synchronous: the write had returned, with the deadline, before the
	// request did. Nothing is left running behind the response.
	errs := auditor.results()
	if len(errs) != 1 || !errors.Is(errs[0], context.DeadlineExceeded) {
		t.Fatalf("audit writes returned %v, want one DeadlineExceeded", errs)
	}
	if rows := auditor.all(); len(rows) != 0 {
		t.Errorf("a stalled store recorded rows: %+v", rows)
	}

	lines := logged.records()
	if len(lines) != 1 {
		t.Fatalf("logged the failure %d times, want once", len(lines))
	}
	attrs := map[string]string{}
	lines[0].Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.String()
		return true
	})
	if attrs["subjectKind"] != "API_KEY" || attrs["subjectName"] != "crm-sync" {
		t.Errorf("the failure line does not say who acted: %v", attrs)
	}
	if !strings.Contains(attrs["error"], context.DeadlineExceeded.Error()) {
		t.Errorf("the failure line does not say why: %v", attrs)
	}
}

// revealCatalog hands out a phone's password and, while it does, lets the
// test make the client go away.
type revealCatalog struct {
	stubCatalog
	hangUp context.CancelFunc
}

func (c revealCatalog) ExtensionPassword(context.Context, uuid.UUID) (string, error) {
	c.hangUp()
	return "phone-secret", nil
}

// A disclosure is recorded from its handler, before the answer leaves; a
// client that went away while the password was being read must not erase the
// record that it was read.
func TestARevealedPasswordIsRecordedAfterTheClientLeft(t *testing.T) {
	t.Parallel()
	for _, id := range auditIdentities() {
		t.Run(id.name, func(t *testing.T) {
			t.Parallel()
			ctx, hangUp := context.WithCancel(context.Background())
			defer hangUp()
			auditor := &storeAuditor{}
			s := &Server{auditor: auditor, catalog: revealCatalog{hangUp: hangUp}}

			extensionID := uuid.Must(uuid.NewV7())
			r := chi.NewRouter()
			r.Get("/api/v1/extensions/{extensionId}/password", func(w http.ResponseWriter, req *http.Request) {
				s.RevealExtensionPassword(w, req.WithContext(contextWithAuth(req.Context(), id.ac)), extensionID)
			})
			req := httptest.NewRequestWithContext(ctx, http.MethodGet,
				"/api/v1/extensions/"+extensionID.String()+"/password", nil)
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			rows := auditor.all()
			if len(rows) != 1 {
				t.Fatalf("recorded %d rows, want 1: a password left and nobody knows who read it (writes: %v)",
					len(rows), auditor.results())
			}
			row := rows[0]
			if !reflect.DeepEqual(row.subject, id.want) {
				t.Errorf("subject = %+v, want %+v", row.subject, id.want)
			}
			if row.action != "GET /api/v1/extensions/{extensionId}/password" {
				t.Errorf("action = %q", row.action)
			}
			if row.targetKind != "extension" || row.targetID != extensionID.String() {
				t.Errorf("target = %s/%s", row.targetKind, row.targetID)
			}
		})
	}
}
