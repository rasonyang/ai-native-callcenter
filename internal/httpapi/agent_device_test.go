// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/agents"
	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/config"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
)

// deviceStore is the smallest agents.Store that lets the real service run
// behind the real handlers: two agents, each bound to a phone.
type deviceStore struct {
	mu       sync.Mutex
	profiles map[uuid.UUID]agents.Profile
	numbers  map[uuid.UUID]string // extension id -> number
	presence map[uuid.UUID]agents.Presence
	devices  map[string]agents.Device
}

// storedPresence reads an agent's presence from the service.
func storedPresence(t *testing.T, svc *agents.Service, agentID uuid.UUID) agents.Presence {
	t.Helper()
	p, err := svc.Presence(context.Background(), agentID)
	if err != nil {
		t.Fatalf("Presence() error = %v", err)
	}
	return p
}

// No test on this store gives the service an instance id, so no call is stored.
func (s *deviceStore) SaveCall(context.Context, uuid.UUID, string) error           { return nil }
func (s *deviceStore) ClearCall(context.Context, uuid.UUID, string) error          { return nil }
func (s *deviceStore) ClearCallsExcept(context.Context, string, []uuid.UUID) error { return nil }

func (s *deviceStore) LoadPresence(_ context.Context, id uuid.UUID) (agents.Presence, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.presenceLocked(id), nil
}
func (s *deviceStore) presenceLocked(id uuid.UUID) agents.Presence {
	p := s.presence[id]
	p.BoundExtensionNumber = s.profiles[id].ExtensionNumber
	number := p.ExtensionNumber
	if number == "" {
		number = p.BoundExtensionNumber
	}
	d := s.devices[number]
	p.IsRegistered, p.IsDeviceInService = d.IsRegistered, d.IsInService
	return p
}
func (s *deviceStore) ChangePresence(_ context.Context, id uuid.UUID, _ string, apply func(*agents.Presence) error) (agents.Presence, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	before := s.presenceLocked(id)
	p := before
	if err := apply(&p); err != nil {
		return before, err
	}
	s.presence[id] = p
	return p, nil
}
func (s *deviceStore) AgentSignedInAt(_ context.Context, number string) (uuid.UUID, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, p := range s.presence {
		if p.ExtensionNumber == number && !p.IsLoggedOut() {
			return id, true, nil
		}
	}
	return uuid.Nil, false, nil
}
func (s *deviceStore) AgentNamed(context.Context, string) (uuid.UUID, bool, error) {
	return uuid.Nil, false, errors.New("unused")
}
func (s *deviceStore) SignedInAgents(context.Context) ([]uuid.UUID, error) {
	return nil, errors.New("unused")
}
func (s *deviceStore) LoadDevice(_ context.Context, number string) (agents.Device, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.devices[number]
	return d, ok, nil
}
func (s *deviceStore) SaveDevice(_ context.Context, number string, d agents.Device) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.devices[number] = d
	return nil
}
func (s *deviceStore) Now(context.Context) (time.Time, error) {
	return time.Time{}, errors.New("unused")
}
func (s *deviceStore) MarkUnlistedDevices(context.Context, time.Time, []string) ([]string, error) {
	return nil, errors.New("unused")
}
func (s *deviceStore) AgentProfile(_ context.Context, id uuid.UUID) (agents.Profile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.profiles[id]
	if !ok {
		return agents.Profile{}, fmt.Errorf("%w: no such agent", agents.ErrUnknownAgent)
	}
	return p, nil
}
func (s *deviceStore) AgentBoundTo(_ context.Context, number string) (uuid.UUID, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, p := range s.profiles {
		if p.ExtensionNumber == number {
			return id, true, nil
		}
	}
	return uuid.Nil, false, nil
}
func (s *deviceStore) Roster(context.Context) ([]agents.RosterEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []agents.RosterEntry
	for id, prof := range s.profiles {
		p := s.presenceLocked(id)
		out = append(out, agents.RosterEntry{
			AgentID: id, DisplayName: prof.DisplayName, State: p.CurrentState(),
			CallcenterName: prof.CallcenterName,
			Extension:      p.ExtensionNumber, DefaultExtensionNumber: prof.ExtensionNumber,
			IsRegistered: p.IsRegistered, IsDeviceInService: p.IsDeviceInService,
		})
	}
	return out, nil
}
func (s *deviceStore) CreateAgent(context.Context, agents.AgentConfig) (agents.AgentConfig, error) {
	return agents.AgentConfig{}, errors.New("unused")
}
func (s *deviceStore) UpdateAgent(_ context.Context, cfg agents.AgentConfig) (agents.AgentConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prof := s.profiles[cfg.AgentID]
	prof.CallcenterName = cfg.CallcenterName
	prof.ExtensionID = cfg.DefaultExtensionID
	prof.ExtensionNumber = ""
	if cfg.DefaultExtensionID != nil {
		prof.ExtensionNumber = s.numbers[*cfg.DefaultExtensionID]
	}
	s.profiles[cfg.AgentID] = prof
	return cfg, nil
}
func (s *deviceStore) DeleteAgent(_ context.Context, id uuid.UUID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.profiles, id)
	delete(s.presence, id)
	return nil
}

