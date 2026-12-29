// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/agents"
	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// #1121: a filing of after-call work lands on the call it is about, or nowhere.
// Real routing tree, real presence service, real database. Needs
// AICC_TEST_DATABASE_URL.

// interleavedStore is the real store, running beforeChange once ahead of the
// next change of presence: after a filing has written its record, and before it
// ends the after-call work.
type interleavedStore struct {
	*store.AgentStore
	beforeChange func()
}

func (s *interleavedStore) ChangePresence(ctx context.Context, id uuid.UUID, signInAt string,
	apply func(*agents.Presence) error) (agents.Presence, error) {
	if run := s.beforeChange; run != nil {
		s.beforeChange = nil
		run()
	}
	return s.AgentStore.ChangePresence(ctx, id, signInAt, apply)
}

// filingFloor is an agent at a registered phone, signed in. The calls end on
// carrier, another instance of the presence service, as they may in production.
type filingFloor struct {
	*fixture
	store   *interleavedStore
	carrier *agents.Service
}

func newFilingFloor(t *testing.T) *filingFloor {
	t.Helper()
	out := &filingFloor{}
	out.fixture = newFixtureWithStore(t, func(st *store.Store, d *Deps) {
		out.store = &interleavedStore{AgentStore: st.Agents()}
		d.Agents = agents.NewService(out.store, noSwitch{}, d.Hub)
		out.carrier = agents.NewService(st.Agents(), noSwitch{}, &streamRecorder{})
		out.carrier.AttachWrapUps(st.Ledger())
	})
	extension, err := out.carrier.BoundExtensionFor(t.Context(), out.agent.agentID)
	if err != nil {
		t.Fatalf("bound extension: %v", err)
	}
	out.carrier.ObserveDevice(t.Context(), extension, agents.SignalRegistered)
	out.post("/agent/login", nil)
	return out
}

func (f *filingFloor) post(path string, body any) {
	f.t.Helper()
	if got := f.do(call{method: http.MethodPost, path: path, cookie: f.agent.cookie, body: body}); got.status != http.StatusOK {
		f.t.Fatalf("POST %s = %d: %.200s", path, got.status, got.body)
	}
}

// endCall begins the agent's after-call work for a new call.
func (f *filingFloor) endCall() uuid.UUID {
	f.t.Helper()
	callID := uuid.Must(uuid.NewV7())
	if _, err := f.carrier.StartWrapUp(context.Background(), f.agent.agentID, callID); err != nil {
		f.t.Fatalf("StartWrapUp(): %v", err)
	}
	return callID
}

func (f *filingFloor) file(body map[string]any) reply {
	f.t.Helper()
	return f.do(call{method: http.MethodPost, path: "/agent/wrap-up", cookie: f.agent.cookie, body: body})
}

// fileInChunks files with a body of unknown length, which goes out chunked.
func (f *filingFloor) fileInChunks(body string) reply {
	f.t.Helper()
	req, err := http.NewRequest(http.MethodPost, f.server.URL+"/api/v1/agent/wrap-up",
		io.NopCloser(strings.NewReader(body)))
	if err != nil {
		f.t.Fatal(err)
	}
	req.ContentLength = -1
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(csrfHeader, "1")
	req.AddCookie(&http.Cookie{Name: "aicc_session", Value: f.agent.cookie})
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		f.t.Fatal(err)
	}
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &env)
	return reply{status: res.StatusCode, code: env.Error.Code, body: raw, header: res.Header}
}

func (f *filingFloor) record(callID uuid.UUID) store.WrapUp {
	f.t.Helper()
	w, err := f.st.Ledger().GetWrapUp(context.Background(), callID, f.agent.agentID)
	if err != nil {
		f.t.Fatalf("the record of %s: %v", callID, err)
	}
	return w
}

func (f *filingFloor) presence() string {
	f.t.Helper()
	got := f.do(call{method: http.MethodGet, path: "/agent/presence", cookie: f.agent.cookie})
	if got.status != http.StatusOK {
		f.t.Fatalf("GET /agent/presence = %d: %.200s", got.status, got.body)
	}
	return string(got.body)
}

