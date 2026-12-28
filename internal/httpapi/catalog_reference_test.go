// SPDX-License-Identifier: Apache-2.0

package httpapi

// A write that names a row which does not exist is the request's mistake, not
// the database's (#1084, #1088): 404 for an id in the path, 422 with the field
// and the rule for one in the body, never 503 STORAGE_DOWN. The write itself is
// what finds out, so these run through the real routes on a real PostgreSQL.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/agents"
	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// tierSwitch records the commands it is given.
type tierSwitch struct {
	catalog.SwitchControl
	commands []string
}

func (s *tierSwitch) IsUp() bool { return true }

func (s *tierSwitch) AddCallcenterTier(queue, agent string, level, position int) error {
	s.commands = append(s.commands, fmt.Sprintf("%s %s %d %d", queue, agent, level, position))
	return nil
}

func (s *tierSwitch) HasWaitingCallers(string) (bool, error) { return false, nil }

func (s *tierSwitch) UnloadQueue(name string) error {
	s.commands = append(s.commands, "unload "+name)
	return nil
}

func (s *tierSwitch) ReloadQueue(name string) error {
	s.commands = append(s.commands, "reload "+name)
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

// Control: 503 STORAGE_DOWN is a database that does not answer. The catalog and
// the agents have a connection pool of their own, closed; sign-in keeps the
// fixture's.
func TestACatalogWithoutItsDatabaseIsStorageDown(t *testing.T) {
	f := newFixtureWithStore(t, func(st *store.Store, d *Deps) {
		gone, err := store.Open(context.Background(), st.Pool.Config().ConnString(), 1)
		if err != nil {
			t.Fatalf("open the second store: %v", err)
		}
		gone.Close()
		d.Catalog = catalog.NewService(gone.Catalog(), &tierSwitch{}, gone.Catalog())
		d.Agents = agents.NewService(gone.Agents(), noSwitch{}, d.Hub)
	})
	admin := f.seedAdmin()
	agent := map[string]any{"userId": uuid.New(), "callcenterName": "agent-new", "defaultExtensionId": uuid.New()}
	number := map[string]any{"number": "95001", "flowId": uuid.New()}
	for _, c := range []call{
		{method: http.MethodPut, path: "/queues/" + uuid.NewString() + "/agents", body: map[string]any{"agentId": f.agent.agentID}},
		{method: http.MethodPost, path: "/dids", body: number},
		{method: http.MethodPut, path: "/dids/" + uuid.NewString(), body: number},
		{method: http.MethodPut, path: "/queues/" + uuid.NewString(), body: map[string]any{"name": "support-en"}},
		{method: http.MethodPut, path: "/extensions/" + uuid.NewString(), body: map[string]any{"number": "1900"}},
		{method: http.MethodPost, path: "/agents", body: agent},
		{method: http.MethodPut, path: "/agents/" + f.agent.agentID.String(), body: agent},
	} {
		c.cookie = admin
		got := f.do(c)
		expectStorageDown(t, c.method+" "+c.path, got.status, got.body)
	}
}

func (f *fixture) seedExtension(number string) uuid.UUID {
	f.t.Helper()
	id := uuid.Must(uuid.NewV7())
	f.exec(`INSERT INTO extensions (id, number, password, display_name) VALUES ($1, $2, 'sip-secret', $2)`, id, number)
	return id
}

// rowsOf is every column of every row of a table, so that nothing a refused
// write touched goes unseen.
func (f *fixture) rowsOf(table string) string {
	f.t.Helper()
	var all string
	if err := f.st.Pool.QueryRow(context.Background(),
		`SELECT coalesce(string_agg(t::text, E'\n' ORDER BY t::text), '') FROM `+table+` t`).Scan(&all); err != nil {
		f.t.Fatal(err)
	}
	return all
}

// wantDeclared holds a reply to the statuses the contract gives its operation.
func wantDeclared(t *testing.T, operationID string, got reply) {
	t.Helper()
	if codes := contractResponses(t)[operationID]; !slices.Contains(codes, strconv.Itoa(got.status)) {
		t.Errorf("%s answered %d, the contract declares %v", operationID, got.status, codes)
	}
}

func TestAnUpdateOfARowThatIsGoneIsNotFound(t *testing.T) {
	f, sw := newReferenceFixture(t)
	admin := f.seedAdmin()
	_, flowID := campaignDID(t, f.st, "95001", false)
	f.exec(`UPDATE dids SET is_default_outbound = true WHERE number = '95001'`)
	goneNumber, _ := campaignDID(t, f.st, "95002", false)
	goneQueue := f.seedQueue("support-en", "7001")
	goneExtension := f.seedExtension("1900")
	for _, path := range []string{
		"/dids/" + goneNumber.String(), "/queues/" + goneQueue.String(), "/extensions/" + goneExtension.String(),
	} {
		if got := f.do(call{method: http.MethodDelete, path: path, cookie: admin}); got.status != http.StatusNoContent {
			t.Fatalf("DELETE %s: %d %.200s", path, got.status, got.body)
		}
	}
	sw.commands = nil
	logs := captureLogs(t)

	number := func(isDefault bool) map[string]any {
		return map[string]any{"number": "95002", "language": "zh", "flowId": flowID,
			"allowOutbound": true, "isDefaultOutbound": isDefault}
	}
	for _, w := range []struct {
		name, path, table, operationID string
		gone                           uuid.UUID
		body                           map[string]any
	}{
		{"number", "/dids/", "dids", "updateDID", goneNumber, number(false)},
		{"default number", "/dids/", "dids", "updateDID", goneNumber, number(true)},
		{"queue", "/queues/", "queues", "updateQueue", goneQueue, map[string]any{"name": "support-en"}},
		{"extension", "/extensions/", "extensions", "updateExtension", goneExtension,
			map[string]any{"number": "1900", "password": "sip-changed"}},
	} {
		for _, id := range []struct {
			name string
			id   uuid.UUID
		}{{"a random UUID", uuid.New()}, {"just deleted", w.gone}} {
			t.Run(w.name+" "+id.name, func(t *testing.T) {
				f := f.in(t)
				before := f.rowsOf(w.table)
				got := f.do(call{method: http.MethodPut, path: w.path + id.id.String(), cookie: admin, body: w.body})
				if got.status != http.StatusNotFound || got.code != string(CodeNotFound) {
					t.Errorf("%d %.200s, want 404 NOT_FOUND", got.status, got.body)
				}
				wantDeclared(t, w.operationID, got)
				if after := f.rowsOf(w.table); after != before {
					t.Errorf("a refused write changed %s:\n%s\nwant\n%s", w.table, after, before)
				}
			})
		}
	}
	if len(sw.commands) != 0 {
		t.Errorf("the switch was told %q, want nothing", sw.commands)
	}
	if strings.Contains(logs.String(), "catalog request failed") {
		t.Errorf("a refused request was logged as a failure: %s", logs)
	}
}

// Control: the same updates of rows that exist.
func TestAnUpdateOfARowThatExistsIsSaved(t *testing.T) {
	f, _ := newReferenceFixture(t)
	admin := f.seedAdmin()
	_, flowID := campaignDID(t, f.st, "95001", false)
	f.exec(`UPDATE dids SET is_default_outbound = true WHERE number = '95001'`)
	target, _ := campaignDID(t, f.st, "95002", false)

	for _, c := range []call{
		{path: "/dids/" + target.String(), body: map[string]any{"number": "95002", "flowId": flowID,
			"allowOutbound": true, "isDefaultOutbound": true}},
		{path: "/queues/" + f.seedQueue("support-en", "7001").String(), body: map[string]any{"name": "support-en"}},
		{path: "/extensions/" + f.seedExtension("1900").String(), body: map[string]any{"number": "1900"}},
	} {
		c.method, c.cookie = http.MethodPut, admin
		if got := f.do(c); got.status != http.StatusOK {
			t.Errorf("PUT %s: %d %.200s, want 200", c.path, got.status, got.body)
		}
	}
	var defaultNumber string
	if err := f.st.Pool.QueryRow(context.Background(),
		`SELECT number FROM dids WHERE is_default_outbound`).Scan(&defaultNumber); err != nil {
		t.Fatal(err)
	}
	if defaultNumber != "95002" {
		t.Errorf("the default number is %s, want 95002", defaultNumber)
	}
}

func TestAnAgentWithAnUnknownExtensionOrUserIsRefused(t *testing.T) {
	f, _ := newReferenceFixture(t)
	admin := f.seedAdmin()
	userID := uuid.Must(uuid.NewV7())
	f.exec(`INSERT INTO users (id, username, password_hash, display_name, role) VALUES ($1, 'ines', 'x', 'ines', 'AGENT')`, userID)
	extensionID, gone := f.seedExtension("1900"), f.seedExtension("1901")
	if got := f.do(call{method: http.MethodDelete, path: "/extensions/" + gone.String(), cookie: admin}); got.status != http.StatusNoContent {
		t.Fatalf("delete the extension: %d %.200s", got.status, got.body)
	}
	logs := captureLogs(t)
	agentPath := "/agents/" + f.other.agentID.String()
	before := f.rowsOf("agents")

	for _, tc := range []struct {
		name, method, path, operationID string
		body                            map[string]any
		field, rule                     string
	}{
		{"POST with a random extension", http.MethodPost, "/agents", "createAgent",
			map[string]any{"userId": userID, "defaultExtensionId": uuid.New()}, "defaultExtensionId", "EXTENSION_NOT_FOUND"},
		{"POST with an extension just deleted", http.MethodPost, "/agents", "createAgent",
			map[string]any{"userId": userID, "defaultExtensionId": gone}, "defaultExtensionId", "EXTENSION_NOT_FOUND"},
		{"PUT with a random extension", http.MethodPut, agentPath, "updateAgent",
			map[string]any{"defaultExtensionId": uuid.New()}, "defaultExtensionId", "EXTENSION_NOT_FOUND"},
		{"PUT with an extension just deleted", http.MethodPut, agentPath, "updateAgent",
			map[string]any{"defaultExtensionId": gone}, "defaultExtensionId", "EXTENSION_NOT_FOUND"},
		{"POST with a random user", http.MethodPost, "/agents", "createAgent",
			map[string]any{"userId": uuid.New(), "defaultExtensionId": extensionID}, "userId", "USER_NOT_FOUND"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := f.in(t)
			tc.body["callcenterName"] = "agent-changed"
			got := f.do(call{method: tc.method, path: tc.path, cookie: admin, body: tc.body})
			wantReplyRefused(t, tc.name, got, tc.field, tc.rule)
			wantDeclared(t, tc.operationID, got)
			if after := f.rowsOf("agents"); after != before {
				t.Errorf("a refused write changed the agents:\n%s\nwant\n%s", after, before)
			}
		})
	}
	// Control: refused before any write, with the field and no rule.
	for name, body := range map[string]map[string]any{
		"POST with a null user": {"callcenterName": "agent-ines", "userId": nil},
		"POST without a user":   {"callcenterName": "agent-ines"},
	} {
		t.Run(name, func(t *testing.T) {
			f := f.in(t)
			got := f.do(call{method: http.MethodPost, path: "/agents", cookie: admin, body: body})
			if got.status != http.StatusUnprocessableEntity || !strings.Contains(string(got.body), `"params":{"field":"userId"}`) {
				t.Errorf("%d %.200s, want 422 with the field userId", got.status, got.body)
			}
			if after := f.rowsOf("agents"); after != before {
				t.Errorf("a refused write changed the agents:\n%s\nwant\n%s", after, before)
			}
		})
	}
	if strings.Contains(logs.String(), "agent configuration failed") {
		t.Errorf("a refused request was logged as a failure: %s", logs)
	}
}

