// SPDX-License-Identifier: Apache-2.0

// Package aicall joins one telephone leg to one speech model: audio in both
// directions, barge-in, keypresses, and the lifecycle that ends both sides
// together. It makes no conversational decisions — those belong to the flow
// engine, which consumes the events this package publishes.
package aicall

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/echoprobe"
	"github.com/rasonyang/ai-native-callcenter/internal/media"
	"github.com/rasonyang/ai-native-callcenter/internal/obs"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

// frameDurationMs is how much audio one frame carries. It is the unit played
// time is counted in.
const frameDurationMs = 20

type EventType string

const (
	// EventTypeReady means the model is configured and the greeting is coming.
	EventTypeReady EventType = "READY"
	// EventTypeCustomerSaid and EventTypeBotSaid are transcript events.
	EventTypeCustomerSaid EventType = "CUSTOMER_SAID"
	EventTypeBotSaid      EventType = "BOT_SAID"
	// EventTypeToolCall is the model asking for something to be done.
	EventTypeToolCall EventType = "TOOL_CALL"
	// EventTypeTurnDone closes a turn, whether it completed or was cut short.
	// It means the model has finished producing, not that the caller has
	// finished hearing.
	EventTypeTurnDone EventType = "TURN_DONE"
	// EventTypePlaybackDone means the last of that audio has left for the
	// caller. Anything that must not happen mid-sentence — a transfer, a
	// hangup — waits for this rather than for TURN_DONE.
	EventTypePlaybackDone EventType = "PLAYBACK_DONE"
	// EventTypeNoInput is dead air: the caller has said nothing since the bot
	// stopped speaking.
	EventTypeNoInput EventType = "NO_INPUT"
	// EventTypeBargeIn is the caller taking the floor back, seen by the
	// session (bargeIn) or by the provider's turn detection, which cancelled
	// the turn first (Event.IsByProvider).
	EventTypeBargeIn EventType = "BARGE_IN"

	// EventTypeCallerSpeech is the provider reporting that the caller started
	// to speak, whether or not the bot held the floor. A barge-in is reported
	// only when there was something to cut, so this is the one signal that the
	// caller took a turn in the quiet after the bot: the unhung-farewell grace
	// is cancelled by it, on the speech start and not on its transcript, so a
	// caller mid-sentence is never hung up on (farewell.go).
	EventTypeCallerSpeech EventType = "CALLER_SPEECH"
	// EventTypeDigit is a keypress.
	EventTypeDigit EventType = "DIGIT"
	// EventTypeFailed means the conversation cannot continue and the call must
	// go somewhere a person can take it.
	EventTypeFailed EventType = "FAILED"
	// EventTypeEnded is the last event on the stream.
	EventTypeEnded EventType = "ENDED"
)

// Event is one thing that happened on an AI call.
type Event struct {
	Type EventType

	// Turn numbers the model turn an event belongs to (TURN_DONE,
	// PLAYBACK_DONE, TOOL_CALL and BOT_SAID; on a BARGE_IN, the
	// turn that was cut; on a NO_INPUT, the last turn before the silence, zero
	// before any). A consumer sequencing an action "after the line that is
	// about to be spoken" compares turn numbers: the turn a tool call arrived
	// in is not the turn its closing line plays in.
	Turn int

	// BotLine is, on a BOT_SAID, the line's ordinal inside Turn: one turn can
	// produce several finals, and the transcript marks what the caller heard
	// of each (#579).
	BotLine int

	// Text is transcript text, a digit, or a failure message. On a NO_INPUT
	// with IsCallerUnanswered it is the caller's last final transcript with
	// words since a response last started, empty when the engine transcribed
	// nothing.
	Text    string
	IsFinal bool

	// SpokenAt is, on a CUSTOMER_SAID, when the caller's speech began: the
	// time the provider reported it starting (Event.StartedAt), which can be
	// well before the transcript that carries these words arrived — after the
	// model may already have reacted to them. Zero where the provider reports
	// no speech start.
	SpokenAt time.Time

	// SpokenUntil is, on a CUSTOMER_SAID, when the caller's speech ended: the
	// time the provider reported it stopping (Event.EndedAt). A response that
	// began before it is not a reaction to these words, however late their
	// transcript arrives (#1060). Zero where the provider reports no end, or
	// the transcript beat it.
	SpokenUntil time.Time

	// TurnStartedAt is, on a final BOT_SAID or a TOOL_CALL, when the response
	// carrying it began. A response that began before the caller spoke cannot
	// be a reaction to that speech even when its final transcript or tool call
	// arrives later.
	TurnStartedAt time.Time

	// IsCallerUnanswered is set on a NO_INPUT from the same decision that logs
	// "caller turn went unanswered reason=NO_INPUT": a turn measurement was
	// open and no response started since speech_stopped. The caller spoke and
	// the engine dropped the turn; Text then carries what was transcribed.
	IsCallerUnanswered bool

	ToolCallID string
	ToolName   string
	ToolArgs   string

	// Unplayed is, on a BARGE_IN, how much of the bot's audio was still queued
	// for the caller when they took the floor. Read before the flush empties
	// the queue; the armed ending needs it to tell an acknowledgement of the
	// closing line ("bye now") from a caller cutting in on it.
	Unplayed time.Duration
	// Played is, on a BARGE_IN, how much of the cut turn's audio the caller
	// had heard when they took the floor (the flush's played time). Negative
	// when not known: nothing of the turn ever reached the leg. With Unplayed
	// it dates the cut inside the closing line (cutInFinalSentence).
	Played time.Duration
	// IsGenerating is, on a BARGE_IN, whether the cut turn was still being
	// generated: the provider had not finished making it, so how long it would
	// have played is not known. An armed ending counts such a cut over its
	// closing line as an interruption, but never dates it inside the line
	// (callActions.onBargeIn, #493).
	IsGenerating bool
	// IsByProvider marks a BARGE_IN the provider reported: its own turn
	// detection heard the caller and cancelled the turn before the session saw
	// them speak, and the session learned of it from the cancellation. Clear
	// when the session took the floor back itself (speech it was told of, a
	// keypress). One cut is reported once, by whichever side saw it first.
	IsByProvider bool
	// HasAudio is, on a TURN_DONE or a PLAYBACK_DONE, whether the turn queued
	// any audio for the caller. A turn that only made a tool call plays nothing, and its
	// playback "finishes" at once.
	HasAudio bool

	// IsBackchannel marks a final CUSTOMER_SAID that was only an
	// acknowledgement ("mm-hmm", "嗯"), or a pickup greeting ("喂") over the
	// opening line, said over the bot's audio and held, not
	// taken as the caller's turn (docs/design/11-backchannels.md). It is
	// recorded as the caller's words and is otherwise nothing: it does not
	// reach the flow, the farewell watch or the dead-air accounting.
	IsBackchannel bool

	// cut, on a TOOL_CALL, is the cut the call's response answers, when the
	// engine cut the bot by itself and the verdict on the words is still
	// pending or known (openCut).
	cut *openCut

	// openingCut, on a final CUSTOMER_SAID, is the cut of the bot's opening
	// line that these words made, when they were only a greeting ("喂"), or
	// were left unknown by a blank transcript before the opening had been said
	// again (#610): the opening is owed once more (Session.SayOpeningAgain).
	openingCut *openCut

	// openingTail, on the cut handed to openCut, is where it fell in the
	// opening's queued rest behind a later turn.
	openingTail *openingTail

	// isAckCut, on a final CUSTOMER_SAID from a self-cutting engine, says
	// judgeCut found these words to be an acknowledgement that cut the bot: the
	// open cut's, or that of a cut a later one replaced first. Not for a cut
	// whose verdict says the opening again. Only the orchestrator reads it
	// (ack_loop.go, #635).
	isAckCut bool

	// assistantShape, on a final CUSTOMER_SAID, is the hit of the rule that
	// recognised a call assistant playing the customer (#743,
	// assistant_shape.go), when this final made it: the call is to be ended
	// (assistant_ending.go). Nil on every other event.
	assistantShape *assistantHit

	// soFar is, on a TOOL_CALL, what the response that made the call had said
	// and queued when the call arrived, and how many calls it had made before
	// it; on a TURN_DONE, the turn's words (soFar.text). Read at emit, like
	// cut, because the session runs ahead of the orchestrator and its state
	// has moved on by the time the event is handled (#484).
	soFar responseSoFar

	// answered, on a TOOL_CALL and on the TURN_DONE of a turn that was not
	// cancelled, is the caller utterance the response answers (caller_turns.go),
	// nil when the caller had said nothing it could;
	// calledAt is when the call arrived. Read at emit, like cut. Only the
	// orchestrator in this package reads them (the lead guard, #612).
	answered *callerTurn
	calledAt time.Time

	// IsInterrupted marks a TURN_DONE whose turn was cut short — by the
	// caller, by a keypress, or to make room for another turn — or dropped
	// unheard because its words were only tool talk (tool_talk.go). Such a
	// turn never reaches PLAYBACK_DONE, and what it produced is not a line
	// anybody can count on having been said.
	IsInterrupted bool
	// IsDropped marks, beside IsInterrupted, the TURN_DONE of a turn the
	// tool-talk gate dropped unheard: nobody cut it, and an armed ending whose
	// closing line was due in it asks for the line again
	// (callActions.onTurnDropped).
	IsDropped bool

	// isOpeningUnplayed, on a TURN_DONE, says the turn was the opening or its
	// replay and nothing of it was played (nothing_played.go, #798): the
	// orchestrator says it again once.
	isOpeningUnplayed bool

	// isOpeningCall, on a TOOL_CALL, says the call was made by the opening's
	// own response (the opening or its replay) before any of that response
	// was audible, or after another such call of it: it waits for the
	// response's end, which decides whether it runs (opening_calls.go, #733).
	// isOpeningCallRefused, on that response's TURN_DONE, says nothing of it
	// was audible after all: none of those calls is run. isOpeningDropped, on
	// a TURN_DONE, says the turn was the opening or its replay, dropped as
	// tool talk, and the orchestrator is to say it again
	// (Session.sayDroppedOpeningAgain): its calls' answers go first, or the
	// call still listens for the callee. isLate, on a TOOL_CALL, says the call
	// arrived after its response had ended, so no TURN_DONE follows for it: a
	// provider can finish a call of a response its watchdog gave up (#998). A
	// late call is isOpeningCall only when nothing of that response was
	// audible.
	isLate               bool
	isOpeningCall        bool
	isOpeningCallRefused bool
	isOpeningDropped     bool

	// isAbandoned, on a TURN_DONE, says the provider's watchdog gave the
	// response up (provider.Event.IsAbandoned): it answered nothing.
	isAbandoned bool

	// ackTurn is the caller utterance that was the acknowledgement, on the cut
	// given to Config.OnCutAcknowledged; nil when the engine reported no speech
	// for it.
	ackTurn *callerTurn

	// isUnheard, on a final BOT_SAID and on a
	// TURN_DONE, says the caller heard none of the turn: no audible frame of it
	// was played (unheard_turn.go, #754). The words stay in the transcript and
	// are judged for nothing, and a tool batch closed at an unheard TURN_DONE
	// is not counted as one whose response spoke (#789).
	isUnheard bool

	// isLineUnheard, on a final BOT_SAID, says this line of the turn had no
	// audio queued before the turn's flush, although an earlier line of the
	// same turn may have played in part (#579).
	isLineUnheard bool

	// isUnheardByCallerSpeech, beside isUnheard on a TURN_DONE, says the turn
	// was cancelled because the caller spoke: the caller is speaking and the
	// provider answers that speech itself, so an unheard batch still closes
	// quietly (#789). An abandoned turn, or one cancelled for another reason,
	// leaves it false and its batch goes the ordinary way.
	isUnheardByCallerSpeech bool

	// IsAside marks the BOT_SAID, TURN_DONE and PLAYBACK_DONE of a turn that
	// said an aside (SpeakAside): words the application put in while it
	// worked, not a reply of the model's. It is no closing line and no reply
	// to the caller.
	IsAside bool

	// isPhaseLine, on a BOT_SAID, TURN_DONE or PLAYBACK_DONE, says the turn is the one the
	// session took for a non-terminal phase's own line (SpeakPhaseLine,
	// phase_line.go); isCallerActed, on its TURN_DONE, that the caller spoke or
	// pressed a key while it was being made, and isTextCut that the words in
	// soFar are the first maxTurnTextBytes of more.
	isPhaseLine   bool
	isCallerActed bool
	isTextCut     bool
	// isLineReasked, on a TURN_DONE, says the provider has already asked for the
	// line again after this turn, which called a tool and said nothing
	// (provider.Event.IsLineAskedAgain on the response's end): the watch of a
	// phase's line follows that turn and asks nothing itself.
	isLineReasked bool

	Err error
}

// Config parameterises one bridged call.
type Config struct {
	// Session is the model configuration. Its audio formats are filled in from
	// the negotiated law and the provider profile.
	Session provider.SessionConfig

	// BargeGuard is how long after the bot starts speaking that speech
	// detection is ignored.
	//
	// This exists because of what happens on a real line rather than in a lab:
	// the bot's own voice returns through the caller's handset or speakerphone,
	// the provider's detector hears speech, and the bot interrupts itself
	// mid-greeting. Zero uses the default; negative disables the guard.
	BargeGuard time.Duration

	// NoInput is how long of a silent caller, after the bot has finished
	// speaking, counts as dead air. Zero uses the default; negative disables
	// the check.
	NoInput time.Duration

	// IsGreetingGated holds the request for the opening turn until the
	// caller's media path is up. False asks for the greeting the moment the
	// model session is ready. GreetingMediaWait is the grace once gated: zero
	// waits for the first inbound RTP however long (the UAS's first-media
	// timeout still ends a call whose media never starts), positive opens the
	// gate at the first inbound RTP or after this long, whichever is first.
	IsGreetingGated   bool
	GreetingMediaWait time.Duration

	// IsCallerFirst makes the call listen before it opens (#594): the opening
	// is held on its way to the caller until the callee's greeting has ended, a
	// fixed wait has passed or the hard cap is reached, and the uplink only
	// listens meanwhile (nothing is sent to the model). The orchestrator sets
	// it for a call this platform placed to a customer whose flow asks for it
	// (global.isCallerFirst); on any other call it is false. It composes with
	// IsGreetingGated: the opening waits for both.
	IsCallerFirst bool
	// CallerFirstWait is how long after the answer the opening waits for a
	// callee who says nothing when IsCallerFirst is true (#603), from the
	// flow's global.callerFirstWaitMs (500 to 4000 ms). Zero uses the default
	// (2000 ms). It moves only the timeout for a silent callee; the hard cap
	// for one still speaking stays a platform constant.
	CallerFirstWait time.Duration

	// IsPlacedToCustomer says the platform placed this call to a customer
	// (callFacts.isOutboundToCustomer). Only such a call's final caller
	// transcripts are judged for a machine's wording, and one that carries
	// some marks the call as answered by a machine (#409,
	// machine_wording.go): a caller who dials in and asks to leave a message
	// is a person. The orchestrator sets it.
	IsPlacedToCustomer bool

	// IsEndingArmed reports whether the call's ending (a transfer or a hangup)
	// is armed and waiting for its closing line to be heard. The orchestrator
	// owns that truth (callActions); the session only asks, and never while
	// holding mu, because arming reads the session's current turn under the
	// actions' own lock. Nil is never armed.
	IsEndingArmed func() bool

	// IsClosingLine reports whether a turn is the armed ending's closing line
	// (callActions.isClosingLine): an ending is armed and the turn began after
	// the one it was armed in. A cut is labelled with it when it is made, for
	// aicc_bot_turn_cuts_total (#626); it decides nothing. Asked like
	// IsEndingArmed, never while holding a session lock. Nil is never.
	IsClosingLine func(turn int) bool

	// CampaignID is the campaign that placed the call, empty on any other
	// call. Only the call's one "ai turn cuts" and "ai phase lines" lines
	// carry it (#626, #758), so the counts can be added up per campaign; the
	// logger does not.
	CampaignID string

	// FlowSlug is the flow's slug (spec.ID), empty when a session runs without
	// a flow. Only the step-0 mid-call phase announce metrics and the call's
	// "ai phase lines" log line carry it (#758); it decides nothing.
	FlowSlug string

	// OnPlaybackMarks is told, when a cut or seal flushes the leg's queue,
	// which bot lines that flush cut and how much of each had gone out. The
	// orchestrator uses it for the transcript's heard marks. MuteTurn is the
	// exception: it returns its flush to its caller, because emitting or
	// reporting it on the drive loop can dead-lock the call. The listener must
	// not block. Nil ignores the report.
	OnPlaybackMarks func([]PlaybackMark)

	// OnCutAcknowledged is told when the engine cut the bot by itself and the
	// words that did it turn out to be only an acknowledgement. cut is the
	// BARGE_IN that reported it. The orchestrator uses it to keep the cut from
	// counting as the caller answering the armed closing line. Called off the
	// session's locks; nil does nothing.
	OnCutAcknowledged func(cut Event)

	// EchoDumpDir, when set, is a directory the echo measurement writes each
	// call's two signals into, one stereo WAV named by call id (left: what the
	// bot sent, right: the uplink as clocked). A development aid that records
	// call audio; empty is off.
	EchoDumpDir string

	// IsEchoSuppressionEnabled turns on the echo suppressor
	// (AICC_BOT_ECHO_SUPPRESS): an uplink slot that holds nothing louder than
	// the bot's own echo reaches the provider as silence (echo.go). False, the
	// default, sends the provider exactly what it was sent before.
	IsEchoSuppressionEnabled bool

	// Logger is the call's logger. The orchestrator has already bound the
	// call's identity to it (callId, aiccCallId, did), so the session adds
	// no key of its own: slog writes a key bound twice twice.
	Logger *slog.Logger
}

