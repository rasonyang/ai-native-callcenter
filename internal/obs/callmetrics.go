// SPDX-License-Identifier: Apache-2.0

package obs

import (
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// The capacity budget's runtime enforcement (design 06 §6). Everything here is
// a number the budget makes a claim about, so that the claim can be checked on
// a running system rather than argued about: how many calls are up, how well
// their media kept time, and how quickly the provider started speaking.
//
// Instruments live here rather than in the packages that feed them because
// their names are a contract with whatever scrapes them, and a contract spread
// across packages is one nobody can read. Every name carries the aicc_
// prefix.
var (
	turnLatency        metric.Int64Histogram
	callsActive        metric.Int64UpDownCounter
	rtpLateTicks       metric.Int64Counter
	rtpFramesSent      metric.Int64Counter
	jitterLost         metric.Int64Counter
	jitterDropped      metric.Int64Counter
	jitterFilled       metric.Int64Counter
	uplinkReceived     metric.Int64Counter
	uplinkSent         metric.Int64Counter
	uplinkFilled       metric.Int64Counter
	uplinkDropBacklog  metric.Int64Counter
	uplinkDropRx       metric.Int64Counter
	providerFirstAud   metric.Int64Histogram
	turnUnanswered     metric.Int64Counter
	providerErrors     metric.Int64Counter
	providerSessions   metric.Int64Counter
	providerDialFails  metric.Int64Counter
	providerTokens     metric.Int64Counter
	providerRateLimit  metric.Int64Gauge
	providerQuota      metric.Int64Gauge
	providerStartWait  metric.Int64Histogram
	providerRateLeft   metric.Int64Gauge
	providerUnanswered metric.Int64Counter
	botInterruptions   metric.Int64Counter
	botTurnCuts        metric.Int64Counter
	echoDelay          metric.Int64Histogram
	echoReturnLoss     metric.Float64Histogram
	echoCalls          metric.Int64Counter
	echoInterruptions  metric.Int64Counter
	echoSuppressCalls  metric.Int64Counter
	echoSuppressFrames metric.Int64Counter
	echoGateOpenings   metric.Int64Counter
	botSessionLimits   metric.Int64Counter
	botSilenceLimits   metric.Int64Counter
	botUnbacked        metric.Int64Counter
	botClaimCues       metric.Int64Counter
	botWordlessHangups metric.Int64Counter
	botLeadGuard       metric.Int64Counter
	botSlotValues      metric.Int64Counter
	botMachineAnswered metric.Int64Counter
	botFirstMedia      metric.Int64Histogram
	botFirstAudio      metric.Int64Histogram
	botCallerFirstWait metric.Int64Histogram
	botSlots           metric.Int64UpDownCounter
	botOverflow        metric.Int64Counter
	botOverflowHold    metric.Int64Histogram

	transcribeFramesDropped metric.Int64Counter
	transcribeFramesSent    metric.Int64Counter

	webhookDeliveries metric.Int64Counter

	recordingIngestFailures metric.Int64Counter
	recordingSpoolUnbooked  metric.Int64Gauge

	campaignUnmappedCause metric.Int64Counter
	campaignLineRejected  metric.Int64Counter
	campaignAttempts      metric.Int64Counter
	campaignLeadVerdicts  metric.Int64Counter
	campaignLeadNotJudged metric.Int64Counter
	dialerInFlight        metric.Int64UpDownCounter
	dialerBlocked         metric.Int64Counter
	didOutboundInUse      metric.Int64UpDownCounter
	campaignAnswerUCB     metric.Float64Gauge
	campaignOverflow      metric.Int64Counter

	switchRTPExhausted metric.Int64Counter

	callMaxDurationKills metric.Int64Counter
)

// CallKind labels a live call. The two populations overlap rather than sum:
// a call the bot answered is on the switch as well, so it is counted under
// both. SWITCH is what the machine is carrying; BOT is what the model is.
const (
	CallKindBot    = "BOT"
	CallKindSwitch = "SWITCH"
)

func init() {
	meter := otel.Meter("aicc")

	// Errors are ignored deliberately: an instrument that cannot be created
	// leaves a nil that every call site already tolerates, and no telephony
	// path should fail because a counter did not.
	//
	// The latency budget lives or dies on one number: how long the caller
	// waits between finishing their sentence and hearing the answer begin. It
	// is measured per turn, from the provider reporting the caller stopped to
	// the first frame of the reply being handed to the wire. The window starts
	// at speech_stopped, after the VAD's silence hold: the hold is a
	// configuration constant (500 ms by default), so the budget's
	// caller-stop-to-caller-hears p50 <= 1.2 s corresponds to <= ~700 ms here.
	turnLatency, _ = meter.Int64Histogram("aicc_turn_latency_ms",
		metric.WithDescription("Per turn: provider speech_stopped to the first "+
			"reply frame handed to the RTP queue, in milliseconds. The VAD "+
			"silence hold happens before this window."),
		metric.WithUnit("ms"),
		metric.WithExplicitBucketBoundaries(100, 200, 300, 400, 500, 700, 900,
			1200, 1600, 2000, 3000, 5000),
	)
	callsActive, _ = meter.Int64UpDownCounter("aicc_calls_active",
		metric.WithDescription("Calls currently up. SWITCH counts every call the switch "+
			"is carrying, BOT the subset the model is answering; they overlap."))
	rtpFramesSent, _ = meter.Int64Counter("aicc_rtp_frames_sent_total",
		metric.WithDescription("Audio frames handed to the wire on AI legs."))
	rtpLateTicks, _ = meter.Int64Counter("aicc_rtp_late_ticks_total",
		metric.WithDescription("Send ticks that ran a whole frame late. The caller hears these."))
	jitterLost, _ = meter.Int64Counter("aicc_jitter_lost_total",
		metric.WithDescription("Inbound frames that never arrived."))
	jitterDropped, _ = meter.Int64Counter("aicc_jitter_dropped_total",
		metric.WithDescription("Inbound frames that arrived too late to be of use."))
	jitterFilled, _ = meter.Int64Counter("aicc_jitter_filled_total",
		metric.WithDescription("Silence frames substituted for missing inbound audio."))
	uplinkReceived, _ = meter.Int64Counter("aicc_uplink_frames_received_total",
		metric.WithDescription("Caller frames that reached the AI leg's 20 ms uplink clock."))
	uplinkSent, _ = meter.Int64Counter("aicc_uplink_frames_sent_total",
		metric.WithDescription("Frames the uplink clock fed the provider, real and filled."))
	uplinkFilled, _ = meter.Int64Counter("aicc_uplink_frames_filled_total",
		metric.WithDescription("Silence frames the uplink clock sent because the caller's "+
			"phone sent nothing for that 20 ms slot."))
	uplinkDropBacklog, _ = meter.Int64Counter("aicc_uplink_frames_dropped_backlog_total",
		metric.WithDescription("Caller frames dropped because the uplink backlog passed 100 ms."))
	uplinkDropRx, _ = meter.Int64Counter("aicc_uplink_frames_dropped_rx_total",
		metric.WithDescription("Caller frames the RTP session dropped because the consumer "+
			"fell behind."))
	turnUnanswered, _ = meter.Int64Counter("aicc_turn_unanswered_total",
		metric.WithDescription("Caller turns the engine never answered before the "+
			"application stepped in with a dead-air check, a cue or a line of its own, by "+
			"provider. Excluded from aicc_turn_latency_ms: the reply that follows is the "+
			"application's, not the engine's answer."))
	providerFirstAud, _ = meter.Int64Histogram("aicc_provider_first_audio_ms",
		metric.WithDescription("Provider share of turn latency: caller stopped speaking "+
			"to the first byte of the reply."),
		metric.WithUnit("ms"),
		metric.WithExplicitBucketBoundaries(100, 200, 300, 400, 500, 700, 900, 1200, 1600, 2000, 3000))
	providerErrors, _ = meter.Int64Counter("aicc_provider_ws_errors_total",
		metric.WithDescription("Provider sessions that ended on an error rather than a hangup."))
	providerSessions, _ = meter.Int64Counter("aicc_provider_sessions_started_total",
		metric.WithDescription("Provider sessions this process opened, by provider. Vendors "+
			"rate-limit session creation rather than concurrency — doubao allows 60 a "+
			"minute per application id — so the rate of opening them is a quota a busy "+
			"minute can exhaust while every other number here looks healthy."))
	providerDialFails, _ = meter.Int64Counter("aicc_provider_dial_failures_total",
		metric.WithDescription("Provider sessions that could not be started, by provider, "+
			"status and reason. status is the HTTP status of a refused upgrade (429, 401, "+
			"...; HTTP_OTHER outside 100-599), CLOSE_<code> for a socket the provider "+
			"closed during setup after accepting the upgrade, ERROR_EVENT for an error "+
			"event during setup, TIMEOUT for a setup the provider never confirmed, "+
			"NETWORK for no answer to classify. reason is QUOTA_EXCEEDED (a 429, or "+
			"vendor text that says quota, rate limit or throttling), AUTH_REJECTED "+
			"(401, 403, or text about the key) or OTHER. limit is the limit a quota "+
			"refusal spoke for: REQUESTS (session starts) or TOKENS where the "+
			"vendor's words name it, UNKNOWN where they do not; empty for a failure "+
			"that is not a quota refusal (#652). A session the call gave up "+
			"on (the caller hung up during setup) is not counted."))
	providerTokens, _ = meter.Int64Counter("aicc_provider_tokens_total",
		metric.WithDescription("Tokens the provider reported a response cost (response.done "+
			"usage), by provider and direction: INPUT, OUTPUT, or UNSPLIT for the part of a "+
			"reported total the vendor did not split between them. Vendors cap tokens per "+
			"minute, input and output together, beside session starts per minute, so "+
			"rate() of this against the profile's token limit is how close a busy minute "+
			"runs to the cap (aicc_provider_quota_per_minute{kind=\"TOKENS\"})."))
	providerQuota, _ = meter.Int64Gauge("aicc_provider_quota_per_minute",
		metric.WithDescription("The provider's quota this process paces campaign admission "+
			"by, as a rate per minute, by provider and kind: SESSIONS (session starts) and "+
			"TOKENS (input and output together). The profile's documented default for its "+
			"own model, or the deployment's AICC_PROVIDER_*_LIMIT over AICC_PROVIDER_*_PERIOD "+
			"(or AICC_PROVIDER_*_RPM), scaled to a minute; a limit stated over a shorter "+
			"period also caps every such period. 0 is unknown or off. Compare "+
			"rate(aicc_provider_sessions_started_total[1m]) * 60 and "+
			"rate(aicc_provider_tokens_total[1m]) * 60 with it."))
	providerStartWait, _ = meter.Int64Histogram("aicc_provider_session_start_wait_ms",
		metric.WithDescription("Per campaign call: how long its provider session start waited "+
			"for room in the provider's session window, in milliseconds, by provider and "+
			"outcome: ROOM (the window had room, at once or once its oldest start left), "+
			"BOUND (the wait reached its bound and the start was made with the window "+
			"full; the provider may refuse it) or CALL_ENDED (the call ended while it "+
			"waited; no start was made). The callee has answered and hears silence "+
			"meanwhile. Inbound and internal calls never wait and are not recorded."),
		metric.WithUnit("ms"),
		metric.WithExplicitBucketBoundaries(0, 50, 100, 250, 500, 1000, 1500, 2000, 3000))
	providerRateLimit, _ = meter.Int64Gauge("aicc_provider_ratelimit_limit",
		metric.WithDescription("The limit the provider's last upgrade response stated in a "+
			"rate-limit header, by provider and kind (REQUESTS, TOKENS, UNSPECIFIED for "+
			"an unqualified X-RateLimit-Limit). Absent when the vendor sends none, which "+
			"is what qwen did on the deployment checked (docs/design/06-capacity.md)."))
	providerRateLeft, _ = meter.Int64Gauge("aicc_provider_ratelimit_remaining",
		metric.WithDescription("What the provider's last upgrade response said remains of "+
			"that limit, by provider and kind, when it says."))
	providerUnanswered, _ = meter.Int64Counter("aicc_provider_response_unanswered_total",
		metric.WithDescription("Requests for a response (response.create) the provider never "+
			"created within the client's bound, by provider, kind (OPENING, LINE, TOOL, CUE, "+
			"OWED) and outcome: SUPERSEDED (a line waiting for the floor was asked for "+
			"instead), RETRIED (asked once more) or DROPPED (the retry was not created "+
			"either and the request was given up). Each one is dead air the caller heard."))
	botSessionLimits, _ = meter.Int64Counter("aicc_bot_session_limits_total",
		metric.WithDescription("AI calls the platform ended because they reached the "+
			"flow's time limit (global.maxDurationSec), by how: TRANSFER, counted "+
			"when the transfer to the number's queue is armed (not when it completes), "+
			"or HANGUP when no queue was open."))
	botSilenceLimits, _ = meter.Int64Counter("aicc_bot_silence_limit_calls_total",
		metric.WithDescription("AI calls the platform hung up because neither side had "+
			"been audible for AICC_BOT_SILENCE_LIMIT (hangupCause SILENCE_LIMIT, #798), "+
			"by provider. Each one is a call that sat in silence with no bot audio "+
			"played and no caller speech: look at the provider's turns first."))
	botUnbacked, _ = meter.Int64Counter("aicc_bot_unbacked_claims_total",
		metric.WithDescription("Bot turns that told the caller of an action no tool call "+
			"backed, by claim (TRANSFER, LOOKUP, MESSAGE, FAREWELL) and provider. Read "+
			"from the bot's own transcript, so a signal rather than proof; counted before "+
			"anything acts on it, and labelled by provider to say whether one engine "+
			"does it and the others do not."))
	botWordlessHangups, _ = meter.Int64Counter("aicc_bot_wordless_hangups_total",
		metric.WithDescription("Hangups the bot made in a response that had said nothing "+
			"when the call arrived, and that ran (the call's ending was armed), by reason "+
			"(the hangup's own), caller_turn (QUESTION: the caller's last words ended in a "+
			"question; OTHER: they did not; UNKNOWN: the call ended before they were "+
			"transcribed) and provider. The answer guard judges the bot's words and has none "+
			"to judge here, so this is how often a hangup it cannot see follows a question. "+
			"Read from the caller's transcript, so a signal rather than proof. On doubao a "+
			"tool call is a turn of its own, so every hangup there counts."))
	botLeadGuard, _ = meter.Int64Counter("aicc_bot_lead_guard_total",
		metric.WithDescription("Tool calls that would record a customer's interest (a move "+
			"into a phase that declares a HIGH or MEDIUM lead, or record_lead with one), as the "+
			"lead guard judged them before they ran, by reason and provider. Refused: "+
			"OPENING_UNHEARD (the caller's words began before they had heard the opening to "+
			"its final clause), DECLINED (the final transcript was only refusal phrases), "+
			"NO_FINAL (none within the wait), BLANK_FINAL, NO_CALLER_TURN (the caller had "+
			"said nothing), MACHINE_WORDING (the call is marked as answered by a machine, "+
			"#409; over an ending under way it runs and counts the same), ASSISTANT_SHAPE "+
			"(the in-call rule recognised a call assistant playing the customer, #743; refused "+
			"over an ending under way too), ECHO (the words began over the bot's audio and were "+
			"judged to be its own echo, #1259; refused over an ending under way too). Ran: WORDS (any "+
			"other words), UNCONFIRMED (words not known, let through: a later response on the "+
			"same caller turn, or an ending under way). Read from the caller's transcript, so a "+
			"signal rather than proof."))
	botSlotValues, _ = meter.Int64Counter("aicc_bot_slot_values_total",
		metric.WithDescription("Slot tool calls whose value holds a number, an amount or a "+
			"date, as the value guard compared them with the caller's transcript before they "+
			"ran, by verdict and provider. AGREED (the caller said it, or confirmed it when the "+
			"bot said it back), ASKED_AGAIN (it contradicted them and was refused, once per slot "+
			"and call, so that the model confirms it), FLAGGED (it contradicted them and was "+
			"recorded: asked about once already, or an ending under way; its TOOL_RESULT line "+
			"says so), UNVERIFIED (the transcript was missing or settled nothing; recorded). "+
			"Read from the caller's transcript, so a signal rather than proof."))
	botMachineAnswered, _ = meter.Int64Counter("aicc_bot_machine_answered_calls_total",
		metric.WithDescription("AI calls the platform placed to a customer that were marked as "+
			"answered by a machine, once per call, by category and provider: a final caller "+
			"transcript carried wording from a built-in list of what a VOICEMAIL prompt, a "+
			"CALL_ASSISTANT or a CARRIER_ANNOUNCEMENT says and a person answering their own "+
			"phone does not, or the in-call rule recognised a CUSTOMER_PLAYING_ASSISTANT, a "+
			"call assistant that plays the customer and says no such wording, by its "+
			"repetition or the shape of its turns (aicc_bot_assistant_shape_calls_total). "+
			"The category is that of whatever marked the call first. A marked call records "+
			"no HIGH or MEDIUM lead (aicc_bot_lead_guard_total, MACHINE_WORDING or "+
			"ASSISTANT_SHAPE). Read from "+
			"the caller's transcript, so a signal rather than proof: a call with no caller "+
			"transcript, or with wording outside the list that the in-call rule does not "+
			"recognise, is never marked."))
	botClaimCues, _ = meter.Int64Counter("aicc_bot_claim_cues_total",
		metric.WithDescription("Cues the platform sent after a bot turn claimed a lookup, "+
			"transfer or message no tool call backed, by claim, provider, trigger "+
			"(PLAYBACK_DONE: asked once the caller had heard the promise; NO_INPUT: asked "+
			"in place of the dead-air prompt) and outcome (BACKED: the turn that answered "+
			"the cue made a tool call; NOT_BACKED: it did not). The rate of BACKED is how "+
			"often the second ask fixes the first."))
	botTurnCuts, _ = meter.Int64Counter("aicc_bot_turn_cuts_total",
		metric.WithDescription("Cuts of a bot line made by an engine that detects the "+
			"caller's turns by itself and cuts on them (qwen, grok, gateway, doubao), "+
			"once each: the session's barge-in over audible playback, or the provider's "+
			"own cancellation for speech while audio was queued (for the opening, also "+
			"before any was). Nothing is counted on openai, whose client holds the "+
			"caller's speech until the words are known, nor for a keypress, the "+
			"application's own pre-emption (a line said, a muted turn, an abandoned "+
			"response), or speech the session ignored inside its barge-in guard or that "+
			"had nothing audible to cut. "+
			"words is what the final transcript of the utterance that cut made of it: "+
			"WORDS (any words, an acknowledgement or a greeting included), BLANK (none), "+
			"MISSING (no final judged it: another cut replaced it or the call ended "+
			"first, or on the opening a tool call's wait for the verdict settled it as "+
			"words unknown, #610; a later final changes nothing). line is where it fell, "+
			"fixed when the cut was made: OPENING (the opening or its replay, or any line "+
			"while the opening is owed after a cut), CLOSING (a turn after the one the "+
			"armed ending was armed in) or LATER. The words follow the verdict's matching "+
			"of finals to cuts: with no item id on the wire the next final judges the "+
			"open cut, and a cut the provider reports before the speech that made it, "+
			"while the previous utterance's final is still due, is judged by that final. "+
			"Many BLANK and MISSING cuts point at sound on the callee's side taken for "+
			"speech, or at a transcriber that wrote nothing (#626)."))
	botInterruptions, _ = meter.Int64Counter("aicc_bot_interruptions_total",
		metric.WithDescription("Times a caller took the floor back from the bot, by what "+
			"took it: SPEECH or DTMF. Speech inside the barge-in guard is not counted — "+
			"it is line echo and was ignored — which makes this the only measurement of "+
			"whether that guard is set right."))
	echoDelay, _ = meter.Int64Histogram("aicc_bot_echo_delay_ms",
		metric.WithDescription("Per AI call in which an echo of the bot's own voice was "+
			"found on the uplink: the estimated delay between what the leg sent and what "+
			"came back, in milliseconds. Measurement only; no audio is altered."),
		metric.WithUnit("ms"),
		metric.WithExplicitBucketBoundaries(20, 40, 80, 120, 160, 240, 320, 480, 640, 800, 1000))
	echoReturnLoss, _ = meter.Float64Histogram("aicc_bot_echo_return_loss_db",
		metric.WithDescription("Per AI call in which an echo of the bot's own voice was "+
			"found on the uplink: how much quieter the returning copy is than what was "+
			"sent, in dB. Small values are the calls the barge-in guard cannot protect."),
		metric.WithExplicitBucketBoundaries(0, 3, 6, 9, 12, 15, 20, 25, 30, 40))
	echoCalls, _ = meter.Int64Counter("aicc_bot_echo_calls_total",
		metric.WithDescription("AI calls by what the echo measurement concluded: FOUND "+
			"(three agreeing estimates), NOT_FOUND (estimates ran and none agreed on an "+
			"echo), UNMEASURED (the bot spoke too little for an estimate, the leg offered "+
			"no reference, or the measurement failed)."))
	echoInterruptions, _ = meter.Int64Counter("aicc_bot_speech_interruptions_total",
		metric.WithDescription("Speech interruptions of the bot by the echo measurement's "+
			"verdict on the last 600 ms of uplink, from its waveform correlation with "+
			"what the bot sent: ECHO (the bot's own voice coming back), NOT_ECHO (there "+
			"was bot speech it could have been the echo of, and it is not), UNKNOWN "+
			"(nothing to judge from, or a correlation too weak to tell with no echo "+
			"delay known on the call). Both the session's own barge-ins and the cuts "+
			"an engine with turn detection of its own reports are counted, on calls "+
			"whose leg is measured; aicc_bot_interruptions_total{reason=SPEECH} counts "+
			"only the former, on every call."))
	echoSuppressCalls, _ = meter.Int64Counter("aicc_bot_echo_suppression_calls_total",
		metric.WithDescription("AI calls by what the echo suppressor did "+
			"(AICC_BOT_ECHO_SUPPRESS): OFF (not switched on), IDLE (on, and no uplink "+
			"frame was suppressed), ENGAGED (on, and at least one was), FAILED (on, "+
			"and it turned itself off during the call after an internal error; the "+
			"uplink passed unchanged from then). Counted on calls whose leg is measured."))
	echoSuppressFrames, _ = meter.Int64Counter("aicc_bot_echo_suppressed_frames_total",
		metric.WithDescription("Uplink frames the echo suppressor sent to the provider as "+
			"silence (or faded out) because bot audio was within echo reach and nothing "+
			"in them was louder than the echo the call had been learned to return."))
	echoGateOpenings, _ = meter.Int64Counter("aicc_bot_echo_gate_openings_total",
		metric.WithDescription("Times the echo suppressor's gate opened for the caller "+
			"while bot audio was within echo reach: the caller talking over the bot, "+
			"or an echo louder than the one learned."))
	botFirstMedia, _ = meter.Int64Histogram("aicc_bot_first_media_ms",
		metric.WithDescription("Per bot call: the answer to the first inbound RTP packet, "+
			"in milliseconds. A carrier may open its media path seconds after the "+
			"answer; this is how long, from the real answer."),
		metric.WithUnit("ms"),
		metric.WithExplicitBucketBoundaries(20, 50, 100, 250, 500, 1000, 2000, 4000, 6000, 9000, 15000, 30000))
	botCallerFirstWait, _ = meter.Int64Histogram("aicc_bot_caller_first_wait_ms",
		metric.WithDescription("Per outbound bot call that listens before it opens "+
			"(global.isCallerFirst): how long the opening waited for the callee, in "+
			"milliseconds, by outcome: GREETING (the callee's greeting ended), TIMEOUT "+
			"(nothing was said), HARD_CAP (the callee was still speaking at the cap) "+
			"or LEG_STOPPED (the call ended or the session was cancelled first)."),
		metric.WithUnit("ms"),
		metric.WithExplicitBucketBoundaries(100, 250, 500, 1000, 1500, 2000, 2500, 3000, 4000, 6000))
	botFirstAudio, _ = meter.Int64Histogram("aicc_bot_first_audio_ms",
		metric.WithDescription("Per bot call: the answer to the first speech frame queued "+
			"for the caller, in milliseconds, by provider. before_media=true says it was "+
			"queued before any inbound packet had arrived; this alone does not mean "+
			"the caller did not hear it."),
		metric.WithUnit("ms"),
		metric.WithExplicitBucketBoundaries(250, 500, 750, 1000, 1500, 2000, 3000, 5000, 9000, 15000, 30000))
	botSlots, _ = meter.Int64UpDownCounter("aicc_bot_slots",
		metric.WithDescription("Bot capacity in use, by state: IN_USE is an accepted SIP "+
			"dialog, RESERVED is an answered outbound leg holding a slot for the INVITE "+
			"that has not arrived yet. Both count against AICC_BOT_MAX_CALLS."))
	botOverflow, _ = meter.Int64Counter("aicc_bot_overflow_total",
		metric.WithDescription("Answered outbound calls hung up because no bot slot freed "+
			"within the overflow hold (AICC_OVERFLOW_HOLD). Each is a customer who "+
			"answered and met no bot."))
	botOverflowHold, _ = meter.Int64Histogram("aicc_bot_overflow_hold_ms",
		metric.WithDescription("How long an answered outbound leg was parked waiting for a "+
			"bot slot, in milliseconds, by outcome: RESERVED (a slot freed in time), "+
			"OVERFLOW (none did) or ABANDONED (the customer hung up first). Calls that "+
			"found a slot at once are not recorded."),
		metric.WithUnit("ms"),
		metric.WithExplicitBucketBoundaries(50, 100, 250, 500, 750, 1000, 1500, 2500))
	webhookDeliveries, _ = meter.Int64Counter("aicc_webhook_deliveries_total",
		metric.WithDescription("CDR deliveries that settled, by outcome. FAILED means the "+
			"retry schedule ran out and that call was never told to that subscriber."))
	recordingIngestFailures, _ = meter.Int64Counter("aicc_recording_ingest_failures_total",
		metric.WithDescription("Attempts to book a call's recording that failed, by reason: "+
			"MISSING (a recording was expected and the file is not there), PERMISSION, "+
			"TIMEOUT, STORE (the object store or the disk refused) or LEDGER (the audio is "+
			"stored and the database would not take the row). A file that keeps failing "+
			"counts once per retry; calls that were never recorded are not counted."))
	recordingSpoolUnbooked, _ = meter.Int64Gauge("aicc_recording_spool_unbooked",
		metric.WithDescription("Recordings older than the retry threshold that the "+
			"periodic pass could not book and left in place, as of its last run. Zero "+
			"is healthy; a number that stays up is a file that needs a person."))
	campaignUnmappedCause, _ = meter.Int64Counter("aicc_campaign_unmapped_cause_total",
		metric.WithDescription("Campaign attempts that ended with a hangup cause the "+
			"outcome table has no row for. Each was treated as TRANSIENT (retried within "+
			"maxSystemRetries); a rising count means the table needs a row."))
	campaignLineRejected, _ = meter.Int64Counter("aicc_campaign_line_rejected_total",
		metric.WithDescription("Campaign attempts the line refused before they reached a "+
			"phone (outcome LINE_REJECTED), by the final SIP status (sip_status: 402 for a "+
			"line out of credit, 403, 608, or any other but the callee's 603 Decline). "+
			"OTHER is a refusal with no status: the line did not accept the trunk's "+
			"credentials (hangup cause LINE_AUTH_FAILED). A burst of one value is the line "+
			"refusing every call, not callees declining."))
	campaignAttempts, _ = meter.Int64Counter("aicc_campaign_attempts_total",
		metric.WithDescription("Campaign attempts that finished, by outcome. A revision of "+
			"an attempt that was already finished is not counted again."))
	campaignLeadVerdicts, _ = meter.Int64Counter("aicc_campaign_lead_verdicts_total",
		metric.WithDescription("Campaign leads the text model judged after the call ended, by "+
			"verdict (CampaignLeadVerdict): CONFIRMED, UNDECIDED, REFUSED, MACHINE, "+
			"NO_EVIDENCE (also decided without a request when the callee said nothing), and "+
			"NOT_JUDGED (no usable verdict in time; the declared lead stands). Counted once "+
			"per call, when the verdict is written; a verdict that came too late and was "+
			"discarded is not counted, the NOT_JUDGED that replaces it is."))
	campaignLeadNotJudged, _ = meter.Int64Counter("aicc_campaign_lead_not_judged_total",
		metric.WithDescription("Campaign leads that ended NOT_JUDGED, by cause "+
			"(CampaignLeadVerdictCause): RATE_LIMITED (the text model kept answering that its "+
			"rate limit was reached), TIMED_OUT (a request ran out of time), MODEL_ERROR (any "+
			"other failure or an unusable answer), DEADLINE_PASSED (the judgement's deadline "+
			"passed before a request could be made or answered). Counted once per call, "+
			"wherever the NOT_JUDGED is written, the sweep's settling included."))
	dialerInFlight, _ = meter.Int64UpDownCounter("aicc_dialer_in_flight",
		metric.WithDescription("Campaign calls in flight, by kind: RINGING until the "+
			"customer answers, TALKING from the answer to the end of the call."))
	dialerBlocked, _ = meter.Int64Counter("aicc_dialer_admission_blocked_total",
		metric.WithDescription("Times the dialer had a contact to dial and did not, by "+
			"reason: CAMPAIGN_CONCURRENCY, OUTBOUND_RINGING, BOT_CAPACITY (the expected "+
			"answers would not fit in the bot's free capacity), DID_LINES (the campaign's "+
			"DID is at its outbound line limit), PROVIDER_SESSION_RATE or "+
			"PROVIDER_TOKEN_RATE (the provider session starts or tokens counted over "+
			"their periods, plus what the expected answers would add, would pass the "+
			"provider's quota), PROVIDER_QUOTA_BACKOFF_REQUESTS or "+
			"PROVIDER_QUOTA_BACKOFF_TOKENS (the provider refused a session for that "+
			"limit less than its period ago) or PROVIDER_QUOTA_BACKOFF (it refused one "+
			"without naming the limit, less than the longer period in force ago, 60 s "+
			"when none is)."))
	didOutboundInUse, _ = meter.Int64UpDownCounter("aicc_did_outbound_in_use",
		metric.WithDescription("Outbound lines held on a DID: calls the platform placed "+
			"or is placing from it, plus hand-dialled legs it observed. Compare with "+
			"the DID's maxOutboundChannels."))
	campaignAnswerUCB, _ = meter.Float64Gauge("aicc_campaign_answer_rate_ucb",
		metric.WithDescription("The answer rate the dialer plans with for a campaign: the "+
			"upper confidence bound over its recent rung attempts, 1 while samples are "+
			"few or overflow control has fallen back."))
	campaignOverflow, _ = meter.Int64Counter("aicc_campaign_overflow_total",
		metric.WithDescription("Campaign calls the customer answered and no bot slot "+
			"could take (outcome OVERFLOW), by campaign."))
	outboundFirstAudio, _ = meter.Float64Histogram("aicc_outbound_first_audio_seconds",
		metric.WithDescription("Time to the first word of an AI outbound call, by stage "+
			"(design 10 section 13.1): ANSWER_TO_INVITE is the customer leg answering to the "+
			"bridge INVITE reaching the SIP server, INVITE_TO_SESSION_READY the INVITE to the "+
			"provider session being ready, SESSION_READY_TO_FIRST_AUDIO that to the first "+
			"bot audio frame queued. Each stage is recorded once per call."),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(0.05, 0.1, 0.2, 0.3, 0.5, 0.75, 1, 1.5, 2, 3, 5, 10))
	switchRTPExhausted, _ = meter.Int64Counter("aicc_switch_rtp_ports_exhausted_total",
		metric.WithDescription("Legs the switch could not give an RTP port because its range "+
			"is used up, by media (audio, video, text). The switch raises no event for it; "+
			"the leg just fails to set up, so this is the only place it shows."))
	callMaxDurationKills, _ = meter.Int64Counter("aicc_call_max_duration_kills_total",
		metric.WithDescription("Legs the switch ended because the call reached the deployment's "+
			"maximum duration (hangupCause MAX_CALL_DURATION), by side: BOT, the bot cap "+
			"(AICC_BOT_MAX_CALL_DURATION) plus its grace, which means the application's own "+
			"ending at the flow's time limit did not run; AGENT, the agent cap "+
			"(AICC_AGENT_MAX_CALL_DURATION). Counted when the leg's hangup reaches the "+
			"application, so a kill while it is down is not counted."))
	transcribeFramesSent, _ = meter.Int64Counter("aicc_transcribe_frames_sent_total",
		metric.WithDescription("Audio frames handed to a recognition session, by speaker."))
	transcribeFramesDropped, _ = meter.Int64Counter("aicc_transcribe_frames_dropped_total",
		metric.WithDescription("Audio frames discarded because a recognition session could "+
			"not keep up. Dropped audio is otherwise invisible: a missing transcript line "+
			"looks the same whether the engine failed to hear it or we never sent it."))
}

// CallStarted and CallEnded move the live-call gauge. They must be paired:
// the gauge is the first thing anyone looks at, and a leak in it reads as a
// leak in the process.
func CallStarted(kind string) { addCall(kind, 1) }
func CallEnded(kind string)   { addCall(kind, -1) }

func addCall(kind string, delta int64) {
	if callsActive == nil {
		return
	}
	callsActive.Add(context.Background(), delta,
		metric.WithAttributes(attribute.String("kind", kind)))
}

// RecordRTPHealth publishes one AI leg's media counters when it ends.
//
// They are reported per call rather than per frame on purpose: these are
// atomics the RTP session already maintains, and reading them once at teardown
// costs nothing on a path that runs fifty times a second per call.
func RecordRTPHealth(sent, lateTicks, lost, dropped, filled int64) {
	ctx := context.Background()
	for instrument, value := range map[metric.Int64Counter]int64{
		rtpFramesSent: sent,
		rtpLateTicks:  lateTicks,
		jitterLost:    lost,
		jitterDropped: dropped,
		jitterFilled:  filled,
	} {
		if instrument != nil && value > 0 {
			instrument.Add(ctx, value)
		}
	}
}

// RecordUplinkClock publishes one AI leg's uplink clock counters when it ends.
func RecordUplinkClock(received, sent, filled, droppedBacklog, droppedRx int64) {
	ctx := context.Background()
	for instrument, value := range map[metric.Int64Counter]int64{
		uplinkReceived:    received,
		uplinkSent:        sent,
		uplinkFilled:      filled,
		uplinkDropBacklog: droppedBacklog,
		uplinkDropRx:      droppedRx,
	} {
		if instrument != nil && value > 0 {
			instrument.Add(ctx, value)
		}
	}
}

// RecordTurnLatency publishes one turn's whole wait: the provider reporting the
// caller stopped to the first reply frame reaching the RTP queue. A turn the
// engine never answered before the application stepped in is not recorded here;
// see RecordTurnUnanswered.
func RecordTurnLatency(provider string, ms int64) {
	if turnLatency == nil {
		return
	}
	turnLatency.Record(context.Background(), ms,
		metric.WithAttributes(attribute.String("provider", provider)))
}

// RecordTurnUnanswered counts one caller turn the engine never answered before
// the application stepped in. It is the other half of RecordTurnLatency: a
// dropped turn shows here and nowhere in the latency histograms.
func RecordTurnUnanswered(provider string) {
	if turnUnanswered == nil {
		return
	}
	turnUnanswered.Add(context.Background(), 1,
		metric.WithAttributes(attribute.String("provider", provider)))
}

// RecordProviderFirstAudio publishes the provider's share of one turn's wait.
func RecordProviderFirstAudio(provider string, ms int64) {
	if providerFirstAud == nil || ms <= 0 {
		return
	}
	providerFirstAud.Record(context.Background(), ms,
		metric.WithAttributes(attribute.String("provider", provider)))
}

// RecordBotFirstMedia publishes how long after the answer the first inbound
// packet of a bot call arrived.
func RecordBotFirstMedia(ms int64) {
	if botFirstMedia == nil {
		return
	}
	botFirstMedia.Record(context.Background(), ms)
}

// RecordBotCallerFirstWait publishes how long an outbound call's opening
// waited for the callee (global.isCallerFirst), and how the wait ended.
func RecordBotCallerFirstWait(outcome string, ms int64) {
	if botCallerFirstWait == nil {
		return
	}
	botCallerFirstWait.Record(context.Background(), ms,
		metric.WithAttributes(attribute.String("outcome", outcome)))
}

// RecordBotFirstAudio publishes how long after the answer the bot's first
// speech frame was queued, and whether that was before any inbound packet had
// arrived.
func RecordBotFirstAudio(provider string, ms int64, isBeforeMedia bool) {
	if botFirstAudio == nil {
		return
	}
	botFirstAudio.Record(context.Background(), ms, metric.WithAttributes(
		attribute.String("provider", provider),
		attribute.Bool("before_media", isBeforeMedia)))
}

// Turn-cut metric labels (RecordBotTurnCut, #626).
const (
	// TurnCutWords* say what the cut's final transcript made of it.
	TurnCutWords        = "WORDS"
	TurnCutWordsBlank   = "BLANK"
	TurnCutWordsMissing = "MISSING"
	// TurnCutLine* say where the cut fell.
	TurnCutLineOpening = "OPENING"
	TurnCutLineLater   = "LATER"
	TurnCutLineClosing = "CLOSING"
)

// RecordBotTurnCut counts a cut an engine made by itself, once per cut, as the
// step-0 measure of background sound taken for the callee (#626).
func RecordBotTurnCut(provider, words, line string) {
	if botTurnCuts == nil {
		return
	}
	botTurnCuts.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("provider", provider),
		attribute.String("words", words),
		attribute.String("line", line)))
}

