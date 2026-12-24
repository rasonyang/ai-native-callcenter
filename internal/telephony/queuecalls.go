// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/esl"
)

// Who is talking on a queue call on this instance's switch.
//
// Several switches can share one call-centre database, and each of them puts
// every agent row back to Waiting when it loads mod_callcenter, the agents who
// are talking on another switch included. mod_callcenter then offers those a
// second call. No event of that reaches the other switches, so each instance
// keeps the agent legs of its own live queue calls and reads the database
// against them (#980).

// queueCallPeriod is how often the set is read against the database. Another
// switch can load mod_callcenter at any moment and nothing says so here, so
// this is how long an agent it reset can be offered a second call. A pass with
// nothing to repair costs one listing.
const queueCallPeriod = 2 * time.Second

// queueCall is one agent's live queue call.
type queueCall struct {
	agent  string // the agent's callcenter name
	callID uuid.UUID
}

// queueCalls is the set of them, by the agent's leg. The event consumer, the
// reconcile and the pass write it.
type queueCalls struct {
	mu   sync.Mutex
	live map[string]queueCall
	// changed holds the legs that entered or left since the reconcile began to
	// read the switch: the switch's answer is older than what is known of them.
	changed map[string]bool
	// hungUp holds the channels, of any kind, whose hangup was handled since
	// then. A leg can leave a queue call and stay up.
	hungUp map[string]bool
	// unsettled holds the writes still to be checked against their leg.
	unsettled map[string]queueCall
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

// hangup is leave for a channel that is over.
func (q *queueCalls) hangup(channelID string) {
	q.leave(channelID)
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.hungUp != nil {
		q.hungUp[channelID] = true
	}
}

// hasHungUp reports a hangup handled since the reconcile began to read the
// switch.
func (q *queueCalls) hasHungUp(channelID string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.hungUp[channelID]
}

// beginRebuild marks the moment the switch's answer is taken from.
func (q *queueCalls) beginRebuild() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.changed, q.hungUp = map[string]bool{}, map[string]bool{}
}

// rebuild brings the set to what the switch holds: found are the agent legs
// read from it. A complete listing also removes the legs that keeps does not
// say are still there.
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
	q.changed, q.hungUp = nil, nil
}

// snapshot is the set as it is now.
func (q *queueCalls) snapshot() map[string]queueCall {
	q.mu.Lock()
	defer q.mu.Unlock()
	return maps.Clone(q.live)
}

func (q *queueCalls) has(channelID string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	_, ok := q.live[channelID]
	return ok
}

func (q *queueCalls) hasAgent(agent string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, call := range q.live {
		if call.agent == agent {
			return true
		}
	}
	return false
}

func (q *queueCalls) unsettle(channelID string, call queueCall) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.unsettled == nil {
		q.unsettled = map[string]queueCall{}
	}
	q.unsettled[channelID] = call
}

func (q *queueCalls) settle(channelID string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.unsettled, channelID)
}

