// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/recording"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// CDRLedger is where finished calls and queue movements are written.
type CDRLedger interface {
	InsertCDR(ctx context.Context, cdr store.CDR) error
	InsertQueueEvent(ctx context.Context, occurredAt time.Time,
		callID *uuid.UUID, queueID uuid.UUID, event string, agentID *uuid.UUID, waitMs int) error
	InsertRecording(ctx context.Context, r store.Recording) (store.Recording, error)
	MarkRecorded(ctx context.Context, callID uuid.UUID) error
	// BookedRecordingCallIDs is the subset of ids that already have a
	// recording row, deleted or not.
	BookedRecordingCallIDs(ctx context.Context, ids []uuid.UUID) ([]uuid.UUID, error)
}

// recordingWaitLedger is a ledger that can also record, on a row already
// written, that a recording started, that the call has ended and which side
// ended it.
type recordingWaitLedger interface {
	MarkRecordingStarted(ctx context.Context, callID uuid.UUID) error
	MarkCallEnded(ctx context.Context, callID uuid.UUID, endedAt time.Time) error
	MarkCallEndedBy(ctx context.Context, callID uuid.UUID, endedBy string) error
}

var _ recordingWaitLedger = (*store.LedgerStore)(nil)

// RecordingStorage is where call audio lives; nil disables recording ingestion.
// The methods are recording.Storage's; see it for the contract.
type RecordingStorage interface {
	Backend() string
	Bucket() string
	Ingest(ctx context.Context, key string) (int64, error)
	Release(ctx context.Context, key string) error
	Pending(ctx context.Context, writtenBefore time.Time) ([]string, error)
}

// recordingFlushWait gives the switch time to close the file after the last
// leg hangs up. record_session flushes at hangup; a stat racing that flush
// reads a half-written size.
const recordingFlushWait = 2 * time.Second

// botRowWait is how long a finished call's CALL_CDR waits for the bot's session
// on the call to end, which is when the bot has written its row. The session
// ends with its leg, and then makes up to three writes of at most 5 s each: a
// lead it withdraws, the last try of an owed do-not-call request (#1248), and
// the row. The rest is for whatever it was doing at that moment.
const botRowWait = 20 * time.Second

// QueueDirectory resolves a queue's name to its identity. The switch speaks in
// names; the ledger speaks in ids.
type QueueDirectory interface {
	QueueIDByName(ctx context.Context, name string) (uuid.UUID, bool)
}

// FlowDirectory resolves a number's flow, for a bot leg that answered and
// never started its session: that call carries no flow stamp, and the row
// takes the DID's. A QueueDirectory that also implements it is used; one that
// does not leaves such a row's flowId empty.
type FlowDirectory interface {
	// FlowIDByDID is the flow of the number, enabled or not; nil when the
	// number has none or is unknown.
	FlowIDByDID(ctx context.Context, number string) (*uuid.UUID, error)
}

// shortAbandonThreshold separates a caller who gave the queue a real chance
// from one who dialled and thought better of it.
const shortAbandonThreshold = 5 * time.Second

// The whole vocabulary of missed_reason: every value a call can be given, and
// no others. The reason is derived from what the call recorded, so this list
// is decided here and nowhere else — the contract's MissedReason enum, the
// cdrs CHECK and the console's two translations all follow it, and
// TestEveryMissedReasonIsOneTheContractNames holds them together.
const (
	MissedShortAbandoned     = "SHORT_ABANDONED"
	MissedAbandonedRinging   = "ABANDONED_RINGING"
	MissedAbandonedWaiting   = "ABANDONED_WAITING"
	MissedAgentsDidNotAnswer = "AGENTS_DID_NOT_ANSWER"
	MissedNoAvailableAgent   = "NO_AVAILABLE_AGENT"
)

// MissedReasons is that vocabulary in full, for the tests that check nothing
// else can express it.
var MissedReasons = []string{
	MissedShortAbandoned, MissedAbandonedRinging, MissedAbandonedWaiting,
	MissedAgentsDidNotAnswer, MissedNoAvailableAgent,
}

// CDRAssembler turns finished calls into ledger rows.
//
// It hangs off the registry's finish hook and the coordinator's queue events.
// Writes happen on their own goroutine: the finish hook runs on the call's
// actor, which must never wait on a database.
type CDRAssembler struct {
	ledger  CDRLedger
	queues  QueueDirectory
	storage RecordingStorage
	log     *slog.Logger
	// offer, when set, is told about every recording once it is booked. Set
	// before the first call finishes; never changed afterwards.
	offer RecordingOffer
	// flushWait is how long ingestion waits for the switch to close the file;
	// shortened in tests.
	flushWait time.Duration
	// registry holds the CALL_CDR of the calls this assembler finishes, and
	// knows the bot sessions still running on them. Set by AttachCDR; nil is
	// an assembler with nobody to tell.
	registry *Registry
	// after is time.After; replaced in tests.
	after func(time.Duration) <-chan time.Time

	// The spool sweep's state (recordingsweep.go).
	metrics RecordingMetrics
	isLive  func(uuid.UUID) bool
	now     func() time.Time
	mu      sync.Mutex
	// inflight holds the keys a booking is working on right now, claimed by
	// the hangup path and the sweep alike so one recording is never booked
	// twice.
	inflight map[string]struct{}
	// attempts is the sweep's per-key retry state, in memory: a restart
	// starts every count again.
	attempts map[string]*spoolAttempt
}

// NewCDRAssembler builds one. storage may be nil when recordings are off.
func NewCDRAssembler(ledger CDRLedger, queues QueueDirectory, storage RecordingStorage, log *slog.Logger) *CDRAssembler {
	if log == nil {
		log = slog.Default()
	}
	return &CDRAssembler{ledger: ledger, queues: queues, storage: storage,
		log: log, flushWait: recordingFlushWait, after: time.After, metrics: noRecordingMetrics{},
		now: time.Now, inflight: map[string]struct{}{}, attempts: map[string]*spoolAttempt{}}
}

// RecordingOffer is told that a call's recording is booked, so it can decide
// whether to do more with it (post-call transcription). It must return at
// once: it is called on the call's retirement goroutine.
type RecordingOffer interface {
	OfferRecording(rec store.Recording, hadBotLeg, hadHumanLeg bool)
}

// SetRecordingOffer attaches the recipient of booked recordings. Nil, the
// default, offers them to nobody.
func (a *CDRAssembler) SetRecordingOffer(o RecordingOffer) { a.offer = o }

// RecordingStarted is told that the switch announced RECORD_START for a call;
// safe to set as Registry.OnRecordingStarted. The call may have a row already:
// the bot writes one as it hands the caller on, and the queue the caller reaches
// may be what records. With no storage there will be no recording to wait for,
// so nothing is noted, here or on the rows this assembler writes.
func (a *CDRAssembler) RecordingStarted(callID uuid.UUID) {
	ledger, ok := a.ledger.(recordingWaitLedger)
	if !ok || a.storage == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := ledger.MarkRecordingStarted(ctx, callID); err != nil {
			a.log.Error("could not note on the cdr that a recording started",
				"callId", callID, "error", err)
		}
	}()
}

