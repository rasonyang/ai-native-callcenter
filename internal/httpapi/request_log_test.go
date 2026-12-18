// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/config"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
)

// requestLines captures what the request log writes, one JSON object a line.
type requestLines struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *requestLines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *requestLines) logger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(l, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func (l *requestLines) raw() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func (l *requestLines) lines(t *testing.T) []map[string]any {
	t.Helper()
	return l.messages(t, "http request")
}

// streamLines returns the event stream open and close lines, in the order
// they were written.
func (l *requestLines) streamLines(t *testing.T) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range l.allLines(t) {
		switch line["msg"] {
		case "event stream opened", "event stream closed":
			out = append(out, line)
		}
	}
	return out
}

func (l *requestLines) allLines(t *testing.T) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, raw := range strings.Split(strings.TrimSpace(l.raw()), "\n") {
		if raw == "" {
			continue
		}
		var line map[string]any
		if err := json.Unmarshal([]byte(raw), &line); err != nil {
			t.Fatalf("not JSON: %q: %v", raw, err)
		}
		out = append(out, line)
	}
	return out
}

func (l *requestLines) messages(t *testing.T, msg string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range l.allLines(t) {
		if line["msg"] == msg {
			out = append(out, line)
		}
	}
	return out
}

// waitForStreamLines waits until at least want stream lines have been written
// and returns all of them.
func (l *requestLines) waitForStreamLines(t *testing.T, want int) []map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := l.streamLines(t)
		if len(got) >= want {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d stream lines, want at least %d:\n%s", len(got), want, l.raw())
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func onlyRequestLine(t *testing.T, l *requestLines) map[string]any {
	t.Helper()
	got := l.lines(t)
	if len(got) != 1 {
		t.Fatalf("%d request lines, want exactly one:\n%s", len(got), l.raw())
	}
	return got[0]
}

// A request answered through the generated wrapper is logged once, after the
// answer, under its route pattern and its credential, and nothing it carried
// in its path, query string, headers or body reaches the line (#304).
func TestARequestIsLoggedOnceWithItsRouteAndNotWhatItCarried(t *testing.T) {
	t.Parallel()
	const secret = "s3cret-key-value"
	keys := aKey(secret, api.ScopeCallsCreate)
	// A minute, so a request slowed by a loaded machine still logs at DEBUG.
	srv := New(config.Config{SessionCookie: "aicc_session", HTTPSlowRequest: time.Minute}, Deps{
		Outbound: &keyedDialer{},
		Agents:   dialerPresence{},
		AgentDir: dialerDirectory{},
		Keys:     keys,
	})
	logged := &requestLines{}
	srv.requestLogger = logged.logger()

	r := httptest.NewRequest(http.MethodPost, "/api/v1/calls?token=q-secret-value", strings.NewReader(
		`{"kind":"AGENT_OUTBOUND","to":"13912345678","extensionNumber":"1009","password":"b-secret-value"}`))
	r.Header.Set("Authorization", "Bearer "+secret)
	r.Header.Set("Cookie", "aicc_session=c-secret-value")
	w := httptest.NewRecorder()
	srv.router().ServeHTTP(w, r)
	if w.Code != http.StatusCreated {
		t.Fatalf("http = %d: %s", w.Code, w.Body)
	}

	line := onlyRequestLine(t, logged)
	want := map[string]any{
		"level":       "DEBUG",
		"method":      "POST",
		"route":       "/api/v1/calls",
		"status":      float64(http.StatusCreated),
		"bytes":       float64(w.Body.Len()),
		"subjectKind": string(SubjectKey),
		"subjectId":   keys.subject.KeyID.String(),
	}
	for key, value := range want {
		if line[key] != value {
			t.Errorf("%s = %v, want %v", key, line[key], value)
		}
	}
	if id, _ := line["requestId"].(string); id == "" {
		t.Errorf("no requestId: %v", line)
	}
	if _, ok := line["durationMs"].(float64); !ok {
		t.Errorf("no durationMs: %v", line)
	}
	for _, leak := range []string{secret, "q-secret-value", "c-secret-value", "b-secret-value", "13912345678", "token="} {
		if strings.Contains(logged.raw(), leak) {
			t.Errorf("the log carries %q:\n%s", leak, logged.raw())
		}
	}
}

// A path no route declares, and a method a route does not take, are answered
// with the envelope and logged under the API's catch-all pattern, never as the
// path itself: a mistyped URL can carry an id, a number or a token.
func TestAnUnknownPathOrMethodIsLoggedWithoutThePath(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, method, path string
		wantStatus         int
	}{
		{"no such path", http.MethodGet, "/api/v1/nope/+8613912345678", http.StatusNotFound},
		// /dnc-numbers/{number} takes DELETE only.
		{"no such method", http.MethodPatch, "/api/v1/dnc-numbers/+8613912345678", http.StatusMethodNotAllowed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := New(config.Config{SessionCookie: "aicc_session"}, Deps{SPA: stubSPA(), DNC: stubDNC{}})
			logged := &requestLines{}
			srv.requestLogger = logged.logger()

			w := httptest.NewRecorder()
			srv.router().ServeHTTP(w, httptest.NewRequest(tt.method, tt.path, nil))
			if w.Code != tt.wantStatus {
				t.Fatalf("http = %d, want %d", w.Code, tt.wantStatus)
			}
			line := onlyRequestLine(t, logged)
			if line["status"] != float64(tt.wantStatus) || line["route"] != apiPrefix+"/*" {
				t.Errorf("status %v route %v, want %d %s", line["status"], line["route"], tt.wantStatus, apiPrefix+"/*")
			}
			if strings.Contains(logged.raw(), "8613912345678") {
				t.Errorf("the log carries the path:\n%s", logged.raw())
			}
			if _, ok := line["subjectKind"]; ok {
				t.Errorf("an unauthenticated request names a subject: %v", line)
			}
		})
	}
}

