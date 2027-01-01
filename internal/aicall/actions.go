// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/phonenum"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// callActions is what one call's flow tools actually do.
//
// The invariant all of them share: an action that ends or moves the call never
// runs while the bot is mid-sentence. The tool returns immediately — the model
// needs the result to speak its closing line — and the action itself is armed,
// to run when that line has finished playing, with a cap so a stalled provider
// cannot hold the caller hostage.
type callActions struct {
	orchestrator *Orchestrator
	session      *Session
	log          *slog.Logger

	// callerChannel is the caller's leg on the switch — the one that survives
	// this conversation and goes on to a queue.
	callerChannel string
	fallbackQueue *uuid.UUID
	// campaignID and attemptID come from X-AICC-Campaign-ID / X-AICC-Attempt-ID
	// on the bot leg; a non-empty campaignID marks a campaign call, which has no
	// way to a person (isCampaign). Zero on every other call.
	campaignID string
	attemptID  string
	// recorder and facts feed the ledger; both may be nil in tests.
	recorder *callRecorder
	facts    *callFacts

	// graceCap overrides actionGraceCap; zero keeps it. Tests only.
	graceCap time.Duration

	mu    sync.Mutex
	armed func()
	// isArmedTransfer says the armed ending is a transfer to an agent.
	isArmedTransfer bool
	// armedInTurn is the model turn in progress when the action was armed —
	// the turn the arming tool call arrived in. A tool arms inside its own
	// dispatch, and a terminal phase whose line the tool result carries arms
	// before the result is sent, so in both cases the turn the answer produces
	// is a later one. The
	// action waits for the playback of a LATER turn: the closing line is spoken
	// in the turn created by the tool's own result (or, on a client that speaks
	// text outright, in the line's own turn after it), and the turn that
	// carried the tool call may finish playing after arming — acting on that
	// one would cut in before the line is spoken.
	armedInTurn int
	// isLineSpoken records that a later turn has finished generating — the
	// closing line exists and is playing out or already played. Only a turn
	// that ran to completion counts: a turn cut short before its words existed
	// (a tool-result turn stopped to make room for a line, or one the caller
	// talked over) is not the line, and counting it let a barge-in fire the
	// action while the real line was still being generated. A caller cutting
	// in early on the line resets it (onBargeIn). While it is clear no barge-in
	// runs the action; a cut of a later turn still being generated is counted
	// as an interruption, but never dated inside the line (#493).
	isLineSpoken bool
	// isInterrupted says the caller cut in on the armed closing line with more
	// than closingTailAck of it unplayed, or while it was still being generated
	// (onBargeIn). From then on the ending
	// waits for a turn that plays audio (onPlaybackDone), and the model's first
	// bare hangup is refused (Hangup).
	isInterrupted bool
	// interruptions counts the cuts over the armed ending (onBargeIn): over the
	// line, over a re-said line, over an answer turn. From the second on the
	// line counts as said and the cap is frozen (startCapLocked). Reset by
	// armAs.
	interruptions int
	// isLineSaidByRule says the closing line counts as said by a rule and not by
	// having played: the cut fell in the final sentence of a line that had
	// finished generating (rule A) or this is the second interruption or later
	// (rule D), both set in onBargeIn, or the caller cut in on it to ask not to
	// be called again (answerCutClosingLine). Only then does a hangup from
	// the model over a speaking answer end the call on that answer
	// (sayGoodbyeOnHangup). Reset by armAs.
	isLineSaidByRule bool
	// goodbyeTurn is the model turn that spoke the goodbye and called hangup
	// while the line counted as said (sayGoodbyeOnHangup); 0 is none. The
	// ending runs on that turn's playback, also through the playback of a later
	// turn with no audio of its own (onPlaybackDone): the turn the hangup's
	// result brings is muted, and its playback ends when the goodbye's queued
	// audio has drained. A further interruption clears it (onBargeIn). Reset by
	// armAs.
	goodbyeTurn int
	// isTailCut says the customer of a campaign call spoke over the last
	// closingTailAck of the closing line (hearOutLocked, #1245): the line counts
	// as said, and only the answer to a do-not-call request is still heard.
	// isRequestTaken says that request has been recorded (takeRequest); until
	// then the customer is being heard out (isHearingOutLocked).
	isTailCut      bool
	isRequestTaken bool
	// answeredThrough is the number (callerTurn.seq) of the latest caller
	// utterance that a finished response has answered: what they said after it
	// is still to be answered (Session.hasWordsAfter). refusedInTurn is the
	// latest turn with a tool call that was refused or failed (onToolRefused).
	answeredThrough int
	refusedInTurn   int
	// finishedLineCutTurn is the turn whose cut was an interruption of a closing
	// line that had finished generating (onBargeIn), zero for none: the one cut
	// an acknowledgement verdict can promote (onCutAcknowledged).
	finishedLineCutTurn int
	// audioTurnsAtInterrupt is Session.audioProgress's finished-turn count when
	// the interruption was seen; a larger count later means the model has
	// answered aloud since.
	audioTurnsAtInterrupt int
	// isHangupRefused says the one refusal has been spent; a second hangup
	// succeeds.
	isHangupRefused bool
	// isLineOwed says the armed ending is a hangup into a terminal phase that
	// has a closing line of its own, and no uninterrupted turn with audio has
	// finished since: the caller has not heard the line (expectClosingLine,
	// #207). While it holds, a turn with no audio is not the line: it does not
	// run the ending (onPlaybackDone) and does not count as the line spoken
	// (onTurnDone). Nor is a turn whose words do not say the line (#262): it is
	// answered by asking for the line once more. It is cleared when the model insists on hangup after its
	// one refusal, and by lockEnding.
	isLineOwed bool
	// closingLine is the rendered line the caller is owed while isLineOwed
	// holds, in the language the flow wrote it in (expectClosingLine). The
	// words of the turns after the arming one are compared with it (onTurnDone,
	// #262).
	closingLine string
	// clip is the recording the closing line was played from, nil when the model
	// said it (useClip, #382).
	clip *lineClip
	// doneAnswered is the caller utterance the latest finished turn was made
	// for, whether or not that turn counts as its answer (answeredThrough).
	doneAnswered int
	// said holds the words the model has spoken, by turn, in the turns after
	// the arming one while the line is owed (onBotSaid). A turn's entry is
	// consumed when the turn finishes.
	said map[int]string
	// isLineAskedAgain says the one transcript-driven request for the line has
	// been spent (onTurnDone): a turn after the arming one did not say it.
	isLineAskedAgain bool
	// notLineThrough is the latest turn judged not to be the line. The ending
	// does not run on the playback of that turn or any before it
	// (onPlaybackDone): the caller has heard something else, and the line is
	// still to come. 0 is none.
	notLineThrough int
	// isLineRefused says the one refusal of a hangup made while the line is
	// owed has been spent (refuseHangupWhileLineOwed).
	isLineRefused bool
	// isSilentEnding says the armed ending belongs to a terminal phase with no
	// line of its own (markSilent, #739): nothing more is said on the call, no
	// closing line is owed or waited for, and the ending runs once the audio
	// already queued has played (endOnceHeard), the cap its backstop.
	// isSilentWatched says that watch has been started. Reset by armAs.
	isSilentEnding  bool
	isSilentWatched bool
	// isLineWatched says the watch that runs the ending once the closing line
	// of a call sealed after it has played has been started (runLineEnding).
	// Reset by armAs.
	isLineWatched bool
	// armings counts the endings armed on this call, so the watch a silent
	// ending started runs that ending and no later one.
	armings int
	// armedGeneration lets a cap timer recognise the action it belongs to, and
	// retires the timer when the cap is moved.
	armedGeneration int
	// capDue is when the running cap fires.
	capDue time.Time
	// isEndingLocked says the call's ending has been decided by the platform
	// and nothing the model does may replace it: arm keeps what is armed, and
	// the ending tools report success without acting. Unlike an armed action it
	// outlives the running of that action, so a model answering the handover
	// cue with hangup after the transfer has run cannot arm a second ending.
	isEndingLocked bool
	// isHandingOver says a transfer the switch did not confirm is being
	// settled (handover.go): the session is hushed and the ending locked.
	isHandingOver bool
	// isTransferFailed says a transfer on this call never ran; no other is
	// sent (handover.go).
	isTransferFailed bool
	// failedHandovers carries a handover that never ran from the goroutine
	// that settled it to the call's own (drive), which alone may move the
	// flow (handoversFailed).
	failedHandovers chan failedHandover
	// handoverAfter replaces time.After for the handover's waits. Tests only.
	handoverAfter func(time.Duration) <-chan time.Time

	// phaseLine follows the line of a non-terminal phase asked for through
	// sayPhaseLine (phase_line.go, #797).
	phaseLine phaseLineWatch

	// leadMu orders the call's lead writes (RecordLead) against a withdrawal
	// (withdrawInterest) and guards storedLead and owed. It is not mu: a lead
	// write waits on the attempt store, and mu is the ending's, which the
	// session's callbacks take. The retries of an owed request run without it.
	leadMu sync.Mutex
	// storedLead is the intent of the last lead this call stored on its
	// attempt (RecordLead), empty for none: what a withdrawal reads
	// (withdrawInterest, #743).
	storedLead string
	// owed is the do-not-call request whose write failed and which is being
	// written again (#1248); nil for none.
	owed *owedRequest
}

// owedRequest is a do-not-call request the customer has been answered as if it
// were stored, and which is not stored yet (#1248, owner decision): it is
// written again until it is, or the call is over. It is kept in memory only.
type owedRequest struct {
	notes string
	// tries counts the writes so far.
	tries int
	// stopRetries ends the retries; stopped is closed once they have ended, and
	// isSettled, read after that, says they ended the debt: the request is
	// stored, or the attempt takes no lead any more.
	stopRetries context.CancelFunc
	stopped     chan struct{}
	isSettled   bool
}

