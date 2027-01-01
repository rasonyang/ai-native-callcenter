// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// stubWebhooks accepts whatever reaches it, so a refusal in these tests is the
// handler's own and never the service's.
type stubWebhooks struct {
	written store.WebhookSubscriptionWrite
	calls   int
}

func (s *stubWebhooks) List(context.Context) ([]store.WebhookSubscription, error) {
	return nil, nil
}

func (s *stubWebhooks) Get(context.Context, uuid.UUID) (store.WebhookSubscription, error) {
	return store.WebhookSubscription{}, nil
}

func (s *stubWebhooks) Create(_ context.Context, in store.WebhookSubscriptionWrite) (store.WebhookSubscription, error) {
	s.calls++
	s.written = in
	return store.WebhookSubscription{SubscriptionID: uuid.Must(uuid.NewV7()), Name: in.Name, URL: in.URL, Filter: in.Filter}, nil
}

func (s *stubWebhooks) Update(_ context.Context, id uuid.UUID, in store.WebhookSubscriptionWrite) (store.WebhookSubscription, error) {
	s.calls++
	s.written = in
	return store.WebhookSubscription{SubscriptionID: id, Name: in.Name, URL: in.URL, Filter: in.Filter}, nil
}

func (s *stubWebhooks) Delete(context.Context, uuid.UUID) (bool, error) { return true, nil }

func (s *stubWebhooks) Deliveries(context.Context, uuid.UUID, int) ([]store.WebhookDelivery, error) {
	return nil, nil
}

// statefulWebhooks answers every subscription operation with one stored
// subscription, so the read-only delivery state on the wire type can be
// checked on every operation that returns a WebhookSubscription.
type statefulWebhooks struct {
	sub store.WebhookSubscription
}

func (s *statefulWebhooks) List(context.Context) ([]store.WebhookSubscription, error) {
	return []store.WebhookSubscription{s.sub}, nil
}

func (s *statefulWebhooks) Get(context.Context, uuid.UUID) (store.WebhookSubscription, error) {
	return s.sub, nil
}

func (s *statefulWebhooks) Create(context.Context, store.WebhookSubscriptionWrite) (store.WebhookSubscription, error) {
	return s.sub, nil
}

func (s *statefulWebhooks) Update(context.Context, uuid.UUID, store.WebhookSubscriptionWrite) (store.WebhookSubscription, error) {
	return s.sub, nil
}

func (s *statefulWebhooks) Delete(context.Context, uuid.UUID) (bool, error) {
	return true, nil
}

func (s *statefulWebhooks) Deliveries(context.Context, uuid.UUID, int) ([]store.WebhookDelivery, error) {
	return nil, nil
}

// Every operation that answers a WebhookSubscription returns the delivery
// state derived from its kept deliveries, including create and update.
func TestEverySubscriptionAnswerCarriesItsDeliveryState(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	delivered := at.Add(2 * time.Minute)
	sub := store.WebhookSubscription{
		SubscriptionID:      uuid.Must(uuid.NewV7()),
		Name:                "crm",
		URL:                 "https://hooks.example.com/cdr",
		Filter:              store.WebhookFilter{},
		IsEnabled:           true,
		CreatedAt:           at,
		UpdatedAt:           at,
		LastDeliveredAt:     &delivered,
		FailedDeliveryCount: 7,
		LastError:           "dial tcp 127.0.0.1:9111: connect: connection refused",
	}
	s := &Server{webhooks: &statefulWebhooks{sub: sub}}
	body := `{"name":"crm","url":"https://hooks.example.com/cdr"}`
	operations := []struct {
		name string
		call func(*httptest.ResponseRecorder)
		want int
	}{
		{"create", func(w *httptest.ResponseRecorder) { s.CreateWebhookSubscription(w, post(body)) }, http.StatusCreated},
		{"get", func(w *httptest.ResponseRecorder) {
			s.GetWebhookSubscription(w, httptest.NewRequest(http.MethodGet, "/", nil), sub.SubscriptionID)
		}, http.StatusOK},
		{"update", func(w *httptest.ResponseRecorder) { s.UpdateWebhookSubscription(w, post(body), sub.SubscriptionID) }, http.StatusOK},
		{"list", func(w *httptest.ResponseRecorder) {
			s.ListWebhookSubscriptions(w, httptest.NewRequest(http.MethodGet, "/", nil))
		}, http.StatusOK},
	}
	for _, op := range operations {
		t.Run(op.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			op.call(w)
			if w.Code != op.want {
				t.Fatalf("status = %d, want %d: %s", w.Code, op.want, w.Body)
			}
			raw := w.Body.Bytes()
			if op.name == "list" {
				var list struct {
					Items []json.RawMessage `json:"items"`
				}
				if err := json.Unmarshal(raw, &list); err != nil || len(list.Items) != 1 {
					t.Fatalf("list body: %v (%s)", err, raw)
				}
				raw = list.Items[0]
			}
			var answer map[string]json.RawMessage
			if err := json.Unmarshal(raw, &answer); err != nil {
				t.Fatalf("answer: %v (%s)", err, raw)
			}
			for _, field := range []string{"lastDeliveredAt", "failedDeliveryCount", "lastError"} {
				if _, ok := answer[field]; !ok {
					t.Errorf("answer is missing %s: %s", field, raw)
				}
			}
			var parsed api.WebhookSubscription
			if err := json.Unmarshal(raw, &parsed); err != nil {
				t.Fatalf("parse answer: %v", err)
			}
			if parsed.LastDeliveredAt == nil || !parsed.LastDeliveredAt.Equal(delivered) {
				t.Errorf("lastDeliveredAt = %v, want %v", parsed.LastDeliveredAt, delivered)
			}
			if parsed.FailedDeliveryCount != 7 || parsed.LastError != sub.LastError {
				t.Errorf("state = %d failures, %q; want 7 and %q", parsed.FailedDeliveryCount, parsed.LastError, sub.LastError)
			}
		})
	}
}

