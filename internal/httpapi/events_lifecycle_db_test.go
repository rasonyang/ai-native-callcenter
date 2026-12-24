// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// These are the end-to-end checks for every credential ending the stream must
// follow: the real router, the real authentication middleware, the real auth
// and account services, and a real HTTP response body read as a raw stream.

type httpStream struct {
	resp   *http.Response
	cancel context.CancelFunc
	lines  chan string

	mu   sync.Mutex
	seen []string
}

func openHTTPStream(t *testing.T, baseURL string, c call) *httpStream {
	t.Helper()
	return openHTTPStreamAfter(t, baseURL, c, "")
}

func openHTTPStreamAfter(t *testing.T, baseURL string, c call, lastEventID string) *httpStream {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/v1/events", nil)
	if err != nil {
		cancel()
		t.Fatalf("build stream request: %v", err)
	}
	if c.cookie != "" {
		req.AddCookie(&http.Cookie{Name: "aicc_session", Value: c.cookie})
	}
	if c.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearer)
	}
	if c.actAs != "" {
		req.Header.Set("X-AICC-Agent-ID", c.actAs)
	}
	if lastEventID != "" {
		req.Header.Set("Last-Event-ID", lastEventID)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatalf("open stream: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		cancel()
		t.Fatalf("open stream: status %d, want 200", resp.StatusCode)
	}
	s := &httpStream{resp: resp, cancel: cancel, lines: make(chan string, 256)}
	go func() {
		defer close(s.lines)
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			line := sc.Text()
			s.mu.Lock()
			s.seen = append(s.seen, line)
			s.mu.Unlock()
			s.lines <- line
		}
		resp.Body.Close()
	}()
	t.Cleanup(func() {
		cancel()
		resp.Body.Close()
	})
	return s
}

func (s *httpStream) waitLine(t *testing.T, want string) {
	t.Helper()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for {
		select {
		case line, ok := <-s.lines:
			if !ok {
				t.Fatalf("stream closed before %q", want)
			}
			if strings.Contains(line, want) {
				return
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for %q on the stream", want)
		}
	}
}

func (s *httpStream) transcript() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.seen, "\n")
}

func (s *httpStream) waitClosed(t *testing.T) {
	t.Helper()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for {
		select {
		case _, ok := <-s.lines:
			if !ok {
				return
			}
		case <-timer.C:
			t.Fatal("the stream did not close")
		}
	}
}

func fixtureWithHub(t *testing.T) (*fixture, *events.Hub) {
	t.Helper()
	var hub *events.Hub
	f := newFixtureWithStore(t, func(st *store.Store, d *Deps) {
		hub = events.NewHub(events.NewSequence(dbSeq{st}, "events"))
		d.Hub = hub
		// The users routes are mounted with the catalog, as in production.
		d.Catalog = catalog.NewService(st.Catalog(), nil, st.Catalog())
	})
	return f, hub
}

// gatedQueuesDirectory holds a stream request after authentication and before
// hub.Subscribe: StreamEvents asks it for the agent's queues at that point.
type gatedQueuesDirectory struct {
	AgentDirectory
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	gate    sync.Once
}

func (d *gatedQueuesDirectory) QueuesForAgent(r *http.Request, agentID uuid.UUID) ([]uuid.UUID, error) {
	d.once.Do(func() {
		close(d.entered)
		<-d.release
	})
	return d.AgentDirectory.QueuesForAgent(r, agentID)
}

func (d *gatedQueuesDirectory) unblock() { d.gate.Do(func() { close(d.release) }) }

func gatedFixture(t *testing.T) (*fixture, *events.Hub, *gatedQueuesDirectory) {
	t.Helper()
	dir := &gatedQueuesDirectory{entered: make(chan struct{}), release: make(chan struct{})}
	var hub *events.Hub
	f := newFixtureWithStore(t, func(st *store.Store, d *Deps) {
		hub = events.NewHub(events.NewSequence(dbSeq{st}, "events"))
		d.Hub = hub
		d.Catalog = catalog.NewService(st.Catalog(), nil, st.Catalog())
		dir.AgentDirectory = dbDirectory{st}
		d.AgentDir = dir
	})
	return f, hub, dir
}

type streamResult struct {
	status int
	body   string
	err    error
}

