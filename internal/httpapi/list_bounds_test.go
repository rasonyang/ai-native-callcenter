// SPDX-License-Identifier: Apache-2.0

package httpapi

// A list's `limit` maximum is the page the server serves (#622). The contract
// is read for every operation that declares one, the resource behind it is
// seeded past that bound, and the server is asked at the bound, above it, at
// zero and below zero, by a session and by an API key. An operation added to
// the contract with a bounded limit and no seeding here fails the test, so
// the two cannot drift apart again.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// boundedList is one operation of the contract that declares a `limit`
// maximum, as the contract states it.
type boundedList struct {
	operationID string
	path        string // with its parameters still in braces
	scopes      []string
	min, max    int
	def         int
}

func contractBoundedLists(t *testing.T) []boundedList {
	t.Helper()
	var spec struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(readContract(t), &spec); err != nil {
		t.Fatalf("parse the contract: %v", err)
	}
	var out []boundedList
	for path, item := range spec.Paths {
		raw, ok := item["get"]
		if !ok {
			continue
		}
		var op struct {
			OperationID string                `json:"operationId"`
			Security    []map[string][]string `json:"security"`
			Parameters  []struct {
				Name   string          `json:"name"`
				In     string          `json:"in"`
				Schema json.RawMessage `json:"schema"`
			} `json:"parameters"`
		}
		if err := json.Unmarshal(raw, &op); err != nil {
			t.Fatalf("parse GET %s: %v", path, err)
		}
		for _, p := range op.Parameters {
			if p.In != "query" || p.Name != "limit" {
				continue
			}
			var schema struct {
				Minimum *int `json:"minimum"`
				Maximum *int `json:"maximum"`
				Default *int `json:"default"`
			}
			if err := json.Unmarshal(p.Schema, &schema); err != nil {
				t.Fatalf("parse GET %s limit schema: %v", path, err)
			}
			if schema.Maximum == nil {
				continue
			}
			l := boundedList{operationID: op.OperationID, path: path, max: *schema.Maximum,
				min: orZero(schema.Minimum), def: orZero(schema.Default)}
			for _, alt := range op.Security {
				if scopes, ok := alt["apiKeyBearer"]; ok {
					l.scopes = scopes
				}
			}
			out = append(out, l)
		}
	}
	slices.SortFunc(out, func(a, b boundedList) int { return strings.Compare(a.operationID, b.operationID) })
	return out
}

// listSeed is what an operation is asked with: where, and as whom.
type listSeed struct {
	path   string
	cookie string
	extra  []string // scopes a key needs beyond the operation's own
	actAs  string
}

// uuidV7s is n fresh call ids as text, for the bulk inserts below.
func uuidV7s(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = uuid.Must(uuid.NewV7()).String()
	}
	return out
}

func (f *fixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.st.Pool.Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatalf("seed: %v\n%s", err, sql)
	}
}

