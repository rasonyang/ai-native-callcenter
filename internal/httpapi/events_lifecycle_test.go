// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/config"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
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
