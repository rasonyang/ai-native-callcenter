// SPDX-License-Identifier: Apache-2.0

package outbound

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/esl"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
)

// What a restart, or an ESL link that dropped and came back, does to calls in
// flight.
//
// Everything this package knows about a leg waiting for its answer is in
// memory, and the bot is in-process. The switch outlives both, so on every
// connect the channels it holds are read (telephony.AdoptLiveChannels) and
// each one of ours is given the only ending that is true to it:
//
//   - still ringing, placed by us, window not spent: arm again, for what is left
//     of the window counted from the channel's creation, not from now;
//   - still ringing, window spent: hang it up;
//   - answered while nobody was watching and still parked: hang it up, because
//     the person has been talking into silence and a bot arriving late is worse
//     than a clean goodbye;
//   - bridged to the bot gateway with no session behind it: hang it up, and the
//     bot's leg with it;
//   - anything else: not ours to decide, left alone.
//
// A leg the switch creates after the listing was read (CHANNEL_CREATE) is not
// listed, and after a restart nothing remembers it: an AI outbound leg that
// this process neither placed nor armed is ended by noteChannel (#573). A leg
// the listing armed is in pending, so that rule leaves it alone.
//
// Where something needed to re-arm cannot be recovered from the channel and
// the DID store, the leg is hung up rather than guessed at.

// ReconcileCause is the hangup cause on a leg that recovery ends because the
// application lost track of it: answered into silence, or bridged to a bot
// that no longer exists. It reaches the CDR's hangupCause (a free string), so
// the ledger tells these endings from a person hanging up. A leg whose window
// ran out while the application was away is ended with LateAnswerCause, the
// same word as for an answer that arrives too late.
const ReconcileCause = "RECOVERY_ON_TIMER_EXPIRE"

const (
	// reconcileWait is how long a request waits for the first reconcile before
	// being refused. Long enough to cover a normal start; short enough that an
	// HTTP client gets an answer rather than a hang.
	reconcileWait = 10 * time.Second

	// botSessionGrace is how long a bot leg may exist before the absence of a
	// session behind it means anything: the session is opened when the bot
	// leg's INVITE arrives, a moment before the switch bridges to it.
	botSessionGrace = 5 * time.Second

	// recentFor is how long a decision about a channel is remembered so that a
	// second pass does not make it again.
	recentFor = 30 * time.Second
)

// ErrNotReady means the first reconciliation with the switch has not finished,
// so the service does not yet know which calls are already in flight and will
// not start another.
var ErrNotReady = errors.New("outbound: the switch is still being reconciled")

// HoldUntilReconciled closes the admission gate: Dial and DialAI wait for
// MarkReconciled. Called once, before the service is used.
//
// Only the first reconcile gates. A reconnect keeps the process's memory, so
// the legs it placed are still known and are recognised by reconcile (armed or
// still being placed), and refusing calls for the length of a reconnect would
// turn a blip in the link into an outage of the API. The switch commands of a
// dial fail on their own while the link is down.
func (s *Service) HoldUntilReconciled() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ready == nil {
		s.ready = make(chan struct{})
	}
}

// MarkReconciled opens the gate. Idempotent.
func (s *Service) MarkReconciled() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ready == nil || s.isReady {
		return
	}
	s.isReady = true
	close(s.ready)
}

// Reconciled returns a channel that is closed once the first reconciliation
// has finished (at once when the service was never gated). The dialer waits on
// it before it admits anything or settles the attempts a restart left behind.
func (s *Service) Reconciled() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ready == nil || s.isReady {
		c := make(chan struct{})
		close(c)
		return c
	}
	return s.ready
}

// awaitReconciled blocks until the gate is open, the request is cancelled, or
// the wait is spent.
func (s *Service) awaitReconciled(ctx context.Context) error {
	s.mu.Lock()
	ready := s.ready
	s.mu.Unlock()
	if ready == nil {
		return nil
	}
	select {
	case <-ready:
		return nil
	default:
	}
	wait := s.readyWait
	if wait <= 0 {
		wait = reconcileWait
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ready:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ErrNotReady
	}
}

