// SPDX-License-Identifier: Apache-2.0

package doubao

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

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
