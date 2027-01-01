// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// wrapUps is twoAgents, keeping whose after-call work began. Handle calls it on
// the test's own goroutine.
type wrapUps struct {
	twoAgents
	began []uuid.UUID
}

func (w *wrapUps) BeginAfterCallWork(_ context.Context, agentID, _, _ uuid.UUID) {
	w.began = append(w.began, agentID)
}

// placedCall drives one call as the switch reports it, and keeps every PARTY_*
// event with the second of the switch event that caused it.
type placedCall struct {
	t            *testing.T
	isHandDialed bool
	registry     *Registry
	c            *Coordinator
	cmd          *fakeCommander
	pub          *capturingPublisher
	agents       *wrapUps
	finished     *finishedCollector
	callID       uuid.UUID
	phone, trunk string
	vars         map[string]map[string]string
	inbound      map[string]bool
	// What the switch knows of each leg, whether or not its event arrives.
	created, answered, rang, bridgedAt map[string]int
	peer                               map[string]string
	names                              map[string]string
	at                                 []int
	waits                              *heldWaits
	// whileAdopting happens once the last channel of the next adopt has been read.
	whileAdopting func()
	// members answers a queue's member listing, which is empty without it.
	members func(queue string) (string, error)
}

const outsideNumber = "13900139000"

const listMembers = "callcenter_config queue list members "

func newPlacedCall(t *testing.T, isHandDialed bool) *placedCall {
	t.Helper()
	k := &placedCall{t: t, isHandDialed: isHandDialed, callID: uuid.Must(uuid.NewV7()),
		phone: uuid.NewString(), trunk: uuid.NewString(),
		vars: map[string]map[string]string{}, inbound: map[string]bool{},
		created: map[string]int{}, answered: map[string]int{}, rang: map[string]int{},
		bridgedAt: map[string]int{}, peer: map[string]string{}, names: map[string]string{}}
	call := map[string]string{"variable_aicc_call_id": k.callID.String(), "Caller-Context": "aicc"}
	k.leg(k.phone, "phone", merged(call, map[string]string{
		"variable_aicc_extension": agentExtension, "variable_aicc_call_type": "OUTBOUND",
		"Caller-Caller-ID-Number": agentExtension, "Caller-Destination-Number": outsideNumber}))
	k.leg(k.trunk, "trunk", merged(call, map[string]string{"Caller-Destination-Number": outsideNumber}))
	k.inbound[k.phone] = isHandDialed
	k.start()
	return k
}

// start gives the call a process that knows nothing yet.
func (k *placedCall) start() {
	k.pub, k.agents, k.finished, k.at = &capturingPublisher{}, &wrapUps{}, &finishedCollector{}, nil
	k.cmd = &fakeCommander{up: true}
	k.registry = NewRegistry(k.pub)
	k.t.Cleanup(k.registry.Shutdown)
	k.registry.OnCallFinished = k.finished.add
	k.c = NewCoordinator(k.registry, NewAdapter(k.cmd, "aicc.test"), k.agents, k.pub)
	k.waits = holdWaits(k.t, k.c)
}

func (k *placedCall) leg(id, name string, vars map[string]string) {
	k.vars[id], k.names[id] = vars, name
}

// micros is a time as the switch writes it, 0 for one that never came.
func micros(sec int, ok bool) string {
	if !ok {
		return "0"
	}
	return strconv.FormatInt(at(sec).UnixMicro(), 10)
}

func (k *placedCall) facts(id string) map[string]string {
	answered, isAnswered := k.answered[id]
	rang, isRinging := k.rang[id]
	return merged(k.vars[id], map[string]string{
		"Caller-Channel-Created-Time":        micros(k.created[id], true),
		"Caller-Channel-Answered-Time":       micros(answered, isAnswered),
		"Caller-Channel-Progress-Media-Time": micros(rang, isRinging),
	})
}

func (k *placedCall) direction(id string) string {
	if k.inbound[id] {
		return "inbound"
	}
	return "outbound"
}

func (k *placedCall) send(sec int, event, id string, extra map[string]string) {
	k.t.Helper()
	k.c.Handle(k.t.Context(), raw(event, id, k.direction(id), stampedAt(sec, merged(k.facts(id), extra))))
	k.note(sec)
}

// note waits for the call to have taken what it was sent, and files what it
// published under sec.
func (k *placedCall) note(sec int) {
	_ = k.registry.Do(k.callID, func(*Call) {})
	k.pub.mu.Lock()
	defer k.pub.mu.Unlock()
	for len(k.at) < len(k.pub.events) {
		k.at = append(k.at, sec)
	}
}

func (k *placedCall) create(sec int, id string, extra map[string]string) {
	k.t.Helper()
	k.created[id] = sec
	k.send(sec, "CHANNEL_CREATE", id, extra)
}

