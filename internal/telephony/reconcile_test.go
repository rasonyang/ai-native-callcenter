// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/esl"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
)

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestTheListingIsReadWhateverShapeTheSwitchGivesIt(t *testing.T) {
	t.Parallel()
	a, b := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	cases := map[string]struct {
		payload string
		want    int
	}{
		"empty":               {`{"row_count":0}`, 0},
		"two rows":            {`{"row_count":2,"rows":[{"uuid":"` + a.String() + `","callstate":"RINGING"},{"uuid":"` + b.String() + `","callstate":"ACTIVE","created_epoch":"1760000000"}]}`, 2},
		"numeric epoch":       {`{"rows":[{"uuid":"` + a.String() + `","callstate":"active","created_epoch":1760000000}]}`, 1},
		"not json":            {`+OK nothing`, 0},
		"cut in the 2nd row":  {`{"row_count":2,"rows":[{"uuid":"` + a.String() + `","callstate":"RINGING"},{"uuid":"` + b.String() + `","cal`, 1},
		"cut before any rows": {`{"row_count":2,"ro`, 0},
		"unknown extra key":   {`{"extra":{"a":1},"rows":[{"uuid":"` + a.String() + `","callstate":"HELD"}]}`, 1},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rows, _, _ := parseChannelList(tc.payload, quietLog())
			if got := len(rows); got != tc.want {
				t.Errorf("rows = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestADumpOfAVanishedChannelIsErrChannelGone(t *testing.T) {
	t.Parallel()
	a := NewAdapter(&fakeCommander{up: true, reply: "-ERR No such channel!\n"}, "aicc.test")
	if _, err := a.DumpChannel("x"); !errors.Is(err, ErrChannelGone) {
		t.Errorf("err = %v, want ErrChannelGone", err)
	}
	a = NewAdapter(&fakeCommander{up: true, reply: "-ERR something else"}, "aicc.test")
	if _, err := a.DumpChannel("x"); err == nil || errors.Is(err, ErrChannelGone) {
		t.Errorf("err = %v, want a plain failure", err)
	}
}

func TestTheListingFailingOutrightIsAnError(t *testing.T) {
	t.Parallel()
	reg := NewRegistry(nullPublisher{})
	t.Cleanup(reg.Shutdown)
	c := NewCoordinator(reg, NewAdapter(&fakeCommander{up: true, reply: "-ERR no\n"}, "d"), noAgents{}, nullPublisher{})
	if _, err := c.AdoptLiveChannels(t.Context()); err == nil {
		t.Error("an unreadable switch reported success, which would open the gate")
	}
}

// An originated leg is listed in callstate DOWN until the far end first sends
// progress. A leg of ours in that state must be read like any other, or a
// reconnect or restart in the first second of a dial forgets it.
func TestAYoungLegListedAsDownIsStillRead(t *testing.T) {
	t.Parallel()
	id, callID := uuid.Must(uuid.NewV7()).String(), uuid.Must(uuid.NewV7())
	dump := `{"Unique-ID":"` + id + `","Call-Direction":"outbound","Answer-State":"ringing",` +
		`"variable_aicc_call_id":"` + callID.String() + `","variable_aicc_placed_by":"DIAL_AI"}`
	cmd := &fakeCommander{up: true, replyFor: func(c string) (string, error) {
		switch {
		case c == "show channels as json":
			return `{"row_count":1,"rows":[{"uuid":"` + id + `","callstate":"DOWN","created_epoch":"1760000000"}]}`, nil
		case strings.HasPrefix(c, "uuid_dump "):
			return dump, nil
		}
		return "", nil
	}}
	reg := NewRegistry(nullPublisher{})
	t.Cleanup(reg.Shutdown)
	c := NewCoordinator(reg, NewAdapter(cmd, "aicc.test"), noAgents{}, nullPublisher{})

	live, err := c.AdoptLiveChannels(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(live) != 1 || live[0].CallID != callID || live[0].PlacedBy != PlacedByDialAI {
		t.Fatalf("live = %+v, want the DOWN leg read and reported", live)
	}
}

// adoptDumps runs one adoption pass over the channels the switch holds, with
// every row in the given application state and every dump returned by id.
func adoptDumps(t *testing.T, application string, dumps ...map[string]string) (*Registry, []LiveChannel) {
	t.Helper()
	return adoptDumpsWith(t, noAgents{}, application, dumps...)
}

func adoptDumpsWith(t *testing.T, agents AgentLookup, application string, dumps ...map[string]string) (*Registry, []LiveChannel) {
	t.Helper()
	registry, _, live := adoptDumpsWithCoordinator(t, agents, application, dumps...)
	return registry, live
}

func adoptDumpsWithCoordinator(t *testing.T, agents AgentLookup, application string, dumps ...map[string]string) (*Registry, *Coordinator, []LiveChannel) {
	t.Helper()
	var rows []string
	byID := make(map[string]string, len(dumps))
	for _, d := range dumps {
		id := d["Unique-ID"]
		rows = append(rows, `{"uuid":"`+id+`","callstate":"ACTIVE","application":"`+application+`","created_epoch":"1760000000"}`)
		byID[id] = jsonOf(t, d)
	}
	listing := fmt.Sprintf(`{"row_count":%d,"rows":[%s]}`, len(rows), strings.Join(rows, ","))
	cmd := &fakeCommander{up: true, replyFor: func(cmd string) (string, error) {
		switch {
		case cmd == "show channels as json":
			return listing, nil
		case strings.HasPrefix(cmd, "uuid_dump "):
			if payload, ok := byID[strings.Fields(cmd)[1]]; ok {
				return payload, nil
			}
			return "-ERR No such channel!", nil
		}
		return "", nil
	}}
	registry := NewRegistry(nullPublisher{})
	t.Cleanup(registry.Shutdown)
	c := NewCoordinator(registry, NewAdapter(cmd, "aicc.test"), agents, nullPublisher{})
	live, err := c.AdoptLiveChannels(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return registry, c, live
}

// The switch writes dialed_user on the calling leg too once it bridges to
// user/<extension>, so a dump taken after the bridge has it on both legs. Only
// the leg raised towards that extension is at it, whichever way the calling leg
// came to be (#1202).
func TestAnAdoptedCallingLegIsNotTakenForTheAgentItDialled(t *testing.T) {
	t.Parallel()
	const customerNumber = "13900139000"
	for _, tc := range []struct {
		name            string
		caller          map[string]string
		callerAgent     *uuid.UUID
		callerExtension string
		wantType        events.CallType
		wantNumber      string
		wantFrom        string
		wantTo          string
		hangupDID       string
	}{
		{"an outside caller sent to an extension", map[string]string{
			"Call-Direction": "inbound", "Caller-ANI": "13800138000",
		}, nil, "", events.CallTypeInbound, "13800138000", "", "", ""},
		{"an internal call", map[string]string{
			"Call-Direction": "inbound", "Caller-ANI": otherExtension,
			"variable_aicc_extension": otherExtension,
		}, &otherAgentID, otherExtension, events.CallTypeInternal, otherExtension, "", "", ""},
		{"an internal call placed with click-to-dial", map[string]string{
			"Call-Direction": "outbound", "Caller-ANI": agentExtension,
			"variable_aicc_extension": otherExtension, "variable_aicc_placed_by": PlacedByDial,
		}, &otherAgentID, otherExtension, events.CallTypeInternal, otherExtension, "", "", ""},
		{"a customer we dialled from a phone, transferred to an extension", map[string]string{
			"Call-Direction": "outbound", "Caller-ANI": "1010",
			"variable_aicc_destination": customerNumber, "variable_aicc_placing_extension": "1010",
		}, nil, "", events.CallTypeOutbound, customerNumber, "1010", customerNumber, ""},
		{"a click-to-dial customer, transferred to an extension", map[string]string{
			"Call-Direction": "outbound", "Caller-ANI": customerNumber,
			"variable_aicc_destination": customerNumber, "variable_aicc_placing_extension": "1010",
		}, nil, "", events.CallTypeOutbound, customerNumber, "1010", customerNumber, ""},
		{"an AI outbound customer transferred to an extension", map[string]string{
			"Call-Direction": "outbound", "Caller-ANI": "95099",
			"variable_aicc_placed_by": PlacedByDialAI, "variable_aicc_placed_to": customerNumber,
			"variable_aicc_did": "95099",
		}, nil, "", events.CallTypeOutbound, customerNumber, "95099", customerNumber, "95099"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, calleeFirst := range []bool{false, true} {
				name := "caller listed first"
				if calleeFirst {
					name = "callee listed first"
				}
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					callID := uuid.Must(uuid.NewV7())
					callerID, agentID := uuid.NewString(), uuid.NewString()
					caller := map[string]string{
						"Unique-ID": callerID, "Other-Leg-Unique-ID": agentID,
						"Caller-Channel-Bridged-Time": "1760000005000000",
						"Caller-Context":              "aicc", "Caller-Destination-Number": agentExtension, "Answer-State": "answered",
						"variable_aicc_call_id": callID.String(), "variable_dialed_user": agentExtension,
						"variable_aicc_parent_channel": callerID, // exported, so on both legs
						// aicc_internal exports INTERNAL on the calling leg too,
						// overwriting the type the call had (#1217).
						"variable_aicc_call_type": string(events.CallTypeInternal),
					}
					maps.Copy(caller, tc.caller)
					agent := map[string]string{
						"Unique-ID": agentID, "Other-Leg-Unique-ID": callerID, "Call-Direction": "outbound",
						"Caller-Channel-Bridged-Time": "1760000005000000",
						"Caller-Context":              "aicc", "Caller-Destination-Number": agentExtension, "Answer-State": "answered",
						"variable_aicc_call_id":        callID.String(),
						"variable_dialed_user":         agentExtension,
						"variable_aicc_parent_channel": callerID,
						"variable_aicc_call_type":      string(events.CallTypeInternal),
					}
					dumps := []map[string]string{caller, agent}
					if calleeFirst {
						dumps = []map[string]string{agent, caller}
					}
					registry, coordinator, _ := adoptDumpsWithCoordinator(t, &presenceCalls{}, "bridge", dumps...)
					if tc.hangupDID != "" {
						coordinator.Handle(t.Context(), raw("CHANNEL_HANGUP_COMPLETE", callerID, "outbound", map[string]string{
							"variable_aicc_did": tc.hangupDID, "variable_billsec": "4", "Caller-Context": "aicc",
							"variable_aicc_placed_by": PlacedByDialAI,
						}))
					}
					snap, err := registry.Snapshot(callID)
					if err != nil {
						t.Fatalf("snapshot: %v", err)
					}
					if snap.CallType != tc.wantType {
						t.Errorf("adopted call type = %q, want %q", snap.CallType, tc.wantType)
					}
					if got := originatorOf(t, snap).Number; got != tc.wantNumber {
						t.Errorf("originator number = %q, want %q", got, tc.wantNumber)
					}
					want := map[string]*uuid.UUID{callerID: tc.callerAgent, agentID: &testAgentID}
					wantExtension := map[string]string{callerID: tc.callerExtension, agentID: agentExtension}
					for _, p := range snap.Parties {
						w, ok := want[p.ChannelID]
						if !ok {
							continue
						}
						delete(want, p.ChannelID)
						if (p.AgentID == nil) != (w == nil) || (w != nil && *p.AgentID != *w) {
							t.Errorf("leg %s has agent %v, want %v", p.ChannelID, p.AgentID, w)
						}
						if p.ExtensionNumber != wantExtension[p.ChannelID] {
							t.Errorf("leg %s is at extension %q, want %q", p.ChannelID, p.ExtensionNumber, wantExtension[p.ChannelID])
						}
					}
					if len(want) != 0 {
						t.Errorf("legs not adopted: %v (parties %+v)", want, snap.Parties)
					}
					if tc.wantFrom != "" || tc.wantTo != "" {
						cdr := newAssembler(t, &memoryLedger{}, staticQueues{}).assemble(t.Context(), snap)
						if cdr.FromNumber != tc.wantFrom || cdr.ToNumber != tc.wantTo {
							t.Errorf("assembled record = %q -> %q, want %q -> %q",
								cdr.FromNumber, cdr.ToNumber, tc.wantFrom, tc.wantTo)
						}
					}
				})
			}
		})
	}
}

// A leg raised towards one of our phones carries no aicc_extension. Once it is
// transferred on to another extension it is the calling leg, outbound, with
// its own id in aicc_parent_channel and INTERNAL exported by aicc_internal;
// without the type aicc_internal preserved it reads as a dialled customer
// (#1217).
func TestAnAdoptedTransferredInternalLegKeepsItsPreservedType(t *testing.T) {
	t.Parallel()
	for _, preserved := range []events.CallType{events.CallTypeInternal, events.CallTypeOutbound, events.CallTypeInbound} {
		preserved := preserved
		t.Run(string(preserved), func(t *testing.T) {
			t.Parallel()
			callID := uuid.Must(uuid.NewV7())
			callerID, calleeID := uuid.NewString(), uuid.NewString()
			callerDirection := "outbound"
			if preserved == events.CallTypeInbound {
				callerDirection = "inbound"
			}
			caller := map[string]string{
				"Unique-ID": callerID, "Other-Leg-Unique-ID": calleeID,
				"Call-Direction": callerDirection, "Caller-Context": "aicc", "Answer-State": "answered",
				"Caller-ANI": "1001", "Caller-Destination-Number": "1003",
				"variable_aicc_call_id":          callID.String(),
				"variable_dialed_user":           "1003",
				"variable_aicc_parent_channel":   callerID,
				"variable_aicc_call_type":        string(events.CallTypeInternal),
				"variable_aicc_call_type_before": string(preserved),
			}
			callee := map[string]string{
				"Unique-ID": calleeID, "Other-Leg-Unique-ID": callerID,
				"Call-Direction": "outbound", "Caller-Context": "aicc", "Answer-State": "answered",
				"Caller-ANI": "1001", "Caller-Destination-Number": "1003",
				"variable_aicc_call_id":          callID.String(),
				"variable_dialed_user":           "1003",
				"variable_aicc_parent_channel":   callerID,
				"variable_aicc_call_type":        string(events.CallTypeInternal),
				"variable_aicc_call_type_before": string(preserved),
			}
			for _, calleeFirst := range []bool{false, true} {
				dumps := []map[string]string{caller, callee}
				if calleeFirst {
					dumps = []map[string]string{callee, caller}
				}
				registry, _ := adoptDumpsWith(t, noAgents{}, "bridge", dumps...)
				snap, err := registry.Snapshot(callID)
				if err != nil {
					t.Fatalf("snapshot: %v", err)
				}
				if snap.CallType != preserved {
					t.Errorf("calleeFirst=%v: adopted call type = %q, want preserved %q",
						calleeFirst, snap.CallType, preserved)
				}
				if got := originatorOf(t, snap).ChannelID; got != callerID {
					t.Errorf("calleeFirst=%v: originator = %s, want the calling leg %s",
						calleeFirst, got, callerID)
				}
			}
		})
	}
	t.Run("without a preserved type", func(t *testing.T) {
		t.Parallel()
		callID := uuid.Must(uuid.NewV7())
		callerID, calleeID := uuid.NewString(), uuid.NewString()
		caller := map[string]string{
			"Unique-ID": callerID, "Other-Leg-Unique-ID": calleeID,
			"Call-Direction": "outbound", "Caller-Context": "aicc", "Answer-State": "answered",
			"Caller-ANI": "1001", "Caller-Destination-Number": "1003",
			"variable_aicc_call_id":        callID.String(),
			"variable_dialed_user":         "1003",
			"variable_aicc_parent_channel": callerID,
			"variable_aicc_call_type":      string(events.CallTypeInternal),
		}
		callee := map[string]string{
			"Unique-ID": calleeID, "Other-Leg-Unique-ID": callerID,
			"Call-Direction": "outbound", "Caller-Context": "aicc", "Answer-State": "answered",
			"Caller-ANI": "1001", "Caller-Destination-Number": "1003",
			"variable_aicc_call_id":        callID.String(),
			"variable_dialed_user":         "1003",
			"variable_aicc_parent_channel": callerID,
			"variable_aicc_call_type":      string(events.CallTypeInternal),
		}
		for _, calleeFirst := range []bool{false, true} {
			dumps := []map[string]string{caller, callee}
			if calleeFirst {
				dumps = []map[string]string{callee, caller}
			}
			registry, _ := adoptDumpsWith(t, noAgents{}, "bridge", dumps...)
			snap, err := registry.Snapshot(callID)
			if err != nil {
				t.Fatalf("snapshot: %v", err)
			}
			if snap.CallType != events.CallTypeInternal {
				t.Errorf("calleeFirst=%v: adopted call type = %q, want INTERNAL",
					calleeFirst, snap.CallType)
			}
		}
	})
}

func originatorOf(t *testing.T, snap Snapshot) *PartySnapshot {
	t.Helper()
	for i := range snap.Parties {
		if snap.Parties[i].Role == RoleOriginator {
			return &snap.Parties[i]
		}
	}
	t.Fatalf("snapshot has no originator: %+v", snap.Parties)
	return nil
}

// An AI outbound leg that has been transferred to a queue still says what
// placed it and what it dialled, but its current destination is the queue
// extension. Replaying it after a restart must produce the call the live path
// recorded: OUTBOUND, with the dialled number as the customer party's number.
func TestAnAdoptedAILegAfterTransferKeepsItsTypeAndCustomerNumber(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		withAgent bool
	}{
		{"bridged to an agent", true},
		{"waiting in the queue", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			callID := uuid.Must(uuid.NewV7())
			custID := uuid.Must(uuid.NewV7()).String()
			cust := map[string]string{
				"Unique-ID":                 custID,
				"Call-Direction":            "outbound",
				"Caller-Context":            "aicc",
				"Caller-ANI":                "95099",
				"Caller-Caller-ID-Number":   "13800000014",
				"Caller-Destination-Number": "7000",
				"Answer-State":              "answered",
				"variable_aicc_call_id":     callID.String(),
				"variable_aicc_did":         "95099",
				"variable_aicc_language":    "en",
				"variable_aicc_placed_by":   PlacedByDialAI,
				"variable_aicc_placed_to":   "13800000014",
			}
			dumps := []map[string]string{cust}
			application := "callcenter"
			if tc.withAgent {
				application = "bridge"
				agentID := uuid.Must(uuid.NewV7()).String()
				cust["Other-Leg-Unique-ID"] = agentID
				dumps = append(dumps, map[string]string{
					"Unique-ID":                 agentID,
					"Call-Direction":            "outbound",
					"Caller-Context":            "aicc",
					"Caller-ANI":                "13800000014",
					"Caller-Destination-Number": "1007",
					"Answer-State":              "answered",
					"Other-Leg-Unique-ID":       custID,
					"variable_aicc_call_id":     callID.String(),
					"variable_dialed_user":      "1007",
				})
			}

			registry, live := adoptDumps(t, application, dumps...)
			if len(live) != len(dumps) {
				t.Fatalf("adopted %d channels, want %d", len(live), len(dumps))
			}
			snap, err := registry.Snapshot(callID)
			if err != nil {
				t.Fatalf("snapshot: %v", err)
			}
			if snap.CallType != events.CallTypeOutbound {
				t.Errorf("callType = %q, want OUTBOUND", snap.CallType)
			}
			if got := originatorOf(t, snap).Number; got != "13800000014" {
				t.Errorf("customer party number = %q, want the dialled number 13800000014", got)
			}
		})
	}
}

