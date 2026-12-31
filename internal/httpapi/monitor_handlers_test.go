// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/agents"
	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
)

// monitoringCalls records the one eavesdrop asked for.
type monitoringCalls struct {
	stubCalls
	callID, agentID uuid.UUID
	extension, mode string
	err             error
}

func (c *monitoringCalls) Monitor(_ context.Context, callID, agentID, _ uuid.UUID, extension, mode string) error {
	c.callID, c.agentID, c.extension, c.mode = callID, agentID, extension, mode
	return c.err
}

// deskedSupervisor supervises without staffing a queue: they are signed in
// nowhere, and the only phone that is theirs is the one bound in
// configuration, which is bound, or none when that is empty.
type deskedSupervisor struct {
	dialerPresence
	bound string
}

func (deskedSupervisor) Presence(context.Context, uuid.UUID) (agents.Presence, error) {
	return agents.Presence{}, nil
}

func (d deskedSupervisor) BoundExtensionFor(context.Context, uuid.UUID) (string, error) {
	return d.bound, nil
}

// oneAgentDirectory is an account with a fixed agent identity, so a test can
// ask what happens when a supervisor names themselves.
type oneAgentDirectory struct{ agentID uuid.UUID }

func (d oneAgentDirectory) AgentIDForUser(*http.Request, uuid.UUID) (uuid.UUID, error) {
	return d.agentID, nil
}

func (oneAgentDirectory) QueuesForAgent(*http.Request, uuid.UUID) ([]uuid.UUID, error) {
	return nil, nil
}

func (oneAgentDirectory) AgentsForQueues(*http.Request, []uuid.UUID) ([]uuid.UUID, error) {
	return nil, nil
}

func monitorAs(t *testing.T, srv *Server, callID uuid.UUID, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/calls/"+callID.String()+"/monitor", strings.NewReader(body))
	// The agent identity the middleware would have resolved for this account:
	// a supervisor listens in from the phone bound to their own seat, so the
	// directory the server was built with is what supplies it.
	agentID := []uuid.UUID{}
	if srv.agentDir != nil {
		if resolved, err := srv.agentDir.AgentIDForUser(r, uuid.Must(uuid.NewV7())); err == nil {
			agentID = append(agentID, resolved)
		}
	}
	r = r.WithContext(contextWithIdentity(r.Context(), auth.Identity{
		UserID: uuid.Must(uuid.NewV7()), Role: auth.RoleAdmin,
	}, agentID...))
	w := httptest.NewRecorder()
	srv.MonitorCall(w, r, callID)
	return w
}

// The phone is the supervisor's own and is never asked for: a supervisor who
// staffs no queue is reached at the extension bound to their account. A
// registration is all it takes, not a sign-in: the phone is checked only for
// being registered and answering, and a phone that is neither, or no phone
// bound at all, is refused before anything rings.
func TestASupervisorListensFromTheirBoundPhone(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, bound string
		want        int
		message     string
	}{
		{"registered and answering", "1009", http.StatusAccepted, ""},
		{"not registered", "1010", http.StatusConflict, "the phone is not registered"},
		{"not answering", "1011", http.StatusConflict, "the phone is not answering"},
		{"never seen", "1999", http.StatusConflict, "no such phone"},
		{"no phone bound", "", http.StatusConflict, "this account has no phone; bind one to it first"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			calls := &monitoringCalls{}
			srv := &Server{calls: calls, agents: deskedSupervisor{bound: tc.bound}, agentDir: dialerDirectory{}}
			callID, agentID := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())

			w := monitorAs(t, srv, callID, `{"mode":"WHISPER","agentId":"`+agentID.String()+`"}`)
			if w.Code != tc.want {
				t.Fatalf("http = %d, want %d: %s", w.Code, tc.want, w.Body)
			}
			if tc.want != http.StatusAccepted {
				if !strings.Contains(w.Body.String(), tc.message) {
					t.Errorf("message = %s, want %q", w.Body, tc.message)
				}
				if calls.mode != "" {
					t.Errorf("the switch was asked to raise %q anyway", calls.extension)
				}
				return
			}
			if calls.callID != callID || calls.agentID != agentID || calls.mode != "WHISPER" {
				t.Errorf("monitored %+v, want the call, agent and mode the request named", calls)
			}
			if calls.extension != tc.bound {
				t.Errorf("listened from %q, want the phone bound to the account (%s)", calls.extension, tc.bound)
			}
		})
	}
}

