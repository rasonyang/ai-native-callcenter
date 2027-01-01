// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
	"github.com/rasonyang/ai-native-callcenter/internal/dayrange"
	"github.com/rasonyang/ai-native-callcenter/internal/store/queries"
)

// dialingNumberIndex is the partial unique index that allows one attempt in
// flight per number, across every campaign.
const dialingNumberIndex = "uq_campaign_attempts_dialing_number_e164"

// attemptFinisher is the finish routine of design 10 section 5.4. It runs
// inside a transaction somebody else owns (the CDR's, or its own), and says
// what it did so the owner can announce it once the transaction holds.
type attemptFinisher struct {
	// outer is the deployment's outer calling hours (AICC_OUTBOUND_HOURS); the
	// zero Range means none.
	outer dayrange.Range
	now   func() time.Time
	// judged is Store.LeadJudgeIntents and Store.LeadJudgeMinDuration: a CDR
	// that finishes a bot-only campaign call with one of these leads, or long
	// enough, marks its judgement owed. Empty and zero, the judge is off.
	judged campaign.LeadJudgeRule
}

func (s *Store) finisher() attemptFinisher {
	return attemptFinisher{outer: s.OutboundHours, now: time.Now, judged: campaign.LeadJudgeRule{
		Intents: s.LeadJudgeIntents, MinDuration: s.LeadJudgeMinDuration}}
}

// AttemptStore keeps the attempts of campaigns: the write-ahead row and the
// endings that have no CDR.
type AttemptStore struct {
	pool     *pgxpool.Pool
	q        *queries.Queries
	finish   attemptFinisher
	onFinish func(campaign.Finished)
	onFiled  func(Callback)
}

func (s *Store) Attempts() *AttemptStore {
	return &AttemptStore{pool: s.Pool, q: s.Queries, finish: s.finisher(), onFinish: s.OnAttemptFinished,
		onFiled: s.OnCallbackFiled}
}

// announce says what the finish routine did, once its transaction holds.
func (a *AttemptStore) announce(done *campaign.Finished, filed *Callback) {
	if done != nil && a.onFinish != nil {
		a.onFinish(*done)
	}
	announceFiled(a.onFiled, filed)
}

// announceFiled tells onFiled (Store.OnCallbackFiled) about a callback a
// campaign call filed; nothing when none was.
func announceFiled(onFiled func(Callback), filed *Callback) {
	if filed != nil && onFiled != nil {
		onFiled(*filed)
	}
}

// Begin is the write-ahead step (design 10 section 5.3): in one transaction it
// mints the call and leg ids, inserts the attempt as DIALING and takes the
// contact out of the due pool. Only after it returns may the call be placed.
//
// It returns ErrNumberInFlight when another attempt, in any campaign, is
// dialling the number, and ErrContactNotDialable when the contact is gone or
// no longer ACTIVE; in both cases nothing was written.
func (a *AttemptStore) Begin(ctx context.Context, contactID uuid.UUID, now time.Time) (campaign.Attempt, error) {
	var out campaign.Attempt
	err := txFor(ctx, a.pool, func(q *queries.Queries) error {
		claimed, err := q.ClaimContactForDial(ctx, contactID)
		if errors.Is(err, pgx.ErrNoRows) {
			return campaign.ErrContactNotDialable
		}
		if err != nil {
			return fmt.Errorf("claim contact: %w", err)
		}
		id, err := uuid.NewV7()
		if err != nil {
			return err
		}
		row, err := q.InsertCampaignAttempt(ctx, queries.InsertCampaignAttemptParams{
			ID: id, CampaignID: claimed.CampaignID, CampaignContactID: contactID,
			NumberE164: claimed.NumberE164, CallID: uuid.Must(uuid.NewV7()), LegID: uuid.Must(uuid.NewV7()),
			StartedAt: pgtype.Timestamptz{Time: now, Valid: true},
		})
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == dialingNumberIndex {
			return campaign.ErrNumberInFlight
		}
		if err != nil {
			return fmt.Errorf("insert attempt: %w", err)
		}
		out = attemptOf(row)
		return nil
	})
	return out, err
}