func (k *placedCall) answer(sec int, id string) {
	k.t.Helper()
	k.answered[id] = sec
	k.send(sec, "CHANNEL_ANSWER", id, nil)
}

// bridge is the switch's bridge of two legs, saying of the far one's answer
// what the switch knew at second copied.
func (k *placedCall) bridge(sec, copied int, near, far string) {
	k.t.Helper()
	k.peer[near], k.peer[far] = far, near
	k.bridgedAt[near], k.bridgedAt[far] = sec, sec
	answered, ok := k.answered[far]
	k.send(sec, "CHANNEL_BRIDGE", near, map[string]string{
		"Other-Leg-Unique-ID":             far,
		"Other-Leg-Channel-Answered-Time": micros(answered, ok && answered <= copied),
	})
}

func (k *placedCall) unbridge(sec int, near, far string) {
	k.t.Helper()
	k.send(sec, "CHANNEL_UNBRIDGE", near, map[string]string{"Other-Leg-Unique-ID": far})
}

func (k *placedCall) hangup(sec int, id, cause string) {
	k.t.Helper()
	extra := map[string]string{"Hangup-Cause": cause}
	if answered, ok := k.answered[id]; ok {
		extra["variable_billsec"] = strconv.Itoa(sec - answered)
	}
	k.send(sec, "CHANNEL_HANGUP_COMPLETE", id, extra)
}

// dial is the call up to the far leg's creation: the agent's phone answers by
// itself at 1 s on a click-to-dial, and not before the customer does on a call
// dialled on it.
func (k *placedCall) dial() {
	k.t.Helper()
	k.create(0, k.phone, nil)
	if !k.isHandDialed {
		k.answer(1, k.phone)
	}
	k.create(1, k.trunk, map[string]string{"Other-Leg-Unique-ID": k.phone})
}

// ring is a 183 with media at sec: the switch bridges the two legs on it.
func (k *placedCall) ring(sec int) {
	k.t.Helper()
	k.rang[k.trunk] = sec
	k.bridge(sec, sec, k.phone, k.trunk)
}

// pickUp is the customer's answer, and with it the phone's on a call dialled on
// it.
func (k *placedCall) pickUp(sec int) {
	k.t.Helper()
	k.answer(sec, k.trunk)
	if k.isHandDialed {
		k.answer(sec, k.phone)
	}
}

// end is both legs of the bridge gone, first's hangup before the other's.
func (k *placedCall) end(sec int, first, cause, otherCause string) {
	k.t.Helper()
	k.unbridge(sec, k.phone, k.trunk)
	other := k.phone
	if first == k.phone {
		other = k.trunk
	}
	k.hangup(sec, first, cause)
	k.hangup(sec, other, otherCause)
}

// dump is what the switch says of a leg at sec.
func (k *placedCall) dump(sec int, id string) string {
	k.t.Helper()
	state := "early"
	if _, ok := k.answered[id]; ok {
		state = "answered"
	}
	bridged, isBridged := k.bridgedAt[id]
	return jsonOf(k.t, merged(k.facts(id), map[string]string{
		"Unique-ID": id, "Call-Direction": k.direction(id), "Answer-State": state,
		"Caller-Channel-Bridged-Time": micros(bridged, isBridged),
		"Other-Leg-Unique-ID":         k.peer[id],
		// The copy the switch took at the bridge.
		"Other-Leg-Channel-Answered-Time": "0",
		"Event-Date-Timestamp":            micros(sec, true),
	}))
}

// checkLegs is the check a read of the agent's calls starts, with the link up
// and both legs on the switch. meanwhile happens once the far leg has been read.
func (k *placedCall) checkLegs(sec int, meanwhile func()) {
	k.t.Helper()
	trunk := k.dump(sec, k.trunk)
	k.cmd.replyFor = func(cmd string) (string, error) {
		if cmd != "uuid_dump "+k.trunk+" json" {
			return "true", nil
		}
		if meanwhile != nil {
			meanwhile()
		}
		return trunk, nil
	}
	k.c.checkLegs(k.t.Context(), testAgentID)
	k.note(sec)
}

// adopt lets the process read the switch's channels, as on a connect.
func (k *placedCall) adopt(sec int, ids ...string) {
	k.t.Helper()
	var rows []string
	dumps := map[string]string{}
	for _, id := range ids {
		dumps[id] = k.dump(sec, id)
		rows = append(rows, `{"uuid":"`+id+`","callstate":"ACTIVE"}`)
	}
	k.cmd.replyFor = func(cmd string) (string, error) {
		if cmd == "show channels as json" {
			return fmt.Sprintf(`{"row_count":%d,"rows":[%s]}`, len(rows), strings.Join(rows, ",")), nil
		}
		if queue, ok := strings.CutPrefix(cmd, listMembers); ok && k.members != nil {
			return k.members(queue)
		}
		id := strings.TrimSuffix(strings.TrimPrefix(cmd, "uuid_dump "), " json")
		if k.whileAdopting != nil && id == ids[len(ids)-1] {
			k.whileAdopting()
		}
		return dumps[id], nil
	}
	if _, err := k.c.AdoptLiveChannels(k.t.Context()); err != nil {
		k.t.Fatal(err)
	}
	k.note(sec)
}

