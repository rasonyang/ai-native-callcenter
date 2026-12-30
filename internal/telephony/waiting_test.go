// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/esl"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
)

// These pin what the coordinator makes of the queue events.

var (
	supportEN = QueueSummary{ID: uuid.Must(uuid.NewV7()), Name: "support-en",
		DisplayName: "English Support", SLAThresholdSec: 20}
	supportZH = QueueSummary{ID: uuid.Must(uuid.NewV7()), Name: "support-zh",
		DisplayName: "中文支持", SLAThresholdSec: 30}
)

// fakeQueues answers for the two queues above and nothing else, so an
// unconfigured queue name behaves the way it does in production.
type fakeQueues struct{}

func (fakeQueues) QueueByName(_ context.Context, name string) (QueueSummary, bool) {
	for _, q := range []QueueSummary{supportEN, supportZH} {
		if q.Name == name {
			return q, true
		}
	}
	return QueueSummary{}, false
}

func (fakeQueues) Queues(context.Context) ([]QueueSummary, error) {
	return []QueueSummary{supportEN, supportZH}, nil
}

// The queue panel is driven by a run of events rather than by one, so this
// adds "every event of a type" to the shared capturing publisher.
func ofType(p *capturingPublisher, t events.Type) []events.Event {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []events.Event
	for _, ev := range p.events {
		if ev.Type == t {
			out = append(out, ev)
		}
	}
	return out
}

// queueEvent builds a callcenter::info event the way mod_callcenter sends one.
func queueEvent(action, queue, memberChannel string, extra map[string]string) SwitchEvent {
	headers := map[string]string{
		"Event-Name":             "CUSTOM",
		"Event-Subclass":         "callcenter::info",
		"CC-Action":              action,
		"CC-Queue":               queue,
		"CC-Member-Session-UUID": memberChannel,
		"CC-Member-CID-Number":   "13800138000",
	}
	for k, v := range extra {
		headers[k] = v
	}
	ev, ok := Normalize(esl.NewEvent(headers, ""))
	if !ok {
		panic("unnormalizable queue event: " + action)
	}
	return ev
}

func waitingFixture(t *testing.T) (*Coordinator, *capturingPublisher) {
	t.Helper()
	pub := &capturingPublisher{}
	registry := NewRegistry(pub)
	t.Cleanup(registry.Shutdown)
	c := NewCoordinator(registry, nil, noAgents{}, pub)
	c.AttachQueues(fakeQueues{})
	return c, pub
}

func TestAQueuedCallerIsWaitingUntilAnAgentTakesThem(t *testing.T) {
	t.Parallel()
	c, pub := waitingFixture(t)
	ctx := context.Background()

	c.Handle(ctx, queueEvent("member-queue-start", "support-en", "caller-1", nil))

	waiting := c.WaitingCalls([]uuid.UUID{supportEN.ID})
	if len(waiting) != 1 {
		t.Fatalf("waiting = %d callers, want 1", len(waiting))
	}
	got := waiting[0]
	if got.QueueID != supportEN.ID || got.QueueName != "support-en" ||
		got.QueueDisplayName != "English Support" || got.SLAThresholdSec != 20 {
		t.Errorf("waiting call = %+v, want the queue's own configuration on it", got)
	}
	if got.FromNumber != "13800138000" {
		t.Errorf("fromNumber = %q, want the caller's number", got.FromNumber)
	}
	if joined := ofType(pub, events.TypeQueueJoined); len(joined) != 1 {
		t.Fatalf("published %d QUEUE_JOINED events, want 1", len(joined))
	}

	// Bridged to an agent: no longer waiting, even though mod_callcenter will
	// not announce member-queue-end until the conversation is over.
	c.Handle(ctx, queueEvent("bridge-agent-start", "support-en", "caller-1", nil))
	if waiting := c.WaitingCalls([]uuid.UUID{supportEN.ID}); len(waiting) != 0 {
		t.Errorf("still waiting after the bridge: %+v — a caller talking to an "+
			"agent would sit in the queue panel for the whole call", waiting)
	}
	if left := ofType(pub, events.TypeQueueLeft); len(left) != 1 {
		t.Fatalf("published %d QUEUE_LEFT events, want 1", len(left))
	}
}

