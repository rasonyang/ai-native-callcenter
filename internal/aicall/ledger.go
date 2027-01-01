// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"cmp"
	"context"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/transcript"
)

// Ledger is where finished AI calls are written down. Nil disables writing,
// which is what tests want.
type Ledger interface {
	InsertCDR(ctx context.Context, cdr store.CDR) error
	SaveCallCallback(ctx context.Context, callID uuid.UUID, queueID *uuid.UUID, phoneNumber string, isNumberChosen bool,
		message, callerName string) (store.Callback, store.CallbackSave, error)
	MarkRecordingStarted(ctx context.Context, callID uuid.UUID) error
	MarkCallEnded(ctx context.Context, callID uuid.UUID, endedAt time.Time) error
}

// callRecorder accumulates what one AI call will leave behind: the transcript
// as it happens, and the facts the CDR needs at the end.
//
// Ownership of the CDR follows the call, not the leg. A call the bot finishes
// — hangup, caller hung up, contained or failed — is the bot's to write. A
// call the bot hands to a person is not finished: the human path writes the
// one CDR at the real end, and the bot's share travels there as channel
// variables on the caller's leg. A call an agent placed to a bot number is the
// agent's call whoever it reached, so the human path writes its row whether or
// not the bot hands it on (callFacts.isPlacedByAgent). A bot leg whose session
// never started (no provider, a failed handshake, a failed start) is nobody's
// finished conversation: this recorder writes nothing and the human path
// writes the row, told so by the aicc_bot_started marker that is stamped only
// after Start succeeded (markStarted, stampSessionStarted).
type callRecorder struct {
	callID uuid.UUID
	// startedAt and answeredAt are the CDR's: when the call began and when the
	// carrier-facing leg was answered, which is when it became billable. Both
	// start out as the bot session's own start and move earlier once the call's
	// own timeline is known (setTimeline).
	startedAt  time.Time
	answeredAt time.Time
	// ringStartedAt is when the carrier-facing leg first sent a 180 or 183;
	// zero when it never did or the timeline is unknown. Only a call placed to
	// a customer reads it (ringSec, tech.ringStartedAt).
	ringStartedAt time.Time
	// botAnsweredAt is when the bot's leg came up. The bot's share of the call
	// (botSec) and the flow's time budget run from here, whatever the carrier
	// answer was: neither includes the time before the bot was reached.
	botAnsweredAt time.Time

	// transcript is the call's sole seq allocator and transcript writer. The
	// recorder posts to it rather than accumulating, so the bot phase is
	// readable while it happens instead of only after hangup.
	transcript *transcript.Actor

	// isRecordingStarted reads whether the switch has announced RECORD_START
	// for the call, and callEndsBy how long the call may still be up. Both are
	// taken as the session starts, while the call is certainly tracked, and
	// still answer after the call is gone (TimelineSource.RecordingFactsOf).
	isRecordingStarted func() bool
	callEndsBy         func(now time.Time) time.Time

	mu sync.Mutex

	// endedAt is when the conversation ended, for a row that is written later
	// than that (markEnded); zero is the moment finish runs.
	endedAt time.Time

	// isStarted says session.Start succeeded: there was a conversation, so
	// there is a bot share of the call and a row this recorder may write.
	isStarted bool

	isTransferred bool
	// transferQueue is the queue the caller was handed to, set when the
	// switch was told to move them and not when the tool accepted the
	// transfer (markHandedOver).
	transferQueue *uuid.UUID
	// transferSummary and transferReason are what the bot told the person it
	// was handing to. The human path's row carries them from the caller's
	// channel; a transfer that never ran leaves this row as the only one.
	transferSummary string
	transferReason  string
	// hangupReason is why the model ended the call (flow.HangupReasons,
	// #484), from the hangup that armed the ending; empty when none did.
	hangupReason string
	// endReason distinguishes how the conversation closed, for containment:
	// "" (caller hung up or failure), "HANGUP" (the bot closed it properly),
	// "TRANSFER".
	endReason   string
	hangupCause string
	// isSessionLimited says the platform, not the conversation, ended the
	// call: it ran out of the flow's time budget. Such a call is never
	// contained (03-data: is_contained), however it closed.
	isSessionLimited bool
	// isSilenceLimited says the platform hung the call up because neither
	// side had been audible for the silence limit (#798). Never contained.
	isSilenceLimited bool
	// unbackedClaims is each kind of claim the bot made with no tool call
	// behind it (claimWatch).
	unbackedClaims map[string]bool
	// machineKind is the kind of machine that marked the call as answered by
	// one (obs.Machine*): by its wording (#409) or by the assistant-shape rule
	// (#743), empty when nothing did.
	machineKind string
	// opening is what became of the call's opening line, empty until the
	// session has ended (markOpening).
	opening campaign.BotOpening
	// botSession is this bot session's number on the call. Turn numbers start
	// over when a caller is sent back to the bot, while transcript rows and the
	// unique utterance index are call-scoped (#579). botLineSeq numbers this
	// session's lines for their utterance ids; one turn can produce several
	// finals, so the turn cannot be the id.
	botSession int
	botLineSeq int
}

