// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/config"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// flushRecorder signals each flush so a test can wait for a frame to be
// written without sleeping.
type flushRecorder struct {
	*httptest.ResponseRecorder
	flushes chan struct{}
}

func newFlushRecorder() *flushRecorder {
	return &flushRecorder{
		ResponseRecorder: httptest.NewRecorder(),
		flushes:          make(chan struct{}, 64),
	}
}

func (w *flushRecorder) Flush() {
	w.ResponseRecorder.Flush()
	select {
	case w.flushes <- struct{}{}:
	default:
	}
}

type runningStream struct {
	w      *flushRecorder
	cancel context.CancelFunc
	done   chan struct{}
}

func startStream(t *testing.T, srv *Server, ac AuthContext) *runningStream {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil).
		WithContext(contextWithAuth(ctx, ac))
	w := newFlushRecorder()
	s := &runningStream{w: w, cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(s.done)
		srv.StreamEvents(w, r, api.StreamEventsParams{})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-s.done:
		case <-time.After(2 * time.Second):
		}
	})
	// The handler flushes after writing the response headers and once more
	// after the (empty) replay, then enters its select loop.
	s.waitFlush(t)
	s.waitFlush(t)
	return s
}

func (s *runningStream) waitFlush(t *testing.T) {
	t.Helper()
	select {
	case <-s.w.flushes:
	case <-time.After(2 * time.Second):
		t.Fatal("the stream did not flush")
	}
}

func (s *runningStream) waitDone(t *testing.T) {
	t.Helper()
	select {
	case <-s.done:
	case <-time.After(2 * time.Second):
		t.Fatal("the stream did not end")
	}
}

func sessionAuth(userID, sessionID uuid.UUID, expiresAt time.Time) AuthContext {
	return AuthContext{
		Kind:             SubjectUser,
		SubjectID:        userID,
		SubjectName:      "supervisor",
		SessionID:        sessionID,
		SessionExpiresAt: expiresAt,
		scopes:           grantedScopes(auth.RoleSupervisor),
	}
}

func TestEventStreamStopsWhenItsSessionEnds(t *testing.T) {
	t.Parallel()
	hub := events.NewHub(events.NewSequence(&stubReserver{}, "events"))
	srv := New(config.Config{SessionCookie: "aicc_session"}, Deps{Hub: hub})
	userID, sessionID := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	stream := startStream(t, srv, sessionAuth(userID, sessionID, time.Now().Add(time.Hour)))

	hub.Publish(context.Background(), events.Event{Type: events.TypeSystemLink}, events.Scope{IsBroadcast: true})
	stream.waitFlush(t)

	hub.EndSession(sessionID)
	stream.waitDone(t)

	hub.Publish(context.Background(), events.Event{Type: events.TypeCallbackCreated}, events.Scope{IsBroadcast: true})
	body := stream.w.Body.String()
	if !strings.Contains(body, "event: SYSTEM_LINK") {
		t.Errorf("the stream did not deliver its event before the session ended:\n%s", body)
	}
	if strings.Contains(body, "CALLBACK_CREATED") {
		t.Errorf("an event was written after the session ended:\n%s", body)
	}
	if got := hub.SubscriberCount(); got != 0 {
		t.Errorf("SubscriberCount = %d, want 0", got)
	}
}

func TestEventStreamOfAnotherSessionKeepsStreaming(t *testing.T) {
	t.Parallel()
	hub := events.NewHub(events.NewSequence(&stubReserver{}, "events"))
	srv := New(config.Config{SessionCookie: "aicc_session"}, Deps{Hub: hub})
	userID := uuid.Must(uuid.NewV7())
	first, second := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	streamA := startStream(t, srv, sessionAuth(userID, first, time.Now().Add(time.Hour)))
	streamB := startStream(t, srv, sessionAuth(userID, second, time.Now().Add(time.Hour)))

	hub.EndSession(first)
	streamA.waitDone(t)

	hub.Publish(context.Background(), events.Event{Type: events.TypeSystemLink}, events.Scope{IsBroadcast: true})
	streamB.waitFlush(t)
	if body := streamB.w.Body.String(); !strings.Contains(body, "SYSTEM_LINK") {
		t.Errorf("the other session's stream missed the event:\n%s", body)
	}
	if body := streamA.w.Body.String(); strings.Contains(body, "SYSTEM_LINK") {
		t.Errorf("the ended session's stream received an event:\n%s", body)
	}
}

func TestEventStreamStopsWhenItsKeyIsRevoked(t *testing.T) {
	t.Parallel()
	hub := events.NewHub(events.NewSequence(&stubReserver{}, "events"))
	srv := New(config.Config{SessionCookie: "aicc_session"}, Deps{Hub: hub})
	keyID := uuid.Must(uuid.NewV7())
	ac := AuthContext{
		Kind: SubjectKey, SubjectID: keyID, SubjectName: "crm",
		scopes: []string{api.ScopeCallsReadOwn},
	}
	stream := startStream(t, srv, ac)

	hub.EndKey(keyID)
	stream.waitDone(t)
	hub.Publish(context.Background(), events.Event{Type: events.TypeCallbackCreated}, events.Scope{IsBroadcast: true})
	if body := stream.w.Body.String(); strings.Contains(body, "CALLBACK_CREATED") {
		t.Errorf("an event was written after the key was revoked:\n%s", body)
	}
}

func TestEventStreamStopsAtItsSessionsExpiry(t *testing.T) {
	t.Parallel()
	hub := events.NewHub(events.NewSequence(&stubReserver{}, "events"))
	srv := New(config.Config{SessionCookie: "aicc_session"}, Deps{Hub: hub})
	stream := startStream(t, srv, sessionAuth(
		uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7()), time.Now().Add(80*time.Millisecond)))

	stream.waitDone(t)
	if body := stream.w.Body.String(); strings.Contains(body, "event:") {
		t.Errorf("an event was written at or after expiry:\n%s", body)
	}
	if got := hub.SubscriberCount(); got != 0 {
		t.Errorf("SubscriberCount = %d, want 0", got)
	}
}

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
