// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/agents"
	"github.com/rasonyang/ai-native-callcenter/internal/aicall"
	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
	"github.com/rasonyang/ai-native-callcenter/internal/config"
	"github.com/rasonyang/ai-native-callcenter/internal/egress"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/httpapi"
	"github.com/rasonyang/ai-native-callcenter/internal/leadjudge"
	"github.com/rasonyang/ai-native-callcenter/internal/obs"
	"github.com/rasonyang/ai-native-callcenter/internal/phonenum"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
	"github.com/rasonyang/ai-native-callcenter/internal/provider/ratemeter"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
	"github.com/rasonyang/ai-native-callcenter/internal/textllm"
	"github.com/rasonyang/ai-native-callcenter/internal/transcript"
	"github.com/rasonyang/ai-native-callcenter/internal/voice"
	"github.com/rasonyang/ai-native-callcenter/internal/wrapupdraft"
)

// The parts of the running system, as the composition uses them.
//
// Interfaces rather than the concrete services, and narrow ones, because the
// point of this file is to be able to hand the composition fakes and see what
// it did to them. A connection that is only made in run() is a connection
// nothing can observe: it compiles whether or not it is there, no test names
// it, and CI is green with it deleted.
type switchWiring interface {
	AttachTaps(telephony.Tapper)
	AttachCDR(*telephony.CDRAssembler)
	AttachAudiences(telephony.Audiences)
	AttachTranscripts(telephony.TranscriptStarter)
	AttachQueues(telephony.QueueCatalog)
	ReconcileWaiting(ctx context.Context)
}

type presenceWiring interface {
	AttachStaffing(agents.Staffing)
	AttachWrapUps(agents.WrapUpLedger)
	AttachDrafter(agents.WrapUpDrafter)
	SyncSwitch(ctx context.Context, only []uuid.UUID) ([]agents.AgentSync, error)
	ReleaseAgentsWithoutPhones(ctx context.Context)
	ObserveDevice(ctx context.Context, extensionNumber string, signal agents.DeviceSignal)
	// NoteDevice records a phone without mirroring it, for the pass that has
	// to happen before presence is sent to the switch.
	NoteDevice(ctx context.Context, extensionNumber string, isRegistered, isInService bool) error
	// BeginPhoneSweep, before the switch is asked for its registrations, and
	// NoteMissingPhones, after, record the phones it no longer has. The ones
	// returned are announced with AnnounceMissingPhone.
	BeginPhoneSweep(ctx context.Context) (time.Time, error)
	NoteMissingPhones(ctx context.Context, since time.Time, listed []string) ([]string, error)
	AnnounceMissingPhone(ctx context.Context, extensionNumber string)
}

// staffingWiring is the catalog in its two roles: the thing agent presence
// reconciles staffing through, and the thing a reconnect rebuilds tiers with.
type staffingWiring interface {
	agents.Staffing
	SyncTiers(ctx context.Context, only []string) (map[string]error, error)
}

type connectHook interface {
	OnConnect(fn func(context.Context))
	// OnLost fires when the connection to the switch drops. Both halves are
	// needed to say anything useful about the link: an event that only ever
	// reports coming back cannot tell a reconnect from a first start.
	OnLost(fn func())
}

// composition is the connections between the parts, in one place that can be
// driven without a database, a switch or a listening socket.
//
// It holds no construction: run() builds the parts, this joins them. Taps is
// nil when transcription is disabled.
type composition struct {
	Registry    *telephony.Registry
	Coordinator switchWiring
	Agents      presenceWiring
	Catalog     staffingWiring
	Link        connectHook
	// SwitchSync mirrors the agents and tiers on every connect, and goes on
	// until the switch holds them all.
	SwitchSync *switchSync
	CDR        *telephony.CDRAssembler
	Queues     telephony.QueueCatalog
	WrapUps    agents.WrapUpLedger
	// Drafter writes the AI draft of a wrap-up. Nil when the text model is not
	// configured or live transcription is off.
	Drafter     agents.WrapUpDrafter
	Transcripts transcriptRegistry
	Audiences   telephony.Audiences
	Taps        telephony.Tapper
	// Lines gives back the outbound line a placed call held when the call ends.
	// Nil is allowed.
	Lines         lineReleaser
	Registrations func() ([]telephony.Registration, error)
	Events        systemPublisher
	Log           *slog.Logger
	// Reconcile adopts the channels the switch holds and settles the ones
	// nobody is looking after. It runs on every connect, last: the screens are
	// told the link is up first, and nothing above depends on it.
	Reconcile func(context.Context)
	// SwitchUUID asserts on every connect that the switch mints v7 UUIDs, and
	// forgets the result when the link is lost. Nil is allowed.
	SwitchUUID *switchUUIDCheck
	// BotRTPRange asserts on every connect that the bot's RTP range and the
	// switch's share no port. Nil in tests that do not care.
	BotRTPRange *botRTPRangeCheck
	// Spool probes the recording spool on every connect (S3 backend with a
	// spool, or the FS backend when retention is on). Nil otherwise.
	Spool *spoolCheck
	// CallCaps gives the switch the deployment's maximum call durations on
	// every connect (#637). Nil in tests that do not care.
	CallCaps *switchCallCaps
	// InstanceID compares AICC_INSTANCE_ID with the switch's cc-instance-id on
	// every connect (#1003). Nil when AICC_INSTANCE_ID is unset.
	InstanceID *switchInstanceIDCheck
}

// systemPublisher is the slice of the hub used to announce facts about the
// system rather than about any call.
type systemPublisher interface {
	Publish(ctx context.Context, ev events.Event, scope events.Scope) events.Event
}

// announceLink tells every screen whether the switch is reachable.
//
// Broadcast, not scoped: an agent whose switch has gone cannot take a call,
// place one, or be told why their buttons have stopped working, and that is
// not a fact about any one call or queue.
func (c composition) announceLink(ctx context.Context, isUp bool) {
	if c.Events == nil {
		return
	}
	c.Events.Publish(ctx, events.Event{
		Type:    events.TypeSystemLink,
		Payload: map[string]any{"isUp": isUp},
	}, events.Scope{IsBroadcast: true})
}

