// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"bufio"
	"context"
	"crypto/sha256"
	"net/http"
	"strings"
	"testing"
	"time"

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
}

func openHTTPStream(t *testing.T, baseURL string, c call) *httpStream {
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
			s.lines <- sc.Text()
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

func TestSessionExpiryEndsItsStream(t *testing.T) {
	f, hub := fixtureWithHub(t)
	ctx := context.Background()
	// Make only this sign-in's session short-lived, then open the stream
	// before it expires.
	hash := sha256.Sum256([]byte(f.agent.cookie))
	if _, err := f.st.Pool.Exec(ctx,
		`UPDATE sessions SET expires_at = now() + interval '1 second' WHERE token_hash = $1`,
		hash[:]); err != nil {
		t.Fatalf("shorten session: %v", err)
	}
	stream := openHTTPStream(t, f.server.URL, call{cookie: f.agent.cookie})
	waitForSubscribers(t, hub, 1)

	publishBroadcast(hub, events.TypeSystemLink)
	stream.waitLine(t, "SYSTEM_LINK")
	stream.waitClosed(t)
	waitForSubscribers(t, hub, 0)
}
