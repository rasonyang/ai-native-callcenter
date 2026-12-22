// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// heartbeatInterval keeps proxies and load balancers from closing an idle
// stream, and lets the browser notice a dead connection.
const heartbeatInterval = 15 * time.Second

// credentialRecheckTimeout bounds one credential lookup on an open stream. A
// slow or saturated database must not hold up event delivery or disconnect
// streams as slow consumers: a timeout is a lookup error and fails open.
const credentialRecheckTimeout = 2 * time.Second

// StreamEvents serves the ordered event stream for one browser session.
//
// Scope comes from the authenticated identity, never from client parameters;
// ?types= may only narrow what that identity would already receive.
//
// This is the one operation that reads its own parameters rather than taking
// them from the generated wrapper. The wrapper rejects a resume point it
// cannot parse, and an EventSource retries a failed request forever with the
// same header: a mangled Last-Event-ID would become a reconnect loop instead
// of a stream that simply starts fresh. Degrading is the safer failure here,
// so the leniency below is deliberate.
func (s *Server) StreamEvents(w http.ResponseWriter, r *http.Request, _ api.StreamEventsParams) {
	ac, ok := mustAuth(w, r)
	if !ok {
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, CodeInternal, "streaming unsupported", nil)
		return
	}

	// calls:read:own is what the contract asks for to open the stream at all;
	// calls:read:all widens delivery from this subject's own leg events to
	// every call on the floor, and calls:read:queue to what they supervise. The
	// hub is told the resolved answer and never
	// the scope name — a leg event is private to its agent, and which subject
	// that rule exempts is this package's decision to make.
	who := events.Subscriber{
		UserID:        ac.SubjectID,
		SeesEveryCall: ac.Has(api.ScopeCallsReadAll),
		Types:         parseTypes(r.URL.Query().Get("types")),
		Credential:    events.Credential{Kind: events.CredentialKey, ID: ac.SubjectID},
	}
	if ac.Kind == SubjectUser {
		who.Credential = events.Credential{Kind: events.CredentialSession, ID: ac.SessionID}
		// A key has no expiry in the key model today; when it gains one, the
		// same expiry path applies by setting ExpiresAt here.
		who.ExpiresAt = ac.SessionExpiresAt
	}
	if who.Supervised, ok = s.supervisedLive(w, r, ac); !ok {
		return
	}
	// A subject's own call and queue events are scoped to their agent
	// identity; without it the cockpit would receive nothing at all. Somebody
	// with no agent identity needs none — either they see everything, or they
	// have no leg for an event to be about.
	if ac.IsAgent() {
		agentID := ac.AgentID
		who.AgentID = &agentID
		if who.Supervised == nil && s.agentDir != nil {
			if queueIDs, err := s.agentDir.QueuesForAgent(r, agentID); err == nil {
				who.QueueIDs = queueIDs
			} else {
				slog.WarnContext(r.Context(), "cannot resolve staffed queues",
					"error", err, "agentId", agentID)
			}
		}
	}

	lastEventID := parseLastEventID(r)
	sub, replay, resetNeeded := s.hub.Subscribe(who, lastEventID)
	defer sub.Close()

	// The credential's own expiry, if any, is the second bound on delivery:
	// the hub's timer closes the subscription, and this check keeps a frame
	// the timer has not caught up with from going out after the deadline.
	expired := func() bool {
		return !who.ExpiresAt.IsZero() && !time.Now().Before(who.ExpiresAt)
	}
	ended := func() bool { return sub.Stopped() || expired() }

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache, no-transform")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no") // disable proxy buffering
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	ctx := r.Context()
	shutdown := s.shutdownSignal()
	noteStream(ctx)
	openedAt := time.Now()
	logger := s.requestLogger
	if logger == nil {
		logger = slog.Default()
	}
	isReset := resetNeeded
	streamAttrs := []slog.Attr{
		slog.String("requestId", loggedRequestID(middleware.GetReqID(ctx))),
		slog.String("subjectKind", string(ac.Kind)),
		slog.String("subjectId", ac.SubjectID.String()),
	}
	if lastEventID > 0 {
		streamAttrs = append(streamAttrs, slog.Int64("lastEventId", lastEventID))
	}
	streamAttrs = append(streamAttrs, slog.Bool("isReset", isReset))
	reason := ""
	stop := func(why string) {
		if reason == "" {
			reason = why
		}
	}
	defer func() {
		attrs := append(streamAttrs[:len(streamAttrs):len(streamAttrs)],
			slog.Int64("durationMs", time.Since(openedAt).Milliseconds()),
			slog.String("reason", reason))
		logger.LogAttrs(ctx, slog.LevelInfo, "event stream closed", attrs...)
	}()
	logger.LogAttrs(ctx, slog.LevelDebug, "event stream opened", streamAttrs...)

	if ended() {
		stop("CREDENTIAL_ENDED")
		return
	}

	// Recheck after subscribing: an ending that committed between the
	// middleware's authentication and the hub registration found no
	// subscription to close, so it is caught here before any frame is
	// written. The lookup runs off the select loop with its own deadline.
	check := s.startCredentialRecheck(ctx, r, ac, who.Supervised)
	verified := false
	var queued []events.Event

	writeInitial := func() bool {
		if resetNeeded {
			if ended() {
				return false
			}
			// The hub does not hold the resume point: tell the client to resync
			// from collection snapshots before tailing again.
			writeEvent(w, events.Event{
				Version:    events.Version,
				Type:       events.TypeSystemReset,
				OccurredAt: time.Now().UTC(),
				Payload:    map[string]any{"oldestSeq": s.hub.OldestSeq()},
			})
			resetNeeded = false
		}
		for _, ev := range replay {
			if ended() {
				return false
			}
			writeEvent(w, ev)
		}
		replay = nil
		for _, ev := range queued {
			if ended() {
				return false
			}
			writeEvent(w, ev)
		}
		queued = nil
		flusher.Flush()
		return true
	}

	ticker := time.NewTicker(s.heartbeatEvery())
	defer ticker.Stop()

	for {
		select {
		case <-shutdown:
			stop("SERVER_SHUTDOWN")
			return
		case <-ctx.Done():
			select {
			case <-shutdown:
				stop("SERVER_SHUTDOWN")
			default:
				stop("CLIENT_GONE")
			}
			return
		case gone := <-check:
			check = nil
			if gone {
				stop("CREDENTIAL_ENDED")
				return
			}
			if !verified {
				verified = true
				if !writeInitial() {
					stop("CREDENTIAL_ENDED")
					return
				}
			}
		case ev, open := <-sub.C:
			// Check after receiving, before writing: a subscription ended by
			// revocation, suspension or expiry may still have buffered frames
			// in its channel, and none of them may be delivered.
			if ended() {
				stop("CREDENTIAL_ENDED")
				return
			}
			if !open {
				// Dropped for lagging: end the response so the browser
				// reconnects and resyncs.
				if sub.Dropped {
					slog.WarnContext(ctx, "sse subscriber dropped for lagging", "subjectId", ac.SubjectID, "subjectKind", ac.Kind)
					stop("SLOW_CONSUMER")
				} else {
					stop("CREDENTIAL_ENDED")
				}
				return
			}
			if !verified {
				queued = append(queued, ev)
				continue
			}
			writeEvent(w, ev)
			flusher.Flush()
		case <-ticker.C:
			if !verified {
				continue
			}
			if ended() {
				stop("CREDENTIAL_ENDED")
				return
			}
			fmt.Fprint(w, ": hb\n\n")
			flusher.Flush()
			// The heartbeat doubles as the credential recheck, so an ending
			// performed outside this process (such as `aicc passwd`) closes
			// the stream within one heartbeat. One lookup may be in flight at
			// a time; a blocked lookup does not stop events being delivered.
			if check == nil {
				check = s.startCredentialRecheck(ctx, r, ac, who.Supervised)
			}
		}
	}
}

