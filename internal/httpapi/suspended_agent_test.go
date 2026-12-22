// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/agents"
	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/config"
	"github.com/rasonyang/ai-native-callcenter/internal/sipsession"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// statusDeviceStore lets a test set the account status behind an agent and
// inject a profile-read failure without a database.
type statusDeviceStore struct {
	*deviceStore
	statuses map[uuid.UUID][]string
	errs     map[uuid.UUID][]error
}

func (s *statusDeviceStore) AgentProfile(_ context.Context, id uuid.UUID) (agents.Profile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if q := s.errs[id]; len(q) > 0 {
		err := q[0]
		s.errs[id] = q[1:]
		if err != nil {
			return agents.Profile{}, err
		}
	}
	p, ok := s.profiles[id]
	if !ok {
		return agents.Profile{}, fmt.Errorf("%w: no such agent", agents.ErrUnknownAgent)
	}
	if q := s.statuses[id]; len(q) > 0 {
		p.UserStatus = q[0]
		s.statuses[id] = q[1:]
	}
	return p, nil
}

type suspendedFloor struct {
	srv       *Server
	store     *statusDeviceStore
	agentsSvc *agents.Service
	sipSvc    *sipsession.Service
	sipStore  *memSIPStore
	sw        *logoutSwitchRecorder
	stream    *streamRecorder
	secret    string
	agentID   uuid.UUID
}

func newSuspendedFloor(t *testing.T, opts ...func(*KeySubject, uuid.UUID)) *suspendedFloor {
	t.Helper()
	base := &deviceStore{
		profiles: map[uuid.UUID]agents.Profile{},
		numbers:  map[uuid.UUID]string{},
		presence: map[uuid.UUID]agents.Presence{},
		devices:  map[string]agents.Device{},
	}
	agentID := uuid.Must(uuid.NewV7())
	extID := uuid.Must(uuid.NewV7())
	base.numbers[extID] = "1001"
	base.profiles[agentID] = agents.Profile{
		AgentID: agentID, UserID: uuid.Must(uuid.NewV7()), UserStatus: auth.StatusActive,
		CallcenterName: "agent-mina", DisplayName: "Mina",
		ExtensionNumber: "1001", ExtensionID: &extID,
	}
	st := &statusDeviceStore{
		deviceStore: base,
		statuses:    map[uuid.UUID][]string{},
		errs:        map[uuid.UUID][]error{},
	}
	sw := &logoutSwitchRecorder{}
	stream := &streamRecorder{}
	agentSvc := agents.NewService(st, sw, stream)
	sipStore := newMemSIPStore()
	sipSvc := sipsession.New(sipStore, agentSvc, sw, sipsession.Config{
		SIPDomain: "aicc.test", WSSURL: "wss://aicc.test:7443/", Profile: "internal",
	}, nil, nil)

	secret := "test-key"
	subject := KeySubject{
		KeyID: uuid.Must(uuid.NewV7()), Name: "crm",
		Scopes: []string{"agent:act", "agent:read"},
	}
	for _, opt := range opts {
		opt(&subject, agentID)
	}
	srv := New(config.Config{SessionCookie: "aicc_session", SessionTTL: time.Hour}, Deps{
		Agents:      agentSvc,
		AgentDir:    noAgents{},
		SIPSessions: sipSvc,
		Keys:        stubKeys{secret: secret, subject: subject},
	})
	return &suspendedFloor{
		srv: srv, store: st, agentsSvc: agentSvc, sipSvc: sipSvc,
		sipStore: sipStore, sw: sw, stream: stream, secret: secret, agentID: agentID,
	}
}

func (f *suspendedFloor) setStatus(status string) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	p := f.store.profiles[f.agentID]
	p.UserStatus = status
	f.store.profiles[f.agentID] = p
}

func (f *suspendedFloor) failProfile(err error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.errs[f.agentID] = append(f.store.errs[f.agentID], err)
}

func (f *suspendedFloor) queueStatuses(statuses ...string) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.statuses[f.agentID] = append(f.store.statuses[f.agentID], statuses...)
}

func (f *suspendedFloor) do(method, path, actAs string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "/api/v1"+path, nil)
	r.Header.Set("Authorization", "Bearer "+f.secret)
	if actAs != "" {
		r.Header.Set("X-AICC-Agent-ID", actAs)
	}
	w := httptest.NewRecorder()
	f.srv.router().ServeHTTP(w, r)
	return w
}

func (f *suspendedFloor) hasPhoneCredential() bool {
	_, err := f.sipStore.Get(context.Background(), f.agentID)
	return err == nil
}