// RecordBotInterruption counts a caller taking the floor back from the bot.
//
// A rate rather than an occurrence, which is why it is here and not on the
// event stream: what an operator asks is whether interruptions are climbing —
// a bot that has grown too talkative, a turn detector that has grown too
// eager — and no single interruption answers that. It is also evidence for
// whether the barge-in guard is set right: speech inside the guard is line echo
// and is ignored before this is reached, so a guard set too wide shows up here
// as interruptions that stopped being counted, and one set too narrow as a bot
// interrupting itself.
func RecordBotInterruption(reason string) {
	if botInterruptions == nil {
		return
	}
	botInterruptions.Add(context.Background(), 1,
		metric.WithAttributes(attribute.String("reason", reason)))
}

// Echo measurement results (RecordEchoCall).
const (
	EchoResultFound      = "FOUND"
	EchoResultNotFound   = "NOT_FOUND"
	EchoResultUnmeasured = "UNMEASURED"
)

// RecordEchoCall publishes one AI call's echo measurement when the call ends:
// the result, and for a found echo its delay and return loss.
func RecordEchoCall(result string, delayMs int64, returnLossDb float64) {
	ctx := context.Background()
	if echoCalls != nil {
		echoCalls.Add(ctx, 1, metric.WithAttributes(attribute.String("result", result)))
	}
	if result != EchoResultFound {
		return
	}
	if echoDelay != nil {
		echoDelay.Record(ctx, delayMs)
	}
	if echoReturnLoss != nil {
		echoReturnLoss.Record(ctx, returnLossDb)
	}
}