// Defaults chosen from field experience rather than taste.
const (
	// defaultBargeGuard matches what the reference implementation settled on
	// after live calls.
	defaultBargeGuard = 800 * time.Millisecond

	// audibleGapSlack is how far past the end of the queued audio a new frame
	// may arrive and still continue it. Two frames covers the jitter of a model
	// streaming at real time; more silence than that is a gap the caller hears.
	audibleGapSlack = 2 * frameDurationMs * time.Millisecond

	// defaultNoInput is long enough not to talk over a caller who is thinking.
	defaultNoInput = 8 * time.Second
)

// Session is one AI call.
//
// Audio moves through it on two pumps that never block each other: caller
// audio goes up on a 20 ms clock (uplinkClock), and model audio comes down into
// a queue the RTP session drains on its own clock. The downlink is not paced
// here; pacing belongs to the leg that has to meet a deadline.
type Session struct {
	leg   Leg
	model provider.VoiceSession
	log   *slog.Logger
	// providerName labels latency measurements.
	providerName string
	// ledgerCallID is the call's ledger identity, set before Start; it keys
	// the stages of an AI outbound call's time to the first word.
	ledgerCallID uuid.UUID

	cfg Config
	// quiet is the model's way of answering a tool call without asking for a
	// turn, nil when it has none (provider.QuietToolAnswerer). Set once in New.
	quiet provider.QuietToolAnswerer
	// turns is the model's way of answering the caller's turn and declining an
	// acknowledgement, nil unless the provider's client controls interruption
	// (Profile.ControlsInterruption) and implements it. Non-nil is what makes
	// this session hold backchannels (backchannel_hold.go). Set once in New.
	turns provider.CallerTurnController
	// bc is the backchannel state; holdAfter and cutWait are the clocks of the
	// hold's cap and of the verdict wait, nil for the real ones. A test sets
	// them before Start.
	bc        backchannelState
	holdAfter func(d time.Duration, f func()) (stop func() bool)
	cutWait   func(d time.Duration) <-chan time.Time
	// callerFinals counts the caller's final transcripts taken in, each one
	// a final CUSTOMER_SAID for drive, which may not have read it yet
	// (isAwaitingCallerWords).
	callerFinals atomic.Int64
	// ct is the call's recent caller utterances, for the lead guard
	// (caller_turns.go); finalWait is the clock of its wait for a final
	// transcript, nil for the real one. A test sets it before Start.
	ct        callerTurns
	finalWait func(d time.Duration) <-chan time.Time
	uplink    *media.Converter
	// uplinkSilence is the fill frame for a slot with no caller audio, in the
	// provider's input format.
	uplinkSilence []byte
	// clipDue hands the model pump a clip to play (PlayClip); clipTurn, guarded
	// by mu, is the turn that plays the latest one, zero for none.
	clipDue  chan clipCue
	clipTurn int
	// uplinkNow is the uplink clock's time source, time.Now. uplinkTicks, when
	// non-nil, replaces its 20 ms ticker. A test sets both before Start to run
	// the uplink in virtual time.
	uplinkNow   func() time.Time
	uplinkTicks <-chan time.Time
	downlink    *media.Converter
	framer      *framer
	// playBuffer is reused across chunks; only the model-event pump writes it.
	playBuffer []byte

	events chan Event

	// mu guards everything to do with playback. Two goroutines reach it: the
	// model pump queues speech, and the digit pump cuts it off mid-sentence.
	mu sync.Mutex
	// framesQueued counts frames handed to the leg for the current turn.
	framesQueued int
	// audioTurns counts the turns that finished generating with audio queued
	// for the caller. A turn that only carried a tool call has none.
	audioTurns int
	// lastAudioTurn is the number (turnSeq) of the latest turn that finished
	// generating with audio queued; zero before any. Unlike audioTurns it can
	// be compared with a turn id, to ask whether anything was said aloud after
	// a given turn (audioSince).
	lastAudioTurn int
	// isBotSpeaking gates barge-in: there is nothing to interrupt otherwise.
	isBotSpeaking bool
	// isResponding is true from a model turn's start to its end, audio or
	// not: the stretch in which asking for another turn collides with it.
	isResponding bool
	// openTurns counts model turns started and not yet ended or interrupted
	// (capped at two). Turns end in the order they start, so an interruption
	// that arrives while another turn is open belongs to the older one: it is
	// stale, and must not take the floor from the turn that replaced it.
	openTurns int
	// isCutOff is true from a barge-in that flushed a response still being
	// generated until the next turn starts: the provider goes on streaming the
	// cancelled response for a moment (up to half a second on some engines),
	// and what arrives in that stretch belongs to a turn the caller has
	// already stopped hearing. Queued, it plays right after the flush as the
	// tail of the answer they interrupted. Every turn begins with
	// ResponseStarted, so that is where it clears. cutOffChunks counts what
	// was dropped, for the log.
	isCutOff     bool
	cutOffChunks int
	// mutedTurn is the latest turn muted by MuteTurn, zero for none. It is
	// never cleared: turn numbers only grow, so "is this turn muted" is
	// mutedTurn == turn for good, which is how the transcript of a muted turn
	// is told from the next one's however late it arrives (isMutedTurn).
	// muteLog is what the turn-end line reports; nil once logged.
	mutedTurn int
	muteLog   *muteRecord
	// isNextTurnMuted asks beginTurn to mute the next turn it starts
	// (muteNextTurn): the turn a goodbye's hangup result brings.
	isNextTurnMuted bool
	// isSealed says the call is ending in a terminal phase with no line of its
	// own (sealAfter, #739): no turn numbered above sealedAfter is played.
	isSealed    bool
	sealedAfter int
	// isMutedAfter says a customer who spoke over the last of the closing line is
	// being heard out (muteAfter, #1245): no turn numbered above mutedAfter is
	// played.
	isMutedAfter bool
	mutedAfter   int
	// liftedAfter and liftedThrough are the turns a lifted seal muted, (after,
	// through], zero for none: unseal keeps them muted. A call lifts a seal at
	// most once (one failed handover per call).
	liftedAfter, liftedThrough int
	// isLineSealed says the call is ending through a closing line that is the
	// last thing the caller hears (sealAfterClosingLine, #743): the line is
	// asked for, and every other turn numbered lineFrom or above is muted as
	// it starts and its words stay out of the transcript (isMutedTurn). lineTurn
	// is the turn that says the line, zero until it has started (a turn that
	// says a spoken line, provider.Event.IsSpokenLine, and the line asked
	// again), and isLineEnded says it has finished generating.
	isLineSealed bool
	lineFrom     int
	lineTurn     int
	isLineEnded  bool
	// The opening said again (SayOpeningAgain, docs/design/11-backchannels.md):
	// openingReplays counts the times it was asked for again for a cut, once
	// per call on every path but the offer rule's, which may ask a second time
	// (#715, maxOfferReplays). A replay that stands in for a turn nobody heard
	// is not counted (talk.isOpeningResaid, #1016); isUnplayedResaid records the
	// one of an opening that played nothing. isReplayOwed says the next
	// spoken-line turn is the replay, replayAskedTurn the turn in progress when it was asked for, and
	// replayTurn is that turn, so a greeting that cuts it is judged as one over
	// the opening. isReplayWaiting is a replay waiting for the model's own reply
	// to the greeting to start (replayStop its backstop), so that line is not
	// taken for that reply.
	openingReplays   int
	isUnplayedResaid bool
	isReplayOwed     bool
	replayAskedTurn  int
	replayTurn       int
	isReplayWaiting  bool
	replayStop       func() bool
	// The opening's tail (#715), from the moment the opening line or its
	// replay finishes generating with audio, not muted, until the caller has
	// heard all of it or a flush has taken some of it: isOpeningTailQueued says
	// it is on its way, framesBehindOpening counts the frames later turns have
	// queued behind it. The leg's queue is first in, first out, so the opening
	// has played in full once no more than those are left, whether or not its
	// own playback marker outlived a later turn's start (settleOpeningTail).
	// openingTailTurn is the turn whose tail it is. Only a turn whose words
	// are the opening's, or that has none to judge, has one (openingWords).
	isOpeningTailQueued bool
	framesBehindOpening int
	openingTailTurn     int
	// openingTailFrames is what that turn had queued: a speech start or a cut
	// over the tail behind a later turn is dated by it (openingTailLocked).
	openingTailFrames int
	// openingWordsTurn and openingWordsOf keep what the latest turn taken for
	// the opening or its replay said (#715, judgeOpeningWords), judged as the
	// next turn starts: its words leave turnText then, and a hook that runs
	// later (a tail heard behind that next turn) still needs them.
	openingWordsTurn int
	openingWordsOf   openingWords
	// owedCalls are the tool calls a response has made that have not been
	// answered yet, by call id, each true when it is held for its response's
	// end (isOpeningCallHeld), and answeredAt is when one was last answered.
	// While any is owed the wait is the bot's and no dead air is reported; the
	// clock starts from zero at the last answer (#449, deadAirWait).
	owedCalls  map[string]bool
	answeredAt time.Time
	// turnOwedUntil is when an asked-for turn that has not started yet stops
	// counting as the bot's floor; zero is none. See askedForATurn.
	turnOwedUntil time.Time
	// audibleSince is when the caller started hearing the bot after the last
	// silence, which is what the barge-in guard window is measured from. It is
	// set by queueFrame when audio is queued on an idle leg, cleared when
	// playback is stopped, and not touched by a turn that follows another with
	// the queue still full: the caller has heard the bot continuously since the
	// first of them, and the line echo the guard exists for is long over.
	// audibleUntil is when the audio queued so far finishes playing, which is
	// how queueFrame tells a queue that drained from one that is being fed in
	// real time. Both are zero while nothing is audible.
	audibleSince time.Time
	audibleUntil time.Time
	// isFirstAudioRecorded is set when the call's first speech frame has been
	// measured against the answer (queueFrame, under mu).
	isFirstAudioRecorded bool
	// timer measures caller-stopped to reply-on-the-wire, per turn.
	timer turnTimer
	// silence is the call's activity for the silence limit (silencelimit.go).
	silence silenceClock

	// Two generation counters invalidate watches already in flight. Stopping a
	// timer races with it firing; letting a stale one fire and recognise
	// itself as stale does not.
	//
	// They are separate because they answer different questions. The drain
	// watch asks "is this turn's audio still on its way to the caller?" — only
	// a new turn or a flush changes that. The idle watch asks "has the caller
	// said anything?" — speech changes that. Sharing one counter was a live
	// bug: the caller murmuring over the tail of a goodbye cancelled the
	// drain watch, PLAYBACK_DONE never fired, and every call ended on the
	// grace cap.
	drainGeneration uint64
	idleGeneration  uint64
	// turnSeq numbers model turns, so events can say which turn they belong to.
	// turnStartedAt is when the turn in progress began; the final words of
	// one the caller cut carry it, so a transcript lag is judged against what
	// could be a reaction rather than against arrival order (#587).
	turnSeq       int
	turnStartedAt time.Time
	// turnText is what the turn in progress has said so far, from the model's
	// transcript (noteBotWords), at most maxTurnTextBytes; turnTextHasDeltas
	// says a delta fed it, so the final that repeats them is not added again;
	// turnToolCalls counts the tool calls the turn has made. All three are
	// reset by beginTurn and read into a TOOL_CALL or TURN_DONE when it is
	// emitted (Event.soFar). The buffer is reused from turn to turn.
	// isTurnTextCut says words past maxTurnTextBytes were dropped.
	turnText []byte
	// The fate of a turn's words (unheard_turn.go, #754). A turn is heard
	// once an audible frame of it was played (beginTurn resets
	// it; a flush does not). endedTurn is the latest turn whose response has
	// ended, unheardTurn the turn cancelled or abandoned with no audible frame
	// played, and pendingFinals the final BOT_SAIDs held until the turn's fate
	// is known.
	// prevTurn and prevTurnHadAudio are the turn before the one in progress,
	// for a cancellation reported after the next turn began.
	// isTurnPlayed says an audible frame of the turn has been sent toward the
	// caller (turnPlayedLocked); turnAudibleSeq is that frame's place among the
	// frames queued since the last flush (txEpochQueued), 0 while none was
	// queued. A flush sends nothing more, so it settles both (stopPlaybackLocked).
	isTurnPlayed   bool
	turnAudibleSeq int
	txEpochQueued  int
	// txFrames is the owner of every frame accepted by the leg since the last
	// flush, in queue order. The leg's one FIFO queue holds several turns and
	// several lines of a turn; this is what lets a flush report each of them
	// (#579). botItemLines names a provider output item's turn and line, so a
	// transcript delivered after another response began still resolves to the
	// item's own audio. Where the protocol carries no item id the turn is one
	// line for these marks: the wire exposes no line boundary. cutLineFrames
	// snapshots, at a turn's first flush, which of its lines were already
	// known, with or without audio.
	txFrames      []txFrameMeta
	txPlayed      map[botOutputLineKey]playbackLineStats
	botItemLines  map[string]botOutputLineRef
	nextBotLine   int
	lastAudioLine botOutputLineRef
	frameLine     botOutputLineRef
	turnLinesSeen map[int]map[int]bool
	cutLineFrames map[int]map[int]bool
	// audioCompleteTurns is the turns whose response finished generating
	// normally. Only their trailing silence can be told from speech a flush
	// cut (#579); a response still open has no complete line yet.
	audioCompleteTurns map[int]bool
	endedTurn          int
	unheardTurn        int
	pendingFinals      []Event
	prevTurn           int
	prevTurnHadAudio   bool
	turnTextHasDeltas  bool
	isTurnTextCut      bool
	turnToolCalls      int
	// isOpeningCallHeld says the turn is the opening or its replay and its
	// first tool call came before any audible frame of it was queued or sent:
	// that call and every later one of the turn wait for the turn's end
	// (Event.isOpeningCall, opening_calls.go, #733). beginTurn resets it.
	isOpeningCallHeld bool
	// turnCallerActed says the caller spoke or pressed a key since the turn
	// began (beginTurn resets it): a cut of the opening by them is #610's.
	turnCallerActed bool
	// talk is the tool-talk gate (tool_talk.go): the turn's words judged as
	// they come, and its audio held while they could still be only tool talk.
	// talkNow is its clock, nil for time.Now; a test sets it before Start.
	talk    toolTalkGate
	talkNow func() time.Time
	// turnAnswers is the caller utterance the turn in progress answers, set by
	// beginTurn (caller_turns.go); nil when there is none.
	turnAnswers *callerTurn
	// isAsideOwed says SpeakAside asked for a line and no turn has started
	// since; asideTurn is the turn that said the latest aside, zero for none.
	// See SpeakAside.
	isAsideOwed bool
	asideTurn   int
	// isPhaseLineOwed says SpeakPhaseLine asked for a non-terminal phase's line
	// and no spoken-line turn has started since; phaseLineTurn is the turn the
	// session took for that line, or for the line asked for again by the
	// provider, zero for none (phase_line.go).
	//
	// #758 step 0 binds each announce's node, text and sequence to the turn
	// that takes it: owedPhaseLine* holds the pending ask until beginTurn
	// binds it to phaseLineTurn*, leaving phaseLineTurn and any in-flight
	// turn's identity untouched when a new line is asked for.
	isPhaseLineOwed   bool
	phaseLineTurn     int
	owedPhaseLineNode string
	owedPhaseLineText string
	owedPhaseLineSeq  int
	phaseLineTurnNode string
	phaseLineTurnText string
	phaseLineTurnSeq  int
	phaseLineNextSeq  int
	// isLineReasked is the provider's flag on the response end being handled,
	// read and cleared by endResponse.
	isLineReasked bool
	// playbackDone is signalled when a turn's audio has finished generating and
	// the queue should be watched until it drains.
	playbackDone chan playbackMarker
	// rearm asks the playback watcher for a fresh dead-air watch after one
	// fired and no turn followed (RewatchDeadAir). Buffered to one and sent to
	// without blocking; only the watcher reads it, so a timer is never doubled.
	rearm chan struct{}
	// afterPlaybackDone, set only by tests, runs right after PLAYBACK_DONE is
	// published and before the dead-air watch starts.
	afterPlaybackDone func()

	// echo is the call's echo measurement (echo.go); nil until the uplink pump
	// starts, and for a leg that cannot report what it sends.
	echo atomic.Pointer[echoprobe.Monitor]

	// isHushed is set while a transfer the switch has not confirmed is
	// settled (hush): nothing passes between the caller and the model.
	isHushed atomic.Bool

	// isListening is set from Start until the grace after the wait has ended
	// (listenToSlot) on a call that listens first (Config.IsCallerFirst): the
	// uplink pump judges each slot for the listener and sends nothing, fills
	// included. The slots still pass on the clock, so sending resumes on a slot boundary
	// with no catch-up. listener is the pump's alone.
	isListening atomic.Bool
	listener    *greetingListener
	// listenAnsweredAt is the answer the wait is counted from; zero counts it
	// from the pump's first slot. isListenerDone is the pump's own: the
	// listener has decided and is not fed again.
	listenAnsweredAt time.Time
	isListenerDone   bool
	// graceFrom and graceQuiet are the pump's own: when the grace after the
	// wait began (from the answer) and the unvoiced slots in a row since.
	graceFrom   time.Duration
	graceQuiet  int
	listenOnce  sync.Once
	listenBegan time.Time
	// pumpStop ends the uplink pump that Start launched ahead of the model
	// when the model could not be started.
	pumpStop chan struct{}
	// listenEnded closes when the wait to open has ended, by whichever path.
	listenEnded chan struct{}
	// graceEnded closes when the grace after that wait has ended and the call
	// stops listening (listenToSlot); never on a call that does not listen
	// first. An opening that played nothing while the call listened is owed
	// until then (listeningUntil, #857).
	graceEnded chan struct{}

	closeOnce sync.Once
	done      chan struct{}
	wg        sync.WaitGroup
}

