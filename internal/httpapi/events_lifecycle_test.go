// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/config"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// gatedKeyService blocks one Get call (blockOn, 1-based) so a test can hold a
// credential recheck open. It records whether that lookup carried a deadline.
type gatedKeyService struct {
	stubKeys
	mu          sync.Mutex
	calls       int
	blockOn     int
	entered     chan struct{}
	release     chan struct{}
	timedOut    chan struct{}
	sawDeadline bool
}

func (k *gatedKeyService) Get(ctx context.Context, id uuid.UUID) (store.APIKey, error) {
	k.mu.Lock()
	k.calls++
	call := k.calls
	k.mu.Unlock()
	if call == k.blockOn {
		if _, ok := ctx.Deadline(); ok {
			k.mu.Lock()
			k.sawDeadline = true
			k.mu.Unlock()
		}
		if k.entered != nil {
			close(k.entered)
		}
		select {
		case <-ctx.Done():
			if k.timedOut != nil {
				close(k.timedOut)
			}
			return store.APIKey{}, ctx.Err()
		case <-k.release:
		}
	}
	return store.APIKey{ID: id, Status: store.APIKeyEnabled, Scopes: []string{api.ScopeCallsReadOwn}}, nil
}

func directEventServer(t *testing.T, srv *Server, ac AuthContext) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srv.StreamEvents(w, r.WithContext(contextWithAuth(r.Context(), ac)), api.StreamEventsParams{})
	}))
	t.Cleanup(ts.Close)
	return ts
}

func keyAuth(keyID uuid.UUID) AuthContext {
	return AuthContext{
		Kind: SubjectKey, SubjectID: keyID, SubjectName: "crm",
		scopes: []string{api.ScopeCallsReadOwn},
	}
}

// A credential lookup that hangs must not hold the select loop: events keep
// flowing to the client while the recheck is in flight, and the lookup runs
// with its own deadline.
func TestBlockedCredentialRecheckDoesNotStopDelivery(t *testing.T) {
	t.Parallel()
	hub := events.NewHub(events.NewSequence(&stubReserver{}, "events"))
	keys := &gatedKeyService{
		blockOn: 2, // call 1 is the post-Subscribe check; call 2 is the heartbeat's
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	srv := New(config.Config{SessionCookie: "aicc_session"}, Deps{Hub: hub, Keys: keys})
	srv.streamHeartbeat = 20 * time.Millisecond
	srv.streamRecheckTimeout = 5 * time.Second
	keyID := uuid.Must(uuid.NewV7())
	ts := directEventServer(t, srv, keyAuth(keyID))
	stream := openHTTPStream(t, ts.URL, call{})

	select {
	case <-keys.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the heartbeat recheck never started")
	}

	hub.Publish(context.Background(), events.Event{
		Type: events.TypeSystemLink, Payload: map[string]any{"marker": "during-recheck"},
	}, events.Scope{IsBroadcast: true})
	stream.waitLine(t, `"marker":"during-recheck"`)

	keys.mu.Lock()
	sawDeadline := keys.sawDeadline
	keys.mu.Unlock()
	if !sawDeadline {
		t.Error("the credential recheck ran without a deadline")
	}
	close(keys.release)
}

// A recheck that hits its deadline is treated like any lookup error: the
// stream stays open and keeps delivering events.
func TestCredentialRecheckTimeoutFailsOpenAndKeepsTheStream(t *testing.T) {
	t.Parallel()
	hub := events.NewHub(events.NewSequence(&stubReserver{}, "events"))
	keys := &gatedKeyService{
		blockOn:  2,
		entered:  make(chan struct{}),
		timedOut: make(chan struct{}),
	}
	srv := New(config.Config{SessionCookie: "aicc_session"}, Deps{Hub: hub, Keys: keys})
	srv.streamHeartbeat = 10 * time.Millisecond
	srv.streamRecheckTimeout = 40 * time.Millisecond
	keyID := uuid.Must(uuid.NewV7())
	ts := directEventServer(t, srv, keyAuth(keyID))
	stream := openHTTPStream(t, ts.URL, call{})

	select {
	case <-keys.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the heartbeat recheck never started")
	}
	select {
	case <-keys.timedOut:
	case <-time.After(2 * time.Second):
		t.Fatal("the blocked recheck did not time out")
	}

	hub.Publish(context.Background(), events.Event{
		Type: events.TypeSystemLink, Payload: map[string]any{"marker": "after-timeout"},
	}, events.Scope{IsBroadcast: true})
	stream.waitLine(t, `"marker":"after-timeout"`)
	if got := hub.SubscriberCount(); got != 1 {
		t.Errorf("SubscriberCount = %d, want the stream still open", got)
	}
}