// Echo verdicts on a speech interruption (RecordSpeechInterruption).
const (
	EchoVerdictEcho    = "ECHO"
	EchoVerdictNotEcho = "NOT_ECHO"
	EchoVerdictUnknown = "UNKNOWN"
)

// RecordSpeechInterruption counts one speech interruption of the bot with the
// echo measurement's verdict on it (EchoVerdict*; anything else is counted as
// UNKNOWN, so the label stays bounded). It sits beside RecordBotInterruption
// and does not replace it.
func RecordSpeechInterruption(verdict string) {
	if echoInterruptions == nil {
		return
	}
	switch verdict {
	case EchoVerdictEcho, EchoVerdictNotEcho:
	default:
		verdict = EchoVerdictUnknown
	}
	echoInterruptions.Add(context.Background(), 1,
		metric.WithAttributes(attribute.String("verdict", verdict)))
}

// Echo suppression states of a call (RecordEchoSuppression).
const (
	EchoSuppressionOff     = "OFF"
	EchoSuppressionIdle    = "IDLE"
	EchoSuppressionEngaged = "ENGAGED"
	EchoSuppressionFailed  = "FAILED"
)

// RecordEchoSuppression publishes one AI call's echo suppression when it ends:
// its state (EchoSuppression*; anything else is counted as OFF, so the label
// stays bounded), the frames it suppressed and the times its gate opened.
func RecordEchoSuppression(state string, framesSuppressed, gateOpenings int64) {
	ctx := context.Background()
	switch state {
	case EchoSuppressionIdle, EchoSuppressionEngaged, EchoSuppressionFailed:
	default:
		state = EchoSuppressionOff
	}
	if echoSuppressCalls != nil {
		echoSuppressCalls.Add(ctx, 1, metric.WithAttributes(attribute.String("state", state)))
	}
	if echoSuppressFrames != nil && framesSuppressed > 0 {
		echoSuppressFrames.Add(ctx, framesSuppressed)
	}
	if echoGateOpenings != nil && gateOpenings > 0 {
		echoGateOpenings.Add(ctx, gateOpenings)
	}
}

