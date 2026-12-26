// SPDX-License-Identifier: Apache-2.0

package httpapi

// A write that names a row which does not exist is the request's mistake, not
// the database's (#1084): 422 with the field and the rule, never 503
// STORAGE_DOWN. The constraint is what refuses it, so these run through the
// real routes on a real PostgreSQL.

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/agents"
	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// tierSwitch records the tier commands it is given.
type tierSwitch struct {
	catalog.SwitchControl
	commands []string
}

func (s *tierSwitch) IsUp() bool { return true }

func (s *tierSwitch) AddCallcenterTier(queue, agent string, level, position int) error {
	s.commands = append(s.commands, fmt.Sprintf("%s %s %d %d", queue, agent, level, position))
	return nil
}

// captureLogs collects what the server logs until the test ends.
func captureLogs(t *testing.T) *logBuffer {
	t.Helper()
	logs := &logBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return logs
}

func newReferenceFixture(t *testing.T) (*fixture, *tierSwitch) {
	t.Helper()
	sw := &tierSwitch{}
	f := newFixtureWithStore(t, func(st *store.Store, d *Deps) {
		d.Agents = agents.NewService(st.Agents(), noSwitch{}, d.Hub)
		d.Catalog = catalog.NewService(st.Catalog(), sw, st.Catalog())
	})
	return f, sw
}

func (f *fixture) seedQueue(name, ext string) uuid.UUID {
	f.t.Helper()
	id := uuid.Must(uuid.NewV7())
	f.exec(`INSERT INTO queues (id, name, ext_number) VALUES ($1, $2, $3)`, id, name, ext)
	return id
}

func TestStaffingAQueueWithAnUnknownAgentIsRefused(t *testing.T) {
	f, sw := newReferenceFixture(t)
	ctx := context.Background()
	admin := f.seedAdmin()
	queueID := f.seedQueue("support-en", "7001")
	path := "/queues/" + queueID.String() + "/agents"

	if got := f.do(call{method: http.MethodDelete, path: "/agents/" + f.other.agentID.String(), cookie: admin}); got.status != http.StatusNoContent {
		t.Fatalf("delete the agent: %d %.200s", got.status, got.body)
	}
	logs := captureLogs(t)

	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{"a random UUID", map[string]any{"agentId": uuid.New()}},
		{"an agent just deleted", map[string]any{"agentId": f.other.agentID}},
		{"a queue's id", map[string]any{"agentId": queueID}},
		{"null", map[string]any{"agentId": nil}},
		{"no agentId", map[string]any{"level": 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := f.in(t)
			got := f.do(call{method: http.MethodPut, path: path, cookie: admin, body: tc.body})
			wantReplyRefused(t, tc.name, got, "agentId", "AGENT_NOT_FOUND")
			var rows int
			if err := f.st.Pool.QueryRow(ctx, `SELECT count(*) FROM queue_agents`).Scan(&rows); err != nil {
				t.Fatal(err)
			}
			if rows != 0 {
				t.Errorf("%d queue_agents rows, want none", rows)
			}
		})
	}
	if len(sw.commands) != 0 {
		t.Errorf("the switch was told %q, want nothing", sw.commands)
	}
	if strings.Contains(logs.String(), "catalog request failed") {
		t.Errorf("a refused request was logged as a failure: %s", logs)
	}
}

// Controls: what the constraint does not refuse answers as it did.
func TestStaffingAQueueStillAnswersTheRest(t *testing.T) {
	f, sw := newReferenceFixture(t)
	ctx := context.Background()
	admin := f.seedAdmin()
	queueID := f.seedQueue("support-en", "7001")
	path := "/queues/" + queueID.String() + "/agents"

	for _, level := range []int{1, 3} {
		got := f.do(call{method: http.MethodPut, path: path, cookie: admin,
			body: map[string]any{"agentId": f.agent.agentID, "level": level}})
		if got.status != http.StatusNoContent {
			t.Fatalf("staff at level %d: %d %.200s", level, got.status, got.body)
		}
		var stored int
		if err := f.st.Pool.QueryRow(ctx,
			`SELECT level FROM queue_agents WHERE queue_id = $1 AND agent_id = $2`,
			queueID, f.agent.agentID).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		if stored != level {
			t.Errorf("stored level %d, want %d", stored, level)
		}
	}
	if want := []string{"support-en agent-mina 1 1", "support-en agent-mina 3 1"}; !slices.Equal(sw.commands, want) {
		t.Errorf("the switch was told %q, want %q", sw.commands, want)
	}

	got := f.do(call{method: http.MethodPut, path: "/queues/" + uuid.NewString() + "/agents", cookie: admin,
		body: map[string]any{"agentId": f.agent.agentID}})
	if got.status != http.StatusNotFound || got.code != string(CodeNotFound) {
		t.Errorf("an unknown queue: %d %.200s, want 404 NOT_FOUND", got.status, got.body)
	}
}