type streamRecorder struct {
	mu   sync.Mutex
	sent []events.Event
}

func (r *streamRecorder) Publish(_ context.Context, ev events.Event, _ events.Scope) events.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent = append(r.sent, ev)
	return ev
}

func (r *streamRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.sent)
}

// lastFor is the latest event addressed to one agent, which is what that
// agent's stream last said.
func (r *streamRecorder) lastFor(agentID uuid.UUID) (events.Event, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := len(r.sent) - 1; i >= 0; i-- {
		if r.sent[i].AgentID != nil && *r.sent[i].AgentID == agentID {
			return r.sent[i], true
		}
	}
	return events.Event{}, false
}

type deviceFloor struct {
	srv    *Server
	svc    *agents.Service
	store  *deviceStore
	stream *streamRecorder
	wei    uuid.UUID // bound to 1001
	ben    uuid.UUID // bound to 1002
	weiExt uuid.UUID
}

type noSwitch struct{}

func (noSwitch) AddCallcenterAgent(string) error                      { return nil }
func (noSwitch) DeleteCallcenterAgent(string) error                   { return nil }
func (noSwitch) DeleteCallcenterTier(string, string) error            { return nil }
func (noSwitch) CallcenterTiers() (map[string][]string, error)        { return nil, nil }
func (noSwitch) CallcenterAgents() ([]string, error)                  { return nil, nil }
func (noSwitch) SetCallcenterAgentContact(string, string, bool) error { return nil }
func (noSwitch) SetCallcenterAgentStatus(string, string) error        { return nil }
func (noSwitch) SetCallcenterAgentWrapUp(string, int) error           { return nil }
func (noSwitch) SetCallcenterAgentMaxNoAnswer(string, int) error      { return nil }
func (noSwitch) SetCallcenterAgentNoAnswerDelay(string, int) error    { return nil }
func (noSwitch) SetCallcenterAgentRejectDelay(string, int) error      { return nil }
func (noSwitch) SetCallcenterAgentBusyDelay(string, int) error        { return nil }
func (noSwitch) ClearCallcenterAgentHoldOff(string) error             { return nil }
func (noSwitch) IsUp() bool                                           { return false }

func newDeviceFloor(t *testing.T) *deviceFloor {
	t.Helper()
	f := &deviceFloor{
		store: &deviceStore{
			profiles: map[uuid.UUID]agents.Profile{}, numbers: map[uuid.UUID]string{},
			presence: map[uuid.UUID]agents.Presence{},
			devices:  map[string]agents.Device{},
		},
		stream: &streamRecorder{}, wei: uuid.Must(uuid.NewV7()), ben: uuid.Must(uuid.NewV7()), weiExt: uuid.Must(uuid.NewV7()),
	}
	benExt := uuid.Must(uuid.NewV7())
	f.store.numbers[f.weiExt], f.store.numbers[benExt] = "1001", "1002"
	f.store.profiles[f.wei] = agents.Profile{AgentID: f.wei, CallcenterName: "wei", DisplayName: "Wei", ExtensionNumber: "1001", ExtensionID: &f.weiExt}
	f.store.profiles[f.ben] = agents.Profile{AgentID: f.ben, CallcenterName: "ben", DisplayName: "Ben", ExtensionNumber: "1002", ExtensionID: &benExt}
	f.svc = agents.NewService(f.store, noSwitch{}, f.stream)
	f.srv = New(config.Config{}, Deps{Agents: f.svc, AgentDir: staffedAgent{}})
	return f
}

