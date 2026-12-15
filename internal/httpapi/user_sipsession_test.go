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

// #913: resetting an account's password or suspending an account revokes its
// agent's SIP session credential and flushes its switch registration, leaving
// any established call up and logging revocation failures without failing the
// HTTP response.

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
	mu   sync.Mutex
	rows map[uuid.UUID]store.SIPSession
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
	row, ok := s.rows[agentID]
	if !ok {
		return "", store.ErrNoSIPSession
	}
	delete(s.rows, agentID)
	return row.Extension, nil
}

func (s *memSIPStore) PurgeExpired(context.Context) (int64, error) { return 0, nil }

type staticSIPDirectory struct{ ext string }

func (d staticSIPDirectory) BoundExtensionFor(context.Context, uuid.UUID) string { return d.ext }

// callActionRecorder wraps stubCalls and records any call-control mutation, so
// a test can verify an established call is left alone.
type callActionRecorder struct {
	stubCalls
	mu      sync.Mutex
	actions []string
	live    []telephony.Snapshot
}

func (c *callActionRecorder) record(action string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.actions = append(c.actions, action)
}

func (c *callActionRecorder) Hangup(_ context.Context, callID, _ uuid.UUID) error {
	c.record("Hangup:" + callID.String())
	return nil
}

func (c *callActionRecorder) EndCall(_ context.Context, callID uuid.UUID) error {
	c.record("EndCall:" + callID.String())
	return nil
}

func (c *callActionRecorder) EndMonitoring(_ context.Context, extension string) {
	c.record("EndMonitoring:" + extension)
}

func (c *callActionRecorder) Hold(_ context.Context, callID, _ uuid.UUID) error {
	c.record("Hold:" + callID.String())
	return nil
}

func (c *callActionRecorder) Transfer(_ context.Context, callID, _ uuid.UUID, dest string) error {
	c.record("Transfer:" + callID.String() + ":" + dest)
	return nil
}

func (c *callActionRecorder) CallsForAgent(uuid.UUID) []telephony.Snapshot { return c.live }
func (c *callActionRecorder) AllCalls() []telephony.Snapshot               { return c.live }

func (c *callActionRecorder) recorded() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.actions...)
}

