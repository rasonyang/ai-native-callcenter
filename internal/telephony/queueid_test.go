// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"context"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/events"
)

// queueAgents is the agent directory as the coordinator needs it, with the
// names the switch uses and the extensions legs are delivered to.
type queueAgents struct {
	byName      map[string]uuid.UUID
	byExtension map[string]uuid.UUID
}

func (a queueAgents) AgentAtExtension(ext string) (uuid.UUID, bool) {
	id, ok := a.byExtension[ext]
	return id, ok
}

func (a queueAgents) AgentByCallcenterName(name string) (uuid.UUID, bool) {
	id, ok := a.byName[name]
	return id, ok
}

func (queueAgents) SetOnCall(context.Context, uuid.UUID, bool, uuid.UUID)               {}
func (queueAgents) BeginAfterCallWork(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) {}
func (queueAgents) BenchForNoAnswer(context.Context, uuid.UUID)                         {}

// ccEvent builds a mod_callcenter event normalized as the switch sends it, at
// sec seconds into the call and carrying the given CC headers.
func ccEvent(action, queue, member string, sec int, extra map[string]string) SwitchEvent {
	return queueEvent(action, queue, member, merged(extra, map[string]string{
		"Event-Date-Timestamp": strconv.FormatInt(at(sec).UnixMicro(), 10),
	}))
}

func joinedHeaders(sec int) map[string]string {
	return map[string]string{"CC-Member-Joined-Time": strconv.FormatInt(at(sec).Unix(), 10)}
}

func snapshotOf(t *testing.T, registry *Registry, callID uuid.UUID) Snapshot {
	t.Helper()
	snap, err := registry.Snapshot(callID)
	if err != nil {
		t.Fatalf("snapshot %s: %v", callID, err)
	}
	return snap
}

// A call that joins queue A, is bridged to A's agent, is transferred to queue
// B and abandons there: the snapshot names each queue by id from the join, and
// names the agent its queue bridged the caller to until they move on (#308).
func TestTheQueueIdAndBridgedAgentFollowTheCallerThroughItsStays(t *testing.T) {
	t.Parallel()
	registry := NewRegistry(nullPublisher{})
	t.Cleanup(registry.Shutdown)
	a1 := uuid.Must(uuid.NewV7())
	agents := queueAgents{byName: map[string]uuid.UUID{"agent-a1": a1}}
	c := NewCoordinator(registry, nil, agents, nullPublisher{})
	c.AttachQueues(fakeQueues{})

	ctx := t.Context()
	callID := uuid.Must(uuid.NewV7())
	vars := map[string]string{"variable_aicc_call_id": callID.String()}
	c.Handle(ctx, raw("CHANNEL_CREATE", "caller", "inbound", stampedAt(0, vars)))
	c.Handle(ctx, raw("CHANNEL_ANSWER", "caller", "inbound", stampedAt(0, vars)))

	c.Handle(ctx, ccEvent("member-queue-start", "support-en", "caller", 2, nil))
	snap := snapshotOf(t, registry, callID)
	if snap.QueueID == nil || *snap.QueueID != supportEN.ID {
		t.Errorf("queueId after joining support-en = %v, want %s", snap.QueueID, supportEN.ID)
	}
	if snap.Queue.Name != "support-en" {
		t.Errorf("queue.name = %q, want support-en", snap.Queue.Name)
	}
	if snap.Queue.AgentID != nil {
		t.Errorf("queue.agentId after joining = %s, want absent until the queue bridges", *snap.Queue.AgentID)
	}

	bridged := joinedHeaders(2)
	bridged["CC-Agent"] = "agent-a1"
	c.Handle(ctx, ccEvent("bridge-agent-start", "support-en", "caller", 10, bridged))
	snap = snapshotOf(t, registry, callID)
	if snap.QueueID == nil || *snap.QueueID != supportEN.ID {
		t.Errorf("queueId after the bridge = %v, want support-en (%s)", snap.QueueID, supportEN.ID)
	}
	if snap.Queue.AgentID == nil || *snap.Queue.AgentID != a1 {
		t.Errorf("queue.agentId after the bridge = %v, want agent A1 (%s)", snap.Queue.AgentID, a1)
	}

	left := joinedHeaders(2)
	left["CC-Cause"] = "Terminated"
	left["CC-Member-Leaving-Time"] = strconv.FormatInt(at(20).Unix(), 10)
	c.Handle(ctx, ccEvent("member-queue-end", "support-en", "caller", 20, left))
	c.Handle(ctx, ccEvent("member-queue-start", "support-zh", "caller", 21, nil))
	snap = snapshotOf(t, registry, callID)
	if snap.QueueID == nil || *snap.QueueID != supportZH.ID {
		t.Errorf("queueId after transferring to support-zh = %v, want support-zh (%s)", snap.QueueID, supportZH.ID)
	}
	if snap.Queue.Name != "support-zh" {
		t.Errorf("queue.name after the transfer = %q, want support-zh", snap.Queue.Name)
	}
	if snap.Queue.AgentID != nil {
		t.Errorf("queue.agentId on the new stay = %s, want absent again", *snap.Queue.AgentID)
	}

	abandoned := joinedHeaders(21)
	abandoned["CC-Cause"] = "Cancel"
	abandoned["CC-Cancel-Reason"] = "BREAK_OUT"
	abandoned["CC-Member-Leaving-Time"] = strconv.FormatInt(at(30).Unix(), 10)
	c.Handle(ctx, ccEvent("member-queue-end", "support-zh", "caller", 30, abandoned))
	snap = snapshotOf(t, registry, callID)
	if snap.QueueID == nil || *snap.QueueID != supportZH.ID {
		t.Errorf("queueId after abandoning support-zh = %v, want support-zh (%s)", snap.QueueID, supportZH.ID)
	}
	if snap.Queue.Cause != "Cancel" || snap.Queue.CancelReason != "BREAK_OUT" {
		t.Errorf("queue after abandoning = %+v, want cause Cancel reason BREAK_OUT", snap.Queue)
	}
}

