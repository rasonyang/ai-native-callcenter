// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/esl"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/obs"
)

// CallDataSource answers what business data a call was placed with, by the id
// the request minted for it. Nothing else knows: it deliberately never touches
// the switch.
type CallDataSource interface {
	CallData(callID uuid.UUID) map[string]any
}

type AgentLookup interface {
	AgentAtExtension(ctx context.Context, extensionNumber string) (uuid.UUID, bool)
	AgentByCallcenterName(ctx context.Context, name string) (uuid.UUID, bool)
	// BenchForNoAnswer takes an agent out of routing after the switch benched
	// them for letting delivered calls ring out. Fire and forget: the switch
	// has already stopped offering to them, and what it means for their
	// presence is ours to decide, not something to report back.
	BenchForNoAnswer(ctx context.Context, agentID uuid.UUID)
	// SetOnCall records that one of an agent's legs began or ended, and the
	// call it was on: the roster names the call so a supervisor can monitor it.
	// An agent may have several legs at once, and the channel tells them apart:
	// a leg's call can change under it, its channel cannot.
	SetOnCall(ctx context.Context, agentID uuid.UUID, onCall bool, callID uuid.UUID, channelID string)
	// BeginAfterCallWork starts an agent's wrap-up for a call their leg of
	// which has ended. Fire and forget: a call is over whether or not presence
	// could be recorded, so this reports nothing back to the switch path.
	// Which legs owe it is decided by the caller (owesAfterCallWork). partyID
	// is the party of the leg that ended: the transcript tap stamped it on
	// every line of that leg, whoever spoke.
	BeginAfterCallWork(ctx context.Context, agentID, callID, partyID uuid.UUID)
}

// Errors returned by call operations.
var (
	ErrNotCallParty = errors.New("not a party to this call")
	// ErrUserDataWouldNotFit says a patch was refused whole rather than partly
	// applied: the call has no room left for the keys it wanted to add.
	ErrUserDataWouldNotFit = errors.New("the call has no room for this business data")
	ErrNoAgentLeg          = errors.New("no agent leg on this call")
	ErrInvalidDTMF         = errors.New("not a DTMF sequence")
	// ErrInvalidDestination means a transfer named something that is not an
	// extension or a number. The destination becomes the dialplan's
	// destination number, which the switch matches and expands, so it is
	// digits with an optional leading "+" and nothing else.
	ErrInvalidDestination = errors.New("not an extension or a dialable number")
	// ErrNotForCallType reports an operation this kind of call does not offer.
	// One extension calling another is two people on a line, not a call being
	// handled: there is no third party to pass it to and no queue to put it
	// back into, so transferring, holding and retrieving it mean nothing
	// (owner's ruling, 2026-08-20).
	ErrNotForCallType = errors.New("not available on this kind of call")
	// ErrNoExtensionLeg means the call has no leg at a phone of ours to hang
	// up. Its own answer rather than ErrNotCallParty: "you are not on this
	// call" is the truth an agent needs, and it is simply wrong told to a
	// supervisor, who was never going to be.
	ErrNoExtensionLeg = errors.New("the call has no leg at an extension")
	// ErrLegNotAnswered refuses a mute of a phone nobody has picked up: the
	// switch starts early media on the leg to mute it, and that ended the whole
	// call (measured on 1.11.5).
	ErrLegNotAnswered = errors.New("the agent's leg has not been answered")
)

// Coordinator turns switch events into calls and carries out call control.
//
// Calls are not created by this application: FreeSWITCH answers the phone and
// tells us afterwards. So a channel we have never seen is adopted rather than
// rejected, which is also what makes the application safe to restart while
// calls are up.
type Coordinator struct {
	// InstanceID is AICC_INSTANCE_ID, the cc-instance-id of the switch this
	// process drives: the waiting line is rebuilt from that switch's members
	// only. Empty keeps every member. Set before the ESL link runs.
	InstanceID string

	registry    *Registry
	adapter     *Adapter
	agents      AgentLookup
	pub         Publisher
	cdr         *CDRAssembler
	taps        Tapper
	audiences   Audiences
	transcripts TranscriptStarter
	// callData is what a placed call was asked to carry. Only a call placed
	// through this application has any, and it arrives here rather than
	// through the switch: business data on a channel variable is business
	// data in the switch's logs and event stream, and the screen it is for is
	// reached from this side anyway.
	callData CallDataSource

	// queues resolves the switch's queue names; nil leaves the waiting line
	// empty, which is honest — a queue we cannot name is one no screen can
	// render.
	queues QueueCatalog
	// waiting is who is queued right now, which no other part of the system
	// knows: the switch reports a count, and a call in a queue looks like any
	// other call from the registry's side.
	waiting *WaitingLine
	// talking is the agents on a queue call on this switch (queuecalls.go).
	talking queueCalls

	// observers are the supervisor legs listening in, keyed by the phone each
	// one rings. They are no part of any call, so the registry cannot hold
	// them and this is the only place that knows they exist. monitorJobs are
	// the originates of those legs whose result has not come in yet, by the
	// same key (monitor.go).
	observerMu  sync.Mutex
	observers   map[string]string
	monitorJobs map[string]*observerOriginate
	// monitoring is what each supervisor is shown, by their agent identity.
	// releasedLegs are the legs given up or being ended that may still be up.
	monitoring   map[uuid.UUID]*observerOriginate
	releasedLegs map[string]releasedLeg

	// handleMu makes Handle one-at-a-time. The dispatch loop is its only
	// ordinary caller, but a reconcile replays history into it from another
	// goroutine while a stale backlog may still be draining, and the maps this
	// type keeps outside the call actors are not written for two callers.
	handleMu sync.Mutex
	// bridged remembers which peer each channel was last bridged to, so a
	// bridge announced twice (once replayed, once by the switch) attaches the
	// tap and addresses the transcript once.
	bridgedMu sync.Mutex
	bridged   map[string]string
	// earlyMedia are the legs bridged for their early media, by the leg each is
	// bridged to. Their tap waits for their answer. Guarded by handleMu.
	earlyMedia map[string]string
	// readings are the readings of legs going on (checkBridge). Guarded by
	// handleMu.
	readings map[*legReading]bool

	// now and after are the clock and the timers of the settling of commands
	// the switch did not confirm (transfer.go, EndLeg) and of a monitoring
	// leg asked for again (monitor.go); nil is the real ones. Tests replace
	// them.
	now   func() time.Time
	after func(time.Duration, func())
}

// Audiences records who may see a call's live transcript. Nil leaves every
// transcript addressed to supervisors and administrators only, which is what
// the transcript actor decides when nobody has told it otherwise.
//
// It is a port for the same reason Tapper is: this package owns which agents
// are on a call and nothing else, and the transcript's ordering, storage and
// delivery are not its business.
type Audiences interface {
	SetAudience(callID uuid.UUID, agentIDs []uuid.UUID, involved events.Involved)
}

// TranscriptStarter opens a call's transcript actor, so that a call without a
// bot phase still has one by the time its tap connects. Nil disables it.
//
// Calling this from the same place that attaches the tap is what makes "a tap
// implies an actor" one rule instead of two that can drift apart (D18, D20).
type TranscriptStarter interface {
	Start(callID uuid.UUID, callType events.CallType, answeredAt time.Time)
}

// Tapper starts and stops the media tap that feeds live transcription. Nil
// disables transcription without disabling anything else.
//
// It takes the agent's own leg, never the caller's. The leg's lifetime is
// exactly the human phase, so "never tap the bot, the queue or hold music"
// stops being a timing rule the code has to keep and becomes a property of the
// object; and the leg carries one agent, so every line has a known speaker
// rather than a "who is bridged right now" lookup that a second transfer would
// invalidate.
type Tapper interface {
	Attach(callID uuid.UUID, agentID, partyID *uuid.UUID, channelID, language string)
	Detach(channelID string)
	// DetachCall retires every tap a call has, driven from the call's own
	// termination rather than from a switch event, so transcription converges
	// whether or not CHANNEL_UNBRIDGE or CHANNEL_HANGUP ever arrives for the
	// tapped leg. It must be idempotent: it will usually run second.
	DetachCall(callID uuid.UUID)
	Pause(channelID string) error
	Resume(channelID string) error
}

// ErrNoTap reports that a channel has no live tap, so the command was not
// carried out. It lives here rather than in the implementation because it is
// part of the Tapper contract: the caller has to be able to tell "nothing was
// tapped here" — ordinary, since the caller's own leg never is — from a switch
// that refused the command, and a nil return for both makes a tap that died
// under us look exactly like one that was never there.
var ErrNoTap = errors.New("telephony: no live tap on this channel")

// AttachTaps points bridge and hold transitions at the transcription tap.
func (c *Coordinator) AttachTaps(t Tapper) { c.taps = t }

// AttachAudiences points party changes at the live transcript's addressing.
func (c *Coordinator) AttachAudiences(a Audiences) { c.audiences = a }

// AttachTranscripts points the bridge at the actor a tapped call writes to.
func (c *Coordinator) AttachTranscripts(s TranscriptStarter) { c.transcripts = s }

// AnnounceAudience tells the transcript who is on this call.
//
// Every agent with a party on the call, which is a superset of whoever is
// bridged at this instant: a consulting agent and the agent they consulted
// were both on the conversation, and a transcript that flickered out of an
// agent's panel when a bridge moved would be worse than one that stays.
//
// Called at the bridge, which is the moment an agent's leg becomes part of
// this conversation. Not when that leg is created: a leg the switch dialled
// carries no call id of its own, so it is adopted onto a provisional call that
// has no transcript and is absorbed moments later. Addressing that one would
// look like coverage and reach nobody.
//
// Called at a queue join too, for the supervisors: an AI call every supervisor
// could read belongs to that queue's from then on. And when a bot's session has
// started: its actor opens as the bot answers, which can be after the bridge.
func (c *Coordinator) AnnounceAudience(callID uuid.UUID) {
	if c.audiences == nil {
		return
	}
	var agentIDs []uuid.UUID
	var involved events.Involved
	if err := c.registry.Do(callID, func(call *Call) {
		agentIDs, involved = call.AgentIDs(), call.Involved()
	}); err != nil {
		// A call we can no longer read is not evidence that its audience
		// shrank, and clearing one on a failed read would take a live
		// transcript off an agent's screen.
		return
	}
	c.audiences.SetAudience(callID, agentIDs, involved)
}

// reportTap classifies what the tap said about a command it did not carry out.
//
// Most holds are on a channel that was never tapped — the caller's own leg is
// not — so ErrNoTap is the ordinary case and says nothing. Anything else is
// the switch refusing a command against a stream we believe is live.
func (c *Coordinator) reportTap(what, channelID string, err error) {
	switch {
	case err == nil, errors.Is(err, ErrNoTap):
		return
	default:
		slog.Warn("transcription tap refused a command",
			"command", what, "channelId", channelID, "error", err)
	}
}

