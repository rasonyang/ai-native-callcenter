// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/rasonyang/ai-native-callcenter/internal/agents"
	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/sipsession"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/store/queries"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
)

// #913: resetting an account's password or saving an account as SUSPENDED
// signs its agent identity out of their phone in the same order as web logout
// (monitoring leg -> presence -> SIP session revoke and flush), leaving any
// established call the agent is a party to up and logging failures without
// failing the HTTP response.

// passwordResetDB implements queries.DBTX for auth.Service.SetPassword so
// handler unit tests can verify the password update and web session deletion
// without a database.
type passwordResetDB struct {
	mu    sync.Mutex
	execs []string
}

func (db *passwordResetDB) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	db.execs = append(db.execs, sql)
	return pgconn.NewCommandTag("OK 1"), nil
}

func (db *passwordResetDB) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("unexpected Query")
}

type unexpectedRow struct{ err error }

func (r unexpectedRow) Scan(...any) error { return r.err }

func (db *passwordResetDB) QueryRow(context.Context, string, ...any) pgx.Row {
	return unexpectedRow{errors.New("unexpected QueryRow")}
}

func (db *passwordResetDB) CopyFrom(context.Context, pgx.Identifier, []string, pgx.CopyFromSource) (int64, error) {
	return 0, errors.New("unexpected CopyFrom")
}

func (db *passwordResetDB) ran(substr string) bool {
	db.mu.Lock()
	defer db.mu.Unlock()
	for _, sql := range db.execs {
		if strings.Contains(sql, substr) {
			return true
		}
	}
	return false
}

// memAccounts is an in-memory AccountService for handler unit tests.
type memAccounts struct {
	mu        sync.Mutex
	accounts  map[uuid.UUID]store.Account
	updateErr error
}

func newMemAccounts(accts ...store.Account) *memAccounts {
	m := &memAccounts{accounts: make(map[uuid.UUID]store.Account, len(accts))}
	for _, a := range accts {
		m.accounts[a.UserID] = a
	}
	return m
}

func (m *memAccounts) List(context.Context) ([]store.Account, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]store.Account, 0, len(m.accounts))
	for _, a := range m.accounts {
		out = append(out, a)
	}
	return out, nil
}

func (m *memAccounts) Get(_ context.Context, userID uuid.UUID) (store.Account, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.accounts[userID]
	if !ok {
		return store.Account{}, store.ErrNoSuchAccount
	}
	return a, nil
}

func (m *memAccounts) Provision(context.Context, store.NewAccount) (store.Account, error) {
	return store.Account{}, errors.New("unexpected Provision")
}

func (m *memAccounts) EnsureAgentIdentity(context.Context, uuid.UUID, store.NewAccount) (store.Account, error) {
	return store.Account{}, errors.New("unexpected EnsureAgentIdentity")
}

func (m *memAccounts) Update(_ context.Context, userID uuid.UUID, in store.Changes) (store.Account, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.updateErr != nil {
		return store.Account{}, m.updateErr
	}
	a, ok := m.accounts[userID]
	if !ok {
		return store.Account{}, store.ErrNoSuchAccount
	}
	a.Username = in.Username
	a.DisplayName = in.DisplayName
	a.Role = in.Role
	a.Status = in.Status
	a.Locale = in.Locale
	m.accounts[userID] = a
	return a, nil
}

// memSIPStore backs a real sipsession.Service in unit tests without a database.
type memSIPStore struct {
	mu        sync.Mutex
	rows      map[uuid.UUID]store.SIPSession
	deleteErr error
}

func newMemSIPStore() *memSIPStore {
	return &memSIPStore{rows: map[uuid.UUID]store.SIPSession{}}
}

func (s *memSIPStore) Get(_ context.Context, agentID uuid.UUID) (store.SIPSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.rows[agentID]
	if !ok {
		return store.SIPSession{}, store.ErrNoSIPSession
	}
	return row, nil
}

func (s *memSIPStore) Upsert(_ context.Context, agentID uuid.UUID, extension, a1Hash string, expiresAt time.Time) (store.SIPSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := store.SIPSession{
		AgentID: agentID, Extension: extension, A1Hash: a1Hash,
		CreatedAt: time.Now(), ExpiresAt: expiresAt,
	}
	s.rows[agentID] = row
	return row, nil
}

func (s *memSIPStore) Delete(_ context.Context, agentID uuid.UUID) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deleteErr != nil {
		return "", s.deleteErr
	}
	row, ok := s.rows[agentID]
	if !ok {
		return "", store.ErrNoSIPSession
	}
	delete(s.rows, agentID)
	return row.Extension, nil
}

func (s *memSIPStore) PurgeExpired(context.Context) (int64, error) { return 0, nil }

type staticSIPDirectory struct {
	ext       string
	status    string
	statusErr error
	statuses  []string
}

func (d *staticSIPDirectory) BoundExtensionFor(context.Context, uuid.UUID) (string, error) {
	return d.ext, nil
}

func (d *staticSIPDirectory) UserStatusForAgent(context.Context, uuid.UUID) (string, error) {
	if len(d.statuses) > 0 {
		status := d.statuses[0]
		d.statuses = d.statuses[1:]
		return status, nil
	}
	if d.statusErr != nil {
		return "", d.statusErr
	}
	return d.status, nil
}

