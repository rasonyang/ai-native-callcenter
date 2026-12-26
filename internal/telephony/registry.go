// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/obs"
)

// mailboxSize bounds one call's pending work. A call that falls this far
// behind is pathological; the bound keeps one bad call from consuming memory.
const mailboxSize = 256

// Errors returned by the registry.
var (
	ErrCallNotFound = errors.New("call not found")
	ErrCallBusy     = errors.New("call actor mailbox full")
)

// Publisher receives domain events. events.Hub satisfies it.
type Publisher interface {
	Publish(ctx context.Context, ev events.Event, scope events.Scope) events.Event
}

// Registry owns every live call.
//
// Each call is served by one actor goroutine that is the sole mutator of its
// state, so no call state is ever guarded by a lock. The registry itself only
// maps identifiers to actors; reads of call state go through the actor's
// mailbox, which is why snapshots can never be torn.
type Registry struct {
	pub Publisher

	// OnCallFinished fires once per call, from the call's own goroutine, with
	// the final snapshot. Set it before the first call arrives; it must not
	// block.
	OnCallFinished func(Snapshot)

	// OnCallRetired fires exactly once per call actor, from the actor's own
	// goroutine as it exits, whatever ended it.
	//
	// It is not OnCallFinished. That one fires when the last party releases,
	// which is the *expected* ending and not the only one: a call absorbed
	// into another is retired mid-life and never finishes, a shutdown stops
	// every actor where it stands, and a hangup this application never
	// received leaves the call to end some other way. Anything holding a
	// switch-side resource on a call's behalf has to be released on the path
	// that always runs, not the one that usually does.
	OnCallRetired func(callID uuid.UUID)

	// OnRecordingStarted fires when the switch announces RECORD_START for a
	// call, from the call's own goroutine. Set it before the first call
	// arrives; it must not block.
	OnRecordingStarted func(callID uuid.UUID)

	// MaxCallSpan is the longest the switch lets a call stay up once the part
	// a bot serves is over: the larger of the two maximums it is given (#637).
	// Set it before the first call arrives.
	MaxCallSpan time.Duration

	// hasNoRecordingStorage is set by AttachCDR, before the first call: there is
	// nowhere to store a recording, so no CDR waits for one.
	hasNoRecordingStorage bool

	mu        sync.RWMutex
	byCall    map[uuid.UUID]*actor
	byChannel map[string]*actor
	// boundAt is when this process first learned of each channel, which is
	// what lets a reconcile tell a channel that vanished during an outage from
	// one that appeared after its snapshot was taken.
	boundAt map[string]time.Time
	// cdrEvents is the CALL_CDR of each finished call whose last row is still
	// being written (sendCDREvent). AttachCDR makes it, before the first call;
	// nil says nobody writes rows, and the event waits for nothing.
	cdrEvents map[uuid.UUID]func()
	// botSessions is the bot sessions running on each call (BotSessionRuns).
	botSessions map[uuid.UUID]*botSessions

	wg sync.WaitGroup
}

// NewRegistry builds a Registry publishing to pub.
func NewRegistry(pub Publisher) *Registry {
	return &Registry{
		pub:       pub,
		byCall:    make(map[uuid.UUID]*actor),
		byChannel: make(map[string]*actor),

		botSessions: make(map[uuid.UUID]*botSessions),
	}
}

// botSessions counts the bot sessions running on one call; over is closed when
// the last of them ends.
type botSessions struct {
	running int
	over    chan struct{}
}

// BotSessionRuns says that a bot session runs on a call, until the returned
// func is called: once, when the session has written its row or is not going to.
// The call's CALL_CDR waits for it (CDRAssembler.CallFinished). It is kept apart
// from the call's actor, which can be gone before the session is. A call can
// have two for a moment: a caller sent back to the bot while the first is still
// writing.
func (r *Registry) BotSessionRuns(callID uuid.UUID) (ended func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.botSessions[callID]
	if s == nil {
		s = &botSessions{over: make(chan struct{})}
		r.botSessions[callID] = s
	}
	s.running++
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if s.running--; s.running == 0 {
			delete(r.botSessions, callID)
			close(s.over)
		}
	}
}

