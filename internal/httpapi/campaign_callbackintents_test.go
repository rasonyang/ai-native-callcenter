// SPDX-License-Identifier: Apache-2.0

package httpapi

// callbackLeadIntents on a campaign and leadIntent on a callback, over HTTP
// (#1179).

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
)

// fieldOf reads one key of a JSON object; nil when it is absent.
func fieldOf(t *testing.T, raw []byte, key string) any {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	return body[key]
}

// badCallbackIntents are the values a write refuses, with the rule each breaks.
var badCallbackIntents = []struct {
	name  string
	value any
	rule  string
}{
	{"an empty list", []any{}, "EMPTY"},
	{"an unknown value", []any{"WARM"}, "UNKNOWN_INTENT"},
	{"LOW", []any{"HIGH", "LOW"}, "UNKNOWN_INTENT"},
	{"NONE", []any{"NONE"}, "UNKNOWN_INTENT"},
	{"DO_NOT_CALL", []any{"DO_NOT_CALL"}, "UNKNOWN_INTENT"},
	{"a null in the list", []any{nil}, "UNKNOWN_INTENT"},
	{"a repeated value", []any{"MEDIUM", "MEDIUM"}, "DUPLICATE_INTENT"},
	{"null", nil, "NOT_NULLABLE"},
}

func TestACampaignIsCreatedWithTheLeadsItCallsBack(t *testing.T) {
	f := newFixture(t)
	admin := f.seedAdmin()
	didID, _ := campaignDID(t, f.st, "95099", false)

	for _, tc := range []struct {
		name string
		sent []any // nil: left out
		want []any
	}{
		{"left out", nil, []any{"HIGH"}},
		{"HIGH", []any{"HIGH"}, []any{"HIGH"}},
		{"MEDIUM", []any{"MEDIUM"}, []any{"MEDIUM"}},
		{"both", []any{"HIGH", "MEDIUM"}, []any{"HIGH", "MEDIUM"}},
		{"both, the other way round", []any{"MEDIUM", "HIGH"}, []any{"HIGH", "MEDIUM"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := f.in(t)
			r := f.post(admin, "/campaigns", campaignBody(didID, func(b map[string]any) {
				if tc.sent != nil {
					b["callbackLeadIntents"] = tc.sent
				}
			}))
			if r.status != http.StatusCreated {
				t.Fatalf("create: %d %s", r.status, r.body)
			}
			if got := fieldOf(t, r.body, "callbackLeadIntents"); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("created with %v, want %v", got, tc.want)
			}
			read := f.do(call{method: http.MethodGet, path: "/campaigns/" + decodeCampaign(t, r).ID, cookie: admin})
			if got := fieldOf(t, read.body, "callbackLeadIntents"); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("reads %v, want %v", got, tc.want)
			}
		})
	}
	for _, tc := range badCallbackIntents {
		t.Run("refused: "+tc.name, func(t *testing.T) {
			f := f.in(t)
			r := f.post(admin, "/campaigns", campaignBody(didID, func(b map[string]any) { b["callbackLeadIntents"] = tc.value }))
			wantReply(t, tc.name, r, 422, "VALIDATION_FAILED")
			wantFieldRule(t, tc.name, r, "callbackLeadIntents", tc.rule)
		})
	}
	if n := f.listTotal(admin, "/campaigns"); n != 5 {
		t.Errorf("%d campaigns stored, want the 5 accepted", n)
	}
}

func TestTheLeadsACampaignCallsBackChangeUntilItIsFinished(t *testing.T) {
	f := newFixture(t)
	admin := f.seedAdmin()
	didID, _ := campaignDID(t, f.st, "95099", false)

	for _, tc := range []struct {
		status   string
		isLocked bool
	}{{"DRAFT", false}, {"RUNNING", false}, {"PAUSED", false}, {"COMPLETED", true}, {"CANCELLED", true}} {
		t.Run(tc.status, func(t *testing.T) {
			f := f.in(t)
			c := f.createCampaign(admin, didID, nil)
			url := "/campaigns/" + c.ID
			patch := func(value any) reply {
				return f.do(call{method: http.MethodPatch, path: url, cookie: admin, body: map[string]any{"callbackLeadIntents": value}})
			}
			stored := func() any {
				return fieldOf(t, f.do(call{method: http.MethodGet, path: url, cookie: admin}).body, "callbackLeadIntents")
			}
			// Stored before the status moves, so a finished campaign has two
			// values to be sent back in another order.
			if r := patch([]any{"MEDIUM", "HIGH"}); r.status != 200 {
				t.Fatalf("patch a DRAFT: %d %s", r.status, r.body)
			}
			if _, err := f.st.Pool.Exec(context.Background(), `UPDATE campaigns SET status = $2::text,
				pause_reason = CASE WHEN $2::text = 'PAUSED' THEN 'MANUAL' END,
				finished_at = CASE WHEN $2::text IN ('COMPLETED', 'CANCELLED') THEN now() END WHERE id = $1`, uuid.MustParse(c.ID), tc.status); err != nil {
				t.Fatal(err)
			}

			// The value it has, in either order, is not a change in any status.
			for _, same := range [][]any{{"HIGH", "MEDIUM"}, {"MEDIUM", "HIGH"}} {
				wantReply(t, "the same value", patch(same), 200, "")
			}
			for _, bad := range badCallbackIntents {
				r := patch(bad.value)
				wantReply(t, bad.name, r, 422, "VALIDATION_FAILED")
				wantFieldRule(t, bad.name, r, "callbackLeadIntents", bad.rule)
			}
			if got := stored(); !reflect.DeepEqual(got, []any{"HIGH", "MEDIUM"}) {
				t.Errorf("stored %v before the change", got)
			}

			r := patch([]any{"MEDIUM"})
			if tc.isLocked {
				wantReply(t, "a finished campaign", r, 409, "CAMPAIGN_FIELD_LOCKED")
				if got := errOf(t, r).Error.Params["fields"]; !reflect.DeepEqual(got, []any{"callbackLeadIntents"}) {
					t.Errorf("params.fields = %v", got)
				}
				if got := stored(); !reflect.DeepEqual(got, []any{"HIGH", "MEDIUM"}) {
					t.Errorf("a refused change stored %v", got)
				}
				return
			}
			wantReply(t, "a change", r, 200, "")
			if got := fieldOf(t, r.body, "callbackLeadIntents"); !reflect.DeepEqual(got, []any{"MEDIUM"}) {
				t.Errorf("answered %v, want [MEDIUM]", got)
			}
			if got := stored(); !reflect.DeepEqual(got, []any{"MEDIUM"}) {
				t.Errorf("stored %v, want [MEDIUM]", got)
			}
		})
	}
}

