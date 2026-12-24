// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"net/http"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/agents"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// deleteAgentSwitch is the switch state an agent delete needs to see and
// change: the agents and tiers it holds.
type deleteAgentSwitch struct {
	noSwitch
	mu     sync.Mutex
	agents map[string]struct{}
	tiers  map[string][]string
}

func newDeleteAgentSwitch() *deleteAgentSwitch {
	return &deleteAgentSwitch{
		agents: map[string]struct{}{},
		tiers:  map[string][]string{},
	}
}

func (s *deleteAgentSwitch) IsUp() bool { return true }

func (s *deleteAgentSwitch) CallcenterAgents() ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.agents))
	for name := range s.agents {
		out = append(out, name)
	}
	return out, nil
}

func (s *deleteAgentSwitch) CallcenterTiers() (map[string][]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string][]string, len(s.tiers))
	for name, queues := range s.tiers {
		out[name] = append([]string(nil), queues...)
	}
	return out, nil
}

func (s *deleteAgentSwitch) DeleteCallcenterTier(queue, agent string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.tiers[agent][:0]
	for _, q := range s.tiers[agent] {
		if q != queue {
			kept = append(kept, q)
		}
	}
	s.tiers[agent] = kept
	return nil
}

func (s *deleteAgentSwitch) DeleteCallcenterAgent(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.agents, name)
	delete(s.tiers, name)
	return nil
}

func (s *deleteAgentSwitch) hasAgent(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.agents[name]
	return ok
}

func (s *deleteAgentSwitch) hasTiers(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.tiers[name]) > 0
}

func staffOnThreeQueues(t *testing.T, f *fixture, agentIDs ...uuid.UUID) {
	t.Helper()
	queues := []struct {
		id        uuid.UUID
		name, ext string
	}{
		{uuid.Must(uuid.NewV7()), "support-en", "7001"},
		{uuid.Must(uuid.NewV7()), "support-zh", "7002"},
		{uuid.Must(uuid.NewV7()), "sales", "7003"},
	}
	for _, q := range queues {
		f.exec(`INSERT INTO queues (id, name, ext_number) VALUES ($1, $2, $3)`, q.id, q.name, q.ext)
		for _, agentID := range agentIDs {
			f.exec(`INSERT INTO queue_agents (queue_id, agent_id, level, position) VALUES ($1, $2, 1, 1)`,
				q.id, agentID)
		}
	}
}

// A signed-out delete by an administrator session, and by an API key, removes
// the agent and every tier of its name from the switch and writes its audit row.
func TestDeletingAnAgentLeavesNoSwitchEntryForSessionOrKey(t *testing.T) {
	sw := newDeleteAgentSwitch()
	f := newFixtureWithStore(t, func(st *store.Store, d *Deps) {
		d.Agents = agents.NewService(st.Agents(), sw, d.Hub)
	})
	ctx := context.Background()
	mina, tomas := f.agent, f.other
	staffOnThreeQueues(t, f, mina.agentID, tomas.agentID)

	for _, name := range []string{"agent-mina", "agent-tomas"} {
		sw.agents[name] = struct{}{}
		sw.tiers[name] = []string{"support-en", "support-zh", "sales"}
	}

	admin := f.seedAdmin()
	_, key := f.issueKey(admin, "config:write")

	if got := f.do(call{method: http.MethodDelete, path: "/agents/" + mina.agentID.String(), cookie: admin}); got.status != http.StatusNoContent {
		t.Fatalf("DELETE with a session: %d %.200s", got.status, got.body)
	}
	if got := f.do(call{method: http.MethodDelete, path: "/agents/" + tomas.agentID.String(), bearer: key}); got.status != http.StatusNoContent {
		t.Fatalf("DELETE with an API key: %d %.200s", got.status, got.body)
	}

	for _, tc := range []struct {
		name    string
		agentID uuid.UUID
	}{
		{"agent-mina", mina.agentID},
		{"agent-tomas", tomas.agentID},
	} {
		if _, err := f.st.Agents().AgentProfile(ctx, tc.agentID); err == nil {
			t.Errorf("%s: database row survived", tc.name)
		}
		if sw.hasAgent(tc.name) || sw.hasTiers(tc.name) {
			t.Errorf("%s still on the switch: agent=%v tiers=%v",
				tc.name, sw.hasAgent(tc.name), sw.hasTiers(tc.name))
		}
		var kind, id string
		if err := f.st.Pool.QueryRow(ctx,
			`SELECT target_kind, target_id FROM audit_logs
			 WHERE action = 'DELETE /api/v1/agents/{agentId}' AND target_id = $1
			 ORDER BY id DESC LIMIT 1`, tc.agentID.String()).Scan(&kind, &id); err != nil {
			t.Errorf("%s: no audit row: %v", tc.name, err)
		} else if kind != "agent" || id != tc.agentID.String() {
			t.Errorf("%s: audit row = %s %q", tc.name, kind, id)
		}
	}
	var keyRows int
	if err := f.st.Pool.QueryRow(ctx,
		`SELECT count(*) FROM audit_logs
		 WHERE action = 'DELETE /api/v1/agents/{agentId}'
		   AND target_id = $1 AND subject_kind = 'API_KEY'`,
		tomas.agentID.String()).Scan(&keyRows); err != nil {
		t.Fatal(err)
	}
	if keyRows != 1 {
		t.Errorf("API key delete audit rows = %d, want 1", keyRows)
	}
}