// New bridges a dialog to a model.
//
// The audio formats come from the negotiated law and what the provider
// accepts, so a provider that takes G.711 gets the caller's bytes untouched
// and one that does not gets them converted here.
func New(leg Leg, model provider.VoiceSession, profile provider.Profile,
	cfg Config) (*Session, error) {

	if leg == nil || model == nil {
		return nil, errors.New("aicall: a session needs both a leg and a model")
	}
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}

	law := leg.Law()
	input, output := profile.FormatsFor(law)

	uplink, err := media.NewConverter(media.G711Format(law), input)
	if err != nil {
		return nil, fmt.Errorf("aicall: caller audio to provider: %w", err)
	}
	downlink, err := media.NewConverter(output, media.G711Format(law))
	if err != nil {
		return nil, fmt.Errorf("aicall: provider audio to caller: %w", err)
	}

	quiet, _ := model.(provider.QuietToolAnswerer)
	var turns provider.CallerTurnController
	if profile.ControlsInterruption {
		turns, _ = model.(provider.CallerTurnController)
	}
	return &Session{
		leg:                leg,
		model:              model,
		quiet:              quiet,
		turns:              turns,
		log:                log,
		providerName:       profile.Name,
		cfg:                cfg,
		uplink:             uplink,
		uplinkSilence:      uplinkSilenceFrame(input),
		uplinkNow:          time.Now,
		downlink:           downlink,
		framer:             newFramer(law),
		playBuffer:         make([]byte, 0, 8*media.FrameSamples),
		txPlayed:           map[botOutputLineKey]playbackLineStats{},
		botItemLines:       map[string]botOutputLineRef{},
		turnLinesSeen:      map[int]map[int]bool{},
		cutLineFrames:      map[int]map[int]bool{},
		audioCompleteTurns: map[int]bool{},
		owedCalls:          map[string]bool{},
		talk:               newToolTalkGate(profile.TranscriptLeadsAudio, output),
		events:             make(chan Event, 128),
		playbackDone:       make(chan playbackMarker, 8),
		rearm:              make(chan struct{}, 1),
		clipDue:            make(chan clipCue, 1),
		done:               make(chan struct{}),
		pumpStop:           make(chan struct{}),
		listenEnded:        make(chan struct{}),
		graceEnded:         make(chan struct{}),
	}, nil
}

func (s *Session) bargeGuard() time.Duration {
	switch {
	case s.cfg.BargeGuard < 0:
		return 0
	case s.cfg.BargeGuard == 0:
		return defaultBargeGuard
	default:
		return s.cfg.BargeGuard
	}
}

// noInputAfter is how long a silent caller counts as dead air; zero disables.
func (s *Session) noInputAfter() time.Duration {
	switch {
	case s.cfg.NoInput < 0:
		return 0
	case s.cfg.NoInput == 0:
		return defaultNoInput
	default:
		return s.cfg.NoInput
	}
}

// Events yields what happened on the call. The stream ends with a single ENDED
// event and is then closed, so it is safe to range over.
func (s *Session) Events() <-chan Event { return s.events }

// Start configures the model and begins moving audio.
func (s *Session) Start(ctx context.Context) error {
	sessionCfg := s.cfg.Session
	law := s.leg.Law()
	sessionCfg.InputFormat = s.uplink.To()
	sessionCfg.OutputFormat = s.downlink.From()
	// Before any event is pumped: a tool's name said alone is tool talk.
	s.talk.setTools(sessionCfg.Tools)

	// The first-media watch always runs, for the measurement. The opening gate
	// holds for the deployment's media (IsGreetingGated) only. A call that
	// listens first does not hold the request for the callee's greeting: the
	// opening is generated meanwhile and held on its way to the leg
	// (pumpModelEvents). Without a media hold the start config carries no gate
	// and nothing waits.
	var gate *openingGate
	var mediaHold *openingGate
	if s.cfg.IsGreetingGated {
		gate = newOpeningGate(1)
		sessionCfg.OpeningGate = gate.ch
		mediaHold = gate
	}
	go s.watchFirstMedia(ctx, mediaHold)

	// A call that listens first starts its uplink pump ahead of the model: the
	// model's start blocks on the gate, and the callee's greeting is judged
	// from the slots read meanwhile.
	if s.cfg.IsCallerFirst {
		s.listener = newGreetingListener(s.leg.Law(), s.cfg.CallerFirstWait)
		s.listenBegan = time.Now()
		s.listenAnsweredAt = s.leg.AnsweredAt()
		s.isListening.Store(true)
		s.wg.Add(1)
		go s.pumpCallerAudio()
		go s.watchListening(ctx)
	}

	if err := s.model.Start(ctx, sessionCfg); err != nil {
		if s.cfg.IsCallerFirst {
			// The rescue path runs with nothing reading the leg and no
			// goroutine of this session left. The leg stays up: a transfer to
			// a queue goes first.
			close(s.pumpStop)
			s.endListening("START_FAILED", time.Since(s.listenBegan), noSpeech)
			s.wg.Wait()
		}
		return fmt.Errorf("aicall: start model: %w", err)
	}
	s.log.Info("ai call bridged",
		"law", law.String(),
		"toProvider", sessionCfg.InputFormat.String(),
		"fromProvider", sessionCfg.OutputFormat.String(),
		"isPassthrough", s.uplink.IsPassthrough())

	if s.cfg.IsCallerFirst {
		s.wg.Add(4)
	} else {
		s.wg.Add(5)
		go s.pumpCallerAudio()
	}
	go s.pumpModelEvents()
	go s.pumpDigits()
	go s.watchLeg()
	go s.watchPlayback()

	// Ready goes out before the stream's closer exists: a call that ends while
	// Start is still running (a callee who hangs up during the wait to open)
	// has every publisher return at once, and a closer already waiting would
	// close the stream under this send.
	s.emit(Event{Type: EventTypeReady})

	// Every publisher is one of those five or a hold's cap, which is counted
	// too (armCap). Once they have all returned, nothing can emit any more,
	// which is the only point at which closing the stream is safe.
	go func() {
		s.wg.Wait()
		// No final can judge a cut any more: the model's pump has returned.
		s.finishTurnCuts()
		select {
		case s.events <- Event{Type: EventTypeEnded}:
		default:
		}
		close(s.events)
	}()
	return nil
}

// watchFirstMedia measures answer-to-first-media and, when gate is not nil,
// releases the media hold on it on the first of: the first inbound packet
// (MEDIA), the grace elapsing (GRACE), the leg ending or the session closing
// (LEG_STOPPED), or ctx ending (CTX). It logs which one released it, once. It keeps watching
// after a grace expiry so the measurement still lands, and ends when the
// call does.
func (s *Session) watchFirstMedia(ctx context.Context, gate *openingGate) {
	began := time.Now()
	var grace <-chan time.Time
	if gate != nil && s.cfg.GreetingMediaWait > 0 {
		timer := time.NewTimer(s.cfg.GreetingMediaWait)
		defer timer.Stop()
		grace = timer.C
	}
	open := func(reason string) {
		if gate == nil {
			return
		}
		s.log.Info("greeting gate opened", "reason", reason,
			"waitedMs", time.Since(began).Milliseconds())
		gate.release()
		gate = nil
	}
	for {
		select {
		case <-s.leg.MediaStarted():
			open("MEDIA")
			// The packet's own arrival time: media can be up long before
			// Start runs (lookup, flow load and the provider dial come first).
			if answered, arrived := s.leg.AnsweredAt(), s.leg.FirstMediaAt(); !answered.IsZero() && !arrived.IsZero() {
				ms := arrived.Sub(answered).Milliseconds()
				obs.RecordBotFirstMedia(ms)
				s.log.Info("first media", "answerToFirstMediaMs", ms)
			}
			return
		case <-grace:
			grace = nil
			open("GRACE")
		case <-s.leg.Stopped():
			open("LEG_STOPPED")
			return
		case <-s.done:
			open("LEG_STOPPED")
			return
		case <-ctx.Done():
			open("CTX")
			return
		}
	}
}

// recordFirstAudio measures the call's first speech frame against the answer,
// and says whether it was queued before any inbound packet had arrived. Called
// from queueFrame under mu, once per call; every later frame costs one bool
// test.
func (s *Session) recordFirstAudio() {
	s.isFirstAudioRecorded = true
	obs.OutboundFirstAudio(s.ledgerCallID, time.Now())
	answered := s.leg.AnsweredAt()
	if answered.IsZero() {
		return
	}
	isBeforeMedia := true
	select {
	case <-s.leg.MediaStarted():
		isBeforeMedia = false
	default:
	}
	ms := time.Since(answered).Milliseconds()
	obs.RecordBotFirstAudio(s.providerName, ms, isBeforeMedia)
	if isBeforeMedia {
		s.log.Info("first bot audio queued before the first inbound packet",
			"answerToFirstAudioMs", ms, "isBeforeMedia", true)
		return
	}
	s.log.Info("first bot audio", "answerToFirstAudioMs", ms, "isBeforeMedia", false)
}

// Close ends the call from this side and releases both halves.
func (s *Session) Close(ctx context.Context) {
	s.closeOnce.Do(func() {
		// done closes before the model does: fail relies on that order.
		close(s.done)
		s.mu.Lock()
		s.turnOwedUntil = time.Time{}
		s.mu.Unlock()
		// The stream closes once nothing is counted any more: a cap that has
		// not fired would hold that up for the rest of its time.
		s.bc.mu.Lock()
		for _, u := range s.bc.utterances {
			s.stopCap(u)
		}
		s.bc.mu.Unlock()
		_ = s.model.Close(ctx)
		s.leg.Stop()
	})
}

// hush stops the conversation, or lets it go on again, while a transfer the
// switch has not confirmed is settled (handover.go). Hushed, the caller's
// audio does not reach the model and nothing the model says reaches the
// caller. The leg and the model's session both stay up.
func (s *Session) hush(isHushed bool) { s.isHushed.Store(isHushed) }

func (s *Session) isClosed() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

// Wait blocks until every pump has stopped and no cap of a held utterance is
// armed or running (armCap). Never call it from what a cap runs: the cap is
// counted until that returns.
func (s *Session) Wait() { s.wg.Wait() }

//
// Conversation control, for the flow engine.
//

// AnswerTool replies to a tool call and steers the next turn.
func (s *Session) AnswerTool(toolCallID, output string) error {
	err := s.model.SendToolResult(toolCallID, output)
	s.noteCallAnswered(toolCallID)
	if err != nil {
		return err
	}
	s.askedForATurn()
	return nil
}

func (s *Session) CanAnswerQuietly() bool { return s.quiet != nil }

// AnswerToolQuietly replies to a tool call and asks for no turn: the caller
// speaks next (flow.Node.IsCallerNext). Unlike AnswerTool it claims no floor
// (askedForATurn): nothing is owed, so the bot does not hold the floor for
// actionGraceCap and a dead-air prompt a moment later is not refused.
// It fails when the model cannot (CanAnswerQuietly).
func (s *Session) AnswerToolQuietly(toolCallID, output string) error {
	if s.quiet == nil {
		return errors.New("aicall: the model cannot answer a tool call without a turn")
	}
	err := s.quiet.SendToolResultQuietly(toolCallID, output)
	s.noteCallAnswered(toolCallID)
	return err
}

// noteCallAnswered ends the wait for a tool call's answer and starts the
// dead-air clock over. A send that failed ends it too: nothing else would.
func (s *Session) noteCallAnswered(toolCallID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.owedCalls, toolCallID)
	s.answeredAt = time.Now()
}

// SendCue sends the model a text it answers with a turn of its own: a
// dead-air check, a goodbye, a handover failure, a claim cue.
//
// A cue is the application stepping in, so an open turn measurement the engine
// has not answered closes as unanswered (reason CUE) before the text goes out.
// It has to be before: the cue's own ResponseStarted arrives on the event
// goroutine and would otherwise mark the caller's turn as answered. A
// measurement the engine did answer is left to close as latency.
func (s *Session) SendCue(text string) error {
	if s.isSealedNow() {
		return errEndingInSilence
	}
	s.stepIn(turnUnansweredCue)
	return s.sendCue(text)
}

// errEndingInSilence refuses a request for a turn on a call that is sealed
// (sealAfter, #739; sealAfterClosingLine, #743, which lets the closing line
// itself through): nothing more is said on it, so nothing is asked of the model.
var errEndingInSilence = errors.New("aicall: the call is ending in a phase that says nothing; no turn is asked for")

// sendCue is SendCue without the unanswered-turn rule, for a cue that is the
// caller's own input (a keypress).
func (s *Session) sendCue(text string) error {
	if s.isSealedNow() {
		return errEndingInSilence
	}
	if err := s.model.SendUserText(text); err != nil {
		return err
	}
	s.askedForATurn()
	return nil
}

// stepIn closes an open measurement the engine has not answered as unanswered:
// the application is about to speak or prompt, and the reply that follows is
// its own, not an answer to the caller.
//
// isUnanswered says a measurement was closed, and words are then the caller's
// last final transcript of that turn (empty when none).
func (s *Session) stepIn(reason string) (words string, isUnanswered bool) {
	s.mu.Lock()
	waitMs, words, ok := s.timer.onSteppedIn()
	s.mu.Unlock()
	if ok {
		recordTurnUnanswered(s.log, s.providerName, waitMs, reason)
	}
	return words, ok
}

// askedForATurn records that the model owes a turn which has not started: a
// tool result or a cue was just sent, and the provider's answer begins one
// round trip later (ResponseStarted). In that gap nothing else says the bot
// holds the floor, and a cue sent then is refused ("already has an active
// response") on the Realtime providers.
//
// The claim expires after actionGraceCap so a turn that never comes (a
// provider that answers a result with silence) cannot pin the floor: the
// caller of isHoldingTheFloor has its own backstop as well.
func (s *Session) askedForATurn() {
	s.mu.Lock()
	s.turnOwedUntil = time.Now().Add(actionGraceCap)
	s.mu.Unlock()
}

// Reinstruct replaces the standing instructions, which is how a flow moves the
// conversation between phases.
func (s *Session) Reinstruct(text string) error {
	return s.model.UpdateInstructions(text)
}

// Speak says a line the flow chose, in the words it chose.
//
// The counterpart to Reinstruct: that one changes what the model is working
// towards, this one is the sentence itself. It pre-empts whatever is being
// said and does not queue behind anything — see provider.VoiceSession — so a
// phase whose whole job is one line gets that line out, not a paraphrase of it
// two turns later.
//
// The opening line of a call is not sent through here. It travels in the
// session configuration.
//
// isClosing says the line ends the call (provider.VoiceSession.SpeakText).
//
// A line is the application stepping in: an open turn measurement the engine
// has not answered closes as unanswered (reason LINE) before the line is sent.
func (s *Session) Speak(text string, isClosing bool) error {
	return s.speak(text, isClosing)
}