// SetJob records the Job-UUID the originate's bgapi returned.
func (a *AttemptStore) SetJob(ctx context.Context, callID uuid.UUID, jobID string) error {
	_, err := a.q.SetAttemptJob(ctx, queries.SetAttemptJobParams{CallID: callID, OriginateJobID: &jobID})
	return err
}

// SetLead records the lead a call concluded so far. The last write wins; its
// side effects run once, when the finish routine next runs on the attempt.
//
// A lead is accepted while the attempt is in flight, and after it was finished
// early (a restart's reconciliation, a recorded placement failure) as long as
// the ledger holds no CDR for the call other than a placement failure: the
// call may in fact be live (a late leg re-armed after a restart), and the real
// CDR that comes later revises the attempt and runs the lead's side effects.
// It reports false when the attempt is gone or the call already has its real
// CDR (the lead would never be applied).
//
// The attempt lock orders this against InsertCDR, which inserts the CDR and
// then locks the attempt: whichever takes the lock first, the CDR check (a
// statement of its own, after the lock) sees every CDR committed before it, so
// an accepted lead is always read by the finish routine that follows.
func (a *AttemptStore) SetLead(ctx context.Context, callID uuid.UUID, intent campaign.LeadIntent, notes string) (bool, error) {
	if !intent.IsValid() {
		return false, fmt.Errorf("campaign: %q is not a lead intent", intent)
	}
	var ok bool
	err := txFor(ctx, a.pool, func(q *queries.Queries) error {
		att, err := q.LockAttemptByCall(ctx, callID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if att.State != string(campaign.AttemptDialing) {
			isFinal, err := q.CallHasRealCDR(ctx, callID)
			if err != nil {
				return err
			}
			if isFinal {
				return nil
			}
		}
		n, err := q.SetAttemptLead(ctx, queries.SetAttemptLeadParams{
			ID: att.ID, LeadIntent: textPtr(string(intent)), LeadNotes: &notes,
		})
		ok = n > 0
		return err
	})
	return ok && err == nil, err
}

func (a *AttemptStore) Get(ctx context.Context, callID uuid.UUID) (campaign.Attempt, error) {
	row, err := a.q.GetAttemptByCall(ctx, callID)
	if errors.Is(err, pgx.ErrNoRows) {
		return campaign.Attempt{}, campaign.ErrNoAttempt
	}
	if err != nil {
		return campaign.Attempt{}, err
	}
	return attemptOf(row), nil
}

// Finish ends an attempt that has no CDR: a synchronous dial error, an
// originate that never made a channel, a restart's reconciliation. It runs the
// finish routine in a transaction of its own, then announces it.
//
// An attempt that is no longer DIALING is left alone and (nil, nil) comes
// back: a CDR got there first, and the ledger knows more than a caller that
// had to guess.
func (a *AttemptStore) Finish(ctx context.Context, callID uuid.UUID, e campaign.Ending) (*campaign.Finished, error) {
	var done *campaign.Finished
	var filed *Callback
	err := txFor(ctx, a.pool, func(q *queries.Queries) error {
		att, err := q.LockAttemptByCall(ctx, callID)
		if errors.Is(err, pgx.ErrNoRows) {
			return campaign.ErrNoAttempt
		}
		if err != nil {
			return err
		}
		if att.State != string(campaign.AttemptDialing) {
			return nil
		}
		done, filed, err = a.finish.apply(ctx, q, att, e)
		return err
	})
	if err == nil {
		a.announce(done, filed)
	}
	return done, err
}

// Void deletes an attempt that was never dialled (the DID's line limit was
// reached): nothing is counted and the contact is due again at once.
func (a *AttemptStore) Void(ctx context.Context, callID uuid.UUID, now time.Time) error {
	return txFor(ctx, a.pool, func(q *queries.Queries) error {
		contactID, err := q.DeleteDialingAttempt(ctx, callID)
		if errors.Is(err, pgx.ErrNoRows) {
			return campaign.ErrNoAttempt
		}
		if err != nil {
			return err
		}
		_, err = q.MakeContactDue(ctx, queries.MakeContactDueParams{
			ID: contactID, NextAttemptAt: pgtype.Timestamptz{Time: now, Valid: true},
		})
		return err
	})
}

// fromCDR runs the finish routine for a CDR that was just written, when an
// attempt carries its call id. It is the caller's transaction.
func (f attemptFinisher) fromCDR(ctx context.Context, q *queries.Queries, cdr CDR) (*campaign.Finished, *Callback, error) {
	att, err := q.LockAttemptByCall(ctx, cdr.CallID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("lock attempt: %w", err)
	}
	// The judgement of the call becomes owed before the finish routine runs, so
	// the routine already sees it PENDING and leaves the lead's callback to the
	// verdict (leadSideEffects). A call the deployment does not judge (a
	// lead it does not list, shorter than the minimum duration) is finished as
	// with the judge off. The declared lead and the duration are two triggers
	// of one judgement: the single OweLeadJudgement, and a call whose attempt
	// already holds a judgement (a revised CDR) is never owed another.
	isOwed := false
	if att.DeclaredLeadIntent == nil && isJudgedCall(cdr) &&
		f.judged.IsOwed(campaign.LeadIntent(deref(att.LeadIntent)), cdr.BillSec) {
		owed, err := q.OweLeadJudgement(ctx, queries.OweLeadJudgementParams{
			ID: att.ID, DeadlineSec: int32(campaign.LeadJudgeDeadline / time.Second),
		})
		if err != nil {
			return nil, nil, fmt.Errorf("owe the lead's judgement: %w", err)
		}
		att, isOwed = owed, true
	}
	done, filed, err := f.apply(ctx, q, att, endingFromCDR(cdr))
	if done != nil && isOwed {
		done.IsLeadJudgementOwed = true
		done.DeclaredLeadIntent = campaign.LeadIntent(deref(att.DeclaredLeadIntent))
	}
	return done, filed, err
}

// isJudgedCall reports whether a CDR is of a call whose lead a text model
// reads (design 10 section 11.1): answered, more than a placement failure, and
// handled by the bot alone. A call that reached a queue or an agent, or on
// which an agent talked, was handed to a person and is not judged.
func isJudgedCall(cdr CDR) bool {
	if isPlacement, _ := cdr.Tech["isPlacementFailure"].(bool); isPlacement {
		return false
	}
	if cdr.AnsweredAt.IsZero() && cdr.Status != CDRStatusAnswered {
		return false
	}
	if cdr.QueueID != nil || cdr.PrimaryAgentID != nil || len(cdr.AgentIDs) > 0 || cdr.TalkSec > 0 {
		return false
	}
	hasBot := cdr.BotSec > 0
	for _, leg := range cdr.Legs {
		switch leg.Kind {
		case "QUEUE", "AGENT":
			return false
		case "BOT":
			hasBot = true
		}
	}
	return hasBot
}

// CDRUserDataMachineKind is the CDR's userData key that carries the bot's mark
// that a machine answered the call, with its kind (VOICEMAIL, CALL_ASSISTANT,
// CARRIER_ANNOUNCEMENT, CUSTOMER_PLAYING_ASSISTANT); absent when the call was
// not marked.
const CDRUserDataMachineKind = "botMachineKind"

// CDRUserDataBotOpening is the CDR's userData key that carries what became of
// the bot's opening line (campaign.BotOpening); absent when it is not known.
const CDRUserDataBotOpening = "botOpening"

// endingFromCDR reads how a campaign call went off the ledger row.
func endingFromCDR(cdr CDR) campaign.Ending {
	end := campaign.CallEnd{
		CallID:      cdr.CallID,
		HangupCause: cdr.HangupCause,
		IsAnswered:  !cdr.AnsweredAt.IsZero() || cdr.Status == CDRStatusAnswered,
		IsFailed:    cdr.Status == CDRStatusFailed,
		HasBot:      cdr.BotSec > 0,
	}
	for _, leg := range cdr.Legs {
		if leg.Kind == "BOT" {
			end.HasBot = true
		}
	}
	end.BotReason, _ = cdr.UserData["botReason"].(string)
	// The bot's mark that a machine answered (#664). A record with none, a
	// session a restart lost included, is classified as it always was.
	end.MachineKind, _ = cdr.UserData[CDRUserDataMachineKind].(string)
	if v, ok := cdr.Tech["isPlacementFailure"].(bool); ok {
		end.IsPlacementFailure = v
	}
	end.SIPStatus = techInt(cdr.Tech[CDRTechSIPStatus])
	if v, ok := cdr.Tech[CDRTechRingStartedAt].(string); ok && v != "" {
		end.HasRingProgress = true
	}
	end.EndedBy, _ = cdr.Tech[CDRTechEndedBy].(string)
	// userData is the caller's business data too, which may hold any value
	// under the key on a call the bot said nothing of.
	s, _ := cdr.UserData[CDRUserDataBotOpening].(string)
	botOpening := campaign.BotOpening(s)
	if !botOpening.IsValid() {
		botOpening = ""
	}
	// A campaign call never reaches an agent (design 10 section 10), so the
	// CDR's TalkSec (agent talk time) is zero; the customer's conversation
	// is the time with the bot, BotSec. Summing both keeps the figure right
	// should a call ever carry agent talk time too.
	return campaign.Ending{
		Outcome:     campaign.Classify(end),
		HangupCause: cdr.HangupCause,
		SIPStatus:   end.SIPStatus,
		TalkSec:     cdr.BotSec + cdr.TalkSec,
		EndedBy:     campaign.EndedBy(end.EndedBy),
		BotOpening:  botOpening,
		EndedAt:     cdr.EndedAt,
	}
}

// techInt reads a JSON number out of the CDR's tech, which holds a Go int on
// the in-memory row and a float64 on one read back from jsonb. Anything else
// is 0.
func techInt(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	case json.Number:
		i, err := n.Int64()
		if err != nil {
			return 0
		}
		return int(i)
	}
	return 0
}

