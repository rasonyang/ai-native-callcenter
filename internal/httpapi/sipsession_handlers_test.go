// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/agents"
	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/config"
	"github.com/rasonyang/ai-native-callcenter/internal/sipsession"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// fakeSIPSessions records what it was asked for and answers what a test set up.
type fakeSIPSessions struct {
	issued    sipsession.Issued
	issueErr  error
	revokeErr error
	live      sipsession.LiveSession
	liveErr   error

	issuedFor  []uuid.UUID
	issuedTill []time.Time
	revokedFor []uuid.UUID
	liveFor    []uuid.UUID
}

func (f *fakeSIPSessions) Issue(_ context.Context, agentID uuid.UUID, expiresAt time.Time) (sipsession.Issued, error) {
	f.issuedFor = append(f.issuedFor, agentID)
	f.issuedTill = append(f.issuedTill, expiresAt)
	if f.issueErr != nil {
		return sipsession.Issued{}, f.issueErr
	}
	out := f.issued
	out.ExpiresAt = expiresAt
	return out, nil
}

func (f *fakeSIPSessions) Revoke(_ context.Context, agentID uuid.UUID) error {
	f.revokedFor = append(f.revokedFor, agentID)
	return f.revokeErr
}

func (f *fakeSIPSessions) Live(_ context.Context, agentID uuid.UUID) (sipsession.LiveSession, error) {
	f.liveFor = append(f.liveFor, agentID)
	if f.liveErr != nil {
		return sipsession.LiveSession{}, f.liveErr
	}
	return f.live, nil
}

func phoneCredential() sipsession.Issued {
	return sipsession.Issued{
		SIPDomain: "aicc.test",
		WSSURL:    "wss://aicc.test:7443/",
		Account:   "1001",
		A1Hash:    "0123456789abcdef0123456789abcdef",
	}
}

// createSession runs the handler as whoever the AuthContext says.
func createSession(t *testing.T, ac AuthContext, phones SIPSessionService) (*httptest.ResponseRecorder, *Server) {
	t.Helper()
	s := &Server{cfg: config.Config{SessionTTL: 12 * time.Hour}, sipSessions: phones}
	r := httptest.NewRequest(http.MethodPost, "/api/v1/agent/sip-session", nil)
	r = r.WithContext(contextWithAuth(r.Context(), ac))
	w := httptest.NewRecorder()
	s.CreateAgentSIPSession(w, r)
	return w, s
}

// agentWithSession is a signed-in agent whose browser session ends at a known
// moment, which is what the phone's credential has to follow.
func agentWithSession(expiresAt time.Time) AuthContext {
	return AuthContext{
		Kind: SubjectUser, SubjectID: uuid.Must(uuid.NewV7()), SubjectName: "mina",
		AgentID: uuid.Must(uuid.NewV7()), SessionExpiresAt: expiresAt,
		scopes: grantedScopes(auth.RoleAgent),
	}
}

// The five fields are what a phone needs to register, and nothing else is in
// the answer — no password, under that name or any other.
func TestIssuingASessionAnswersEverythingThePhoneNeedsAndNoPassword(t *testing.T) {
	t.Parallel()
	expires := time.Now().Add(90 * time.Minute).UTC().Truncate(time.Second)
	phones := &fakeSIPSessions{issued: phoneCredential()}
	ac := agentWithSession(expires)

	w, _ := createSession(t, ac, phones)
	if w.Code != http.StatusOK {
		t.Fatalf("http = %d: %s", w.Code, w.Body)
	}

	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	want := map[string]any{
		"sipDomain": "aicc.test",
		"wssUrl":    "wss://aicc.test:7443/",
		"account":   "1001",
		"a1Hash":    "0123456789abcdef0123456789abcdef",
	}
	for key, value := range want {
		if got[key] != value {
			t.Errorf("%s = %v, want %v", key, got[key], value)
		}
	}
	if _, ok := got["expiresAt"]; !ok {
		t.Error("the phone was not told when its credential stops working")
	}
	if len(got) != len(want)+1 {
		t.Errorf("the answer carries %v, want exactly the five contract fields", keysOf(got))
	}
	// Named explicitly, because the whole design is that this key can never
	// exist: the password is generated, hashed and dropped.
	for _, forbidden := range []string{"password", "secret", "sipPassword"} {
		if _, ok := got[forbidden]; ok {
			t.Errorf("the answer carries a %q field", forbidden)
		}
	}
}

