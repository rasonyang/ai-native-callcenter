// SPDX-License-Identifier: Apache-2.0

package httpapi

// The call-record and callback listings and the two exports take only the
// values their enum filters declare (#845), and a date-time query parameter
// only an RFC 3339 instant with an offset (#720), on a database that holds
// rows in every status, so an empty answer is never the table's doing.
//
// Needs a real server (AICC_TEST_DATABASE_URL).

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/config"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// filterFixture is a server in Asia/Shanghai holding 300 finished calls in
// every status of the contract's CDRStatus, inbound, outbound and internal,
// abandoned ones among the unanswered, a seventh of them the agent's; and
// callbacks in every status of CallbackStatus, a different number of each.
type filterFixture struct {
	*fixture
	admin string
	zone  *time.Location
	// calls and mine count the seeded calls by status, all of them and the
	// agent's; callbacks counts the callbacks by status.
	calls, mine, callbacks map[string]int
	total, mineTotal       int
}

func newFilterFixture(t *testing.T) *filterFixture {
	t.Helper()
	zone, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	f := newFixtureWithConfig(t, func(c *config.Config) { c.TimeZone = zone },
		func(st *store.Store, d *Deps) {
			d.Catalog = catalog.NewService(st.Catalog(), nil, st.Catalog()) // mounts /audit-logs
		})
	e := &filterFixture{fixture: f, admin: f.seedAdmin(), zone: zone,
		calls: map[string]int{}, mine: map[string]int{}, callbacks: map[string]int{}}

	var (
		ids, callTypes, statuses, missed []string
		starts                           []time.Time
		agents                           []*uuid.UUID
	)
	first := time.Date(2026, time.December, 1, 0, 0, 0, 0, zone)
	for n := range 300 {
		callType, status, missedReason := "", "", ""
		switch n % 10 {
		case 0, 1, 2, 3:
			callType, status = []string{"INBOUND", "OUTBOUND", "INTERNAL"}[n%3], store.CDRStatusAnswered
		case 4: // abandoned: the caller hung up before anybody answered
			callType, status = "INBOUND", store.CDRStatusNoAnswer
			missedReason = []string{"ABANDONED_WAITING", "SHORT_ABANDONED", "ABANDONED_RINGING"}[n%3]
		case 5:
			callType, status = "OUTBOUND", store.CDRStatusNoAnswer
		case 6, 7:
			callType, status = "OUTBOUND", store.CDRStatusBusy
		case 8:
			callType, status = "INTERNAL", store.CDRStatusFailed
		case 9:
			callType, status = "OUTBOUND", store.CDRStatusFailed
		}
		var agent *uuid.UUID
		if n%7 == 0 {
			agent = &f.agent.agentID
			e.mine[status]++
			e.mineTotal++
		}
		e.calls[status]++
		e.total++
		ids = append(ids, uuid.Must(uuid.NewV7()).String())
		callTypes, statuses, missed = append(callTypes, callType), append(statuses, status), append(missed, missedReason)
		starts = append(starts, first.Add(time.Duration(n)*7*time.Minute))
		agents = append(agents, agent)
	}
	f.exec(`INSERT INTO cdrs (call_id, call_type, from_number, to_number, did, started_at, ended_at, status,
	                          missed_reason, hangup_cause, primary_agent_id, agent_ids)
	        SELECT x.id::uuid, x.call_type, '1380013' || lpad(x.n::text, 4, '0'), '95001', '95001',
	               x.started_at, x.started_at + interval '30 seconds', x.status, NULLIF(x.missed, ''),
	               'NORMAL_CLEARING', x.agent, CASE WHEN x.agent IS NULL THEN '{}' ELSE ARRAY[x.agent] END
	        FROM unnest($1::text[], $2::text[], $3::text[], $4::text[], $5::timestamptz[], $6::uuid[])
	             WITH ORDINALITY AS x(id, call_type, status, missed, started_at, agent, n)`,
		ids, callTypes, statuses, missed, starts, agents)

	for i, status := range api.QueryEnumsByRoute["GET /callbacks"]["status"] {
		n := i + 2
		e.callbacks[status] = n
		f.exec(`INSERT INTO callbacks (id, phone_number, message, status, handled_by)
		        SELECT x::uuid, '1390013' || lpad(row_number() OVER ()::text, 4, '0'), 'call back', $2::text,
		               CASE WHEN $2::text <> 'OPEN' THEN $3::uuid END
		        FROM unnest($1::text[]) x`, uuidV7s(n), status, f.agent.userID)
	}
	return e
}

