// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// checkCDREventAgrees holds the CALL_CDR payload the call's actor publishes
// for a snapshot (callCDRPayload) to the CDR row made from the same snapshot:
// one answeredAt, or none in either. On the wire the payload never carries the
// zero time. Every table that assembles a row runs it (assemblerUnderTest,
// finishCall).
func checkCDREventAgrees(t testing.TB, snap Snapshot, cdr store.CDR) {
	t.Helper()
	endedAt := cdr.EndedAt
	if snap.EndedAt != nil {
		endedAt = *snap.EndedAt
	}
	payload := callCDRPayload(snap, endedAt)
	checkCDRPayloadMatchesRow(t, payload, cdr)
	checkCDRPayloadOnTheWire(t, payload, !cdr.AnsweredAt.IsZero())
}

// checkCDRPayloadMatchesRow compares a CALL_CDR payload's answeredAt with a
// row's.
func checkCDRPayloadMatchesRow(t testing.TB, payload map[string]any, cdr store.CDR) {
	t.Helper()
	got, has := payload["answeredAt"]
	switch {
	case has && cdr.AnsweredAt.IsZero():
		t.Errorf("CALL_CDR answeredAt = %v, but the CDR has none", got)
	case !has && !cdr.AnsweredAt.IsZero():
		t.Errorf("CALL_CDR has no answeredAt, but the CDR's is %v", cdr.AnsweredAt)
	case has:
		if at, ok := got.(time.Time); !ok || !at.Equal(cdr.AnsweredAt) {
			t.Errorf("CALL_CDR answeredAt = %v, the CDR's is %v", got, cdr.AnsweredAt)
		}
	}
}