// Control: ids that exist are saved, and the same constraint still refuses the
// delete of an extension an agent works at as a conflict.
func TestAnAgentWithAnExtensionThatExistsIsSaved(t *testing.T) {
	f, _ := newReferenceFixture(t)
	admin := f.seedAdmin()
	userID := uuid.Must(uuid.NewV7())
	f.exec(`INSERT INTO users (id, username, password_hash, display_name, role) VALUES ($1, 'ines', 'x', 'ines', 'AGENT')`, userID)
	first, second := f.seedExtension("1900"), f.seedExtension("1901")

	if got := f.do(call{method: http.MethodPost, path: "/agents", cookie: admin, body: map[string]any{
		"userId": userID, "callcenterName": "agent-ines", "defaultExtensionId": first}}); got.status != http.StatusCreated {
		t.Errorf("POST /agents: %d %.200s, want 201", got.status, got.body)
	}
	if got := f.do(call{method: http.MethodPut, path: "/agents/" + f.other.agentID.String(), cookie: admin, body: map[string]any{
		"callcenterName": "agent-tomas", "defaultExtensionId": second}}); got.status != http.StatusOK {
		t.Errorf("PUT /agents: %d %.200s, want 200", got.status, got.body)
	}
	for _, id := range []uuid.UUID{first, second} {
		got := f.do(call{method: http.MethodDelete, path: "/extensions/" + id.String(), cookie: admin})
		if got.status != http.StatusConflict || got.code != string(CodeExtensionAssignedToAgent) {
			t.Errorf("delete an extension in use: %d %.200s, want 409 EXTENSION_ASSIGNED_TO_AGENT", got.status, got.body)
		}
	}
}

