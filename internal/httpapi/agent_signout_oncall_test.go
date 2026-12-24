// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/agents"
	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/esl"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/sipsession"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
)

// #1006: an agent's own sign-out is refused while they are on a call. Every
// request here goes through the real routing tree and a real database, and every
// leg through the real Coordinator. Needs AICC_TEST_DATABASE_URL.

// monitorRecorder is call control that remembers which phones had a monitoring
// leg ended. The calls of an agent are the real coordinator's.
type monitorRecorder struct {
	stubCalls
	coord *telephony.Coordinator
	mu    sync.Mutex
	ended []string
}

func (m *monitorRecorder) CallsForAgent(agentID uuid.UUID) []telephony.Snapshot {
	return m.coord.CallsForAgent(agentID)
}

func (m *monitorRecorder) CheckLegs(ctx context.Context, agentID uuid.UUID) {
	m.coord.CheckLegs(ctx, agentID)
}

func (m *monitorRecorder) EndMonitoring(_ context.Context, extension string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ended = append(m.ended, extension)
}

func (m *monitorRecorder) phones() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.ended)
}

// signOutFloor is Wei at 1001 and Maria at 1002, ready, and a supervisor with a
// phone at 1009.
type signOutFloor struct {
	*fixture
	agentSvc    *agents.Service
	coord       *telephony.Coordinator
	registry    *telephony.Registry
	stream      *streamRecorder
	monitoring  *monitorRecorder
	sw          *floorSwitch
	wei, maria  seeded
	admin       string
	supervisor  seeded
	agentsStore *store.Store
}

const (
	weiExt, mariaExt, supervisorExt = "1001", "1002", "1009"
	callerNumber                    = "+14155550123"
)

// creatingSignOutFloor lets one floor at a time be built: a scratch database is
// named after the clock, and these subtests start together.
var creatingSignOutFloor sync.Mutex

func newSignOutFloor(t *testing.T) *signOutFloor {
	t.Helper()
	creatingSignOutFloor.Lock()
	defer creatingSignOutFloor.Unlock()
	ctx := context.Background()
	out := &signOutFloor{stream: &streamRecorder{}, monitoring: &monitorRecorder{}, sw: &floorSwitch{}}
	sw := &logoutSwitchRecorder{}
	out.fixture = newFixtureWithStore(t, func(st *store.Store, d *Deps) {
		// The agent service has a pool of its own, so a test can take the
		// database away from it and leave sessions readable.
		own, err := store.Open(ctx, st.Pool.Config().ConnString(), 4)
		if err != nil {
			t.Fatalf("open the agent service's store: %v", err)
		}
		t.Cleanup(own.Close)
		out.agentsStore = own
		out.agentSvc = agents.NewService(own.Agents(), sw, out.stream)
		out.agentSvc.AttachWrapUps(st.Ledger())
		d.Agents = out.agentSvc
		d.Calls = out.monitoring
		// The user routes are mounted with the catalog.
		d.Catalog = catalog.NewService(st.Catalog(), nil, st.Catalog())
		d.SIPSessions = sipsession.New(st.SIPSessions(), out.agentSvc, sw, sipsession.Config{
			SIPDomain: "aicc.test",
			WSSURL:    "wss://aicc.test:7443/",
			Profile:   "internal",
		}, nil, nil)
	})
	registry := telephony.NewRegistry(out.stream)
	t.Cleanup(registry.Shutdown)
	out.coord = telephony.NewCoordinator(registry, telephony.NewAdapter(out.sw, "aicc.test"), out.agentSvc, out.stream)
	out.monitoring.coord = out.coord
	out.registry = registry

	out.wei = out.seedAgent("wei", 1001)
	out.maria = out.seedAgent("maria", 1002)
	out.admin = out.seedAdmin()
	acct, err := out.st.Accounts().Provision(ctx, store.NewAccount{
		Username: "priya", PasswordHash: fixturePasswordHash(), DisplayName: "priya",
		Role: string(auth.RoleSupervisor), CallcenterName: "agent-priya",
		SIPPassword: "sip-priya", ExtensionLow: 1009, ExtensionHigh: 1009,
	})
	if err != nil {
		t.Fatalf("provision the supervisor: %v", err)
	}
	out.supervisor = seeded{userID: acct.UserID, agentID: *acct.AgentID, name: "priya", cookie: out.signIn("priya")}
	out.agentSvc.ObserveDevice(ctx, supervisorExt, agents.SignalRegistered)

	for who, extension := range map[seeded]string{out.wei: weiExt, out.maria: mariaExt} {
		out.agentSvc.ObserveDevice(ctx, extension, agents.SignalRegistered)
		out.signInAgent(who.cookie)
	}
	return out
}