// TransferToAgent checks the queue can take the caller, then arms the
// transfer to run once the bridge line has been heard.
func (a *callActions) TransferToAgent(ctx context.Context, request flow.TransferRequest) (flow.Result, error) {
	if a.isEndingDecided() {
		a.log.Info("transfer ignored: the call's time limit has already decided how it ends",
			"asked", request.Queue)
		return flow.Succeeded(nil, ""), nil
	}
	if refused, isFailed := a.transferFailed(); isFailed {
		a.log.Info("transfer refused: a transfer on this call already never ran", "asked", request.Queue)
		return refused, nil
	}
	if isArmed, isTransfer := a.armedState(); isArmed {
		a.log.Info("transfer ignored: the call's ending is already armed",
			"asked", request.Queue, "isArmedTransfer", isTransfer)
		if isTransfer {
			// The model repeating itself: the transfer it wants is already on
			// its way, and a second one would restamp the channel and restart
			// the wait.
			return flow.Succeeded(nil, ""), nil
		}
		// The armed ending is a hangup. Reporting success here had the model
		// promise a transfer that never came (#147: "You'll be connected to an
		// agent", then the line dropped). A refusal is a conversation.
		return flow.Failed("CALL_ENDING", a.endingHint(false)), nil
	}
	queue, ok := a.queueForTransfer(ctx, request.Queue)
	if !ok {
		// The refusal is a conversation, not an error: the bot explains and
		// offers what it can still do.
		a.log.Warn("transfer refused: no queue to send the caller to",
			"asked", request.Queue, "hasFallback", a.fallbackQueue != nil)
		return flow.Failed("QUEUE_UNKNOWN", a.refusalHint()), nil
	}
	if !queue.IsEnabled {
		a.log.Warn("transfer refused: the queue is disabled", "queue", queue.Name)
		return flow.Failed("QUEUE_CLOSED", a.refusalHint()), nil
	}
	if a.callerChannel == "" {
		return flow.Result{}, errNoCallerChannel
	}

	// The summary rides the caller's channel into the queue, so the agent who
	// answers already knows what the conversation established.
	a.stampChannel("aicc_bot_summary", request.Summary)
	a.stampChannel("aicc_bot_reason", request.Reason)
	if len(request.Slots) > 0 {
		if encoded, err := json.Marshal(request.Slots); err == nil {
			a.stampChannel("aicc_bot_slots", string(encoded))
		}
	}
	// The ledger follows the call: after a transfer the human path writes the
	// one CDR, and the bot's share of the story goes with the caller.
	if a.recorder != nil {
		a.recorder.markTransferred(request.Summary, request.Reason)
		if a.facts != nil {
			a.stampBotShare(a.facts)
		}
	}

	a.armAs(ctx, true, func() {
		a.log.Info("transferring the caller", "queue", queue.Name, "ext", queue.ExtNumber)
		// Last, because they are the only ones of the bot's stamps still
		// changing.
		if a.recorder != nil {
			a.recorder.markHandedOver(queue.ID)
			a.stampUnbackedClaims(a.recorder)
			a.stampBotSec(a.recorder)
		}
		a.handOnCaller()
		// No context: the switch knows which dialplan this deployment runs in,
		// and naming one here is how the bot came to hand its callers to a
		// context where the queue extension does not exist. They heard hold
		// music and joined nothing.
		err := a.orchestrator.cfg.Switch.TransferToExtension(a.callerChannel, queue.ExtNumber, "")
		if isUnconfirmed(err) {
			// Sent and not answered: the switch may still move the caller,
			// and closing our leg now would race it (handover.go).
			a.awaitHandover(queue, request.FromPhase)
			return
		}
		if err != nil {
			a.log.Error("transfer failed", "queue", queue.Name, "error", err)
			if a.recorder != nil {
				a.recorder.markHandoverFailed()
			}
		}
		// Our SIP leg's job is done either way; the caller's leg has moved on.
		a.session.Close(context.Background())
	})

	return flow.Succeeded(map[string]any{"queue": queue.Name}, ""), nil
}

// queueForTransfer resolves where the caller is being put through.
//
// The name the model gave, when the deployment has it. Otherwise the number's
// own fallback queue: the caller asked for a person, and refusing them over an
// argument the bot itself got wrong serves nobody. The queue argument is an
// enum of the real queues now, so this is the narrow path — a flow written
// against another deployment's queue names, or a queue deleted mid-call — but
// it is the path where a caller would otherwise be dropped.
func (a *callActions) queueForTransfer(ctx context.Context, name string) (catalog.Queue, bool) {
	if queue, ok := a.orchestrator.findQueue(ctx, name); ok {
		return queue, true
	}
	if a.fallbackQueue == nil {
		return catalog.Queue{}, false
	}
	queues, err := a.orchestrator.cfg.Catalog.Queues(ctx)
	if err != nil {
		a.log.Error("read queues", "error", err)
		return catalog.Queue{}, false
	}
	for _, queue := range queues {
		if queue.ID != *a.fallbackQueue {
			continue
		}
		a.log.Warn("the model named a queue this deployment does not have; "+
			"using the number's fallback queue",
			"asked", name, "using", queue.Name)
		return queue, true
	}
	return catalog.Queue{}, false
}

// MaxCallerNameRunes caps the name a callback keeps. The name is what the
// model passed, trimmed and cut rather than refused: a caller's name is not
// worth losing a callback over, and the cap is counted in runes so it means
// the same in both languages and never cuts a character in half.
const MaxCallerNameRunes = 80

// TakeMessage records what the caller wants passed on as an OPEN callback,
// which is the work queue an agent later rings through. Called again in the
// same call, it adds to the callback already filed while that is still to be
// done (store.LedgerStore.SaveCallCallback).
//
// The number called back is the caller's own unless the model gave one that is
// a telephone number (callbackNumber). The name is what the model passed,
// trimmed and cut to MaxCallerNameRunes; empty means no name. Neither the
// message nor a number nor the name reaches the log: the message and the name
// are what a customer said, and the number is theirs.
func (a *callActions) TakeMessage(ctx context.Context, request flow.MessageRequest) (flow.Result, error) {
	phoneNumber, source := a.callbackNumber(request.CallbackNumber)
	callerName := normalizeCallerName(request.CallerName)
	a.log.Info("message taken",
		"messageRunes", utf8.RuneCountInString(request.Message),
		"hasCallerName", callerName != "",
		"callbackNumberSource", source,
		"callbackNumber", maskNumber(phoneNumber))

	if ledger := a.orchestrator.cfg.Ledger; ledger != nil && a.recorder != nil {
		callback, save, err := ledger.SaveCallCallback(ctx, a.recorder.callID, a.fallbackQueue,
			phoneNumber, source != callbackNumberCaller, request.Message, callerName)
		if err != nil {
			a.log.Error("could not save the callback", "error", err)
			return flow.Failed("SAVE_FAILED", a.refusalHint()), nil
		}
		if announce := a.orchestrator.cfg.AnnounceCallback; announce != nil && save != store.CallbackUnchanged {
			announce(callback, save == store.CallbackCreated)
		}
	}
	return flow.Succeeded(nil, ""), nil
}

func normalizeCallerName(given string) string {
	name := strings.TrimSpace(given)
	if utf8.RuneCountInString(name) <= MaxCallerNameRunes {
		return name
	}
	return string([]rune(name)[:MaxCallerNameRunes])
}

// Where a callback number came from, as the log names it.
const (
	callbackNumberCaller  = "CALLER"         // the caller's own number (the ANI), for want of another
	callbackNumberSpoken  = "SPOKEN"         // a number the caller gave
	callbackNumberCalling = "CALLING_NUMBER" // the caller's own number, asked for (flow.CallingNumber)
)

// callbackNumber decides the number a callback rings. A number the model gave
// is kept when it is a plausible telephone number, written the way this
// deployment dials (phonenum.Callback). Anything else it wrote — a description
// of the caller's own number ("当前来电号码"), digits inside words, a number a
// digit short — is discarded for the caller's number, and the call goes on
// (#311): the model is not asked to try again, because an agent working the
// queue needs something to dial, and the caller is reachable on the line they
// called from. The discarded value is not logged, only its length.
//
// flow.CallingNumber asks for the caller's own number, which then replaces one
// given before. On a call that shows none there is nothing to go back to.
func (a *callActions) callbackNumber(given string) (number, source string) {
	if given == flow.CallingNumber {
		if a.facts != nil && strings.ContainsAny(a.facts.fromNumber, "0123456789") {
			return a.facts.fromNumber, callbackNumberCalling
		}
	} else if given != "" {
		cfg := a.orchestrator.cfg
		if number, ok := phonenum.Callback(given, cfg.DefaultCountryCode, cfg.DialForm); ok {
			return number, callbackNumberSpoken
		}
		a.log.Warn("callback number discarded: not a telephone number; calling back the caller's number",
			"givenRunes", utf8.RuneCountInString(given))
	}
	if a.facts == nil {
		return "", callbackNumberCaller
	}
	return a.facts.fromNumber, callbackNumberCaller
}

// maskNumber keeps at most the last four characters of a number, which is
// enough to tell two callbacks apart in a log and not enough to dial.
func maskNumber(number string) string {
	if number == "" {
		return ""
	}
	if len(number) <= 4 {
		return "***"
	}
	return "***" + number[len(number)-4:]
}