// SetBotAbandoner says how to tell the call registry that a bot call's
// session is gone, so its CDR is written by the telephony path instead.
// Set before the service is used.
func (s *Service) SetBotAbandoner(fn func(uuid.UUID)) { s.abandonBot = fn }

// RecoveryReport counts what Recover did, by class.
type RecoveryReport struct {
	// Held: legs this process already holds; left exactly as they are.
	Held int
	// Rearmed: ringing legs armed again.
	Rearmed int
	// WindowSpent: ringing legs whose window ran out while we were away.
	WindowSpent int
	// AnsweredParked: legs answered into silence.
	AnsweredParked int
	// OrphanedBot: customer legs bridged to a bot with no session, whose
	// hangup the switch confirmed.
	OrphanedBot int
	// Unrecoverable: legs of ours that could not be re-armed.
	Unrecoverable int
	// Resumed: legs answered while the link was down whose held continuation
	// was run now, inside its window.
	Resumed int
	// Left: channels that were not for recovery to decide about, or not yet.
	Left int
}

// Recover applies the classes above to the channels the switch holds.
// hasBotSession says whether an in-process bot conversation exists for a call.
//
// isColdStart is true for the first reconcile after the process started and
// false for any later pass. Only the cold pass initiates ending a call for want
// of a bot session (immediately for bridges past botSessionGrace, or after
// that grace on a second look for bridges younger than it or of unknown age).
// A leg it listed and could not read is not settled by it: the first later pass
// that sees that leg's call whole judges it the same way. Otherwise a later
// pass only finishes an ending that is due and was not confirmed. By then other
// sessions have opened, a session that ended hangs its own leg up over SIP, and
// the lists read here are not atomic with a session opening.
//
// It is idempotent: a leg it armed is held on the next pass, a leg it ended is
// remembered for a while in case the switch still lists it, and a channel the
// live process already tracks is never touched.
func (s *Service) Recover(ctx context.Context, live []telephony.LiveChannel,
	hasBotSession func(uuid.UUID) bool, isColdStart bool) RecoveryReport {

	hasBot := func(id uuid.UUID) bool { return hasBotSession != nil && hasBotSession(id) }
	// When the pass returned: the ReadAge of its channels counts back from here.
	returnedAt := s.now()
	s.rebuildLines(live)

	var rep RecoveryReport
	unread, unreadPeer := map[string]bool{}, map[string]string{}
	for _, ch := range live {
		if ctx.Err() != nil {
			return rep
		}
		if ch.IsUnread {
			unread[ch.ChannelID] = true
			rep.Left++
			continue
		}
		unreadPeer[ch.ChannelID] = ch.UnreadPeerID
		if ch.IsBotLeg {
			rep.Left++ // ended with its customer leg, if it comes to that
			continue
		}

		// A customer leg on a bot with nobody behind it.
		if ch.PeerChannelID != "" && ch.PeerIsBotLeg {
			if !isColdStart && !s.takeUnread(ch.ChannelID, ch.PeerChannelID) {
				if !s.settleHeldBot(ch, hasBot, &rep) {
					rep.Left++
				}
				continue
			}
			if hasBot(ch.CallID) {
				rep.Left++
				continue
			}
			if !ch.IsBridgeAgeKnown {
				s.log.Warn("recovery: cannot tell how long the bot bridge has existed; checking again after grace",
					"channelId", ch.ChannelID, "callId", ch.CallID)
				s.holdBotCall(ch, botSessionGrace, hasBot)
				rep.Left++
				continue
			}
			if ch.BridgeAge < botSessionGrace {
				s.holdBotCall(ch, botSessionGrace-ch.BridgeAge, hasBot)
				rep.Held++
				continue
			}
			// Past the grace: the second look is now.
			if s.settleDueHeldBot(s.holdBotCall(ch, 0, hasBot), hasBot) {
				rep.OrphanedBot++
			} else {
				rep.Left++
			}
			continue
		}
		if ch.PeerChannelID != "" {
			rep.Left++ // bridged to a person or another leg of ours
			continue
		}

		if !ch.IsAnswered {
			s.recoverRinging(ctx, ch, returnedAt, &rep)
			continue
		}

		// Answered and not bridged. Only a leg we originated waits in park.
		if ch.IsParked && !ch.IsInbound {
			s.recoverParked(ch, returnedAt, &rep)
			continue
		}
		rep.Left++
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if isColdStart {
		s.unread = unread
	} else {
		for id := range s.unread {
			if unread[id] {
				continue
			}
			delete(s.unread, id)
			// Read, but its call was not seen whole: the other leg could not
			// be read this time, and is now the one to wait for.
			if peerID := unreadPeer[id]; peerID != "" {
				s.unread[peerID] = true
			}
		}
	}
	return rep
}

// HasUnreadChannels reports whether a channel the cold pass could not read, or
// the other leg of its call, is still to be read. Until none is, another pass is
// needed, and it does not wait for a reconnect.
func (s *Service) HasUnreadChannels() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.unread) > 0
}