// SpeakPhaseLine is Speak for a re-ask of the line of a non-terminal phase
// (#797): it marks the next spoken-line turn as the phase line's without
// starting a new announce count (#758).
func (s *Session) SpeakPhaseLine(text string) error {
	return s.speakPhaseLine("", text, true)
}

// SpeakPhaseLineFor is SpeakPhaseLine for a non-terminal phase's announce
// started through sayPhaseLine (#797, #758): the first spoken-line turn to
// start after it is the phase line's, and so is the line the provider asks for
// again after it (IsLineAskedAgain). Its TURN_DONE and PLAYBACK_DONE carry
// isPhaseLine, and node and text label the step-0 counts of #758.
func (s *Session) SpeakPhaseLineFor(node, text string) error {
	return s.speakPhaseLine(node, text, false)
}

// speak sends a non-phase line (closing line or opening replay). A closing
// line takes any phase line still owed: it is the turn the next spoken line is.
func (s *Session) speak(text string, isClosing bool) error {
	s.mu.Lock()
	isRefused := s.isSealed || (s.isLineSealed && !isClosing)
	if !isRefused {
		s.isPhaseLineOwed = false
	}
	s.mu.Unlock()
	if isRefused {
		return errEndingInSilence
	}
	s.stepIn(turnUnansweredLine)
	return s.model.SpeakText(text, isClosing)
}

// speakPhaseLine sends a non-terminal phase's announce, or its #797 re-ask
// (isRetry). A new start (!isRetry) records the owed node, text and sequence
// ahead of SpeakText so a turn starting synchronously binds them in beginTurn
// without altering phaseLineTurn or an in-flight turn's identity; on send
// failure isPhaseLineOwed is cleared to false, and no start is counted.
func (s *Session) speakPhaseLine(node, text string, isRetry bool) error {
	s.mu.Lock()
	isRefused := s.isSealed || s.isLineSealed
	if !isRefused {
		s.isPhaseLineOwed = true
		if isRetry {
			if s.owedPhaseLineNode == "" {
				s.owedPhaseLineNode = s.phaseLineTurnNode
				s.owedPhaseLineText = s.phaseLineTurnText
				s.owedPhaseLineSeq = s.phaseLineTurnSeq
			}
		} else {
			s.phaseLineNextSeq++
			s.owedPhaseLineNode = node
			s.owedPhaseLineText = text
			s.owedPhaseLineSeq = s.phaseLineNextSeq
		}
	}
	s.mu.Unlock()
	if isRefused {
		return errEndingInSilence
	}
	s.stepIn(turnUnansweredLine)
	err := s.model.SpeakText(text, false)
	if err != nil {
		s.mu.Lock()
		s.isPhaseLineOwed = false
		s.owedPhaseLineNode, s.owedPhaseLineText, s.owedPhaseLineSeq = "", "", 0
		s.mu.Unlock()
		return err
	}
	if !isRetry && node != "" {
		s.notePhaseLineStarted(node)
	}
	return nil
}

// SpeakAside says a line the application puts in while it works — the wait
// line of a slow tool (#286) — through the same SpeakText a phase's line takes.
// It is not a closing line, and it is not a reply: the events of the turn that
// says it carry IsAside, so whatever counts the model's replies, judges its
// claims or waits for a closing line can leave it out.
//
// That turn is the first to start after this call, provided the provider says
// it is a spoken line (provider.Event.IsSpokenLine). A turn of any other kind
// starting first means the line did not come first (a reply to the caller won
// the floor, or the engine dropped the line), and nothing is marked: a reply
// mistaken for an aside would be left out of everything that counts replies.
//
// Like Speak it closes an open, unanswered turn measurement as unanswered. An
// aside follows a tool call, which has already answered the turn, so in
// practice the rule leaves the measurement alone.
func (s *Session) SpeakAside(text string) error {
	if s.isSealedNow() {
		return errEndingInSilence
	}
	s.stepIn(turnUnansweredLine)
	s.mu.Lock()
	s.isAsideOwed = true
	s.mu.Unlock()
	if err := s.model.SpeakText(text, false); err != nil {
		s.mu.Lock()
		s.isAsideOwed = false
		s.mu.Unlock()
		return err
	}
	return nil
}

// isQuiet reports whether nothing is going on that the caller hears or is
// about to hear: no turn being made, none asked for and not yet started, no
// audio queued for the caller (whichever turn it belongs to), and no aside
// asked for. It is the "nothing is playing" a wait line is said in (#286):
// a turn ending is not its audio ending, and a model that spoke its own filler
// in the tool-call turn is still being heard after the turn is over.
func (s *Session) isQuiet() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.isResponding && !s.isBotSpeaking && !s.isAsideOwed &&
		(s.turnOwedUntil.IsZero() || !time.Now().Before(s.turnOwedUntil)) &&
		s.leg.Pending() == 0
}

func (s *Session) isPhaseLineTurn(turn int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return turn != 0 && turn == s.phaseLineTurn
}

// phaseLineOfTurn returns the node and rendered text of turn when it is the
// turn taken for a non-terminal phase's announce, or empty strings otherwise.
func (s *Session) phaseLineOfTurn(turn int) (node, line string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if turn == 0 || turn != s.phaseLineTurn {
		return "", ""
	}
	return s.phaseLineTurnNode, s.phaseLineTurnText
}

func (s *Session) turnState() (turn int, isAside bool, startedAt time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.turnSeq, s.turnSeq != 0 && s.turnSeq == s.asideTurn, s.turnStartedAt
}

//
// Audio.
//

// pumpCallerAudio moves the caller's voice to the model on a 20 ms wall
// clock (uplinkClock): one frame per slot, the oldest queued real frame or,
// when none is queued, silence. A phone that stops sending (silence
// suppression) therefore leaves the provider a continuous timeline, and
// frames that arrive in a burst are not forwarded in one.
func (s *Session) pumpCallerAudio() {
	defer s.wg.Done()

	frames := s.leg.Frames()
	converted := make([]byte, 0, media.FrameSamples*8)
	// The clock starts before the ticker, so tick k always finds k slots owed.
	now := s.uplinkNow
	clock := newUplinkClock(now())
	defer s.finishUplink(clock)
	probe := s.startEchoProbe(clock.start)

	ticks := s.uplinkTicks
	if ticks == nil {
		ticker := time.NewTicker(uplinkSlot)
		defer ticker.Stop()
		ticks = ticker.C
	}

	for {
		select {
		case <-s.done:
			return
		case <-s.pumpStop:
			return
		case frame, ok := <-frames:
			if !ok {
				return
			}
			clock.push(frame)
		case <-ticks:
			// select chooses at random between a frame and a tick that are
			// both ready, so take what has arrived before judging a slot empty.
			if !takeArrived(clock, frames) {
				return
			}
			// The time is read here, not taken from the tick: a tick that was
			// waiting while this goroutine ran late carries the time it fired.
			var err error
			if converted, err = s.sendDueSlots(clock, probe, now(), converted); err != nil {
				// A model that cannot be fed is a call that cannot continue.
				// Nothing names this one: a socket that stopped taking audio
				// has not said why.
				s.fail("the model stopped accepting audio", err)
				return
			}
		}
	}
}

// takeArrived queues every frame already waiting on the leg. It reports false
// once the leg's queue has closed.
func takeArrived(clock *uplinkClock, frames <-chan []byte) bool {
	for {
		select {
		case frame, ok := <-frames:
			if !ok {
				return false
			}
			clock.push(frame)
		default:
			return true
		}
	}
}

// sendDueSlots feeds the model one frame for every slot that has elapsed by
// now: the oldest queued caller frame, or silence. Hushed, the slots pass and
// nothing is sent, fills included. converted is the conversion buffer, handed
// back for reuse.
func (s *Session) sendDueSlots(clock *uplinkClock, probe *echoprobe.Monitor, now time.Time, converted []byte) ([]byte, error) {
	for n := clock.owed(now); n > 0; n-- {
		frame := clock.pop()
		if probe != nil {
			// A read-only look at the slot, hushed or not, so the measurement's
			// axis keeps the clock's. The suppressor, when on, judges the slot
			// here too, after the measurement has seen it raw.
			probe.FeedUplink(frame)
		}
		if s.isListening.Load() {
			// The slot is the listener's to judge and nobody else's: nothing
			// is sent, fills included, and no echo suppression is applied
			// (there is nothing to suppress from).
			s.listenToSlot(clock, n, frame)
			if frame != nil {
				media.PutBytes(frame)
				clock.stats.DroppedListening++
			}
			continue
		}
		if s.isHushed.Load() {
			if frame != nil {
				media.PutBytes(frame)
				clock.stats.DroppedHushed++
			}
			continue
		}
		if probe != nil && frame != nil {
			// A slot that held only the bot's own voice becomes silence in the
			// leg's law, in place, and is still sent: the provider gets its
			// frame for the slot as before. Nothing changes with suppression
			// off.
			probe.Suppress(frame)
		}
		var err error
		converted, err = s.feedSlot(clock, frame, converted)
		if frame != nil {
			media.PutBytes(frame)
		}
		if err != nil {
			return converted, err
		}
	}
	return converted, nil
}

// feedSlot gives the model one slot: the frame converted, or silence when
// frame is nil. It does not take ownership of frame.
func (s *Session) feedSlot(clock *uplinkClock, frame, converted []byte) ([]byte, error) {
	out := s.uplinkSilence
	if frame == nil {
		clock.stats.Filled++
	} else {
		converted = s.uplink.Convert(converted, frame)
		out = converted
	}
	clock.stats.Sent++
	return converted, s.model.SendAudio(out)
}

// finishUplink releases what the clock still holds and reports its counters:
// one log line and the matching metrics.
func (s *Session) finishUplink(clock *uplinkClock) {
	s.finishEchoProbe()
	queued := clock.queued()
	clock.release()
	st := clock.stats
	droppedRx := s.leg.RxDropped()
	obs.RecordUplinkClock(st.Received, st.Sent, st.Filled, st.DroppedBacklog, droppedRx)
	s.log.Info("ai uplink clock",
		"framesReceived", st.Received,
		"framesSent", st.Sent,
		"framesFilled", st.Filled,
		"framesDroppedBacklog", st.DroppedBacklog,
		"framesDroppedRx", droppedRx,
		"framesDroppedHushed", st.DroppedHushed,
		"framesDroppedListening", st.DroppedListening,
		"framesQueued", queued,
		"maxBacklogFrames", st.MaxBacklog)
}

// playAudio converts one chunk of model speech and queues it on the leg, or
// holds it while the turn's words could still be only tool talk
// (tool_talk.go). It reports whether final transcripts the gate held back are
// now due (emitDueBotFinals), which the gate's cap can make them.
func (s *Session) playAudio(audio []byte, itemID string) (isFinalDue bool) {
	if s.isHushed.Load() {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.isCutOff {
		s.cutOffChunks++
		return false
	}
	// After the hush and the fence, before the turn counts as speaking: a held
	// turn is not speaking, and its turn timer, audibleSince and played time
	// start when it is released.
	line := s.botLineForAudioLocked(itemID)
	if s.holdToolTalkLocked(audio, line) {
		return false
	}
	s.playChunkLocked(audio, line)
	return s.talk.isFinalsDue
}

// playChunkLocked plays one chunk of the turn's audio: the turn is speaking
// from here on. The caller holds mu.
func (s *Session) playChunkLocked(audio []byte, line botOutputLineRef) {
	s.talk.hasPlayed = true
	s.lastAudioLine = line
	if !s.isBotSpeaking {
		s.isBotSpeaking = true
	}
	s.timer.onFirstAudio()
	s.playBuffer = s.downlink.Convert(s.playBuffer, audio)
	s.frameLine = line
	s.framer.push(s.playBuffer, s.queueFrame)
}

// queueFrame hands one frame to the leg and counts it. The caller holds mu.
//
// A frame the leg refuses means the model is producing faster than real time
// by more than the queue can hold — several seconds of audio. That is a
// runaway response, and dropping the overflow beats growing without bound.
//
// This is also where the caller starts hearing the bot. The barge-in guard is
// measured from the first frame queued on an idle leg, not from each turn's
// first chunk: a turn queued behind another's tail is not the start of
// anything the caller notices, and a turn whose audio sits in the queue has
// not started to be heard until it reaches the front. A frame on an empty
// queue is a new start only if the audio queued before it has finished
// playing, because a model streaming in real time finds the queue empty before
// almost every frame without the caller ever hearing silence. The clock is read
// only on an empty queue, which keeps the hot path free of it.
func (s *Session) queueFrame(frame []byte) {
	line := s.frameLine
	isIdle := s.leg.Pending() == 0
	if !s.leg.Send(frame) {
		s.log.Warn("dropped model audio: the send queue is full")
		return
	}
	if isIdle {
		now := time.Now()
		if s.audibleSince.IsZero() || now.After(s.audibleUntil.Add(audibleGapSlack)) {
			s.audibleSince = now
			s.audibleUntil = now
		}
	}
	// The one level test of a queued frame: the silence limit's bot audio
	// (silencelimit.go) and a turn's first audible frame (unheard_turn.go).
	isAudible := s.leg.Law().MeanSquare(frame) >= audibleFloorMeanSquare
	if !s.audibleSince.IsZero() {
		s.audibleUntil = s.audibleUntil.Add(frameDurationMs * time.Millisecond)
		if isAudible {
			s.silence.noteBotAudible(s.audibleUntil)
		}
	}
	s.framesQueued++
	s.txEpochQueued++
	meta := txFrameMeta{turn: line.turn, line: line.line, audible: isAudible}
	// Reconcile before appending: the leg's queue is FIFO, so anything it
	// still holds ahead of this new frame is at most pending-1 frames. When it
	// is empty the new frame was taken straight away and already counts as
	// played. Keeping only pending frames here bounds the metadata by the
	// leg's queue rather than by the call's length.
	if pending := s.leg.Pending(); pending == 0 {
		s.noteTxPlayedLocked(meta)
	} else {
		s.pruneTxFramesLocked(pending - 1)
		s.txFrames = append(s.txFrames, meta)
	}
	if !s.isTurnPlayed && s.turnAudibleSeq == 0 && isAudible {
		// The first frame the caller could hear (unheard_turn.go).
		s.turnAudibleSeq = s.txEpochQueued
	}
	if s.isOpeningTailQueued {
		s.framesBehindOpening++
	}
	if !s.isFirstAudioRecorded {
		s.recordFirstAudio()
	}
	if totalMs, providerMs, ok := s.timer.onFirstFrame(); ok {
		recordTurnLatency(s.log, s.providerName, totalMs, providerMs, s.clipTurn == s.turnSeq)
	}
}

//
// Model events.
//

func (s *Session) pumpModelEvents() {
	defer s.wg.Done()
	// The model going away ends the call: the other pumps have no reason to
	// keep running, and the caller should not be left holding a live line with
	// nothing on the other end.
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		s.Close(ctx)
	}()

	// A call that listens first holds what the model sends until the wait to
	// open has ended (callerfirst.go): the opening is generated meanwhile, and
	// everything of it that goes toward the leg (audio, the turn's end that
	// starts its playback marker, every event of the turn) is kept in order
	// and handled at the release, so played-time accounting, the barge-in
	// guard, PLAYBACK_DONE, the echo reference and the turn bookkeeping all
	// start when the caller can hear it. Audio chunks are the provider's own
	// allocations, kept as they arrive. A fatal error is not held.
	var held []provider.Event
	var heldSince time.Time
	var released <-chan struct{}
	if s.cfg.IsCallerFirst {
		released = s.listenEnded
		held = make([]provider.Event, 0, 512)
	}
	release := func() {
		released = nil
		if len(held) == 0 {
			return
		}
		audioBytes := 0
		for _, e := range held {
			audioBytes += len(e.Audio)
		}
		s.log.Info("the opening was held for the callee",
			"heldMs", time.Since(heldSince).Milliseconds(), "heldEvents", len(held),
			"heldAudioBytes", audioBytes)
		for i := range held {
			s.handleModelEvent(held[i])
			held[i] = provider.Event{}
		}
		held = nil
	}

	for {
		select {
		case <-s.done:
			return
		case <-released:
			release()
		case clip := <-s.clipsDue():
			s.sayClip(clip)
		case event, ok := <-s.model.Events():
			if !ok {
				return
			}
			if released != nil && !(event.Type == provider.EventTypeError && event.IsFatal) {
				if len(held) == 0 {
					heldSince = time.Now()
				}
				held = append(held, event)
				if len(held) >= maxHeldEvents {
					s.log.Warn("the held opening is too long; letting it go")
					s.endListening("HELD_FULL", time.Since(s.listenBegan), noSpeech)
					release()
				}
				continue
			}
			s.handleModelEvent(event)
		}
	}
}