// signInAgent takes the phone credential and goes ready, as the page does.
func (f *signOutFloor) signInAgent(cookie string) {
	f.t.Helper()
	for _, path := range []string{"/agent/sip-session", "/agent/login", "/agent/ready"} {
		if got := f.do(call{method: http.MethodPost, path: path, cookie: cookie}); got.status != http.StatusOK {
			f.t.Fatalf("POST %s: status %d: %.200s", path, got.status, got.body)
		}
	}
}

// channel hands the coordinator one switch event.
func (f *signOutFloor) channel(name, channel, direction string, extra map[string]string) {
	f.t.Helper()
	headers := map[string]string{
		"Event-Name": name, "Unique-ID": channel, "Call-Direction": direction,
		"Caller-Caller-ID-Number": callerNumber, "Caller-Destination-Number": "95012",
		"Hangup-Cause": "NORMAL_CLEARING", "Caller-Context": "public",
	}
	for k, v := range extra {
		headers[k] = v
	}
	ev, ok := telephony.Normalize(esl.NewEvent(headers, ""))
	if !ok {
		f.t.Fatalf("%s does not normalize", name)
	}
	f.coord.Handle(f.t.Context(), ev)
}

// aCall is one call as far as an agent's leg of it has come.
type aCall struct {
	id uuid.UUID
	// hangUp ends every agent leg of it.
	hangUp func()
}

func (f *signOutFloor) queueCall(isAnswered bool) aCall {
	f.t.Helper()
	id := uuid.Must(uuid.NewV7())
	vars := map[string]string{"variable_aicc_call_id": id.String()}
	caller, leg := "caller-"+id.String(), "agent-"+id.String()
	f.channel("CHANNEL_CREATE", caller, "inbound", vars)
	f.channel("CHANNEL_ANSWER", caller, "inbound", vars)
	f.channel("CHANNEL_CREATE", leg, "outbound", map[string]string{
		"variable_dialed_user": weiExt, "variable_cc_member_session_uuid": caller})
	if isAnswered {
		f.channel("CHANNEL_ANSWER", leg, "outbound", vars)
		f.channel("CHANNEL_BRIDGE", leg, "outbound", map[string]string{
			"variable_aicc_call_id": id.String(), "Other-Leg-Unique-ID": caller})
	}
	return aCall{id: id, hangUp: func() { f.channel("CHANNEL_HANGUP_COMPLETE", leg, "outbound", vars) }}
}

// dialOut is Wei's own phone placing a call.
func (f *signOutFloor) dialOut() aCall {
	f.t.Helper()
	leg := "dial-" + uuid.NewString()
	own := map[string]string{"variable_aicc_extension": weiExt, "Caller-Context": "aicc"}
	f.channel("CHANNEL_CREATE", leg, "inbound", own)
	return aCall{hangUp: func() { f.channel("CHANNEL_HANGUP_COMPLETE", leg, "inbound", own) }}
}

// internalCall is Wei ringing Maria.
func (f *signOutFloor) internalCall() aCall {
	f.t.Helper()
	from, to := "from-"+uuid.NewString(), "to-"+uuid.NewString()
	own := map[string]string{"variable_aicc_extension": weiExt, "Caller-Context": "aicc"}
	offered := map[string]string{
		"variable_dialed_user": mariaExt, "variable_aicc_parent_channel": from,
		"variable_aicc_call_type": "INTERNAL", "Caller-Context": "aicc",
	}
	f.channel("CHANNEL_CREATE", from, "inbound", own)
	f.channel("CHANNEL_CREATE", to, "outbound", offered)
	return aCall{hangUp: func() {
		f.channel("CHANNEL_HANGUP_COMPLETE", to, "outbound", offered)
		f.channel("CHANNEL_HANGUP_COMPLETE", from, "inbound", own)
	}}
}

