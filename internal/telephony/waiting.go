// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/events"
)

// QueueSummary is what a queue is called and what it promises, as the waiting
// line needs it. The switch speaks in queue names; every screen speaks in ids,
// display names and a target to measure a wait against.
type QueueSummary struct {
	ID              uuid.UUID
	Name            string
	DisplayName     string
	SLAThresholdSec int
}

// QueueCatalog resolves the switch's name for a queue into its configuration.
//
// A port rather than the catalog service itself: this package owns which
// callers are waiting and nothing else, and how queues are configured is not
// its business.
type QueueCatalog interface {
	QueueByName(ctx context.Context, name string) (QueueSummary, bool)
	// Queues is every queue this system configures, which is the list to ask
	// the switch about when rebuilding who is waiting. The switch will only be
	// asked about queues we could render anyway.
	Queues(ctx context.Context) ([]QueueSummary, error)
}

// WaitingCall is one caller in a queue who has not reached anybody yet.
type WaitingCall struct {
	CallID           uuid.UUID       `json:"callId"`
	CallType         events.CallType `json:"callType"`
	FromNumber       string          `json:"fromNumber"`
	QueueID          uuid.UUID       `json:"queueId"`
	QueueName        string          `json:"queueName"`
	QueueDisplayName string          `json:"queueDisplayName"`
	SLAThresholdSec  int             `json:"slaThresholdSec"`
	JoinedAt         time.Time       `json:"joinedAt"`
	Language         string          `json:"language,omitempty"`
	UserData         map[string]any  `json:"userData,omitempty"`

	// channelID is the member's own channel, which is how the switch names
	// this caller and the only identifier that survives a merge.
	channelID string
	// stayID is the passage this entry is about (SwitchEvent.QueueStayID).
	stayID string
	// isResumed is SwitchEvent.IsResumed.
	isResumed bool
}

// WaitingLine is who is queued right now, per queue.
//
// mod_callcenter holds this in its own tables and reports a bare count; a
// waiting *list* is the agent-facing form of the same fact and nothing else
// publishes it. It is kept here rather than derived from the call registry
// because "in a queue" is a queue fact: a call that is parked, ringing or
// talking looks identical from the call's own state.
//
// Keyed by the member channel: a call's identity can change under a merge, and
// the channel the switch queued cannot.
type WaitingLine struct {
	mu      sync.Mutex
	waiting map[string]WaitingCall
	// resumed is when each resumed passage began (placeResumed), in order. It
	// outlives the entry above, and the call: the end of the passage comes last.
	resumed map[passage][]time.Time
}

// passage names a caller's passages through a queue that share the switch's id.
// The channel keeps a call's passage apart from the one it resumed in another.
type passage struct{ channelID, stayID string }

// NewWaitingLine builds an empty waiting line.
func NewWaitingLine() *WaitingLine {
	return &WaitingLine{waiting: make(map[string]WaitingCall), resumed: make(map[passage][]time.Time)}
}

