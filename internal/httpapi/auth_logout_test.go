// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/agents"
	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/config"
	"github.com/rasonyang/ai-native-callcenter/internal/sipsession"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// orderedSignOut records the order a web sign-out touches a monitoring leg,
// presence and the phone credential. All are written to one slice, because the
// order between them is the behaviour under test and separate counters could
// not see it.
type orderedSignOut struct {
	calls     []string
	logoutErr error
	revokeErr error
	// signedInAt is the extension presence holds until it is signed out, as
	// the real service does; bound is the one configuration binds.
	signedInAt, bound string
}

type orderedAgents struct {
	stubAgents
	rec *orderedSignOut
}

func (a orderedAgents) Logout(context.Context, uuid.UUID) (agents.Presence, error) {
	a.rec.calls = append(a.rec.calls, "agents.Logout")
	if a.rec.logoutErr == nil {
		a.rec.signedInAt = ""
	}
	return agents.Presence{}, a.rec.logoutErr
}

// SignOut answers as Logout does, under its own name: which of the two a
// sign-out went through is part of what these tests assert.
func (a orderedAgents) SignOut(context.Context, uuid.UUID) (agents.Presence, error) {
	a.rec.calls = append(a.rec.calls, "agents.SignOut")
	if a.rec.logoutErr == nil {
		a.rec.signedInAt = ""
	}
	return agents.Presence{}, a.rec.logoutErr
}

func (a orderedAgents) Presence(context.Context, uuid.UUID) (agents.Presence, error) {
	return agents.Presence{ExtensionNumber: a.rec.signedInAt}, nil
}

func (a orderedAgents) BoundExtensionFor(context.Context, uuid.UUID) (string, error) {
	return a.rec.bound, nil
}

type orderedCalls struct {
	stubCalls
	rec *orderedSignOut
}

func (c orderedCalls) EndMonitoring(_ context.Context, extension string) {
	c.rec.calls = append(c.rec.calls, "calls.EndMonitoring:"+extension)
}

type orderedPhones struct{ rec *orderedSignOut }

func (p orderedPhones) Issue(context.Context, uuid.UUID, time.Time) (sipsession.Issued, error) {
	return sipsession.Issued{}, errors.New("this test never issues")
}

func (p orderedPhones) Revoke(context.Context, uuid.UUID) error {
	p.rec.calls = append(p.rec.calls, "sipSessions.Revoke")
	return p.rec.revokeErr
}

func (p orderedPhones) Live(context.Context, uuid.UUID) (sipsession.LiveSession, error) {
	return sipsession.LiveSession{}, store.ErrNoSIPSession
}

// webLogout signs the given subject out through the real handler.
func webLogout(t *testing.T, ac AuthContext, rec *orderedSignOut) *httptest.ResponseRecorder {
	t.Helper()
	s := &Server{
		cfg:         config.Config{SessionCookie: "aicc_session"},
		agents:      orderedAgents{rec: rec},
		calls:       orderedCalls{rec: rec},
		sipSessions: orderedPhones{rec: rec},
	}
	r := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
	r = r.WithContext(contextWithAuth(r.Context(), ac))
	w := httptest.NewRecorder()
	s.Logout(w, r)
	return w
}

// Presence goes out before the phone does, and the order is not cosmetic.
//
// Revoking the credential flushes the registration; the switch answers with
// sofia::unregister; and a READY agent whose phone disappears is moved to
// NOT_READY with reason DEVICE_LOST. That is the right story for a phone that
// died and the wrong one for a person who pressed Sign out — found on a live
// run. Signing presence out first leaves the unregister with nobody READY to
// report on.
func TestWebSignOutEndsPresenceBeforeThePhone(t *testing.T) {
	t.Parallel()
	rec := &orderedSignOut{}
	ac := agentWithSession(time.Now().Add(time.Hour))

	if w := webLogout(t, ac, rec); w.Code != http.StatusNoContent {
		t.Fatalf("http = %d: %s", w.Code, w.Body)
	}

	want := []string{"agents.SignOut", "sipSessions.Revoke"}
	if !slices.Equal(rec.calls, want) {
		t.Errorf("sign-out did %v, want %v — a flush before the presence "+
			"sign-out lands the agent in NOT_READY/DEVICE_LOST", rec.calls, want)
	}
}

// A supervisor listening in hears the call over an established dialog, which
// neither the presence sign-out nor the revoked credential ends: a signed-out
// phone kept the call until it ended (#203). Signing out ends the monitoring
// leg at the phone they listen from, after presence has agreed to the sign-out
// and before the credential goes. That phone is the seat they are signed in at,
// read before presence forgets it, else the one bound to them, which is all a
// supervisor who never signs in has.
func TestWebSignOutEndsTheMonitoringLegAtTheirPhone(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, signedInAt, bound, want string
	}{
		{"signed in at a seat", "1008", "1009", "1008"},
		{"never signed in", "", "1009", "1009"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rec := &orderedSignOut{signedInAt: tc.signedInAt, bound: tc.bound}
			ac := agentWithSession(time.Now().Add(time.Hour))

			w := webLogout(t, ac, rec)
			if w.Code != http.StatusNoContent {
				t.Fatalf("http = %d: %s", w.Code, w.Body)
			}
			want := []string{"agents.SignOut", "calls.EndMonitoring:" + tc.want, "sipSessions.Revoke"}
			if !slices.Equal(rec.calls, want) {
				t.Errorf("sign-out did %v, want %v", rec.calls, want)
			}
		})
	}
}