// queueDeletedAfterRead deletes a queue once it has been read, as another
// administrator can between StaffQueue's read of it and its write.
type queueDeletedAfterRead struct{ *store.CatalogStore }

func (s queueDeletedAfterRead) QueueByID(ctx context.Context, id uuid.UUID) (catalog.Queue, error) {
	q, err := s.CatalogStore.QueueByID(ctx, id)
	if err != nil {
		return q, err
	}
	return q, s.DeleteQueue(ctx, id)
}

func TestStaffingAQueueDeletedMeanwhileIsNotFound(t *testing.T) {
	sw := &tierSwitch{}
	f := newFixtureWithStore(t, func(st *store.Store, d *Deps) {
		d.Catalog = catalog.NewService(queueDeletedAfterRead{st.Catalog()}, sw, st.Catalog())
	})
	admin := f.seedAdmin()
	queueID := f.seedQueue("support-en", "7001")
	logs := captureLogs(t)

	got := f.do(call{method: http.MethodPut, path: "/queues/" + queueID.String() + "/agents", cookie: admin,
		body: map[string]any{"agentId": f.agent.agentID}})
	if got.status != http.StatusNotFound || got.code != string(CodeNotFound) {
		t.Errorf("%d %.200s, want 404 NOT_FOUND", got.status, got.body)
	}
	wantDeclared(t, "staffQueue", got)
	if rows := f.rowsOf("queue_agents"); rows != "" {
		t.Errorf("queue_agents rows %s, want none", rows)
	}
	if len(sw.commands) != 0 {
		t.Errorf("the switch was told %q, want nothing", sw.commands)
	}
	if strings.Contains(logs.String(), "catalog request failed") {
		t.Errorf("a refused request was logged as a failure: %s", logs)
	}
}