// An unknown queue name resolves to no identity: the join still records its
// stay, queueId stays empty, and the call goes on to its end and its CDR.
func TestAQueueIdStaysEmptyForAnUnknownQueue(t *testing.T) {
	t.Parallel()
	registry := NewRegistry(nullPublisher{})
	t.Cleanup(registry.Shutdown)
	c := NewCoordinator(registry, nil, queueAgents{}, nullPublisher{})
	c.AttachQueues(fakeQueues{})

	ledger := &memoryLedger{}
	assembler := newAssembler(t, ledger, staticQueues{"support-en": supportEN.ID})
	finished := &finishedCollector{}
	registry.OnCallFinished = func(snap Snapshot) {
		finished.add(snap)
		assembler.CallFinished(snap)
	}

	ctx := t.Context()
	callID := uuid.Must(uuid.NewV7())
	vars := map[string]string{"variable_aicc_call_id": callID.String()}
	c.Handle(ctx, raw("CHANNEL_CREATE", "caller", "inbound", stampedAt(0, vars)))
	c.Handle(ctx, raw("CHANNEL_ANSWER", "caller", "inbound", stampedAt(0, vars)))

	c.Handle(ctx, ccEvent("member-queue-start", "vip", "caller", 2, nil))
	snap := snapshotOf(t, registry, callID)
	if snap.QueueID != nil {
		t.Errorf("queueId after joining an unknown queue = %s, want absent", *snap.QueueID)
	}
	if snap.Queue.AgentID != nil {
		t.Errorf("queue.agentId = %s, want absent", *snap.Queue.AgentID)
	}

	c.Handle(ctx, raw("CHANNEL_HANGUP_COMPLETE", "caller", "inbound", stampedAt(10, vars)))
	waitFor(t, func() bool {
		ledger.mu.Lock()
		defer ledger.mu.Unlock()
		return len(ledger.cdrs) == 1
	})
	snaps := finished.all()
	if len(snaps) != 1 || snaps[0].State != CallEnded {
		t.Fatalf("finished snapshots = %+v, want one ENDED call", snaps)
	}
	ledger.mu.Lock()
	defer ledger.mu.Unlock()
	cdr := ledger.cdrs[0]
	if cdr.CallID != callID {
		t.Errorf("CDR callId = %s, want %s", cdr.CallID, callID)
	}
	if cdr.QueueID != nil {
		t.Errorf("CDR queueId = %s, want absent for an unknown queue", *cdr.QueueID)
	}
}