func TestAnAbandonedCallerLeavesTheQueueWithTheQueuesOwnReason(t *testing.T) {
	t.Parallel()
	c, pub := waitingFixture(t)
	ctx := context.Background()

	c.Handle(ctx, queueEvent("member-queue-start", "support-en", "caller-1", nil))
	c.Handle(ctx, queueEvent("member-queue-end", "support-en", "caller-1", map[string]string{
		"CC-Cause":         "Cancel",
		"CC-Cancel-Reason": "BREAK_OUT",
	}))

	if waiting := c.WaitingCalls([]uuid.UUID{supportEN.ID}); len(waiting) != 0 {
		t.Fatalf("still waiting after abandoning: %+v", waiting)
	}
	left := ofType(pub, events.TypeQueueLeft)
	if len(left) != 1 {
		t.Fatalf("published %d QUEUE_LEFT events, want 1", len(left))
	}
	if got := left[0].Payload["cause"]; got != "Cancel" {
		t.Errorf("cause = %v, want the queue's own word", got)
	}
	if got := left[0].Payload["cancelReason"]; got != "BREAK_OUT" {
		t.Errorf("cancelReason = %v, want BREAK_OUT", got)
	}
}

// The one the switch does not owe us: a caller who hangs up mid-queue may
// never be announced as leaving it, and a ghost in the list never expires.
func TestAHangupTakesTheCallerOutOfTheQueue(t *testing.T) {
	t.Parallel()
	c, _ := waitingFixture(t)
	ctx := context.Background()

	c.Handle(ctx, queueEvent("member-queue-start", "support-en", "caller-1", nil))
	c.Handle(ctx, raw("CHANNEL_HANGUP_COMPLETE", "caller-1", "inbound", nil))

	if waiting := c.WaitingCalls([]uuid.UUID{supportEN.ID}); len(waiting) != 0 {
		t.Errorf("a hung-up caller is still listed as waiting: %+v", waiting)
	}
}

func TestTheWaitingListIsLongestWaitFirstAndPerQueue(t *testing.T) {
	t.Parallel()
	c, _ := waitingFixture(t)
	ctx := context.Background()

	base := time.Now().Add(-5 * time.Minute).Unix()
	joinAt := func(offsetSec int64) map[string]string {
		return map[string]string{"CC-Member-Joined-Time": strconv.FormatInt(base+offsetSec, 10)}
	}
	c.Handle(ctx, queueEvent("member-queue-start", "support-en", "newest", joinAt(120)))
	c.Handle(ctx, queueEvent("member-queue-start", "support-en", "oldest", joinAt(0)))
	c.Handle(ctx, queueEvent("member-queue-start", "support-zh", "other-queue", joinAt(60)))

	waiting := c.WaitingCalls([]uuid.UUID{supportEN.ID})
	if len(waiting) != 2 {
		t.Fatalf("waiting in support-en = %d, want 2 — the other queue leaked in", len(waiting))
	}
	if !waiting[0].JoinedAt.Before(waiting[1].JoinedAt) {
		t.Errorf("order = %v then %v, want longest wait first: that is who the "+
			"queue serves next", waiting[0].JoinedAt, waiting[1].JoinedAt)
	}

	// An agent staffing both queues sees both lines, still in wait order.
	both := c.WaitingCalls([]uuid.UUID{supportEN.ID, supportZH.ID})
	if len(both) != 3 {
		t.Fatalf("waiting across both queues = %d, want 3", len(both))
	}
	if len(c.AllWaitingCalls()) != 3 {
		t.Errorf("supervision sees %d waiting, want 3", len(c.AllWaitingCalls()))
	}
}

