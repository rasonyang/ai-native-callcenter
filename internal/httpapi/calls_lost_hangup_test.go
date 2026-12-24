// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/esl"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
)

// #1006: a hangup lost while the link stays up is repaired when the agent's
// page reads its calls. Real routing tree, real database, real Coordinator.
// Needs AICC_TEST_DATABASE_URL.

// floorSwitch answers uuid_exists: every channel is up but those dropped. It
// lists its channels only once a test has said which they are (list).
type floorSwitch struct {
	mu      sync.Mutex
	gone    map[string]bool
	err     error
	held    chan struct{}
	asked   []string
	listing string
}

func (s *floorSwitch) API(cmd string) (string, error) {
	if cmd == "show channels as json" {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.listing != "" {
			return s.listing, nil
		}
	}
	channel, isExists := strings.CutPrefix(cmd, "uuid_exists ")
	if !isExists {
		return "+OK", nil
	}
	s.mu.Lock()
	s.asked = append(s.asked, channel)
	held := s.held
	s.mu.Unlock()
	if held != nil {
		<-held
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return "", s.err
	}
	if s.gone[channel] {
		return "false", nil
	}
	return "true", nil
}

func (s *floorSwitch) BgAPI(string) (string, error) { return "", nil }
func (s *floorSwitch) IsUp() bool                   { return true }