// placeResumed gives an event of a resumed passage the time of the resume. The
// switch does not: a bridge, and the end after it, carry the time of the first
// join. The member listing can tell of a resume before the events the switch has
// queued are handled, so an event from before it is not of that passage but of the
// one it happened in (isSinceResume, #1235). One resume read twice, off the event's
// clock and in the whole seconds of the listing, keeps the first reading
// (sameJoin). The leaving time is in whole seconds too, so one in the second of the
// resume is moved up to it: nobody leaves before they are back. Any other event is
// returned as it is. known is the passages of the event's stay as the call knows
// them: an end in the second of a resume belongs to the resumed passage when the
// one directly before it is over already, or the end's joined time is the resume's
// (isSinceResume).
func (w *WaitingLine) placeResumed(ev SwitchEvent, known []stayPassage) SwitchEvent {
	if ev.QueueStayID == "" {
		return ev
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	key := passage{ev.MemberChannelID, ev.QueueStayID}
	resumes := w.resumed[key]
	i := len(resumes) - 1
	if ev.IsResumed {
		for i >= 0 && !sameJoin(ev.JoinedAt, resumes[i]) {
			i--
		}
		if i < 0 {
			resumes = append(resumes, ev.JoinedAt)
			slices.SortFunc(resumes, time.Time.Compare)
			w.resumed[key] = resumes
			i = slices.IndexFunc(resumes, ev.JoinedAt.Equal)
		}
	} else {
		for i >= 0 && !ev.isSinceResume(resumes[i], known) {
			i--
		}
	}
	if i < 0 {
		return ev
	}
	at := resumes[i]
	if ev.Kind == KindQueueMemberLeft {
		// The passages before this one are over as well; a later one is not.
		if i == len(resumes)-1 {
			delete(w.resumed, key)
		} else {
			w.resumed[key] = resumes[i+1:]
		}
	}
	ev.JoinedAt, ev.IsResumed = at, true
	if !ev.LeftAt.IsZero() && ev.LeftAt.Before(at) {
		ev.LeftAt = at
	}
	return ev
}

// stayPassage is one passage of a queue stay, as a call knows it.
type stayPassage struct {
	JoinedAt time.Time
	IsOver   bool
}

// isSinceResume reports whether a queue event happened after the member's resume
// at at. An end has only whole seconds, so one in the second of the resume may be
// of the passage before it. When the call knows that passage (known), the end is of
// the resumed one when it is over already, or when the end has the joined time of
// the resume and not of that passage (whose own end was never heard). Otherwise
// only a wait that was given up can be resumed, and the end of such a wait has the
// time its own passage began, which tells. An end in an earlier second is never of
// the resumed passage.
func (ev SwitchEvent) isSinceResume(at time.Time, known []stayPassage) bool {
	left := ev.leftAt()
	if ev.Kind != KindQueueMemberLeft {
		return !ev.OccurredAt.Before(at)
	}
	if left.Unix() != at.Unix() || ev.Cause != "Cancel" || ev.JoinedAt.IsZero() {
		return left.Unix() >= at.Unix()
	}
	var before *stayPassage
	for i, p := range known {
		if p.JoinedAt.Unix() < at.Unix() && (before == nil || p.JoinedAt.After(before.JoinedAt)) {
			before = &known[i]
		}
	}
	if before != nil {
		// The end of a wait that was never heard over can only be the resumed one's,
		// when its joined time is that of the resume and not of the passage before.
		return before.IsOver || sameJoin(ev.JoinedAt, at) && !sameJoin(ev.JoinedAt, before.JoinedAt)
	}
	return sameJoin(ev.JoinedAt, at)
}

// isAfterStart reports whether a queue event without the time of a resume happened
// after the resumed stay that began at at (Call.queueStayOf). An end in the second
// the stay began is not after it: placeResumed has left it to the stay before.
func (ev SwitchEvent) isAfterStart(at time.Time) bool {
	if ev.Kind != KindQueueMemberLeft {
		return !ev.OccurredAt.Before(at)
	}
	return ev.leftAt().Unix() > at.Unix()
}

// leftAt is when a member-queue-end says the caller left.
func (ev SwitchEvent) leftAt() time.Time {
	if ev.LeftAt.IsZero() {
		return ev.OccurredAt
	}
	return ev.LeftAt
}

// join records a caller entering a queue, reporting false when that channel
// is already recorded as waiting there in the same stay — a re-announced member
// is not a second caller. A new stay replaces an earlier one's entry, whose
// bridge was missed; so does a resume, which has the earlier one's id, unless the
// caller is known to have resumed again since.
func (w *WaitingLine) join(call WaitingCall) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if existing, ok := w.waiting[call.channelID]; ok && existing.QueueID == call.QueueID && existing.stayID == call.stayID &&
		(!call.isResumed || !call.JoinedAt.After(existing.JoinedAt)) {
		return false
	}
	w.waiting[call.channelID] = call
	return true
}

// leave removes a caller at the end of a stay, which is ev after placeResumed. An
// end that names another stay is an earlier one's and the caller is still waiting
// (#1183), and so is one from before the resume their wait began with (#1235); one
// that names none, a hangup or the reconcile, ends whichever they are in.
func (w *WaitingLine) leave(channelID string, ev SwitchEvent) (WaitingCall, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	call, ok := w.waiting[channelID]
	if !ok {
		return WaitingCall{}, false
	}
	if ev.QueueStayID != "" && (ev.QueueStayID != call.stayID ||
		(call.isResumed && (!ev.IsResumed || ev.JoinedAt.Before(call.JoinedAt)))) {
		return WaitingCall{}, false
	}
	delete(w.waiting, channelID)
	return call, true
}