// CallFinished receives the final snapshot; safe to set as Registry.OnCallFinished.
//
// The call's CALL_CDR is sent from here, once the call's last row has been
// written or the write has failed, whichever path writes it, so whoever reads
// the ledger on that event gets the final row (#1063). It comes before the
// recording is booked, which can take long.
func (a *CDRAssembler) CallFinished(snap Snapshot) {
	go func() {
		// The ledger follows the call. A call the bot answered and kept is the
		// bot's story to write — its session holds the transcript, timings and
		// containment this path cannot see. The bot says that its session
		// started by stamping aicc_bot_started on the caller's channel, so this
		// path writes the row whenever that marker is absent, and in the cases
		// that never depended on it:
		//
		//   - the bot did not start a session: it never answered (a refusal at
		//     capacity, a customer gone before the answer, a bridge the switch
		//     made after its reservation was withdrawn: #313), or it answered
		//     and failed before its conversation began (#334). A bot that never
		//     answered never started, so one test covers both;
		//   - the bot handed the call to a person (aicc_bot_sec), the call a
		//     person finished;
		//   - the bot's session started, its leg answered, and the caller later
		//     joined a queue after that answer: the session was cut and the
		//     caller went on to the fallback queue, so the row needs the queue,
		//     the agent and the call's real end. Compared with the bot leg's
		//     answer, not its release: the two events arrive close together in
		//     either order, and a stay joined before the bot answered does not
		//     count;
		//   - an agent's phone placed the call, which is the agent's whoever
		//     ended it: that is the leg saying so (isAgentPlaced), never a
		//     caller id that resembles an extension, so a carrier call from
		//     "1008" stays the bot's;
		//   - the bot's session died with the process (a call recovery adopted
		//     and ended), so no one is left to write the row.
		//
		// The bot's own path writes nothing for a session that never started
		// (callRecorder.finish), so exactly one side writes. If the marker's
		// stamp is lost (an ESL error) on a call the bot kept, both write and
		// InsertCDR's rule, the row that saw the call end later wins, picks one.
		originator, _ := split(snap)
		joinedQueueAfterBot := false
		if bot := botLeg(snap); bot != nil && bot.AnsweredAt != nil {
			for _, stay := range queueStays(snap) {
				if stay.JoinedAt.After(*bot.AnsweredAt) {
					joinedQueueAfterBot = true
					break
				}
			}
		}
		// Whether a bot that never started failed to, or its caller left first,
		// is the bot's to say, and it can hear of the hangup after this path
		// does. It has said so by the time its session is over. One that does
		// not end in time leaves the row as for a failed start.
		botNeverStarted := hasBotNeverStarted(snap, originator)
		if botNeverStarted {
			a.awaitBotSessions(snap.CallID)
		}
		if !snap.Bot.IsSessionStarted || snap.Bot.HandedOver() || isAgentPlaced(originator) ||
			snap.IsBotAbandoned || joinedQueueAfterBot {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if err := a.ledger.InsertCDR(ctx, a.assemble(ctx, snap)); err != nil {
				a.log.Error("could not write the cdr", "callId", snap.CallID, "error", err)
			}
			cancel()
		}
		if !botNeverStarted {
			a.awaitBotSessions(snap.CallID)
		}
		a.noteCallEnded(snap)
		if a.registry != nil {
			a.registry.sendCDREvent(snap.CallID)
		}
		a.ingestRecording(snap)
	}()
}

// awaitBotSessions waits until no bot session runs on the call, for botRowWait at
// the most. It does not matter whose row the call's last one is meant to be: the
// bot also writes one for a call it was handed back (a transfer the switch never
// ran), and any session's row can still be the one that stands (InsertCDR). A
// session that writes none ends all the same.
func (a *CDRAssembler) awaitBotSessions(callID uuid.UUID) {
	if a.registry == nil {
		return
	}
	over := a.registry.botSessionsOver(callID)
	if over == nil {
		return
	}
	select {
	case <-over:
	case <-a.after(botRowWait):
		a.log.Error("the bot's session has not ended; CALL_CDR is sent without waiting for its row",
			"callId", callID, "waitSec", int(botRowWait.Seconds()))
	}
}

// noteCallEnded tells a row written while the call was up that it has ended,
// whichever path writes the call's last row and whether or not this one did: a
// bot's row is written as the bot leaves, and the call can go on without a row
// to follow it. It also tells the row which side ended the customer's leg of a
// call this platform placed, which the bot cannot know (#1180); a row this path
// wrote says so already.
func (a *CDRAssembler) noteCallEnded(snap Snapshot) {
	ledger, ok := a.ledger.(recordingWaitLedger)
	if !ok || snap.EndedAt == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := ledger.MarkCallEnded(ctx, snap.CallID, *snap.EndedAt); err != nil {
		a.log.Error("could not note on the cdr that the call ended",
			"callId", snap.CallID, "error", err)
	}
	originator, _ := split(snap)
	if snap.CallType != events.CallTypeOutbound || originator == nil || originator.EndedBy == "" ||
		isAgentPlaced(originator) {
		return
	}
	if err := ledger.MarkCallEndedBy(ctx, snap.CallID, string(originator.EndedBy)); err != nil {
		a.log.Error("could not note on the cdr which side ended the call",
			"callId", snap.CallID, "error", err)
	}
}

// isAgentPlaced reports whether an agent's phone placed the call, which is not
// the same as whether the originator is an agent we can name. A system can
// place a call for an agent who never signed into this application: presence
// then has nothing to say about them and the originator carries no agent id.
// The extension is the fact that survives the logout.
//
// The extension, and only the extension: it is what the originating leg itself
// said (aicc_extension, stamped by our own originate and by the directory for
// an authenticated phone), so a carrier leg never has one. Presence is not a
// witness here. A trunk call whose caller id equals a signed-in agent's
// extension is matched to that agent for the screen pop and carries their id,
// and reading the id as "this agent placed it" made the assembler and the bot
// ledger both write the same customer's call, the winner decided by timing
// (#105).
func isAgentPlaced(originator *PartySnapshot) bool {
	return originator != nil && originator.ExtensionNumber != ""
}

// ingestRecording books the call's audio into the ledger, if any was made.
//
// Absence is normal — recording is per number and per queue — so a missing
// file on a call that never started recording is silence, not an error. A call
// that did (RECORD_START: the switch opens the file before it announces it)
// and has no file to show, or any failure other than absence, is an ERROR and
// is counted. This runs for every finished call, which is what makes it the
// one place recordings are booked on the hangup, regardless of whether the call
// was a bot's, a person's, or both in turn; whatever it could not book, the
// spool sweep retries.
func (a *CDRAssembler) ingestRecording(snap Snapshot) {
	if a.storage == nil {
		return
	}
	time.Sleep(a.flushWait)

	key := recordingKeyFor(snap)
	if !a.claim(key) {
		return // the sweep has it
	}
	defer a.unclaim(key)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	booked, outcome, fail := a.book(ctx, snap.CallID, key)
	if fail != nil {
		if fail.class == ReasonMissing && !snap.IsRecordingStarted {
			a.log.Info("no recording ingested", "callId", snap.CallID, "key", key, "reason", fail.err)
			return
		}
		a.reportFailure(snap.CallID, key, fail)
		return
	}
	if outcome == alreadyBooked {
		return // the sweep booked and offered it first; the hangup path must not offer it again
	}
	a.log.Info("recording booked", "callId", snap.CallID, "key", key, "sizeBytes", booked.SizeBytes)
	if a.offer != nil {
		hadBot, hadHuman := answeredSides(snap)
		a.offer.OfferRecording(booked, hadBot, hadHuman)
	}
}

// answeredSides reports who answered on the call's far end: a bot, a person,
// or both. It is what lets post-call transcription tell whether the live
// transcript covers everybody who spoke. The person side follows the CDR's
// primary-agent rule, so an agent whose phone answered without a bridge is not
// counted, and the hangup and sweep offers judge the same call alike.
func answeredSides(snap Snapshot) (bot, human bool) {
	for _, p := range snap.Parties {
		if p.AnsweredAt != nil && p.IsBotLeg {
			bot = true
		}
	}
	return bot, primaryAgentFromSnapshot(snap) != nil
}

// primaryAgentFromSnapshot is the rule for cdrs.primary_agent_id: an agent leg
// bridged to the caller is a person who answered; on a call an agent placed,
// the placing agent stands in when the bridged leg is the one dialled out; and
// when the placing agent's call reached only the bot, the placing agent is
// still the primary. An agent leg that answered without a bridge reached
// nobody — an auto-answer phone in front of nobody, or a caller gone before
// the bridge — and is neither a primary nor a person on the call.
func primaryAgentFromSnapshot(snap Snapshot) *uuid.UUID {
	originator, agentLegs := split(snap)
	placed := isAgentPlaced(originator)
	talking := talkingLegs(snap, agentLegs, placed, dialledLegs(snap))
	if !FirstBridgeAt(talking).IsZero() {
		if reached := firstBridgedLeg(talking); reached != nil && reached.AgentID != nil {
			return reached.AgentID
		}
		if placed && originator != nil {
			return originator.AgentID
		}
		return nil
	}
	if placed && originator != nil &&
		len(agentLegs) == 0 && len(queueStays(snap)) == 0 &&
		len(botStays(snap, snap.CreatedAt)) > 0 {
		return originator.AgentID
	}
	return nil
}

// recordingKeyFor is the switch's naming contract: UTC date of call start,
// then the call id — exactly what the Lua templates into record_session.
func recordingKeyFor(snap Snapshot) string {
	return recording.Key(snap.CreatedAt, snap.CallID.String())
}

