// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"context"
	"io"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// currentCalls is a directory with one signed-in agent that keeps the call each
// of their channels was last said to be on, as agents.Service does.
type currentCalls struct {
	oneAgent
	mu   sync.Mutex
	legs map[string]uuid.UUID
}

func (d *currentCalls) SetOnCall(_ context.Context, _ uuid.UUID, onCall bool, callID uuid.UUID, channelID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !onCall {
		delete(d.legs, channelID)
		return
	}
	d.legs[channelID] = callID
}

func (d *currentCalls) now() map[string]uuid.UUID {
	d.mu.Lock()
	defer d.mu.Unlock()
	return maps.Clone(d.legs)
}

// A call an agent dials on the phone itself is one call from the moment the
// dialplan names it, under the id of its recording's file (#1041). The phone's
// CHANNEL_CREATE carries no id, because it fires before the dialplan runs;
// aicc_outbound.lua then mints one, which the trunk leg carries from birth. The
// recording runs on the trunk leg from its answer, so RECORD_START comes last;
// the phone's own leg naming the id before the trunk leg exists is covered too.
// A call nobody answers never bridges, so nothing but the shared id makes its
// two legs one call; and when it is not recorded either, the phone's leg says
// nothing at all between its creation and its hangup, which comes last.
func TestAHandDialledCallIsOneCallUnderItsRecordingsID(t *testing.T) {
	t.Parallel()
	const (
		dialled = "13900139000"
		did     = "95555"
	)
	for _, tc := range []struct {
		name       string
		isRecorded bool
		// The phone's leg is the one recorded, before the trunk leg is raised.
		isPhoneRecorded bool
		isAnswered      bool
		wantStatus      string
	}{
		{name: "recorded, answered", isRecorded: true, isAnswered: true, wantStatus: store.CDRStatusAnswered},
		{name: "recorded on the phone's leg, answered", isRecorded: true, isPhoneRecorded: true, isAnswered: true,
			wantStatus: store.CDRStatusAnswered},
		{name: "recorded on the phone's leg, not answered", isRecorded: true, isPhoneRecorded: true, wantStatus: store.CDRStatusNoAnswer},
		{name: "not recorded, answered", isAnswered: true, wantStatus: store.CDRStatusAnswered},
		{name: "not recorded, not answered", wantStatus: store.CDRStatusNoAnswer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			registry := NewRegistry(nullPublisher{})
			t.Cleanup(registry.Shutdown)
			finished := &finishedCollector{}
			registry.OnCallFinished = finished.add
			agent := &currentCalls{legs: map[string]uuid.UUID{}}
			c := NewCoordinator(registry, nil, agent, nullPublisher{})
			ctx := t.Context()

			minted := uuid.Must(uuid.NewV7())
			const phoneChan, trunkChan = "phone-chan", "trunk-chan"
			// What the leg carries from birth, out of the directory.
			born := map[string]string{
				"variable_aicc_extension":   agentExtension,
				"Caller-Caller-ID-Number":   agentExtension,
				"Caller-Destination-Number": dialled,
				"Caller-Context":            "aicc",
			}
			// What aicc_outbound.lua adds to it.
			phone := merged(born, map[string]string{
				"variable_aicc_call_id":   minted.String(),
				"variable_aicc_call_type": string(events.CallTypeOutbound),
				"variable_aicc_did":       did,
			})
			// What the trunk leg inherits through export_vars.
			trunk := map[string]string{
				"variable_aicc_call_id":     minted.String(),
				"variable_aicc_did":         did,
				"Caller-Caller-ID-Number":   did,
				"Caller-Destination-Number": dialled,
				"Caller-Context":            "aicc",
			}
			file := at(0).Format("2006/01/02/") + minted.String() + ".wav"

			c.Handle(ctx, raw("CHANNEL_CREATE", phoneChan, "inbound", stampedAt(0, born)))
			if tc.isPhoneRecorded {
				c.Handle(ctx, raw("RECORD_START", phoneChan, "inbound",
					stampedAt(0, merged(phone, map[string]string{"Record-File-Path": "/recordings/" + file}))))
			}
			// The switch names the leg a dialplan's bridge raised this one for.
			c.Handle(ctx, raw("CHANNEL_CREATE", trunkChan, "outbound",
				stampedAt(0, merged(trunk, map[string]string{"Other-Leg-Unique-ID": phoneChan}))))
			// Before any bridge: the agent's page and the CDR read the same id
			// while the far end is still ringing.
			for _, channelID := range []string{phoneChan, trunkChan} {
				if got, ok := registry.CallForChannel(channelID); !ok || got != minted {
					t.Errorf("%s is on call %s, want the minted %s", channelID, got, minted)
				}
			}
			if got := agent.now(); len(got) != 1 || got[phoneChan] != minted {
				t.Errorf("the agent's current call = %v, want %s on their own leg", got, minted)
			}
			if tc.isAnswered {
				c.Handle(ctx, raw("CHANNEL_ANSWER", trunkChan, "outbound", stampedAt(3, trunk)))
				c.Handle(ctx, raw("CHANNEL_ANSWER", phoneChan, "inbound", stampedAt(3, phone)))
				c.Handle(ctx, raw("CHANNEL_BRIDGE", phoneChan, "inbound",
					stampedAt(3, merged(phone, map[string]string{"Other-Leg-Unique-ID": trunkChan}))))
				if tc.isRecorded && !tc.isPhoneRecorded {
					c.Handle(ctx, raw("RECORD_START", trunkChan, "outbound",
						stampedAt(3, merged(trunk, map[string]string{"Record-File-Path": "/recordings/" + file}))))
				}
			}
			c.Handle(ctx, raw("CHANNEL_HANGUP_COMPLETE", trunkChan, "outbound", stampedAt(18, trunk)))
			c.Handle(ctx, raw("CHANNEL_HANGUP_COMPLETE", phoneChan, "inbound", stampedAt(18, phone)))

			// Every call the events opened is finished or absorbed.
			waitFor(t, func() bool { return registry.Count() == 0 && len(finished.all()) > 0 })
			snaps := finished.all()
			if len(snaps) != 1 {
				t.Fatalf("%d calls finished, want 1: %+v", len(snaps), snaps)
			}
			cdr := NewCDRAssembler(&memoryLedger{}, staticQueues{}, nil,
				slog.New(slog.NewTextHandler(io.Discard, nil))).assemble(ctx, snaps[0])
			if cdr.CallID != minted {
				t.Errorf("CDR callId = %s, want %s", cdr.CallID, minted)
			}
			if key := recordingKeyFor(snaps[0]); key != file {
				t.Errorf("the hangup looks for %s, the switch wrote %s", key, file)
			}
			if snaps[0].IsRecordingStarted != tc.isRecorded {
				t.Errorf("isRecordingStarted = %v, want %v", snaps[0].IsRecordingStarted, tc.isRecorded)
			}
			if len(snaps[0].Parties) != 2 {
				t.Errorf("the call has %d legs, want the phone's and the trunk's", len(snaps[0].Parties))
			}
			if got := agent.now(); len(got) != 0 {
				t.Errorf("the agent is still on %v after the call", got)
			}
			if cdr.CallType != string(events.CallTypeOutbound) {
				t.Errorf("CDR callType = %s, want OUTBOUND", cdr.CallType)
			}
			if cdr.DID != did {
				t.Errorf("CDR did = %q, want %q", cdr.DID, did)
			}
			if cdr.Status != tc.wantStatus {
				t.Errorf("CDR status = %s, want %s", cdr.Status, tc.wantStatus)
			}
			if !cdr.StartedAt.Equal(at(0)) {
				t.Errorf("CDR startedAt = %s, want the phone leg's %s", cdr.StartedAt, at(0))
			}
			if !slices.ContainsFunc(snaps[0].Parties, func(p PartySnapshot) bool {
				return p.ChannelID == phoneChan && p.Role == RoleOriginator && p.AgentID != nil && *p.AgentID == testAgentID
			}) {
				t.Errorf("the agent is not the call's originator: %+v", snaps[0].Parties)
			}
		})
	}
}