// pathParam is one parameter in a contract path, such as {callId}.
var pathParam = regexp.MustCompile(`\{[A-Za-z]+\}`)

// The table test #304 asks for, over every operation the contract declares.
// Each is asked twice: without a credential, and with a key that authenticates
// and holds no scope. Every request is logged exactly once, under its route
// pattern, with the status the client got, and names the key exactly when the
// key authenticated it. Its path values (ids, a phone number with a +) and a
// 4 KB query string never reach the line.
func TestEveryOperationIsLoggedOnceUnderItsRoutePattern(t *testing.T) {
	t.Parallel()
	const secret = "s3cret-key-value"
	keys := aKey(secret)
	// Every optional dependency, so that every operation is mounted. None of
	// them is called: each request is refused before its handler, or is one
	// of the two anonymous operations.
	srv := New(config.Config{SessionCookie: "aicc_session", HTTPSlowRequest: time.Minute}, Deps{
		Auth: &auth.Service{}, Agents: stubAgents{}, AgentDir: dialerDirectory{}, Calls: stubCalls{},
		Catalog: stubCatalog{}, Ledger: stubLedger(t), Contacts: stubContacts{}, DNC: stubDNC{},
		TestNumbers: stubTestNumbers{}, Campaigns: stubCampaigns{}, Flows: &stubFlows{},
		Webhooks: &stubWebhooks{}, Outbound: stubOutbound{}, Keys: keys,
	})
	router := srv.router()
	const filler = "q4k-"
	query := "?q=" + strings.Repeat(filler, 1024)

	for route, sec := range api.OperationSecurityByRoute {
		method, pattern, _ := strings.Cut(route, " ")
		values := []string{filler}
		callIDValue := ""
		path := pathParam.ReplaceAllStringFunc(pattern, func(param string) string {
			value := uuid.Must(uuid.NewV7()).String()
			if param == "{number}" {
				value = "+8613912345678"
			}
			if param == "{callId}" {
				callIDValue = value
			} else {
				values = append(values, value)
			}
			return value
		})
		for _, bearer := range []string{"", secret} {
			name := route + " without a credential"
			if bearer != "" {
				name = route + " with a key"
			}
			t.Run(name, func(t *testing.T) {
				logged := &requestLines{}
				srv.requestLogger = logged.logger()
				r := httptest.NewRequest(method, apiPrefix+path+query, nil)
				if bearer != "" {
					r.Header.Set("Authorization", "Bearer "+bearer)
				}
				w := httptest.NewRecorder()
				router.ServeHTTP(w, r)
				if w.Code >= http.StatusInternalServerError {
					t.Fatalf("http = %d: %s", w.Code, w.Body)
				}

				line := onlyRequestLine(t, logged)
				if line["method"] != method || line["route"] != apiPrefix+pattern || line["status"] != float64(w.Code) {
					t.Errorf("method %v route %v status %v, want %s %s %d",
						line["method"], line["route"], line["status"], method, apiPrefix+pattern, w.Code)
				}
				if bearer != "" && !sec.IsAnonymous {
					if line["subjectKind"] != string(SubjectKey) || line["subjectId"] != keys.subject.KeyID.String() {
						t.Errorf("subject %v %v, want the key", line["subjectKind"], line["subjectId"])
					}
				} else if _, ok := line["subjectKind"]; ok {
					t.Errorf("a request nothing authenticated names a subject: %v", line)
				}
				if callIDValue != "" {
					if line["callId"] != callIDValue {
						t.Errorf("callId = %v, want %s", line["callId"], callIDValue)
					}
					if n := strings.Count(logged.raw(), callIDValue); n != 1 {
						t.Errorf("the callId appears %d times, want only as callId:\n%s", n, logged.raw())
					}
				} else if _, ok := line["callId"]; ok {
					t.Errorf("a route with no callId carries callId: %v", line)
				}
				for _, leak := range append(values, secret) {
					if strings.Contains(logged.raw(), leak) {
						t.Errorf("the log carries %q:\n%s", leak, logged.raw())
					}
				}
			})
		}
	}
}