// assemble derives the ledger row from recorded facts — never from parsing
// cause strings.
func (a *CDRAssembler) assemble(ctx context.Context, snap Snapshot) store.CDR {
	originator, agentLegs := split(snap)

	cdr := store.CDR{
		CallID:    snap.CallID,
		CallType:  string(snap.CallType),
		Language:  snap.Language,
		StartedAt: snap.CreatedAt,
		UserData:  snap.UserData,
		DID:       snap.Bot.DID,
		FlowID:    snap.Bot.FlowID,
		BotSec:    snap.Bot.Sec,

		IsRecordingStarted: snap.IsRecordingStarted && a.storage != nil,
	}
	if snap.EndedAt != nil {
		cdr.EndedAt = *snap.EndedAt
	} else {
		cdr.EndedAt = time.Now()
	}
	cdr.TotalSec = int(cdr.EndedAt.Sub(cdr.StartedAt).Seconds())

	// Only a stamped figure is compared, and only with the one bot it can be
	// about. An agent who hangs up on a bot they dialled leaves it no moment to
	// stamp one, and a 0 against the bridge warned on every such call with
	// nothing wrong.
	bots := botStays(snap, cdr.EndedAt)
	if len(bots) > 0 {
		cdr.FlowID, cdr.BotSec = bots[0].flowID, 0
		for _, bot := range bots {
			cdr.BotSec += bot.sec
		}
		if drift := cdr.BotSec - snap.Bot.Sec; len(bots) == 1 && snap.Bot.IsStamped && (drift > 2 || drift < -2) {
			a.log.Warn("the bot's stamped duration disagrees with its bridge",
				"callId", snap.CallID, "stampedSec", snap.Bot.Sec, "bridgedSec", cdr.BotSec)
		}
	}

	// A call the agent placed reads the other way round: their own leg is the
	// originator, so the call is theirs no matter who they reached, and
	// whether anybody picked up is decided on the leg dialled out — the
	// agent's own leg auto-answers in front of them and says nothing about
	// the person being called. When what they reached was a bot, there is no
	// leg dialled out and the bot's answer is the call's.
	placed := isAgentPlaced(originator)
	handedOver := placed && placerHandedOver(snap, originator, cdr.EndedAt)

	if originator != nil {
		cdr.FromNumber = originator.Number
		cdr.HangupCause = originator.ReleaseCause
		if handedOver {
			// The placer's leg ended at the hand-over, so its cause says how
			// the transfer went, not how the call did (#282).
			cdr.HangupCause = endingCause(snap, originator)
		}
		switch {
		case snap.CallType == events.CallTypeOutbound && !placed:
			// The originator is the leg that faces the customer, because this
			// platform placed it (an AI outbound call) or because it is the
			// trunk leg left after a transferred agent's own leg ended. The
			// customer's number is then what was dialled, so it belongs in
			// toNumber; fromNumber is the DID the call went out from when
			// there is one, else the caller id that leg presents. An agent's
			// call to a DID is OUTBOUND too, but there the originator is the
			// agent and the DID is what they dialled (#80, #1217).
			cdr.FromNumber = cdr.DID
			if cdr.FromNumber == "" {
				cdr.FromNumber = originator.PlacingExtension
			}
			if cdr.FromNumber == "" {
				cdr.FromNumber = originator.OtherNumber
			}
			cdr.ToNumber = originator.Number
		case cdr.DID == "":
			cdr.ToNumber = originator.OtherNumber
		default:
			cdr.ToNumber = cdr.DID
		}
	}

	// A bot leg that answered and never started its session (hasBotNeverStarted)
	// stamped no flow, so the row takes the DID's, enabled or not. So it does
	// when a later bot did start: the row's flow is the first one's. The start
	// failed unless the caller left first.
	botNeverStarted := hasBotNeverStarted(snap, originator)
	botStartFailed := botNeverStarted && (a.registry == nil || !a.registry.hasCallerLeft(snap.CallID))
	if (botNeverStarted || len(bots) > 1) && cdr.FlowID == nil && snap.Bot.DID != "" {
		if dir, ok := a.queues.(FlowDirectory); ok {
			if id, err := dir.FlowIDByDID(ctx, snap.Bot.DID); err != nil {
				a.log.Warn("could not look up the flow of a bot that never started",
					"callId", snap.CallID, "did", snap.Bot.DID, "error", err)
			} else {
				cdr.FlowID = id
			}
		}
	}

	// The queue's identity and timings: the first queue the caller joined,
	// and that stay's wait (owner decision on #283). The row has one queue
	// and the reports group by it, so a call that passed through two queues
	// counts once, under the queue it first reached; the journey lists every
	// stay. Each stay's wait is its own: the first queue's bridge, never a
	// later queue's join. A call the bot handed to a queue the caller never
	// joined (gone before the queue took them in) has no stay and is counted
	// under the bot's queue, with no wait; the contract's CDR.queueId says so.
	stays := queueStays(snap)
	var first QueueFacts
	if len(stays) > 0 {
		first = stays[0]
	}
	queueName := first.Name
	if queueName == "" {
		queueName = snap.Bot.Queue
	}
	if cdr.QueueID == nil && queueName != "" && a.queues != nil {
		if id, ok := a.queues.QueueIDByName(ctx, queueName); ok {
			cdr.QueueID = &id
		}
	}
	if len(stays) > 0 {
		cdr.QueueWaitSec = stayWaitSec(first)
	}

	// The people involved, and how long they talked.
	var answered *PartySnapshot
	for _, leg := range agentLegs {
		// One agent, however many times the queue dialled them. A delivery
		// the switch cancels and retries is the same person being tried
		// again.
		if leg.AgentID != nil && !slices.Contains(cdr.AgentIDs, *leg.AgentID) {
			cdr.AgentIDs = append(cdr.AgentIDs, *leg.AgentID)
		}
		if leg.AnsweredAt != nil && answered == nil {
			answered = leg
		}
	}

	dialled := dialledLegs(snap)
	if placed {
		// Only when there is one to name. An agent's phone placing a call and
		// an agent being on it are the same event only while they are signed
		// in; attribution stays presence's answer to give.
		if originator.AgentID != nil && !slices.Contains(cdr.AgentIDs, *originator.AgentID) {
			cdr.AgentIDs = append(cdr.AgentIDs, *originator.AgentID)
		}
		for _, leg := range dialled {
			if leg.AnsweredAt != nil && answered == nil {
				answered = leg
			}
		}
	}

	// The switch answering and a person answering are different facts and the
	// ledger keeps them apart. answered_at is cdrAnsweredAt, the one rule the
	// CALL_CDR event shares; bill_sec runs from the billed leg's answer
	// whenever that leg was answered, including on a call the bot served and
	// nobody took, which the carrier bills all the same.
	billed := billedLeg(snap, originator, dialled, placed)
	if answeredAt, ok := cdrAnsweredAt(snap); ok {
		cdr.AnsweredAt = answeredAt
	}
	if billed != nil && billed.AnsweredAt != nil {
		cdr.BillSec = max(0, int(cdr.EndedAt.Sub(*billed.AnsweredAt).Seconds()))
	}

	// Whether a *person* was reached is a question the bridge answers and the
	// answer does not: an auto-answer phone picks up in front of nobody, and a
	// leg whose codec cannot meet the caller's returns a clean 200 with no
	// media at all. Only the agent legs' own stretches count — the bot's sit
	// on the bot's leg, and an agent's leg is never bridged to it.
	talking := talkingLegs(snap, agentLegs, placed, dialled)
	agentTalkSec := BridgedSec(talking, cdr.EndedAt)
	firstBridge := FirstBridgeAt(talking)

	// Once the caller joins a queue or a leg goes out towards an agent, they
	// are waiting for a person, and nobody arriving is not an answered call
	// however long the bot spoke first. Reading the bot's own answer as the
	// call's hid every abandoned queue call here, because every inbound call
	// meets the bot first.
	//
	// Any stay will do: a caller who joined a queue at any point was waiting
	// for a person from then on.
	soughtAPerson := len(agentLegs) > 0 || len(stays) > 0
	metBot := len(bots) > 0
	cdr.PrimaryAgentID = primaryAgentFromSnapshot(snap)

	switch {
	case !firstBridge.IsZero():
		cdr.Status = store.CDRStatusAnswered
		cdr.TalkSec = agentTalkSec
		if reached := firstBridgedLeg(talking); reached != nil {
			cdr.RingSec = int(firstBridge.Sub(reached.CreatedAt).Seconds())
		}
		if cdr.RingSec < 0 {
			cdr.RingSec = 0
		}

	case !soughtAPerson && placed && metBot:
		// An agent dialled a bot number and the bot answered them. The call
		// is the agent's, so they are its primary agent, but no person was
		// reached: talk_sec stays 0 (the bot's time is bot_sec) and the call
		// is not contained, because containment counts customers the bot
		// resolved.
		cdr.Status = store.CDRStatusAnswered

	case !placed && !soughtAPerson &&
		(snap.Bot.Sec > 0 || (originator != nil && originator.AnsweredAt != nil)):
		// The bot answered and the call stayed with it, or the call never
		// sought a person at all.
		cdr.Status = store.CDRStatusAnswered

	default:
		cdr.Status = store.CDRStatusNoAnswer
		if calleeWasBusy(snap, originator, dialled, placed) {
			cdr.Status = store.CDRStatusBusy
		}
		cdr.MissedReason = a.missedReason(stays, agentLegs)
		cdr.RingSec = ringSpan(agentLegs)
	}

	// A call placed to an outside number measures ringing on the leg that
	// faces the carrier, whichever way it ended and whoever took it over: an AI
	// outbound call a person later took still reports the customer's ringing,
	// not the agent leg's. Inbound and internal calls keep the definitions
	// above.
	var carrier *PartySnapshot
	if snap.CallType == events.CallTypeOutbound {
		carrier = carrierFacingLeg(billed, originator, dialled, placed)
		cdr.RingSec = carrierRingSec(carrier, cdr.EndedAt)
		// The agent's phone can have an unspecified cause for refused trunk credentials.
		// Require every dialled leg to agree: a dialplan can fail over to
		// another gateway whose outcome must not be hidden by the first.
		if placed && cdr.AnsweredAt.IsZero() && cdr.HangupCause == "NORMAL_UNSPECIFIED" && len(dialled) > 0 && !slices.ContainsFunc(dialled, func(leg *PartySnapshot) bool {
			return leg.ReleaseCause != LineAuthFailedCause
		}) {
			cdr.HangupCause = LineAuthFailedCause
		}
	}

	if botStartFailed {
		// The same rule as SESSION_LIMIT: where the bot ended the call, the
		// failure is the hangupCause; where the caller went on to a person it
		// is userData.botReason and the hangupCause stays the final leg's.
		// The carrier billed the bot leg's answer, so a call nobody was sought
		// for is ANSWERED even when no bot time was stamped.
		if !soughtAPerson {
			cdr.Status = store.CDRStatusAnswered
			cdr.MissedReason = ""
			cdr.HangupCause = BotStartFailed
		}
	}

	if placed {
		cdr.Legs = buildLegs(snap, stays, originator, append(slices.Clone(agentLegs), dialled...), bots,
			placerIsAHop(dialled, metBot, handedOver), cdr.EndedAt)
	} else {
		cdr.Legs = buildLegs(snap, stays, originator, agentLegs, bots, false, cdr.EndedAt)
	}
	if cdr.Legs == nil && originator != nil {
		// Whether anybody answered is the status's answer, not the
		// originator's: an agent's phone auto-answers in front of them on
		// every call it places, whether or not the far end ever comes up.
		cdr.Legs = unreachedJourney(snap, originator, cdr.Status == store.CDRStatusAnswered, cdr.EndedAt, cdr.ToNumber)
	}
	cdr.UnbackedClaims = snap.Bot.UnbackedClaims
	if snap.Bot.Summary != "" || snap.Bot.Reason != "" {
		if cdr.UserData == nil {
			cdr.UserData = map[string]any{}
		}
		// The reason stands without a summary: a call whose bot leg never
		// carried a conversation (BOT_LEG_FAILED) has none to give.
		if snap.Bot.Summary != "" {
			cdr.UserData["botSummary"] = snap.Bot.Summary
		}
		if snap.Bot.Reason != "" {
			cdr.UserData["botReason"] = snap.Bot.Reason
		}
	}
	if botStartFailed && soughtAPerson && snap.Bot.Reason == "" {
		if cdr.UserData == nil {
			cdr.UserData = map[string]any{}
		}
		cdr.UserData["botReason"] = BotStartFailed
	}
	a.checkDurations(snap, &cdr)

	cdr.Tech = map[string]any{}
	if carrier != nil {
		// What the far end said and when it first rang: the facts the campaign
		// outcome needs to tell a carrier that ended an unanswered call itself
		// (a 408 or a 487 after ringing) from a system failure. Which side
		// ended the leg is kept beside them, for whoever has to tell a far
		// end's ending from ours afterwards.
		if carrier.SIPStatus > 0 {
			cdr.Tech[store.CDRTechSIPStatus] = carrier.SIPStatus
		}
		if carrier.EndedBy != "" {
			cdr.Tech[store.CDRTechEndedBy] = string(carrier.EndedBy)
		}
		if carrier.RingStartedAt != nil {
			cdr.Tech[store.CDRTechRingStartedAt] = store.FormatRingStartedAt(*carrier.RingStartedAt)
		}
	}
	if originator != nil {
		cdr.Tech["callerChannelId"] = originator.ChannelID
		// The switch counted the same seconds independently. Carrying its
		// figure alongside ours is what turns the billing number from
		// something asserted into something checkable — a charge nobody can
		// check is one nobody can defend either.
		//
		// A second of disagreement is ordinary and means nothing: we truncate
		// where the switch rounds, so 103.57 seconds is our 103 and its 104.
		// Beyond that the two are counting different things and somebody
		// should know which.
		//
		// Against the leg we billed, not against the caller's. Those are the
		// same leg on an inbound call and on one this platform placed, and a
		// different one whenever an agent dialled out: their own phone
		// auto-answers in front of them, so the switch bills their leg for the
		// whole time the far end rang, while we bill the leg facing the
		// carrier — nothing, if nobody picked up (C54).
		//
		// Where nobody is billed at all — two extensions talking — there is no
		// claim to check.
		if billed != nil && billed.BilledSec > 0 {
			cdr.Tech["switchBillSec"] = billed.BilledSec
			if drift := cdr.BillSec - billed.BilledSec; drift > billDriftTolerance || drift < -billDriftTolerance {
				a.log.Warn("the ledger and the switch disagree on billable time",
					"callId", snap.CallID, "billSec", cdr.BillSec,
					"switchBillSec", billed.BilledSec)
			}
		}
	}
	return cdr
}