func wantReplyCode(t *testing.T, w *httptest.ResponseRecorder, status int, code ErrorCode) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status = %d, want %d: %s", w.Code, status, w.Body)
	}
	if code == "" {
		return
	}
	var body struct {
		Error struct {
			Code ErrorCode `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v: %s", err, w.Body)
	}
	if body.Error.Code != code {
		t.Errorf("code = %s, want %s: %s", body.Error.Code, code, w.Body)
	}
}

func TestAKeyCannotIssueOrSignInASuspendedAgent(t *testing.T) {
	t.Parallel()
	f := newSuspendedFloor(t)
	actAs := f.agentID.String()
	ctx := context.Background()

	// An active agent with the same key and header is unchanged.
	wantReplyCode(t, f.do(http.MethodPost, "/agent/sip-session", actAs), http.StatusOK, "")
	if !f.hasPhoneCredential() {
		t.Fatal("an active agent got no phone credential")
	}
	wantReplyCode(t, f.do(http.MethodPost, "/agent/login", actAs), http.StatusOK, "")
	if storedPresence(t, f.agentsSvc, f.agentID).IsLoggedOut() {
		t.Fatal("an active agent was not signed in")
	}

	// Suspend the account and run the #913 cleanup the account update does.
	f.setStatus(auth.StatusSuspended)
	if _, err := f.agentsSvc.Logout(ctx, f.agentID); err != nil {
		t.Fatalf("logout after suspension: %v", err)
	}
	if err := f.sipSvc.Revoke(ctx, f.agentID); err != nil {
		t.Fatalf("revoke after suspension: %v", err)
	}
	flushesBefore := len(f.sw.flushedExtensions())
	statusBefore := f.sw.lastStatus()
	eventsBefore := f.stream.count()

	// Issuing and signing in are refused, and neither writes anything.
	wantReplyCode(t, f.do(http.MethodPost, "/agent/sip-session", actAs),
		http.StatusForbidden, CodeUserSuspended)
	if f.hasPhoneCredential() {
		t.Error("a suspended account was left a phone credential")
	}
	if got := len(f.sw.flushedExtensions()); got != flushesBefore {
		t.Errorf("issuance during suspension flushed %d more registrations", got-flushesBefore)
	}
	wantReplyCode(t, f.do(http.MethodPost, "/agent/login", actAs),
		http.StatusForbidden, CodeUserSuspended)
	if !storedPresence(t, f.agentsSvc, f.agentID).IsLoggedOut() {
		t.Error("a suspended account was signed in")
	}
	if got := f.stream.count(); got != eventsBefore {
		t.Errorf("sign-in refusal published %d events", got-eventsBefore)
	}
	if got := f.sw.lastStatus(); got != statusBefore {
		t.Errorf("sign-in refusal mirrored status %q, want unchanged %q", got, statusBefore)
	}

	// Reads and cleanup stay available to the key.
	wantReplyCode(t, f.do(http.MethodGet, "/agent/presence", actAs), http.StatusOK, "")
	wantReplyCode(t, f.do(http.MethodDelete, "/agent/sip-session", actAs), http.StatusNoContent, "")
	logout := f.do(http.MethodPost, "/agent/logout", actAs)
	if logout.Code == http.StatusForbidden {
		t.Errorf("logout of a suspended agent was refused: %s", logout.Body)
	}

	// Reactivating the account lets the same key work again, without a restart.
	f.setStatus(auth.StatusActive)
	wantReplyCode(t, f.do(http.MethodPost, "/agent/sip-session", actAs), http.StatusOK, "")
	if !f.hasPhoneCredential() {
		t.Error("reactivated account got no phone credential")
	}
	wantReplyCode(t, f.do(http.MethodPost, "/agent/login", actAs), http.StatusOK, "")
	if storedPresence(t, f.agentsSvc, f.agentID).IsLoggedOut() {
		t.Error("reactivated account could not sign in")
	}
}

func TestAKeyBoundToASuspendedAgentIsRefusedWithoutAHeader(t *testing.T) {
	t.Parallel()
	f := newSuspendedFloor(t, func(subject *KeySubject, agentID uuid.UUID) {
		subject.AgentID = agentID
	})

	// The bound active agent works without X-AICC-Agent-ID.
	wantReplyCode(t, f.do(http.MethodPost, "/agent/sip-session", ""), http.StatusOK, "")
	wantReplyCode(t, f.do(http.MethodPost, "/agent/login", ""), http.StatusOK, "")

	ctx := context.Background()
	f.setStatus(auth.StatusSuspended)
	if _, err := f.agentsSvc.Logout(ctx, f.agentID); err != nil {
		t.Fatalf("logout after suspension: %v", err)
	}
	if err := f.sipSvc.Revoke(ctx, f.agentID); err != nil {
		t.Fatalf("revoke after suspension: %v", err)
	}

	wantReplyCode(t, f.do(http.MethodPost, "/agent/sip-session", ""),
		http.StatusForbidden, CodeUserSuspended)
	if f.hasPhoneCredential() {
		t.Error("a key bound to a suspended agent got a phone credential")
	}
	wantReplyCode(t, f.do(http.MethodPost, "/agent/login", ""),
		http.StatusForbidden, CodeUserSuspended)
	if !storedPresence(t, f.agentsSvc, f.agentID).IsLoggedOut() {
		t.Error("a key bound to a suspended agent signed them in")
	}
}

func TestAnUnreadableAgentAccountIsStorageDownNotASilentPass(t *testing.T) {
	t.Parallel()
	for name, storeErr := range map[string]error{
		"wrapped storage sentinel": fmt.Errorf("%w: database is down", agents.ErrStorage),
		"plain store failure":      errors.New("database is down"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newSuspendedFloor(t)
			actAs := f.agentID.String()

			f.failProfile(storeErr)
			wantReplyCode(t, f.do(http.MethodPost, "/agent/sip-session", actAs),
				http.StatusServiceUnavailable, CodeStorageDown)
			if f.hasPhoneCredential() {
				t.Error("a credential was written after the account lookup failed")
			}

			f.failProfile(storeErr)
			wantReplyCode(t, f.do(http.MethodPost, "/agent/login", actAs),
				http.StatusServiceUnavailable, CodeStorageDown)
			if !storedPresence(t, f.agentsSvc, f.agentID).IsLoggedOut() {
				t.Error("an agent was signed in after the account lookup failed")
			}
		})
	}
}

// Added case from #929: a request authenticated before the suspension commits
// reaches Issue with a context that still says it is allowed to ask. The
// service's own status reads refuse it and leave no credential. The second
// subtest suspends between the pre-write and post-write reads, proving the
// post-write check also removes a row the request had already written.
func TestASuspensionCommittedBeforeOrDuringIssuanceLeavesNoCredential(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		run  func(f *suspendedFloor, r *http.Request) *httptest.ResponseRecorder
	}{
		{
			name: "suspended before Issue",
			run: func(f *suspendedFloor, r *http.Request) *httptest.ResponseRecorder {
				f.setStatus(auth.StatusSuspended)
				w := httptest.NewRecorder()
				f.srv.CreateAgentSIPSession(w, r)
				return w
			},
		},
		{
			name: "suspended during Issue",
			run: func(f *suspendedFloor, r *http.Request) *httptest.ResponseRecorder {
				// The real directory reads the profile for the status, the bound
				// extension, and then the status again after the write.
				f.queueStatuses(auth.StatusActive, auth.StatusActive, auth.StatusSuspended)
				w := httptest.NewRecorder()
				f.srv.CreateAgentSIPSession(w, r)
				return w
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newSuspendedFloor(t)
			ac := AuthContext{
				Kind:      SubjectUser,
				SubjectID: uuid.Must(uuid.NewV7()), SubjectName: "mina",
				AgentID: f.agentID, SessionExpiresAt: time.Now().Add(time.Hour),
				scopes: grantedScopes(auth.RoleAgent),
			}
			r := httptest.NewRequest(http.MethodPost, "/api/v1/agent/sip-session", nil)
			r = r.WithContext(contextWithAuth(r.Context(), ac))

			w := tc.run(f, r)
			wantReplyCode(t, w, http.StatusForbidden, CodeUserSuspended)
			if f.hasPhoneCredential() {
				t.Error("a credential was left for the suspended account")
			}
		})
	}
}

// The phone credential's service-level refusal is mapped by the handler, not
// turned into STORAGE_DOWN.
func TestIssuingASessionForASuspendedAccountIsForbidden(t *testing.T) {
	t.Parallel()
	phones := &fakeSIPSessions{issueErr: auth.ErrUserSuspended}
	w, _ := createSession(t, agentWithSession(time.Now().Add(time.Hour)), phones)
	wantReplyCode(t, w, http.StatusForbidden, CodeUserSuspended)
}

// The existing fake store still exposes "no such agent" as forbidden rather
// than turning an absent identity into a suspension or a storage failure.
func TestAgentLoginForAnUnknownAgentIsForbidden(t *testing.T) {
	t.Parallel()
	f := newSuspendedFloor(t)
	other := uuid.Must(uuid.NewV7()).String()
	wantReplyCode(t, f.do(http.MethodPost, "/agent/login", other),
		http.StatusForbidden, CodeForbidden)
	if _, err := f.sipStore.Get(context.Background(), f.agentID); !errors.Is(err, store.ErrNoSIPSession) {
		t.Fatalf("fixture credential = %v, want ErrNoSIPSession", err)
	}
}