// RecordLead stores the lead on the call's attempt, overwriting an earlier one.
// Nothing else happens now: the DNC row and the callback are written once, from
// the final value, when the attempt finishes (design 10 section 11), so a model
// that changes its mind leaves nothing to undo and the call is not ended.
//
// On a call the assistant-shape rule recognised (#743) a HIGH or MEDIUM lead is
// not stored, whoever writes it: the lead guard refuses the tool calls that
// would, and this catches the moves no tool makes (a NO_INPUT rule, a closing
// target that declares one). The call keeps no interest; its earlier one was
// withdrawn at the hit (withdrawInterest).
//
// A do-not-call request whose write fails is owed (owedRequest): it is answered
// as if it were stored, and everything the conversation does after a stored one
// follows. A later lead that is stored replaces it; one that fails does not.
func (a *callActions) RecordLead(ctx context.Context, request flow.LeadRequest) (flow.Result, error) {
	if !a.isCampaign() || a.orchestrator.cfg.Leads == nil || a.recorder == nil {
		// The runtime offers the tool on a campaign call only, so this is a
		// wiring gap; the model is told the lead was not saved.
		a.log.Error("lead not recorded: no place to record it", "intent", request.Intent)
		return flow.Failed("NOT_RECORDED", a.leadHint()), nil
	}
	// Judged under leadMu, so a write and a withdrawal never cross: one
	// judged before the hit is withdrawn after it, and one after it is not
	// stored.
	a.leadMu.Lock()
	defer a.leadMu.Unlock()
	if a.isAssistantShape() && flow.IsInterestIntent(request.Intent) {
		a.log.Info("lead not recorded: a call assistant played the customer on this call",
			"intent", request.Intent)
		return flow.Failed("NOT_RECORDED", a.leadHint()), nil
	}
	a.stopRetriesLocked()
	defer a.startRetriesLocked(ctx)
	isRequest := request.Intent == flow.LeadDoNotCall
	writeCtx := ctx
	if isRequest {
		var cancel context.CancelFunc
		writeCtx, cancel = context.WithTimeout(ctx, requestTryTimeout)
		defer cancel()
	}
	ok, err := a.orchestrator.cfg.Leads.SetLead(writeCtx, a.recorder.callID,
		campaign.LeadIntent(request.Intent), request.Notes)
	switch {
	case err != nil && isRequest:
		if a.owed == nil {
			a.owed = &owedRequest{notes: request.Notes, tries: 1}
			a.log.Warn("do-not-call request not stored yet; trying again until it is or the call is over", "error", err)
		}
		a.takeRequest()
		return flow.Succeeded(nil, ""), nil
	case err != nil:
		a.log.Error("could not save the lead", "intent", request.Intent, "error", err)
		return flow.Failed("SAVE_FAILED", a.leadHint()), nil
	case !ok && isRequest:
		a.owed = nil
		a.log.Error(requestRejectedLog)
		return flow.Failed("NOT_RECORDED", a.leadHint()), nil
	case !ok:
		a.log.Warn("lead not saved: the attempt is gone or the call already has its final record", "intent", request.Intent)
		return flow.Failed("NOT_RECORDED", a.leadHint()), nil
	}
	a.storedLead, a.owed = request.Intent, nil
	if isRequest {
		a.takeRequest()
	}
	a.log.Info("lead recorded", "intent", request.Intent,
		"notesRunes", len([]rune(request.Notes)))
	return flow.Succeeded(nil, ""), nil
}

const (
	// requestTryTimeout bounds each try to store a do-not-call request during
	// the call, and requestRetryWait is the wait between two.
	requestTryTimeout = 2 * time.Second
	requestRetryWait  = time.Second

	requestRejectedLog = "do-not-call request not stored: the attempt is gone or the call already has its final record"
)

// IsRequestOwed reports whether the call owes a do-not-call request: it was
// answered as if it were stored, and is not stored yet (owedRequest).
func (a *callActions) IsRequestOwed() bool {
	a.leadMu.Lock()
	defer a.leadMu.Unlock()
	return a.owed != nil
}

// startRetriesLocked writes the owed request again, in the background, until it
// is settled, ctx is done or stopRetriesLocked. Nothing without one. The caller
// holds leadMu; the retries never take it, so a slow store holds up neither the
// conversation nor a barge-in (canHearOut).
func (a *callActions) startRetriesLocked(ctx context.Context) {
	owed := a.owed
	if owed == nil {
		return
	}
	ctx, owed.stopRetries = context.WithCancel(ctx)
	owed.stopped = make(chan struct{})
	go func() {
		defer close(owed.stopped)
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(requestRetryWait):
			}
			if a.tryRequest(ctx, owed, requestTryTimeout) == nil {
				return
			}
		}
	}()
}

// stopRetriesLocked ends the retries and waits for the one that is running, which
// is cut off, so that no older write of the request can land after the write the
// caller is about to make. A request the retries have settled is owed no longer.
// The caller holds leadMu.
func (a *callActions) stopRetriesLocked() {
	if a.owed == nil {
		return
	}
	a.owed.stopRetries()
	<-a.owed.stopped
	if a.owed.isSettled {
		// Also when the attempt takes no lead any more: nothing that reads it
		// could be written then.
		a.storedLead, a.owed = flow.LeadDoNotCall, nil
	}
}

// tryRequest writes the owed request once more. nil is a request settled: stored,
// or given up because the attempt takes no lead any more.
func (a *callActions) tryRequest(ctx context.Context, owed *owedRequest, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	owed.tries++
	ok, err := a.orchestrator.cfg.Leads.SetLead(ctx, a.recorder.callID, campaign.LeadDoNotCall, owed.notes)
	switch {
	case err != nil:
		a.log.Debug("do-not-call request still not stored", "tries", owed.tries, "error", err)
		return err
	case !ok:
		a.log.Error(requestRejectedLog, "tries", owed.tries)
	default:
		a.log.Info("do-not-call request recorded after a write that failed", "tries", owed.tries)
	}
	owed.isSettled = true
	return nil
}

// settleRequest makes the last try to store an owed request, once the call is
// over and before its record is written: after that no lead is accepted. The
// call's context is done by then, so the try has one of its own. The time it
// takes is not the call's (callRecorder.markEnded).
func (a *callActions) settleRequest() {
	a.leadMu.Lock()
	defer a.leadMu.Unlock()
	a.stopRetriesLocked()
	if a.owed == nil {
		return
	}
	a.recorder.markEnded()
	if err := a.tryRequest(context.Background(), a.owed, leadLastWriteTimeout); err != nil {
		a.log.Error("do-not-call request not stored: the call is over and the last try failed",
			"tries", a.owed.tries, "error", err)
	}
}

// answerCutClosingLine lets the model's answer to a do-not-call request stand in
// for the closing line the caller cut in on to make it (#1234, owner decision):
// that answer is the last thing they hear, and the line is not asked for after
// it (onTurnDone). The line stays owed until then, so an answer the caller
// heard nothing of is still followed by it (onTurnDropped). It does nothing
// while the caller has not cut the line.
func (a *callActions) answerCutClosingLine() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.armed == nil || !a.isLineOwed || !a.isInterrupted {
		return
	}
	a.isLineSaidByRule = true
	a.log.Info("the caller cut in on the closing line and asked not to be called again; the answer to them ends the call")
}

// canHearOut reports whether a customer who speaks over the last of the closing
// line is heard out before the call ends (#1245): on a campaign call whose lead
// is not DO_NOT_CALL already, stored or owed. Asked without mu: a lead write
// holds leadMu and then takes mu (takeRequest).
func (a *callActions) canHearOut() bool {
	a.leadMu.Lock()
	defer a.leadMu.Unlock()
	return a.isCampaign() && a.storedLead != flow.LeadDoNotCall && a.owed == nil
}

// hearOutLocked keeps the call up for a customer who spoke over the last of the
// closing line, which turn said (#1245, owner decision). The line counts as
// said from here on and is never asked for again. Every later turn is muted
// until a do-not-call request is recorded (takeRequest), whose answer then ends
// the call; the end of a response that reports none ends it (onTurnEnd), and so
// does the cap, started again here and by no later speech. It happens once on
// a call at most: after it the call ends, or its lead is DO_NOT_CALL. The
// caller holds mu.
func (a *callActions) hearOutLocked(turn int) {
	a.isTailCut = true
	// However often they cut in before, the cap starts again.
	a.interruptions = 0
	a.interruptLocked()
	a.isLineSaidByRule = true
	a.goodbyeTurn = 0
	a.session.muteAfter(turn)
}

// isHearingOutLocked reports whether the customer is being heard out
// (hearOutLocked) and has made no do-not-call request. The caller holds mu.
func (a *callActions) isHearingOutLocked() bool {
	return a.armed != nil && a.isTailCut && !a.isRequestTaken
}

func (a *callActions) isHearingOut() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.isHearingOutLocked()
}

// takeRequest lets the customer hear the answer to the do-not-call request that
// has just been recorded, or is owed: it is the next turn, which the tool's
// answer asks for, and the call ends on its playback. Nothing outside
// hearOutLocked's wait.
func (a *callActions) takeRequest() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.isHearingOutLocked() {
		return
	}
	a.isRequestTaken = true
	a.session.unmute()
	a.log.Info("the customer spoke over the last of the closing line and asked not to be called again; " +
		"the answer to them ends the call")
}

// isTailCutNow reports whether nothing but the answer to a do-not-call request
// is still to be heard (hearOutLocked): a silence is then asked nothing about.
func (a *callActions) isTailCutNow() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.armed != nil && a.isTailCut
}

// onToolRefused records that a tool call of the turn was refused or failed.
// Its answer asks the model for another response, which may report the
// do-not-call request this one meant to (onHeardOut). A hangup, which a closing
// phase that does not list it refuses, is not recorded: it reports that there is
// none.
func (a *callActions) onToolRefused(turn int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refusedInTurn = turn
}

// noteAnsweredLocked records what a finished response has answered
// (answeredThrough). One that was cut off or given up answered nothing, and one
// whose tool call was refused has its answer still to come. The caller holds mu.
func (a *callActions) noteAnsweredLocked(done Event) (isAnswer bool) {
	if (done.IsInterrupted && !done.IsDropped) || done.isAbandoned || done.Turn == a.refusedInTurn {
		return false
	}
	if done.answered != nil {
		a.answeredThrough = max(a.answeredThrough, done.answered.seq)
	}
	return true
}

// onHeardOut is the end of a turn while the customer is heard out: a response
// that ran to its end without reporting a request ends the call, unless they
// have said more since, or the response was no answer yet (noteAnsweredLocked):
// the one that follows is then waited for, up to the cap. Once the request is recorded only a turn the
// customer hears is the answer to it: the turn that reported it, muted, is not.
// It reports whether the turn is settled here, and not judged as the closing
// line or as the answer.
func (a *callActions) onHeardOut(done Event) bool {
	a.mu.Lock()
	isAnswer := a.noteAnsweredLocked(done)
	if a.armed == nil || !a.isTailCut {
		a.mu.Unlock()
		return false
	}
	if a.isRequestTaken {
		a.mu.Unlock()
		return !done.HasAudio
	}
	if !isAnswer {
		a.mu.Unlock()
		return true
	}
	if a.session.hasWordsAfter(a.answeredThrough) {
		a.mu.Unlock()
		a.log.Info("the response reported no do-not-call request, and the customer has said more since; "+
			"hearing them out further", "turn", done.Turn)
		return true
	}
	armed := a.armed
	a.armed = nil
	a.mu.Unlock()
	a.log.Info("no do-not-call request was recorded from the customer who spoke over the last of the closing line; "+
		"running the armed action now", "turn", done.Turn)
	armed()
	return true
}