func (s *Session) handleModelEvent(event provider.Event) {
	switch event.Type {
	case provider.EventTypeAudioDelta:
		if s.playAudio(event.Audio, event.ItemID) {
			s.emitDueBotFinals()
		}
		// Finals held for the turn go out once a frame of it is audible.
		s.settlePendingFinals(fateAudible)

	case provider.EventTypeSpeechStarted:
		s.noteCallerActivity()
		// The caller is talking, so there is no dead air to report whether or
		// not this turns out to be a real interruption; a held utterance
		// leaves the watch alone until it takes the floor.
		s.onSpeechStarted(event.ItemID)

	case provider.EventTypeSpeechStopped:
		s.noteCallerActivity()
		s.onSpeechStopped(event.ItemID)

	case provider.EventTypeInterrupted:
		// The provider confirming a turn was cut short. It may have decided
		// that on its own, so this doubles as a backstop: whatever the reason,
		// the caller must not keep hearing the abandoned answer.
		//
		//
		// A provider that cancels a response and starts another can report the
		// cancellation after the new turn has begun.
		isCurrent := s.endInterruptedTurn()
		// The words the turn made are heard or not by now: finals held for it
		// go out flagged, and later ones are flagged as they arrive (#754).
		isUnheard := false
		if isCurrent {
			isUnheard = s.settlePendingFinals(fateCancelled)
		} else {
			s.settlePendingFinals(fateStaleCancelled)
		}
		if s.endMutedLineTurn(isCurrent) {
			// A turn the closing line's seal muted, cancelled by the provider:
			// it queued nothing, and the flush below would take the line's
			// tail with it. The line is the last thing heard.
			s.emit(Event{Type: EventTypeTurnDone, Turn: s.currentTurn(), IsInterrupted: true})
			break
		}
		//
		// Cancelling is not trimming. A provider that stops on its own knows
		// it stopped, and still has no idea how much of what it produced ever
		// reached the caller — only this side counts frames. When we have
		// already flushed, this is a no-op: nothing was queued, so nothing
		// was heard, so there is nothing to say.
		//
		// "Nothing was queued" is not "nothing was heard": a turn whose audio
		// sat behind an earlier turn's tail and was flushed unplayed has
		// played 0 ms and must be trimmed to 0, or the model's history keeps
		// an answer nobody received. Only a turn with no queued audio at all
		// (already flushed by a barge-in) stays silent.
		//
		// Before the flush: it empties the queue this measures.
		unplayed := s.queuedPlayout()
		flush := s.stopPlayback(isCurrent)
		playedMs, hadQueued := flush.playedMs, flush.hadQueued
		turn, isAside, _ := s.turnState()
		if hadQueued {
			// Said out loud for the same reason the caller-initiated case is:
			// an interruption that leaves no trace cannot be told apart
			// afterwards from one that never happened. This path reports the
			// provider's own decision, so it names who decided.
			//
			// The provider is told first: the echo verdict below is computed
			// afterwards and must not delay the trim.
			s.tellTheModelWhatWasHeard(event.InterruptedBy, playedMs)
			args := []any{"reason", string(event.InterruptedBy), "playedMs", playedMs}
			isEcho := false
			if event.InterruptedBy == provider.InterruptReasonSpeech {
				// As in bargeIn: an engine that cuts by itself reports its cut
				// here, and an echo it took for the caller is what the
				// measurement is for. The cut stands whatever it says.
				args, isEcho = s.withEchoVerdict(args, true)
			}
			s.log.Info("the provider took the floor back", args...)
			// A provider with turn detection of its own
			// cancels the turn the moment it hears the caller, before it says
			// so: the speech_started that follows finds the queue already
			// flushed here, and bargeIn has nothing left to take. This was the
			// caller taking the floor all the same, and an armed ending has to
			// hear of it as it does of any barge-in, or a cut over a closing
			// line still being generated goes uncounted (#493). Only for the
			// turn in progress (a stale cancellation is about a turn already
			// replaced), and never for a turn this client stopped to make room
			// for a line (SYSTEM), which nobody interrupted. Nothing is
			// reported twice: seen here first, the flush leaves the later
			// speech_started nothing to take in bargeIn; seen by bargeIn
			// first, its flush leaves nothing queued here (hadQueued).
			if isCurrent && event.InterruptedBy != provider.InterruptReasonSystem {
				cut := Event{Type: EventTypeBargeIn, Text: string(event.InterruptedBy), Turn: turn,
					Unplayed: unplayed, Played: time.Duration(playedMs) * time.Millisecond,
					IsGenerating: true, IsByProvider: true}
				s.emit(cut)
				if event.InterruptedBy == provider.InterruptReasonSpeech {
					cut.openingTail = flush.openingTail
					s.openCut(cut)
				}
				if isEcho {
					s.noteProviderEcho(turn, true)
				}
			}
		}
		if (flush.openingTail != nil || flush.earlier != nil) &&
			event.InterruptedBy == provider.InterruptReasonSpeech && !(hadQueued && isCurrent) {
			// The cut took an earlier turn's queued rest, and the turn it
			// cancelled had queued nothing, or had already been replaced: the
			// earlier turn was cut all the same.
			cut := Event{Type: EventTypeBargeIn, Text: string(event.InterruptedBy), Turn: turn,
				Unplayed: unplayed, IsByProvider: true}
			if flush.earlier != nil {
				cut.Turn, cut.Played = flush.earlier.turn, flush.earlier.played
				cut.IsGenerating = !flush.earlier.isComplete
				args, isEcho := s.withEchoVerdict([]any{
					"reason", string(event.InterruptedBy), "playedMs", cut.Played.Milliseconds()}, true)
				s.log.Info("the provider took the floor back", args...)
				if isEcho {
					s.noteProviderEcho(cut.Turn, isCurrent)
				}
			}
			if isCurrent {
				s.emit(cut)
			}
			cut.openingTail = flush.openingTail
			s.openCut(cut)
			if !isCurrent {
				// The turn in progress already answers the words that cut.
				s.noteResponseStarted(turn)
			}
		}
		if !hadQueued && isCurrent && event.InterruptedBy == provider.InterruptReasonSpeech {
			// The opening cut before any of it was queued: nothing was heard
			// to report as a barge-in, yet the words that cut it may be only a
			// greeting, and then the opening is owed once more.
			s.noteUnqueuedOpeningCut(turn)
		}
		if isCurrent {
			// The turn's end, cut short: its verdict, after the flush took
			// whatever the tool-talk gate held (tool_talk.go).
			talk := s.settleToolTalk(false, false)
			s.emitDueBotFinals()
			s.reportToolTalk(talk)
		}
		// Words nobody heard are not what the response said (#754).
		words := s.turnWords()
		if isUnheard {
			words = ""
		}
		isUnheardByCallerSpeech := isUnheard && event.InterruptedBy == provider.InterruptReasonSpeech
		s.mu.Lock()
		isOpeningUnplayed := isCurrent && isUnheard && event.InterruptedBy == provider.InterruptReasonSystem &&
			s.isOpeningUnplayedLocked()
		isOpeningCallRefused := isCurrent && s.isOpeningCallRefusedLocked()
		s.mu.Unlock()
		s.emit(Event{Type: EventTypeTurnDone, Turn: turn, IsInterrupted: true, IsAside: isAside,
			isPhaseLine:             s.isPhaseLineTurn(turn),
			isOpeningUnplayed:       isOpeningUnplayed,
			isOpeningCallRefused:    isOpeningCallRefused,
			isUnheard:               isUnheard,
			isUnheardByCallerSpeech: isUnheardByCallerSpeech,
			soFar:                   responseSoFar{text: words}})
		if isCurrent && isSilentCancel(event.InterruptedBy, hadQueued) {
			// A cut turn has no PLAYBACK_DONE; the silence after it is
			// watched all the same (nothing_played.go).
			s.watchAfterNothingPlayed("turn cancelled")
		}

	case provider.EventTypeResponseStarted:
		s.beginTurnAt(event.IsSpokenLine, event.IsLineAskedAgain, event.StartedAt)
		s.settlePendingFinals(fateNewTurn)
		// A turn the new one replaced before it ended may owe its finals.
		s.emitDueBotFinals()
		s.onReplyStartedForReplay()

	case provider.EventTypeResponseDone:
		// The provider has already asked for the line again (#797): the end of
		// this turn says so, for the watch of a phase's line.
		s.mu.Lock()
		s.isLineReasked = event.IsLineAskedAgain
		s.mu.Unlock()
		s.endResponse(event.IsAbandoned)

	case provider.EventTypeInputTranscript:
		s.onInputTranscript(event)

	case provider.EventTypeOutputTranscript:
		// Kept for the turn first, so a tool call that follows is judged with
		// every word that came before it on the wire (Event.soFar).
		kept := s.noteBotWords(event.Text, event.IsFinal)
		// The turn rides along so the line can be judged with the tool calls
		// of its own response (claimWatch).
		turn, isAside, startedAt := s.turnState()
		line, isLineUnheard := s.botTranscriptLine(event.ItemID, event.IsFinal)
		if line.turn != 0 {
			turn = line.turn
			if !line.startedAt.IsZero() {
				startedAt = line.startedAt
			}
		}
		said := Event{Type: EventTypeBotSaid, Text: kept, IsFinal: event.IsFinal,
			Turn: turn, BotLine: line.line, IsAside: isAside, TurnStartedAt: startedAt,
			isPhaseLine: s.isPhaseLineTurn(turn), isLineUnheard: isLineUnheard}
		// The final of a turn the tool-talk gate holds waits for its verdict:
		// a dropped turn is muted before drive sees its words (tool_talk.go).
		if !said.IsFinal && event.Text != "" && kept == "" {
			// Wholly a direction's wording, or after it (direction_leak.go): no
			// delta to publish.
			s.emitDueBotFinals()
		} else if !said.IsFinal || !s.deferBotFinal(said) {
			s.emitDueBotFinals()
			if said.IsFinal {
				s.publishBotFinal(said)
			} else {
				s.emit(said)
			}
		}

	case provider.EventTypeToolCall:
		turn, soFar, isOpeningCall, isLate, startedAt := s.toolCallSoFar(event.ToolCallID)
		s.emit(Event{
			Type: EventTypeToolCall, ToolCallID: event.ToolCallID,
			ToolName: event.ToolName, ToolArgs: event.ToolArgs,
			Turn: turn, TurnStartedAt: startedAt, cut: s.cutFor(turn), soFar: soFar,
			answered: s.callerTurnAnswered(), calledAt: time.Now(),
			isOpeningCall: isOpeningCall, isLate: isLate,
		})

	case provider.EventTypeError:
		if event.IsFatal {
			obs.RecordProviderError(s.providerName)
			s.fail(event.Text, event.Err)
			return
		}
		s.log.Warn("model reported a recoverable error", "error", event.Err)
		if event.IsResponseNotMade {
			// The turn that was asked for will not come: silence goes on
			// (nothing_played.go).
			s.watchAfterNothingPlayed("response not made")
		}

	case provider.EventTypeClosed:
		s.settlePendingFinals(fateClosed)
		s.log.Info("model session closed")
	}
}

//
// Barge-in.
//

// bargeIn hands the floor back to the caller.
//
// The local queue is flushed first and the provider told second: flushing is
// what the caller actually notices, and it is the only part that cannot be
// done by anyone else. About two frames are already in flight, so the caller
// hears silence within roughly forty milliseconds.
//
// It reports whether the speech that cut, or that the guard ignored, was judged
// to be the bot's own echo.
func (s *Session) bargeIn(reason provider.InterruptReason) (isEcho bool) {
	return s.cutIn(reason, true)
}

// cutIn is bargeIn. isGuarded says detected speech is judged against the
// barge-in guard; a held utterance that reaches a verdict is not (its speech
// began long enough ago, and the words are known).
func (s *Session) cutIn(reason provider.InterruptReason, isGuarded bool) (isEcho bool) {
	s.mu.Lock()
	isSpeaking := s.isBotSpeaking
	isGenerating := s.isResponding
	turn := s.turnSeq
	audibleFor := time.Since(s.audibleSince)
	// Generation ending is not the caller's experience ending: the tail of
	// the utterance is still queued and playing after the model has finished
	// producing it. Speech over that tail is as much an interruption as
	// speech over the generation — the boundary is the last frame heard, not
	// the last frame made, whichever turn queued it (#1030).
	isAudioInFlight := s.leg.Pending() > 0
	s.mu.Unlock()

	// A keypress also takes the floor from a turn that is still being made and
	// has not spoken yet: one that is only calling a tool, or one waiting on a
	// tool result's answer. Left running, that turn answers what came before
	// the key, and the keypress's own request for a reply is refused as a
	// second response. Speech keeps the narrower gate: the provider's server
	// detection already cancels a turn that has not spoken, and acting on a
	// detection with nothing audible to echo would only duplicate it.
	isKeyOverGeneration := reason == provider.InterruptReasonDTMF && isGenerating
	if !isSpeaking && !isAudioInFlight && !isKeyOverGeneration {
		if s.isHolding() && reason == provider.InterruptReasonSpeech && isGenerating {
			// The provider no longer cancels a response on speech by itself,
			// so a turn still being made and not yet heard is cancelled here,
			// as its own detection did before. Nothing is queued, so there is
			// nothing to flush, trim or report as a barge-in.
			s.tellTheModelWhatWasHeard(reason, -1)
		}
		return false
	}

	// A keypress is unambiguous and always takes the floor. Detected speech is
	// not: for the first moments of a turn, what the detector hears is very
	// often the bot's own voice returning down the line, and acting on it makes
	// the bot interrupt itself mid-sentence.
	if reason == provider.InterruptReasonSpeech && isGuarded {
		if guard := s.bargeGuard(); guard > 0 && audibleFor < guard {
			// Info, not Debug: a swallowed interruption is invisible from the
			// outside, and the call log has to be able to tell it from speech
			// that was never detected.
			//
			// The engine still writes the speech down and may answer it, so
			// whether it was the bot's own echo is asked here too (#1259).
			args, isEcho := s.withEchoVerdict([]any{
				"speakingForMs", audibleFor.Milliseconds(),
				"guardMs", guard.Milliseconds()}, false)
			s.log.Info("ignored speech detected inside the barge-in guard", args...)
			return isEcho
		}
	}

	// Before the flush: it empties the queue this measures. Its transcript
	// marks are posted before model.Interrupt below lets the pump run: a
	// keypress runs here on its own goroutine, and the provider's confirmation
	// may be handled as soon as Interrupt is in flight (#579).
	unplayed := s.queuedPlayout()
	s.mu.Lock()
	flush := s.stopPlaybackLocked(true)
	s.mu.Unlock()
	s.reportPlaybackMarks(flush.marks)
	playedMs, hadQueued := flush.playedMs, flush.hadQueued
	if isGenerating {
		// A response is still open on the provider's side and will go on
		// sending audio until the cancel takes effect. With none open (speech
		// over a finished turn's tail) nothing more is coming, and fencing
		// would only wait for a turn that has nothing to clear it but the next
		// legitimate one.
		s.mu.Lock()
		s.isCutOff = true
		s.mu.Unlock()
	}
	if !hadQueued {
		// Nothing of this turn ever reached the leg, so there is no audio the
		// caller could have heard and nothing in the model's history to trim.
		// Negative is "not known": the provider cancels the response and
		// truncates nothing, rather than aiming a truncate at an item with no
		// audio in it.
		playedMs = -1
	}
	// The provider is told whenever the caller stopped hearing something, not
	// only while it was still producing. Its history is a record of what was
	// said to the caller, and an utterance the caller never heard has to come
	// out of it either way — otherwise the next turn is built on the model
	// believing it said something nobody received.
	//
	// Not gated on generation still being in progress: a response that has
	// already ended is not cancelled (Realtime.Interrupt knows whether one is
	// open), and speech over the tail of a finished turn still needs the
	// history trimmed.
	s.tellTheModelWhatWasHeard(reason, playedMs)
	if earlier := flush.earlier; earlier != nil {
		// The caller cut a turn before the one in progress. The provider is not
		// told how much of it they heard: Interrupt names the latest response's
		// item only.
		turn, playedMs, isGenerating = earlier.turn, int(earlier.played.Milliseconds()), !earlier.isComplete
	}

	args := []any{"reason", string(reason), "playedMs", playedMs, "wasGenerating", isGenerating}
	if reason == provider.InterruptReasonSpeech {
		// Whether what the detector heard is the bot's own voice returning
		// changes nothing about the cut.
		args, isEcho = s.withEchoVerdict(args, true)
	}
	s.log.Info("the caller took the floor back", args...)
	obs.RecordBotInterruption(string(reason))
	played := time.Duration(playedMs) * time.Millisecond
	if playedMs < 0 {
		played = -1
	}
	cut := Event{Type: EventTypeBargeIn, Text: string(reason), Turn: turn,
		Unplayed: unplayed, Played: played, IsGenerating: isGenerating}
	s.emit(cut)
	if reason == provider.InterruptReasonSpeech {
		cut.openingTail = flush.openingTail
		s.openCut(cut)
	}
	return isEcho
}