// The delivery state is read-only: WebhookSubscription declares and requires
// all three fields, and WebhookSubscriptionWrite declares none of them, so a
// client cannot set them and only reads them back.
func TestTheDeliveryStateIsReadOnlyAndRequired(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "openapi.json"))
	if err != nil {
		t.Fatalf("read the contract: %v", err)
	}
	var spec struct {
		Components struct {
			Schemas struct {
				WebhookSubscription struct {
					Properties map[string]json.RawMessage `json:"properties"`
					Required   []string                   `json:"required"`
				} `json:"WebhookSubscription"`
				WebhookSubscriptionWrite struct {
					Properties map[string]json.RawMessage `json:"properties"`
				} `json:"WebhookSubscriptionWrite"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatalf("parse the contract: %v", err)
	}
	for _, field := range []string{"lastDeliveredAt", "failedDeliveryCount", "lastError"} {
		if _, ok := spec.Components.Schemas.WebhookSubscription.Properties[field]; !ok {
			t.Errorf("WebhookSubscription does not declare %s", field)
		}
		if !slices.Contains(spec.Components.Schemas.WebhookSubscription.Required, field) {
			t.Errorf("WebhookSubscription does not require %s", field)
		}
		if _, ok := spec.Components.Schemas.WebhookSubscriptionWrite.Properties[field]; ok {
			t.Errorf("WebhookSubscriptionWrite declares read-only field %s", field)
		}
	}
}

// A filter key the schema does not declare is a filter that can never be
// applied: nothing decodes it, so the subscription would be stored as "every
// call" and the operator told 201. The contract closes the list
// (`additionalProperties: false` on WebhookFilter) and design 09 §5 says an
// unknown key is 422 at creation; this is where that happens.
func TestAnUnknownFilterKeyIsRefusedWhenTheSubscriptionIsWritten(t *testing.T) {
	t.Parallel()
	t.Run("create is refused and names the key", func(t *testing.T) {
		svc := &stubWebhooks{}
		s := &Server{webhooks: svc}
		w := httptest.NewRecorder()

		s.CreateWebhookSubscription(w,
			post(`{"name":"x","url":"https://example.com/h","filter":{"talkSec":[30]}}`))

		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422: %s", w.Code, w.Body)
		}
		if code := errorCodeOf(t, w); code != string(CodeValidationFailed) {
			t.Errorf("code = %s, want %s", code, CodeValidationFailed)
		}
		if field, key := errorParamOf(t, w, "field"), errorParamOf(t, w, "key"); field != "filter" || key != "talkSec" {
			t.Errorf("details = field %q key %q, want field \"filter\" key \"talkSec\"", field, key)
		}
		if svc.calls != 0 {
			t.Error("the subscription was written despite the unknown key")
		}
	})

	t.Run("a filter of declared keys is still created", func(t *testing.T) {
		svc := &stubWebhooks{}
		s := &Server{webhooks: svc}
		w := httptest.NewRecorder()

		s.CreateWebhookSubscription(w,
			post(`{"name":"x","url":"https://example.com/h","filter":{"callType":["INBOUND"],"isContained":[true]}}`))

		if w.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201: %s", w.Code, w.Body)
		}
		if got := svc.written.Filter.CallType; !slices.Equal(got, []string{"INBOUND"}) {
			t.Errorf("callType = %v, want [INBOUND]", got)
		}
		if got := svc.written.Filter.IsContained; !slices.Equal(got, []bool{true}) {
			t.Errorf("isContained = %v, want [true]", got)
		}
	})

	t.Run("update reads the same way as create", func(t *testing.T) {
		svc := &stubWebhooks{}
		s := &Server{webhooks: svc}
		w := httptest.NewRecorder()

		s.UpdateWebhookSubscription(w,
			post(`{"name":"x","url":"https://example.com/h","filter":{"queue_id":["9d"]}}`), uuid.Must(uuid.NewV7()))

		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422: %s", w.Code, w.Body)
		}
		if key := errorParamOf(t, w, "key"); key != "queue_id" {
			t.Errorf("key = %q, want \"queue_id\"", key)
		}
		if svc.calls != 0 {
			t.Error("the subscription was updated despite the unknown key")
		}
	})

	t.Run("a body that is not JSON is still 400", func(t *testing.T) {
		s := &Server{webhooks: &stubWebhooks{}}
		w := httptest.NewRecorder()

		s.CreateWebhookSubscription(w, post(`{"name":`))

		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400: %s", w.Code, w.Body)
		}
	})
}

// A lead filter is stored and served back as written; a value the contract's
// enum does not list could never match, so it is refused like an unknown key.
func TestALeadFilterIsKeptAndAnUnknownLeadIsRefused(t *testing.T) {
	t.Parallel()
	write := func(filter string) (*stubWebhooks, *httptest.ResponseRecorder) {
		svc := &stubWebhooks{}
		w := httptest.NewRecorder()
		(&Server{webhooks: svc}).CreateWebhookSubscription(w,
			post(`{"name":"x","url":"https://example.com/h","filter":`+filter+`}`))
		return svc, w
	}

	svc, w := write(`{"leadIntent":["HIGH","MEDIUM"]}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201: %s", w.Code, w.Body)
	}
	if got := svc.written.Filter.LeadIntent; !slices.Equal(got, []campaign.LeadIntent{campaign.LeadHigh, campaign.LeadMedium}) {
		t.Errorf("stored leadIntent = %v", got)
	}
	if got := apiFilter(svc.written.Filter).LeadIntent; got == nil ||
		!slices.Equal(*got, []api.CampaignLeadIntent{api.CampaignLeadIntentHIGH, api.CampaignLeadIntentMEDIUM}) {
		t.Errorf("served leadIntent = %v", got)
	}

	svc, w = write(`{"leadIntent":[]}`)
	if w.Code != http.StatusCreated || len(svc.written.Filter.LeadIntent) != 0 {
		t.Errorf("an empty list: status %d, stored %v; want 201 and no constraint", w.Code, svc.written.Filter.LeadIntent)
	}

	svc, w = write(`{"leadIntent":["HIGH","HOT"]}`)
	if w.Code != http.StatusUnprocessableEntity || svc.calls != 0 {
		t.Fatalf("status = %d with %d writes, want 422 and none: %s", w.Code, svc.calls, w.Body)
	}
	if field, key := errorParamOf(t, w, "field"), errorParamOf(t, w, "key"); field != "filter" || key != "leadIntent" {
		t.Errorf("details = field %q key %q, want field \"filter\" key \"leadIntent\"", field, key)
	}
}

// The contract says a subscription url is an absolute http or https URL with a
// host, at most 2048 characters (WebhookSubscriptionWrite.url); design 09 §4.1
// accepts http on purpose. The length is counted in characters, as maxLength is,
// so a multi-byte path of 2048 characters is within the limit.
func TestASubscriptionURLIsAnAbsoluteHTTPOrHTTPSAddress(t *testing.T) {
	t.Parallel()
	pad := func(prefix, unit string, total int) string {
		return prefix + strings.Repeat(unit, total-len([]rune(prefix)))
	}
	accepted := map[string]string{
		"https":                  "https://example.com/h",
		"http":                   "http://example.com/h",
		"http on the local host": "http://127.0.0.1:8771/hook",
		"2048 characters":        pad("https://example.com/", "a", 2048),
		"2048 multi-byte chars":  pad("https://example.com/", "例", 2048),
	}
	for name, u := range accepted {
		t.Run("accepts "+name, func(t *testing.T) {
			svc := &stubWebhooks{}
			s := &Server{webhooks: svc}
			w := httptest.NewRecorder()

			s.CreateWebhookSubscription(w, post(`{"name":"x","url":"`+u+`"}`))

			if w.Code != http.StatusCreated {
				t.Fatalf("status = %d, want 201: %s", w.Code, w.Body)
			}
			if svc.written.URL != u {
				t.Errorf("written url = %q, want %q", svc.written.URL, u)
			}
		})
	}
	refused := map[string]string{
		"ftp scheme":      "ftp://example.com/h",
		"mailto scheme":   "mailto:x@example.com",
		"no scheme":       "//example.com/h",
		"no host":         "http:///h",
		"2049 characters": pad("https://example.com/", "a", 2049),
		"2049 multi-byte": pad("https://example.com/", "例", 2049),
	}
	for name, u := range refused {
		t.Run("create refuses "+name, func(t *testing.T) {
			svc := &stubWebhooks{}
			s := &Server{webhooks: svc}
			w := httptest.NewRecorder()

			s.CreateWebhookSubscription(w, post(`{"name":"x","url":"`+u+`"}`))

			if w.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422: %s", w.Code, w.Body)
			}
			if code := errorCodeOf(t, w); code != string(CodeValidationFailed) {
				t.Errorf("code = %s, want %s", code, CodeValidationFailed)
			}
			if field := errorParamOf(t, w, "field"); field != "url" {
				t.Errorf("field = %q, want \"url\"", field)
			}
			if svc.calls != 0 {
				t.Error("the subscription was written despite the bad url")
			}
		})
	}
	t.Run("update refuses 2049 characters", func(t *testing.T) {
		svc := &stubWebhooks{}
		s := &Server{webhooks: svc}
		w := httptest.NewRecorder()

		s.UpdateWebhookSubscription(w,
			post(`{"name":"x","url":"`+pad("https://example.com/", "a", 2049)+`"}`), uuid.Must(uuid.NewV7()))

		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422: %s", w.Code, w.Body)
		}
		if field := errorParamOf(t, w, "field"); field != "url" {
			t.Errorf("field = %q, want \"url\"", field)
		}
		if svc.calls != 0 {
			t.Error("the subscription was updated despite the bad url")
		}
	})
}