// filteredRows is what an operation answered for one filter: the status of
// every row it selected, the total it reported (lists) and the header row
// (exports).
type filteredRows struct {
	statuses []string
	total    int
	header   []string
}

// filteredOperation is one of the five operations #845 is about, and how to
// read its answer.
type filteredOperation struct {
	route, path string
	cookie      string
	base        url.Values // what every request carries: an export's window
	read        func(t *testing.T, r reply) filteredRows
	// counts is what each status selects; all is the unfiltered count.
	counts map[string]int
	all    int
}

func (e *filterFixture) operations(t *testing.T) []filteredOperation {
	t.Helper()
	window := url.Values{
		"from": {time.Date(2026, time.December, 1, 0, 0, 0, 0, e.zone).Format(time.RFC3339)},
		"to":   {time.Date(2026, time.December, 3, 0, 0, 0, 0, e.zone).Format(time.RFC3339)},
	}
	list := func(t *testing.T, r reply) filteredRows {
		t.Helper()
		var page struct {
			Items []struct {
				Status string `json:"status"`
			} `json:"items"`
			Total int `json:"total"`
		}
		if r.status != http.StatusOK || json.Unmarshal(r.body, &page) != nil {
			t.Fatalf("want a 200 page, got %d %.300s", r.status, r.body)
		}
		out := filteredRows{total: page.Total}
		for _, it := range page.Items {
			out.statuses = append(out.statuses, it.Status)
		}
		return out
	}
	file := func(t *testing.T, rows [][]string) filteredRows {
		t.Helper()
		out := filteredRows{header: rows[0], total: -1}
		for _, row := range rows[1:] {
			out.statuses = append(out.statuses, row[6]) // the status column
		}
		return out
	}
	return []filteredOperation{
		{route: "GET /cdrs", path: "/cdrs", cookie: e.admin, read: list, counts: e.calls, all: e.total},
		{route: "GET /cdrs/mine", path: "/cdrs/mine", cookie: e.agent.cookie, read: list, counts: e.mine, all: e.mineTotal},
		{route: "GET /callbacks", path: "/callbacks", cookie: e.admin, read: list, counts: e.callbacks,
			all: sum(e.callbacks)},
		{route: "GET /cdrs/export", path: "/cdrs/export", cookie: e.admin, base: window, counts: e.calls, all: e.total,
			read: func(t *testing.T, r reply) filteredRows { return file(t, records(t, r)) }},
		{route: "GET /cdrs/recordings/export", path: "/cdrs/recordings/export", cookie: e.admin, base: window,
			counts: e.calls, all: e.total,
			read: func(t *testing.T, r reply) filteredRows {
				_, files := zipEntries(t, r)
				return file(t, records(t, reply{status: http.StatusOK, body: files["calls.csv"]}))
			}},
	}
}

func sum(counts map[string]int) int {
	n := 0
	for _, v := range counts {
		n += v
	}
	return n
}

// get asks an operation with its base and the given filter, once.
func (e *filterFixture) get(t *testing.T, op filteredOperation, filter url.Values, page ...string) reply {
	t.Helper()
	q := url.Values{}
	maps.Copy(q, op.base)
	maps.Copy(q, filter)
	if len(page) == 2 {
		q.Set("limit", page[0])
		q.Set("offset", page[1])
	}
	return e.in(t).do(call{method: http.MethodGet, path: op.path + "?" + q.Encode(), cookie: op.cookie})
}

