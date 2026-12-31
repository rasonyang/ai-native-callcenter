// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// heldLedger is a ledger whose writes of a row wait until the test lets them
// go, and which can be read like the real one: a call has the row written last.
type heldLedger struct {
	memoryLedger
	// entered receives one for each write that has begun.
	entered chan struct{}
	// release lets the writes go once it is closed.
	release chan struct{}
	// err is what a write ends with; the row is then not there.
	err error

	readMu sync.Mutex
	rows   map[uuid.UUID]store.CDR
	ended  map[uuid.UUID]time.Time
	// endedBy is each side told to a row already written, in order.
	endedBy map[uuid.UUID][]string
}

func newHeldLedger() *heldLedger {
	return &heldLedger{entered: make(chan struct{}, 4), release: make(chan struct{}),
		rows: map[uuid.UUID]store.CDR{}, ended: map[uuid.UUID]time.Time{}, endedBy: map[uuid.UUID][]string{}}
}

func (l *heldLedger) InsertCDR(_ context.Context, cdr store.CDR) error {
	l.entered <- struct{}{}
	<-l.release
	if l.err != nil {
		return l.err
	}
	l.put(cdr)
	return nil
}

func (l *heldLedger) put(cdr store.CDR) {
	l.readMu.Lock()
	defer l.readMu.Unlock()
	l.rows[cdr.CallID] = cdr
}

func (l *heldLedger) MarkRecordingStarted(context.Context, uuid.UUID) error { return nil }

func (l *heldLedger) MarkCallEnded(_ context.Context, callID uuid.UUID, endedAt time.Time) error {
	l.readMu.Lock()
	defer l.readMu.Unlock()
	l.ended[callID] = endedAt
	return nil
}

func (l *heldLedger) MarkCallEndedBy(_ context.Context, callID uuid.UUID, endedBy string) error {
	l.readMu.Lock()
	defer l.readMu.Unlock()
	l.endedBy[callID] = append(l.endedBy[callID], endedBy)
	return nil
}

// eventRead is one CALL_CDR and what a client that reads the ledger the moment
// it has the event gets.
type eventRead struct {
	event  events.Event
	scope  events.Scope
	row    store.CDR
	hasRow bool
	// isEndNoted: the row reads as that of a call that has ended.
	isEndNoted bool
}

// readingClient follows the stream and reads the ledger on every CALL_CDR.
// The read is inside Publish, so nothing can happen between the two.
type readingClient struct {
	ledger *heldLedger
	reads  chan eventRead
}

func (c *readingClient) Publish(_ context.Context, ev events.Event, scope events.Scope) events.Event {
	if ev.Type == events.TypeCallCDR {
		c.ledger.readMu.Lock()
		row, hasRow := c.ledger.rows[*ev.CallID]
		_, isEndNoted := c.ledger.ended[*ev.CallID]
		c.ledger.readMu.Unlock()
		c.reads <- eventRead{event: ev, scope: scope, row: row, hasRow: hasRow, isEndNoted: isEndNoted}
	}
	return ev
}

// heldStorage has no recording to give, and says so only when it is let go.
type heldStorage struct {
	finishedStorage
	release chan struct{}
}

func (s heldStorage) Ingest(ctx context.Context, key string) (int64, error) {
	<-s.release
	return s.finishedStorage.Ingest(ctx, key)
}

// writtenRig is a registry with an assembler attached, whose ledger holds each
// write back and whose recording storage holds each booking back.
type writtenRig struct {
	*cdrEventRig
	ledger    *heldLedger
	client    *readingClient
	assembler *CDRAssembler
	logs      *logCapture
	booking   heldStorage
}

func newWrittenRig(t *testing.T) *writtenRig {
	t.Helper()
	ledger := newHeldLedger()
	client := &readingClient{ledger: ledger, reads: make(chan eventRead, 4)}
	registry := NewRegistry(client)
	t.Cleanup(registry.Shutdown)
	logs := &logCapture{}
	booking := heldStorage{finishedStorage{reached: make(chan struct{})}, make(chan struct{})}
	assembler := NewCDRAssembler(ledger, staticQueues{}, booking, slog.New(logs))
	assembler.flushWait = 0
	NewCoordinator(registry, nil, oneAgent{}, nullPublisher{}).AttachCDR(assembler)
	return &writtenRig{cdrEventRig: &cdrEventRig{registry: registry}, ledger: ledger, client: client,
		assembler: assembler, logs: logs, booking: booking}
}