// AttachCDR points call retirement and queue movements at the ledger.
func (c *Coordinator) AttachCDR(assembler *CDRAssembler) {
	c.cdr = assembler
	c.registry.OnCallFinished = assembler.CallFinished
	// CALL_CDR waits for the row this assembler, or the bot, writes.
	assembler.registry = c.registry
	c.registry.cdrEvents = map[uuid.UUID]func(){}
	// The bot writes its own rows and asks the registry what to put on them.
	c.registry.hasNoRecordingStorage = assembler.storage == nil
}

func NewCoordinator(registry *Registry, adapter *Adapter, agents AgentLookup, pub Publisher) *Coordinator {
	return &Coordinator{registry: registry, adapter: adapter, agents: agents, pub: pub,
		waiting: NewWaitingLine(), earlyMedia: map[string]string{},
		readings:    map[*legReading]bool{},
		observers:   map[string]string{},
		monitorJobs: map[string]*observerOriginate{},
		monitoring:  map[uuid.UUID]*observerOriginate{}, releasedLegs: map[string]releasedLeg{}}
}

// ReportRTPPortsExhausted answers the switch saying a leg found its RTP range
// used up: an ERROR log an operator can act on, and a counter.
//
// It does not go through Handle and takes no call actor's mailbox, so it can
// neither wait behind a call nor hold the event pump up. The call is named only
// when the registry already binds the leg to one (a map read under a read
// lock), as for a bound leg whose re-INVITE needs a new port. Most legs fail
// before that: measured on the e2e stack (#417), neither an outbound callee
// leg nor the switch's new leg to the bot was bound when its line arrived, and
// an inbound INVITE the switch answers 488 never is.
func (c *Coordinator) ReportRTPPortsExhausted(ctx context.Context, ev SwitchEvent) {
	obs.RecordSwitchRTPExhausted(ev.Media)
	attrs := []any{"legId", ev.ChannelID}
	if callID, ok := c.registry.CallForChannel(ev.ChannelID); ok {
		attrs = append(attrs, "callId", callID)
	}
	attrs = append(attrs, "media", ev.Media,
		"fix", "widen the switch's RTP range (FS_RTP_START_PORT/FS_RTP_END_PORT on the switch image, "+
			"RTP_START/RTP_END in deploy/.env) and publish the same range")
	slog.ErrorContext(ctx, "switch out of RTP ports", attrs...)
}

// Handle consumes one normalized switch event.
func (c *Coordinator) Handle(ctx context.Context, ev SwitchEvent) {
	c.handleMu.Lock()
	defer c.handleMu.Unlock()
	c.handle(ctx, ev)
}

// handle is Handle for a caller that holds handleMu.
func (c *Coordinator) handle(ctx context.Context, ev SwitchEvent) {
	// A harness leg is scaffolding around a scripted call — the loopback half
	// that only exists to push audio at the system under test. It is not a
	// party to any conversation and must never reach the ledger.
	if isHarnessLeg(ev) {
		return
	}
	if isObserverLeg(ev) {
		// Not a party, so nothing here handles it — except its ending, which
		// is what frees the supervisor's phone for the next mode.
		if ev.Kind == KindChannelHangup {
			c.observerEnded(ctx, ev.ChannelID, ev.HangupCause)
		}
		return
	}
	var known []stayPassage
	if ev.Kind == KindQueueMemberLeft && ev.Cause == "Cancel" && ev.QueueStayID != "" {
		// A call that is ending may run the question after this returns, so it
		// answers through a channel rather than a variable.
		ended := make(chan []stayPassage, 1)
		c.isTrueOf(ev.MemberChannelID, func(call *Call) bool {
			var passages []stayPassage
			for _, s := range call.QueueStays {
				if s.StayID == ev.QueueStayID {
					passages = append(passages, stayPassage{JoinedAt: s.JoinedAt, IsOver: !s.LeftAt.IsZero()})
				}
			}
			ended <- passages
			return false
		})
		select {
		case known = <-ended:
		default:
		}
	}
	ev = c.waiting.placeResumed(ev, known)
	// The queue announces a bridge just before the switch makes it, and one that
	// was found by a reading carries the bridge's own time (replayBridge). A stay
	// bridged at or after the announcement has had it.
	if ev.Kind == KindQueueBridgeStart && c.isTrueOf(ev.MemberChannelID, func(call *Call) bool {
		return slices.ContainsFunc(call.QueueStays, func(s QueueFacts) bool {
			return s.Name == ev.Queue && !s.BridgedAt.Before(ev.OccurredAt)
		})
	}) {
		return
	}
	c.trackQueueCall(ev)

	// The switch speaks names on queue events; everything else speaks ids.
	// Resolve both names once, before the waiting line, the ledger's
	// queue_events row and the call stay each need them. Both lookups are
	// database reads and Handle runs on the goroutine that processes every ESL
	// event, so repeating them here would stall every call on the floor.
	var (
		queue    QueueSummary
		hasQueue bool
		agentID  uuid.UUID
		hasAgent bool
	)
	switch ev.Kind {
	case KindQueueMemberJoined, KindQueueAgentOffered,
		KindQueueBridgeStart, KindQueueMemberLeft:
		if c.queues != nil {
			queue, hasQueue = c.queues.QueueByName(ctx, ev.Queue)
		}
		if ev.AgentName != "" {
			agentID, hasAgent = c.agents.AgentByCallcenterName(ctx, ev.AgentName)
		}
	}

	switch ev.Kind {
	case KindChannelCreate:
		// A leg the dialplan raises inherits the minted id and names the leg it
		// was raised for. That leg may have nothing to say before its hangup (a
		// call dialled on the phone, not recorded and not answered), so it is
		// moved now, and first: it is the one that started the call (#1041).
		c.reidentify(ctx, ev, ev.OtherChannelID)
		c.adopt(ctx, ev)
	case KindChannelBridge:
		ev.IsEarlyMedia = c.isEarlyMedia(ev)
		c.join(ctx, ev)
	case KindChannelHangup:
		// An answer whose event was lost is known at the latest here, and comes
		// first: what the ending means depends on it. One already on the call
		// changes nothing.
		if !ev.AnsweredAt.IsZero() {
			answer := ev
			answer.Kind, answer.OccurredAt = KindChannelAnswer, ev.AnsweredAt
			c.handle(ctx, answer)
		}
	case KindQueueBridgeFailed:
		c.agentDidNotAnswer(ctx, ev)

	case KindQueueAgentOffered:
		c.offerToAgent(ctx, ev, agentID, hasAgent)
	}

	// What the media tap says about itself. It is not a state change to any
	// call — the tap's own health is the transcription path's business — but
	// it is the only account we get from the module.
	switch ev.Kind {
	case KindAudioStreamConnected:
		slog.InfoContext(ctx, "the media tap connected", "channelId", ev.ChannelID)
	case KindAudioStreamDisconnected:
		slog.InfoContext(ctx, "the media tap disconnected", "channelId", ev.ChannelID)
	case KindAudioStreamError:
		// An empty cause is said in words rather than printed as error="".
		// The module does not always give one.
		if ev.Cause == "" {
			slog.ErrorContext(ctx, "the media tap reported an error and gave no reason",
				"channelId", ev.ChannelID)
			break
		}
		slog.ErrorContext(ctx, "the media tap reported an error",
			"channelId", ev.ChannelID, "error", ev.Cause)
	}

	// The tap follows the conversation rather than the channel. On hold the
	// agent's leg carries a private side-call and music, neither of which is
	// this conversation; when the bridge ends or the channel does, the tap
	// ends with it.
	if c.taps != nil && ev.ChannelID != "" {
		switch ev.Kind {
		case KindChannelHold:
			c.reportTap("pause", ev.ChannelID, c.taps.Pause(ev.ChannelID))
		case KindChannelUnhold:
			c.reportTap("resume", ev.ChannelID, c.taps.Resume(ev.ChannelID))
		case KindChannelUnbridge, KindChannelHangup:
			c.taps.Detach(ev.ChannelID)
		}
	}
	if ev.Kind == KindChannelUnbridge || ev.Kind == KindChannelHangup {
		c.forgetBridge(ev.ChannelID)
		maps.DeleteFunc(c.earlyMedia, func(unanswered, peer string) bool {
			return unanswered == ev.ChannelID || peer == ev.ChannelID
		})
		for reading := range c.readings {
			reading.ended = append(reading.ended, ev.ChannelID)
		}
	}

	// The dialplan mints a call's identity after the channel already exists,
	// so the first event arrives too early to carry it. The moment a later
	// event does, the provisional call collapses into the minted one.
	c.reidentify(ctx, ev, ev.ChannelID)

	// Who is waiting, for the agents staffing the queue. This runs before the
	// dispatch below so that a hangup still finds its entry: the last leg's
	// hangup retires the call, and with it the channel binding this reads.
	c.trackQueue(ctx, ev, queue, hasQueue)

	// Queue movements feed the ledger's queue_events, the per-event trail
	// served by GET /calls/{callId}/queue-events.
	if c.cdr != nil {
		switch ev.Kind {
		case KindQueueMemberJoined, KindQueueAgentOffered,
			KindQueueBridgeStart, KindQueueMemberLeft:
			var callID *uuid.UUID
			if id, ok := c.registry.CallForChannel(ev.MemberChannelID); ok {
				callID = &id
			}
			var cdrAgentID *uuid.UUID
			if hasAgent {
				cdrAgentID = &agentID
			}
			if hasQueue {
				c.cdr.queueEvent(ctx, ev, queue.ID, callID, cdrAgentID)
			}
		}
	}

	// Who owned a leg has to be read before the call is told it ended: the
	// last hangup finishes the call and retires its actor, after which the
	// channel is no longer attributed to anyone and the agent would stay
	// marked on a call forever.
	var ended *endedLeg
	if ev.Kind == KindChannelHangup {
		ended = c.agentLegEnded(ev)
		// Before the dispatch for the same reason: the last hangup retires
		// the call, and the log line names it.
		if ev.MaxCallDurationSide != "" {
			c.reportMaxCallDuration(ctx, ev)
		}
	}

	// An answer whose event was lost can become known after the agent who placed
	// the call has left it. Their after-call work then starts here.
	if ev.Kind == KindChannelAnswer {
		if placer := c.placerOwing(ev); placer != nil {
			c.agents.BeginAfterCallWork(ctx, placer.agentID, placer.callID, placer.partyID)
		}
	}

	// Everything, including the events above, still drives the state machines
	// of whichever call owns the channel.
	c.registry.Dispatch(ev)
	if ev.Kind == KindChannelHangup {
		c.dropMonitoringOf(ctx, ev.ChannelID)
	}

	// A far end that sends early media is bridged before it answers, and join
	// leaves the tap to this answer, which is where the recording starts.
	if ev.Kind == KindChannelAnswer {
		if peer, ok := c.earlyMedia[ev.ChannelID]; ok {
			delete(c.earlyMedia, ev.ChannelID)
			if callID, ok := c.registry.CallForChannel(ev.ChannelID); ok {
				c.tapAgentLeg(callID, ev.OccurredAt, ev.ChannelID, peer)
				c.AnnounceAudience(callID)
			}
		}
	}

	// The stay's queue identity and the agent that queue bridged the caller
	// to, from the lookups made before Dispatch. Dispatch and Do go through
	// the same mailbox in order, so the Do finds the stay the dispatched
	// event opened, with nothing slow between the two.
	switch ev.Kind {
	case KindQueueMemberJoined:
		if callID, ok := c.registry.CallForChannel(ev.MemberChannelID); ok {
			if hasQueue {
				_ = c.registry.Do(callID, func(call *Call) {
					call.queueStayOf(ev).QueueID = &queue.ID
				})
			}
			c.AnnounceAudience(callID)
		}
	case KindQueueBridgeStart:
		if callID, ok := c.registry.CallForChannel(ev.MemberChannelID); ok && (hasAgent || hasQueue) {
			isOpened := false
			_ = c.registry.Do(callID, func(call *Call) {
				stay := call.queueStayOf(ev)
				if hasAgent {
					stay.AgentID = &agentID
				}
				// The bridge opened the stay: its join was missed.
				if hasQueue && stay.QueueID == nil {
					stay.QueueID, isOpened = &queue.ID, true
				}
			})
			if isOpened {
				c.AnnounceAudience(callID)
			}
		}
	}

	if ended != nil {
		// Off the call first: being on one outranks wrap-up when availability
		// is derived, so the other order would show the agent as still
		// talking to somebody who has hung up.
		c.agents.SetOnCall(ctx, ended.agentID, false, ended.callID, ev.ChannelID)
		if ended.owesAfterCallWork {
			c.agents.BeginAfterCallWork(ctx, ended.agentID, ended.callID, ended.partyID)
		}
	}
}