// connect makes every connection. Where order is load-bearing, it is stated
// there.
func (c composition) connect() {
	c.Agents.AttachStaffing(c.Catalog)

	c.Agents.AttachWrapUps(c.WrapUps)
	if c.Drafter != nil {
		c.Agents.AttachDrafter(c.Drafter)
	}

	// First: the scripts read the maximum call durations on every call that
	// arrives from now on, so the deployment's own should be there before
	// anything slower runs (#637).
	if c.CallCaps != nil {
		c.Link.OnConnect(c.CallCaps.onConnect)
	}

	// Before onSwitchConnected: that rebuilds the waiting line, which skips the
	// callers queued under any other instance id, so a difference is said first.
	if c.InstanceID != nil {
		c.Link.OnConnect(c.InstanceID.onConnect)
	}

	c.Link.OnConnect(c.onSwitchConnected)
	c.Link.OnLost(c.SwitchSync.onLost)

	c.Link.OnConnect(func(ctx context.Context) { c.announceLink(ctx, true) })
	c.Link.OnLost(func() { c.announceLink(context.Background(), false) })

	// The switch mints the call id of every inbound DID call; it must be a v7.
	if c.SwitchUUID != nil {
		c.Link.OnConnect(c.SwitchUUID.onConnect)
		c.Link.OnLost(c.SwitchUUID.onLost)
	}
	if c.BotRTPRange != nil {
		c.Link.OnConnect(c.BotRTPRange.onConnect)
		c.Link.OnLost(c.BotRTPRange.onLost)
	}
	if c.Spool != nil {
		c.Link.OnConnect(c.Spool.onConnect)
	}

	// What the switch is holding that this process knows nothing about: calls
	// that outlived a restart, and whatever happened while the link was down.
	if c.Reconcile != nil {
		c.Link.OnConnect(c.Reconcile)
	}

	// Who may see a call's live transcript is decided from who is on the call,
	// which only this side knows.
	c.Coordinator.AttachAudiences(c.Audiences)

	// The switch names a queue; every screen names an id, a display name and
	// a target to measure a wait against. Without this the waiting line stays
	// empty and the agent's queue panel has nothing to show.
	c.Coordinator.AttachQueues(c.Queues)

	c.Coordinator.AttachCDR(c.CDR)
	c.Registry.OnRecordingStarted = c.CDR.RecordingStarted
	if c.CallCaps != nil {
		c.Registry.MaxCallSpan = c.CallCaps.longest()
	}
	// After AttachCDR, because that is what sets OnCallFinished: this composes
	// on top of the assembler rather than replacing it.
	c.Registry.OnCallFinished = retireTranscriptWithCall(c.Registry.OnCallFinished, c.Transcripts)

	// A line on a DID is held until the call's last leg is gone, on whichever
	// of the two hooks ends the call: finished (the last party released) or
	// retired (the actor exits, however it ended). Releasing is idempotent.
	if c.Lines != nil {
		c.Registry.OnCallFinished = releaseLinesOnFinish(c.Registry.OnCallFinished, c.Lines)
		c.Registry.OnCallRetired = releaseLinesOnRetire(c.Registry.OnCallRetired, c.Lines)
	}

	if c.Taps != nil {
		c.Coordinator.AttachTaps(c.Taps)
		// Attached with the tap, because the two are one decision: the
		// coordinator opens the actor at the moment it attaches the tap and
		// under the same gates, so a call that is transcribed always has
		// somewhere for the transcript to go. A deployment that turns
		// transcription off has no tap and therefore wants no actor — which is
		// why this is inside the same branch rather than beside it.
		c.Coordinator.AttachTranscripts(transcriptStarter{reg: c.Transcripts})
		c.Registry.OnCallRetired = detachTapsWithCall(c.Registry.OnCallRetired, c.Taps)
	}
}

// onSwitchConnected rebuilds the switch's view of us and ours of it.
//
// In one direction the switch forgot its agents when it restarted and we are
// the source of truth. In the other the switch knows which phones are
// registered, which live events alone never tell us: a phone that registered
// before this process started would otherwise look missing and its agent
// unroutable. An agent the switch knows but has no tier for is not routable
// either — the queue has nobody to offer to and the caller abandons — and
// presence and staffing are both ours, so both are rebuilt here.
//
// Who is waiting is the third such fact. A queue join is announced once; a
// caller who joined while this process was down was announced to nobody, and
// no later event says it again. The switch has been holding them the whole
// time.
func (c composition) onSwitchConnected(ctx context.Context) {
	// The phones first, and quietly. A phone nobody has heard of yet, or that
	// registered while the link was down, reads as unreachable, and an agent
	// who is perfectly fine therefore computes as On Break. Mirroring that before
	// learning better is not a harmless flicker: measured on 2026-08-23, the
	// queue had already begun offering a caller to that agent, this set them
	// On Break mid-delivery, and the caller waited out the queue's no-answer
	// delay — eighty seconds — before anybody was tried again.
	missing, regs, err := c.readPhones(ctx)
	if err != nil {
		// Not fatal — the rest of the reconciliation still has to run, and an
		// agent whose phone we could not ask about is better mirrored from
		// what we know than left off the switch entirely. But a read that
		// failed has told us nothing, whatever it handed back with the error.
		c.Log.WarnContext(ctx, "could not read registrations", "error", err)
	}

	// Only now, and only if we actually heard back, is "this agent's phone is
	// not registered" a fact. An empty list from a switch that answered means
	// no phones are registered and every READY agent is unroutable; an error
	// means we do not know, and signing off the whole room on the strength of
	// one failed ESL command is a far worse answer than leaving presence as it
	// stands until the next connect.
	if err == nil {
		c.Agents.ReleaseAgentsWithoutPhones(ctx)
	}

	var notReady *telephony.NotReadyError
	if err := c.SwitchSync.onConnect(ctx); !errors.As(err, &notReady) {
		// A switch that is not ready would refuse this for every queue; it is
		// asked once the sync gets through.
		c.Coordinator.ReconcileWaiting(ctx)
	}

	// Again, now out loud: the same observations, published this time, so a
	// phone that changed while we were away reaches the screens watching it.
	for _, reg := range regs {
		// Reachability is the whole of what this pass has to say: every
		// endpoint the switch listed is registered by definition, so the
		// question left is whether it is answering, and that is the axis with
		// a name for both answers.
		signal := agents.SignalReachable
		if !reg.IsReachable {
			signal = agents.SignalUnreachable
		}
		c.Agents.ObserveDevice(ctx, reg.Extension, signal)
	}
	for _, extension := range missing {
		c.Agents.AnnounceMissingPhone(ctx, extension)
	}
	c.Log.InfoContext(ctx, "registrations reconciled", "endpoints", len(regs), "missing", len(missing))
}