// A panic is logged as the 500 it was answered with, at INFO; so is a request
// slower than the threshold. A fast success stays at DEBUG.
func TestServerErrorsAndSlowRequestsAreLoggedAtInfo(t *testing.T) {
	t.Parallel()
	// The threshold is a minute where the answer must not depend on how
	// loaded the machine is, and the sleep is past it where it must be slow.
	tests := []struct {
		name       string
		slow       time.Duration
		handler    http.HandlerFunc
		wantStatus int
		wantLevel  string
	}{
		{
			name: "fast", slow: time.Minute,
			handler:    func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) },
			wantStatus: http.StatusNoContent, wantLevel: "DEBUG",
		},
		{
			name: "panic", slow: time.Minute,
			handler:    func(http.ResponseWriter, *http.Request) { panic("boom") },
			wantStatus: http.StatusInternalServerError, wantLevel: "INFO",
		},
		{
			name: "slow", slow: 100 * time.Millisecond,
			handler: func(w http.ResponseWriter, _ *http.Request) {
				time.Sleep(150 * time.Millisecond)
				_, _ = w.Write([]byte("late"))
			},
			wantStatus: http.StatusOK, wantLevel: "INFO",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := New(config.Config{HTTPSlowRequest: tt.slow}, Deps{})
			logged := &requestLines{}
			srv.requestLogger = logged.logger()
			r := chi.NewRouter()
			r.Use(srv.requestLog)
			r.Use(middleware.Recoverer)
			r.Get("/things/{thingId}", tt.handler)

			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/things/0193f0aa-1111-7000-8000-000000000001", nil))

			line := onlyRequestLine(t, logged)
			if line["status"] != float64(tt.wantStatus) || line["level"] != tt.wantLevel {
				t.Errorf("status %v level %v, want %d %s", line["status"], line["level"], tt.wantStatus, tt.wantLevel)
			}
			if line["route"] != "/things/{thingId}" {
				t.Errorf("route = %v, want the pattern", line["route"])
			}
		})
	}
}