// rows is every row an operation selects for the filter: a list paged
// through at its largest page, an export read whole.
func (e *filterFixture) rows(t *testing.T, op filteredOperation, filter url.Values) filteredRows {
	t.Helper()
	if op.base != nil {
		return op.read(t, e.get(t, op, filter))
	}
	var all filteredRows
	for offset := 0; ; offset += 200 {
		got := op.read(t, e.get(t, op, filter, "200", strconv.Itoa(offset)))
		if offset == 0 {
			all.total = got.total
		}
		all.statuses = append(all.statuses, got.statuses...)
		if len(got.statuses) < 200 {
			return all
		}
	}
}

// For each enum query parameter of the five operations, read from the
// generated table so a value or a parameter the contract adds is covered:
// every declared value answers 200 with exactly its rows; every value outside
// the enum answers 400 naming the parameter, never an empty page or file.
func TestTheCallRecordAndCallbackFiltersTakeOnlyTheirEnum(t *testing.T) {
	e := newFilterFixture(t)
	for _, op := range e.operations(t) {
		params := api.QueryEnumsByRoute[op.route]
		if len(params) == 0 {
			t.Fatalf("%s has no enum query parameter in the generated table", op.route)
		}
		t.Run(op.route, func(t *testing.T) {
			// Unfiltered, and with an empty value (no filter, as the
			// contract says of an omitted one): every row.
			for _, filter := range []url.Values{{}, {"status": {""}}} {
				got := e.rows(t, op, filter)
				if len(got.statuses) != op.all || (got.total >= 0 && got.total != op.all) {
					t.Errorf("?%s: %d rows, total %d; want all %d", filter.Encode(), len(got.statuses), got.total, op.all)
				}
			}
			for _, name := range slices.Sorted(maps.Keys(params)) {
				values := params[name]
				for _, v := range values {
					got := e.rows(t, op, url.Values{name: {v}})
					switch name {
					case "status":
						want := op.counts[v]
						if want == 0 {
							t.Errorf("no seeded row has %s %s: seed one, or this check proves nothing", name, v)
						}
						if len(got.statuses) != want || (got.total >= 0 && got.total != want) {
							t.Errorf("%s=%s: %d rows, total %d; want %d", name, v, len(got.statuses), got.total, want)
						}
						for _, s := range got.statuses {
							if s != v {
								t.Errorf("%s=%s selected a row in %s", name, v, s)
								break
							}
						}
					case "language":
						if len(got.header) == 0 || got.header[0] != cdrExportHeaders[v][0] {
							t.Errorf("%s=%s: header %q, want the %s header row", name, v, got.header, v)
						}
						if len(got.statuses) != op.all {
							t.Errorf("%s=%s: %d rows, want all %d", name, v, len(got.statuses), op.all)
						}
					default:
						t.Errorf("%s: no check for the enum parameter %s: add one here", op.route, name)
					}
				}
				for _, bad := range outsideTheEnum(t, op.route+" "+name, values) {
					r := e.get(t, op, url.Values{name: {bad}})
					var refusal paramRefusal
					if r.status != http.StatusBadRequest || json.Unmarshal(r.body, &refusal) != nil ||
						refusal.Error.Code != string(CodeValidationFailed) ||
						refusal.Error.Params["field"] != name || refusal.Error.Params["rule"] != unknownValueRule(name) {
						t.Errorf("%s=%q: %d %.200s; want 400 VALIDATION_FAILED naming %s", name, bad, r.status, r.body, name)
					}
					if d := r.header.Get("Content-Disposition"); d != "" {
						t.Errorf("%s=%q: the refusal is a file: %s", name, bad, d)
					}
				}
			}
		})
	}
}

