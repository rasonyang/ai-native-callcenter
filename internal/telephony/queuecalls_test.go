// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/esl"
)

// fakeSwitch is a switch as far as the set of live queue calls needs one: the
// channels it holds, and the agent rows of its call-centre database.
type fakeSwitch struct {
	mu       sync.Mutex
	channels map[string]map[string]string // a channel's dump, by id
	agents   map[string]*fakeAgentRow
	sent     []string
	// isListingCut breaks the channel listing off before its closing brace.
	isListingCut bool
	// before runs ahead of the answer to a command, outside the lock: it is
	// where a test makes something happen between two of the application's
	// commands.
	before func(cmd string)
	// fail answers a command that starts with a key with that error, without
	// running it.
	fail map[string]error
	// isReplyLost runs the state_if_waiting write and loses its reply.
	isReplyLost bool
	isDown      bool
}

type fakeAgentRow struct{ status, state, uuid string }

func (f *fakeSwitch) IsUp() bool { return !f.isDown }

func (f *fakeSwitch) BgAPI(string) (string, error) { return "job-1", nil }

func (f *fakeSwitch) API(cmd string) (string, error) {
	if f.before != nil {
		f.before(cmd)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, cmd)
	for prefix, err := range f.fail {
		if strings.HasPrefix(cmd, prefix) {
			return "", err
		}
	}
	words := strings.Fields(cmd)
	switch {
	case cmd == "show channels as json":
		var rows []string
		for _, id := range slices.Sorted(maps.Keys(f.channels)) {
			rows = append(rows, `{"uuid":"`+id+`","callstate":"ACTIVE"}`)
		}
		listing := fmt.Sprintf(`{"row_count":%d,"rows":[%s]}`, len(rows), strings.Join(rows, ","))
		if f.isListingCut {
			listing = strings.TrimSuffix(listing, "}")
		}
		return listing, nil
	case words[0] == "uuid_dump":
		dump, ok := f.channels[words[1]]
		if !ok {
			return "-ERR No such channel!", nil
		}
		payload, err := json.Marshal(dump)
		return string(payload), err
	case words[0] == "uuid_exists":
		_, ok := f.channels[words[1]]
		return fmt.Sprint(ok), nil
	case cmd == "callcenter_config agent list":
		out := "name|instance_id|uuid|type|contact|status|state\n"
		for _, name := range slices.Sorted(maps.Keys(f.agents)) {
			row := f.agents[name]
			out += name + "|single_box|" + row.uuid + "|callback|user/1001@aicc.test|" + row.status + "|" + row.state + "\n"
		}
		return out + "+OK\n", nil
	case strings.HasPrefix(cmd, "callcenter_config agent set state_if_waiting "):
		row := f.agents[words[4]]
		if row == nil || row.state != "Waiting" || row.status != "Available" {
			return "-ERR Agent not found!\n", nil
		}
		row.state = "In a queue call"
		if f.isReplyLost {
			return "", fmt.Errorf("%w: %s", esl.ErrTimeout, cmd)
		}
		return "+OK", nil
	case strings.HasPrefix(cmd, "callcenter_config agent set state "):
		f.agents[words[4]].state = "Waiting"
		return "+OK", nil
	}
	return "+OK", nil
}

// bridged puts a queue call on the switch: the caller's channel and the agent's
// leg, both marked by mod_callcenter, and the agent In a queue call.
func (f *fakeSwitch) bridged(agent, leg, member string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.channels == nil {
		f.channels, f.agents = map[string]map[string]string{}, map[string]*fakeAgentRow{}
	}
	for _, id := range []string{leg, member} {
		f.channels[id] = map[string]string{
			"Unique-ID": id, "Answer-State": "answered", "variable_cc_agent": agent,
			"variable_cc_agent_bridged": "true", "variable_cc_member_session_uuid": member,
		}
	}
	f.channels[member]["variable_aicc_call_id"] = callOf(member).String()
	f.agents[agent] = &fakeAgentRow{status: "Available", state: "In a queue call", uuid: leg}
}

// gone hangs a channel up.
func (f *fakeSwitch) gone(channelID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.channels, channelID)
}

