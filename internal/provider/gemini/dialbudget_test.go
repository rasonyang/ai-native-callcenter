// SPDX-License-Identifier: Apache-2.0

package gemini

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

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
				conn, err := upgrader.Upgrade(w, req, http.Header{"X-Goog-Request-Id": []string{"goog-step"}})
				if err != nil {
					return
				}
				defer conn.Close()
				for {
					_, data, err := conn.ReadMessage()
					if err != nil {
						return
					}
					var frame map[string]json.RawMessage
					if json.Unmarshal(data, &frame) != nil {
						continue
					}
					if _, isSetup := frame["setup"]; isSetup {
						clock.advance(tc.confirmStep)
						_ = conn.WriteMessage(websocket.BinaryMessage, []byte(`{"setupComplete":{}}`))
					}
				}
			}))
			t.Cleanup(srv.Close)

			t.Setenv("GEMINI_API_KEY", "test-key")
			profile := testProfile("ws" + strings.TrimPrefix(srv.URL, "http"))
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
			if h.RequestID != "goog-step" {
				t.Errorf("RequestID = %q, want goog-step", h.RequestID)
			}
		})
	}

	t.Run("real clock records positive step durations", func(t *testing.T) {
		f := newFakeLive(t, acceptSetup)
		session, _ := testSession(t, f)
		start(t, session, testConfig())
		h := session.Handshake()
		if h.DialDuration <= 0 || h.ConfirmDuration <= 0 {
			t.Errorf("Handshake = {DialDuration: %s, ConfirmDuration: %s}, want both positive",
				h.DialDuration, h.ConfirmDuration)
		}
	})
}