// startHeldStream sends GET /events in the background and returns the channel
// its response ends on. The caller unblocks the gated directory to let the
// handler continue.
func startHeldStream(baseURL string, cookie, bearer, actAs string) <-chan streamResult {
	done := make(chan streamResult, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/v1/events", nil)
		if err != nil {
			done <- streamResult{err: err}
			return
		}
		if cookie != "" {
			req.AddCookie(&http.Cookie{Name: "aicc_session", Value: cookie})
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		if actAs != "" {
			req.Header.Set("X-AICC-Agent-ID", actAs)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			done <- streamResult{err: err}
			return
		}
		body, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		done <- streamResult{status: resp.StatusCode, body: string(body), err: readErr}
	}()
	return done
}

func waitForSubscribers(t *testing.T, hub *events.Hub, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for hub.SubscriberCount() != want {
		if time.Now().After(deadline) {
			t.Fatalf("SubscriberCount = %d, want %d", hub.SubscriberCount(), want)
		}
		time.Sleep(time.Millisecond)
	}
}

func publishBroadcast(hub *events.Hub, typ events.Type) {
	hub.Publish(context.Background(), events.Event{Type: typ}, events.Scope{IsBroadcast: true})
}

func publishMarker(hub *events.Hub, marker string) {
	hub.Publish(context.Background(), events.Event{
		Type:    events.TypeSystemLink,
		Payload: map[string]any{"marker": marker},
	}, events.Scope{IsBroadcast: true})
}

func TestLogoutEndsOnlyThatSessionsStream(t *testing.T) {
	f, hub := fixtureWithHub(t)
	secondCookie := f.signIn(f.agent.name)

	first := openHTTPStream(t, f.server.URL, call{cookie: f.agent.cookie})
	second := openHTTPStream(t, f.server.URL, call{cookie: secondCookie})
	waitForSubscribers(t, hub, 2)

	publishBroadcast(hub, events.TypeSystemLink)
	first.waitLine(t, "SYSTEM_LINK")
	second.waitLine(t, "SYSTEM_LINK")

	if r := f.do(call{method: http.MethodPost, path: "/auth/logout", cookie: secondCookie}); r.status != http.StatusNoContent {
		t.Fatalf("logout: status %d, want 204: %s", r.status, r.body)
	}
	second.waitClosed(t)

	publishBroadcast(hub, events.TypeCallbackCreated)
	first.waitLine(t, "CALLBACK_CREATED")
	waitForSubscribers(t, hub, 1)

	if got := f.do(call{method: http.MethodGet, path: "/auth/me", cookie: secondCookie}).status; got != http.StatusUnauthorized {
		t.Errorf("signed-out session /auth/me = %d, want 401", got)
	}
}

func TestPasswordResetEndsThatUsersStreams(t *testing.T) {
	f, hub := fixtureWithHub(t)
	admin := f.seedAdmin()

	agent := openHTTPStream(t, f.server.URL, call{cookie: f.agent.cookie})
	other := openHTTPStream(t, f.server.URL, call{cookie: f.other.cookie})
	waitForSubscribers(t, hub, 2)

	publishBroadcast(hub, events.TypeSystemLink)
	agent.waitLine(t, "SYSTEM_LINK")
	other.waitLine(t, "SYSTEM_LINK")

	r := f.do(call{
		method: http.MethodPost, path: "/users/" + f.agent.userID.String() + "/password",
		cookie: admin, body: map[string]string{"password": "a-new-password-123"},
	})
	if r.status != http.StatusNoContent {
		t.Fatalf("password reset: status %d, want 204: %s", r.status, r.body)
	}
	agent.waitClosed(t)

	publishBroadcast(hub, events.TypeCallbackCreated)
	other.waitLine(t, "CALLBACK_CREATED")
}

func TestSuspensionEndsThatUsersStreams(t *testing.T) {
	f, hub := fixtureWithHub(t)
	admin := f.seedAdmin()

	agent := openHTTPStream(t, f.server.URL, call{cookie: f.agent.cookie})
	other := openHTTPStream(t, f.server.URL, call{cookie: f.other.cookie})
	waitForSubscribers(t, hub, 2)

	publishBroadcast(hub, events.TypeSystemLink)
	agent.waitLine(t, "SYSTEM_LINK")
	other.waitLine(t, "SYSTEM_LINK")

	r := f.do(call{
		method: http.MethodPut, path: "/users/" + f.agent.userID.String(), cookie: admin,
		body: map[string]string{
			"username": f.agent.name, "displayName": f.agent.name,
			"role": "AGENT", "status": "SUSPENDED",
		},
	})
	if r.status != http.StatusOK {
		t.Fatalf("suspend: status %d, want 200: %s", r.status, r.body)
	}
	agent.waitClosed(t)

	publishBroadcast(hub, events.TypeCallbackCreated)
	other.waitLine(t, "CALLBACK_CREATED")
}

func TestRevokingAKeyEndsItsStream(t *testing.T) {
	f, hub := fixtureWithHub(t)
	admin := f.seedAdmin()

	keyID, secret := f.issueKey(admin, "calls:read:own")
	_, otherSecret := f.issueKey(admin, "calls:read:own")
	revoked := openHTTPStream(t, f.server.URL, call{bearer: secret})
	other := openHTTPStream(t, f.server.URL, call{bearer: otherSecret})
	waitForSubscribers(t, hub, 2)

	publishBroadcast(hub, events.TypeSystemLink)
	revoked.waitLine(t, "SYSTEM_LINK")
	other.waitLine(t, "SYSTEM_LINK")

	r := f.do(call{method: http.MethodPost, path: "/api-keys/" + keyID + "/revoke", cookie: admin})
	if r.status != http.StatusOK {
		t.Fatalf("revoke key: status %d, want 200: %s", r.status, r.body)
	}
	revoked.waitClosed(t)

	publishBroadcast(hub, events.TypeCallbackCreated)
	other.waitLine(t, "CALLBACK_CREATED")
}

// An ending that commits between authentication and hub.Subscribe finds no
// subscription to close. The recheck after Subscribe must end the stream
// before it can deliver anything.
func TestSessionEndedBeforeSubscribeEndsTheStream(t *testing.T) {
	f, hub, dir := gatedFixture(t)
	defer dir.unblock()

	done := startHeldStream(f.server.URL, f.agent.cookie, "", "")
	select {
	case <-dir.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the handler did not reach queue resolution")
	}
	if got := hub.SubscriberCount(); got != 0 {
		t.Fatalf("SubscriberCount = %d while held before Subscribe, want 0", got)
	}
	if r := f.do(call{method: http.MethodPost, path: "/auth/logout", cookie: f.agent.cookie}); r.status != http.StatusNoContent {
		t.Fatalf("logout while held: status %d, want 204: %s", r.status, r.body)
	}
	dir.unblock()

	res := <-done
	if res.err != nil {
		t.Fatalf("the stream did not end after the session ended before Subscribe: %v", res.err)
	}
	if res.status != http.StatusOK {
		t.Errorf("stream status = %d, want 200 headers then a clean close", res.status)
	}
	if strings.Contains(res.body, "event:") {
		t.Errorf("the ended session's stream delivered an event:\n%s", res.body)
	}
	waitForSubscribers(t, hub, 0)
}

func TestRevokedKeyBeforeSubscribeEndsTheStream(t *testing.T) {
	f, hub, dir := gatedFixture(t)
	defer dir.unblock()
	admin := f.seedAdmin()
	keyID, secret := f.issueKey(admin, "calls:read:own")

	done := startHeldStream(f.server.URL, "", secret, f.agent.agentID.String())
	select {
	case <-dir.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the handler did not reach queue resolution")
	}
	if got := hub.SubscriberCount(); got != 0 {
		t.Fatalf("SubscriberCount = %d while held before Subscribe, want 0", got)
	}
	r := f.do(call{method: http.MethodPost, path: "/api-keys/" + keyID + "/revoke", cookie: admin})
	if r.status != http.StatusOK {
		t.Fatalf("revoke key while held: status %d, want 200: %s", r.status, r.body)
	}
	dir.unblock()

	res := <-done
	if res.err != nil {
		t.Fatalf("the stream did not end after the key was revoked before Subscribe: %v", res.err)
	}
	if res.status != http.StatusOK {
		t.Errorf("stream status = %d, want 200 headers then a clean close", res.status)
	}
	if strings.Contains(res.body, "event:") {
		t.Errorf("the revoked key's stream delivered an event:\n%s", res.body)
	}
	waitForSubscribers(t, hub, 0)
}

// `aicc passwd` runs in another process and builds its own auth.Service, so
// no hub notification reaches the server. The stream's heartbeat rechecks the
// credential and ends it there.
func TestPasswordResetFromAnotherProcessEndsTheStreamOnTheHeartbeat(t *testing.T) {
	f, hub := fixtureWithHub(t)
	f.srv.streamHeartbeat = 50 * time.Millisecond
	stream := openHTTPStream(t, f.server.URL, call{cookie: f.agent.cookie})
	waitForSubscribers(t, hub, 1)

	publishBroadcast(hub, events.TypeSystemLink)
	stream.waitLine(t, "SYSTEM_LINK")

	// What cmd/aicc/passwd does: a separate Service with no listener.
	cli := auth.NewService(f.st.Queries, time.Hour)
	if err := cli.SetPassword(context.Background(), f.agent.userID, "a-cli-password-123"); err != nil {
		t.Fatalf("cli password reset: %v", err)
	}
	stream.waitClosed(t)
	waitForSubscribers(t, hub, 0)

	if got := f.do(call{method: http.MethodGet, path: "/auth/me", cookie: f.agent.cookie}).status; got != http.StatusUnauthorized {
		t.Errorf("session /auth/me after CLI reset = %d, want 401", got)
	}
}

// movedClock is a hub clock that starts at the real time, which the session's
// expiry is measured in, and moves only when the test moves it.
type movedClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*movedTimer
}