// apply is the finish routine (design 10 section 5.4) on a locked attempt.
//
// Idempotency. The attempt row is the ledger of what this call has cost its
// contact: its outcome says which budget it was charged to. Finishing it a
// second time (a fuller CDR replaces the first) first hands that cost back,
// then charges the new outcome, so a call is counted once however many
// revisions it goes through; and a revision that changes nothing writes
// nothing and announces nothing. Everything runs under the locks on the
// attempt and the contact, so two writers for one call take turns.
//
// The contact's fate (status, next_attempt_at, last_outcome) follows only its
// latest attempt: a revision of an older one moves the counters and nothing
// else. A contact that is on the do-not-call list stays there.
//
// A call marked as answered by a machine whose attempt holds a HIGH or MEDIUM
// lead is ANSWERED (#664): a customer who showed interest is never dialled
// again. The lead guard refuses such a lead after the mark, so the attempt
// recorded it before. The lead the flow declared counts as much as what a
// verdict left of it, so a record revised after a verdict lowered the lead
// does not reopen the contact. It is decided here, where the attempt's lead is
// read, before anything is counted or stored; Classify reads CDR facts only.
//
// The callback the lead filed comes back too; nil when it filed none.
func (f attemptFinisher) apply(ctx context.Context, q *queries.Queries, att queries.CampaignAttempt, e campaign.Ending) (*campaign.Finished, *Callback, error) {
	if !e.Outcome.IsValid() {
		return nil, nil, fmt.Errorf("campaign: %q is not an outcome", e.Outcome)
	}
	lead := campaign.LeadIntent(deref(att.LeadIntent))
	if e.Outcome == campaign.OutcomeMachineAnswered &&
		(isInterest(lead) || isInterest(campaign.LeadIntent(deref(att.DeclaredLeadIntent)))) {
		e.Outcome = campaign.OutcomeAnswered
	}
	isRevision := att.State == string(campaign.AttemptFinished)
	sipStatus := sipStatusOrNil(e.SIPStatus)
	if isRevision && att.Outcome != nil && campaign.Outcome(*att.Outcome) == e.Outcome &&
		deref(att.HangupCause) == e.HangupCause && int(derefInt(att.TalkSec)) == e.TalkSec &&
		derefInt(att.SIPStatus) == derefInt(sipStatus) && deref(att.EndedBy) == string(e.EndedBy) &&
		deref(att.BotOpening) == string(e.BotOpening) {
		return nil, nil, nil
	}
	endedAt := e.EndedAt
	if endedAt.IsZero() {
		endedAt = f.now()
	}

	contact, err := q.LockCampaignContact(ctx, att.CampaignContactID)
	if err != nil {
		return nil, nil, fmt.Errorf("lock contact: %w", err)
	}
	camRow, err := q.GetCampaign(ctx, att.CampaignID)
	if err != nil {
		return nil, nil, fmt.Errorf("get campaign: %w", err)
	}
	cam, err := campaignOfGet(camRow)
	if err != nil {
		return nil, nil, err
	}

	counters := campaign.Counters{Attempts: int(contact.Attempts), SystemFailures: int(contact.SystemFailures)}
	if isRevision && att.Outcome != nil {
		counters = counters.Remove(campaign.Outcome(*att.Outcome))
	}
	counters = counters.Add(e.Outcome)

	talk := int32(e.TalkSec)
	cause := textPtr(e.HangupCause)
	// The stored finished_at is never earlier than started_at, which is the
	// application's clock while endedAt is the switch's (#704); the contact's
	// schedule below is still measured from endedAt, the ending as it happened.
	if err := q.FinishCampaignAttempt(ctx, queries.FinishCampaignAttemptParams{
		ID: att.ID, Outcome: textPtr(string(e.Outcome)), HangupCause: cause, TalkSec: &talk,
		IsTouched: campaign.IsTouched(e.Outcome), FinishedAt: pgtype.Timestamptz{Time: endedAt, Valid: true},
		SIPStatus: sipStatus, EndedBy: textPtr(string(e.EndedBy)), BotOpening: textPtr(string(e.BotOpening)),
	}); err != nil {
		return nil, nil, fmt.Errorf("finish attempt: %w", err)
	}

	filed, err := leadSideEffects(ctx, q, att, cam, lead)
	if err != nil {
		return nil, nil, err
	}

	isLatest, err := q.AttemptIsLatest(ctx, att.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("is latest attempt: %w", err)
	}
	done := &campaign.Finished{
		CampaignID: att.CampaignID, ContactID: att.CampaignContactID, AttemptID: att.ID,
		CallID: att.CallID, Outcome: e.Outcome, HangupCause: e.HangupCause, IsRevision: isRevision,
		ContactStatus: campaign.ContactStatus(contact.Status), NextAttemptAt: timeOrNil(contact.NextAttemptAt),
	}
	if isRevision {
		done.PreviousOutcome = campaign.Outcome(deref(att.Outcome))
	}
	if isLatest != nil && !*isLatest {
		done.NextAttemptAt = timeOrNil(contact.NextAttemptAt)
		return done, filed, q.AdjustCampaignContactCounters(ctx, queries.AdjustCampaignContactCountersParams{
			ID: contact.ID, Attempts: int32(counters.Attempts), SystemFailures: int32(counters.SystemFailures),
		})
	}

	sched, err := campaign.NewSchedule(cam.TimeZone, deref(contact.TimeZone), cam.CallingWindow, f.outer)
	if err != nil {
		// A zone the validation already accepted cannot fail to load; if it
		// does, no window is applied rather than no retry being scheduled.
		slog.Warn("campaign schedule could not be built; the retry ignores the calling window",
			"campaignId", cam.ID, "contactId", contact.ID, "error", err)
		sched = campaign.Schedule{}
	}
	settled := campaign.Settle(cam.RetryPolicy, counters, e.Outcome, lead, endedAt, sched)
	if contact.Status == string(campaign.ContactDoNotCall) {
		settled = campaign.Settlement{Status: campaign.ContactDoNotCall, Reason: campaign.SettleContactOnDNC}
	}

	var leadIntent, leadNotes *string
	if lead != "" {
		leadIntent = textPtr(string(lead))
		notes := deref(att.LeadNotes)
		leadNotes = &notes
	}
	var next, retry pgtype.Timestamptz
	if settled.NextAttemptAt != nil {
		next = pgtype.Timestamptz{Time: *settled.NextAttemptAt, Valid: true}
	}
	if settled.RetryAt != nil {
		retry = pgtype.Timestamptz{Time: *settled.RetryAt, Valid: true}
	}
	if err := q.SettleCampaignContact(ctx, queries.SettleCampaignContactParams{
		ID: contact.ID, Attempts: int32(counters.Attempts), SystemFailures: int32(counters.SystemFailures),
		Status: string(settled.Status), NextAttemptAt: next, RetryAt: retry, LastOutcome: textPtr(string(e.Outcome)),
		LastAttemptID: att.ID, LastCallID: att.CallID,
		LeadIntent: leadIntent, LeadNotes: leadNotes,
	}); err != nil {
		return nil, nil, fmt.Errorf("settle contact: %w", err)
	}
	done.ContactStatus = settled.Status
	done.NextAttemptAt = settled.NextAttemptAt
	done.SettleReason = settled.Reason
	return done, filed, nil
}