// botSessionsOver is closed once no bot session runs on the call; nil when none
// does.
func (r *Registry) botSessionsOver(callID uuid.UUID) <-chan struct{} {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if s := r.botSessions[callID]; s != nil {
		return s.over
	}
	return nil
}

// sendCDREvent sends the CALL_CDR of a finished call, whose last row has been
// written or is not going to be.
func (r *Registry) sendCDREvent(callID uuid.UUID) {
	r.mu.Lock()
	send := r.cdrEvents[callID]
	delete(r.cdrEvents, callID)
	r.mu.Unlock()
	if send != nil {
		send()
	}
}

// command is a unit of work for a call actor.
type command struct {
	run  func(*actor)
	done chan struct{}
}

// actor serializes all access to one call.
type actor struct {
	registry *Registry
	call     *Call
	mailbox  chan command
	quit     chan struct{}
	once     sync.Once
	// isRecordingStarted is Call.IsRecordingStarted, readable off the actor
	// for as long as somebody holds the reader (RecordingFactsOf).
	isRecordingStarted atomic.Bool
	// isEnded says the call finished: its last party released. Set before
	// OnCallFinished, so whoever that handler is too early for reads it.
	isEnded atomic.Bool
}

// CreateCall registers a new call and starts its actor. The caller mints the
// call id so an origination request can be retried without redialling.
//
// isMinted records the identity's provenance: minted means the dialplan chose
// this id before any leg existed, and a merge keeps it.
func (r *Registry) CreateCall(ctx context.Context, callID uuid.UUID, callType events.CallType,
	language string, isMinted bool, at time.Time) (*Call, error) {
	r.mu.Lock()
	if _, exists := r.byCall[callID]; exists {
		r.mu.Unlock()
		return nil, errors.New("call already exists")
	}

	// The switch's clock, not ours. answeredAt and endedAt already come from
	// the event that reported them, and a startedAt read from time.Now() put
	// the one timestamp the others are measured against on a different clock —
	// so a call could answer before it started (measured: sixty-four rows,
	// tens of milliseconds on inbound, where the switch answers the caller
	// before its event reaches this process), and every total_sec in the
	// ledger carried that skew.
	call := NewCall(callID, callType, at)
	call.Language = language
	call.IsMintedID = isMinted
	a := &actor{
		registry: r,
		call:     call,
		mailbox:  make(chan command, mailboxSize),
		quit:     make(chan struct{}),
	}
	r.byCall[callID] = a
	r.mu.Unlock()
	obs.CallStarted(obs.CallKindSwitch)

	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		a.loop()
	}()
	return call, nil
}

// BindChannel associates a FreeSWITCH channel with a call, so later events on
// that channel reach the right actor. Binding happens before the channel is
// created wherever we originate it, so no event can arrive unrouted.
func (r *Registry) BindChannel(channelID string, callID uuid.UUID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.byCall[callID]
	if !ok {
		return ErrCallNotFound
	}
	r.byChannel[channelID] = a
	if r.boundAt == nil {
		r.boundAt = map[string]time.Time{}
	}
	if _, seen := r.boundAt[channelID]; !seen {
		r.boundAt[channelID] = time.Now()
	}
	return nil
}

// BoundChannels returns every channel the registry holds and when it first
// learned of each.
func (r *Registry) BoundChannels() map[string]time.Time {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[string]time.Time, len(r.byChannel))
	for id := range r.byChannel {
		out[id] = r.boundAt[id]
	}
	return out
}

// Dispatch routes a normalized switch event to the owning call actor. Events
// for unknown channels are reported so the caller can decide whether to adopt
// them (an inbound call we have not seen yet) or ignore them.
func (r *Registry) Dispatch(ev SwitchEvent) bool {
	if ev.ChannelID == "" {
		return false
	}
	r.mu.RLock()
	a, ok := r.byChannel[ev.ChannelID]
	r.mu.RUnlock()
	if !ok {
		return false
	}
	return a.post(func(a *actor) { a.applySwitchEvent(ev) })
}