func (a *callActions) isAssistantShape() bool {
	if a.session == nil {
		return false
	}
	_, ok := a.session.assistantShapeHit()
	return ok
}

// leadLastWriteTimeout bounds the lead writes that do not end with the call: the
// one that withdraws a lead (withdrawInterest) and the last try of an owed
// do-not-call request (settleRequest).
const leadLastWriteTimeout = 5 * time.Second

// withdrawInterest takes back a HIGH or MEDIUM lead this call stored, on a call
// the assistant-shape rule recognised (#743, owner decision: such a call keeps
// no HIGH or MEDIUM lead): the attempt's lead is set to NONE, with no notes,
// through the same write as any other, so the finished attempt, its contact
// and its CDR read NONE and nothing a HIGH lead files (a callback) or a judge
// reads follows. Any other lead (LOW, NONE, DO_NOT_CALL) stays, and so does a
// call with none; a lead already withdrawn is not written again. The write
// outlives the call's context, which the callee's hangup cancels (the hit can
// come as the call ends), bounded by leadLastWriteTimeout. It logs what it
// withdrew, never the notes. An owed do-not-call request stays owed: it is
// written after the withdrawal.
func (a *callActions) withdrawInterest(ctx context.Context) {
	a.leadMu.Lock()
	defer a.leadMu.Unlock()
	a.stopRetriesLocked()
	defer a.startRetriesLocked(ctx)
	withdrawn := a.storedLead
	if !flow.IsInterestIntent(withdrawn) || a.orchestrator.cfg.Leads == nil || a.recorder == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), leadLastWriteTimeout)
	defer cancel()
	ok, err := a.orchestrator.cfg.Leads.SetLead(ctx, a.recorder.callID, campaign.LeadNone, "")
	switch {
	case err != nil:
		a.log.Error("could not withdraw the lead a call assistant gave", "intent", withdrawn, "error", err)
		return
	case !ok:
		a.log.Warn("lead not withdrawn: the attempt is gone or the call already has its final record",
			"intent", withdrawn)
		return
	}
	a.storedLead = flow.LeadNone
	a.log.Info("lead withdrawn: a call assistant played the customer on this call",
		"withdrawnIntent", withdrawn, "intent", flow.LeadNone)
}

// leadHint steers the model after a lead could not be saved: it carries on and
// says nothing of it, because the customer has no use for our bookkeeping.
func (a *callActions) leadHint() string {
	if a.session != nil && a.session.cfg.Session.Language == "zh" {
		return "记录未保存。不要向客户提及，继续当前对话；如有必要稍后可再次调用。"
	}
	return "The record was not saved. Do not mention it to the customer; carry on " +
		"with the conversation, and you may try again later if it still matters."
}

// Hangup ends the call once the goodbye has been heard. The reason the model
// gave (#484) goes to the ledger with the hangup that arms the ending; one
// that finds the ending already armed or decided changes nothing there.
func (a *callActions) Hangup(ctx context.Context, request flow.HangupRequest) (flow.Result, error) {
	if a.isEndingDecided() {
		a.log.Info("hangup ignored: the call's time limit has already decided how it ends")
		return flow.Succeeded(nil, ""), nil
	}
	if isArmed, isTransfer := a.armedState(); isArmed {
		// The ending already armed stands, and the ledger keeps its outcome.
		a.log.Info("hangup ignored: the call's ending is already armed",
			"isArmedTransfer", isTransfer)
		if isTransfer {
			// The caller is being put through; saying the call is over would
			// contradict that. Told so, the model says at most a short line.
			return flow.Failed("CALL_ENDING", a.endingHint(true)), nil
		}
		if a.isHearingOut() {
			// The end of this response ends the call (onHeardOut), not the
			// hangup: a call after it may still report the request.
			return flow.Succeeded(nil, ""), nil
		}
		if a.refuseBareHangup() {
			return flow.Failed("CALL_ENDING", a.interruptedHangupHint()), nil
		}
		if a.refuseHangupWhileLineOwed() {
			return flow.Failed("CALL_ENDING", a.lineOwedHint()), nil
		}
		// A repeated hangup is the model's intent exactly; the ending runs on
		// the playback of a turn that played audio (onPlaybackDone), or, when
		// it insisted after being asked for the closing line, on the playback
		// of the turn that carries this call (insistedOnHangup).
		a.insistedOnHangup()
		a.sayGoodbyeOnHangup()
		return flow.Succeeded(nil, ""), nil
	}
	if a.recorder != nil {
		a.recorder.markHangup()
		a.recorder.markHangupReason(request.Reason)
	}
	a.arm(ctx, func() {
		a.log.Info("hanging up after the farewell", "reason", request.Reason)
		a.markFinished("HANGUP")
		a.session.Close(context.Background())
	})
	return flow.Succeeded(nil, ""), nil
}

// arm schedules an action for the end of the closing line the model is about
// to speak, with a cap in case that line never finishes.
//
// The first ending armed is the call's ending: arming again while it waits
// changes nothing. Replacing it moved armedInTurn and restarted the cap on
// every repeat, so a model that called transfer_to_agent three times waited
// for a turn after the last call and hit the cap ten seconds after it (#25).
func (a *callActions) arm(ctx context.Context, action func()) {
	a.armAs(ctx, false, action)
}

// armAs is arm, recording whether the ending is a transfer to an agent, which
// decides how a later hangup or transfer from the model is answered.
func (a *callActions) armAs(_ context.Context, isTransfer bool, action func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.isEndingLocked {
		a.log.Info("not arming: the call's time limit has already decided how it ends")
		return
	}
	if a.armed != nil {
		a.log.Info("not arming: the call's ending is already armed")
		return
	}
	a.armed = action
	a.isArmedTransfer = isTransfer
	a.armings++
	a.isSilentEnding, a.isSilentWatched, a.isLineWatched = false, false, false
	a.armedInTurn = a.session.currentTurn()
	a.isLineSpoken = false
	a.isInterrupted = false
	a.isHangupRefused = false
	a.isLineOwed = false
	a.closingLine = ""
	a.clip = nil
	a.said = nil
	a.isLineAskedAgain = false
	a.notLineThrough = 0
	a.isLineRefused = false
	// Before the cap starts: a fresh arming is never frozen.
	a.interruptions = 0
	a.isLineSaidByRule = false
	a.goodbyeTurn = 0
	graceCap := a.graceCap
	if graceCap <= 0 {
		graceCap = actionGraceCap
	}
	a.startCapLocked(graceCap)
}

// countFromTheOpening makes the opening the armed ending's own turn. The ending
// of a call that opens in a terminal phase is armed once the session has
// started, and the opening's turn may have begun by then: counted as the turn
// the ending was armed in, it would never end the call.
func (a *callActions) countFromTheOpening() {
	a.mu.Lock()
	a.armedInTurn = 0
	a.mu.Unlock()
}

// startCapLocked (re)starts the cap, retiring any timer already running.
//
// From the second interruption over the closing line on it does nothing: the
// running timer and capDue stay as they are, so the call ends within the cap
// that was running then, whatever the caller does. Every path that restarts or
// moves out the cap goes through here, so none of them can undo the bound (#465).
func (a *callActions) startCapLocked(after time.Duration) {
	if a.interruptions >= 2 {
		return
	}
	a.armedGeneration++
	generation := a.armedGeneration
	a.capDue = time.Now().Add(after)
	time.AfterFunc(after, func() { a.runAtCap(generation) })
}

// runAtCap runs the armed action when its closing line has not been heard in
// time. The ways to get here are told apart: a line that was never
// generated is a provider that went quiet, while a line generated but not
// heard is playback that ran past the cap's estimate.
//
// One way is no fault: a cap frozen at the second interruption (#465) is
// the bound that rule sets on a caller who keeps talking over the line, and
// reaching it is the rule working. Neither warning fits there (the line may
// have been generated several times, and isLineSpoken only says whether the
// latest answer had finished generating), so it is logged as the rule.
func (a *callActions) runAtCap(generation int) {
	a.mu.Lock()
	armed := a.armed
	isStillArmed := armed != nil && a.armedGeneration == generation
	isLineSpoken := a.isLineSpoken
	isSilent := a.isSilentEnding
	interruptions := a.interruptions
	isHearingOut := a.isHearingOutLocked()
	if isStillArmed {
		a.armed = nil
	}
	a.mu.Unlock()
	if !isStillArmed {
		return
	}
	switch {
	case isSilent:
		a.log.Warn("running an armed action at the cap; the audio queued before the call's " +
			"silent ending had not finished playing")
	case isHearingOut:
		a.log.Info("the customer who spoke over the last of the closing line was heard out to the cap; " +
			"running the armed action")
	case interruptions >= 2:
		a.log.Info("the cap frozen at the second interruption ran out; running the armed action",
			"interruptions", interruptions)
	case isLineSpoken:
		a.log.Warn("running an armed action at the cap; the closing line was generated " +
			"but its playback had not finished")
	default:
		a.log.Warn("running an armed action at the cap; no closing line was generated " +
			"after the action was armed")
	}
	armed()
}

// IsEndingUnderway is flow.EndingState: the call's ending is armed, decided by
// the platform, or a transfer is being handed over. A hangup then is the
// closing paths' to answer, and the runtime does not judge its reason (#484).
func (a *callActions) IsEndingUnderway() bool {
	return a.isArmed() || a.isEndingDecided() || a.isSettlingHandover()
}

func (a *callActions) isArmed() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.armed != nil
}

// isClosingLine reports whether a turn is the armed ending's closing line, as
// onBargeIn and onCutAcknowledged judge a cut: an ending is armed and the turn
// began after the one it was armed in (armedInTurn), so the turn that carried
// the arming call is not the line. It labels a cut for aicc_bot_turn_cuts_total
// (Config.IsClosingLine, #626) and decides nothing.
func (a *callActions) isClosingLine(turn int) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.armed != nil && turn > a.armedInTurn
}

func (a *callActions) armedState() (isArmed, isTransfer bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.armed != nil, a.isArmedTransfer
}