// An agent on a call is refused before anything is undone: no monitoring leg
// ended, no credential revoked, and the cookie stays.
func TestWebSignOutOfAnAgentOnACallTakesNoStep(t *testing.T) {
	t.Parallel()
	rec := &orderedSignOut{logoutErr: agents.ErrOnCall, signedInAt: "1008", bound: "1008"}
	ac := agentWithSession(time.Now().Add(time.Hour))

	w := webLogout(t, ac, rec)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"AGENT_ON_CALL"`) {
		t.Errorf("http = %d: %s, want 409 AGENT_ON_CALL", w.Code, w.Body)
	}
	if want := []string{"agents.SignOut"}; !slices.Equal(rec.calls, want) {
		t.Errorf("sign-out did %v, want %v", rec.calls, want)
	}
	if cookie := w.Header().Get("Set-Cookie"); cookie != "" {
		t.Errorf("sign-out set a cookie: %s", cookie)
	}
}

// An agent who is already signed out of presence is in the state this asks
// for. It must not stop the phone being revoked, or the credential outlives
// the person.
func TestWebSignOutOfAnAgentWhoIsNotSignedInStillRevokesThePhone(t *testing.T) {
	t.Parallel()
	rec := &orderedSignOut{logoutErr: agents.ErrNotLoggedIn}
	ac := agentWithSession(time.Now().Add(time.Hour))

	if w := webLogout(t, ac, rec); w.Code != http.StatusNoContent {
		t.Fatalf("http = %d: %s", w.Code, w.Body)
	}
	if !slices.Contains(rec.calls, "sipSessions.Revoke") {
		t.Errorf("sign-out did %v; an already-signed-out agent kept their phone credential", rec.calls)
	}
}

// Neither half may keep somebody signed in. A person who cannot sign out of
// the page because a switch or a table is unreachable is worse than either
// state left behind, both of which expire on their own.
func TestWebSignOutSucceedsWhenEitherHalfFails(t *testing.T) {
	t.Parallel()
	ac := agentWithSession(time.Now().Add(time.Hour))

	for name, rec := range map[string]*orderedSignOut{
		"presence fails": {logoutErr: errors.New("switch down")},
		"revoke fails":   {revokeErr: errors.New("storage down")},
		"both fail":      {logoutErr: errors.New("switch down"), revokeErr: errors.New("storage down")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if w := webLogout(t, ac, rec); w.Code != http.StatusNoContent {
				t.Fatalf("http = %d: %s", w.Code, w.Body)
			}
			// And the second half is still attempted after the first failed.
			if !slices.Contains(rec.calls, "sipSessions.Revoke") {
				t.Errorf("sign-out stopped at %v", rec.calls)
			}
		})
	}
}

// A subject with no agent identity has no presence, no phone and no
// monitoring leg to end.
func TestWebSignOutOfANonAgentTouchesNeither(t *testing.T) {
	t.Parallel()
	rec := &orderedSignOut{bound: "1009"}
	supervisor := AuthContext{
		Kind: SubjectUser, SubjectID: uuid.Must(uuid.NewV7()), SubjectName: "priya",
		SessionExpiresAt: time.Now().Add(time.Hour),
	}

	if w := webLogout(t, supervisor, rec); w.Code != http.StatusNoContent {
		t.Fatalf("http = %d: %s", w.Code, w.Body)
	}
	if len(rec.calls) != 0 {
		t.Errorf("a subject with no agent identity caused %v", rec.calls)
	}
}

// logoutSwitchRecorder stands in for FreeSWITCH behind the real agents and
// sipsession services, recording the queue status updates and registration
// flushes that sign-out sends to the switch.
type logoutSwitchRecorder struct {
	noSwitch
	mu       sync.Mutex
	statuses []string
	flushed  []string
}

func (s *logoutSwitchRecorder) IsUp() bool { return true }

func (s *logoutSwitchRecorder) SetCallcenterAgentStatus(name, status string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statuses = append(s.statuses, name+":"+status)
	return nil
}

func (s *logoutSwitchRecorder) FlushRegistration(profile, extensionNumber string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.flushed = append(s.flushed, profile+":"+extensionNumber)
	return nil
}

func (s *logoutSwitchRecorder) lastStatus() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.statuses) == 0 {
		return ""
	}
	return s.statuses[len(s.statuses)-1]
}

func (s *logoutSwitchRecorder) flushedExtensions() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.flushed...)
}

// #547: signing out through any of an agent's web sessions signs the agent out
// of presence (LOGGED_OUT, queues told) and revokes the phone's SIP session,
// while revoking only the calling web session — the agent's other live session
// stays valid for the API and reads the same LOGGED_OUT state.
func TestSecondSessionLogoutSignsAgentOutWhileFirstSessionStaysValid(t *testing.T) {
	sw := &logoutSwitchRecorder{}
	var agentSvc *agents.Service
	f := newFixtureWithStore(t, func(st *store.Store, d *Deps) {
		agentSvc = agents.NewService(st.Agents(), sw, d.Hub)
		d.Agents = agentSvc
		d.SIPSessions = sipsession.New(st.SIPSessions(), agentSvc, sw, sipsession.Config{
			SIPDomain: "aicc.test",
			WSSURL:    "wss://aicc.test:7443/",
			Profile:   "internal",
		}, nil, nil)
	})

	ctx := context.Background()
	firstSession := f.agent.cookie
	secondSession := f.signIn(f.agent.name)

	// Mint the phone credential and sign the agent into READY on the first
	// session, as a browser cockpit does.
	if got := f.do(call{method: http.MethodPost, path: "/agent/sip-session", cookie: firstSession}); got.status != http.StatusOK {
		t.Fatalf("issue sip session: status %d: %.200s", got.status, got.body)
	}
	if got := f.do(call{method: http.MethodPost, path: "/agent/login", cookie: firstSession}); got.status != http.StatusOK {
		t.Fatalf("agent login: status %d: %.200s", got.status, got.body)
	}
	ext, err := agentSvc.BoundExtensionFor(ctx, f.agent.agentID)
	if err != nil {
		t.Fatalf("bound extension: %v", err)
	}
	if ext == "" {
		t.Fatal("seeded agent has no bound extension")
	}
	agentSvc.ObserveDevice(ctx, ext, agents.SignalRegistered)
	if got := f.do(call{method: http.MethodPost, path: "/agent/ready", cookie: firstSession}); got.status != http.StatusOK {
		t.Fatalf("agent ready: status %d: %.200s", got.status, got.body)
	}

	// Sign out of the second session.
	if got := f.do(call{method: http.MethodPost, path: "/auth/logout", cookie: secondSession}); got.status != http.StatusNoContent {
		t.Fatalf("logout second session: status %d, want 204: %.200s", got.status, got.body)
	}

	// The second session is revoked.
	if got := f.do(call{method: http.MethodGet, path: "/auth/me", cookie: secondSession}); got.status != http.StatusUnauthorized {
		t.Errorf("second session /auth/me = %d, want 401: %.200s", got.status, got.body)
	}

	// The first session is still valid for the API.
	if got := f.do(call{method: http.MethodGet, path: "/auth/me", cookie: firstSession}); got.status != http.StatusOK {
		t.Fatalf("first session /auth/me = %d, want 200: %.200s", got.status, got.body)
	}

	// Presence as seen through the first session is LOGGED_OUT.
	presReply := f.do(call{method: http.MethodGet, path: "/agent/presence", cookie: firstSession})
	if presReply.status != http.StatusOK {
		t.Fatalf("first session /agent/presence = %d, want 200: %.200s", presReply.status, presReply.body)
	}
	var pres api.Presence
	if err := json.Unmarshal(presReply.body, &pres); err != nil {
		t.Fatalf("decode presence: %v: %.200s", err, presReply.body)
	}
	if pres.State != api.AgentStateLOGGEDOUT {
		t.Errorf("first session presence state = %q, want LOGGED_OUT", pres.State)
	}
	// Signed out, the agent's extension is the bound one: it names whose phone
	// this is, not a seat.
	if pres.ExtensionNumber == nil || *pres.ExtensionNumber != ext {
		t.Errorf("first session presence extensionNumber = %v, want the bound %q", pres.ExtensionNumber, ext)
	}

	// The durable presence row in PostgreSQL matches, and holds no seat.
	stored, err := f.st.Agents().LoadPresence(ctx, f.agent.agentID)
	if err != nil {
		t.Fatalf("load persisted presence: %v", err)
	}
	if stored.CurrentState() != agents.StateLoggedOut {
		t.Errorf("persisted presence state = %q, want LOGGED_OUT", stored.CurrentState())
	}
	if stored.ExtensionNumber != "" {
		t.Errorf("persisted presence is still signed in at %q", stored.ExtensionNumber)
	}

	// The queues were told the agent is Logged Out.
	if want := "agent-" + f.agent.name + ":Logged Out"; sw.lastStatus() != want {
		t.Errorf("last callcenter status = %q, want %q", sw.lastStatus(), want)
	}

	// The phone's SIP session credential is revoked and its switch registration
	// was flushed.
	if _, err := f.st.SIPSessions().Get(ctx, f.agent.agentID); !errors.Is(err, store.ErrNoSIPSession) {
		t.Errorf("sip session lookup after logout = %v, want ErrNoSIPSession", err)
	}
	if wantFlush := "internal:" + ext; !slices.Contains(sw.flushedExtensions(), wantFlush) {
		t.Errorf("flushed registrations = %v, want %q", sw.flushedExtensions(), wantFlush)
	}
}
