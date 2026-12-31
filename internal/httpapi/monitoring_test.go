// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/esl"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
)

// What a supervisor monitors, over the API and the stream (#1189, #912). The
// routes, the registry and the coordinator are the real ones; the switch's
// words are the test's. Needs AICC_TEST_DATABASE_URL.

const pathMonitoring = "/agent/monitoring"

func (c call) delete(path string) call {
	c.method, c.path = http.MethodDelete, path
	return c
}

// monitors starts a mode and returns the leg the switch was asked to raise.
func (w *floor) monitors(as call, on, person, mode string) (legID string) {
	w.t.Helper()
	w.sw.drain()
	got := w.do(as.post("/calls/"+w.ids[on].String()+"/monitor",
		map[string]any{"agentId": w.person(person).agentID, "mode": mode}))
	if got.status != http.StatusAccepted {
		w.t.Fatalf("monitor: %d (%s): %s", got.status, got.code, got.body)
	}
	for _, sent := range w.sw.drain() {
		if _, rest, ok := strings.Cut(sent, "origination_uuid="); ok {
			legID, _, _ = strings.Cut(rest, ",")
		}
	}
	if legID == "" {
		w.t.Fatal("no originate was sent")
	}
	return legID
}

// legSays is the result of a monitoring leg's originate.
func (w *floor) legSays(legID, result string) {
	w.t.Helper()
	ev, ok := telephony.Normalize(esl.NewEvent(map[string]string{
		"Event-Name": "BACKGROUND_JOB", "Job-UUID": uuid.NewString(), "Job-Command": "originate",
		"Job-Command-Arg": "{origination_uuid=" + legID + ",aicc_observer=X}user/1 &eavesdrop(x)"}, result+"\n"))
	if !ok {
		w.t.Fatal("the job result was not normalised")
	}
	w.coord.HandleJob(context.Background(), ev)
}

func (w *floor) monitoring(as call) *api.Monitoring {
	w.t.Helper()
	got := w.do(as.get(pathMonitoring))
	switch got.status {
	case http.StatusNoContent:
		return nil
	case http.StatusOK:
	default:
		w.t.Fatalf("GET %s = %d (%s): %s", pathMonitoring, got.status, got.code, got.body)
	}
	var out api.Monitoring
	if err := json.Unmarshal(got.body, &out); err != nil {
		w.t.Fatal(err)
	}
	return &out
}

func (w *floor) wantMonitoring(as call, want string) {
	w.t.Helper()
	got := "nothing"
	if m := w.monitoring(as); m != nil {
		got = fmt.Sprintf("%s %s", m.State, m.Mode)
		if m.Cause != nil {
			got += " " + *m.Cause
		}
	}
	if got != want {
		w.t.Errorf("GET %s says %q, want %q", pathMonitoring, got, want)
	}
}

// A session and a key that acts for the supervisor start, read and leave alike,
// and see a failure alike.
func TestASupervisorReadsAndLeavesWhatTheyMonitor(t *testing.T) {
	w := newFloor(t)
	w.callsBegin()
	s1 := w.person("S1")
	_, key := w.issueKey(w.admin, "calls:monitor", "calls:read:queue")
	for name, as := range map[string]call{
		"a session": {cookie: s1.cookie}, "a key": {bearer: key, actAs: s1.agentID.String()},
	} {
		t.Run(name, func(t *testing.T) {
			w := w.in(t)
			w.wantMonitoring(as, "nothing")
			leg := w.monitors(as, callQ1, "A1", "BARGE")
			w.wantMonitoring(as, "CONNECTING BARGE")
			w.legSays(leg, "+OK")
			w.wantMonitoring(as, "UP BARGE")
			m := w.monitoring(as)
			if m.CallID != w.ids[callQ1] || m.AgentID != w.person("A1").agentID ||
				m.AgentExtensionNumber != w.person("A1").phone || m.EnteredAt.IsZero() {
				t.Errorf("monitoring %+v, want A1 on %s", m, w.ids[callQ1])
			}
			w.sw.drain()
			for range 2 { // leaving twice is no error
				if got := w.do(as.delete(pathMonitoring)); got.status != http.StatusNoContent {
					t.Errorf("DELETE %s = %d (%s)", pathMonitoring, got.status, got.code)
				}
			}
			// Reading the state has the switch asked for the leg in the background.
			sent := slices.DeleteFunc(w.sw.drain(), func(cmd string) bool { return strings.HasPrefix(cmd, "uuid_exists ") })
			if want := []string{"uuid_kill " + leg + " NORMAL_CLEARING"}; !slices.Equal(sent, want) {
				t.Errorf("sent %q, want %q: the supervisor's own leg, once", sent, want)
			}
			w.wantMonitoring(as, "nothing")

			w.legSays(w.monitors(as, callQ1, "A1", "LISTEN"), "-ERR CALL_REJECTED")
			w.wantMonitoring(as, "FAILED LISTEN CALL_REJECTED")
			w.monitors(as, callQ1, "A1", "LISTEN")
			w.do(as.delete(pathMonitoring))
		})
	}
}