// hasBotNeverStarted reports whether the bot leg answered and its session never
// started, on a call this path writes for that reason and no other: not a call
// an agent placed or one the bot's session was lost on. Whoever handed the
// call over proves a session, so the stamp (HandedOver) excludes it too.
func hasBotNeverStarted(snap Snapshot, originator *PartySnapshot) bool {
	bot := botLeg(snap)
	return bot != nil && bot.AnsweredAt != nil &&
		!snap.Bot.IsSessionStarted && !snap.Bot.HandedOver() &&
		!isAgentPlaced(originator) && !snap.IsBotAbandoned
}

// botLeg is the leg the switch dialled towards the AI gateway, or nil on a
// call that never met a bot.
func botLeg(snap Snapshot) *PartySnapshot {
	for i := range snap.Parties {
		if snap.Parties[i].IsBotLeg {
			return &snap.Parties[i]
		}
	}
	return nil
}

// botStay is one bot's time on the call: a BOT hop of the journey.
type botStay struct {
	flowID   *uuid.UUID
	flowSlug string
	sec      int
	joined   time.Time
}

// botStays is every bot that joined the call, in the order the caller met them:
// its leg answered, it has time on the call, or it handed the call on, which it
// can only do from a conversation.
//
// A bot leg the switch dialled is not enough. On an AI outbound call the
// customer can hang up between the uuid_transfer that creates the bot's leg
// and the bot's answer, and on an agent's call to a DID the bot can refuse it
// or the agent can give up first; read as "the bot was here", the first came
// out as a 0 s BOT hop with no trunk and the second as an answered call. Nor
// is a known flow: the outbound originator stamps the DID's flow on the
// customer leg from its first moment (#313).
//
// How long the caller was actually with a bot is its leg's own bridge, which
// ends when they are transferred away — after the closing sentence has finished
// playing. The bot's stamps stand in for what its leg does not say, while there
// is one bot they can be about. A second bot writes its own over them, so with
// two each leg has its own session instead (Call.BotSessions), and a later bot
// whose conversation never started is no hop (#1185).
func botStays(snap Snapshot, end time.Time) []botStay {
	var legs []*PartySnapshot
	for i := range snap.Parties {
		if p := &snap.Parties[i]; p.IsBotLeg && p.AnsweredAt != nil {
			legs = append(legs, p)
		}
	}
	stampedStay := func(bot BotShare) botStay {
		return botStay{flowID: bot.FlowID, flowSlug: bot.FlowSlug, sec: bot.Sec, joined: snap.CreatedAt}
	}
	var stays []botStay
	if snap.EarlierBot.HandedOver() {
		stays = append(stays, stampedStay(snap.EarlierBot))
	} else if len(legs) < 2 {
		stay, bot := stampedStay(snap.Bot), botLeg(snap)
		if len(legs) == 1 {
			bot = legs[0]
		}
		if bot != nil {
			stay.joined = joinedAt(snap, bot)
			if bridged := BridgedSec([]*PartySnapshot{bot}, end); bridged > 0 {
				stay.sec = bridged
			}
		}
		if len(legs) == 0 && stay.sec == 0 && !snap.Bot.HandedOver() {
			return nil
		}
		return []botStay{stay}
	}
	for _, leg := range legs {
		if len(stays) > 0 && !leg.BotSession.IsStarted {
			continue
		}
		stays = append(stays, botStay{flowID: leg.BotSession.FlowID, flowSlug: leg.BotSession.FlowSlug,
			sec: BridgedSec([]*PartySnapshot{leg}, end), joined: joinedAt(snap, leg)})
	}
	return stays
}