// The count is what the queue's own panel reads, and it is addressed to the
// agents who staff that queue — not broadcast, and not to nobody.
func TestQueueCountFollowsTheLineAndReachesTheQueuesAgents(t *testing.T) {
	t.Parallel()
	c, pub := waitingFixture(t)
	ctx := context.Background()

	c.Handle(ctx, queueEvent("member-queue-start", "support-en", "caller-1", nil))
	c.Handle(ctx, queueEvent("member-queue-start", "support-en", "caller-2", nil))
	c.Handle(ctx, queueEvent("bridge-agent-start", "support-en", "caller-1", nil))

	counts := ofType(pub, events.TypeQueueCount)
	if len(counts) != 3 {
		t.Fatalf("published %d QUEUE_COUNT events, want one per movement", len(counts))
	}
	var got []any
	for _, ev := range counts {
		got = append(got, ev.Payload["waiting"])
	}
	want := []any{1, 2, 1}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("waiting counts = %v, want %v", got, want)
		}
	}
	if _, ok := counts[len(counts)-1].Payload["longestWaitAt"]; !ok {
		t.Error("the count says nothing about the longest wait while somebody is waiting")
	}

	_, scope, ok := pub.find(events.TypeQueueCount)
	if !ok {
		t.Fatal("no QUEUE_COUNT was published")
	}
	if scope.QueueID == nil || *scope.QueueID != supportEN.ID {
		t.Errorf("scope.queueId = %v, want the queue, so the agents staffing it "+
			"receive it and nobody else does", scope.QueueID)
	}
	if scope.IsBroadcast {
		t.Error("the queue's depth is not everybody's business")
	}
}

// A queue that is not configured here cannot be rendered, so nothing is
// recorded rather than a row nobody can read.
func TestAnUnknownQueueIsNotTracked(t *testing.T) {
	t.Parallel()
	c, pub := waitingFixture(t)
	ctx := context.Background()

	c.Handle(ctx, queueEvent("member-queue-start", "vip", "caller-1", nil))

	if n := len(c.AllWaitingCalls()); n != 0 {
		t.Errorf("tracked %d callers in an unconfigured queue, want none", n)
	}
	if n := len(ofType(pub, events.TypeQueueJoined)); n != 0 {
		t.Errorf("published %d QUEUE_JOINED events for an unconfigured queue", n)
	}
}

// The same member announced twice is one caller. mod_callcenter re-announces
// a member on some transitions, and a queue panel that counted each one would
// drift up and never come back down.
func TestAReannouncedMemberIsNotASecondCaller(t *testing.T) {
	t.Parallel()
	c, _ := waitingFixture(t)
	ctx := context.Background()

	c.Handle(ctx, queueEvent("member-queue-start", "support-en", "caller-1", nil))
	c.Handle(ctx, queueEvent("member-queue-start", "support-en", "caller-1", nil))

	if n := len(c.WaitingCalls([]uuid.UUID{supportEN.ID})); n != 1 {
		t.Errorf("waiting = %d, want 1", n)
	}
}

// The call's own facts ride the entry, so the panel can name the caller
// without a second request — and the envelope names the call, so a click can
// open it.
func TestAWaitingCallCarriesTheCallItBelongsTo(t *testing.T) {
	t.Parallel()
	c, pub := waitingFixture(t)
	ctx := context.Background()

	callID := uuid.Must(uuid.NewV7())
	if _, err := c.registry.CreateCall(ctx, callID, events.CallTypeInbound, "zh", true, testTime); err != nil {
		t.Fatal(err)
	}
	if err := c.registry.BindChannel("caller-1", callID); err != nil {
		t.Fatal(err)
	}
	if err := c.registry.Do(callID, func(call *Call) {
		call.AddParty("caller-1", "+8613800138000", time.Now())
		call.UserData = map[string]any{"ticketId": "T-42"}
	}); err != nil {
		t.Fatal(err)
	}

	c.Handle(ctx, queueEvent("member-queue-start", "support-en", "caller-1", nil))

	waiting := c.WaitingCalls([]uuid.UUID{supportEN.ID})
	if len(waiting) != 1 {
		t.Fatalf("waiting = %d, want 1", len(waiting))
	}
	got := waiting[0]
	if got.CallID != callID {
		t.Errorf("callId = %s, want %s", got.CallID, callID)
	}
	if got.FromNumber != "+8613800138000" {
		t.Errorf("fromNumber = %q, want the originator's number", got.FromNumber)
	}
	if got.Language != "zh" || got.CallType != events.CallTypeInbound {
		t.Errorf("call facts = %s/%s, want zh/INBOUND", got.Language, got.CallType)
	}
	if got.UserData["ticketId"] != "T-42" {
		t.Errorf("userData = %v, want the business data the bot collected", got.UserData)
	}

	joined := ofType(pub, events.TypeQueueJoined)
	if len(joined) != 1 || joined[0].CallID == nil || *joined[0].CallID != callID {
		t.Errorf("QUEUE_JOINED names call %v, want %s", joined[0].CallID, callID)
	}
}