// InQueues lists the callers waiting in any of the given queues, longest wait
// first — which is the order the queue will serve them in, but for a resumed
// caller: their wait counts from the resume, their place from the first join.
func (w *WaitingLine) InQueues(queueIDs []uuid.UUID) []WaitingCall {
	w.mu.Lock()
	defer w.mu.Unlock()

	out := make([]WaitingCall, 0, len(w.waiting))
	for _, call := range w.waiting {
		if slices.Contains(queueIDs, call.QueueID) {
			out = append(out, call)
		}
	}
	sortByWait(out)
	return out
}

// All lists every waiting caller, for supervision.
func (w *WaitingLine) All() []WaitingCall {
	w.mu.Lock()
	defer w.mu.Unlock()

	out := make([]WaitingCall, 0, len(w.waiting))
	for _, call := range w.waiting {
		out = append(out, call)
	}
	sortByWait(out)
	return out
}

// count reports how many are waiting in one queue and when the longest-waiting
// caller joined; the zero time means nobody is waiting.
func (w *WaitingLine) count(queueID uuid.UUID) (int, time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()

	n := 0
	var longest time.Time
	for _, call := range w.waiting {
		if call.QueueID != queueID {
			continue
		}
		n++
		if longest.IsZero() || call.JoinedAt.Before(longest) {
			longest = call.JoinedAt
		}
	}
	return n, longest
}

func sortByWait(calls []WaitingCall) {
	slices.SortFunc(calls, func(a, b WaitingCall) int {
		if a.JoinedAt.Equal(b.JoinedAt) {
			return 0
		}
		if a.JoinedAt.Before(b.JoinedAt) {
			return -1
		}
		return 1
	})
}

//
// The coordinator's side: switch events in, waiting line and stream out.
//

// AttachQueues points queue membership at the queue configuration, which is
// what turns the switch's queue name into something a screen can render.
// Without it the waiting line stays empty rather than guessing.
func (c *Coordinator) AttachQueues(q QueueCatalog) { c.queues = q }

// AttachCallData points call creation at the business data a placed call was
// asked to carry. Without it an outbound call reaches the agent's screen with
// nothing on it but the number.
func (c *Coordinator) AttachCallData(d CallDataSource) { c.callData = d }

// WaitingCalls lists who is waiting in the given queues.
func (c *Coordinator) WaitingCalls(queueIDs []uuid.UUID) []WaitingCall {
	return c.withCurrentUserData(c.waiting.InQueues(queueIDs))
}

// AllWaitingCalls lists every waiting caller, for supervision.
func (c *Coordinator) AllWaitingCalls() []WaitingCall {
	return c.withCurrentUserData(c.waiting.All())
}

// withCurrentUserData puts each caller's business data as it is now on a list
// already taken from the waiting line. The entry has the data of the moment the
// caller joined, and an agent's screen may have changed it since.
//
// The call is found by the channel, because the entry's call id is not updated
// when two calls merge. A caller the registry does not know keeps what the
// entry has.
func (c *Coordinator) withCurrentUserData(calls []WaitingCall) []WaitingCall {
	for i := range calls {
		callID, known := c.registry.CallForChannel(calls[i].channelID)
		if !known {
			continue
		}
		// Not written straight into the list: Do can give up on a call that ends
		// while the visit still runs, and the list is the caller's by then.
		var current map[string]any
		if err := c.registry.Do(callID, func(inner *Call) { current = inner.UserData }); err == nil {
			calls[i].UserData = current
		}
	}
	return calls
}

// trackQueue keeps the waiting line in step with the switch and tells the
// screens that watch it.
//
// Bridging removes a caller as surely as leaving does: mod_callcenter only
// announces member-queue-end once the *bridge* ends, so a caller who is
// already talking to an agent would otherwise still be shown as waiting for
// the whole conversation. The switch's own count agrees — it counts members
// waiting or trying, never bridged ones.
func (c *Coordinator) trackQueue(ctx context.Context, ev SwitchEvent, queue QueueSummary, hasQueue bool) {
	switch ev.Kind {
	case KindQueueMemberJoined:
		// A join that comes after its stay's bridge, which a reconnect found first
		// (replayBridge), is of a caller who no longer waits. A resume after the
		// bridge is not one.
		if hasQueue && !c.isTrueOf(ev.MemberChannelID, func(call *Call) bool { return call.isJoinOfBridged(ev) }) {
			c.queueJoinedWith(ctx, ev, queue)
		}
	case KindQueueBridgeStart, KindQueueMemberLeft:
		c.queueLeft(ctx, ev.MemberChannelID, ev)
	case KindChannelHangup:
		// A caller who hangs up in the queue may never be announced as
		// leaving it — the member-queue-end we do get can arrive after the
		// call is gone, and a queue we never hear from again would keep a
		// ghost in the list forever.
		c.queueLeft(ctx, ev.ChannelID, ev)
	}
}