func presenceIn(t *testing.T, got reply) api.Presence {
	t.Helper()
	var p api.Presence
	if err := json.Unmarshal(got.body, &p); err != nil || got.status != http.StatusOK {
		t.Fatalf("POST /agent/wrap-up = %d %.200s (%v), want 200", got.status, got.body, err)
	}
	return p
}

// After-call work has begun for call A, which was never filed, and then for B.
func TestAFilingThatNamesAnotherCallChangesNothing(t *testing.T) {
	f := newFilingFloor(t)
	a, b := f.endCall(), f.endCall()
	colleagues := uuid.Must(uuid.NewV7())
	if err := f.st.Ledger().OpenWrapUp(t.Context(), colleagues, f.other.agentID); err != nil {
		t.Fatalf("open the colleague's record: %v", err)
	}
	recordA, recordB, presence := f.record(a), f.record(b), f.presence()

	var answers []string
	for _, tc := range []struct {
		name   string
		callID uuid.UUID
	}{
		{"the call before", a},
		{"a colleague's call", colleagues},
		{"no call at all", uuid.Must(uuid.NewV7())},
	} {
		got := f.file(map[string]any{"callId": tc.callID, "dispositionCode": "NO_ANSWER", "note": "about " + tc.name})
		if got.status != http.StatusConflict || got.code != string(CodeWrapUpCallMismatch) {
			t.Errorf("naming %s: POST /agent/wrap-up = %d %.200s, want 409 WRAP_UP_CALL_MISMATCH", tc.name, got.status, got.body)
		}
		answers = append(answers, string(got.body))
	}
	if answers[1] != answers[2] || answers[0] != answers[2] {
		t.Errorf("the answers tell the calls apart: %q", answers)
	}
	if after := f.record(a); after != recordA {
		t.Errorf("A's record changed:\n before %+v\n after  %+v", recordA, after)
	}
	if after := f.record(b); after != recordB {
		t.Errorf("B's record changed:\n before %+v\n after  %+v", recordB, after)
	}
	if after := f.presence(); after != presence {
		t.Errorf("presence changed:\n before %s\n after  %s", presence, after)
	}
}

// A body sent without a Content-Length is read like any other.
func TestAFilingSentInChunksIsReadToo(t *testing.T) {
	f := newFilingFloor(t)
	a, b := f.endCall(), f.endCall()
	recordB, presence := f.record(b), f.presence()

	got := f.fileInChunks(`{"callId":"` + a.String() + `","note":"about A"}`)
	if got.status != http.StatusConflict || got.code != string(CodeWrapUpCallMismatch) {
		t.Errorf("naming the call before: POST /agent/wrap-up = %d %.200s, want 409 WRAP_UP_CALL_MISMATCH", got.status, got.body)
	}
	got = f.fileInChunks(`{"note":`)
	if got.status != http.StatusBadRequest || got.code != string(CodeValidationFailed) {
		t.Errorf("a body cut short: POST /agent/wrap-up = %d %.200s, want 400 VALIDATION_FAILED", got.status, got.body)
	}
	if after := f.record(b); after != recordB {
		t.Errorf("B's record changed:\n before %+v\n after  %+v", recordB, after)
	}
	if after := f.presence(); after != presence {
		t.Errorf("presence changed:\n before %s\n after  %s", presence, after)
	}

	// The body is optional, so an empty one files the record as it stands.
	if p := presenceIn(t, f.fileInChunks("")); p.State != api.AgentStateREADY {
		t.Errorf("presence after an empty filing = %s, want READY", p.State)
	}
	if !f.record(b).IsConfirmed {
		t.Error("the empty filing did not confirm B's record")
	}
}

// Control: both forms of the request file the last call, and only that one.
func TestAFilingOfTheLastCallIsTakenNamedOrNot(t *testing.T) {
	for _, tc := range []struct {
		name    string
		isNamed bool
	}{{"naming the call", true}, {"naming none", false}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFilingFloor(t)
			a, b := f.endCall(), f.endCall()
			recordA := f.record(a)
			body := map[string]any{"note": "about B"}
			if tc.isNamed {
				body["callId"] = b
			}
			if p := presenceIn(t, f.file(body)); p.State != api.AgentStateREADY {
				t.Errorf("presence after the filing = %s, want READY", p.State)
			}
			if w := f.record(b); !w.IsConfirmed || w.Note != "about B" {
				t.Errorf("B's record = %+v, want it confirmed with its note", w)
			}
			if after := f.record(a); after != recordA {
				t.Errorf("A's record changed:\n before %+v\n after  %+v", recordA, after)
			}
		})
	}
}