// A caller the registry has never heard of is still waiting: the entry stands
// on the switch's own account rather than being dropped.
func TestAWaitingCallerWithNoKnownCallIsStillListed(t *testing.T) {
	t.Parallel()
	c, pub := waitingFixture(t)

	c.Handle(context.Background(), queueEvent("member-queue-start", "support-en", "stranger", nil))

	waiting := c.WaitingCalls([]uuid.UUID{supportEN.ID})
	if len(waiting) != 1 {
		t.Fatalf("waiting = %d, want 1", len(waiting))
	}
	if waiting[0].CallID != uuid.Nil {
		t.Errorf("callId = %s, want the nil id for a call we do not know", waiting[0].CallID)
	}
	joined := ofType(pub, events.TypeQueueJoined)
	if len(joined) != 1 || joined[0].CallID != nil {
		t.Error("the envelope names a call that does not exist; an unknown call " +
			"must be absent rather than the nil id")
	}
}

// An agent who is offered the caller can change the business data before
// answering, and the list has to say what the call says then (#1092). QUEUE_JOINED
// keeps the data of the moment the caller joined.
func TestTheWaitingListFollowsAChangeOfTheBusinessData(t *testing.T) {
	t.Parallel()
	callID := uuid.Must(uuid.NewV7())
	pub := &capturingPublisher{}
	registry := NewRegistry(pub)
	t.Cleanup(registry.Shutdown)
	c := NewCoordinator(registry, nil, oneAgent{}, pub)
	c.AttachQueues(fakeQueues{})
	c.AttachCallData(stashedData{callID: {"ticketId": "T-1"}})

	c.Handle(t.Context(), raw("CHANNEL_CREATE", "caller-1", "inbound",
		map[string]string{"variable_aicc_call_id": callID.String()}))
	c.Handle(t.Context(), queueEvent("member-queue-start", "support-en", "caller-1", nil))
	c.Handle(t.Context(), raw("CHANNEL_CREATE", "agent-chan", "outbound", map[string]string{
		"variable_dialed_user":            agentExtension,
		"variable_cc_member_session_uuid": "caller-1",
	}))
	check := func(when, want string) {
		t.Helper()
		for name, got := range map[string][]WaitingCall{
			"AllWaitingCalls": c.AllWaitingCalls(),
			"WaitingCalls":    c.WaitingCalls([]uuid.UUID{supportEN.ID}),
		} {
			if len(got) != 1 || got[0].UserData["ticketId"] != want {
				t.Errorf("%s: %s = %+v, want one caller with ticketId %s", when, name, got, want)
			}
		}
	}
	check("joined", "T-1")

	if _, _, err := c.PatchUserData(callID, testAgentID, map[string]any{"ticketId": "T-2"}); err != nil {
		t.Fatal(err)
	}
	check("patched", "T-2")

	if joined := ofType(pub, events.TypeQueueJoined); len(joined) != 1 || joined[0].UserData["ticketId"] != "T-1" {
		t.Errorf("QUEUE_JOINED = %+v, want one event with ticketId T-1", joined)
	}

	// Two calls merged: the channel now belongs to another call than the one
	// the entry names.
	other := uuid.Must(uuid.NewV7())
	if _, err := registry.CreateCall(t.Context(), other, events.CallTypeInbound, "zh", true, testTime); err != nil {
		t.Fatal(err)
	}
	if err := registry.BindChannel("caller-1", other); err != nil {
		t.Fatal(err)
	}
	if _, err := registry.MergeUserData(other, map[string]any{"ticketId": "T-3"}); err != nil {
		t.Fatal(err)
	}
	check("merged", "T-3")
}