// checkCDRPayloadOnTheWire marshals a CALL_CDR payload as the stream sends it:
// answeredAt is there exactly when one is wanted, endedAt always, and the zero
// time never. It only reports (Errorf): a table may call it with a parent test
// from inside a parallel subtest.
func checkCDRPayloadOnTheWire(t testing.TB, payload map[string]any, wantAnswer bool) {
	t.Helper()
	wire, err := json.Marshal(payload)
	if err != nil {
		t.Errorf("marshal the CALL_CDR payload: %v", err)
		return
	}
	if bytes.Contains(wire, []byte("0001-01-01")) {
		t.Errorf("CALL_CDR payload on the wire carries the zero time: %s", wire)
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(wire, &keys); err != nil {
		t.Errorf("unmarshal the CALL_CDR payload: %v", err)
		return
	}
	if _, has := keys["answeredAt"]; has != wantAnswer {
		t.Errorf("answeredAt on the wire = %v, want %v: %s", has, wantAnswer, wire)
	}
	if _, has := keys["endedAt"]; !has {
		t.Errorf("CALL_CDR payload has no endedAt: %s", wire)
	}
}

// cdrEventLeg is one leg of a call played through a registry's actor. The
// first leg of a call is its originator.
type cdrEventLeg struct {
	channelID, number string
	// extension is the phone the leg is at when it is one of ours: on the
	// originator, what makes the call agent-placed.
	extension string
	agentID   *uuid.UUID
	isBotLeg  bool
	createdAt time.Time
}

// playedCall is what a call that ended through its actor left behind: the
// CALL_CDR it published and the final snapshot it handed to OnCallFinished.
type playedCall struct {
	event events.Event
	snap  Snapshot
}

// cdrEventRig is a registry whose finished calls are caught: the event stream
// in pub, each final snapshot on finished. One call per rig finishes.
type cdrEventRig struct {
	registry *Registry
	pub      *capturingPublisher
	finished chan Snapshot
}

func newCDREventRig(t *testing.T) *cdrEventRig {
	t.Helper()
	pub := &capturingPublisher{}
	rig := &cdrEventRig{registry: NewRegistry(pub), pub: pub, finished: make(chan Snapshot, 1)}
	rig.registry.OnCallFinished = func(s Snapshot) { rig.finished <- s }
	t.Cleanup(rig.registry.Shutdown)
	return rig
}

// start creates a call holding the given legs, each bound to it.
func (r *cdrEventRig) start(t *testing.T, callID uuid.UUID, callType events.CallType, isMinted bool, legs ...cdrEventLeg) {
	t.Helper()
	if _, err := r.registry.CreateCall(t.Context(), callID, callType, "en", isMinted, legs[0].createdAt); err != nil {
		t.Fatal(err)
	}
	if err := r.registry.Do(callID, func(call *Call) {
		for _, leg := range legs {
			p := call.AddParty(leg.channelID, leg.number, leg.createdAt)
			p.ExtensionNumber = leg.extension
			p.AgentID = leg.agentID
			p.IsBotLeg = leg.isBotLeg
		}
	}); err != nil {
		t.Fatal(err)
	}
	for _, leg := range legs {
		if err := r.registry.BindChannel(leg.channelID, callID); err != nil {
			t.Fatal(err)
		}
	}
}

// play dispatches switch events in the order the switch reported them.
func (r *cdrEventRig) play(t *testing.T, evs ...SwitchEvent) {
	t.Helper()
	for _, ev := range evs {
		if !r.registry.Dispatch(ev) {
			t.Fatalf("%s on %s reached no call", ev.Kind, ev.ChannelID)
		}
	}
}

// ended waits for the call to finish and returns what it published. The actor
// publishes CALL_CDR before it hands the snapshot on, from one goroutine, so
// the event is there once the snapshot is.
func (r *cdrEventRig) ended(t *testing.T, callID uuid.UUID) playedCall {
	t.Helper()
	var snap Snapshot
	select {
	case snap = <-r.finished:
	case <-time.After(5 * time.Second):
		t.Fatal("the call never finished")
	}
	var cdrs []events.Event
	for _, ev := range r.pub.all() {
		if ev.Type == events.TypeCallCDR {
			cdrs = append(cdrs, ev)
		}
	}
	if len(cdrs) != 1 {
		t.Fatalf("%d CALL_CDR events, want 1", len(cdrs))
	}
	if cdrs[0].CallID == nil || *cdrs[0].CallID != callID || snap.CallID != callID {
		t.Fatalf("CALL_CDR for %v and snapshot of %s, want both for %s", cdrs[0].CallID, snap.CallID, callID)
	}
	return playedCall{event: cdrs[0], snap: snap}
}

// rowWriter says who writes a played call's ledger row (CDRAssembler.CallFinished).
type rowWriter int

const (
	// storedHere: this path writes the row, which is compared too.
	storedHere rowWriter = iota
	// storedByBot: a call the bot kept is the bot's to write; only the row
	// assembled from the snapshot is compared.
	storedByBot
)

// checkPlayed holds a played call's CALL_CDR to want (nil: answeredAt absent),
// in the payload and on the wire, and to the CDR made from the call's final
// snapshot: the row assembled from it and, when this path writes one, the row
// it stores.
func checkPlayed(t *testing.T, played playedCall, want *time.Time, writer rowWriter) {
	t.Helper()
	payload := played.event.Payload
	got, has := payload["answeredAt"]
	switch {
	case want == nil && has:
		t.Errorf("CALL_CDR answeredAt = %v, want the key absent", got)
	case want != nil && !has:
		t.Errorf("CALL_CDR has no answeredAt, want %v", *want)
	case want != nil:
		if at, ok := got.(time.Time); !ok || !at.Equal(*want) {
			t.Errorf("CALL_CDR answeredAt = %v, want %v", got, *want)
		}
	}
	if endedAt, ok := payload["endedAt"].(time.Time); !ok || played.snap.EndedAt == nil || !endedAt.Equal(*played.snap.EndedAt) {
		t.Errorf("CALL_CDR endedAt = %v, want the call's end %v", payload["endedAt"], played.snap.EndedAt)
	}
	checkCDRPayloadOnTheWire(t, payload, want != nil)

	cdr := newAssembler(t, &memoryLedger{}, staticQueues{}).assemble(t.Context(), played.snap)
	checkCDRPayloadMatchesRow(t, payload, cdr)
	rows := finishCall(t, played.snap)
	wantRows := 0
	if writer == storedHere {
		wantRows = 1
	}
	if len(rows) != wantRows {
		t.Fatalf("this path stored %d rows, want %d", len(rows), wantRows)
	}
	for _, row := range rows {
		checkCDRPayloadMatchesRow(t, payload, row)
	}
}

func answerAt(channelID string, at time.Time) SwitchEvent {
	return SwitchEvent{Kind: KindChannelAnswer, ChannelID: channelID, OccurredAt: at}
}

func bridgeAt(channelID, otherChannelID string, at time.Time) SwitchEvent {
	return SwitchEvent{Kind: KindChannelBridge, ChannelID: channelID, OtherChannelID: otherChannelID, OccurredAt: at}
}

func unbridgeAt(channelID, otherChannelID string, at time.Time) SwitchEvent {
	return SwitchEvent{Kind: KindChannelUnbridge, ChannelID: channelID, OtherChannelID: otherChannelID, OccurredAt: at}
}

func hangupAt(channelID, cause string, at time.Time) SwitchEvent {
	return SwitchEvent{Kind: KindChannelHangup, ChannelID: channelID, HangupCause: cause, OccurredAt: at}
}

var (
	agent1001 = uuid.MustParse("00000000-0000-0000-0000-000000001001")
	agent1002 = uuid.MustParse("00000000-0000-0000-0000-000000001002")
)

// The placing phone: an agent's own leg, created at the click. The switch
// auto-answers it 0.3 to 1.2 s later, never at the instant it was created.
func placingLeg() cdrEventLeg {
	return cdrEventLeg{channelID: "phone-1001", number: "1001", extension: "1001", agentID: &agent1001, createdAt: at(0)}
}

// CALL_CDR's answeredAt is the CDR's answeredAt, sent from the call's actor.
// It used to be the earliest answer of any leg, which on an agent-placed call
// is the agent's own phone picking up: an answer on a call to a queue nobody
// took, the phone's instead of the callee's or the bot's, and the zero time
// (0001-01-01T00:00:00Z) when the placing phone itself refused the call. The
// shapes the issue reproduced on the demo stack, and the ones that must not
// move (#832).
func TestTheCDREventCarriesTheCDRsAnswer(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		callType events.CallType
		legs     []cdrEventLeg
		bot      BotShare
		events   []SwitchEvent
		want     *time.Time
		writer   rowWriter
	}{
		{
			name:     "click-to-dial to a queue nobody answered: no answeredAt",
			callType: events.CallTypeInternal,
			legs: []cdrEventLeg{
				placingLeg(),
				// The queue offered the call to 1002, whose phone rang out.
				{channelID: "phone-1002", number: "1002", extension: "1002", agentID: &agent1002, createdAt: at(2)},
			},
			events: []SwitchEvent{
				answerAt("phone-1001", atMs(700)),
				{Kind: KindQueueMemberJoined, ChannelID: "phone-1001", Queue: "support", OccurredAt: atMs(800), JoinedAt: atMs(800)},
				hangupAt("phone-1002", "ORIGINATOR_CANCEL", at(12)),
				{Kind: KindQueueMemberLeft, ChannelID: "phone-1001", Queue: "support", OccurredAt: at(12),
					JoinedAt: atMs(800), LeftAt: at(12), Cause: "Cancel"},
				hangupAt("phone-1001", "NORMAL_CLEARING", at(12)),
			},
		},
		{
			name:     "click-to-dial to a bot number the bot answered: the bot leg's answer",
			callType: events.CallTypeOutbound,
			legs: []cdrEventLeg{
				placingLeg(),
				{channelID: "bot", number: "95001", isBotLeg: true, createdAt: atMs(650)},
			},
			bot: BotShare{DID: "95001", IsSessionStarted: true},
			events: []SwitchEvent{
				answerAt("phone-1001", atMs(600)),
				answerAt("bot", atMs(1500)),
				bridgeAt("phone-1001", "bot", atMs(1500)),
				hangupAt("bot", "NORMAL_CLEARING", at(40)),
				hangupAt("phone-1001", "NORMAL_CLEARING", at(40)),
			},
			want: atMsPtr(1500),
		},
		{
			name:     "click-to-dial to an extension that answered: the callee's answer",
			callType: events.CallTypeInternal,
			legs: []cdrEventLeg{
				placingLeg(),
				{channelID: "phone-1002", number: "1002", extension: "1002", agentID: &agent1002, createdAt: at(1)},
			},
			events: []SwitchEvent{
				answerAt("phone-1001", atMs(900)),
				answerAt("phone-1002", at(6)),
				bridgeAt("phone-1001", "phone-1002", at(6)),
				hangupAt("phone-1002", "NORMAL_CLEARING", at(46)),
				hangupAt("phone-1001", "NORMAL_CLEARING", at(46)),
			},
			want: atPtr(6),
		},
		{
			name:     "the placing phone rejects the call (486): no answeredAt, never the zero time",
			callType: events.CallTypeInternal,
			legs:     []cdrEventLeg{placingLeg()},
			events: []SwitchEvent{
				{Kind: KindChannelHangup, ChannelID: "phone-1001", HangupCause: causeUserBusy, SIPStatus: 486, OccurredAt: atMs(300)},
			},
		},
		{
			name:     "unchanged: an inbound caller answered, then abandoned in a queue: the caller's answer",
			callType: events.CallTypeInbound,
			legs: []cdrEventLeg{
				{channelID: "caller", number: "13800138000", createdAt: at(0)},
				{channelID: "bot", number: "95001", isBotLeg: true, createdAt: atMs(500)},
			},
			bot: BotShare{DID: "95001", Sec: 8, IsStamped: true, IsSessionStarted: true},
			events: []SwitchEvent{
				answerAt("caller", atMs(400)),
				answerAt("bot", atMs(1500)),
				bridgeAt("caller", "bot", atMs(1500)),
				unbridgeAt("caller", "bot", at(10)),
				hangupAt("bot", "NORMAL_CLEARING", at(10)),
				{Kind: KindQueueMemberJoined, ChannelID: "caller", Queue: "support", OccurredAt: at(10), JoinedAt: at(10)},
				{Kind: KindQueueMemberLeft, ChannelID: "caller", Queue: "support", OccurredAt: at(26),
					JoinedAt: at(10), LeftAt: at(26), Cause: "Cancel"},
				hangupAt("caller", "NORMAL_CLEARING", at(26)),
			},
			want: atMsPtr(400),
		},
		{
			name:     "unchanged: an AI outbound call the customer answered and the bot kept: the customer's answer",
			callType: events.CallTypeOutbound,
			legs: []cdrEventLeg{
				{channelID: "customer", number: "18688886666", createdAt: at(0)},
				{channelID: "bot", number: "95099", isBotLeg: true, createdAt: atMs(1200)},
			},
			bot: BotShare{DID: "95099", IsSessionStarted: true},
			events: []SwitchEvent{
				answerAt("customer", atMs(1100)),
				answerAt("bot", atMs(1350)),
				bridgeAt("customer", "bot", atMs(1350)),
				hangupAt("customer", "NORMAL_CLEARING", at(40)),
				hangupAt("bot", "NORMAL_CLEARING", at(40)),
			},
			want:   atMsPtr(1100),
			writer: storedByBot,
		},
		{
			name:     "unchanged: an AI outbound call the customer answered and the bot handed to 1002: the customer's answer",
			callType: events.CallTypeOutbound,
			legs: []cdrEventLeg{
				{channelID: "customer", number: "18688886666", createdAt: at(0)},
				{channelID: "bot", number: "95099", isBotLeg: true, createdAt: atMs(1200)},
				{channelID: "phone-1002", number: "1002", extension: "1002", agentID: &agent1002, createdAt: at(30)},
			},
			bot: BotShare{DID: "95099", Sec: 28, IsStamped: true, IsSessionStarted: true},
			events: []SwitchEvent{
				answerAt("customer", atMs(1100)),
				answerAt("bot", atMs(1350)),
				bridgeAt("customer", "bot", atMs(1350)),
				unbridgeAt("customer", "bot", at(30)),
				hangupAt("bot", "NORMAL_CLEARING", at(30)),
				answerAt("phone-1002", at(33)),
				bridgeAt("customer", "phone-1002", at(33)),
				hangupAt("customer", "NORMAL_CLEARING", at(60)),
				hangupAt("phone-1002", "NORMAL_CLEARING", at(60)),
			},
			want: atMsPtr(1100),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rig := newCDREventRig(t)
			callID := uuid.Must(uuid.NewV7())
			rig.start(t, callID, tc.callType, true, tc.legs...)
			if err := rig.registry.Do(callID, func(call *Call) { call.Bot = tc.bot }); err != nil {
				t.Fatal(err)
			}
			rig.play(t, tc.events...)
			checkPlayed(t, rig.ended(t, callID), tc.want, tc.writer)
		})
	}
}

