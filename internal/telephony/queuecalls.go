// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"maps"
	"sync"

	"github.com/google/uuid"
)

// Who is talking on a queue call on this instance's switch.
//
// Several switches can share one call-centre database, and each of them puts
// every agent row back to Waiting when it loads mod_callcenter, the agents who
// are talking on another switch included. mod_callcenter then offers those a
// second call. No event of that reaches the other switches, so each instance
// keeps the agent legs of its own live queue calls and reads the database
// against them (#980).

// queueCall is one agent's live queue call.
type queueCall struct {
	agent  string // the agent's callcenter name
	callID uuid.UUID
}

// queueCalls is the set of them, by the agent's leg. The event consumer and
// the reconcile write it.
type queueCalls struct {
	mu   sync.Mutex
	live map[string]queueCall
	// changed holds the legs that entered or left since the reconcile began to
	// read the switch: the switch's answer is older than what is known of them.
	changed map[string]bool
}

func (q *queueCalls) enter(channelID string, call queueCall) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.live == nil {
		q.live = map[string]queueCall{}
	}
	q.live[channelID] = call
	if q.changed != nil {
		q.changed[channelID] = true
	}
}

func (q *queueCalls) leave(channelID string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.live, channelID)
	if q.changed != nil {
		q.changed[channelID] = true
	}
}

// beginRebuild marks the moment the switch's answer is taken from.
func (q *queueCalls) beginRebuild() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.changed = map[string]bool{}
}

// rebuild brings the set to what the switch holds: found are the agent legs
// read from it. A complete listing also removes what it does not show, except
// a leg it listed and could not read, which keeps says.
func (q *queueCalls) rebuild(found map[string]queueCall, isComplete bool, keeps func(channelID string) bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if isComplete {
		maps.DeleteFunc(q.live, func(channelID string, _ queueCall) bool {
			return !q.changed[channelID] && !keeps(channelID)
		})
	}
	if q.live == nil {
		q.live = map[string]queueCall{}
	}
	for channelID, call := range found {
		if !q.changed[channelID] {
			q.live[channelID] = call
		}
	}
	q.changed = nil
}

// snapshot is the set as it is now.
func (q *queueCalls) snapshot() map[string]queueCall {
	q.mu.Lock()
	defer q.mu.Unlock()
	return maps.Clone(q.live)
}

// queueCallOf is an agent's call with the waiting caller on a channel.
func (c *Coordinator) queueCallOf(agent, memberChannelID string) queueCall {
	callID, _ := c.registry.CallForChannel(memberChannelID)
	return queueCall{agent: agent, callID: callID}
}

// trackQueueCall keeps the set from the switch's events: a leg enters at the
// bridge and leaves at the first of the bridge's end and its own hangup.
func (c *Coordinator) trackQueueCall(ev SwitchEvent) {
	switch ev.Kind {
	case KindQueueBridgeStart:
		c.talking.enter(ev.AgentChannelID, c.queueCallOf(ev.AgentName, ev.MemberChannelID))
	case KindQueueBridgeEnd:
		c.talking.leave(ev.AgentChannelID)
	case KindChannelHangup:
		c.talking.leave(ev.ChannelID)
	}
}

// queueCallsOf picks the agent legs of live queue calls out of the channels
// read from the switch. The switch sets cc_agent and cc_agent_bridged on both
// legs; the caller's own carries its own id as the member's.
func (c *Coordinator) queueCallsOf(channels []dumped) map[string]queueCall {
	found := map[string]queueCall{}
	for _, d := range channels {
		id, member := d.get("Unique-ID"), d.variable("cc_member_session_uuid")
		if d.variable("cc_agent_bridged") != "true" || member == "" || member == id {
			continue
		}
		found[id] = c.queueCallOf(d.variable("cc_agent"), member)
	}
	return found
}