// The adoption override is scoped to an AI outbound leg: the same leg before
// its transfer and an agent's click-to-dial are adopted unchanged.
func TestAdoptionLeavesOtherLegsAsTheyWere(t *testing.T) {
	t.Parallel()
	t.Run("an AI leg before its transfer", func(t *testing.T) {
		t.Parallel()
		callID := uuid.Must(uuid.NewV7())
		registry, _ := adoptDumps(t, "bridge", map[string]string{
			"Unique-ID":                 uuid.Must(uuid.NewV7()).String(),
			"Call-Direction":            "outbound",
			"Caller-Context":            "default",
			"Caller-ANI":                "95099",
			"Caller-Caller-ID-Number":   "95099",
			"Caller-Destination-Number": "13800000014",
			"Answer-State":              "answered",
			"variable_aicc_call_id":     callID.String(),
			"variable_aicc_did":         "95099",
			"variable_aicc_language":    "en",
			"variable_aicc_placed_by":   PlacedByDialAI,
			"variable_aicc_placed_to":   "13800000014",
		})
		snap, err := registry.Snapshot(callID)
		if err != nil {
			t.Fatalf("snapshot: %v", err)
		}
		if snap.CallType != events.CallTypeOutbound {
			t.Errorf("callType = %q, want OUTBOUND", snap.CallType)
		}
		if got := originatorOf(t, snap).Number; got != "13800000014" {
			t.Errorf("customer party number = %q, want 13800000014", got)
		}
	})

	t.Run("an agent's click-to-dial", func(t *testing.T) {
		t.Parallel()
		callID := uuid.Must(uuid.NewV7())
		registry, _ := adoptDumps(t, "bridge", map[string]string{
			"Unique-ID":                 uuid.Must(uuid.NewV7()).String(),
			"Call-Direction":            "outbound",
			"Caller-Context":            "aicc",
			"Caller-ANI":                "13800000014",
			"Caller-Destination-Number": "6p2g7hjk",
			"Answer-State":              "answered",
			"variable_dialed_user":      "1007",
			"variable_aicc_extension":   "1007",
			"variable_aicc_call_id":     callID.String(),
			"variable_aicc_call_type":   string(events.CallTypeInternal),
			"variable_aicc_placed_by":   PlacedByDial,
		})
		snap, err := registry.Snapshot(callID)
		if err != nil {
			t.Fatalf("snapshot: %v", err)
		}
		if snap.CallType != events.CallTypeInternal {
			t.Errorf("callType = %q, want INTERNAL as stamped by click-to-dial", snap.CallType)
		}
		if got := originatorOf(t, snap).Number; got != "1007" {
			t.Errorf("agent party number = %q, want 1007", got)
		}
	})
}