// What a real switch produces besides the tidy shapes: a placing phone
// answered by hand seconds after the click, and a far end that answers at the
// same switch timestamp as the placer (#832).
func TestTheCDREventSurvivesMessyAnswers(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		callType events.CallType
		legs     []cdrEventLeg
		events   []SwitchEvent
		want     *time.Time
	}{
		{
			name:     "the placing phone answers 4.7 s after its leg is created, then 1002 answers",
			callType: events.CallTypeInternal,
			legs: []cdrEventLeg{
				placingLeg(),
				{channelID: "phone-1002", number: "1002", extension: "1002", agentID: &agent1002, createdAt: atMs(4800)},
			},
			events: []SwitchEvent{
				answerAt("phone-1001", atMs(4700)),
				answerAt("phone-1002", at(9)),
				bridgeAt("phone-1001", "phone-1002", at(9)),
				hangupAt("phone-1002", "NORMAL_CLEARING", at(30)),
				hangupAt("phone-1001", "NORMAL_CLEARING", at(30)),
			},
			want: atPtr(9),
		},
		{
			name:     "the placing phone answers 5.2 s after its leg is created, and the bot never does",
			callType: events.CallTypeOutbound,
			legs: []cdrEventLeg{
				placingLeg(),
				{channelID: "bot", number: "95001", isBotLeg: true, createdAt: atMs(5300)},
			},
			events: []SwitchEvent{
				answerAt("phone-1001", atMs(5200)),
				hangupAt("bot", "ORIGINATOR_CANCEL", at(8)),
				hangupAt("phone-1001", "NORMAL_CLEARING", at(8)),
			},
		},
		{
			name:     "the bot answers at the placer's own switch timestamp",
			callType: events.CallTypeOutbound,
			legs: []cdrEventLeg{
				placingLeg(),
				{channelID: "bot", number: "95001", isBotLeg: true, createdAt: atMs(800)},
			},
			events: []SwitchEvent{
				answerAt("phone-1001", atMs(800)),
				answerAt("bot", atMs(800)),
				bridgeAt("phone-1001", "bot", atMs(800)),
				hangupAt("bot", "NORMAL_CLEARING", at(20)),
				hangupAt("phone-1001", "NORMAL_CLEARING", at(20)),
			},
			want: atMsPtr(800),
		},
		{
			// A keypad dial: the switch answers the placer at the bridge, the
			// instant the callee answers.
			name:     "the callee answers at the placer's own switch timestamp",
			callType: events.CallTypeInternal,
			legs: []cdrEventLeg{
				placingLeg(),
				{channelID: "phone-1002", number: "1002", extension: "1002", agentID: &agent1002, createdAt: atMs(200)},
			},
			events: []SwitchEvent{
				answerAt("phone-1002", at(6)),
				answerAt("phone-1001", at(6)),
				bridgeAt("phone-1001", "phone-1002", at(6)),
				hangupAt("phone-1001", "NORMAL_CLEARING", at(20)),
				hangupAt("phone-1002", "NORMAL_CLEARING", at(20)),
			},
			want: atPtr(6),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rig := newCDREventRig(t)
			callID := uuid.Must(uuid.NewV7())
			rig.start(t, callID, tc.callType, true, tc.legs...)
			rig.play(t, tc.events...)
			checkPlayed(t, rig.ended(t, callID), tc.want, storedHere)
		})
	}
}

