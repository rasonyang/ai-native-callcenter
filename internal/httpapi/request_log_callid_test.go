// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/config"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/outbound"
)

// requestLogOutbound answers a placement the way the outbound service does:
// the client's callId when it gave one, otherwise the minted id. On a failure
// that never got as far as an id, the callId is nil.
type requestLogOutbound struct {
	minted       uuid.UUID
	err          error
	returnCallID bool
}

func (o requestLogOutbound) callID(requested uuid.UUID) uuid.UUID {
	if requested != uuid.Nil {
		return requested
	}
	return o.minted
}

func (o requestLogOutbound) Dial(_ context.Context, req outbound.AgentDialRequest) (uuid.UUID, error) {
	if o.err != nil && !o.returnCallID {
		return uuid.Nil, o.err
	}
	return o.callID(req.CallID), o.err
}

func (o requestLogOutbound) DialAI(_ context.Context, req outbound.AIDialRequest) (uuid.UUID, error) {
	if o.err != nil && !o.returnCallID {
		return uuid.Nil, o.err
	}
	return o.callID(req.CallID), o.err
}

func TestCreateCallRequestLineCarriesCallID(t *testing.T) {
	t.Parallel()
	const secret = "s3cret-key-value"
	cases := []struct {
		name         string
		err          error
		returnCallID bool
		wantStatus   int
	}{
		{name: "201", wantStatus: http.StatusCreated},
		{name: "202 unconfirmed", returnCallID: true,
			err:        fmt.Errorf("%w: timeout", outbound.ErrPlacementUnconfirmed),
			wantStatus: http.StatusAccepted},
		{name: "200 duplicate", returnCallID: true,
			err:        outbound.ErrAlreadyPlaced,
			wantStatus: http.StatusOK},
		{name: "422 refused", err: outbound.ErrNumberOnDNC,
			wantStatus: http.StatusUnprocessableEntity},
		{name: "503 refused", err: outbound.ErrNotReady,
			wantStatus: http.StatusServiceUnavailable},
	}
	for _, tc := range cases {
		for _, client := range []struct {
			name string
			id   uuid.UUID
		}{
			{"with a client callId", uuid.Must(uuid.NewV7())},
			{"with none", uuid.Nil},
		} {
			t.Run(tc.name+"/"+client.name, func(t *testing.T) {
				t.Parallel()
				minted := uuid.Must(uuid.NewV7())
				srv := New(config.Config{SessionCookie: "aicc_session", HTTPSlowRequest: time.Minute}, Deps{
					Outbound: requestLogOutbound{
						minted: minted, err: tc.err, returnCallID: tc.returnCallID,
					},
					Keys:   aKey(secret, api.ScopeCallsCreate, api.ScopeCallsCreateAI),
					Agents: dialerPresence{}, AgentDir: dialerDirectory{},
				})
				logged := &requestLines{}
				srv.requestLogger = logged.logger()

				body := `{"kind":"AI_OUTBOUND","to":"18600000000"`
				if client.id != uuid.Nil {
					body += `,"callId":"` + client.id.String() + `"`
				}
				body += "}"
				r := httptest.NewRequest(http.MethodPost, apiPrefix+"/calls", strings.NewReader(body))
				r.Header.Set("Authorization", "Bearer "+secret)
				w := httptest.NewRecorder()
				srv.router().ServeHTTP(w, r)
				if w.Code != tc.wantStatus {
					t.Fatalf("http = %d, want %d: %s", w.Code, tc.wantStatus, w.Body)
				}

				var answer struct {
					CallID      string `json:"callId"`
					IsDuplicate bool   `json:"isDuplicate"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil {
					t.Fatalf("answer is not JSON: %v: %s", err, w.Body)
				}
				if tc.wantStatus == http.StatusOK && !answer.IsDuplicate {
					t.Errorf("200 answer is not a duplicate: %s", w.Body)
				}

				line := onlyRequestLine(t, logged)
				if line["method"] != http.MethodPost || line["route"] != apiPrefix+"/calls" ||
					line["status"] != float64(tc.wantStatus) {
					t.Errorf("line = %v, want POST %s/calls status %d", line, apiPrefix, tc.wantStatus)
				}
				wantLevel := "DEBUG"
				if tc.wantStatus >= http.StatusInternalServerError {
					wantLevel = "INFO"
				}
				if line["level"] != wantLevel {
					t.Errorf("level = %v, want %s", line["level"], wantLevel)
				}
				if got := logged.streamLines(t); len(got) != 0 {
					t.Errorf("POST /calls wrote stream lines: %v", got)
				}

				switch {
				case answer.CallID != "":
					if line["callId"] != answer.CallID {
						t.Errorf("callId = %v, want the answer's %s", line["callId"], answer.CallID)
					}
					wantID := minted.String()
					if client.id != uuid.Nil {
						wantID = client.id.String()
					}
					if answer.CallID != wantID {
						t.Errorf("answer callId = %s, want %s", answer.CallID, wantID)
					}
				case client.id != uuid.Nil:
					if line["callId"] != client.id.String() {
						t.Errorf("failed call line callId = %v, want the client's %s",
							line["callId"], client.id)
					}
				default:
					if _, ok := line["callId"]; ok {
						t.Errorf("failed call line carries callId with none known: %v", line)
					}
				}
			})
		}
	}
}

// A callId that fails the UUIDv7 check is refused and never logged, whatever
// shape it has.
func TestCreateCallLogNeverCarriesAnInvalidUUIDv7(t *testing.T) {
	t.Parallel()
	const secret = "s3cret-key-value"
	for _, tc := range []struct {
		name string
		id   uuid.UUID
	}{
		{"version 4", uuid.New()},
		{"nil", uuid.Nil},
		{"v7 with a non-RFC variant", uuid.MustParse("01890000-0000-7000-c000-000000000000")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := New(config.Config{SessionCookie: "aicc_session", HTTPSlowRequest: time.Minute}, Deps{
				Outbound: requestLogOutbound{minted: uuid.Must(uuid.NewV7())},
				Keys:     aKey(secret, api.ScopeCallsCreate, api.ScopeCallsCreateAI),
				Agents:   dialerPresence{}, AgentDir: dialerDirectory{},
			})
			logged := &requestLines{}
			srv.requestLogger = logged.logger()
			body := `{"kind":"AI_OUTBOUND","to":"18600000000","callId":"` + tc.id.String() + `"}`
			r := httptest.NewRequest(http.MethodPost, apiPrefix+"/calls", strings.NewReader(body))
			r.Header.Set("Authorization", "Bearer "+secret)
			w := httptest.NewRecorder()
			srv.router().ServeHTTP(w, r)
			if w.Code != http.StatusUnprocessableEntity {
				t.Fatalf("http = %d, want 422: %s", w.Code, w.Body)
			}
			line := onlyRequestLine(t, logged)
			if _, ok := line["callId"]; ok {
				t.Errorf("an invalid UUIDv7 was logged: %v", line)
			}
			if strings.Contains(logged.raw(), tc.id.String()) {
				t.Errorf("the invalid UUIDv7 reached the log:\n%s", logged.raw())
			}
		})
	}
}

// Every operation with {callId} in its path logs the id only when the segment
// is a canonical 36-character UUID, in canonical form, and never logs any other
// shape of the segment.
func TestCallIDPathValuesAreLoggedOnlyWhenCanonicalUUIDs(t *testing.T) {
	t.Parallel()
	const secret = "s3cret-key-value"
	srv := New(config.Config{SessionCookie: "aicc_session", HTTPSlowRequest: time.Minute}, Deps{
		Auth: &auth.Service{}, Agents: stubAgents{}, AgentDir: dialerDirectory{}, Calls: stubCalls{},
		Catalog: stubCatalog{}, Ledger: stubLedger(t), Contacts: stubContacts{}, DNC: stubDNC{},
		TestNumbers: stubTestNumbers{}, Campaigns: stubCampaigns{}, Flows: &stubFlows{},
		Webhooks: &stubWebhooks{}, Outbound: stubOutbound{}, Keys: aKey(secret),
	})
	router := srv.router()
	fourKB := strings.Repeat("x", 4096)
	reference := uuid.MustParse("0193f0aa-1111-7000-8000-00000000abcd").String()

	valid := uuid.Must(uuid.NewV7())
	unknown := uuid.Must(uuid.NewV7())
	segments := []struct {
		name         string
		segment      string
		wantCallID   string
		absentValues []string
	}{
		{"a valid id", valid.String(), valid.String(), nil},
		{"an unknown valid id", unknown.String(), unknown.String(), nil},
		{"an uppercase canonical id", strings.ToUpper(reference), reference, []string{strings.ToUpper(reference)}},
		{"a phone number", "+8613900000000", "", []string{"+8613900000000"}},
		{"a urn:uuid", "urn:uuid:" + reference, "", []string{"urn:uuid:", reference}},
		{"a 4 KB string", fourKB, "", []string{fourKB}},
	}

	operations := 0
	for route := range api.OperationSecurityByRoute {
		method, pattern, _ := strings.Cut(route, " ")
		if !strings.Contains(pattern, "{callId}") {
			continue
		}
		operations++
		for _, tc := range segments {
			path := pathParam.ReplaceAllStringFunc(pattern, func(param string) string {
				if param == "{callId}" {
					return tc.segment
				}
				return uuid.Must(uuid.NewV7()).String()
			})
			logged := &requestLines{}
			srv.requestLogger = logged.logger()
			r := httptest.NewRequest(method, apiPrefix+path, nil)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, r)
			if w.Code >= http.StatusInternalServerError {
				t.Fatalf("%s %s: http = %d: %s", tc.name, pattern, w.Code, w.Body)
			}
			line := onlyRequestLine(t, logged)
			if line["route"] != apiPrefix+pattern {
				t.Errorf("%s %s: route = %v, want %s", tc.name, pattern, line["route"], apiPrefix+pattern)
			}
			if tc.wantCallID == "" {
				if _, ok := line["callId"]; ok {
					t.Errorf("%s %s: callId logged for a non-canonical segment: %v", tc.name, pattern, line)
				}
			} else {
				if line["callId"] != tc.wantCallID {
					t.Errorf("%s %s: callId = %v, want %s", tc.name, pattern, line["callId"], tc.wantCallID)
				}
				if n := strings.Count(logged.raw(), tc.wantCallID); n != 1 {
					t.Errorf("%s %s: the valid id appears %d times, want only as callId:\n%s",
						tc.name, pattern, n, logged.raw())
				}
			}
			for _, absent := range tc.absentValues {
				if strings.Contains(logged.raw(), absent) {
					t.Errorf("%s %s: the log carries %q:\n%s", tc.name, pattern, absent, logged.raw())
				}
			}
		}
	}
	if operations == 0 {
		t.Fatal("no operation with {callId} found in the contract")
	}
}

func TestRefusedEventStreamRequestsAreLoggedAsRequests(t *testing.T) {
	t.Parallel()
	const secret = "s3cret-key-value"
	cases := []struct {
		name     string
		method   string
		keys     KeyService
		present  bool
		wantCode int
	}{
		{"401", http.MethodGet, aKey(secret, api.ScopeCallsReadOwn), false, http.StatusUnauthorized},
		{"403", http.MethodGet, aKey(secret, api.ScopeConfigRead), true, http.StatusForbidden},
		{"405", http.MethodPost, aKey(secret, api.ScopeCallsReadOwn), true, http.StatusMethodNotAllowed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			hub := events.NewHub(events.NewSequence(&stubReserver{}, "events"))
			srv := New(config.Config{SessionCookie: "aicc_session", HTTPSlowRequest: time.Minute}, Deps{
				Hub: hub, Keys: tc.keys, Agents: dialerPresence{}, AgentDir: dialerDirectory{},
			})
			logged := &requestLines{}
			srv.requestLogger = logged.logger()
			r := httptest.NewRequest(tc.method, apiPrefix+"/events", nil)
			if tc.present {
				r.Header.Set("Authorization", "Bearer "+secret)
			}
			w := httptest.NewRecorder()
			srv.router().ServeHTTP(w, r)
			if w.Code != tc.wantCode {
				t.Fatalf("http = %d, want %d: %s", w.Code, tc.wantCode, w.Body)
			}
			line := onlyRequestLine(t, logged)
			if line["status"] != float64(tc.wantCode) {
				t.Errorf("line status = %v, want %d", line["status"], tc.wantCode)
			}
			if got := logged.streamLines(t); len(got) != 0 {
				t.Errorf("a refused /events wrote stream lines: %v", got)
			}
		})
	}
}

func TestEventStreamAndCreateCallLogsCarryNoSecrets(t *testing.T) {
	t.Parallel()
	const keySecret = "s3cret-bearer-key-value"
	const cookieSecret = "s3cret-cookie-value"
	const tokenSecret = "s3cret-query-token-value"
	hub := events.NewHub(events.NewSequence(&stubReserver{}, "events"))
	srv := New(config.Config{SessionCookie: "aicc_session", HTTPSlowRequest: time.Minute}, Deps{
		Hub:      hub,
		Keys:     aKey(keySecret, api.ScopeCallsReadOwn, api.ScopeCallsCreate, api.ScopeCallsCreateAI),
		Outbound: requestLogOutbound{minted: uuid.Must(uuid.NewV7())},
		Agents:   dialerPresence{}, AgentDir: dialerDirectory{},
	})
	logged := &requestLines{}
	srv.requestLogger = logged.logger()
	ts := httptest.NewServer(srv.router())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		ts.URL+apiPrefix+"/events?token="+url.QueryEscape(tokenSecret), nil)
	if err != nil {
		cancel()
		t.Fatalf("build stream request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+keySecret)
	req.AddCookie(&http.Cookie{Name: "aicc_session", Value: cookieSecret})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatalf("open stream: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		cancel()
		t.Fatalf("open stream: status %d, want 200", resp.StatusCode)
	}
	waitForStreamOpenLine(t, logged)
	cancel()
	waitForStreamOpenAndClose(t, logged)
	resp.Body.Close()

	body := `{"kind":"AI_OUTBOUND","to":"18600000000"}`
	r := httptest.NewRequest(http.MethodPost, apiPrefix+"/calls?token="+url.QueryEscape(tokenSecret), strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+keySecret)
	r.AddCookie(&http.Cookie{Name: "aicc_session", Value: cookieSecret})
	w := httptest.NewRecorder()
	srv.router().ServeHTTP(w, r)
	if w.Code != http.StatusCreated {
		t.Fatalf("POST /calls: http = %d, want 201: %s", w.Code, w.Body)
	}
	raw := logged.raw()
	for _, secret := range []string{keySecret, cookieSecret, tokenSecret, "token="} {
		if strings.Contains(raw, secret) {
			t.Errorf("the log carries %q:\n%s", secret, raw)
		}
	}
}

// A callback dial whose id was minted by the server carries no callId in the
// log when it is refused before a call exists; a client's own callId is still
// carried on the refusal.
func TestCreateCallCallbackRefusalCarriesOnlyTheClientsCallID(t *testing.T) {
	f := newFixture(t, func(d *Deps) {
		d.Agents = dialerPresence{}
		d.Outbound = requestLogOutbound{err: outbound.ErrNumberOnDNC}
	})
	ctx := context.Background()
	callback, err := f.st.Ledger().InsertCallback(ctx, nil, nil, "13700137000", "call me back", "")
	if err != nil {
		t.Fatalf("insert callback: %v", err)
	}
	callback, err = f.st.Ledger().ClaimCallback(ctx, callback.ID, f.agent.userID)
	if err != nil {
		t.Fatalf("claim callback: %v", err)
	}
	cases := []struct {
		name       string
		callbackID uuid.UUID
		wantStatus int
		wantCode   string
	}{
		{"callback not held", uuid.Must(uuid.NewV7()), http.StatusConflict, string(CodeConflict)},
		{"DNC refusal", callback.ID, http.StatusUnprocessableEntity, string(CodeNumberOnDNC)},
	}
	for _, tc := range cases {
		for _, client := range []struct {
			name string
			id   uuid.UUID
		}{
			{"with a client callId", uuid.Must(uuid.NewV7())},
			{"with none", uuid.Nil},
		} {
			t.Run(tc.name+"/"+client.name, func(t *testing.T) {
				f := f.in(t)
				logged := &requestLines{}
				f.srv.requestLogger = logged.logger()
				body := map[string]any{
					"kind":       "AGENT_OUTBOUND",
					"to":         "13700137000",
					"callbackId": tc.callbackID.String(),
				}
				if client.id != uuid.Nil {
					body["callId"] = client.id.String()
				}
				raw, _ := json.Marshal(body)
				r := httptest.NewRequest(http.MethodPost, apiPrefix+"/calls", strings.NewReader(string(raw)))
				r.AddCookie(&http.Cookie{Name: "aicc_session", Value: f.agent.cookie})
				r.Header.Set(csrfHeader, "1")
				r.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				f.srv.router().ServeHTTP(w, r)
				if w.Code != tc.wantStatus {
					t.Fatalf("http = %d, want %d: %s", w.Code, tc.wantStatus, w.Body)
				}
				if code := errorCodeOf(t, w); code != tc.wantCode {
					t.Errorf("code = %q, want %s", code, tc.wantCode)
				}
				line := onlyRequestLine(t, logged)
				if client.id != uuid.Nil {
					if line["callId"] != client.id.String() {
						t.Errorf("callId = %v, want the client's %s", line["callId"], client.id)
					}
				} else if got, ok := line["callId"]; ok {
					t.Errorf("refused callback dial logged a server-minted callId = %v", got)
				}
			})
		}
	}
}

// A Server built as a literal rather than by New still has a usable shutdown
// signal, and closing it more than once does not panic.
func TestShutdownStreamsOnALiteralServerEndsItsStream(t *testing.T) {
	hub := events.NewHub(events.NewSequence(&stubReserver{}, "events"))
	srv := &Server{hub: hub}
	logged := &requestLines{}
	srv.requestLogger = logged.logger()
	ts := directEventServer(t, srv, keyAuth(uuid.Must(uuid.NewV7())))
	stream := openHTTPStream(t, ts.URL, call{})
	waitForStreamOpenLine(t, logged)
	srv.ShutdownStreams()
	srv.ShutdownStreams()
	stream.waitClosed(t)
	openLine, closeLine := waitForStreamOpenAndClose(t, logged)
	if openLine["msg"] != "event stream opened" || openLine["level"] != "DEBUG" {
		t.Errorf("open line = %v, want event stream opened at DEBUG", openLine)
	}
	if closeLine["msg"] != "event stream closed" || closeLine["level"] != "INFO" ||
		closeLine["reason"] != "SERVER_SHUTDOWN" {
		t.Errorf("close line = %v, want event stream closed at INFO with SERVER_SHUTDOWN", closeLine)
	}
	if closeLine["requestId"] != openLine["requestId"] {
		t.Errorf("close requestId = %v, want open's %v", closeLine["requestId"], openLine["requestId"])
	}
}