// A supervisor who has taken a seat on the floor is at that seat, not at the
// desk configuration remembers.
func TestAStaffedSupervisorListensFromTheSeatTheySignedInAt(t *testing.T) {
	t.Parallel()
	calls := &monitoringCalls{}
	srv := &Server{calls: calls, agents: dialerPresence{}, agentDir: dialerDirectory{}}

	w := monitorAs(t, srv, uuid.Must(uuid.NewV7()), `{"mode":"LISTEN","agentId":"`+uuid.Must(uuid.NewV7()).String()+`"}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("http = %d: %s", w.Code, w.Body)
	}
	if calls.extension != "1008" {
		t.Errorf("listened from %q, want the phone presence says they are at", calls.extension)
	}
}

// An account with no agent identity has no phone of its own, and monitoring
// from somebody else's handset is not on offer: it would put a live
// conversation into a stranger's phone.
func TestAnAccountWithNoPhoneCannotListen(t *testing.T) {
	t.Parallel()
	calls := &monitoringCalls{}
	srv := &Server{calls: calls, agents: dialerPresence{}, agentDir: noAgents{}}

	w := monitorAs(t, srv, uuid.Must(uuid.NewV7()), `{"mode":"LISTEN","agentId":"`+uuid.Must(uuid.NewV7()).String()+`"}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("http = %d: %s", w.Code, w.Body)
	}
	if calls.mode != "" {
		t.Error("the switch was asked to raise a phone nobody owns")
	}
}

// The refusals keep their meaning: an agent not on the call is a conflict, a
// mode the switch does not know never reaches it, and listening to yourself is
// a feedback loop rather than supervision.
func TestMonitorRefusals(t *testing.T) {
	t.Parallel()
	calls := &monitoringCalls{err: telephony.ErrNoAgentLeg}
	self := uuid.Must(uuid.NewV7())
	srv := &Server{calls: calls, agents: deskedSupervisor{bound: "1009"}, agentDir: oneAgentDirectory{agentID: self}}
	other := uuid.Must(uuid.NewV7()).String()

	w := monitorAs(t, srv, uuid.Must(uuid.NewV7()), `{"mode":"LISTEN","agentId":"`+other+`"}`)
	if w.Code != http.StatusConflict {
		t.Errorf("agent not on the call: http = %d, want 409", w.Code)
	}
	calls.err = telephony.ErrCallNotFound
	w = monitorAs(t, srv, uuid.Must(uuid.NewV7()), `{"mode":"LISTEN","agentId":"`+other+`"}`)
	if w.Code != http.StatusNotFound {
		t.Errorf("unknown call: http = %d, want 404", w.Code)
	}
	calls.err = errors.New("boom")
	w = monitorAs(t, srv, uuid.Must(uuid.NewV7()), `{"mode":"SHOUT","agentId":"`+other+`"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Errorf("unknown mode: http = %d, want 422", w.Code)
	}
	if calls.mode == "SHOUT" {
		t.Error("an unknown mode reached the switch")
	}
	w = monitorAs(t, srv, uuid.Must(uuid.NewV7()), `{"mode":"LISTEN","agentId":"`+self.String()+`"}`)
	if w.Code != http.StatusConflict {
		t.Errorf("monitoring yourself: http = %d, want 409", w.Code)
	}
}

func (oneAgentDirectory) UserIDForAgent(*http.Request, uuid.UUID) (uuid.UUID, error) {
	return uuid.Must(uuid.NewV7()), nil
}