// MayBeLive reports whether a call may be up: this process holds it or is
// placing it, or a channel the switch had at the start is still unread, which
// may be any call's. The dialer settles no attempt while it is true. The unread
// channels are asked about first: a pass puts what it read on the books before
// it forgets that it was unread.
func (s *Service) MayBeLive(callID uuid.UUID) bool {
	return s.HasUnreadChannels() || s.IsPlacing(callID) || s.isLiveCall(callID)
}

// takeUnread reports whether the cold pass could not read one of a call's two
// legs, so that this pass is the first to see the call whole. It is true once:
// the pass that asked judges the call.
func (s *Service) takeUnread(customerLeg, botLeg string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	isFirst := s.unread[customerLeg] || s.unread[botLeg]
	delete(s.unread, customerLeg)
	delete(s.unread, botLeg)
	return isFirst
}

// heldBotCall is a bot call without a session that recovery is to end: at once
// when its bridge was past botSessionGrace on the pass that judged it, else
// (the bridge was younger, or its age could not be read) on a second look when
// the grace has passed. It is held until the ending is confirmed.
type heldBotCall struct {
	callID      uuid.UUID
	customerLeg string
	botLeg      string
	hasBot      func(uuid.UUID) bool
	dueAt       time.Time
	// isDue, inFlight, and timer are guarded by Service.mu.
	isDue    bool
	inFlight bool
	timer    stopper
}

// holdBotCall holds a bot call for a second look after wait. A wait of 0 sets no
// timer: the caller makes the first attempt itself.
//
// If aicc_bot_started is already on the customer leg while this process has no
// session for the call, the session that stamped it died with the old process.
// Hand the CDR over right here so a caller who hangs up before the second look
// still gets their row; a call without the marker may still open a session
// during the grace and needs no hand-over (without the marker the telephony
// path writes the row unless a session starts). Past the grace no session will
// come, marker or not.
func (s *Service) holdBotCall(ch telephony.LiveChannel, wait time.Duration, hasBot func(uuid.UUID) bool) *heldBotCall {
	if (ch.IsBotSessionStarted || wait == 0) && s.abandonBot != nil {
		s.abandonBot(ch.CallID)
	}
	h := &heldBotCall{
		callID:      ch.CallID,
		customerLeg: ch.ChannelID,
		botLeg:      ch.PeerChannelID,
		hasBot:      hasBot,
		dueAt:       s.now().Add(wait),
	}
	s.mu.Lock()
	if s.heldBots == nil {
		s.heldBots = map[string]*heldBotCall{}
	}
	s.heldBots[ch.ChannelID] = h
	if wait > 0 {
		h.timer = s.afterFunc(wait, func() { s.checkHeldBot(h) })
	}
	s.mu.Unlock()
	return h
}

// checkHeldBot is the second look once botSessionGrace has passed.
func (s *Service) checkHeldBot(h *heldBotCall) {
	s.settleDueHeldBot(h, h.hasBot)
}