// SessionLimitOutcome labels how a call that reached its time limit ended.
const (
	SessionLimitOutcomeTransfer = "TRANSFER"
	SessionLimitOutcomeHangup   = "HANGUP"
)

// RecordSessionLimit counts one AI call the platform ended because it reached
// the flow's time limit, by outcome (SessionLimitOutcome*).
//
// It is the platform's own cap: a rise here says callers are being kept on the
// line longer than the flow allows, a loop or a conversation the flow never
// closes, and the flow is what answers it.
func RecordSessionLimit(outcome string) {
	if botSessionLimits == nil {
		return
	}
	botSessionLimits.Add(context.Background(), 1,
		metric.WithAttributes(attribute.String("outcome", outcome)))
}

// RecordSilenceLimit counts one AI call the platform hung up because neither
// side had been audible for the deployment's silence limit (#798), by provider.
// It is the bound under the flow's own clocks: a rise says turns are being owed
// and never played, which the provider's own metrics explain.
func RecordSilenceLimit(provider string) {
	if botSilenceLimits == nil {
		return
	}
	botSilenceLimits.Add(context.Background(), 1,
		metric.WithAttributes(attribute.String("provider", provider)))
}

// RecordUnbackedClaim counts one bot turn that claimed an action — a
// transfer, a lookup, a saved message, a goodbye — with no tool call behind
// it (#44).
//
// The flow cannot see such a turn: it moves on tool results and silence, and
// a claim is neither. What an operator asks is how often it happens and on
// which engine, and the answer decides whether the prompt is enough or the
// platform must step in; one occurrence answers neither.
func RecordUnbackedClaim(claim, provider string) {
	if botUnbacked == nil {
		return
	}
	botUnbacked.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("claim", claim), attribute.String("provider", provider)))
}