func (k *placedCall) states() string {
	k.t.Helper()
	snap, err := k.registry.Snapshot(k.callID)
	if err != nil {
		k.t.Fatal(err)
	}
	var out []string
	for _, p := range snap.Parties {
		out = append(out, k.names[p.ChannelID]+" "+string(p.State))
	}
	return strings.Join(out, ", ")
}

// result is the call's CDR and its PARTY_* events, once it is over.
func (k *placedCall) result() (cdr, party string) {
	t := k.t
	t.Helper()
	waitFor(t, func() bool { return len(k.finished.all()) == 1 })
	k.note(k.lastSec())
	snap := k.finished.all()[0]

	var log bytes.Buffer
	assembler := assemblerUnderTest{t: t, CDRAssembler: NewCDRAssembler(&memoryLedger{},
		staticQueues{"support": uuid.Must(uuid.NewV7())}, nil, slog.New(slog.NewTextHandler(&log, nil)))}
	row := assembler.assemble(t.Context(), snap)
	if log.Len() > 0 {
		t.Errorf("the row was written with a complaint: %s", log.String())
	}
	answered := "-"
	if !row.AnsweredAt.IsZero() {
		answered = strconv.Itoa(int(row.AnsweredAt.Sub(base).Seconds()))
	}
	var legs []string
	for _, l := range row.Legs {
		legs = append(legs, strings.TrimSpace(fmt.Sprintf("%s %d %s", l.Kind, l.DurationSec, l.Note)))
	}
	cdr = fmt.Sprintf("%s answered %s ring %d talk %d bill %d %s [%s]", row.Status, answered,
		row.RingSec, row.TalkSec, row.BillSec, row.HangupCause, strings.Join(legs, ", "))

	names := map[uuid.UUID]string{}
	for _, p := range snap.Parties {
		names[p.PartyID] = k.names[p.ChannelID]
	}
	k.pub.mu.Lock()
	defer k.pub.mu.Unlock()
	var out []string
	for i, ev := range k.pub.events {
		if kind, ok := strings.CutPrefix(string(ev.Type), "PARTY_"); ok && ev.Type != events.TypePartyChanged {
			out = append(out, fmt.Sprintf("%d %s %s", k.at[i], names[*ev.PartyID], kind))
		}
	}
	return cdr, strings.Join(out, ", ")
}

func (k *placedCall) lastSec() int {
	if len(k.at) == 0 {
		return 0
	}
	return k.at[len(k.at)-1]
}

func (k *placedCall) check(wantCDR, wantParty string) {
	k.t.Helper()
	cdr, party := k.result()
	if cdr != wantCDR {
		k.t.Errorf("CDR\n got %s\nwant %s", cdr, wantCDR)
	}
	if party != wantParty {
		k.t.Errorf("events\n got %s\nwant %s", party, wantParty)
	}
}

func eachWayToPlace(t *testing.T, run func(t *testing.T, isHandDialed bool)) {
	t.Helper()
	for name, isHandDialed := range map[string]bool{"click-to-dial": false, "hand-dialled": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			run(t, isHandDialed)
		})
	}
}

