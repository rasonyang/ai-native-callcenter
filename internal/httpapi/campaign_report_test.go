// SPDX-License-Identifier: Apache-2.0

package httpapi

// GET /campaigns/{campaignId}/report over HTTP, on a real PostgreSQL: the wire
// shape the contract declares, the window a client leaves out or gets wrong, and
// the attempt listing's filters as a client spells them. That the counts are
// right is internal/store's test, on 50,000 attempts.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
	"github.com/rasonyang/ai-native-callcenter/internal/config"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// reportView is the response as the contract spells it.
type reportView struct {
	CampaignID string    `json:"campaignId"`
	From       time.Time `json:"from"`
	To         time.Time `json:"to"`
	TimeZone   string    `json:"timeZone"`
	Days       []struct {
		Date                 string       `json:"date"`
		AttemptsByOutcome    []outcomeRow `json:"attemptsByOutcome"`
		AttemptsByLeadIntent []struct {
			LeadIntent string `json:"leadIntent"`
			Count      int    `json:"count"`
		} `json:"attemptsByLeadIntent"`
	} `json:"days"`
	Unanswered []map[string]any `json:"unanswered"`
	TalkBands  []map[string]any `json:"talkBands"`
	Answered   []map[string]any `json:"answered"`
	Openings   []map[string]any `json:"openings"`
}

func shanghaiReportFixture(t *testing.T) (*fixture, *time.Location) {
	t.Helper()
	zone, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	return newFixtureWithConfig(t, func(c *config.Config) { c.TimeZone = zone }), zone
}

func (f *fixture) report(cookie, campaignID, query string) (reportView, reply) {
	f.t.Helper()
	r := f.do(call{method: http.MethodGet, path: "/campaigns/" + campaignID + "/report" + query, cookie: cookie})
	var v reportView
	if r.status == http.StatusOK {
		if err := json.Unmarshal(r.body, &v); err != nil {
			f.t.Fatalf("decode report: %v: %s", err, r.body)
		}
	}
	return v, r
}

