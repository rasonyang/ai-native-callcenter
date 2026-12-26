// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/events"
)

// The pages show an agent's first call, so the calls come in the order they
// reached the agent, on every read (#1091). Each case reads many times: the
// registry holds its calls in a map, and one read in the right order proves
// nothing.
func TestAnAgentsCallsComeInTheOrderTheyReachedThem(t *testing.T) {
	t.Parallel()
	agentID := uuid.Must(uuid.NewV7())
	// Ascending ids, so a is before b wherever the time does not decide.
	a, b := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())

	type leg struct {
		reachedAt  int // seconds after the test's start
		isReleased bool
	}
	type liveCall struct {
		id        uuid.UUID
		createdAt int
		legs      []leg // the agent's own
	}
	for name, tc := range map[string]struct {
		calls []liveCall
		want  []uuid.UUID
	}{
		"the leg decides, not the call: a waited in a queue while the agent placed b": {
			[]liveCall{{a, 0, []leg{{360, false}}}, {b, 300, []leg{{300, false}}}},
			[]uuid.UUID{b, a},
		},
		"legs of the same moment go by call id": {
			[]liveCall{{b, 0, []leg{{10, false}}}, {a, 5, []leg{{10, false}}}},
			[]uuid.UUID{a, b},
		},
		"the live leg decides, not a released one on the same call": {
			[]liveCall{{a, 0, []leg{{10, true}, {90, false}}}, {b, 30, []leg{{30, false}}}},
			[]uuid.UUID{b, a},
		},
		"the first call has ended for the agent": {
			[]liveCall{{a, 0, []leg{{10, true}}}, {b, 30, []leg{{30, false}}}},
			[]uuid.UUID{b},
		},
		"one call": {
			[]liveCall{{a, 0, []leg{{10, false}}}},
			[]uuid.UUID{a},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			registry := NewRegistry(nullPublisher{})
			t.Cleanup(registry.Shutdown)
			c := NewCoordinator(registry, nil, oneAgent{}, nullPublisher{})
			for _, live := range tc.calls {
				if _, err := registry.CreateCall(t.Context(), live.id, events.CallTypeInbound, "en", true, at(live.createdAt)); err != nil {
					t.Fatal(err)
				}
				if err := registry.Do(live.id, func(call *Call) {
					call.AddParty("caller-"+live.id.String(), "18688886669", at(live.createdAt)).State = PartyTalking
					for _, l := range live.legs {
						p := call.AddParty(uuid.NewString(), "1008", at(l.reachedAt))
						p.AgentID, p.State = &agentID, PartyTalking
						if l.isReleased {
							p.State = PartyReleased
						}
					}
				}); err != nil {
					t.Fatal(err)
				}
			}
			for read := range 200 {
				var got []uuid.UUID
				for _, snap := range c.CallsForAgent(agentID) {
					got = append(got, snap.CallID)
				}
				if !slices.Equal(got, tc.want) {
					t.Fatalf("read %d lists %v, want %v", read, got, tc.want)
				}
			}
		})
	}
}