// The delay before a switch sync that left something undone runs again, doubling
// from the first to the second for as long as the link is up.
const (
	switchSyncBackoffMin = time.Second
	switchSyncBackoffMax = 30 * time.Second
)

// switchSync makes mod_callcenter hold the agents and tiers as the database has
// them, after every connect and every load of the module.
//
// The first pass covers everyone. What it leaves undone runs again, and nothing
// else: the agents and tiers that failed, or all of them when the switch was not
// ready and the pass was given up. There is no last try while the link is up,
// and tiers that become due then are given to the same run. A lost link ends it,
// and so does the next connect or load, which begins anew.
type switchSync struct {
	agents  presenceWiring
	catalog staffingWiring
	log     *slog.Logger

	// lineDue is signalled when a sync gets through after a switch that was not
	// ready, which the connect did not ask who waits. The consumer of the switch
	// events reads the line then: a reading beside it could drop a caller whose
	// join it handles meanwhile.
	lineDue chan struct{}

	// pass is held by the one pass that runs, and never between two tries.
	pass sync.Mutex
	// isLineUnread, under pass, is what lineDue is owed for. It outlives the run
	// that met the switch, as a load of the module may end that one.
	isLineUnread bool

	mu sync.Mutex
	// stop ends the latest run, nil before the first.
	stop context.CancelFunc
	// tiersDue wakes the latest run. Each run has its own: one that has ended
	// must not take the signal from the one after it.
	tiersDue chan struct{}
}

func newSwitchSync(agents presenceWiring, catalog staffingWiring, log *slog.Logger) *switchSync {
	return &switchSync{agents: agents, catalog: catalog, log: log, lineDue: make(chan struct{}, 1)}
}

// unsynced is what a pass left undone.
type unsynced struct {
	// err is why the pass was given up; everything is still to do then.
	err error
	// agents and tiers are what to run again otherwise, and why is the reason
	// for each, by the name to log.
	agents []uuid.UUID
	tiers  []string
	why    map[string]error
}

func (u unsynced) isNone() bool { return u.err == nil && len(u.why) == 0 }

// onConnect makes the first pass before it returns, and leaves what follows to a
// goroutine: the link delivers no event before its connect hooks return. The
// error is why the first pass was given up.
func (s *switchSync) onConnect(ctx context.Context) error {
	ctx, tiersDue := s.supersede(ctx)
	return s.run(ctx, tiersDue)
}

// onCallcenterLoaded returns at once: the goroutine that consumes the switch
// events cannot wait for a pass.
func (s *switchSync) onCallcenterLoaded(ctx context.Context) {
	ctx, tiersDue := s.supersede(ctx)
	go s.run(ctx, tiersDue)
}

// onTiersDue has the run of this link make a try for the tiers that are due in
// the catalog. Without a link there is none, and the next one begins with a full
// pass.
func (s *switchSync) onTiersDue() {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case s.tiersDue <- struct{}{}:
	default:
	}
}

func (s *switchSync) run(ctx context.Context, tiersDue <-chan struct{}) error {
	left := s.try(ctx, unsynced{}, true)
	go s.follow(ctx, tiersDue, left)
	return left.err
}

func (s *switchSync) onLost() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stop != nil {
		s.stop()
	}
}