// Snapshot returns a consistent view of one call, read through its mailbox.
func (r *Registry) Snapshot(callID uuid.UUID) (Snapshot, error) {
	r.mu.RLock()
	a, ok := r.byCall[callID]
	r.mu.RUnlock()
	if !ok {
		return Snapshot{}, ErrCallNotFound
	}

	var snap Snapshot
	if !a.postSync(func(a *actor) { snap = a.call.Snapshot() }) {
		return Snapshot{}, ErrCallNotFound
	}
	return snap, nil
}

// Involved is everybody a live call has touched (Call.Involved); nobody for a
// call this registry does not hold.
func (r *Registry) Involved(callID uuid.UUID) (in events.Involved) {
	_ = r.Do(callID, func(call *Call) { in = call.Involved() })
	return in
}

// CallTimeline is when a call began, when its carrier-facing leg was answered
// and when that leg first rang, read through the call's mailbox. The
// carrier-facing leg is the one the ledger bills from (billedLeg): the
// originator, on every call a bot can write a row for. A zero answeredAt means
// that leg is not answered; a zero ringStartedAt that it has not sent a 180 or
// 183 (yet). It reports false for a call this registry does not hold.
func (r *Registry) CallTimeline(callID uuid.UUID) (createdAt, answeredAt, ringStartedAt time.Time, ok bool) {
	snap, err := r.Snapshot(callID)
	if err != nil {
		return time.Time{}, time.Time{}, time.Time{}, false
	}
	originator, _ := split(snap)
	if originator != nil && originator.AnsweredAt != nil {
		answeredAt = *originator.AnsweredAt
	}
	if originator != nil && originator.RingStartedAt != nil {
		ringStartedAt = *originator.RingStartedAt
	}
	return snap.CreatedAt, answeredAt, ringStartedAt, true
}

// RecordingFactsOf returns readers of what a call's recording state is derived
// from: whether a recording of it is to be waited for, which is that the switch
// has announced RECORD_START and there is storage for one, and how long it
// may still be up. They hold the call's own record, so they go on answering
// after the registry has let go of the call, which is what a writer that runs
// as the call ends needs: a lookup at that moment can find nothing. A call the
// registry does not hold yet is looked up again each time a reader is asked.
// The readers are for one goroutine.
//
// endsBy is zero for a call that has finished, and otherwise the latest it can
// end counted from now. A call that cannot be told to have finished is one that
// may still be up.
func (r *Registry) RecordingFactsOf(callID uuid.UUID) (isStarted func() bool,
	endsBy func(now time.Time) time.Time) {

	lookup := func() *actor {
		r.mu.RLock()
		defer r.mu.RUnlock()
		return r.byCall[callID]
	}
	held := lookup()
	call := func() *actor {
		if held == nil {
			held = lookup()
		}
		return held
	}
	isStarted = func() bool {
		a := call()
		return a != nil && !r.hasNoRecordingStorage && a.isRecordingStarted.Load()
	}
	endsBy = func(now time.Time) time.Time {
		if a := call(); a != nil && a.isEnded.Load() {
			return time.Time{}
		}
		return now.Add(r.MaxCallSpan)
	}
	return isStarted, endsBy
}

// recordingStarted notes on the call that the switch records it. The caller is
// the call's own goroutine.
func (a *actor) recordingStarted() {
	a.call.IsRecordingStarted = true
	a.isRecordingStarted.Store(true)
	if started := a.registry.OnRecordingStarted; started != nil {
		started(a.call.CallID)
	}
}

// SnapshotAll returns every live call.
func (r *Registry) SnapshotAll() []Snapshot {
	r.mu.RLock()
	actors := make([]*actor, 0, len(r.byCall))
	for _, a := range r.byCall {
		actors = append(actors, a)
	}
	r.mu.RUnlock()

	out := make([]Snapshot, 0, len(actors))
	for _, a := range actors {
		var snap Snapshot
		if a.postSync(func(a *actor) { snap = a.call.Snapshot() }) {
			out = append(out, snap)
		}
	}
	return out
}

// Do runs fn against a call inside its actor, the only safe way to mutate it
// from outside.
func (r *Registry) Do(callID uuid.UUID, fn func(*Call)) error {
	return r.do(callID, func(a *actor) { fn(a.call) })
}