// What the caller's last turn was before a wordless hangup
// (RecordWordlessHangup).
const (
	// CallerTurnQuestion: the caller's last words ended in a question.
	CallerTurnQuestion = "QUESTION"
	// CallerTurnOther: they did not.
	CallerTurnOther = "OTHER"
	// CallerTurnUnknown: the call ended before they were transcribed.
	CallerTurnUnknown = "UNKNOWN"
)

// RecordWordlessHangup counts one hangup that ran from a response that had said
// nothing when the call arrived (#553): the answer guard of #484 judges the
// bot's words and had none, so nothing but the tool's description and the
// flow's rules stood between a caller's question and the end of the call.
// reason is the hangup's own (flow.HangupReasons), callerTurn what the caller
// last said (CallerTurn*). It changes nothing about the call: what an operator
// asks is how often it follows a question, on which engine and with which
// reason, and the answer decides whether the platform must step in.
func RecordWordlessHangup(reason, callerTurn, provider string) {
	if botWordlessHangups == nil {
		return
	}
	botWordlessHangups.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("reason", reason), attribute.String("caller_turn", callerTurn),
		attribute.String("provider", provider)))
}

// What the lead guard concluded about a call that would record a customer's
// interest (RecordLeadGuard, #612).
const (
	// LeadGuardWords: the caller's words were no refusal; the call ran.
	LeadGuardWords = "WORDS"
	// LeadGuardOpeningUnheard: the words began before the caller had heard the
	// opening to its final clause; refused.
	LeadGuardOpeningUnheard = "OPENING_UNHEARD"
	// LeadGuardDeclined: the final transcript was only refusal phrases;
	// refused.
	LeadGuardDeclined = "DECLINED"
	// LeadGuardNoFinal: no final transcript within the wait; refused.
	LeadGuardNoFinal = "NO_FINAL"
	// LeadGuardBlankFinal: the final transcript was blank; refused.
	LeadGuardBlankFinal = "BLANK_FINAL"
	// LeadGuardNoCallerTurn: the caller had said nothing the call could answer;
	// refused.
	LeadGuardNoCallerTurn = "NO_CALLER_TURN"
	// LeadGuardUnconfirmed: words not known, and the call ran: refused once
	// already for the same caller turn, or the call's ending is under way.
	LeadGuardUnconfirmed = "UNCONFIRMED"
	// LeadGuardMachineWording: the call is marked as answered by a machine
	// (#409); refused, unless the call's ending is under way.
	LeadGuardMachineWording = "MACHINE_WORDING"
	// LeadGuardAssistantShape: the in-call rule recognised a call assistant
	// playing the customer (#743); refused, over an ending under way too.
	LeadGuardAssistantShape = "ASSISTANT_SHAPE"
	// LeadGuardEcho: the caller turn began with speech over the bot's audio
	// judged to be its own echo (#1259); refused, over an ending under way too.
	LeadGuardEcho = "ECHO"
)

// The kinds of machine that mark a call as answered by one
// (RecordMachineAnswered): the first three by their wording (#409), the last
// by what it does rather than what it says (#743).
const (
	MachineVoicemail           = "VOICEMAIL"
	MachineCallAssistant       = "CALL_ASSISTANT"
	MachineCarrierAnnouncement = "CARRIER_ANNOUNCEMENT"
	// MachineCustomerPlayingAssistant: a call assistant that plays the
	// customer and says no machine wording, recognised by the in-call rule
	// (RecordAssistantShapeCall) from its repetition or the shape of its turns.
	MachineCustomerPlayingAssistant = "CUSTOMER_PLAYING_ASSISTANT"
)

// RecordMachineAnswered counts one call marked as answered by a machine
// (#409), by the kind of machine (Machine*) that marked it. A call counts
// once, when it is first marked.
func RecordMachineAnswered(category, provider string) {
	if botMachineAnswered == nil {
		return
	}
	botMachineAnswered.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("category", category), attribute.String("provider", provider)))
}

// What the value guard concluded about a slot value (RecordSlotValue, #198).
const (
	// SlotValueAgreed: the caller said the value or confirmed it; it ran.
	SlotValueAgreed = "AGREED"
	// SlotValueAskedAgain: it contradicted the caller's words; refused.
	SlotValueAskedAgain = "ASKED_AGAIN"
	// SlotValueFlagged: it contradicted them, and it ran.
	SlotValueFlagged = "FLAGGED"
	// SlotValueUnverified: the transcript settled nothing; it ran.
	SlotValueUnverified = "UNVERIFIED"
)

// RecordSlotValue counts one slot value the value guard judged (SlotValue*).
func RecordSlotValue(verdict, provider string) {
	if botSlotValues == nil {
		return
	}
	botSlotValues.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("verdict", verdict), attribute.String("provider", provider)))
}

// RecordLeadGuard counts one call the lead guard judged (#612), by what it
// concluded (LeadGuard*). Every judged call counts once, refused or not, so the
// share refused per reason can be read per engine.
func RecordLeadGuard(reason, provider string) {
	if botLeadGuard == nil {
		return
	}
	botLeadGuard.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("reason", reason), attribute.String("provider", provider)))
}

// A call assistant that plays the customer (#743): it answers as if it were
// the customer and says none of the wording of #409, so it is recognised in
// the call by its repetition or the shape of its turns, and the call is ended.
// A counter of its own rather than a label on the machine mark's: the mark
// counts a call once, by whatever marked it first, while this one says which
// rule decided and whether the call was ended.
var botAssistantShape metric.Int64Counter

func init() {
	botAssistantShape, _ = otel.Meter("aicc").Int64Counter("aicc_bot_assistant_shape_calls_total",
		metric.WithDescription("AI calls on which the in-call rule recognised a call assistant "+
			"playing the customer, once per call, by the rule that decided and what became of "+
			"the call, and provider. rule: REPETITION (the callee said the same sentence word "+
			"for word in two turns with a bot turn between) or SHAPE (the callee's turns had "+
			"an assistant's shape: long, many of them questions, almost no short replies); "+
			"whichever fired first. outcome: ENDED (the call was ended through "+
			"global.closingTarget), NO_CLOSING_TARGET (the flow has none; the call was marked "+
			"and ran on) or ENDING_UNDERWAY (an ending was already armed or under way and was "+
			"left to run, or the call ended while its ending waited for the bot to finish its "+
			"turn). Only Chinese calls the platform placed to a customer are judged; a "+
			"call marked by wording alone (aicc_bot_machine_answered_calls_total) is never "+
			"ended. Read from the caller's transcript, so a signal rather than proof."))
}

// The rule that recognised a call assistant playing the customer
// (RecordAssistantShapeCall, #743).
const (
	// AssistantShapeRuleRepetition: the callee repeated a sentence word for
	// word in two turns the bot spoke between.
	AssistantShapeRuleRepetition = "REPETITION"
	// AssistantShapeRuleShape: the callee's turns had an assistant's shape.
	AssistantShapeRuleShape = "SHAPE"
)

// What became of a call the rule recognised (RecordAssistantShapeCall, #743).
const (
	// AssistantShapeOutcomeEnded: the call was ended through the flow's
	// global.closingTarget.
	AssistantShapeOutcomeEnded = "ENDED"
	// AssistantShapeOutcomeNoClosingTarget: the flow has no
	// global.closingTarget; the call was marked and ran on.
	AssistantShapeOutcomeNoClosingTarget = "NO_CLOSING_TARGET"
	// AssistantShapeOutcomeEndingUnderway: an ending was already armed or
	// under way, and it was left to run; or the call ended by itself while
	// the rule's ending waited for the bot to finish its turn.
	AssistantShapeOutcomeEndingUnderway = "ENDING_UNDERWAY"
)

// RecordAssistantShapeCall counts one call on which the in-call rule
// recognised a call assistant playing the customer (#743), by the rule that
// decided (AssistantShapeRule*) and what became of the call
// (AssistantShapeOutcome*). A call counts once, when it is first recognised.
func RecordAssistantShapeCall(rule, outcome, provider string) {
	if botAssistantShape == nil {
		return
	}
	botAssistantShape.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("rule", rule), attribute.String("outcome", outcome),
		attribute.String("provider", provider)))
}

// Tool talk (#623): a bot turn whose words are a tool's name, "工具调用" or
// "tool call".
var botToolTalk metric.Int64Counter