// settleDueHeldBot runs one second-look attempt for a due held bot call,
// reporting whether it confirmed both kills and ended the call. It ends the
// call only if it still has no session and its caller is still mutually
// bridged to that bot leg. Any failed switch check or unconfirmed/unsent kill
// keeps the hold due and retries on a timer as well as on reconnect.
func (s *Service) settleDueHeldBot(h *heldBotCall, hasBot func(uuid.UUID) bool) bool {
	s.mu.Lock()
	if s.heldBots[h.customerLeg] != h {
		s.mu.Unlock()
		return false
	}
	h.isDue = true
	if h.inFlight {
		s.mu.Unlock()
		return false
	}
	h.inFlight = true
	s.mu.Unlock()

	if hasBot(h.callID) {
		s.finishHeldBot(h)
		return false
	}
	stillOnBot, err := s.sw.AreBridged(h.customerLeg, h.botLeg)
	if err != nil {
		s.log.Warn("recovery: could not check held bot call; will retry",
			"channelId", h.customerLeg, "callId", h.callID, "botChannelId", h.botLeg, "error", err)
		s.retryHeldBot(h)
		return false
	}
	if !stillOnBot {
		s.finishHeldBot(h)
		return false
	}
	// Asked again at the last moment before ending.
	if hasBot(h.callID) {
		s.finishHeldBot(h)
		return false
	}
	if s.endHeldBot(h) {
		s.finishHeldBot(h)
		return true
	}
	s.retryHeldBot(h)
	return false
}

// settleHeldBot resolves a held bot call on a reconnect once its grace has
// passed. It reports whether the call was ended here.
func (s *Service) settleHeldBot(ch telephony.LiveChannel, hasBot func(uuid.UUID) bool, rep *RecoveryReport) bool {
	s.mu.Lock()
	h := s.heldBots[ch.ChannelID]
	if h == nil || (!h.isDue && s.now().Before(h.dueAt)) {
		s.mu.Unlock()
		return false
	}
	s.mu.Unlock()

	if s.settleDueHeldBot(h, hasBot) {
		rep.OrphanedBot++
		return true
	}
	return false
}

func (s *Service) finishHeldBot(h *heldBotCall) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h.inFlight = false
	if s.heldBots[h.customerLeg] != h {
		return
	}
	delete(s.heldBots, h.customerLeg)
	if h.timer != nil {
		h.timer.Stop()
	}
}

func (s *Service) retryHeldBot(h *heldBotCall) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h.inFlight = false
	if s.heldBots[h.customerLeg] != h {
		return
	}
	if h.timer != nil {
		h.timer.Stop()
	}
	h.timer = s.afterFunc(botSessionGrace, func() { s.checkHeldBot(h) })
}

// endHeldBot hangs up a held bot call, customer leg first. Any dead session
// carrying aicc_bot_started was already handed over (AbandonBot) when the call
// was held, while a young bridge without that marker belongs to the telephony
// CDR path on its own (and keeping IsBotAbandoned false lets it fill flowId from
// the DID). It sends Hangup directly rather than through EndLeg/reap: an
// unconfirmed kill (esl.ErrTimeout) or unsent kill (esl.ErrDown) on the
// customer leg returns false before touching the bot leg, so the bot leg is
// never killed alone, no blind ChannelExists follow-up can later hang up a
// caller who moved on, and the retry loop keeps watching while the bridge
// remains. Once the customer's kill is confirmed, a later retry after a lost
// bot-leg kill sees the customer leg gone via AreBridged and drops the hold
// (ending the customer leg tears down its bridge on the switch).
func (s *Service) endHeldBot(h *heldBotCall) bool {
	s.log.Warn("recovery: customer leg is bridged to a bot that no longer exists; hanging up",
		"channelId", h.customerLeg, "callId", h.callID, "botChannelId", h.botLeg)
	if !s.killHeldLeg(h.customerLeg, h.callID, "a held bot call's customer leg") {
		return false
	}
	return s.killHeldLeg(h.botLeg, h.callID, "a held bot call's bot leg")
}

func (s *Service) killHeldLeg(channelID string, callID uuid.UUID, what string) bool {
	err := s.sw.Hangup(channelID, ReconcileCause)
	switch {
	case err == nil:
		return true
	case strings.Contains(err.Error(), "No such channel"):
		s.log.Info("hangup of "+what+": the leg was already gone",
			"channelId", channelID, "callId", callID, "cause", ReconcileCause)
		return true
	case errors.Is(err, esl.ErrTimeout):
		s.log.Warn("hangup of "+what+" sent and not confirmed; will re-check held bot call",
			"channelId", channelID, "callId", callID, "cause", ReconcileCause, "error", err)
		return false
	default:
		s.log.Error("hangup of "+what+" failed; will retry",
			"channelId", channelID, "callId", callID, "cause", ReconcileCause, "error", err)
		return false
	}
}