type movedTimer struct {
	clock *movedClock
	at    time.Time
	f     func() // nil once fired or stopped
}

func (c *movedClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *movedClock) AfterFunc(d time.Duration, f func()) events.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	timer := &movedTimer{clock: c, at: c.now.Add(d), f: f}
	c.timers = append(c.timers, timer)
	return timer
}

// advance moves the clock and runs what came due, outside the clock's lock:
// the callbacks take the hub's, under which the hub calls the clock.
func (c *movedClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	var due []func()
	for _, timer := range c.timers {
		if timer.f != nil && !timer.at.After(c.now) {
			due = append(due, timer.f)
			timer.f = nil
		}
	}
	c.mu.Unlock()
	for _, f := range due {
		f()
	}
}

func (t *movedTimer) Stop() bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	pending := t.f != nil
	t.f = nil
	return pending
}

func TestSessionExpiryEndsItsStream(t *testing.T) {
	clock := &movedClock{now: time.Now()}
	var hub *events.Hub
	f := newFixtureWithStore(t, func(st *store.Store, d *Deps) {
		hub = events.NewHubWithClock(events.NewSequence(dbSeq{st}, "events"), clock)
		d.Hub = hub
	})
	stream := openHTTPStream(t, f.server.URL, call{cookie: f.agent.cookie})
	waitForSubscribers(t, hub, 1)

	publishBroadcast(hub, events.TypeSystemLink)
	stream.waitLine(t, "SYSTEM_LINK")
	// Past the session's expiry. Only the hub's clock moves, so the stream can
	// end only through the timer Subscribe armed.
	clock.advance(2 * f.srv.cfg.SessionTTL)
	stream.waitClosed(t)
	waitForSubscribers(t, hub, 0)
}

