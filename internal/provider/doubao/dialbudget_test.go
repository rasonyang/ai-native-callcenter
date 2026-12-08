// SPDX-License-Identifier: Apache-2.0

package doubao

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/rasonyang/ai-native-callcenter/internal/provider"
	"github.com/rasonyang/ai-native-callcenter/internal/provider/wsconn"
)

// createdAfter is a provider that creates the session only after delay, as
// one behind a slow route does. stop ends the wait early, so nothing is sent
// once the test is over.
func createdAfter(delay time.Duration, stop <-chan struct{}) func(f *fakeDoubao, message map[string]any) {
	return func(f *fakeDoubao, message map[string]any) {
		if message["type"] == "session.create" {
			select {
			case <-time.After(delay):
			case <-stop:
				return
			}
		}
		acceptSession(f, message)
	}
}

func budgetSession(t *testing.T, f *fakeDoubao, budget time.Duration) *Session {
	t.Helper()
	t.Setenv("DOUBAO_API_KEY", "test-key")
	profile := testProfile(f.endpoint())
	profile.DialTimeout = budget
	session, err := newSession(profile, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("new session: %v", err)
	}
	t.Cleanup(func() { _ = session.Close(context.Background()) })
	return session
}

// The budget for opening a session is the deployment's (#240), on this client
// as on the Realtime one.
func TestTheSessionOpensWithinTheProfilesBudget(t *testing.T) {
	t.Run("a budget longer than the default lets a slow setup open", func(t *testing.T) {
		stop := make(chan struct{})
		f := newFakeDoubao(t, createdAfter(wsconn.DialTimeout+300*time.Millisecond, stop))
		t.Cleanup(func() { close(stop) })
		session := budgetSession(t, f, wsconn.DialTimeout+2*time.Second)
		start(t, session, testConfig())
	})

	t.Run("a short budget fails at the budget, not at the default", func(t *testing.T) {
		stop := make(chan struct{})
		f := newFakeDoubao(t, createdAfter(2*time.Second, stop))
		t.Cleanup(func() { close(stop) })
		session := budgetSession(t, f, 200*time.Millisecond)
		began := time.Now()
		err := session.Start(t.Context(), testConfig())
		took := time.Since(began)
		var failure *provider.StartFailure
		if !errors.As(err, &failure) || failure.Status != provider.StartStatusTimeout {
			t.Fatalf("Start = %v, want a TIMEOUT StartFailure", err)
		}
		if took >= time.Second {
			t.Errorf("Start gave up after %s, want about 200ms", took)
		}
	})
}

type stepClock struct {
	mu sync.Mutex
	at time.Time
}

func newStepClock() *stepClock {
	return &stepClock{at: time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)}
}

func (c *stepClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *stepClock) advance(d time.Duration) {
	c.mu.Lock()
	c.at = c.at.Add(d)
	c.mu.Unlock()
}

// Handshake reports the dial-and-upgrade duration and the provider confirmation
// duration separately so aicc doctor can judge each step against its own budget
// (#834).
func TestHandshakeReportsDialAndConfirmDurations(t *testing.T) {
	cases := []struct {
		name        string
		dialStep    time.Duration
		confirmStep time.Duration
	}{
		{name: "stalled upgrade", dialStep: 400 * time.Millisecond, confirmStep: 25 * time.Millisecond},
		{name: "stalled confirmation", dialStep: 25 * time.Millisecond, confirmStep: 400 * time.Millisecond},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clock := newStepClock()
			upgrader := websocket.Upgrader{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				clock.advance(tc.dialStep)
				conn, err := upgrader.Upgrade(w, req, http.Header{"X-Tt-Logid": []string{"logid-step"}})
				if err != nil {
					return
				}
				defer conn.Close()
				for {
					_, data, err := conn.ReadMessage()
					if err != nil {
						return
					}
					var msg map[string]any
					if json.Unmarshal(data, &msg) != nil {
						continue
					}
					switch msg["type"] {
					case "session.create":
						clock.advance(tc.confirmStep)
						reply, _ := json.Marshal(map[string]any{
							"type":     "session.created",
							"event_id": "event_1",
							"session":  map[string]any{"id": "fake-session"},
						})
						_ = conn.WriteMessage(websocket.TextMessage, reply)
					case "session.close":
						reply, _ := json.Marshal(map[string]any{"type": "session.closed", "event_id": "event_2"})
						_ = conn.WriteMessage(websocket.TextMessage, reply)
					}
				}
			}))
			t.Cleanup(srv.Close)

			t.Setenv("DOUBAO_API_KEY", "test-key")
			profile := testProfile("ws" + strings.TrimPrefix(srv.URL, "http"))
			profile.DialTimeout = 30 * time.Second
			session, err := newSession(profile, slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil {
				t.Fatalf("new session: %v", err)
			}
			session.clock = clock.now
			t.Cleanup(func() { _ = session.Close(context.Background()) })

			start(t, session, testConfig())
			h := session.Handshake()
			if h.DialDuration != tc.dialStep {
				t.Errorf("DialDuration = %s, want %s", h.DialDuration, tc.dialStep)
			}
			if h.ConfirmDuration != tc.confirmStep {
				t.Errorf("ConfirmDuration = %s, want %s", h.ConfirmDuration, tc.confirmStep)
			}
			if h.RequestID != "logid-step" {
				t.Errorf("RequestID = %q, want logid-step", h.RequestID)
			}
		})
	}

	t.Run("real clock records positive step durations", func(t *testing.T) {
		f := newFakeDoubao(t, acceptSession)
		session := budgetSession(t, f, 30*time.Second)
		start(t, session, testConfig())
		h := session.Handshake()
		if h.DialDuration <= 0 || h.ConfirmDuration <= 0 {
			t.Errorf("Handshake = {DialDuration: %s, ConfirmDuration: %s}, want both positive",
				h.DialDuration, h.ConfirmDuration)
		}
	})
}