// queueJoined resolves the queue name itself, for the waiting-line reconcile
// which drives a join directly rather than through Handle.
func (c *Coordinator) queueJoined(ctx context.Context, ev SwitchEvent) {
	if c.queues == nil || ev.MemberChannelID == "" {
		return
	}
	queue, ok := c.queues.QueueByName(ctx, ev.Queue)
	if !ok {
		return
	}
	c.queueJoinedWith(ctx, ev, queue)
}

// queueJoinedWith records a caller joining a queue whose configuration is
// already resolved. The stay may have a bridge: one that failed after the queue
// announced it leaves the caller waiting, and ReconcileWaiting restores them.
func (c *Coordinator) queueJoinedWith(ctx context.Context, ev SwitchEvent, queue QueueSummary) {
	if ev.MemberChannelID == "" {
		return
	}

	call := WaitingCall{
		QueueID:          queue.ID,
		QueueName:        queue.Name,
		QueueDisplayName: queue.DisplayName,
		SLAThresholdSec:  queue.SLAThresholdSec,
		JoinedAt:         ev.JoinedAt,
		channelID:        ev.MemberChannelID,
		stayID:           ev.QueueStayID,
		isResumed:        ev.IsResumed,
	}
	if call.JoinedAt.IsZero() {
		call.JoinedAt = ev.OccurredAt
	}

	// The call's own facts, so a screen can render the caller without asking
	// for anything else. A caller the registry does not know is still waiting,
	// so the entry stands with the switch's own view of the number.
	call.FromNumber = ev.ANI
	if callID, known := c.registry.CallForChannel(ev.MemberChannelID); known {
		call.CallID = callID
		_ = c.registry.Do(callID, func(inner *Call) {
			call.CallType = inner.CallType
			call.Language = inner.Language
			call.UserData = inner.UserData
			if o := inner.Originator(); o != nil && o.Number != "" {
				call.FromNumber = o.Number
			}
		})
	}

	if !c.waiting.join(call) {
		return
	}
	c.publish(ctx, events.Event{
		Type:     events.TypeQueueJoined,
		CallID:   callIDOrNil(call.CallID),
		CallType: call.CallType,
		QueueID:  &call.QueueID,
		UserData: call.UserData,
		Payload: map[string]any{
			"queueName":  call.QueueName,
			"fromNumber": call.FromNumber,
			"joinedAt":   call.JoinedAt,
		},
	}, events.Scope{QueueID: &call.QueueID})
	c.publishQueueCount(ctx, call.QueueID, call.QueueName)
}