// The number adoption records must be the number a live call records. A live
// AI outbound create carries the dialled number as its destination; after the
// transfer the dump has the queue extension there instead.
func TestAnAdoptedAILegRecordsTheSameNumberAsALiveCall(t *testing.T) {
	t.Parallel()
	callID := uuid.Must(uuid.NewV7())
	const dialled = "13800000014"

	liveRegistry := NewRegistry(nullPublisher{})
	t.Cleanup(liveRegistry.Shutdown)
	live := NewCoordinator(liveRegistry, nil, noAgents{}, nullPublisher{})
	live.Handle(t.Context(), raw("CHANNEL_CREATE", "live-ai-leg", "outbound", map[string]string{
		"Caller-ANI":                "95099",
		"Caller-Caller-ID-Number":   "95099",
		"Caller-Destination-Number": dialled,
		"Caller-Context":            "default",
		"variable_aicc_call_id":     callID.String(),
		"variable_aicc_did":         "95099",
		"variable_aicc_language":    "en",
		"variable_aicc_placed_by":   PlacedByDialAI,
		"variable_aicc_placed_to":   dialled,
	}))

	adoptedRegistry, _ := adoptDumps(t, "bridge", map[string]string{
		"Unique-ID":                 uuid.Must(uuid.NewV7()).String(),
		"Call-Direction":            "outbound",
		"Caller-Context":            "aicc",
		"Caller-ANI":                "95099",
		"Caller-Destination-Number": "7000",
		"Answer-State":              "answered",
		"variable_aicc_call_id":     callID.String(),
		"variable_aicc_did":         "95099",
		"variable_aicc_language":    "en",
		"variable_aicc_placed_by":   PlacedByDialAI,
		"variable_aicc_placed_to":   dialled,
	})

	liveSnap, err := liveRegistry.Snapshot(callID)
	if err != nil {
		t.Fatalf("live snapshot: %v", err)
	}
	adoptedSnap, err := adoptedRegistry.Snapshot(callID)
	if err != nil {
		t.Fatalf("adopted snapshot: %v", err)
	}
	liveNumber := originatorOf(t, liveSnap).Number
	adoptedNumber := originatorOf(t, adoptedSnap).Number
	if liveNumber != dialled {
		t.Fatalf("the live call recorded %q, want %q", liveNumber, dialled)
	}
	if adoptedNumber != liveNumber {
		t.Errorf("adopted number = %q, live recorded %q", adoptedNumber, liveNumber)
	}
	if adoptedSnap.CallType != liveSnap.CallType {
		t.Errorf("adopted callType = %q, live recorded %q", adoptedSnap.CallType, liveSnap.CallType)
	}
}