// #720's calls: started (Asia/Shanghai) at 00:00:05, 09:30, 09:31, 10:00 and
// 10:05 on 2026-12-01 and at 09:00 on 2026-12-02. Read as UTC midnight, 08:00
// there, a bare date would miss the first call and hold the second day's. It is
// refused, and the day's instants select exactly its five calls.
func TestABareDateIsRefusedWhereTheContractSaysDateTime(t *testing.T) {
	zone, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	f := newFixtureWithConfig(t, func(c *config.Config) { c.TimeZone = zone })
	admin := f.seedAdmin()
	december1 := map[string]bool{}
	for _, at := range []string{"2026-12-01 00:00:05", "2026-12-01 09:30:00", "2026-12-01 09:31:00",
		"2026-12-01 10:00:00", "2026-12-01 10:05:00", "2026-12-02 09:00:00"} {
		started, err := time.ParseInLocation(time.DateTime, at, zone)
		if err != nil {
			t.Fatal(err)
		}
		id := uuid.Must(uuid.NewV7())
		if err := f.st.Ledger().InsertCDR(t.Context(), store.CDR{
			CallID: id, StartedAt: started, AnsweredAt: started.Add(3 * time.Second), EndedAt: started.Add(time.Minute),
			CallType: "INBOUND", Status: store.CDRStatusAnswered, FromNumber: "13700137000", ToNumber: "95001",
			HangupCause: "NORMAL_CLEARING", BillSec: 57, TalkSec: 57, TotalSec: 60,
		}); err != nil {
			t.Fatalf("InsertCDR(%s): %v", at, err)
		}
		if strings.HasPrefix(at, "2026-12-01") {
			december1[id.String()] = true
		}
	}
	get := func(t *testing.T, path string) reply {
		t.Helper()
		return f.in(t).do(call{method: http.MethodGet, path: path, cookie: admin})
	}
	refused := func(t *testing.T, r reply, field string) {
		t.Helper()
		var refusal paramRefusal
		if r.status != http.StatusBadRequest || json.Unmarshal(r.body, &refusal) != nil ||
			refusal.Error.Code != string(CodeValidationFailed) || refusal.Error.Params["field"] != field {
			t.Fatalf("want 400 VALIDATION_FAILED naming %s, got %d %.300s", field, r.status, r.body)
		}
		if d := r.header.Get("Content-Disposition"); d != "" {
			t.Errorf("the refusal is a file: %s", d)
		}
	}

	t.Run("a bare date on the export", func(t *testing.T) {
		refused(t, get(t, "/cdrs/export?from=2026-12-01&to=2026-12-02"), "from")
	})
	t.Run("a bare date on the list", func(t *testing.T) {
		refused(t, get(t, "/cdrs?from=2026-12-01"), "from")
	})
	t.Run("a bare date as to alone", func(t *testing.T) {
		refused(t, get(t, "/cdrs?to=2026-12-02"), "to")
		refused(t, get(t, "/cdrs/export?from=2026-11-30T16:00:00Z&to=2026-12-02"), "to")
	})
	t.Run("a missing from on the export says it is required", func(t *testing.T) {
		r := get(t, "/cdrs/export?to=2026-12-01T16:00:00Z")
		refused(t, r, "from")
		var refusal paramRefusal
		_ = json.Unmarshal(r.body, &refusal)
		if refusal.Error.Message != "from is required" {
			t.Errorf("message = %q, want \"from is required\"", refusal.Error.Message)
		}
	})
	t.Run("December 1st in the deployment's zone, as instants", func(t *testing.T) {
		const day = "from=2026-11-30T16:00:00Z&to=2026-12-01T16:00:00Z"
		r := get(t, "/cdrs?"+day)
		var page struct {
			Items []struct {
				CallID string `json:"callId"`
			} `json:"items"`
			Total int `json:"total"`
		}
		if r.status != http.StatusOK || json.Unmarshal(r.body, &page) != nil {
			t.Fatalf("GET /cdrs?%s = %d %.300s", day, r.status, r.body)
		}
		got := map[string]bool{}
		for _, it := range page.Items {
			got[it.CallID] = true
		}
		if page.Total != 5 || !maps.Equal(got, december1) {
			t.Errorf("the list holds %d calls (total %d), want exactly the five of December 1st", len(got), page.Total)
		}

		r = get(t, "/cdrs/export?"+day)
		rows := records(t, r)
		file := map[string]bool{}
		for _, row := range rows[1:] {
			file[row[0]] = true
		}
		if !maps.Equal(file, december1) {
			t.Errorf("the file holds %d calls, want exactly the five of December 1st: %v", len(file), rows[1:])
		}
		if d := r.header.Get("Content-Disposition"); !strings.Contains(d, "calls-20261201-20261201.csv") {
			t.Errorf("Content-Disposition = %q, want the file named for December 1st", d)
		}
	})
}