func TestACampaignsReportOverHTTP(t *testing.T) {
	f, zone := shanghaiReportFixture(t)
	admin := f.seedAdmin()
	ctx := context.Background()
	didID, _ := campaignDID(t, f.st, "95099", false)
	c := f.createCampaign(admin, didID, nil)
	cid := uuid.MustParse(c.ID)

	// Without a window: the last seven days, today included, whole days in the
	// deployment's zone, listed though nobody was called.
	y, m, d := time.Now().In(zone).Date()
	empty, r := f.report(admin, c.ID, "")
	if r.status != http.StatusOK {
		t.Fatalf("report of an empty campaign: %d %s", r.status, r.body)
	}
	tomorrow := time.Date(y, m, d+1, 0, 0, 0, 0, zone)
	if !empty.From.Equal(tomorrow.AddDate(0, 0, -7)) || !empty.To.Equal(tomorrow) || empty.TimeZone != "Asia/Shanghai" || empty.CampaignID != c.ID {
		t.Errorf("an unnamed window = %s to %s in %s, want the seven days up to %s", empty.From, empty.To, empty.TimeZone, tomorrow)
	}
	if len(empty.Days) != 7 || empty.Days[6].Date != tomorrow.AddDate(0, 0, -1).Format(time.DateOnly) {
		t.Errorf("days = %+v, want seven, today last", empty.Days)
	}
	if len(empty.Unanswered) != 0 || len(empty.Answered) != 0 || empty.Unanswered == nil || empty.Answered == nil {
		t.Errorf("an empty campaign: unanswered %v, answered %v, want two empty lists", empty.Unanswered, empty.Answered)
	}

	rows := make([]map[string]any, 3)
	for i := range rows {
		rows[i] = map[string]any{"number": fmt.Sprintf("+1201555%04d", 100+i)}
	}
	if r := f.post(admin, "/campaigns/"+c.ID+"/contacts", map[string]any{"contacts": rows}); r.status != http.StatusOK {
		t.Fatalf("import: %d %s", r.status, r.body)
	}
	if r := f.post(admin, "/campaigns/"+c.ID+"/start", nil); r.status != http.StatusOK {
		t.Fatalf("start: %d %s", r.status, r.body)
	}
	contacts, _, err := f.st.Campaigns().ListContacts(ctx, cid, campaign.ContactFilter{Limit: 10})
	if err != nil || len(contacts) != 3 {
		t.Fatalf("contacts: %d %v", len(contacts), err)
	}
	// 1 June 2026, 00:30 in Shanghai: still 31 May in UTC.
	at := time.Date(2026, 6, 1, 0, 30, 0, 0, zone)
	finish := func(ct campaign.Contact, cdr store.CDR) {
		t.Helper()
		a, err := f.st.Attempts().Begin(ctx, ct.ID, at)
		if err != nil {
			t.Fatal(err)
		}
		cdr.CallID, cdr.StartedAt, cdr.CallType, cdr.DID = a.CallID, at, "OUTBOUND", "95099"
		cdr.EndedAt = at.Add(40 * time.Second)
		cdr.Legs = []store.Leg{{Kind: "TRUNK", Label: "customer"}}
		if err := f.st.Ledger().InsertCDR(ctx, cdr); err != nil {
			t.Fatal(err)
		}
	}
	finish(contacts[0], store.CDR{Status: store.CDRStatusBusy, HangupCause: "USER_BUSY", Tech: map[string]any{"sipStatus": 486}})
	finish(contacts[1], store.CDR{Status: store.CDRStatusAnswered, HangupCause: "NORMAL_CLEARING", AnsweredAt: at.Add(5 * time.Second), BotSec: 7,
		Tech: map[string]any{"endedBy": "PEER"}, UserData: map[string]any{"botOpening": "LEFT_DURING"}})
	finish(contacts[2], store.CDR{Status: store.CDRStatusAnswered, HangupCause: "NORMAL_CLEARING", AnsweredAt: at.Add(5 * time.Second), BotSec: 200})

	const day = "?from=2026-05-31T16:00:00Z&to=2026-06-01T16:00:00Z"
	got, r := f.report(admin, c.ID, day)
	if r.status != http.StatusOK || len(got.Days) != 1 || got.Days[0].Date != "2026-06-01" {
		t.Fatalf("report of 1 June: %d %s", r.status, r.body)
	}
	var outcomes, intents []string
	for _, row := range got.Days[0].AttemptsByOutcome {
		outcomes = append(outcomes, row.Outcome)
		if want := map[string]int{"BUSY": 1, "ANSWERED": 2}[row.Outcome]; row.Count != want {
			t.Errorf("1 June %s = %d, want %d", row.Outcome, row.Count, want)
		}
	}
	for _, row := range got.Days[0].AttemptsByLeadIntent {
		intents = append(intents, row.LeadIntent)
	}
	if !slices.Equal(outcomes, asStrings(campaign.AllOutcomes())) || !slices.Equal(intents, asStrings(campaign.AllLeadIntents())) {
		t.Errorf("a day lists %v and %v, want every value once, in the contract's order", outcomes, intents)
	}
	asJSON := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	for what, pair := range map[string][2]string{
		"unanswered": {asJSON(got.Unanswered), `[{"count":1,"hangupCause":"USER_BUSY","outcome":"BUSY","sipStatus":486}]`},
		"answered": {asJSON(got.Answered), `[{"count":1,"endedBy":"PEER","outcome":"ANSWERED","talkBand":{"talkSecMax":10,"talkSecMin":6}},` +
			`{"count":1,"outcome":"ANSWERED","talkBand":{"talkSecMin":121}}]`},
		"openings": {asJSON(got.Openings), `[{"botOpening":"HEARD","count":0},{"botOpening":"LEFT_DURING","count":1},` +
			`{"botOpening":"SPOKEN_OVER","count":0},{"botOpening":"NO_OPENING","count":0},{"count":1}]`},
		"talkBands": {asJSON(got.TalkBands), `[{"talkSecMax":5,"talkSecMin":0},{"talkSecMax":10,"talkSecMin":6},{"talkSecMax":20,"talkSecMin":11},` +
			`{"talkSecMax":30,"talkSecMin":21},{"talkSecMax":60,"talkSecMin":31},{"talkSecMax":120,"talkSecMin":61},{"talkSecMin":121}]`},
	} {
		if pair[0] != pair[1] {
			t.Errorf("%s = %s, want %s", what, pair[0], pair[1])
		}
	}

	// Each filter of the listing, spelled as the contract does.
	base := "/campaigns/" + c.ID + "/attempts"
	for query, want := range map[string]int{
		day:                                     3,
		"?from=2026-06-01T16:00:00Z":            0,
		"?hangupCause=USER_BUSY":                1,
		"?hasHangupCause=false":                 0,
		"?sipStatus=486":                        1,
		"?hasSipStatus=false":                   2,
		"?talkSecMin=6&talkSecMax=10":           1,
		"?talkSecMin=121":                       1,
		"?endedBy=PEER":                         1,
		"?outcome=ANSWERED&hasEndedBy=false":    1,
		"?botOpening=LEFT_DURING":               1,
		"?outcome=ANSWERED&hasBotOpening=false": 1,
		"?leadIntent=HIGH":                      0,
	} {
		if got := f.listTotal(admin, base+query); got != want {
			t.Errorf("attempts%s: total %d, want %d", query, got, want)
		}
	}
	r = f.do(call{method: http.MethodGet, path: base + "?endedBy=PEER", cookie: admin})
	var page struct {
		Items []map[string]any `json:"items"`
	}
	if json.Unmarshal(r.body, &page) != nil || len(page.Items) != 1 ||
		page.Items[0]["endedBy"] != "PEER" || page.Items[0]["botOpening"] != "LEFT_DURING" {
		t.Errorf("the attempt = %s, want both new fields", r.body)
	}
	r = f.do(call{method: http.MethodGet, path: base + "?hasEndedBy=false&outcome=ANSWERED", cookie: admin})
	page.Items = nil
	if json.Unmarshal(r.body, &page) != nil || len(page.Items) != 1 {
		t.Fatalf("attempts with no side: %s", r.body)
	}
	for _, field := range []string{"endedBy", "botOpening"} {
		if v, ok := page.Items[0][field]; ok {
			t.Errorf("an attempt whose %s is not known carries %v", field, v)
		}
	}
}