// Two calls becoming one, with the kept call's first party an agent's leg. The
// originator is decided by role after the merge (normalizeOriginator), never
// by position, and both the row and the event read it the same way (#832).
func TestTheCDREventOfAMergedCallReadsTheKeptOriginator(t *testing.T) {
	t.Parallel()

	t.Run("click-to-dial: the placing phone kept, the callee's call absorbed", func(t *testing.T) {
		t.Parallel()
		rig := newCDREventRig(t)
		c := NewCoordinator(rig.registry, nil, oneAgent{}, nullPublisher{})
		kept, absorbed := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
		rig.start(t, kept, events.CallTypeInternal, true, placingLeg())
		rig.start(t, absorbed, events.CallTypeInternal, false,
			cdrEventLeg{channelID: "phone-1002", number: "1002", extension: "1002", agentID: &agent1002, createdAt: at(1)})
		rig.play(t, answerAt("phone-1001", atMs(700)), answerAt("phone-1002", at(5)))

		c.merge(t.Context(), kept, absorbed)
		rig.play(t,
			bridgeAt("phone-1001", "phone-1002", at(5)),
			hangupAt("phone-1002", "NORMAL_CLEARING", at(40)),
			hangupAt("phone-1001", "NORMAL_CLEARING", at(40)),
		)

		played := rig.ended(t, kept)
		if o, _ := split(played.snap); o == nil || o.ChannelID != "phone-1001" {
			t.Fatalf("originator = %+v, want the placing phone", o)
		}
		checkPlayed(t, played, atPtr(5), storedHere)
	})

	t.Run("inbound: an agent's call kept, the earlier caller's call absorbed", func(t *testing.T) {
		t.Parallel()
		rig := newCDREventRig(t)
		c := NewCoordinator(rig.registry, nil, oneAgent{}, nullPublisher{})
		kept, absorbed := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
		// The agent's leg is first on the call that survives and carries an
		// extension: read by position, the call would be agent-placed and
		// billed from the agent's answer at 20 s.
		rig.start(t, kept, events.CallTypeInbound, true,
			cdrEventLeg{channelID: "phone-1002", number: "1002", extension: "1002", agentID: &agent1002, createdAt: at(18)})
		rig.start(t, absorbed, events.CallTypeInbound, false,
			cdrEventLeg{channelID: "caller", number: "13800138000", createdAt: at(0)})
		rig.play(t, answerAt("caller", atMs(400)), answerAt("phone-1002", at(20)))

		c.merge(t.Context(), kept, absorbed)
		rig.play(t,
			bridgeAt("caller", "phone-1002", at(20)),
			hangupAt("caller", "NORMAL_CLEARING", at(60)),
			hangupAt("phone-1002", "NORMAL_CLEARING", at(60)),
		)

		played := rig.ended(t, kept)
		if o, _ := split(played.snap); o == nil || o.ChannelID != "caller" {
			t.Fatalf("originator = %+v, want the caller", o)
		}
		checkPlayed(t, played, atMsPtr(400), storedHere)
	})
}