// do is Do for the callers that need to announce what they changed as well as
// change it. Publishing is the actor's, not the call's — it is where the
// audience of an event is decided — so a mutation that has to be announced
// runs here and mutates through a.call.
func (r *Registry) do(callID uuid.UUID, fn func(*actor)) error {
	r.mu.RLock()
	a, ok := r.byCall[callID]
	r.mu.RUnlock()
	if !ok {
		return ErrCallNotFound
	}
	if !a.postSync(fn) {
		return ErrCallNotFound
	}
	return nil
}

// MergeUserData applies a patch to a call's business data and announces what
// moved, in one visit to the actor.
//
// The two are one operation on purpose. A merge that is not announced leaves
// every screen on the call holding data the call no longer has, and the only
// way to be sure that never happens is for a caller to have no way of doing
// the first without the second.
func (r *Registry) MergeUserData(callID uuid.UUID, patch map[string]any) (UserDataChange, error) {
	var change UserDataChange
	err := r.do(callID, func(a *actor) { change = a.mergeUserData(patch) })
	return change, err
}

// Owns reports whether a channel is already bound to a call.
func (r *Registry) Owns(channelID string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.byChannel[channelID]
	return ok
}

// CallForChannel returns the call a channel belongs to.
func (r *Registry) CallForChannel(channelID string) (uuid.UUID, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	a, ok := r.byChannel[channelID]
	if !ok {
		return uuid.Nil, false
	}
	return a.call.CallID, true
}

// Retire stops a call's actor without waiting for its legs to end, used when
// two calls turn out to be one conversation and the duplicate is absorbed.
func (r *Registry) Retire(callID uuid.UUID) {
	r.mu.RLock()
	a, ok := r.byCall[callID]
	r.mu.RUnlock()
	if ok {
		a.stop()
	}
}

// Count reports how many calls are live.
func (r *Registry) Count() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.byCall)
}

// IsLive reports whether the registry still holds the call. It is a map
// lookup and never waits on the call's mailbox.
func (r *Registry) IsLive(callID uuid.UUID) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.byCall[callID]
	return ok
}

// Shutdown stops every actor and waits for them.
func (r *Registry) Shutdown() {
	r.mu.Lock()
	actors := make([]*actor, 0, len(r.byCall))
	for _, a := range r.byCall {
		actors = append(actors, a)
	}
	r.mu.Unlock()

	// What we are taking with us, before we take it.
	//
	// The calls themselves are the switch's and survive: a caller in a queue
	// is held by the queue and is adopted back on the next connect, and a
	// caller bridged to an agent goes on talking to them. What ends here is
	// this process's account of them — parties, timings, the bot's share —
	// and no ledger row is written for a call that has not ended, because it
	// has not ended. Said out loud because the alternative is a restart that
	// takes an unknown number of live calls out of view without a word, and a
	// log that cannot be reconciled afterwards.
	if len(actors) > 0 {
		ids := make([]string, 0, len(actors))
		for _, a := range actors {
			ids = append(ids, a.call.CallID.String())
		}
		slog.Warn("shutting down with calls in flight",
			"calls", len(actors), "callIds", ids)
	}

	for _, a := range actors {
		a.stop()
	}
	r.wg.Wait()
}

// remove unregisters a finished call. This is the one exit every call actor
// takes, so it is where per-call resources outside this package are released.
func (r *Registry) remove(a *actor) {
	obs.CallEnded(obs.CallKindSwitch)

	r.mu.Lock()
	delete(r.byCall, a.call.CallID)
	for channelID, owner := range r.byChannel {
		if owner == a {
			delete(r.byChannel, channelID)
			delete(r.boundAt, channelID)
		}
	}
	retired := r.OnCallRetired
	r.mu.Unlock()

	// Outside the lock: the handler reaches the switch, and holding the
	// registry across an ESL round trip would stall every other call.
	if retired != nil {
		retired(a.call.CallID)
	}
}

// post enqueues work without blocking the caller.
func (a *actor) post(run func(*actor)) bool {
	select {
	case <-a.quit:
		return false
	default:
	}
	select {
	case a.mailbox <- command{run: run}:
		return true
	default:
		slog.Error("call actor mailbox full, dropping work", "callId", a.call.CallID)
		return false
	}
}