// reportMaxCallDuration answers a leg the switch ended because the call
// reached the deployment's maximum duration (#637): one count by side and one
// WARN naming the call, once per leg, since each leg hangs up once. Only the
// stamped leg carries the mark; the leg bridged to it ends with the switch's
// own cause and counts nothing.
//
// A bot-side kill means the application's own ending, a grace earlier, did
// not run: a stuck call, or a process that was not there to run it. An
// agent-side one is the agent cap doing its job.
func (c *Coordinator) reportMaxCallDuration(ctx context.Context, ev SwitchEvent) {
	obs.RecordMaxCallDurationKill(ev.MaxCallDurationSide)
	callID, ok := c.registry.CallForChannel(ev.ChannelID)
	if !ok {
		callID = ev.PlacedCallID
	}
	attrs := []any{"channelId", ev.ChannelID, "side", ev.MaxCallDurationSide}
	if callID != uuid.Nil {
		attrs = append([]any{"callId", callID}, attrs...)
	}
	msg := "the switch ended a call at the deployment's maximum call duration"
	if ev.MaxCallDurationSide == MaxCallDurationSideBot {
		msg += "; the application's own ending at the flow's time limit did not run"
	}
	slog.WarnContext(ctx, msg, attrs...)
}

// endedLeg is what an agent's hangup means for that agent: which call it was,
// and whether it leaves them after-call work.
type endedLeg struct {
	agentID           uuid.UUID
	callID            uuid.UUID
	partyID           uuid.UUID
	owesAfterCallWork bool
}

// owesAfterCallWork reports whether an agent's leg that ended at endedAt leaves
// them after-call work, which is for a conversation that happened. A leg that
// rang and was never answered — a decline, a phone nobody picked up — left the
// agent nothing to write up.
//
// Nor is it for one colleague calling another (#272): that is not a customer's
// call, and writing it up would cost both of them a disposition and hold both
// out of the queue. The stamped type decides, so an internal call later
// transferred out to a customer still owes nobody a wrap-up: the type says what
// the call was.
//
// The leg that placed the call says nothing by its own answer: a click-to-dial's
// phone picks itself up before the customer's has rung. It owes when the call
// has the CDR's answer (cdrAnsweredAt), given while the agent was still there
// (#1059).
func owesAfterCallWork(snap Snapshot, p *Party, endedAt time.Time) bool {
	if p.AnsweredAt.IsZero() || snap.CallType == events.CallTypeInternal {
		return false
	}
	if p.Role != RoleOriginator {
		return true
	}
	answeredAt, ok := cdrAnsweredAt(snap)
	return ok && !answeredAt.After(endedAt)
}

// isHarnessLeg recognizes scaffolding channels: scripted test calls originate
// through loopback with {aicc_harness=true}. Loopback copies the variable to
// both halves, so the name suffix picks out the -a half — the side that only
// exists to push audio; the -b half plays the caller and is tracked normally.
func isHarnessLeg(ev SwitchEvent) bool {
	return ev.Raw.Variable("aicc_harness") == "true" &&
		strings.HasSuffix(ev.ChannelName, "-a")
}

// isObserverLeg recognizes a supervisor's monitoring leg (Adapter.Eavesdrop).
// It listens to a conversation without being part of it: adopting it would
// make the supervisor a party, put them in the CDR and let EndCall hang up
// the listener instead of the call.
func isObserverLeg(ev SwitchEvent) bool {
	return ev.Raw.Variable(ObserverVar) != ""
}

// isBotLeg recognizes the leg the switch dialed towards the AI gateway: an
// outbound channel whose destination is the DID the dialplan stamped on it, or
// the DID in the INVITE's own header. Only the header names the number of a bot
// a queue overflows to: aicc_did stays the one the caller dialled (#1185).
// The caller's own leg carries the same variables but arrives inbound.
func isBotLeg(ev SwitchEvent) bool {
	return ev.Direction == DirectionOutbound && ev.DestinationNumber != "" &&
		(ev.DestinationNumber == ev.Raw.Variable("aicc_did") ||
			ev.DestinationNumber == ev.Raw.Variable("sip_h_X-AICC-DID"))
}

// isAILeg recognizes a leg that makes its call an AI call: the bot's own, the
// customer leg of an AI outbound call, which may never be answered, and a
// caller the switch has answered on one of our DIDs. That last one is marked
// before its bot leg exists: every external number answers with a bot
// (aicc_inbound.lua, which stamps the DID). A phone of ours carries the same
// variable on a call it places out through a DID (aicc_outbound.lua), so a leg
// at a managed extension is not one; when it did dial the bot, the bot's leg
// says so.
func isAILeg(ev SwitchEvent) bool {
	return isBotLeg(ev) || ev.PlacedBy == PlacedByDialAI ||
		ev.Direction == DirectionInbound && ev.LegDID != "" && managedExtensionOf(ev) == ""
}

// OutboundLineLeg recognizes a created channel that takes a carrier line on a
// DID without this application having placed it: an agent dialling by hand
// through the dialplan (design 10 section 6.6). It is an outbound-direction leg
// that carries the DID it goes out from (SwitchEvent.LegDID, stamped by aicc_outbound.lua)
// and is none of the other things that carry the same variable: the leg towards
// the bot, a queue delivery to an agent, a leg the dialplan raised between two
// extensions, a call typed INBOUND or INTERNAL by whoever placed it. It returns
// the DID.
func OutboundLineLeg(ev SwitchEvent) (did string, ok bool) {
	if ev.Raw == nil || ev.Direction != DirectionOutbound {
		return "", false
	}
	did = ev.LegDID
	if did == "" || isBotLeg(ev) || ev.Raw.Variable(VarPlacedBy) == PlacedByDialAI || ev.MemberChannelID != "" || ev.ParentChannelID != "" {
		return "", false
	}
	switch events.CallType(ev.CallTypeHint) {
	case events.CallTypeInbound, events.CallTypeInternal:
		return "", false
	}
	return did, true
}

// reidentify moves a channel from a provisional call to its minted identity
// once an event reveals it. The caller's CHANNEL_CREATE fires before the
// dialplan runs, so the caller is always adopted provisionally first; the
// minted id rides every event after the dialplan sets it.
func (c *Coordinator) reidentify(ctx context.Context, ev SwitchEvent, channelID string) {
	if channelID == "" {
		return
	}
	raw := ev.Raw.Variable("aicc_call_id")
	if raw == "" {
		return
	}
	minted, err := uuid.Parse(raw)
	if err != nil {
		return
	}
	bound, ok := c.registry.CallForChannel(channelID)
	if !ok || bound == minted {
		return
	}
	if c.isMintedID(bound) {
		// The channel already lives on a minted call; a differing variable
		// here would mean the dialplan reminted mid-call, which it never does.
		return
	}

	// The minted call may not exist yet: this channel's event is the first
	// place the id appears. Create it so the provisional facts have a home.
	if _, err := c.registry.CreateCall(ctx, minted, callTypeOf(ev),
		ev.Raw.Variable("aicc_language"), true, ev.OccurredAt); err == nil {
		slog.DebugContext(ctx, "minted call created on reidentify", "callId", minted)
		c.noteAI(minted, ev)
		// Here too: whichever of a call's legs names the minted id first is
		// the one that brings the call into being, and both are equally
		// likely. Attaching in only one of the two places would make the
		// business data depend on which channel the switch announced first.
		c.applyCallData(ctx, minted)
		c.applyInboundUserData(ctx, minted, ev)
	}
	c.merge(ctx, minted, bound)
}

// adopt creates a call for a channel we have not seen before.
func (c *Coordinator) adopt(ctx context.Context, ev SwitchEvent) {
	if ev.ChannelID == "" || c.registry.Owns(ev.ChannelID) {
		return
	}

	// Our dialplan mints the call identity before the first leg exists, so a
	// caller arriving through it keeps one id across every transfer. A leg the
	// switch created on its own gets a fresh one.
	callID := uuid.Nil
	isMinted := false
	if raw := ev.Raw.Variable("aicc_call_id"); raw != "" {
		if parsed, err := uuid.Parse(raw); err == nil {
			callID = parsed
			isMinted = true
		}
	}

	// A leg dialed towards a signed-in agent belongs to that agent's call, not
	// to a new one: it is the delivery of a call already in a queue.
	agentID, agentExtension, isAgentLeg := c.agentForLeg(ctx, ev)
	// Either pointer answers the same question: which call is this leg the
	// second half of. mod_callcenter supplies one for a queue delivery; our
	// own dialplan supplies the other for one extension calling another.
	parent := ev.MemberChannelID
	if parent == "" {
		parent = ev.ParentChannelID
	}
	if callID == uuid.Nil && parent != "" {
		if member, ok := c.registry.CallForChannel(parent); ok {
			// Joining the caller's call now, rather than waiting for the
			// bridge to merge two calls, is what makes the offer read as an
			// offer. A delivery leg on a call of its own is that call's first
			// party, so it comes out ORIGINATOR/DIALING, and the agent is
			// shown dialling the caller who is in fact ringing them. Worse,
			// a delivery mod_callcenter cancels before it answers never
			// bridges at all: the stray call ends unmerged and reaches the
			// ledger as an outbound CDR with caller and agent reversed, one
			// per retry.
			if err := c.registry.BindChannel(ev.ChannelID, member); err != nil {
				slog.WarnContext(ctx, "cannot bind delivery leg",
					"channelId", ev.ChannelID, "callId", member, "error", err)
				return
			}
			c.addParty(ctx, member, ev, agentID, agentExtension, isAgentLeg)
			return
		}
		// The caller's own leg is not on the books yet. The bridge will still
		// merge the two.
		slog.DebugContext(ctx, "second leg outran its caller",
			"channelId", ev.ChannelID, "parentChannelId", parent)
	}

	if callID == uuid.Nil {
		callID = uuid.Must(uuid.NewV7())
	}

	call, err := c.registry.CreateCall(ctx, callID, callTypeOf(ev),
		ev.Raw.Variable("aicc_language"), isMinted, ev.OccurredAt)
	if err != nil {
		// Another leg of the same call adopted it first, which is the normal
		// race between two channels of one conversation.
		if err := c.registry.BindChannel(ev.ChannelID, callID); err != nil {
			slog.WarnContext(ctx, "cannot bind channel", "channelId", ev.ChannelID, "error", err)
		}
		c.addParty(ctx, callID, ev, agentID, agentExtension, isAgentLeg)
		return
	}

	c.noteAI(callID, ev)
	// What the request asked this call to carry, if it was placed here. The
	// call is minted from the switch's own event, so this is the first moment
	// anything can hold it — and holding it on the call is what puts it on
	// the event envelope and, through the snapshot, into the ledger row.
	c.applyCallData(ctx, callID)
	c.applyInboundUserData(ctx, callID, ev)

	_ = call
	if err := c.registry.BindChannel(ev.ChannelID, callID); err != nil {
		slog.WarnContext(ctx, "cannot bind channel", "channelId", ev.ChannelID, "error", err)
		return
	}
	c.addParty(ctx, callID, ev, agentID, agentExtension, isAgentLeg)
}