// startCredentialRecheck runs one credential lookup in the background with
// its own deadline, reporting true only when the credential is known gone or
// the subject's supervised set is known to have changed. A
// timeout or lookup error is treated like any other error: it fails open and
// the next heartbeat tries again.
func (s *Server) startCredentialRecheck(parent context.Context, r *http.Request, ac AuthContext, set *events.Supervised) <-chan bool {
	result := make(chan bool, 1)
	timeout := s.recheckTimeout()
	go func() {
		ctx, cancel := context.WithTimeout(parent, timeout)
		defer cancel()
		done := make(chan bool, 1)
		go func() {
			done <- s.streamCredentialGone(ctx, r, ac) || s.supervisedSetChanged(ctx, r, ac, set)
		}()
		select {
		case gone := <-done:
			if ctx.Err() == context.DeadlineExceeded && parent.Err() == nil {
				slog.WarnContext(parent, "event stream credential recheck timed out",
					"subjectId", ac.SubjectID, "subjectKind", ac.Kind, "timeout", timeout)
			}
			result <- gone
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) && parent.Err() == nil {
				slog.WarnContext(parent, "event stream credential recheck timed out",
					"subjectId", ac.SubjectID, "subjectKind", ac.Kind, "timeout", timeout)
			}
			result <- false
		}
	}()
	return result
}