// liveCallRecorder wraps orderedCalls so a test can verify both that
// EndMonitoring runs in order and that no call-control mutation touches an
// established call the agent is a party to.
type liveCallRecorder struct {
	orderedCalls
	mu          sync.Mutex
	callActions []string
	live        []telephony.Snapshot
}

func (c *liveCallRecorder) recordCall(action string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.callActions = append(c.callActions, action)
}

func (c *liveCallRecorder) Hangup(_ context.Context, callID, _ uuid.UUID) error {
	c.recordCall("Hangup:" + callID.String())
	return nil
}

func (c *liveCallRecorder) EndCall(_ context.Context, callID uuid.UUID) error {
	c.recordCall("EndCall:" + callID.String())
	return nil
}

func (c *liveCallRecorder) Hold(_ context.Context, callID, _ uuid.UUID) error {
	c.recordCall("Hold:" + callID.String())
	return nil
}

func (c *liveCallRecorder) Transfer(_ context.Context, callID, _ uuid.UUID, dest string) error {
	c.recordCall("Transfer:" + callID.String() + ":" + dest)
	return nil
}

func (c *liveCallRecorder) CallsForAgent(uuid.UUID) []telephony.Snapshot { return c.live }
func (c *liveCallRecorder) AllCalls() []telephony.Snapshot               { return c.live }

func (c *liveCallRecorder) recordedCallActions() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.callActions...)
}

// revokeFailureLog captures slog error records whose agentId matches one
// agent, for asserting a presence or credential-store outage is logged without
// failing the HTTP response.
type revokeFailureLog struct {
	agentID string
	mu      sync.Mutex
	lines   []slog.Record
}

func (l *revokeFailureLog) Enabled(context.Context, slog.Level) bool { return true }
func (l *revokeFailureLog) WithAttrs([]slog.Attr) slog.Handler       { return l }
func (l *revokeFailureLog) WithGroup(string) slog.Handler            { return l }
func (l *revokeFailureLog) Handle(_ context.Context, r slog.Record) error {
	if r.Level < slog.LevelError {
		return nil
	}
	matched := false
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "agentId" && a.Value.String() == l.agentID {
			matched = true
		}
		return true
	})
	if matched {
		l.mu.Lock()
		l.lines = append(l.lines, r.Clone())
		l.mu.Unlock()
	}
	return nil
}

func (l *revokeFailureLog) records() []slog.Record {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]slog.Record(nil), l.lines...)
}

func newTestAgentAccount(username, status string) (store.Account, uuid.UUID) {
	agentID := uuid.Must(uuid.NewV7())
	return store.Account{
		UserID:          uuid.Must(uuid.NewV7()),
		Username:        username,
		DisplayName:     username,
		Role:            string(auth.RoleAgent),
		Status:          status,
		AgentID:         &agentID,
		CallcenterName:  "agent-" + username,
		ExtensionNumber: "1001",
	}, agentID
}

func newTestSIPService(sipStore *memSIPStore, sw *logoutSwitchRecorder, ext string) *sipsession.Service {
	return sipsession.New(sipStore, &staticSIPDirectory{ext: ext}, sw, sipsession.Config{
		SIPDomain: "aicc.test",
		WSSURL:    "wss://aicc.test:7443/",
		Profile:   "internal",
	}, nil, nil)
}

func putAccount(t *testing.T, s *Server, acct store.Account, status string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"username":    acct.Username,
		"displayName": acct.DisplayName,
		"role":        acct.Role,
		"status":      status,
		"locale":      "en",
	})
	if err != nil {
		t.Fatalf("marshal update: %v", err)
	}
	r := httptest.NewRequest(http.MethodPut, "/api/v1/users/"+acct.UserID.String(), bytes.NewReader(body))
	w := httptest.NewRecorder()
	s.UpdateUser(w, r, acct.UserID)
	return w
}

func postPasswordReset(t *testing.T, s *Server, userID uuid.UUID, password string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(map[string]any{"password": password})
	if err != nil {
		t.Fatalf("marshal password reset: %v", err)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/v1/users/"+userID.String()+"/password", bytes.NewReader(body))
	w := httptest.NewRecorder()
	s.ResetUserPassword(w, r, userID)
	return w
}

// Case 1 (#913): an agent registered in a browser whose tab closed without
// signing out has their password reset by an administrator — the SIP session
// credential is deleted (so a REGISTER with the old digest is refused) and the
// switch registration is flushed.
func TestPasswordResetRevokesPhoneCredentialAndFlushesRegistration(t *testing.T) {
	t.Parallel()
	acct, agentID := newTestAgentAccount("mina", auth.StatusActive)
	authDB := &passwordResetDB{}
	sipStore := newMemSIPStore()
	sw := &logoutSwitchRecorder{}
	sipSvc := newTestSIPService(sipStore, sw, acct.ExtensionNumber)

	if _, err := sipSvc.Issue(context.Background(), agentID, time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("issue sip session: %v", err)
	}

	s := &Server{
		auth:        auth.NewService(queries.New(authDB), time.Hour),
		accounts:    newMemAccounts(acct),
		sipSessions: sipSvc,
	}

	w := postPasswordReset(t, s, acct.UserID, "new-secret-password")
	if w.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204: %s", w.Code, w.Body)
	}
	if !authDB.ran("UPDATE users") || !authDB.ran("DELETE FROM sessions") {
		t.Fatalf("expected password update and web session deletion, ran %v", authDB.execs)
	}
	if _, err := sipStore.Get(context.Background(), agentID); !errors.Is(err, store.ErrNoSIPSession) {
		t.Errorf("sip session after password reset = %v, want ErrNoSIPSession", err)
	}
	if want := []string{"internal:1001"}; !slices.Equal(sw.flushedExtensions(), want) {
		t.Errorf("flushed registrations = %v, want %v", sw.flushedExtensions(), want)
	}
}