func TestAdoptLiveChannelsReportsBotSessionStartedMarker(t *testing.T) {
	t.Parallel()
	startedID := uuid.Must(uuid.NewV7()).String()
	unstartedID := uuid.Must(uuid.NewV7()).String()
	_, live := adoptDumps(t, "bridge",
		map[string]string{
			"Unique-ID":                 startedID,
			"Call-Direction":            "inbound",
			"Answer-State":              "answered",
			"variable_aicc_call_id":     uuid.Must(uuid.NewV7()).String(),
			"variable_aicc_bot_started": "true",
		},
		map[string]string{
			"Unique-ID":             unstartedID,
			"Call-Direction":        "inbound",
			"Answer-State":          "answered",
			"variable_aicc_call_id": uuid.Must(uuid.NewV7()).String(),
		},
	)
	got := map[string]bool{}
	for _, ch := range live {
		got[ch.ChannelID] = ch.IsBotSessionStarted
	}
	if !got[startedID] {
		t.Errorf("started channel IsBotSessionStarted = false, want true")
	}
	if got[unstartedID] {
		t.Errorf("unstarted channel IsBotSessionStarted = true, want false")
	}
}

func TestAdapterAreBridged(t *testing.T) {
	t.Parallel()
	cust, bot, agent := uuid.Must(uuid.NewV7()).String(), uuid.Must(uuid.NewV7()).String(), uuid.Must(uuid.NewV7()).String()

	mk := func(dumps map[string]map[string]string, errs map[string]error) *Adapter {
		return NewAdapter(&fakeCommander{up: true, replyFor: func(cmd string) (string, error) {
			id := strings.Fields(cmd)[1]
			if err := errs[id]; err != nil {
				return "", err
			}
			if d, ok := dumps[id]; ok {
				return jsonOf(t, d), nil
			}
			return "-ERR No such channel!\n", nil
		}}, "aicc.test")
	}

	t.Run("mutually bridged", func(t *testing.T) {
		t.Parallel()
		a := mk(map[string]map[string]string{
			cust: {"Unique-ID": cust, "Other-Leg-Unique-ID": bot},
			bot:  {"Unique-ID": bot, "Other-Leg-Unique-ID": cust},
		}, nil)
		ok, err := a.AreBridged(cust, bot)
		if err != nil || !ok {
			t.Fatalf("AreBridged = (%v, %v), want (true, nil)", ok, err)
		}
	})

	t.Run("caller moved to another leg while bot leg still up", func(t *testing.T) {
		t.Parallel()
		a := mk(map[string]map[string]string{
			cust: {"Unique-ID": cust, "Other-Leg-Unique-ID": agent},
			bot:  {"Unique-ID": bot, "Other-Leg-Unique-ID": cust},
		}, nil)
		ok, err := a.AreBridged(cust, bot)
		if err != nil || ok {
			t.Fatalf("AreBridged = (%v, %v), want (false, nil)", ok, err)
		}
	})

	t.Run("stale peer pointer with bot leg gone", func(t *testing.T) {
		t.Parallel()
		a := mk(map[string]map[string]string{
			cust: {"Unique-ID": cust, "Other-Leg-Unique-ID": bot},
		}, nil)
		ok, err := a.AreBridged(cust, bot)
		if err != nil || ok {
			t.Fatalf("AreBridged = (%v, %v), want (false, nil)", ok, err)
		}
	})

	t.Run("caller gone", func(t *testing.T) {
		t.Parallel()
		a := mk(map[string]map[string]string{
			bot: {"Unique-ID": bot, "Other-Leg-Unique-ID": cust},
		}, nil)
		ok, err := a.AreBridged(cust, bot)
		if err != nil || ok {
			t.Fatalf("AreBridged = (%v, %v), want (false, nil)", ok, err)
		}
	})

	t.Run("dump timeout returns error", func(t *testing.T) {
		t.Parallel()
		a := mk(map[string]map[string]string{
			cust: {"Unique-ID": cust, "Other-Leg-Unique-ID": bot},
		}, map[string]error{bot: esl.ErrTimeout})
		ok, err := a.AreBridged(cust, bot)
		if !errors.Is(err, esl.ErrTimeout) || ok {
			t.Fatalf("AreBridged = (%v, %v), want (false, ErrTimeout)", ok, err)
		}
	})
}

