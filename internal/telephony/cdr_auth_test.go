// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"fmt"
	"testing"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

func TestCDRRecordsRefusedTrunkCredentialsOnUnansweredAgentCalls(t *testing.T) {
	// 904 is the switch's common result for repeated 401 and 407 challenges;
	// the hangup event cannot distinguish them. Start at that boundary rather
	// than inventing a SIP status for either challenge sequence.
	cases := []struct {
		name, cause, term, wantCause string
		wantStatus                   int
	}{
		{"refused credentials", "NORMAL_UNSPECIFIED", "904", LineAuthFailedCause, 0},
		{"402", "CALL_REJECTED", "402", "NORMAL_UNSPECIFIED", 402},
		{"403", "CALL_REJECTED", "403", "NORMAL_UNSPECIFIED", 403},
		{"486", "USER_BUSY", "486", "NORMAL_UNSPECIFIED", 486},
		{"603", "CALL_REJECTED", "603", "NORMAL_UNSPECIFIED", 603},
		{"no answer", "NO_ANSWER", "", "NORMAL_UNSPECIFIED", 0},
		{"401 then 403", "CALL_REJECTED", "403", "NORMAL_UNSPECIFIED", 403},
		{"unspecified without 904", "NORMAL_UNSPECIFIED", "", "NORMAL_UNSPECIFIED", 0},
		{"agent cancels ringing", "ORIGINATOR_CANCEL", "", "NORMAL_UNSPECIFIED", 0},
	}
	for _, phone := range []string{"click-to-dial", "keypad without sign-in"} {
		for _, releaseMs := range []int{3900, 4000, 4100} {
			for _, tc := range cases {
				t.Run(fmt.Sprintf("%s/phone releases at %d/%s", phone, releaseMs, tc.name), func(t *testing.T) {
					h := loadEvent(t, "H_channel_hangup_complete.txt")
					h["Hangup-Cause"], h["variable_hangup_cause"], h["variable_sip_term_status"] = tc.cause, tc.cause, tc.term
					ev := normalized(t, h)
					originator := placingPhone(nil, "1008", 500, atMsPtr(releaseMs))
					if phone == "click-to-dial" {
						originator.AgentID = idPtr(uuid.MustParse("00000000-0000-0000-0000-000000001008"))
					}
					originator.ReleaseCause = "NORMAL_UNSPECIFIED"
					snap := Snapshot{
						CallID: uuid.Must(uuid.NewV7()), CallType: events.CallTypeOutbound,
						CreatedAt: at(0), EndedAt: atMsPtr(max(4000, releaseMs)),
						Parties: []PartySnapshot{originator, {
							Role: RoleTarget, ChannelID: "trunk", Number: "18005550100", CreatedAt: at(1),
							ReleasedAt: atPtr(4), ReleaseCause: ev.HangupCause, SIPStatus: ev.SIPStatus,
						}},
					}
					check := func(snap Snapshot, wantCause string, wantStatus int) {
						t.Helper()
						cdr := newAssembler(t, &memoryLedger{}, nil).assemble(t.Context(), snap)
						if cdr.HangupCause != wantCause {
							t.Errorf("hangupCause = %s, want %s", cdr.HangupCause, wantCause)
						}
						status, present := cdr.Tech[store.CDRTechSIPStatus]
						if wantStatus == 0 {
							if present {
								t.Errorf("sipStatus = %v, want absent", status)
							}
						} else if status != wantStatus {
							t.Errorf("sipStatus = %v, want %d", status, wantStatus)
						}
					}
					check(snap, tc.wantCause, tc.wantStatus)
					if tc.term != "904" {
						return
					}

					// An answered leg without a bridge is still an answer. Also exercise
					// a real conversation, then a failed onward transfer after hand-over.
					snap.Parties[1].AnsweredAt = atPtr(2)
					check(snap, "NORMAL_UNSPECIFIED", 0)
					snap.Parties[0].Bridges = []BridgeSpan{{OtherChannelID: "trunk", StartedAt: at(2), EndedAt: at(3)}}
					snap.Parties[1].Bridges = []BridgeSpan{{OtherChannelID: originator.ChannelID, StartedAt: at(2), EndedAt: at(3)}}
					snap.Parties[1].ReleaseCause = "NORMAL_CLEARING"
					snap.Parties[1].ReleasedAt = atPtr(10)
					snap.EndedAt = atPtr(10)
					check(snap, "NORMAL_UNSPECIFIED", 0)
					snap.Parties = append(snap.Parties, PartySnapshot{
						Role: RoleTarget, ChannelID: "onward", CreatedAt: at(5),
						ReleasedAt: atPtr(6), ReleaseCause: LineAuthFailedCause,
					})
					check(snap, "NORMAL_CLEARING", 0)

					// AI outbound (including campaign attempts) already takes the cause
					// from its carrier-facing originator. Keep that path unchanged.
					snap.Parties = []PartySnapshot{{
						Role: RoleOriginator, ChannelID: "customer", Number: "18005550100",
						CreatedAt: at(0), ReleasedAt: atPtr(4), ReleaseCause: ev.HangupCause,
					}}
					snap.EndedAt = atPtr(4)
					check(snap, LineAuthFailedCause, 0)
				})
			}
		}
	}

	// A dialplan can fail over between gateways without either leg ringing.
	// A refused first trunk must not hide the outcome of the next attempt.
	for _, tc := range []struct {
		name, firstCause, secondCause, phoneCause, wantCause, wantStatus string
	}{
		{"refused then busy", LineAuthFailedCause, "USER_BUSY", "USER_BUSY", "USER_BUSY", store.CDRStatusBusy},
		{"refused then temporary failure", LineAuthFailedCause, "NORMAL_TEMPORARY_FAILURE", "NORMAL_TEMPORARY_FAILURE", "NORMAL_TEMPORARY_FAILURE", store.CDRStatusNoAnswer},
		{"busy then refused", "USER_BUSY", LineAuthFailedCause, "NORMAL_UNSPECIFIED", "NORMAL_UNSPECIFIED", store.CDRStatusBusy},
		{"both trunks refused", LineAuthFailedCause, LineAuthFailedCause, "NORMAL_UNSPECIFIED", LineAuthFailedCause, store.CDRStatusNoAnswer},
		{"no dialled leg", "", "", "NORMAL_UNSPECIFIED", "NORMAL_UNSPECIFIED", store.CDRStatusNoAnswer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			phone := placingPhone(nil, "1008", 500, atPtr(4))
			phone.ReleaseCause = tc.phoneCause
			snap := Snapshot{
				CallID: uuid.Must(uuid.NewV7()), CallType: events.CallTypeOutbound,
				CreatedAt: at(0), EndedAt: atPtr(4), Parties: []PartySnapshot{phone},
			}
			if tc.firstCause != "" {
				for i, cause := range []string{tc.firstCause, tc.secondCause} {
					status := 0
					switch cause {
					case "USER_BUSY":
						status = 486
					case "NORMAL_TEMPORARY_FAILURE":
						status = 503
					}
					snap.Parties = append(snap.Parties, PartySnapshot{
						Role: RoleTarget, ChannelID: fmt.Sprintf("trunk-%d", i), Number: "18005550100",
						CreatedAt: at(1 + i), ReleasedAt: atPtr(2 + i), ReleaseCause: cause, SIPStatus: status,
					})
				}
			}
			cdr := newAssembler(t, &memoryLedger{}, nil).assemble(t.Context(), snap)
			if cdr.HangupCause != tc.wantCause || cdr.Status != tc.wantStatus {
				t.Errorf("hangupCause = %s, status = %s; want %s, %s", cdr.HangupCause, cdr.Status, tc.wantCause, tc.wantStatus)
			}
		})
	}
}
