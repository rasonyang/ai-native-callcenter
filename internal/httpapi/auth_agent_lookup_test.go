// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
)

// #1126: a lookup of the agent behind a credential that fails says nothing
// about whether there is one. Everything here goes through the real router,
// service and database.

func TestAFailedAgentLookupIsNotAnAccountWithoutAnAgent(t *testing.T) {
	f, _, _ := newFlakyFixture(t)
	supervisor, supervisorAccount := f.accountAndSession("lookup-supervisor", auth.RoleSupervisor, 1200)
	admin := f.seedAdmin()
	_, secret := f.issueKey(admin, "calls:control")
	acting := call{bearer: secret, actAs: f.agent.agentID.String()}
	// A callback is claimed by the person behind the agent.
	claim := "/callbacks/" + uuid.Must(uuid.NewV7()).String() + "/claim"

	requests := []struct {
		name string
		call call
	}{
		{"an agent's GET /auth/me", call{cookie: f.agent.cookie}.get("/auth/me")},
		{"a supervisor's GET /auth/me", call{cookie: supervisor}.get("/auth/me")},
		{"an administrator's GET /auth/me", call{cookie: admin}.get("/auth/me")},
		{"GET /agent/presence", call{cookie: f.agent.cookie}.get("/agent/presence")},
		{"POST /agent/ready", call{cookie: f.agent.cookie}.post("/agent/ready", nil)},
		{"GET /cdrs/mine", call{cookie: f.agent.cookie}.get("/cdrs/mine")},
		{"POST /auth/logout", call{cookie: f.agent.cookie}.post("/auth/logout", nil)},
		{"a key acting for an agent", acting.post(claim, nil)},
	}
	f.exec(`ALTER TABLE agents RENAME TO agents_away`)
	for _, tc := range requests {
		t.Run(tc.name, func(t *testing.T) {
			f := f.in(t)
			logs := captureLogs(t)
			got := f.do(tc.call)
			expectStorageDown(t, tc.name+" without the agents", got.status, got.body)
			if n := strings.Count(logs.String(), "level=ERROR"); n != 1 {
				t.Errorf("logged %d errors, want 1:\n%s", n, logs)
			}
		})
	}
	// A key that names no agent is not looked up.
	if got := f.do(call{bearer: secret}.get("/auth/me")); got.status != http.StatusOK {
		t.Errorf("a key acting for nobody = %d %.200s, want 200", got.status, got.body)
	}
	f.exec(`ALTER TABLE agents_away RENAME TO agents`)

	// The same credentials afterwards: nothing was ended by the failure.
	for _, tc := range []struct {
		name string
		call call
		want uuid.UUID
	}{
		{"the agent", call{cookie: f.agent.cookie}, f.agent.agentID},
		{"the supervisor", call{cookie: supervisor}, *supervisorAccount.AgentID},
		{"the administrator", call{cookie: admin}, uuid.Nil},
		{"the key", acting, f.agent.agentID},
	} {
		me, _ := f.fetchMe(tc.call)
		got := uuid.Nil
		if me.AgentID != nil {
			got = *me.AgentID
		}
		if got != tc.want {
			t.Errorf("GET /auth/me of %s afterwards: agentId = %s, want %s", tc.name, got, tc.want)
		}
	}
	// Having no agent is still an answer, for an account and for a key.
	if got := f.do(call{cookie: admin}.get("/agent/presence")); got.status != http.StatusForbidden ||
		got.code != string(CodeAgentRequired) {
		t.Errorf("an administrator's GET /agent/presence = %d %s, want 403 AGENT_REQUIRED", got.status, got.code)
	}
	if got := f.do(acting.post(claim, nil)); got.status != http.StatusConflict {
		t.Errorf("a key claiming an unknown callback = %d %.200s, want 409", got.status, got.body)
	}
	stranger := call{bearer: secret, actAs: uuid.Must(uuid.NewV7()).String()}
	if got := f.do(stranger.post(claim, nil)); got.status != http.StatusForbidden || got.code != string(CodeAgentRequired) {
		t.Errorf("a key acting for an unknown agent = %d %s, want 403 AGENT_REQUIRED", got.status, got.code)
	}
}

// The stream that met the failure is refused, so the client's next one has the
// agent's own events. It used to be opened without them and to stay so.
func TestAnEventStreamIsNotOpenedWithoutItsAgent(t *testing.T) {
	f, _, _ := newFlakyFixture(t)
	as := call{cookie: f.agent.cookie}
	if got := f.do(as.post("/agent/login", nil)); got.status != http.StatusOK {
		t.Fatalf("POST /agent/login = %d %.200s", got.status, got.body)
	}

	f.exec(`ALTER TABLE agents RENAME TO agents_away`)
	client := http.Client{Timeout: 5 * time.Second}
	req, err := http.NewRequest(http.MethodGet, f.server.URL+"/api/v1/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(&http.Cookie{Name: "aicc_session", Value: as.cookie})
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	f.exec(`ALTER TABLE agents_away RENAME TO agents`)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("GET /events without the agents = %d, want 503", resp.StatusCode)
	}

	stream := openHTTPStream(t, f.server.URL, as)
	if got := f.do(as.post("/agent/ready", nil)); got.status != http.StatusOK {
		t.Fatalf("POST /agent/ready = %d %.200s", got.status, got.body)
	}
	stream.waitLine(t, string(events.TypeAgentReady))
}

// A supervisor's account can be given its agent identity while their stream is
// open. The heartbeat's recheck looks it up again and ends the stream.
func TestAStreamIsRecheckedAgainstANewAgentIdentity(t *testing.T) {
	w := newFloor(t)
	w.srv.streamHeartbeat = 50 * time.Millisecond
	s1 := w.person("S1")
	w.exec(`UPDATE agents SET user_id = (SELECT id FROM users WHERE role = 'ADMIN' LIMIT 1) WHERE id = $1`, s1.agentID)
	stream := openHTTPStream(t, w.server.URL, call{cookie: s1.cookie})
	for range 3 {
		stream.waitLine(t, ":")
	}
	w.exec(`UPDATE agents SET user_id = $1 WHERE id = $2`, s1.userID, s1.agentID)
	stream.waitClosed(t)
}