// A caller who hangs up while the list is built can leave the list's visit in
// the mailbox of a call that is stopped, and that visit may still run. The list
// has been handed out by then, so nothing may write to it any more (#1092).
// Which of the two the actor picks is random, hence the rounds.
func TestTheWaitingListIsNotWrittenAfterItIsReturned(t *testing.T) {
	t.Parallel()
	for range 20 {
		callID := uuid.Must(uuid.NewV7())
		pub := &capturingPublisher{}
		registry := NewRegistry(pub)
		t.Cleanup(registry.Shutdown)
		c := NewCoordinator(registry, nil, oneAgent{}, pub)
		c.AttachQueues(fakeQueues{})
		c.AttachCallData(stashedData{callID: {"ticketId": "T-1"}})
		c.Handle(t.Context(), raw("CHANNEL_CREATE", "caller-1", "inbound",
			map[string]string{"variable_aicc_call_id": callID.String()}))
		c.Handle(t.Context(), queueEvent("member-queue-start", "support-en", "caller-1", nil))
		if _, err := registry.MergeUserData(callID, map[string]any{"ticketId": "T-2"}); err != nil {
			t.Fatal(err)
		}

		registry.mu.RLock()
		call := registry.byCall[callID]
		registry.mu.RUnlock()
		busy, release := make(chan struct{}), make(chan struct{})
		if !call.post(func(*actor) { close(busy); <-release }) {
			t.Fatal("the call took no work")
		}
		<-busy
		listed := make(chan []WaitingCall, 1)
		go func() { listed <- c.AllWaitingCalls() }()
		waitFor(t, func() bool { return len(call.mailbox) == 1 })
		registry.Retire(callID)
		got := <-listed
		close(release)
		waitFor(t, func() bool { return !registry.IsLive(callID) })

		if len(got) != 1 || got[0].UserData["ticketId"] != "T-1" {
			t.Fatalf("AllWaitingCalls = %+v, want one caller with the data they joined with", got)
		}
	}
}

// queuedStay is one passage of a caller through a queue as the switch announces
// it: mod_callcenter gives each join a member uuid of its own and puts it on
// every event of that passage. member-queue-start carries no joined time, so
// joined is the clock of that event; the later ones carry the whole second.
type queuedStay struct {
	queue, channel, memberUUID string
	joined                     time.Time
}

func (s queuedStay) event(action string, when time.Time, extra map[string]string) SwitchEvent {
	return queueEvent(action, s.queue, s.channel, merged(extra, map[string]string{
		"CC-Member-UUID":       s.memberUUID,
		"Event-Date-Timestamp": strconv.FormatInt(when.UnixMicro(), 10),
	}))
}

func (s queuedStay) later(action string, when time.Time, extra map[string]string) SwitchEvent {
	return s.event(action, when, merged(extra, map[string]string{
		"CC-Member-Joined-Time": strconv.FormatInt(s.joined.Unix(), 10)}))
}

func (s queuedStay) start() SwitchEvent { return s.event("member-queue-start", s.joined, nil) }

func (s queuedStay) bridged(when time.Time) SwitchEvent {
	return s.later("bridge-agent-start", when, nil)
}

// ended is the member-queue-end. The switch says Terminated when the bridge with
// an agent is over, and Cancel with a reason when there was none.
func (s queuedStay) ended(when time.Time, cause, reason string) SwitchEvent {
	return s.later("member-queue-end", when, map[string]string{"CC-Cause": cause, "CC-Cancel-Reason": reason,
		"CC-Member-Leaving-Time": strconv.FormatInt(when.Unix(), 10)})
}