func newCallRecorder(callID uuid.UUID, startedAt time.Time, actor *transcript.Actor) *callRecorder {
	botSession := 1
	if actor != nil {
		botSession = actor.NewBotSession()
	}
	return &callRecorder{
		isRecordingStarted: func() bool { return false },
		callEndsBy:         func(time.Time) time.Time { return time.Time{} },

		callID:        callID,
		startedAt:     startedAt,
		answeredAt:    startedAt, // a bot answers the moment the leg is up
		botAnsweredAt: startedAt,
		transcript:    actor,
		botSession:    botSession,
	}
}

// setTimeline moves the row's startedAt and answeredAt to the call's own
// facts: createdAt is when the call began (the first leg created, for an
// outbound call the originate) and carrierAnsweredAt when the leg facing the
// carrier was answered. A zero value is unknown and leaves the bot session's
// start in place. ringStartedAt is when that leg first rang.
//
// Neither may be later than the bot session's start: the bot cannot be
// reached before the call began or before it was answered, so a later value is
// a clock that disagrees and the session's own start stands. The answer never
// precedes the start.
func (r *callRecorder) setTimeline(createdAt, carrierAnsweredAt, ringStartedAt time.Time) {
	r.ringStartedAt = ringStartedAt
	session := r.botAnsweredAt
	if !createdAt.IsZero() && createdAt.Before(r.startedAt) {
		r.startedAt = createdAt
	}
	if !carrierAnsweredAt.IsZero() && carrierAnsweredAt.Before(session) {
		r.answeredAt = carrierAnsweredAt
	}
	if r.answeredAt.Before(r.startedAt) {
		r.answeredAt = r.startedAt
	}
}

func (r *callRecorder) say(speaker, text string) {
	r.sayAt(speaker, text, time.Time{}, time.Time{})
}

// sayAt records one line of conversation with the times the words were said
// and, when the producer knows it, when they ended: a caller line's transcript
// can arrive after the bot's reaction to it, and the line stamped at arrival
// would read as if the bot had answered words nobody had said yet (#587). The
// end is what tells a response that began mid-sentence from one that answers
// the sentence (#1060). Zero is the arrival time, and no end known.
func (r *callRecorder) sayAt(speaker, text string, spokenAt, spokenUntil time.Time) {
	if text == "" {
		return
	}
	r.add(speaker, store.TranscriptKindText, text, nil, "", 0, 0, spokenAt, spokenUntil, time.Time{})
}