// reload is what a switch loading mod_callcenter does to the database: every
// agent row goes back to Waiting, on no call.
func (f *fakeSwitch) reload() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, row := range f.agents {
		row.state, row.uuid = "Waiting", ""
	}
}

func (f *fakeSwitch) stateOf(agent string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.agents[agent].state
}

// count is how many of the commands sent start with a prefix.
func (f *fakeSwitch) count(prefix string) (n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, cmd := range f.sent {
		if strings.HasPrefix(cmd, prefix) {
			n++
		}
	}
	return n
}

// The commands a pass sends.
const (
	listAgents   = "callcenter_config agent list"
	anyWrite     = "callcenter_config agent set "
	writeIfStill = "callcenter_config agent set state_if_waiting "
	writeWaiting = "callcenter_config agent set state "
)

// The channels of the cases. A channel listing is read only for ids that are
// uuids, as the switch's are.
var (
	legA, memberA = channelNamed("leg-a"), channelNamed("member-a")
	legB, memberB = channelNamed("leg-b"), channelNamed("member-b")
)

func channelNamed(name string) string { return uuid.NewSHA1(uuid.Nil, []byte(name)).String() }

// callOf is the call id of the caller on a channel, the same every time.
func callOf(member string) uuid.UUID { return uuid.NewSHA1(uuid.Nil, []byte("call of "+member)) }

func queueCallFixture(t *testing.T) (*Coordinator, *fakeSwitch) {
	t.Helper()
	sw := &fakeSwitch{}
	registry := NewRegistry(nullPublisher{})
	t.Cleanup(registry.Shutdown)
	c := NewCoordinator(registry, NewAdapter(sw, "aicc.test"), noAgents{}, nullPublisher{})
	return c, sw
}

// arrive tells the coordinator of a caller and of the agent leg dialled for
// them, without the bridge.
func arrive(t *testing.T, c *Coordinator, leg, member string) {
	t.Helper()
	c.Handle(t.Context(), raw("CHANNEL_CREATE", member, "inbound",
		map[string]string{"variable_aicc_call_id": callOf(member).String()}))
	c.Handle(t.Context(), raw("CHANNEL_CREATE", leg, "outbound",
		map[string]string{"variable_cc_member_session_uuid": member}))
}

func bridgeEvent(action, agent, leg, member string) SwitchEvent {
	return queueEvent(action, "support-en", member,
		map[string]string{"CC-Agent": agent, "CC-Agent-UUID": leg})
}

// talk is a queue call as it happens: on the switch, and in the events of it.
func talk(t *testing.T, c *Coordinator, sw *fakeSwitch, agent, leg, member string) {
	t.Helper()
	sw.bridged(agent, leg, member)
	arrive(t, c, leg, member)
	c.Handle(t.Context(), bridgeEvent("bridge-agent-start", agent, leg, member))
}

func wantSet(t *testing.T, c *Coordinator, want map[string]queueCall) {
	t.Helper()
	if got := c.talking.snapshot(); !maps.Equal(got, want) {
		t.Errorf("queue calls = %v, want %v", got, want)
	}
}

func TestALegLeavesTheQueueCallsAtTheBridgesEndOrItsOwnHangup(t *testing.T) {
	t.Parallel()
	endings := map[string]SwitchEvent{
		"bridge-agent-end without a hangup": bridgeEvent("bridge-agent-end", "agent-a", legA, memberA),
		"a hangup without bridge-agent-end": raw("CHANNEL_HANGUP_COMPLETE", legA, "outbound", nil),
	}
	for name, ending := range endings {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, sw := queueCallFixture(t)
			talk(t, c, sw, "agent-a", legA, memberA)
			wantSet(t, c, map[string]queueCall{legA: {agent: "agent-a", callID: callOf(memberA)}})

			c.Handle(t.Context(), ending)
			wantSet(t, c, nil)
		})
	}
}

// The link drops and returns, with a bridge and an end missed meanwhile. The
// bridge was of two channels the registry already holds: it is the event that
// was lost, not the channels.
func TestAReconcileBringsTheQueueCallsToWhatTheSwitchHolds(t *testing.T) {
	t.Parallel()
	c, sw := queueCallFixture(t)
	talk(t, c, sw, "agent-a", legA, memberA)
	arrive(t, c, legB, memberB)

	sw.gone(legA)
	sw.gone(memberA)
	sw.bridged("agent-b", legB, memberB)
	if _, err := c.AdoptLiveChannels(t.Context()); err != nil {
		t.Fatal(err)
	}

	wantSet(t, c, map[string]queueCall{legB: {agent: "agent-b", callID: callOf(memberB)}})
}