// isInterest reports whether a lead is a customer's interest, HIGH or MEDIUM.
func isInterest(l campaign.LeadIntent) bool {
	return l == campaign.LeadHigh || l == campaign.LeadMedium
}

// leadSideEffects applies what the call concluded: a DO_NOT_CALL goes on the
// list, a lead the campaign calls back (CallbackLeadIntents, as it is now)
// files one callback. Both are idempotent, because a revised CDR runs the
// routine again for the same attempt.
//
// While a text model is still to judge the lead (PENDING) nothing is filed: the
// callback waits for the verdict, and the lead it leaves decides
// (settleJudgedLead), NOT_JUDGED at the deadline included.
//
// The callback comes back when this run filed it, for the transaction's owner
// to announce.
func leadSideEffects(ctx context.Context, q *queries.Queries, att queries.CampaignAttempt, cam campaign.Campaign, lead campaign.LeadIntent) (*Callback, error) {
	switch {
	case lead == campaign.LeadDoNotCall:
		callID := att.CallID
		if _, err := q.InsertDNCNumber(ctx, queries.InsertDNCNumberParams{
			NumberE164: att.NumberE164, Source: DNCSourceConversation, CallID: &callID,
		}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("file do-not-call: %w", err)
		}
	case slices.Contains(cam.CallbackLeadIntents, lead):
		if campaign.LeadVerdict(deref(att.LeadVerdict)) == campaign.VerdictPending {
			return nil, nil
		}
		id, err := uuid.NewV7()
		if err != nil {
			return nil, err
		}
		row, err := q.InsertCallbackForCall(ctx, queries.InsertCallbackForCallParams{
			ID: id, CallID: att.CallID, QueueID: cam.FollowUpQueueID,
			PhoneNumber: att.NumberE164, Message: deref(att.LeadNotes),
			LeadIntent: textPtr(string(lead)),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil // the call filed its callback before
		}
		if err != nil {
			return nil, fmt.Errorf("file callback: %w", err)
		}
		filed := callbackFromRow(row)
		return &filed, nil
	}
	return nil, nil
}

func attemptOf(r queries.CampaignAttempt) campaign.Attempt {
	return campaign.Attempt{
		ID: r.ID, CampaignID: r.CampaignID, ContactID: r.CampaignContactID, Number: r.NumberE164,
		CallID: r.CallID, LegID: r.LegID, OriginateJobID: deref(r.OriginateJobID),
		State: campaign.AttemptState(r.State), Outcome: campaign.Outcome(deref(r.Outcome)),
		HangupCause: deref(r.HangupCause), SIPStatus: int(derefInt(r.SIPStatus)),
		TalkSec: int(derefInt(r.TalkSec)), EndedBy: campaign.EndedBy(deref(r.EndedBy)),
		BotOpening: campaign.BotOpening(deref(r.BotOpening)), IsTouched: r.IsTouched, IsTestNumber: r.IsTestNumber,
		LeadIntent: campaign.LeadIntent(deref(r.LeadIntent)), LeadNotes: deref(r.LeadNotes),
		DeclaredLeadIntent: campaign.LeadIntent(deref(r.DeclaredLeadIntent)),
		LeadVerdict:        campaign.LeadVerdict(deref(r.LeadVerdict)),
		LeadVerdictReason:  deref(r.LeadVerdictReason),
		LeadVerdictCause:   campaign.LeadVerdictCause(deref(r.LeadVerdictCause)),
		StartedAt:          r.StartedAt.Time, FinishedAt: timeOrNil(r.FinishedAt),
	}
}

func textPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// sipStatusOrNil is the attempt's sip_status for a status: NULL for none, and
// for a number that is no SIP final or provisional status (the column's CHECK
// holds 100 to 699).
func sipStatusOrNil(status int) *int32 {
	if status < 100 || status > 699 {
		return nil
	}
	n := int32(status)
	return &n
}

func derefInt(n *int32) int32 {
	if n == nil {
		return 0
	}
	return *n
}