func TestAFilingWithAMalformedCallIdIsABadRequest(t *testing.T) {
	f := newFilingFloor(t)
	callID := f.endCall()
	if got := f.file(map[string]any{"callId": "not-a-uuid"}); got.status != http.StatusBadRequest || got.code != string(CodeValidationFailed) {
		t.Errorf("POST /agent/wrap-up = %d %.200s, want 400 VALIDATION_FAILED", got.status, got.body)
	}
	if f.record(callID).IsConfirmed {
		t.Error("the refused filing confirmed the record")
	}
}

// Control: signing out forgets the call, and naming it does not bring it back.
func TestNamingACallAfterSignOutFilesNothing(t *testing.T) {
	f := newFilingFloor(t)
	callID := f.endCall()
	f.post("/agent/logout", nil)
	if got := f.file(map[string]any{"callId": callID}); got.status != http.StatusConflict || got.code != string(CodeAgentNotInWrapUp) {
		t.Errorf("POST /agent/wrap-up = %d %.200s, want 409 AGENT_NOT_IN_WRAP_UP", got.status, got.body)
	}
	if f.record(callID).IsConfirmed {
		t.Error("the refused filing confirmed the record")
	}
}

// B's after-call work begins once A's record is written and before A's is
// ended: the filing of A must not take the agent out of B's.
func TestAFilingEndsOnlyItsOwnCallsAfterCallWork(t *testing.T) {
	for _, tc := range []struct {
		name    string
		isNamed bool
	}{{"naming the call", true}, {"naming none", false}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFilingFloor(t)
			a := f.endCall()
			var b uuid.UUID
			f.store.beforeChange = func() {
				if !f.record(a).IsConfirmed {
					t.Error("A's record was not written yet: this is not the interleaving under test")
				}
				b = f.endCall()
			}
			body := map[string]any{"note": "about A"}
			if tc.isNamed {
				body["callId"] = a
			}
			p := presenceIn(t, f.file(body))
			if b == uuid.Nil {
				t.Fatal("the filing changed no presence, so nothing was interleaved")
			}
			if p.Availability != api.AvailabilityWRAPUP || p.WrapUpCallID == nil || *p.WrapUpCallID != b {
				t.Errorf("the answer is %s for %v, want WRAP_UP for B (%s)", p.Availability, p.WrapUpCallID, b)
			}
			stored, err := f.st.Agents().LoadPresence(t.Context(), f.agent.agentID)
			if err != nil || !stored.IsInWrapUp() || stored.WrapUpCallID == nil || *stored.WrapUpCallID != b {
				t.Errorf("stored presence = %+v (%v), want after-call work for B (%s)", stored, err, b)
			}
			if w := f.record(a); !w.IsConfirmed || w.Note != "about A" {
				t.Errorf("A's record = %+v, want it confirmed with its note", w)
			}
			if w := f.record(b); w.IsConfirmed || w.Note != "" {
				t.Errorf("B's record = %+v, want it untouched", w)
			}
		})
	}
}

// Control: an agent who has moved on files the last call by name, and stays
// where they went.
func TestAnAgentOnBreakFilesTheLastCallByName(t *testing.T) {
	f := newFilingFloor(t)
	callID := f.endCall()
	f.post("/agent/not-ready", map[string]string{"reason": "BREAK"})
	var before api.Presence
	if err := json.Unmarshal([]byte(f.presence()), &before); err != nil {
		t.Fatal(err)
	}
	if before.WrapUpCallID != nil {
		t.Errorf("presence on break names the call %s, want none", before.WrapUpCallID)
	}
	p := presenceIn(t, f.file(map[string]any{"callId": callID, "note": "late"}))
	if p.State != api.AgentStateNOTREADY || p.Reason == nil || *p.Reason != "BREAK" {
		t.Errorf("presence after the filing = %s %v, want NOT_READY BREAK", p.State, p.Reason)
	}
	if w := f.record(callID); !w.IsConfirmed || w.Note != "late" {
		t.Errorf("the record = %+v, want it confirmed with its note", w)
	}
}