// The switch sets cc_agent and cc_agent_bridged on the caller's leg too, and a
// leg that is only ringing already names its caller.
func TestOnlyTheAgentsLegOfABridgedCallIsReadFromTheSwitch(t *testing.T) {
	t.Parallel()
	c, sw := queueCallFixture(t)
	sw.bridged("agent-a", legA, memberA)
	sw.channels["leg-ringing"] = map[string]string{
		"Unique-ID": "leg-ringing", "variable_cc_agent": "agent-b",
		"variable_cc_member_session_uuid": memberB,
	}

	if _, err := c.AdoptLiveChannels(t.Context()); err != nil {
		t.Fatal(err)
	}

	wantSet(t, c, map[string]queueCall{legA: {agent: "agent-a", callID: callOf(memberA)}})
}

func TestAnIncompleteListingRemovesNoQueueCall(t *testing.T) {
	t.Parallel()
	c, sw := queueCallFixture(t)
	talk(t, c, sw, "agent-a", legA, memberA)

	sw.gone(legA)
	sw.isListingCut = true
	if _, err := c.AdoptLiveChannels(t.Context()); err != nil {
		t.Fatal(err)
	}

	wantSet(t, c, map[string]queueCall{legA: {agent: "agent-a", callID: callOf(memberA)}})
}

// A leg the switch lists and then cannot be read may well be talking still.
func TestAQueueCallThatCannotBeReadStays(t *testing.T) {
	t.Parallel()
	c, sw := queueCallFixture(t)
	talk(t, c, sw, "agent-a", legA, memberA)

	sw.fail = map[string]error{"uuid_dump " + legA: errors.New("esl command timed out")}
	if _, err := c.AdoptLiveChannels(t.Context()); err != nil {
		t.Fatal(err)
	}

	wantSet(t, c, map[string]queueCall{legA: {agent: "agent-a", callID: callOf(memberA)}})
}

// What the switch answers is older than an event that arrives while it is being
// read: a call that starts then stays, and one that ends then is not brought
// back by its own dump.
func TestABridgeEventDuringARebuildIsNotUndoneByIt(t *testing.T) {
	t.Parallel()
	c, sw := queueCallFixture(t)
	talk(t, c, sw, "agent-a", legA, memberA)

	var once sync.Once
	sw.before = func(cmd string) {
		// The listing has been answered and the dumps are being read.
		if !strings.HasPrefix(cmd, "uuid_dump ") {
			return
		}
		once.Do(func() {
			c.Handle(t.Context(), bridgeEvent("bridge-agent-end", "agent-a", legA, memberA))
			c.Handle(t.Context(), bridgeEvent("bridge-agent-start", "agent-b", legB, memberB))
		})
	}
	if _, err := c.AdoptLiveChannels(t.Context()); err != nil {
		t.Fatal(err)
	}

	wantSet(t, c, map[string]queueCall{legB: {agent: "agent-b"}})
}

// passes starts the passes on a clock moved by hand: each call of the returned
// func is one period going by.
func passes(ctx context.Context, t *testing.T, c *Coordinator) (tick func()) {
	t.Helper()
	var pending []func()
	c.after = func(d time.Duration, f func()) {
		if d != 2*time.Second {
			t.Errorf("a pass is scheduled after %v, want 2s", d)
		}
		pending = append(pending, f)
	}
	c.KeepQueueCalls(ctx)
	return func() {
		t.Helper()
		if len(pending) != 1 {
			t.Fatalf("%d passes are scheduled, want 1", len(pending))
		}
		next := pending[0]
		pending = nil
		next()
	}
}

// captureLogs replaces the process's default logger: its callers are not
// parallel.
func captureLogs(t *testing.T) *capture {
	t.Helper()
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	out := &capture{}
	slog.SetDefault(slog.New(slog.NewTextHandler(out, nil)))
	return out
}