// Every date-time query parameter the contract declares, on every operation,
// through the real handlers: a bare date is refused naming it, and an RFC
// 3339 instant with an offset is served.
func TestEveryDateTimeQueryParameterTakesAnInstantAndNotADate(t *testing.T) {
	e := newFilterFixture(t)
	// The agent's own operations are asked by the agent; everything else by
	// the administrator.
	asAgent := map[string]bool{"GET /cdrs/mine": true, "GET /reports/me": true}
	valid := map[string]string{"from": "2026-11-30T16:00:00Z", "to": "2026-12-01T16:00:00+00:00"}
	fractional := map[string]string{"from": "2026-11-30T16:00:00.250Z", "to": "2026-12-02T00:00:00.5+08:00"}
	didID, _ := campaignDID(t, e.st, "95099", false)
	campaignID := e.createCampaign(e.admin, didID, nil).ID
	found := 0
	for _, op := range contractQueryOperations(t) {
		var names []string
		for _, p := range op.params {
			if p.in == "query" && p.format == "date-time" {
				names = append(names, p.name)
			}
		}
		if len(names) == 0 {
			continue
		}
		method, path, _ := strings.Cut(op.route, " ")
		path = strings.ReplaceAll(path, "{campaignId}", campaignID)
		if method != http.MethodGet || strings.Contains(path, "{") {
			t.Fatalf("%s: this test asks GET operations of no path parameter but campaignId; teach it this one", op.route)
		}
		cookie := e.admin
		if asAgent[op.route] {
			cookie = e.agent.cookie
		}
		for _, name := range names {
			found++
			t.Run(op.route+"?"+name, func(t *testing.T) {
				f := e.in(t)
				ask := func(value string) reply {
					q := url.Values{}
					for _, other := range names {
						v, ok := valid[other]
						if !ok {
							t.Fatalf("%s: no valid value is known for %s", op.route, other)
						}
						q.Set(other, v)
					}
					q.Set(name, value)
					return f.do(call{method: method, path: path + "?" + q.Encode(), cookie: cookie})
				}
				r := ask("2026-12-01")
				var refusal paramRefusal
				if r.status != http.StatusBadRequest || json.Unmarshal(r.body, &refusal) != nil ||
					refusal.Error.Code != string(CodeValidationFailed) || refusal.Error.Params["field"] != name {
					t.Errorf("%s=2026-12-01: %d %.200s; want 400 VALIDATION_FAILED naming %s", name, r.status, r.body, name)
				}
				for _, instant := range []string{valid[name], fractional[name]} {
					if r := ask(instant); r.status != http.StatusOK {
						t.Errorf("%s=%s: %d %.200s; want 200", name, instant, r.status, r.body)
					}
				}
			})
		}
	}
	if found == 0 {
		t.Fatal("the contract declares no date-time query parameter: this test reads it wrongly")
	}
}