// A carrier that sends early media (ringing, an announcement) has the switch
// bridge the legs before the far end has answered. Nothing says answered until
// it has: not the parties' events, not the CDR (#1055).
func TestEarlyMediaIsNotAnAnswer(t *testing.T) {
	t.Parallel()
	const (
		answered10 = "ANSWERED answered 20 ring 16 talk 10 bill 10 NORMAL_CLEARING [TRUNK 10]"
		normal     = "NORMAL_CLEARING"
	)
	for _, tc := range []struct {
		name      string
		call      func(k *placedCall)
		wantCDR   string
		wantParty string
		// After-call work goes by the far end's answer, however the call was
		// placed (#1059).
		isWrittenUp bool
	}{
		{"no answer", func(k *placedCall) {
			k.ring(4)
			k.end(30, k.trunk, "NO_ANSWER", normal)
		}, "NO_ANSWER answered - ring 26 talk 0 bill 0 NORMAL_CLEARING [TRUNK 0 did not answer]",
			"0 phone DIALING, 30 trunk RELEASED, 30 phone RELEASED", false},
		{"busy", func(k *placedCall) {
			k.ring(4)
			k.end(12, k.trunk, "USER_BUSY", "USER_BUSY")
		}, "BUSY answered - ring 8 talk 0 bill 0 USER_BUSY [TRUNK 0 did not answer]",
			"0 phone DIALING, 12 trunk RELEASED, 12 phone RELEASED", false},
		{"rejected", func(k *placedCall) {
			k.ring(4)
			k.end(12, k.trunk, "CALL_REJECTED", "CALL_REJECTED")
		}, "NO_ANSWER answered - ring 8 talk 0 bill 0 CALL_REJECTED [TRUNK 0 did not answer]",
			"0 phone DIALING, 12 trunk RELEASED, 12 phone RELEASED", false},
		{"an announcement, the carrier hangs up", func(k *placedCall) {
			k.ring(4)
			k.end(15, k.trunk, "UNALLOCATED_NUMBER", "UNALLOCATED_NUMBER")
		}, "NO_ANSWER answered - ring 11 talk 0 bill 0 UNALLOCATED_NUMBER [TRUNK 0 did not answer]",
			"0 phone DIALING, 15 trunk RELEASED, 15 phone RELEASED", false},
		{"an announcement, the agent hangs up", func(k *placedCall) {
			k.ring(4)
			k.end(15, k.phone, "ORIGINATOR_CANCEL", "ORIGINATOR_CANCEL")
		}, "NO_ANSWER answered - ring 11 talk 0 bill 0 ORIGINATOR_CANCEL [TRUNK 0 did not answer]",
			"0 phone DIALING, 15 phone RELEASED, 15 trunk RELEASED", false},
		{"answered after a long ring", func(k *placedCall) {
			k.ring(4)
			k.pickUp(55)
			k.end(70, k.trunk, normal, normal)
		}, "ANSWERED answered 55 ring 51 talk 15 bill 15 NORMAL_CLEARING [TRUNK 15]",
			"0 phone DIALING, 55 phone ESTABLISHED, 55 trunk ESTABLISHED, 70 trunk RELEASED, 70 phone RELEASED", true},
		{"answered, the agent hangs up", func(k *placedCall) {
			k.ring(4)
			k.pickUp(20)
			k.end(30, k.phone, normal, normal)
		}, answered10,
			"0 phone DIALING, 20 phone ESTABLISHED, 20 trunk ESTABLISHED, 30 phone RELEASED, 30 trunk RELEASED", true},
		{"answered before the bridge", func(k *placedCall) {
			k.rang[k.trunk] = 4
			k.pickUp(20)
			k.bridge(20, 20, k.phone, k.trunk)
			k.end(30, k.trunk, normal, normal)
		}, answered10,
			"0 phone DIALING, 20 trunk ESTABLISHED, 20 phone ESTABLISHED, 30 trunk RELEASED, 30 phone RELEASED", true},
		{"answered between the switch's copy and the bridge", func(k *placedCall) {
			k.rang[k.trunk] = 4
			k.pickUp(20)
			k.bridge(20, 4, k.phone, k.trunk)
			k.end(30, k.trunk, normal, normal)
		}, answered10,
			"0 phone DIALING, 20 trunk ESTABLISHED, 20 phone ESTABLISHED, 30 trunk RELEASED, 30 phone RELEASED", true},
		{"answered as the agent leaves", func(k *placedCall) {
			k.ring(4)
			k.unbridge(20, k.phone, k.trunk)
			k.hangup(20, k.phone, "ORIGINATOR_CANCEL")
			k.answer(21, k.trunk)
			k.hangup(21, k.trunk, normal)
		}, "NO_ANSWER answered 21 ring 17 talk 0 bill 0 ORIGINATOR_CANCEL [TRUNK 0]",
			"0 phone DIALING, 20 phone RELEASED, 21 trunk RELEASED", false},
		{"control, no early media, no answer", func(k *placedCall) {
			k.hangup(30, k.trunk, "NO_ANSWER")
			k.hangup(30, k.phone, normal)
		}, "NO_ANSWER answered - ring 0 talk 0 bill 0 NORMAL_CLEARING [TRUNK 0 did not answer]",
			"0 phone DIALING, 30 trunk RELEASED, 30 phone RELEASED", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			eachWayToPlace(t, func(t *testing.T, isHandDialed bool) {
				k := newPlacedCall(t, isHandDialed)
				k.dial()
				tc.call(k)
				k.check(tc.wantCDR, tc.wantParty)
				wantWrapUps := 0
				if tc.isWrittenUp {
					wantWrapUps = 1
				}
				if len(k.agents.began) != wantWrapUps {
					t.Errorf("after-call work began %d times, want %d", len(k.agents.began), wantWrapUps)
				}
			})
		})
	}
}