// hangUp ends a queue call the way the switch does: the channels go, and the
// coordinator hears of the agent's leg.
func hangUp(t *testing.T, c *Coordinator, sw *fakeSwitch, leg, member string) {
	t.Helper()
	sw.gone(leg)
	sw.gone(member)
	c.Handle(t.Context(), raw("CHANNEL_HANGUP_COMPLETE", leg, "outbound", nil))
}

// Not parallel: it reads the default logger.
func TestAnAgentResetWhileTalkingIsPutBackOnTheNextPass(t *testing.T) {
	logs := captureLogs(t)
	c, sw := queueCallFixture(t)
	tick := passes(t.Context(), t, c)
	talk(t, c, sw, "agent-a", legA, memberA)

	sw.reload()
	tick()
	tick()

	if got := sw.stateOf("agent-a"); got != "In a queue call" {
		t.Errorf("the agent is %q, want In a queue call", got)
	}
	if n, all := sw.count(writeIfStill), sw.count(anyWrite); n != 1 || all != 1 {
		t.Errorf("%d state_if_waiting of %d writes, want the one", n, all)
	}
	var lines []string
	for line := range strings.SplitSeq(logs.String(), "\n") {
		if strings.Contains(line, "put back") {
			lines = append(lines, line)
		}
	}
	want := fmt.Sprintf("agent=agent-a callId=%s channelId=%s", callOf(memberA), legA)
	if len(lines) != 1 || !strings.Contains(lines[0], want) {
		t.Errorf("repair lines = %q, want one with %q", lines, want)
	}
}

func TestOneResetAmongTenAgentsCostsOneListingAndOneWrite(t *testing.T) {
	t.Parallel()
	c, sw := queueCallFixture(t)
	tick := passes(t.Context(), t, c)
	for i := range 10 {
		talk(t, c, sw, fmt.Sprintf("agent-%d", i),
			channelNamed(fmt.Sprintf("leg-%d", i)), channelNamed(fmt.Sprintf("member-%d", i)))
	}

	sw.agents["agent-3"].state = "Waiting"
	tick()

	if lists, writes := sw.count(listAgents), sw.count(anyWrite); lists != 1 || writes != 1 {
		t.Errorf("%d listings and %d writes, want one of each", lists, writes)
	}
}

func TestWithNoQueueCallAPassAsksTheSwitchNothing(t *testing.T) {
	t.Parallel()
	c, sw := queueCallFixture(t)
	tick := passes(t.Context(), t, c)

	tick()

	if n := sw.count(""); n != 0 {
		t.Errorf("sent %q", sw.sent)
	}
}

func TestAQueueCallThatRunsNormallyIsOnlyRead(t *testing.T) {
	t.Parallel()
	c, sw := queueCallFixture(t)
	tick := passes(t.Context(), t, c)
	talk(t, c, sw, "agent-a", legA, memberA)

	tick()
	tick()
	c.Handle(t.Context(), bridgeEvent("bridge-agent-end", "agent-a", legA, memberA))
	sw.reload() // the module's own Waiting at the end of the call
	hangUp(t, c, sw, legA, memberA)
	tick()

	if lists, writes := sw.count(listAgents), sw.count(anyWrite); lists != 2 || writes != 0 {
		t.Errorf("%d listings and %d writes, want 2 and none", lists, writes)
	}
}

// An agent who chose not ready during the call is On Break: the write changes
// nothing and is not a failure. Ready again, they are put back.
//
// Not parallel: it reads the default logger.
func TestAResetAgentOnBreakIsLeftAloneWithoutAWarning(t *testing.T) {
	logs := captureLogs(t)
	c, sw := queueCallFixture(t)
	tick := passes(t.Context(), t, c)
	talk(t, c, sw, "agent-a", legA, memberA)
	sw.agents["agent-a"].status = "On Break"

	sw.reload()
	tick()

	if got := sw.stateOf("agent-a"); got != "Waiting" {
		t.Errorf("the agent is %q, want Waiting", got)
	}
	if strings.Contains(logs.String(), "agent-a") {
		t.Errorf("logged %s", logs.String())
	}
	if n := sw.count("uuid_exists"); n != 0 {
		t.Errorf("a write that changed nothing was checked %d times", n)
	}

	sw.agents["agent-a"].status = "Available"
	tick()
	if got := sw.stateOf("agent-a"); got != "In a queue call" {
		t.Errorf("ready again, the agent is %q", got)
	}
}

