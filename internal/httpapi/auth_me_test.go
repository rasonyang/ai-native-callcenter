// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// #920: GET /auth/me tells any credential who it is, what it may do, which
// agent it acts as and which queues that agent staffs. Everything here goes
// through the real router, middleware and database.

func (f *fixture) accountAndSession(username string, role auth.Role, poolLow int) (string, store.Account) {
	f.t.Helper()
	hash, err := auth.HashPassword(seedPassword)
	if err != nil {
		f.t.Fatalf("hash password: %v", err)
	}
	in := store.NewAccount{
		Username: username, PasswordHash: hash, DisplayName: username, Role: string(role),
	}
	if role == auth.RoleAgent || role == auth.RoleSupervisor {
		in.CallcenterName = "agent-" + username
		in.SIPPassword = "sip-" + username
		in.ExtensionLow = poolLow
		in.ExtensionHigh = poolLow + 9
	}
	acct, err := f.st.Accounts().Provision(context.Background(), in)
	if err != nil {
		f.t.Fatalf("provision %s (%s): %v", username, role, err)
	}
	return f.signIn(username), acct
}

func (f *fixture) fetchMe(c call) (api.MeResponse, map[string]json.RawMessage) {
	f.t.Helper()
	c.method, c.path = http.MethodGet, "/auth/me"
	got := f.do(c)
	if got.status != http.StatusOK {
		f.t.Fatalf("GET /auth/me: status %d (%s): %.300s", got.status, got.code, got.body)
	}
	var me api.MeResponse
	if err := json.Unmarshal(got.body, &me); err != nil {
		f.t.Fatalf("decode /auth/me: %v: %.300s", err, got.body)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(got.body, &raw); err != nil {
		f.t.Fatalf("decode /auth/me raw: %v: %.300s", err, got.body)
	}
	return me, raw
}

func TestGetMeAnswersEachSessionRoleItsScopesAndBoundAgent(t *testing.T) {
	f := newFixture(t)
	supervisorCookie, supervisor := f.accountAndSession("me-supervisor", auth.RoleSupervisor, 1200)
	if supervisor.AgentID == nil {
		t.Fatal("supervisor was provisioned without an agent identity")
	}
	adminCookie, admin := f.accountAndSession("me-admin", auth.RoleAdmin, 0)
	if admin.AgentID != nil {
		t.Fatalf("administrator was provisioned with agent identity %s", *admin.AgentID)
	}

	sessions := []struct {
		role, username, cookie string
		userID                 uuid.UUID
		agentID                uuid.UUID
	}{
		{"AGENT", "mina", f.agent.cookie, f.agent.userID, f.agent.agentID},
		{"SUPERVISOR", "me-supervisor", supervisorCookie, supervisor.UserID, *supervisor.AgentID},
		{"ADMIN", "me-admin", adminCookie, admin.UserID, uuid.Nil},
	}
	for _, tc := range sessions {
		t.Run(tc.role, func(t *testing.T) {
			f := f.in(t)
			me, raw := f.fetchMe(call{cookie: tc.cookie})

			if me.Subject.Kind != api.AuthSubjectKindUSER {
				t.Errorf("subject.kind = %q, want USER", me.Subject.Kind)
			}
			if me.Subject.ID != tc.userID {
				t.Errorf("subject.id = %s, want %s", me.Subject.ID, tc.userID)
			}
			if me.Subject.Name != tc.username {
				t.Errorf("subject.name = %q, want %q", me.Subject.Name, tc.username)
			}
			if want := grantedScopes(auth.Role(tc.role)); !slices.Equal(me.Scopes, want) {
				t.Errorf("scopes = %v, want %v", me.Scopes, want)
			}
			if me.User == nil {
				t.Fatal("user = null for a session, want the signed-in account")
			}
			if me.User.UserID != tc.userID || me.User.Username != tc.username || me.User.Role != api.Role(tc.role) {
				t.Errorf("user = %+v, want %s/%s/%s", *me.User, tc.userID, tc.username, tc.role)
			}
			if tc.agentID == uuid.Nil {
				if me.AgentID != nil {
					t.Errorf("agentId = %s, want null for %s", *me.AgentID, tc.role)
				}
			} else if me.AgentID == nil || *me.AgentID != tc.agentID {
				t.Errorf("agentId = %v, want %s", me.AgentID, tc.agentID)
			}
			if string(raw["queueIds"]) != "[]" {
				t.Errorf("queueIds = %s, want [] for an agent staffing no queue", raw["queueIds"])
			}
		})
	}
}

func TestGetMeAnswersAnAPIKeyItsOwnIdentityScopesAndNullUser(t *testing.T) {
	f := newFixture(t)
	admin := f.seedAdmin()
	keyID, secret := f.issueKey(admin, "history:read:all", "calls:read:own")

	me, raw := f.fetchMe(call{bearer: secret})
	if me.Subject.Kind != api.AuthSubjectKindAPIKEY {
		t.Errorf("subject.kind = %q, want API_KEY", me.Subject.Kind)
	}
	if me.Subject.ID != uuid.MustParse(keyID) {
		t.Errorf("subject.id = %s, want the key id %s", me.Subject.ID, keyID)
	}
	if me.Subject.Name != "test" {
		t.Errorf("subject.name = %q, want the key name", me.Subject.Name)
	}
	if want := []string{"calls:read:own", "history:read:all"}; !slices.Equal(me.Scopes, want) {
		t.Errorf("scopes = %v, want %v", me.Scopes, want)
	}
	if me.User != nil || string(raw["user"]) != "null" {
		t.Errorf("user = %s (%#v), want null", raw["user"], me.User)
	}
	if me.AgentID != nil || string(raw["agentId"]) != "null" {
		t.Errorf("agentId = %s, want null without X-AICC-Agent-ID", raw["agentId"])
	}
	if len(me.QueueIDs) != 0 || string(raw["queueIds"]) != "[]" {
		t.Errorf("queueIds = %s, want []", raw["queueIds"])
	}
}

func TestGetMeGivesAnAPIKeyTheAgentNamedInTheActAsHeader(t *testing.T) {
	f := newFixture(t)
	admin := f.seedAdmin()
	_, secret := f.issueKey(admin, "calls:read:own")

	me, raw := f.fetchMe(call{bearer: secret, actAs: f.other.agentID.String()})
	if me.AgentID == nil || *me.AgentID != f.other.agentID {
		t.Errorf("agentId = %v, want %s from X-AICC-Agent-ID", me.AgentID, f.other.agentID)
	}
	if me.Subject.Kind != api.AuthSubjectKindAPIKEY {
		t.Errorf("subject.kind = %q, want API_KEY", me.Subject.Kind)
	}
	if string(raw["user"]) != "null" {
		t.Errorf("user = %s, want null for an API key", raw["user"])
	}
	if len(me.QueueIDs) != 0 || string(raw["queueIds"]) != "[]" {
		t.Errorf("queueIds = %s, want [] for an agent staffing no queue", raw["queueIds"])
	}
}

func TestGetMeRefusesTheActAsHeaderFromASessionAndAMalformedOneFromAKey(t *testing.T) {
	f := newFixture(t)
	admin := f.seedAdmin()
	_, secret := f.issueKey(admin, "calls:read:own")

	session := f.do(call{
		method: http.MethodGet, path: "/auth/me",
		cookie: f.agent.cookie, actAs: f.other.agentID.String(),
	})
	if session.status != http.StatusForbidden || session.code != string(CodeAgentImpersonationNotAllowed) {
		t.Errorf("session with X-AICC-Agent-ID = %d (%s), want 403 %s",
			session.status, session.code, CodeAgentImpersonationNotAllowed)
	}

	key := f.do(call{
		method: http.MethodGet, path: "/auth/me",
		bearer: secret, actAs: "not-a-uuid",
	})
	if key.status != http.StatusBadRequest || key.code != string(CodeValidationFailed) {
		t.Errorf("key with malformed X-AICC-Agent-ID = %d (%s), want 400 %s",
			key.status, key.code, CodeValidationFailed)
	}
}

func TestGetMeListsTheQueuesAnAgentStaffsLikeWaitingCalls(t *testing.T) {
	f := newFixtureWithStore(t, func(st *store.Store, d *Deps) {
		d.Catalog = catalog.NewService(st.Catalog(), nil, st.Catalog())
		d.Calls = stubCalls{}
	})
	queues := []struct {
		id        uuid.UUID
		name, ext string
	}{
		{uuid.Must(uuid.NewV7()), "support", "7001"},
		{uuid.Must(uuid.NewV7()), "billing", "7002"},
		{uuid.Must(uuid.NewV7()), "sales", "7003"},
	}
	for _, q := range queues {
		f.exec(`INSERT INTO queues (id, name, ext_number) VALUES ($1, $2, $3)`, q.id, q.name, q.ext)
	}
	for _, staffed := range []struct {
		queue uuid.UUID
		agent uuid.UUID
	}{
		{queues[0].id, f.agent.agentID},
		{queues[1].id, f.agent.agentID},
		{queues[2].id, f.other.agentID},
	} {
		f.exec(`INSERT INTO queue_agents (queue_id, agent_id, level, position) VALUES ($1, $2, 1, 1)`,
			staffed.queue, staffed.agent)
	}

	waiting := f.do(call{method: http.MethodGet, path: "/calls/waiting", cookie: f.agent.cookie})
	if waiting.status != http.StatusOK {
		t.Fatalf("GET /calls/waiting: status %d (%s): %.300s", waiting.status, waiting.code, waiting.body)
	}
	var list api.WaitingCallList
	if err := json.Unmarshal(waiting.body, &list); err != nil {
		t.Fatalf("decode waiting list: %v: %.300s", err, waiting.body)
	}
	want := make([]uuid.UUID, 0, len(list.Queues))
	for _, q := range list.Queues {
		want = append(want, q.QueueID)
	}
	if len(want) != 2 {
		t.Fatalf("GET /calls/waiting lists %d queues (%v), want the 2 the agent staffs", len(want), want)
	}

	me, _ := f.fetchMe(call{cookie: f.agent.cookie})
	if !slices.Equal(me.QueueIDs, want) {
		t.Errorf("GET /auth/me queueIds = %v, want the queues GET /calls/waiting lists: %v", me.QueueIDs, want)
	}

	admin := f.seedAdmin()
	_, secret := f.issueKey(admin, "calls:read:own")
	keyMe, _ := f.fetchMe(call{bearer: secret, actAs: f.agent.agentID.String()})
	if !slices.Equal(keyMe.QueueIDs, want) {
		t.Errorf("API key acting as the agent: queueIds = %v, want %v", keyMe.QueueIDs, want)
	}
}

type unreadableQueuesDirectory struct{ dbDirectory }

func (unreadableQueuesDirectory) QueuesForAgent(*http.Request, uuid.UUID) ([]uuid.UUID, error) {
	return nil, errors.New("queue lookup failed")
}

func TestGetMeAnswersStorageDownWhenTheQueuesCannotBeRead(t *testing.T) {
	f := newFixtureWithStore(t, func(st *store.Store, d *Deps) {
		d.AgentDir = unreadableQueuesDirectory{dbDirectory{st}}
	})
	got := f.do(call{method: http.MethodGet, path: "/auth/me", cookie: f.agent.cookie})
	if got.status != http.StatusInternalServerError || got.code != string(CodeStorageDown) {
		t.Errorf("GET /auth/me with unreadable queues = %d (%s), want 500 %s",
			got.status, got.code, CodeStorageDown)
	}
}

func TestLoginResponseJSONIsUnchanged(t *testing.T) {
	f := newFixture(t)
	got := f.do(call{
		method: http.MethodPost, path: "/auth/login",
		body: map[string]string{"username": "mina", "password": seedPassword},
	})
	if got.status != http.StatusOK {
		t.Fatalf("POST /auth/login: status %d (%s): %.300s", got.status, got.code, got.body)
	}
	var answered any
	if err := json.Unmarshal(got.body, &answered); err != nil {
		t.Fatalf("decode /auth/login: %v: %.300s", err, got.body)
	}
	wantJSON := fmt.Sprintf(
		`{"user":{"userId":%q,"username":"mina","displayName":"mina","role":"AGENT","locale":"en"},`+
			`"isDeviceRegistered":false,"deviceAccount":null}`,
		f.agent.userID)
	var want any
	if err := json.Unmarshal([]byte(wantJSON), &want); err != nil {
		t.Fatalf("decode expected /auth/login: %v", err)
	}
	if !reflect.DeepEqual(answered, want) {
		t.Errorf("POST /auth/login JSON changed:\n got: %s\nwant: %s", got.body, wantJSON)
	}
}