// What the agent's page and their hangup go by is the state while it lasts.
func TestAnAgentIsDiallingUntilTheFarEndAnswers(t *testing.T) {
	t.Parallel()
	eachWayToPlace(t, func(t *testing.T, isHandDialed bool) {
		k := newPlacedCall(t, isHandDialed)
		k.dial()
		hangUp := func(wantStates, wantCause string) {
			t.Helper()
			if got := k.states(); got != wantStates {
				t.Errorf("the legs are %s, want %s", got, wantStates)
			}
			k.cmd.sent = nil
			if err := k.c.Hangup(t.Context(), k.callID, testAgentID); err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(k.cmd.sent, func(cmd string) bool { return strings.HasSuffix(cmd, " "+wantCause) }) {
				t.Errorf("hung up with %q, want %s", k.cmd.sent, wantCause)
			}
		}
		k.ring(4)
		hangUp("phone DIALING, trunk RINGING", "ORIGINATOR_CANCEL")
		k.bridge(4, 4, k.phone, k.trunk) // the same bridge announced twice
		hangUp("phone DIALING, trunk RINGING", "ORIGINATOR_CANCEL")
		k.pickUp(20)
		hangUp("phone TALKING, trunk TALKING", "NORMAL_CLEARING")
	})
}

// Once the far end has answered, a call that began with early media is like any
// other: what follows leaves the row it leaves without early media.
func TestWhatFollowsALateAnswerIsAsWithoutEarlyMedia(t *testing.T) {
	t.Parallel()
	const second = "14000140000"
	for _, tc := range []struct {
		name      string
		call      func(k *placedCall)
		wantCDR   string
		wantAfter string
	}{
		{"hold", func(k *placedCall) {
			k.send(25, "CHANNEL_HOLD", k.phone, nil)
			k.send(40, "CHANNEL_UNHOLD", k.phone, nil)
			k.end(50, k.trunk, "NORMAL_CLEARING", "NORMAL_CLEARING")
		}, "ANSWERED answered 20 ring 16 talk 30 bill 30 NORMAL_CLEARING [TRUNK 30]",
			"25 phone HELD, 40 phone RETRIEVED, 50 trunk RELEASED, 50 phone RELEASED"},
		{"a transfer to a colleague", func(k *placedCall) {
			colleague := uuid.NewString()
			k.leg(colleague, "colleague", map[string]string{"variable_dialed_user": otherExtension,
				"variable_aicc_call_id": k.callID.String(), "Caller-Context": "aicc"})
			k.unbridge(30, k.phone, k.trunk)
			k.hangup(30, k.phone, "NORMAL_CLEARING")
			k.create(31, colleague, nil)
			k.answer(35, colleague)
			k.bridge(35, 35, k.trunk, colleague)
			k.unbridge(45, k.trunk, colleague)
			k.hangup(45, colleague, "NORMAL_CLEARING")
			k.hangup(45, k.trunk, "NORMAL_CLEARING")
		}, "ANSWERED answered 20 ring 16 talk 20 bill 25 NORMAL_CLEARING [AGENT 10, TRUNK 25, AGENT 10]",
			"30 phone RELEASED, 31 colleague RINGING, 35 colleague ESTABLISHED, 45 colleague RELEASED, 45 trunk RELEASED"},
		// The customer's first conversation stays answered, and the second
		// counts from its own answer.
		{"a transfer to an outside number that sends early media", func(k *placedCall) {
			next := uuid.NewString()
			k.leg(next, "next", map[string]string{"variable_aicc_call_id": k.callID.String(),
				"Caller-Destination-Number": second, "Caller-Context": "aicc"})
			k.unbridge(30, k.phone, k.trunk)
			k.hangup(30, k.phone, "NORMAL_CLEARING")
			k.create(30, next, nil)
			k.bridge(32, 32, k.trunk, next)
			k.answer(40, next)
			k.unbridge(45, k.trunk, next)
			k.hangup(45, next, "NORMAL_CLEARING")
			k.hangup(45, k.trunk, "NORMAL_CLEARING")
		}, "ANSWERED answered 20 ring 16 talk 15 bill 25 NORMAL_CLEARING [AGENT 10, TRUNK 25, TRUNK 5]",
			"30 phone RELEASED, 40 next ESTABLISHED, 45 next RELEASED, 45 trunk RELEASED"},
		{"a transfer to an outside number that sends early media and is busy", func(k *placedCall) {
			next := uuid.NewString()
			k.leg(next, "next", map[string]string{"variable_aicc_call_id": k.callID.String(),
				"Caller-Destination-Number": second, "Caller-Context": "aicc"})
			k.unbridge(30, k.phone, k.trunk)
			k.hangup(30, k.phone, "NORMAL_CLEARING")
			k.create(30, next, nil)
			k.bridge(32, 32, k.trunk, next)
			k.unbridge(40, k.trunk, next)
			k.hangup(40, next, "USER_BUSY")
			k.hangup(40, k.trunk, "NORMAL_CLEARING")
		}, "ANSWERED answered 20 ring 16 talk 10 bill 20 NORMAL_CLEARING [AGENT 10, TRUNK 20, TRUNK 0 did not answer]",
			"30 phone RELEASED, 40 next RELEASED, 40 trunk RELEASED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			eachWayToPlace(t, func(t *testing.T, isHandDialed bool) {
				k := newPlacedCall(t, isHandDialed)
				k.dial()
				k.ring(4)
				k.pickUp(20)
				tc.call(k)
				k.check(tc.wantCDR, "0 phone DIALING, 20 phone ESTABLISHED, 20 trunk ESTABLISHED, "+tc.wantAfter)

				k = newPlacedCall(t, isHandDialed)
				k.dial()
				k.rang[k.trunk] = 4
				k.pickUp(20)
				k.bridge(20, 20, k.phone, k.trunk)
				tc.call(k)
				k.check(tc.wantCDR, "0 phone DIALING, 20 trunk ESTABLISHED, 20 phone ESTABLISHED, "+tc.wantAfter)
			})
		})
	}
}