// postSync enqueues work and waits for it, which is how state is read.
func (a *actor) postSync(run func(*actor)) bool {
	done := make(chan struct{})
	select {
	case <-a.quit:
		return false
	case a.mailbox <- command{run: run, done: done}:
	}
	select {
	case <-done:
		return true
	case <-a.quit:
		return false
	}
}

func (a *actor) stop() { a.once.Do(func() { close(a.quit) }) }

func (a *actor) loop() {
	defer a.registry.remove(a)
	for {
		select {
		case <-a.quit:
			return
		case cmd := <-a.mailbox:
			cmd.run(a)
			if cmd.done != nil {
				close(cmd.done)
			}
		}
	}
}

// applySwitchEvent moves the call in response to one switch event. It runs
// inside the actor, so it may touch call state freely.
func (a *actor) applySwitchEvent(ev SwitchEvent) {
	// A transfer on its way is settled by the leg moving or ending, whichever
	// party the event is about (transfer.go).
	a.call.settleTransfers(ev)
	if isAILeg(ev) {
		a.call.IsAI = true
	}
	party := a.call.PartyByChannel(ev.ChannelID)
	if party == nil {
		return
	}

	switch ev.Kind {
	case KindChannelAnswer:
		// A leg answering is a billing fact, not a conversation. An
		// auto-answer phone picks up in front of nobody, a leg whose codec
		// cannot meet the caller's returns a clean 200 with no media at all,
		// and a caller the switch answers to play music is talking to a queue.
		// The ledger has always kept the two apart — bill_sec asks when this
		// leg answered, talk_sec asks when it was bridged — and the party's
		// own state now says the same thing.
		//
		// So record the answer and announce nothing: PARTY_ESTABLISHED waits
		// for the bridge. Only a bridge made on this leg's early media, which
		// waited for this answer, becomes a conversation here: the switch
		// does not announce it again (#1055).
		//
		// Owner's rule (2026-08-24), from reading a live stream of a
		// click-to-dial nobody picked up: the agent's own leg auto-answers a
		// second after the click, and the cockpit was told TALKING while the
		// colleague's phone rang for thirty seconds.
		if party.AnsweredAt.IsZero() {
			party.AnsweredAt = ev.OccurredAt
		}
		if party.RingStartedAt.IsZero() {
			party.RingStartedAt = ev.RingStartedAt
		}
		for _, p := range a.call.Parties {
			if p.AnswerBridge(party.ChannelID, party.AnsweredAt) {
				a.establish(p, ev)
			}
		}
	case KindChannelHold:
		a.transition(party, TriggerHold, ev, events.TypePartyHeld)
	case KindChannelUnhold:
		a.transition(party, TriggerRetrieve, ev, events.TypePartyRetrieved)
	case KindChannelHangup:
		// The first ending stands (#1017): a later one, inferred or heard,
		// writes nothing on the leg, and transition rejects it.
		if party.IsActive() {
			party.ReleaseCause = ev.HangupCause
			// Whatever the leg was still bridged to, it is not any more, and
			// neither is that leg to it: the end of the bridge may be lost.
			party.CloseBridge(ev.OccurredAt)
			for _, p := range a.call.Parties {
				if n := len(p.Bridges); n > 0 && p.Bridges[n-1].OtherChannelID == party.ChannelID {
					p.CloseBridge(ev.OccurredAt)
				}
			}
			party.BilledSec = ev.BilledSec
			party.SIPStatus = ev.SIPStatus
			party.EndedBy = ev.EndedBy
			if party.RingStartedAt.IsZero() {
				party.RingStartedAt = ev.RingStartedAt
			}
		}
		// The AI leg's share arrives as channel variables on hangup, and the
		// legs carry different parts of it: each fills in what is still
		// missing rather than claiming the whole share for whichever hung up
		// first. It is the call's and not the leg's, so a later ending still
		// brings it: only the real hangup of a leg closed as vanished has it.
		a.call.Bot.Merge(ev.Bot)
		a.transition(party, TriggerRelease, ev, events.TypePartyReleased)
		if a.call.Finish(ev.OccurredAt) {
			// The snapshot is taken inside the actor, so it is the final,
			// consistent view. One snapshot for both: the event reads its
			// answeredAt off the same view the CDR is assembled from.
			snap := a.call.Snapshot()
			a.announceCDR(callCDRPayload(snap, a.call.EndedAt))
			a.isEnded.Store(true)
			if a.registry.OnCallFinished != nil {
				// The handler must not block this goroutine.
				a.registry.OnCallFinished(snap)
			}
			a.stop()
		}
	case KindChannelBridge:
		// A bridge tells us who is talking to whom; it is not a state change.
		// It is, though, what says a conversation actually started — answering
		// alone does not, since a phone can answer with nobody in front of it
		// and a leg whose codec cannot meet the caller's answers with no media
		// at all.
		//
		// A bridge on early media does not either: both legs keep the state
		// they had, and the stretch waits for the far end's answer, which is
		// then the start (KindChannelAnswer above).
		awaited := ""
		if ev.IsEarlyMedia {
			awaited = ev.OtherChannelID
		}
		if other := a.call.PartyByChannel(ev.OtherChannelID); other != nil {
			party.OtherNumber = other.Number
			other.OtherNumber = party.Number
			other.OpenBridge(party.ChannelID, awaited, ev.OccurredAt)
			if !ev.IsEarlyMedia {
				a.establish(other, ev)
			}
		}
		party.OpenBridge(ev.OtherChannelID, awaited, ev.OccurredAt)
		if !ev.IsEarlyMedia {
			a.establish(party, ev)
		}

	case KindChannelUnbridge:
		// A leg on hold has not left the conversation — the caller hears music
		// instead of a person, and the agent is still on the call. Owner's
		// ruling (2026-08-21): hold counts as talk. Saying so here rather than
		// relying on the switch not to unbridge on hold, which is not
		// established either way.
		if party.State != PartyHeld {
			party.CloseBridge(ev.OccurredAt)
		}
		if other := a.call.PartyByChannel(ev.OtherChannelID); other != nil && other.State != PartyHeld {
			other.CloseBridge(ev.OccurredAt)
		}

	// The queue's own view of the caller, recorded for the CDR's timings.
	//
	// One stay per join (#283). A single record per call let a second queue
	// overwrite the first one's name and join time and keep its bridge and
	// cause, so a caller answered in one queue and transferred to another
	// left a CDR with one queue and a wait measured from the second join to
	// the first bridge — negative.
	//
	// Which stay an event is about is decided in Call.JoinQueue and
	// Call.QueueStay: member-queue-start carries no joined time and every
	// later event carries it in whole seconds, so stays are matched at the
	// switch's own granularity, never by an exact timestamp.
	case KindQueueMemberJoined:
		a.call.JoinQueue(ev.Queue, ev.JoinedAt, ev.OccurredAt)
	case KindQueueBridgeStart:
		a.call.QueueStay(ev.Queue, ev.JoinedAt).BridgedAt = ev.OccurredAt
	case KindQueueMemberLeft:
		stay := a.call.QueueStay(ev.Queue, ev.JoinedAt)
		stay.Cause = ev.Cause
		stay.CancelReason = ev.CancelReason
		if !ev.LeftAt.IsZero() {
			stay.LeftAt = ev.LeftAt
		} else {
			stay.LeftAt = ev.OccurredAt
		}
	case KindDTMF:
		a.publish(events.TypePartyDTMF, party, map[string]any{
			"digit":      ev.Digit,
			"durationMs": ev.DurationMs,
		})

	// Whether this conversation is being recorded is a fact about the call and
	// not about a leg of it, so it goes to everyone on the call — which is
	// what publishing with no party does.
	//
	// The switch names the file it is writing and that name is not sent on.
	// It is a path on the switch's own disk, meaningful to nobody holding a
	// browser, and the recording is fetched through the recordings API by call
	// id when there is one to fetch. What a screen needs from this event is
	// that it happened, and when — both of which the envelope already carries.
	case KindRecordStart:
		a.recordingStarted()
		a.publish(events.TypeCallRecordingStarted, nil, nil)

	case KindRecordStop:
		a.publish(events.TypeCallRecordingStopped, nil, nil)
	}
}