func (f *signOutFloor) presenceBody(cookie string) string {
	f.t.Helper()
	got := f.do(call{method: http.MethodGet, path: "/agent/presence", cookie: cookie})
	if got.status != http.StatusOK {
		f.t.Fatalf("GET /agent/presence: status %d: %.200s", got.status, got.body)
	}
	return string(got.body)
}

func (f *signOutFloor) stateOf(agentID uuid.UUID) agents.State {
	f.t.Helper()
	p, err := f.st.Agents().LoadPresence(context.Background(), agentID)
	if err != nil {
		f.t.Fatalf("load presence: %v", err)
	}
	return p.CurrentState()
}

func (f *signOutFloor) published(typ events.Type) int {
	f.stream.mu.Lock()
	defer f.stream.mu.Unlock()
	n := 0
	for _, ev := range f.stream.sent {
		if ev.Type == typ {
			n++
		}
	}
	return n
}

// secondLeg is Maria dialling Wei's extension while Wei is on a call. The
// dialplan bridges to the phone, busy or not.
type secondLeg struct {
	// the channel ringing Wei's phone
	channel string
	// end is that leg ending with the cause, and then Maria's own.
	end func(cause string)
}

func (f *signOutFloor) mariaDialsWei() secondLeg {
	f.t.Helper()
	from, to := "maria-"+uuid.NewString(), "second-"+uuid.NewString()
	own := map[string]string{"variable_aicc_extension": mariaExt, "Caller-Context": "aicc"}
	offered := map[string]string{
		"variable_dialed_user": weiExt, "variable_aicc_parent_channel": from,
		"variable_aicc_call_type": "INTERNAL", "Caller-Context": "aicc",
	}
	f.channel("CHANNEL_CREATE", from, "inbound", own)
	f.channel("CHANNEL_CREATE", to, "outbound", offered)
	return secondLeg{channel: to, end: func(cause string) {
		ended := maps.Clone(offered)
		ended["Hangup-Cause"] = cause
		f.channel("CHANNEL_HANGUP_COMPLETE", to, "outbound", ended)
		f.channel("CHANNEL_HANGUP_COMPLETE", from, "inbound", own)
	}}
}

// callOf is the call a channel is on.
func (f *signOutFloor) callOf(channel string) uuid.UUID {
	f.t.Helper()
	id, ok := f.registry.CallForChannel(channel)
	if !ok {
		f.t.Fatalf("channel %s is on no call", channel)
	}
	return id
}

// requireCurrentCall reads the call the roster hands a supervisor for an agent.
func (f *signOutFloor) requireCurrentCall(who seeded, want uuid.UUID) {
	f.t.Helper()
	rows, err := f.agentSvc.Roster(context.Background())
	if err != nil {
		f.t.Fatalf("Roster(): %v", err)
	}
	for _, row := range rows {
		if row.AgentID != who.agentID {
			continue
		}
		if row.CurrentCallID == nil || *row.CurrentCallID != want {
			f.t.Errorf("%s: current call = %v, want %s", who.name, row.CurrentCallID, want)
		}
		return
	}
	f.t.Errorf("%s is not on the roster", who.name)
}

// requireRefused asks both sign-outs, the first with a session and with a key,
// and finds nothing changed.
func (f *signOutFloor) requireRefused(who seeded, key string) {
	f.t.Helper()
	before := f.presenceBody(who.cookie)
	loggedOut := f.published(events.TypeAgentLoggedOut)
	for name, c := range map[string]call{
		"POST /agent/logout":                 {method: http.MethodPost, path: "/agent/logout", cookie: who.cookie},
		"POST /agent/logout with an API key": {method: http.MethodPost, path: "/agent/logout", bearer: key, actAs: who.agentID.String()},
		"POST /auth/logout":                  {method: http.MethodPost, path: "/auth/logout", cookie: who.cookie},
	} {
		got := f.do(c)
		if got.status != http.StatusConflict || got.code != "AGENT_ON_CALL" {
			f.t.Errorf("%s: %s = %d %s, want 409 AGENT_ON_CALL", who.name, name, got.status, got.code)
		}
		if set := got.header.Get("Set-Cookie"); set != "" {
			f.t.Errorf("%s: %s set a cookie: %s", who.name, name, set)
		}
	}
	if got := f.do(call{method: http.MethodGet, path: "/auth/me", cookie: who.cookie}); got.status != http.StatusOK {
		f.t.Errorf("%s: GET /auth/me after the refusals = %d, want 200", who.name, got.status)
		return
	}
	if after := f.presenceBody(who.cookie); after != before {
		f.t.Errorf("%s: presence changed:\n before %s\n after  %s", who.name, before, after)
	}
	if !strings.Contains(before, `"isDeviceRegistered":true`) {
		f.t.Errorf("%s: the phone is not registered: %s", who.name, before)
	}
	if _, err := f.st.SIPSessions().Get(context.Background(), who.agentID); err != nil {
		f.t.Errorf("%s: the phone credential: %v, want it kept", who.name, err)
	}
	if n := f.published(events.TypeAgentLoggedOut) - loggedOut; n != 0 {
		f.t.Errorf("%s: %d AGENT_LOGGED_OUT published by refused sign-outs", who.name, n)
	}
}