// A call that ends normally while the listing is being read has left the set
// and put its agent Waiting; the pass writes nothing for it.
func TestACallThatEndsWhileTheListingIsReadIsNotWritten(t *testing.T) {
	t.Parallel()
	c, sw := queueCallFixture(t)
	tick := passes(t.Context(), t, c)
	talk(t, c, sw, "agent-a", legA, memberA)
	var once sync.Once
	sw.before = func(cmd string) {
		if cmd == listAgents {
			once.Do(func() {
				hangUp(t, c, sw, legA, memberA)
				sw.mu.Lock()
				sw.agents["agent-a"].state, sw.agents["agent-a"].uuid = "Waiting", ""
				sw.mu.Unlock()
			})
		}
	}

	tick()

	if n := sw.count(anyWrite); n != 0 {
		t.Errorf("%d writes, want none", n)
	}
	if got := sw.stateOf("agent-a"); got != "Waiting" {
		t.Errorf("the agent is %q, want Waiting", got)
	}
}

// The call ends around the write that puts its agent back.
func TestACallThatEndsAroundTheWriteLeavesTheAgentWaiting(t *testing.T) {
	t.Parallel()
	hungUp := func(t *testing.T, c *Coordinator, sw *fakeSwitch) { hangUp(t, c, sw, legA, memberA) }
	cases := map[string]struct {
		// at is the command before which the call ends.
		at   string
		ends func(*testing.T, *Coordinator, *fakeSwitch)
	}{
		"between the listing and the write": {writeIfStill, hungUp},
		"between the write and the check":   {"uuid_exists ", hungUp},
		"the leg gone and its hangup not heard yet": {"uuid_exists ",
			func(_ *testing.T, _ *Coordinator, sw *fakeSwitch) { sw.gone(legA) }},
		"the bridge over and the leg still up": {"uuid_exists ",
			func(t *testing.T, c *Coordinator, _ *fakeSwitch) {
				c.Handle(t.Context(), bridgeEvent("bridge-agent-end", "agent-a", legA, memberA))
			}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, sw := queueCallFixture(t)
			tick := passes(t.Context(), t, c)
			talk(t, c, sw, "agent-a", legA, memberA)
			sw.reload()
			var once sync.Once
			sw.before = func(cmd string) {
				if strings.HasPrefix(cmd, tc.at) {
					once.Do(func() { tc.ends(t, c, sw) })
				}
			}

			tick()

			if got := sw.stateOf("agent-a"); got != "Waiting" {
				t.Errorf("the agent is %q, want Waiting", got)
			}
		})
	}
}

// Nothing is known of a leg the switch did not answer for: no write, and it is
// asked again, though the leg has left the set by then.
func TestALegTheSwitchDidNotAnswerForIsCheckedOnTheNextPass(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		isOver bool
		want   string
	}{
		"gone by then":  {true, "Waiting"},
		"up still then": {false, "In a queue call"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, sw := queueCallFixture(t)
			tick := passes(t.Context(), t, c)
			talk(t, c, sw, "agent-a", legA, memberA)
			sw.reload()
			sw.fail = map[string]error{"uuid_exists ": esl.ErrTimeout}

			tick()

			if got, writes := sw.stateOf("agent-a"), sw.count(writeWaiting); got != "In a queue call" || writes != 0 {
				t.Fatalf("after a check with no answer: the agent is %q, %d writes of Waiting", got, writes)
			}
			if tc.isOver {
				hangUp(t, c, sw, legA, memberA)
			}
			sw.fail = nil
			tick()
			tick()

			if got := sw.stateOf("agent-a"); got != tc.want {
				t.Errorf("the agent is %q, want %q", got, tc.want)
			}
			if n := sw.count("uuid_exists "); n != 2 {
				t.Errorf("the leg was asked for %d times, want 2", n)
			}
		})
	}
}