// endingHint steers the model after it asked for a transfer or a hangup the
// armed ending already settles. The call is ending, the answer to the caller
// is short, and no transfer is promised unless one is armed.
func (a *callActions) endingHint(isHangupAsked bool) string {
	zh := a.session != nil && a.session.cfg.Session.Language == "zh"
	if isHangupAsked {
		if zh {
			return "来电者正在被转接给人工,通话不会挂断。不要道别,最多简短说明正在为他们转接。"
		}
		return "The caller is already being transferred to an agent, so the call will not " +
			"be hung up. Do not say goodbye; at most say briefly that they are being connected."
	}
	if zh {
		return "通话已经在结束,不会转接人工。不要承诺转接;简短回答对方,或直接道别。"
	}
	return "The call is already ending and will not be transferred. Do not promise a " +
		"transfer; answer the caller briefly or just say goodbye."
}

// refuseBareHangup reports whether this hangup is the one to refuse: the caller
// interrupted the armed closing line, the model has said nothing aloud since
// (in an earlier turn or so far in this one), and the refusal is unspent.
// Without it the model answered a caller's question with a bare hangup and the
// call ended on the audio-less turn, the question unanswered (#147). It refuses
// once, so a model that insists gets its hangup and there is no loop. The cap,
// restarted here, bounds the wait for the answer: a model that never speaks
// still ends the call. After the second interruption the cap is frozen
// (startCapLocked) and the refusal does not move it.
func (a *callActions) refuseBareHangup() bool {
	finished, isSpeaking := a.session.audioProgress()
	a.mu.Lock()
	defer a.mu.Unlock()
	// A silent ending (markSilent) has no answer to wait for: nothing more is
	// said on the call.
	if a.armed == nil || !a.isInterrupted || a.isHangupRefused || a.isSilentEnding ||
		isSpeaking || finished > a.audioTurnsAtInterrupt {
		return false
	}
	a.isHangupRefused = true
	graceCap := a.graceCap
	if graceCap <= 0 {
		graceCap = actionGraceCap
	}
	a.startCapLocked(graceCap)
	return true
}

// interruptedHangupHint tells the model to answer the caller who spoke over
// its closing line, and that the call ends on its own after the answer.
func (a *callActions) interruptedHangupHint() string {
	if a.session != nil && a.session.cfg.Session.Language == "zh" {
		return "来电者打断了你的结束语。请用一句简短的话回应他们刚才说的内容,通话会在这句话之后自动结束。不要调用 hangup。"
	}
	return "The caller spoke over your closing line. Reply to what they said in one short " +
		"sentence; the call ends by itself right after it. Do not call hangup."
}

// expectClosingLine records that the armed hangup leads into a terminal phase
// with a line of its own, which the caller must hear before the call ends
// (#207). It does nothing for a transfer, for an ending the platform has
// decided, or when nothing is armed. The orchestrator calls it after the phase
// has been entered, on profiles that do not speak the line themselves
// (doubao's RequiresTerminalAnnounce), with the line as rendered for the call.
//
// The line is kept so the words of the turn that follows can be held against
// it (onTurnDone, #262): a model that answers a tool batch ending the call
// with its own confirmation, not the line, has not said the line. An empty line
// cannot be compared, and any turn with audio counts as it.
func (a *callActions) expectClosingLine(line string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.armed == nil || a.isArmedTransfer || a.isEndingLocked || a.isLineSpoken {
		return
	}
	a.isLineOwed = true
	a.closingLine = line
}

// onBotSaid collects the words of a final transcript of the model's, for the
// turn it belongs to, while the closing line is owed. A turn can carry several;
// they are joined. The arming turn's own words are not kept: it spoke before the
// ending was armed and is not the line.
func (a *callActions) onBotSaid(turn int, text string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.armed == nil || !a.isLineOwed || a.closingLine == "" || turn <= a.armedInTurn ||
		turn <= a.notLineThrough || text == "" {
		return
	}
	if a.said == nil {
		a.said = map[int]string{}
	}
	a.said[turn] = strings.TrimSpace(a.said[turn] + " " + text)
}

// refuseHangupWhileLineOwed reports whether this hangup is the one to refuse:
// the closing line is owed, nothing has been said aloud in a turn after the one
// that armed the ending (finished, or so far in this one), and the refusal is unspent.
// A model that answers the tool result carrying the line with a second bare
// hangup would otherwise end the call on that audio-less turn, the line never
// said (#207). Like refuseBareHangup it refuses once and restarts the cap, so
// a model that never speaks still ends the call there.
func (a *callActions) refuseHangupWhileLineOwed() bool {
	a.mu.Lock()
	armedInTurn := a.armedInTurn
	a.mu.Unlock()
	// Only a turn after the one that armed the ending counts: that turn may
	// have spoken ("Great, noted.") before it called the tools.
	hasSpoken, isSpeaking := a.session.audioSince(armedInTurn)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.armed == nil || !a.isLineOwed || a.clip != nil || a.isLineRefused || a.isInterrupted ||
		isSpeaking || hasSpoken {
		return false
	}
	a.isLineRefused = true
	graceCap := a.graceCap
	if graceCap <= 0 {
		graceCap = actionGraceCap
	}
	a.startCapLocked(graceCap)
	return true
}

// insistedOnHangup drops the owed line when the model calls hangup again after
// its one refusal: it gets its hangup, which runs on the playback of the turn
// that carries the call (audio-less or not) instead of waiting out the cap in
// silence. No loop, as with refuseBareHangup.
func (a *callActions) insistedOnHangup() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.armed == nil || !a.isLineOwed || !a.isLineRefused {
		return
	}
	a.isLineOwed = false
	a.log.Warn("the model insisted on hangup after being asked for the closing line; " +
		"ending the call without it")
}

// sayGoodbyeOnHangup handles a hangup the model makes in an answer that is
// already speaking, after the caller talked over the closing line and a rule
// counted the line as said (isLineSaidByRule: a cut in its final sentence, or
// the second interruption). The answer is then the goodbye, and a hangup from
// it is the model saying so. A tool result is answered with one more turn, and
// on qwen that turn said the line yet again (#465: the line three times and a
// BYE 16.6 s after the interruption). So the turn that made
// the call is recorded as the goodbye (goodbyeTurn), the ending runs on its
// playback (onPlaybackDone), and the turn the result brings is not played and
// leaves no words in the transcript (Session.muteNextTurn).
//
// Nothing here applies to a first interruption that left the line owed (the
// answer may legitimately take two turns), to an answer that has not started
// speaking (the bare hangup refusals decide that), or to a transfer. A further
// interruption withdraws it (onBargeIn).
func (a *callActions) sayGoodbyeOnHangup() {
	_, isSpeaking := a.session.audioProgress()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.armed == nil || a.isArmedTransfer || a.isSilentEnding || !a.isLineSaidByRule ||
		a.goodbyeTurn != 0 || !isSpeaking {
		return
	}
	turn := a.session.currentTurn()
	if turn <= a.armedInTurn {
		return
	}
	a.goodbyeTurn = turn
	a.session.muteNextTurn(true)
	a.log.Info("the model said goodbye and called hangup over a closing line counted as said; "+
		"the call ends after this turn, and the turn its answer brings is not played", "turn", turn)
}

// lineOwedHint asks the model to say the closing line it has not said yet.
func (a *callActions) lineOwedHint() string {
	if a.session != nil && a.session.cfg.Session.Language == "zh" {
		return "你还没有对来电者说结束语。请现在就说出来,通话会在这句话之后自动结束。不要再调用 hangup。"
	}
	return "You have not said your closing line to the caller yet. Say it now, out loud; " +
		"the call ends by itself right after it. Do not call hangup again."
}

// lockEnding keeps the ending armed now — or already run — as the call's
// ending, whatever the model asks for afterwards.
func (a *callActions) lockEnding() {
	a.mu.Lock()
	a.isEndingLocked = true
	a.isLineOwed = false
	a.mu.Unlock()
}

func (a *callActions) isEndingDecided() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.isEndingLocked
}

// markSilent makes the armed ending a silent one (#739): the call has entered a
// terminal phase with no line of its own, so no closing line is owed or waited
// for, and the ending runs once the audio already queued has played
// (endOnceHeard). It reports whether an ending was armed to mark; with none
// (the time limit locked one that has already run) there is nothing to run.
func (a *callActions) markSilent() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.armed == nil {
		return false
	}
	a.isSilentEnding = true
	a.isLineOwed, a.closingLine = false, ""
	return true
}

// unmarkSilent takes markSilent back: the conversation goes on after all,
// because the transfer the silent ending ran never happened
// (resumeAfterFailedHandover). An ending armed later waits for its closing
// line as any other does.
func (a *callActions) unmarkSilent() {
	a.mu.Lock()
	a.isSilentEnding, a.isSilentWatched = false, false
	a.mu.Unlock()
}

func (a *callActions) isSilent() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.armed != nil && a.isSilentEnding
}

// endOnceHeard starts the watch that runs a silent ending (markSilent) once
// the audio already queued for the caller has played: the turn the ending was
// decided in, still being generated or not, and any earlier tail
// (Session.whenPlayedOut). Nothing is muted for it, and nothing after the
// move is heard (Session.sealAfter), so no line is waited for. The cap is
// moved out, never earlier, to cover what is queued now plus lineDrainMargin,
// so a long last turn is not cut off; it stays the backstop. Once per arming;
// it does nothing when no silent ending is armed.
func (a *callActions) endOnceHeard() {
	a.mu.Lock()
	if a.armed == nil || !a.isSilentEnding || a.isSilentWatched {
		a.mu.Unlock()
		return
	}
	a.isSilentWatched = true
	arming := a.armings
	playout := a.session.queuedPlayout() + lineDrainMargin
	if due := time.Now().Add(playout); due.After(a.capDue) {
		a.startCapLocked(playout)
	}
	a.mu.Unlock()
	a.session.whenPlayedOut(func() { a.runSilentEnding(arming) })
}