// writeHeld waits until the row is being written and the registry has let go
// of the call.
func (r *writtenRig) writeHeld(t *testing.T, callID uuid.UUID) {
	t.Helper()
	select {
	case <-r.ledger.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("no row was being written")
	}
	waitFor(t, func() bool { return !r.registry.IsLive(callID) })
}

// noEvent holds that CALL_CDR has not been sent. The wait can only miss one.
func (r *writtenRig) noEvent(t *testing.T, while string) {
	t.Helper()
	select {
	case got := <-r.client.reads:
		t.Errorf("CALL_CDR was sent %s; a client reading on it got row %v (status %q)",
			while, got.hasRow, got.row.Status)
	case <-time.After(50 * time.Millisecond):
	}
}

func (r *writtenRig) event(t *testing.T) eventRead {
	t.Helper()
	select {
	case got := <-r.client.reads:
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("CALL_CDR was never sent")
		return eventRead{}
	}
}

// noSecond lets the booking go, which is the last thing done for a finished
// call, and holds that no other CALL_CDR was sent.
func (r *writtenRig) noSecond(t *testing.T) {
	t.Helper()
	close(r.booking.release)
	select {
	case <-r.booking.reached:
	case <-time.After(5 * time.Second):
		t.Fatal("the recording was never looked for")
	}
	if len(r.client.reads) != 0 {
		t.Error("CALL_CDR was sent twice")
	}
}

// writtenCall is a call the platform's own path writes the row of.
type writtenCall struct {
	name     string
	callType events.CallType
	legs     []cdrEventLeg
	bot      BotShare
	events   []SwitchEvent
	// provisional: the bot left a row as it handed the call on.
	provisional  bool
	status       string
	missedReason string
	agentIDs     []uuid.UUID
}

func writtenCalls() []writtenCall {
	caller := cdrEventLeg{channelID: "caller", number: "13800138000", createdAt: at(0)}
	bot := cdrEventLeg{channelID: "bot", number: "95001", isBotLeg: true, createdAt: atMs(500)}
	handedOver := BotShare{DID: "95001", Sec: 8, IsStamped: true, IsSessionStarted: true, Summary: "wants a person"}
	toTheQueue := []SwitchEvent{
		answerAt("caller", atMs(400)),
		answerAt("bot", atMs(1500)),
		bridgeAt("caller", "bot", atMs(1500)),
		unbridgeAt("caller", "bot", at(10)),
		hangupAt("bot", "NORMAL_CLEARING", at(10)),
		{Kind: KindQueueMemberJoined, ChannelID: "caller", Queue: "support", OccurredAt: at(10), JoinedAt: at(10)},
	}
	return []writtenCall{
		{
			name: "handed to a queue and answered", callType: events.CallTypeInbound,
			legs: []cdrEventLeg{caller, bot,
				{channelID: "phone-1002", number: "1002", extension: "1002", agentID: &agent1002, createdAt: at(11)}},
			bot: handedOver,
			events: append(slices.Clone(toTheQueue),
				answerAt("phone-1002", at(15)),
				bridgeAt("caller", "phone-1002", at(15)),
				SwitchEvent{Kind: KindQueueBridgeStart, ChannelID: "caller", Queue: "support", OccurredAt: at(15), JoinedAt: at(10)},
				hangupAt("phone-1002", "NORMAL_CLEARING", at(60)),
				hangupAt("caller", "NORMAL_CLEARING", at(60))),
			provisional: true, status: store.CDRStatusAnswered, agentIDs: []uuid.UUID{agent1002},
		},
		{
			name: "handed on and abandoned", callType: events.CallTypeInbound,
			legs: []cdrEventLeg{caller, bot}, bot: handedOver,
			events: append(slices.Clone(toTheQueue),
				SwitchEvent{Kind: KindQueueMemberLeft, ChannelID: "caller", Queue: "support", OccurredAt: at(26),
					JoinedAt: at(10), LeftAt: at(26), Cause: "Cancel"},
				hangupAt("caller", "NORMAL_CLEARING", at(26))),
			provisional: true, status: store.CDRStatusNoAnswer, missedReason: MissedAbandonedWaiting,
		},
		{
			name: "a direct extension call", callType: events.CallTypeInternal,
			legs: []cdrEventLeg{placingLeg(),
				{channelID: "phone-1002", number: "1002", extension: "1002", agentID: &agent1002, createdAt: at(1)}},
			events: []SwitchEvent{
				answerAt("phone-1001", atMs(900)),
				answerAt("phone-1002", at(6)),
				bridgeAt("phone-1001", "phone-1002", at(6)),
				hangupAt("phone-1002", "NORMAL_CLEARING", at(46)),
				hangupAt("phone-1001", "NORMAL_CLEARING", at(46)),
			},
			status: store.CDRStatusAnswered, agentIDs: []uuid.UUID{agent1002, agent1001},
		},
		{
			name: "an outbound call nobody answered", callType: events.CallTypeOutbound,
			legs: []cdrEventLeg{placingLeg(),
				{channelID: "customer", number: "18688886679", createdAt: at(1)}},
			events: []SwitchEvent{
				answerAt("phone-1001", atMs(700)),
				hangupAt("customer", "NO_ANSWER", at(31)),
				hangupAt("phone-1001", "NORMAL_CLEARING", at(31)),
			},
			status: store.CDRStatusNoAnswer, agentIDs: []uuid.UUID{agent1001},
		},
	}
}