// noteAI marks a call just created from an AI leg, before anything about it is
// published. A leg that joins later marks it in applySwitchEvent.
func (c *Coordinator) noteAI(callID uuid.UUID, ev SwitchEvent) {
	if isAILeg(ev) {
		_ = c.registry.Do(callID, func(call *Call) { call.IsAI = true })
	}
}

// addParty appends a leg to a call and announces it.
func (c *Coordinator) addParty(ctx context.Context, callID uuid.UUID, ev SwitchEvent, agentID uuid.UUID, agentExtension string, isAgentLeg bool) {
	var (
		partyID      uuid.UUID
		callType     events.CallType
		userData     map[string]any
		queueID      *uuid.UUID
		isOriginator bool
		ownNumber    string
		// Who the other end will see as the caller. Read off the call, not
		// off the leg: see the PARTY_RINGING payload below.
		originatorNumber string
		involved         events.Involved
	)

	err := c.registry.Do(callID, func(call *Call) {
		if call.PartyByChannel(ev.ChannelID) != nil {
			return
		}
		p := call.AddParty(ev.ChannelID, legNumber(ev), ev.OccurredAt)
		// Every leg, not only an agent's. Which number a leg faces is a fact
		// about the leg, and the one leg that has nobody to ask about it is
		// the one that needs it most: a call to a number this system does not
		// serve is rejected before any second leg exists (C31).
		p.OtherNumber = otherNumber(ev)
		// Where this leg is, before and apart from whose it is. A phone this
		// platform manages says so on the leg itself, which is what lets a
		// call placed for an agent who never signed in still be recorded as a
		// call an agent's phone placed, and a call handed to a phone nobody is
		// signed in at as one that never left the building (#284).
		p.ExtensionNumber = managedExtensionOf(ev)
		p.PlacingExtension = ev.Raw.Variable("aicc_placing_extension")
		if isAgentLeg {
			p.AgentID = &agentID
			if p.ExtensionNumber == "" {
				// The extension the match named, when the leg does not say itself.
				p.ExtensionNumber = agentExtension
			}
		}
		p.IsBotLeg = isBotLeg(ev)
		partyID, callType, userData = p.PartyID, call.CallType, call.UserData
		queueID = call.CurrentQueue().QueueID
		isOriginator = p.Role == RoleOriginator
		ownNumber = p.Number
		if o := call.Originator(); o != nil {
			originatorNumber = o.Number
		}
		involved = call.Involved()
	})
	if err != nil || partyID == uuid.Nil {
		return
	}

	// The leg that starts a call is created dialling, and PARTY_DIALING says so
	// on the stream. On an agent's outgoing call that is the difference between
	// a workbench that shows the call from the moment it is placed and one that
	// shows nothing until the other end picks up.
	//
	// Scoped like every other leg event: to the agent whose leg it is, and to
	// nobody if the leg has no agent. A caller's own dialling leg is a
	// supervisor's business, not another agent's.
	if isOriginator {
		scope := events.Scope{Involved: involved}
		var dialingAgent *uuid.UUID
		if isAgentLeg {
			dialingAgent = &agentID
			scope.AgentIDs = []uuid.UUID{agentID}
		}
		c.publish(ctx, events.Event{
			Type:     events.TypePartyDialing,
			CallID:   &callID,
			CallType: callType,
			PartyID:  &partyID,
			AgentID:  dialingAgent,
			QueueID:  queueID,
			UserData: userData,
			Payload:  dialingPayload(ownNumber, dialedDestination(ev)),
		}, scope)
	}

	// A leg towards an agent is what puts a call on their screen, with enough
	// context to render it without asking for anything else.
	//
	// Not the leg an agent placed themselves, though. That one is dialling,
	// PARTY_DIALING has just said so, and announcing it as ringing too says
	// the same transition twice — the second time in the callee's words,
	// naming the number being dialled as the one doing the ringing. Being on
	// the call is a separate fact and still follows either way.
	if isAgentLeg && !isOriginator {
		c.publish(ctx, events.Event{
			Type:     events.TypePartyRinging,
			CallID:   &callID,
			CallType: callType,
			PartyID:  &partyID,
			AgentID:  &agentID,
			QueueID:  queueID,
			UserData: userData,
			Payload: map[string]any{
				// The number of the leg that started this call, not the ANI
				// on the leg being rung. An agent is told who is calling
				// them, and the leg carries the wrong answer to that in two
				// different ways at once: a click-to-dial sets
				// origination_caller_id_number to the *destination* so the
				// placing agent's phone displays who they are dialling, and
				// that display value propagates; and the callee's own
				// directory entry puts their effective_caller_id_number on
				// the leg raised towards them. On a live 1008→1002 call both
				// pointed at 1002 (C61).
				//
				// The call knows. Its originator is on the books before any
				// leg towards an agent exists, and its number is the one a
				// person would answer with. ev.ANI stays as the fallback for
				// the "second leg outran its caller" path, where there is no
				// originator to ask yet.
				"fromNumber": orNumber(originatorNumber, ev.ANI),
				// The extension the leg was attributed to, not the address the
				// switch dialled: a browser softphone's destination is the
				// random contact user it registered under, and telling an
				// agent they are being rung at "g7bih4lv" is telling them
				// nothing.
				"toNumber":        agentExtension,
				"extensionNumber": agentExtension,
			},
		}, events.Scope{AgentIDs: []uuid.UUID{agentID}, Involved: involved})
	}

	// Whichever way the leg was raised, the agent is on a call now.
	if isAgentLeg {
		c.agents.SetOnCall(ctx, agentID, true, callID, ev.ChannelID)
	}
}

// dialingPayload renders a dialling leg from its own point of view.
//
// Deliberately not the pair PARTY_RINGING uses: that one is the callee's view —
// who is ringing you — and read off the leg doing the ringing it comes out
// backwards, naming the number being called as the caller.
//
// The destination is only worth sending when it is a number. A browser
// softphone is dialled at the random contact user it registered under, so the
// address the switch used can be "doskp0mj" — measured on a live 1008→1002
// call — and a workbench told the agent is calling doskp0mj has been told
// nothing. Left out, the callee's own number arrives moments later with their
// leg; sent, it is a wrong answer that looks like a right one.
func dialingPayload(ownNumber, destination string) map[string]any {
	// role and state exactly as transition() renders them (registry.go). A
	// PARTY_DIALING published from here and one published from the FSM are
	// the same kind of event, and a subscriber that reads payload.state
	// should not have to know which code path raised it.
	payload := map[string]any{
		"role":       string(RoleOriginator),
		"state":      string(PartyDialing),
		"fromNumber": ownNumber,
	}
	if isDialledNumber(destination) {
		payload["toNumber"] = destination
	}
	return payload
}

// dialedDestination is the number a call was placed towards.
//
// A leg an agent dials from their own phone carries it where it belongs, in
// the switch's own destination. A leg *we* raised does not: click-to-dial
// originates at user/<ext>@domain, the directory resolves that to whatever
// contact the browser registered under, and the destination on the created
// channel is a registration token. So the placer says what it dialled, and
// what it says wins — it is the request's own argument, and nothing the
// switch does to the dial string can corrupt it.
func dialedDestination(ev SwitchEvent) string {
	if placed := ev.Raw.Variable("aicc_destination"); placed != "" {
		return placed
	}
	return ev.DestinationNumber
}

// orNumber picks the first number that is present.
func orNumber(preferred, fallback string) string {
	if preferred != "" {
		return preferred
	}
	return fallback
}