// An answer whose event was lost is found: on the reconnect while the two talk,
// and otherwise on the legs' own hangups. The row has the switch's answer time.
func TestALostAnswerIsFound(t *testing.T) {
	t.Parallel()
	const (
		row      = "ANSWERED answered 20 ring 16 talk 10 bill 10 NORMAL_CLEARING [TRUNK 10]"
		released = ", 30 trunk RELEASED, 30 phone RELEASED"
	)
	for _, tc := range []struct {
		name      string
		call      func(k *placedCall)
		wantParty string
	}{
		{"on a reconnect while they talk", func(k *placedCall) {
			k.adopt(25, k.phone, k.trunk)
			if got := k.states(); got != "phone TALKING, trunk TALKING" {
				k.t.Errorf("after the reconnect the legs are %s", got)
			}
			k.end(30, k.trunk, "NORMAL_CLEARING", "NORMAL_CLEARING")
		}, "0 phone DIALING, 25 phone ESTABLISHED, 25 trunk ESTABLISHED" + released},
		// A leg the process holds needs no stamp to be known for its own.
		{"on a reconnect that reads no call id", func(k *placedCall) {
			delete(k.vars[k.phone], "variable_aicc_call_id")
			delete(k.vars[k.trunk], "variable_aicc_call_id")
			k.adopt(25, k.phone, k.trunk)
			k.end(30, k.trunk, "NORMAL_CLEARING", "NORMAL_CLEARING")
		}, "0 phone DIALING, 25 phone ESTABLISHED, 25 trunk ESTABLISHED" + released},
		// The link stayed up, and only the event was dropped.
		{"on a check of the agent's legs", func(k *placedCall) {
			k.checkLegs(25, nil)
			if got := k.states(); got != "phone TALKING, trunk TALKING" {
				k.t.Errorf("after the check the legs are %s", got)
			}
			k.checkLegs(26, nil)
			k.end(30, k.trunk, "NORMAL_CLEARING", "NORMAL_CLEARING")
		}, "0 phone DIALING, 25 phone ESTABLISHED, 25 trunk ESTABLISHED" + released},
		// The conversation is over by then, and no event says it is up.
		{"on the hangup", func(k *placedCall) {
			k.end(30, k.trunk, "NORMAL_CLEARING", "NORMAL_CLEARING")
		}, "0 phone DIALING" + released},
		{"on the hangup, the agent's first", func(k *placedCall) {
			k.end(30, k.phone, "NORMAL_CLEARING", "NORMAL_CLEARING")
		}, "0 phone DIALING, 30 phone RELEASED, 30 trunk RELEASED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			eachWayToPlace(t, func(t *testing.T, isHandDialed bool) {
				k := newPlacedCall(t, isHandDialed)
				k.dial()
				k.ring(4)
				k.answered[k.trunk] = 20
				if isHandDialed {
					k.answered[k.phone] = 20
				}
				tc.call(k)
				k.check(row, tc.wantParty)
				if len(k.agents.began) != 1 {
					t.Errorf("after-call work began %d times, want once", len(k.agents.began))
				}
			})
		})
	}
}