// Two supervisors who staff one queue cover each other, so what S1 monitors
// must be kept from S3 by more than the rule for an agent's events.
func TestWhatASupervisorMonitorsIsTheirsAlone(t *testing.T) {
	w := newFloor(t)
	w.callsBegin()
	s1, s3 := call{cookie: w.person("S1").cookie}, call{cookie: w.person("S3").cookie}
	_, allKey := w.issueKey(w.admin, "calls:read:own", "calls:read:all")
	streams := map[string]*httpStream{
		"S1": w.listen(s1), "the administrator": w.listen(call{cookie: w.admin}),
		"a key that sees every call": w.listen(call{bearer: allKey}),
		"A1":                         w.listen(call{cookie: w.person("A1").cookie}),
		"S3, of the same queue":      w.listen(s3),
		"S2, of another queue":       w.listen(call{cookie: w.person("S2").cookie}),
	}
	// The live calls, in one order: the registry lists them in none.
	calls := func() string {
		var list struct{ Items []map[string]any }
		if err := json.Unmarshal(w.do(call{cookie: w.admin}.get("/calls")).body, &list); err != nil {
			t.Fatal(err)
		}
		slices.SortFunc(list.Items, func(a, b map[string]any) int {
			return strings.Compare(a["callId"].(string), b["callId"].(string))
		})
		out, err := json.Marshal(list.Items)
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	before := calls()
	since := w.pub.sent[len(w.pub.sent)-1].Seq + 1

	theirs := w.monitors(s3, callQ1, "A1", "LISTEN")
	w.legSays(theirs, "+OK")
	w.do(s3.delete(pathMonitoring))
	mark := len(w.pub.sent)
	leg := w.monitors(s1, callQ1, "A1", "BARGE")
	w.legSays(leg, "+OK")
	w.monitors(s3, callQ1, "A1", "LISTEN")
	if got := w.do(s1.delete(pathMonitoring)); got.status != http.StatusNoContent {
		t.Fatalf("leave: %d (%s)", got.status, got.code)
	}
	w.wantMonitoring(s1, "nothing")
	w.wantMonitoring(s3, "CONNECTING LISTEN")
	if after := calls(); len(before) < 1000 || after != before {
		t.Errorf("GET /calls changed with somebody monitoring\n%s\n%s", before, after)
	}

	published := w.pub.sent[mark:]
	of := func(supervisor string) (out []int64) {
		for _, ev := range published {
			if ev.Type == events.TypeAgentMonitoringChanged && *ev.AgentID == w.person(supervisor).agentID {
				out = append(out, ev.Seq)
			}
		}
		return out
	}
	if n := len(of("S1")); n != 3 {
		t.Fatalf("%d events of S1's monitoring, want connecting, up and gone", n)
	}
	seqs := func(evs []told, from int64) (out []int64) {
		for _, ev := range evs {
			if ev.Type == events.TypeAgentMonitoringChanged && ev.Seq >= from {
				out = append(out, ev.Seq)
			}
		}
		return out
	}
	everybodys := append(of("S1"), of("S3")...)
	slices.Sort(everybodys)
	from := published[0].Seq
	want := map[string][]int64{
		"S1": of("S1"), "S3, of the same queue": of("S3"),
		"the administrator": everybodys, "a key that sees every call": everybodys,
		"A1": nil, "S2, of another queue": nil,
	}
	for name, s := range streams {
		if got := seqs(w.heard(s), from); !slices.Equal(got, want[name]) {
			t.Errorf("%s was sent %v, want %v", name, got, want[name])
		}
	}
	// A client that resumes is told no more than it was.
	if got := seqs(w.heard(w.follow(w.resume(s1, since))), from); !slices.Equal(got, of("S1")) {
		t.Errorf("S1 was replayed %v, want %v", got, of("S1"))
	}
	if got := seqs(w.heard(w.follow(w.resume(call{cookie: w.person("A1").cookie}, since))), 0); len(got) != 0 {
		t.Errorf("A1 was replayed %v", got)
	}
}

func TestWhoMayReadAndLeaveMonitoring(t *testing.T) {
	w := newFloor(t)
	_, noScope := w.issueKey(w.admin, "calls:read:own", "calls:read:queue", "agent:read", "agent:act")
	_, monitor := w.issueKey(w.admin, "calls:monitor")
	s1 := w.person("S1")
	for _, tc := range []struct {
		name string
		as   call
		want int
		code ErrorCode
	}{
		{"an agent", call{cookie: w.person("A1").cookie}, http.StatusForbidden, CodeInsufficientScope},
		{"a key without calls:monitor", call{bearer: noScope, actAs: s1.agentID.String()}, http.StatusForbidden, CodeInsufficientScope},
		{"a key that acts for nobody", call{bearer: monitor}, http.StatusForbidden, CodeAgentRequired},
		{"a supervisor with no agent, so with no phone", call{cookie: w.person("S5").cookie}, http.StatusForbidden, CodeAgentRequired},
		{"a supervisor signed in at no phone", call{cookie: w.person("S4").cookie}, http.StatusNoContent, ""},
		{"nobody", call{}, http.StatusUnauthorized, CodeSessionExpired},
	} {
		for _, c := range []call{tc.as.get(pathMonitoring), tc.as.delete(pathMonitoring)} {
			if got := w.do(c); got.status != tc.want || got.code != string(tc.code) {
				t.Errorf("%s: %s %s = %d (%s), want %d (%s)", tc.name, c.method, c.path, got.status, got.code, tc.want, tc.code)
			}
		}
	}
}

// Signing out takes the state with the leg (#203 ended the leg).
func TestSigningOutEndsWhatASupervisorMonitors(t *testing.T) {
	w := newFloor(t)
	w.callsBegin()
	s1 := w.person("S1")
	leg := w.monitors(call{cookie: s1.cookie}, callQ1, "A1", "LISTEN")
	w.legSays(leg, "+OK")
	w.sw.drain()
	if got := w.do(call{cookie: s1.cookie}.post("/auth/logout", nil)); got.status/100 != 2 {
		t.Fatalf("logout: %d (%s)", got.status, got.code)
	}
	// The kill is sent beside the sign-out.
	waitUntil(t, "the leg is ended", func() bool {
		return slices.Contains(w.sw.drain(), "uuid_kill "+leg+" NORMAL_CLEARING")
	})
	if m, ok := w.coord.Monitoring(s1.agentID); ok {
		t.Errorf("signed out and still shown %+v", m)
	}
}

// leavingCalls answers a leave as the switch did.
type leavingCalls struct {
	stubCalls
	err error
}

func (c leavingCalls) LeaveMonitoring(context.Context, uuid.UUID) error { return c.err }

func TestALeaveTheSwitchDidNotTakeSaysSo(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
		want int
		code ErrorCode
	}{
		{"ended", nil, http.StatusNoContent, ""},
		{"not confirmed", fmt.Errorf("%w: uuid_kill", esl.ErrTimeout), http.StatusAccepted, ""},
		{"the link is down", fmt.Errorf("%w: uuid_kill", esl.ErrDown), http.StatusServiceUnavailable, CodeSwitchDown},
		{"refused", errors.New("-ERR"), http.StatusInternalServerError, CodeInternal},
	} {
		srv := &Server{calls: leavingCalls{err: tc.err}}
		r := httptest.NewRequest(http.MethodDelete, "/api/v1"+pathMonitoring, nil)
		w := httptest.NewRecorder()
		srv.EndMonitoring(w, r.WithContext(contextWithIdentity(r.Context(), auth.Identity{Role: auth.RoleSupervisor}, uuid.New())))
		if w.Code != tc.want || !strings.Contains(w.Body.String(), string(tc.code)) {
			t.Errorf("%s: %d %s, want %d %s", tc.name, w.Code, w.Body, tc.want, tc.code)
		}
	}
}