// ReconcileWaiting converges the waiting line on the switch's own view of who
// is queued.
//
// A join is announced once. Miss that announcement and nothing ever says it
// again: the caller waits, the queue holds them, and every screen shows an
// empty line until an agent happens to answer. The whole of a restart is such
// a gap — a caller who joins a queue while this process is down is
// announced to nobody — and that is not a rare case here, because the fallback
// that rescues a caller from a dying bot leg fires at exactly that moment.
//
// Converge rather than top up. The switch is the truth: a caller it holds and
// we do not is added, and one we hold and it does not is removed. Adding only
// would leave a ghost waiting forever for anyone who left during the gap,
// which is the same false report as a delete that never checked what it
// deleted.
//
// Restored entries go through queueJoined, so they publish and de-duplicate
// exactly as a live join does. That is what makes this safe on an ordinary
// reconnect, where the process never died and every entry is already held:
// the line knows the member's channel and stay, so each restore is a no-op.
func (c *Coordinator) ReconcileWaiting(ctx context.Context) {
	if c.queues == nil || c.adapter == nil {
		return
	}
	queues, err := c.queues.Queues(ctx)
	if err != nil {
		slog.WarnContext(ctx, "could not read queues to rebuild the waiting line", "error", err)
		return
	}

	held := map[string]bool{}
	read := map[uuid.UUID]bool{}
	restored := 0
	for _, queue := range queues {
		members, err := c.adapter.QueueMembers(queue.Name)
		if err != nil {
			// Leave this queue's entries alone: a queue we could not read is
			// not a queue we know to be empty.
			slog.WarnContext(ctx, "could not read a queue's members",
				"queue", queue.Name, "error", err)
			continue
		}
		read[queue.ID] = true
		for _, member := range members {
			// The listing selects by queue only, so on a shared call-centre
			// database it holds every switch's callers. Another switch's is
			// none of ours: not adopted, not joined and not held.
			if c.InstanceID != "" && member.InstanceID != c.InstanceID {
				continue
			}
			// One step against every event: a bridge being handled is on its stay
			// before its resume is looked for there (#1235). The switch is read
			// before, and the caller restored after, without the lock.
			c.handleMu.Lock()
			joined := c.waiting.placeResumed(SwitchEvent{
				Kind:            KindQueueMemberJoined,
				Queue:           member.Queue,
				MemberChannelID: member.ChannelID,
				QueueStayID:     member.QueueStayID,
				IsResumed:       member.IsResumed,
				ANI:             member.Number,
				JoinedAt:        member.JoinedAt,
				OccurredAt:      time.Now().UTC(),
			}, nil)
			if joined.IsResumed {
				c.moveBridgeToResume(joined)
			}
			c.handleMu.Unlock()
			if !member.IsWaiting() {
				continue
			}
			held[member.ChannelID] = true
			// Before the join, so the restored entry can carry the call's own
			// identity rather than only the number the switch reports.
			c.adoptQueuedCaller(ctx, member)
			before := len(c.waiting.All())
			c.queueJoined(ctx, joined)
			if len(c.waiting.All()) > before {
				restored++
			}
		}
	}

	dropped := 0
	for _, call := range c.waiting.All() {
		if held[call.channelID] || !read[call.QueueID] {
			continue
		}
		c.queueLeft(ctx, call.channelID, SwitchEvent{OccurredAt: time.Now().UTC()})
		dropped++
	}

	if restored > 0 || dropped > 0 {
		slog.InfoContext(ctx, "waiting line reconciled",
			"restored", restored, "dropped", dropped, "queues", len(read))
	}
}

// moveBridgeToResume puts right a bridge that was heard while its resume was not:
// it has the time of the first join, and went to a stay from before the resume. The
// caller holds handleMu.
func (c *Coordinator) moveBridgeToResume(resume SwitchEvent) {
	if callID, ok := c.registry.CallForChannel(resume.MemberChannelID); ok {
		_ = c.registry.Do(callID, func(call *Call) { call.moveBridgeToResume(resume) })
	}
}