// The far leg's creation was lost as well, so its answer has no call to go to.
// The check puts the leg on the call, with a call id on it or without.
func TestAFarLegNeverHeardOfIsFoundOnceItHasAnswered(t *testing.T) {
	t.Parallel()
	ringing := func(t *testing.T, isHandDialed bool) *placedCall {
		k := newPlacedCall(t, isHandDialed)
		k.create(0, k.phone, nil)
		if !isHandDialed {
			k.answer(1, k.phone)
		}
		k.created[k.trunk] = 1
		k.ring(4)
		return k
	}
	for _, tc := range []struct {
		name  string
		hasID bool
	}{{"with the call's id", true}, {"with no call id", false}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			eachWayToPlace(t, func(t *testing.T, isHandDialed bool) {
				k := ringing(t, isHandDialed)
				if !tc.hasID {
					delete(k.vars[k.trunk], "variable_aicc_call_id")
				}
				k.checkLegs(10, nil)
				if got := k.states(); got != "phone DIALING" {
					t.Errorf("before the answer the legs are %s", got)
				}
				k.pickUp(20)
				k.checkLegs(25, nil)
				if got := k.states(); got != "phone TALKING, trunk TALKING" {
					t.Errorf("after the check the legs are %s", got)
				}
				k.end(30, k.trunk, "NORMAL_CLEARING", "NORMAL_CLEARING")
				if cdr, _ := k.result(); cdr != "ANSWERED answered 20 ring 16 talk 10 bill 10 NORMAL_CLEARING [TRUNK 10]" {
					t.Errorf("CDR %s", cdr)
				}
			})
		})
	}

	// What the check read is old by the time it acts on it.
	t.Run("the call ends as the leg is read", func(t *testing.T) {
		t.Parallel()
		eachWayToPlace(t, func(t *testing.T, isHandDialed bool) {
			k := ringing(t, isHandDialed)
			k.pickUp(20)
			k.checkLegs(25, func() { k.end(25, k.trunk, "NORMAL_CLEARING", "NORMAL_CLEARING") })
			// The call leaves the registry after it is reported finished.
			waitFor(t, func() bool { return k.registry.Count() == 0 })
		})
	})
	t.Run("the bridge was over before the answer", func(t *testing.T) {
		t.Parallel()
		eachWayToPlace(t, func(t *testing.T, isHandDialed bool) {
			k := ringing(t, isHandDialed)
			k.unbridge(10, k.phone, k.trunk)
			k.answered[k.trunk] = 20
			k.checkLegs(25, nil)
			if got := k.states(); got != "phone DIALING" {
				t.Errorf("the legs are %s", got)
			}
		})
	})
}

// A reconnect during early media adopts what it did not hear of and takes
// nobody for answered.
func TestACallReadFromTheSwitchDuringEarlyMediaWaitsForItsAnswer(t *testing.T) {
	t.Parallel()
	const row = "ANSWERED answered 20 ring 16 talk 10 bill 10 NORMAL_CLEARING [TRUNK 10]"
	for _, tc := range []struct {
		name      string
		call      func(k *placedCall)
		wantParty string
	}{
		{"after a restart", func(k *placedCall) {
			k.dial()
			k.ring(4)
			k.start()
			k.adopt(10, k.phone, k.trunk)
		}, "10 phone DIALING"},
		// Only the far leg is new to the process, so only its dump is replayed.
		{"after a reconnect that finds the far leg", func(k *placedCall) {
			k.create(0, k.phone, nil)
			if !k.isHandDialed {
				k.answer(1, k.phone)
			}
			k.created[k.trunk], k.rang[k.trunk] = 1, 4
			k.peer[k.phone], k.peer[k.trunk] = k.trunk, k.phone
			k.bridgedAt[k.phone], k.bridgedAt[k.trunk] = 4, 4
			k.adopt(10, k.phone, k.trunk)
		}, "0 phone DIALING"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			eachWayToPlace(t, func(t *testing.T, isHandDialed bool) {
				k := newPlacedCall(t, isHandDialed)
				tc.call(k)
				if got := k.states(); got != "phone DIALING, trunk RINGING" {
					t.Errorf("the adopted legs are %s", got)
				}
				k.pickUp(20)
				k.end(30, k.trunk, "NORMAL_CLEARING", "NORMAL_CLEARING")
				k.check(row, tc.wantParty+", 20 phone ESTABLISHED, 20 trunk ESTABLISHED, 30 trunk RELEASED, 30 phone RELEASED")
			})
		})
	}

	// The customer answered while the process was down: the bridge is older than
	// the conversation.
	t.Run("after a restart that missed the answer", func(t *testing.T) {
		t.Parallel()
		eachWayToPlace(t, func(t *testing.T, isHandDialed bool) {
			k := newPlacedCall(t, isHandDialed)
			k.dial()
			k.ring(4)
			k.pickUp(20)
			k.start()
			k.adopt(25, k.phone, k.trunk)
			k.end(30, k.trunk, "NORMAL_CLEARING", "NORMAL_CLEARING")
			k.check(row, "25 phone DIALING, 25 trunk ESTABLISHED, 25 phone ESTABLISHED, 30 trunk RELEASED, 30 phone RELEASED")
		})
	})
}