func asStrings[T ~string](list []T) []string {
	out := make([]string, len(list))
	for i, v := range list {
		out[i] = string(v)
	}
	return out
}

func TestAReportRefusesAWindowItCannotCover(t *testing.T) {
	f, _ := shanghaiReportFixture(t)
	admin := f.seedAdmin()
	didID, _ := campaignDID(t, f.st, "95099", false)
	c := f.createCampaign(admin, didID, nil)

	for _, tc := range []struct{ name, query, rule string }{
		{"from after to", "?from=2026-06-02T00:00:00Z&to=2026-06-01T00:00:00Z", "WINDOW_EMPTY"},
		{"from at to", "?from=2026-06-01T00:00:00Z&to=2026-06-01T00:00:00Z", "WINDOW_EMPTY"},
		{"from in the future, no to", "?from=2999-01-01T00:00:00Z", "WINDOW_EMPTY"},
		{"92 days and a second", "?from=2026-03-01T00:00:00Z&to=2026-06-01T00:00:01Z", "WINDOW_TOO_LONG"},
		{"from long ago, no to", "?from=2020-01-01T00:00:00Z", "WINDOW_TOO_LONG"},
	} {
		_, r := f.report(admin, c.ID, tc.query)
		wantReply(t, tc.name, r, http.StatusBadRequest, "VALIDATION_FAILED")
		wantFieldRule(t, tc.name, r, "from", tc.rule)
	}
	if v, r := f.report(admin, c.ID, "?from=2026-03-01T00:00:00%2B08:00&to=2026-06-01T00:00:00%2B08:00"); r.status != http.StatusOK || len(v.Days) != 92 {
		t.Errorf("92 days: %d, %d days: %.200s", r.status, len(v.Days), r.body)
	}
	if _, r := f.report(admin, uuid.NewString(), ""); r.status != http.StatusNotFound || r.code != "NOT_FOUND" {
		t.Errorf("unknown campaign: %d %s", r.status, r.body)
	}
}