// A caller adopted after a restart: the switch says when they started, and the
// adoption restores their answer as that instant (adoptQueuedCaller). The
// event and the row both take it (#832).
func TestTheCDREventOfACallAdoptedAfterARestart(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name           string
		isTakenByAgent bool
	}{
		{name: "the caller abandons the queue"},
		{name: "an agent takes the caller", isTakenByAgent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			joined := time.Now().Add(-90 * time.Second).Truncate(time.Second).UTC()
			started := joined.Add(-19 * time.Second) // memberRow's system_epoch
			callID := uuid.Must(uuid.NewV7())

			c, pub := reconcileFixture(t, channelSaying(map[string]string{
				"aicc_call_id": callID.String(),
			}, map[string][]string{
				"support-en": {memberRow("support-en", "caller-1", "18688886669", joined, "Waiting")},
			}))
			finished := make(chan Snapshot, 1)
			c.registry.OnCallFinished = func(s Snapshot) { finished <- s }

			c.ReconcileWaiting(context.Background())
			if _, known := c.registry.CallForChannel("caller-1"); !known {
				t.Fatal("the queued caller was not adopted")
			}
			rig := &cdrEventRig{registry: c.registry, pub: pub, finished: finished}

			end := joined.Add(100 * time.Second)
			if tc.isTakenByAgent {
				if err := c.registry.Do(callID, func(call *Call) {
					p := call.AddParty("phone-1002", "1002", joined.Add(95*time.Second))
					p.ExtensionNumber, p.AgentID = "1002", &agent1002
				}); err != nil {
					t.Fatal(err)
				}
				if err := c.registry.BindChannel("phone-1002", callID); err != nil {
					t.Fatal(err)
				}
				rig.play(t,
					answerAt("phone-1002", joined.Add(96*time.Second)),
					bridgeAt("caller-1", "phone-1002", joined.Add(96*time.Second)),
					hangupAt("phone-1002", "NORMAL_CLEARING", end),
				)
			}
			rig.play(t, hangupAt("caller-1", "NORMAL_CLEARING", end))

			checkPlayed(t, rig.ended(t, callID), &started, storedHere)
		})
	}
}
