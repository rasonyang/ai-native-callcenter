// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"crypto/sha256"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
)

func waitForStreamOpenLine(t *testing.T, logged *requestLines) map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		for _, line := range logged.streamLines(t) {
			if line["msg"] == "event stream opened" {
				return line
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no event stream opened line:\n%s", logged.raw())
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func waitForStreamOpenAndClose(t *testing.T, logged *requestLines) (map[string]any, map[string]any) {
	t.Helper()
	lines := logged.waitForStreamLines(t, 2)
	var opens, closes []map[string]any
	for _, line := range lines {
		switch line["msg"] {
		case "event stream opened":
			opens = append(opens, line)
		case "event stream closed":
			closes = append(closes, line)
		}
	}
	if len(opens) != 1 || len(closes) != 1 {
		t.Fatalf("stream lines = %d opened, %d closed, want exactly one of each:\n%s",
			len(opens), len(closes), logged.raw())
	}
	return opens[0], closes[0]
}

func checkStreamOpenedLine(t *testing.T, line map[string]any, subjectKind, subjectID string,
	wantLastEventID *int64, wantReset bool) {
	t.Helper()
	if line["msg"] != "event stream opened" || line["level"] != "DEBUG" {
		t.Errorf("open line msg/level = %v/%v, want event stream opened at DEBUG",
			line["msg"], line["level"])
	}
	if line["subjectKind"] != subjectKind || line["subjectId"] != subjectID {
		t.Errorf("open line subject = %v/%v, want %s/%s",
			line["subjectKind"], line["subjectId"], subjectKind, subjectID)
	}
	if id, _ := line["requestId"].(string); id == "" {
		t.Errorf("open line has no requestId: %v", line)
	}
	if wantLastEventID == nil {
		if _, ok := line["lastEventId"]; ok {
			t.Errorf("open line carries lastEventId with no parsed resume point: %v", line)
		}
	} else if line["lastEventId"] != float64(*wantLastEventID) {
		t.Errorf("open line lastEventId = %v, want %d", line["lastEventId"], *wantLastEventID)
	}
	if line["isReset"] != wantReset {
		t.Errorf("open line isReset = %v, want %v", line["isReset"], wantReset)
	}
}

func checkStreamClosedLine(t *testing.T, open, close map[string]any, subjectKind, subjectID string,
	wantLastEventID *int64, wantReset bool, wantReason string) {
	t.Helper()
	if close["msg"] != "event stream closed" || close["level"] != "INFO" {
		t.Errorf("close line msg/level = %v/%v, want event stream closed at INFO",
			close["msg"], close["level"])
	}
	if close["requestId"] != open["requestId"] {
		t.Errorf("close requestId = %v, want open's %v", close["requestId"], open["requestId"])
	}
	if close["subjectKind"] != subjectKind || close["subjectId"] != subjectID {
		t.Errorf("close line subject = %v/%v, want %s/%s",
			close["subjectKind"], close["subjectId"], subjectKind, subjectID)
	}
	if wantLastEventID == nil {
		if _, ok := close["lastEventId"]; ok {
			t.Errorf("close line carries lastEventId with no parsed resume point: %v", close)
		}
	} else if close["lastEventId"] != float64(*wantLastEventID) {
		t.Errorf("close line lastEventId = %v, want %d", close["lastEventId"], *wantLastEventID)
	}
	if close["isReset"] != wantReset {
		t.Errorf("close line isReset = %v, want %v", close["isReset"], wantReset)
	}
	if close["reason"] != wantReason {
		t.Errorf("close line reason = %v, want %s", close["reason"], wantReason)
	}
	if _, ok := close["durationMs"].(float64); !ok {
		t.Errorf("close line has no durationMs: %v", close)
	}
}

func assertNoAcceptedStreamRequestLine(t *testing.T, logged *requestLines, requestID any) {
	t.Helper()
	for _, line := range logged.lines(t) {
		if line["route"] == apiPrefix+"/events" || line["requestId"] == requestID {
			t.Errorf("an accepted event stream wrote an http request line: %v", line)
		}
	}
}

func TestEventStreamOpenAndCloseLinesCarryResumePoint(t *testing.T) {
	f, hub := fixtureWithHub(t)

	t.Run("no resume point", func(t *testing.T) {
		f := f.in(t)
		waitForSubscribers(t, hub, 0)
		logged := &requestLines{}
		f.srv.requestLogger = logged.logger()
		stream := openHTTPStreamAfter(t, f.server.URL, call{cookie: f.agent.cookie}, "")
		open := waitForStreamOpenLine(t, logged)
		checkStreamOpenedLine(t, open, string(SubjectUser), f.agent.userID.String(), nil, false)
		stream.cancel()
		stream.waitClosed(t)
		openLine, closeLine := waitForStreamOpenAndClose(t, logged)
		checkStreamOpenedLine(t, openLine, string(SubjectUser), f.agent.userID.String(), nil, false)
		checkStreamClosedLine(t, openLine, closeLine, string(SubjectUser), f.agent.userID.String(), nil, false, "CLIENT_GONE")
		if got := logged.lines(t); len(got) != 0 {
			t.Errorf("an accepted stream wrote an http request line: %v", got)
		}
		waitForSubscribers(t, hub, 0)
	})

	t.Run("mangled resume point abc", func(t *testing.T) {
		f := f.in(t)
		waitForSubscribers(t, hub, 0)
		logged := &requestLines{}
		f.srv.requestLogger = logged.logger()
		stream := openHTTPStreamAfter(t, f.server.URL, call{cookie: f.agent.cookie}, "abc")
		open := waitForStreamOpenLine(t, logged)
		checkStreamOpenedLine(t, open, string(SubjectUser), f.agent.userID.String(), nil, false)
		stream.cancel()
		stream.waitClosed(t)
		openLine, closeLine := waitForStreamOpenAndClose(t, logged)
		checkStreamOpenedLine(t, openLine, string(SubjectUser), f.agent.userID.String(), nil, false)
		checkStreamClosedLine(t, openLine, closeLine, string(SubjectUser), f.agent.userID.String(), nil, false, "CLIENT_GONE")
		if strings.Contains(logged.raw(), `"abc"`) {
			t.Errorf("the mangled resume point reached the log:\n%s", logged.raw())
		}
		waitForSubscribers(t, hub, 0)
	})

	t.Run("mangled 4 KB resume point", func(t *testing.T) {
		f := f.in(t)
		waitForSubscribers(t, hub, 0)
		mangled := strings.Repeat("mangled-resume-point-", 200)
		logged := &requestLines{}
		f.srv.requestLogger = logged.logger()
		stream := openHTTPStreamAfter(t, f.server.URL, call{cookie: f.agent.cookie}, mangled)
		open := waitForStreamOpenLine(t, logged)
		checkStreamOpenedLine(t, open, string(SubjectUser), f.agent.userID.String(), nil, false)
		stream.cancel()
		stream.waitClosed(t)
		openLine, closeLine := waitForStreamOpenAndClose(t, logged)
		checkStreamOpenedLine(t, openLine, string(SubjectUser), f.agent.userID.String(), nil, false)
		checkStreamClosedLine(t, openLine, closeLine, string(SubjectUser), f.agent.userID.String(), nil, false, "CLIENT_GONE")
		if strings.Contains(logged.raw(), mangled) {
			t.Errorf("the mangled resume point reached the log:\n%s", logged.raw())
		}
		waitForSubscribers(t, hub, 0)
	})

	t.Run("non-positive resume point is ignored", func(t *testing.T) {
		f := f.in(t)
		waitForSubscribers(t, hub, 0)
		logged := &requestLines{}
		f.srv.requestLogger = logged.logger()
		stream := openHTTPStreamAfter(t, f.server.URL, call{cookie: f.agent.cookie}, "-5")
		open := waitForStreamOpenLine(t, logged)
		checkStreamOpenedLine(t, open, string(SubjectUser), f.agent.userID.String(), nil, false)
		stream.cancel()
		stream.waitClosed(t)
		openLine, closeLine := waitForStreamOpenAndClose(t, logged)
		checkStreamOpenedLine(t, openLine, string(SubjectUser), f.agent.userID.String(), nil, false)
		checkStreamClosedLine(t, openLine, closeLine, string(SubjectUser), f.agent.userID.String(), nil, false, "CLIENT_GONE")
		waitForSubscribers(t, hub, 0)
	})

	t.Run("resume point left the ring", func(t *testing.T) {
		f := f.in(t)
		waitForSubscribers(t, hub, 0)
		logged := &requestLines{}
		f.srv.requestLogger = logged.logger()
		stream := openHTTPStreamAfter(t, f.server.URL, call{cookie: f.agent.cookie}, "42")
		waitForStreamOpenLine(t, logged)
		stream.waitLine(t, "SYSTEM_RESET")
		stream.cancel()
		stream.waitClosed(t)
		openLine, closeLine := waitForStreamOpenAndClose(t, logged)
		last := int64(42)
		checkStreamOpenedLine(t, openLine, string(SubjectUser), f.agent.userID.String(), &last, true)
		checkStreamClosedLine(t, openLine, closeLine, string(SubjectUser), f.agent.userID.String(), &last, true, "CLIENT_GONE")
		waitForSubscribers(t, hub, 0)
	})

	t.Run("resume point inside the ring", func(t *testing.T) {
		f := f.in(t)
		waitForSubscribers(t, hub, 0)
		ev := hub.Publish(context.Background(), events.Event{
			Type:    events.TypeSystemLink,
			Payload: map[string]any{"marker": "resume-point"},
		}, events.Scope{IsBroadcast: true})
		logged := &requestLines{}
		f.srv.requestLogger = logged.logger()
		stream := openHTTPStreamAfter(t, f.server.URL, call{cookie: f.agent.cookie},
			strconv.FormatInt(ev.Seq, 10))
		open := waitForStreamOpenLine(t, logged)
		last := ev.Seq
		checkStreamOpenedLine(t, open, string(SubjectUser), f.agent.userID.String(), &last, false)
		stream.cancel()
		stream.waitClosed(t)
		openLine, closeLine := waitForStreamOpenAndClose(t, logged)
		checkStreamOpenedLine(t, openLine, string(SubjectUser), f.agent.userID.String(), &last, false)
		checkStreamClosedLine(t, openLine, closeLine, string(SubjectUser), f.agent.userID.String(), &last, false, "CLIENT_GONE")
		waitForSubscribers(t, hub, 0)
	})
}

func TestEventStreamCloseLineNamesWhyItEnded(t *testing.T) {
	f, hub := fixtureWithHub(t)
	admin := f.seedAdmin()

	t.Run("client disconnects", func(t *testing.T) {
		f := f.in(t)
		logged := &requestLines{}
		f.srv.requestLogger = logged.logger()
		stream := openHTTPStream(t, f.server.URL, call{cookie: f.agent.cookie})
		open := waitForStreamOpenLine(t, logged)
		stream.cancel()
		stream.waitClosed(t)
		openLine, closeLine := waitForStreamOpenAndClose(t, logged)
		checkStreamClosedLine(t, openLine, closeLine, string(SubjectUser), f.agent.userID.String(), nil, false, "CLIENT_GONE")
		if closeLine["requestId"] != open["requestId"] {
			t.Errorf("close requestId = %v, want open's %v", closeLine["requestId"], open["requestId"])
		}
		if got := logged.lines(t); len(got) != 0 {
			t.Errorf("an accepted stream wrote an http request line: %v", got)
		}
		waitForSubscribers(t, hub, 0)
	})

	t.Run("slow consumer", func(t *testing.T) {
		f := f.in(t)
		logged := &requestLines{}
		f.srv.requestLogger = logged.logger()
		stream := openHTTPStream(t, f.server.URL, call{cookie: f.agent.cookie})
		open := waitForStreamOpenLine(t, logged)
		waitForSubscribers(t, hub, 1)

		ev := events.Event{
			Type:    events.TypeSystemLink,
			Payload: map[string]any{"marker": strings.Repeat("s", 4096)},
		}
		scope := events.Scope{IsBroadcast: true}
		deadline := time.Now().Add(10 * time.Second)
		for i := 0; hub.SubscriberCount() != 0; i++ {
			if i > 50000 || time.Now().After(deadline) {
				t.Fatalf("the slow subscriber was not dropped: count = %d", hub.SubscriberCount())
			}
			hub.Publish(context.Background(), ev, scope)
		}
		stream.waitClosed(t)
		openLine, closeLine := waitForStreamOpenAndClose(t, logged)
		checkStreamClosedLine(t, openLine, closeLine, string(SubjectUser), f.agent.userID.String(), nil, false, "SLOW_CONSUMER")
		if closeLine["requestId"] != open["requestId"] {
			t.Errorf("close requestId = %v, want open's %v", closeLine["requestId"], open["requestId"])
		}
		if got := logged.lines(t); len(got) != 0 {
			t.Errorf("an accepted stream wrote an http request line: %v", got)
		}
	})

	t.Run("session signed out", func(t *testing.T) {
		f := f.in(t)
		logged := &requestLines{}
		f.srv.requestLogger = logged.logger()
		stream := openHTTPStream(t, f.server.URL, call{cookie: f.agent.cookie})
		open := waitForStreamOpenLine(t, logged)
		r := f.do(call{method: http.MethodPost, path: "/auth/logout", cookie: f.agent.cookie})
		if r.status != http.StatusNoContent {
			t.Fatalf("logout: status %d, want 204: %s", r.status, r.body)
		}
		stream.waitClosed(t)
		openLine, closeLine := waitForStreamOpenAndClose(t, logged)
		checkStreamClosedLine(t, openLine, closeLine, string(SubjectUser), f.agent.userID.String(), nil, false, "CREDENTIAL_ENDED")
		if closeLine["requestId"] != open["requestId"] {
			t.Errorf("close requestId = %v, want open's %v", closeLine["requestId"], open["requestId"])
		}
		assertNoAcceptedStreamRequestLine(t, logged, open["requestId"])
		waitForSubscribers(t, hub, 0)
	})

	t.Run("role loses the scope", func(t *testing.T) {
		f := f.in(t)
		cookie, sup := f.accountAndSession("sumi", auth.RoleSupervisor, 1200)
		logged := &requestLines{}
		f.srv.requestLogger = logged.logger()
		stream := openHTTPStream(t, f.server.URL, call{cookie: cookie})
		open := waitForStreamOpenLine(t, logged)
		r := f.do(call{
			method: http.MethodPut, path: "/users/" + sup.UserID.String(), cookie: admin,
			body: map[string]any{
				"username": sup.Username, "displayName": sup.DisplayName,
				"role": string(auth.RoleAgent), "status": "ACTIVE",
			},
		})
		if r.status != http.StatusOK {
			t.Fatalf("demote supervisor: status %d, want 200: %s", r.status, r.body)
		}
		stream.waitClosed(t)
		openLine, closeLine := waitForStreamOpenAndClose(t, logged)
		checkStreamClosedLine(t, openLine, closeLine, string(SubjectUser), sup.UserID.String(), nil, false, "CREDENTIAL_ENDED")
		if closeLine["requestId"] != open["requestId"] {
			t.Errorf("close requestId = %v, want open's %v", closeLine["requestId"], open["requestId"])
		}
		assertNoAcceptedStreamRequestLine(t, logged, open["requestId"])
		waitForSubscribers(t, hub, 0)
	})

	t.Run("key disabled", func(t *testing.T) {
		f := f.in(t)
		keyID, secret := f.issueKey(admin, api.ScopeCallsReadOwn)
		logged := &requestLines{}
		f.srv.requestLogger = logged.logger()
		stream := openHTTPStream(t, f.server.URL, call{bearer: secret})
		open := waitForStreamOpenLine(t, logged)
		checkStreamOpenedLine(t, open, string(SubjectKey), keyID, nil, false)
		r := f.do(call{method: http.MethodPost, path: "/api-keys/" + keyID + "/revoke", cookie: admin})
		if r.status != http.StatusOK {
			t.Fatalf("revoke key: status %d, want 200: %s", r.status, r.body)
		}
		stream.waitClosed(t)
		openLine, closeLine := waitForStreamOpenAndClose(t, logged)
		checkStreamClosedLine(t, openLine, closeLine, string(SubjectKey), keyID, nil, false, "CREDENTIAL_ENDED")
		if closeLine["requestId"] != open["requestId"] {
			t.Errorf("close requestId = %v, want open's %v", closeLine["requestId"], open["requestId"])
		}
		assertNoAcceptedStreamRequestLine(t, logged, open["requestId"])
		waitForSubscribers(t, hub, 0)
	})

	t.Run("session expires", func(t *testing.T) {
		f := f.in(t)
		f.srv.streamHeartbeat = 50 * time.Millisecond
		logged := &requestLines{}
		f.srv.requestLogger = logged.logger()
		stream := openHTTPStream(t, f.server.URL, call{cookie: f.other.cookie})
		open := waitForStreamOpenLine(t, logged)
		hash := sha256.Sum256([]byte(f.other.cookie))
		if _, err := f.st.Pool.Exec(context.Background(),
			`UPDATE sessions SET expires_at = now() - interval '1 second' WHERE token_hash = $1`,
			hash[:]); err != nil {
			t.Fatalf("expire session: %v", err)
		}
		logged.waitForStreamLines(t, 2)
		stream.waitClosed(t)
		openLine, closeLine := waitForStreamOpenAndClose(t, logged)
		checkStreamClosedLine(t, openLine, closeLine, string(SubjectUser), f.other.userID.String(), nil, false, "CREDENTIAL_ENDED")
		if closeLine["requestId"] != open["requestId"] {
			t.Errorf("close requestId = %v, want open's %v", closeLine["requestId"], open["requestId"])
		}
		if got := logged.lines(t); len(got) != 0 {
			t.Errorf("an accepted stream wrote an http request line: %v", got)
		}
		waitForSubscribers(t, hub, 0)
	})

	t.Run("session revoked while client disconnects", func(t *testing.T) {
		f := f.in(t)
		cookie, _ := f.accountAndSession("raced", auth.RoleSupervisor, 1300)
		logged := &requestLines{}
		f.srv.requestLogger = logged.logger()
		stream := openHTTPStream(t, f.server.URL, call{cookie: cookie})
		open := waitForStreamOpenLine(t, logged)

		done := make(chan reply, 1)
		go func() {
			done <- f.do(call{method: http.MethodPost, path: "/auth/logout", cookie: cookie})
		}()
		stream.cancel()
		stream.waitClosed(t)
		res := <-done
		if res.status != http.StatusNoContent {
			t.Errorf("logout: status %d, want 204: %s", res.status, res.body)
		}

		lines := logged.waitForStreamLines(t, 2)
		if len(lines) != 2 {
			t.Fatalf("%d stream lines, want exactly one open and one close:\n%s", len(lines), logged.raw())
		}
		openLine, closeLine := waitForStreamOpenAndClose(t, logged)
		if closeLine["requestId"] != open["requestId"] {
			t.Errorf("close requestId = %v, want open's %v", closeLine["requestId"], open["requestId"])
		}
		if closeLine["reason"] != "CLIENT_GONE" && closeLine["reason"] != "CREDENTIAL_ENDED" {
			t.Errorf("close reason = %v, want CLIENT_GONE or CREDENTIAL_ENDED", closeLine["reason"])
		}
		if openLine["msg"] != "event stream opened" || closeLine["msg"] != "event stream closed" {
			t.Errorf("stream lines = %v", lines)
		}
		assertNoAcceptedStreamRequestLine(t, logged, open["requestId"])
		waitForSubscribers(t, hub, 0)
	})

	t.Run("shutdown signal", func(t *testing.T) {
		f := f.in(t)
		logged := &requestLines{}
		f.srv.requestLogger = logged.logger()
		stream := openHTTPStream(t, f.server.URL, call{cookie: admin})
		open := waitForStreamOpenLine(t, logged)
		checkStreamOpenedLine(t, open, string(SubjectUser), open["subjectId"].(string), nil, false)
		f.srv.ShutdownStreams()
		f.srv.ShutdownStreams()
		stream.waitClosed(t)
		openLine, closeLine := waitForStreamOpenAndClose(t, logged)
		checkStreamClosedLine(t, openLine, closeLine, string(SubjectUser), open["subjectId"].(string), nil, false, "SERVER_SHUTDOWN")
		if closeLine["requestId"] != open["requestId"] {
			t.Errorf("close requestId = %v, want open's %v", closeLine["requestId"], open["requestId"])
		}
		if got := logged.lines(t); len(got) != 0 {
			t.Errorf("an accepted stream wrote an http request line: %v", got)
		}
		waitForSubscribers(t, hub, 0)
	})
}
