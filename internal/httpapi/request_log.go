// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/config"
)

// requestNote is what the request log learns from deeper in the chain. The
// credential is resolved further down, by authenticate on the routes that
// need one, so the log hands down a note that contextWithAuth fills in.
type requestNote struct {
	kind      SubjectKind
	subjectID uuid.UUID
	callID    uuid.UUID
	isStream  bool
}

// noteSubject records who a request authenticated as, for the request log.
func noteSubject(ctx context.Context, ac AuthContext) {
	if note, ok := ctx.Value(requestNoteKey).(*requestNote); ok {
		note.kind = ac.Kind
		note.subjectID = ac.SubjectID
	}
}

// noteCallID records the call a request concerns, for the request log.
func noteCallID(ctx context.Context, id uuid.UUID) {
	if id == uuid.Nil {
		return
	}
	if note, ok := ctx.Value(requestNoteKey).(*requestNote); ok {
		note.callID = id
	}
}

// noteStream marks the request as an accepted event stream: the request log
// then leaves the line to the stream's own open and close lines.
func noteStream(ctx context.Context) {
	if note, ok := ctx.Value(requestNoteKey).(*requestNote); ok {
		note.isStream = true
	}
}

// requestLog writes one line per request once it has been answered (#304):
// the method, the route pattern rather than the path (so ids and numbers stay
// out of the log), the status, how long it took, the bytes written, the
// request id, the credential and the callId when one is known. It never reads
// a body, a query string or a header other than the request id, which is
// bounded (see loggedRequestID), and the method is bounded too (see
// loggedMethod). A 5xx, a handler that cut the connection, or a request slower
// than AICC_HTTP_SLOW_REQUEST is INFO, everything else DEBUG. A cut is INFO
// because the line is the only record of it that names the route and the
// request id: the export that cut a download logs its own error without them.
//
// An accepted event stream marks itself in the note and writes its own open
// (DEBUG) and close (INFO) lines instead of an http request line; a request to
// /events refused before the handler gets the ordinary line.
func (s *Server) requestLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		note := &requestNote{}
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		started := time.Now()
		returned := false
		defer func() {
			if note.isStream {
				return
			}
			elapsed := time.Since(started)
			status := ww.Status()
			// The handler did not return: Recoverer answers every panic with
			// a 500 except http.ErrAbortHandler, which it panics on so that
			// net/http cuts the connection. If nothing was written before
			// that, the client got no status at all, and the line says 0
			// rather than the 200 net/http would have sent.
			aborted := !returned
			if status == 0 && !aborted {
				status = http.StatusOK // nothing was written: net/http answers 200
			}
			level := slog.LevelDebug
			if status >= http.StatusInternalServerError || aborted || elapsed >= s.slowRequest() {
				level = slog.LevelInfo
			}
			logger := s.requestLogger
			if logger == nil {
				logger = slog.Default()
			}
			ctx := r.Context()
			if !logger.Enabled(ctx, level) {
				return
			}
			attrs := []slog.Attr{
				slog.String("method", loggedMethod(r.Method)),
				slog.String("route", matchedRoute(r)),
				slog.Int("status", status),
				slog.Int64("durationMs", elapsed.Milliseconds()),
				slog.Int("bytes", ww.BytesWritten()),
				slog.String("requestId", loggedRequestID(middleware.GetReqID(ctx))),
			}
			if aborted {
				attrs = append(attrs, slog.Bool("aborted", true))
			}
			callID := note.callID
			if callID == uuid.Nil {
				callID = matchedCallID(r)
			}
			if callID != uuid.Nil {
				attrs = append(attrs, slog.String("callId", callID.String()))
			}
			if note.kind != "" {
				attrs = append(attrs, slog.String("subjectKind", string(note.kind)))
				if note.subjectID != uuid.Nil {
					attrs = append(attrs, slog.String("subjectId", note.subjectID.String()))
				}
			}
			logger.LogAttrs(ctx, level, "http request", attrs...)
		}()
		next.ServeHTTP(ww, r.WithContext(context.WithValue(r.Context(), requestNoteKey, note)))
		returned = true
	})
}

// maxLoggedRequestID bounds the request id a line carries. The ids
// middleware.RequestID makes are a host name, ten characters and a counter.
const maxLoggedRequestID = 128

// loggedRequestID is the request id as the line carries it.
// middleware.RequestID keeps a client's X-Request-Id as sent, and a header
// can be up to net/http's 1 MB, so a value longer than maxLoggedRequestID or
// holding anything outside printable ASCII is replaced with a marker that
// says why, and never written as sent.
func loggedRequestID(id string) string {
	if len(id) > maxLoggedRequestID {
		return "(not logged: " + strconv.Itoa(len(id)) + " bytes)"
	}
	for i := 0; i < len(id); i++ {
		if id[i] < 0x20 || id[i] > 0x7e {
			return "(not logged: not printable ASCII)"
		}
	}
	return id
}

// loggedMethod is the method as the line carries it. net/http takes any token
// as a method, up to its header limit of about a megabyte, and chi answers one
// it does not know with a 405 after this log has seen it, so only the standard
// methods are written as sent; any other is replaced with a marker, like an
// oversized request id.
func loggedMethod(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodConnect, http.MethodOptions, http.MethodTrace:
		return method
	}
	return "(not logged: " + strconv.Itoa(len(method)) + " bytes)"
}

// slowRequest is the duration past which a request is logged at INFO.
func (s *Server) slowRequest() time.Duration {
	if s.cfg.HTTPSlowRequest > 0 {
		return s.cfg.HTTPSlowRequest
	}
	return config.DefaultHTTPSlowRequest
}

// matchedRoute is the chi template that answered, e.g.
// /api/v1/queues/{queueId}. A path no route declares is logged under the
// pattern that caught it (/api/v1/* for the API's 404 and 405), or as "-"
// when none did, never as itself: a mistyped path can carry anything.
func matchedRoute(r *http.Request) string {
	if ctx := chi.RouteContext(r.Context()); ctx != nil {
		if pattern := ctx.RoutePattern(); pattern != "" {
			return pattern
		}
	}
	return "-"
}

// matchedCallID is the {callId} path segment when it is a UUID in canonical
// 36-character form, and the zero UUID otherwise. The raw segment never
// reaches the log: uuid.Parse also accepts urn:uuid:, braces and 32 hex
// digits, and the canonical form restored from the parsed id is what is
// logged.
func matchedCallID(r *http.Request) uuid.UUID {
	ctx := chi.RouteContext(r.Context())
	if ctx == nil {
		return uuid.Nil
	}
	raw := ctx.URLParam("callId")
	if len(raw) != 36 {
		return uuid.Nil
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		return uuid.Nil
	}
	return id
}
