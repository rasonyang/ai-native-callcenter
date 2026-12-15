// SPDX-License-Identifier: Apache-2.0

package httpapi

// listCDRs, exportCDRs and exportCDRRecordings accept the same repeatable
// leadIntent filter and select the same rows: alone, with several values, and
// combined with campaignId, status and billSecMin. A value outside the enum is
// the contract's 400, never an empty list or file. The lead read is the
// effective campaign_attempts.lead_intent the CSV lead column carries, so a
// machine verdict that withdrew a declared HIGH excludes the call from HIGH
// and includes it in NONE.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/config"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

type leadIntentAPICall struct {
	id         uuid.UUID
	startedAt  time.Time
	campaign   string
	campaignID string
	leadIntent string
	status     string
	billSec    int
}

type leadIntentAPIFixture struct {
	*fixture
	admin     string
	zone      *time.Location
	campaigns map[string]uuid.UUID
	calls     []leadIntentAPICall
}

func (e *leadIntentAPIFixture) in(t *testing.T) *leadIntentAPIFixture {
	g := *e
	g.fixture = e.fixture.in(t)
	return &g
}

func newLeadIntentAPIFixture(t *testing.T) *leadIntentAPIFixture {
	t.Helper()
	zone, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	f := newFixtureWithConfig(t, func(c *config.Config) {
		c.TimeZone = zone
		c.DefaultCountryCode = "86"
	})
	e := &leadIntentAPIFixture{fixture: f, admin: f.seedAdmin(), zone: zone,
		campaigns: map[string]uuid.UUID{"A": uuid.Must(uuid.NewV7()), "B": uuid.Must(uuid.NewV7())}}

	didID := uuid.Must(uuid.NewV7())
	f.exec(`INSERT INTO dids (id, number, language, allow_inbound, allow_outbound)
	        VALUES ($1, '95099', 'en', false, true)`, didID)
	for _, name := range []string{"A", "B"} {
		f.exec(`INSERT INTO campaigns (id, name, did_id, time_zone, calling_window, max_concurrent,
		                              ring_timeout_sec, retry_policy)
		        VALUES ($1, $2, $3, 'Asia/Shanghai', '{}', 1, 30, '{}')`,
			e.campaigns[name], "Lead intent "+name, didID)
	}

	base := time.Date(2026, time.December, 10, 10, 0, 0, 0, zone)
	defs := []struct {
		campaign, lead, declared, verdict, status string
		billSec                                   int
		callType                                  string
	}{
		{"A", "HIGH", "", "", store.CDRStatusAnswered, 90, "OUTBOUND"},
		{"A", "HIGH", "", "", store.CDRStatusNoAnswer, 0, "OUTBOUND"},
		{"A", "MEDIUM", "", "", store.CDRStatusAnswered, 30, "OUTBOUND"},
		{"A", "NONE", "HIGH", "MACHINE", store.CDRStatusAnswered, 120, "OUTBOUND"},
		{"A", "", "", "", store.CDRStatusAnswered, 60, "OUTBOUND"},
		{"B", "HIGH", "", "", store.CDRStatusAnswered, 70, "OUTBOUND"},
		{"B", "MEDIUM", "", "", store.CDRStatusBusy, 0, "OUTBOUND"},
		{"B", "LOW", "", "", store.CDRStatusAnswered, 20, "OUTBOUND"},
		{"B", "DO_NOT_CALL", "", "", store.CDRStatusAnswered, 200, "OUTBOUND"},
		{"B", "NONE", "", "", store.CDRStatusBusy, 0, "OUTBOUND"},
		{"", "", "", "", store.CDRStatusAnswered, 300, "INBOUND"},
		{"", "", "", "", store.CDRStatusAnswered, 10, "INTERNAL"},
	}
	for i, d := range defs {
		started := base.Add(time.Duration(i) * time.Minute)
		id := uuid.Must(uuid.NewV7())
		fromNumber, toNumber, did := "1001", "1002", "95001"
		if d.callType == "OUTBOUND" {
			fromNumber, toNumber, did = "95099", fmt.Sprintf("+8613%02d%07d", 90, i), "95099"
		} else if d.callType == "INBOUND" {
			fromNumber, toNumber, did = "+8613800138000", "95001", "95001"
		}
		var campaignArg any
		campaignID := ""
		if d.campaign != "" {
			cid := e.campaigns[d.campaign]
			campaignArg, campaignID = cid, cid.String()
			number := toNumber
			contactID, attemptID, legID := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
			f.exec(`INSERT INTO campaign_contacts (id, campaign_id, number_e164, number_raw, status, attempts, last_outcome)
			        VALUES ($1, $2, $3, $3, 'DONE', 1, 'ANSWERED')`,
				contactID, cid, number)
			f.exec(`INSERT INTO campaign_attempts (id, campaign_id, campaign_contact_id, number_e164, call_id,
			                                      leg_id, state, outcome, started_at, finished_at, talk_sec,
			                                      lead_intent, declared_lead_intent, lead_verdict, lead_verdict_reason,
			                                      lead_judge_deadline_at)
			        VALUES ($1, $2, $3, $4, $5, $6, 'FINISHED', 'ANSWERED', $7::timestamptz,
			                $7::timestamptz + interval '30 seconds', 0,
			                NULLIF($8::text, ''), NULLIF($9::text, ''), NULLIF($10::text, ''),
			                CASE WHEN $9::text = '' THEN NULL ELSE 'synthetic verdict' END,
			                CASE WHEN $9::text = '' THEN NULL ELSE $7::timestamptz + interval '30 seconds' END)`,
				attemptID, cid, contactID, number, id, legID, started, d.lead, d.declared, d.verdict)
		}
		f.exec(`INSERT INTO cdrs (call_id, started_at, answered_at, ended_at, call_type, from_number, to_number, did,
		                         status, hangup_cause, bill_sec, talk_sec, total_sec, campaign_id)
		        VALUES ($1, $2::timestamptz,
		                CASE WHEN $3 = 'ANSWERED' THEN $2::timestamptz + interval '5 seconds' ELSE NULL END,
		                $2::timestamptz + interval '30 seconds' + $4::int * interval '1 second',
		                $5, $6, $7, $8, $3, 'NORMAL_CLEARING', $4, $4, $4 + 25, $9::uuid)`,
			id, started, d.status, d.billSec, d.callType, fromNumber, toNumber, did, campaignArg)
		e.calls = append(e.calls, leadIntentAPICall{
			id: id, startedAt: started, campaign: d.campaign, campaignID: campaignID,
			leadIntent: d.lead, status: d.status, billSec: d.billSec,
		})
	}
	return e
}