// muteRecord is what a muted turn reports when it ends (logMuted).
type muteRecord struct {
	tool     string
	playedMs int
	// flushedMs is the audio the flush took out of the leg's queue.
	flushedMs int
}

// MuteTurn makes the caller stop hearing a turn that has called a tool whose
// move lands in a terminal phase with an announce: the announce is the call's
// only goodbye, and the turn that carried the call is not it (#441). The
// orchestrator calls it once the tool has run and before the result is
// answered, so the announce's turn is not yet there to be caught.
//
// It is a local barge-in and nothing more. The queue is flushed, the rest of
// the turn's audio is dropped through the same fence a barge-in raises
// (isCutOff, lifted by the next turn's ResponseStarted, so the announce's turn
// and every later one play), and the provider is NOT told. No response.cancel:
// the response finishes on its own and its function call is answered as ever,
// and a cancel after generation has ended is rejected. No history trim either:
// Interrupt(playedMs) cancels an open response and truncates or deletes the
// item of one that holds a call we are about to answer, and it would race the
// announce's own response.create for the client's notion of the current item.
// The model's history keeps what it said; the caller heard the announce
// instead, which is the line the model is told is spoken for it.
//
// The flush empties the whole queue, so the tail of an earlier turn still
// playing goes with it. Nothing separates them in the leg's queue, and the
// bot has no business speaking over the closing phase it is entering; the
// turns that can have a tail queued are those a caller never talks over.
//
// Played time is frames queued less frames flushed, as in barge-in. A turn
// that is not the current one (it ended and another began) is left alone.
func (s *Session) MuteTurn(turn int, tool string) playbackFlush {
	// One hold: a turn that began between the check and the flush (doubao is
	// full duplex) would have its own frames flushed.
	s.mu.Lock()
	if turn == 0 || s.turnSeq != turn {
		s.mu.Unlock()
		return playbackFlush{}
	}
	flush := s.muteCurrentTurnLocked(tool)
	s.mu.Unlock()
	// Muting raises no provider cancellation. Its transcript marks are handed
	// back rather than emitted as an event: the orchestrator calls this from
	// the goroutine that drains the event stream, and a blocking emit can
	// dead-lock the call when that stream is full (#579).
	return flush
}

// muteCurrentTurnLocked is MuteTurn for the turn in progress, named tool in
// the log. The caller holds mu and reports the flush's transcript marks after
// releasing it.
func (s *Session) muteCurrentTurnLocked(tool string) playbackFlush {
	isGenerating := s.isResponding
	s.mutedTurn = s.turnSeq
	if isGenerating {
		s.isCutOff = true
	}
	// The turn goes on if it is still being generated: not its end.
	flush := s.stopPlaybackLocked(false)
	s.muteLog = &muteRecord{tool: tool, playedMs: flush.playedMs, flushedMs: flush.cleared * frameDurationMs}
	if !isGenerating {
		s.logMuted()
	}
	return flush
}

// sealedTurnMute is the name a turn muted by sealAfter is logged with.
const sealedTurnMute = "the call's silent ending"

// sealAfter makes every turn numbered above turn unheard, for good unless
// unseal lifts it: the call is ending in a terminal phase with no line of its
// own, which says nothing (#739). turn is the one the ending was decided in;
// it, and any earlier tail, plays to its end. Every later turn is muted as it
// starts (beginTurn). A later turn that has already begun (the provider
// answered the caller while a tool ran, or before the event the ending was
// decided on was handled) is muted now. If it has queued nothing yet it is only
// fenced (sealCurrentTurnLocked): what is queued ahead of it plays on. If it
// has queued audio it is muted as MuteTurn mutes one, and that flush takes
// whatever was still queued ahead of it too, since nothing separates turns in
// the leg's queue; that is the one case in which the ending cuts something
// queued before it was decided. Nothing asks the model for a turn from here on
// (errEndingInSilence), and whenPlayedOut tells the ending when what was
// queued has played.
func (s *Session) sealAfter(turn int) playbackFlush {
	s.mu.Lock()
	s.isSealed, s.sealedAfter = true, turn
	if s.turnSeq <= turn || s.mutedTurn == s.turnSeq {
		s.mu.Unlock()
		return playbackFlush{}
	}
	if s.framesQueued > 0 {
		flush := s.muteCurrentTurnLocked(sealedTurnMute)
		s.mu.Unlock()
		s.reportPlaybackMarks(flush.marks)
		return flush
	}
	s.sealCurrentTurnLocked()
	s.mu.Unlock()
	return playbackFlush{}
}

// sealCurrentTurnLocked mutes the turn in progress, which has queued nothing
// for the caller, without touching the leg's queue: its later audio is dropped
// through the barge-in fence (isCutOff, while it is still being generated),
// and what it had sent that never made a whole frame, or that the tool-talk
// gate holds, is discarded. The caller holds mu.
func (s *Session) sealCurrentTurnLocked() {
	s.mutedTurn = s.turnSeq
	if s.isResponding {
		s.isCutOff = true
	}
	s.framer.reset()
	s.discardToolTalkLocked()
	s.isBotSpeaking = false
	s.log.Info("muted a turn that began after the call's ending was decided in a phase that says nothing; "+
		"it had queued nothing, and what was queued before it plays on", "turn", s.turnSeq)
}

// unseal lifts sealAfter: the conversation goes on after all, because the
// transfer the silent ending ran never happened (resumeAfterFailedHandover).
// The turns muted while it held stay muted (isMutedTurn), however late their
// words arrive.
func (s *Session) unseal() {
	s.mu.Lock()
	if s.isSealed {
		s.liftedAfter, s.liftedThrough = s.sealedAfter, s.turnSeq
	}
	if s.isLineSealed {
		// The line's own turn stays heard: what is muted is after it.
		s.liftedAfter, s.liftedThrough = s.lineFrom-1, s.turnSeq
		if s.lineTurn != 0 {
			s.liftedAfter = s.lineTurn
		}
	}
	s.isSealed, s.isLineSealed = false, false
	s.mu.Unlock()
}

// heardOutMute is the name a turn muted by muteAfter is logged with.
const heardOutMute = "hearing the customer out"

// muteAfter makes every turn numbered above turn unheard until unmute, one that
// has already begun included: the customer spoke over the last of the closing
// line, turn's, and only the answer to a do-not-call request is still to be
// heard (callActions.hearOutLocked, #1245). Unlike a seal it leaves the
// conversation open: the caller's turns and the tools' answers ask for their
// turns as ever.
func (s *Session) muteAfter(turn int) {
	s.mu.Lock()
	s.isMutedAfter, s.mutedAfter = true, turn
	var flush playbackFlush
	if s.turnSeq > turn {
		flush = s.muteCurrentTurnLocked(heardOutMute)
	}
	s.mu.Unlock()
	s.reportPlaybackMarks(flush.marks)
}

// unmute lifts muteAfter for the turns that start from now on. Those it muted
// stay muted (isMutedTurn), the one in progress included.
func (s *Session) unmute() {
	s.mu.Lock()
	s.liftedAfter, s.liftedThrough = s.mutedAfter, s.turnSeq
	s.isMutedAfter = false
	s.mu.Unlock()
}

// isSealedNow reports whether sealAfter or sealAfterClosingLine is in force.
func (s *Session) isSealedNow() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.isSealed || s.isLineSealed
}

// sealAfterClosingLine makes the closing line the call asks for next the last
// thing the caller hears: the ending of a call whose callee is a call
// assistant (#743) or that loops on acknowledgement cuts (#635), through a
// closing target that has an announce. Every turn that starts after turn, the
// one the ending was decided in, other than the turn that says the line, is
// muted as sealAfter mutes one, and nothing but the line (Speak with isClosing)
// asks the model for a turn: no caller turn, cue or aside. The line is told
// from the rest by the provider's word that a turn says a spoken line
// (beginTurn), never by its place in the order, so a turn the provider makes by
// itself ahead of it is muted and the line is not.
//
// A turn that has already begun after turn is muted as sealAfter mutes it. It
// is not the line: the line has not been asked for yet.
func (s *Session) sealAfterClosingLine(turn int) playbackFlush {
	s.mu.Lock()
	s.isLineSealed, s.lineFrom, s.lineTurn, s.isLineEnded = true, turn+1, 0, false
	if s.turnSeq <= turn || s.mutedTurn == s.turnSeq {
		s.mu.Unlock()
		return playbackFlush{}
	}
	if s.framesQueued > 0 {
		flush := s.muteCurrentTurnLocked(sealedTurnMute)
		s.mu.Unlock()
		s.reportPlaybackMarks(flush.marks)
		return flush
	}
	s.sealCurrentTurnLocked()
	s.mu.Unlock()
	return playbackFlush{}
}

// isLineTurn reports whether turn is the one that says the closing line of a
// call sealed after it (sealAfterClosingLine).
func (s *Session) isLineTurn(turn int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.isLineSealed && turn != 0 && turn == s.lineTurn
}

// isLineStarted reports whether the closing line of a call sealed after it
// has started: its turn is known.
func (s *Session) isLineStarted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.isLineSealed && s.lineTurn != 0
}

// isOnAMutedLineTurnLocked reports whether the turn in progress is one the
// closing line's seal muted. The caller holds mu.
func (s *Session) isOnAMutedLineTurnLocked() bool {
	return s.isLineSealed && s.turnSeq >= s.lineFrom && s.turnSeq != s.lineTurn
}

// isPlayedOut reports whether the audio queued for the caller has played: the
// turn the call was sealed after has finished generating, or been cut or
// replaced (every turn after it is muted and queues nothing), and the leg's
// queue is empty.
func (s *Session) isPlayedOut() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.isLineSealed {
		// The closing line is the last thing heard: a muted turn after it
		// queues nothing, and its generation does not hold the ending.
		return s.isLineEnded && s.leg.Pending() == 0
	}
	return (!s.isResponding || s.turnSeq > s.sealedAfter) && s.leg.Pending() == 0
}

// whenPlayedOut runs f, on a goroutine of its own, once isPlayedOut has held
// for one more frame interval (the last frame is on the wire, not merely off
// the queue, as awaitDrained waits). It never runs f once the session has
// closed. The turn's end and its playback are told apart (02 §6): a turn
// still being generated when this is asked for finishes, and is heard, first.
func (s *Session) whenPlayedOut(f func()) {
	go func() {
		ticker := time.NewTicker(frameDurationMs * time.Millisecond)
		defer ticker.Stop()
		for drained := 0; drained < 2; {
			select {
			case <-s.done:
				return
			case <-ticker.C:
			}
			if s.isPlayedOut() {
				drained++
			} else {
				drained = 0
			}
		}
		if !s.isClosed() {
			f()
		}
	}()
}

// logMuted reports a muted turn, with what was dropped of it. The caller holds
// mu.
func (s *Session) logMuted() {
	if s.muteLog == nil {
		return
	}
	if s.muteLog.tool == openingReplayMute {
		s.log.Info("muted the model's reply to the cut of the opening; the opening is said again",
			"turn", s.mutedTurn, "playedMs", s.muteLog.playedMs, "flushedMs", s.muteLog.flushedMs,
			"droppedChunks", s.cutOffChunks)
		s.muteLog = nil
		return
	}
	if s.muteLog.tool == sealedTurnMute {
		s.log.Info("muted a turn that began after the call's ending was decided in a phase that says nothing",
			"turn", s.mutedTurn, "playedMs", s.muteLog.playedMs, "flushedMs", s.muteLog.flushedMs,
			"droppedChunks", s.cutOffChunks)
		s.muteLog = nil
		return
	}
	if s.muteLog.tool == heardOutMute {
		s.log.Info("muted a turn that had begun when the customer spoke over the last of the closing line",
			"turn", s.mutedTurn, "playedMs", s.muteLog.playedMs, "flushedMs", s.muteLog.flushedMs,
			"droppedChunks", s.cutOffChunks)
		s.muteLog = nil
		return
	}
	s.log.Info("muted the turn that called a tool into a closing phase with its own line",
		"turn", s.mutedTurn, "tool", s.muteLog.tool, "playedMs", s.muteLog.playedMs,
		"flushedMs", s.muteLog.flushedMs,
		"droppedChunks", s.cutOffChunks)
	s.muteLog = nil
}

// muteNextTurn asks for the next turn the model begins to be muted, or
// withdraws the request. It is for the turn that answers a goodbye's hangup
// (callActions.sayGoodbyeOnHangup): the goodbye has been said, and the turn the
// tool result brings would only say it again. Unlike MuteTurn it touches no
// queue: the goodbye's audio is still playing and stays. The turn is fenced
// off at beginTurn, after that reset, and its words are left out of the
// transcript as a muted turn's are.
func (s *Session) muteNextTurn(isMuted bool) {
	s.mu.Lock()
	s.isNextTurnMuted = isMuted
	s.mu.Unlock()
}

// isMutedTurn reports whether a turn's audio was muted (MuteTurn), and so
// whether its words are ones the caller did not hear. While the call is sealed
// (sealAfter) that is every turn after the one it was sealed after, and once
// the seal is lifted every turn that began while it held, however late its
// words arrive.
func (s *Session) isMutedTurn(turn int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.isMutedTurnLocked(turn)
}

// isMutedTurnLocked is isMutedTurn with mu held.
func (s *Session) isMutedTurnLocked(turn int) bool {
	return turn != 0 && (turn == s.mutedTurn || (s.isSealed && turn > s.sealedAfter) ||
		(s.isLineSealed && turn >= s.lineFrom && turn != s.lineTurn) ||
		(s.isMutedAfter && turn > s.mutedAfter) ||
		(turn > s.liftedAfter && turn <= s.liftedThrough))
}

// tellTheModelWhatWasHeard reports the interruption and how much of the turn
// reached the caller, so the provider's history matches the conversation that
// actually happened. Of a clip (PlayClip) it knows nothing: the item to trim
// would be another turn's.
func (s *Session) tellTheModelWhatWasHeard(reason provider.InterruptReason, playedMs int) {
	if s.isClipTurn(s.currentTurn()) {
		playedMs = -1
	}
	if err := s.model.Interrupt(reason, playedMs); err != nil {
		s.log.Warn("could not tell the model it was interrupted", "error", err)
	}
}

// stopPlayback drops queued speech and reports how much the caller heard, and
// whether the turn had queued any audio at all. Zero milliseconds with
// hadQueued set means the whole turn was flushed unheard (it was queued behind
// an earlier turn's tail); zero with it clear means there was nothing to hear.
//
// endsTheTurn says the flush is for the turn in progress. A stale interruption
// (see openTurns) is about an older turn whose audio was flushed when it was
// cancelled; it leaves the current turn's isResponding alone, because a turn
// that is still being generated is not over. The event carries no turn
// identity, so staleness is worked out from the order turns start and end.
func (s *Session) stopPlayback(endsTheTurn bool) playbackFlush {
	s.mu.Lock()
	flush := s.stopPlaybackLocked(endsTheTurn)
	s.mu.Unlock()
	s.reportPlaybackMarks(flush.marks)
	return flush
}

// stopPlaybackLocked is stopPlayback with mu held. It measures every line
// and turn the flush cut; reporting those marks is the caller's, outside mu.
func (s *Session) stopPlaybackLocked(endsTheTurn bool) playbackFlush {
	cleared := s.leg.ClearTx()
	s.settleTurnPlayedAtFlushLocked(cleared)
	flush := s.measureFlushLocked(cleared, endsTheTurn)
	// The conversation events and the provider trim keep the turn-level
	// accounting they have always used: frames handed to the leg for the
	// current turn, less what this flush removed. The line/turn ownership in
	// txFrames is for the transcript marks; the test legs and some provider
	// paths report pending frames only approximately, and the conversation's
	// ordering semantics must not move under them.
	flush.playedMs = max(s.framesQueued-cleared, 0) * frameDurationMs
	flush.hadQueued = s.framesQueued > 0
	// Asked before framesBehindOpening is judged below, which ends the tail.
	if tail, ok := s.openingTailLocked(cleared); ok {
		flush.openingTail = &tail
	}
	s.framer.reset()
	// The opening's tail, if one was on its way: a flush that took only the
	// frames queued behind it found it played in full (#715).
	if s.isOpeningTailQueued {
		s.isOpeningTailQueued = false
		if cleared <= s.framesBehindOpening && s.openingWordsLocked(s.openingTailTurn) != openingWordsOther {
			s.ct.markOpeningHeard()
		}
	}
	// What the tool-talk gate holds is queued audio in all but name.
	s.discardToolTalkLocked()

	s.framesQueued = 0
	s.isBotSpeaking = false
	s.audibleSince = time.Time{}
	s.audibleUntil = time.Time{}
	if endsTheTurn {
		s.isResponding = false
	}
	// Nothing is left to drain, and no dead-air timer should run: the caller is
	// already talking.
	s.drainGeneration++
	s.idleGeneration++

	return flush
}