// sayBot records a bot line with the turn it belongs to, so a later cut can
// mark what of it the caller heard (#579). The utterance id is unique to the
// line — one turn can produce several finals — and the turn rides in
// content.turn. A line the session has already judged unheard is written with
// its mark: a stale cancellation can arrive after the next turn has begun,
// when no cut event will ever report it (#754).
func (r *callRecorder) sayBot(turn, lineInTurn int, text string, isUnheard bool) {
	r.sayBotAt(turn, lineInTurn, text, isUnheard, time.Time{})
}

// sayBotAt is sayBot with the time the line's response began. That start, not
// the final transcript's arrival, decides whether the turn can be a reaction
// to caller speech (#587).
func (r *callRecorder) sayBotAt(turn, lineInTurn int, text string, isUnheard bool, turnStartedAt time.Time) {
	if text == "" {
		return
	}
	r.mu.Lock()
	r.botLineSeq++
	lineSeq := r.botLineSeq
	r.mu.Unlock()
	content := map[string]any{"text": text}
	if isUnheard {
		content["heard"] = "NONE"
	}
	r.add(store.SpeakerBot, store.TranscriptKindText, text, content,
		"bot-"+strconv.Itoa(r.botSession)+"-"+strconv.Itoa(turn)+"-"+strconv.Itoa(lineSeq),
		turn, lineInTurn, time.Time{}, time.Time{}, turnStartedAt)
}

// markBotHeard reports how much of one line of a turn the caller heard: the
// milliseconds played, or none of it (#579).
func (r *callRecorder) markBotHeard(turn, lineInTurn int, played time.Duration, isUnheard bool) {
	if r.transcript == nil {
		return
	}
	playedMs := int(played.Milliseconds())
	if isUnheard {
		playedMs = -1
	}
	r.transcript.PostMark(transcript.Mark{BotSession: r.botSession, Turn: turn,
		LineInTurn: lineInTurn, PlayedMs: playedMs})
}

// markPlaybackMarks records what a flush of the leg's queue measured, line by
// line. It is the session's OnPlaybackMarks listener.
func (r *callRecorder) markPlaybackMarks(marks []PlaybackMark) {
	for _, mark := range marks {
		r.markBotHeard(mark.Turn, mark.LineInTurn,
			time.Duration(mark.PlayedMs)*time.Millisecond, mark.IsUnheard)
	}
}

// toolCall records the model asking for something.
//
// The name is both the line's text and part of its content. The ledger reads
// the content; the live stream carries only text, and a tool line whose text
// was empty reached the cockpit as "requested " and " answered" — the sentence
// with the one word that carried its meaning missing.
func (r *callRecorder) toolCall(name, args string) {
	r.toolCallAt(name, args, time.Time{})
}

// toolCallAt is toolCall with the start of the response the model asked in,
// so the transcript can tell a reaction that followed caller speech from a
// response already under way when it did (#587).
func (r *callRecorder) toolCallAt(name, args string, responseStartedAt time.Time) {
	r.add(store.SpeakerBot, store.TranscriptKindToolCall, name,
		map[string]any{"name": name, "args": args}, "", 0, 0, time.Time{}, time.Time{}, responseStartedAt)
}

// toolResult records what the tool answered and the phase the call moved to,
// if it moved.
//
// The output is recorded without its hint (flow.TranscriptOutput): the hint is
// instruction text for the model, not the tool's answer, and the transcript is
// read by people. The phase change it would have announced is kept as the
// node the call moved to.
func (r *callRecorder) toolResult(name, output, movedTo string) {
	content := map[string]any{"name": name, "output": flow.TranscriptOutput(output)}
	if movedTo != "" {
		content["movedTo"] = movedTo
	}
	r.add(store.SpeakerBot, store.TranscriptKindToolResult, name, content, "", 0, 0, time.Time{}, time.Time{}, time.Time{})
}