// streamCredentialGone reports that the credential behind r has stopped being
// accepted. The database is the authority: every ending commits before the
// hub is told, so a lookup after Subscribe catches an ending that raced the
// registration, and the heartbeat catches one another process performed.
func (s *Server) streamCredentialGone(ctx context.Context, r *http.Request, ac AuthContext) bool {
	switch ac.Kind {
	case SubjectUser:
		if s.auth == nil {
			return false // tests that build a Server without the auth service
		}
		cookie, err := r.Cookie(s.cfg.SessionCookie)
		if err != nil || cookie.Value == "" {
			return true
		}
		info, err := s.auth.AuthenticateSessionInfo(ctx, cookie.Value)
		switch {
		case err == nil:
			return streamScopeLost(ac, AuthContext{scopes: grantedScopes(info.Identity.Role)})
		case errors.Is(err, auth.ErrSessionExpired), errors.Is(err, auth.ErrUserSuspended):
			return true
		default:
			if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				slog.WarnContext(ctx, "cannot recheck event stream session", "error", err)
			}
			return false
		}
	case SubjectKey:
		if s.keys == nil {
			return false // tests that build a Server without the key service
		}
		key, err := s.keys.Get(ctx, ac.SubjectID)
		switch {
		case err == nil:
			if key.Status != store.APIKeyEnabled {
				return true
			}
			return streamScopeLost(ac, AuthContext{scopes: key.Scopes})
		case errors.Is(err, pgx.ErrNoRows):
			return true
		default:
			if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				slog.WarnContext(ctx, "cannot recheck event stream key", "error", err)
			}
			return false
		}
	default:
		return false
	}
}

// supervisedSetChanged reports that who the subject supervises is no longer the
// set the stream was opened with. A staffing change made here ends the stream at
// once (Hub.EndSupervising); this catches one another process made, and one
// that raced the opening. A set that cannot be read fails open.
func (s *Server) supervisedSetChanged(ctx context.Context, r *http.Request, ac AuthContext, opened *events.Supervised) bool {
	if opened == nil {
		return false
	}
	fresh, err := s.supervisedSet(r.WithContext(ctx), ac)
	if err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			slog.WarnContext(ctx, "cannot recheck what an event stream supervises", "error", err)
		}
		return false
	}
	return !slices.Equal(fresh.QueueIDs, opened.QueueIDs) || !slices.Equal(fresh.AgentIDs, opened.AgentIDs)
}

// streamScopeLost reports that a scope the stream holds — one of the three that
// decide whether it may be open and how much of the floor it sees — is no longer
// granted to the credential by a fresh lookup.
func streamScopeLost(opened, fresh AuthContext) bool {
	for _, scope := range []string{api.ScopeCallsReadOwn, api.ScopeCallsReadQueue, api.ScopeCallsReadAll} {
		if opened.Has(scope) && !fresh.Has(scope) {
			return true
		}
	}
	return false
}

func (s *Server) heartbeatEvery() time.Duration {
	if s.streamHeartbeat > 0 {
		return s.streamHeartbeat
	}
	return heartbeatInterval
}

func (s *Server) recheckTimeout() time.Duration {
	if s.streamRecheckTimeout > 0 {
		return s.streamRecheckTimeout
	}
	return credentialRecheckTimeout
}

// writeEvent renders one envelope in SSE framing. The id: line carries the
// global seq, which the browser echoes back as Last-Event-ID on reconnect.
func writeEvent(w http.ResponseWriter, ev events.Event) {
	data, err := json.Marshal(ev)
	if err != nil {
		slog.Error("marshal event", "error", err, "type", ev.Type)
		return
	}
	if ev.Seq > 0 {
		fmt.Fprintf(w, "id: %d\n", ev.Seq)
	}
	fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, data)
}

// parseLastEventID is where the client wants the stream to continue. The
// browser echoes the id: line back in the Last-Event-ID header; the query
// parameter exists for clients that cannot set one. Anything unreadable or
// non-positive means "from now" rather than an error, for the reason
// StreamEvents gives.
func parseLastEventID(r *http.Request) int64 {
	raw := r.Header.Get("Last-Event-ID")
	if raw == "" {
		raw = r.URL.Query().Get("lastEventId")
	}
	id, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return 0
	}
	return id
}

func parseTypes(raw string) []events.Type {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]events.Type, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, events.Type(p))
		}
	}
	return out
}