// endInterruptedTurn accounts for an interruption event and reports whether it
// ended the turn in progress rather than an older, already-replaced one.
func (s *Session) endInterruptedTurn() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.openTurns = max(s.openTurns-1, 0)
	return s.openTurns == 0
}

// beginTurn starts a turn. isSpokenLine is the provider's word that the turn
// says a line (provider.Event.IsSpokenLine); it decides, with an aside owed,
// whether this turn is the aside (SpeakAside).
//
// isLineAskedAgain is the provider's word that the turn says the line of the
// turn just before it once more, because that turn called a tool and said
// nothing (provider.Event.IsLineAskedAgain). If that turn was the aside, so is
// this one: it is the wait line the caller is about to hear, and counted as a
// reply it would be judged as a claim no tool backs ("let me check"). The same
// goes for the opening's replay: the turn that says it is the opening (#1180).
func (s *Session) beginTurn(isSpokenLine, isLineAskedAgain bool) {
	s.beginTurnAt(isSpokenLine, isLineAskedAgain, time.Time{})
}

// beginTurnAt is beginTurn with the time the provider created the response,
// when the client reports it. A turn stamped at the moment this goroutine
// reaches the event can look like one that began after the caller stopped
// speaking, which makes a response made mid-sentence read as an answer to that
// sentence (#1060). Zero is the time of handling.
func (s *Session) beginTurnAt(isSpokenLine, isLineAskedAgain bool, startedAt time.Time) {
	s.mu.Lock()
	if s.isOpeningTurnLocked(s.turnSeq) {
		// Before its words go: hooks that run after this turn has started
		// judge the opening's turn by them (openingWordsLocked, #715).
		s.openingWordsTurn, s.openingWordsOf = s.turnSeq, s.judgeTurnWordsLocked()
	}
	s.noteLaterTurnLocked()
	// A turn replaced before it ended is judged first, with its own words.
	s.settleUnendedToolTalkLocked()
	// Its end is never reported under its own number, so a call held for that
	// end is answered only at a later turn's (opening_calls.go, #998): the
	// dead-air watch does not wait for it.
	if s.openTurns > 0 {
		maps.DeleteFunc(s.owedCalls, func(_ string, isHeld bool) bool { return isHeld })
	}
	s.framesQueued = 0
	s.nextBotLine, s.lastAudioLine = 0, botOutputLineRef{}
	s.prevTurn, s.prevTurnHadAudio = s.turnSeq, s.turnPlayedLocked()
	s.isTurnPlayed, s.turnAudibleSeq = false, 0
	s.turnSeq++
	s.turnStartedAt = startedAt
	if s.turnStartedAt.IsZero() {
		s.turnStartedAt = time.Now().UTC()
	}
	s.turnText = s.turnText[:0]
	s.turnTextHasDeltas = false
	s.isTurnTextCut = false
	s.turnToolCalls = 0
	s.isOpeningCallHeld = false
	s.turnCallerActed = false
	// Before openTurns counts this turn: whether the last one was still open
	// decides whether this one's words can be judged.
	s.beginToolTalkLocked()
	s.turnAnswers = s.answeredCallerTurnLocked()
	switch {
	case s.isReplayOwed && isSpokenLine:
		s.isReplayOwed = false
		s.replayTurn = s.turnSeq
	case isSpokenLine && isLineAskedAgain && s.replayTurn != 0 && s.replayTurn == s.turnSeq-1:
		s.replayTurn = s.turnSeq
	}
	switch {
	case s.isAsideOwed:
		s.isAsideOwed = false
		if isSpokenLine {
			s.asideTurn = s.turnSeq
		}
	case isSpokenLine && isLineAskedAgain && s.asideTurn != 0 && s.asideTurn == s.turnSeq-1:
		s.asideTurn = s.turnSeq
	}
	// The line of a non-terminal phase (#797): the first spoken-line turn after
	// SpeakPhaseLine, unless the aside or the opening's replay took it, or the
	// provider's second ask of the line just judged.
	switch {
	case s.isPhaseLineOwed && isSpokenLine && s.asideTurn != s.turnSeq && s.replayTurn != s.turnSeq:
		s.isPhaseLineOwed = false
		s.phaseLineTurn = s.turnSeq
		s.phaseLineTurnNode = s.owedPhaseLineNode
		s.phaseLineTurnText = s.owedPhaseLineText
		s.phaseLineTurnSeq = s.owedPhaseLineSeq
		s.owedPhaseLineNode, s.owedPhaseLineText, s.owedPhaseLineSeq = "", "", 0
	case isSpokenLine && isLineAskedAgain && s.phaseLineTurn != 0 && s.phaseLineTurn == s.turnSeq-1:
		s.phaseLineTurn = s.turnSeq
	}
	// A response that starts after speech_stopped answers the caller's turn,
	// whether or not it makes a sound (a tool call does not).
	s.timer.onResponseStarted()
	s.isResponding = true
	s.turnOwedUntil = time.Time{}
	s.openTurns = min(s.openTurns+1, 2)
	s.noteResponseStarted(s.turnSeq)
	// A muted turn that was cut short never reached its end.
	s.logMuted()
	if s.isCutOff {
		if s.cutOffChunks > 0 {
			s.log.Debug("dropped the audio of a response that was cut off",
				"chunks", s.cutOffChunks)
		}
		s.isCutOff, s.cutOffChunks = false, 0
	}
	if s.isNextTurnMuted {
		// After the reset above: this turn's audio is dropped through the same
		// fence, and its words stay out of the transcript (isMutedTurn).
		s.isNextTurnMuted = false
		s.mutedTurn = s.turnSeq
		s.isCutOff = true
		s.log.Info("muted the turn the goodbye's hangup brought; it is not played", "turn", s.turnSeq)
	}
	if s.isSealed && s.turnSeq > s.sealedAfter {
		// The call is ending in a phase that says nothing (sealAfter, #739):
		// fenced off the same way, whoever asked for the turn (the provider
		// answering the caller by itself, or a tool result doubao takes only
		// with a turn).
		s.mutedTurn = s.turnSeq
		s.isCutOff = true
		s.log.Info("a turn began after the call's ending was decided in a phase that says nothing; it is not played",
			"turn", s.turnSeq)
	}
	if s.isMutedAfter {
		// Fenced off the same way, until a request is recorded (muteAfter).
		s.mutedTurn = s.turnSeq
		s.isCutOff = true
		s.log.Info("a turn began while the customer is heard out over the last of the closing line; it is not played",
			"turn", s.turnSeq)
	}
	if s.isLineSealed {
		if isSpokenLine {
			s.lineTurn, s.isLineEnded = s.turnSeq, false
		} else if s.turnSeq >= s.lineFrom {
			// The call ends through its closing line and says nothing else
			// (sealAfterClosingLine, #743): a turn the provider makes by
			// itself, or one it owes the caller, is fenced off as a sealed
			// call's is, and what is queued ahead of it plays on.
			s.mutedTurn = s.turnSeq
			s.isCutOff = true
			s.log.Info("a turn began after the call's closing line was asked for; it is not played",
				"turn", s.turnSeq, "lineTurn", s.lineTurn)
		}
	}
	// Any pending drain or dead-air watch belongs to the previous turn.
	s.drainGeneration++
	s.idleGeneration++
	s.mu.Unlock()
}

// responseSoFar is what a response had done by the moment one of its events
// was emitted (Event.soFar).
type responseSoFar struct {
	// text is the words it had said, as the model's transcript gave them
	// (noteBotWords), at most maxTurnTextBytes.
	text string
	// audio is how much of its own audio it had queued for the caller.
	audio time.Duration
	// queued is how much audio, of any turn, was still waiting to be played.
	queued time.Duration
	// priorCalls is how many tool calls it had made before this one.
	priorCalls int
}

// maxTurnTextBytes bounds the words a turn keeps for judging the tool calls
// it makes (#484). A KiB is a long spoken answer in either language, and what
// is judged lies near its start: whether it says anything at all, and whether
// it is a goodbye.
const maxTurnTextBytes = 1024

// noteBotWords adds a piece of the model's transcript to the words of the turn
// in progress. The deltas are the words as they come (both Realtime event
// names, and doubao's text deltas, arrive as non-final OUTPUT_TRANSCRIPTs); a
// final repeats what its deltas said and is added only for a turn that sent
// none. Past maxTurnTextBytes the rest is dropped, cut at a character
// boundary. This is not the per-frame path, but it runs on every delta, so it
// reuses one buffer and allocates nothing once that has grown.
func (s *Session) noteBotWords(text string, isFinal bool) (kept string) {
	if text == "" {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	g := &s.talk
	if isFinal && s.turnTextHasDeltas {
		return s.cutFinalLocked(text)
	}
	if g.isHolding && g.leak.isHit {
		// The turn ended at a direction's wording (direction_leak.go): nothing
		// after it is kept, or published.
		return ""
	}
	// What is published is the piece as it came, less a direction's wording;
	// what is judged is as much of it as the budget keeps.
	kept = text
	if !isFinal {
		s.turnTextHasDeltas = true
	} else if len(s.turnText) > 0 {
		s.turnText = append(s.turnText, ' ')
	}
	room := maxTurnTextBytes - len(s.turnText)
	if room <= 0 {
		s.isTurnTextCut = true
		return kept
	}
	if len(text) > room {
		for room > 0 && !utf8.RuneStart(text[room]) {
			room--
		}
		text = text[:room]
		s.isTurnTextCut = true
	}
	start := len(s.turnText)
	s.turnText = append(s.turnText, text...)
	// A direction's wording anywhere in the turn (#797). Found, it is cut away
	// on an engine that holds; on any other it is only counted.
	if at := g.leak.find(s.turnText); at >= 0 {
		g.leak.isHit = true
		if g.isHolding {
			s.turnText = s.turnText[:at]
			text, kept = "", ""
			if at > start {
				text = string(s.turnText[start:])
				kept = text
			}
		}
	}
	s.noteToolTalkWordsLocked(text)
	return kept
}

// cutFinalLocked is a final transcript of a turn that sent deltas, cut at a
// direction's wording where the engine holds (noteBotWords): the final repeats
// what the deltas said and is what the transcript row carries. A final that does
// not contain the wording its deltas did is the turn's kept words. The caller
// holds mu.
func (s *Session) cutFinalLocked(text string) string {
	g := &s.talk
	if !g.isHolding {
		return text
	}
	if at := g.leak.find([]byte(text)); at >= 0 {
		return text[:at]
	}
	if g.leak.isHit {
		return string(s.turnText)
	}
	return text
}

func (s *Session) turnWords() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return string(s.turnText)
}

// toolCallSoFar numbers a tool call of the turn in progress and reports the
// turn and what its response had done before the call (responseSoFar), and
// whether the call waits for the response's end because the opening's own
// response made it before any of it was audible (isOpeningCall, #733): the
// turn's first call decides for all of them.
//
// isLate says the response has already ended (#998): a provider can finish a
// call after the response was given up. There is no end left for it to wait
// for, so it is an opening call only if nothing of the response was audible.
// Any other call is owed an answer from here (owedCalls); a late one is not,
// since its answer may wait for a turn that only the dead-air watch brings.
func (s *Session) toolCallSoFar(id string) (turn int, soFar responseSoFar, isOpeningCall, isLate bool, startedAt time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	soFar = responseSoFar{
		text:       string(s.turnText),
		audio:      time.Duration(s.framesQueued*frameDurationMs) * time.Millisecond,
		queued:     time.Duration(s.leg.Pending()*frameDurationMs) * time.Millisecond,
		priorCalls: s.turnToolCalls,
	}
	if s.turnToolCalls == 0 {
		s.isOpeningCallHeld = s.isOpeningTurnLocked(s.turnSeq) && s.isTurnInaudibleLocked()
	}
	s.turnToolCalls++
	isLate = s.openTurns == 0
	isOpeningCall = s.isOpeningCallHeld
	if isLate {
		isOpeningCall = isOpeningCall && s.isTurnInaudibleLocked()
	} else {
		s.owedCalls[id] = isOpeningCall
	}
	return s.turnSeq, soFar, isOpeningCall, isLate, s.turnStartedAt
}

// isHoldingTheFloor reports whether the bot has the floor: a turn is being
// generated, or its tail is still playing to the caller. A turn asked for now
// would collide with it, and the Realtime providers refuse it.
func (s *Session) isHoldingTheFloor() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.isResponding || s.isBotSpeaking ||
		(!s.turnOwedUntil.IsZero() && time.Now().Before(s.turnOwedUntil)) ||
		(s.framesQueued > 0 && s.leg.Pending() > 0)
}

// isAwaitingCallerWords reports whether the caller is speaking or has said what
// drive, which has read finalsRead final transcripts, does not know yet: a
// recent utterance (callerTurns) with no final transcript, or a final still on
// its way to drive.
func (s *Session) isAwaitingCallerWords(finalsRead int64) bool {
	s.ct.mu.Lock()
	isUnfinished := slices.ContainsFunc(s.ct.list, func(t *callerTurn) bool { return !t.isFinal })
	s.ct.mu.Unlock()
	// Read after the utterances: a final is counted before its utterance is
	// marked (onInputTranscript).
	return isUnfinished || s.callerFinals.Load() > finalsRead
}

// hasWordsAfter reports whether the caller has begun an utterance after the
// one numbered seq (callerTurn.seq) that a response is still to answer: one the
// session has not declined as an acknowledgement.
func (s *Session) hasWordsAfter(seq int) bool {
	s.ct.mu.Lock()
	defer s.ct.mu.Unlock()
	return slices.ContainsFunc(s.ct.list, func(t *callerTurn) bool { return t.seq > seq && !t.isDeclined })
}

// isTurnGenerating reports whether a turn is being made or has been asked for
// and has not started: a request for a line now would cut it off or be
// refused. Unlike isHoldingTheFloor, the tail of a finished turn still playing
// does not count: the provider is free, and a line asked for behind it queues
// after it.
func (s *Session) isTurnGenerating() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.isResponding ||
		(!s.turnOwedUntil.IsZero() && time.Now().Before(s.turnOwedUntil))
}

// queuedPlayout is how long the audio queued for the caller takes to play.
func (s *Session) queuedPlayout() time.Duration {
	return time.Duration(s.leg.Pending()) * frameDurationMs * time.Millisecond
}

func (s *Session) audioProgress() (finishedTurns int, isCurrentSpeaking bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.audioTurns, s.framesQueued > 0
}

// audioSince reports whether a turn after the given one has finished with
// audio, and whether the current turn has audio queued now. beginTurn resets
// the queued count, so the leftover frames of an earlier turn never read as the
// current turn speaking.
func (s *Session) audioSince(turn int) (hasSpoken, isCurrentSpeaking bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastAudioTurn > turn, s.framesQueued > 0
}

func (s *Session) currentTurn() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.turnSeq
}

// endResponse closes out the turn whose response the provider has finished, in
// the one order drive depends on: generation ends (finishTurn), the turn's
// TURN_DONE goes on the events channel, and only then is its marker handed to
// the playback watcher, so a turn's PLAYBACK_DONE is never published before its
// TURN_DONE, however long this goroutine is held up in between (#627). Every
// consumer of PLAYBACK_DONE in drive judges the playback with the facts
// TURN_DONE recorded. Both events are built from the one marker, so they name
// the same turn.
//
// A call that listens first holds its ResponseDone with the rest of the opening
// and replays it through here at the release (pumpModelEvents). An interrupted
// turn's TURN_DONE hands over no marker: its flush retires any that is still
// draining (stopPlaybackLocked), so no PLAYBACK_DONE follows it.
//
// The tool-talk gate gives the turn its verdict first: what it held plays
// before the turn's end, or is dropped, with all that means for a dropped turn
// (tool_talk.go).
func (s *Session) endResponse(isAbandoned bool) {
	talk := s.settleToolTalk(true, isAbandoned)
	s.emitDueBotFinals()
	// An abandoned response the caller heard none of is a turn nobody heard,
	// its words included (#754, #798).
	fate := fateEnded
	if isAbandoned {
		fate = fateAbandoned
	}
	isUnheard := s.settlePendingFinals(fate)
	s.reportToolTalk(talk)
	marker, phaseLineText, toolCalls := s.finishTurn(isAbandoned || talk.isDropped)
	marker.isDropped = talk.isDropped
	s.mu.Lock()
	isOpeningUnplayed := !talk.isDropped && s.isOpeningUnplayedLocked()
	isOpeningCallRefused := s.isOpeningCallRefusedLocked()
	s.mu.Unlock()
	marker.isOpeningUnplayed = isOpeningUnplayed
	// A dropped opening is said again unless a call it made ran: that call's
	// result answers it. One whose calls were not run, which are answered
	// first, or on a call still listening for the callee, is said again by the
	// orchestrator, which owns both (#733): said from here, the line could go
	// to the model ahead of those answers, or inside the grace.
	isDroppedOpening := talk.isDropped && talk.isOpening && (talk.toolCalls == 0 || isOpeningCallRefused)
	isOpeningDropped := isDroppedOpening && (isOpeningCallRefused || s.isListening.Load())
	words := s.turnWords()
	if isUnheard {
		words = ""
	}
	s.mu.Lock()
	isCallerActed, isTextCut := s.turnCallerActed, s.isTurnTextCut
	isLineReasked := s.isLineReasked
	s.isLineReasked = false
	s.mu.Unlock()
	if marker.phaseLineNode != "" {
		w := judgeLineWords(phaseLineText, words, isTextCut)
		if talk.isDropped || !marker.hasAudio || isLineReasked || toolCalls > 0 ||
			(w != openingWordsSaid && w != openingWordsNone) {
			marker.phaseLineNode = ""
			marker.phaseLineSeq = 0
		}
	}
	s.emit(Event{Type: EventTypeTurnDone, Turn: marker.turn, HasAudio: marker.hasAudio,
		IsInterrupted: talk.isDropped, IsDropped: talk.isDropped, IsAside: marker.isAside,
		isPhaseLine: marker.isPhaseLine, isCallerActed: isCallerActed, isTextCut: isTextCut,
		isLineReasked:     isLineReasked,
		isOpeningUnplayed: isOpeningUnplayed, isOpeningCallRefused: isOpeningCallRefused,
		isOpeningDropped: isOpeningDropped, isUnheard: isUnheard, isAbandoned: isAbandoned,
		answered: s.callerTurnAnswered(), soFar: responseSoFar{text: words}})
	select {
	case s.playbackDone <- marker:
	default:
		s.log.Warn("playback watcher is behind; a turn boundary was not tracked")
	}
	if isDroppedOpening && !isOpeningDropped {
		s.sayDroppedOpeningAgain(talk.turn)
	}
}