// add hands the line to the call's transcript actor. The bot's transcript is
// the model's own, not recognition of audio, so every line it writes is a
// final from a MODEL source.
func (r *callRecorder) add(speaker, kind, text string, content map[string]any, utteranceID string, turn, lineInTurn int, spokenAt, spokenUntil, productionStartedAt time.Time) {
	if r.transcript == nil {
		return
	}
	r.transcript.Post(transcript.Line{
		Speaker:             speaker,
		Kind:                kind,
		Text:                text,
		Content:             content,
		Source:              store.TranscriptSourceModel,
		IsFinal:             true,
		UtteranceID:         utteranceID,
		BotSession:          r.botSession,
		Turn:                turn,
		LineInTurn:          lineInTurn,
		SpokenAt:            spokenAt,
		SpokenUntil:         spokenUntil,
		ProductionStartedAt: productionStartedAt,
	})
}

// markTransferred records the decision to hand the caller to a person. It
// names no queue: the decision is not the handover (markHandedOver). The
// summary and reason are the decision's, so they are kept whether or not the
// caller is ever handed over.
func (r *callRecorder) markTransferred(summary, reason string) {
	r.mu.Lock()
	r.isTransferred = true
	r.endReason = "TRANSFER"
	r.transferSummary = summary
	r.transferReason = reason
	r.mu.Unlock()
}

// markHandedOver records the queue the caller was actually sent to, at the
// moment the switch is told to move them.
//
// At the decision it was too early. The transfer waits for the closing line,
// and in between the caller can hang up or the model can call hangup over it;
// the row this path then writes kept the queue all the same, and a call that
// never reached the queue was counted as one of the queue's calls — answered
// (the bot answered it) with no wait, so inside the service level too. A row
// with a queue is a caller who went there.
func (r *callRecorder) markHandedOver(queueID uuid.UUID) {
	r.mu.Lock()
	r.transferQueue = &queueID
	r.mu.Unlock()
}

// markHandoverFailed records that the transfer the switch was told to make
// never ran, because the switch refused it or never got to it (handover.go):
// the caller did not go to the queue. In the second case the conversation goes
// on. The decision's summary and reason stay; the queue and
// the TRANSFER ending go, so a later ending marks itself as it always does.
func (r *callRecorder) markHandoverFailed() {
	r.mu.Lock()
	r.isTransferred = false
	r.transferQueue = nil
	if r.endReason == "TRANSFER" {
		r.endReason = ""
	}
	r.mu.Unlock()
}

func (r *callRecorder) markUnbackedClaim(kind string) {
	r.mu.Lock()
	if r.unbackedClaims == nil {
		r.unbackedClaims = map[string]bool{}
	}
	r.unbackedClaims[kind] = true
	r.mu.Unlock()
}

func (r *callRecorder) unbackedClaimList() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.unbackedClaims) == 0 {
		return nil
	}
	return slices.Sorted(maps.Keys(r.unbackedClaims))
}

func (r *callRecorder) markHangup() {
	r.mu.Lock()
	if r.endReason == "" {
		r.endReason = "HANGUP"
	}
	r.mu.Unlock()
}

// markHangupReason records why the model ended the call (#484). It reaches the
// row as userData.botReason, the key a transfer's reason is kept under, on a
// row this recorder writes for a call the bot hung up.
func (r *callRecorder) markHangupReason(reason string) {
	r.mu.Lock()
	r.hangupReason = reason
	r.mu.Unlock()
}

// hangupCauseSessionLimit is what a call ended by the flow's time limit is
// released with (02 §7).
const hangupCauseSessionLimit = "SESSION_LIMIT"

// markSessionLimit records that the call reached the flow's time limit. It
// says why the call ended, not how: the transfer or hangup that follows marks
// that as it always does.
//
// The SESSION_LIMIT cause reaches the ledger only on a row this recorder
// writes as the final one: a hangup, or a caller gone before the handover. A
// transferred call's row is the human path's, which replaces this provisional
// one with the final leg's cause and carries the reason as
// userData.botReason (#230).
func (r *callRecorder) markSessionLimit() {
	r.mu.Lock()
	r.isSessionLimited = true
	r.hangupCause = hangupCauseSessionLimit
	r.mu.Unlock()
}

