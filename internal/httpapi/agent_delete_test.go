// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/agents"
	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/config"
)

// deleteSwitch is a switch that is up and remembers what it was told, so the
// delete's answer can be checked the way an operator checks the switch: what
// does `agent list` and `tier list` hold now?
type deleteSwitch struct {
	mu       sync.Mutex
	commands []string
	tiers    map[string][]string
}

func (s *deleteSwitch) record(format string, args ...any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.commands = append(s.commands, strings.TrimSpace(fmt.Sprintf(format, args...)))
	return nil
}

func (s *deleteSwitch) AddCallcenterAgent(name string) error {
	return s.record("agent add %s", name)
}
func (s *deleteSwitch) SetCallcenterAgentContact(name, ext string, auto bool) error {
	return s.record("contact %s %s", name, ext)
}
func (s *deleteSwitch) SetCallcenterAgentStatus(name, status string) error {
	return s.record("status %s %s", name, status)
}
func (s *deleteSwitch) SetCallcenterAgentWrapUp(name string, sec int) error {
	return s.record("wrapup %s %d", name, sec)
}
func (s *deleteSwitch) SetCallcenterAgentMaxNoAnswer(name string, count int) error {
	return s.record("max_no_answer %s %d", name, count)
}
func (s *deleteSwitch) SetCallcenterAgentNoAnswerDelay(name string, sec int) error {
	return s.record("no_answer_delay_time %s %d", name, sec)
}
func (s *deleteSwitch) SetCallcenterAgentRejectDelay(name string, sec int) error {
	return s.record("reject_delay_time %s %d", name, sec)
}
func (s *deleteSwitch) SetCallcenterAgentBusyDelay(name string, sec int) error {
	return s.record("busy_delay_time %s %d", name, sec)
}
func (s *deleteSwitch) ClearCallcenterAgentHoldOff(name string) error {
	return s.record("holdoff_clear %s", name)
}
func (s *deleteSwitch) DeleteCallcenterAgent(name string) error {
	return s.record("agent del %s", name)
}
func (s *deleteSwitch) CallcenterTiers() (map[string][]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string][]string, len(s.tiers))
	for agent, queues := range s.tiers {
		out[agent] = append([]string(nil), queues...)
	}
	return out, nil
}
func (s *deleteSwitch) DeleteCallcenterTier(queue, agent string) error {
	return s.record("tier del %s %s", queue, agent)
}
func (s *deleteSwitch) CallcenterAgents() ([]string, error) {
	return nil, errors.New("unused")
}
func (s *deleteSwitch) IsUp() bool { return true }

// holds reads what the switch would answer for the agent's name: whether any
// command naming it ever ran, at all.
func (s *deleteSwitch) holds(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.commands {
		if strings.Contains(c, name) {
			return true
		}
	}
	return false
}

// An agent the switch knows stays offered calls until the switch is told the
// identity is gone. The refusal of a signed-in delete says so in words the
// operator can act on. (#916)
func TestDeletingASignedInAgentOverTheAPISaysWhatToDo(t *testing.T) {
	t.Parallel()
	f := newDeviceFloor(t)
	sw := &deleteSwitch{tiers: map[string][]string{"wei": {"support-en"}}}
	f.svc = agents.NewService(f.store, sw, f.stream)
	f.srv = New(config.Config{}, Deps{Agents: f.svc, AgentDir: staffedAgent{}})

	if w := f.login(f.wei, ``); w.Code != http.StatusOK {
		t.Fatalf("sign-in: %d %s", w.Code, w.Body)
	}

	w := httptest.NewRecorder()
	f.srv.DeleteAgent(w, f.as(f.wei, http.MethodDelete, "/api/v1/agents/"+f.wei.String(), ""), f.wei)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %s", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), string(CodeConflict)) {
		t.Errorf("body does not carry %s: %s", CodeConflict, w.Body)
	}
	if !strings.Contains(w.Body.String(), "sign the agent out, then delete") {
		t.Errorf("the 409 does not say what to do: %s", w.Body)
	}
	if _, ok := f.store.profiles[f.wei]; !ok {
		t.Error("the row did not outlive the refusal")
	}
	if f.svc.Presence(f.wei).IsLoggedOut() {
		t.Error("presence was signed out for the caller")
	}
	if sw.holds("agent del wei") || sw.holds("tier del") {
		t.Errorf("the switch heard %v for a refused delete", sw.commands)
	}
}