func TestANumberWithAnUnknownFlowOrQueueIsRefused(t *testing.T) {
	f, _ := newReferenceFixture(t)
	ctx := context.Background()
	admin := f.seedAdmin()
	queueID := f.seedQueue("support-en", "7001")
	// 95001 is the default outbound number; 95002 is the one written to.
	_, flowID := campaignDID(t, f.st, "95001", false)
	target, _ := campaignDID(t, f.st, "95002", false)
	f.exec(`UPDATE dids SET is_default_outbound = true WHERE number = '95001'`)
	f.exec(`UPDATE dids SET fallback_queue_id = $1 WHERE id = $2`, queueID, target)
	logs := captureLogs(t)

	// Every column of every number, so that nothing a refused write touched
	// goes unseen.
	stored := func(f *fixture) string {
		f.t.Helper()
		var all string
		if err := f.st.Pool.QueryRow(ctx,
			`SELECT string_agg(d::text, E'\n' ORDER BY number) FROM dids d`).Scan(&all); err != nil {
			f.t.Fatal(err)
		}
		return all
	}
	before := stored(f)

	for _, w := range []struct{ name, method, path, number string }{
		{"POST", http.MethodPost, "/dids", "95003"},
		{"PUT", http.MethodPut, "/dids/" + target.String(), "95002"},
	} {
		for _, tc := range []struct {
			field, rule     string
			flowID, queueID uuid.UUID
		}{
			{"flowId", "FLOW_NOT_FOUND", uuid.New(), queueID},
			{"fallbackQueueId", "QUEUE_NOT_FOUND", flowID, uuid.New()},
		} {
			t.Run(w.name+" "+tc.field, func(t *testing.T) {
				f := f.in(t)
				got := f.do(call{method: w.method, path: w.path, cookie: admin, body: map[string]any{
					"number": w.number, "language": "zh", "description": "changed",
					"flowId": tc.flowID, "fallbackQueueId": tc.queueID,
					"allowOutbound": true, "isDefaultOutbound": true,
				}})
				wantReplyRefused(t, w.name, got, tc.field, tc.rule)
				if after := stored(f); after != before {
					t.Errorf("a refused write changed the numbers:\n%s\nwant\n%s", after, before)
				}
			})
		}
	}
	if strings.Contains(logs.String(), "catalog request failed") {
		t.Errorf("a refused request was logged as a failure: %s", logs)
	}
}

// Control: 503 STORAGE_DOWN is a database that does not answer. The catalog has
// a connection pool of its own, closed; sign-in keeps the fixture's.
func TestACatalogWithoutItsDatabaseIsStorageDown(t *testing.T) {
	f := newFixtureWithStore(t, func(st *store.Store, d *Deps) {
		gone, err := store.Open(context.Background(), st.Pool.Config().ConnString(), 1)
		if err != nil {
			t.Fatalf("open the second store: %v", err)
		}
		gone.Close()
		d.Catalog = catalog.NewService(gone.Catalog(), &tierSwitch{}, gone.Catalog())
	})
	admin := f.seedAdmin()
	number := map[string]any{"number": "95001", "flowId": uuid.New()}
	for _, c := range []call{
		{method: http.MethodPut, path: "/queues/" + uuid.NewString() + "/agents", body: map[string]any{"agentId": f.agent.agentID}},
		{method: http.MethodPost, path: "/dids", body: number},
		{method: http.MethodPut, path: "/dids/" + uuid.NewString(), body: number},
	} {
		c.cookie = admin
		got := f.do(c)
		expectStorageDown(t, c.method+" "+c.path, got.status, got.body)
	}
}