func (e *leadIntentAPIFixture) day(y int, m time.Month, d int) string {
	return time.Date(y, m, d, 0, 0, 0, 0, e.zone).Format(time.RFC3339)
}

func (e *leadIntentAPIFixture) expected(campaignID, status string, billMin int, leads []string) []string {
	var matched []leadIntentAPICall
	for _, call := range e.calls {
		if campaignID != "" && call.campaignID != campaignID {
			continue
		}
		if status != "" && call.status != status {
			continue
		}
		if billMin > 0 && call.billSec < billMin {
			continue
		}
		if len(leads) > 0 {
			ok := false
			for _, lead := range leads {
				if lead == "" {
					continue
				}
				if call.leadIntent == lead {
					ok = true
					break
				}
			}
			// An all-empty leadIntent list is no filter, as an empty scalar
			// filter is.
			if (len(leads) == 1 && leads[0] == "") || ok {
				matched = append(matched, call)
			}
			continue
		}
		matched = append(matched, call)
	}
	slices.SortFunc(matched, func(a, b leadIntentAPICall) int {
		if a.startedAt.Equal(b.startedAt) {
			return 0
		}
		if a.startedAt.After(b.startedAt) {
			return -1
		}
		return 1
	})
	out := make([]string, len(matched))
	for i, call := range matched {
		out[i] = call.id.String()
	}
	return out
}

func (e *leadIntentAPIFixture) parseList(t *testing.T, r reply) ([]string, map[string]string, int) {
	t.Helper()
	if r.status != http.StatusOK {
		t.Fatalf("GET /cdrs = %d: %.300s", r.status, r.body)
	}
	var page struct {
		Items []struct {
			CallID     string `json:"callId"`
			LeadIntent string `json:"leadIntent"`
		} `json:"items"`
		Total int `json:"total"`
	}
	if err := json.Unmarshal(r.body, &page); err != nil {
		t.Fatalf("decode CDRList: %v", err)
	}
	ids := make([]string, len(page.Items))
	leads := make(map[string]string, len(page.Items))
	for i, item := range page.Items {
		ids[i] = item.CallID
		leads[item.CallID] = item.LeadIntent
	}
	return ids, leads, page.Total
}

