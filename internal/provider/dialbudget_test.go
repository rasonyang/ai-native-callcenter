// SPDX-License-Identifier: Apache-2.0

package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/rasonyang/ai-native-callcenter/internal/provider/wsconn"
)

// confirmAfter is a provider that confirms the session only after delay, as one
// behind a slow route does. stop ends the wait early, so nothing is sent once
// the test is over.
func confirmAfter(delay time.Duration, stop <-chan struct{}) func(f *fakeProvider, message map[string]any) {
	return func(f *fakeProvider, message map[string]any) {
		if message["type"] != "session.update" {
			return
		}
		select {
		case <-time.After(delay):
			f.send(map[string]any{"type": "session.updated"})
		case <-stop:
		}
	}
}

// The budget for opening a session is the deployment's (#240): a setup slower
// than the default 3 s opens when the budget allows it, and one slower than a
// short budget fails at that budget, as a TIMEOUT.
func TestTheSessionOpensWithinTheProfilesBudget(t *testing.T) {
	t.Run("a budget longer than the default lets a slow setup open", func(t *testing.T) {
		stop := make(chan struct{})
		f := newFakeProvider(t, confirmAfter(wsconn.DialTimeout+300*time.Millisecond, stop))
		t.Cleanup(func() { close(stop) })
		profile := OpenAIProfile()
		profile.DialTimeout = wsconn.DialTimeout + 2*time.Second
		session := testSession(t, f, profile)
		if err := session.Start(t.Context(), basicConfig()); err != nil {
			t.Fatalf("Start = %v, want the session open within its %s budget", err, profile.DialTimeout)
		}
		awaitEvent(t, session, EventTypeSessionReady)
	})

	t.Run("a short budget fails at the budget, not at the default", func(t *testing.T) {
		stop := make(chan struct{})
		f := newFakeProvider(t, confirmAfter(2*time.Second, stop))
		t.Cleanup(func() { close(stop) })
		profile := OpenAIProfile()
		profile.DialTimeout = 200 * time.Millisecond
		session := testSession(t, f, profile)
		began := time.Now()
		err := session.Start(t.Context(), basicConfig())
		took := time.Since(began)
		var failure *StartFailure
		if !errors.As(err, &failure) || failure.Status != StartStatusTimeout {
			t.Fatalf("Start = %v, want a TIMEOUT StartFailure", err)
		}
		// The dial and the confirmation each have the budget; the confirmation
		// is two seconds away, so anything near that is the wrong budget.
		if took >= time.Second {
			t.Errorf("Start gave up after %s, want about %s", took, profile.DialTimeout)
		}
	})
}

func TestTheDialBudgetIsTheDeploymentsOrTheDefault(t *testing.T) {
	t.Parallel()
	if got := OpenAIProfile().DialBudget(); got != wsconn.DialTimeout {
		t.Errorf("a profile with no budget gets %s, want the default %s", got, wsconn.DialTimeout)
	}
	for _, name := range []string{NameOpenAI, NameGrok, NameQwen, NameGateway, NameDoubao, NameGemini} {
		kept, err := ProfileFor(name, Override{})
		if err != nil {
			t.Fatal(err)
		}
		if got := kept.DialBudget(); got != wsconn.DialTimeout {
			t.Errorf("%s with no setting: budget %s, want %s", name, got, wsconn.DialTimeout)
		}
		set, err := ProfileFor(name, Override{DialTimeout: 8 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		if got := set.DialBudget(); got != 8*time.Second {
			t.Errorf("%s with the setting at 8s: budget %s", name, got)
		}
	}
}

// A session that did not open in time says, in its log line, what budget it
// had and which setting sets it, so the operator does not have to read the
// code to find it (#240). Other failures do not name it.
func TestATimedOutStartNamesItsBudgetAndTheSetting(t *testing.T) {
	t.Parallel()
	var buf strings.Builder
	log := slog.New(slog.NewTextHandler(&buf, nil))
	q := NewQuota(NameGrok, "X-Request-Id", nil, 6*time.Second)

	_ = q.Refused(context.Background(), log, nil, fmt.Errorf("dial wss://provider.invalid: %w", context.DeadlineExceeded))
	_ = q.Refused(context.Background(), log, nil, errors.New("dial wss://provider.invalid: connection refused"))

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("%d log lines, want 2:\n%s", len(lines), buf.String())
	}
	for _, want := range []string{"status=TIMEOUT", "budget=6s", "setting=" + DialTimeoutSetting} {
		if !strings.Contains(lines[0], want) {
			t.Errorf("the timeout's log line lacks %s: %s", want, lines[0])
		}
	}
	if strings.Contains(lines[1], DialTimeoutSetting) {
		t.Errorf("a refused connection names the budget's setting: %s", lines[1])
	}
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
				conn, err := upgrader.Upgrade(w, req, http.Header{"X-Request-Id": []string{"req-step"}})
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
					if json.Unmarshal(data, &msg) == nil && msg["type"] == "session.update" {
						clock.advance(tc.confirmStep)
						reply, _ := json.Marshal(map[string]any{"type": "session.updated"})
						_ = conn.WriteMessage(websocket.TextMessage, reply)
					}
				}
			}))
			t.Cleanup(srv.Close)

			t.Setenv("OPENAI_API_KEY", "test-key")
			profile := OpenAIProfile()
			profile.Endpoint = "ws" + strings.TrimPrefix(srv.URL, "http")
			profile.DialTimeout = 30 * time.Second
			session, err := New(profile, slog.New(slog.DiscardHandler))
			if err != nil {
				t.Fatal(err)
			}
			session.clock = clock.now
			t.Cleanup(func() { _ = session.Close(context.Background()) })

			if err := session.Start(t.Context(), basicConfig()); err != nil {
				t.Fatalf("Start: %v", err)
			}
			h := session.Handshake()
			if h.DialDuration != tc.dialStep {
				t.Errorf("DialDuration = %s, want %s", h.DialDuration, tc.dialStep)
			}
			if h.ConfirmDuration != tc.confirmStep {
				t.Errorf("ConfirmDuration = %s, want %s", h.ConfirmDuration, tc.confirmStep)
			}
			if h.RequestID != "req-step" {
				t.Errorf("RequestID = %q, want req-step", h.RequestID)
			}
		})
	}

	t.Run("real clock records positive step durations", func(t *testing.T) {
		f := newFakeProvider(t, acceptSession)
		profile := OpenAIProfile()
		profile.DialTimeout = 30 * time.Second
		session := testSession(t, f, profile)
		if err := session.Start(t.Context(), basicConfig()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		h := session.Handshake()
		if h.DialDuration <= 0 || h.ConfirmDuration <= 0 {
			t.Errorf("Handshake = {DialDuration: %s, ConfirmDuration: %s}, want both positive",
				h.DialDuration, h.ConfirmDuration)
		}
	})
}