func init() {
	botToolTalk, _ = otel.Meter("aicc").Int64Counter("aicc_bot_tool_talk_total",
		metric.WithDescription("Bot turns whose words were tool talk (a tool's name, \"工具调用\", "+
			"\"tool call\", \"调用\"), once per turn, by verdict and provider: DROPPED (the "+
			"turn's words were nothing else and none of its audio reached the caller: the "+
			"session held it and dropped it, on an engine whose transcript leads its audio), "+
			"MISSED (words that were nothing else, played: on any other engine, or when the "+
			"hold reached its cap first) and CONTAINED (tool talk among other words, played). "+
			"Read from the bot's own transcript, so a signal rather than proof; a turn whose "+
			"words may hold another turn's late transcript is not judged."))
}

// What the tool-talk gate concluded about a turn (RecordToolTalk, #623).
const (
	// ToolTalkDropped: only tool talk, and none of it was played.
	ToolTalkDropped = "DROPPED"
	// ToolTalkMissed: only tool talk, and it was played.
	ToolTalkMissed = "MISSED"
	// ToolTalkContained: tool talk among other words, played.
	ToolTalkContained = "CONTAINED"
)

// RecordToolTalk counts one bot turn the tool-talk gate judged (#623), by its
// verdict (ToolTalk*).
func RecordToolTalk(verdict, provider string) {
	if botToolTalk == nil {
		return
	}
	botToolTalk.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("verdict", verdict), attribute.String("provider", provider)))
}

// The phase preamble (#739): a bot turn whose words begin with the label the
// platform puts ahead of a phase's instruction ("当前环节：", "Current phase:")
// is the model reading its instructions out. A counter of its own beside tool
// talk's rather than a label on it: the two are judged differently (a prefix,
// not whole tokens), tool talk's CONTAINED has no counterpart here, and a new
// label would split the series tool talk's dashboards already read.
var botPhasePreamble metric.Int64Counter

func init() {
	botPhasePreamble, _ = otel.Meter("aicc").Int64Counter("aicc_bot_phase_preamble_total",
		metric.WithDescription("Bot turns whose words began with the phase preamble (\"当前环节：\", "+
			"\"Current phase:\", the label and its colon), the label the platform puts ahead of a "+
			"phase's instruction, once "+
			"per turn, by verdict and provider: DROPPED (the session held the turn's audio and "+
			"none of it reached the caller, on an engine whose transcript leads its audio) and "+
			"MISSED (played: on any other engine, or when the hold reached its cap first). Read "+
			"from the bot's own transcript; a turn whose words may hold another turn's late "+
			"transcript is not judged."))
}

// What the tool-talk gate concluded about a turn that began with the phase
// preamble (RecordPhasePreamble, #739).
const (
	// PhasePreambleDropped: none of the turn's audio was played.
	PhasePreambleDropped = "DROPPED"
	// PhasePreambleMissed: the turn was played.
	PhasePreambleMissed = "MISSED"
)

// RecordPhasePreamble counts one bot turn whose words began with the phase
// preamble (#739), by its verdict (PhasePreamble*).
func RecordPhasePreamble(verdict, provider string) {
	if botPhasePreamble == nil {
		return
	}
	botPhasePreamble.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("verdict", verdict), attribute.String("provider", provider)))
}

// The direction leak (#797): a bot turn whose words contain the wording of a
// direction the client gave the model to have it say a line as written (the
// say-exactly family, provider.DirectionMarkers), anywhere in the turn: the
// model read its instruction out. Judged by the same gate as tool talk.
var botDirectionLeak metric.Int64Counter

func init() {
	botDirectionLeak, _ = otel.Meter("aicc").Int64Counter("aicc_bot_direction_leak_total",
		metric.WithDescription("Bot turns whose words contained the wording of a direction the client "+
			"gave the model to say a line as written, once per turn, by outcome and provider: "+
			"DROPPED (none of the turn was played: the session dropped its audio and kept its "+
			"words out of the transcript, on an engine whose transcript leads its audio), "+
			"TRUNCATED (the words before the direction were played, and the audio and words from "+
			"the direction on were dropped) and MISSED (played: on any other engine). Read from the "+
			"bot's own transcript; a turn whose words may hold another turn's late transcript is "+
			"not judged."))
}

// What the gate concluded about a turn that contained a direction's wording
// (RecordDirectionLeak, #797).
const (
	// DirectionLeakDropped: none of the turn was played.
	DirectionLeakDropped = "DROPPED"
	// DirectionLeakTruncated: the turn's audio from the direction on was
	// dropped; what came before it was played.
	DirectionLeakTruncated = "TRUNCATED"
	// DirectionLeakMissed: the direction's words were played, on an engine that
	// only detects (or after the hold's cap).
	DirectionLeakMissed = "MISSED"
)

// RecordDirectionLeak counts one bot turn that contained a direction's wording
// (#797), by its outcome (DirectionLeak*).
func RecordDirectionLeak(outcome, provider string) {
	if botDirectionLeak == nil {
		return
	}
	botDirectionLeak.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("outcome", outcome), attribute.String("provider", provider)))
}

// A non-terminal phase's own line (#797): the platform asks for the phase's
// announce and checks what the turn that was asked to say it said.
var botPhaseLine metric.Int64Counter

func init() {
	botPhaseLine, _ = otel.Meter("aicc").Int64Counter("aicc_bot_phase_line_total",
		metric.WithDescription("Judgements of the line of a non-terminal phase, once per line turn "+
			"judged, by outcome and provider: SAID (its words were the line's, or it had no "+
			"transcript and played), SAID_AGAIN (the same, for the line asked for once more), "+
			"ASKED_AGAIN (it was not said and was asked for once more), NOT_SAID (the line asked "+
			"for once more was not said either; nothing more is done), CUT (the caller cut or "+
			"spoke over the turn, not judged) and SKIPPED (not "+
			"said, and not asked for again: the flow left the phase, an ending is armed or under "+
			"way, or the session is sealed)."))
}

// What was concluded about a non-terminal phase's line turn (RecordPhaseLine).
const (
	PhaseLineSaid       = "SAID"
	PhaseLineSaidAgain  = "SAID_AGAIN"
	PhaseLineAskedAgain = "ASKED_AGAIN"
	PhaseLineNotSaid    = "NOT_SAID"
	PhaseLineCut        = "CUT"
	PhaseLineSkipped    = "SKIPPED"
)

// RecordPhaseLine counts one judged turn of a non-terminal phase's line (#797),
// by its outcome (PhaseLine*).
func RecordPhaseLine(outcome, provider string) {
	if botPhaseLine == nil {
		return
	}
	botPhaseLine.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("outcome", outcome), attribute.String("provider", provider)))
}

// Mid-call phase announces (#758, step 0): how often a non-terminal phase's
// announce is started, heard to its end, and cut by caller speech on engines
// that cut by themselves, per flow slug and phase node.
var (
	botPhaseLineStarted metric.Int64Counter
	botPhaseLineHeard   metric.Int64Counter
	botPhaseLineCuts    metric.Int64Counter
)

func init() {
	meter := otel.Meter("aicc")
	botPhaseLineStarted, _ = meter.Int64Counter("aicc_bot_phase_line_started_total",
		metric.WithDescription("Mid-call announces of non-terminal phases asked for through "+
			"sayPhaseLine, by flow slug, phase node and provider. A re-ask of the same line "+
			"(#797) does not count as a second start; opening and closing lines are excluded. "+
			"Counted on every engine (openai included), so started minus heard and cuts shows "+
			"lines that did not finish as a heard announce without an audible speech cut (the "+
			"flow moved on before the line spoke, the call ended mid-line, the line was not "+
			"said, its turn called a tool or was re-asked by the provider, or a held floor "+
			"take on openai)."))
	botPhaseLineHeard, _ = meter.Int64Counter("aicc_bot_phase_line_heard_total",
		metric.WithDescription("Mid-call announces of non-terminal phases the caller heard to "+
			"their end (PLAYBACK_DONE with audio, not muted, not dropped, no tool call or "+
			"provider re-ask on that turn, and words judged as the line or absent), at most "+
			"once per start, by flow slug, phase node and provider. A line turn that also "+
			"called a tool or was re-asked by the provider (IsLineAskedAgain) is excluded "+
			"here and sits in started minus heard and cuts. Counted on every engine, openai "+
			"included (a held acknowledgement declined over the line lets it finish and count "+
			"here)."))
	botPhaseLineCuts, _ = meter.Int64Counter("aicc_bot_phase_line_cuts_total",
		metric.WithDescription("Real cuts of a non-terminal phase's mid-call announce on "+
			"engines that detect the caller's turns by themselves and cut on them, once per "+
			"cut, by flow slug, phase node, position, utterance and provider. "+
			"Nothing is counted on openai, whose client holds caller speech until the words are "+
			"known (the same boundary as aicc_bot_turn_cuts_total), nor for speech ignored inside "+
			"the barge-in guard, a keypress, or the application's own pre-emption. position is "+
			"IN_FINAL_CLAUSE when the line had finished generating and cutInFinalClause places "+
			"the cut in its final clause, else BEFORE_FINAL_CLAUSE (cuts while still generating "+
			"always count BEFORE_FINAL_CLAUSE). utterance is what the cut's final transcript "+
			"made of it: ACKNOWLEDGEMENT, GREETING, OTHER, BLANK, or MISSING (superseded by a "+
			"later cut or the call ended before a final judged it)."))
}

// Where a cut fell in a mid-call phase announce (RecordPhaseLineCut, #758).
const (
	PhaseLineCutBeforeFinalClause = "BEFORE_FINAL_CLAUSE"
	PhaseLineCutInFinalClause     = "IN_FINAL_CLAUSE"
)

// What the cutting utterance of a mid-call phase announce was
// (RecordPhaseLineCut, #758).
const (
	PhaseLineCutAck      = "ACKNOWLEDGEMENT"
	PhaseLineCutGreeting = "GREETING"
	PhaseLineCutOther    = "OTHER"
	PhaseLineCutBlank    = "BLANK"
	PhaseLineCutMissing  = "MISSING"
)

// RecordPhaseLineStarted counts one mid-call announce of a non-terminal phase
// started through sayPhaseLine (#758, step 0).
func RecordPhaseLineStarted(flow, node, provider string) {
	if botPhaseLineStarted == nil {
		return
	}
	botPhaseLineStarted.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("flow", flow),
		attribute.String("node", node),
		attribute.String("provider", provider)))
}