// adoptQueuedCaller takes back a call this process never saw start.
//
// A caller queued across a restart is on a channel the registry has no record
// of, and the consequence is not merely a missing row: the leg mod_callcenter
// raises to offer them to an agent points back at a call that does not exist,
// so it becomes the first party of a call of its own and comes out as an
// outbound one, the agent shown dialling the person who is in fact ringing
// them — one such call per offer, and per retry. The delivery guard that
// prevents all of this needs a call to bind to, and this is what gives it one.
//
// The identity is recovered, never minted. The dialplan chose this call's id
// before any leg existed and the recording, the transcript and any CDR already
// refer to it; a fresh id would orphan all three. A channel that cannot tell us
// its id is left alone — the caller still appears in the waiting line under the
// switch's own view of their number.
//
// Nothing is replayed. The caller answered minutes ago, so their leg is added
// in the state it is actually in rather than walked forward through a history
// that would announce them as ringing now. Screens recover through the
// SYSTEM_RESET a restart already sends them, which is what that exists for.
func (c *Coordinator) adoptQueuedCaller(ctx context.Context, member QueueMember) {
	if _, known := c.registry.CallForChannel(member.ChannelID); known {
		return
	}
	callID, err := c.adapter.ChannelVariable(member.ChannelID, "aicc_call_id")
	if err != nil || callID == "" {
		slog.WarnContext(ctx, "cannot adopt a queued caller: the channel does not name its call",
			"channelId", member.ChannelID, "queue", member.Queue, "error", err)
		return
	}
	parsed, err := uuid.Parse(callID)
	if err != nil {
		slog.WarnContext(ctx, "cannot adopt a queued caller: unreadable call id",
			"channelId", member.ChannelID, "aiccCallId", callID, "error", err)
		return
	}

	// Stamped at creation and immutable ever after, so it is read rather than
	// assumed. Only a call that says otherwise is anything but inbound: a
	// number reaching a queue arrived from outside. The AI outbound leg is
	// never stamped with aicc_call_type — the dialplan forwards that to the bot
	// as an agent's own call — but its place stamp says DialAI placed it.
	hint, _ := c.adapter.ChannelVariable(member.ChannelID, "aicc_call_type")
	placedBy, _ := c.adapter.ChannelVariable(member.ChannelID, VarPlacedBy)
	callType := events.CallTypeInbound
	if hint != "" {
		callType = events.CallType(hint)
	} else if placedBy == PlacedByDialAI {
		callType = events.CallTypeOutbound
	}
	number := member.Number
	if placedBy == PlacedByDialAI {
		if to, _ := c.adapter.ChannelVariable(member.ChannelID, VarPlacedTo); to != "" {
			number = to
		}
	}
	language, _ := c.adapter.ChannelVariable(member.ChannelID, "aicc_language")

	// They answered long before this — a caller cannot be held in a queue
	// without having been — so the call begins where the switch says it did,
	// not where this process noticed it.
	startedAt := member.StartedAt
	if startedAt.IsZero() {
		startedAt = member.JoinedAt
	}

	if _, err := c.registry.CreateCall(ctx, parsed, callType, language, true, startedAt); err != nil {
		// Already there is not a failure: two queues reporting the same caller,
		// or a second reconcile, both land here.
		return
	}
	if err := c.registry.BindChannel(member.ChannelID, parsed); err != nil {
		slog.WarnContext(ctx, "adopted a call but could not bind its channel",
			"channelId", member.ChannelID, "callId", parsed, "error", err)
		return
	}

	// The bot's share, read back off the channel it was stamped on.
	//
	// This process has no memory of the conversation — it was not running for
	// it — but the switch kept the channel and the stamps are still on it
	// (botShareFrom).
	bot := botShareFrom(func(name string) string {
		value, _ := c.adapter.ChannelVariable(member.ChannelID, name)
		return value
	})

	_ = c.registry.Do(parsed, func(call *Call) {
		call.Bot.Merge(bot)
		call.EarlierBot = bot
		party := call.AddParty(member.ChannelID, number, startedAt)
		// The answer is a billing fact and it is all this restores — a caller
		// waiting in a queue is talking to nobody, so the party stays where
		// AddParty put it and reaches TALKING the way every other party does,
		// through the FSM, when the switch bridges them to an agent.
		party.AnsweredAt = startedAt
	})
	slog.InfoContext(ctx, "adopted a caller queued across a restart",
		"callId", parsed, "channelId", member.ChannelID, "queue", member.Queue)
}

func (c *Coordinator) queueLeft(ctx context.Context, channelID string, ev SwitchEvent) {
	if channelID == "" {
		return
	}
	call, ok := c.waiting.leave(channelID, ev)
	if !ok {
		return
	}

	payload := map[string]any{
		"queueName":  call.QueueName,
		"fromNumber": call.FromNumber,
		"waitSec":    int(ev.OccurredAt.Sub(call.JoinedAt).Seconds()),
	}
	// The queue's own words for why, when it gave them: bridged, abandoned or
	// timed out are the queue's vocabulary, not ours to invent.
	if ev.Cause != "" {
		payload["cause"] = ev.Cause
	}
	if ev.CancelReason != "" {
		payload["cancelReason"] = ev.CancelReason
	}

	c.publish(ctx, events.Event{
		Type:     events.TypeQueueLeft,
		CallID:   callIDOrNil(call.CallID),
		CallType: call.CallType,
		QueueID:  &call.QueueID,
		Payload:  payload,
	}, events.Scope{QueueID: &call.QueueID})
	c.publishQueueCount(ctx, call.QueueID, call.QueueName)
}

// publishQueueCount announces the depth of one queue after it moved.
func (c *Coordinator) publishQueueCount(ctx context.Context, queueID uuid.UUID, queueName string) {
	waiting, longest := c.waiting.count(queueID)
	payload := map[string]any{"queueName": queueName, "waiting": waiting}
	if !longest.IsZero() {
		payload["longestWaitAt"] = longest
	}
	c.publish(ctx, events.Event{
		Type:    events.TypeQueueCount,
		QueueID: &queueID,
		Payload: payload,
	}, events.Scope{QueueID: &queueID})
}

// callIDOrNil keeps an unknown call out of the envelope rather than putting
// the nil UUID on it, which would read as a call that exists.
func callIDOrNil(id uuid.UUID) *uuid.UUID {
	if id == uuid.Nil {
		return nil
	}
	return &id
}