// The reply to the write never comes, so it may still be run: the pass ends
// there, and the next one checks it as one that took effect.
func TestAWriteWithNoReplyIsCheckedToo(t *testing.T) {
	t.Parallel()
	c, sw := queueCallFixture(t)
	tick := passes(t.Context(), t, c)
	talk(t, c, sw, "agent-a", legA, memberA)
	sw.reload()
	sw.isReplyLost = true
	sw.before = func(cmd string) {
		if strings.HasPrefix(cmd, "uuid_exists ") {
			sw.gone(legA)
		}
	}

	tick()

	if got, n := sw.stateOf("agent-a"), sw.count("uuid_exists "); got != "In a queue call" || n != 0 {
		t.Fatalf("after the write: the agent is %q, the leg asked for %d times", got, n)
	}
	tick()

	if got := sw.stateOf("agent-a"); got != "Waiting" {
		t.Errorf("the agent is %q, want Waiting", got)
	}
}

func TestNoPassAsksADownLinkAndThePassesStopWithTheApplication(t *testing.T) {
	t.Parallel()
	c, sw := queueCallFixture(t)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	tick := passes(ctx, t, c)
	talk(t, c, sw, "agent-a", legA, memberA)

	sw.isDown = true
	tick()
	if n := sw.count(""); n != 0 {
		t.Errorf("with the link down, sent %q", sw.sent)
	}

	sw.isDown = false
	stop()
	tick()
	if n := sw.count(""); n != 0 {
		t.Errorf("after the application stopped, sent %q", sw.sent)
	}
}

// The agent stays on the books until Waiting is written: a write, or the
// listing before it, that failed is made again.
func TestAWaitingWriteThatFailedIsTriedAgain(t *testing.T) {
	t.Parallel()
	for name, failing := range map[string]string{"the write": writeWaiting, "the listing before it": listAgents} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, sw := queueCallFixture(t)
			tick := passes(t.Context(), t, c)
			talk(t, c, sw, "agent-a", legA, memberA)
			sw.reload()
			var once sync.Once
			sw.before = func(cmd string) {
				if strings.HasPrefix(cmd, "uuid_exists ") {
					once.Do(func() {
						hangUp(t, c, sw, legA, memberA)
						sw.fail = map[string]error{failing: esl.ErrTimeout}
					})
				}
			}

			tick()

			if got := sw.stateOf("agent-a"); got != "In a queue call" {
				t.Fatalf("after the failure the agent is %q, want In a queue call", got)
			}
			sw.fail = nil
			tick()

			if got := sw.stateOf("agent-a"); got != "Waiting" {
				t.Errorf("the agent is %q, want Waiting", got)
			}
		})
	}
}

// A check made after the call is over writes nothing once the agent is on the
// next one.
func TestACheckLeavesANewerCallAlone(t *testing.T) {
	t.Parallel()
	cases := map[string]struct{ state, uuid string }{
		"offered the next call":     {"Receiving", ""},
		"bridged on another switch": {"In a queue call", "another-leg"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, sw := queueCallFixture(t)
			tick := passes(t.Context(), t, c)
			talk(t, c, sw, "agent-a", legA, memberA)
			sw.reload()
			sw.fail = map[string]error{"uuid_exists ": esl.ErrTimeout}
			tick()
			hangUp(t, c, sw, legA, memberA)
			sw.agents["agent-a"].state, sw.agents["agent-a"].uuid = tc.state, tc.uuid
			sw.fail = nil

			tick()

			if got, n := sw.stateOf("agent-a"), sw.count(writeWaiting); got != tc.state || n != 0 {
				t.Errorf("the agent is %q after %d writes of Waiting, want %q and none", got, n, tc.state)
			}
		})
	}

	t.Run("in another call on this switch", func(t *testing.T) {
		t.Parallel()
		c, sw := queueCallFixture(t)
		tick := passes(t.Context(), t, c)
		talk(t, c, sw, "agent-a", legA, memberA)
		sw.reload()
		// The first leg's check is refused, so it is left over while the second
		// call is put back.
		sw.fail = map[string]error{"uuid_exists " + legA: errors.New("-ERR")}
		tick()
		hangUp(t, c, sw, legA, memberA)
		talk(t, c, sw, "agent-a", legB, memberB)
		sw.reload()
		tick()

		sw.fail = nil
		tick()

		if got, n := sw.stateOf("agent-a"), sw.count(writeWaiting); got != "In a queue call" || n != 0 {
			t.Errorf("the agent is %q after %d writes of Waiting, want In a queue call and none", got, n)
		}
	})
}