func TestACallbackSaysWhichLeadFiledIt(t *testing.T) {
	f := newFixture(t)
	admin := f.seedAdmin()
	didID, _ := campaignDID(t, f.st, "95099", false)
	c := f.createCampaign(admin, didID, func(b map[string]any) { b["callbackLeadIntents"] = []string{"HIGH", "MEDIUM"} })
	if r := f.post(admin, "/campaigns/"+c.ID+"/contacts", map[string]any{"contacts": []map[string]any{
		{"number": "13800138000"}, {"number": "13800138001"}}}); r.status != 200 {
		t.Fatalf("import: %d %s", r.status, r.body)
	}
	f.post(admin, "/campaigns/"+c.ID+"/start", nil)
	contacts, _, err := f.st.Campaigns().ListContacts(context.Background(), uuid.MustParse(c.ID), campaign.ContactFilter{})
	if err != nil || len(contacts) != 2 {
		t.Fatalf("contacts: %v %v", contacts, err)
	}
	at := time.Now().Add(-time.Hour).UTC()
	answeredCampaignCall(t, f.st, contacts[0].ID, campaign.LeadHigh, "high", at)
	answeredCampaignCall(t, f.st, contacts[1].ID, campaign.LeadMedium, "medium", at)
	if _, err := f.st.Ledger().InsertCallback(context.Background(), nil, nil, "+8613800138002", "taken", ""); err != nil {
		t.Fatal(err)
	}

	var page struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(f.do(call{method: http.MethodGet, path: "/callbacks", cookie: f.agent.cookie}).body, &page); err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	for _, item := range page.Items {
		want := map[any]any{"high": "HIGH", "medium": "MEDIUM", "taken": nil}[item["message"]]
		if got, ok := item["leadIntent"]; got != want || ok != (want != nil) {
			t.Errorf("the %v callback lists leadIntent %v, want %v", item["message"], got, want)
		}
		ids[item["message"].(string)] = item["id"].(string)
	}
	if len(ids) != 3 {
		t.Fatalf("listed %v, want three callbacks", ids)
	}

	sub, _, _ := f.srv.hub.Subscribe(events.Subscriber{UserID: uuid.Must(uuid.NewV7()), SeesEveryCall: true}, 0)
	t.Cleanup(sub.Close)
	for message, want := range map[string]any{"medium": "MEDIUM", "taken": nil} {
		for _, step := range []struct {
			action string
			body   any
		}{{"claim", nil}, {"release", nil}, {"claim", nil}, {"complete", map[string]string{"status": "DONE"}}} {
			r := f.do(call{method: http.MethodPost, path: "/callbacks/" + ids[message] + "/" + step.action, cookie: f.agent.cookie, body: step.body})
			if r.status != http.StatusOK {
				t.Fatalf("%s: %d %s", step.action, r.status, r.body)
			}
			if got := fieldOf(t, r.body, "leadIntent"); got != want {
				t.Errorf("%s of the %s callback answers leadIntent %v, want %v", step.action, message, got, want)
			}
			// Published before the answer was written, so it is queued by now.
			select {
			case ev := <-sub.C:
				raw, err := json.Marshal(ev.Payload["callback"])
				if err != nil || ev.Type != events.TypeCallbackUpdated {
					t.Fatalf("published %s, %v", ev.Type, err)
				}
				if got := fieldOf(t, raw, "leadIntent"); got != want {
					t.Errorf("CALLBACK_UPDATED of %s carries leadIntent %v, want %v", step.action, got, want)
				}
			default:
				t.Fatalf("%s published nothing", step.action)
			}
		}
	}
}