func (f *deviceFloor) as(agentID uuid.UUID, method, target, body string) *http.Request {
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, target, nil)
	} else {
		r = httptest.NewRequest(method, target, strings.NewReader(body))
	}
	return r.WithContext(contextWithIdentity(r.Context(),
		auth.Identity{UserID: uuid.Must(uuid.NewV7()), Role: auth.RoleAgent}, agentID))
}

func (f *deviceFloor) login(agentID uuid.UUID, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	f.srv.AgentLogin(w, f.as(agentID, http.MethodPost, "/api/v1/agent/login", body))
	return w
}

type phoneView struct {
	IsDeviceRegistered bool    `json:"isDeviceRegistered"`
	DeviceAccount      *string `json:"deviceAccount"`
}

func decodeView(t *testing.T, where string, raw []byte) phoneView {
	t.Helper()
	var v phoneView
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("%s: %v: %s", where, err, raw)
	}
	return v
}

// agree reads the phone through every surface and fails unless they say the
// same thing, and the thing they say is want.
func (f *deviceFloor) agree(t *testing.T, step string, agentID uuid.UUID, want bool) {
	t.Helper()
	views := map[string]phoneView{}

	w := httptest.NewRecorder()
	f.srv.GetAgentPresence(w, f.as(agentID, http.MethodGet, "/api/v1/agent/presence", ""))
	views["GET /agent/presence"] = decodeView(t, "presence", w.Body.Bytes())

	w = httptest.NewRecorder()
	f.srv.GetMe(w, f.as(agentID, http.MethodGet, "/api/v1/auth/me", ""))
	views["GET /auth/me"] = decodeView(t, "me", w.Body.Bytes())

	w = httptest.NewRecorder()
	f.srv.ListAgents(w, f.as(agentID, http.MethodGet, "/api/v1/agents", ""))
	var roster struct {
		Items []struct {
			AgentID      uuid.UUID `json:"agentId"`
			IsRegistered bool      `json:"isRegistered"`
		} `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &roster); err != nil {
		t.Fatal(err)
	}
	for _, row := range roster.Items {
		if row.AgentID == agentID {
			views["GET /agents"] = phoneView{IsDeviceRegistered: row.IsRegistered}
			if row.IsRegistered {
				ext := f.store.profiles[agentID].ExtensionNumber
				views["GET /agents"] = phoneView{IsDeviceRegistered: true, DeviceAccount: &ext}
			}
		}
	}
	if last, ok := f.stream.lastFor(agentID); ok {
		// The last thing the agent's stream said about their own phone.
		p := last.Payload
		reg, _ := p["isDeviceRegistered"].(bool)
		v := phoneView{IsDeviceRegistered: reg}
		if a, ok := p["deviceAccount"].(string); ok {
			v.DeviceAccount = &a
		}
		views["last SSE payload"] = v
	}

	for name, v := range views {
		if v.IsDeviceRegistered != want {
			t.Errorf("%s: %s says isDeviceRegistered = %v, want %v", step, name, v.IsDeviceRegistered, want)
		}
		if v.IsDeviceRegistered != (v.DeviceAccount != nil) {
			t.Errorf("%s: %s: isDeviceRegistered %v with deviceAccount %v", step, name, v.IsDeviceRegistered, v.DeviceAccount)
		}
	}
}

func TestSignInRefusesAnyRequestThatNamesAnExtension(t *testing.T) {
	t.Parallel()
	for _, body := range []string{
		`{"extensionNumber":"1001"}`, // the agent's own
		`{"extensionNumber":"1002"}`, // a colleague's
		`{"foo":1}`,
	} {
		f := newDeviceFloor(t)
		w := f.login(f.wei, body)
		if w.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: status = %d, want 422: %s", body, w.Code, w.Body)
		}
		if !strings.Contains(w.Body.String(), string(CodeValidationFailed)) {
			t.Errorf("%s: body %s does not carry %s", body, w.Body, CodeValidationFailed)
		}
		if !storedPresence(t, f.svc, f.wei).IsLoggedOut() {
			t.Errorf("%s: presence moved", body)
		}
		if n := f.stream.count(); n != 0 {
			t.Errorf("%s: %d events published", body, n)
		}
	}
}

func TestSignInWithAnEmptyBodyOrNoBodyLandsAtTheBoundExtension(t *testing.T) {
	t.Parallel()
	for _, body := range []string{``, `{}`, `null`} {
		f := newDeviceFloor(t)
		w := f.login(f.wei, body)
		if w.Code != http.StatusOK {
			t.Fatalf("%q: status = %d: %s", body, w.Code, w.Body)
		}
		if got := storedPresence(t, f.svc, f.wei).ExtensionNumber; got != "1001" {
			t.Errorf("%q: signed in at %q, want the bound 1001", body, got)
		}
	}
}

func TestSignInWithNoBindingIsAConflict(t *testing.T) {
	t.Parallel()
	f := newDeviceFloor(t)
	drifter := uuid.Must(uuid.NewV7())
	f.store.profiles[drifter] = agents.Profile{AgentID: drifter, DisplayName: "Dee"}
	if w := f.login(drifter, `{}`); w.Code != http.StatusConflict {
		t.Errorf("status = %d, want 409: %s", w.Code, w.Body)
	}
}

func TestRebindingASignedInAgentIsAConflictThatChangesNothing(t *testing.T) {
	t.Parallel()
	f := newDeviceFloor(t)
	if w := f.login(f.wei, ``); w.Code != http.StatusOK {
		t.Fatalf("sign-in: %d %s", w.Code, w.Body)
	}
	told := f.stream.count()
	other := uuid.Must(uuid.NewV7())
	f.store.numbers[other] = "1009"

	for name, body := range map[string]string{
		"another extension": fmt.Sprintf(`{"callcenterName":"wei","defaultExtensionId":%q}`, other),
		"cleared":           `{"callcenterName":"wei"}`,
	} {
		w := httptest.NewRecorder()
		f.srv.UpdateAgent(w, f.as(f.wei, http.MethodPut, "/api/v1/agents/"+f.wei.String(), body), f.wei)
		if w.Code != http.StatusConflict {
			t.Errorf("%s: status = %d, want 409: %s", name, w.Code, w.Body)
		}
		if got := f.store.profiles[f.wei]; got.ExtensionNumber != "1001" || *got.ExtensionID != f.weiExt {
			t.Errorf("%s: binding changed: %+v", name, got)
		}
		if p := storedPresence(t, f.svc, f.wei); p.IsLoggedOut() || p.ExtensionNumber != "1001" {
			t.Errorf("%s: presence changed: %+v", name, p)
		}
	}
	if f.stream.count() != told {
		t.Error("a refused rebind published an event")
	}

	// Renaming while signed in is refused for the same reason: the switch entry
	// under the old name belongs to a live session.
	w := httptest.NewRecorder()
	body := fmt.Sprintf(`{"callcenterName":"wei2","defaultExtensionId":%q}`, f.weiExt)
	f.srv.UpdateAgent(w, f.as(f.wei, http.MethodPut, "/api/v1/agents/"+f.wei.String(), body), f.wei)
	if w.Code != http.StatusConflict {
		t.Errorf("rename while signed in: status = %d, want 409: %s", w.Code, w.Body)
	}
	if got := f.store.profiles[f.wei]; got.CallcenterName != "wei" {
		t.Errorf("refused rename changed the name to %q", got.CallcenterName)
	}

	// Signed out, the same rename goes through.
	w = httptest.NewRecorder()
	f.srv.AgentLogout(w, f.as(f.wei, http.MethodPost, "/api/v1/agent/logout", ""))
	if w.Code != http.StatusOK {
		t.Fatalf("logout: %d %s", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	f.srv.UpdateAgent(w, f.as(f.wei, http.MethodPut, "/api/v1/agents/"+f.wei.String(), body), f.wei)
	if w.Code != http.StatusOK {
		t.Errorf("rename: status = %d, want 200: %s", w.Code, w.Body)
	}
}

// The phone is read through four surfaces; after every step they agree.
func TestEverySurfaceAgreesOnWhetherThePhoneIsRegistered(t *testing.T) {
	t.Parallel()
	f := newDeviceFloor(t)
	ctx := context.Background()

	f.agree(t, "before any signal", f.wei, false)

	f.svc.ObserveDevice(ctx, "1001", agents.SignalRegistered)
	f.agree(t, "registered while signed out", f.wei, true)
	f.agree(t, "a colleague's phone is not theirs", f.ben, false)

	if w := f.login(f.wei, `{}`); w.Code != http.StatusOK {
		t.Fatalf("sign-in: %d %s", w.Code, w.Body)
	}
	f.agree(t, "signed in", f.wei, true)

	f.svc.ObserveDevice(ctx, "1001", agents.SignalUnreachable)
	f.agree(t, "registered but not answering", f.wei, true)

	f.svc.ObserveDevice(ctx, "1001", agents.SignalUnregistered)
	f.agree(t, "unregistered while signed in", f.wei, false)

	w := httptest.NewRecorder()
	f.srv.AgentLogout(w, f.as(f.wei, http.MethodPost, "/api/v1/agent/logout", ""))
	f.agree(t, "signed out, phone gone", f.wei, false)

	f.svc.ObserveDevice(ctx, "1001", agents.SignalRegistered)
	f.agree(t, "registered again while signed out", f.wei, true)
	if got, _ := f.stream.lastFor(f.wei); got.Type != events.TypeDeviceRegistered {
		t.Errorf("last event = %s, want DEVICE_REGISTERED", got.Type)
	}
}

// A page holding a phone has to know whose phone it is before anybody signs
// in, and a supervisor never signs in. So presence names the agent's extension
// either way: the one signed in at, the bound one while nobody is, and none
// when nothing is bound.
func TestPresenceNamesTheAgentsExtensionWhetherOrNotTheyAreSignedIn(t *testing.T) {
	t.Parallel()
	f := newDeviceFloor(t)
	drifter := uuid.Must(uuid.NewV7())
	f.store.profiles[drifter] = agents.Profile{AgentID: drifter, DisplayName: "Dee"}

	str := func(s *string) string {
		if s == nil {
			return "null"
		}
		return *s
	}
	check := func(step string, agentID uuid.UUID, wantState api.AgentState, wantExtension, wantAccount string) {
		t.Helper()
		w := httptest.NewRecorder()
		f.srv.GetAgentPresence(w, f.as(agentID, http.MethodGet, "/api/v1/agent/presence", ""))
		if w.Code != http.StatusOK {
			t.Fatalf("%s: status = %d: %s", step, w.Code, w.Body)
		}
		var got api.Presence
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
			t.Fatal(err)
		}
		if got.State != wantState {
			t.Errorf("%s: state = %s, want %s", step, got.State, wantState)
		}
		if _, ok := raw["extensionNumber"]; ok != (wantExtension != "") {
			t.Errorf("%s: extensionNumber present = %v in %s, want %v", step, ok, w.Body, wantExtension != "")
		}
		if wantExtension != "" && str(got.ExtensionNumber) != wantExtension {
			t.Errorf("%s: extensionNumber = %s, want %s", step, str(got.ExtensionNumber), wantExtension)
		}
		if str(got.DeviceAccount) != wantAccount {
			t.Errorf("%s: deviceAccount = %s, want %s", step, str(got.DeviceAccount), wantAccount)
		}
	}

	check("signed out, phone not registered", f.wei, api.AgentStateLOGGEDOUT, "1001", "null")
	f.svc.ObserveDevice(context.Background(), "1001", agents.SignalRegistered)
	check("signed out, phone registered", f.wei, api.AgentStateLOGGEDOUT, "1001", "1001")
	check("signed out, nothing bound", drifter, api.AgentStateLOGGEDOUT, "", "null")

	if w := f.login(f.wei, ``); w.Code != http.StatusOK {
		t.Fatalf("sign-in: %d %s", w.Code, w.Body)
	}
	check("signed in", f.wei, api.AgentStateNOTREADY, "1001", "1001")

	// The API refuses to move a signed-in agent's binding, but a database
	// edit does not ask it. Signed in, the seat is what presence names.
	prof := f.store.profiles[f.wei]
	prof.ExtensionNumber = "1009"
	f.store.profiles[f.wei] = prof
	check("signed in, binding moved underneath", f.wei, api.AgentStateNOTREADY, "1001", "1001")
}