// RecordPhaseLineHeard counts one mid-call announce of a non-terminal phase
// heard by the caller to its end (#758, step 0).
func RecordPhaseLineHeard(flow, node, provider string) {
	if botPhaseLineHeard == nil {
		return
	}
	botPhaseLineHeard.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("flow", flow),
		attribute.String("node", node),
		attribute.String("provider", provider)))
}

// RecordPhaseLineCut counts one real cut of a non-terminal phase's mid-call
// announce on an engine that cuts by itself (#758, step 0), by played position
// (PhaseLineCut*FinalClause) and cutting utterance kind (PhaseLineCut*).
func RecordPhaseLineCut(flow, node, position, utterance, provider string) {
	if botPhaseLineCuts == nil {
		return
	}
	botPhaseLineCuts.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("flow", flow),
		attribute.String("node", node),
		attribute.String("position", position),
		attribute.String("utterance", utterance),
		attribute.String("provider", provider)))
}

// Outcome values of a claim cue (RecordClaimCue).
const (
	ClaimCueBacked    = "BACKED"
	ClaimCueNotBacked = "NOT_BACKED"
)

// RecordClaimCue counts one claim cue whose answering turn has finished (#438):
// the platform told the model its last reply promised a lookup, transfer or
// message that no tool call made true, and named the tool. trigger says what
// made it ask (PLAYBACK_DONE or NO_INPUT), outcome whether the turn that
// answered called a tool (ClaimCueBacked) or not (ClaimCueNotBacked).
func RecordClaimCue(claim, provider, trigger, outcome string) {
	if botClaimCues == nil {
		return
	}
	botClaimCues.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("claim", claim), attribute.String("provider", provider),
		attribute.String("trigger", trigger), attribute.String("outcome", outcome)))
}

// RecordProviderSessionStarted counts one conversation session being opened.
//
// It is a rate, not a population: aicc_calls_active already says how many are
// up. What this answers is the question that gauge cannot — how fast they are
// being created — because the vendor's limit is on creations per minute (60 per
// application id on doubao) and not on how many run at once. A deployment can
// sit well inside its concurrency and still be refused at the door.
func RecordProviderSessionStarted(provider string) {
	if providerSessions == nil {
		return
	}
	providerSessions.Add(context.Background(), 1,
		metric.WithAttributes(attribute.String("provider", provider)))
}

// RecordProviderDialFailure counts one session that could not be started, by
// the bounded status and reason the provider client classified it under
// (provider.StartFailure). A quota refusal is the one this exists for: without
// it a refused handshake looks like any other failed call, and the first sign
// of a spent quota is a run of rescued callers (#604).
func RecordProviderDialFailure(provider, status, reason, limit string) {
	if providerDialFails == nil {
		return
	}
	providerDialFails.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("provider", provider),
		attribute.String("status", status),
		attribute.String("reason", reason),
		attribute.String("limit", limit)))
}

// The kinds of aicc_provider_quota_per_minute.
const (
	ProviderQuotaSessions = "SESSIONS"
	ProviderQuotaTokens   = "TOKENS"
)

// The outcomes of aicc_provider_session_start_wait_ms.
const (
	SessionStartWaitRoom      = "ROOM"
	SessionStartWaitBound     = "BOUND"
	SessionStartWaitCallEnded = "CALL_ENDED"
)

// RecordProviderSessionStartWait publishes how long one campaign call's
// session start waited for room in the provider's session window (#644).
func RecordProviderSessionStartWait(provider, outcome string, ms int64) {
	if providerStartWait == nil {
		return
	}
	providerStartWait.Record(context.Background(), ms, metric.WithAttributes(
		attribute.String("provider", provider), attribute.String("outcome", outcome)))
}

// SetProviderQuota publishes the per-minute quota campaign admission paces
// itself by, once at startup.
func SetProviderQuota(provider string, sessionsPerMinute, tokensPerMinute int) {
	if providerQuota == nil {
		return
	}
	for kind, n := range map[string]int{ProviderQuotaSessions: sessionsPerMinute, ProviderQuotaTokens: tokensPerMinute} {
		providerQuota.Record(context.Background(), int64(n), metric.WithAttributes(
			attribute.String("provider", provider), attribute.String("kind", kind)))
	}
}

// The directions of aicc_provider_tokens_total.
const (
	ProviderTokensInput   = "INPUT"
	ProviderTokensOutput  = "OUTPUT"
	ProviderTokensUnsplit = "UNSPLIT"
)

// RecordProviderTokens counts what one response cost. It runs once per
// response, never per frame.
func RecordProviderTokens(provider string, input, output, unsplit int64) {
	if providerTokens == nil {
		return
	}
	for direction, n := range map[string]int64{
		ProviderTokensInput: input, ProviderTokensOutput: output, ProviderTokensUnsplit: unsplit,
	} {
		if n > 0 {
			providerTokens.Add(context.Background(), n, metric.WithAttributes(
				attribute.String("provider", provider), attribute.String("direction", direction)))
		}
	}
}

// SetProviderRateLimit publishes what a provider's upgrade response said about
// one of its rate limits. A value the header did not carry, or that is not a
// whole number, is left as it was (hasLimit, hasRemaining false).
func SetProviderRateLimit(provider, kind string, limit int64, hasLimit bool, remaining int64, hasRemaining bool) {
	attrs := metric.WithAttributes(attribute.String("provider", provider), attribute.String("kind", kind))
	if hasLimit && providerRateLimit != nil {
		providerRateLimit.Record(context.Background(), limit, attrs)
	}
	if hasRemaining && providerRateLeft != nil {
		providerRateLeft.Record(context.Background(), remaining, attrs)
	}
}

// RecordProviderError counts a session that ended badly. A rise here is the
// difference between callers hanging up and a vendor having a bad afternoon.
func RecordProviderError(provider string) {
	if providerErrors == nil {
		return
	}
	providerErrors.Add(context.Background(), 1,
		metric.WithAttributes(attribute.String("provider", provider)))
}

// The outcomes of aicc_provider_response_unanswered_total.
const (
	ResponseUnansweredSuperseded = "SUPERSEDED"
	ResponseUnansweredRetried    = "RETRIED"
	ResponseUnansweredDropped    = "DROPPED"
)

// The provider's own error text as a response's output transcript (#788): the
// client drops it rather than passing it on as the bot's words.
var providerErrorTranscript metric.Int64Counter

func init() {
	providerErrorTranscript, _ = otel.Meter("aicc").Int64Counter("aicc_provider_error_transcript_total",
		metric.WithDescription("Response output transcripts that were the provider's own error "+
			"text (\"[ERROR: ...]\"), by provider. The client drops the transcript, so no "+
			"BOT_SAID, BOT transcript row or judgement saw it; each is logged at WARN with "+
			"the response id and whether audio of the response had arrived, and its "+
			"response.done is logged with its status."))
}

// RecordProviderErrorTranscript counts one response whose output transcript was
// the provider's own error text rather than the model's words (#788), by
// provider. The transcript is dropped, not passed on to the call.
func RecordProviderErrorTranscript(provider string) {
	if providerErrorTranscript == nil {
		return
	}
	providerErrorTranscript.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("provider", provider)))
}

// RecordResponseUnanswered counts one request for a response the provider
// never created, by what asked for it and what was done instead
// (ResponseUnanswered*).
//
// An engine that drops a request says nothing, so this is the only trace of
// it beyond a log line: a rate that climbs after a model or vendor update says
// the engine has started dropping a frame shape it used to answer.
func RecordResponseUnanswered(provider, kind, outcome string) {
	if providerUnanswered == nil {
		return
	}
	providerUnanswered.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("provider", provider),
		attribute.String("kind", kind),
		attribute.String("outcome", outcome)))
}

// RecordTranscribeAudio publishes one recognition session's frame accounting
// when it ends, in the same shape and for the same reason as RecordRTPHealth.
//
// The dropped count is the one that matters. A bounded queue that discards the
// oldest frame is right for a media path — stalling the switch to keep audio
// is a worse failure — but a drop leaves no other trace, and a transcript with
// a hole in it looks identical whether the engine mis-heard the words or we
// never sent them. This is what tells those two apart afterwards.
func RecordTranscribeAudio(provider, speaker string, sent, dropped int64) {
	ctx := context.Background()
	attrs := metric.WithAttributes(
		attribute.String("provider", provider),
		attribute.String("speaker", speaker),
	)
	if transcribeFramesSent != nil && sent > 0 {
		transcribeFramesSent.Add(ctx, sent, attrs)
	}
	if transcribeFramesDropped != nil && dropped > 0 {
		transcribeFramesDropped.Add(ctx, dropped, attrs)
	}
}

// WebhookDelivered and WebhookFailed settle one CDR delivery.
//
// Labelled by subscription rather than counted in one total, because the
// question an operator has is never "how many failed" but "which subscriber is
// broken" — a single figure that rises when one customer's endpoint goes down
// tells them something happened and not where.
func WebhookDelivered(subscriptionID string) { countWebhook(subscriptionID, "DELIVERED") }
func WebhookFailed(subscriptionID string)    { countWebhook(subscriptionID, "FAILED") }

func countWebhook(subscriptionID, outcome string) {
	if webhookDeliveries == nil {
		return
	}
	webhookDeliveries.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("subscriptionId", subscriptionID),
		attribute.String("outcome", outcome),
	))
}

// RecordingIngestFailed counts one failed attempt to book a recording, by
// reason class (MISSING, PERMISSION, TIMEOUT, STORE, LEDGER).
func RecordingIngestFailed(reason string) {
	if recordingIngestFailures == nil {
		return
	}
	recordingIngestFailures.Add(context.Background(), 1,
		metric.WithAttributes(attribute.String("reason", reason)))
}

// RecordingSpoolUnbooked records, after each pass of the spool sweep, how many
// old recordings are still not booked.
func RecordingSpoolUnbooked(n int) {
	if recordingSpoolUnbooked == nil {
		return
	}
	recordingSpoolUnbooked.Record(context.Background(), int64(n))
}

// The states of aicc_bot_slots.
const (
	BotSlotInUse    = "IN_USE"
	BotSlotReserved = "RESERVED"
)

// The outcomes of a hold for a bot slot.
const (
	BotHoldReserved  = "RESERVED"
	BotHoldOverflow  = "OVERFLOW"
	BotHoldAbandoned = "ABANDONED"
)

// BotSlotsChanged moves the bot-capacity gauge for one state.
func BotSlotsChanged(state string, delta int64) {
	if botSlots == nil {
		return
	}
	botSlots.Add(context.Background(), delta,
		metric.WithAttributes(attribute.String("state", state)))
}

