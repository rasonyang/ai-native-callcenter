// SPDX-License-Identifier: Apache-2.0

package httpapi

// Taking an agent off a queue while the database does not answer is
// 503 STORAGE_DOWN, never 404: a client reads 404 as "already gone" (#1087).
// Through the real routes on a real PostgreSQL.

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

func (s *tierSwitch) DeleteCallcenterTier(queue, agent string) error {
	s.commands = append(s.commands, "delete "+queue+" "+agent)
	return nil
}

// isStaffed reads the staffing from the fixture's own database.
func (f *fixture) isStaffed(queueID, agentID uuid.UUID) bool {
	f.t.Helper()
	var is bool
	if err := f.st.Pool.QueryRow(context.Background(),
		`SELECT EXISTS (SELECT 1 FROM queue_agents WHERE queue_id = $1 AND agent_id = $2)`,
		queueID, agentID).Scan(&is); err != nil {
		f.t.Fatal(err)
	}
	return is
}

func TestUnstaffingWithoutTheDatabaseIsStorageDown(t *testing.T) {
	sw := &tierSwitch{}
	// The catalog has a connection pool of its own, closed; sign-in keeps the
	// fixture's.
	f := newFixtureWithStore(t, func(st *store.Store, d *Deps) {
		gone, err := store.Open(context.Background(), st.Pool.Config().ConnString(), 1)
		if err != nil {
			t.Fatalf("open the second store: %v", err)
		}
		gone.Close()
		d.Catalog = catalog.NewService(gone.Catalog(), sw, gone.Catalog())
	})
	admin := f.seedAdmin()
	queueID := f.seedQueue("support-en", "7001")
	f.exec(`INSERT INTO queue_agents (queue_id, agent_id) VALUES ($1, $2)`, queueID, f.agent.agentID)
	logs := captureLogs(t)

	got := f.do(call{method: http.MethodDelete, cookie: admin,
		path: "/queues/" + queueID.String() + "/agents/" + f.agent.agentID.String()})

	expectStorageDown(t, "unstaff without the database", got.status, got.body)
	if !strings.Contains(logs.String(), "catalog request failed") {
		t.Errorf("the failure was not logged: %s", logs)
	}
	if !f.isStaffed(queueID, f.agent.agentID) {
		t.Error("the agent is no longer staffed")
	}
	if len(sw.commands) != 0 {
		t.Errorf("the switch was told %q, want nothing", sw.commands)
	}
}

// Controls: what is not there is still 404, and an agent who is staffed is
// taken off the queue and off the switch.
func TestUnstaffingAnswersTheRestAsItDid(t *testing.T) {
	f, sw := newReferenceFixture(t)
	admin := f.seedAdmin()
	queueID := f.seedQueue("support-en", "7001")
	f.exec(`INSERT INTO queue_agents (queue_id, agent_id) VALUES ($1, $2)`, queueID, f.agent.agentID)
	unstaff := func(queueID, agentID uuid.UUID) reply {
		return f.do(call{method: http.MethodDelete, cookie: admin,
			path: "/queues/" + queueID.String() + "/agents/" + agentID.String()})
	}

	for name, got := range map[string]reply{
		"an unknown queue":                  unstaff(uuid.New(), f.agent.agentID),
		"an agent not staffed on the queue": unstaff(queueID, f.other.agentID),
	} {
		if got.status != http.StatusNotFound || got.code != string(CodeNotFound) {
			t.Errorf("%s: %d %.200s, want 404 NOT_FOUND", name, got.status, got.body)
		}
	}
	if len(sw.commands) != 0 || !f.isStaffed(queueID, f.agent.agentID) {
		t.Errorf("a 404 changed something: the switch was told %q", sw.commands)
	}

	if got := unstaff(queueID, f.agent.agentID); got.status != http.StatusNoContent {
		t.Errorf("a staffed agent: %d %.200s, want 204", got.status, got.body)
	}
	if f.isStaffed(queueID, f.agent.agentID) {
		t.Error("the agent is still staffed")
	}
	if want := []string{"delete support-en agent-mina"}; !slices.Equal(sw.commands, want) {
		t.Errorf("the switch was told %q, want %q", sw.commands, want)
	}
}