// finish plays the call to its last hangup and returns its id.
func (r *writtenRig) finish(t *testing.T, c writtenCall) uuid.UUID {
	t.Helper()
	callID := uuid.Must(uuid.NewV7())
	r.finishAs(t, callID, c)
	return callID
}

func (r *writtenRig) finishAs(t *testing.T, callID uuid.UUID, c writtenCall) {
	t.Helper()
	r.start(t, callID, c.callType, true, c.legs...)
	if err := r.registry.Do(callID, func(call *Call) {
		call.Bot = c.bot
		call.MergeUserData(map[string]any{"ticketId": "T-1"})
	}); err != nil {
		t.Fatal(err)
	}
	if c.provisional {
		r.ledger.put(store.CDR{CallID: callID, Status: store.CDRStatusNoAnswer})
	}
	r.play(t, c.events...)
}

// Whoever reads the ledger on CALL_CDR gets the call's final row: the event
// waits for the write (#1063).
func TestTheCDREventIsSentOnceTheRowIsThereToBeRead(t *testing.T) {
	t.Parallel()
	for _, tc := range writtenCalls() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rig := newWrittenRig(t)
			callID := rig.finish(t, tc)
			rig.writeHeld(t, callID)
			rig.noEvent(t, "while the row was being written")

			close(rig.ledger.release)
			got := rig.event(t)
			if !got.hasRow || got.row.Status != tc.status || got.row.MissedReason != tc.missedReason ||
				!slices.Equal(got.row.AgentIDs, tc.agentIDs) || len(got.row.Legs) == 0 {
				t.Errorf("read on the event = %+v (there: %v), want the final row: %s %q agents %v",
					got.row, got.hasRow, tc.status, tc.missedReason, tc.agentIDs)
			}
			if !got.isEndNoted {
				t.Error("the row did not yet read as that of a call that has ended")
			}
			// Booked already or not, the recording is not waited for: the
			// storage has not been let go.
			if endedAt, _ := got.event.Payload["endedAt"].(time.Time); !endedAt.Equal(tc.events[len(tc.events)-1].OccurredAt) {
				t.Errorf("endedAt = %v, want the call's end", got.event.Payload["endedAt"])
			}
			// The call's own data, not what the assembler adds to the row's.
			if len(got.event.UserData) != 1 || got.event.UserData["ticketId"] != "T-1" {
				t.Errorf("userData = %v, want the call's own", got.event.UserData)
			}
			rig.noSecond(t)
		})
	}
}

// A write that fails keeps nothing back: the event is also what tells a live
// transcript that the call ended.
func TestTheCDREventIsSentWhenTheWriteFails(t *testing.T) {
	t.Parallel()
	rig := newWrittenRig(t)
	rig.ledger.err = errors.New("the database is away")
	callID := rig.finish(t, writtenCalls()[1])
	rig.writeHeld(t, callID)
	rig.noEvent(t, "before the write had failed")
	close(rig.ledger.release)
	if got := rig.event(t); got.event.CallID == nil || *got.event.CallID != callID {
		t.Errorf("CALL_CDR for %v, want %s", got.event.CallID, callID)
	}
	rig.noSecond(t)
}