// A role change keeps the account's sessions, but the streams opened while the
// account could see every call must end. Both of the account's sessions lose
// their streams; another account's stream stays.
func TestDemotingSupervisorToAgentEndsItsEveryCallStreams(t *testing.T) {
	f, hub := fixtureWithHub(t)
	admin := f.seedAdmin()
	firstCookie, sup := f.accountAndSession("sumi", auth.RoleSupervisor, 1200)
	secondCookie := f.signIn(sup.Username)

	first := openHTTPStream(t, f.server.URL, call{cookie: firstCookie})
	second := openHTTPStream(t, f.server.URL, call{cookie: secondCookie})
	other := openHTTPStream(t, f.server.URL, call{cookie: f.other.cookie})
	waitForSubscribers(t, hub, 3)

	r := f.do(call{
		method: http.MethodPut, path: "/users/" + sup.UserID.String(), cookie: admin,
		body: map[string]any{
			"username": sup.Username, "displayName": sup.DisplayName,
			"role": string(auth.RoleAgent), "status": "ACTIVE",
		},
	})
	if r.status != http.StatusOK {
		t.Fatalf("demote supervisor: status %d, want 200: %s", r.status, r.body)
	}
	first.waitClosed(t)
	second.waitClosed(t)

	// The sessions survive the role change; only their streams end.
	me := f.do(call{method: http.MethodGet, path: "/auth/me", cookie: firstCookie})
	if me.status != http.StatusOK {
		t.Fatalf("/auth/me after demotion: status %d, want 200: %s", me.status, me.body)
	}
	var who struct {
		User struct {
			Role string `json:"role"`
		} `json:"user"`
	}
	if err := json.Unmarshal(me.body, &who); err != nil {
		t.Fatalf("decode /auth/me: %v: %s", err, me.body)
	}
	if who.User.Role != string(auth.RoleAgent) {
		t.Errorf("role after demotion = %q, want AGENT", who.User.Role)
	}

	publishMarker(hub, "other-account-still-open")
	other.waitLine(t, "other-account-still-open")
	waitForSubscribers(t, hub, 1)
}