// hangupCauseSilenceLimit is what a call hung up for neither side being
// audible for AICC_BOT_SILENCE_LIMIT is released with (#798).
const hangupCauseSilenceLimit = "SILENCE_LIMIT"

// markSilenceLimit records that the platform ended the call for its silence.
// The hangup is the bot's own row, like a plain time-limit hangup: the cause
// is SILENCE_LIMIT and the call is never contained.
func (r *callRecorder) markSilenceLimit() {
	r.mu.Lock()
	r.isSilenceLimited = true
	r.hangupCause = hangupCauseSilenceLimit
	if r.endReason == "" {
		r.endReason = "HANGUP"
	}
	r.mu.Unlock()
}

// markMachineAnswered records that the call was marked as answered by a
// machine, by its wording (#409) or by the assistant-shape rule (#743). Like
// the session's mark it is set once: the first kind is kept. It reaches the
// row as userData.botMachineKind (#664).
func (r *callRecorder) markMachineAnswered(kind string) {
	r.mu.Lock()
	if r.machineKind == "" {
		r.machineKind = kind
	}
	r.mu.Unlock()
}

// markOpening records what became of the call's opening line, as the session
// said when it ended. It reaches the row as userData.botOpening (#1180).
func (r *callRecorder) markOpening(opening campaign.BotOpening) {
	r.mu.Lock()
	r.opening = opening
	r.mu.Unlock()
}

// markStarted records that the session started. Until then finish writes
// nothing.
func (r *callRecorder) markStarted() {
	r.mu.Lock()
	r.isStarted = true
	r.mu.Unlock()
}

func (r *callRecorder) markFailed(cause string) {
	r.mu.Lock()
	r.endReason = "FAILED"
	r.hangupCause = cause
	r.mu.Unlock()
}

// markEnded fixes the end of the call on the row at now: what still runs before
// finish writes it (callActions.settleRequest) is no part of the call.
func (r *callRecorder) markEnded() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.endedAt = time.Now()
}