// runSilentEnding runs the silent ending endOnceHeard watched for, unless it
// has run already, by the cap or another path, or another ending was armed
// since.
func (a *callActions) runSilentEnding(arming int) {
	a.mu.Lock()
	if a.armed == nil || a.armings != arming || !a.isSilentEnding {
		a.mu.Unlock()
		return
	}
	armed := a.armed
	a.armed = nil
	a.mu.Unlock()
	a.log.Info("the call's closing phase says nothing; running the armed action now that " +
		"the audio already queued has played")
	armed()
}

// runSilentEndingNow runs a silent ending at once, for a moment that says
// nothing is playing (dead air). Any other armed ending is left to its line.
func (a *callActions) runSilentEndingNow() {
	a.mu.Lock()
	if a.armed == nil || !a.isSilentEnding {
		a.mu.Unlock()
		return
	}
	armed := a.armed
	a.armed = nil
	a.mu.Unlock()
	a.log.Info("dead air while the call ends in a phase that says nothing; running the armed action now")
	armed()
}

// runArmedNow runs the armed action without waiting for a line, for an ending
// that has no line to wait for.
func (a *callActions) runArmedNow() {
	a.mu.Lock()
	armed := a.armed
	a.armed = nil
	a.mu.Unlock()
	if armed != nil {
		armed()
	}
}

// openFallbackQueue is the number's own queue when it exists and is taking
// calls: the one queue the platform may hand a caller to on its own.
func (a *callActions) openFallbackQueue(ctx context.Context) (catalog.Queue, bool) {
	if a.isCampaign() {
		return catalog.Queue{}, false
	}
	if a.fallbackQueue == nil {
		return catalog.Queue{}, false
	}
	queues, err := a.orchestrator.cfg.Catalog.Queues(ctx)
	if err != nil {
		a.log.Error("read queues", "error", err)
		return catalog.Queue{}, false
	}
	for _, queue := range queues {
		if queue.ID == *a.fallbackQueue {
			return queue, queue.IsEnabled
		}
	}
	return catalog.Queue{}, false
}

// disarm drops whatever was waiting to be spoken over, because the call it
// belonged to has ended. The cap that exists to rescue a closing line that
// never finishes cannot tell that case from a caller who hung up in the middle
// of one — and there it fired ten seconds after the caller was gone, onto a
// channel that no longer existed: two warnings and a "transfer failed" that
// reads exactly like a real one.
func (a *callActions) disarm() {
	a.mu.Lock()
	a.armed = nil
	a.armedGeneration++
	a.mu.Unlock()
}

// onPlaybackDone runs whatever was armed, now that the caller has heard the
// line that precedes it. turn says whose playback this was: the turn the tool
// call arrived in does not count, only a turn the tool's result created.
//
// hasAudio says the turn played something to the caller. It is required only
// once the caller has interrupted the closing line: a model that answers that
// interruption with a bare tool call produces an audio-less turn whose
// playback "ends" at once, and running the ending on it hung up on a question
// nobody had answered (#147). Before an interruption it is not required
// (the line's own turn carries audio, and an audio-less repeat of hangup in it
// must still end the call), and the "bye now" acknowledgement never reaches
// here (onBargeIn runs it directly). The cap bounds a model that never speaks.
//
// The same holds while the closing line is owed and unheard (isLineOwed, #207):
// the tool result that carried the line can be answered with a bare hangup, an
// audio-less turn that is not the line, and the caller was hung up on without
// a word. A turn with other words (a paraphrase) has audio, but onTurnDone has
// judged it by its words and asked for the line again (#262), so it does not
// end the call either. A flow with no closing line (or a hangup outside a terminal phase) owes
// nothing and keeps the rule above: an audio-less repeat of hangup ends it.
//
// A turn that onTurnDone judged not to be the line (notLineThrough) does not
// run the ending either, whatever it played: the line is on its way in a turn
// after it, and that turn's playback is the one the ending waits for.
//
// After a goodbye (goodbyeTurn, sayGoodbyeOnHangup) a later turn needs no audio
// of its own: it is the muted turn the hangup's result brought, and its
// playback ends when the goodbye's queued audio has drained, which is the
// goodbye's own playback end (the goodbye's PLAYBACK_DONE is superseded when
// that turn begins).
//
// A silent ending (markSilent) is not run here, nor by a barge-in or an
// acknowledgement: it has no line to hear, and its own watch runs it once the
// queue has drained (endOnceHeard), which every playback end implies.
//
// On an engine whose client holds speech (openai, backchannel_hold.go) the line
// plays on under a customer who speaks over its last words, and this is where
// their wait begins (hearOutLocked, #1245): their words are still held, or have
// become known as the last frame left the queue, with nothing left to cut. Nor
// has speech that began inside the barge-in guard of a clip, which starts sooner
// than a line the model makes (#382). Not
// on a call sealed after its line (#743), which asks for no turn to answer them:
// it ends here, as it does when the line is cut (onBargeIn).
func (a *callActions) onPlaybackDone(turn int, hasAudio bool) {
	canHearOut := a.canHearOut()
	a.mu.Lock()
	isAfterGoodbye := a.goodbyeTurn != 0 && turn > a.goodbyeTurn
	if a.armed == nil || a.isSilentEnding || turn <= a.armedInTurn ||
		(a.isInterrupted && !hasAudio && !isAfterGoodbye) ||
		(a.isLineOwed && !a.isLineSpoken && !hasAudio) || turn <= a.notLineThrough ||
		a.isHearingOutLocked() {
		a.mu.Unlock()
		return
	}
	if canHearOut && !a.session.isLineStarted() && (a.session.isHolding() || a.session.isClipTurn(turn)) &&
		a.session.hasWordsAfter(a.answeredThrough) {
		a.hearOutLocked(turn)
		a.mu.Unlock()
		a.log.Info("the closing line played out while the customer was speaking; hearing them out before the call ends",
			"turn", turn)
		return
	}
	armed := a.armed
	a.armed = nil
	a.mu.Unlock()
	armed()
}

// onTurnDone records that the closing line has finished generating. A turn
// that was cut short is not the line, whichever turn it was.
//
// The line's length is known from here on, so the cap is moved to cover it.
// The cap started at arming, but the line plays behind whatever is still
// queued: the turn that carried the tool call can go on speaking for seconds
// after the call, and a cap counted from arming then cut the tail of the line
// off (issue #24). The cap only ever moves later; a line that fits inside it
// keeps the original.
//
// Every later turn does this, not only the first: a caller who interrupts the
// closing line gets an answer, and a model may answer in two turns (#147: a
// second answer clipped by a cap that only the first had moved).
//
// While the closing line is owed a turn with no audio is not the line either
// (hasAudio, #207): it neither marks the line spoken nor moves the cap.
//
// A turn with audio is still not the line unless its words say it (#262). A
// model that ends the call with record_lead and hangup in one response answers
// both results in one turn, and that turn followed the talk phase's instruction
// ("confirm what you noted") instead of the line, and the call ended as if the
// line had been heard. So the words of the turn (onBotSaid) are held against
// the line (saysTheClosingLine), and a turn that does not say it is answered
// by asking for the line once more, whether or not that turn said a goodbye of
// its own: the flow's exact words matter more than a double farewell. The
// caller hears that turn whole, then the line, because the request goes out
// now, with the turn finished, while its tail is still playing: the line
// generates behind the tail and queues after it, and nothing is flushed. A
// second turn that misses ends the call on its own playback, logged at WARN,
// since a third request would only drag the call out. A turn with no
// transcript cannot be judged and counts as the line.
//
// The request is held back while a later turn is already being made
// (isTurnGenerating): asking over it would cut it off, and it may be the line.
// It is judged when it finishes, and the request not spent here is still
// there for it.
func (a *callActions) onTurnDone(turn int, isInterrupted, hasAudio bool) {
	a.mu.Lock()
	// A silent ending (markSilent) waits for no line, and its cap was moved
	// once, for what was queued when its watch began (endOnceHeard).
	if a.armed == nil || a.isSilentEnding || turn <= a.armedInTurn || isInterrupted ||
		(a.isLineOwed && !hasAudio) {
		a.mu.Unlock()
		return
	}
	var ask string
	if a.isLineOwed {
		words := a.said[turn]
		for judged := range a.said {
			if judged <= turn {
				delete(a.said, judged)
			}
		}
		switch {
		case a.closingLine == "" || words == "":
			a.log.Debug("no words were transcribed for the turn after the closing move; "+
				"counting it as the closing line", "turn", turn)
		default:
			coverage, isSaid := saysTheClosingLine(a.closingLine, words)
			switch {
			case isSaid:
			case a.isLineSaidByRule:
				// The answer stands in for the line (answerCutClosingLine).
			case a.isLineAskedAgain:
				a.log.Warn("the closing line was not said; ending the call without it",
					"turn", turn, "coverage", coverage)
			default:
				a.log.Info("the turn after the closing move did not say the closing line; "+
					"the line is asked for once more", "turn", turn, "coverage", coverage)
				if ask = a.missLineLocked(turn); ask == "" {
					a.mu.Unlock()
					return
				}
			}
		}
	}
	isLineWatch := false
	if ask == "" {
		a.isLineSpoken = true
		playout := a.session.queuedPlayout() + lineDrainMargin
		if due := time.Now().Add(playout); due.After(a.capDue) {
			a.startCapLocked(playout)
		}
		// A call sealed after its closing line (#743) ends when the line has
		// played, whatever a muted turn after it is doing.
		if !a.isLineWatched && a.session.isLineTurn(turn) {
			a.isLineWatched, isLineWatch = true, true
		}
	}
	arming := a.armings
	a.mu.Unlock()
	a.askForLineAgain(ask)
	if isLineWatch {
		a.session.whenPlayedOut(func() { a.runLineEnding(arming) })
	}
}

// runLineEnding runs the ending of a call sealed after its closing line
// (Session.sealAfterClosingLine) once the line has finished generating and
// played, unless it has run already, by the cap or another path, a caller cut
// the line since (isLineSpoken is clear again), or another ending was armed.
// Without it the ending waited for the PLAYBACK_DONE of the last turn, and a
// muted turn the provider made after the line, still being generated when the
// line had played, held it back.
func (a *callActions) runLineEnding(arming int) {
	a.mu.Lock()
	if a.armed == nil || a.armings != arming || !a.isLineSpoken {
		a.mu.Unlock()
		return
	}
	armed := a.armed
	a.armed = nil
	a.mu.Unlock()
	a.log.Info("the closing line has played and nothing else is said after it; running the armed action now")
	armed()
}