// announceCDR sends CALL_CDR, once the call's last row can be read when an
// assembler writes it (sendCDREvent). The event is put together here all the
// same: what it says and who gets it are the call's as it ended, and by the time
// it is sent the actor is gone. The user data is a copy, because the call's own
// map can still be written to.
func (a *actor) announceCDR(payload map[string]any) {
	ev, scope := a.compose(events.TypeCallCDR, nil, payload)
	ev.UserData = maps.Clone(ev.UserData)
	r := a.registry
	send := func() { r.send(ev, scope) }
	if r.cdrEvents == nil {
		send()
		return
	}
	r.mu.Lock()
	r.cdrEvents[a.call.CallID] = send
	r.mu.Unlock()
}

// callCDRPayload is what CALL_CDR carries: endedAt, and answeredAt when the
// CDR has one. answeredAt is the CDR's own (cdrAnsweredAt), never the earliest
// answer of any leg: on a call an agent placed that is their phone's
// auto-answer, which the CDR does not count. With none the key is left out,
// as every absent field is, never sent as the zero time.
func callCDRPayload(snap Snapshot, endedAt time.Time) map[string]any {
	payload := map[string]any{"endedAt": endedAt}
	if answeredAt, ok := cdrAnsweredAt(snap); ok {
		payload["answeredAt"] = answeredAt
	}
	return payload
}