// RecordBotHold records an answered outbound leg that had to wait for a bot
// slot. Only an overflow moves the overflow counter.
func RecordBotHold(outcome string, ms int64) {
	if botOverflowHold != nil {
		botOverflowHold.Record(context.Background(), ms,
			metric.WithAttributes(attribute.String("outcome", outcome)))
	}
	if outcome == BotHoldOverflow && botOverflow != nil {
		botOverflow.Add(context.Background(), 1)
	}
}

// The kinds of aicc_dialer_in_flight and the reasons of
// aicc_dialer_admission_blocked_total.
const (
	DialerRinging = "RINGING"
	DialerTalking = "TALKING"

	DialerBlockedCampaign = "CAMPAIGN_CONCURRENCY"
	DialerBlockedRinging  = "OUTBOUND_RINGING"
	DialerBlockedBot      = "BOT_CAPACITY"
	DialerBlockedDIDLines = "DID_LINES"
	// The provider rule (#604, #644): the speech provider's session starts or
	// tokens over their periods would pass its quota, or it refused a session
	// for its quota within the backoff of the limit the refusal named (#652):
	// _REQUESTS the session period, _TOKENS the token period, and
	// PROVIDER_QUOTA_BACKOFF a refusal that named neither (the longer of the
	// periods in force).
	DialerBlockedProviderSessions        = "PROVIDER_SESSION_RATE"
	DialerBlockedProviderTokens          = "PROVIDER_TOKEN_RATE"
	DialerBlockedProviderBackoff         = "PROVIDER_QUOTA_BACKOFF"
	DialerBlockedProviderBackoffRequests = "PROVIDER_QUOTA_BACKOFF_REQUESTS"
	DialerBlockedProviderBackoffTokens   = "PROVIDER_QUOTA_BACKOFF_TOKENS"
)

// DIDOutboundInUseChanged moves the outbound-lines gauge of a DID.
func DIDOutboundInUseChanged(did string, delta int64) {
	if didOutboundInUse != nil {
		didOutboundInUse.Add(context.Background(), delta,
			metric.WithAttributes(attribute.String("did", did)))
	}
}

// SetCampaignAnswerRateUCB publishes the answer rate a campaign is admitted by.
func SetCampaignAnswerRateUCB(campaignID string, p float64) {
	if campaignAnswerUCB != nil {
		campaignAnswerUCB.Record(context.Background(), p,
			metric.WithAttributes(attribute.String("campaign", campaignID)))
	}
}

// RecordCampaignOverflow counts an answered campaign call that met no bot.
func RecordCampaignOverflow(campaignID string) {
	if campaignOverflow != nil {
		campaignOverflow.Add(context.Background(), 1,
			metric.WithAttributes(attribute.String("campaign", campaignID)))
	}
}

// RecordCampaignAttempt counts a finished campaign attempt by outcome.
func RecordCampaignAttempt(outcome string) {
	if campaignAttempts != nil {
		campaignAttempts.Add(context.Background(), 1,
			metric.WithAttributes(attribute.String("outcome", outcome)))
	}
}

// RecordLeadVerdict counts one campaign lead's verdict as written.
func RecordLeadVerdict(verdict string) {
	if campaignLeadVerdicts != nil {
		campaignLeadVerdicts.Add(context.Background(), 1,
			metric.WithAttributes(attribute.String("verdict", verdict)))
	}
}

// RecordLeadNotJudged counts one campaign lead that ended NOT_JUDGED, by cause.
func RecordLeadNotJudged(cause string) {
	if campaignLeadNotJudged != nil {
		campaignLeadNotJudged.Add(context.Background(), 1,
			metric.WithAttributes(attribute.String("cause", cause)))
	}
}

// DialerInFlightChanged moves the in-flight gauge for one kind.
func DialerInFlightChanged(kind string, delta int64) {
	if dialerInFlight != nil {
		dialerInFlight.Add(context.Background(), delta,
			metric.WithAttributes(attribute.String("kind", kind)))
	}
}

// RecordDialerBlocked counts an admission refused for a reason.
func RecordDialerBlocked(reason string) {
	if dialerBlocked != nil {
		dialerBlocked.Add(context.Background(), 1,
			metric.WithAttributes(attribute.String("reason", reason)))
	}
}

// RecordCampaignUnmappedCause counts an attempt whose hangup cause the
// campaign outcome table does not know. The cause is a label, so it is cut to
// a bounded alphabet and length: a free string must not mint unbounded series.
func RecordCampaignUnmappedCause(cause string) {
	if campaignUnmappedCause == nil {
		return
	}
	label := make([]byte, 0, 40)
	for i := 0; i < len(cause) && len(label) < 40; i++ {
		c := cause[i]
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		if (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' {
			label = append(label, c)
		}
	}
	if len(label) == 0 {
		label = append(label, "NONE"...)
	}
	campaignUnmappedCause.Add(context.Background(), 1,
		metric.WithAttributes(attribute.String("cause", string(label))))
}

// RecordCampaignLineRejected counts an attempt the line refused, by its final
// SIP status. A status is a label from a bounded set: one outside 100 to 699
// is OTHER, and so is the 0 of a failed authentication, which has none.
func RecordCampaignLineRejected(sipStatus int) {
	if campaignLineRejected == nil {
		return
	}
	label := "OTHER"
	if sipStatus >= 100 && sipStatus <= 699 {
		label = strconv.Itoa(sipStatus)
	}
	campaignLineRejected.Add(context.Background(), 1,
		metric.WithAttributes(attribute.String("sip_status", label)))
}

// The stages of the time to the first word of an AI outbound call, the label
// values of aicc_outbound_first_audio_seconds.
const (
	OutboundStageAnswerToInvite    = "ANSWER_TO_INVITE"
	OutboundStageInviteToReady     = "INVITE_TO_SESSION_READY"
	OutboundStageReadyToFirstAudio = "SESSION_READY_TO_FIRST_AUDIO"
	outboundStageTrackedCalls      = 4096
	outboundStageStaleAfter        = 5 * time.Minute
	outboundStageSweepThreshold    = 256
)

var outboundFirstAudio metric.Float64Histogram

// outboundStages remembers, per AI outbound call, how far toward the first
// word it has got. Only calls the application placed are entered (at the
// answer), so every other bot call costs a map miss once per stage and never
// a frame: the first-audio hook runs once per call, not per frame.
var outboundStages = struct {
	sync.Mutex
	calls map[uuid.UUID]*outboundStage
}{calls: map[uuid.UUID]*outboundStage{}}

type outboundStage struct {
	answeredAt time.Time
	invitedAt  time.Time
	readyAt    time.Time
}

// OutboundAnswered starts the clock: the customer leg of an AI outbound call
// answered and is being bridged to the bot.
func OutboundAnswered(callID uuid.UUID, at time.Time) {
	outboundStages.Lock()
	defer outboundStages.Unlock()
	if len(outboundStages.calls) >= outboundStageSweepThreshold {
		for id, st := range outboundStages.calls {
			if at.Sub(st.answeredAt) > outboundStageStaleAfter {
				delete(outboundStages.calls, id)
			}
		}
	}
	if len(outboundStages.calls) >= outboundStageTrackedCalls {
		return
	}
	outboundStages.calls[callID] = &outboundStage{answeredAt: at}
}

// OutboundInvited records the bridge INVITE reaching the SIP server (stage 1).
// Calls that were not entered at the answer are ignored.
func OutboundInvited(callID uuid.UUID, at time.Time) {
	outboundStages.Lock()
	defer outboundStages.Unlock()
	st := outboundStages.calls[callID]
	if st == nil || !st.invitedAt.IsZero() {
		return
	}
	st.invitedAt = at
	recordOutboundStage(OutboundStageAnswerToInvite, at.Sub(st.answeredAt))
}

// OutboundSessionReady records the provider session being ready (stage 2).
func OutboundSessionReady(callID uuid.UUID, at time.Time) {
	outboundStages.Lock()
	defer outboundStages.Unlock()
	st := outboundStages.calls[callID]
	if st == nil || st.invitedAt.IsZero() || !st.readyAt.IsZero() {
		return
	}
	st.readyAt = at
	recordOutboundStage(OutboundStageInviteToReady, at.Sub(st.invitedAt))
}

// OutboundFirstAudio records the first bot audio frame (stage 3) and ends the
// call's tracking. A provider may speak before its session start returns; then
// the session counts as ready at that frame and stage 3 is zero.
func OutboundFirstAudio(callID uuid.UUID, at time.Time) {
	outboundStages.Lock()
	defer outboundStages.Unlock()
	st := outboundStages.calls[callID]
	if st == nil || st.invitedAt.IsZero() {
		return
	}
	if st.readyAt.IsZero() {
		st.readyAt = at
		recordOutboundStage(OutboundStageInviteToReady, at.Sub(st.invitedAt))
	}
	recordOutboundStage(OutboundStageReadyToFirstAudio, at.Sub(st.readyAt))
	delete(outboundStages.calls, callID)
}

// OutboundForget drops a call that ended before its first word.
func OutboundForget(callID uuid.UUID) {
	outboundStages.Lock()
	delete(outboundStages.calls, callID)
	outboundStages.Unlock()
}

func recordOutboundStage(stage string, d time.Duration) {
	if outboundFirstAudio == nil {
		return
	}
	outboundFirstAudio.Record(context.Background(), max(d, 0).Seconds(),
		metric.WithAttributes(attribute.String("stage", stage)))
}

// RecordSwitchRTPExhausted counts a leg the switch could not give an RTP port.
func RecordSwitchRTPExhausted(media string) {
	if switchRTPExhausted == nil {
		return
	}
	switchRTPExhausted.Add(context.Background(), 1,
		metric.WithAttributes(attribute.String("media", media)))
}

// RecordMaxCallDurationKill counts one leg the switch ended at the
// deployment's maximum call duration, by side (telephony's
// MaxCallDurationSide*: BOT, AGENT, or UNKNOWN for a side this build does not
// know).
//
// A bot-side one is a failure of the application's own ending, which runs a
// grace earlier: every one is worth reading in the log.
func RecordMaxCallDurationKill(side string) {
	if callMaxDurationKills == nil {
		return
	}
	callMaxDurationKills.Add(context.Background(), 1,
		metric.WithAttributes(attribute.String("side", side)))
}