// Case 2 (#913): saving an account as SUSPENDED revokes its SIP session
// credential and flushes its registration. Saving an already-suspended account
// again retries a previously failed revoke and is idempotent once revoked.
// Saving an active account or a refused suspension leaves the credential alone.
func TestSuspendingAnAccountRevokesPhoneCredentialAndFlushesRegistration(t *testing.T) {
	t.Parallel()

	t.Run("saving as SUSPENDED revokes and flushes", func(t *testing.T) {
		t.Parallel()
		acct, agentID := newTestAgentAccount("mina", auth.StatusActive)
		sipStore := newMemSIPStore()
		sw := &logoutSwitchRecorder{}
		sipSvc := newTestSIPService(sipStore, sw, acct.ExtensionNumber)

		if _, err := sipSvc.Issue(context.Background(), agentID, time.Now().Add(time.Hour)); err != nil {
			t.Fatalf("issue sip session: %v", err)
		}
		s := &Server{accounts: newMemAccounts(acct), sipSessions: sipSvc}

		w := putAccount(t, s, acct, auth.StatusSuspended)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", w.Code, w.Body)
		}
		if _, err := sipStore.Get(context.Background(), agentID); !errors.Is(err, store.ErrNoSIPSession) {
			t.Errorf("sip session after suspension = %v, want ErrNoSIPSession", err)
		}
		if want := []string{"internal:1001"}; !slices.Equal(sw.flushedExtensions(), want) {
			t.Errorf("flushed registrations = %v, want %v", sw.flushedExtensions(), want)
		}
	})

	t.Run("saving an ACTIVE account keeps its credential", func(t *testing.T) {
		t.Parallel()
		acct, agentID := newTestAgentAccount("mina", auth.StatusActive)
		sipStore := newMemSIPStore()
		sw := &logoutSwitchRecorder{}
		sipSvc := newTestSIPService(sipStore, sw, acct.ExtensionNumber)

		if _, err := sipSvc.Issue(context.Background(), agentID, time.Now().Add(time.Hour)); err != nil {
			t.Fatalf("issue sip session: %v", err)
		}
		s := &Server{accounts: newMemAccounts(acct), sipSessions: sipSvc}

		acct.DisplayName = "Mina Updated"
		w := putAccount(t, s, acct, auth.StatusActive)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", w.Code, w.Body)
		}
		if _, err := sipStore.Get(context.Background(), agentID); err != nil {
			t.Errorf("active edit dropped sip session: %v", err)
		}
		if len(sw.flushedExtensions()) != 0 {
			t.Errorf("active edit flushed registrations: %v", sw.flushedExtensions())
		}
	})

	t.Run("re-saving a SUSPENDED account retries a failed revoke and is idempotent afterwards", func(t *testing.T) {
		t.Parallel()
		acct, agentID := newTestAgentAccount("mina", auth.StatusActive)
		sipStore := newMemSIPStore()
		sw := &logoutSwitchRecorder{}
		sipSvc := newTestSIPService(sipStore, sw, acct.ExtensionNumber)

		if _, err := sipSvc.Issue(context.Background(), agentID, time.Now().Add(time.Hour)); err != nil {
			t.Fatalf("issue sip session: %v", err)
		}
		// Credential store is down during the first suspension.
		sipStore.deleteErr = errors.New("credential store down")
		s := &Server{accounts: newMemAccounts(acct), sipSessions: sipSvc}

		if w := putAccount(t, s, acct, auth.StatusSuspended); w.Code != http.StatusOK {
			t.Fatalf("first suspend status = %d, want 200: %s", w.Code, w.Body)
		}
		if _, err := sipStore.Get(context.Background(), agentID); err != nil {
			t.Fatalf("expected credential to remain while store was down: %v", err)
		}

		// Store recovers; saving the suspended account again retries the revoke.
		sipStore.deleteErr = nil
		if w := putAccount(t, s, acct, auth.StatusSuspended); w.Code != http.StatusOK {
			t.Fatalf("retry suspend status = %d, want 200: %s", w.Code, w.Body)
		}
		if _, err := sipStore.Get(context.Background(), agentID); !errors.Is(err, store.ErrNoSIPSession) {
			t.Errorf("sip session after retry = %v, want ErrNoSIPSession", err)
		}
		if want := []string{"internal:1001"}; !slices.Equal(sw.flushedExtensions(), want) {
			t.Errorf("flushed registrations after retry = %v, want %v", sw.flushedExtensions(), want)
		}

		// A third save is idempotent and sends no extra flush.
		if w := putAccount(t, s, acct, auth.StatusSuspended); w.Code != http.StatusOK {
			t.Fatalf("third save status = %d, want 200: %s", w.Code, w.Body)
		}
		if len(sw.flushedExtensions()) != 1 {
			t.Errorf("idempotent re-save flushed again: %v", sw.flushedExtensions())
		}
	})

	t.Run("refused suspension leaves the credential untouched", func(t *testing.T) {
		t.Parallel()
		acct, _ := newTestAgentAccount("boss", auth.StatusActive)
		acct.Role = string(auth.RoleAdmin)
		accts := newMemAccounts(acct)
		accts.updateErr = store.ErrLastAdmin
		rec := &orderedSignOut{signedInAt: "1001", bound: "1001"}
		s := &Server{
			accounts:    accts,
			agents:      orderedAgents{rec: rec},
			calls:       orderedCalls{rec: rec},
			sipSessions: orderedPhones{rec: rec},
		}

		w := putAccount(t, s, acct, auth.StatusSuspended)
		if w.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409: %s", w.Code, w.Body)
		}
		if len(rec.calls) != 0 {
			t.Errorf("refused suspension ran %v, want nothing", rec.calls)
		}
	})
}