// revokeFailureLog captures slog error records whose agentId matches one
// agent, for asserting a credential-store outage is logged without failing the
// HTTP response.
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
	return sipsession.New(sipStore, staticSIPDirectory{ext: ext}, sw, sipsession.Config{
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

// Case 2 (#913): suspending an active account revokes its SIP session
// credential and flushes its registration. Editing an active account, editing
// an already-suspended account, or a refused suspension (last admin) leaves
// the phone credential alone.
func TestSuspendingAnAccountRevokesPhoneCredentialAndFlushesRegistration(t *testing.T) {
	t.Parallel()

	t.Run("transition to SUSPENDED revokes and flushes", func(t *testing.T) {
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

	t.Run("editing an already-SUSPENDED account does not revoke again", func(t *testing.T) {
		t.Parallel()
		acct, _ := newTestAgentAccount("mina", auth.StatusSuspended)
		phones := &fakeSIPSessions{}
		s := &Server{accounts: newMemAccounts(acct), sipSessions: phones}

		acct.DisplayName = "Mina Still Suspended"
		w := putAccount(t, s, acct, auth.StatusSuspended)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", w.Code, w.Body)
		}
		if len(phones.revokedFor) != 0 {
			t.Errorf("editing an already-suspended account called Revoke for %v", phones.revokedFor)
		}
	})

	t.Run("refused suspension leaves the credential untouched", func(t *testing.T) {
		t.Parallel()
		acct, _ := newTestAgentAccount("boss", auth.StatusActive)
		acct.Role = string(auth.RoleAdmin)
		accts := newMemAccounts(acct)
		accts.updateErr = store.ErrLastAdmin
		phones := &fakeSIPSessions{}
		s := &Server{accounts: accts, sipSessions: phones}

		w := putAccount(t, s, acct, auth.StatusSuspended)
		if w.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409: %s", w.Code, w.Body)
		}
		if len(phones.revokedFor) != 0 {
			t.Errorf("refused suspension called Revoke for %v", phones.revokedFor)
		}
	})
}

// Case 3 (#913): an agent on a live call when the password is reset (or the
// account is suspended) keeps their established call; only the SIP session
// credential is revoked and its registration flushed, matching logout's rule.
func TestPasswordResetAndSuspensionLeaveAnEstablishedCallUp(t *testing.T) {
	t.Parallel()

	for _, action := range []string{"password reset", "suspension"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			acct, agentID := newTestAgentAccount("mina", auth.StatusActive)
			authDB := &passwordResetDB{}
			sipStore := newMemSIPStore()
			sw := &logoutSwitchRecorder{}
			sipSvc := newTestSIPService(sipStore, sw, acct.ExtensionNumber)

			if _, err := sipSvc.Issue(context.Background(), agentID, time.Now().Add(time.Hour)); err != nil {
				t.Fatalf("issue sip session: %v", err)
			}

			calls := &callActionRecorder{
				live: []telephony.Snapshot{{CallID: uuid.Must(uuid.NewV7())}},
			}
			agentRec := &orderedSignOut{signedInAt: acct.ExtensionNumber, bound: acct.ExtensionNumber}
			s := &Server{
				auth:        auth.NewService(queries.New(authDB), time.Hour),
				accounts:    newMemAccounts(acct),
				agents:      orderedAgents{rec: agentRec},
				calls:       calls,
				sipSessions: sipSvc,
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

			if _, err := sipStore.Get(context.Background(), agentID); !errors.Is(err, store.ErrNoSIPSession) {
				t.Errorf("sip session after %s = %v, want ErrNoSIPSession", action, err)
			}
			if want := []string{"internal:1001"}; !slices.Equal(sw.flushedExtensions(), want) {
				t.Errorf("flushed registrations = %v, want %v", sw.flushedExtensions(), want)
			}
			if got := calls.recorded(); len(got) != 0 {
				t.Errorf("%s touched live call control: %v", action, got)
			}
			if len(agentRec.calls) != 0 {
				t.Errorf("%s touched agent presence: %v", action, agentRec.calls)
			}
		})
	}
}

// Case 4 (#913): a user with no agent identity and an agent who never
// registered answer as they do today on both password reset and suspension.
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
		phones := &fakeSIPSessions{}
		s := &Server{
			auth:        auth.NewService(queries.New(authDB), time.Hour),
			accounts:    newMemAccounts(admin),
			sipSessions: phones,
		}

		if w := postPasswordReset(t, s, admin.UserID, "new-secret-password"); w.Code != http.StatusNoContent {
			t.Fatalf("password reset status = %d, want 204: %s", w.Code, w.Body)
		}
		if w := putAccount(t, s, admin, auth.StatusSuspended); w.Code != http.StatusOK {
			t.Fatalf("suspend status = %d, want 200: %s", w.Code, w.Body)
		}
		if len(phones.revokedFor) != 0 {
			t.Errorf("user with no agent identity caused Revoke(%v)", phones.revokedFor)
		}
	})

	t.Run("agent who never registered", func(t *testing.T) {
		t.Parallel()
		acct, _ := newTestAgentAccount("tomas", auth.StatusActive)
		authDB := &passwordResetDB{}
		sipStore := newMemSIPStore()
		sw := &logoutSwitchRecorder{}
		sipSvc := newTestSIPService(sipStore, sw, acct.ExtensionNumber)
		s := &Server{
			auth:        auth.NewService(queries.New(authDB), time.Hour),
			accounts:    newMemAccounts(acct),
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

	t.Run("deployment without sip sessions configured", func(t *testing.T) {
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

// Case 5 (#913): when the credential store is unreachable during a password
// reset or suspension, the password change / suspension still succeeds, web
// sessions still end, and the revocation failure is logged.
//
// Not parallel: swaps slog.Default() to verify the error log line.
func TestUnreachableCredentialStoreStillCompletesResetAndLogsFailure(t *testing.T) {
	storeDown := errors.New("credential store unreachable")

	t.Run("password reset", func(t *testing.T) {
		acct, agentID := newTestAgentAccount("mina", auth.StatusActive)
		logged := &revokeFailureLog{agentID: agentID.String()}
		prev := slog.Default()
		slog.SetDefault(slog.New(logged))
		defer slog.SetDefault(prev)

		authDB := &passwordResetDB{}
		phones := &fakeSIPSessions{revokeErr: storeDown}
		s := &Server{
			auth:        auth.NewService(queries.New(authDB), time.Hour),
			accounts:    newMemAccounts(acct),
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
// PostgreSQL, auth.Service, store.AccountStore, sipsession.Service, and
// luacc.directory.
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

	t.Run("password reset deletes sip_sessions, clears luacc.directory a1_hash and flushes", func(t *testing.T) {
		f := f.in(t)
		ext := agentSvc.BoundExtensionFor(ctx, f.agent.agentID)
		if got := f.do(call{method: http.MethodPost, path: "/agent/sip-session", cookie: f.agent.cookie}); got.status != http.StatusOK {
			t.Fatalf("issue sip session: status %d: %.200s", got.status, got.body)
		}
		if h := directoryHashOf(t, f.st, ext); h == nil || *h == "" {
			t.Fatalf("luacc.directory a1_hash = %v before reset, want non-empty", h)
		}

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

		// SIP session row is deleted, luacc.directory drops the session digest,
		// and the switch registration is flushed.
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

	t.Run("suspension deletes sip_sessions, clears luacc.directory a1_hash and flushes once", func(t *testing.T) {
		f := f.in(t)
		ext := agentSvc.BoundExtensionFor(ctx, f.other.agentID)
		if got := f.do(call{method: http.MethodPost, path: "/agent/sip-session", cookie: f.other.cookie}); got.status != http.StatusOK {
			t.Fatalf("issue sip session: status %d: %.200s", got.status, got.body)
		}
		if h := directoryHashOf(t, f.st, ext); h == nil || *h == "" {
			t.Fatalf("luacc.directory a1_hash = %v before suspension, want non-empty", h)
		}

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

		// Saving the already-suspended account again does not flush again.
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