func csvCallIDs(rows [][]string) ([]string, map[string]string) {
	var ids []string
	leads := map[string]string{}
	for _, row := range rows[1:] {
		ids = append(ids, row[0])
		leads[row[0]] = row[13]
	}
	return ids, leads
}

func TestTheLeadIntentFilterOnTheCallRecordsOperations(t *testing.T) {
	e := newLeadIntentAPIFixture(t)
	t.Run("the three operations agree", func(t *testing.T) { testLeadIntentAgreement(t, e.in(t)) })
	t.Run("unknown values are refused", func(t *testing.T) { testUnknownLeadIntentRefused(t, e.in(t)) })
	t.Run("the recordings export audit names the filter", func(t *testing.T) {
		testRecordingsExportAuditLeadIntent(t, e.in(t))
	})
}

func testLeadIntentAgreement(t *testing.T, e *leadIntentAPIFixture) {
	december := url.Values{"from": {e.day(2026, time.December, 1)}, "to": {e.day(2027, time.January, 1)}}
	campaignA, campaignB := e.campaigns["A"].String(), e.campaigns["B"].String()

	cases := []struct {
		name     string
		leads    []string
		campaign string
		status   string
		billMin  int
	}{
		{name: "no filter"},
		{name: "empty leadIntent value", leads: []string{""}},
		{name: "HIGH", leads: []string{"HIGH"}},
		{name: "MEDIUM", leads: []string{"MEDIUM"}},
		{name: "LOW", leads: []string{"LOW"}},
		{name: "NONE", leads: []string{"NONE"}},
		{name: "DO_NOT_CALL", leads: []string{"DO_NOT_CALL"}},
		{name: "HIGH or MEDIUM", leads: []string{"HIGH", "MEDIUM"}},
		{name: "HIGH in campaign A", leads: []string{"HIGH"}, campaign: campaignA},
		{name: "HIGH with status ANSWERED", leads: []string{"HIGH"}, status: store.CDRStatusAnswered},
		{name: "HIGH with billSecMin 60", leads: []string{"HIGH"}, billMin: 60},
		{name: "HIGH or MEDIUM in campaign B, ANSWERED, billSecMin 60",
			leads: []string{"HIGH", "MEDIUM"}, campaign: campaignB, status: store.CDRStatusAnswered, billMin: 60},
		{name: "NONE in campaign B with status BUSY", leads: []string{"NONE"}, campaign: campaignB, status: store.CDRStatusBusy},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := e.expected(tc.campaign, tc.status, tc.billMin, tc.leads)
			if len(want) == 0 {
				t.Fatal("the fixture selects no rows for this case")
			}
			base := url.Values{}
			if tc.campaign != "" {
				base.Set("campaignId", tc.campaign)
			}
			if tc.status != "" {
				base.Set("status", tc.status)
			}
			if tc.billMin > 0 {
				base.Set("billSecMin", strconv.Itoa(tc.billMin))
			}
			for _, lead := range tc.leads {
				base.Add("leadIntent", lead)
			}

			listQuery := url.Values{}
			for k, v := range base {
				listQuery[k] = v
			}
			listQuery.Set("limit", "200")
			r := e.do(call{method: http.MethodGet, path: "/cdrs?" + listQuery.Encode(), cookie: e.admin})
			listIDs, listLeads, total := e.parseList(t, r)
			if !slices.Equal(listIDs, want) || total != len(want) {
				t.Fatalf("list returned %v (total %d), want %v", listIDs, total, want)
			}
			for id, lead := range listLeads {
				if !slices.Contains(want, id) {
					t.Fatalf("list selected an unexpected call %s with lead %q", id, lead)
				}
				if lead != "" {
					// A non-empty lead must be one of the requested values
					// (unless no lead filter was given).
					if len(tc.leads) > 0 && tc.leads[0] != "" && !slices.Contains(tc.leads, lead) {
						t.Errorf("call %s has lead %s, outside the requested %v", id, lead, tc.leads)
					}
				}
			}

			exportQuery := url.Values{}
			for k, v := range base {
				exportQuery[k] = v
			}
			for k, v := range december {
				exportQuery[k] = v
			}
			exportQuery.Set("language", "en")
			r = e.do(call{method: http.MethodGet, path: "/cdrs/export?" + exportQuery.Encode(), cookie: e.admin})
			exportIDs, exportLeads := csvCallIDs(records(t, r))
			if !slices.Equal(exportIDs, want) {
				t.Errorf("export returned %v, want %v", exportIDs, want)
			}
			if !mapsEqual(exportLeads, listLeads) {
				t.Errorf("export lead column = %v, list leadIntent = %v", exportLeads, listLeads)
			}

			recQuery := url.Values{}
			for k, v := range base {
				recQuery[k] = v
			}
			for k, v := range december {
				recQuery[k] = v
			}
			recQuery.Set("language", "en")
			r = e.do(call{method: http.MethodGet, path: "/cdrs/recordings/export?" + recQuery.Encode(), cookie: e.admin})
			_, files := zipEntries(t, r)
			recIDs, recLeads := csvCallIDs(records(t, reply{status: http.StatusOK, body: files["calls.csv"]}))
			if !slices.Equal(recIDs, want) {
				t.Errorf("recordings archive calls.csv returned %v, want %v", recIDs, want)
			}
			if !mapsEqual(recLeads, listLeads) {
				t.Errorf("recordings archive lead column = %v, list leadIntent = %v", recLeads, listLeads)
			}
			manifest := manifestRows(t, files["manifest.csv"])
			manifestIDs := make([]string, len(manifest))
			for i, row := range manifest {
				manifestIDs[i] = row[0]
			}
			if !slices.Equal(manifestIDs, want) {
				t.Errorf("manifest holds %v, want %v", manifestIDs, want)
			}
		})
	}
}

