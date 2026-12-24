// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"io"
	"log/slog"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// A call an agent dials on the phone itself is one call from the moment the
// dialplan names it, under the id of its recording's file (#1041). The phone's
// CHANNEL_CREATE carries no id, because it fires before the dialplan runs;
// aicc_outbound.lua then mints one, so RECORD_START and the trunk leg carry it.
// Both endings are driven: a call nobody answers never bridges, so nothing but
// the shared id makes its two legs one call.
func TestAHandDialledCallIsOneCallUnderItsRecordingsID(t *testing.T) {
	t.Parallel()
	const (
		dialled = "13900139000"
		did     = "95555"
	)
	for _, tc := range []struct {
		name       string
		isAnswered bool
		wantStatus string
	}{
		{name: "answered", isAnswered: true, wantStatus: store.CDRStatusAnswered},
		{name: "refused", isAnswered: false, wantStatus: store.CDRStatusNoAnswer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			registry := NewRegistry(nullPublisher{})
			t.Cleanup(registry.Shutdown)
			finished := &finishedCollector{}
			registry.OnCallFinished = finished.add
			c := NewCoordinator(registry, nil, oneAgent{}, nullPublisher{})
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
			c.Handle(ctx, raw("RECORD_START", phoneChan, "inbound",
				stampedAt(0, merged(phone, map[string]string{"Record-File-Path": "/recordings/" + file}))))
			c.Handle(ctx, raw("CHANNEL_CREATE", trunkChan, "outbound", stampedAt(0, trunk)))
			// Before any bridge: the agent's page and the CDR read the same id
			// while the far end is still ringing.
			for _, channelID := range []string{phoneChan, trunkChan} {
				if got, ok := registry.CallForChannel(channelID); !ok || got != minted {
					t.Errorf("%s is on call %s, want the minted %s", channelID, got, minted)
				}
			}
			if tc.isAnswered {
				c.Handle(ctx, raw("CHANNEL_ANSWER", trunkChan, "outbound", stampedAt(3, trunk)))
				c.Handle(ctx, raw("CHANNEL_ANSWER", phoneChan, "inbound", stampedAt(3, phone)))
				c.Handle(ctx, raw("CHANNEL_BRIDGE", phoneChan, "inbound",
					stampedAt(3, merged(phone, map[string]string{"Other-Leg-Unique-ID": trunkChan}))))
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
			if !snaps[0].IsRecordingStarted {
				t.Error("the call does not know its recording started")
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