// missLineLocked is the owed closing line missed by turn (#262): that turn's
// playback does not end the call, the cap is restarted to cover the line
// asked for behind the turn's tail, and the line is returned to be asked for
// once more. It returns "" while a later turn is already being made: that turn
// may be the line, and is judged first. The caller holds mu.
func (a *callActions) missLineLocked(turn int) string {
	a.notLineThrough = turn
	// The line generates while this turn's tail plays and plays behind it;
	// the cap covers both.
	a.startCapLocked(a.capAfterLineAskLocked())
	if a.session.isTurnGenerating() {
		a.log.Info("a later turn is already being made; judging it before asking", "turn", turn)
		return ""
	}
	a.isLineAskedAgain = true
	return a.closingLine
}

// askForLineAgain asks for the closing line missLineLocked returned; "" asks
// for nothing. A line that was played from a clip is played again. Called off
// the lock.
func (a *callActions) askForLineAgain(line string) {
	if line == "" {
		return
	}
	a.mu.Lock()
	clip, answered := a.clip, a.doneAnswered
	a.mu.Unlock()
	if clip != nil {
		a.playClip(clip, answered)
		return
	}
	if err := a.session.Speak(line, true); err != nil {
		a.log.Warn("could not ask for the closing line again; the cap ends the call", "error", err)
	}
}

// onTurnEnd is a TURN_DONE for the armed ending: onTurnDone, or onTurnDropped
// for a turn the session dropped unheard. While a customer is heard out it is
// neither (onHeardOut).
func (a *callActions) onTurnEnd(done Event) {
	a.mu.Lock()
	a.doneAnswered = answeredSeq(done)
	a.mu.Unlock()
	if a.onHeardOut(done) {
		return
	}
	if done.IsDropped {
		a.onTurnDropped(done.Turn)
		return
	}
	a.onTurnDone(done.Turn, done.IsInterrupted, done.HasAudio)
}

// onTurnDropped is a turn after the arming one that the session dropped
// unheard, because its words were only tool talk (Event.IsDropped, #623). Its
// TURN_DONE is an interrupted one, which onTurnDone leaves alone; but when the
// owed closing line was due in it, the caller has not heard the line and
// nothing else would ask for it. So while the line is owed and not yet counted
// as said, a dropped turn misses it as a heard turn with other words does
// (missLineLocked): the line is asked for once more on that path, with its
// cap, and nothing is counted as said. No interruption is counted (#465):
// nobody spoke over the line. Anything else stays the turn cut before it was
// heard that it was reported as.
//
// Once only, as for a heard turn: a dropped turn after the line has been asked
// for again asks for nothing, and the cap that the ask restarted (the grace on
// top of the audio then queued) ends the call. A line that is dropped every
// time therefore cannot loop.
func (a *callActions) onTurnDropped(turn int) {
	a.mu.Lock()
	if a.armed == nil || turn <= a.armedInTurn || !a.isLineOwed || a.isLineSpoken ||
		a.closingLine == "" {
		a.mu.Unlock()
		return
	}
	for judged := range a.said {
		if judged <= turn {
			delete(a.said, judged)
		}
	}
	if a.isLineAskedAgain {
		a.mu.Unlock()
		a.log.Warn("the closing line asked for again was dropped as tool talk too; the cap ends the call",
			"turn", turn)
		return
	}
	a.log.Info("the turn after the closing move was dropped as tool talk; the line is asked for once more",
		"turn", turn)
	ask := a.missLineLocked(turn)
	a.mu.Unlock()
	a.askForLineAgain(ask)
}

// capAfterLineAskLocked is how long the wait for a requested line is bounded:
// the usual grace on top of the audio still queued, which the line plays behind.
// The caller holds mu.
func (a *callActions) capAfterLineAskLocked() time.Duration {
	graceCap := a.graceCap
	if graceCap <= 0 {
		graceCap = actionGraceCap
	}
	return graceCap + a.session.queuedPlayout()
}

// closingTailAck is how much of the closing line may still be unplayed when
// the caller speaks for that speech to count as answering it. Caller speech
// with at most this much of the line left ("bye now" over its last words) is
// the acknowledgement the call ends on; with more left it is an interruption
// and the line has not been said. 1.5 s is the last phrase or two of a
// goodbye: short enough that a question cannot have been cut off in the middle
// of the line, long enough to cover the lag between the caller starting to
// answer and the detector reporting it. On a campaign call the customer is heard
// out first (hearOutLocked, #1245): a sales call's line is short, so much of it
// is these 1.5 s, and "don't call again" falls there as easily as "bye now".
const closingTailAck = 1500 * time.Millisecond

// onBargeIn decides what the caller taking the floor means for an armed ending.
// cut is the BARGE_IN: Unplayed is the audio still queued for the caller when
// they spoke, read before the barge-in flushed it; Played is how much of the
// cut turn (Turn) they had heard (negative when not known); IsGenerating says
// that turn was still being generated; IsByProvider says the provider reported
// the cut (it cancelled the turn on hearing the caller) and not the session's
// own barge-in. Both reports are handled alike: what counts is that the caller
// cut in, not which side noticed first, and the session reports one cut once
// (#493).
//
// Over a line that has not finished generating (isLineSpoken clear), a cut of
// a turn after the arming one while that turn is still being generated, with
// something audible cut (Unplayed or Played above zero), is an interruption of
// the closing line (#493). On qwen the provider's own turn detection cancels
// such a turn before the session hears the caller, and the cut went uncounted:
// a caller saying "mm-hm" over every telling needed a third interruption
// before the cap froze. It is counted and handled like the second case below,
// with two differences, both because a line still being generated has no known
// length: it never runs the armed action (whatever is unplayed, it cannot be
// the caller answering the goodbye), and the final-sentence rule never applies
// to it (the owner's decision, 2026-11-06). So a first such cut leaves the line
// owed, and from the second on, D holds as for any interruption. Anything else
// over a line not yet generated changes nothing, and the ending waits for a
// line: a cut of the arming turn itself (the line has not started), of a turn
// that had finished (a tail that is not the line), or one with nothing audible
// to cut (nothing heard of the turn and nothing queued).
//
// Over a line that finished generating, there are two cases, told apart by how
// much of it the caller had left to hear:
//
//   - At most closingTailAck: the caller is answering the goodbye ("bye now").
//     That is what this exists for: the detector reports speech, the playback
//     watch is superseded, and PLAYBACK_DONE never arrives. Act now, unless a
//     campaign call's customer may be asking not to be called again: they are
//     heard out first, and the call ends after that (hearOutLocked, #1245).
//   - More: the caller cut in on the line, with a question (#147: "wait, what's
//     the trial offer?" 2.3 s into a 9 s line, and the call was ended on it).
//     The flush and truncation the barge-in does proceed, the line no longer
//     counts as said, the ending stays armed, and the model answers in a later
//     turn whose playback (or, if the caller cuts that one short too, the same
//     rule) runs it. The cap starts over so that answer has the time to be made.
//
// The second case is counted (interruptions, #465), because it can repeat:
//
//   - The first interruption is as above, unless it fell in the line's final
//     sentence (cutInFinalSentence): the caller has then heard the line but for
//     its goodbye, and a decline over it is answered by a short goodbye that is
//     not the line, so asking for the line again said it twice. The line counts
//     as said (isLineOwed cleared); everything else is as for any first
//     interruption. Needs the line's text, so a profile that never owes the
//     line (doubao, closingLine empty) gets the count but never this rule.
//   - From the second on the line counts as said and is never asked for again,
//     and the cap is not restarted (and, in startCapLocked, never moved): the
//     ending runs on the playback of the next turn with audio, or at the cap
//     already running. Without this a caller saying "mm-hm" over every telling
//     restarted the cap each time and the model said the full line five times
//     in 20 s. The trade-off is accepted: a caller who interrupts twice may not
//     hear all of the line.
//
// Either rule sets isLineSaidByRule, which is what lets a hangup from the
// answer end the call on that answer (sayGoodbyeOnHangup). A caller cutting in
// on that goodbye with more than closingTailAck left withdraws it: the answer
// to them is played, and the ending runs on its playback or at the cap.
func (a *callActions) onBargeIn(cut Event) {
	unplayed, played := cut.Unplayed, cut.Played
	canHearOut := a.canHearOut()
	a.mu.Lock()
	if a.armed != nil && a.goodbyeTurn != 0 && unplayed > closingTailAck {
		// The caller cut in on the goodbye with more than a tail left: what
		// they say is answered and that answer is played, not muted
		// (sayGoodbyeOnHangup). The ending waits for it, or for the cap.
		a.goodbyeTurn = 0
		a.session.muteNextTurn(false)
		a.log.Info("the caller spoke over the goodbye; the answer to them is played",
			"unplayedMs", unplayed.Milliseconds())
	}
	if a.armed == nil || a.isSilentEnding {
		// A silent ending (markSilent) has no line to cut: the flush has
		// emptied the queue, and its watch runs it (endOnceHeard).
		a.mu.Unlock()
		return
	}
	if a.session.isLineStarted() {
		// The call ends through its closing line and nothing is said after it
		// (#743): the callee cut it, whatever the engine that noticed first, and
		// nothing is asked for to answer them. The line is not said again, and
		// the cut is not counted as an interruption: the ending runs now.
		armed := a.armed
		a.armed = nil
		a.mu.Unlock()
		a.log.Info("the caller cut in on the closing line of a call that says nothing after it; "+
			"running the armed action now", "unplayedMs", unplayed.Milliseconds(),
			"turn", cut.Turn, "isByProvider", cut.IsByProvider)
		armed()
		return
	}
	if !a.isLineSpoken {
		if !cut.IsGenerating || cut.Turn <= a.armedInTurn || (unplayed <= 0 && played <= 0) {
			a.mu.Unlock()
			return
		}
		// A cut over a line still being generated (#493): an interruption,
		// never the "bye now", never dated inside the line.
		count, capIn := a.interruptLocked()
		a.mu.Unlock()
		a.log.Info("the caller cut in on the closing line while it was still being generated; "+
			"counting it as an interruption, not as the line said",
			"interruptions", count, "turn", cut.Turn, "isByProvider", cut.IsByProvider,
			"unplayedMs", unplayed.Milliseconds(), "playedMs", played.Milliseconds())
		a.logLaterInterruption(count, cut, capIn)
		return
	}
	if unplayed > closingTailAck {
		count, capIn := a.interruptLocked()
		a.finishedLineCutTurn = cut.Turn
		var finalSentence time.Duration
		isFinalSentence := false
		if count == 1 && a.closingLine != "" {
			finalSentence, isFinalSentence = cutInFinalSentence(a.closingLine, played, unplayed)
			if isFinalSentence {
				a.isLineOwed = false
				a.isLineSaidByRule = true
			}
		}
		a.mu.Unlock()
		if count == 1 {
			a.log.Info("caller spoke over the closing line; answering them before the armed action runs",
				"unplayedMs", unplayed.Milliseconds(), "interruptions", count, "isByProvider", cut.IsByProvider)
			if isFinalSentence {
				a.log.Info("the cut fell in the closing line's final sentence; counting it as said",
					"unplayedMs", unplayed.Milliseconds(), "playedMs", played.Milliseconds(),
					"finalSentenceMs", finalSentence.Milliseconds())
			}
		}
		a.logLaterInterruption(count, cut, capIn)
		return
	}
	if canHearOut {
		a.hearOutLocked(cut.Turn)
		a.mu.Unlock()
		a.log.Info("the customer spoke over the last of the closing line; hearing them out before the call ends",
			"unplayedMs", unplayed.Milliseconds(), "playedMs", played.Milliseconds(),
			"turn", cut.Turn, "isByProvider", cut.IsByProvider)
		return
	}
	armed := a.armed
	a.armed = nil
	a.mu.Unlock()
	a.log.Info("caller spoke after the closing line; running the armed action now",
		"unplayedMs", unplayed.Milliseconds(), "isByProvider", cut.IsByProvider)
	armed()
}