// Case 3 (#913) + logout parity: password reset and suspension follow the exact
// signAgentOut order — end any monitoring leg at the phone (signed-in seat or
// bound phone), sign presence out before the flush (preventing a READY agent
// from getting a false DEVICE_LOST), then revoke the SIP session — while
// leaving any established call the agent is a party to untouched.
func TestPasswordResetAndSuspensionSignAgentOutInOrderAndLeaveLiveCallsUp(t *testing.T) {
	t.Parallel()

	for _, action := range []string{"password reset", "suspension"} {
		for _, phone := range []struct {
			name, signedInAt, bound, wantExt string
		}{
			{"seated agent", "1008", "1009", "1008"},
			{"monitoring supervisor never signed in", "", "1009", "1009"},
		} {
			t.Run(action+"/"+phone.name, func(t *testing.T) {
				t.Parallel()
				acct, _ := newTestAgentAccount("mina", auth.StatusActive)
				authDB := &passwordResetDB{}
				rec := &orderedSignOut{signedInAt: phone.signedInAt, bound: phone.bound}
				calls := &liveCallRecorder{
					orderedCalls: orderedCalls{rec: rec},
					live:         []telephony.Snapshot{{CallID: uuid.Must(uuid.NewV7())}},
				}
				s := &Server{
					auth:        auth.NewService(queries.New(authDB), time.Hour),
					accounts:    newMemAccounts(acct),
					agents:      orderedAgents{rec: rec},
					calls:       calls,
					sipSessions: orderedPhones{rec: rec},
				}

				if action == "password reset" {
					if w := postPasswordReset(t, s, acct.UserID, "new-secret-password"); w.Code != http.StatusNoContent {
						t.Fatalf("status = %d, want 204: %s", w.Code, w.Body)
					}
				} else {
					if w := putAccount(t, s, acct, auth.StatusSuspended); w.Code != http.StatusOK {
						t.Fatalf("status = %d, want 200: %s", w.Code, w.Body)
					}
				}

				want := []string{
					"calls.EndMonitoring:" + phone.wantExt,
					"agents.Logout",
					"sipSessions.Revoke",
				}
				if !slices.Equal(rec.calls, want) {
					t.Errorf("%s did %v, want %v", action, rec.calls, want)
				}
				if got := calls.recordedCallActions(); len(got) != 0 {
					t.Errorf("%s touched live call control: %v", action, got)
				}
			})
		}
	}
}

// Case 4 (#913): a user with no agent identity and an agent who never
// registered (and is already logged out of presence) answer as they do today
// on both password reset and suspension.
func TestResetAndSuspensionWithoutAgentOrSessionSucceedAsBefore(t *testing.T) {
	t.Parallel()

	t.Run("user with no agent identity", func(t *testing.T) {
		t.Parallel()
		admin := store.Account{
			UserID:      uuid.Must(uuid.NewV7()),
			Username:    "ops-admin",
			DisplayName: "Ops Admin",
			Role:        string(auth.RoleAdmin),
			Status:      auth.StatusActive,
		}
		authDB := &passwordResetDB{}
		rec := &orderedSignOut{bound: "1009"}
		s := &Server{
			auth:        auth.NewService(queries.New(authDB), time.Hour),
			accounts:    newMemAccounts(admin),
			agents:      orderedAgents{rec: rec},
			calls:       orderedCalls{rec: rec},
			sipSessions: orderedPhones{rec: rec},
		}

		if w := postPasswordReset(t, s, admin.UserID, "new-secret-password"); w.Code != http.StatusNoContent {
			t.Fatalf("password reset status = %d, want 204: %s", w.Code, w.Body)
		}
		if w := putAccount(t, s, admin, auth.StatusSuspended); w.Code != http.StatusOK {
			t.Fatalf("suspend status = %d, want 200: %s", w.Code, w.Body)
		}
		if len(rec.calls) != 0 {
			t.Errorf("user with no agent identity caused %v", rec.calls)
		}
	})

	t.Run("agent who never registered", func(t *testing.T) {
		t.Parallel()
		acct, _ := newTestAgentAccount("tomas", auth.StatusActive)
		authDB := &passwordResetDB{}
		sipStore := newMemSIPStore()
		sw := &logoutSwitchRecorder{}
		sipSvc := newTestSIPService(sipStore, sw, acct.ExtensionNumber)
		rec := &orderedSignOut{logoutErr: agents.ErrNotLoggedIn}
		s := &Server{
			auth:        auth.NewService(queries.New(authDB), time.Hour),
			accounts:    newMemAccounts(acct),
			agents:      orderedAgents{rec: rec},
			sipSessions: sipSvc,
		}

		if w := postPasswordReset(t, s, acct.UserID, "new-secret-password"); w.Code != http.StatusNoContent {
			t.Fatalf("password reset status = %d, want 204: %s", w.Code, w.Body)
		}
		if w := putAccount(t, s, acct, auth.StatusSuspended); w.Code != http.StatusOK {
			t.Fatalf("suspend status = %d, want 200: %s", w.Code, w.Body)
		}
		if len(sw.flushedExtensions()) != 0 {
			t.Errorf("agent with no sip session flushed registrations: %v", sw.flushedExtensions())
		}
	})

	t.Run("deployment without sip sessions or agents configured", func(t *testing.T) {
		t.Parallel()
		acct, _ := newTestAgentAccount("tomas", auth.StatusActive)
		authDB := &passwordResetDB{}
		s := &Server{
			auth:     auth.NewService(queries.New(authDB), time.Hour),
			accounts: newMemAccounts(acct),
		}

		if w := postPasswordReset(t, s, acct.UserID, "new-secret-password"); w.Code != http.StatusNoContent {
			t.Fatalf("password reset status = %d, want 204: %s", w.Code, w.Body)
		}
		if w := putAccount(t, s, acct, auth.StatusSuspended); w.Code != http.StatusOK {
			t.Fatalf("suspend status = %d, want 200: %s", w.Code, w.Body)
		}
	})
}