// Two calls merged while the caller waits keep the stay's queue id: the half
// that saw the join resolved it, and the half that only knew the stay takes it
// on the merge.
func TestAMergedCallKeepsTheStaysQueueId(t *testing.T) {
	t.Parallel()
	registry := NewRegistry(nullPublisher{})
	t.Cleanup(registry.Shutdown)
	c := NewCoordinator(registry, nil, queueAgents{}, nullPublisher{})

	ctx := t.Context()
	callID := uuid.Must(uuid.NewV7())
	vars := map[string]string{"variable_aicc_call_id": callID.String()}
	c.Handle(ctx, raw("CHANNEL_CREATE", "caller-chan", "inbound", vars))
	c.Handle(ctx, raw("CHANNEL_CREATE", "agent-chan", "outbound",
		map[string]string{"variable_dialed_user": agentExtension}))
	absorbed, ok := registry.CallForChannel("agent-chan")
	if !ok {
		t.Fatal("the agent's leg was never put on a call of its own")
	}

	// The kept half opened the support stay from a later event and never saw
	// the join, so it has no queue id to begin with.
	if err := registry.Do(callID, func(call *Call) {
		call.JoinQueue("support-en", time.Time{}, at(71).Add(joinLag))
		call.QueueStay("support-en", at(71)).BridgedAt = at(100)
	}); err != nil {
		t.Fatal(err)
	}
	// The absorbed half saw the join and resolved its queue id.
	if err := registry.Do(absorbed, func(call *Call) {
		call.JoinQueue("support-en", time.Time{}, at(71).Add(joinLag))
		stay := call.QueueStay("support-en", at(71))
		stay.QueueID = &supportEN.ID
		stay.LeftAt = at(160)
	}); err != nil {
		t.Fatal(err)
	}

	c.Handle(ctx, raw("CHANNEL_BRIDGE", "agent-chan", "outbound",
		merged(vars, map[string]string{"Other-Leg-Unique-ID": "caller-chan"})))
	waitFor(t, func() bool {
		snap, err := registry.Snapshot(callID)
		return err == nil && len(snap.QueueStays) == 1
	})

	snap := snapshotOf(t, registry, callID)
	if len(snap.QueueStays) != 1 {
		t.Fatalf("stays after the merge = %+v, want one", snap.QueueStays)
	}
	stay := snap.QueueStays[0]
	if stay.QueueID == nil || *stay.QueueID != supportEN.ID {
		t.Errorf("merged stay queueId = %v, want support-en (%s)", stay.QueueID, supportEN.ID)
	}
	if !stay.LeftAt.Equal(at(160)) {
		t.Errorf("merged stay = %+v, want its facts kept", stay)
	}
}

// The CDR count a call under the first queue it joined (#283). The snapshot's
// queueId is now the latest stay's, so seeding the row from it would count an
// A→B call under B instead of A.
func TestTheCDRKeepsTheFirstQueueNotTheLatestQueueId(t *testing.T) {
	t.Parallel()
	callID := uuid.Must(uuid.NewV7())
	snap := Snapshot{
		CallID:    callID,
		CallType:  events.CallTypeInbound,
		CreatedAt: at(0),
		EndedAt:   atPtr(60),
		QueueID:   &supportZH.ID,
		QueueStays: []QueueFacts{
			{Name: "support-en", QueueID: &supportEN.ID, JoinedAt: at(2), BridgedAt: at(10), LeftAt: at(20)},
			{Name: "support-zh", QueueID: &supportZH.ID, JoinedAt: at(21), LeftAt: at(40), Cause: "Cancel"},
		},
		Queue: QueueFacts{Name: "support-zh", QueueID: &supportZH.ID, JoinedAt: at(21), LeftAt: at(40), Cause: "Cancel"},
		Parties: []PartySnapshot{{
			Role: RoleOriginator, Number: "13800138000", ChannelID: "caller",
			CreatedAt: at(0), AnsweredAt: atPtr(0), ReleasedAt: atPtr(60), ReleaseCause: "NORMAL_CLEARING",
		}},
	}

	cdr := newAssembler(t, &memoryLedger{}, staticQueues{
		"support-en": supportEN.ID,
		"support-zh": supportZH.ID,
	}).assemble(t.Context(), snap)
	if cdr.QueueID == nil || *cdr.QueueID != supportEN.ID {
		t.Errorf("CDR queueId = %v, want support-en (%s), the first queue joined", cdr.QueueID, supportEN.ID)
	}
}