// onACall puts a caller's channel on a call, as the dialplan does.
func onACall(t *testing.T, c *Coordinator, channel string) uuid.UUID {
	t.Helper()
	callID := uuid.Must(uuid.NewV7())
	vars := stampedAt(0, map[string]string{"variable_aicc_call_id": callID.String()})
	c.Handle(t.Context(), raw("CHANNEL_CREATE", channel, "inbound", vars))
	c.Handle(t.Context(), raw("CHANNEL_ANSWER", channel, "inbound", vars))
	return callID
}

// transferredBack plays the live call of 2026-12-30 (01a2c5c3, #1183) up to the
// transfer: joined support-zh at 48.569, bridged at 48.639, and in the queue of
// the transfer from joined again. The first stay's end is lateEnd, not yet played.
func transferredBack(t *testing.T, c *Coordinator, queue string, joinedAgain time.Time) (
	callID uuid.UUID, second queuedStay, lateEnd SwitchEvent) {
	t.Helper()
	callID = onACall(t, c, "caller-1")
	first := queuedStay{queue: "support-zh", channel: "caller-1", memberUUID: "member-1", joined: msAt(48, 569)}
	second = queuedStay{queue: queue, channel: "caller-1", memberUUID: "member-2", joined: joinedAgain}
	c.Handle(t.Context(), first.start())
	c.Handle(t.Context(), first.event("agent-offering", msAt(48, 609), nil))
	c.Handle(t.Context(), first.bridged(msAt(48, 639)))
	return callID, second, first.ended(joinedAgain.Add(70*time.Millisecond), "Terminated", "")
}

// isWaitingInTheSecondStay checks the three accounts of a caller who waits after
// a transfer: the waiting line, the call's current stay and the event stream,
// which has announced one QUEUE_LEFT, the first stay's at its bridge.
func isWaitingInTheSecondStay(t *testing.T, c *Coordinator, pub *capturingPublisher, callID uuid.UUID, second queuedStay) {
	t.Helper()
	line := c.AllWaitingCalls()
	if len(line) != 1 || line[0].QueueName != second.queue || !line[0].JoinedAt.Equal(second.joined) {
		t.Errorf("waiting line = %+v, want the caller in %s since %s", line, second.queue, second.joined)
	}
	snap := snapshotOf(t, c.registry, callID)
	if q := snap.Queue; q.Name != second.queue || !q.JoinedAt.Equal(second.joined) || !q.LeftAt.IsZero() || q.Cause != "" {
		t.Errorf("the call's queue = %+v, want %s joined at %s and not left", q, second.queue, second.joined)
	}
	if left := ofType(pub, events.TypeQueueLeft); len(left) != 1 {
		t.Errorf("published %d QUEUE_LEFT events, want the first stay's only: %+v", len(left), left)
	}
	counts := ofType(pub, events.TypeQueueCount)
	if last := counts[len(counts)-1]; last.Payload["queueName"] != second.queue || last.Payload["waiting"] != 1 {
		t.Errorf("last QUEUE_COUNT = %+v, want 1 waiting in %s", last.Payload, second.queue)
	}
}

// An agent transfers their caller to a queue. The switch ends the first stay
// only then, and says so after the second join: an end belongs to the stay it
// names, not to whichever the caller is in (#1183).
func TestTheEndOfAnEarlierStayDoesNotEndTheCurrentOne(t *testing.T) {
	t.Parallel()
	for name, joinedAgain := range map[string]time.Time{
		"half a second after the first join": msAt(49, 49),
		"a minute after the first join":      msAt(108, 49),
	} {
		for _, queue := range []string{"support-zh", "support-en"} {
			for _, isEndFirst := range []bool{false, true} {
				t.Run(name+"/"+queue+"/end before the join="+strconv.FormatBool(isEndFirst), func(t *testing.T) {
					t.Parallel()
					c, pub := waitingFixture(t)
					callID, second, lateEnd := transferredBack(t, c, queue, joinedAgain)
					if isEndFirst {
						c.Handle(t.Context(), lateEnd)
						c.Handle(t.Context(), second.start())
					} else {
						c.Handle(t.Context(), second.start())
						c.Handle(t.Context(), lateEnd)
					}

					isWaitingInTheSecondStay(t, c, pub, callID, second)
					stays := snapshotOf(t, c.registry, callID).QueueStays
					if len(stays) != 2 || stays[0].Cause != "Terminated" || !stays[0].LeftAt.Equal(lateEnd.LeftAt) ||
						!stays[0].BridgedAt.Equal(msAt(48, 639)) {
						t.Errorf("stays = %+v, want two, the first bridged and with its own end", stays)
					}
				})
			}
		}
	}
}