// requireBothSignOuts signs the agent out each way in turn.
func (f *signOutFloor) requireBothSignOuts(who seeded) {
	f.t.Helper()
	if got := f.do(call{method: http.MethodPost, path: "/agent/logout", cookie: who.cookie}); got.status != http.StatusOK {
		f.t.Errorf("%s: POST /agent/logout = %d: %.200s", who.name, got.status, got.body)
	}
	f.signInAgent(who.cookie)
	second := f.signIn(who.name)
	if got := f.do(call{method: http.MethodPost, path: "/auth/logout", cookie: second}); got.status != http.StatusNoContent {
		f.t.Errorf("%s: POST /auth/logout = %d: %.200s", who.name, got.status, got.body)
	}
	if state := f.stateOf(who.agentID); state != agents.StateLoggedOut {
		f.t.Errorf("%s: state after /auth/logout = %s, want LOGGED_OUT", who.name, state)
	}
}

func TestAnAgentCannotSignOutDuringACall(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		call func(f *signOutFloor) aCall
		// whether Maria's phone is in it too
		isWithMaria bool
		// whether the call leaves Wei after-call work
		isWrappedUp bool
	}{
		{name: "their phone is ringing", call: func(f *signOutFloor) aCall { return f.queueCall(false) }},
		{name: "talking on a queue call", call: func(f *signOutFloor) aCall { return f.queueCall(true) }, isWrappedUp: true},
		{name: "dialling out", call: (*signOutFloor).dialOut},
		{name: "an internal call", call: (*signOutFloor).internalCall, isWithMaria: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newSignOutFloor(t)
			_, key := f.issueKey(f.admin, "agent:act", "agent:read")
			c := tc.call(f)
			f.requireRefused(f.wei, key)
			if tc.isWithMaria {
				f.requireRefused(f.maria, key)
			}

			c.hangUp()
			if tc.isWrappedUp {
				got := f.do(call{method: http.MethodGet, path: "/agent/wrap-up", cookie: f.wei.cookie})
				var wrapUp api.CurrentWrapUp
				if got.status == http.StatusOK {
					if err := json.Unmarshal(got.body, &wrapUp); err != nil {
						t.Fatalf("decode the wrap-up: %v", err)
					}
				}
				if got.status != http.StatusOK || wrapUp.CallID != c.id {
					t.Errorf("GET /agent/wrap-up = %d for %s, want 200 for %s", got.status, wrapUp.CallID, c.id)
				}
				if body := f.presenceBody(f.wei.cookie); !strings.Contains(body, `"availability":"WRAP_UP"`) {
					t.Errorf("after the call: %s, want after-call work", body)
				}
			}
			f.requireBothSignOuts(f.wei)
			if tc.isWithMaria {
				f.requireBothSignOuts(f.maria)
			}
		})
	}
}