// The event stream names a queued call's queue in its envelope and delivers its
// call-scoped events to the agents staffing that queue, while leg events stay
// with the agent whose leg they are (#308). A subscriber scoped to queue B
// (the shape a supervisor's queue range will have) sees the call's CALL_* only
// from the join to B onward; a subscriber scoped to A sees them only while the
// caller is in A; and replay answers exactly as live delivery did.
func TestCallScopedEventsReachTheCallsQueueAndLegEventsReachOnlyTheirAgent(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	hub := events.NewHub(events.NewSequence(&offsetSeq{}, "events"))
	registry := NewRegistry(hub)
	t.Cleanup(registry.Shutdown)

	a1 := uuid.Must(uuid.NewV7())
	a2 := uuid.Must(uuid.NewV7())
	agents := queueAgents{
		byName: map[string]uuid.UUID{"agent-a1": a1, "agent-a2": a2},
		byExtension: map[string]uuid.UUID{
			"1001": a1,
			"1002": a2,
		},
	}
	c := NewCoordinator(registry, nil, agents, hub)
	c.AttachQueues(fakeQueues{})

	subAWho := events.Subscriber{UserID: uuid.Must(uuid.NewV7()), QueueIDs: []uuid.UUID{supportEN.ID}}
	subBWho := events.Subscriber{UserID: uuid.Must(uuid.NewV7()), QueueIDs: []uuid.UUID{supportZH.ID}}
	subA1Who := events.Subscriber{UserID: uuid.Must(uuid.NewV7()), AgentID: &a1, QueueIDs: []uuid.UUID{supportEN.ID}}
	allWho := events.Subscriber{UserID: uuid.Must(uuid.NewV7()), SeesEveryCall: true}

	subA, _, _ := hub.Subscribe(subAWho, 0)
	defer subA.Close()
	subB, _, _ := hub.Subscribe(subBWho, 0)
	defer subB.Close()
	subA1, _, _ := hub.Subscribe(subA1Who, 0)
	defer subA1.Close()
	all, _, _ := hub.Subscribe(allWho, 0)
	defer all.Close()

	finished := make(chan Snapshot, 1)
	registry.OnCallFinished = func(snap Snapshot) { finished <- snap }

	callID := uuid.Must(uuid.NewV7())
	vars := map[string]string{"variable_aicc_call_id": callID.String()}
	c.Handle(ctx, raw("CHANNEL_CREATE", "caller", "inbound", stampedAt(0, vars)))
	c.Handle(ctx, raw("CHANNEL_ANSWER", "caller", "inbound", stampedAt(0, vars)))

	// The bot leg and both agents' legs exist before any queue join.
	c.Handle(ctx, raw("CHANNEL_CREATE", "bot-chan", "outbound",
		stampedAt(1, merged(vars, map[string]string{"variable_aicc_did": "95012"}))))
	c.Handle(ctx, raw("CHANNEL_ANSWER", "bot-chan", "outbound", stampedAt(1, vars)))
	c.Handle(ctx, raw("CHANNEL_BRIDGE", "bot-chan", "outbound",
		stampedAt(2, merged(vars, map[string]string{"Other-Leg-Unique-ID": "caller"}))))

	for _, leg := range []struct {
		channel, ext string
	}{{"a1-chan", "1001"}, {"a2-chan", "1002"}} {
		c.Handle(ctx, raw("CHANNEL_CREATE", leg.channel, "outbound", stampedAt(3,
			map[string]string{
				"variable_dialed_user":         leg.ext,
				"variable_aicc_parent_channel": "caller",
				"Caller-Context":               "aicc",
			})))
	}

	// Queue A. Both agents' legs bridge while the caller is in A.
	c.Handle(ctx, ccEvent("member-queue-start", "support-en", "caller", 5, nil))
	c.Handle(ctx, raw("CHANNEL_ANSWER", "a1-chan", "outbound", stampedAt(10, vars)))
	c.Handle(ctx, raw("CHANNEL_BRIDGE", "a1-chan", "outbound",
		stampedAt(10, merged(vars, map[string]string{"Other-Leg-Unique-ID": "caller"}))))
	bridged := joinedHeaders(5)
	bridged["CC-Agent"] = "agent-a1"
	c.Handle(ctx, ccEvent("bridge-agent-start", "support-en", "caller", 10, bridged))

	c.Handle(ctx, raw("CHANNEL_HANGUP_COMPLETE", "a1-chan", "outbound", stampedAt(11, vars)))

	c.Handle(ctx, raw("CHANNEL_ANSWER", "a2-chan", "outbound", stampedAt(12, vars)))
	c.Handle(ctx, raw("CHANNEL_BRIDGE", "a2-chan", "outbound",
		stampedAt(12, merged(vars, map[string]string{"Other-Leg-Unique-ID": "caller"}))))
	c.Handle(ctx, raw("CHANNEL_HANGUP_COMPLETE", "a2-chan", "outbound", stampedAt(13, vars)))

	c.Handle(ctx, raw("RECORD_START", "caller", "inbound", stampedAt(14, vars)))
	if _, err := registry.MergeUserData(callID, map[string]any{"ticketId": "A-1"}); err != nil {
		t.Fatalf("user data in A: %v", err)
	}

	// Transferred to queue B, where the ticket changes and the caller gives up.
	left := joinedHeaders(5)
	left["CC-Cause"] = "Terminated"
	left["CC-Member-Leaving-Time"] = strconv.FormatInt(at(20).Unix(), 10)
	c.Handle(ctx, ccEvent("member-queue-end", "support-en", "caller", 20, left))
	c.Handle(ctx, ccEvent("member-queue-start", "support-zh", "caller", 21, nil))
	if _, err := registry.MergeUserData(callID, map[string]any{"ticketId": "B-1"}); err != nil {
		t.Fatalf("user data in B: %v", err)
	}
	abandoned := joinedHeaders(21)
	abandoned["CC-Cause"] = "Cancel"
	abandoned["CC-Cancel-Reason"] = "BREAK_OUT"
	abandoned["CC-Member-Leaving-Time"] = strconv.FormatInt(at(30).Unix(), 10)
	c.Handle(ctx, ccEvent("member-queue-end", "support-zh", "caller", 30, abandoned))

	c.Handle(ctx, raw("CHANNEL_HANGUP_COMPLETE", "bot-chan", "outbound", stampedAt(40, vars)))
	c.Handle(ctx, raw("CHANNEL_HANGUP_COMPLETE", "caller", "inbound", stampedAt(40, vars)))

	var snap Snapshot
	select {
	case snap = <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("the call never finished")
	}

	// Every event was published before OnCallFinished fired, so the buffered
	// subscriptions hold the complete live delivery.
	allEvents := drainSub(all)
	liveA := drainSub(subA)
	liveB := drainSub(subB)
	liveA1 := drainSub(subA1)

	joinA, okA := eventSeq(allEvents, events.TypeQueueJoined, supportEN.ID)
	joinB, okB := eventSeq(allEvents, events.TypeQueueJoined, supportZH.ID)
	if !okA || !okB {
		t.Fatalf("missing QUEUE_JOINED: A=%v B=%v (events %v)", okA, okB, eventTypes(allEvents))
	}

	// Once a queue is known, every event of the call names it: A until the
	// join to B, then B (kept after the caller leaves it).
	for _, ev := range allEvents {
		switch {
		case ev.Seq >= joinA && ev.Seq < joinB:
			if ev.QueueID == nil || *ev.QueueID != supportEN.ID {
				t.Errorf("%s seq %d queueId = %v, want queue A (%s)", ev.Type, ev.Seq, ev.QueueID, supportEN.ID)
			}
		case ev.Seq >= joinB:
			if ev.QueueID == nil || *ev.QueueID != supportZH.ID {
				t.Errorf("%s seq %d queueId = %v, want queue B (%s)", ev.Type, ev.Seq, ev.QueueID, supportZH.ID)
			}
		}
	}

	// The queue-B subscriber receives the call's CALL_* events in B and none
	// from before the join to B; no leg events reach it.
	sawUserDataB, sawCDR := false, false
	for _, ev := range liveB {
		if strings.HasPrefix(string(ev.Type), "PARTY_") {
			t.Errorf("the queue-B subscriber received a leg event: %s seq %d", ev.Type, ev.Seq)
		}
		if !strings.HasPrefix(string(ev.Type), "CALL_") {
			continue
		}
		if ev.Seq <= joinB {
			t.Errorf("the queue-B subscriber received %s seq %d from before the join to B", ev.Type, ev.Seq)
		}
		if ev.QueueID == nil || *ev.QueueID != supportZH.ID {
			t.Errorf("%s seq %d to the queue-B subscriber carries queueId %v, want B", ev.Type, ev.Seq, ev.QueueID)
		}
		switch ev.Type {
		case events.TypeCallUserData:
			sawUserDataB = true
		case events.TypeCallCDR:
			sawCDR = true
		}
	}
	if !sawUserDataB || !sawCDR {
		t.Errorf("queue-B subscriber received CALL_USER_DATA=%v CALL_CDR=%v, want both while the caller is in B",
			sawUserDataB, sawCDR)
	}

	// The queue-A subscriber receives the call's CALL_* events in A and none
	// after the join to B; no leg events reach it either.
	sawUserDataA, sawRecording := false, false
	for _, ev := range liveA {
		if strings.HasPrefix(string(ev.Type), "PARTY_") {
			t.Errorf("the queue-A subscriber received a leg event: %s seq %d", ev.Type, ev.Seq)
		}
		if !strings.HasPrefix(string(ev.Type), "CALL_") {
			continue
		}
		if ev.Seq >= joinB {
			t.Errorf("the queue-A subscriber received %s seq %d after the join to B", ev.Type, ev.Seq)
		}
		if ev.QueueID == nil || *ev.QueueID != supportEN.ID {
			t.Errorf("%s seq %d to the queue-A subscriber carries queueId %v, want A", ev.Type, ev.Seq, ev.QueueID)
		}
		switch ev.Type {
		case events.TypeCallUserData:
			sawUserDataA = true
		case events.TypeCallRecordingStarted:
			sawRecording = true
		}
	}
	if !sawUserDataA || !sawRecording {
		t.Errorf("queue-A subscriber received CALL_USER_DATA=%v CALL_RECORDING_STARTED=%v, want both while the caller is in A",
			sawUserDataA, sawRecording)
	}

	// Agent A1 receives only their own leg's PARTY_* events, never the
	// caller's, the bot's or another agent's.
	a1PartyID := partyIDOf(snap, "a1-chan")
	if a1PartyID == uuid.Nil {
		t.Fatal("the finished snapshot has no a1-chan party")
	}
	ownLegEvents := 0
	for _, ev := range liveA1 {
		if !strings.HasPrefix(string(ev.Type), "PARTY_") {
			continue
		}
		ownLegEvents++
		if ev.PartyID == nil || *ev.PartyID != a1PartyID {
			t.Errorf("agent A1 received a leg event about another party: %s seq %d partyId=%v agentId=%v",
				ev.Type, ev.Seq, ev.PartyID, ev.AgentID)
		}
	}
	if ownLegEvents == 0 {
		t.Error("agent A1 received none of their own leg's PARTY_* events")
	}

	// Replay from Last-Event-ID answers exactly as live delivery did.
	oldest := hub.OldestSeq()
	if oldest <= 1 {
		t.Fatalf("oldest seq = %d, want a positive resume point", oldest)
	}
	for name, tc := range map[string]struct {
		who  events.Subscriber
		live []events.Event
	}{
		"queue A":    {subAWho, liveA},
		"queue B":    {subBWho, liveB},
		"agent A1":   {subA1Who, liveA1},
		"supervisor": {allWho, allEvents},
	} {
		replaySub, replay, reset := hub.Subscribe(tc.who, oldest-1)
		defer replaySub.Close()
		if reset {
			t.Errorf("%s: replay asked for a SYSTEM_RESET", name)
		}
		if !reflect.DeepEqual(tc.live, replay) {
			t.Errorf("%s: replay differs from live delivery:\n live %v\n replay %v",
				name, eventSeqs(tc.live), eventSeqs(replay))
		}
	}
}