// checkDurations says so when the row's own numbers cannot all be true.
//
// The five durations are each derived separately. This does not
// correct anything — a number quietly adjusted to look consistent is worse
// than one that is visibly wrong — it reports, and puts what it saw where a
// later reader can find it.
func (a *CDRAssembler) checkDurations(snap Snapshot, cdr *store.CDR) {
	var wrong []string
	if cdr.BillSec > cdr.TotalSec {
		wrong = append(wrong, "billed for longer than the call lasted")
	}
	if cdr.TalkSec > cdr.TotalSec {
		wrong = append(wrong, "talked for longer than the call lasted")
	}
	if cdr.BotSec+cdr.QueueWaitSec+cdr.TalkSec > cdr.TotalSec {
		wrong = append(wrong, "the phases add up to more than the call")
	}
	if len(wrong) == 0 {
		return
	}
	a.log.Warn("the call's durations disagree with each other",
		"callId", snap.CallID, "callType", string(snap.CallType),
		"problems", strings.Join(wrong, "; "),
		"botSec", cdr.BotSec, "queueWaitSec", cdr.QueueWaitSec,
		"ringSec", cdr.RingSec, "talkSec", cdr.TalkSec,
		"billSec", cdr.BillSec, "totalSec", cdr.TotalSec)
}

// cdrAnsweredAt is the CDR's answeredAt: when the call became billable, which
// is a question about the leg facing whoever charges for it (billedLeg), so it
// is that leg's answer whenever it was answered. ok is false when the call has
// none, and then the field is absent wherever it is written.
//
// With no billed leg answered, an agent-placed call takes the earliest answer
// of a leg other than the originator: the callee's extension, the bot. The
// originator's own answer is only the placing phone's auto-answer in front of
// the agent, nobody on the far side, so if nobody there answered there is no
// answer at all (#330). Any other call takes the originator's answer: nobody
// charges for two extensions talking, but the call was still answered and the
// row should say when.
//
// It is the one rule for the field. assemble writes it into the row and the
// call's actor sends it in CALL_CDR, both from the call's final snapshot, so
// the event never names an answer the record denies.
func cdrAnsweredAt(snap Snapshot) (time.Time, bool) {
	originator, _ := split(snap)
	placed := isAgentPlaced(originator)
	var answeredAt time.Time
	switch billed := billedLeg(snap, originator, dialledLegs(snap), placed); {
	case billed != nil && billed.AnsweredAt != nil:
		answeredAt = *billed.AnsweredAt
	case placed:
		for i := range snap.Parties {
			p := &snap.Parties[i]
			if p.Role == RoleOriginator || p.AnsweredAt == nil {
				continue
			}
			if answeredAt.IsZero() || p.AnsweredAt.Before(answeredAt) {
				answeredAt = *p.AnsweredAt
			}
		}
	case originator != nil && originator.AnsweredAt != nil:
		answeredAt = *originator.AnsweredAt
	}
	return answeredAt, !answeredAt.IsZero()
}

// billedLeg is the leg the money is on: the one facing whoever charges for the
// call.
//
// On an inbound call that is the caller's own — the switch answered it and the
// carrier has been charging since, whatever happened afterwards. On a call an
// agent placed it is the leg dialled out, because the agent's own leg
// auto-answers in front of them and nobody bills for that; anchoring on it
// produced a bill longer than the call itself. Between two extensions nobody
// bills at all.
func billedLeg(snap Snapshot, originator *PartySnapshot, dialled []*PartySnapshot, isAgentPlaced bool) *PartySnapshot {
	switch snap.CallType {
	case events.CallTypeInternal:
		return nil
	case events.CallTypeOutbound:
		// On a call this platform placed, the leg facing the carrier *is* the
		// originator — we created that leg towards the trunk.
		if !isAgentPlaced {
			return originator
		}
		for _, leg := range dialled {
			if leg.AnsweredAt != nil {
				return leg
			}
		}
		return nil
	default:
		return originator
	}
}

// talkingLegs are the legs whose bridges count as a person on the call: the
// agent legs, plus — on a call an agent placed — the leg dialled out to
// whoever they were calling, since the agent's own leg auto-answers in front
// of them and says nothing about the person being reached.
//
// The bot's leg is deliberately absent. Its bridge is the caller's time with
// the bot, accounted for as the bot's share. An agent's leg is never bridged to
// it; a dialled one is when its customer went on to a bot (#1185).
func talkingLegs(snap Snapshot, agentLegs []*PartySnapshot, isAgentPlaced bool, dialled []*PartySnapshot) []*PartySnapshot {
	if !isAgentPlaced {
		return agentLegs
	}
	legs := slices.Clone(agentLegs)
	for _, p := range dialled {
		leg := *p
		leg.Bridges = slices.DeleteFunc(slices.Clone(p.Bridges), func(b BridgeSpan) bool {
			return slices.ContainsFunc(snap.Parties, func(other PartySnapshot) bool {
				return other.IsBotLeg && other.ChannelID == b.OtherChannelID
			})
		})
		legs = append(legs, &leg)
	}
	return legs
}

// firstBridgedLeg is the leg that first carried a conversation, which is the
// one whose ring time the caller actually waited through.
func firstBridgedLeg(parties []*PartySnapshot) *PartySnapshot {
	var best *PartySnapshot
	var at time.Time
	for _, p := range parties {
		for _, b := range p.Bridges {
			if at.IsZero() || b.StartedAt.Before(at) {
				at, best = b.StartedAt, p
			}
		}
	}
	return best
}

// carrierFacingLeg is the leg dialled to the customer on a call placed to an
// outside number. On a call this platform placed it is the originator. On an
// agent-placed call it is the dialled leg that answered (as billedLeg picks),
// else the one that began ringing first, else the first dialled. Nil when the
// call has none: an agent who dialled a bot number reached nobody outside.
func carrierFacingLeg(billed, originator *PartySnapshot, dialled []*PartySnapshot, isAgentPlaced bool) *PartySnapshot {
	if !isAgentPlaced {
		return originator
	}
	if billed != nil {
		return billed
	}
	var best *PartySnapshot
	for _, leg := range dialled {
		switch {
		case best == nil:
			best = leg
		case leg.RingStartedAt != nil && (best.RingStartedAt == nil || leg.RingStartedAt.Before(*best.RingStartedAt)):
			best = leg
		}
	}
	return best
}

// carrierRingSec is how long the carrier-facing leg rang: from its first 180
// or 183 to its answer, or to its release when it did not answer, whole
// seconds. 0 when it never rang, whatever else it did.
func carrierRingSec(leg *PartySnapshot, endedAt time.Time) int {
	if leg == nil || leg.RingStartedAt == nil {
		return 0
	}
	end := endedAt
	switch {
	case leg.AnsweredAt != nil:
		end = *leg.AnsweredAt
	case leg.ReleasedAt != nil:
		end = *leg.ReleasedAt
	}
	return max(0, int(end.Sub(*leg.RingStartedAt).Seconds()))
}

