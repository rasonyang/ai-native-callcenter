// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/agents"
	"github.com/rasonyang/ai-native-callcenter/internal/api"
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