type unreadableNames struct{}

func (unreadableNames) CallcenterName(context.Context, uuid.UUID) (string, error) {
	return "", errors.New("connection refused")
}

// namesThatFail is the real names until isFailing is set.
type namesThatFail struct {
	catalog.AgentNames
	isFailing bool
}

func (n *namesThatFail) CallcenterName(ctx context.Context, agentID uuid.UUID) (string, error) {
	if n.isFailing {
		return "", errors.New("connection refused")
	}
	return n.AgentNames.CallcenterName(ctx, agentID)
}

// Only the read of the agent's switch name fails: nothing changes, so the same
// request can be sent again (#1114).
func TestUnstaffingWhoseAgentNameCannotBeReadChangesNothing(t *testing.T) {
	sw := &tierSwitch{}
	names := &namesThatFail{isFailing: true}
	f := newFixtureWithStore(t, func(st *store.Store, d *Deps) {
		names.AgentNames = st.Catalog()
		d.Catalog = catalog.NewService(st.Catalog(), sw, names)
	})
	admin := f.seedAdmin()
	queueID := f.seedQueue("support-en", "7001")
	f.exec(`INSERT INTO queue_agents (queue_id, agent_id) VALUES ($1, $2)`, queueID, f.agent.agentID)
	logs := captureLogs(t)
	unstaff := func() reply {
		return f.do(call{method: http.MethodDelete, cookie: admin,
			path: "/queues/" + queueID.String() + "/agents/" + f.agent.agentID.String()})
	}

	got := unstaff()
	expectStorageDown(t, "unstaff without the agent's name", got.status, got.body)
	if !strings.Contains(logs.String(), "catalog request failed") {
		t.Errorf("the failure was not logged: %s", logs)
	}
	if !f.isStaffed(queueID, f.agent.agentID) {
		t.Error("the agent is no longer staffed")
	}
	if len(sw.commands) != 0 {
		t.Errorf("the switch was told %q, want nothing", sw.commands)
	}

	names.isFailing = false
	if got := unstaff(); got.status != http.StatusNoContent {
		t.Errorf("the same request again: %d %.200s, want 204", got.status, got.body)
	}
	if f.isStaffed(queueID, f.agent.agentID) {
		t.Error("the agent is still staffed")
	}
	if want := []string{"delete support-en agent-mina"}; !slices.Equal(sw.commands, want) {
		t.Errorf("the switch was told %q, want %q", sw.commands, want)
	}
}

// The staffing is written and then the agent's switch name cannot be read: the
// switch is not told, so the answer is not 404 but 503, and it is logged.
func TestStaffingWhoseAgentNameCannotBeReadIsStorageDown(t *testing.T) {
	f := newFixtureWithStore(t, func(st *store.Store, d *Deps) {
		d.Catalog = catalog.NewService(st.Catalog(), &tierSwitch{}, unreadableNames{})
	})
	admin := f.seedAdmin()
	queueID := f.seedQueue("support-en", "7001")
	logs := captureLogs(t)

	got := f.do(call{method: http.MethodPut, path: "/queues/" + queueID.String() + "/agents", cookie: admin,
		body: map[string]any{"agentId": f.agent.agentID}})

	expectStorageDown(t, "staff without the agent's name", got.status, got.body)
	if !strings.Contains(logs.String(), "catalog request failed") {
		t.Errorf("the failure was not logged: %s", logs)
	}
}

// Only an agent who does not exist is ErrNotFound; a read that failed is not.
func TestAnAgentsSwitchNameIsNotFoundOnlyWithoutTheAgent(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if _, err := f.st.Catalog().CallcenterName(ctx, uuid.New()); !errors.Is(err, catalog.ErrNotFound) {
		t.Errorf("an unknown agent: %v, want ErrNotFound", err)
	}
	gone, err := store.Open(ctx, f.st.Pool.Config().ConnString(), 1)
	if err != nil {
		t.Fatalf("open the second store: %v", err)
	}
	gone.Close()
	if _, err := gone.Catalog().CallcenterName(ctx, f.agent.agentID); err == nil || errors.Is(err, catalog.ErrNotFound) {
		t.Errorf("without the database: %v, want an error that is not ErrNotFound", err)
	}
}
