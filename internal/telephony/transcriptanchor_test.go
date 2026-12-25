// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/events"
)

// openedAudiences drops the audience of a call whose transcript is not open yet,
// as transcript.Registry does, and counts every announcement.
type openedAudiences struct {
	*recordingAudiences
	transcripts *recordingTranscripts
	announced   int
}

func (o *openedAudiences) SetAudience(callID uuid.UUID, agentIDs []uuid.UUID, involved events.Involved) {
	o.announced++ // Handle announces on the goroutine that calls it
	if _, ok := o.transcripts.forCall(callID); ok {
		o.recordingAudiences.SetAudience(callID, agentIDs, involved)
	}
}

// A live transcript measures its lines from the instant the call's recording
// starts, so the two share a timeline (#1041). A call an agent places to an
// outside number is recorded from the customer's answer, and a platform number
// the agent dials from the switch's own answer of the agent's leg. A bridge on
// early media comes before the customer's answer; the tap and the transcript
// wait for that answer, and nothing else does.
func TestATranscriptIsAnchoredWhereTheRecordingStarts(t *testing.T) {
	t.Parallel()
	const (
		phone, trunk, refused, colleague = "phone-chan", "trunk-chan", "refused-chan", "colleague-chan"

		create, answer   = "CHANNEL_CREATE", "CHANNEL_ANSWER"
		bridge, unbridge = "CHANNEL_BRIDGE", "CHANNEL_UNBRIDGE"
		hangup           = "CHANNEL_HANGUP_COMPLETE"

		early, answered = "0", "1786701609000000"
	)
	type step struct {
		event, channel, direction string
		sec                       int
		other                     string
		// otherAnswered is what the bridge says of the other leg's answer; the
		// bridge a reconnect replays says nothing.
		otherAnswered string
		// taps is how many legs the step taps: every agent's on the bridge.
		taps int
	}
	for _, tc := range []struct {
		name     string
		callType string // the phone's leg's; empty is OUTBOUND
		steps    []step
		wantSec  int
	}{
		{"click-to-dial, the bridge says nothing of the answer", "", []step{
			{answer, phone, "outbound", 1, "", "", 0},
			{create, trunk, "outbound", 1, phone, "", 0},
			{answer, trunk, "outbound", 9, "", "", 0},
			{bridge, phone, "outbound", 9, trunk, "", 1},
		}, 9},
		// The far leg's answer was lost: the earliest answer known is the anchor.
		{"click-to-dial, a replayed bridge without the far leg's answer", "", []step{
			{answer, phone, "outbound", 1, "", "", 0},
			{create, trunk, "outbound", 1, phone, "", 0},
			{bridge, phone, "outbound", 9, trunk, "", 1},
		}, 1},
		{"click-to-dial, the far leg has answered", "", []step{
			{answer, phone, "outbound", 1, "", "", 0},
			{create, trunk, "outbound", 1, phone, "", 0},
			{answer, trunk, "outbound", 9, "", "", 0},
			{bridge, phone, "outbound", 9, trunk, answered, 1},
			{answer, phone, "outbound", 10, "", "", 0},
			{answer, trunk, "outbound", 10, "", "", 0},
		}, 9},
		{"click-to-dial, early media", "", []step{
			{answer, phone, "outbound", 1, "", "", 0},
			{create, trunk, "outbound", 1, phone, "", 0},
			{bridge, phone, "outbound", 2, trunk, early, 0},
			{answer, trunk, "outbound", 9, "", "", 1},
		}, 9},
		{"click-to-dial, early media, answered before the bridge is handled", "", []step{
			{answer, phone, "outbound", 1, "", "", 0},
			{create, trunk, "outbound", 1, phone, "", 0},
			{answer, trunk, "outbound", 9, "", "", 0},
			{bridge, phone, "outbound", 10, trunk, early, 1},
		}, 9},
		{"click-to-dial, early media, never answered", "", []step{
			{answer, phone, "outbound", 1, "", "", 0},
			{create, trunk, "outbound", 1, phone, "", 0},
			{bridge, phone, "outbound", 2, trunk, early, 0},
			{hangup, trunk, "outbound", 20, "", "", 0},
		}, 0},
		{"click-to-dial, early media, answered as the phone leaves", "", []step{
			{answer, phone, "outbound", 1, "", "", 0},
			{create, trunk, "outbound", 1, phone, "", 0},
			{bridge, phone, "outbound", 2, trunk, early, 0},
			{unbridge, phone, "outbound", 8, trunk, "", 0},
			{answer, trunk, "outbound", 9, "", "", 0},
		}, 0},
		{"click-to-dial, the first trunk refused", "", []step{
			{answer, phone, "outbound", 1, "", "", 0},
			{create, refused, "outbound", 1, phone, "", 0},
			{hangup, refused, "outbound", 2, "", "", 0},
			{create, trunk, "outbound", 2, phone, "", 0},
			{answer, trunk, "outbound", 9, "", "", 0},
			{bridge, phone, "outbound", 9, trunk, answered, 1},
		}, 9},
		{"hand-dialled", "", []step{
			{create, trunk, "outbound", 0, phone, "", 0},
			{answer, trunk, "outbound", 9, "", "", 0},
			{answer, phone, "inbound", 9, "", "", 0},
			{bridge, phone, "inbound", 9, trunk, answered, 1},
		}, 9},
		{"hand-dialled, early media", "", []step{
			{create, trunk, "outbound", 0, phone, "", 0},
			{bridge, phone, "inbound", 2, trunk, early, 0},
			{answer, trunk, "outbound", 9, "", "", 1},
			{answer, phone, "inbound", 10, "", "", 0},
		}, 9},
		{"hand-dialled, early media, the phone's answer first", "", []step{
			{create, trunk, "outbound", 0, phone, "", 0},
			{bridge, phone, "inbound", 2, trunk, early, 0},
			{answer, phone, "inbound", 8, "", "", 0},
			{answer, trunk, "outbound", 9, "", "", 1},
		}, 9},
		{"a platform number whose fallback queue's agent answers", "", []step{
			{answer, phone, "inbound", 1, "", "", 0},
			{create, colleague, "outbound", 30, "", "", 0},
			{answer, colleague, "outbound", 40, "", "", 0},
			{bridge, colleague, "outbound", 40, phone, answered, 2},
		}, 1},
		{"a customer's queue call", "INBOUND", []step{
			{answer, phone, "inbound", 1, "", "", 0},
			{create, colleague, "outbound", 30, "", "", 0},
			{answer, colleague, "outbound", 40, "", "", 0},
			{bridge, colleague, "outbound", 40, phone, answered, 1},
		}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			registry := NewRegistry(nullPublisher{})
			t.Cleanup(registry.Shutdown)
			c := NewCoordinator(registry, nil, twoAgents{}, nullPublisher{})
			taps, transcripts := newRecordingTapper(), newRecordingTranscripts()
			audiences := &openedAudiences{recordingAudiences: newRecordingAudiences(), transcripts: transcripts}
			c.AttachTaps(taps)
			c.AttachTranscripts(transcripts)
			c.AttachAudiences(audiences)
			ctx := t.Context()

			minted := uuid.Must(uuid.NewV7())
			call := map[string]string{"variable_aicc_call_id": minted.String(), "Caller-Context": "aicc"}
			outside := merged(call, map[string]string{"Caller-Destination-Number": "13900139000"})
			vars := map[string]map[string]string{
				phone: merged(call, map[string]string{
					"variable_aicc_extension": agentExtension, "variable_aicc_call_type": "OUTBOUND"}),
				trunk: outside, refused: outside,
				colleague: {"variable_dialed_user": otherExtension,
					"variable_cc_member_session_uuid": phone, "Caller-Context": "aicc"},
			}
			if tc.callType != "" {
				vars[phone] = merged(call, map[string]string{"variable_aicc_call_type": tc.callType})
			}
			c.Handle(ctx, raw(create, phone, tc.steps[0].direction, stampedAt(0, vars[phone])))
			wantTaps := 0
			for i, s := range tc.steps {
				extra := map[string]string{}
				if s.other != "" {
					extra["Other-Leg-Unique-ID"] = s.other
				}
				if s.otherAnswered != "" {
					extra["Other-Leg-Channel-Answered-Time"] = s.otherAnswered
				}
				announced := audiences.announced
				c.Handle(ctx, raw(s.event, s.channel, s.direction, stampedAt(s.sec, merged(vars[s.channel], extra))))
				wantTaps += s.taps
				// Handle taps before it returns, so there is nothing to wait for.
				attached, _, _, _ := taps.snapshot()
				if len(attached) != wantTaps {
					t.Fatalf("after step %d (%s on %s) tapped = %v, want %d", i, s.event, s.channel, attached, wantTaps)
				}
				if s.event != bridge {
					continue
				}
				// The bridge does the rest of its work whether or not it taps.
				if audiences.announced == announced {
					t.Errorf("the bridge announced no audience")
				}
				// A bridge that taps nobody is one on early media: the leg keeps
				// its state, and its stretch waits for the trunk's answer.
				wantState, wantAwaited := PartyTalking, ""
				if s.taps == 0 {
					wantState, wantAwaited = PartyDialing, trunk
				}
				if err := registry.Do(minted, func(call *Call) {
					if p := call.PartyByChannel(s.channel); p == nil || p.State != wantState ||
						len(p.Bridges) != 1 || p.Bridges[0].AwaitedChannelID != wantAwaited {
						t.Errorf("the bridge did not reach the leg: %+v", p)
					}
				}); err != nil {
					t.Error(err)
				}
			}
			if len(c.earlyMedia) != 0 {
				t.Errorf("legs still waiting for an answer: %v", c.earlyMedia)
			}
			got, isOpen := transcripts.forCall(minted)
			if tc.wantSec == 0 {
				if isOpen {
					t.Error("a call the customer never answered has a transcript")
				}
				return
			}
			if want := at(tc.wantSec); !isOpen || !got.Equal(want) {
				t.Errorf("anchored at %s (%v), want %s, where the recording starts",
					got.Format(time.TimeOnly), isOpen, want.Format(time.TimeOnly))
			}
			if agents, _ := audiences.forCall(minted); len(agents) == 0 {
				t.Error("the transcript has no audience")
			}
		})
	}
}