// A leg the switch still reports after its call ended opens the call again under
// the same id, and it can end again before the first row is written: two writes
// then end, and the event of one id is sent for the first of them.
func TestACallThatEndsTwiceSendsOneCDREvent(t *testing.T) {
	t.Parallel()
	rig := newWrittenRig(t)
	callID := rig.finish(t, writtenCalls()[2])
	rig.writeHeld(t, callID)
	close(rig.ledger.release)
	rig.event(t)
	rig.noSecond(t)
	rig.registry.sendCDREvent(callID) // the end of the other write
	if len(rig.client.reads) != 0 {
		t.Error("CALL_CDR was sent twice")
	}
}

// botKeptCall is a call a bot answered and kept: its row is the bot's to write.
func botKeptCall() writtenCall {
	return writtenCall{
		callType: events.CallTypeInbound,
		legs: []cdrEventLeg{
			{channelID: "caller", number: "13800138000", createdAt: at(0)},
			{channelID: "bot", number: "95001", isBotLeg: true, createdAt: atMs(500)},
		},
		bot: BotShare{DID: "95001", IsSessionStarted: true},
		events: []SwitchEvent{
			answerAt("caller", atMs(400)),
			answerAt("bot", atMs(1500)),
			bridgeAt("caller", "bot", atMs(1500)),
			hangupAt("caller", "NORMAL_CLEARING", at(40)),
			hangupAt("bot", "NORMAL_CLEARING", at(40)),
		},
	}
}

// boundRig is a writtenRig whose bound is let run out by hand: asked receives
// how long each wait was to be, and closing out ends them.
func boundRig(t *testing.T) (rig *writtenRig, asked chan time.Duration, out chan time.Time) {
	t.Helper()
	rig = newWrittenRig(t)
	close(rig.ledger.release)
	asked, out = make(chan time.Duration, 4), make(chan time.Time)
	rig.assembler.after = func(d time.Duration) <-chan time.Time {
		asked <- d
		return out
	}
	return rig, asked, out
}

func awaitAsked(t *testing.T, asked chan time.Duration) time.Duration {
	t.Helper()
	select {
	case d := <-asked:
		return d
	case <-time.After(5 * time.Second):
		t.Fatal("nothing waited for the bot's session")
		return 0
	}
}

const boundLog = "the bot's session has not ended; CALL_CDR is sent without waiting for its row"

// A bot's session that never ends keeps CALL_CDR back until the bound and no
// longer, and the log names the call. The session ending afterwards sends no
// second one.
func TestTheCDREventDoesNotWaitForeverForTheBotsRow(t *testing.T) {
	t.Parallel()
	rig, asked, out := boundRig(t)
	callID := uuid.Must(uuid.NewV7())
	ended := rig.registry.BotSessionRuns(callID)
	rig.finishAs(t, callID, botKeptCall())
	if d := awaitAsked(t, asked); d != botRowWait {
		t.Errorf("the wait is bounded by %s, want %s", d, botRowWait)
	}
	rig.noEvent(t, "before the bound")
	close(out)
	if got := rig.event(t); *got.event.CallID != callID || got.hasRow {
		t.Errorf("CALL_CDR for %s (row there: %v), want %s with no row", got.event.CallID, got.hasRow, callID)
	}
	rig.logs.mu.Lock()
	isLogged := slices.ContainsFunc(rig.logs.lines, func(l logLine) bool {
		return l.level == slog.LevelError && l.msg == boundLog && l.attrs["callId"] == callID
	})
	rig.logs.mu.Unlock()
	if !isLogged {
		t.Error("the bound was reached and no ERROR names the call")
	}
	ended()
	rig.noSecond(t)
}

// A caller sent back to the bot has a second session while the first may still
// be writing: the event waits for both, whichever ends first.
func TestTheCDREventWaitsForEveryBotSessionOfTheCall(t *testing.T) {
	t.Parallel()
	for _, isFirstLast := range []bool{false, true} {
		rig, asked, _ := boundRig(t)
		callID := uuid.Must(uuid.NewV7())
		one, other := rig.registry.BotSessionRuns(callID), rig.registry.BotSessionRuns(callID)
		if isFirstLast {
			one, other = other, one
		}
		rig.finishAs(t, callID, botKeptCall())
		awaitAsked(t, asked)
		one()
		rig.noEvent(t, "while a session of the call was still running")
		rig.ledger.put(store.CDR{CallID: callID, Status: store.CDRStatusAnswered})
		other()
		if got := rig.event(t); !got.hasRow || !got.isEndNoted {
			t.Errorf("read on the event: there %v, end noted %v; want the bot's row of an ended call",
				got.hasRow, got.isEndNoted)
		}
		rig.noSecond(t)
	}
}

