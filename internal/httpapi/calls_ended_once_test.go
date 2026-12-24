// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/agents"
)

// #1017: a leg ends once. Neither a reconnect nor a real hangup that arrives
// after the platform inferred one ends it again. Real routing tree, real
// database, real Coordinator. Needs AICC_TEST_DATABASE_URL.

// keptCaller is a caller whose channel ids a channel listing can show.
type keptCaller struct {
	id     uuid.UUID
	caller string
}

// on hands the coordinator one event of the call.
func (f *signOutFloor) on(c keptCaller, name, channel, direction string, extra map[string]string) {
	f.t.Helper()
	headers := map[string]string{"variable_aicc_call_id": c.id.String()}
	maps.Copy(headers, extra)
	f.channel(name, channel, direction, headers)
}

func (f *signOutFloor) callerIn(extra map[string]string) keptCaller {
	f.t.Helper()
	c := keptCaller{id: uuid.Must(uuid.NewV7()), caller: uuid.NewString()}
	f.on(c, "CHANNEL_CREATE", c.caller, "inbound", extra)
	f.on(c, "CHANNEL_ANSWER", c.caller, "inbound", extra)
	return c
}

// ring is a delivery leg ringing the phone at an extension.
func (f *signOutFloor) ring(c keptCaller, leg, extension string, extra map[string]string) {
	f.t.Helper()
	headers := map[string]string{"variable_dialed_user": extension, "variable_cc_member_session_uuid": c.caller}
	maps.Copy(headers, extra)
	f.on(c, "CHANNEL_CREATE", leg, "outbound", headers)
}

func (f *signOutFloor) answer(c keptCaller, leg string, extra map[string]string) {
	f.t.Helper()
	f.on(c, "CHANNEL_ANSWER", leg, "outbound", extra)
	headers := map[string]string{"Other-Leg-Unique-ID": c.caller}
	maps.Copy(headers, extra)
	f.on(c, "CHANNEL_BRIDGE", leg, "outbound", headers)
}

// talking is a caller Wei has answered.
func (f *signOutFloor) talking() (c keptCaller, leg string) {
	f.t.Helper()
	c, leg = f.callerIn(nil), uuid.NewString()
	f.ring(c, leg, weiExt, nil)
	f.answer(c, leg, nil)
	return c, leg
}

// reconnect is the reading of the switch's channels a new ESL link makes,
// finding these, and the end of the wait it leaves for late hangups. The wait is
// the real one: a caller who is gone from a second reading, made later, shows
// that the first one's is over.
func (f *signOutFloor) reconnect(listed ...string) {
	f.t.Helper()
	f.readChannels(listed...)
	marker := f.callerIn(nil)
	f.readChannels(listed...)
	waitUntil(f.t, "the wait for late hangups ends", func() bool { return !f.registry.Owns(marker.caller) })
}

// readChannels is that reading alone: the wait goes on.
func (f *signOutFloor) readChannels(listed ...string) {
	f.t.Helper()
	f.sw.list(listed...)
	// A channel bound after the reading began is left alone.
	time.Sleep(5 * time.Millisecond)
	if _, err := f.coord.AdoptLiveChannels(f.t.Context()); err != nil {
		f.t.Fatalf("read the switch's channels: %v", err)
	}
}

func (f *signOutFloor) finishAfterCallWork(who seeded) {
	f.t.Helper()
	if got := f.do(call{method: http.MethodPost, path: "/agent/wrap-up", cookie: who.cookie}); got.status != http.StatusOK {
		f.t.Fatalf("POST /agent/wrap-up = %d: %.200s", got.status, got.body)
	}
	if state := f.stateOf(who.agentID); state != agents.StateReady {
		f.t.Fatalf("%s after their after-call work: %s, want READY", who.name, state)
	}
}