// After a supervisor is demoted, reconnecting with Last-Event-ID is accepted
// under the new role: neither the replay nor the live tail carries a call the
// account is not on, while its own leg events arrive.
func TestReconnectAfterDemotionSeesOnlyTheAgentsOwnCalls(t *testing.T) {
	f, hub := fixtureWithHub(t)
	admin := f.seedAdmin()
	cookie, sup := f.accountAndSession("sumi", auth.RoleSupervisor, 1200)
	if sup.AgentID == nil {
		t.Fatal("supervisor was provisioned without an agent identity")
	}

	original := openHTTPStream(t, f.server.URL, call{cookie: cookie})
	waitForSubscribers(t, hub, 1)

	ctx := context.Background()
	baseline := hub.Publish(ctx, events.Event{Type: events.TypeSystemLink}, events.Scope{IsBroadcast: true})
	original.waitLine(t, "SYSTEM_LINK")

	otherCall, ownCall := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	hub.Publish(ctx, events.Event{
		Type: events.TypePartyRinging, CallID: &otherCall,
		Payload: map[string]any{"marker": "replay-other"},
	}, events.Scope{AgentIDs: []uuid.UUID{f.other.agentID}})
	hub.Publish(ctx, events.Event{
		Type: events.TypePartyEstablished, CallID: &ownCall,
		Payload: map[string]any{"marker": "replay-own"},
	}, events.Scope{AgentIDs: []uuid.UUID{*sup.AgentID}})

	r := f.do(call{
		method: http.MethodPut, path: "/users/" + sup.UserID.String(), cookie: admin,
		body: map[string]any{
			"username": sup.Username, "displayName": sup.DisplayName,
			"role": string(auth.RoleAgent), "status": "ACTIVE",
		},
	})
	if r.status != http.StatusOK {
		t.Fatalf("demote supervisor: status %d, want 200: %s", r.status, r.body)
	}
	original.waitClosed(t)

	resumed := openHTTPStreamAfter(t, f.server.URL, call{cookie: cookie},
		strconv.FormatInt(baseline.Seq, 10))
	waitForSubscribers(t, hub, 1)
	resumed.waitLine(t, "replay-own")

	hub.Publish(ctx, events.Event{
		Type: events.TypePartyRinging, CallID: &otherCall,
		Payload: map[string]any{"marker": "live-other"},
	}, events.Scope{AgentIDs: []uuid.UUID{f.other.agentID}})
	hub.Publish(ctx, events.Event{
		Type: events.TypePartyEstablished, CallID: &ownCall,
		Payload: map[string]any{"marker": "live-own"},
	}, events.Scope{AgentIDs: []uuid.UUID{*sup.AgentID}})
	publishMarker(hub, "tail-marker")
	resumed.waitLine(t, "tail-marker")

	got := resumed.transcript()
	for _, want := range []string{"replay-own", "live-own"} {
		if !strings.Contains(got, want) {
			t.Errorf("the reconnected stream missed %q:\n%s", want, got)
		}
	}
	for _, unwanted := range []string{"replay-other", "live-other"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("the reconnected stream carried %q, a call the agent is not on:\n%s", unwanted, got)
		}
	}
	if n := hub.SubscriberCount(); n != 1 {
		t.Errorf("SubscriberCount = %d, want the reconnected stream still open", n)
	}
}