// Signed out, the same delete goes through and the switch ends with nothing
// under the name: not the agent, not a tier a queue could offer to.
func TestForceLogoutThenDeleteLeavesNothingOnTheSwitch(t *testing.T) {
	t.Parallel()
	f := newDeviceFloor(t)
	sw := &deleteSwitch{tiers: map[string][]string{"wei": {"support-en", "support-zh"}}}
	f.svc = agents.NewService(f.store, sw, f.stream)
	f.srv = New(config.Config{}, Deps{Agents: f.svc, AgentDir: staffedAgent{}})
	ctx := context.Background()

	if _, err := f.svc.Login(ctx, f.wei); err != nil {
		t.Fatal(err)
	}

	w := httptest.NewRecorder()
	f.srv.ForceLogoutAgent(w, f.as(f.wei, http.MethodPost, "/api/v1/agents/"+f.wei.String()+"/force-logout", ""), f.wei)
	if w.Code != http.StatusOK {
		t.Fatalf("force-logout: %d %s", w.Code, w.Body)
	}

	w = httptest.NewRecorder()
	f.srv.DeleteAgent(w, f.as(f.wei, http.MethodDelete, "/api/v1/agents/"+f.wei.String(), ""), f.wei)
	if w.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	if _, ok := f.store.profiles[f.wei]; ok {
		t.Error("the row outlived the delete")
	}
	if !sw.holds("agent del wei") {
		t.Error("the switch was never told to forget the agent")
	}
	for _, queue := range []string{"support-en", "support-zh"} {
		if !sw.holds("tier del "+queue+" wei") {
			t.Errorf("the tier on %s was left on the switch", queue)
		}
	}
}

// The delete is an action the audit trail records, under a session or a key.
func TestDeletingAnAgentIsAuditedWhoeverAsked(t *testing.T) {
	t.Parallel()
	for name, ac := range map[string]AuthContext{
		"session": {
			Kind:        SubjectUser,
			SubjectID:   uuid.Must(uuid.NewV7()),
			SubjectName: "admin",
			scopes:      grantedScopes(auth.RoleAdmin),
		},
		"key": {
			Kind:        SubjectKey,
			SubjectID:   uuid.Must(uuid.NewV7()),
			SubjectName: "provisioning",
			scopes:      grantedScopes(auth.RoleAdmin),
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDeviceFloor(t)
			auditor := &fakeAuditor{}
			s := &Server{auditor: auditor, agents: f.svc, agentDir: staffedAgent{}}
			r := chi.NewRouter()
			r.Use(func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					next.ServeHTTP(w, req.WithContext(contextWithAuth(req.Context(), ac)))
				})
			})
			r.Use(s.auditTrail)
			r.Delete("/api/v1/agents/{agentId}", func(w http.ResponseWriter, req *http.Request) {
				agentID, err := uuid.Parse(req.PathValue("agentId"))
				if err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				s.DeleteAgent(w, req, agentID)
			})

			req := httptest.NewRequest(http.MethodDelete, "/api/v1/agents/"+f.wei.String(), nil)
			r.ServeHTTP(httptest.NewRecorder(), req)

			rows := auditor.all()
			if len(rows) != 1 {
				t.Fatalf("recorded %d rows, want 1", len(rows))
			}
			if rows[0].action != "DELETE /api/v1/agents/{agentId}" {
				t.Errorf("action = %q", rows[0].action)
			}
			if rows[0].targetID != f.wei.String() {
				t.Errorf("target = %q", rows[0].targetID)
			}
		})
	}
}