// The agent stays on a call until their last leg ends.
func TestAnAgentStaysOnACallUntilTheirLastLegEnds(t *testing.T) {
	t.Parallel()
	t.Run("a second leg refused as busy", func(t *testing.T) {
		t.Parallel()
		f := newSignOutFloor(t)
		_, key := f.issueKey(f.admin, "agent:act", "agent:read")
		first := f.queueCall(true)
		f.mariaDialsWei().end("USER_BUSY")

		f.requireRefused(f.wei, key)
		f.requireCurrentCall(f.wei, first.id)

		first.hangUp()
		f.requireBothSignOuts(f.wei)
		f.requireBothSignOuts(f.maria)
	})
	t.Run("the first leg ending while the second is still up", func(t *testing.T) {
		t.Parallel()
		f := newSignOutFloor(t)
		_, key := f.issueKey(f.admin, "agent:act", "agent:read")
		first := f.queueCall(true)
		second := f.mariaDialsWei()
		secondID := f.callOf(second.channel)
		f.requireCurrentCall(f.wei, first.id)
		first.hangUp()

		f.requireRefused(f.wei, key)
		f.requireCurrentCall(f.wei, secondID)

		second.end("NORMAL_CLEARING")
		f.requireBothSignOuts(f.wei)
		f.requireBothSignOuts(f.maria)
	})
}

// A control: a leg that two bridged calls move from one to the other ends under
// a call id it did not start with, and the agent is off the call all the same.
func TestALegMovedToAnotherCallEndsTheAgentsCall(t *testing.T) {
	t.Parallel()
	f := newSignOutFloor(t)
	leg, far := "own-"+uuid.NewString(), "far-"+uuid.NewString()
	own := map[string]string{"variable_aicc_extension": weiExt, "Caller-Context": "aicc"}
	f.channel("CHANNEL_CREATE", leg, "inbound", own)
	before := f.callOf(leg)

	minted := uuid.Must(uuid.NewV7())
	f.channel("CHANNEL_CREATE", far, "outbound", map[string]string{"variable_aicc_call_id": minted.String()})
	f.channel("CHANNEL_BRIDGE", leg, "inbound", map[string]string{
		"variable_aicc_extension": weiExt, "Caller-Context": "aicc", "Other-Leg-Unique-ID": far})
	if after := f.callOf(leg); after == before || after != minted {
		t.Fatalf("the leg is on %s after the bridge, was %s: want it moved to %s", after, before, minted)
	}

	f.channel("CHANNEL_HANGUP_COMPLETE", leg, "inbound", own)
	f.requireBothSignOuts(f.wei)
}

// waysOut are the sign-outs that stay open during a call.
var waysOut = []struct {
	name   string
	out    func(f *signOutFloor) reply
	status int
}{
	{"force sign-out", func(f *signOutFloor) reply {
		return f.do(call{method: http.MethodPost, path: "/agents/" + f.wei.agentID.String() + "/force-logout", cookie: f.admin})
	}, http.StatusOK},
	{"suspension", func(f *signOutFloor) reply {
		return f.do(call{method: http.MethodPut, path: "/users/" + f.wei.userID.String(), cookie: f.admin,
			body: map[string]any{"username": "wei", "displayName": "wei", "role": "AGENT", "status": "SUSPENDED", "locale": "en"}})
	}, http.StatusOK},
	{"password reset", func(f *signOutFloor) reply {
		return f.do(call{method: http.MethodPost, path: "/users/" + f.wei.userID.String() + "/password", cookie: f.admin,
			body: map[string]any{"password": "another-correct-horse"}})
	}, http.StatusNoContent},
}

// A control: the three ways out that stay open during a call pass on main too.
func TestTheWaysOutStayOpenDuringACall(t *testing.T) {
	t.Parallel()
	for _, tc := range waysOut {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newSignOutFloor(t)
			f.queueCall(true)
			if got := tc.out(f); got.status != tc.status {
				t.Fatalf("%s = %d, want %d: %.200s", tc.name, got.status, tc.status, got.body)
			}
			if state := f.stateOf(f.wei.agentID); state != agents.StateLoggedOut {
				t.Errorf("state after the %s = %s, want LOGGED_OUT", tc.name, state)
			}
		})
	}
}

