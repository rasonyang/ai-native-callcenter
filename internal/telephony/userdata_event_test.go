// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"maps"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/events"
)

// An event says what the call's business data was when it was published, also
// after the data has moved on: the hub keeps events for a resume, and a stream
// renders one on its own goroutine (#1092). CALL_USER_DATA comes from the
// registry, PARTY_RINGING from the coordinator.
func TestAnEventKeepsTheBusinessDataOfItsMoment(t *testing.T) {
	t.Parallel()
	callID := uuid.Must(uuid.NewV7())
	arrived := map[string]any{"ticketId": "T-1", "tier": "VIP", "订单": "ORD-9"}

	pub := &capturingPublisher{}
	registry := NewRegistry(pub)
	t.Cleanup(registry.Shutdown)
	c := NewCoordinator(registry, nil, oneAgent{}, pub)
	c.AttachCallData(stashedData{callID: arrived})

	c.Handle(t.Context(), raw("CHANNEL_CREATE", "customer-chan", "outbound",
		map[string]string{"variable_aicc_call_id": callID.String()}))
	c.Handle(t.Context(), raw("CHANNEL_CREATE", "agent-chan", "outbound", map[string]string{
		"variable_dialed_user":            agentExtension,
		"variable_cc_member_session_uuid": "customer-chan",
	}))

	before := map[events.Type]events.Event{}
	for _, typ := range []events.Type{events.TypeCallUserData, events.TypePartyRinging} {
		ev, _, ok := pub.find(typ)
		if !ok {
			t.Fatalf("no %s was published", typ)
		}
		before[typ] = ev
	}

	// One key deleted, one replaced, one added, one left alone.
	if _, err := registry.MergeUserData(callID, map[string]any{
		"tier": nil, "订单": "ORD-10", "备注": "回电",
	}); err != nil {
		t.Fatal(err)
	}

	for typ, ev := range before {
		if !maps.Equal(ev.UserData, arrived) {
			t.Errorf("%s now says %v; when it was published the data was %v", typ, ev.UserData, arrived)
		}
	}
	want := map[string]any{"ticketId": "T-1", "订单": "ORD-10", "备注": "回电"}
	if snap, err := registry.Snapshot(callID); err != nil || !maps.Equal(snap.UserData, want) {
		t.Errorf("the call holds %v, want %v", snap.UserData, want)
	}
}

// A merge reads the patch and the old map and writes to neither.
func TestAMergeWritesToNeitherMapItWasGiven(t *testing.T) {
	t.Parallel()
	call := NewCall(uuid.Must(uuid.NewV7()), events.CallTypeInbound, time.Now())
	call.MergeUserData(map[string]any{"a": "1", "b": "2"})
	old := call.UserData
	patch := map[string]any{"a": nil, "b": "3", "c": "4"}

	call.MergeUserData(patch)

	if want := map[string]any{"a": "1", "b": "2"}; !maps.Equal(old, want) {
		t.Errorf("the map from before the merge is now %v, want %v", old, want)
	}
	if want := map[string]any{"a": nil, "b": "3", "c": "4"}; !maps.Equal(patch, want) {
		t.Errorf("the patch is now %v, want %v", patch, want)
	}
	if want := map[string]any{"b": "3", "c": "4"}; !maps.Equal(call.UserData, want) {
		t.Errorf("the call holds %v, want %v", call.UserData, want)
	}
}