// onCutAcknowledged is told, after the fact, that a cut the engine made by
// itself was only an acknowledgement ("mm-hmm"). A cut of a closing line that
// had finished generating was counted as the first interruption (onBargeIn, the
// verdict was not known yet); the acknowledgement makes it the
// second-interruption case of #465: the line counts as said by rule.
//
// Once the line counts as said, by that or by an earlier interruption, the
// ending runs now. Nothing is left to answer, and the only thing still to come
// is the model's reply to the acknowledgement, which on qwen was as bad as a
// made-up "[系统提示] 本轮通话已结束" read out to the caller. A first cut of a
// line still being generated leaves the line owed and changes nothing here
// (#493). Nor does an acknowledgement end the call of a customer who spoke over
// the last of the line (hearOutLocked) and has said more since: what they said
// then is still to be answered, or is the do-not-call request whose answer they
// are about to hear. Called on the session's goroutine, which an ending must not
// hold, so it runs on its own, as it does from the cap's timer.
func (a *callActions) onCutAcknowledged(cut Event) {
	isSpeakingAgain := cut.ackTurn != nil && a.session.hasWordsAfter(cut.ackTurn.seq)
	a.mu.Lock()
	if a.armed == nil || a.isSilentEnding || cut.Turn == 0 || cut.Turn <= a.armedInTurn {
		a.mu.Unlock()
		return
	}
	if a.finishedLineCutTurn == cut.Turn {
		a.finishedLineCutTurn = 0
		if a.interruptions < 2 {
			a.interruptions = 2
		}
		a.isLineOwed = false
		a.isLineSaidByRule = true
	}
	if !a.isLineSaidByRule || (a.isTailCut && isSpeakingAgain) {
		a.mu.Unlock()
		return
	}
	armed := a.armed
	a.armed = nil
	a.mu.Unlock()
	a.log.Info("the cut over the closing line was only an acknowledgement and the line counts as said; "+
		"running the armed action now", "turn", cut.Turn, "isByProvider", cut.IsByProvider)
	go armed()
}

// onSpeechDeclined ends the call of a customer who is being heard out and whose
// words, held until the line had played out, were only an acknowledgement
// (onPlaybackDone): the session declined them, so no response will. Not when
// anything else they said, before it or since, is still to be answered: the
// response to that ends the call (onHeardOut).
func (a *callActions) onSpeechDeclined() {
	a.mu.Lock()
	if !a.isHearingOutLocked() || a.session.hasWordsAfter(a.answeredThrough) {
		a.mu.Unlock()
		return
	}
	armed := a.armed
	a.armed = nil
	a.mu.Unlock()
	a.log.Info("the words over the last of the closing line were only an acknowledgement; running the armed action now")
	armed()
}

// interruptLocked counts a cut over the armed ending as an interruption and
// handles it as one (onBargeIn, rule D included). It reports the count and how long the cap
// has left. The final-sentence rule (A) is not applied here: it needs a line
// that finished generating, and onBargeIn applies it only to a cut of one.
// The caller holds mu.
func (a *callActions) interruptLocked() (count int, capIn time.Duration) {
	a.isLineSpoken = false
	a.isInterrupted = true
	a.audioTurnsAtInterrupt, _ = a.session.audioProgress()
	a.interruptions++
	count = a.interruptions
	if count >= 2 {
		a.isLineOwed = false
		a.isLineSaidByRule = true
	} else {
		graceCap := a.graceCap
		if graceCap <= 0 {
			graceCap = actionGraceCap
		}
		a.startCapLocked(graceCap)
	}
	return count, time.Until(a.capDue)
}

// logLaterInterruption logs rule D for the second interruption and each one
// after it, whichever side reported it and whether or not the line had
// finished generating. The first is logged by the case it fell in.
func (a *callActions) logLaterInterruption(count int, cut Event, capIn time.Duration) {
	switch {
	case count == 2:
		a.log.Info("a second interruption over the closing line; not asking for it again, cap not restarted",
			"interruptions", count, "unplayedMs", cut.Unplayed.Milliseconds(), "capInMs", capIn.Milliseconds(),
			"isGenerating", cut.IsGenerating, "isByProvider", cut.IsByProvider)
	case count > 2:
		a.log.Info("a further interruption over the closing line; cap still not restarted",
			"interruptions", count, "unplayedMs", cut.Unplayed.Milliseconds(), "capInMs", capIn.Milliseconds(),
			"isGenerating", cut.IsGenerating, "isByProvider", cut.IsByProvider)
	}
}

// campaignDeniedTools are the built-ins a campaign call never offers: a
// campaign call has no way to a person, and callbacks come only from leads.
var campaignDeniedTools = []string{"transfer_to_agent", "take_message"}

func (a *callActions) isCampaign() bool { return a.campaignID != "" }

// rescueCaller moves the caller to the number's fallback queue after a failed
// conversation.
func (a *callActions) rescueCaller() {
	if a.callerChannel == "" || a.fallbackQueue == nil || a.isCampaign() {
		a.session.Close(context.Background())
		return
	}
	queues, err := a.orchestrator.cfg.Catalog.Queues(context.Background())
	if err == nil {
		for _, queue := range queues {
			if queue.ID == *a.fallbackQueue {
				a.log.Info("rescuing the caller to the fallback queue", "queue", queue.Name)
				a.handOnCaller()
				if err := a.orchestrator.cfg.Switch.TransferToExtension(
					a.callerChannel, queue.ExtNumber, ""); isUnconfirmed(err) {
					// The conversation is over either way; the switch may
					// still move the caller when it recovers.
					a.log.Warn("rescue transfer sent and not confirmed; the switch may still run it", "error", err)
				} else if err != nil {
					a.log.Error("rescue transfer failed", "error", err)
				}
				break
			}
		}
	}
	a.session.Close(context.Background())
}

// markFinished tells the dialplan that this call ended because the bot decided
// it had, and not because the bot disappeared.
//
// The inbound script cannot tell those apart on its own: both look like a
// bridge that ended. Marked means the conversation reached its end, so hang
// up; unmarked means the bot vanished mid-call (the application restarts, the
// process dies, a provider drops), so find the caller a human.
//
// Only the closes that ARE a deliberate ending carry it. A transfer must not: if the
// transfer fails, the absence of this mark is what sends the caller to the
// fallback queue instead of dropping them, and that failure is likeliest at
// the moment the mark would be wrong.
func (a *callActions) markFinished(how string) {
	if a.callerChannel == "" {
		return
	}
	// The bot is about to close its leg, and a call an agent placed is
	// written by the human path, which reads the bot's tally from the agent's
	// channel. Before the mark, because it is what the dialplan acts on, and
	// before the leg goes, because this is the last moment the bot's time is
	// known.
	if a.recorder != nil && a.facts.isPlacedByAgent() {
		a.stampUnbackedClaims(a.recorder)
		a.stampBotSec(a.recorder)
	}
	a.stampChannel("aicc_bot_finished", how)
}

// handOnCaller puts the switch's teardown rule back before the caller leaves
// us for a queue: from there an agent's hangup ends the call.
func (a *callActions) handOnCaller() {
	if a.callerChannel == "" {
		return
	}
	if err := a.orchestrator.cfg.Switch.EndCallerWithTheirBridge(a.callerChannel); err != nil {
		a.log.Warn("could not restore the caller's teardown rule", "error", err)
	}
}

// stampChannel writes one variable onto the caller's channel.
//
// Some values are the model's own words (the summary and the reason of a
// transfer), and a model writes line breaks. A line break would end the
// command on the event socket, so the switch adapter refuses it; the stamp is
// flattened to one line here instead, so the agent still gets the summary.
func (a *callActions) stampChannel(name, value string) {
	value = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, value)
	if strings.TrimSpace(value) == "" {
		return
	}
	if err := a.orchestrator.cfg.Switch.SetVariable(a.callerChannel, name, value); err != nil {
		a.log.Warn("could not stamp the caller's channel", "variable", name, "error", err)
	}
}

func (a *callActions) refusalHint() string {
	if a.session != nil && a.session.cfg.Session.Language == "zh" {
		return "这个队列现在无法接听。请向来电者说明，并主动提出为他们留言。"
	}
	return "That queue cannot take the call right now. Explain that to the caller " +
		"and offer to take a message instead."
}

var errNoCallerChannel = errors.New(
	"the bot leg carried no caller channel header, so there is nothing to transfer")