// With a leg of the agent's on each of two instances they work too, and leave no
// call stored.
func TestTheWaysOutLeaveNoStoredCallOnAnyInstance(t *testing.T) {
	t.Parallel()
	for _, tc := range waysOut {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newSignOutFloor(t)
			f.agentSvc.InstanceID = "app-a"
			f.queueCall(true)
			other := agents.NewService(f.agentsStore.Agents(), &logoutSwitchRecorder{}, f.stream)
			other.InstanceID = "app-b"
			other.SetOnCall(t.Context(), f.wei.agentID, true, uuid.Must(uuid.NewV7()), "leg")
			if got := f.storedCall(f.wei); got != "app-a,app-b" {
				t.Fatalf("stored calls before the %s = %q, want both instances", tc.name, got)
			}
			if got := tc.out(f); got.status != tc.status {
				t.Fatalf("%s = %d, want %d: %.200s", tc.name, got.status, tc.status, got.body)
			}
			if state := f.stateOf(f.wei.agentID); state != agents.StateLoggedOut {
				t.Errorf("state after the %s = %s, want LOGGED_OUT", tc.name, state)
			}
			if got := f.storedCall(f.wei); got != "" {
				t.Errorf("stored calls after the %s = %q, want none", tc.name, got)
			}
		})
	}
}

// A control: with the leg still up after a force sign-out, the agent's own
// sign-outs answer as for anybody signed out.
func TestAnAgentSignedOutDuringACallAnswersAsSignedOut(t *testing.T) {
	t.Parallel()
	f := newSignOutFloor(t)
	f.queueCall(true)
	forced := f.do(call{method: http.MethodPost, path: "/agents/" + f.wei.agentID.String() + "/force-logout", cookie: f.admin})
	if forced.status != http.StatusOK {
		t.Fatalf("force sign-out = %d: %.200s", forced.status, forced.body)
	}
	if got := f.do(call{method: http.MethodPost, path: "/agent/logout", cookie: f.wei.cookie}); got.status != http.StatusConflict || got.code != "AGENT_NOT_LOGGED_IN" {
		t.Errorf("POST /agent/logout = %d %s, want 409 AGENT_NOT_LOGGED_IN", got.status, got.code)
	}
	if got := f.do(call{method: http.MethodPost, path: "/auth/logout", cookie: f.wei.cookie}); got.status != http.StatusNoContent {
		t.Errorf("POST /auth/logout = %d, want 204: %.200s", got.status, got.body)
	}
}

// A control: a monitoring leg is not a call the supervisor is on. Signing out
// ends it (#203).
func TestAMonitoringSupervisorSignsOut(t *testing.T) {
	t.Parallel()
	f := newSignOutFloor(t)
	f.queueCall(true)
	f.channel("CHANNEL_CREATE", "monitor", "outbound", map[string]string{
		"variable_dialed_user": supervisorExt, "variable_" + telephony.ObserverVar: "LISTEN"})
	got := f.do(call{method: http.MethodPost, path: "/auth/logout", cookie: f.supervisor.cookie})
	if got.status != http.StatusNoContent {
		t.Fatalf("POST /auth/logout = %d, want 204: %.200s", got.status, got.body)
	}
	if ended := f.monitoring.phones(); !slices.Equal(ended, []string{supervisorExt}) {
		t.Errorf("monitoring ended at %v, want %s", ended, supervisorExt)
	}
}

// The agent service cannot reach its database: what it knows of the call still
// refuses, and a leg that starts or ends meanwhile is consumed.
func TestASignOutDuringACallIsRefusedWithTheDatabaseDown(t *testing.T) {
	t.Parallel()
	f := newSignOutFloor(t)
	c := f.queueCall(true)
	f.agentsStore.Close()

	for _, path := range []string{"/agent/logout", "/auth/logout"} {
		got := f.do(call{method: http.MethodPost, path: path, cookie: f.wei.cookie})
		if got.status != http.StatusConflict || got.code != "AGENT_ON_CALL" {
			t.Errorf("POST %s = %d %s, want 409 AGENT_ON_CALL", path, got.status, got.code)
		}
	}
	if got := f.do(call{method: http.MethodGet, path: "/auth/me", cookie: f.wei.cookie}); got.status == http.StatusUnauthorized {
		t.Error("the session was ended by a refused sign-out")
	}
	if _, err := f.st.SIPSessions().Get(context.Background(), f.wei.agentID); err != nil {
		t.Errorf("the phone credential: %v, want it kept", err)
	}

	consumed := make(chan struct{})
	go func() {
		defer close(consumed)
		c.hangUp()
		f.queueCall(false)
	}()
	select {
	case <-consumed:
	case <-time.After(30 * time.Second):
		t.Fatal("the switch events stopped on the database")
	}
}