func testRecordingsExportAuditLeadIntent(t *testing.T, e *leadIntentAPIFixture) {
	q := url.Values{
		"from":       {e.day(2026, time.December, 1)},
		"to":         {e.day(2027, time.January, 1)},
		"leadIntent": {"LOW", "DO_NOT_CALL"},
	}
	r := e.do(call{method: http.MethodGet, path: "/cdrs/recordings/export?" + q.Encode(), cookie: e.admin})
	zipEntries(t, r)

	rows, _, err := e.st.Ledger().ListAuditLogs(context.Background(), store.AuditFilter{ActionPrefix: "GET ", Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if !strings.HasSuffix(row.Action, "/cdrs/recordings/export") {
			continue
		}
		filter, _ := row.Detail["filter"].(map[string]any)
		got, _ := filter["leadIntent"].([]any)
		if len(got) == 2 && got[0] == "LOW" && got[1] == "DO_NOT_CALL" {
			return
		}
	}
	t.Fatal("no recordings-export audit row names the leadIntent filter [LOW DO_NOT_CALL]")
}

func testUnknownLeadIntentRefused(t *testing.T, e *leadIntentAPIFixture) {
	december := url.Values{"from": {e.day(2026, time.December, 1)}, "to": {e.day(2027, time.December, 1)}}
	// The window above is deliberately too long; the enum refusal runs before
	// the handler checks the window, so the field named is leadIntent.
	for _, path := range []string{"/cdrs", "/cdrs/export", "/cdrs/recordings/export"} {
		for _, values := range [][]string{{"NOT_A_LEAD"}, {"high"}, {"HIGH", "NOT_A_LEAD"}} {
			t.Run(path+"?"+fmt.Sprint(values), func(t *testing.T) {
				q := url.Values{}
				if path != "/cdrs" {
					for k, v := range december {
						q[k] = v
					}
				}
				q["leadIntent"] = values
				r := e.do(call{method: http.MethodGet, path: path + "?" + q.Encode(), cookie: e.admin})
				if r.status != http.StatusBadRequest {
					t.Fatalf("status = %d, want 400: %.300s", r.status, r.body)
				}
				var refusal struct {
					Error struct {
						Code   string         `json:"code"`
						Params map[string]any `json:"params"`
					} `json:"error"`
				}
				if err := json.Unmarshal(r.body, &refusal); err != nil {
					t.Fatalf("decode refusal: %v", err)
				}
				if refusal.Error.Code != string(CodeValidationFailed) ||
					refusal.Error.Params["field"] != "leadIntent" ||
					refusal.Error.Params["rule"] != "UNKNOWN_INTENT" {
					t.Errorf("refusal = %+v, want VALIDATION_FAILED field leadIntent rule UNKNOWN_INTENT", refusal)
				}
				if d := r.header.Get("Content-Disposition"); d != "" {
					t.Errorf("a refusal carries a file: %s", d)
				}
			})
		}
	}
}
