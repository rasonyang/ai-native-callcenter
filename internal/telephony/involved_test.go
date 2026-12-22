// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/events"
)

// Whose supervisors a call belongs to (#979): every agent and queue it ever
// touched, and every supervisor for an AI call that has touched none.

func involvedIn(t *testing.T, c *Coordinator, callID uuid.UUID) events.Involved {
	t.Helper()
	snap, err := c.registry.Snapshot(callID)
	if err != nil {
		t.Fatal(err)
	}
	return snap.Involved
}

func involvedRig(t *testing.T, pub Publisher) (*Coordinator, *recordingAudiences) {
	t.Helper()
	registry := NewRegistry(pub)
	t.Cleanup(registry.Shutdown)
	c := NewCoordinator(registry, nil, twoAgents{}, pub)
	c.AttachQueues(fakeQueues{})
	audiences := newRecordingAudiences()
	c.AttachAudiences(audiences)
	return c, audiences
}

// A call reaches the transcript with the queue it is on its way to, before
// anybody of that queue has answered: until then an AI call was every
// supervisor's.
func TestJoiningAQueueMovesTheTranscriptToItsSupervisors(t *testing.T) {
	t.Parallel()
	c, audiences := involvedRig(t, nullPublisher{})
	callID := uuid.Must(uuid.NewV7())
	vars := map[string]string{"variable_aicc_call_id": callID.String(), "variable_aicc_did": "95012"}
	c.Handle(t.Context(), raw("CHANNEL_CREATE", "caller-chan", "inbound", vars))

	c.AnnounceAudience(callID)
	if got := audiences.involved[callID]; !got.IsEverySupervisor {
		t.Errorf("with the bot the transcript is for %+v, want every supervisor", got)
	}
	c.Handle(t.Context(), SwitchEvent{Kind: KindQueueMemberJoined, ChannelID: "caller-chan",
		MemberChannelID: "caller-chan", Queue: supportZH.Name, JoinedAt: testTime, OccurredAt: testTime})
	if got := audiences.involved[callID]; got.IsEverySupervisor || !slices.Equal(got.QueueIDs, []uuid.UUID{supportZH.ID}) {
		t.Errorf("in the queue the transcript is for %+v, want the supervisors of %s", got, supportZH.ID)
	}
}

// A queue the catalogue does not know still takes the call from everybody: it
// is on its way to people, and it is not known whose.
func TestACallInAnUnknownQueueIsNotEverySupervisors(t *testing.T) {
	t.Parallel()
	c, _ := involvedRig(t, nullPublisher{})
	callID := uuid.Must(uuid.NewV7())
	vars := map[string]string{"variable_aicc_call_id": callID.String(), "variable_aicc_did": "95012"}
	c.Handle(t.Context(), raw("CHANNEL_CREATE", "caller-chan", "inbound", vars))
	c.Handle(t.Context(), SwitchEvent{Kind: KindQueueMemberJoined, ChannelID: "caller-chan",
		MemberChannelID: "caller-chan", Queue: "retired", JoinedAt: testTime, OccurredAt: testTime})
	if got := involvedIn(t, c, callID); got.IsEverySupervisor || len(got.QueueIDs) != 0 {
		t.Errorf("involved = %+v, want nobody", got)
	}
}