// finish writes what this call leaves behind.
//
// The transcript is always the bot's to write — no one else saw the
// conversation. The CDR is the final one only when the call ended here; for a
// transferred call the row written is provisional (below).
//
// A call whose session never started writes no row at all: the bot answered
// but never ran a conversation, so a row from here would be a 0-3 s BOT-only
// stub that hides the caller's queue stay and agent. The human path writes the
// row of that call, because the marker stampSessionStarted sets is absent from
// the caller's channel.
func (r *callRecorder) finish(ledger Ledger, call *callFacts, log *slog.Logger) {
	r.mu.Lock()
	isStarted := r.isStarted
	r.mu.Unlock()
	if !isStarted {
		log.Info("the conversation never started; the human path writes this call's row")
		return
	}
	if ledger == nil {
		return
	}
	// A call an agent's phone placed to a bot number belongs to the human
	// path, which writes the one CDR with the agent on it. Written here, the
	// row had the bot as its only leg, no agent, was marked contained and
	// billed the agent for the whole call (#76, #104). The bot's share has
	// been stamped onto the agent's channel, where the assembler reads it.
	if call.isPlacedByAgent() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	r.mu.Lock()
	endReason := r.endReason
	hangupCause := r.hangupCause
	transferQueue := r.transferQueue
	transferSummary := r.transferSummary
	transferReason := r.transferReason
	hangupReason := r.hangupReason
	isSessionLimited := r.isSessionLimited || r.isSilenceLimited
	machineKind := r.machineKind
	endedAt := cmp.Or(r.endedAt, time.Now())
	// Known on a call placed to a customer whose provider did not fail.
	opening := r.opening
	if endReason == "FAILED" || !call.isPlacedToCustomer {
		opening = ""
	}
	r.mu.Unlock()
	unbackedClaims := r.unbackedClaimList()

	// A transferred call is normally the human path's row to write, and this
	// one is provisional: it is replaced the moment that path writes, because
	// the row that says more of the call wins, whichever is written first (see
	// InsertCDR).
	//
	// It is written all the same, because "transferred" is decided when the
	// bot calls the tool and the caller is not handed on until the closing
	// sentence has been heard. A caller who hangs up during the goodbye leaves
	// the mark set with nothing having happened, and there is no failure to
	// react to — no transfer was ever attempted. Declining to write here lost
	// those calls from the ledger entirely: the bot answered, spoke, decided,
	// and the call appeared nowhere at all.
	//
	// Such a caller went to nobody, so that row stays ANSWERED. Once the switch
	// was told to move them (markHandedOver) they are waiting for a person and
	// nobody has taken the call: NO_ANSWER, with no missedReason because they
	// are not missed yet. The final row says which it became (#1042).
	status := store.CDRStatusAnswered
	switch {
	case endReason == "FAILED":
		status = store.CDRStatusFailed
	case transferQueue != nil:
		status = store.CDRStatusNoAnswer
	}
	if hangupCause == "" {
		hangupCause = "NORMAL_CLEARING"
	}
	botSec := int(endedAt.Sub(r.botAnsweredAt).Seconds())

	// Which end is which depends on who called whom, and the two facts we
	// have do not move: the DID is always this side and the ANI is always the
	// far side. On a call that came in, the far side is the caller and the DID
	// is what they dialled. On a call the bot placed to a customer, the far
	// side is the person answering and the DID is the number shown to them.
	// A call an agent placed to a DID is not written here at all (finish).

	fromNumber, toNumber := call.fromNumber, call.did
	if call.isPlacedToCustomer {
		fromNumber, toNumber = call.did, call.fromNumber
	}

	// The bot's summary goes under the keys the human path writes it with
	// (telephony's CDRAssembler.assemble), so a reader finds the same fields
	// whichever path wrote the row. Without it a transfer the caller hung up
	// on lost the summary from the ledger, though the bot had produced it.
	//
	// A call the bot hung up carries the model's reason for it (#484) under
	// the same botReason, unless a transfer's reason is already there (a
	// transfer that never ran, then a hangup): that one says why the caller
	// was going to a person, which the row cannot say otherwise.
	//
	// A call marked as answered by a machine (#409, #743) carries the
	// machine's kind as botMachineKind (#664), however it ended, and a call
	// placed to a customer what became of its opening line as botOpening
	// (#1180), over a value of its own business data's. A call with
	// none of these keeps the business data it was placed with, the same map.
	userData := call.userData
	botReason := transferReason
	if botReason == "" && endReason == "HANGUP" {
		botReason = hangupReason
	}
	if transferSummary != "" || botReason != "" || machineKind != "" || opening != "" {
		userData = maps.Clone(call.userData)
		if userData == nil {
			userData = map[string]any{}
		}
		if transferSummary != "" {
			userData["botSummary"] = transferSummary
		}
		if botReason != "" {
			userData["botReason"] = botReason
		}
		if machineKind != "" {
			userData["botMachineKind"] = machineKind
		}
		if opening != "" {
			userData[store.CDRUserDataBotOpening] = string(opening)
		}
	}

	// Ringing before the first answer. On a call placed to a customer it is the
	// carrier-facing leg's: from its first 180 or 183 to its answer, 0 when it
	// never rang (the same rule as telephony's CDR assembly). Otherwise from the
	// call's start to the answer, zero when the timeline is unknown.
	ringSec := max(0, int(r.answeredAt.Sub(r.startedAt).Seconds()))
	tech := call.tech
	if call.callType == callTypeOutbound && call.isPlacedToCustomer {
		ringSec = 0
		if !r.ringStartedAt.IsZero() {
			ringSec = max(0, int(r.answeredAt.Sub(r.ringStartedAt).Seconds()))
			tech = maps.Clone(call.tech)
			if tech == nil {
				tech = map[string]any{}
			}
			tech[store.CDRTechRingStartedAt] = store.FormatRingStartedAt(r.ringStartedAt)
		}
	}

	cdr := store.CDR{
		CallID:     r.callID,
		StartedAt:  r.startedAt,
		AnsweredAt: r.answeredAt,
		EndedAt:    endedAt,
		CallType:   string(call.callType),
		Language:   call.language,
		FromNumber: fromNumber,
		ToNumber:   toNumber,
		DID:        call.did,
		FlowID:     call.flowID,
		QueueID:    transferQueue,
		BotSec:     botSec,
		// The carrier bills a call the bot answered exactly as it bills one a
		// person answered — from the answer to the end.
		BillSec:     max(0, int(endedAt.Sub(r.answeredAt).Seconds())),
		TotalSec:    int(endedAt.Sub(r.startedAt).Seconds()),
		RingSec:     ringSec,
		Status:      status,
		HangupCause: hangupCause,
		// Contained: the bot answered and finished the call itself, properly —
		// not because the platform's time limit made it.
		IsContained: status == store.CDRStatusAnswered && endReason == "HANGUP" &&
			!isSessionLimited,
		// Never intent: only an ingested object (MarkRecorded) sets it.
		HasRecording:       false,
		IsRecordingStarted: r.isRecordingStarted(),
		// The bot leaving is not the call ending: the caller may be on their
		// way to a queue, by this path's transfer or by the dialplan's.
		CallEndsByAt:   r.callEndsBy(endedAt),
		UnbackedClaims: unbackedClaims,
		UserData:       userData,
		Tech:           tech,
		Legs: []store.Leg{{
			Kind:        "BOT",
			Label:       call.flowSlug,
			DurationSec: botSec,
		}},
	}
	if err := ledger.InsertCDR(ctx, cdr); err != nil {
		log.Error("could not write the cdr", "error", err)
		return
	}
	// A RECORD_START processed while the row was being written found no row to
	// mark (CDRAssembler.RecordingStarted), and this write did not carry it.
	if !cdr.IsRecordingStarted && r.isRecordingStarted() {
		if err := ledger.MarkRecordingStarted(ctx, r.callID); err != nil {
			log.Error("could not note on the cdr that a recording started", "error", err)
		}
	}
	// Likewise a call that finished while the row was being written.
	if !cdr.CallEndsByAt.IsZero() && r.callEndsBy(endedAt).IsZero() {
		if err := ledger.MarkCallEnded(ctx, r.callID, time.Now()); err != nil {
			log.Error("could not note on the cdr that the call ended", "error", err)
		}
	}
}