// transition applies a party trigger and publishes the matching event.
// establish moves a leg into the conversation, which is what a bridge to an
// answered far end means and what answering alone does not.
//
// Only a leg still waiting to be connected has anywhere to go. A leg already
// TALKING is being re-bridged — a transfer, a re-invite — and has nothing new
// to announce; a HELD leg comes back through RETRIEVE, not through here, and
// hold deliberately leaves the bridge open so that a caller on music still
// counts as being on the call.
func (a *actor) establish(p *Party, ev SwitchEvent) {
	if p.State != PartyDialing && p.State != PartyRinging {
		return
	}
	a.transition(p, TriggerAnswer, ev, events.TypePartyEstablished)
}

func (a *actor) transition(p *Party, trigger PartyTrigger, ev SwitchEvent, eventType events.Type) {
	if err := p.apply(trigger, ev.OccurredAt); err != nil {
		// An out-of-order or duplicate switch event is a fact about the
		// world, not a crash: log it and keep the machine consistent.
		slog.Warn("rejected party transition",
			"callId", a.call.CallID, "partyId", p.PartyID,
			"state", p.State, "trigger", trigger, "error", err)
		return
	}
	payload := map[string]any{"role": string(p.Role), "state": string(p.State)}
	if trigger == TriggerRelease {
		payload["cause"] = p.ReleaseCause
	}
	a.publish(eventType, p, payload)
}

// publish emits a domain event carrying enough context for a screen pop.
// patchUserData is mergeUserData for a caller who can be answered.
//
// All of the patch lands or none of it does. A request has somebody waiting on
// the reply, and half-applied business data is the state this product refuses
// everywhere else: a screen showing part of a customer's details, and a caller
// who was told it worked. So the plan is read first, and a patch that would
// not fit whole leaves the call exactly as it was — nothing written, nothing
// announced — naming the keys that were the problem.
//
// The plan is then computed a second time inside the merge. Thirty-two keys
// twice is not worth a way of applying a plan that could be stale by the time
// it is applied.
func (a *actor) patchUserData(patch map[string]any) (UserDataChange, error) {
	if plan := a.call.planUserDataMerge(patch); len(plan.Dropped) > 0 {
		return plan, ErrUserDataWouldNotFit
	}
	return a.mergeUserData(patch), nil
}