// ringSpan is how long a call nobody answered spent ringing people: from the
// first leg dialled towards an agent to the last one released. A queue that
// re-offers dials a fresh leg every time, so no single leg holds the answer —
// the span is what the caller sat through. Only for calls that went
// unanswered; once somebody picks up, the ring that counts is theirs. Not for
// a call placed to an outside number, whose ringing is the carrier-facing
// leg's (carrierRingSec).
func ringSpan(agentLegs []*PartySnapshot) int {
	var first, last time.Time
	for _, leg := range agentLegs {
		if first.IsZero() || leg.CreatedAt.Before(first) {
			first = leg.CreatedAt
		}
		end := leg.CreatedAt
		if leg.ReleasedAt != nil {
			end = *leg.ReleasedAt
		}
		if end.After(last) {
			last = end
		}
	}
	if first.IsZero() || !last.After(first) {
		return 0
	}
	return int(last.Sub(first).Seconds())
}

// queueStays is every queue stay the call made, in the order joined, leaving
// out a stay whose join was never seen: with no start there is no wait to
// measure and no place in the journey. A snapshot built with only the current
// stay (Snapshot.Queue) and no history is read as that one stay.
func queueStays(snap Snapshot) []QueueFacts {
	stays := snap.QueueStays
	if len(stays) == 0 {
		stays = []QueueFacts{snap.Queue}
	}
	var out []QueueFacts
	for _, s := range stays {
		if !s.JoinedAt.IsZero() {
			out = append(out, s)
		}
	}
	return out
}

// stayWaitSec is how long the caller waited in one stay: from joining to the
// bridge, or to leaving when nobody was reached. A stay with neither (the
// call ended before the queue said so) has no wait to report.
func stayWaitSec(stay QueueFacts) int {
	end := stay.BridgedAt
	if end.IsZero() {
		end = stay.LeftAt
	}
	if end.IsZero() {
		return 0
	}
	return int(end.Sub(stay.JoinedAt).Seconds())
}

// billDriftTolerance is how far the ledger and the switch may differ on
// billable seconds before it is worth saying so. One second is arithmetic — we
// truncate, the switch rounds — and measured drift on live calls has stayed
// inside it.
const billDriftTolerance = 2

// missedReason follows the design's precedence: the caller's own phase first.
//
// The phase is the one the caller was in when the call ended, so on a call
// that passed through several queues it is the last stay (#283): a caller the
// first queue timed out on and who then gave up waiting in the second
// abandoned the call; the first queue's timeout is how they got to the
// second, not how the call ended. Every stay is unanswered here — this is only
// asked of a call nobody answered.
func (a *CDRAssembler) missedReason(stays []QueueFacts, agentLegs []*PartySnapshot) string {
	var queue QueueFacts
	if len(stays) > 0 {
		queue = stays[len(stays)-1]
	}

	// Only ever asked about a call nobody answered, so a queue that bridged
	// did not stay bridged, and the phase the caller was in when they gave up
	// is what the reason names.
	//
	// A phone was ringing when they went: a caller who hangs up mid-ring never
	// got as far as a bridge.
	if queue.BridgedAt.IsZero() && isCallerGone(queue) {
		for _, leg := range agentLegs {
			// Ringing *at the moment they went*, which is not the same as
			// having rung at some point: a caller who sat through
			// twenty-three attempts and then waited another two minutes in
			// silence abandoned the wait, not a ring. The ring that was cut
			// short by the hangup is the one that ends no earlier than the
			// caller's own departure.
			if leg.AnsweredAt == nil && leg.ReleasedAt != nil &&
				!leg.ReleasedAt.Before(queue.LeftAt) {
				return MissedAbandonedRinging
			}
		}
	}

	if !queue.JoinedAt.IsZero() && queue.BridgedAt.IsZero() {
		wait := queue.LeftAt.Sub(queue.JoinedAt)
		switch {
		case queue.Cause == "Timeout":
			// The queue gave up on the caller, not the reverse.
			return MissedNoAvailableAgent
		case !isCallerGone(queue):
			// Still queued, or removed for a reason that was not theirs, and
			// phones did ring: the agents are what went wrong here.
			if len(agentLegs) > 0 {
				return MissedAgentsDidNotAnswer
			}
			return MissedNoAvailableAgent
		case wait >= 0 && wait < shortAbandonThreshold:
			return MissedShortAbandoned
		default:
			return MissedAbandonedWaiting
		}
	}
	if len(agentLegs) > 0 {
		return MissedAgentsDidNotAnswer
	}
	// Nothing, and that is the answer rather than the absence of one (owner
	// directive 2026-08-25).
	//
	// This vocabulary describes one journey: an inbound caller who wanted a
	// person. A call that never queued and never rang an agent was never on
	// it — an outbound call this platform placed, a call between two
	// extensions, an inbound call to a number nobody serves, a caller who hung
	// up on a direct extension before it was picked up.
	//
	// They did not go unserved; they did not go. Why they ended is the hangup
	// cause, which says it exactly — USER_BUSY, NO_ANSWER, ORIGINATOR_CANCEL,
	// UNALLOCATED_NUMBER — and inventing a missedReason for them would put a
	// second, vaguer answer beside a precise one. Naming the caller who
	// abandoned a direct extension would be worse still: SHORT_ABANDONED and
	// ABANDONED_WAITING already mean "the caller left".
	return ""
}

// isCallerGone reports whether the caller is the one who ended it, in the
// queue's own vocabulary: Cancel is the caller leaving, Timeout is the queue
// giving up on them. Anything else is read as not the caller's doing — the
// safer way round, because blaming a caller who did not hang up is the error a
// supervisor cannot see in the report.
func isCallerGone(queue QueueFacts) bool {
	return strings.EqualFold(strings.TrimSpace(queue.Cause), "Cancel")
}

// placerIsAHop reports whether the agent who placed the call belongs in its
// journey as well as in its fromNumber.
//
// Ordinarily they do not. The row already names them, and the journey of a
// call they stayed on to the end is the person they reached: one TRUNK leg,
// or one DIALING leg if nobody was. Two shapes need them named all the same.
// A call they placed to a bot has no leg dialled out, so nothing else on the
// row says a person was on it. And a call they handed on is a conversation
// carried by two people: the placer's stretch with the customer came first,
// and leaving it out drew a journey that started with the colleague who took
// over (#267) — while the same transfer on an inbound call names both agents.
//
// handedOver is placerHandedOver's answer, which assemble already has.
func placerIsAHop(dialled []*PartySnapshot, metBot, handedOver bool) bool {
	return (metBot && len(dialled) == 0) || handedOver
}

// placerHandedOver reports whether the agent who placed the call passed it on
// and left before it ended.
//
// Leaving early is not enough on its own. The call ends when its last leg
// does, so whichever side hangs up first leaves a few milliseconds before the
// end — an agent who says goodbye and hangs up would read as a transfer on
// every call they ended themselves. What a transfer adds is somebody new:
// the call went on to a queue, or a leg was dialled, after the placer's own
// conversation had begun. The legs the placer dialled to reach the customer
// were all created before that, so they never count.
//
// Any queue stay joined after the placer's conversation began is somebody
// new: the placer passed the customer to a queue.
func placerHandedOver(snap Snapshot, originator *PartySnapshot, end time.Time) bool {
	if originator.ReleasedAt == nil || !originator.ReleasedAt.Before(end) {
		return false
	}
	talked := FirstBridgeAt([]*PartySnapshot{originator})
	if talked.IsZero() {
		// Nobody was reached, so there was nothing to hand over.
		return false
	}
	for _, stay := range queueStays(snap) {
		if stay.JoinedAt.After(talked) {
			return true
		}
	}
	for i := range snap.Parties {
		if p := &snap.Parties[i]; p.Role != RoleOriginator && p.CreatedAt.After(talked) {
			return true
		}
	}
	return false
}

// teardownWindow is how soon after one leg of a bridge releases the switch
// takes its partner down. Propagation is milliseconds; a second is generous
// and still far shorter than any wait a caller sits through on their own.
const teardownWindow = time.Second