// Controls: the calls whose far end answers before the bridge, with the bridge
// saying what the switch copied before that answer. They are as they were.
func TestACallBridgedAtItsAnswerIsUnchanged(t *testing.T) {
	t.Parallel()
	const near, far = "near-chan", "far-chan"
	bot := map[string]string{"variable_aicc_did": "95012", "Caller-Destination-Number": "95012", "Caller-Context": "public"}
	for _, tc := range []struct {
		name          string
		nearVars      map[string]string
		nearDirection string
		farVars       map[string]string
		nearHangup    map[string]string
		isQueued      bool
		wantType      events.CallType
		wantTalk      int
		wantBot       int
		wantBill      int
		wantRing      int
	}{
		{name: "an inbound queue call", nearDirection: "inbound", isQueued: true,
			farVars:  map[string]string{"variable_dialed_user": agentExtension, "variable_cc_member_session_uuid": near},
			wantType: events.CallTypeInbound, wantTalk: 20, wantBill: 29, wantRing: 5},
		{name: "extension to extension", nearDirection: "inbound",
			nearVars: map[string]string{"variable_aicc_extension": agentExtension, "Caller-Context": "aicc"},
			farVars: map[string]string{"variable_dialed_user": otherExtension, "variable_aicc_parent_channel": near,
				"Caller-Context": "aicc"},
			wantType: events.CallTypeInternal, wantTalk: 20, wantRing: 5},
		{name: "an inbound call the bot takes", nearDirection: "inbound", nearVars: bot, farVars: bot,
			nearHangup: map[string]string{"variable_aicc_bot_started": "1"},
			wantType:   events.CallTypeInbound, wantBot: 20, wantBill: 29},
		{name: "an AI outbound call", nearDirection: "outbound",
			nearVars: map[string]string{"variable_aicc_did": "95012", "variable_aicc_placed_by": PlacedByDialAI,
				"Caller-Destination-Number": outsideNumber, "variable_aicc_call_type": "OUTBOUND"},
			farVars: bot, nearHangup: map[string]string{"variable_aicc_bot_started": "1"},
			wantType: events.CallTypeOutbound, wantBot: 20, wantBill: 29},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			registry := NewRegistry(nullPublisher{})
			t.Cleanup(registry.Shutdown)
			finished := &finishedCollector{}
			registry.OnCallFinished = finished.add
			c := NewCoordinator(registry, nil, twoAgents{}, nullPublisher{})
			callID := uuid.Must(uuid.NewV7())
			id := map[string]string{"variable_aicc_call_id": callID.String()}
			nearVars, farVars := merged(id, tc.nearVars), merged(id, tc.farVars)
			send := func(sec int, event, channel, direction string, vars map[string]string) {
				t.Helper()
				c.Handle(t.Context(), raw(event, channel, direction, stampedAt(sec, vars)))
			}
			send(0, "CHANNEL_CREATE", near, tc.nearDirection, nearVars)
			send(1, "CHANNEL_ANSWER", near, tc.nearDirection, nearVars)
			if tc.isQueued {
				ev := SwitchEvent{Kind: KindQueueMemberJoined, OccurredAt: at(2), ChannelID: near,
					MemberChannelID: near, Queue: "support", JoinedAt: at(2)}
				c.Handle(t.Context(), ev)
			}
			send(5, "CHANNEL_CREATE", far, "outbound", farVars)
			send(10, "CHANNEL_ANSWER", far, "outbound", farVars)
			send(10, "CHANNEL_BRIDGE", near, tc.nearDirection, merged(nearVars, map[string]string{
				"Other-Leg-Unique-ID": far, "Other-Leg-Channel-Answered-Time": "0"}))
			snap, err := registry.Snapshot(callID)
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range snap.Parties {
				if p.State != PartyTalking {
					t.Errorf("%s is %s after the bridge, want TALKING", p.ChannelID, p.State)
				}
			}
			answered := func(sec int) map[string]string {
				return map[string]string{"Caller-Channel-Answered-Time": micros(sec, true)}
			}
			send(30, "CHANNEL_UNBRIDGE", near, tc.nearDirection, merged(nearVars, map[string]string{"Other-Leg-Unique-ID": far}))
			send(30, "CHANNEL_HANGUP_COMPLETE", far, "outbound", merged(farVars, answered(10)))
			send(30, "CHANNEL_HANGUP_COMPLETE", near, tc.nearDirection, merged(nearVars, tc.nearHangup, answered(1)))
			waitFor(t, func() bool { return len(finished.all()) == 1 })
			row := newAssembler(t, &memoryLedger{}, staticQueues{"support": uuid.Must(uuid.NewV7())}).
				assemble(t.Context(), finished.all()[0])
			if row.Status != store.CDRStatusAnswered || row.CallType != string(tc.wantType) {
				t.Errorf("%s %s, want %s ANSWERED", row.CallType, row.Status, tc.wantType)
			}
			if row.TalkSec != tc.wantTalk || row.BotSec != tc.wantBot || row.BillSec != tc.wantBill || row.RingSec != tc.wantRing {
				t.Errorf("talk %d bot %d bill %d ring %d, want %d %d %d %d", row.TalkSec, row.BotSec, row.BillSec, row.RingSec,
					tc.wantTalk, tc.wantBot, tc.wantBill, tc.wantRing)
			}
		})
	}
}