// isDialledNumber reports whether the switch's destination is something a
// person would recognise as a number rather than a registration token.
func isDialledNumber(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// join merges the two legs of a bridge into one call, which is how a queued
// caller and the agent the switch chose for them become one conversation.
func (c *Coordinator) join(ctx context.Context, ev SwitchEvent) {
	if ev.ChannelID == "" || ev.OtherChannelID == "" {
		return
	}
	callID, ok := c.registry.CallForChannel(ev.ChannelID)
	otherID, otherOK := c.registry.CallForChannel(ev.OtherChannelID)
	if !ok || !otherOK {
		return
	}

	// Two calls becoming one is the common case but not the only one: a queue
	// delivery leg is bound to the caller's call the moment it is created, so
	// by the time it bridges there is nothing left to merge. Whether a merge
	// was needed is a question about identity; the tap is a question about a
	// bridge, and they are not the same question.
	if callID == otherID && c.noteBridge(ev.ChannelID, ev.OtherChannelID) {
		return // the same bridge again: its side effects have been done
	}
	keep := callID
	if callID != otherID {
		// Keep the identity everything else refers to. A minted id — chosen by
		// the dialplan before any leg existed — outranks a provisional one: the
		// bot's transcript and both halves of the CDR meet on it. An agent-only
		// call is always the one absorbed.
		absorb := otherID
		switch {
		// A minted identity outranks everything else, and it has to be asked
		// first. The rule below it — an agent-only call is the provisional one
		// and gives way — is right for a queue delivery, where the agent's leg
		// arrived on a call of its own. It is exactly wrong for a call the
		// agent placed: at the moment that call bridges it holds nothing but
		// the agent's own leg, and the identity everything else refers to
		// would be the one discarded (C46).
		case c.isMintedID(callID) && !c.isMintedID(otherID):
			// keep as is
		case c.isMintedID(otherID) && !c.isMintedID(callID):
			keep, absorb = otherID, callID
		case c.isAgentOnly(callID):
			keep, absorb = otherID, callID
		case c.isAgentOnly(otherID):
			// keep as is
		}
		c.merge(ctx, keep, absorb)
	}

	// The tap goes on now, at the bridge, on a leg that may be milliseconds
	// old — measured to survive, so there is no attach-on-answer-and-discard
	// fallback to maintain. Except on early media: the tap goes on at the other
	// leg's answer (handle).
	if ev.IsEarlyMedia {
		c.earlyMedia[ev.OtherChannelID] = ev.ChannelID
	} else {
		c.tapAgentLeg(keep, time.Time{}, ev.ChannelID, ev.OtherChannelID)
	}
	// And who is on this call, for the same reason and at the same moment. A
	// merge is one way the audience changes and not the only one: a delivery
	// leg bound at its creation joins the call without anything moving.
	c.AnnounceAudience(keep)
}

// isEarlyMedia reports whether a bridge was made on the other leg's early media:
// the switch bridges two legs then, before that leg has answered. It copies the
// answer's time before it fires the bridge, so an answer in between is handled
// first, and is on the call by now: the bridge itself has not been dispatched,
// so nothing else can have put one there. A bridge that does not say is taken as
// answered.
func (c *Coordinator) isEarlyMedia(ev SwitchEvent) bool {
	if ev.Raw.Get("Other-Leg-Channel-Answered-Time") != "0" {
		return false
	}
	isAnswered := false
	if callID, ok := c.registry.CallForChannel(ev.OtherChannelID); ok {
		_ = c.registry.Do(callID, func(call *Call) {
			other := call.PartyByChannel(ev.OtherChannelID)
			isAnswered = other != nil && !other.AnsweredAt.IsZero()
		})
	}
	return !isAnswered
}

// noteBridge records a bridge and reports whether it was already recorded.
func (c *Coordinator) noteBridge(a, b string) (isRepeat bool) {
	c.bridgedMu.Lock()
	defer c.bridgedMu.Unlock()
	if c.bridged == nil {
		c.bridged = map[string]string{}
	}
	isRepeat = c.bridged[a] == b && c.bridged[b] == a
	c.bridged[a], c.bridged[b] = b, a
	return isRepeat
}

// forgetBridge drops a channel's bridge when it ends, so a later bridge of
// the same channel is new.
func (c *Coordinator) forgetBridge(channelID string) {
	c.bridgedMu.Lock()
	defer c.bridgedMu.Unlock()
	if peer, ok := c.bridged[channelID]; ok {
		delete(c.bridged, channelID)
		if c.bridged[peer] == channelID {
			delete(c.bridged, peer)
		}
	}
}

// agentDidNotAnswer takes an agent out of routing when a call the queue
// delivered to them rang out unanswered.
//
// The signal is the failed delivery and its cause, not the agent's status: the
// switch benches an agent by setting them On Break and this application
// mirrors presence with the same word, so the notification arrives for both
// and nothing in it says which (found live).
//
// A failed delivery cannot be confused that way: the switch only reports one
// after actually ringing somebody. The cause is what separates a phone that
// was ignored from a phone that could not take the call at all — busy, or an
// offer the queue itself withdrew — and only the first is this agent's doing.
//
// One is enough. An unanswered phone absorbs callers one at a time, each
// waiting out the ring; the agent takes one click to come back. The switch
// keeps its own count as a backstop for anything this misses.
func (c *Coordinator) agentDidNotAnswer(ctx context.Context, ev SwitchEvent) {
	if c.agents == nil || ev.AgentName == "" {
		return
	}
	if !strings.EqualFold(strings.TrimSpace(ev.HangupCause), "NO_ANSWER") {
		return
	}
	agentID, ok := c.agents.AgentByCallcenterName(ctx, ev.AgentName)
	if !ok {
		return
	}
	slog.InfoContext(ctx, "a delivered call rang out unanswered",
		"agent", ev.AgentName, "agentId", agentID, "queue", ev.Queue,
		"cause", ev.HangupCause)
	c.agents.BenchForNoAnswer(ctx, agentID)
}

// applyCallData attaches the business data a placed call was asked to carry.
//
// Read rather than taken: the bot's own session reads the same entry, and on a
// call the bot finishes alone that read is the one that reaches the ledger.
func (c *Coordinator) applyCallData(ctx context.Context, callID uuid.UUID) {
	if c.callData == nil {
		return
	}
	data := c.callData.CallData(callID)
	if len(data) == 0 {
		return
	}
	change, _ := c.registry.MergeUserData(callID, data)
	// The request that placed this call was answered long before now, so
	// nobody is left to refuse: what the bounds would not take is said here or
	// nowhere. It should not happen — the endpoints check the same limits
	// before accepting — which is exactly why it is worth an error if it does.
	if len(change.Dropped) > 0 {
		slog.ErrorContext(ctx, "business data did not fit onto the call it was placed with",
			"callId", callID, "droppedKeys", change.Dropped,
			"maxKeys", UserDataMaxKeys, "maxValueBytes", UserDataMaxValueBytes)
	}
}

// applyInboundUserData attaches the business data the call arrived carrying.
//
// After applyCallData, deliberately. Both can fire for one call — an outbound
// leg this application placed still runs through a dialplan that may set
// aicc_ud_* on it — and the later merge is the one that stands. The switch is
// the nearer authority: whatever the dialplan decided, it decided while
// looking at this call, after the request that placed it had already been
// answered.
//
// Nothing here can be refused. There is a phone call in progress and no
// request left to answer, so what will not fit is dropped and said out loud.
// A warning rather than an error, unlike the placed-call path: business data
// arriving over the wire comes from somewhere this deployment does not
// control, and more of it than a call may hold is traffic to expect, not a
// sign that something upstream forgot to check.
func (c *Coordinator) applyInboundUserData(ctx context.Context, callID uuid.UUID, ev SwitchEvent) {
	if len(ev.UserData) == 0 {
		return
	}
	change, err := c.registry.MergeUserData(callID, ev.UserData)
	if err != nil {
		return
	}
	if len(change.Dropped) > 0 {
		slog.WarnContext(ctx, "business data the call arrived with did not fit",
			"callId", callID, "channelId", ev.ChannelID, "droppedKeys", change.Dropped,
			"maxKeys", UserDataMaxKeys, "maxValueBytes", UserDataMaxValueBytes)
	}
}

// tapAgentLeg starts transcription on whichever of the bridged channels is an
// agent's.
//
// The leg is found through the call's parties, never by matching an extension
// number against the channel: an agent registered over WebRTC appears as a
// per-registration token bearing no resemblance to their extension, so digit
// matching works for a desk phone and fails silently for every browser agent —
// which is all of them in this design.
//
// Only a call with a customer on it is transcribed (owner directive
// 2026-08-26): a transcript is a record of what was said to the people this
// business serves, and two colleagues talking to each other are not that.
// Stated as the two types that have a customer rather than as the ones that do
// not, so CONSULT — reserved for the consult-transfer roadmap and not emitted
// yet (01 §CallType) — is excluded the day it starts arriving instead of
// quietly acquiring a tap nobody asked for.
//
// The transcript and the recording share a timeline, so the transcript is
// anchored at the instant the recording starts. anchor is that instant when the
// caller knows it. When it is zero, it is the customer's answer on a call an
// agent placed to an outside number, which is recorded from there (#1041), and
// the earliest answer by anybody on any other call.
func (c *Coordinator) tapAgentLeg(callID uuid.UUID, anchor time.Time, channels ...string) {
	if c.taps == nil {
		return
	}
	_ = c.registry.Do(callID, func(call *Call) {
		if call.CallType != events.CallTypeInbound && call.CallType != events.CallTypeOutbound {
			return
		}
		if anchor.IsZero() {
			anchor = call.AnsweredAt()
			snap := call.Snapshot()
			originator, _ := split(snap)
			if isAgentPlaced(originator) {
				for _, customer := range dialledLegs(snap) {
					if customer.AnsweredAt != nil {
						anchor = *customer.AnsweredAt
					}
				}
			}
		}
		for _, channelID := range channels {
			if channelID == "" {
				continue
			}
			for _, p := range call.Parties {
				if p.ChannelID != channelID || p.AgentID == nil {
					continue
				}
				agentID, partyID := *p.AgentID, p.PartyID
				// Under the same two gates as the tap, and immediately before
				// it, so a call that gets a tap is a call that has somewhere to
				// write. A call with a bot phase already has its actor — Start is
				// idempotent — and a call without one gets it here.
				//
				// A bot call anchored at its INVITE instead, and keeps the
				// actor it made then.
				if c.transcripts != nil {
					c.transcripts.Start(callID, call.CallType, anchor)
				}
				c.taps.Attach(callID, &agentID, &partyID, channelID, call.Language)
			}
		}
	})
}

// merge folds one call into another: parties and facts move, channels rebind,
// and the absorbed call retires without ever reaching the ledger.
func (c *Coordinator) merge(ctx context.Context, keep, absorb uuid.UUID) {
	var moved, live []*Party
	var movedStays []QueueFacts
	var movedBot BotShare
	var movedUserData map[string]any
	var movedData UserDataChange
	var movedTransfers map[string]transferClaim
	var movedIsAI, movedIsRecordingStarted bool
	_ = c.registry.Do(absorb, func(call *Call) {
		moved = append(moved, call.Parties...)
		for _, p := range moved {
			if p.AgentID != nil && p.State != PartyReleased {
				live = append(live, p)
			}
		}
		movedStays = slices.Clone(call.QueueStays)
		movedBot = call.Bot
		movedUserData = call.UserData
		movedTransfers = maps.Clone(call.transfers)
		movedIsAI = call.IsAI
		movedIsRecordingStarted = call.IsRecordingStarted
	})

	err := c.registry.do(keep, func(a *actor) {
		call := a.call
		for _, p := range moved {
			if call.PartyByChannel(p.ChannelID) != nil {
				continue
			}
			call.Parties = append(call.Parties, p)
		}
		// Facts recorded on the absorbed half move with it. Every queue
		// stay does, beside the kept half's own (#283).
		call.MergeQueueStays(movedStays)
		call.Bot.Merge(movedBot)
		call.IsAI = call.IsAI || movedIsAI
		// The switch announced RECORD_START to the absorbed half once; a row
		// the kept call already has is marked under the id that survives.
		if movedIsRecordingStarted {
			a.recordingStarted()
		}
		// A transfer on its way moves with its leg, or a second one could be
		// sent the moment the leg changed calls.
		for channelID, claim := range movedTransfers {
			if _, held := call.transfers[channelID]; held {
				continue
			}
			if call.transfers == nil {
				call.transfers = map[string]transferClaim{}
			}
			call.transfers[channelID] = claim
		}
		// The business data too. It moved with everything else or it did not
		// move at all, and which of two calls is kept depends on which leg the
		// switch announced first — so leaving it behind would lose a caller's
		// order number on some calls and not others, for a reason nobody
		// could see. Merge rather than replace: the kept call's own data is
		// not somebody else's to overwrite.
		movedData = a.mergeUserData(movedUserData)
		// One conversation has one originator: the earliest inbound leg.
		// Both provisional calls named their own first leg the originator,
		// and keeping two makes the CDR's from-number a coin toss.
		normalizeOriginator(call)
	})
	if err != nil {
		return
	}
	// Two calls each within the bound can merge to twice it, so a drop here is
	// no sign something upstream failed to check. It is still worth saying
	// loudly: business data the caller gave one half of the conversation is
	// not on the half that survived, and no request is left to be told so.
	if len(movedData.Dropped) > 0 {
		slog.WarnContext(ctx, "business data did not survive two calls becoming one",
			"keptCallId", keep, "absorbedCallId", absorb,
			"droppedKeys", movedData.Dropped, "maxKeys", UserDataMaxKeys)
	}
	for _, p := range moved {
		if err := c.registry.BindChannel(p.ChannelID, keep); err != nil {
			slog.WarnContext(ctx, "cannot rebind channel", "channelId", p.ChannelID, "error", err)
		}
	}
	c.registry.Retire(absorb)
	// The roster names the call an agent is on, and a supervisor listens in by
	// that id. Not for a leg that has ended: nothing would take the agent off
	// the call again.
	for _, p := range live {
		c.agents.SetOnCall(ctx, *p.AgentID, true, keep, p.ChannelID)
	}
	c.announceMerge(ctx, keep, moved)
	slog.DebugContext(ctx, "calls merged", "callId", keep, "absorbed", absorb)
}

// announceMerge tells the agents whose legs just moved that their call has a
// different identity now.
//
// A merge is the one thing that changes a live call's id under a client that
// is already holding it. The absorbed call is retired without a word, and what
// the merge does publish is addressed to the kept call — which an agent whose
// leg just moved does not yet know they are on — so their cockpit keeps the id
// it last read, which is the dead one (observed live 2026-08-18).
//
// PARTY_CHANGED because that is what happened: the party is the same, the call
// it belongs to is not. Scoped to the agent on the moved leg, who is the only
// one holding a stale id.
func (c *Coordinator) announceMerge(ctx context.Context, keep uuid.UUID, moved []*Party) {
	var (
		callType events.CallType
		userData map[string]any
		queueID  *uuid.UUID
		involved events.Involved
	)
	if err := c.registry.Do(keep, func(call *Call) {
		callType, userData, queueID = call.CallType, call.UserData, call.CurrentQueue().QueueID
		involved = call.Involved()
	}); err != nil {
		return
	}
	for _, p := range moved {
		if p.AgentID == nil {
			continue
		}
		partyID, agentID := p.PartyID, *p.AgentID
		c.publish(ctx, events.Event{
			Type:     events.TypePartyChanged,
			CallID:   &keep,
			CallType: callType,
			PartyID:  &partyID,
			AgentID:  &agentID,
			QueueID:  queueID,
			UserData: userData,
			Payload:  map[string]any{"reason": "CALL_MERGED"},
		}, events.Scope{AgentIDs: []uuid.UUID{agentID}, Involved: involved})
	}
}

// offerToAgent announces a queued call on the chosen agent's screen, before
// their phone has even been dialled. The agent name was resolved once in
// Handle, for this event and its queue_events row alike.
func (c *Coordinator) offerToAgent(ctx context.Context, ev SwitchEvent, agentID uuid.UUID, isKnownAgent bool) {
	if !isKnownAgent {
		return
	}
	callID, known := c.registry.CallForChannel(ev.MemberChannelID)
	if !known {
		return
	}

	var (
		callType events.CallType
		userData map[string]any
		queueID  *uuid.UUID
		ani      string
	)
	_ = c.registry.Do(callID, func(call *Call) {
		callType, userData, queueID = call.CallType, call.UserData, call.CurrentQueue().QueueID
		if o := call.Originator(); o != nil {
			ani = o.Number
		}
	})

	c.publish(ctx, events.Event{
		Type:     events.TypeQueueAgentOffered,
		CallID:   &callID,
		CallType: callType,
		AgentID:  &agentID,
		QueueID:  queueID,
		UserData: userData,
		Payload: map[string]any{
			"queue":      ev.Queue,
			"fromNumber": ani,
		},
	}, events.Scope{AgentIDs: []uuid.UUID{agentID}})
}

// agentLegEnded reports which agent, if any, owned a leg, and what became of
// it. Nil when the leg was nobody's, or had already ended: a reconnect infers a
// hangup for every bound leg the switch no longer has, and a real one can follow
// an inferred one, and neither is news about the agent (#1017).
func (c *Coordinator) agentLegEnded(ev SwitchEvent) *endedLeg {
	callID, ok := c.registry.CallForChannel(ev.ChannelID)
	if !ok {
		return nil
	}
	var ended *endedLeg
	_ = c.registry.Do(callID, func(call *Call) {
		p := call.PartyByChannel(ev.ChannelID)
		if p == nil || p.AgentID == nil || !p.IsActive() {
			return
		}
		p.HasAfterCallWork = owesAfterCallWork(call.Snapshot(), p, ev.OccurredAt)
		ended = &endedLeg{
			agentID:           *p.AgentID,
			callID:            call.CallID,
			partyID:           p.PartyID,
			owesAfterCallWork: p.HasAfterCallWork,
		}
	})
	return ended
}

// placerOwing is the agent who placed the call of a leg, when they have left it
// and the leg's answer is what leaves them after-call work; nil otherwise.
func (c *Coordinator) placerOwing(answer SwitchEvent) *endedLeg {
	callID, ok := c.registry.CallForChannel(answer.ChannelID)
	if !ok {
		return nil
	}
	var placer *endedLeg
	err := c.registry.Do(callID, func(call *Call) {
		p := call.Originator()
		if p == nil || p.AgentID == nil || p.IsActive() || p.HasAfterCallWork {
			return
		}
		// The switch's own time of the answer. The call may have a later one, a
		// bridge to whoever took the customer over.
		snap := call.Snapshot()
		for i := range snap.Parties {
			if snap.Parties[i].ChannelID == answer.ChannelID {
				snap.Parties[i].AnsweredAt = &answer.OccurredAt
			}
		}
		if !owesAfterCallWork(snap, p, p.ReleasedAt) {
			return
		}
		p.HasAfterCallWork = true
		placer = &endedLeg{agentID: *p.AgentID, callID: call.CallID, partyID: p.PartyID}
	})
	if err != nil {
		return nil // the call is ending: its actor may still run the question
	}
	return placer
}

//
// Call control. Each operation acts on the caller's own leg or the agent's,
// whichever the request means, and never on a leg the caller has no part in.
//

// Answer picks up an agent's ringing leg through remote phone control.
func (c *Coordinator) Answer(ctx context.Context, callID, agentID uuid.UUID) error {
	channelID, err := c.agentChannel(callID, agentID)
	if err != nil {
		return err
	}
	return c.adapter.Answer(channelID)
}

// Hold and Retrieve drive the agent's own phone.
func (c *Coordinator) Hold(ctx context.Context, callID, agentID uuid.UUID) error {
	channelID, err := c.handledChannel(callID, agentID)
	if err != nil {
		return err
	}
	return c.adapter.Hold(channelID)
}

func (c *Coordinator) Retrieve(ctx context.Context, callID, agentID uuid.UUID) error {
	channelID, err := c.handledChannel(callID, agentID)
	if err != nil {
		return err
	}
	return c.adapter.Retrieve(channelID)
}

// Mute and Unmute silence the agent's own microphone at the switch.
//
// The flag is recorded only after the switch accepts the command, so a failed
// mute never leaves the cockpit claiming the agent is silent when they are
// not. PARTY_CHANGED then carries the new state to every screen watching.
//
// A command the switch did not confirm may still run, so the flag is then read
// back from the switch (checkMute).
func (c *Coordinator) Mute(ctx context.Context, callID, agentID uuid.UUID) error {
	return c.setMuted(ctx, callID, agentID, true)
}

func (c *Coordinator) Unmute(ctx context.Context, callID, agentID uuid.UUID) error {
	return c.setMuted(ctx, callID, agentID, false)
}

func (c *Coordinator) setMuted(ctx context.Context, callID, agentID uuid.UUID, muted bool) error {
	channelID, err := c.agentChannel(callID, agentID)
	if err != nil {
		return err
	}
	isAnswered := false
	if err := c.registry.Do(callID, func(call *Call) {
		if p := call.PartyByChannel(channelID); p != nil {
			isAnswered = p.State == PartyTalking || p.State == PartyHeld
			if isAnswered || !muted {
				p.muteSteps++
			}
		}
	}); err != nil {
		return err
	}
	if muted && !isAnswered {
		return ErrLegNotAnswered
	}
	if muted {
		err = c.adapter.MuteLeg(channelID)
	} else {
		err = c.adapter.UnmuteLeg(channelID)
	}
	recordErr := c.recordMuted(ctx, callID, channelID, func(p *Party) bool {
		p.muteSteps++
		if err == nil {
			p.IsMuted = muted
		}
		return err == nil
	})
	if errors.Is(err, esl.ErrTimeout) {
		// The switch runs a link's commands in order, so its answer to a read
		// sent now is the state after this command. Each try waits out the
		// command timeout; a link that drops ends them, and the next connect
		// reads the leg (AdoptLiveChannels).
		go func(ctx context.Context) {
			for errors.Is(c.checkMute(ctx, channelID), esl.ErrTimeout) {
			}
			if muted {
				c.keepHeardOn(ctx, channelID)
			}
		}(context.WithoutCancel(ctx))
	}
	if err != nil {
		return err
	}
	if muted {
		c.keepHeardOn(ctx, channelID)
	}
	return recordErr
}

// checkMute reads from the switch whether an agent's leg is muted and brings
// the flag in line with it. A reading that a mute or an unmute overlapped is
// thrown away: it may be older than what that command did.
func (c *Coordinator) checkMute(ctx context.Context, channelID string) error {
	callID, ok := c.registry.CallForChannel(channelID)
	if !ok {
		return nil
	}
	isAgents, steps := false, 0
	if err := c.registry.Do(callID, func(call *Call) {
		if p := call.PartyByChannel(channelID); p != nil && p.IsActive() && p.AgentID != nil {
			isAgents, steps = true, p.muteSteps
		}
	}); err != nil || !isAgents {
		return nil // over, or a leg nobody can mute
	}
	isMuted, err := c.adapter.IsLegMuted(channelID)
	if err != nil {
		slog.WarnContext(ctx, "could not read whether an agent's leg is muted",
			"channelId", channelID, "callId", callID, "error", err)
		return err
	}
	_ = c.recordMuted(ctx, callID, channelID, func(p *Party) bool {
		if p.muteSteps != steps || !p.IsActive() || p.IsMuted == isMuted {
			return false
		}
		p.IsMuted = isMuted
		return true
	})
	return nil
}

// recordMuted lets change act on the mute of a leg, and announces the flag to
// every screen watching when change says so.
func (c *Coordinator) recordMuted(ctx context.Context, callID uuid.UUID, channelID string,
	change func(*Party) bool) error {
	var (
		isChanged bool
		ev        events.Event
		scope     events.Scope
	)
	if err := c.registry.Do(callID, func(call *Call) {
		p := call.PartyByChannel(channelID)
		if p == nil || !change(p) {
			return
		}
		isChanged = true
		partyID := p.PartyID
		ev = events.Event{
			Type:     events.TypePartyChanged,
			CallID:   &callID,
			CallType: call.CallType,
			PartyID:  &partyID,
			AgentID:  p.AgentID,
			QueueID:  call.CurrentQueue().QueueID,
			UserData: call.UserData,
			Payload:  map[string]any{"isMuted": p.IsMuted},
		}
		scope.Involved = call.Involved()
		if p.AgentID != nil {
			scope.AgentIDs = []uuid.UUID{*p.AgentID}
		}
	}); err != nil {
		return err
	}
	if isChanged {
		c.publish(ctx, ev, scope)
	}
	return nil
}

// SendDTMF emits tones towards the far end of the conversation.
//
// The digits go to the other party's leg, not the agent's: the point is that
// whatever the caller is connected to — an IVR, a bank's menu — hears them.
// Sent at the agent's own leg they would only beep in the agent's ear.
func (c *Coordinator) SendDTMF(ctx context.Context, callID, agentID uuid.UUID, digits string) error {
	if !isDTMF(digits) {
		return fmt.Errorf("%w: %q", ErrInvalidDTMF, digits)
	}
	// Being on the call at all is the permission check; without it any agent
	// could push tones into any conversation.
	if _, err := c.agentChannel(callID, agentID); err != nil {
		return err
	}

	var farEnd string
	if err := c.registry.Do(callID, func(call *Call) {
		for _, p := range call.Parties {
			if p.IsActive() && (p.AgentID == nil || *p.AgentID != agentID) {
				farEnd = p.ChannelID
				return
			}
		}
	}); err != nil {
		return err
	}
	if farEnd == "" {
		return ErrNotCallParty
	}
	return c.adapter.SendDTMF(farEnd, digits)
}

// PatchUserData merges business data into a call an agent is on, and reports
// the result along with what moved.
//
// The membership check and the patch are one visit to the actor. Split, an
// agent whose leg ended in between would write to a call they had already left
// — and the check is the whole of the authority here, because a call id in a
// path is not one.
func (c *Coordinator) PatchUserData(callID, agentID uuid.UUID, patch map[string]any) (
	map[string]any, UserDataChange, error) {

	var (
		result map[string]any
		change UserDataChange
		opErr  error
	)
	if err := c.registry.do(callID, func(a *actor) {
		if !slices.Contains(a.call.AgentIDs(), agentID) {
			opErr = ErrNotCallParty
			return
		}
		if change, opErr = a.patchUserData(patch); opErr != nil {
			return
		}
		result = maps.Clone(a.call.UserData)
	}); err != nil {
		return nil, UserDataChange{}, err
	}
	if opErr != nil {
		return nil, change, opErr
	}
	return result, change, nil
}

// isDestination reports whether a transfer may be sent to s: an extension, a
// queue's extension or a number, which is 1 to 20 digits with an optional
// leading "+". The contract's TransferRequest.destination says the same.
func isDestination(s string) bool {
	digits := strings.TrimPrefix(s, "+")
	if digits == "" || len(digits) > 20 {
		return false
	}
	for _, r := range digits {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// isDTMF reports whether every character is a tone the DTMF alphabet has.
func isDTMF(digits string) bool {
	if digits == "" || len(digits) > 32 {
		return false
	}
	for _, r := range digits {
		switch {
		case r >= '0' && r <= '9', r == '*', r == '#',
			r >= 'A' && r <= 'D', r >= 'a' && r <= 'd':
		default:
			return false
		}
	}
	return true
}

// Hangup ends the agent's leg, which ends the conversation for them.
//
// The cause is the leg's own to name (Party.HangupCause): declining a ringing
// call, cancelling one they placed and hanging up a conversation are three
// different things, and the switch treats them differently. It is read from
// the leg's state rather than from anything the request said — the cockpit
// knows whether its button says "decline" or "hang up", but a client is not
// the authority on what the switch saw.
func (c *Coordinator) Hangup(ctx context.Context, callID, agentID uuid.UUID) error {
	channelID, cause, err := c.agentLegAndCause(callID, agentID)
	if err != nil {
		return err
	}
	return c.adapter.Hangup(channelID, cause)
}

// EndCall ends a call for a caller who has no leg of their own to leave, by
// hanging up the leg at the extension.
//
// Not the same operation as Hangup with a different argument. An agent hangs up
// *their leg*, named by who they are; somebody with no leg has nobody to name,
// so the leg is found by the call instead. What follows is identical either
// way — the bridge collapses and the switch releases the far end, exactly as
// when the person at that phone hangs up. One kill, no bookkeeping about the
// other end.
func (c *Coordinator) EndCall(ctx context.Context, callID uuid.UUID) error {
	var channelID, cause string
	if err := c.registry.Do(callID, func(call *Call) {
		for _, p := range call.Parties {
			if p.IsActive() && p.ChannelID != "" && p.ExtensionNumber != "" {
				channelID, cause = p.ChannelID, p.HangupCause()
				return
			}
		}
	}); err != nil {
		return err
	}
	if channelID == "" {
		return ErrNoExtensionLeg
	}
	slog.InfoContext(ctx, "ending a call at its extension leg",
		"callId", callID, "channelId", channelID, "cause", cause)
	return c.adapter.Hangup(channelID, cause)
}

// agentLegAndCause finds the agent's leg and the cause its ending deserves, in
// one visit: the state that decides the cause is the state the leg is in now.
func (c *Coordinator) agentLegAndCause(callID, agentID uuid.UUID) (string, string, error) {
	var channelID, cause string
	err := c.registry.Do(callID, func(call *Call) {
		for _, p := range call.Parties {
			if p.IsActive() && p.AgentID != nil && *p.AgentID == agentID {
				channelID, cause = p.ChannelID, p.HangupCause()
				return
			}
		}
	})
	if err != nil {
		return "", "", err
	}
	if channelID == "" {
		return "", "", ErrNoAgentLeg
	}
	return channelID, cause, nil
}

// Transfer sends the caller to another extension or queue and drops the agent
// out of the conversation.
func (c *Coordinator) Transfer(ctx context.Context, callID, agentID uuid.UUID, destination string) error {
	if strings.TrimSpace(destination) == "" {
		return fmt.Errorf("transfer destination is required")
	}
	if !isDestination(destination) {
		return fmt.Errorf("%w: %q", ErrInvalidDestination, destination)
	}
	// The caller is the leg that must survive the transfer. The requesting
	// agent's own live leg is the permission: the caller's leg is somebody
	// else's, so without it any agent who knew a call id could move a
	// colleague's customer away from them (#239).
	var callerChannel string
	var callType events.CallType
	var isOnCall bool
	err := c.registry.Do(callID, func(call *Call) {
		callType = call.CallType
		for _, p := range call.Parties {
			if !p.IsActive() {
				continue
			}
			switch {
			case p.AgentID == nil:
				if callerChannel == "" {
					callerChannel = p.ChannelID
				}
			case *p.AgentID == agentID:
				isOnCall = true
			}
		}
	})
	if err != nil {
		return err
	}
	if callType == events.CallTypeInternal {
		return ErrNotForCallType
	}
	if !isOnCall || callerChannel == "" {
		return ErrNotCallParty
	}
	// No context named here: the adapter knows the one this deployment runs.
	//
	// One transfer of the caller at a time (transfer.go): a second request
	// while the switch has not confirmed the first is ErrTransferInFlight.
	return c.sendTransfer(ctx, callID, callerChannel, destination, "")
}

// CallsForAgent returns the live calls an agent is part of.
// The agent's leg has to still be on the call. Having once had one is not the
// same thing: after a transfer the agent's leg is released and the
// conversation belongs to somebody else.
//
// In the order the calls reached the agent: by the start of the agent's own
// live leg, then by call id. The pages show the first one, so a call offered
// later must not take the place of the one the agent is on (#1091). Not by the
// call's own start: a caller who waited in a queue is on an older call than one
// the agent placed meanwhile.
func (c *Coordinator) CallsForAgent(agentID uuid.UUID) []Snapshot {
	var out []Snapshot
	reachedAt := map[uuid.UUID]time.Time{}
	for _, snap := range c.registry.SnapshotAll() {
		for _, p := range snap.Parties {
			if p.AgentID != nil && *p.AgentID == agentID && p.IsActive() {
				out = append(out, snap)
				reachedAt[snap.CallID] = p.CreatedAt
				break
			}
		}
	}
	slices.SortFunc(out, func(a, b Snapshot) int {
		return cmp.Or(reachedAt[a.CallID].Compare(reachedAt[b.CallID]),
			bytes.Compare(a.CallID[:], b.CallID[:]))
	})
	return out
}

// Monitor attaches a supervisor's phone to an agent's live leg on a call:
// LISTEN, WHISPER or BARGE (Adapter.Eavesdrop). The agent must still hold a
// leg on the call — ErrNoAgentLeg otherwise, which is what "not on a call"
// looks like from here.
//
// The supervisor's leg is deliberately not a party: it carries no call id,
// the coordinator ignores its events (isObserverLeg) and it is on no call and
// in no CDR. Who listened to whom is the audit log's; how it stands is the
// supervisor's own state (Monitoring).
func (c *Coordinator) Monitor(ctx context.Context, callID, agentID, supervisorID uuid.UUID, supervisorExtension, mode string) error {
	// A supervisor has one phone, so they hold one monitoring leg. Changing
	// mode is a new eavesdrop — the flags are read once, when the application
	// starts — and two legs at one handset would mean the second never
	// answers, or answers over the first. Ending the old one is what "switch
	// to whisper" means, and it is done here rather than left to the
	// supervisor hanging up their own phone first.
	//
	// The request takes the state before it sends anything, so another request
	// or a leave that comes while the switch answers finds it there.
	o := &observerOriginate{
		callID: callID, agentID: agentID, supervisorID: supervisorID, mode: mode,
		extension: supervisorExtension,
	}
	ended, err := c.beginMonitoring(ctx, o)
	if err != nil {
		return err
	}
	for legID, extension := range ended {
		c.endObserverLeg(ctx, extension, legID)
	}
	// The error is the first send's only. What the switch then does with the
	// originate arrives later as its BACKGROUND_JOB (HandleJob), after this
	// request has been answered.
	return c.originateObserver(ctx, o)
}

// EndMonitoring ends the monitoring leg of a person who signs out, at whichever
// phone it was raised, and drops a retry still waiting to raise one: the leg is
// an established dialog, which neither the presence sign-out nor the revoked
// phone credential ends, and it would otherwise carry the call to a signed-out
// phone until the call ended (#203). Only their own leg is touched, never
// another supervisor's or a call the phone is a party to. The state goes at
// once. The kill is sent from a timer's goroutine, so the sign-out does not wait
// for the switch; what the switch refuses is logged by EndLeg, and a leg it
// could not be told to end is remembered (takeObserver).
func (c *Coordinator) EndMonitoring(ctx context.Context, supervisorID uuid.UUID) {
	c.observerMu.Lock()
	defer c.observerMu.Unlock()
	o := c.monitoring[supervisorID]
	if o == nil {
		return
	}
	if c.observers[o.extension] == o.legID {
		if legID, _ := c.takeObserver(ctx, o.extension); legID != "" {
			c.killReleased(ctx, legID)
		}
	} else if o.legID != "" && o.state != MonitoringStateFailed && !o.isPausing {
		// A reconcile found another supervisor's leg at the same phone, which
		// is held in place of this one. Both are up.
		c.endSurplusLeg(ctx, o)
	}
	c.dropMonitoring(ctx, o)
}

// endObserverLeg hangs up a monitoring leg that has been released. One the
// supervisor already hung up is gone from the switch, and the refusal is
// ignored.
func (c *Coordinator) endObserverLeg(ctx context.Context, extension, channelID string) {
	slog.InfoContext(ctx, "ending the supervisor's monitoring leg",
		"extension", extension, "channelId", channelID)
	EndLeg(observerKiller{c.adapter, c}, c.after, LegEnding{
		ChannelID: channelID,
		Cause:     "NORMAL_CLEARING",
		What:      "the monitoring leg",
		Attrs:     []any{"extension", extension},
	}, slog.Default())
}

// AllCalls returns every live call, for supervision.
func (c *Coordinator) AllCalls() []Snapshot { return c.registry.SnapshotAll() }

// handledChannel is agentChannel for the operations that only make sense on a
// call somebody is handling. An internal call is refused before the switch is
// touched, so an agent is told no rather than shown a control that half works.
func (c *Coordinator) handledChannel(callID, agentID uuid.UUID) (string, error) {
	var callType events.CallType
	if err := c.registry.Do(callID, func(call *Call) { callType = call.CallType }); err != nil {
		return "", err
	}
	if callType == events.CallTypeInternal {
		return "", ErrNotForCallType
	}
	return c.agentChannel(callID, agentID)
}

func (c *Coordinator) agentChannel(callID, agentID uuid.UUID) (string, error) {
	var channelID string
	err := c.registry.Do(callID, func(call *Call) {
		for _, p := range call.Parties {
			if p.IsActive() && p.AgentID != nil && *p.AgentID == agentID {
				channelID = p.ChannelID
				return
			}
		}
	})
	if err != nil {
		return "", err
	}
	if channelID == "" {
		return "", ErrNoAgentLeg
	}
	return channelID, nil
}

// managedExtensionOf reports the extension a leg is at, when the leg says so
// itself.
//
// Two places stamp it and both mean the same thing. Our own originate sets
// aicc_extension because an originated leg gets no directory lookup and would
// otherwise not say who placed it (`outbound.go`); the directory sets it on a
// phone's own INVITE (`aicc_xml.lua`). Either way it is this platform saying
// "this leg is at a phone we manage" — a fact about the phone, true whether or
// not anybody is signed in at it, which is exactly what presence cannot say.
//
// A leg the switch raises *towards* one of our phones carries neither stamp:
// directory variables reach the channels a user raises, never the ones raised
// at them (measured; aicc_track.lua). What it carries instead is dialed_user,
// which the user endpoint (mod_dptools user_outgoing_channel) writes on the new
// leg only after the directory returned that user, as the user's own id. Our
// directory is luacc.directory, served by aicc_xml.lua; the static fallback
// ships empty (CONF-DEVIATIONS.md), so a leg with dialed_user is a leg the
// switch delivered to one of our extensions — a transfer to 1020, a colleague
// dialled from a phone, a queue offer — whether or not anybody is signed in
// there (#284).
//
// Only on a called leg (isCalledLeg): on a calling leg dialed_user names the
// phone it dialled. A carrier caller whose number resembles an extension has
// neither variable, so it stays at no phone (#105).
//
// Deliberately not a lookup. Asking the agent service would reintroduce the
// dependency this exists to break, and the leg is the more direct witness:
// the directory has already vouched for dialed_user by resolving it, and
// nothing else sets aicc_extension.
func managedExtensionOf(ev SwitchEvent) string {
	if ext := ev.Raw.Variable("aicc_extension"); ext != "" {
		return ext
	}
	if isCalledLeg(ev) {
		return ev.Raw.Variable("dialed_user")
	}
	return ""
}

// isCalledLeg reports whether dialed_user and the destination of a leg name
// the end the leg itself is at: the switch raised it, and it has not called an
// extension since.
//
// The user endpoint writes dialed_user on the *calling* channel as well the
// moment that bridges to user/<extension>. A leg followed live is read at its
// CHANNEL_CREATE, before any bridge of its own; one adopted after a restart is
// read from a dump taken after it (#1202). The direction alone does not tell
// the two apart: the agent's leg of a click-to-dial, and a customer we dialled
// and then transferred to an extension, are outbound and calling. The dialplan
// rule that calls an extension (aicc_internal) exports the calling channel's id
// as aicc_parent_channel, so the calling leg is the one that carries its own.
func isCalledLeg(ev SwitchEvent) bool {
	return ev.Direction == DirectionOutbound && ev.Raw.Variable("aicc_parent_channel") != ev.ChannelID
}

// agentForLeg reports whether a new leg belongs to a signed-in agent, and to
// which one.
//
// An inbound leg belongs to an agent only through what our own switch stamped
// on it: aicc_extension (an authenticated phone's own INVITE, stamped by the
// directory). Its ANI never decides. A carrier chooses the caller id, and a
// caller whose number matches a signed-in extension is a customer at no phone
// of ours, not the agent at that extension (#110). This holds in every dialplan
// context, not only public.
//
// An agent owns one extension, so a leg belongs to whoever is sitting at the
// end the leg is at — and which end that is depends on who raised it. The
// switch dialled an outbound leg *to* somebody; an inbound leg came *from*
// somebody. Reading the destination either way hands a caller's own leg to
// the person they dialled: both legs of an internal call then carry the same
// agent id, the cockpit takes whichever party comes first, and the one being
// rung is shown their caller's leg — "Calling out", dialling, on the screen of
// somebody whose phone is ringing (owner-reported 2026-08-22, live). So only
// a called leg (isCalledLeg) matches on dialed_user and its destination.
//
// The dialled number is not a reliable key either. A browser softphone
// registers with a random contact user, so a leg dialled at user/1001 arrives
// with a destination like "hbp99nv8" and only the directory's own dialed_user
// still carries the extension. The extension returned is the one it matched
// on, which is what the agent's screen is told it is being rung at — never
// the registration token.
func (c *Coordinator) agentForLeg(ctx context.Context, ev SwitchEvent) (agentID uuid.UUID, extension string, ok bool) {
	if c.agents == nil {
		return uuid.Nil, "", false
	}
	candidates := []string{ev.Raw.Variable("aicc_extension")}
	if isCalledLeg(ev) {
		candidates = []string{
			ev.Raw.Variable("dialed_user"),
			ev.Raw.Variable("aicc_extension"),
			ev.DestinationNumber,
		}
	}
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		if agentID, ok := c.agents.AgentAtExtension(ctx, candidate); ok {
			return agentID, candidate, true
		}
	}
	return uuid.Nil, "", false
}

// isMintedID reports whether a call's identity was minted by the dialplan.
func (c *Coordinator) isMintedID(callID uuid.UUID) bool {
	isMinted := false
	_ = c.registry.Do(callID, func(call *Call) { isMinted = call.IsMintedID })
	return isMinted
}

// normalizeOriginator leaves exactly one originator: the earliest leg that
// holds the role. Later claimants become targets.
func normalizeOriginator(call *Call) {
	var earliest *Party
	for _, p := range call.Parties {
		if p.Role != RoleOriginator {
			continue
		}
		if earliest == nil || p.CreatedAt.Before(earliest.CreatedAt) {
			earliest = p
		}
	}
	for _, p := range call.Parties {
		if p.Role == RoleOriginator && p != earliest {
			p.Role = RoleTarget
		}
	}
}

// isAgentOnly reports whether every leg of a call belongs to an agent, which
// marks it as the delivery half of a bridge rather than the caller's call.
func (c *Coordinator) isAgentOnly(callID uuid.UUID) bool {
	agentOnly := true
	_ = c.registry.Do(callID, func(call *Call) {
		for _, p := range call.Parties {
			if p.AgentID == nil {
				agentOnly = false
				return
			}
		}
	})
	return agentOnly
}

func (c *Coordinator) publish(ctx context.Context, ev events.Event, scope events.Scope) {
	if c.pub == nil {
		return
	}
	c.pub.Publish(ctx, ev, scope)
}

// callTypeOf classifies a call from the switch's own view of the channel.
func callTypeOf(ev SwitchEvent) events.CallType {
	// Whoever placed the call may already know what it is. The switch cannot
	// tell an extension from a carrier number here — both are simply legs it
	// created outbound — so a stamped type outranks the guess below.
	switch events.CallType(ev.CallTypeHint) {
	case events.CallTypeInbound, events.CallTypeOutbound, events.CallTypeInternal:
		return events.CallType(ev.CallTypeHint)
	}
	// A channel the switch created inbound came from outside; one it created
	// outbound is a call we or the dialplan placed.
	if ev.Direction == DirectionInbound {
		if ev.Context == "public" {
			return events.CallTypeInbound
		}
		return events.CallTypeInternal
	}
	return events.CallTypeOutbound
}

// otherNumber is the address at the far end of an agent's leg, read from the
// leg itself before anything has bridged — which is the only moment an
// unanswered call ever offers.
//
// It is the mirror of legNumber: whichever of the two numbers a leg took for
// its own, the other one belongs to the party it faces. A leg the switch
// delivers to an agent — a queue delivery, or the leg click-to-dial
// originates — is outbound, took the dialled extension for its own, and the
// caller it is bringing is the ANI. A leg an agent's own phone raises is
// inbound, took the ANI for its own, and the far end is where it is headed.
//
// A note for whoever touches click-to-dial: that path works through this
// branch only because Dial() puts the *destination* in the agent leg's
// origination_caller_id_number, so the agent's handset shows who it is
// ringing. Take that display trick away and the ANI here becomes the agent's
// own caller id, silently.
func otherNumber(ev SwitchEvent) string {
	if ev.Direction == DirectionInbound {
		return ev.DestinationNumber
	}
	return ev.ANI
}

// legNumber is the address of this leg: the caller's number for an inbound
// originator, the dialled extension for a leg being delivered. The directory's
// dialed_user is preferred because a browser softphone's destination is a
// random contact user rather than an extension.
func legNumber(ev SwitchEvent) string {
	if ev.Direction == DirectionInbound {
		return ev.ANI
	}
	if !isCalledLeg(ev) {
		// On a calling leg dialed_user and the destination name the callee
		// once it has bridged to user/<extension> (#1202). The leg's own
		// number is the managed phone it is at (click-to-dial's aicc_extension)
		// or the number the call was for (aicc_destination, stamped by the
		// placement and exported to the customer's leg), falling back to its
		// ANI when neither is there.
		if ext := ev.Raw.Variable("aicc_extension"); ext != "" {
			return ext
		}
		if destination := ev.Raw.Variable("aicc_destination"); destination != "" {
			return destination
		}
		if to := ev.Raw.Variable(VarPlacedTo); to != "" {
			return to
		}
		return ev.ANI
	}
	if dialed := ev.Raw.Variable("dialed_user"); dialed != "" {
		return dialed
	}
	if ev.DestinationNumber != "" {
		return ev.DestinationNumber
	}
	return ev.ANI
}