// A listed channel whose dump cannot be had or used is up and unread, which the
// caller has to know; one that is gone, or was hanging up, is not.
func TestAdoptLiveChannelsReportsTheChannelsItCouldNotRead(t *testing.T) {
	t.Parallel()
	replies := []struct {
		name, state, dump string
		err               error
		isUnread          bool
	}{
		{name: "timed out", dump: "", err: esl.ErrTimeout, isUnread: true},
		{name: "link down", dump: "", err: esl.ErrDown, isUnread: true},
		{name: "refused", dump: "-ERR no reply\n", isUnread: true},
		{name: "not JSON", dump: "garbage", isUnread: true},
		{name: "another channel's", dump: `{"Unique-ID":"` + uuid.Must(uuid.NewV7()).String() + `"}`, isUnread: true},
		{name: "gone", dump: "-ERR No such channel!\n"},
		{name: "hanging up", state: "HANGUP", err: esl.ErrTimeout},
		{name: "somebody else's", dump: `{"Call-Direction":"inbound"}`},
	}
	var rows []string
	ids, byID := make([]string, len(replies)), map[string]int{}
	for i, r := range replies {
		ids[i] = uuid.Must(uuid.NewV7()).String()
		byID[ids[i]] = i
		state := r.state
		if state == "" {
			state = "ACTIVE"
		}
		rows = append(rows, `{"uuid":"`+ids[i]+`","callstate":"`+state+`"}`)
	}
	cmd := &fakeCommander{up: true, replyFor: func(c string) (string, error) {
		if c == "show channels as json" {
			return `{"rows":[` + strings.Join(rows, ",") + `]}`, nil
		}
		r := replies[byID[strings.Fields(c)[1]]]
		return r.dump, r.err
	}}
	reg := NewRegistry(nullPublisher{})
	t.Cleanup(reg.Shutdown)
	live, err := NewCoordinator(reg, NewAdapter(cmd, "aicc.test"), noAgents{}, nullPublisher{}).AdoptLiveChannels(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, ch := range live {
		got[ch.ChannelID] = ch.IsUnread
	}
	for i, r := range replies {
		if got[ids[i]] != r.isUnread {
			t.Errorf("%s: reported unread = %v, want %v", r.name, got[ids[i]], r.isUnread)
		}
	}
}

// With the customer's leg unread, the bot's leg is not adopted: alone it would
// decide the call's type and numbers. An agent's leg is, or the agent would not
// be on a call.
func TestOnlyABotLegWaitsForItsUnreadPeer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		vars map[string]string
		want bool
	}{
		{"bot", map[string]string{"variable_aicc_did": "95099", "Caller-Destination-Number": "95099"}, false},
		{"agent", map[string]string{"variable_aicc_extension": "1007", "Caller-Destination-Number": "1007"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cust, leg := uuid.Must(uuid.NewV7()).String(), uuid.Must(uuid.NewV7()).String()
			dump := map[string]string{
				"Unique-ID": leg, "Call-Direction": "outbound", "Answer-State": "answered",
				"Other-Leg-Unique-ID": cust, "variable_aicc_call_id": uuid.Must(uuid.NewV7()).String(),
			}
			maps.Copy(dump, tc.vars)
			cmd := &fakeCommander{up: true, replyFor: func(c string) (string, error) {
				switch c {
				case "show channels as json":
					return `{"rows":[{"uuid":"` + leg + `","callstate":"ACTIVE"},{"uuid":"` + cust + `","callstate":"ACTIVE"}]}`, nil
				case "uuid_dump " + leg + " json":
					return jsonOf(t, dump), nil
				}
				return "", esl.ErrTimeout
			}}
			reg := NewRegistry(nullPublisher{})
			t.Cleanup(reg.Shutdown)
			if _, err := NewCoordinator(reg, NewAdapter(cmd, "aicc.test"), noAgents{}, nullPublisher{}).AdoptLiveChannels(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := reg.Owns(leg); got != tc.want {
				t.Errorf("adopted = %v, want %v", got, tc.want)
			}
		})
	}
}