// Case 5 (#913): when presence sign-out or the credential store is unreachable
// during a password reset or suspension, the password change / suspension still
// succeeds, web sessions still end, the remaining steps still run, and the
// failures are logged.
//
// Not parallel: swaps slog.Default() to verify the error log lines.
func TestUnreachableCredentialStoreStillCompletesResetAndLogsFailure(t *testing.T) {
	storeDown := errors.New("credential store unreachable")
	presenceDown := errors.New("presence store unreachable")

	t.Run("password reset", func(t *testing.T) {
		acct, agentID := newTestAgentAccount("mina", auth.StatusActive)
		logged := &revokeFailureLog{agentID: agentID.String()}
		prev := slog.Default()
		slog.SetDefault(slog.New(logged))
		defer slog.SetDefault(prev)

		authDB := &passwordResetDB{}
		rec := &orderedSignOut{logoutErr: presenceDown}
		phones := &fakeSIPSessions{revokeErr: storeDown}
		s := &Server{
			auth:        auth.NewService(queries.New(authDB), time.Hour),
			accounts:    newMemAccounts(acct),
			agents:      orderedAgents{rec: rec},
			sipSessions: phones,
		}

		w := postPasswordReset(t, s, acct.UserID, "new-secret-password")
		if w.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204: %s", w.Code, w.Body)
		}
		if !authDB.ran("UPDATE users") || !authDB.ran("DELETE FROM sessions") {
			t.Errorf("password reset did not finish auth writes: %v", authDB.execs)
		}
		if !slices.Equal(phones.revokedFor, []uuid.UUID{agentID}) {
			t.Errorf("revoked %v, want [%s] even after presence logout failed", phones.revokedFor, agentID)
		}
		lines := logged.records()
		if len(lines) != 2 {
			t.Fatalf("logged %d error lines, want 2 (presence + revoke)", len(lines))
		}
		var messages []string
		for _, line := range lines {
			messages = append(messages, line.Message)
		}
		if !slices.Contains(messages, "could not sign the agent out of presence on password reset") ||
			!slices.Contains(messages, "could not revoke the sip session on password reset") {
			t.Errorf("logged messages = %v", messages)
		}
	})

	t.Run("suspension", func(t *testing.T) {
		acct, agentID := newTestAgentAccount("mina", auth.StatusActive)
		logged := &revokeFailureLog{agentID: agentID.String()}
		prev := slog.Default()
		slog.SetDefault(slog.New(logged))
		defer slog.SetDefault(prev)

		accts := newMemAccounts(acct)
		phones := &fakeSIPSessions{revokeErr: storeDown}
		s := &Server{accounts: accts, sipSessions: phones}

		w := putAccount(t, s, acct, auth.StatusSuspended)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", w.Code, w.Body)
		}
		got, err := accts.Get(context.Background(), acct.UserID)
		if err != nil || got.Status != auth.StatusSuspended {
			t.Fatalf("stored account after suspension = (%+v, %v), want SUSPENDED", got, err)
		}
		if !slices.Equal(phones.revokedFor, []uuid.UUID{agentID}) {
			t.Errorf("revoked %v, want [%s]", phones.revokedFor, agentID)
		}
		lines := logged.records()
		if len(lines) != 1 {
			t.Fatalf("logged %d error lines, want 1", len(lines))
		}
		attrs := map[string]string{}
		lines[0].Attrs(func(a slog.Attr) bool {
			attrs[a.Key] = a.Value.String()
			return true
		})
		if !strings.Contains(attrs["error"], storeDown.Error()) {
			t.Errorf("logged error attr = %q, want %q", attrs["error"], storeDown.Error())
		}
	})
}