// A client's X-Request-Id reaches the line only when it is short and printable
// ASCII. Anything else is replaced with a marker: the login route reads a body
// without a credential, so a slow one would otherwise put up to a megabyte of
// whatever the client sent into an INFO line.
func TestARequestIDIsLoggedOnlyWhenShortAndPrintable(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		header string
		want   string
	}{
		{name: "ordinary", header: "client-0001", want: "client-0001"},
		{name: "at the limit", header: strings.Repeat("a", 128), want: strings.Repeat("a", 128)},
		{name: "oversized", header: strings.Repeat("a", 1<<20), want: "(not logged: 1048576 bytes)"},
		{name: "one past the limit", header: strings.Repeat("a", 129), want: "(not logged: 129 bytes)"},
		{name: "control character", header: "id\x1b[31m\nlevel=ERROR", want: "(not logged: not printable ASCII)"},
		{name: "tab", header: "id\tnext", want: "(not logged: not printable ASCII)"},
		{name: "not ASCII", header: "id-\u00e9", want: "(not logged: not printable ASCII)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := New(config.Config{HTTPSlowRequest: time.Minute}, Deps{})
			logged := &requestLines{}
			srv.requestLogger = logged.logger()
			r := chi.NewRouter()
			r.Use(middleware.RequestID)
			r.Use(srv.requestLog)
			r.Get("/things", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })

			req := httptest.NewRequest(http.MethodGet, "/things", nil)
			req.Header.Set(middleware.RequestIDHeader, tt.header)
			r.ServeHTTP(httptest.NewRecorder(), req)

			line := onlyRequestLine(t, logged)
			if line["requestId"] != tt.want {
				got, _ := line["requestId"].(string)
				size := len(got)
				if size > 80 {
					got = got[:80] + "..."
				}
				t.Errorf("requestId = %q (%d bytes), want %q", got, size, tt.want)
			}
		})
	}
}

// A handler that cuts the connection with http.ErrAbortHandler before writing
// anything sent the client no status, so the line does not claim 200. The cut
// is logged at INFO, like a 5xx, so the default level keeps its line.
func TestAnAbortBeforeTheAnswerIsNotLoggedAs200(t *testing.T) {
	t.Parallel()
	srv := New(config.Config{HTTPSlowRequest: time.Minute}, Deps{})
	logged := &requestLines{}
	srv.requestLogger = logged.logger()
	r := chi.NewRouter()
	r.Use(srv.requestLog)
	r.Use(middleware.Recoverer)
	r.Get("/exports/{exportId}", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })

	func() {
		defer func() {
			if p := recover(); p != http.ErrAbortHandler {
				t.Errorf("panic = %v, want http.ErrAbortHandler to reach net/http", p)
			}
		}()
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/exports/1", nil))
	}()

	line := onlyRequestLine(t, logged)
	if line["status"] != float64(0) || line["aborted"] != true || line["level"] != "INFO" {
		t.Errorf("status %v aborted %v level %v, want 0, true and INFO", line["status"], line["aborted"], line["level"])
	}
}

// A method net/http accepts but the API does not use is answered with a 405
// after the log has seen it. Like an oversized request id, it is logged as a
// marker, never as sent: a method can be as long as a header.
func TestANonStandardMethodIsLoggedAsAMarker(t *testing.T) {
	t.Parallel()
	srv := New(config.Config{SessionCookie: "aicc_session", HTTPSlowRequest: time.Minute}, Deps{})
	logged := &requestLines{}
	srv.requestLogger = logged.logger()

	method := strings.Repeat("LONGMETHOD", 1<<12)
	w := httptest.NewRecorder()
	srv.router().ServeHTTP(w, httptest.NewRequest(method, "/api/v1/calls", nil))

	line := onlyRequestLine(t, logged)
	want := "(not logged: " + strconv.Itoa(len(method)) + " bytes)"
	if line["method"] != want || line["status"] != float64(http.StatusMethodNotAllowed) {
		t.Errorf("method %.80v status %v, want %s %d", line["method"], line["status"], want, http.StatusMethodNotAllowed)
	}
	if strings.Contains(logged.raw(), "LONGMETHOD") {
		t.Errorf("the log carries the method:\n%.400s", logged.raw())
	}
}