func (q *queueCalls) toSettle() map[string]queueCall {
	q.mu.Lock()
	defer q.mu.Unlock()
	return maps.Clone(q.unsettled)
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
		c.talking.hangup(ev.ChannelID)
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

// KeepQueueCalls runs a pass every queueCallPeriod, on the timer's goroutine,
// until ctx ends.
func (c *Coordinator) KeepQueueCalls(ctx context.Context) {
	c.afterFunc(queueCallPeriod, func() {
		if ctx.Err() != nil {
			return
		}
		c.HoldQueueCalls(ctx)
		c.KeepQueueCalls(ctx)
	})
}

// HoldQueueCalls is one pass: an agent of the set that the database shows as
// Waiting is put back In a queue call. It reads before it writes, because the
// event socket runs one blocking command at a time (#407) and so the cost of a
// pass must not grow with the number of calls. For the same reason it ends at
// the first command that gets no answer, and leaves the rest to the next one.
func (c *Coordinator) HoldQueueCalls(ctx context.Context) {
	if !c.adapter.IsUp() {
		return
	}
	unsettled, calls := c.talking.toSettle(), c.talking.snapshot()
	if len(unsettled) == 0 && len(calls) == 0 {
		return
	}
	agents, err := c.adapter.CallcenterAgentStates()
	if err != nil {
		slog.WarnContext(ctx, "could not read the call-centre agents' states", "error", err)
		return
	}
	for channelID, call := range unsettled {
		if isUnanswered(c.settleQueueCall(ctx, channelID, call, agents)) {
			return
		}
	}
	for channelID, call := range calls {
		if agents[call.agent].State != "Waiting" || !c.talking.has(channelID) {
			continue
		}
		if isUnanswered(c.putBackQueueCall(ctx, channelID, call)) {
			return
		}
	}
}

// isUnanswered is a command the switch did not answer, or could not be sent:
// the ones after it would likely wait as long.
func isUnanswered(err error) bool {
	return errors.Is(err, esl.ErrTimeout) || errors.Is(err, esl.ErrDown)
}

// putBackQueueCall puts an agent the switch reset back In a queue call.
func (c *Coordinator) putBackQueueCall(ctx context.Context, channelID string, call queueCall) error {
	attrs := []any{"agent", call.agent, "callId", call.callID, "channelId", channelID}
	isPut, err := c.adapter.ResumeCallcenterQueueCall(call.agent)
	if isPut {
		slog.WarnContext(ctx, "agent in a queue call was reset on the switch; put back", attrs...)
	} else if err != nil {
		slog.WarnContext(ctx, "agent in a queue call not put back", append(attrs, "error", err)...)
	}
	// A write whose reply never came may still be run.
	if errors.Is(err, esl.ErrTimeout) {
		c.talking.unsettle(channelID, call)
	}
	if !isPut {
		return err
	}
	return c.settleQueueCall(ctx, channelID, call, nil)
}

// settleQueueCall follows a write that took effect, or may have: the call can
// have ended around it, which must not leave the agent In a queue call for
// good. agents is the listing of this pass, nil where a write since has made it
// old.
func (c *Coordinator) settleQueueCall(ctx context.Context, channelID string, call queueCall,
	agents map[string]CallcenterAgent) error {
	attrs := []any{"agent", call.agent, "callId", call.callID, "channelId", channelID}
	isUp, err := c.adapter.ChannelExists(channelID)
	if err != nil {
		// Nothing is known of the leg: asked again on the next pass.
		c.talking.unsettle(channelID, call)
		slog.WarnContext(ctx, "could not tell whether an agent's leg is up", append(attrs, "error", err)...)
		return err
	}
	// The set last: it holds what was heard while the switch was answering.
	if isUp && c.talking.has(channelID) {
		c.talking.settle(channelID)
		return nil
	}
	if !isUp {
		// Its hangup may have been lost.
		c.talking.leave(channelID)
	}
	if err := c.releaseQueueCallAgent(channelID, call, agents); err != nil {
		c.talking.unsettle(channelID, call)
		slog.WarnContext(ctx, "agent not put back to Waiting after their queue call", append(attrs, "error", err)...)
		return err
	}
	c.talking.settle(channelID)
	return nil
}

// releaseQueueCallAgent puts the agent of a call that is over Waiting, if the
// database still has them on it: not offered or bridged again since, on this
// switch or another.
func (c *Coordinator) releaseQueueCallAgent(channelID string, call queueCall,
	agents map[string]CallcenterAgent) error {
	if agents == nil {
		var err error
		if agents, err = c.adapter.CallcenterAgentStates(); err != nil {
			return err
		}
	}
	row := agents[call.agent]
	if row.State != "In a queue call" || (row.UUID != "" && row.UUID != channelID) || c.talking.hasAgent(call.agent) {
		return nil
	}
	return c.adapter.SetCallcenterAgentWaiting(call.agent)
}
