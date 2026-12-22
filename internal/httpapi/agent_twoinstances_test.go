// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/agents"
	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// The after-call work of a call another instance carried is read and filed
// through this one (#983): the call is stored with the agent, not remembered by
// the instance that carried it.
func TestWrapUpIsServedForACallAnotherInstanceCarried(t *testing.T) {
	ctx := context.Background()
	var carrier *agents.Service // instance 2: its switch carried the call
	f := newFixtureWithStore(t, func(st *store.Store, d *Deps) {
		d.Agents = agents.NewService(st.Agents(), noSwitch{}, d.Hub)
		carrier = agents.NewService(st.Agents(), noSwitch{}, &streamRecorder{})
		carrier.AttachWrapUps(st.Ledger())
	})
	id, cookie := f.agent.agentID, f.agent.cookie
	extension := carrier.BoundExtensionFor(ctx, id)
	carrier.ObserveDevice(ctx, extension, agents.SignalRegistered)
	send := func(method, path string, body any) reply {
		return f.do(call{method: method, path: path, cookie: cookie, body: body})
	}
	if got := send(http.MethodPost, "/agent/login", nil); got.status != http.StatusOK {
		t.Fatalf("sign-in through instance 1: status %d: %.200s", got.status, got.body)
	}
	callID := uuid.Must(uuid.NewV7())
	carrier.BeginAfterCallWork(ctx, id, callID, uuid.Nil)

	readsTheCall := func(when string) {
		t.Helper()
		got := send(http.MethodGet, "/agent/wrap-up", nil)
		var wrapUp api.CurrentWrapUp
		if got.status == http.StatusOK {
			if err := json.Unmarshal(got.body, &wrapUp); err != nil {
				t.Fatalf("%s: %v: %.200s", when, err, got.body)
			}
		}
		if got.status != http.StatusOK || wrapUp.CallID != callID {
			t.Errorf("%s: GET /agent/wrap-up = %d for %s, want 200 for %s", when, got.status, wrapUp.CallID, callID)
		}
	}
	files := func(when, note string) {
		t.Helper()
		got := send(http.MethodPost, "/agent/wrap-up", map[string]any{"note": note})
		var p api.Presence
		if got.status == http.StatusOK {
			if err := json.Unmarshal(got.body, &p); err != nil {
				t.Fatalf("%s: %v: %.200s", when, err, got.body)
			}
		}
		if got.status != http.StatusOK || p.State != api.AgentStateREADY {
			t.Errorf("%s: POST /agent/wrap-up = %d %s, want 200 READY: %.200s", when, got.status, p.State, got.body)
		}
		if w, err := f.st.Ledger().GetWrapUp(ctx, callID, id); err != nil || w.Note != note {
			t.Errorf("%s: the stored note is %q, %v, want %q", when, w.Note, err, note)
		}
	}

	readsTheCall("in after-call work")
	files("in after-call work", "called back about the invoice")
	readsTheCall("back in READY")
	files("back in READY", "and the credit note")

	if got := send(http.MethodPost, "/agent/logout", nil); got.status != http.StatusOK {
		t.Errorf("sign-out: status %d: %.200s", got.status, got.body)
	}
	if got := send(http.MethodGet, "/agent/wrap-up", nil); got.status != http.StatusNoContent {
		t.Errorf("GET /agent/wrap-up after the sign-out = %d, want 204: %.200s", got.status, got.body)
	}
	if got := send(http.MethodPost, "/agent/wrap-up", nil); got.status != http.StatusConflict {
		t.Errorf("POST /agent/wrap-up after the sign-out = %d, want 409: %.200s", got.status, got.body)
	}
}

// expectStorageDown checks for the one answer to a database that cannot be
// asked.
func expectStorageDown(t *testing.T, what string, status int, body []byte) {
	t.Helper()
	if status != http.StatusServiceUnavailable || !strings.Contains(string(body), string(CodeStorageDown)) {
		t.Errorf("%s = %d %.200s, want 503 STORAGE_DOWN", what, status, body)
	}
}

