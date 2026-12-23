// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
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
}

type fakeAgentRow struct{ status, state string }

func (f *fakeSwitch) IsUp() bool { return true }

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
			out += name + "|single_box||callback|user/1001@aicc.test|" + f.agents[name].status + "|" + f.agents[name].state + "\n"
		}
		return out + "+OK\n", nil
	case strings.HasPrefix(cmd, "callcenter_config agent set state_if_waiting "):
		row := f.agents[words[4]]
		if row == nil || row.state != "Waiting" || row.status != "Available" {
			return "-ERR Agent not found!\n", nil
		}
		row.state = "In a queue call"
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
	f.agents[agent] = &fakeAgentRow{status: "Available", state: "In a queue call"}
}

// gone hangs a channel up.
func (f *fakeSwitch) gone(channelID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.channels, channelID)
}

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