// An extension's update and its password are one write (#1125): a refused
// password leaves the display name and the enabled flag as they were, and a
// password for an extension that is gone is 404, not a row without the change.
func TestAnExtensionUpdateWithAPasswordIsWholeOrNotAtAll(t *testing.T) {
	f, _ := newReferenceFixture(t)
	ctx := context.Background()
	admin := f.seedAdmin()
	id := f.seedExtension("1900")
	path := "/extensions/" + id.String()
	update := map[string]any{"number": "1900", "displayName": "Reception", "isEnabled": false, "password": "sip-changed"}
	passwordOf := func(f *fixture) string {
		f.t.Helper()
		got := f.do(call{method: http.MethodGet, path: path + "/password", cookie: admin})
		if got.status != http.StatusOK {
			f.t.Fatalf("read the password: %d %.200s", got.status, got.body)
		}
		var secret struct {
			Password string `json:"password"`
		}
		if err := json.Unmarshal(got.body, &secret); err != nil {
			f.t.Fatal(err)
		}
		return secret.Password
	}

	t.Run("a refused password saves nothing", func(t *testing.T) {
		f := f.in(t)
		// The database refuses the password, and only the password.
		f.exec(`CREATE FUNCTION refuse_password_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'password refused'; END $$`)
		f.exec(`CREATE TRIGGER refuse_password BEFORE UPDATE OF password ON extensions
FOR EACH ROW WHEN (NEW.password IS DISTINCT FROM OLD.password)
EXECUTE FUNCTION refuse_password_change()`)
		before := f.rowsOf("extensions")

		got := f.do(call{method: http.MethodPut, path: path, cookie: admin, body: update})
		expectStorageDown(t, "PUT with a refused password", got.status, got.body)
		wantDeclared(t, "updateExtension", got)
		if after := f.rowsOf("extensions"); after != before {
			t.Errorf("a refused write changed the extensions:\n%s\nwant\n%s", after, before)
		}
		f.exec(`DROP TRIGGER refuse_password ON extensions`)
		f.exec(`DROP FUNCTION refuse_password_change()`)
	})

	t.Run("a password for an extension just deleted is not found", func(t *testing.T) {
		f := f.in(t)
		gone := f.seedExtension("1901")
		if got := f.do(call{method: http.MethodDelete, path: "/extensions/" + gone.String(), cookie: admin}); got.status != http.StatusNoContent {
			t.Fatalf("delete the extension: %d %.200s", got.status, got.body)
		}
		before := f.rowsOf("extensions")

		got := f.do(call{method: http.MethodPut, path: "/extensions/" + gone.String(), cookie: admin,
			body: map[string]any{"number": "1901", "displayName": "Reception", "password": "sip-changed"}})
		if got.status != http.StatusNotFound || got.code != string(CodeNotFound) {
			t.Errorf("%d %.200s, want 404 NOT_FOUND", got.status, got.body)
		}
		wantDeclared(t, "updateExtension", got)
		if after := f.rowsOf("extensions"); after != before {
			t.Errorf("a refused write changed the extensions:\n%s\nwant\n%s", after, before)
		}
	})

	// Controls: what is accepted is saved whole, and an absent or empty
	// password keeps the stored one.
	t.Run("a password is saved with the other fields", func(t *testing.T) {
		f := f.in(t)
		if got := f.do(call{method: http.MethodPut, path: path, cookie: admin, body: update}); got.status != http.StatusOK {
			t.Fatalf("PUT: %d %.200s, want 200", got.status, got.body)
		}
		var name string
		var enabled bool
		if err := f.st.Pool.QueryRow(ctx,
			`SELECT display_name, is_enabled FROM extensions WHERE id = $1`, id).Scan(&name, &enabled); err != nil {
			t.Fatal(err)
		}
		if name != "Reception" || enabled {
			t.Errorf("stored display name %q enabled %v, want Reception and false", name, enabled)
		}
		if got := passwordOf(f); got != "sip-changed" {
			t.Errorf("stored password %q, want sip-changed", got)
		}
	})

	for _, tc := range []struct {
		name     string
		password any
	}{
		{"without a password", nil},
		{"with an empty password", ""},
	} {
		t.Run(tc.name+" keeps the stored one", func(t *testing.T) {
			f := f.in(t)
			// Store a password first, so that the update has one to keep.
			if got := f.do(call{method: http.MethodPut, path: path, cookie: admin,
				body: map[string]any{"number": "1900", "password": "sip-kept"}}); got.status != http.StatusOK {
				t.Fatalf("PUT with a password: %d %.200s, want 200", got.status, got.body)
			}
			body := map[string]any{"number": "1900", "displayName": "Front desk"}
			if tc.password != nil {
				body["password"] = tc.password
			}
			if got := f.do(call{method: http.MethodPut, path: path, cookie: admin, body: body}); got.status != http.StatusOK {
				t.Fatalf("PUT: %d %.200s, want 200", got.status, got.body)
			}
			if got := passwordOf(f); got != "sip-kept" {
				t.Errorf("stored password %q, want sip-kept", got)
			}
		})
	}
}