// A key narrowed from calls:read:own + calls:read:all to calls:read:own keeps
// the scope it was opened with only until the update ends its every-call
// stream.
func TestNarrowingAKeyFromEveryCallToOwnEndsItsStream(t *testing.T) {
	f, hub := fixtureWithHub(t)
	admin := f.seedAdmin()
	keyID, secret := f.issueKey(admin, api.ScopeCallsReadOwn, api.ScopeCallsReadAll)

	stream := openHTTPStream(t, f.server.URL, call{bearer: secret})
	waitForSubscribers(t, hub, 1)

	r := f.do(call{method: http.MethodPatch, path: "/api-keys/" + keyID, cookie: admin,
		body: map[string]any{"scopes": []string{api.ScopeCallsReadOwn}}})
	if r.status != http.StatusOK {
		t.Fatalf("narrow key: status %d, want 200: %s", r.status, r.body)
	}
	stream.waitClosed(t)
	waitForSubscribers(t, hub, 0)
}

// A key that loses calls:read:own — even while keeping calls:read:all — ends
// every stream, and the next connection is refused 403.
func TestAKeyLosingCallsReadOwnEndsItsStreamAndReconnectIsRefused(t *testing.T) {
	f, hub := fixtureWithHub(t)
	admin := f.seedAdmin()
	keyID, secret := f.issueKey(admin, api.ScopeCallsReadOwn, api.ScopeCallsReadAll)

	stream := openHTTPStream(t, f.server.URL, call{bearer: secret})
	waitForSubscribers(t, hub, 1)

	r := f.do(call{method: http.MethodPatch, path: "/api-keys/" + keyID, cookie: admin,
		body: map[string]any{"scopes": []string{api.ScopeCallsReadAll}}})
	if r.status != http.StatusOK {
		t.Fatalf("narrow key: status %d, want 200: %s", r.status, r.body)
	}
	stream.waitClosed(t)
	waitForSubscribers(t, hub, 0)

	got := f.do(call{method: http.MethodGet, path: "/events", bearer: secret})
	if got.status != http.StatusForbidden {
		t.Errorf("reconnect after losing calls:read:own: status %d, want 403: %s", got.status, got.body)
	}
	if got.code != string(CodeInsufficientScope) {
		t.Errorf("reconnect error code = %q, want %s", got.code, CodeInsufficientScope)
	}
}

// A role changed directly in the database — no handler, no hub notification —
// is noticed by the stream's heartbeat recheck, which compares the scopes the
// stream holds with the fresh role's scopes.
func TestRoleNarrowedInDatabaseEndsTheStreamOnTheHeartbeat(t *testing.T) {
	f, hub := fixtureWithHub(t)
	f.srv.streamHeartbeat = 50 * time.Millisecond
	cookie, sup := f.accountAndSession("sumi", auth.RoleSupervisor, 1200)

	stream := openHTTPStream(t, f.server.URL, call{cookie: cookie})
	waitForSubscribers(t, hub, 1)
	publishMarker(hub, "before-role-change")
	stream.waitLine(t, "before-role-change")

	if _, err := f.st.Accounts().Update(context.Background(), sup.UserID, store.Changes{
		Username: sup.Username, DisplayName: sup.DisplayName,
		Role: string(auth.RoleAgent), Status: sup.Status, Locale: sup.Locale,
	}); err != nil {
		t.Fatalf("update account through the store: %v", err)
	}
	stream.waitClosed(t)
	waitForSubscribers(t, hub, 0)

	if got := f.do(call{method: http.MethodGet, path: "/auth/me", cookie: cookie}).status; got != http.StatusOK {
		t.Errorf("session /auth/me after the role change = %d, want 200", got)
	}
}

// A key changed directly in the database — no handler, no hub notification —
// is noticed by the heartbeat recheck for either stream scope it loses.
func TestKeyScopesNarrowedInDatabaseEndsTheStreamOnTheHeartbeat(t *testing.T) {
	for _, tc := range []struct {
		name     string
		narrowed []string
	}{
		{name: "calls:read:all removed", narrowed: []string{api.ScopeCallsReadOwn}},
		{name: "calls:read:own removed", narrowed: []string{api.ScopeCallsReadAll}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, hub := fixtureWithHub(t)
			f.srv.streamHeartbeat = 50 * time.Millisecond
			admin := f.seedAdmin()
			keyID, secret := f.issueKey(admin, api.ScopeCallsReadOwn, api.ScopeCallsReadAll)

			stream := openHTTPStream(t, f.server.URL, call{bearer: secret})
			waitForSubscribers(t, hub, 1)
			publishMarker(hub, "before-key-change")
			stream.waitLine(t, "before-key-change")

			id, err := uuid.Parse(keyID)
			if err != nil {
				t.Fatalf("parse key id: %v", err)
			}
			scopes := tc.narrowed
			if _, err := f.st.APIKeys().Update(context.Background(), id, nil, &scopes); err != nil {
				t.Fatalf("update key through the store: %v", err)
			}
			stream.waitClosed(t)
			waitForSubscribers(t, hub, 0)
		})
	}
}