// transcriptActor returns the actor that owns this call's transcript order, or
// nil when transcripts are switched off. A bot answers the moment its leg is
// up, so the actor's offsets are anchored there.
func (o *Orchestrator) transcriptActor(callID uuid.UUID, direction callType) *transcript.Actor {
	if o.cfg.Transcripts == nil {
		return nil
	}
	return o.cfg.Transcripts.For(callID, events.CallType(direction), time.Now().UTC())
}

// callFacts is what the orchestrator knows about the call that the recorder
// does not learn from events.
type callFacts struct {
	callType callType
	// isPlacedToCustomer: the AI-outbound bridge placed this call to a customer.
	isPlacedToCustomer bool
	language           string
	fromNumber         string
	did                string
	flowID             *uuid.UUID
	flowSlug           string
	tech               map[string]any
	// userData is business data the request attached when it placed the call.
	userData map[string]any
}

// isPlacedByAgent reports whether an agent's phone placed this call to the bot
// number, as click-to-dial or the keypad do. The dialplan types such a call
// OUTBOUND (or INTERNAL) while a caller from outside sends no type and is
// INBOUND, and the application's own AI outbound bridge says so with
// isPlacedToCustomer.
func (f *callFacts) isPlacedByAgent() bool {
	return f != nil && f.callType != callTypeInbound && !f.isPlacedToCustomer
}