func TestALegIsNotEndedAgainForAnAgentWhoHasMovedOn(t *testing.T) {
	t.Parallel()
	// Both return the channels the switch still has and what ends the leg a
	// second time, once the agent has moved on.
	lateOnReconnect := func(f *signOutFloor) (keptCaller, string, func(listed []string)) {
		c, leg := f.talking()
		// The agent hangs up and the caller stays.
		f.on(c, "CHANNEL_HANGUP_COMPLETE", leg, "outbound", nil)
		return c, leg, func(listed []string) { f.reconnect(listed...) }
	}
	lateAfterACheck := func(f *signOutFloor) (keptCaller, string, func(listed []string)) {
		c, leg := f.talking()
		f.sw.drop(leg)
		f.requireRead(f.wei, c.id)
		f.requireWrappingUp(f.wei, aCall{id: c.id})
		return c, leg, func([]string) { f.on(c, "CHANNEL_HANGUP_COMPLETE", leg, "outbound", nil) }
	}
	for _, tc := range []struct {
		name         string
		end          func(f *signOutFloor) (keptCaller, string, func(listed []string))
		isOnNextCall bool
	}{
		{name: "a reconnect, the agent ready", end: lateOnReconnect},
		{name: "a reconnect, the agent on their next call", end: lateOnReconnect, isOnNextCall: true},
		{name: "a late hangup after a check, the agent ready", end: lateAfterACheck},
		{name: "a late hangup after a check, the agent on their next call", end: lateAfterACheck, isOnNextCall: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newSignOutFloor(t)
			c, _, again := tc.end(f)
			f.finishAfterCallWork(f.wei)
			listed := []string{c.caller}
			availability := `"availability":"READY"`
			if tc.isOnNextCall {
				next, leg := f.talking()
				listed = append(listed, next.caller, leg)
				availability = `"availability":"ON_CALL"`
			}
			before := f.presenceBody(f.wei.cookie)
			if !strings.Contains(before, availability) {
				t.Fatalf("presence before = %s, want %s", before, availability)
			}

			again(listed)

			if after := f.presenceBody(f.wei.cookie); after != before {
				t.Errorf("presence changed:\n before %s\n after  %s", before, after)
			}
		})
	}
}

// queueNotice is one of mod_callcenter's own events about a waiting caller.
func (f *signOutFloor) queueNotice(c keptCaller, action string, at time.Time, joined time.Time) {
	f.t.Helper()
	f.on(c, "CUSTOM", "", "", map[string]string{
		"Event-Subclass": "callcenter::info", "CC-Action": action, "CC-Queue": "support",
		"CC-Member-Session-UUID": c.caller, "CC-Member-Joined-Time": strconv.FormatInt(joined.Unix(), 10),
		"Event-Date-Timestamp": strconv.FormatInt(at.UnixMicro(), 10),
	})
}