// The contract caps WebhookSubscriptionWrite.name at 120 and .authToken at 1024
// characters. Both columns are unbounded text, so the handler is the only
// place the limit holds, and it counts characters, not bytes.
func TestASubscriptionNameAndTokenAreCappedInCharactersNotBytes(t *testing.T) {
	t.Parallel()
	rep := func(unit string, n int) string { return strings.Repeat(unit, n) }
	type call struct {
		verb string
		do   func(s *Server, w *httptest.ResponseRecorder, body string)
		ok   int
	}
	calls := []call{
		{"create", func(s *Server, w *httptest.ResponseRecorder, body string) {
			s.CreateWebhookSubscription(w, post(body))
		}, http.StatusCreated},
		{"update", func(s *Server, w *httptest.ResponseRecorder, body string) {
			s.UpdateWebhookSubscription(w, post(body), uuid.Must(uuid.NewV7()))
		}, http.StatusOK},
	}
	nameBody := func(name string) string {
		return `{"name":"` + name + `","url":"https://example.com/h"}`
	}
	tokenBody := func(token string) string {
		return `{"name":"x","url":"https://example.com/h","authToken":"` + token + `"}`
	}
	names := []struct {
		label string
		value string
		ok    bool
	}{
		{"120 ASCII characters", rep("a", 120), true},
		{"121 ASCII characters", rep("a", 121), false},
		{"120 multi-byte characters", rep("例", 120), true},
		{"121 multi-byte characters", rep("例", 121), false},
		{"120 emoji", rep("😀", 120), true},
	}
	for _, c := range calls {
		for _, n := range names {
			t.Run(c.verb+" name with "+n.label, func(t *testing.T) {
				svc := &stubWebhooks{}
				w := httptest.NewRecorder()
				c.do(&Server{webhooks: svc}, w, nameBody(n.value))
				if n.ok {
					if w.Code != c.ok {
						t.Fatalf("status = %d, want %d: %s", w.Code, c.ok, w.Body)
					}
					if svc.written.Name != n.value {
						t.Error("the name was not stored as sent")
					}
					return
				}
				if w.Code != http.StatusUnprocessableEntity {
					t.Fatalf("status = %d, want 422: %s", w.Code, w.Body)
				}
				if code := errorCodeOf(t, w); code != string(CodeValidationFailed) {
					t.Errorf("code = %s, want %s", code, CodeValidationFailed)
				}
				if field := errorParamOf(t, w, "field"); field != "name" {
					t.Errorf("field = %q, want \"name\"", field)
				}
				if svc.calls != 0 {
					t.Error("the subscription was written despite the long name")
				}
			})
		}
		for _, tc := range []struct {
			label string
			value string
			ok    bool
		}{
			{"1024 characters", rep("t", 1024), true},
			{"1024 multi-byte characters", rep("例", 1024), true},
			{"1025 characters", rep("t", 1025), false},
			{"1025 multi-byte characters", rep("例", 1025), false},
		} {
			t.Run(c.verb+" authToken with "+tc.label, func(t *testing.T) {
				svc := &stubWebhooks{}
				w := httptest.NewRecorder()
				c.do(&Server{webhooks: svc}, w, tokenBody(tc.value))
				if tc.ok {
					if w.Code != c.ok {
						t.Fatalf("status = %d, want %d: %s", w.Code, c.ok, w.Body)
					}
					if svc.written.AuthToken == nil || *svc.written.AuthToken != tc.value {
						t.Error("the token was not handed to the store as sent")
					}
					return
				}
				if w.Code != http.StatusUnprocessableEntity {
					t.Fatalf("status = %d, want 422: %s", w.Code, w.Body)
				}
				if code := errorCodeOf(t, w); code != string(CodeValidationFailed) {
					t.Errorf("code = %s, want %s", code, CodeValidationFailed)
				}
				if field := errorParamOf(t, w, "field"); field != "authToken" {
					t.Errorf("field = %q, want \"authToken\"", field)
				}
				if svc.calls != 0 {
					t.Error("the subscription was written despite the long token")
				}
				if strings.Contains(w.Body.String(), tc.value) {
					t.Error("the refusal repeats the token")
				}
			})
		}
		t.Run(c.verb+" an empty authToken clears the token", func(t *testing.T) {
			svc := &stubWebhooks{}
			w := httptest.NewRecorder()
			c.do(&Server{webhooks: svc}, w, tokenBody(""))
			if w.Code != c.ok {
				t.Fatalf("status = %d, want %d: %s", w.Code, c.ok, w.Body)
			}
			if svc.written.AuthToken == nil || *svc.written.AuthToken != "" {
				t.Errorf("token = %v, want a pointer to the empty string", svc.written.AuthToken)
			}
		})
		t.Run(c.verb+" an absent authToken leaves the token unchanged", func(t *testing.T) {
			svc := &stubWebhooks{}
			w := httptest.NewRecorder()
			c.do(&Server{webhooks: svc}, w, nameBody("x"))
			if w.Code != c.ok {
				t.Fatalf("status = %d, want %d: %s", w.Code, c.ok, w.Body)
			}
			if svc.written.AuthToken != nil {
				t.Errorf("token = %q, want nil (absent)", *svc.written.AuthToken)
			}
		})
	}
}