// What the event says and who gets it are the call's as it ended, also when it
// is sent after the call has left the registry: the agent on the call, the
// staff of the queue the caller was still waiting in, a supervisor of anybody
// the call touched, and nobody else.
func TestTheCDREventReachesTheSamePeopleAfterTheCallHasGone(t *testing.T) {
	t.Parallel()
	a1, a2, bystander := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	person := func(agentID *uuid.UUID, queues ...uuid.UUID) events.Subscriber {
		return events.Subscriber{UserID: uuid.Must(uuid.NewV7()), AgentID: agentID, QueueIDs: queues}
	}
	supervises := func(s events.Supervised) events.Subscriber {
		return events.Subscriber{UserID: uuid.Must(uuid.NewV7()), Supervised: &s}
	}
	who := map[string]events.Subscriber{
		"the agent on the call":              person(&a1, supportEN.ID),
		"an agent on neither call nor queue": person(&bystander),
		"staff of support-en":                person(&a2, supportEN.ID),
		"staff of support-zh":                person(&a2, supportZH.ID),
		"a supervisor of support-en":         supervises(events.Supervised{QueueIDs: []uuid.UUID{supportEN.ID}}),
		"a supervisor of support-zh":         supervises(events.Supervised{QueueIDs: []uuid.UUID{supportZH.ID}}),
		"a supervisor of the agent":          supervises(events.Supervised{AgentIDs: []uuid.UUID{a1}}),
		"a supervisor of nobody on it":       supervises(events.Supervised{AgentIDs: []uuid.UUID{bystander}}),
		"an administrator":                   {UserID: uuid.Must(uuid.NewV7()), SeesEveryCall: true},
	}
	for _, tc := range []struct {
		name string
		// isAnswered: A1 takes the caller out of support-en. Otherwise the
		// caller hangs up waiting there.
		isAnswered bool
		want       []string
	}{
		{name: "abandoned in support-en", want: []string{"a supervisor of support-en", "an administrator",
			"staff of support-en", "the agent on the call"}}, // A1 as support-en's staff
		{name: "answered by A1", isAnswered: true, want: []string{"a supervisor of support-en",
			"a supervisor of the agent", "an administrator", "the agent on the call"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			hub := events.NewHub(events.NewSequence(&offsetSeq{}, "events"))
			registry := NewRegistry(hub)
			t.Cleanup(registry.Shutdown)
			c := NewCoordinator(registry, nil, queueAgents{byExtension: map[string]uuid.UUID{"1001": a1}}, hub)
			c.AttachQueues(fakeQueues{})
			ledger := newHeldLedger()
			c.AttachCDR(NewCDRAssembler(ledger, staticQueues{"support-en": supportEN.ID}, nil, quietLog()))

			callID := uuid.Must(uuid.NewV7())
			vars := map[string]string{"variable_aicc_call_id": callID.String()}
			c.Handle(ctx, raw("CHANNEL_CREATE", "caller", "inbound", stampedAt(0, vars)))
			c.Handle(ctx, raw("CHANNEL_ANSWER", "caller", "inbound", stampedAt(0, vars)))
			c.Handle(ctx, ccEvent("member-queue-start", "support-en", "caller", 2, nil))
			if tc.isAnswered {
				c.Handle(ctx, raw("CHANNEL_CREATE", "a1-chan", "outbound", stampedAt(3, map[string]string{
					"variable_dialed_user": "1001", "variable_aicc_parent_channel": "caller", "Caller-Context": "aicc"})))
				c.Handle(ctx, raw("CHANNEL_ANSWER", "a1-chan", "outbound", stampedAt(5, vars)))
				c.Handle(ctx, raw("CHANNEL_BRIDGE", "a1-chan", "outbound",
					stampedAt(5, merged(vars, map[string]string{"Other-Leg-Unique-ID": "caller"}))))
				c.Handle(ctx, ccEvent("bridge-agent-start", "support-en", "caller", 5, joinedHeaders(2)))
				c.Handle(ctx, raw("CHANNEL_HANGUP_COMPLETE", "a1-chan", "outbound", stampedAt(20, vars)))
			}
			var call *Call
			if err := registry.Do(callID, func(c *Call) {
				call = c
				c.MergeUserData(map[string]any{"ticketId": "at the end"})
			}); err != nil {
				t.Fatal(err)
			}
			c.Handle(ctx, raw("CHANNEL_HANGUP_COMPLETE", "caller", "inbound", stampedAt(20, vars)))

			select {
			case <-ledger.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("no row was being written")
			}
			waitFor(t, func() bool { return !registry.IsLive(callID) })
			// Whoever subscribes now hears the held event alone. Work still
			// queued for the actor can touch the call after it ended.
			subs := map[string]*events.Subscription{}
			for name, s := range who {
				subs[name], _, _ = hub.Subscribe(s, 0)
				defer subs[name].Close()
			}
			call.MergeUserData(map[string]any{"ticketId": "too late"})
			close(ledger.release)

			var told events.Event
			select {
			case told = <-subs["an administrator"].C:
			case <-time.After(5 * time.Second):
				t.Fatal("CALL_CDR was never sent")
			}
			if told.Type != events.TypeCallCDR || told.QueueID == nil || *told.QueueID != supportEN.ID ||
				told.UserData["ticketId"] != "at the end" {
				t.Errorf("sent %s, queueId %v, userData %v; want CALL_CDR of support-en with the data the call ended with",
					told.Type, told.QueueID, told.UserData)
			}
			// Publish holds the hub's lock until everybody has the event, and
			// this waits for it.
			hub.SubscriberCount()
			got := []string{"an administrator"}
			for name, sub := range subs {
				if n := len(drainSub(sub)); n == 1 {
					got = append(got, name)
				} else if n > 1 || name == "an administrator" && n != 0 {
					t.Errorf("%s received %d events more than one", name, n)
				}
			}
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Errorf("received by %q\nwant        %q", got, tc.want)
			}
		})
	}
}