// However the second stay ends, the caller leaves the line then, once. Only the
// first ending is a hangup: a caller who overflows to a bot stays on the line
// for minutes, so an end that was not recognised would leave a ghost.
func TestTheSecondStayEndsOnce(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(queuedStay) SwitchEvent{
		"hangup": func(queuedStay) SwitchEvent {
			return raw("CHANNEL_HANGUP_COMPLETE", "caller-1", "inbound", stampedAt(80, nil))
		},
		"cancel":  func(s queuedStay) SwitchEvent { return s.ended(at(80), "Cancel", "BREAK_OUT") },
		"bridge":  func(s queuedStay) SwitchEvent { return s.bridged(at(80)) },
		"timeout": func(s queuedStay) SwitchEvent { return s.ended(at(80), "Cancel", "TIMEOUT") },
	} {
		for _, queue := range []string{"support-zh", "support-en"} {
			t.Run(name+"/"+queue, func(t *testing.T) {
				t.Parallel()
				c, pub := waitingFixture(t)
				callID, second, lateEnd := transferredBack(t, c, queue, msAt(49, 49))
				c.Handle(t.Context(), second.start())
				c.Handle(t.Context(), lateEnd)
				isWaitingInTheSecondStay(t, c, pub, callID, second)

				c.Handle(t.Context(), end(second))
				if line := c.AllWaitingCalls(); len(line) != 0 {
					t.Errorf("still in the line: %+v", line)
				}
				left := ofType(pub, events.TypeQueueLeft)
				if len(left) != 2 || left[1].Payload["queueName"] != queue || left[1].Payload["waitSec"] != 30 {
					t.Errorf("QUEUE_LEFT = %+v, want one more, for %s after 30 s", left, queue)
				}
				counts := ofType(pub, events.TypeQueueCount)
				if last := counts[len(counts)-1]; last.Payload["queueName"] != queue || last.Payload["waiting"] != 0 {
					t.Errorf("last QUEUE_COUNT = %+v, want nobody in %s", last.Payload, queue)
				}
			})
		}
	}
}

// The one transferred back waits behind a caller who joined in the meantime.
func TestATransferredCallerQueuesBehindWhoeverJoinedBefore(t *testing.T) {
	t.Parallel()
	c, pub := waitingFixture(t)
	_, second, lateEnd := transferredBack(t, c, "support-zh", msAt(49, 49))
	c.Handle(t.Context(), queuedStay{queue: "support-zh", channel: "caller-2", memberUUID: "member-3", joined: msAt(48, 800)}.start())
	c.Handle(t.Context(), second.start())
	c.Handle(t.Context(), lateEnd)

	line := c.WaitingCalls([]uuid.UUID{supportZH.ID})
	if len(line) != 2 || line[0].channelID != "caller-2" || line[1].channelID != "caller-1" {
		t.Errorf("waiting line = %+v, want caller-2 and then caller-1", line)
	}
	counts := ofType(pub, events.TypeQueueCount)
	if last := counts[len(counts)-1]; last.Payload["waiting"] != 2 {
		t.Errorf("last QUEUE_COUNT = %+v, want 2 waiting", last.Payload)
	}
}