func drainSub(sub *events.Subscription) []events.Event {
	var out []events.Event
	for {
		select {
		case ev := <-sub.C:
			out = append(out, ev)
		default:
			return out
		}
	}
}

func eventSeq(evs []events.Event, typ events.Type, queueID uuid.UUID) (int64, bool) {
	for _, ev := range evs {
		if ev.Type == typ && ev.QueueID != nil && *ev.QueueID == queueID {
			return ev.Seq, true
		}
	}
	return 0, false
}

func eventTypes(evs []events.Event) []events.Type {
	out := make([]events.Type, 0, len(evs))
	for _, ev := range evs {
		out = append(out, ev.Type)
	}
	return out
}

func eventSeqs(evs []events.Event) []int64 {
	out := make([]int64, 0, len(evs))
	for _, ev := range evs {
		out = append(out, ev.Seq)
	}
	return out
}

func partyIDOf(snap Snapshot, channelID string) uuid.UUID {
	for _, p := range snap.Parties {
		if p.ChannelID == channelID {
			return p.PartyID
		}
	}
	return uuid.Nil
}

// offsetSeq starts the first handed-out id at 100001, so a resume point of
// oldest-1 is a positive Last-Event-ID the hub replays from instead of treating
// as a fresh stream.
type offsetSeq struct{ calls int64 }

func (s *offsetSeq) ReserveSeqBlock(_ context.Context, _ string, size int64) (int64, error) {
	s.calls++
	return (s.calls + 1) * size, nil
}