func TestEveryListServesThePageItsContractDeclares(t *testing.T) {
	f := newFixtureWithStore(t, func(st *store.Store, d *Deps) {
		d.Catalog = catalog.NewService(st.Catalog(), nil, st.Catalog()) // mounts /audit-logs
		d.Webhooks = st.Webhooks()
	})
	admin := f.seedAdmin()

	// Every operation seeds past its bound; the largest is 1000, so 1001 rows
	// of the resource are enough for the others too.
	didID, _ := campaignDID(t, f.st, "95031", false)
	camp := f.createCampaign(admin, didID, nil)
	rows := make([]map[string]any, 1001)
	for i := range rows {
		rows[i] = map[string]any{"number": fmt.Sprintf("1380000%04d", i)} // 13800000000..13800001000
	}
	imported := f.post(admin, "/campaigns/"+camp.ID+"/contacts", map[string]any{"contacts": rows})
	if imported.status != http.StatusOK && imported.status != http.StatusCreated {
		t.Fatalf("import 1001 contacts: %d %.200s", imported.status, imported.body)
	}
	f.exec(`INSERT INTO campaign_attempts (id, campaign_id, campaign_contact_id, number_e164, call_id, leg_id,
	                                       state, outcome, started_at, finished_at)
	        SELECT gen_random_uuid(), c.campaign_id, c.id, c.number_e164, ids.call_id::uuid, gen_random_uuid(),
	               'FINISHED', 'NO_ANSWER', now() - (ids.n * interval '1 second'), now() - (ids.n * interval '1 second')
	        FROM (SELECT id, campaign_id, number_e164, row_number() OVER (ORDER BY number_e164) AS n
	              FROM campaign_contacts WHERE campaign_id = $1) c
	        JOIN (SELECT x AS call_id, row_number() OVER () AS n FROM unnest($2::text[]) AS x) ids ON ids.n = c.n`,
		camp.ID, uuidV7s(1001))
	for i := 0; i < 201; i++ {
		f.createCampaign(admin, didID, func(b map[string]any) { b["name"] = fmt.Sprintf("Campaign %03d", i) })
	}
	// Rows written in one statement share a timestamp, on purpose: the lists
	// break the tie by id, and the byte-identical check below pins it.
	f.exec(`INSERT INTO contacts (id, phone_number, name)
	        SELECT gen_random_uuid(), '+86138001' || lpad(n::text, 5, '0'), 'Contact ' || n FROM generate_series(1, 201) n`)
	f.exec(`INSERT INTO dnc_numbers (number_e164, source)
	        SELECT '+86138002' || lpad(n::text, 5, '0'), 'MANUAL' FROM generate_series(1, 201) n`)
	// Past the 100 the API admits (store.MaxTestNumbers): the bound under test
	// is the page, and the page is asked for what the table holds.
	f.exec(`INSERT INTO test_numbers (number_e164)
	        SELECT '+86138003' || lpad(n::text, 5, '0') FROM generate_series(1, 201) n`)
	f.exec(`INSERT INTO callbacks (id, phone_number, message)
	        SELECT x::uuid, '+86138004' || lpad(row_number() OVER ()::text, 5, '0'), 'call back' FROM unnest($1::text[]) x`,
		uuidV7s(201))
	f.exec(`INSERT INTO cdrs (call_id, call_type, from_number, to_number, started_at, ended_at, status,
	                          primary_agent_id, agent_ids)
	        SELECT x::uuid, 'INBOUND', '1380005' || lpad(row_number() OVER ()::text, 4, '0'), '95001',
	               now() - (row_number() OVER () * interval '1 minute') - interval '1 minute',
	               now() - (row_number() OVER () * interval '1 minute'), 'ANSWERED', $2, ARRAY[$2]::uuid[]
	        FROM unnest($1::text[]) x`, uuidV7s(201), f.agent.agentID)
	f.exec(`INSERT INTO audit_logs (action, target_kind, target_id)
	        SELECT 'test.seed', 'row', n::text FROM generate_series(1, 201) n`)
	transcriptCall := uuid.Must(uuid.NewV7())
	f.exec(`INSERT INTO transcripts (call_id, seq, occurred_at, speaker, kind, content)
	        SELECT $1, n, now(), 'CUSTOMER', 'TEXT', jsonb_build_object('text', 'line ' || n)
	        FROM generate_series(1, 1001) n`, transcriptCall)
	subscription := uuid.Must(uuid.NewV7())
	f.exec(`INSERT INTO webhook_subscriptions (subscription_id, name, url) VALUES ($1, 'seed', 'https://example.invalid/hook')`,
		subscription)
	f.exec(`INSERT INTO webhook_deliveries (delivery_id, subscription_id, call_id, payload)
	        SELECT gen_random_uuid(), $1, x::uuid, '{}'::jsonb FROM unnest($2::text[]) x`, subscription, uuidV7s(201))

	// Where each operation is asked, and as whom. The agent's own calls are
	// the agent's: a key reaches them only acting for that agent.
	asked := map[string]listSeed{
		"listCampaignContacts":  {path: "/campaigns/" + camp.ID + "/contacts", cookie: admin},
		"listCampaignAttempts":  {path: "/campaigns/" + camp.ID + "/attempts", cookie: admin},
		"listCampaigns":         {path: "/campaigns", cookie: admin},
		"listContacts":          {path: "/contacts", cookie: admin},
		"listDncNumbers":        {path: "/dnc-numbers", cookie: admin},
		"listTestNumbers":       {path: "/test-numbers", cookie: admin},
		"listCallbacks":         {path: "/callbacks", cookie: admin},
		"listCDRs":              {path: "/cdrs", cookie: admin, extra: []string{"history:read:all"}},
		"listMyCDRs":            {path: "/cdrs/mine", cookie: f.agent.cookie, extra: []string{"agent:act"}, actAs: f.agent.agentID.String()},
		"listAuditLogs":         {path: "/audit-logs", cookie: admin},
		"getCallTranscript":     {path: "/calls/" + transcriptCall.String() + "/transcript", cookie: admin, extra: []string{"history:read:all"}},
		"listWebhookDeliveries": {path: "/webhook-subscriptions/" + subscription.String() + "/deliveries", cookie: admin},
	}

	lists := contractBoundedLists(t)
	declared := make([]string, len(lists))
	for i, l := range lists {
		declared[i] = l.operationID
	}
	for _, l := range lists {
		if _, ok := asked[l.operationID]; !ok {
			t.Errorf("%s declares a limit maximum of %d and this test seeds nothing for it", l.operationID, l.max)
		}
	}
	for id := range asked {
		if !slices.Contains(declared, id) {
			t.Errorf("%s is seeded here but the contract declares no limit maximum for it", id)
		}
	}
	if t.Failed() {
		return
	}

	for _, l := range lists {
		seed := asked[l.operationID]
		_, secret := f.issueKey(admin, append(slices.Clone(l.scopes), seed.extra...)...)
		t.Run(l.operationID, func(t *testing.T) {
			f := f.in(t)
			get := func(bearer bool, limit string) reply {
				c := call{method: http.MethodGet, path: seed.path + "?limit=" + limit}
				if bearer {
					c.bearer, c.actAs = secret, seed.actAs
				} else {
					c.cookie = seed.cookie
				}
				return f.do(c)
			}
			rowsOf := func(r reply) int {
				var page struct {
					Items []json.RawMessage `json:"items"`
				}
				if err := json.Unmarshal(r.body, &page); err != nil {
					t.Fatalf("not a page: %v: %.200s", err, r.body)
				}
				return len(page.Items)
			}
			refused := func(r reply) {
				t.Helper()
				var e struct {
					Error struct {
						Code   string         `json:"code"`
						Params map[string]any `json:"params"`
					} `json:"error"`
				}
				if r.status != http.StatusBadRequest || json.Unmarshal(r.body, &e) != nil ||
					e.Error.Code != string(CodeValidationFailed) || e.Error.Params["field"] != "limit" {
					t.Fatalf("want 400 VALIDATION_FAILED naming limit, got %d %.200s", r.status, r.body)
				}
			}

			for _, who := range []string{"session", "key"} {
				isKey := who == "key"
				atBound := get(isKey, fmt.Sprint(l.max))
				if atBound.status != http.StatusOK || rowsOf(atBound) != l.max {
					t.Errorf("%s: limit=%d: %d with %d rows, want 200 with exactly %d", who, l.max, atBound.status, rowsOf(atBound), l.max)
				}
				for _, above := range []int{l.max + 1, 1_000_000} {
					r := get(isKey, fmt.Sprint(above))
					if r.status == http.StatusOK {
						t.Errorf("%s: limit=%d answered 200 with %d rows, want 400", who, above, rowsOf(r))
						continue
					}
					refused(r)
				}
				refused(get(isKey, "-1"))
				zero := get(isKey, "0")
				if l.min > 0 {
					refused(zero) // a declared minimum of 1: zero is outside the schema
				} else if zero.status != http.StatusOK || rowsOf(zero) != l.def {
					t.Errorf("%s: limit=0: %d with %d rows, want 200 with the default page of %d", who, zero.status, rowsOf(zero), l.def)
				}
			}

			// One answer for both credentials: the same page of the same rows.
			bySession, byKey := get(false, fmt.Sprint(l.max)), get(true, fmt.Sprint(l.max))
			if bySession.status != byKey.status || !bytes.Equal(bySession.body, byKey.body) {
				t.Errorf("a session and a key with %v are answered differently at the bound", l.scopes)
			}

			// A page is a window onto one order, whatever its size: the rows of
			// a small page are the first rows of a large one, and walking the
			// list by offset meets every row once. Rows that tie on the sort
			// key (several seeded above are written in one statement) only
			// keep to that if the query breaks the tie.
			itemsOf := func(r reply) []string {
				var page struct {
					Items []json.RawMessage `json:"items"`
				}
				if err := json.Unmarshal(r.body, &page); err != nil {
					t.Fatalf("not a page: %v: %.200s", err, r.body)
				}
				out := make([]string, len(page.Items))
				for i, it := range page.Items {
					out[i] = string(it)
				}
				return out
			}
			large := itemsOf(bySession)
			for _, size := range []int{7, 50} {
				small := itemsOf(get(false, fmt.Sprint(size)))
				if !slices.Equal(small, large[:size]) {
					t.Errorf("limit=%d is not the first %d rows of limit=%d", size, size, l.max)
				}
			}
			if l.operationID == "getCallTranscript" || l.operationID == "listWebhookDeliveries" {
				return // no offset to walk: the first check covers these
			}
			seen := map[string]bool{}
			for offset := 0; ; offset += 50 {
				r := f.do(call{method: http.MethodGet, path: fmt.Sprintf("%s?limit=50&offset=%d", seed.path, offset), cookie: seed.cookie})
				if r.status != http.StatusOK {
					t.Fatalf("offset=%d: %d %.200s", offset, r.status, r.body)
				}
				page := itemsOf(r)
				for _, it := range page {
					if seen[it] {
						t.Fatalf("offset=%d repeats a row of an earlier page: %.120s", offset, it)
					}
					seen[it] = true
				}
				if len(page) < 50 {
					break
				}
			}
			if len(seen) < 201 {
				t.Errorf("walking the list by offset met %d rows, want at least 201", len(seen))
			}
		})
	}
}