// A control: an inbound call's row takes nothing from an agent's leg that a
// second ending overwrites, so it passes without the change too.
func TestReconnectsDoNotChangeTheRowOfAQueueCall(t *testing.T) {
	t.Parallel()
	f := newSignOutFloor(t)
	f.keepLedger()
	noor := f.seedAgent("noor", 1003)
	f.agentSvc.ObserveDevice(t.Context(), "1003", agents.SignalRegistered)
	f.signInAgent(noor.cookie)

	// Both calls happen at the same times, so their rows can be compared.
	start := time.Now().Add(-5 * time.Minute).Truncate(time.Second)
	at := func(sec int, extra ...string) map[string]string {
		headers := map[string]string{"Event-Date-Timestamp": strconv.FormatInt(
			start.Add(time.Duration(sec)*time.Second).UnixMicro(), 10)}
		for i := 0; i+1 < len(extra); i += 2 {
			headers[extra[i]] = extra[i+1]
		}
		return headers
	}
	row := func(reconnects int) string {
		c := f.callerIn(at(0))
		f.queueNotice(c, "member-queue-start", start, start)
		unanswered, busy, taken := uuid.NewString(), uuid.NewString(), uuid.NewString()
		f.ring(c, unanswered, mariaExt, at(1))
		f.on(c, "CHANNEL_HANGUP_COMPLETE", unanswered, "outbound", at(11, "Hangup-Cause", "NO_ANSWER"))
		f.ring(c, busy, "1003", at(12))
		f.on(c, "CHANNEL_HANGUP_COMPLETE", busy, "outbound",
			at(13, "Hangup-Cause", "USER_BUSY", "variable_sip_term_status", "486"))
		f.ring(c, taken, weiExt, at(14))
		f.answer(c, taken, at(16))
		f.queueNotice(c, "bridge-agent-start", start.Add(16*time.Second), start)
		for range reconnects {
			f.reconnect(c.caller, taken)
		}
		f.on(c, "CHANNEL_HANGUP_COMPLETE", taken, "outbound", at(60, "variable_billsec", "44"))
		f.on(c, "CHANNEL_HANGUP_COMPLETE", c.caller, "inbound", at(61, "variable_billsec", "61"))
		waitUntil(t, "the CDR is written", func() bool { return f.cdrCount(c.id) > 0 })

		var raw []byte
		if err := f.st.Pool.QueryRow(context.Background(),
			`SELECT to_jsonb(cdrs) FROM cdrs WHERE call_id = $1`, c.id).Scan(&raw); err != nil {
			t.Fatalf("read the CDR: %v", err)
		}
		var columns map[string]any
		if err := json.Unmarshal(raw, &columns); err != nil {
			t.Fatalf("decode the CDR: %v", err)
		}
		// When the row was stored, not anything about the call.
		delete(columns, "created_at")
		out, err := json.Marshal(columns)
		if err != nil {
			t.Fatalf("encode the CDR: %v", err)
		}
		return strings.NewReplacer(c.id.String(), "<call>", c.caller, "<caller>").Replace(string(out))
	}

	without := row(0)
	with := row(2)

	if with != without {
		t.Errorf("two reconnects changed the row:\n without %s\n with    %s", without, with)
	}
	// The three agent legs are on it.
	if n := strings.Count(without, `"kind":"AGENT"`); n != 3 {
		t.Errorf("%d agent legs on the row, want 3: %s", n, without)
	}
}

// A control: a hangup that really was lost is still made up for.
func TestAHangupLostInAnOutageStillGivesAfterCallWorkAndACDR(t *testing.T) {
	t.Parallel()
	f := newSignOutFloor(t)
	f.keepLedger()
	c, _ := f.talking()

	// Both legs ended while the link was down.
	f.reconnect()

	f.requireWrappingUp(f.wei, aCall{id: c.id})
	waitUntil(t, "the CDR is written", func() bool { return f.cdrCount(c.id) > 0 })
	var cause string
	if err := f.st.Pool.QueryRow(context.Background(),
		`SELECT COALESCE(hangup_cause, '') FROM cdrs WHERE call_id = $1`, c.id).Scan(&cause); err != nil {
		t.Fatalf("read the CDR: %v", err)
	}
	if cause != "CHANNEL_VANISHED" {
		t.Errorf("CDR cause = %q, want CHANNEL_VANISHED", cause)
	}
}

// The calls stored as this instance's are cleared after each reading of the
// channels. A leg that is given time for its hangup is still a call of the
// agent's, so theirs is cleared as the leg ends (#1048).
func TestTheStoredCallOfALegThatVanishedIsClearedWhenTheLegEnds(t *testing.T) {
	t.Parallel()
	f := newSignOutFloor(t)
	f.agentSvc.InstanceID = "one"
	stored := func() []string {
		t.Helper()
		p, err := f.st.Agents().LoadPresence(context.Background(), f.wei.agentID)
		if err != nil {
			t.Fatalf("load presence: %v", err)
		}
		return p.OnCallInstanceIDs
	}
	c, _ := f.talking()

	f.readChannels()
	f.agentSvc.ClearEndedCalls(t.Context())
	if got := stored(); !slices.Equal(got, []string{"one"}) {
		t.Errorf("instances with a call of the agent's after the pass = %v, want [one]", got)
	}

	f.requireWrappingUp(f.wei, aCall{id: c.id})
	if got := stored(); len(got) != 0 {
		t.Errorf("instances with a call of the agent's after the leg ended = %v, want none", got)
	}
}