// recoverParked decides an originated leg that is answered and still parked.
//
// A parked leg has no originate holding it, so whatever this process still
// holds for it may run now, without waiting for the originate's +OK.
//
// If it holds what to do, the answer or the +OK was simply missed (an ESL
// blip), and the person has waited only as long as the blip. A leg whose
// answer was seen runs the rest, whatever the window says: it was in time. One
// never seen answering runs inside the window and is hung up past it. Without
// anything held, a leg whose continuation fired a moment ago is only parked
// because the bridge command is on its way; any other has nobody to bring the
// bot, and a clean hangup beats silence.
func (s *Service) recoverParked(ch telephony.LiveChannel, returnedAt time.Time, rep *RecoveryReport) {
	if leg := s.takePending(ch.ChannelID); leg != nil {
		if !leg.answeredAt.IsZero() {
			s.log.Info("recovery: leg was answered and its originate result was lost; running what was armed for it",
				"channelId", ch.ChannelID, "callId", ch.CallID)
			leg.cont.proceed()
			rep.Resumed++
			return
		}
		if s.now().Before(leg.expiresAt) {
			s.log.Info("recovery: leg was answered while the link was down; running what was armed for it",
				"channelId", ch.ChannelID, "callId", ch.CallID)
			s.markAnswered(ch.ChannelID)
			if leg.cont.onAnswer != nil {
				leg.cont.onAnswer()
			}
			leg.cont.proceed()
			rep.Resumed++
			return
		}
		s.log.Warn("recovery: leg was answered after its window; hanging up",
			"channelId", ch.ChannelID, "callId", ch.CallID, "cause", LateAnswerCause)
		s.reap(ch.ChannelID, LateAnswerCause)
		rep.WindowSpent++
		return
	}
	if s.wasJustAnswered(ch, returnedAt) {
		rep.Held++
		return
	}
	s.log.Warn("recovery: leg was answered while nobody was watching and is parked; hanging up",
		"channelId", ch.ChannelID, "callId", ch.CallID)
	s.reap(ch.ChannelID, ReconcileCause)
	rep.AnsweredParked++
}

func (s *Service) recoverRinging(ctx context.Context, ch telephony.LiveChannel, returnedAt time.Time, rep *RecoveryReport) {
	// The leg of an unconfirmed placement already recorded as failed, created
	// while the link was down: ended as noteChannel would have ended it, never
	// armed again (unconfirmed.go).
	s.mu.Lock()
	late, isLate := s.takeLateLegLocked(ch.ChannelID)
	s.mu.Unlock()
	if isLate {
		s.log.Warn("recovery: the switch created a leg after its placement was recorded as failed; hanging it up",
			"callId", late.callID, "channelId", ch.ChannelID, "cause", LateAnswerCause)
		s.reap(ch.ChannelID, LateAnswerCause)
		rep.WindowSpent++
		return
	}
	if ch.IsInbound || ch.PlacedBy == "" {
		rep.Left++ // not an originate of ours, or one an older build did not stamp
		return
	}
	// Held, or answered since the switch was read and its continuation run.
	if s.holdsLeg(ch.ChannelID) || s.wasJustAnswered(ch, returnedAt) {
		rep.Held++
		return
	}
	if !ch.IsAgeKnown {
		s.log.Warn("recovery: the switch did not give a time to measure the ringing leg's window from; hanging up",
			"channelId", ch.ChannelID, "callId", ch.CallID)
		s.reap(ch.ChannelID, ReconcileCause)
		rep.Unrecoverable++
		return
	}
	// Elapsed time is the switch's own (its clock now, minus its clock at the
	// channel's creation); only what is left is carried over to ours.
	left := s.cfg.AnswerWindow - ch.Age
	expiresAt := s.now().Add(left)
	if left <= 0 {
		s.log.Warn("recovery: ringing leg outlived its answer window; hanging up",
			"channelId", ch.ChannelID, "callId", ch.CallID, "cause", LateAnswerCause)
		s.reap(ch.ChannelID, LateAnswerCause)
		rep.WindowSpent++
		return
	}

	var cont continuation
	switch ch.PlacedBy {
	case telephony.PlacedByDialAI:
		did, err := s.findDID(ctx, ch.DID)
		if err != nil || ch.PlacedTo == "" || !isDialable(ch.PlacedTo) {
			s.log.Warn("recovery: cannot rebuild the bridge to the bot for a ringing leg; hanging up",
				"channelId", ch.ChannelID, "callId", ch.CallID, "did", ch.DID, "error", err)
			s.reap(ch.ChannelID, ReconcileCause)
			rep.Unrecoverable++
			return
		}
		language := ch.Language
		if language == "" {
			language = did.Language
		}
		cont = s.bridgeToBot(ch.CallID, ch.ChannelID, did.Number, language, ch.PlacedTo, did.IsRecordingEnabled, campaignRefOf(ch))
	case telephony.PlacedByDial:
		if !isDialable(ch.Destination) {
			s.log.Warn("recovery: click-to-dial leg has no destination to go on to; hanging up",
				"channelId", ch.ChannelID, "callId", ch.CallID)
			s.reap(ch.ChannelID, ReconcileCause)
			rep.Unrecoverable++
			return
		}
		cont = s.transferOnAnswer(ch.CallID, ch.ChannelID, ch.Destination)
	default:
		rep.Left++
		return
	}

	s.armUntil(ch.ChannelID, expiresAt, cont)
	s.log.Info("recovery: ringing leg re-armed for what is left of its answer window",
		"channelId", ch.ChannelID, "callId", ch.CallID, "placedBy", ch.PlacedBy,
		"remainingMs", expiresAt.Sub(s.now()).Milliseconds())
	rep.Rearmed++
}