// supersede ends the run before this one and returns the context of this one,
// and what wakes it.
func (s *switchSync) supersede(ctx context.Context) (context.Context, <-chan struct{}) {
	ctx, stop := context.WithCancel(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stop != nil {
		s.stop()
	}
	s.stop, s.tiersDue = stop, make(chan struct{}, 1)
	return ctx, s.tiersDue
}

// follow tries again what is left, and the tiers that become due, until the run
// ends.
func (s *switchSync) follow(ctx context.Context, tiersDue <-chan struct{}, left unsynced) {
	wait := switchSyncBackoffMin
	for {
		var again <-chan time.Time
		if left.isNone() {
			wait = switchSyncBackoffMin
		} else {
			again = time.After(wait)
		}
		select {
		case <-ctx.Done():
			return
		case <-again:
			wait = min(wait*2, switchSyncBackoffMax)
		case <-tiersDue:
			wait = switchSyncBackoffMin
		}
		left = s.try(ctx, left, false)
	}
}

// try makes one pass over what the last one left, and logs what changed: the
// agents that are newly out of step, and the ones that no longer are. A pass
// that was superseded says nothing and changes nothing.
func (s *switchSync) try(ctx context.Context, last unsynced, isFirst bool) unsynced {
	s.pass.Lock()
	defer s.pass.Unlock()
	if ctx.Err() != nil {
		return last
	}
	left := s.sync(ctx, last, isFirst || last.err != nil)
	var notReady *telephony.NotReadyError
	switch {
	case errors.As(left.err, &notReady):
		s.isLineUnread = true
	case left.err == nil && s.isLineUnread:
		s.isLineUnread = false
		select {
		case s.lineDue <- struct{}{}:
		default:
		}
	}
	if ctx.Err() != nil {
		return last
	}

	switch {
	case left.err != nil && last.err == nil:
		s.log.WarnContext(ctx, "switch sync given up; it runs again while the link is up", "error", left.err)
	case left.err == nil && last.err != nil:
		s.log.InfoContext(ctx, "switch sync done after an earlier one was given up")
	}
	if left.err != nil {
		return left
	}
	var isNew bool
	var reasons, repaired []string
	for _, name := range slices.Sorted(maps.Keys(left.why)) {
		_, isKnown := last.why[name]
		isNew = isNew || !isKnown
		reasons = append(reasons, fmt.Sprintf("%s: %v", name, left.why[name]))
	}
	for _, name := range slices.Sorted(maps.Keys(last.why)) {
		if _, isLeft := left.why[name]; !isLeft {
			repaired = append(repaired, name)
		}
	}
	if isNew {
		s.log.WarnContext(ctx, "agents not synced to the switch; tried again while the link is up",
			"agents", len(reasons), "unsynced", reasons)
	}
	if len(repaired) > 0 {
		s.log.InfoContext(ctx, "agents synced to the switch after a retry", "agents", repaired)
	}
	return left
}

// sync is the pass itself: the agents, then the tiers, which the switch refuses
// for an agent it does not know.
func (s *switchSync) sync(ctx context.Context, last unsynced, isFull bool) unsynced {
	var ids []uuid.UUID
	var names []string
	if !isFull {
		// Never nil, which would be everyone.
		ids = append([]uuid.UUID{}, last.agents...)
		names = append([]string{}, last.tiers...)
	}
	synced, err := s.agents.SyncSwitch(ctx, ids)
	if err != nil {
		return unsynced{err: err}
	}
	left := unsynced{why: map[string]error{}}
	for _, agent := range synced {
		if !isFull {
			names = append(names, agent.Name)
		}
		if agent.Err == nil {
			continue
		}
		left.agents = append(left.agents, agent.AgentID)
		name := agent.Name
		if name == "" {
			name = agent.AgentID.String()
		}
		left.why[name] = agent.Err
	}
	failed, err := s.catalog.SyncTiers(ctx, names)
	if err != nil {
		return unsynced{err: err}
	}
	for name, err := range failed {
		left.tiers = append(left.tiers, name)
		left.why[name] = errors.Join(left.why[name], err)
	}
	return left
}

// readPhones asks the switch which phones are registered and records the
// answer quietly: the ones it lists, and the ones it no longer does, which it
// returns as missing. On an error what is stored of the phones is not the
// switch's word on all of them, and none has been marked missing; regs is then
// what the switch did list, if it answered.
func (c composition) readPhones(ctx context.Context) (missing []string, regs []telephony.Registration, err error) {
	since, err := c.Agents.BeginPhoneSweep(ctx)
	if err != nil {
		return nil, nil, err
	}
	regs, err = c.Registrations()
	if err != nil {
		return nil, nil, err
	}
	listed := make([]string, 0, len(regs))
	for _, reg := range regs {
		if err := c.Agents.NoteDevice(ctx, reg.Extension, true, reg.IsReachable); err != nil {
			return nil, regs, err
		}
		listed = append(listed, reg.Extension)
	}
	missing, err = c.Agents.NoteMissingPhones(ctx, since, listed)
	return missing, regs, err
}

// transcriptRetirer is the part of the transcript registry this file needs.
type transcriptRetirer interface {
	Close(callID uuid.UUID)
}

// transcriptRegistry is the registry as the composition holds it: the
// coordinator opens a call's actor through it, and the call's own end closes it.
type transcriptRegistry interface {
	transcriptRetirer
	For(callID uuid.UUID, callType events.CallType, answeredAt time.Time) *transcript.Actor
}

// transcriptStarter names the coordinator's half of For.
//
// The coordinator says "this call has an agent on it now" and the registry
// turns that into the actor the ingest will look for; neither needs the other's
// vocabulary, which is why the registry's For is not simply renamed. It is
// deliberately paired with the tap in the coordinator rather than wired
// somewhere of its own — see AttachTranscripts.
type transcriptStarter struct{ reg transcriptRegistry }

func (s transcriptStarter) Start(callID uuid.UUID, callType events.CallType, answeredAt time.Time) {
	s.reg.For(callID, callType, answeredAt)
}

// retireTranscriptWithCall composes the call-finished hook so that a call's
// transcript actor is retired when the call is, without displacing whatever
// already listens — the CDR assembler is on that hook first, and a CDR is not
// something to lose in order to free a goroutine.
//
// It is a named function rather than a closure in run() because it is the one
// piece of that wiring with behaviour to get wrong: the ordering, the nil
// predecessor, and the retirement itself. A transcript actor outlives both of
// its producers — the bot's leg ends at the transfer while the human phase
// keeps writing to the same actor — so it is retired with the call and nowhere
// earlier. If it is not retired at all, every call leaves a goroutine and its
// mailbox behind for the life of the process.
func retireTranscriptWithCall(prior func(telephony.Snapshot), transcripts transcriptRetirer) func(telephony.Snapshot) {
	return func(snap telephony.Snapshot) {
		if prior != nil {
			prior(snap)
		}
		transcripts.Close(snap.CallID)
	}
}

// lineReleaser is the part of the outbound service that gives lines back.
type lineReleaser interface {
	CallEnded(callID uuid.UUID)
}

// releaseLinesOnFinish composes the call-finished hook so that a call's
// outbound line is given back, without displacing the CDR writer before it.
func releaseLinesOnFinish(prior func(telephony.Snapshot), lines lineReleaser) func(telephony.Snapshot) {
	return func(snap telephony.Snapshot) {
		if prior != nil {
			prior(snap)
		}
		lines.CallEnded(snap.CallID)
	}
}

// releaseLinesOnRetire is the same for the hook that always runs when a call's
// actor exits, which is the net under a call that never finished.
func releaseLinesOnRetire(prior func(uuid.UUID), lines lineReleaser) func(uuid.UUID) {
	return func(callID uuid.UUID) {
		if prior != nil {
			prior(callID)
		}
		lines.CallEnded(callID)
	}
}

// callTapper is the part of the transcription tap this file needs.
type callTapper interface {
	DetachCall(callID uuid.UUID)
}

// detachTapsWithCall composes the call-retired hook so that a call's media
// taps stop when the call's actor does, without displacing whatever already
// listens.
//
// It is here, and named, for the same reason retireTranscriptWithCall is: it
// is a connection that nothing else would notice was missing. The tap is
// otherwise driven entirely by CHANNEL_UNBRIDGE and CHANNEL_HANGUP, and
// neither event is owed to us — a leg transferred away, an ESL link that
// reconnected across the hangup, a call absorbed into another and retired
// mid-life. Every one of those leaves mod_audio_stream pumping a call's audio
// at an ingest whose transcript actor has been closed, for the life of the
// process, with nothing anywhere reporting a fault.
//
// The hook runs on the call actor's own goroutine as it exits, so the ESL
// round trip delays only that actor's teardown.
func detachTapsWithCall(prior func(uuid.UUID), taps callTapper) func(uuid.UUID) {
	return func(callID uuid.UUID) {
		if prior != nil {
			prior(callID)
		}
		taps.DetachCall(callID)
	}
}

// The two struct literals that assemble a whole subsystem's dependencies are
// assembled here instead, through parameters.
//
// A keyed struct literal may omit any field and still compile, so dropping one
// line disables a dependency silently — httpapi.Deps.Transcripts is how the
// snapshot learns what state transcription is in. Parameters cannot be
// omitted: leaving one out is a compile error, which is a stronger guarantee
// than any test. The reflection tests beside these cover the other half, that
// every field of the result is populated, so a field added to either config
// fails until it is plumbed.

// apiDeps assembles what the HTTP server is given.
func apiDeps(
	authSvc *auth.Service,
	hub *events.Hub,
	agentSvc httpapi.AgentService,
	agentDir httpapi.AgentDirectory,
	calls httpapi.CallService,
	transcripts httpapi.TranscriptStates,
	catalogSvc httpapi.CatalogService,
	contacts httpapi.ContactService,
	dnc httpapi.DNCService,
	testNumbers httpapi.TestNumberService,
	campaigns httpapi.CampaignService,
	ledger *store.LedgerStore,
	flows httpapi.FlowService,
	accounts httpapi.AccountService,
	trunks httpapi.TrunkReader,
	recordings httpapi.RecordingStreamer,
	auditor httpapi.Auditor,
	outboundSvc httpapi.OutboundService,
	webhooks httpapi.WebhookService,
	keys httpapi.KeyService,
	sipSessions httpapi.SIPSessionService,
	postCall httpapi.PostCallTranscriber,
	spa http.Handler,
) httpapi.Deps {
	return httpapi.Deps{
		Auth:        authSvc,
		Hub:         hub,
		Agents:      agentSvc,
		AgentDir:    agentDir,
		Calls:       calls,
		Transcripts: transcripts,
		Catalog:     catalogSvc,
		Contacts:    contacts,
		DNC:         dnc,
		TestNumbers: testNumbers,
		Campaigns:   campaigns,
		Ledger:      ledger,
		Flows:       flows,
		Accounts:    accounts,
		Trunks:      trunks,
		Recordings:  recordings,
		Auditor:     auditor,
		Outbound:    outboundSvc,
		Webhooks:    webhooks,
		Keys:        keys,
		SIPSessions: sipSessions,
		PostCall:    postCall,
		SPA:         spa,
	}
}

// voiceProfile resolves the one provider this deployment's conversations run
// on, with its connection details applied.
//
// A deployment with the AI leg switched off still calls this, and still fails
// on a name nobody recognises: the setting is either meant or a typo, and a
// typo that only surfaces when somebody turns the bot on is a typo that
// surfaces during an incident.
func voiceProfile(cfg config.Config) (provider.Profile, error) {
	transcribeOff := strings.EqualFold(cfg.ProviderTranscribeModel, "off")
	transcribeModel := cfg.ProviderTranscribeModel
	if transcribeOff {
		transcribeModel = ""
	}
	return voiceProviders.profile(cfg.Provider, provider.Override{
		Endpoint:        cfg.ProviderEndpoint,
		Model:           cfg.ProviderModel,
		TranscribeModel: transcribeModel,
		TranscribeOff:   transcribeOff,

		SessionLimit:      cfg.ProviderSessionLimit,
		SessionPeriod:     cfg.ProviderSessionPeriod,
		IsSessionLimitSet: cfg.ProviderSessionLimitFrom != "",
		TokenLimit:        cfg.ProviderTokenLimit,
		TokenPeriod:       cfg.ProviderTokenPeriod,
		IsTokenLimitSet:   cfg.ProviderTokenLimitFrom != "",

		DialTimeout: cfg.ProviderDialTimeout,
	})
}

// providerQuotaSummary says, in one line, the quota this deployment paces
// campaigns by, each limit a count over its period, and where each number came
// from: the profile's default, the deployment's setting, or neither (#604,
// #644). aicc doctor and the startup log print it.
func providerQuotaSummary(cfg config.Config, profile provider.Profile) string {
	describe := func(n int, period time.Duration, from, unit, kind string) string {
		switch {
		case from != "" && n == 0:
			return unit + ": off (" + from + "=0)"
		case from != "":
			return fmt.Sprintf("%s: %d per %s (%s)", unit, n, quotaPeriod(period), from)
		case n > 0:
			return fmt.Sprintf("%s: %d per %s (profile default for %s)", unit, n, quotaPeriod(period), profile.Model)
		default:
			return unit + ": unknown (set AICC_PROVIDER_" + kind + "_LIMIT and AICC_PROVIDER_" + kind +
				"_PERIOD to the account's)"
		}
	}
	return "quota, " +
		describe(profile.SessionLimit, profile.SessionPeriod, cfg.ProviderSessionLimitFrom, "session starts", "SESSION") + ", " +
		describe(profile.TokenLimit, profile.TokenPeriod, cfg.ProviderTokenLimitFrom, "tokens", "TOKEN")
}

// quotaPeriod writes a quota's period the way the settings and the vendors
// state it: 60s rather than 1m0s.
func quotaPeriod(d time.Duration) string {
	if d > 0 && d%time.Second == 0 {
		return fmt.Sprintf("%ds", d/time.Second)
	}
	return d.String()
}

// perMinute is a quota limit as a rate per minute, which is what
// aicc_provider_quota_per_minute publishes whatever period the vendor states
// it over.
func perMinute(limit int, period time.Duration) int {
	if limit <= 0 || period <= 0 {
		return 0
	}
	return int(int64(limit) * int64(time.Minute) / int64(period))
}

// flowPublishRules is what this deployment demands of a flow before it will let
// one answer a call, beyond the flow being loadable.
//
// With the AI leg off there is no demand to make: nothing here answers a call,
// and refusing a flow over the shortcomings of a provider this process will
// never open a session with would be a rule inventing its own reason.
//
// With it on, a flow whose HTTP tools reference a secret this process does not
// have is refused: the tool would fail on every call (issue #286). So is one
// whose global.maxDurationSec is 0 or above AICC_BOT_MAX_CALL_DURATION (#637).
func flowPublishRules(cfg config.Config, profile provider.Profile) []flow.Rule {
	if !cfg.IsBotEnabled {
		return nil
	}
	rules := flowDraftChecks(cfg)
	// No flow may turn its time limit off or set one above what a bot serves
	// on this deployment (#637).
	rules = append(rules, flow.RequireMaxDurationWithin(cfg.BotMaxCallDuration))
	if profile.RequiresTerminalAnnounce {
		rules = append(rules, flow.RequireTerminalAnnounce)
	}
	return rules
}

// flowDraftChecks are the publish rules a saved draft is warned about rather
// than refused for: a secret the operator may set after the draft is written.
func flowDraftChecks(cfg config.Config) []flow.Rule {
	if !cfg.IsBotEnabled {
		return nil
	}
	return []flow.Rule{flow.RequireToolSecrets(os.LookupEnv)}
}

// toolBackend is the one Backend every bot call's HTTP tools go through: the
// deployment's base URL, AICC_TOOL_ALLOWED_HOSTS as the outbound host policy,
// and secrets from the environment.
func toolBackend(cfg config.Config) (*flow.Backend, error) {
	allowed, err := egress.ParseAllowList(cfg.ToolAllowedHosts)
	if err != nil {
		return nil, fmt.Errorf("AICC_TOOL_ALLOWED_HOSTS: %w", err)
	}
	listed := make([]string, 0, len(allowed))
	for _, entry := range allowed {
		listed = append(listed, entry.String())
	}
	slog.Info("http tool outbound host policy",
		"allowedHosts", listed,
		"note", "private and loopback addresses and the AICC_BOT_BACKEND_BASE host need no entry; link-local and unspecified addresses are always refused")
	return flow.NewBackend(cfg.BotBackendBase, flow.WithAllowedHosts(allowed)), nil
}

// botUAS is the AI leg's SIP listener, which starts from the deployment's
// defaults and overrides only what configuration supplies.
//
// In a literal copied from voice.DefaultConfig() by hand, a field left out
// silently becomes the zero value — which for RTPDeadTimeout means the
// dead-media check is off and for RTCPInterval means no reporting at all.
// Overriding a default cannot fail that way.
func botUAS(cfg config.Config, slots *voice.BotSlots) voice.Config {
	uas := voice.DefaultConfig()
	uas.SIPHost = cfg.BotSIPHost
	uas.SIPPort = cfg.BotSIPPort
	// Validated when the configuration was loaded, so a list that does not
	// parse never reaches here.
	uas.AllowedPeers, _ = cfg.BotAllowedPeerPrefixes()
	uas.RTPPortRange = [2]int{cfg.BotRTPPortLow, cfg.BotRTPPortHigh}
	uas.MaxCalls = cfg.BotMaxCalls
	// The counter the outbound originator reserves from; MaxCalls above is
	// only what a UAS without one would build for itself.
	uas.Slots = slots
	uas.RTPDeadTimeout = cfg.BotRTPDeadTimeout
	uas.FirstMediaTimeout = cfg.BotFirstMediaTimeout
	return uas
}

// voiceSessions is how this process opens one conversation with the provider
// this deployment runs, with the client voiceProviders registers for the
// profile's name. It is still just a SessionFactory: the orchestrator keeps its
// own default for the tests that never name a provider, and a test that wants a
// fake still swaps this one out.
//
// Every session is counted here, before it dials, inbound and outbound alike,
// on aicc_provider_sessions_started_total. The rate meter campaign admission
// reads counts it earlier, in the orchestrator, where a campaign call's start
// waits for room in the provider's session window (#644,
// OrchestratorConfig.SessionStarts). The session itself reports to the meter
// what its turns cost and whether the provider refused it for its quota. A nil
// meter (aicc doctor, which opens one session and paces nothing) leaves only
// the counter.
func voiceSessions(meter *ratemeter.Meter) aicall.SessionFactory {
	var opts []provider.Option
	if meter != nil {
		opts = append(opts, provider.WithMeter(meter))
	}
	return func(profile provider.Profile, log *slog.Logger) (provider.VoiceSession, error) {
		obs.RecordProviderSessionStarted(profile.Name)
		return voiceProviders.session(profile, log, opts...)
	}
}

// reportMissingProviderKey says at startup what the first bot call would
// otherwise find out alone: the provider's credential is not in this process's
// environment. It reports whether it was missing.
//
// It does not refuse to start. A stack with no key is a supported way to run —
// agents, queues and the screens all work — and only the bot is silent. But
// silent is the problem: every client reads its key when a session opens, so
// without this the process logs a healthy start, and the first sign of trouble
// is a caller hearing hold music, because the orchestrator hands a call whose
// session cannot open to the number's fallback queue. The variable comes from
// the profile, which is where every client (Realtime, doubao, gemini) looks.
func reportMissingProviderKey(log *slog.Logger, profile provider.Profile, getenv func(string) string) bool {
	if profile.APIKeyEnv == "" || getenv(profile.APIKeyEnv) != "" {
		return false
	}
	log.Error(profile.APIKeyEnv+" is not set: every AI call will be transferred straight to the number's fallback queue",
		"provider", profile.Name,
		"missing", profile.APIKeyEnv,
		"hint", "set it in deploy/.env for the compose stack and recreate the container with `docker compose up -d` (restart does not re-read .env)")
	return true
}

// botSwitch is the switch as the bot uses it: the adapter, with the caller's
// transfer taken through the coordinator, so the bot's handover and an agent's
// transfer of the same leg share one guard and cannot race (#303).
type botSwitch struct {
	*telephony.Adapter
	coordinator *telephony.Coordinator
}

func (b botSwitch) TransferToExtension(channelID, extension, dialplanContext string) error {
	return b.coordinator.TransferLeg(channelID, extension, dialplanContext)
}

// botConfig assembles what the AI voice leg is given.
//
// Logger is deliberately not a parameter: the orchestrator fills it with its
// own default, and passing it from here would mean this process could disagree
// with every test that builds one.
func botConfig(
	uas voice.Config,
	catalogSvc aicall.Catalog,
	flows aicall.FlowSource,
	sw aicall.Switch,
	ledger aicall.Ledger,
	transcripts *transcript.Registry,
	backend *flow.Backend,
	profile provider.Profile,
	announce func(callback store.Callback, isNew bool),
	announceBot func(callID, flowID uuid.UUID),
	callData aicall.CallDataSource,
	timeline aicall.TimelineSource,
	leads aicall.LeadSink,
	isGreetingGated bool,
	greetingMediaWait time.Duration,
	noInput time.Duration,
	maxCallDuration time.Duration,
	silenceLimit time.Duration,
	echoDumpDir string,
	isEchoSuppressionEnabled bool,
	countryCode string,
	dialForm phonenum.DialForm,
	quotaMeter *ratemeter.Meter,
	sessionCounted func(callID uuid.UUID),
	timeZone *time.Location,
) aicall.OrchestratorConfig {
	return aicall.OrchestratorConfig{
		UAS: uas,
		// Every session reports its tokens and refusals to the process's rate
		// meter, which campaign admission reads (#604), and every start is
		// counted on it, a campaign call's after waiting for room in the
		// provider's session window (#644).
		Sessions:      voiceSessions(quotaMeter),
		SessionStarts: quotaMeter,
		// ...and campaign admission hears each counted start, so an answered
		// leg's stay in the dialer's unstarted term ends here (#640).
		OnProviderSessionCounted: sessionCounted,
		Catalog:                  catalogSvc,
		Flows:                    flows,
		Switch:                   sw,
		Ledger:                   ledger,
		Transcripts:              transcripts,
		Backend:                  backend,
		Profile:                  profile,
		AnnounceCallback:         announce,
		AnnounceBotSession:       announceBot,
		// A call the bot finishes alone writes the only ledger row it will
		// ever have, so the business data has to reach the bot too.
		CallData: callData,
		// ...and so does when the call began, which the bot session starts too
		// late to know.
		Timeline: timeline,
		// record_lead on a campaign call writes the attempt's lead.
		Leads: leads,
		// Unset is false and zero; the pair is the deployment's
		// AICC_BOT_GREETING_MEDIA_WAIT.
		IsGreetingGated:   isGreetingGated,
		GreetingMediaWait: greetingMediaWait,
		// Dead air before NO_INPUT: the deployment's AICC_BOT_NO_INPUT_TIMEOUT.
		NoInput: noInput,
		// The cap on every call's time limit: the deployment's
		// AICC_BOT_MAX_CALL_DURATION (#637).
		MaxCallDuration: maxCallDuration,
		// The bound under it: neither side audible for this long ends the
		// call as SILENCE_LIMIT (#798), the deployment's AICC_BOT_SILENCE_LIMIT.
		SilenceLimit: silenceLimit,
		// Development aid: the deployment's AICC_BOT_ECHO_DUMP_DIR, empty off.
		EchoDumpDir: echoDumpDir,
		// The deployment's AICC_BOT_ECHO_SUPPRESS, off by default.
		IsEchoSuppressionEnabled: isEchoSuppressionEnabled,
		// take_message writes a callback number the way this deployment
		// dials: AICC_DEFAULT_COUNTRY_CODE and AICC_OUTBOUND_DIAL_FORM.
		DefaultCountryCode: countryCode,
		DialForm:           dialForm,
		// The standing instructions render today's date and weekday in the
		// deployment's zone, AICC_TIME_ZONE (#153).
		TimeZone: timeZone,
	}
}

// announceBotSession tells the live event stream that a conversation has
// actually begun on a call.
//
// Call-scoped and addressed to no agent, which under a default-deny hub means
// supervision — the whole audience there is, because a call the bot is
// answering has nobody else on it. By the time a person joins, this has already
// happened. Which supervisors is the call's own answer (involved), and the
// transcript is told the same before its first line (announceAudience).
func announceBotSession(ctx context.Context, pub callbackPublisher, involved func(uuid.UUID) events.Involved,
	announceAudience func(uuid.UUID)) func(callID, flowID uuid.UUID) {
	return func(callID, flowID uuid.UUID) {
		announceAudience(callID)
		pub.Publish(ctx, events.Event{
			Type:    events.TypeBotSessionStarted,
			CallID:  &callID,
			Payload: map[string]any{"flowId": flowID},
		}, events.Scope{Involved: involved(callID)})
	}
}

// settledCallback tells the live event stream that a callback's last attempt
// has an outcome — a call placed from the row has ended, and the row now says
// whether anybody answered.
func settledCallback(ctx context.Context, pub callbackPublisher) func(store.Callback) {
	return func(callback store.Callback) {
		pub.Publish(ctx, events.Event{
			Type:    events.TypeCallbackUpdated,
			CallID:  callback.CallID,
			Payload: map[string]any{"callback": callback},
		}, events.Scope{IsBroadcast: true})
	}
}

// callbackPublisher is the slice of the event hub the bot's announcement uses.
type callbackPublisher interface {
	Publish(ctx context.Context, ev events.Event, scope events.Scope) events.Event
}

// announceCallback tells the live event stream about a callback the bot just
// created, or added to when it is not new.
//
// A callback is one of the few things that is genuinely everybody's — it
// appears on every screen that can act on one — and under a default-deny hub
// that has to be said rather than left to an empty scope. It is a named
// function so the saying of it is something a test can observe.
func announceCallback(ctx context.Context, pub callbackPublisher) func(store.Callback, bool) {
	return func(callback store.Callback, isNew bool) {
		eventType := events.TypeCallbackUpdated
		if isNew {
			eventType = events.TypeCallbackCreated
		}
		pub.Publish(ctx, events.Event{
			Type:    eventType,
			CallID:  callback.CallID,
			Payload: map[string]any{"callback": callback},
		}, events.Scope{IsBroadcast: true})
	}
}

// filedCallback tells the live event stream about a callback a campaign call
// filed for its lead, as announceCallback does for one the bot took.
func filedCallback(ctx context.Context, pub callbackPublisher) func(store.Callback) {
	announce := announceCallback(ctx, pub)
	return func(callback store.Callback) { announce(callback, true) }
}

// announceCampaign tells the live event stream how a campaign stands.
//
// Supervision only: the scope names no agent, so an agent's stream never
// carries it, and says it is every supervisor's, whatever queues they staff. It
// is called by campaign.Reporter, which publishes only when something moved
// and at most once a second per campaign.
func announceCampaign(ctx context.Context, pub callbackPublisher) func(campaign.Snapshot) {
	return func(s campaign.Snapshot) {
		pub.Publish(ctx, events.Event{
			Type:    events.TypeCampaignUpdated,
			Payload: campaignUpdatedPayload(s),
		}, events.Scope{Involved: events.Involved{IsEverySupervisor: true}})
	}
}

// campaignUpdatedPayload is SseCampaignUpdatedPayload.
func campaignUpdatedPayload(s campaign.Snapshot) map[string]any {
	p := map[string]any{
		"campaignId": s.CampaignID,
		"status":     s.Status,
		"contacts":   s.Contacts,
	}
	if s.PauseReason != "" {
		p["pauseReason"] = s.PauseReason
	}
	if s.Activity != "" {
		p["activity"] = s.Activity
	}
	if s.Activity != "" || s.HasInFlight {
		p["inFlight"] = s.InFlight
	}
	if s.NextDialAt != nil {
		p["nextDialAt"] = s.NextDialAt
	}
	return p
}

// wrapUpDrafter builds the AI draft of after-call work, or returns nil.
//
// Nil is the whole of "off": the text model is not configured, its key is
// missing, the feature is switched off, or live transcription is disabled (the
// agent's part of a call is only transcribed by the live tap, so there would
// be nothing to read). The caller then attaches nothing. A configured model
// with a missing key is logged, because a deployment that meant to turn the
// feature on should not find out from the absence of drafts.
func wrapUpDrafter(cfg config.Config, st wrapupdraft.Store, pub wrapupdraft.Publisher,
	getenv func(string) string, log *slog.Logger) agents.WrapUpDrafter {
	if !cfg.IsWrapUpDraftEnabled || cfg.TextLLMEndpoint == "" || cfg.TextLLMModel == "" {
		return nil
	}
	if !cfg.IsTranscriptionEnabled {
		log.Info("wrap-up drafts are off: live transcription is disabled")
		return nil
	}
	key := getenv("TEXT_LLM_API_KEY")
	if key == "" {
		log.Error("wrap-up drafts are off: TEXT_LLM_API_KEY is not set",
			"endpoint", cfg.TextLLMEndpoint)
		return nil
	}
	llm, err := textllm.New(textllm.Config{
		Endpoint: cfg.TextLLMEndpoint, Model: cfg.TextLLMModel, APIKey: key,
	}, nil)
	if err != nil {
		log.Error("wrap-up drafts are off", "error", err)
		return nil
	}
	log.Info("wrap-up drafts are on", "model", cfg.TextLLMModel)
	return wrapupdraft.New(st, llm, pub, wrapupdraft.Config{
		Timeout:     cfg.TextLLMTimeout,
		BudgetChars: cfg.TextLLMContextChars,
		Settle:      wrapupdraft.DefaultSettle,
	}, log)
}

// leadJudge builds the judge of campaign leads (design 10 section 11.1). It
// always returns a service: one with no text model only settles, at their
// deadline, judgements an earlier run left owed, so a lead never stays PENDING
// and its callback is still filed. Its JudgedIntents are what the store
// follows, and they are AICC_LEAD_JUDGE_INTENTS only when every part is there:
// the feature on, the text model configured with a key, and the caller's words
// in the bot phase's transcript (the conversation session transcribes them
// unless AICC_PROVIDER_TRANSCRIBE_MODEL is "off"; with no callee line every
// lead would be judged NO_EVIDENCE and dropped). Live transcription of the
// human phase is not needed: a judged call never reached a person.
func leadJudge(cfg config.Config, st leadjudge.Store, getenv func(string) string, log *slog.Logger) *leadjudge.Service {
	judgeCfg := leadjudge.Config{
		Timeout: cfg.TextLLMTimeout, BudgetChars: cfg.TextLLMContextChars,
		Intents: leadJudgeIntents(cfg.LeadJudgeIntents), MinDuration: cfg.LeadJudgeMinDuration,
		MaxConcurrent: cfg.LeadJudgeMaxConcurrent,
	}
	if judgeCfg.MaxConcurrent <= 0 {
		judgeCfg.MaxConcurrent = leadjudge.DefaultMaxConcurrent
	}
	off := func(reason string) *leadjudge.Service {
		if reason != "" {
			log.Info("campaign leads are not judged: " + reason)
		}
		return leadjudge.New(st, nil, judgeCfg, log)
	}
	switch {
	case !cfg.IsLeadJudgeEnabled:
		return off("AICC_LEAD_JUDGE_ENABLED is false")
	case len(judgeCfg.Intents) == 0:
		// config.Load never leaves the list empty; a Config assembled in code can.
		return off("AICC_LEAD_JUDGE_INTENTS lists no lead")
	case cfg.TextLLMEndpoint == "" || cfg.TextLLMModel == "":
		return off("")
	case strings.EqualFold(cfg.ProviderTranscribeModel, "off"):
		return off("the caller's words are not transcribed (AICC_PROVIDER_TRANSCRIBE_MODEL=off)")
	}
	key := getenv("TEXT_LLM_API_KEY")
	if key == "" {
		log.Error("campaign leads are not judged: TEXT_LLM_API_KEY is not set", "endpoint", cfg.TextLLMEndpoint)
		return off("")
	}
	llm, err := textllm.New(textllm.Config{
		Endpoint: cfg.TextLLMEndpoint, Model: cfg.TextLLMModel, APIKey: key,
	}, nil)
	if err != nil {
		log.Error("campaign leads are not judged", "error", err)
		return off("")
	}
	log.Info("campaign leads are judged", "model", cfg.TextLLMModel,
		"intents", strings.Join(cfg.LeadJudgeIntents, ","),
		"minDuration", cfg.LeadJudgeMinDuration, "maxConcurrent", judgeCfg.MaxConcurrent)
	return leadjudge.New(st, llm, judgeCfg, log)
}

// leadJudgeIntents are the parsed AICC_LEAD_JUDGE_INTENTS as campaign lead
// intents; config spells them as the campaign package does.
func leadJudgeIntents(names []string) campaign.LeadJudgeIntents {
	out := make(campaign.LeadJudgeIntents, 0, len(names))
	for _, n := range names {
		out = append(out, campaign.LeadIntent(n))
	}
	return out
}

// removedSettings are AICC_* variables an earlier release read and this one
// does not, with what replaced them. A deployment that still sets one starts
// and is told, once.
var removedSettings = map[string]string{
	"AICC_BOT_ADVERTISE_IP": "the bot answers with the address the switch sent the INVITE to, and binds its media there",
}

// warnRemovedSettings logs one WARN per removed setting the environment still
// carries. Call it after config.Load, so a value set only in .env is seen.
func warnRemovedSettings(lookup func(string) (string, bool)) {
	for _, name := range slices.Sorted(maps.Keys(removedSettings)) {
		if value, ok := lookup(name); ok && value != "" {
			slog.Warn("setting is no longer read and is ignored", "setting", name,
				"value", value, "now", removedSettings[name])
		}
	}
}