// A role narrowed between authentication and subscription finds no stream for
// the action to end; the recheck after Subscribe must end it before any frame.
func TestRoleNarrowedBeforeSubscribeEndsTheStream(t *testing.T) {
	f, hub, dir := gatedFixture(t)
	defer dir.unblock()
	admin := f.seedAdmin()
	cookie, sup := f.accountAndSession("sumi", auth.RoleSupervisor, 1200)

	done := startHeldStream(f.server.URL, cookie, "", "")
	select {
	case <-dir.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the handler did not reach queue resolution")
	}
	if got := hub.SubscriberCount(); got != 0 {
		t.Fatalf("SubscriberCount = %d while held before Subscribe, want 0", got)
	}
	r := f.do(call{
		method: http.MethodPut, path: "/users/" + sup.UserID.String(), cookie: admin,
		body: map[string]any{
			"username": sup.Username, "displayName": sup.DisplayName,
			"role": string(auth.RoleAgent), "status": "ACTIVE",
		},
	})
	if r.status != http.StatusOK {
		t.Fatalf("demote supervisor while held: status %d, want 200: %s", r.status, r.body)
	}
	dir.unblock()

	res := <-done
	if res.err != nil {
		t.Fatalf("the stream did not end after the role narrowed before Subscribe: %v", res.err)
	}
	if res.status != http.StatusOK {
		t.Errorf("stream status = %d, want 200 headers then a clean close", res.status)
	}
	if strings.Contains(res.body, "event:") {
		t.Errorf("the narrowed role's stream delivered an event:\n%s", res.body)
	}
	waitForSubscribers(t, hub, 0)
}

// Key scopes narrowed between authentication and subscription find no stream
// for the action to end; the recheck after Subscribe must end it before any
// frame.
func TestKeyScopesNarrowedBeforeSubscribeEndsTheStream(t *testing.T) {
	f, hub, dir := gatedFixture(t)
	defer dir.unblock()
	admin := f.seedAdmin()
	keyID, secret := f.issueKey(admin, api.ScopeCallsReadOwn, api.ScopeCallsReadAll)

	done := startHeldStream(f.server.URL, "", secret, f.agent.agentID.String())
	select {
	case <-dir.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the handler did not reach queue resolution")
	}
	if got := hub.SubscriberCount(); got != 0 {
		t.Fatalf("SubscriberCount = %d while held before Subscribe, want 0", got)
	}
	r := f.do(call{method: http.MethodPatch, path: "/api-keys/" + keyID, cookie: admin,
		body: map[string]any{"scopes": []string{api.ScopeCallsReadOwn}}})
	if r.status != http.StatusOK {
		t.Fatalf("narrow key while held: status %d, want 200: %s", r.status, r.body)
	}
	dir.unblock()

	res := <-done
	if res.err != nil {
		t.Fatalf("the stream did not end after the key narrowed before Subscribe: %v", res.err)
	}
	if res.status != http.StatusOK {
		t.Errorf("stream status = %d, want 200 headers then a clean close", res.status)
	}
	if strings.Contains(res.body, "event:") {
		t.Errorf("the narrowed key's stream delivered an event:\n%s", res.body)
	}
	waitForSubscribers(t, hub, 0)
}