// The closed list is written down twice — once as the contract's properties,
// once as the Go slice the handler checks against — and nothing but this joins
// them. A key added to the schema and not to the store would be declared and
// then refused; one added to the store and not to the schema would be accepted
// by the server and rejected by every client generated from the contract.
func TestTheFilterKeysAreTheOnesTheContractDeclares(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "openapi.json"))
	if err != nil {
		t.Fatalf("read the contract: %v", err)
	}
	var spec struct {
		Components struct {
			Schemas struct {
				WebhookFilter struct {
					Properties map[string]json.RawMessage `json:"properties"`
				} `json:"WebhookFilter"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatalf("parse the contract: %v", err)
	}
	declared := make([]string, 0, len(spec.Components.Schemas.WebhookFilter.Properties))
	for key := range spec.Components.Schemas.WebhookFilter.Properties {
		declared = append(declared, key)
	}
	if len(declared) == 0 {
		t.Fatal("the contract declares no WebhookFilter properties")
	}
	slices.Sort(declared)

	allowed := store.WebhookFilterKeys()
	slices.Sort(allowed)
	if !slices.Equal(declared, allowed) {
		t.Errorf("the contract declares %v and the store allows %v", declared, allowed)
	}
}

func errorParamOf(t *testing.T, w *httptest.ResponseRecorder, field string) string {
	t.Helper()
	var env struct {
		Error struct {
			Params map[string]any `json:"params"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("body: %v (%s)", err, w.Body)
	}
	value, _ := env.Error.Params[field].(string)
	return value
}