// A password given on an update is held to the length a new extension's is
// (#1128): a short one is refused with its field and rule, and nothing of the
// request is saved.
func TestAnExtensionUpdateRefusesAShortPassword(t *testing.T) {
	f, _ := newReferenceFixture(t)
	admin := f.seedAdmin()
	path := "/extensions/" + f.seedExtension("1900").String()

	for _, tc := range []struct{ name, password string }{
		{"one character", "1"},
		{"five characters", "12345"},
		{"one space", " "},
		{"five Chinese characters", strings.Repeat("话", 5)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := f.in(t)
			before := f.rowsOf("extensions")
			got := f.do(call{method: http.MethodPut, path: path, cookie: admin,
				body: map[string]any{"number": "1900", "displayName": "Reception", "password": tc.password}})
			wantReplyRefused(t, tc.name, got, "password", "PASSWORD_TOO_SHORT")
			wantDeclared(t, "updateExtension", got)
			if after := f.rowsOf("extensions"); after != before {
				t.Errorf("a refused write changed the extensions:\n%s\nwant\n%s", after, before)
			}
		})
	}

	// Controls: six characters are enough, however many bytes they take.
	for _, tc := range []struct{ name, password string }{
		{"six characters", "123456"},
		{"six Chinese characters", strings.Repeat("话", 6)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := f.in(t)
			if got := f.do(call{method: http.MethodPut, path: path, cookie: admin,
				body: map[string]any{"number": "1900", "password": tc.password}}); got.status != http.StatusOK {
				t.Fatalf("PUT: %d %.200s, want 200", got.status, got.body)
			}
			got := f.do(call{method: http.MethodGet, path: path + "/password", cookie: admin})
			var secret struct {
				Password string `json:"password"`
			}
			if err := json.Unmarshal(got.body, &secret); err != nil {
				t.Fatalf("read the password: %d %.200s", got.status, got.body)
			}
			if secret.Password != tc.password {
				t.Errorf("stored password %q, want %q", secret.Password, tc.password)
			}
		})
	}
}