// A change that takes no stream access away must leave the same stream open:
// the marker published after the change arrives on it.
func TestChangesThatTakeNothingAwayLeaveTheStreamOpen(t *testing.T) {
	t.Run("a user's display name", func(t *testing.T) {
		f, hub := fixtureWithHub(t)
		admin := f.seedAdmin()
		cookie, sup := f.accountAndSession("sumi", auth.RoleSupervisor, 1200)
		stream := openHTTPStream(t, f.server.URL, call{cookie: cookie})
		waitForSubscribers(t, hub, 1)

		r := f.do(call{
			method: http.MethodPut, path: "/users/" + sup.UserID.String(), cookie: admin,
			body: map[string]any{
				"username": sup.Username, "displayName": "Sumi Renamed",
				"role": string(auth.RoleSupervisor), "status": "ACTIVE",
			},
		})
		if r.status != http.StatusOK {
			t.Fatalf("rename: status %d, want 200: %s", r.status, r.body)
		}
		publishMarker(hub, "after-display-name")
		stream.waitLine(t, "after-display-name")
		if got := hub.SubscriberCount(); got != 1 {
			t.Errorf("SubscriberCount = %d, want the stream still open", got)
		}
	})

	t.Run("a user's locale", func(t *testing.T) {
		f, hub := fixtureWithHub(t)
		admin := f.seedAdmin()
		cookie, sup := f.accountAndSession("sumi", auth.RoleSupervisor, 1200)
		stream := openHTTPStream(t, f.server.URL, call{cookie: cookie})
		waitForSubscribers(t, hub, 1)

		r := f.do(call{
			method: http.MethodPut, path: "/users/" + sup.UserID.String(), cookie: admin,
			body: map[string]any{
				"username": sup.Username, "displayName": sup.DisplayName,
				"role": string(auth.RoleSupervisor), "status": "ACTIVE", "locale": "zh",
			},
		})
		if r.status != http.StatusOK {
			t.Fatalf("change locale: status %d, want 200: %s", r.status, r.body)
		}
		publishMarker(hub, "after-locale")
		stream.waitLine(t, "after-locale")
		if got := hub.SubscriberCount(); got != 1 {
			t.Errorf("SubscriberCount = %d, want the stream still open", got)
		}
	})

	t.Run("a key's name", func(t *testing.T) {
		f, hub := fixtureWithHub(t)
		admin := f.seedAdmin()
		keyID, secret := f.issueKey(admin, api.ScopeCallsReadOwn, api.ScopeCallsReadAll)
		stream := openHTTPStream(t, f.server.URL, call{bearer: secret})
		waitForSubscribers(t, hub, 1)

		r := f.do(call{method: http.MethodPatch, path: "/api-keys/" + keyID, cookie: admin,
			body: map[string]any{"name": "Renamed key"}})
		if r.status != http.StatusOK {
			t.Fatalf("rename key: status %d, want 200: %s", r.status, r.body)
		}
		publishMarker(hub, "after-key-name")
		stream.waitLine(t, "after-key-name")
		if got := hub.SubscriberCount(); got != 1 {
			t.Errorf("SubscriberCount = %d, want the stream still open", got)
		}
	})

	t.Run("an unrelated scope", func(t *testing.T) {
		f, hub := fixtureWithHub(t)
		admin := f.seedAdmin()
		keyID, secret := f.issueKey(admin,
			api.ScopeCallsReadOwn, api.ScopeCallsReadAll, api.ScopeAgentRead)
		stream := openHTTPStream(t, f.server.URL, call{bearer: secret})
		waitForSubscribers(t, hub, 1)

		r := f.do(call{method: http.MethodPatch, path: "/api-keys/" + keyID, cookie: admin,
			body: map[string]any{"scopes": []string{
				api.ScopeCallsReadOwn, api.ScopeCallsReadAll, api.ScopeConfigRead,
			}}})
		if r.status != http.StatusOK {
			t.Fatalf("change unrelated scope: status %d, want 200: %s", r.status, r.body)
		}
		publishMarker(hub, "after-unrelated-scope")
		stream.waitLine(t, "after-unrelated-scope")
		if got := hub.SubscriberCount(); got != 1 {
			t.Errorf("SubscriberCount = %d, want the stream still open", got)
		}
	})

	t.Run("an agent promoted to supervisor", func(t *testing.T) {
		f, hub := fixtureWithHub(t)
		admin := f.seedAdmin()
		stream := openHTTPStream(t, f.server.URL, call{cookie: f.agent.cookie})
		waitForSubscribers(t, hub, 1)

		r := f.do(call{
			method: http.MethodPut, path: "/users/" + f.agent.userID.String(), cookie: admin,
			body: map[string]any{
				"username": f.agent.name, "displayName": f.agent.name,
				"role": string(auth.RoleSupervisor), "status": "ACTIVE",
			},
		})
		if r.status != http.StatusOK {
			t.Fatalf("promote agent: status %d, want 200: %s", r.status, r.body)
		}
		publishMarker(hub, "after-promotion")
		stream.waitLine(t, "after-promotion")
		if got := hub.SubscriberCount(); got != 1 {
			t.Errorf("SubscriberCount = %d, want the stream still open", got)
		}
	})
}