// The first stay's bridge was never announced, so its entry is still in the line
// when the caller joins the queue again: that is a new wait, not the same join
// announced twice.
func TestAJoinAfterAMissedBridgeStartsANewWait(t *testing.T) {
	t.Parallel()
	c, _ := waitingFixture(t)
	callID := onACall(t, c, "caller-1")
	first := queuedStay{queue: "support-zh", channel: "caller-1", memberUUID: "member-1", joined: msAt(48, 569)}
	second := queuedStay{queue: "support-zh", channel: "caller-1", memberUUID: "member-2", joined: msAt(108, 49)}
	c.Handle(t.Context(), first.start())
	c.Handle(t.Context(), second.start())
	c.Handle(t.Context(), first.ended(msAt(108, 119), "Terminated", ""))

	line := c.AllWaitingCalls()
	if len(line) != 1 || !line[0].JoinedAt.Equal(second.joined) {
		t.Errorf("waiting line = %+v, want one caller since %s", line, second.joined)
	}
	if q := snapshotOf(t, c.registry, callID).Queue; !q.JoinedAt.Equal(second.joined) || !q.LeftAt.IsZero() {
		t.Errorf("the call's queue = %+v, want joined at %s and not left", q, second.joined)
	}
}

// The two stays move to another call when the caller's channel turns out to
// belong to it, and stay two however close their joins are.
func TestTwoCloseStaysSurviveAMerge(t *testing.T) {
	t.Parallel()
	c, _ := waitingFixture(t)
	first := queuedStay{queue: "support-zh", channel: "caller-1", memberUUID: "member-1", joined: msAt(48, 569)}
	second := queuedStay{queue: "support-zh", channel: "caller-1", memberUUID: "member-2", joined: msAt(49, 49)}
	c.Handle(t.Context(), raw("CHANNEL_CREATE", "caller-1", "inbound", stampedAt(0, nil)))
	c.Handle(t.Context(), first.start())
	c.Handle(t.Context(), first.bridged(msAt(48, 639)))
	c.Handle(t.Context(), second.start())

	minted := uuid.Must(uuid.NewV7())
	c.Handle(t.Context(), raw("CHANNEL_ANSWER", "caller-1", "inbound",
		stampedAt(50, map[string]string{"variable_aicc_call_id": minted.String()})))
	c.Handle(t.Context(), first.ended(msAt(50, 119), "Terminated", ""))

	stays := snapshotOf(t, c.registry, minted).QueueStays
	if len(stays) != 2 || stays[0].Cause != "Terminated" || !stays[1].JoinedAt.Equal(second.joined) || !stays[1].LeftAt.IsZero() {
		t.Errorf("stays = %+v, want both, the first ended and the second not", stays)
	}
}

// queueLedger keeps the queue_events rows with the queue each names.
type queueLedger struct {
	memoryLedger
	rows []string
}

func (l *queueLedger) InsertQueueEvent(_ context.Context, _ time.Time, _ *uuid.UUID, queueID uuid.UUID,
	event string, _ *uuid.UUID, waitMs int) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	name := map[uuid.UUID]string{supportEN.ID: "support-en", supportZH.ID: "support-zh"}[queueID]
	l.rows = append(l.rows, fmt.Sprintf("%s %s %d", name, event, waitMs))
	return nil
}

// The ledger's rows name the queue and the wait of the event itself: the first
// stay's LEFT is never booked on the second.
func TestTheFirstStaysEndIsBookedOnItsOwnQueue(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c, _ := waitingFixture(t)
		ledger := &queueLedger{}
		c.AttachCDR(NewCDRAssembler(ledger, nil, nil, quietLog()))
		_, second, lateEnd := transferredBack(t, c, "support-en", msAt(49, 49))
		c.Handle(t.Context(), second.start())
		c.Handle(t.Context(), lateEnd)
		c.Handle(t.Context(), second.ended(at(80), "Cancel", "BREAK_OUT"))

		// Written in the background: wait out any write still on its way, in the
		// bubble's time. They come in no order.
		time.Sleep(time.Minute)
		synctest.Wait()
		slices.Sort(ledger.rows)
		want := []string{"support-en ABANDONED 31000", "support-en JOINED 0", "support-zh BRIDGED 639",
			"support-zh JOINED 0", "support-zh LEFT 1000", "support-zh OFFERED 0"}
		if !slices.Equal(ledger.rows, want) {
			t.Errorf("queue_events = %q, want %q", ledger.rows, want)
		}
	})
}