// The bot writes the row of a call it keeps and cannot say who hung up. The
// switch can, and the row is told once that row is there (#1180): only for a
// call placed to a customer, whose first leg is the customer's, and before
// CALL_CDR, so whoever reads the ledger on it reads the side too.
func TestTheBotsRowIsToldWhichSideEndedAPlacedCall(t *testing.T) {
	t.Parallel()
	hangupBy := func(by EndedBy) []SwitchEvent {
		events := slices.Clone(botKeptCall().events[:3])
		customer := hangupAt("caller", "NORMAL_CLEARING", at(40))
		customer.EndedBy = by
		bot := hangupAt("bot", "NORMAL_CLEARING", at(40))
		bot.EndedBy = EndedByPlatform // the bot's own leg says nothing about the customer
		return append(events, customer, bot)
	}
	outbound := func(by EndedBy) writtenCall {
		c := botKeptCall()
		c.callType, c.events, c.provisional = events.CallTypeOutbound, hangupBy(by), true
		return c
	}
	inbound := outbound(EndedByPeer)
	inbound.callType = events.CallTypeInbound
	agents := writtenCalls()[3]
	agents.events = slices.Clone(agents.events)
	for i := range agents.events {
		if agents.events[i].Kind == KindChannelHangup {
			agents.events[i].EndedBy = EndedByPeer
		}
	}

	for _, tc := range []struct {
		name string
		call writtenCall
		want []string
	}{
		{"the customer hung up", outbound(EndedByPeer), []string{"PEER"}},
		{"the platform hung up", outbound(EndedByPlatform), []string{"PLATFORM"}},
		{"the switch did not say", outbound(""), nil},
		{"a call a customer placed", inbound, nil},
		{"a call an agent placed", agents, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rig := newWrittenRig(t)
			close(rig.ledger.release)
			callID := rig.finish(t, tc.call)
			rig.event(t)
			rig.ledger.readMu.Lock()
			defer rig.ledger.readMu.Unlock()
			if got := rig.ledger.endedBy[callID]; !slices.Equal(got, tc.want) {
				t.Errorf("the row was told %v, want %v", got, tc.want)
			}
		})
	}
}