// mergeUserData applies the patch and tells the call about it.
//
// Silent when nothing moved. A merge that sets a key to the value it already
// holds is not news, and the case that makes this matter is the ordinary one:
// two calls becoming one merges the absorbed half's business data into the
// kept half, and on a consultation transfer that is very often the identical
// data. Announced anyway, every consultation would report a change nobody
// made, on the event a screen uses to decide something is worth showing.
//
// Call-scoped — published with no party — because business data belongs to the
// conversation rather than to a leg of it. On a call nobody has answered yet
// that reaches supervisors and administrators only, which is the whole
// audience there is at that moment.
func (a *actor) mergeUserData(patch map[string]any) UserDataChange {
	change := a.call.MergeUserData(patch)
	if change.IsEmpty() {
		return change
	}
	// Both lists always, as arrays. The contract requires them and a client
	// iterating one should not have to check first — a nil slice marshals to
	// null, and a patch that only added keys was sending "deletedKeys": null
	// to a subscriber the contract had promised an array (found by running
	// VC-S15-01 against a live call, 2026-08-25). The HTTP answer had the same
	// guard from the start; the event did not.
	a.publish(events.TypeCallUserData, nil, map[string]any{
		"changedKeys": orEmpty(change.Changed),
		"deletedKeys": orEmpty(change.Deleted),
	})
	return change
}

// orEmpty renders a list the contract requires as [] rather than null.
func orEmpty(keys []string) []string {
	if keys == nil {
		return []string{}
	}
	return keys
}

func (a *actor) publish(t events.Type, p *Party, payload map[string]any) {
	a.registry.send(a.compose(t, p, payload))
}

func (r *Registry) send(ev events.Event, scope events.Scope) {
	if r.pub != nil {
		r.pub.Publish(context.Background(), ev, scope)
	}
}

// compose puts an event together from the call as it is now, with who is to
// receive it.
func (a *actor) compose(t events.Type, p *Party, payload map[string]any) (events.Event, events.Scope) {
	callID := a.call.CallID
	current := a.call.CurrentQueue()
	queueID := current.QueueID
	ev := events.Event{
		Type:     t,
		CallID:   &callID,
		CallType: a.call.CallType,
		QueueID:  queueID,
		Payload:  payload,
		UserData: a.call.UserData,
	}
	// A leg event goes to the agent whose leg it is. An agent works one leg,
	// and the states it moves through — ringing, established, released — are
	// the ones their own screen is about; a colleague's leg on the same call
	// is not their business. Two agents talking to each other therefore each
	// see three events about themselves rather than six about both.
	//
	// A party with no agent is addressed to no agent. That is not a gap to
	// widen: a customer hanging up ends the agent's leg too, so the agent is
	// told by their own PARTY_RELEASED — the one their screen is about. If an
	// agent's bar ever stays up after a customer leaves, the missing event is
	// the agent's own, and broadcasting somebody else's leg would hide that
	// rather than fix it (owner directive 2026-08-22, replacing a scope that
	// had been widened after the 2026-08-18 incident).
	//
	// A caller who abandons a queue before reaching anybody therefore reaches
	// no agent's stream at all, which is correct: there is nobody whose screen
	// it is about. It is in the CDR, and supervisors see everything.
	//
	// Call-scoped events (p == nil) keep the whole conversation: they are about
	// the call, not about a leg of it. Only they may also reach a queue's
	// audience, and only while the caller is still waiting in the current stay
	// — joined, neither bridged nor left. Once the queue has handed the caller
	// to an agent or the caller has left, those events reach the agents on the
	// call and supervision and no longer the queue's staff. A leg event
	// addressed to a queue would reach every agent staffing it, which is
	// exactly the widening the rule above forbids.
	// Involved is not an address: it lets a supervisor of anybody the call has
	// touched follow every leg of it, and admits no agent.
	scope := events.Scope{AgentIDs: a.call.AgentIDs(), Involved: a.call.Involved()}
	if p != nil {
		partyID := p.PartyID
		ev.PartyID = &partyID
		ev.AgentID = p.AgentID
		scope.AgentIDs = nil
		if p.AgentID != nil {
			scope.AgentIDs = []uuid.UUID{*p.AgentID}
		}
	} else if queueID != nil && !current.JoinedAt.IsZero() &&
		current.BridgedAt.IsZero() && current.LeftAt.IsZero() {
		scope.QueueID = queueID
	}
	return ev, scope
}