// finishTurn ends a turn's generation and returns the marker its playback is
// followed by; endResponse hands it over. isAbandoned is the provider's word
// that its watchdog gave this response up (provider.Event.IsAbandoned). Such a
// response that queued no audio did not answer the caller, whatever it did to
// the turn timer when it started, so the timer is put back before the playback
// watcher can arm the dead-air watch (turnTimer.onResponseAbandoned). One that
// queued audio was heard in part and is left as it is. endResponse passes a
// turn the tool-talk gate dropped as abandoned: it queued nothing either.
func (s *Session) finishTurn(isAbandoned bool) (marker playbackMarker, phaseLineText string, toolCalls int) {
	s.mu.Lock()
	// The tail of the last sentence is worth padding out rather than losing.
	s.frameLine = s.lastAudioLine
	if s.frameLine.turn == 0 {
		s.frameLine = botOutputLineRef{turn: s.turnSeq, line: 1}
	}
	s.framer.flush(s.queueFrame)
	if !isAbandoned {
		if s.audioCompleteTurns == nil {
			s.audioCompleteTurns = map[int]bool{}
		}
		s.audioCompleteTurns[s.turnSeq] = true
	}
	s.isBotSpeaking = false
	s.isResponding = false
	s.openTurns = max(s.openTurns-1, 0)
	s.drainGeneration++
	s.logMuted()
	if s.isLineSealed && s.turnSeq == s.lineTurn {
		s.isLineEnded = true
	}
	hasAudio := s.framesQueued > 0
	if hasAudio {
		s.audioTurns++
		s.lastAudioTurn = s.turnSeq
	}
	if s.isOpeningTurnLocked(s.turnSeq) && s.mutedTurn != s.turnSeq {
		// Its words are all in: every engine here reports a turn's transcript
		// before the turn's end (opening_words.go).
		words := s.judgeTurnWordsLocked()
		if hasAudio && words != openingWordsOther {
			// After the framer's flush: every frame of the opening is queued.
			s.isOpeningTailQueued, s.framesBehindOpening, s.openingTailTurn = true, 0, s.turnSeq
			s.openingTailFrames = s.framesQueued
		}
		s.logOpeningWordsLocked(words, hasAudio)
	}
	if isAbandoned && !hasAudio {
		s.timer.onResponseAbandoned()
	}
	isPhaseLine := s.phaseLineTurn != 0 && s.turnSeq == s.phaseLineTurn
	marker = playbackMarker{generation: s.drainGeneration, turn: s.turnSeq, hasAudio: hasAudio,
		isAside:     s.asideTurn != 0 && s.turnSeq == s.asideTurn,
		isPhaseLine: isPhaseLine}
	if isPhaseLine {
		marker.phaseLineNode = s.phaseLineTurnNode
		marker.phaseLineSeq = s.phaseLineTurnSeq
		phaseLineText = s.phaseLineTurnText
	}
	toolCalls = s.turnToolCalls
	s.mu.Unlock()
	return marker, phaseLineText, toolCalls
}

// playbackMarker identifies one turn's handoff to the playback watcher.
type playbackMarker struct {
	generation uint64
	turn       int
	// hasAudio says the turn queued audio for the caller.
	hasAudio bool
	// isAside says the turn said an aside (SpeakAside); isPhaseLine that it is
	// the line of a non-terminal phase (SpeakPhaseLine).
	isAside     bool
	isPhaseLine bool
	// phaseLineNode and phaseLineSeq carry the mid-call announce to count as
	// heard in full when this turn's playback drains (#758, step 0); empty
	// when the turn is not one or did not say the line.
	phaseLineNode string
	phaseLineSeq  int
	// isDropped says the tool-talk gate dropped the turn unheard: the watcher
	// publishes no PLAYBACK_DONE for it and arms the dead-air watch all the
	// same (endResponse).
	isDropped bool
	// isSilent says the turn ended with nothing played, or its request was
	// refused (watchAfterNothingPlayed, #798): the watcher publishes no
	// PLAYBACK_DONE and arms the dead-air watch from idleGeneration, read when
	// the marker was made. isOpeningUnplayed says the turn was an opening of
	// which nothing was audible: its playback marks the opening heard for no
	// one.
	isSilent          bool
	idleGeneration    uint64
	isOpeningUnplayed bool
}

//
// Playback and dead air.
//

// watchPlayback follows a turn from the end of generation to the end of
// hearing, and then watches for a caller who says nothing at all.
//
// The two are separate events because the model finishing a sentence and the
// caller having heard it are separated by everything still in the send queue.
// Anything that must not cut the bot off mid-word — a transfer, a goodbye —
// has to wait for the second, not the first.
func (s *Session) watchPlayback() {
	defer s.wg.Done()

	var next playbackMarker
	var hasNext bool

	for {
		marker := next
		if hasNext {
			hasNext = false
		} else {
			select {
			case <-s.done:
				return
			case marker = <-s.playbackDone:
			}
		}

		idleGeneration, drained := s.awaitDrained(marker.generation)
		if !drained {
			continue
		}
		if marker.isSilent {
			// Caller speech between the turn's end and now has moved the
			// counter already: the watch stays stale.
			idleGeneration = marker.idleGeneration
		}
		// The queue has drained: an opening queued ahead of this turn has been
		// heard too, its own marker spent or not (#715).
		s.settleOpeningTail()
		// A dropped turn was heard by nobody: no PLAYBACK_DONE, as for a cut
		// one, but the silence after it is watched like any other.
		if !marker.isDropped && !marker.isSilent {
			if !marker.isOpeningUnplayed {
				s.noteOpeningHeard(marker.turn, marker.hasAudio)
			}
			if marker.phaseLineNode != "" && !s.isMutedTurn(marker.turn) {
				s.notePhaseLineHeard(marker.phaseLineNode, marker.phaseLineSeq)
			}
			s.emit(Event{Type: EventTypePlaybackDone, Turn: marker.turn, HasAudio: marker.hasAudio,
				IsAside: marker.isAside, isPhaseLine: marker.isPhaseLine})
			if s.afterPlaybackDone != nil {
				s.afterPlaybackDone()
			}
		}
		s.drainRearm()
		var fired bool
		next, hasNext, fired = s.awaitCallerOrDeadAir(idleGeneration)

		// The watch fired and nothing followed. Normally the reprompt starts a
		// turn and the next marker restarts the cycle; when the reprompt could
		// not be sent (an engine that takes no text cue), nothing ever would,
		// and the call sat silent with its NO_INPUT count stuck. RewatchDeadAir
		// asks for the same watch again, honoured only while the caller has
		// still said nothing since the one that fired.
		for fired && !hasNext {
			select {
			case <-s.done:
				return
			case marker := <-s.playbackDone:
				next, hasNext = marker, true
			case <-s.rearm:
				if !s.isCurrentIdle(idleGeneration) {
					continue
				}
				next, hasNext, fired = s.awaitCallerOrDeadAir(idleGeneration)
			}
		}
	}
}

// RewatchDeadAir asks for another dead-air watch after a NO_INPUT whose
// reprompt could not be sent, so that a caller who stays silent is reported
// again instead of being left on a line nobody is watching. It never blocks,
// and does nothing once the session has closed, when the caller has spoken
// since the watch fired, or when a turn is on its way (the turn restarts the
// watch itself).
func (s *Session) RewatchDeadAir() {
	select {
	case s.rearm <- struct{}{}:
	default:
	}
}

// drainRearm drops a re-arm request left over from an earlier cycle.
func (s *Session) drainRearm() {
	select {
	case <-s.rearm:
	default:
	}
}

// awaitDrained waits for the send queue to empty, reporting false if the turn
// was superseded — interrupted, or followed by another — while it waited.
//
// It also returns the idle generation the turn's dead-air watch carries,
// read under the same lock that confirms the drain. Speech from that instant
// on cancels the watch: read any later, after PLAYBACK_DONE is published, a
// caller who spoke in between had already moved the counter, the watch took
// the moved value, and dead air was reported over them.
func (s *Session) awaitDrained(generation uint64) (uint64, bool) {
	ticker := time.NewTicker(frameDurationMs * time.Millisecond)
	defer ticker.Stop()

	for {
		if !s.isCurrentDrain(generation) {
			return 0, false
		}
		if s.leg.Pending() == 0 {
			// One more frame interval so the last frame is actually on the
			// wire, not merely off the queue.
			select {
			case <-s.done:
				return 0, false
			case <-ticker.C:
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.idleGeneration, s.drainGeneration == generation
		}
		select {
		case <-s.done:
			return 0, false
		case <-ticker.C:
		}
	}
}

// awaitCallerOrDeadAir reports dead air if the caller stays silent. It returns
// the next turn's marker, if one arrives first, for the caller to handle.
//
// The wait has to watch for that marker as well as for the clock: the bot
// speaking again says there was no dead air to report, and the new turn's
// playback must be followed from the moment it ends, not from whenever a
// timeout nobody is waiting for any more happens to expire. Leaving the marker
// in the channel put seconds of silence in front of every armed transfer.
//
// While a tool call is owed an answer the clock does not run (deadAirWait);
// the marker and the session's end are waited for all the same.
//
// The last result says the watch fired and reported NO_INPUT.
func (s *Session) awaitCallerOrDeadAir(generation uint64) (playbackMarker, bool, bool) {
	timeout := s.noInputAfter()
	if timeout <= 0 {
		return playbackMarker{}, false, false
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	for {
		select {
		case <-s.done:
			return playbackMarker{}, false, false
		case marker := <-s.playbackDone:
			return marker, true, false
		case <-timer.C:
		}
		// A stale timer recognises itself rather than being stopped, which
		// removes the race between cancelling and firing entirely.
		turn, wait, isCurrent := s.deadAirWait(generation, timeout)
		if !isCurrent {
			return playbackMarker{}, false, false
		}
		if wait > 0 {
			timer.Reset(wait)
			continue
		}
		s.log.Info("dead air", "afterMs", timeout.Milliseconds())
		// The application is about to prompt a caller whose last turn the
		// engine never answered: that wait is not latency.
		words, isUnanswered := s.stepIn(turnUnansweredNoInput)
		s.emit(Event{Type: EventTypeNoInput, Turn: turn, IsCallerUnanswered: isUnanswered, Text: words})
		return playbackMarker{}, false, true
	}
}

// cancelDeadAirWatch invalidates any timer waiting on the caller. It touches
// only the idle counter: speech says the caller is there, not that a turn's
// audio stopped being on its way to them.
func (s *Session) cancelDeadAirWatch() {
	s.mu.Lock()
	s.idleGeneration++
	s.mu.Unlock()
}

func (s *Session) isCurrentDrain(generation uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.drainGeneration == generation
}

func (s *Session) isCurrentIdle(generation uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.idleGeneration == generation
}

// deadAirWait is what a dead-air watch whose timer has fired finds, all read
// under one lock: whether it is still current; how long it has yet to wait,
// none when the silence has lasted a whole timeout; and the turn in progress.
// While the watch is current no turn has begun since it was armed, so that is
// the last turn before the silence (Event.Turn on a NO_INPUT).
func (s *Session) deadAirWait(generation uint64, timeout time.Duration) (turn int, wait time.Duration, isCurrent bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	wait = timeout - time.Since(s.answeredAt)
	if len(s.owedCalls) > 0 {
		wait = timeout
	}
	return s.turnSeq, wait, s.idleGeneration == generation
}

//
// Keypresses.
//

// pumpDigits turns keypresses into conversation.
//
// A keypress takes the floor immediately — someone pressing a key while the
// bot talks has decided they are done listening — and the digit is put to the
// model as something the caller did, because otherwise it has no way to know
// it happened.
//
// Once the call's ending is armed the closing line is all that is left to say,
// and a keypress cannot change what happens next. It is still recorded and
// reported (the DIGIT event), but it neither cuts the line off nor asks the
// model for a turn: every key interrupted the line and got its own reply, so a
// caller pressing 0 five times heard the goodbye in five fragments and the
// transfer waited for the last full one.
func (s *Session) pumpDigits() {
	defer s.wg.Done()

	digits := s.leg.Digits()
	for {
		select {
		case <-s.done:
			return
		case digit, ok := <-digits:
			if !ok {
				return
			}
			if s.cfg.IsEndingArmed != nil && s.cfg.IsEndingArmed() {
				s.log.Info("a keypress after the ending was armed is only recorded", "digit", digit)
				s.emit(Event{Type: EventTypeDigit, Text: digit})
				continue
			}
			s.noteCallerActivity()
			// A keypress is the caller's own input: it abandons an open turn
			// measurement the way speech does, and is not the application
			// stepping in.
			s.mu.Lock()
			s.turnCallerActed = true
			s.timer.onSpeechStarted()
			s.mu.Unlock()
			s.bargeIn(provider.InterruptReasonDTMF)
			s.emit(Event{Type: EventTypeDigit, Text: digit})

			if err := s.sendCue(keypressText(digit)); err != nil {
				s.log.Warn("could not report a keypress to the model",
					"digit", digit, "error", err)
			}
		}
	}
}

// keypressText is how a keypress is described to the model. It reads as a
// stage direction rather than as speech, so the model does not answer as if
// the caller had said the number out loud.
func keypressText(digit string) string {
	return fmt.Sprintf("(The caller pressed %s on their keypad.)", digit)
}

//
// Lifecycle.
//

// watchLeg ends the model session when the caller hangs up.
func (s *Session) watchLeg() {
	defer s.wg.Done()

	select {
	case <-s.leg.Stopped():
		s.log.Info("caller leg ended, closing the model session")
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		s.Close(ctx)
	case <-s.done:
	}
}

// fail ends the call because the conversation cannot go on. After Close it
// does nothing: the call is over, and an error that follows is the close's own
// (a send to a model that Close just shut, #500), not a failure. This is
// deterministic because Close closes done before it closes the model, so a
// send that fails because of the close always finds done closed here.
func (s *Session) fail(reason string, err error) {
	if s.isClosed() {
		s.log.Debug("ai call failure ignored, the call was already closed",
			"reason", reason, "error", err)
		return
	}
	s.log.Error("ai call failed", "reason", reason, "error", err)
	s.emit(Event{Type: EventTypeFailed, Text: reason, Err: err})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	s.Close(ctx)
}

// emit publishes an event, dropping it once the call is over. The check of
// done comes first because the select below picks at random when both its
// cases are ready, and an event published after Close must not be delivered
// half the time.
func (s *Session) emit(event Event) {
	if s.isClosed() {
		return
	}
	select {
	case s.events <- event:
	case <-s.done:
	}
}

// endMutedLineTurn ends the turn in progress when it is one the closing line's
// seal muted (sealAfterClosingLine) and the provider reported it cancelled,
// without flushing the leg's queue, which holds the line. It reports whether it
// was one.
func (s *Session) endMutedLineTurn(isCurrent bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.isOnAMutedLineTurnLocked() {
		return false
	}
	if isCurrent {
		s.isResponding = false
	}
	s.framer.reset()
	s.discardToolTalkLocked()
	return true
}