// The hangup is lost: the leg is put Waiting once and is out of the set.
func TestALegWhoseHangupWasLostLeavesTheSet(t *testing.T) {
	t.Parallel()
	c, sw := queueCallFixture(t)
	tick := passes(t.Context(), t, c)
	talk(t, c, sw, "agent-a", legA, memberA)
	sw.reload()
	sw.gone(legA)
	sw.gone(memberA)

	tick()
	tick()
	tick()

	if put, back := sw.count(writeIfStill), sw.count(writeWaiting); put != 1 || back != 1 {
		t.Errorf("%d state_if_waiting and %d writes of Waiting, want one of each", put, back)
	}
	wantSet(t, c, nil)
}

// Each command waits for its answer on the one socket, so a pass that gets
// none asks no more; the next pass does the rest.
func TestAPassEndsAtTheFirstCommandWithNoAnswer(t *testing.T) {
	t.Parallel()
	const agents = 20
	leg := func(i int) string { return channelNamed(fmt.Sprintf("leg-%d", i)) }
	member := func(i int) string { return channelNamed(fmt.Sprintf("member-%d", i)) }
	name := func(i int) string { return fmt.Sprintf("agent-%d", i) }
	fixture := func(t *testing.T) (*Coordinator, *fakeSwitch, func()) {
		c, sw := queueCallFixture(t)
		tick := passes(t.Context(), t, c)
		for i := range agents {
			talk(t, c, sw, name(i), leg(i), member(i))
		}
		sw.reload()
		return c, sw, tick
	}
	wantAll := func(t *testing.T, sw *fakeSwitch, want string) {
		t.Helper()
		for i := range agents {
			if got := sw.stateOf(name(i)); got != want {
				t.Errorf("%s is %q, want %q", name(i), got, want)
			}
		}
	}

	cases := map[string]func(*fakeSwitch){
		"a write with no reply": func(sw *fakeSwitch) { sw.isReplyLost = true },
		"a write not sent":      func(sw *fakeSwitch) { sw.fail = map[string]error{writeIfStill: esl.ErrDown} },
		"a check with no answer": func(sw *fakeSwitch) {
			sw.fail = map[string]error{"uuid_exists ": esl.ErrTimeout}
		},
	}
	for title, breaks := range cases {
		t.Run(title, func(t *testing.T) {
			t.Parallel()
			_, sw, tick := fixture(t)
			breaks(sw)

			tick()

			if n := sw.count(writeIfStill); n != 1 {
				t.Errorf("%d writes in the pass, want 1", n)
			}
			sw.isReplyLost, sw.fail = false, nil
			tick()
			wantAll(t, sw, "In a queue call")
		})
	}

	t.Run("the checks left over", func(t *testing.T) {
		t.Parallel()
		c, sw, tick := fixture(t)
		// Every check is refused, which is an answer: the pass goes on, and all
		// of them are left over.
		sw.fail = map[string]error{"uuid_exists ": errors.New("-ERR")}
		tick()
		asked := sw.count("uuid_exists ")
		for i := range agents {
			hangUp(t, c, sw, leg(i), member(i))
		}
		sw.fail = map[string]error{"uuid_exists ": esl.ErrTimeout}

		tick()

		if n := sw.count("uuid_exists ") - asked; n != 1 {
			t.Errorf("%d legs asked for in the pass, want 1", n)
		}
		sw.fail = nil
		tick()
		wantAll(t, sw, "Waiting")
	})
}

// The module marks a leg bridged only some seconds after it reports the
// bridge's start, so a leg without the mark is not one whose call is over.
func TestAReconcileKeepsALegNotYetMarkedBridged(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		mark string
		want map[string]queueCall
	}{
		"not yet marked": {"", map[string]queueCall{legA: {agent: "agent-a", callID: callOf(memberA)}}},
		"said over":      {"false", nil},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, sw := queueCallFixture(t)
			talk(t, c, sw, "agent-a", legA, memberA)
			sw.channels[legA]["variable_cc_agent_bridged"] = tc.mark

			if _, err := c.AdoptLiveChannels(t.Context()); err != nil {
				t.Fatal(err)
			}

			wantSet(t, c, tc.want)
		})
	}
}