// A bot leg that came up while the link was down joins the call that is on the
// books already, although its customer's leg cannot be read this time.
func TestABotLegJoinsACallThatIsOpenThoughItsPeerIsUnread(t *testing.T) {
	t.Parallel()
	c, sw := queueCallFixture(t)
	c.Handle(t.Context(), raw("CHANNEL_CREATE", memberA, "inbound",
		map[string]string{"variable_aicc_call_id": callOf(memberA).String()}))
	sw.channels = map[string]map[string]string{
		memberA: {"Unique-ID": memberA},
		legA: {"Unique-ID": legA, "Call-Direction": "outbound", "Answer-State": "answered",
			"Other-Leg-Unique-ID": memberA, "Caller-Destination-Number": "95099",
			"variable_aicc_did": "95099", "variable_aicc_call_id": callOf(memberA).String()},
	}
	sw.fail = map[string]error{"uuid_dump " + memberA: esl.ErrTimeout}
	if _, err := c.AdoptLiveChannels(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, _ := c.registry.CallForChannel(legA); got != callOf(memberA) {
		t.Errorf("the bot's leg is on call %s, want its customer's %s", got, callOf(memberA))
	}
}

// An agent's leg that enters a queue bridge, or leaves one and stays up, while
// the switch is being read is not over: it is adopted.
func TestAnAgentLegBridgedDuringThePassIsAdopted(t *testing.T) {
	t.Parallel()
	for _, actions := range [][]string{{"bridge-agent-start"}, {"bridge-agent-start", "bridge-agent-end"}} {
		t.Run(strings.Join(actions, " then "), func(t *testing.T) {
			t.Parallel()
			c, sw := queueCallFixture(t)
			sw.bridged("agent-a", legA, memberA)
			sw.before = func(cmd string) {
				if strings.HasPrefix(cmd, "uuid_dump "+legA) {
					for _, action := range actions {
						c.Handle(t.Context(), bridgeEvent(action, "agent-a", legA, memberA))
					}
				}
			}
			if _, err := c.AdoptLiveChannels(t.Context()); err != nil {
				t.Fatal(err)
			}
			if !c.registry.Owns(legA) {
				t.Error("the agent's leg is up and was not adopted")
			}
		})
	}
}

// Each channel says how old its dump is when the pass returns.
func TestAdoptLiveChannelsReportsHowLongAgoAChannelWasRead(t *testing.T) {
	t.Parallel()
	c, sw := queueCallFixture(t)
	sw.channels = map[string]map[string]string{}
	for _, id := range []string{memberA, memberB} {
		sw.channels[id] = map[string]string{"Unique-ID": id, "variable_aicc_call_id": callOf(id).String()}
	}
	const slow = 30 * time.Millisecond
	first := ""
	sw.before = func(cmd string) {
		id, isDump := strings.CutPrefix(cmd, "uuid_dump ")
		if isDump && first == "" {
			first = strings.TrimSuffix(id, " json")
		} else if isDump {
			time.Sleep(slow)
		}
	}
	live, err := c.AdoptLiveChannels(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(live) != 2 {
		t.Fatalf("live = %+v, want both channels", live)
	}
	for _, ch := range live {
		if ch.ChannelID == first && ch.ReadAge < slow {
			t.Errorf("the first channel read is %s old, want at least the %s the second took", ch.ReadAge, slow)
		}
	}
}

// An outside caller who reached an agent through a queue was transferred into
// the aicc context without aicc_call_type. After a restart, adoption must
// still classify them as INBOUND (by the absence of aicc_extension, not by
// Caller-Context), re-attach the transcription tap on the agent's leg, record
// the call as INBOUND, and give the agent after-call work when it ends (#1267).
func TestAnAdoptedQueueCallKeepsItsTypeTapAndAfterCallWork(t *testing.T) {
	t.Parallel()
	const customerNumber = "13800138000"

	for _, tc := range []struct {
		name        string
		caller      map[string]string
		wantType    events.CallType
		wantTap     bool
		wantWrapUp  bool
		callerEnded string
	}{
		{
			name: "outside caller through a queue after a bot",
			caller: map[string]string{
				"Call-Direction":            "inbound",
				"Caller-Context":            "aicc",
				"Caller-ANI":                customerNumber,
				"Caller-Destination-Number": "7000",
				"variable_aicc_did":         "95099",
				"variable_aicc_language":    "en",
				"variable_aicc_bot_started": "true",
				"variable_aicc_queue":       "support-en",
			},
			wantType:    events.CallTypeInbound,
			wantTap:     true,
			wantWrapUp:  true,
			callerEnded: "inbound",
		},
		{
			name: "outside caller through a queue straight from the DID",
			caller: map[string]string{
				"Call-Direction":            "inbound",
				"Caller-Context":            "aicc",
				"Caller-ANI":                customerNumber,
				"Caller-Destination-Number": "7000",
				"variable_aicc_did":         "95099",
				"variable_aicc_language":    "en",
				"variable_aicc_queue":       "support-en",
			},
			wantType:    events.CallTypeInbound,
			wantTap:     true,
			wantWrapUp:  true,
			callerEnded: "inbound",
		},
		{
			name: "control: agent phone dialling the queue with INTERNAL stamp",
			caller: map[string]string{
				"Call-Direction":            "inbound",
				"Caller-Context":            "aicc",
				"Caller-ANI":                otherExtension,
				"Caller-Destination-Number": "7000",
				"variable_aicc_extension":   otherExtension,
				"variable_aicc_call_type":   string(events.CallTypeInternal),
				"variable_aicc_queue":       "support-en",
			},
			wantType:    events.CallTypeInternal,
			wantTap:     false,
			wantWrapUp:  false,
			callerEnded: "inbound",
		},
		{
			name: "control: agent phone dialling the queue without call type stamp",
			caller: map[string]string{
				"Call-Direction":            "inbound",
				"Caller-Context":            "aicc",
				"Caller-ANI":                otherExtension,
				"Caller-Destination-Number": "7000",
				"variable_aicc_extension":   otherExtension,
				"variable_aicc_queue":       "support-en",
			},
			wantType:    events.CallTypeInternal,
			wantTap:     false,
			wantWrapUp:  false,
			callerEnded: "inbound",
		},
		{
			name: "control: AI outbound customer handed to a queue",
			caller: map[string]string{
				"Call-Direction":            "outbound",
				"Caller-Context":            "aicc",
				"Caller-ANI":                "95099",
				"Caller-Destination-Number": "7000",
				"variable_aicc_did":         "95099",
				"variable_aicc_language":    "en",
				"variable_aicc_placed_by":   PlacedByDialAI,
				"variable_aicc_placed_to":   customerNumber,
				"variable_aicc_queue":       "support-en",
			},
			wantType:    events.CallTypeOutbound,
			wantTap:     true,
			wantWrapUp:  true,
			callerEnded: "outbound",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, agentFirst := range []bool{false, true} {
				orderName := "caller listed first"
				if agentFirst {
					orderName = "agent listed first"
				}
				t.Run(orderName, func(t *testing.T) {
					t.Parallel()
					callID := uuid.Must(uuid.NewV7())
					callerID, agentChanID := uuid.NewString(), uuid.NewString()
					caller := map[string]string{
						"Unique-ID":                    callerID,
						"Other-Leg-Unique-ID":          agentChanID,
						"Answer-State":                 "answered",
						"Caller-Channel-Created-Time":  "1760000000000000",
						"Caller-Channel-Answered-Time": "1760000001000000",
						"Caller-Channel-Bridged-Time":  "1760000005000000",
						"variable_aicc_call_id":        callID.String(),
					}
					maps.Copy(caller, tc.caller)
					agent := map[string]string{
						"Unique-ID":                       agentChanID,
						"Other-Leg-Unique-ID":             callerID,
						"Call-Direction":                  "outbound",
						"Caller-Context":                  "aicc",
						"Caller-ANI":                      caller["Caller-ANI"],
						"Caller-Destination-Number":       agentExtension,
						"Answer-State":                    "answered",
						"Caller-Channel-Created-Time":     "1760000003000000",
						"Caller-Channel-Answered-Time":    "1760000005000000",
						"Caller-Channel-Bridged-Time":     "1760000005000000",
						"variable_aicc_call_id":           callID.String(),
						"variable_dialed_user":            agentExtension,
						"variable_cc_member_session_uuid": callerID,
						"variable_cc_queue":               "support-en",
						"variable_cc_agent":               agentCallcenterName,
					}
					dumps := []map[string]string{caller, agent}
					if agentFirst {
						dumps = []map[string]string{agent, caller}
					}

					var rows []string
					byID := make(map[string]string, len(dumps))
					for _, d := range dumps {
						id := d["Unique-ID"]
						rows = append(rows, `{"uuid":"`+id+`","callstate":"ACTIVE","application":"bridge","created_epoch":"1760000000"}`)
						byID[id] = jsonOf(t, d)
					}
					listing := fmt.Sprintf(`{"row_count":%d,"rows":[%s]}`, len(rows), strings.Join(rows, ","))
					cmd := &fakeCommander{up: true, replyFor: func(cmd string) (string, error) {
						switch {
						case cmd == "show channels as json":
							return listing, nil
						case strings.HasPrefix(cmd, "uuid_dump "):
							if payload, ok := byID[strings.Fields(cmd)[1]]; ok {
								return payload, nil
							}
							return "-ERR No such channel!", nil
						}
						return "", nil
					}}

					agents := &presenceCalls{}
					registry := NewRegistry(nullPublisher{})
					t.Cleanup(registry.Shutdown)
					c := NewCoordinator(registry, NewAdapter(cmd, "aicc.test"), agents, nullPublisher{})
					taps := newRecordingTapper()
					transcripts := newRecordingTranscripts()
					c.AttachTaps(taps)
					c.AttachTranscripts(transcripts)

					if _, err := c.AdoptLiveChannels(t.Context()); err != nil {
						t.Fatalf("AdoptLiveChannels: %v", err)
					}

					snap, err := registry.Snapshot(callID)
					if err != nil {
						t.Fatalf("snapshot: %v", err)
					}
					if snap.CallType != tc.wantType {
						t.Errorf("adopted callType = %q, want %q", snap.CallType, tc.wantType)
					}
					attached, _, _, _ := taps.snapshot()
					if tc.wantTap {
						if len(attached) != 1 || attached[0] != agentChanID {
							t.Errorf("tapped channels = %v, want [%s]", attached, agentChanID)
						}
						if _, started := transcripts.forCall(callID); !started {
							t.Error("transcript actor was not started for the tapped call")
						}
					} else {
						if len(attached) != 0 {
							t.Errorf("tapped channels = %v, want none", attached)
						}
						if _, started := transcripts.forCall(callID); started {
							t.Error("transcript actor was started for an INTERNAL call")
						}
					}

					cdr := newAssembler(t, &memoryLedger{}, staticQueues{}).assemble(t.Context(), snap)
					if cdr.CallType != string(tc.wantType) {
						t.Errorf("CDR callType = %q, want %q", cdr.CallType, tc.wantType)
					}

					// Ending the call after the restart gives after-call work iff non-INTERNAL.
					c.Handle(t.Context(), raw("CHANNEL_HANGUP_COMPLETE", agentChanID, "outbound", nil))
					c.Handle(t.Context(), raw("CHANNEL_HANGUP_COMPLETE", callerID, tc.callerEnded, nil))
					wrapped := agents.wrappedUp()
					if tc.wantWrapUp {
						if len(wrapped) != 1 || wrapped[0] != testAgentID {
							t.Errorf("after-call work = %v, want [%s]", wrapped, testAgentID)
						}
					} else if len(wrapped) != 0 {
						t.Errorf("after-call work = %v, want none", wrapped)
					}
				})
			}
		})
	}
}

// An ESL reconnect without a restart sees legs the registry already owns and
// already bridged; the tap stays attached once and is not attached a second
// time (#1267).
func TestAnESLReconnectWithoutRestartKeepsOneTap(t *testing.T) {
	t.Parallel()
	callID := uuid.Must(uuid.NewV7())
	callerID, agentChanID := uuid.NewString(), uuid.NewString()
	callerDump := map[string]string{
		"Unique-ID":                    callerID,
		"Other-Leg-Unique-ID":          agentChanID,
		"Call-Direction":               "inbound",
		"Caller-Context":               "aicc",
		"Caller-ANI":                   "13800138000",
		"Caller-Destination-Number":    "7000",
		"Answer-State":                 "answered",
		"Caller-Channel-Created-Time":  "1760000000000000",
		"Caller-Channel-Answered-Time": "1760000001000000",
		"Caller-Channel-Bridged-Time":  "1760000005000000",
		"variable_aicc_call_id":        callID.String(),
		"variable_aicc_did":            "95099",
		"variable_aicc_language":       "en",
	}
	agentDump := map[string]string{
		"Unique-ID":                       agentChanID,
		"Other-Leg-Unique-ID":             callerID,
		"Call-Direction":                  "outbound",
		"Caller-Context":                  "aicc",
		"Caller-ANI":                      "13800138000",
		"Caller-Destination-Number":       agentExtension,
		"Answer-State":                    "answered",
		"Caller-Channel-Created-Time":     "1760000003000000",
		"Caller-Channel-Answered-Time":    "1760000005000000",
		"Caller-Channel-Bridged-Time":     "1760000005000000",
		"variable_aicc_call_id":           callID.String(),
		"variable_dialed_user":            agentExtension,
		"variable_cc_member_session_uuid": callerID,
		"variable_cc_queue":               "support-en",
		"variable_cc_agent":               agentCallcenterName,
	}
	listing := fmt.Sprintf(`{"row_count":2,"rows":[`+
		`{"uuid":"%s","callstate":"ACTIVE","application":"bridge","created_epoch":"1760000000"},`+
		`{"uuid":"%s","callstate":"ACTIVE","application":"bridge","created_epoch":"1760000003"}]}`,
		callerID, agentChanID)
	byID := map[string]string{callerID: jsonOf(t, callerDump), agentChanID: jsonOf(t, agentDump)}
	cmd := &fakeCommander{up: true, replyFor: func(cmd string) (string, error) {
		switch {
		case cmd == "show channels as json":
			return listing, nil
		case strings.HasPrefix(cmd, "uuid_dump "):
			if payload, ok := byID[strings.Fields(cmd)[1]]; ok {
				return payload, nil
			}
			return "-ERR No such channel!", nil
		}
		return "", nil
	}}

	registry := NewRegistry(nullPublisher{})
	t.Cleanup(registry.Shutdown)
	c := NewCoordinator(registry, NewAdapter(cmd, "aicc.test"), &presenceCalls{}, nullPublisher{})
	taps := newRecordingTapper()
	c.AttachTaps(taps)

	ctx := t.Context()
	c.Handle(ctx, raw("CHANNEL_CREATE", callerID, "inbound", map[string]string{
		"Caller-Context": "public", "Caller-ANI": "13800138000",
		"variable_aicc_call_id": callID.String(), "variable_aicc_did": "95099", "variable_aicc_language": "en",
	}))
	c.Handle(ctx, raw("CHANNEL_ANSWER", callerID, "inbound", map[string]string{
		"Caller-Context": "public", "variable_aicc_call_id": callID.String(),
	}))
	c.Handle(ctx, raw("CHANNEL_CREATE", agentChanID, "outbound", map[string]string{
		"Caller-Context": "aicc", "variable_dialed_user": agentExtension,
		"variable_cc_member_session_uuid": callerID, "variable_aicc_call_id": callID.String(),
	}))
	c.Handle(ctx, raw("CHANNEL_ANSWER", agentChanID, "outbound", map[string]string{
		"variable_aicc_call_id": callID.String(),
	}))
	c.Handle(ctx, raw("CHANNEL_BRIDGE", agentChanID, "outbound", map[string]string{
		"Other-Leg-Unique-ID": callerID, "variable_aicc_call_id": callID.String(),
	}))

	if attached, _, _, _ := taps.snapshot(); len(attached) != 1 || attached[0] != agentChanID {
		t.Fatalf("before reconnect tapped = %v, want [%s]", attached, agentChanID)
	}

	if _, err := c.AdoptLiveChannels(ctx); err != nil {
		t.Fatalf("AdoptLiveChannels: %v", err)
	}

	if attached, _, _, _ := taps.snapshot(); len(attached) != 1 || attached[0] != agentChanID {
		t.Errorf("after reconnect tapped = %v, want a single tap on %s", attached, agentChanID)
	}
	snap, err := registry.Snapshot(callID)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if snap.CallType != events.CallTypeInbound {
		t.Errorf("callType after reconnect = %q, want INBOUND", snap.CallType)
	}
}