// An agent who left a call before it took its minted id is not put back on it:
// their leg has ended, so nothing would ever take them off again.
func TestAnAgentWhoLeftIsNotPutBackOnAMergedCall(t *testing.T) {
	t.Parallel()
	registry := NewRegistry(nullPublisher{})
	t.Cleanup(registry.Shutdown)
	agent := &currentCalls{legs: map[string]uuid.UUID{}}
	c := NewCoordinator(registry, nil, agent, nullPublisher{})
	ctx := t.Context()

	// The agent rings a colleague's phone, transfers it to an outside number
	// and is gone; the colleague's leg then reaches aicc_outbound.lua.
	c.Handle(ctx, raw("CHANNEL_CREATE", "agent-chan", "inbound", map[string]string{
		"variable_aicc_extension": agentExtension, "Caller-Context": "aicc"}))
	colleague := map[string]string{"variable_dialed_user": otherExtension,
		"variable_aicc_parent_channel": "agent-chan", "Caller-Context": "aicc"}
	c.Handle(ctx, raw("CHANNEL_CREATE", "colleague-chan", "outbound", colleague))
	c.Handle(ctx, raw("CHANNEL_HANGUP_COMPLETE", "agent-chan", "inbound", nil))
	if got := agent.now(); len(got) != 0 {
		t.Fatalf("the agent is on %v after their leg ended", got)
	}

	minted := uuid.Must(uuid.NewV7())
	c.Handle(ctx, raw("CHANNEL_CREATE", "trunk-chan", "outbound", map[string]string{
		"variable_aicc_call_id": minted.String(), "Other-Leg-Unique-ID": "colleague-chan", "Caller-Context": "aicc"}))
	if got, _ := registry.CallForChannel("colleague-chan"); got != minted {
		t.Fatalf("the colleague's leg is on call %s, want %s", got, minted)
	}
	if got := agent.now(); len(got) != 0 {
		t.Errorf("the agent is back on %v", got)
	}
}