// isOutboundToCustomer reports whether the platform placed this call to a
// customer: a campaign call or an ad-hoc AI outbound dial, never an inbound
// call, an internal one, or one an agent placed to the bot's number. A call
// that listens before it opens (listensFirst) and one judged for a machine's
// wording (Config.IsPlacedToCustomer, #409) are such calls.
func (f *callFacts) isOutboundToCustomer() bool {
	return f != nil && f.isPlacedToCustomer
}

// callType mirrors the domain enum without importing the events package into
// every test.
type callType string

const (
	callTypeInbound  callType = "INBOUND"
	callTypeOutbound callType = "OUTBOUND"
	callTypeInternal callType = "INTERNAL"
)

// stampBotShare writes the bot's part of the story onto the caller's channel,
// so the CDR the human path writes after a transfer carries it.
func (a *callActions) stampBotShare(facts *callFacts) {
	a.stampChannel("aicc_language", facts.language)
	a.stampFlow(facts)
	a.stampChannel("aicc_did", facts.did)
}

func (a *callActions) stampFlow(facts *callFacts) {
	if facts.flowID != nil {
		a.stampChannel("aicc_flow_id", facts.flowID.String())
	}
	if facts.flowSlug != "" {
		a.stampChannel("aicc_flow_slug", facts.flowSlug)
	}
}

// stampAtStart writes onto the caller's channel, as the conversation begins,
// what a row the human path writes must know however the call ends.
//
// An agent's call to a bot number is the human path's row from the start, and
// the agent can hang up before the bot says anything, so it gets the whole
// share now (finish). Every other call gets the flow: the human path also
// writes the row of a call whose bot session died with the process
// (IsBotAbandoned), and the hand-over that would have stamped the flow never
// came, so the row named no flow though the bot had answered and run one, where
// the contract's CDR.flowId says every call the bot answered has it (#313).
//
// Not aicc_bot_sec: that variable alone is what says a call was handed over.
func (a *callActions) stampAtStart() {
	if a.callerChannel == "" || a.facts == nil {
		return
	}
	if a.facts.isPlacedByAgent() {
		a.stampBotShare(a.facts)
		return
	}
	a.stampFlow(a.facts)
}

// stampSessionStarted tells the human path the bot's session started and that
// the bot will write the row of a call it keeps.
//
// This marker, not aicc_bot_sec, is what says so: aicc_bot_sec alone means the
// call was handed over. A bot leg that answered without the marker never ran a
// conversation (finish writes nothing for it), so the human path writes its
// row. Stamped on every call, an agent-placed one included, where it is
// harmless.
func (a *callActions) stampSessionStarted() {
	a.stampChannel("aicc_bot_started", "true")
}

// stampBotSec writes how long the caller was with the bot, and belongs at the
// moment they are handed on rather than the moment the bot decided to hand
// them on: a transfer waits for the closing sentence to be heard, and the
// caller is with the bot while it plays.
//
// Written at the decision it was short by the length of the goodbye, and the
// assembler — which reads the bot leg's own bridge and prefers it — warned
// about the disagreement on every correctly transferred call. A warning that
// fires every time is one nobody reads.
func (a *callActions) stampBotSec(recorder *callRecorder) {
	botSec := int(time.Since(recorder.botAnsweredAt).Seconds())
	a.stampChannel("aicc_bot_sec", strconv.Itoa(botSec))
}

// stampUnbackedClaims writes the claims the bot made with no tool call behind
// them onto the caller's channel, so the row the human path writes carries
// them as the bot's own row would have. It runs as each claim is recorded and
// again at the handover, for the reason stampBotSec gives: the closing line is
// still the bot's to say.
func (a *callActions) stampUnbackedClaims(recorder *callRecorder) {
	a.stampChannel("aicc_bot_unbacked_claims", strings.Join(recorder.unbackedClaimList(), ","))
}