// endingCause is the hangup cause of a call whose placer handed it on: the
// cause of the leg whose release ended the call (#282). The placer's own leg
// ended at the hand-over, and its NORMAL_CLEARING read the same whether the
// customer gave up while the colleague's phone rang, the onward number was
// busy or the colleague hung up.
//
// The customer's leg is the one the call is about after the hand-over, so it
// decides: its cause, when it released last or released first and the rest
// followed it down. When a leg that could take the customer down released
// just before them, that leg's release is what did — the colleague hanging
// up, the onward number refusing — and the cause is that leg's
// (couldEndCustomer). Only when the customer's leg cannot be found, or the
// call outlived it, is the answer the last leg to release.
//
// Equal timestamps are the customer's: nothing says the other leg went
// first.
func endingCause(snap Snapshot, originator *PartySnapshot) string {
	var last *PartySnapshot
	for i := range snap.Parties {
		p := &snap.Parties[i]
		if p == originator || p.ReleasedAt == nil {
			continue
		}
		if last == nil || p.ReleasedAt.After(*last.ReleasedAt) {
			last = p
		}
	}
	if last == nil {
		return originator.ReleaseCause
	}
	customer := customerLeg(snap, originator)
	if customer == nil || customer.ReleasedAt == nil {
		return last.ReleaseCause
	}
	gone := *customer.ReleasedAt

	// The last leg able to take the customer down that released before they
	// did, if it went close enough before to have done it.
	var before *PartySnapshot
	for i := range snap.Parties {
		p := &snap.Parties[i]
		if p == originator || p == customer || p.ReleasedAt == nil || !p.ReleasedAt.Before(gone) {
			continue
		}
		if !couldEndCustomer(snap, originator, customer, p) {
			continue
		}
		if before == nil || p.ReleasedAt.After(*before.ReleasedAt) {
			before = p
		}
	}
	if before != nil && gone.Sub(*before.ReleasedAt) <= teardownWindow {
		return before.ReleaseCause
	}
	// Released last, or released first and the rest followed it down.
	if !last.ReleasedAt.After(gone.Add(teardownWindow)) {
		return customer.ReleaseCause
	}
	return last.ReleaseCause
}

// couldEndCustomer reports whether leg p's release can be what took the
// customer's leg down. Only two kinds of leg can:
//
//   - a leg bridged with the customer when it released: the colleague who
//     answered and hung up, or whose phone dropped. The switch tears down the
//     partner of a bridge that ends with a hangup.
//   - the leg the hand-over was dialling straight at: created at the hand-over
//     (no earlier than the placer's release, less the teardown window) and
//     not while the customer was waiting in a queue. Its refusal ends the
//     transfer's bridge application, and the customer with it: an extension
//     rejecting the transfer (CALL_REJECTED, live 01a161a2), an outside
//     number answering USER_BUSY.
//
// A queue's offer is neither. A phone the queue rang that was not answered
// (NO_ANSWER), or lost a ring-all race (LOSE_RACE), leaves the customer
// waiting in the queue; it releasing a moment before the customer gave up is
// a coincidence, not a cause.
func couldEndCustomer(snap Snapshot, originator, customer, p *PartySnapshot) bool {
	released := *p.ReleasedAt
	if bridgedAt(p, customer.ChannelID, released) || bridgedAt(customer, p.ChannelID, released) {
		return true
	}
	if originator.ReleasedAt == nil ||
		p.CreatedAt.Before(originator.ReleasedAt.Add(-teardownWindow)) {
		return false
	}
	for _, stay := range queueStays(snap) {
		if !p.CreatedAt.Before(stay.JoinedAt) && (stay.LeftAt.IsZero() || !p.CreatedAt.After(stay.LeftAt)) {
			return false // offered by the queue the customer was waiting in
		}
	}
	return true
}

// bridgedAt reports whether leg p was bridged to the channel other at moment
// t: a stretch that began by then and had not ended more than the teardown
// window before it. A hangup closes a leg's own stretch at its release, but
// the switch can report the unbridge a few milliseconds ahead of the hangup.
func bridgedAt(p *PartySnapshot, other string, t time.Time) bool {
	if other == "" {
		return false
	}
	for _, b := range p.Bridges {
		if b.OtherChannelID != other || b.StartedAt.After(t) {
			continue
		}
		if b.EndedAt.IsZero() || !b.EndedAt.Before(t.Add(-teardownWindow)) {
			return true
		}
	}
	return false
}

// customerLeg is the leg the placer was talking to: the other end of their
// first bridge. A placer whose bridge names no leg on the call falls back to
// the earliest leg dialled before that bridge began, which is the one they
// dialled to reach the customer.
func customerLeg(snap Snapshot, originator *PartySnapshot) *PartySnapshot {
	var first *BridgeSpan
	for i := range originator.Bridges {
		if b := &originator.Bridges[i]; first == nil || b.StartedAt.Before(first.StartedAt) {
			first = b
		}
	}
	if first == nil {
		return nil
	}
	for i := range snap.Parties {
		if p := &snap.Parties[i]; p != originator && p.ChannelID != "" && p.ChannelID == first.OtherChannelID {
			return p
		}
	}
	var earliest *PartySnapshot
	for _, p := range dialledLegs(snap) {
		if p.CreatedAt.After(first.StartedAt) {
			continue
		}
		if earliest == nil || p.CreatedAt.Before(earliest.CreatedAt) {
			earliest = p
		}
	}
	return earliest
}

// placerLeg is the hop of the agent who placed the call: their own time with
// whoever was on the other side. That is their bridges, not their leg's
// answer — click-to-dial rings the agent's phone first and it auto-answers in
// front of them, so answered-to-released would count the far end's ringing as
// the agent's. A leg the switch never bridged falls back to that span, which
// is all there is.
func placerLeg(originator *PartySnapshot, end time.Time) store.Leg {
	leg := store.Leg{Kind: "AGENT", Label: originator.Number}
	if originator.ReleasedAt != nil {
		end = *originator.ReleasedAt
	}
	if bridged := BridgedSec([]*PartySnapshot{originator}, end); bridged > 0 {
		leg.DurationSec = bridged
	} else if originator.AnsweredAt != nil {
		leg.DurationSec = max(0, int(end.Sub(*originator.AnsweredAt).Seconds()))
	}
	return leg
}

// joinedAt is when a leg joined the conversation, which is what the journey
// is ordered by: its first bridge, since answering is not being heard; else
// its answer; else when it was dialled. A leg that knows none of these is
// placed at the call's start rather than before it.
func joinedAt(snap Snapshot, p *PartySnapshot) time.Time {
	at := FirstBridgeAt([]*PartySnapshot{p})
	if at.IsZero() && p.AnsweredAt != nil {
		at = *p.AnsweredAt
	}
	if at.IsZero() {
		at = p.CreatedAt
	}
	if at.IsZero() {
		at = snap.CreatedAt
	}
	return at
}

// buildLegs writes the journey for the detail view, in the order its legs
// joined the conversation. bots are the ones the row's own bot_sec is the sum
// of, so the two cannot disagree with each other. withPlacer adds the hop of
// the agent who placed the call (placerIsAHop).
//
// In order of time, not of kind (#267).
//
// One QUEUE leg per stay (#283), each with its own wait and its own cancel
// reason: a caller answered in one queue and transferred to another passed
// through both, and the journey says so.
func buildLegs(snap Snapshot, stays []QueueFacts, originator *PartySnapshot, parties []*PartySnapshot, bots []botStay, withPlacer bool, end time.Time) []store.Leg {
	type hop struct {
		leg    store.Leg
		joined time.Time
	}
	var hops []hop
	if withPlacer {
		// The call is theirs from its first moment: they placed it.
		hops = append(hops, hop{placerLeg(originator, end), snap.CreatedAt})
	}
	for _, bot := range bots {
		// Labelled with the flow, as the bot labels the row it writes itself.
		//
		// Only a bot that joined is a hop (botStays): neither the flow the
		// call was placed for nor a bot leg nobody answered says the journey
		// reached it, and either would give an answered call that never did a
		// BOT hop of 0 s and no trunk.
		hops = append(hops, hop{store.Leg{Kind: "BOT", Label: bot.flowSlug, DurationSec: bot.sec}, bot.joined})
	}
	for _, stay := range stays {
		leg := store.Leg{Kind: "QUEUE", Label: stay.Name, DurationSec: stayWaitSec(stay)}
		if stay.CancelReason != "" {
			leg.Note = stay.CancelReason
		}
		hops = append(hops, hop{leg, stay.JoinedAt})
	}
	for _, agent := range parties {
		kind, label := journeyHop(snap, agent)
		leg := store.Leg{Kind: kind, Label: label}
		if agent.AnsweredAt != nil {
			end := snap.CreatedAt
			if agent.ReleasedAt != nil {
				end = *agent.ReleasedAt
			} else if snap.EndedAt != nil {
				end = *snap.EndedAt
			}
			leg.DurationSec = int(end.Sub(*agent.AnsweredAt).Seconds())
		} else {
			leg.Note = "did not answer"
		}
		hops = append(hops, hop{leg, joinedAt(snap, agent)})
	}
	// Stable, so legs that joined at the same moment keep the order above:
	// the placer before anyone they reached, the bot before the queue it
	// handed to, the queue before the phone it rang in the same second.
	slices.SortStableFunc(hops, func(a, b hop) int { return a.joined.Compare(b.joined) })
	var legs []store.Leg
	for _, h := range hops {
		legs = append(legs, h.leg)
	}
	return legs
}