// list is what the switch says it holds, for the reading a new link makes.
func (s *floorSwitch) list(channels ...string) {
	rows := make([]string, len(channels))
	for i, id := range channels {
		rows[i] = `{"uuid":"` + id + `","callstate":"ACTIVE"}`
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listing = `{"rows":[` + strings.Join(rows, ",") + `]}`
}

// drop takes channels off the switch and says nothing about it.
func (s *floorSwitch) drop(channels ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gone == nil {
		s.gone = map[string]bool{}
	}
	for _, c := range channels {
		s.gone[c] = true
	}
}

func (s *floorSwitch) fail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

// hold keeps every answer back until the test ends or release is called.
func (s *floorSwitch) hold(t *testing.T) (release func()) {
	held := make(chan struct{})
	s.mu.Lock()
	s.held = held
	s.mu.Unlock()
	release = sync.OnceFunc(func() { close(held) })
	t.Cleanup(release)
	return release
}

func (s *floorSwitch) hasAsked(channels ...string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range channels {
		if !slices.Contains(s.asked, c) {
			return false
		}
	}
	return true
}

// pastTheWait is well past the time a check gives a late hangup.
const pastTheWait = 3 * time.Second

func waitUntil(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("never: %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// requireWrappingUp waits for the agent's presence to show after-call work for
// a call. The call leaves the registry first and presence follows, as the one
// hangup is handled.
func (f *signOutFloor) requireWrappingUp(who seeded, c aCall) {
	f.t.Helper()
	waitUntil(f.t, "after-call work for the lost call", func() bool {
		return strings.Contains(f.presenceBody(who.cookie), `"wrapUpCallId":"`+c.id.String()+`"`)
	})
}

// queueLegs are the channels of a queueCall.
func queueLegs(c aCall) (caller, leg string) {
	return "caller-" + c.id.String(), "agent-" + c.id.String()
}

// hangUpCaller ends the caller's own leg of a queueCall.
func (f *signOutFloor) hangUpCaller(c aCall, extra map[string]string) {
	f.t.Helper()
	caller, _ := queueLegs(c)
	headers := map[string]string{"variable_aicc_call_id": c.id.String()}
	for k, v := range extra {
		headers[k] = v
	}
	f.channel("CHANNEL_HANGUP_COMPLETE", caller, "inbound", headers)
}

func (f *signOutFloor) keepLedger() {
	f.coord.AttachCDR(telephony.NewCDRAssembler(f.st.Ledger(), nil, nil, slog.Default()))
}

// readCalls is GET /calls/mine, as the agent's page reads it.
func (f *signOutFloor) readCalls(who seeded) reply {
	return f.do(call{method: http.MethodGet, path: "/calls/mine", cookie: who.cookie})
}

// requireRead reads the calls and finds these.
func (f *signOutFloor) requireRead(who seeded, want ...uuid.UUID) {
	f.t.Helper()
	got := f.readCalls(who)
	var list api.CallList
	if got.status != http.StatusOK {
		f.t.Fatalf("GET /calls/mine = %d: %.200s", got.status, got.body)
	}
	if err := json.Unmarshal(got.body, &list); err != nil {
		f.t.Fatalf("decode the calls: %v", err)
	}
	ids := make([]uuid.UUID, len(list.Items))
	for i, item := range list.Items {
		ids[i] = item.CallID
	}
	if len(ids) != len(want) {
		f.t.Fatalf("GET /calls/mine lists %v, want %v", ids, want)
	}
	for _, id := range want {
		if !slices.Contains(ids, id) {
			f.t.Fatalf("GET /calls/mine lists %v, want %v", ids, want)
		}
	}
}

func (f *signOutFloor) callsOf(who seeded) []uuid.UUID {
	var out []uuid.UUID
	for _, snap := range f.coord.CallsForAgent(who.agentID) {
		out = append(out, snap.CallID)
	}
	return out
}

func (f *signOutFloor) cdrCount(callID uuid.UUID) int {
	f.t.Helper()
	var n int
	if err := f.st.Pool.QueryRow(context.Background(),
		`SELECT count(*) FROM cdrs WHERE call_id = $1`, callID).Scan(&n); err != nil {
		f.t.Fatalf("count the CDRs: %v", err)
	}
	return n
}

func (f *signOutFloor) storedCall(who seeded) string {
	f.t.Helper()
	var instance string
	if err := f.st.Pool.QueryRow(context.Background(),
		`SELECT array_to_string(ARRAY(SELECT unnest(on_call_instance_ids) ORDER BY 1), ',') FROM agent_states WHERE agent_id = $1`,
		who.agentID).Scan(&instance); err != nil {
		f.t.Fatalf("read the stored call: %v", err)
	}
	return instance
}

func TestReadingTheCallsGetsAnAgentOffACallThatIsOver(t *testing.T) {
	t.Parallel()
	f := newSignOutFloor(t)
	f.agentSvc.InstanceID = "app-a"
	f.keepLedger()
	c := f.queueCall(true)
	if got := f.storedCall(f.wei); got != "app-a" {
		t.Fatalf("stored call during the call = %q, want app-a", got)
	}
	f.sw.drop(queueLegs(c))

	f.requireRead(f.wei, c.id)
	f.requireRead(f.wei, c.id)
	waitUntil(t, "the call leaves the agent", func() bool { return len(f.callsOf(f.wei)) == 0 })
	waitUntil(t, "the CDR is written", func() bool { return f.cdrCount(c.id) > 0 })
	time.Sleep(pastTheWait)

	f.requireRead(f.wei)
	if n := f.cdrCount(c.id); n != 1 {
		t.Errorf("%d CDRs, want 1", n)
	}
	if n := f.published(events.TypePartyReleased); n != 2 {
		t.Errorf("%d legs released, want 2", n)
	}
	if got := f.storedCall(f.wei); got != "" {
		t.Errorf("stored call after the repair = %q, want none", got)
	}
	f.requireBothSignOuts(f.wei)
}

func TestReadingTheCallsChangesNothingWithoutAPlainNo(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// err is what the switch answers; without one the channels are up.
		err error
	}{
		// A control: passes without the check too.
		{name: "the switch has the call"},
		{name: "the switch does not answer", err: esl.ErrTimeout},
		{name: "the link is down", err: esl.ErrDown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newSignOutFloor(t)
			f.keepLedger()
			_, key := f.issueKey(f.admin, "agent:act", "agent:read")
			c := f.queueCall(true)
			if tc.err != nil {
				// Gone, but the switch cannot say so.
				f.sw.drop(queueLegs(c))
				f.sw.fail(tc.err)
			}

			f.requireRead(f.wei, c.id)
			// Not asserted: without the check nothing is ever asked, and this
			// is where that case stands as a control.
			time.Sleep(pastTheWait)

			f.requireRead(f.wei, c.id)
			f.requireRefused(f.wei, key)
			if n := f.cdrCount(c.id); n != 0 {
				t.Errorf("%d CDRs for a call that is up", n)
			}
		})
	}
}

func TestAHangupThatIsOnlyLateKeepsItsCauseAndBilling(t *testing.T) {
	t.Parallel()
	f := newSignOutFloor(t)
	f.keepLedger()
	c := f.queueCall(true)
	caller, leg := queueLegs(c)
	f.sw.drop(caller, leg)

	f.requireRead(f.wei, c.id)
	waitUntil(t, "the switch is asked about both legs", func() bool { return f.sw.hasAsked(caller, leg) })
	// Late, and well inside the wait.
	time.Sleep(300 * time.Millisecond)
	c.hangUp()
	f.hangUpCaller(c, map[string]string{"variable_billsec": "42"})
	waitUntil(t, "the CDR is written", func() bool { return f.cdrCount(c.id) > 0 })
	time.Sleep(pastTheWait)

	var cause, billed string
	if err := f.st.Pool.QueryRow(context.Background(),
		`SELECT COALESCE(hangup_cause, ''), COALESCE(tech->>'switchBillSec', '') FROM cdrs WHERE call_id = $1`,
		c.id).Scan(&cause, &billed); err != nil {
		t.Fatalf("read the CDR: %v", err)
	}
	if cause != "NORMAL_CLEARING" || billed != "42" {
		t.Errorf("CDR cause = %q, switch bill sec = %q; want NORMAL_CLEARING and 42", cause, billed)
	}
}

func TestALostHangupLeavesOnlyTheNextCall(t *testing.T) {
	t.Parallel()
	f := newSignOutFloor(t)
	lost := f.queueCall(true)
	f.sw.drop(queueLegs(lost))
	next := f.queueCall(true)

	// The next call's ringing makes the page read its calls.
	f.requireRead(f.wei, lost.id, next.id)
	waitUntil(t, "only the new call is left", func() bool {
		return slices.Equal(f.callsOf(f.wei), []uuid.UUID{next.id})
	})

	next.hangUp()
	f.hangUpCaller(next, nil)
	f.requireBothSignOuts(f.wei)
}

func TestALostLegLeavesTheAgentOnTheCallThatIsUp(t *testing.T) {
	t.Parallel()
	f := newSignOutFloor(t)
	_, key := f.issueKey(f.admin, "agent:act", "agent:read")
	first := f.queueCall(true)
	second := f.mariaDialsWei()
	secondID := f.callOf(second.channel)
	f.sw.drop(queueLegs(first))

	f.requireRead(f.wei, first.id, secondID)
	f.requireWrappingUp(f.wei, first)
	if got := f.callsOf(f.wei); !slices.Equal(got, []uuid.UUID{secondID}) {
		t.Fatalf("calls = %v, want only %s", got, secondID)
	}

	f.requireRefused(f.wei, key)
	f.requireCurrentCall(f.wei, secondID)
	second.end("NORMAL_CLEARING")
	f.requireBothSignOuts(f.wei)
}

func TestASlowSwitchDelaysNeitherTheReadNorTheEvents(t *testing.T) {
	t.Parallel()
	f := newSignOutFloor(t)
	c := f.queueCall(true)
	release := f.sw.hold(t)

	read := make(chan reply, 1)
	go func() { read <- f.readCalls(f.wei) }()
	select {
	case got := <-read:
		if got.status != http.StatusOK {
			t.Fatalf("GET /calls/mine = %d: %.200s", got.status, got.body)
		}
	case <-time.After(5 * time.Second):
		release()
		<-read
		t.Fatal("GET /calls/mine waited for the switch")
	}
	// The first leg's answer is being waited for.
	caller, _ := queueLegs(c)
	waitUntil(t, "the switch is asked", func() bool { return f.sw.hasAsked(caller) })

	consumed := make(chan struct{})
	go func() {
		defer close(consumed)
		c.hangUp()
		f.hangUpCaller(c, nil)
	}()
	select {
	case <-consumed:
	case <-time.After(5 * time.Second):
		release()
		<-consumed
		t.Fatal("the switch events waited for the switch")
	}
	release()
}