// The phone is signed in for exactly as long as the person is.
func TestAPhonesCredentialExpiresWithTheBrowserSession(t *testing.T) {
	t.Parallel()
	expires := time.Now().Add(37 * time.Minute).UTC().Truncate(time.Second)
	phones := &fakeSIPSessions{issued: phoneCredential()}

	w, _ := createSession(t, agentWithSession(expires), phones)
	if w.Code != http.StatusOK {
		t.Fatalf("http = %d: %s", w.Code, w.Body)
	}
	if len(phones.issuedTill) != 1 || !phones.issuedTill[0].Equal(expires) {
		t.Fatalf("minted until %v, want the session's own expiry %v", phones.issuedTill, expires)
	}

	var got struct {
		ExpiresAt time.Time `json:"expiresAt"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !got.ExpiresAt.Equal(expires) {
		t.Errorf("expiresAt = %v, want %v", got.ExpiresAt, expires)
	}
}

// A key has no session to follow, so its credential gets the deployment's
// session lifetime from now — the same window a person would have had, rather
// than a credential with no end.
func TestAKeyGetsTheDeploymentsSessionLifetime(t *testing.T) {
	t.Parallel()
	phones := &fakeSIPSessions{issued: phoneCredential()}
	ac := AuthContext{
		Kind: SubjectKey, SubjectID: uuid.Must(uuid.NewV7()), SubjectName: "crm",
		AgentID: uuid.Must(uuid.NewV7()), scopes: grantedScopes(auth.RoleAgent),
	}

	before := time.Now()
	w, _ := createSession(t, ac, phones)
	if w.Code != http.StatusOK {
		t.Fatalf("http = %d: %s", w.Code, w.Body)
	}
	got := phones.issuedTill[0]
	if got.Before(before.Add(11*time.Hour)) || got.After(time.Now().Add(13*time.Hour)) {
		t.Errorf("minted until %v, want about 12h from now", got)
	}
}

// An agent with no phone bound is a conflict, not a validation failure: the
// request was well formed and there is nothing to put in it that would help.
func TestAnAgentWithNoPhoneIsToldItIsAConflict(t *testing.T) {
	t.Parallel()
	phones := &fakeSIPSessions{issueErr: sipsession.ErrNoExtensionBound}

	w, _ := createSession(t, agentWithSession(time.Now().Add(time.Hour)), phones)
	if w.Code != http.StatusConflict {
		t.Fatalf("http = %d: %s", w.Code, w.Body)
	}
	if code := errorCodeOf(t, w); code != string(CodeConflict) {
		t.Errorf("code = %s, want %s", code, CodeConflict)
	}
}

func TestAStorageFailureIsReportedAsStorageDown(t *testing.T) {
	t.Parallel()
	phones := &fakeSIPSessions{issueErr: errors.New("connection refused")}

	w, _ := createSession(t, agentWithSession(time.Now().Add(time.Hour)), phones)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("http = %d: %s", w.Code, w.Body)
	}
	if code := errorCodeOf(t, w); code != string(CodeStorageDown) {
		t.Errorf("code = %s, want %s", code, CodeStorageDown)
	}
	// Whatever went wrong, the answer says nothing a caller could mistake for
	// a credential.
	if len(phones.issuedFor) != 1 {
		t.Errorf("the service was asked %d times", len(phones.issuedFor))
	}
}

// A supervisor with no agent identity has no phone that is theirs to
// register, and the refusal says which fact is missing.
func TestASupervisorWithNoAgentIdentityIsRefused(t *testing.T) {
	t.Parallel()
	phones := &fakeSIPSessions{issued: phoneCredential()}
	ac := AuthContext{
		Kind: SubjectUser, SubjectID: uuid.Must(uuid.NewV7()), SubjectName: "priya",
		SessionExpiresAt: time.Now().Add(time.Hour),
		scopes:           grantedScopes(auth.RoleSupervisor),
	}

	w, _ := createSession(t, ac, phones)
	if w.Code != http.StatusForbidden {
		t.Fatalf("http = %d: %s", w.Code, w.Body)
	}
	if code := errorCodeOf(t, w); code != string(CodeAgentRequired) {
		t.Errorf("code = %s, want %s", code, CodeAgentRequired)
	}
	if len(phones.issuedFor) != 0 {
		t.Error("a credential was minted for a subject with no agent identity")
	}
}

func TestRevokingASessionAnswers204(t *testing.T) {
	t.Parallel()
	phones := &fakeSIPSessions{}
	ac := agentWithSession(time.Now().Add(time.Hour))
	s := &Server{cfg: config.Config{SessionTTL: time.Hour}, sipSessions: phones}

	r := httptest.NewRequest(http.MethodDelete, "/api/v1/agent/sip-session", nil)
	r = r.WithContext(contextWithAuth(r.Context(), ac))
	w := httptest.NewRecorder()
	s.DeleteAgentSIPSession(w, r)

	if w.Code != http.StatusNoContent {
		t.Fatalf("http = %d: %s", w.Code, w.Body)
	}
	if w.Body.Len() != 0 {
		t.Errorf("a 204 carried a body: %s", w.Body)
	}
	if len(phones.revokedFor) != 1 || phones.revokedFor[0] != ac.AgentID {
		t.Errorf("revoked %v, want the caller's own agent identity", phones.revokedFor)
	}

	// Idempotent: asking again is asking for a state that already holds.
	w2 := httptest.NewRecorder()
	s.DeleteAgentSIPSession(w2, r)
	if w2.Code != http.StatusNoContent {
		t.Errorf("a second revocation = %d, want 204", w2.Code)
	}
}

// Signing out of the browser signs the phone out too. A closed tab that keeps
// its registration keeps being rung, which is the whole failure this feature
// exists to end.
func TestSigningOutRevokesThePhoneToo(t *testing.T) {
	t.Parallel()
	phones := &fakeSIPSessions{}
	ac := agentWithSession(time.Now().Add(time.Hour))
	s := &Server{cfg: config.Config{SessionCookie: "aicc_session"}, sipSessions: phones}

	r := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
	r = r.WithContext(contextWithAuth(r.Context(), ac))
	w := httptest.NewRecorder()
	s.Logout(w, r)

	if w.Code != http.StatusNoContent {
		t.Fatalf("http = %d: %s", w.Code, w.Body)
	}
	if len(phones.revokedFor) != 1 || phones.revokedFor[0] != ac.AgentID {
		t.Errorf("logout revoked %v, want the signed-in agent's phone", phones.revokedFor)
	}
}

// /auth/me reports the phone the switch actually holds, not what was issued.
func TestGetMeReportsTheDeviceTheSwitchHolds(t *testing.T) {
	t.Parallel()
	ac := agentWithSession(time.Now().Add(time.Hour))

	t.Run("registered", func(t *testing.T) {
		s := &Server{agents: registeredAgentPhone{}, agentDir: staffedAgent{}}
		got := getMe(t, s, ac)
		if !got.IsDeviceRegistered {
			t.Error("isDeviceRegistered = false for a phone the switch holds")
		}
		if got.DeviceAccount == nil || *got.DeviceAccount != "1001" {
			t.Errorf("deviceAccount = %v, want the bound extension", got.DeviceAccount)
		}
	})

	t.Run("not registered", func(t *testing.T) {
		s := &Server{agents: stubAgents{}, agentDir: staffedAgent{}}
		got := getMe(t, s, ac)
		if got.IsDeviceRegistered {
			t.Error("isDeviceRegistered = true for a phone the switch has never seen")
		}
		if got.DeviceAccount != nil {
			t.Errorf("deviceAccount = %v, want nothing rather than an invented number", *got.DeviceAccount)
		}
	})

	t.Run("not an agent", func(t *testing.T) {
		s := &Server{agents: registeredAgentPhone{}, agentDir: staffedAgent{}}
		supervisor := AuthContext{
			Kind: SubjectUser, SubjectID: uuid.Must(uuid.NewV7()), SubjectName: "priya",
			scopes: grantedScopes(auth.RoleSupervisor),
		}
		got := getMe(t, s, supervisor)
		if got.IsDeviceRegistered || got.DeviceAccount != nil {
			t.Error("a subject with no agent identity was given somebody's phone")
		}
	})
}

type meAnswer struct {
	IsDeviceRegistered bool    `json:"isDeviceRegistered"`
	DeviceAccount      *string `json:"deviceAccount"`
}

func getMe(t *testing.T, s *Server, ac AuthContext) meAnswer {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	r = r.WithContext(contextWithAuth(r.Context(), ac))
	w := httptest.NewRecorder()
	s.GetMe(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("http = %d: %s", w.Code, w.Body)
	}
	var got meAnswer
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return got
}

// registeredAgentPhone is an agent whose phone the switch holds a registration
// for, at the extension bound to them.
type registeredAgentPhone struct{ stubAgents }

func (registeredAgentPhone) DeviceAtExtension(_ context.Context, extension string) (bool, bool, bool, error) {
	return extension == "1001", extension == "1001", extension == "1001", nil
}
func (registeredAgentPhone) BoundExtensionFor(context.Context, uuid.UUID) (string, error) {
	return "1001", nil
}

// phoneBook is an agent bound to 1001 whose state is whatever the test set and
// whose phone is whatever the switch last said: as in the real service, every
// read of presence joins the phone as it is stored then.
type phoneBook struct {
	stubAgents
	presence   agents.Presence
	registered map[string]bool
}

func (b *phoneBook) Presence(context.Context, uuid.UUID) (agents.Presence, error) {
	p := b.presence
	p.BoundExtensionNumber = "1001"
	p.IsRegistered = b.registered["1001"]
	return p, nil
}
func (b *phoneBook) BoundExtensionFor(context.Context, uuid.UUID) (string, error) {
	return "1001", nil
}
func (b *phoneBook) DeviceAtExtension(_ context.Context, extension string) (bool, bool, bool, error) {
	r, known := b.registered[extension]
	return r, r, known, nil
}

// The phone is on the desk whether or not the agent has signed into presence.
func TestGetMeReportsThePhoneBeforeTheAgentSignsIn(t *testing.T) {
	t.Parallel()
	ac := agentWithSession(time.Now().Add(time.Hour))
	book := &phoneBook{registered: map[string]bool{"1001": true}}
	s := &Server{agents: book, agentDir: staffedAgent{}}

	got := getMe(t, s, ac)
	if !got.IsDeviceRegistered || got.DeviceAccount == nil || *got.DeviceAccount != "1001" {
		t.Errorf("registered phone, no presence: %v/%v, want true/1001", got.IsDeviceRegistered, got.DeviceAccount)
	}

	book.registered["1001"] = false
	got = getMe(t, s, ac)
	if got.IsDeviceRegistered || got.DeviceAccount != nil {
		t.Errorf("unregistered phone: %v/%v, want false/null", got.IsDeviceRegistered, got.DeviceAccount)
	}
}

func getPresence(t *testing.T, s *Server, ac AuthContext) meAnswer {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/agent/presence", nil)
	r = r.WithContext(contextWithAuth(r.Context(), ac))
	w := httptest.NewRecorder()
	s.GetAgentPresence(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("http = %d: %s", w.Code, w.Body)
	}
	var got meAnswer
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return got
}

// A signed-out agent's extension is the bound one, so the presence answers
// for that phone rather than for whatever the presence last copied.
func TestAgentPresenceReportsThePhoneWhileSignedOut(t *testing.T) {
	t.Parallel()
	ac := agentWithSession(time.Now().Add(time.Hour))
	book := &phoneBook{registered: map[string]bool{"1001": true}}
	s := &Server{agents: book}

	got := getPresence(t, s, ac)
	if !got.IsDeviceRegistered || got.DeviceAccount == nil || *got.DeviceAccount != "1001" {
		t.Errorf("registered phone, signed out: %v/%v, want true/1001", got.IsDeviceRegistered, got.DeviceAccount)
	}

	book.registered["1001"] = false
	got = getPresence(t, s, ac)
	if got.IsDeviceRegistered || got.DeviceAccount != nil {
		t.Errorf("unregistered phone, signed out: %v/%v, want false/null", got.IsDeviceRegistered, got.DeviceAccount)
	}
}

// After a logout the presence stops being updated, so its own copy of the
// registration goes stale; the answer must follow the switch instead.
func TestAgentPresenceDoesNotKeepAStaleRegistrationAfterLogout(t *testing.T) {
	t.Parallel()
	ac := agentWithSession(time.Now().Add(time.Hour))
	var signedIn agents.Presence
	if err := signedIn.Login("1001", time.Now()); err != nil {
		t.Fatal(err)
	}
	signedIn.IsRegistered = true
	book := &phoneBook{presence: signedIn, registered: map[string]bool{"1001": true}}
	s := &Server{agents: book}

	if got := getPresence(t, s, ac); !got.IsDeviceRegistered {
		t.Fatal("signed in at a registered phone: isDeviceRegistered = false")
	}

	loggedOut := signedIn
	if err := loggedOut.Logout(time.Now()); err != nil {
		t.Fatal(err)
	}
	loggedOut.IsRegistered = true // the stale copy a logged-out presence keeps
	book.presence = loggedOut
	book.registered["1001"] = false // the switch drops the registration afterwards

	got := getPresence(t, s, ac)
	if got.IsDeviceRegistered || got.DeviceAccount != nil {
		t.Errorf("after logout and unregister: %v/%v, want false/null", got.IsDeviceRegistered, got.DeviceAccount)
	}
}

func keysOf(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// getSession runs the read handler as whoever the AuthContext says.
func getSession(t *testing.T, ac AuthContext, phones SIPSessionService) *httptest.ResponseRecorder {
	t.Helper()
	s := &Server{cfg: config.Config{SessionTTL: 12 * time.Hour}, sipSessions: phones}
	r := httptest.NewRequest(http.MethodGet, "/api/v1/agent/sip-session", nil)
	r = r.WithContext(contextWithAuth(r.Context(), ac))
	w := httptest.NewRecorder()
	s.GetAgentSIPSession(w, r)
	return w
}

// The read answers the extension and expiry of a live session after one is
// issued, and carries nothing that could authenticate a phone.
func TestReadingALiveSessionAnswersAccountAndExpiryWithoutTheHash(t *testing.T) {
	t.Parallel()
	expires := time.Now().Add(90 * time.Minute).UTC().Truncate(time.Second)
	phones := &fakeSIPSessions{live: sipsession.LiveSession{Extension: "1001", ExpiresAt: expires}}
	ac := agentWithSession(time.Now().Add(2 * time.Hour))

	w := getSession(t, ac, phones)
	if w.Code != http.StatusOK {
		t.Fatalf("http = %d: %s", w.Code, w.Body)
	}
	if len(phones.liveFor) != 1 || phones.liveFor[0] != ac.AgentID {
		t.Errorf("Live asked for %v, want the caller's own agent identity", phones.liveFor)
	}

	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got["account"] != "1001" {
		t.Errorf("account = %v, want 1001", got["account"])
	}
	rawExpires, ok := got["expiresAt"].(string)
	if !ok {
		t.Fatalf("expiresAt = %v, want an RFC 3339 string", got["expiresAt"])
	}
	parsed, err := time.Parse(time.RFC3339, rawExpires)
	if err != nil || !parsed.Equal(expires) {
		t.Errorf("expiresAt = %q, want %v", rawExpires, expires)
	}
	if len(got) != 2 {
		t.Errorf("the answer carries %v, want exactly account and expiresAt", keysOf(got))
	}
	for _, forbidden := range []string{"a1Hash", "password", "secret", "sipPassword"} {
		if _, ok := got[forbidden]; ok {
			t.Errorf("the answer carries a %q field", forbidden)
		}
	}
	if strings.Contains(w.Body.String(), "a1Hash") {
		t.Errorf("the answer mentions a1Hash: %s", w.Body)
	}
}

// A session that was revoked, expired, or never issued is no session: the
// answer is 404 NOT_FOUND.
func TestReadingASessionAnswers404WhenNoneIsLive(t *testing.T) {
	t.Parallel()
	ac := agentWithSession(time.Now().Add(time.Hour))
	sw := &logoutSwitchRecorder{}

	t.Run("none issued", func(t *testing.T) {
		t.Parallel()
		sipStore := newMemSIPStore()
		svc := newTestSIPService(sipStore, sw, "1001")
		w := getSession(t, ac, svc)
		wantReplyCode(t, w, http.StatusNotFound, CodeNotFound)
	})

	t.Run("after DELETE", func(t *testing.T) {
		t.Parallel()
		sipStore := newMemSIPStore()
		svc := newTestSIPService(sipStore, sw, "1001")
		ctx := context.Background()
		if _, err := svc.Issue(ctx, ac.AgentID, time.Now().Add(time.Hour)); err != nil {
			t.Fatalf("Issue: %v", err)
		}
		if w := getSession(t, ac, svc); w.Code != http.StatusOK {
			t.Fatalf("GET before DELETE = %d: %s", w.Code, w.Body)
		}

		s := &Server{cfg: config.Config{SessionTTL: time.Hour}, sipSessions: svc}
		r := httptest.NewRequest(http.MethodDelete, "/api/v1/agent/sip-session", nil)
		r = r.WithContext(contextWithAuth(r.Context(), ac))
		del := httptest.NewRecorder()
		s.DeleteAgentSIPSession(del, r)
		if del.Code != http.StatusNoContent {
			t.Fatalf("DELETE = %d: %s", del.Code, del.Body)
		}
		wantReplyCode(t, getSession(t, ac, svc), http.StatusNotFound, CodeNotFound)
	})

	t.Run("expired row the sweeper has not removed", func(t *testing.T) {
		t.Parallel()
		sipStore := newMemSIPStore()
		svc := newTestSIPService(sipStore, sw, "1001")
		ctx := context.Background()
		if _, err := svc.Issue(ctx, ac.AgentID, time.Now().Add(-time.Minute)); err != nil {
			t.Fatalf("Issue with a past expiry: %v", err)
		}
		if _, err := sipStore.Get(ctx, ac.AgentID); err != nil {
			t.Fatalf("the expired row was not written: %v", err)
		}
		wantReplyCode(t, getSession(t, ac, svc), http.StatusNotFound, CodeNotFound)
		if _, err := sipStore.Get(ctx, ac.AgentID); err != nil {
			t.Errorf("the expired row is gone after a read: %v, want it still there until the sweeper runs", err)
		}
	})
}

// A deployment that issues no phone credentials answers the read the same as
// one holding no session: nothing to find.
func TestReadingASessionOnADeploymentThatIssuesNoneAnswers404(t *testing.T) {
	t.Parallel()
	w := getSession(t, agentWithSession(time.Now().Add(time.Hour)), nil)
	wantReplyCode(t, w, http.StatusNotFound, CodeNotFound)
}

// A storage failure is not silently mistaken for "no session", which would
// make the page mint a replacement over a live one.
func TestAnUnreadableSessionIsReportedAsStorageDown(t *testing.T) {
	t.Parallel()
	phones := &fakeSIPSessions{liveErr: errors.New("connection refused")}
	w := getSession(t, agentWithSession(time.Now().Add(time.Hour)), phones)
	wantReplyCode(t, w, http.StatusServiceUnavailable, CodeStorageDown)
}

// End to end against PostgreSQL and the real router: the read follows the
// server's state for a person and for a key acting as them, a password reset
// ends the session, and a key without agent:read is refused.
func TestTheSIPSessionReadFollowsTheServerStateForPeopleAndKeys(t *testing.T) {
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
	admin := f.seedAdmin()
	ag := f.agent
	ctx := context.Background()

	// No session yet.
	if got := f.do(call{method: http.MethodGet, path: "/agent/sip-session", cookie: ag.cookie}); got.status != http.StatusNotFound || got.code != "NOT_FOUND" {
		t.Fatalf("GET with no session = %d (%s), want 404 NOT_FOUND: %.200s", got.status, got.code, got.body)
	}

	if got := f.do(call{method: http.MethodPost, path: "/agent/sip-session", cookie: ag.cookie}); got.status != http.StatusOK {
		t.Fatalf("POST /agent/sip-session = %d: %.200s", got.status, got.body)
	}
	cookieGet := f.do(call{method: http.MethodGet, path: "/agent/sip-session", cookie: ag.cookie})
	if cookieGet.status != http.StatusOK {
		t.Fatalf("GET after issuing = %d (%s), want 200: %.200s", cookieGet.status, cookieGet.code, cookieGet.body)
	}
	ext, err := agentSvc.BoundExtensionFor(ctx, ag.agentID)
	if err != nil {
		t.Fatalf("bound extension: %v", err)
	}
	var info struct {
		Account   string    `json:"account"`
		ExpiresAt time.Time `json:"expiresAt"`
	}
	if err := json.Unmarshal(cookieGet.body, &info); err != nil {
		t.Fatalf("decode %s: %v", cookieGet.body, err)
	}
	if info.Account != ext || info.ExpiresAt.IsZero() {
		t.Errorf("GET answer = %+v, want account %q and an expiry", info, ext)
	}
	if strings.Contains(string(cookieGet.body), "a1Hash") {
		t.Errorf("GET answer carries a1Hash: %.200s", cookieGet.body)
	}

	// A key acting for the agent gets the same answer; a key without
	// agent:read is refused.
	_, secret := f.issueKey(admin, "agent:read")
	keyGet := f.do(call{method: http.MethodGet, path: "/agent/sip-session", bearer: secret, actAs: ag.agentID.String()})
	if keyGet.status != cookieGet.status || string(keyGet.body) != string(cookieGet.body) {
		t.Errorf("key GET = %d %s, want the cookie's %d %s",
			keyGet.status, keyGet.body, cookieGet.status, cookieGet.body)
	}
	_, noScope := f.issueKey(admin, "agent:act")
	denied := f.do(call{method: http.MethodGet, path: "/agent/sip-session", bearer: noScope, actAs: ag.agentID.String()})
	if denied.status != http.StatusForbidden {
		t.Errorf("key without agent:read = %d (%s), want 403: %.200s", denied.status, denied.code, denied.body)
	}

	// DELETE ends it; the key sees none too.
	if got := f.do(call{method: http.MethodDelete, path: "/agent/sip-session", cookie: ag.cookie}); got.status != http.StatusNoContent {
		t.Fatalf("DELETE /agent/sip-session = %d: %.200s", got.status, got.body)
	}
	if got := f.do(call{method: http.MethodGet, path: "/agent/sip-session", bearer: secret, actAs: ag.agentID.String()}); got.status != http.StatusNotFound || got.code != "NOT_FOUND" {
		t.Errorf("GET after DELETE = %d (%s), want 404 NOT_FOUND: %.200s", got.status, got.code, got.body)
	}

	// Reissue, then an administrator's password reset ends the session.
	if got := f.do(call{method: http.MethodPost, path: "/agent/sip-session", cookie: ag.cookie}); got.status != http.StatusOK {
		t.Fatalf("reissue = %d: %.200s", got.status, got.body)
	}
	reset := f.do(call{
		method: http.MethodPost,
		path:   "/users/" + ag.userID.String() + "/password",
		cookie: admin,
		body:   map[string]any{"password": "new-password-772"},
	})
	if reset.status != http.StatusNoContent {
		t.Fatalf("admin password reset = %d: %.200s", reset.status, reset.body)
	}
	if got := f.do(call{method: http.MethodGet, path: "/agent/sip-session", bearer: secret, actAs: ag.agentID.String()}); got.status != http.StatusNotFound || got.code != "NOT_FOUND" {
		t.Errorf("GET after password reset = %d (%s), want 404 NOT_FOUND: %.200s", got.status, got.code, got.body)
	}
}