// journeyHop is the kind and label leg p takes in the journey: AGENT for one of
// our own phones, TRUNK for a leg facing a carrier. Which legs face one depends
// on the leg's role.
//
// A leg the call reached out to is an agent's when it belongs to one, and a
// leg at one of our own phones is an agent's leg whether or not anybody is
// signed in there: it never left the building (#284). The extension is what
// the leg itself said, so a carrier caller whose number merely resembles one
// stays a trunk. Any other leg an outbound call dialled went through a
// carrier.
//
// The originator faces a carrier on any call that is not between our own
// extensions — the carrier's caller on an inbound call, the customer leg this
// platform created on an AI outbound one — unless one of our phones placed it
// (isAgentPlaced), when it is labelled as placerLeg labels it. An agent id on
// the originator does not make it ours: a carrier caller whose number matches
// a signed-in agent's extension carries their id for the screen pop (#105). On
// an internal call nothing faces a carrier, so a leg the dialplan spawned is
// not a trunk either (#313).
func journeyHop(snap Snapshot, p *PartySnapshot) (kind, label string) {
	if p.Role == RoleOriginator {
		switch {
		case isAgentPlaced(p), snap.CallType == events.CallTypeInternal:
			return "AGENT", p.Number
		default:
			return "TRUNK", p.Number
		}
	}
	switch {
	case p.AgentID != nil:
		return "AGENT", p.Number
	case p.ExtensionNumber != "":
		return "AGENT", p.ExtensionNumber
	case snap.CallType == events.CallTypeOutbound:
		return "TRUNK", p.Number
	default:
		return "AGENT", p.Number
	}
}

// unreachedJourney is the journey of a call buildLegs could draw no hop for:
// nobody on this side joined it.
//
// DIALING is the number being rung and nobody answering. It is not a state an
// answered call can be in: it would contradict the answered_at and bill_sec
// beside it. answered is the row's status, never the originator's own answer:
// an agent's phone auto-answers in front of them, so a click-to-dial whose
// trunk leg never came up (a gateway down, the agent hanging up first) was
// answered on nobody's side, and is NO_ANSWER and DIALING both.
//
// An answered call's one hop is the leg it was answered on (journeyHop), for
// as long as it lasted: the trunk facing the carrier — the caller of an
// inbound call, the customer leg of a call this platform placed — whose span
// is the window bill_sec measures, or, on a call between our own extensions,
// the leg it began on, which nobody bills. A call one of our phones placed
// is answered only when it reached somebody, and then has hops of its own; if
// one ever arrives here it is the placer's hop, counted from their bridges as
// everywhere else (placerLeg).
//
// A bot that was meant to take the call and never joined is not a hop, because
// it did not happen: BOT means the journey reached the bot (botStays), and the
// reader is told what was intended instead by flow_id, which the outbound
// originator stamps on the customer leg from its first moment, and why the call
// ended by hangupCause (BOT_BRIDGE_UNCONFIRMED, OVERFLOW). A 0 s BOT hop would
// have said the bot was there for no time at all (#313).
func unreachedJourney(snap Snapshot, originator *PartySnapshot, answered bool, end time.Time, dialled string) []store.Leg {
	if !answered {
		label := dialled
		if label == "" {
			label = originator.Number
		}
		return []store.Leg{{Kind: "DIALING", Label: label}}
	}
	if isAgentPlaced(originator) {
		return []store.Leg{placerLeg(originator, end)}
	}
	kind, label := journeyHop(snap, originator)
	leg := store.Leg{Kind: kind, Label: label}
	if originator.AnsweredAt != nil {
		leg.DurationSec = max(0, int(end.Sub(*originator.AnsweredAt).Seconds()))
	}
	return []store.Leg{leg}
}

// causeUserBusy is the switch's release cause for a callee whose line is in
// use, which is also what most networks report when a mobile declines.
// CALL_REJECTED is deliberately not counted: it is not a statement that the
// line was in use (#180).
const causeUserBusy = "USER_BUSY"

// calleeWasBusy reports whether an unanswered outbound call ended because the
// person dialled was busy. It refines the unanswered branch and is never asked
// of an answered call, so a later leg releasing USER_BUSY cannot undo an
// answer.
//
// The cause that counts is the one on the leg that went out towards the
// callee. On a call this platform placed that is the originator, because we
// created the customer's leg. On a call an agent placed it is a dialled leg:
// the originator is the agent's own leg, which auto-answers in front of them
// and releases with whatever ended their side, so its cause says nothing about
// the far end. Inbound calls never qualify: an agent leg releasing USER_BUSY
// in a queue is a missed delivery, not a busy caller.
func calleeWasBusy(snap Snapshot, originator *PartySnapshot, dialled []*PartySnapshot, placed bool) bool {
	if snap.CallType != events.CallTypeOutbound || originator == nil {
		return false
	}
	if !placed {
		return originator.ReleaseCause == causeUserBusy
	}
	for _, leg := range dialled {
		if leg.AnsweredAt == nil && leg.ReleaseCause == causeUserBusy {
			return true
		}
	}
	return false
}

// dialledLegs are the legs a call reached out to that are nobody's agent:
// the person an agent called. On an inbound call there are none — the bot's
// leg is the switch's own and is accounted for as the bot's share.
func dialledLegs(snap Snapshot) []*PartySnapshot {
	var out []*PartySnapshot
	for i := range snap.Parties {
		p := &snap.Parties[i]
		if p.Role == RoleOriginator || p.AgentID != nil || p.IsBotLeg {
			continue
		}
		out = append(out, p)
	}
	return out
}

// split separates the caller's leg from the agents'.
func split(snap Snapshot) (originator *PartySnapshot, agentLegs []*PartySnapshot) {
	for i := range snap.Parties {
		p := &snap.Parties[i]
		if p.Role == RoleOriginator {
			originator = p
			continue
		}
		if p.AgentID != nil {
			agentLegs = append(agentLegs, p)
		}
	}
	return originator, agentLegs
}

// QueueEvent records one member movement into the ledger.
//
// Not for the reports — those read cdrs. These rows are the call's journey
// rather than its outcome: which queues it crossed, which agents were offered
// it and declined, how long the caller had been waiting each time. A CDR keeps
// one queue id and one missed reason, so a call offered once and a call
// offered thirty-three times are the same row there. Read back by GET
// /calls/{callId}/queue-events.
func (a *CDRAssembler) QueueEvent(ctx context.Context, ev SwitchEvent, callID *uuid.UUID, agentID *uuid.UUID) {
	if a.queues == nil {
		return
	}
	queueID, ok := a.queues.QueueIDByName(ctx, ev.Queue)
	if !ok {
		return
	}
	a.queueEvent(ctx, ev, queueID, callID, agentID)
}

// queueEvent records one member movement with its queue already resolved, as
// Handle resolved it once for the waiting line, this row and the call's stay.
func (a *CDRAssembler) queueEvent(ctx context.Context, ev SwitchEvent, queueID uuid.UUID, callID *uuid.UUID, agentID *uuid.UUID) {
	var name string
	waitMs := 0
	switch ev.Kind {
	case KindQueueMemberJoined:
		name = store.QueueEventJoined
	case KindQueueAgentOffered:
		name = store.QueueEventOffered
	case KindQueueBridgeStart:
		name = store.QueueEventBridged
		if !ev.JoinedAt.IsZero() {
			waitMs = int(ev.OccurredAt.Sub(ev.JoinedAt).Milliseconds())
		}
	case KindQueueMemberLeft:
		// A member who left without being bridged abandoned or timed out;
		// one who was bridged simply finished.
		if ev.Cause == "Cancel" {
			name = store.QueueEventAbandoned
		} else {
			name = store.QueueEventLeft
		}
		if !ev.JoinedAt.IsZero() && !ev.LeftAt.IsZero() {
			waitMs = int(ev.LeftAt.Sub(ev.JoinedAt).Milliseconds())
		}
	default:
		return
	}

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := a.ledger.InsertQueueEvent(ctx, ev.OccurredAt, callID, queueID,
			name, agentID, waitMs); err != nil {
			a.log.Error("could not write the queue event",
				"queue", ev.Queue, "event", name, "error", err)
		}
	}()
}