// An accepted event stream writes no http request line, only its own open and
// close lines; a refused one writes exactly one http request line and no
// stream line.
func TestTheEventStreamIsNotLoggedAsARequest(t *testing.T) {
	t.Parallel()
	const secret = "s3cret-key-value"
	hub := events.NewHub(events.NewSequence(&stubReserver{}, "events"))
	srv := New(config.Config{SessionCookie: "aicc_session", HTTPSlowRequest: time.Minute}, Deps{
		Hub: hub, Keys: aKey(secret, api.ScopeCallsReadOwn),
		Agents: dialerPresence{}, AgentDir: dialerDirectory{},
	})
	logged := &requestLines{}
	srv.requestLogger = logged.logger()
	ts := httptest.NewServer(srv.router())
	t.Cleanup(ts.Close)

	stream := openHTTPStream(t, ts.URL, call{bearer: secret})
	opened := logged.waitForStreamLines(t, 1)
	if len(opened) != 1 || opened[0]["msg"] != "event stream opened" ||
		opened[0]["level"] != "DEBUG" {
		t.Fatalf("stream lines before close = %v, want one event stream opened at DEBUG", opened)
	}
	if got := logged.lines(t); len(got) != 0 {
		t.Errorf("an accepted stream wrote an http request line: %v", got)
	}

	stream.cancel()
	stream.waitClosed(t)
	lines := logged.waitForStreamLines(t, 2)
	if len(lines) != 2 {
		t.Fatalf("%d stream lines, want an open and a close:\n%s", len(lines), logged.raw())
	}
	closeLine := lines[1]
	if closeLine["msg"] != "event stream closed" || closeLine["level"] != "INFO" ||
		closeLine["reason"] != "CLIENT_GONE" {
		t.Errorf("close line = %v, want event stream closed at INFO with CLIENT_GONE", closeLine)
	}
	if closeLine["requestId"] != opened[0]["requestId"] {
		t.Errorf("close requestId = %v, want open's %v", closeLine["requestId"], opened[0]["requestId"])
	}
	if got := logged.lines(t); len(got) != 0 {
		t.Errorf("an accepted stream wrote an http request line: %v", got)
	}

	refusedLog := &requestLines{}
	srv.requestLogger = refusedLog.logger()
	res, err := http.Get(ts.URL + apiPrefix + "/events")
	if err != nil {
		t.Fatalf("refused stream request: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", res.StatusCode)
	}
	line := onlyRequestLine(t, refusedLog)
	if line["status"] != float64(http.StatusUnauthorized) {
		t.Errorf("status = %v, want 401", line["status"])
	}
	if got := refusedLog.streamLines(t); len(got) != 0 {
		t.Errorf("a refused request wrote stream lines: %v", got)
	}
}

// What the request log costs one request (#304): at INFO, the default, where
// a fast answer writes no line, and at DEBUG, where it writes one. Run it with
// the r.Use(s.requestLog) line taken out of router() for the cost without it.
func BenchmarkRequestLog(b *testing.B) {
	const secret = "s3cret-key-value"
	for _, level := range []slog.Level{slog.LevelInfo, slog.LevelDebug} {
		b.Run(level.String(), func(b *testing.B) {
			srv := New(config.Config{SessionCookie: "aicc_session"}, Deps{Agents: stubAgents{}, Keys: aKey(secret)})
			srv.requestLogger = slog.New(slog.NewJSONHandler(io.Discard, &slog.HandlerOptions{Level: level}))
			router := srv.router()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				r := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
				r.Header.Set("Authorization", "Bearer "+secret)
				w := httptest.NewRecorder()
				router.ServeHTTP(w, r)
				if w.Code != http.StatusOK {
					b.Fatalf("http = %d: %s", w.Code, w.Body)
				}
			}
		})
	}
}