func directoryHashOf(t *testing.T, st *store.Store, ext string) *string {
	t.Helper()
	var hash *string
	if err := st.Pool.QueryRow(context.Background(),
		`SELECT a1_hash FROM luacc.directory WHERE number = $1`, ext).Scan(&hash); err != nil {
		t.Fatalf("query luacc.directory for %s: %v", ext, err)
	}
	return hash
}

// DB-backed end-to-end verification of #913 through the real router,
// PostgreSQL, auth.Service, store.AccountStore, agents.Service,
// sipsession.Service, and luacc.directory — including READY agents so a
// subsequent sofia::unregister never produces a false DEVICE_LOST.
func TestPasswordResetAndSuspensionRevokeSIPSessionInStore(t *testing.T) {
	sw := &logoutSwitchRecorder{}
	var agentSvc *agents.Service
	f := newFixtureWithStore(t, func(st *store.Store, d *Deps) {
		agentSvc = agents.NewService(st.Agents(), sw, d.Hub)
		d.Agents = agentSvc
		// The account routes are mounted with the catalogue's.
		d.Catalog = catalog.NewService(st.Catalog(), nil, st.Catalog())
		d.SIPSessions = sipsession.New(st.SIPSessions(), agentSvc, sw, sipsession.Config{
			SIPDomain: "aicc.test",
			WSSURL:    "wss://aicc.test:7443/",
			Profile:   "internal",
		}, nil, nil)
	})
	adminCookie := f.seedAdmin()
	ctx := context.Background()

	makeReady := func(t *testing.T, f *fixture, ag seeded) string {
		t.Helper()
		ext, err := agentSvc.BoundExtensionFor(ctx, ag.agentID)
		if err != nil {
			t.Fatalf("bound extension: %v", err)
		}
		if got := f.do(call{method: http.MethodPost, path: "/agent/sip-session", cookie: ag.cookie}); got.status != http.StatusOK {
			t.Fatalf("issue sip session: status %d: %.200s", got.status, got.body)
		}
		if got := f.do(call{method: http.MethodPost, path: "/agent/login", cookie: ag.cookie}); got.status != http.StatusOK {
			t.Fatalf("agent login: status %d: %.200s", got.status, got.body)
		}
		agentSvc.ObserveDevice(ctx, ext, agents.SignalRegistered)
		if got := f.do(call{method: http.MethodPost, path: "/agent/ready", cookie: ag.cookie}); got.status != http.StatusOK {
			t.Fatalf("agent ready: status %d: %.200s", got.status, got.body)
		}
		if h := directoryHashOf(t, f.st, ext); h == nil || *h == "" {
			t.Fatalf("luacc.directory a1_hash = %v before action, want non-empty", h)
		}
		return ext
	}

	assertLoggedOutWithoutDeviceLost := func(t *testing.T, st *store.Store, ag seeded, ext string) {
		t.Helper()
		// Simulate the switch's sofia::unregister arriving after FlushRegistration:
		// because presence signed out first, the agent must stay LOGGED_OUT and
		// never transition into NOT_READY(DEVICE_LOST).
		agentSvc.ObserveDevice(ctx, ext, agents.SignalUnregistered)

		stored, err := st.Agents().LoadPresence(ctx, ag.agentID)
		if err != nil {
			t.Fatalf("load persisted presence: %v", err)
		}
		if stored.CurrentState() != agents.StateLoggedOut {
			t.Errorf("persisted presence state = %q, want LOGGED_OUT", stored.CurrentState())
		}
		if stored.Reason != "" {
			t.Errorf("persisted presence reason = %q, want empty (must not record DEVICE_LOST)", stored.Reason)
		}
		if stored.ExtensionNumber != "" {
			t.Errorf("persisted presence is still signed in at %q", stored.ExtensionNumber)
		}
		if want := "agent-" + ag.name + ":Logged Out"; sw.lastStatus() != want {
			t.Errorf("last callcenter status = %q, want %q", sw.lastStatus(), want)
		}
	}

	t.Run("password reset signs READY agent out, deletes sip_sessions, clears luacc.directory and flushes", func(t *testing.T) {
		f := f.in(t)
		ext := makeReady(t, f, f.agent)

		const newPassword = "rotated-password-913"
		got := f.do(call{
			method: http.MethodPost,
			path:   "/users/" + f.agent.userID.String() + "/password",
			cookie: adminCookie,
			body:   map[string]any{"password": newPassword},
		})
		if got.status != http.StatusNoContent {
			t.Fatalf("reset password: status %d (%s): %.200s", got.status, got.code, got.body)
		}

		// Old web session is revoked; new password signs in.
		if me := f.do(call{method: http.MethodGet, path: "/auth/me", cookie: f.agent.cookie}); me.status != http.StatusUnauthorized {
			t.Errorf("old web session /auth/me = %d, want 401", me.status)
		}
		loginRes := f.do(call{
			method: http.MethodPost,
			path:   "/auth/login",
			body:   map[string]string{"username": f.agent.name, "password": newPassword},
		})
		if loginRes.status != http.StatusOK {
			t.Errorf("login with new password = %d, want 200: %.200s", loginRes.status, loginRes.body)
		}

		// Presence is LOGGED_OUT (not NOT_READY/DEVICE_LOST), SIP session row
		// is deleted, luacc.directory drops the session digest, and the switch
		// registration is flushed.
		assertLoggedOutWithoutDeviceLost(t, f.st, f.agent, ext)
		if _, err := f.st.SIPSessions().Get(ctx, f.agent.agentID); !errors.Is(err, store.ErrNoSIPSession) {
			t.Errorf("sip_sessions after reset = %v, want ErrNoSIPSession", err)
		}
		if h := directoryHashOf(t, f.st, ext); h != nil {
			t.Errorf("luacc.directory a1_hash after reset = %q, want NULL", *h)
		}
		if want := "internal:" + ext; !slices.Contains(sw.flushedExtensions(), want) {
			t.Errorf("flushed registrations = %v, want %q", sw.flushedExtensions(), want)
		}
	})

	t.Run("suspension signs READY agent out, deletes sip_sessions, clears luacc.directory and flushes once", func(t *testing.T) {
		f := f.in(t)
		ext := makeReady(t, f, f.other)

		flushesBefore := len(sw.flushedExtensions())
		got := f.do(call{
			method: http.MethodPut,
			path:   "/users/" + f.other.userID.String(),
			cookie: adminCookie,
			body: map[string]any{
				"username":    f.other.name,
				"displayName": f.other.name,
				"role":        "AGENT",
				"status":      "SUSPENDED",
				"locale":      "en",
			},
		})
		if got.status != http.StatusOK {
			t.Fatalf("suspend user: status %d (%s): %.200s", got.status, got.code, got.body)
		}

		if me := f.do(call{method: http.MethodGet, path: "/auth/me", cookie: f.other.cookie}); me.status != http.StatusForbidden || me.code != string(CodeUserSuspended) {
			t.Errorf("suspended user /auth/me = %d (%s), want 403 USER_SUSPENDED", me.status, me.code)
		}
		assertLoggedOutWithoutDeviceLost(t, f.st, f.other, ext)
		if _, err := f.st.SIPSessions().Get(ctx, f.other.agentID); !errors.Is(err, store.ErrNoSIPSession) {
			t.Errorf("sip_sessions after suspension = %v, want ErrNoSIPSession", err)
		}
		if h := directoryHashOf(t, f.st, ext); h != nil {
			t.Errorf("luacc.directory a1_hash after suspension = %q, want NULL", *h)
		}
		flushesAfterSuspend := sw.flushedExtensions()[flushesBefore:]
		if want := []string{"internal:" + ext}; !slices.Equal(flushesAfterSuspend, want) {
			t.Errorf("flushed registrations on suspension = %v, want %v", flushesAfterSuspend, want)
		}

		// Saving the already-suspended account again is idempotent: no extra flush.
		got = f.do(call{
			method: http.MethodPut,
			path:   "/users/" + f.other.userID.String(),
			cookie: adminCookie,
			body: map[string]any{
				"username":    f.other.name,
				"displayName": "Tomas Edited",
				"role":        "AGENT",
				"status":      "SUSPENDED",
				"locale":      "en",
			},
		})
		if got.status != http.StatusOK {
			t.Fatalf("re-save suspended user: status %d (%s): %.200s", got.status, got.code, got.body)
		}
		if len(sw.flushedExtensions()) != flushesBefore+1 {
			t.Errorf("re-saving already-suspended user flushed again: %v", sw.flushedExtensions())
		}
	})
}