// The switch may announce a leg before it names the call, and the call is then
// born of a later event. It is an AI call by whichever leg says so.
func TestAnAICallIsOneHoweverItsCallIsBorn(t *testing.T) {
	t.Parallel()
	callID := uuid.Must(uuid.NewV7())
	did := map[string]string{"variable_aicc_did": "95012"}
	named := map[string]string{"variable_aicc_call_id": callID.String()}

	t.Run("from the event that names it", func(t *testing.T) {
		pub := &capturingPublisher{}
		c, _ := involvedRig(t, pub)
		c.Handle(t.Context(), raw("CHANNEL_CREATE", "caller-chan", "inbound", nil))
		pub.reset()
		ev := raw("CHANNEL_ANSWER", "caller-chan", "inbound", merged(did, named))
		ev.UserData = map[string]any{"accountId": "ACC-2204"}
		c.Handle(t.Context(), ev)
		_, scope, ok := pub.find(events.TypeCallUserData)
		if !ok || !scope.Involved.IsEverySupervisor {
			t.Errorf("the call's data is for %+v (published %v), want every supervisor", scope.Involved, ok)
		}
	})
	t.Run("from the half a merge absorbs", func(t *testing.T) {
		c, _ := involvedRig(t, nullPublisher{})
		c.Handle(t.Context(), raw("CHANNEL_CREATE", "caller-chan", "inbound", named))
		c.Handle(t.Context(), raw("CHANNEL_CREATE", "bot-chan", "outbound", did))
		if got := involvedIn(t, c, callID); got.IsEverySupervisor {
			t.Fatalf("the caller's half is already %+v", got)
		}
		absorbed, ok := c.registry.CallForChannel("bot-chan")
		if !ok || absorbed == callID {
			t.Fatal("the bot's leg has no call of its own to absorb")
		}
		c.merge(t.Context(), callID, absorbed)
		if got := involvedIn(t, c, callID); !got.IsEverySupervisor {
			t.Errorf("after the merge the call is for %+v, want every supervisor", got)
		}
	})
}

// The two events of a leg that the coordinator publishes itself carry the call
// they belong to like every other, so a supervisor whose agent has left the
// call still follows the leg that stayed.
func TestWhatTheCoordinatorSaysOfALegNamesWhoTheCallInvolves(t *testing.T) {
	t.Parallel()
	gone := uuid.Must(uuid.NewV7())
	onlyOf := func(t *testing.T, pub *capturingPublisher, callID uuid.UUID) {
		t.Helper()
		ev, scope, ok := pub.find(events.TypePartyChanged)
		if !ok || ev.CallID == nil || *ev.CallID != callID {
			t.Fatalf("PARTY_CHANGED of call %s was not published", callID)
		}
		if slices.Contains(scope.AgentIDs, gone) {
			t.Errorf("addressed to %v: an agent who left is told of a leg that is not theirs", scope.AgentIDs)
		}
		if !slices.Contains(scope.Involved.AgentIDs, gone) {
			t.Errorf("involved = %+v, want the agent who left among them", scope.Involved)
		}
	}
	leave := func(t *testing.T, c *Coordinator, callID uuid.UUID) {
		t.Helper()
		if err := c.registry.Do(callID, func(call *Call) {
			p := call.AddParty("gone-chan", "1009", call.CreatedAt)
			p.AgentID, p.State = &gone, PartyReleased
		}); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("mute", func(t *testing.T) {
		c, _, callID, agentID := onACallWithAnAgent(t)
		pub := &capturingPublisher{}
		c.pub = pub
		leave(t, c, callID)
		if err := c.Mute(t.Context(), callID, agentID); err != nil {
			t.Fatal(err)
		}
		onlyOf(t, pub, callID)
	})
	t.Run("merge", func(t *testing.T) {
		pub := &capturingPublisher{}
		c, _ := involvedRig(t, pub)
		callID := uuid.Must(uuid.NewV7())
		vars := map[string]string{"variable_aicc_call_id": callID.String()}
		c.Handle(t.Context(), raw("CHANNEL_CREATE", "caller-chan", "inbound", vars))
		leave(t, c, callID)
		c.Handle(t.Context(), raw("CHANNEL_CREATE", "agent-chan", "outbound",
			map[string]string{"variable_dialed_user": agentExtension}))
		c.Handle(t.Context(), raw("CHANNEL_BRIDGE", "agent-chan", "outbound",
			merged(vars, map[string]string{"Other-Leg-Unique-ID": "caller-chan"})))
		onlyOf(t, pub, callID)
	})
}