// A signed-in agent's delete is refused with 409 and changes nothing; after
// force-logout the same delete succeeds and leaves nothing on the switch.
func TestDeletingASignedInAgentConflictsUntilForceLogout(t *testing.T) {
	sw := newDeleteAgentSwitch()
	var svc *agents.Service
	f := newFixtureWithStore(t, func(st *store.Store, d *Deps) {
		svc = agents.NewService(st.Agents(), sw, d.Hub)
		d.Agents = svc
	})
	ctx := context.Background()
	mina := f.agent
	sw.agents["agent-mina"] = struct{}{}
	sw.tiers["agent-mina"] = []string{"support-en"}

	if got := f.do(call{method: http.MethodPost, path: "/agent/login", cookie: mina.cookie}); got.status != http.StatusOK {
		t.Fatalf("agent login: %d %.200s", got.status, got.body)
	}
	if storedPresence(t, svc, mina.agentID).IsLoggedOut() {
		t.Fatal("the agent is not signed in after login")
	}

	admin := f.seedAdmin()
	got := f.do(call{method: http.MethodDelete, path: "/agents/" + mina.agentID.String(), cookie: admin})
	if got.status != http.StatusConflict {
		t.Fatalf("DELETE of a signed-in agent: %d %.200s, want 409", got.status, got.body)
	}
	if got.code != string(CodeConflict) {
		t.Errorf("code = %q, want %q", got.code, CodeConflict)
	}
	if _, err := f.st.Agents().AgentProfile(ctx, mina.agentID); err != nil {
		t.Errorf("a refused delete removed the row: %v", err)
	}
	if storedPresence(t, svc, mina.agentID).IsLoggedOut() {
		t.Error("a refused delete signed the agent out")
	}
	if !sw.hasAgent("agent-mina") || !sw.hasTiers("agent-mina") {
		t.Error("a refused delete changed the switch")
	}

	if got := f.do(call{method: http.MethodPost, path: "/agents/" + mina.agentID.String() + "/force-logout", cookie: admin}); got.status != http.StatusOK {
		t.Fatalf("force-logout: %d %.200s", got.status, got.body)
	}
	if !storedPresence(t, svc, mina.agentID).IsLoggedOut() {
		t.Fatal("force-logout did not sign the agent out")
	}
	if got := f.do(call{method: http.MethodDelete, path: "/agents/" + mina.agentID.String(), cookie: admin}); got.status != http.StatusNoContent {
		t.Fatalf("DELETE after force-logout: %d %.200s", got.status, got.body)
	}
	if _, err := f.st.Agents().AgentProfile(ctx, mina.agentID); err == nil {
		t.Error("the row survived the delete after force-logout")
	}
	if sw.hasAgent("agent-mina") || sw.hasTiers("agent-mina") {
		t.Error("the switch still holds the agent after force-logout and delete")
	}
}