// Presence that cannot be read is not presence that says no: neither "signed
// out" nor "no wrap-up" is an answer the server can give then. The tables of
// presence are taken away from a real database; the accounts stay readable.
func TestUnreadablePresenceIsStorageDown(t *testing.T) {
	f := newFixtureWithStore(t, func(st *store.Store, d *Deps) {
		d.Agents = agents.NewService(st.Agents(), noSwitch{}, d.Hub)
	})
	send := func(method, path string) reply {
		return f.do(call{method: method, path: path, cookie: f.agent.cookie})
	}
	if got := send(http.MethodPost, "/agent/login"); got.status != http.StatusOK {
		t.Fatalf("sign-in: status %d: %.200s", got.status, got.body)
	}

	// First only the write fails.
	f.exec(`CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS
	        $$ BEGIN RAISE EXCEPTION 'refused by the test'; END $$`)
	f.exec(`CREATE TRIGGER refuse BEFORE UPDATE ON agent_states FOR EACH ROW EXECUTE FUNCTION refuse()`)
	got := send(http.MethodPost, "/agent/logout")
	expectStorageDown(t, "POST /agent/logout with the write refused", got.status, got.body)
	got = send(http.MethodGet, "/agent/presence")
	var p api.Presence
	if err := json.Unmarshal(got.body, &p); err != nil || got.status != http.StatusOK || p.State != api.AgentStateNOTREADY {
		t.Errorf("presence after the refused sign-out = %d %s (%v), want 200 NOT_READY", got.status, p.State, err)
	}

	f.exec(`ALTER TABLE extension_devices RENAME TO extension_devices_away`)
	for _, op := range []struct{ method, path string }{
		{http.MethodGet, "/agent/presence"},
		{http.MethodGet, "/agent/wrap-up"},
		{http.MethodPost, "/agent/wrap-up"},
		{http.MethodPost, "/agent/ready"},
		{http.MethodGet, "/auth/me"},
	} {
		got := send(op.method, op.path)
		expectStorageDown(t, op.method+" "+op.path, got.status, got.body)
	}
}

// awayPresence is a presence service whose database cannot be asked. Only the
// phone of an agent may still be known, for the check that follows it.
type awayPresence struct {
	dialerPresence
	isPresenceRead bool
}

func (a awayPresence) Presence(ctx context.Context, id uuid.UUID) (agents.Presence, error) {
	if a.isPresenceRead {
		return a.dialerPresence.Presence(ctx, id)
	}
	return agents.Presence{}, agents.ErrStorage
}

func (awayPresence) DeviceAtExtension(context.Context, string) (bool, bool, bool, error) {
	return false, false, false, agents.ErrStorage
}

// Placing a call and listening in both start from somebody's phone, and one
// that cannot be read is neither missing nor somebody else's.
func TestACallAtAPhoneThatCannotBeReadIsStorageDown(t *testing.T) {
	t.Parallel()
	agentID := uuid.Must(uuid.NewV7())
	for _, tc := range []struct {
		name   string
		agents awayPresence
		body   string
	}{
		{"their own phone", awayPresence{}, `{"kind":"AGENT_OUTBOUND","to":"18600000000"}`},
		{"a named phone, whose is unknown", awayPresence{}, `{"kind":"AGENT_OUTBOUND","to":"18600000000","extensionNumber":"1008"}`},
		{"a named phone, its state unknown", awayPresence{isPresenceRead: true},
			`{"kind":"AGENT_OUTBOUND","to":"18600000000","extensionNumber":"1008"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := &Server{outbound: &recordingOutbound{}, agents: tc.agents}
			r := httptest.NewRequest(http.MethodPost, "/api/v1/calls", strings.NewReader(tc.body))
			r = r.WithContext(contextWithIdentity(r.Context(),
				auth.Identity{UserID: uuid.Must(uuid.NewV7()), Role: auth.RoleAgent}, agentID))
			w := httptest.NewRecorder()
			srv.CreateCall(w, r)
			expectStorageDown(t, "POST /calls", w.Code, w.Body.Bytes())
		})
	}
	t.Run("listening in", func(t *testing.T) {
		t.Parallel()
		calls := &monitoringCalls{}
		srv := &Server{calls: calls, agents: awayPresence{}, agentDir: dialerDirectory{}}
		w := monitorAs(t, srv, uuid.Must(uuid.NewV7()), `{"mode":"WHISPER","agentId":"`+agentID.String()+`"}`)
		expectStorageDown(t, "POST /calls/{callId}/monitor", w.Code, w.Body.Bytes())
		if calls.mode != "" {
			t.Errorf("the switch was asked to raise %q anyway", calls.extension)
		}
	})
}
