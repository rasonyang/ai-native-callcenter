// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/events"
)

// signedInDirectory is a presence directory with named people at named
// extensions, so a test can sign somebody in at any number it likes.
type signedInDirectory map[string]uuid.UUID

func (d signedInDirectory) AgentAtExtension(_ context.Context, ext string) (uuid.UUID, bool) {
	id, ok := d[ext]
	return id, ok
}
func (signedInDirectory) AgentByCallcenterName(context.Context, string) (uuid.UUID, bool) {
	return uuid.Nil, false
}
func (signedInDirectory) SetOnCall(context.Context, uuid.UUID, bool, uuid.UUID)               {}
func (signedInDirectory) BeginAfterCallWork(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) {}
func (signedInDirectory) BenchForNoAnswer(context.Context, uuid.UUID)                         {}

// A call from the carrier whose caller id happens to be an extension number
// is a customer's call, whoever is signed in at that number (#105, #110).
// Presence used to match the leg to that agent for the screen pop, and #108
// let that match decide that "an agent's phone placed the call", so the human
// path and the bot ledger both wrote the one row and timing picked the winner.
// #110 closed the rest: the customer's leg is nobody's agent leg, so it is on
// no agent's stream, in no CallsForAgent, and no agent-scoped operation can
// act on its channel.
//
// Every case here is driven as the switch would send it, through the
// coordinator and into the assembler, and judged on the two questions that
// matter: which side writes the row (exactly one), and what the row says when
// the assembler is the one. Each carrier call is also judged on who receives
// its PARTY_* events.
func TestWhoWritesACallIsDecidedByTheSwitchNotByTheCallersNumber(t *testing.T) {
	t.Parallel()
	weiID, benID := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	const (
		weiExt   = "1008" // wei, signed in
		benExt   = "1001" // ben, signed in: the queue delivers handed-over calls to him
		queueExt = "7001" // a queue's extension number, bound to no signed-in agent
	)

	type kind int
	const (
		trunkKept     kind = iota // a carrier call the bot keeps to the end
		trunkHandover             // a carrier call the bot transfers to ben
		clickToDial               // an agent's phone is rung, then dials the bot number
		keypadDial                // an agent dials the bot number on the keypad
	)
	for _, tc := range []struct {
		name string
		kind kind
		// number is the caller id of a trunk call, or the extension of the
		// agent's phone for the agent-placed kinds.
		number string
		// concurrentCall sends the matched agent a second call of their own
		// while the carrier call is live.
		concurrentCall bool

		wantAssemblerWrites bool
		wantAgents          []uuid.UUID
		wantPrimary         *uuid.UUID
		wantType            events.CallType
		wantBilled          bool
	}{
		// A carrier call stays the bot's when it is kept, whatever the number.
		{name: "trunk, caller id is a signed-in agent's extension, bot keeps it",
			kind: trunkKept, number: weiExt, wantType: events.CallTypeInbound},
		{name: "trunk, caller id is a signed-out extension, bot keeps it",
			kind: trunkKept, number: "1004", wantType: events.CallTypeInbound},
		{name: "trunk, caller id is an extension bound to nobody, bot keeps it",
			kind: trunkKept, number: "1099", wantType: events.CallTypeInbound},
		{name: "trunk, caller id is a queue's number, bot keeps it",
			kind: trunkKept, number: queueExt, wantType: events.CallTypeInbound},
		{name: "trunk, caller id is a long mobile number, bot keeps it",
			kind: trunkKept, number: "8613800138000", wantType: events.CallTypeInbound},
		{name: "trunk, caller id is empty, bot keeps it",
			kind: trunkKept, number: "", wantType: events.CallTypeInbound},
		{name: "trunk, caller id is anonymous, bot keeps it",
			kind: trunkKept, number: "anonymous", wantType: events.CallTypeInbound},

		// Handed over, the row is the human path's, and the person who took
		// it is ben whatever the caller's number resembled.
		{name: "trunk, caller id is a signed-in agent's extension, handed over",
			kind: trunkHandover, number: weiExt, concurrentCall: true, wantAssemblerWrites: true,
			wantAgents: []uuid.UUID{benID}, wantPrimary: &benID, wantType: events.CallTypeInbound, wantBilled: true},
		{name: "trunk, caller id is a signed-out extension, handed over",
			kind: trunkHandover, number: "1004", wantAssemblerWrites: true,
			wantAgents: []uuid.UUID{benID}, wantPrimary: &benID, wantType: events.CallTypeInbound, wantBilled: true},
		{name: "trunk, caller id is an extension bound to nobody, handed over",
			kind: trunkHandover, number: "1099", wantAssemblerWrites: true,
			wantAgents: []uuid.UUID{benID}, wantPrimary: &benID, wantType: events.CallTypeInbound, wantBilled: true},
		{name: "trunk, caller id is a queue's number, handed over",
			kind: trunkHandover, number: queueExt, wantAssemblerWrites: true,
			wantAgents: []uuid.UUID{benID}, wantPrimary: &benID, wantType: events.CallTypeInbound, wantBilled: true},
		{name: "trunk, caller id is a long mobile number, handed over",
			kind: trunkHandover, number: "8613800138000", wantAssemblerWrites: true,
			wantAgents: []uuid.UUID{benID}, wantPrimary: &benID, wantType: events.CallTypeInbound, wantBilled: true},
		{name: "trunk, caller id is empty, handed over",
			kind: trunkHandover, number: "", wantAssemblerWrites: true,
			wantAgents: []uuid.UUID{benID}, wantPrimary: &benID, wantType: events.CallTypeInbound, wantBilled: true},
		{name: "trunk, caller id is anonymous, handed over",
			kind: trunkHandover, number: "anonymous", wantAssemblerWrites: true,
			wantAgents: []uuid.UUID{benID}, wantPrimary: &benID, wantType: events.CallTypeInbound, wantBilled: true},

		// The calls an agent's phone placed stay the human path's (#108).
		{name: "signed-in agent clicks to dial the bot number",
			kind: clickToDial, number: weiExt, wantAssemblerWrites: true,
			wantAgents: []uuid.UUID{weiID}, wantPrimary: &weiID, wantType: events.CallTypeOutbound},
		{name: "signed-in agent dials the bot number on the keypad",
			kind: keypadDial, number: weiExt, wantAssemblerWrites: true,
			wantAgents: []uuid.UUID{weiID}, wantPrimary: &weiID, wantType: events.CallTypeInternal},
		{name: "signed-out extension dials the bot number on the keypad",
			kind: keypadDial, number: "1004", wantAssemblerWrites: true, wantType: events.CallTypeInternal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			directory := signedInDirectory{weiExt: weiID, benExt: benID}

			var secondCallID uuid.UUID
			if tc.concurrentCall {
				secondCallID = uuid.Must(uuid.NewV7())
			}
			hub := events.NewHub(events.NewSequence(seqStub{}, "events"))
			registry := NewRegistry(hub)
			t.Cleanup(registry.Shutdown)
			ledger := &memoryLedger{}
			assembler := newAssembler(t, ledger, staticQueues{})
			finished := &finishedCollector{}
			registry.OnCallFinished = func(s Snapshot) {
				// The matched agent's own concurrent call is scaffolding, not
				// the carrier call this test writes a row for.
				if s.CallID == secondCallID {
					return
				}
				finished.add(s)
				assembler.CallFinished(s)
			}
			c := NewCoordinator(registry, nil, directory, hub)
			ctx := t.Context()

			weiSub, _, _ := hub.Subscribe(events.Subscriber{AgentID: &weiID}, 0)
			defer weiSub.Close()
			benSub, _, _ := hub.Subscribe(events.Subscriber{AgentID: &benID}, 0)
			defer benSub.Close()

			minted := uuid.Must(uuid.NewV7())
			exported := map[string]string{
				"variable_aicc_call_id":  minted.String(),
				"variable_aicc_did":      "95001",
				"variable_aicc_language": "en",
			}
			const callerChan, botChan, benChan = "caller-chan", "bot-chan", "ben-chan"
			const secondCallerChan, secondWeiChan = "second-caller", "second-wei"
			botLeg := merged(exported, map[string]string{"Caller-Destination-Number": "95001"})

			var callerVars, callerEnd map[string]string
			switch tc.kind {
			case trunkKept, trunkHandover:
				// The carrier's leg: the public context, and a caller id that
				// is whatever the carrier says it is.
				callerVars = merged(exported, map[string]string{
					"Caller-Context": "public", "Caller-ANI": tc.number,
					"Caller-Caller-ID-Number": tc.number, "Caller-Destination-Number": "95001"})
			case clickToDial:
				// The leg our own originate rings first: outbound, stamped
				// with the extension and the type.
				callerVars = merged(exported, map[string]string{
					"Caller-Context": "aicc", "Caller-Caller-ID-Number": "95001",
					"Caller-Destination-Number":  tc.number,
					"variable_dialed_user":       tc.number,
					"variable_aicc_extension":    tc.number,
					"variable_aicc_call_type":    "OUTBOUND",
					"variable_aicc_parent_agent": tc.number})
			case keypadDial:
				// The phone's own INVITE: the directory stamps the extension
				// on an authenticated managed user, signed in or not.
				callerVars = merged(exported, map[string]string{
					"Caller-Context": "aicc", "Caller-ANI": tc.number,
					"Caller-Caller-ID-Number": tc.number, "Caller-Destination-Number": "95001",
					"variable_aicc_extension": tc.number})
			}
			direction := "inbound"
			if tc.kind == clickToDial {
				direction = "outbound"
			}

			c.Handle(ctx, raw("CHANNEL_CREATE", callerChan, direction, callerVars))
			c.Handle(ctx, raw("CHANNEL_ANSWER", callerChan, direction, callerVars))
			c.Handle(ctx, raw("CHANNEL_CREATE", botChan, "outbound", botLeg))
			c.Handle(ctx, raw("CHANNEL_ANSWER", botChan, "outbound", botLeg))
			c.Handle(ctx, raw("CHANNEL_BRIDGE", botChan, "outbound",
				merged(botLeg, map[string]string{"Other-Leg-Unique-ID": callerChan})))

			// Long enough for the billed seconds to be a whole one.
			time.Sleep(1100 * time.Millisecond)

			listedFor := func(agentID uuid.UUID) []uuid.UUID {
				var ids []uuid.UUID
				for _, s := range c.CallsForAgent(agentID) {
					ids = append(ids, s.CallID)
				}
				return ids
			}
			var benPartyID uuid.UUID

			if tc.kind == trunkKept {
				if got := listedFor(weiID); len(got) != 0 {
					t.Errorf("the matched agent's live calls = %v, want none: the customer's leg is not theirs", got)
				}
				if got := listedFor(benID); len(got) != 0 {
					t.Errorf("ben's live calls = %v, want none", got)
				}
				if ch, err := c.agentChannel(minted, weiID); !errors.Is(err, ErrNoAgentLeg) {
					t.Errorf("agentChannel for the matched agent = (%q, %v), want ErrNoAgentLeg", ch, err)
				}
			}

			switch tc.kind {
			case trunkHandover:
				// The bot stamps its tally and the queue delivers ben. The
				// caller's leg is the one that carries the stamp out.
				c.Handle(ctx, raw("CHANNEL_HANGUP_COMPLETE", botChan, "outbound", botLeg))
				c.Handle(ctx, raw("CHANNEL_CREATE", benChan, "outbound", map[string]string{
					"variable_dialed_user":            benExt,
					"variable_cc_member_session_uuid": callerChan,
					"variable_aicc_call_id":           minted.String(),
					"Caller-Context":                  "aicc"}))
				c.Handle(ctx, raw("CHANNEL_ANSWER", benChan, "outbound", map[string]string{
					"variable_dialed_user": benExt, "variable_aicc_call_id": minted.String()}))
				c.Handle(ctx, raw("CHANNEL_BRIDGE", benChan, "outbound", map[string]string{
					"variable_dialed_user": benExt, "variable_aicc_call_id": minted.String(),
					"Other-Leg-Unique-ID": callerChan}))

				// A second, concurrent call of the matched agent's own while
				// the carrier call is live.
				if tc.concurrentCall {
					c.Handle(ctx, raw("CHANNEL_CREATE", secondCallerChan, "inbound", map[string]string{
						"variable_aicc_call_id": secondCallID.String(),
						"Caller-Context":        "public",
					}))
					c.Handle(ctx, raw("CHANNEL_CREATE", secondWeiChan, "outbound", map[string]string{
						"variable_dialed_user":            weiExt,
						"variable_cc_member_session_uuid": secondCallerChan,
						"variable_aicc_call_id":           secondCallID.String(),
						"Caller-Context":                  "aicc",
					}))
				}

				if err := registry.Do(minted, func(call *Call) {
					if p := call.PartyByChannel(benChan); p != nil {
						benPartyID = p.PartyID
					}
				}); err != nil {
					t.Fatalf("reading ben's party: %v", err)
				}
				wantWei := []uuid.UUID(nil)
				if tc.concurrentCall {
					wantWei = []uuid.UUID{secondCallID}
				}
				if got := listedFor(weiID); !slices.Equal(got, wantWei) {
					t.Errorf("the matched agent's live calls = %v, want %v: the carrier call is not theirs", got, wantWei)
				}
				if got := listedFor(benID); !slices.Equal(got, []uuid.UUID{minted}) {
					t.Errorf("the answering agent's live calls = %v, want [%s]", got, minted)
				}
				if ch, err := c.agentChannel(minted, weiID); !errors.Is(err, ErrNoAgentLeg) {
					t.Errorf("agentChannel for the matched agent = (%q, %v), want ErrNoAgentLeg", ch, err)
				}
				if ch, err := c.agentChannel(minted, benID); err != nil || ch != benChan {
					t.Errorf("agentChannel for the answering agent = (%q, %v), want %s", ch, err, benChan)
				}
				if tc.concurrentCall {
					if ch, err := c.agentChannel(secondCallID, weiID); err != nil || ch != secondWeiChan {
						t.Errorf("agentChannel for the matched agent's own call = (%q, %v), want %s",
							ch, err, secondWeiChan)
					}
					c.Handle(ctx, raw("CHANNEL_HANGUP_COMPLETE", secondWeiChan, "outbound", map[string]string{
						"variable_dialed_user": weiExt, "variable_aicc_call_id": secondCallID.String()}))
					c.Handle(ctx, raw("CHANNEL_HANGUP_COMPLETE", secondCallerChan, "inbound", map[string]string{
						"variable_aicc_call_id": secondCallID.String(), "Caller-Context": "public"}))
					waitFor(t, func() bool { return !registry.IsLive(secondCallID) })
				}

				c.Handle(ctx, raw("CHANNEL_HANGUP_COMPLETE", benChan, "outbound", map[string]string{
					"variable_dialed_user": benExt, "variable_aicc_call_id": minted.String()}))
				callerEnd = merged(callerVars, map[string]string{
					"variable_aicc_bot_sec": "1", "variable_aicc_bot_started": "true"})
			case clickToDial, keypadDial:
				// The bot ends it and has stamped its tally on the agent's
				// channel on the way out (aicc_bot_sec).
				c.Handle(ctx, raw("CHANNEL_HANGUP_COMPLETE", botChan, "outbound", botLeg))
				callerEnd = merged(callerVars, map[string]string{
					"variable_aicc_bot_sec": "1", "variable_aicc_bot_started": "true"})
			default:
				c.Handle(ctx, raw("CHANNEL_HANGUP_COMPLETE", botChan, "outbound", botLeg))
				// A call the bot kept: its session started and stamped so.
				callerEnd = merged(callerVars, map[string]string{"variable_aicc_bot_started": "true"})
			}
			c.Handle(ctx, raw("CHANNEL_HANGUP_COMPLETE", callerChan, direction, callerEnd))

			waitFor(t, func() bool {
				for _, s := range finished.all() {
					if s.CallID == minted {
						return true
					}
				}
				return false
			})
			var snap Snapshot
			for _, s := range finished.all() {
				if s.CallID == minted {
					snap = s
				}
			}
			time.Sleep(200 * time.Millisecond) // a wrong extra write needs time to land

			// The bot ledger (internal/aicall/ledger.go) writes only from a
			// session, which needs a bot leg that answered; it declines a call
			// that was handed over, and one the dialplan typed as an agent's
			// own (OUTBOUND or INTERNAL, not placed to a customer). It writes
			// the rest. Both read the same facts off this snapshot.
			botLedgerWrites := snap.Bot.IsSessionStarted && !snap.Bot.HandedOver() &&
				snap.CallType == events.CallTypeInbound
			ledger.mu.Lock()
			rows := slices.Clone(ledger.cdrs)
			ledger.mu.Unlock()
			assemblerWrites := len(rows) > 0

			if assemblerWrites != tc.wantAssemblerWrites {
				t.Errorf("the human path wrote %d rows, want writes=%v", len(rows), tc.wantAssemblerWrites)
			}
			if assemblerWrites == botLedgerWrites {
				t.Fatalf("assembler writes=%v and the bot ledger writes=%v: a call needs exactly one writer",
					assemblerWrites, botLedgerWrites)
			}
			if len(rows) > 1 {
				t.Fatalf("the human path wrote %d rows for one call", len(rows))
			}

			// Which agent's stream receives each PARTY_* event of the
			// carrier's call: the matched agent gets none of the customer's,
			// and the answering agent gets only their own leg's.
			partyEvents := func(sub *events.Subscription) []events.Event {
				var out []events.Event
				for {
					select {
					case ev, ok := <-sub.C:
						if !ok {
							return out
						}
						if strings.HasPrefix(string(ev.Type), "PARTY_") {
							out = append(out, ev)
						}
					default:
						return out
					}
				}
			}
			weiParty, benParty := partyEvents(weiSub), partyEvents(benSub)
			switch {
			case slices.Contains(tc.wantAgents, weiID):
				if len(weiParty) == 0 {
					t.Error("wei's stream received no PARTY_* event for the call they are on")
				}
				for _, ev := range weiParty {
					if ev.CallID == nil || *ev.CallID != minted {
						t.Errorf("wei's stream received %s for call %v, want only their own call %s",
							ev.Type, ev.CallID, minted)
					}
				}
			case tc.concurrentCall:
				if len(weiParty) == 0 {
					t.Error("wei's stream received no PARTY_* event for their own concurrent call")
				}
				for _, ev := range weiParty {
					if ev.CallID == nil || *ev.CallID != secondCallID {
						t.Errorf("wei's stream received %s for call %v, want only their own call %s",
							ev.Type, ev.CallID, secondCallID)
					}
				}
			default:
				for _, ev := range weiParty {
					t.Errorf("the matched agent's stream received %s for call %v, want none", ev.Type, ev.CallID)
				}
			}
			if slices.Contains(tc.wantAgents, benID) {
				if len(benParty) == 0 {
					t.Error("ben's stream received no PARTY_* event for the call he answered")
				}
				for _, ev := range benParty {
					if ev.CallID == nil || *ev.CallID != minted {
						t.Errorf("ben's stream received %s for call %v, want the call he answered %s",
							ev.Type, ev.CallID, minted)
					}
					if ev.PartyID == nil || *ev.PartyID != benPartyID {
						t.Errorf("ben's stream received %s for party %v, want only his own leg %s",
							ev.Type, ev.PartyID, benPartyID)
					}
				}
			} else {
				for _, ev := range benParty {
					t.Errorf("ben's stream received %s for call %v, want none", ev.Type, ev.CallID)
				}
			}

			if !assemblerWrites {
				return
			}

			row := rows[0]
			if events.CallType(row.CallType) != tc.wantType {
				t.Errorf("call type = %q, want %q", row.CallType, tc.wantType)
			}
			if !slices.Equal(row.AgentIDs, tc.wantAgents) {
				t.Errorf("agent_ids = %v, want %v", row.AgentIDs, tc.wantAgents)
			}
			switch {
			case tc.wantPrimary == nil && row.PrimaryAgentID != nil:
				t.Errorf("primary agent = %v, want none", *row.PrimaryAgentID)
			case tc.wantPrimary != nil && (row.PrimaryAgentID == nil || *row.PrimaryAgentID != *tc.wantPrimary):
				t.Errorf("primary agent = %v, want %v", row.PrimaryAgentID, *tc.wantPrimary)
			}
			if row.IsContained {
				t.Error("is_contained = true on a call a person took or an agent placed")
			}
			if tc.wantBilled && row.BillSec < 1 {
				t.Errorf("bill_sec = %d, want the answered carrier leg billed", row.BillSec)
			}
			if !tc.wantBilled && row.BillSec != 0 {
				t.Errorf("bill_sec = %d, want 0: no carrier leg was answered", row.BillSec)
			}
		})
	}
}