// #929 end to end through the real router, PostgreSQL, auth.Service,
// store.AgentStore, agents.Service, sipsession.Service and luacc.directory:
// suspending an account stops a key from issuing a phone credential or
// signing that agent in, while reads and cleanup stay available; setting the
// account back to ACTIVE lets the same key through without a new key.
func TestASuspendedAccountRefusesKeyPhoneAndSignInInStore(t *testing.T) {
	sw := &logoutSwitchRecorder{}
	var agentSvc *agents.Service
	f := newFixtureWithStore(t, func(st *store.Store, d *Deps) {
		agentSvc = agents.NewService(st.Agents(), sw, d.Hub)
		d.Agents = agentSvc
		d.Catalog = catalog.NewService(st.Catalog(), nil, st.Catalog())
		d.SIPSessions = sipsession.New(st.SIPSessions(), agentSvc, sw, sipsession.Config{
			SIPDomain: "aicc.test",
			WSSURL:    "wss://aicc.test:7443/",
			Profile:   "internal",
		}, nil, nil)
	})
	adminCookie := f.seedAdmin()
	_, secret := f.issueKey(adminCookie, "agent:act", "agent:read")
	ctx := context.Background()

	// The same key works for an active agent.
	for _, path := range []string{"/agent/sip-session", "/agent/login"} {
		got := f.do(call{method: http.MethodPost, path: path, bearer: secret, actAs: f.agent.agentID.String()})
		if got.status != http.StatusOK {
			t.Fatalf("active agent %s: status %d (%s): %.200s", path, got.status, got.code, got.body)
		}
	}

	// Give the agent a live credential and sign-in, then suspend the account.
	for _, path := range []string{"/agent/sip-session", "/agent/login"} {
		got := f.do(call{method: http.MethodPost, path: path, bearer: secret, actAs: f.other.agentID.String()})
		if got.status != http.StatusOK {
			t.Fatalf("active other %s: status %d (%s): %.200s", path, got.status, got.code, got.body)
		}
	}
	ext, err := agentSvc.BoundExtensionFor(ctx, f.other.agentID)
	if err != nil {
		t.Fatalf("bound extension: %v", err)
	}
	got := f.do(call{
		method: http.MethodPut,
		path:   "/users/" + f.other.userID.String(),
		cookie: adminCookie,
		body: map[string]any{
			"username":    f.other.name,
			"displayName": f.other.name,
			"role":        "AGENT",
			"status":      "SUSPENDED",
			"locale":      "en",
		},
	})
	if got.status != http.StatusOK {
		t.Fatalf("suspend user: status %d (%s): %.200s", got.status, got.code, got.body)
	}
	if h := directoryHashOf(t, f.st, ext); h != nil {
		t.Fatalf("luacc.directory after suspension = %q, want NULL", *h)
	}
	flushesBefore := len(sw.flushedExtensions())
	presenceBefore, err := f.st.Agents().LoadPresence(ctx, f.other.agentID)
	if err != nil {
		t.Fatalf("load presence before refusal: %v", err)
	}

	got = f.do(call{method: http.MethodPost, path: "/agent/sip-session", bearer: secret, actAs: f.other.agentID.String()})
	if got.status != http.StatusForbidden || got.code != string(CodeUserSuspended) {
		t.Errorf("key POST /agent/sip-session for suspended agent = %d (%s), want 403 USER_SUSPENDED: %.200s",
			got.status, got.code, got.body)
	}
	if _, err := f.st.SIPSessions().Get(ctx, f.other.agentID); !errors.Is(err, store.ErrNoSIPSession) {
		t.Errorf("sip_sessions after refused issuance = %v, want ErrNoSIPSession", err)
	}
	if h := directoryHashOf(t, f.st, ext); h != nil {
		t.Errorf("luacc.directory after refused issuance = %q, want NULL", *h)
	}
	if len(sw.flushedExtensions()) != flushesBefore {
		t.Errorf("refused issuance flushed registrations: %v", sw.flushedExtensions()[flushesBefore:])
	}

	got = f.do(call{method: http.MethodPost, path: "/agent/login", bearer: secret, actAs: f.other.agentID.String()})
	if got.status != http.StatusForbidden || got.code != string(CodeUserSuspended) {
		t.Errorf("key POST /agent/login for suspended agent = %d (%s), want 403 USER_SUSPENDED: %.200s",
			got.status, got.code, got.body)
	}
	presenceAfter, err := f.st.Agents().LoadPresence(ctx, f.other.agentID)
	if err != nil {
		t.Fatalf("load presence after refusal: %v", err)
	}
	if presenceAfter.CurrentState() != presenceBefore.CurrentState() ||
		presenceAfter.ExtensionNumber != presenceBefore.ExtensionNumber {
		t.Errorf("presence changed on refused sign-in: %+v -> %+v", presenceBefore, presenceAfter)
	}

	// Reads and cleanup remain available to the key.
	if got := f.do(call{method: http.MethodGet, path: "/agent/presence", bearer: secret, actAs: f.other.agentID.String()}); got.status != http.StatusOK {
		t.Errorf("key GET /agent/presence for suspended agent = %d (%s), want 200", got.status, got.code)
	}
	if got := f.do(call{method: http.MethodDelete, path: "/agent/sip-session", bearer: secret, actAs: f.other.agentID.String()}); got.status != http.StatusNoContent {
		t.Errorf("key DELETE /agent/sip-session for suspended agent = %d (%s), want 204", got.status, got.code)
	}
	if got := f.do(call{method: http.MethodPost, path: "/agent/logout", bearer: secret, actAs: f.other.agentID.String()}); got.status == http.StatusForbidden {
		t.Errorf("key POST /agent/logout for suspended agent was refused: %d (%s)", got.status, got.code)
	}

	// Reactivating lets the same key through, with no restart and no new key.
	got = f.do(call{
		method: http.MethodPut,
		path:   "/users/" + f.other.userID.String(),
		cookie: adminCookie,
		body: map[string]any{
			"username":    f.other.name,
			"displayName": f.other.name,
			"role":        "AGENT",
			"status":      "ACTIVE",
			"locale":      "en",
		},
	})
	if got.status != http.StatusOK {
		t.Fatalf("reactivate user: status %d (%s): %.200s", got.status, got.code, got.body)
	}
	got = f.do(call{method: http.MethodPost, path: "/agent/sip-session", bearer: secret, actAs: f.other.agentID.String()})
	if got.status != http.StatusOK {
		t.Fatalf("key POST /agent/sip-session after reactivation = %d (%s), want 200: %.200s",
			got.status, got.code, got.body)
	}
	if _, err := f.st.SIPSessions().Get(ctx, f.other.agentID); err != nil {
		t.Errorf("sip_sessions after reactivation = %v, want a row", err)
	}
	if h := directoryHashOf(t, f.st, ext); h == nil || *h == "" {
		t.Errorf("luacc.directory after reactivation = %v, want non-empty", h)
	}
	got = f.do(call{method: http.MethodPost, path: "/agent/login", bearer: secret, actAs: f.other.agentID.String()})
	if got.status != http.StatusOK {
		t.Fatalf("key POST /agent/login after reactivation = %d (%s), want 200: %.200s",
			got.status, got.code, got.body)
	}
}
