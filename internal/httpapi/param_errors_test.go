// SPDX-License-Identifier: Apache-2.0

package httpapi

// A parameter the generated binding refuses is answered 400 VALIDATION_FAILED
// naming it, and the message says what is wrong with it: required, more than
// one value, or a value that cannot be read. It said "invalid identifier" for
// every one of them, a missing required `from` included (#720).

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
)

// paramRefusal is the part of a refusal these tests read.
type paramRefusal struct {
	Error struct {
		Code    string         `json:"code"`
		Message string         `json:"message"`
		Params  map[string]any `json:"params"`
	} `json:"error"`
}

func decodeParamRefusal(t *testing.T, w *httptest.ResponseRecorder) paramRefusal {
	t.Helper()
	var got paramRefusal
	if w.Code != http.StatusBadRequest || json.Unmarshal(w.Body.Bytes(), &got) != nil ||
		got.Error.Code != string(CodeValidationFailed) {
		t.Fatalf("want 400 VALIDATION_FAILED, got %d: %s", w.Code, w.Body)
	}
	return got
}

func TestEachKindOfParameterErrorSaysWhatIsWrong(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		query   string
		err     error
		field   string
		message string
	}{
		{name: "unreadable", err: &api.InvalidParamFormatError{ParamName: "callId", Err: errors.New("not a uuid")},
			field: "callId", message: "callId cannot be read as its declared type"},
		{name: "a repeated query parameter", query: "?status=ANSWERED&status=BUSY",
			err:   &api.InvalidParamFormatError{ParamName: "status", Err: errors.New("multiple values")},
			field: "status", message: "status takes one value, got 2"},
		{name: "a required query parameter missing", err: &api.RequiredParamError{ParamName: "from"},
			field: "from", message: "from is required"},
		{name: "a required header missing", err: &api.RequiredHeaderError{ParamName: "X-AICC-Webhook-Id"},
			field: "X-AICC-Webhook-Id", message: "the X-AICC-Webhook-Id header is required"},
		{name: "not JSON", err: &api.UnmarshalingParamError{ParamName: "filter", Err: errors.New("bad json")},
			field: "filter", message: "filter cannot be read as JSON"},
		{name: "too many header values", err: &api.TooManyValuesForParamError{ParamName: "Accept-Language", Count: 2},
			field: "Accept-Language", message: "Accept-Language takes one value, got 2"},
		{name: "a failure of no known kind", err: errors.New("something else"),
			message: "a parameter cannot be read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			writeParamError(w, httptest.NewRequest(http.MethodGet, "/api/v1/x"+tc.query, nil), tc.err)
			got := decodeParamRefusal(t, w)
			if got.Error.Message != tc.message {
				t.Errorf("message = %q, want %q", got.Error.Message, tc.message)
			}
			if tc.field == "" {
				if got.Error.Params != nil {
					t.Errorf("params = %v, want none: no parameter is known", got.Error.Params)
				}
				return
			}
			if got.Error.Params["field"] != tc.field || len(got.Error.Params) != 1 {
				t.Errorf("params = %v, want only field %s", got.Error.Params, tc.field)
			}
		})
	}
}

// The same messages through the real router and the generated binding, for
// the cases #720 saw: a missing required `from` on exportCDRs, a repeated
// filter, a second Accept-Language and an id that is not one.
func TestABindingRefusalThroughTheRouterSaysWhatIsWrong(t *testing.T) {
	t.Parallel()
	router := queryGateServer(t)
	for _, tc := range []struct {
		name, target string
		header       http.Header
		field        string
		message      string
	}{
		{name: "exportCDRs without from", target: "/cdrs/export?to=2026-12-02T00:00:00Z",
			field: "from", message: "from is required"},
		{name: "exportCDRs without to", target: "/cdrs/export?from=2026-12-01T00:00:00Z",
			field: "to", message: "to is required"},
		{name: "listCDRs with two statuses", target: "/cdrs?status=ANSWERED&status=BUSY",
			field: "status", message: "status takes one value, got 2"},
		{name: "listCDRs with a limit that is not a number", target: "/cdrs?limit=abc",
			field: "limit", message: "limit cannot be read as its declared type"},
		{name: "getCDR with an id that is not a UUID", target: "/cdrs/not-a-uuid",
			field: "callId", message: "callId cannot be read as its declared type"},
		{name: "exportCDRs with two Accept-Language headers",
			target: "/cdrs/export?" + url.Values{"from": {"2026-12-01T00:00:00Z"}, "to": {"2026-12-02T00:00:00Z"}}.Encode(),
			header: http.Header{"Accept-Language": {"zh", "en"}},
			field:  "Accept-Language", message: "Accept-Language takes one value, got 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, apiPrefix+tc.target, nil)
			for k, v := range tc.header {
				r.Header[k] = v
			}
			r.Header.Set("Authorization", "Bearer s3cret")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, r)
			got := decodeParamRefusal(t, w)
			if got.Error.Params["field"] != tc.field || got.Error.Message != tc.message {
				t.Errorf("field %v, message %q; want %s, %q", got.Error.Params["field"], got.Error.Message, tc.field, tc.message)
			}
			if w.Header().Get("Content-Disposition") != "" {
				t.Errorf("a refusal carries a file: %s", w.Header().Get("Content-Disposition"))
			}
		})
	}
}

// The rule of a value outside an enum is UNKNOWN_ and the noun the parameter
// names, the rules the campaign listings answered before the one check (#621).
func TestUnknownValueRule(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]string{
		"status":      "UNKNOWN_STATUS",
		"outcome":     "UNKNOWN_OUTCOME",
		"lastOutcome": "UNKNOWN_OUTCOME",
		"leadIntent":  "UNKNOWN_INTENT",
		"language":    "UNKNOWN_LANGUAGE",
	} {
		if got := unknownValueRule(name); got != want {
			t.Errorf("unknownValueRule(%q) = %q, want %q", name, got, want)
		}
	}
}