// campaignRefOf reads the campaign attempt a recovered leg was placed for. A
// stamp that does not parse is no stamp: the call is then bridged as a single
// call, which only costs it the campaign's withheld tools.
func campaignRefOf(ch telephony.LiveChannel) campaignRef {
	campaignID, err1 := uuid.Parse(ch.CampaignID)
	attemptID, err2 := uuid.Parse(ch.AttemptID)
	if err1 != nil || err2 != nil {
		return campaignRef{}
	}
	return campaignRef{campaignID: campaignID, attemptID: attemptID}
}

// holdsLeg reports whether this process is already waiting on the channel or
// is in the middle of placing it.
func (s *Service) holdsLeg(channelID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pending[channelID] != nil || s.legJobs[channelID] != nil
}

// takePending removes and returns what is armed on a channel.
func (s *Service) takePending(channelID string) *pendingLeg {
	s.mu.Lock()
	defer s.mu.Unlock()
	leg := s.pending[channelID]
	delete(s.pending, channelID)
	return leg
}

func (s *Service) markAnswered(channelID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.noteAnswered(channelID)
}

// wasJustAnswered reports an answer this process saw a moment before the
// channel was read, or since. Asked only once nothing is left armed for the leg,
// it means the continuation ran: the leg was parked only because the bridge
// command was on its way.
func (s *Service) wasJustAnswered(ch telephony.LiveChannel, returnedAt time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	at, ok := s.answered[ch.ChannelID]
	return ok && returnedAt.Add(-ch.ReadAge).Sub(at) < recentFor
}

func (s *Service) noteAnswered(channelID string) {
	if s.answered == nil {
		s.answered = map[string]time.Time{}
	}
	s.answered[channelID] = s.now()
}

// reap hangs a channel up once: a second ask inside the memory window is a
// pass seeing a channel the switch has not finished clearing.
func (s *Service) reap(channelID, cause string) {
	s.mu.Lock()
	now := s.now()
	if at, ok := s.reaped[channelID]; ok && now.Sub(at) < recentFor {
		s.mu.Unlock()
		return
	}
	if s.reaped == nil {
		s.reaped = map[string]time.Time{}
	}
	for id, at := range s.reaped {
		if now.Sub(at) >= recentFor {
			delete(s.reaped, id)
		}
	}
	s.reaped[channelID] = now
	s.mu.Unlock()

	s.endLeg(telephony.LegEnding{ChannelID: channelID, Cause: cause, What: "a leg recovery ended"})
}
