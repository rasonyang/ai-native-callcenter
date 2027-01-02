// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/phonenum"
	"github.com/rasonyang/ai-native-callcenter/internal/recording"
	"github.com/rasonyang/ai-native-callcenter/internal/store/queries"
)

// LedgerStore persists what calls leave behind: the CDR, the transcript, the
// artifacts.
type LedgerStore struct {
	q *queries.Queries
	// pool is here for the writes that are not a single statement: a CDR and
	// the webhook deliveries it owes have to land together or not at all, and
	// a callback's attempt mark takes its call's outcome under a lock.
	pool *pgxpool.Pool
	// onCallbackSettled announces a callback whose attempt just ended; see
	// Store.OnCallbackSettled.
	onCallbackSettled func(Callback)
	// now is set by SetClock; nil is time.Now.
	now func() time.Time
	// attempts is the finish routine of the campaign attempt a CDR belongs to;
	// onAttemptFinished announces it once the CDR's transaction holds.
	attempts          attemptFinisher
	onAttemptFinished func(campaign.Finished)
	onCallbackFiled   func(Callback)
	// defaultCountryCode completes a national callee into cdrs.to_number_e164.
	defaultCountryCode string
}

func (s *Store) Ledger() *LedgerStore {
	return &LedgerStore{q: s.Queries, pool: s.Pool, onCallbackSettled: s.OnCallbackSettled,
		attempts: s.finisher(), onAttemptFinished: s.OnAttemptFinished,
		onCallbackFiled:    s.OnCallbackFiled,
		defaultCountryCode: s.DefaultCountryCode}
}

// The CDR tech keys of the carrier-facing leg of a call placed to an outside
// number (docs/openapi.json, CDR.tech). Both writers of a CDR use them, and the
// campaign outcome reads them back (endingFromCDR).
const (
	// CDRTechSIPStatus is the SIP status the far end ended the leg with, a
	// JSON number, present only when the switch reported one.
	CDRTechSIPStatus = "sipStatus"
	// CDRTechRingStartedAt is when the leg first sent a 180 or 183, present
	// only when it did.
	CDRTechRingStartedAt = "ringStartedAt"
	// CDRTechEndedBy is which side ended the leg, PEER or PLATFORM
	// (telephony.EndedBy), present only when the switch said.
	CDRTechEndedBy = "endedBy"
)

// FormatRingStartedAt is the wire form of tech.ringStartedAt: UTC RFC 3339
// with fractional seconds.
func FormatRingStartedAt(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

// CDR is one finished call. Field vocabulary follows the naming spec; the
// enum values are byte-identical to what the API serves.
type CDR struct {
	CallID     uuid.UUID `json:"callId"`
	StartedAt  time.Time `json:"startedAt"`
	AnsweredAt time.Time `json:"answeredAt,omitzero"` // zero when never answered
	EndedAt    time.Time `json:"endedAt"`

	CallType string `json:"callType"`
	Language string `json:"language,omitempty"`

	FromNumber string     `json:"fromNumber"`
	ToNumber   string     `json:"toNumber"`
	DID        string     `json:"did,omitempty"`
	FlowID     *uuid.UUID `json:"flowId,omitempty"`
	QueueID    *uuid.UUID `json:"queueId,omitempty"`
	// CampaignID is the campaign this call was placed for, from the attempt
	// that carries its call id; nil for every other call.
	CampaignID *uuid.UUID `json:"campaignId,omitempty"`
	// The lead the call's campaign attempt holds, read from that attempt like
	// CampaignID and never written with the row: empty on a call that is no
	// campaign's or recorded no lead. LeadIntent is the effective lead; the
	// other three are set only when a text model was owed to judge it (design
	// 10 section 11.1). A webhook delivery never says PENDING: one queued while
	// the verdict is awaited says NOT_JUDGED, which is what goes out if no
	// verdict lands in time.
	LeadIntent         campaign.LeadIntent  `json:"leadIntent,omitempty"`
	DeclaredLeadIntent campaign.LeadIntent  `json:"declaredLeadIntent,omitempty"`
	LeadVerdict        campaign.LeadVerdict `json:"leadVerdict,omitempty"`
	LeadVerdictReason  string               `json:"leadVerdictReason,omitempty"`
	// LeadVerdictCause is why LeadVerdict is NOT_JUDGED; empty otherwise and
	// on a verdict written before causes were recorded.
	LeadVerdictCause campaign.LeadVerdictCause `json:"leadVerdictCause,omitempty"`

	AgentIDs       []uuid.UUID `json:"agentIds,omitempty"`
	PrimaryAgentID *uuid.UUID  `json:"primaryAgentId,omitempty"`

	RingSec      int `json:"ringSec"`
	BotSec       int `json:"botSec"`
	QueueWaitSec int `json:"queueWaitSec"`
	TalkSec      int `json:"talkSec"`
	// BillSec is what the carrier bills: the leg facing the carrier answering
	// through to the end of the call, whoever did or did not take it. 0 between
	// two extensions.
	BillSec  int `json:"billSec"`
	TotalSec int `json:"totalSec"`

	Status       string `json:"status"`
	HangupCause  string `json:"hangupCause,omitempty"`
	MissedReason string `json:"missedReason,omitempty"` // empty when the call was not missed
	Disposition  string `json:"disposition,omitempty"`
	IsContained  bool   `json:"isContained"`
	HasRecording bool   `json:"hasRecording"`
	// IsRecordingStarted is that the switch announced RECORD_START for the
	// call, on a deployment with storage to keep it in. It is the one thing the ledger keeps about a recording that is not
	// stored; no wire carries it.
	IsRecordingStarted bool `json:"-"`
	// CallEndsByAt is set by a writer whose call was still up: the latest the
	// call ends, by the maximum the switch holds for it. Zero is a row whose
	// EndedAt is the call's end. MarkCallEnded brings it to the real end; no
	// wire carries it.
	CallEndsByAt time.Time `json:"-"`
	// RecordingState (RecordingState*) is derived when the row is read or
	// delivered, never written.
	RecordingState string `json:"recordingState"`
	// UnbackedClaims is what the bot told the caller it was doing, or had
	// done, in a turn with no tool call behind it: each kind once
	// (UnbackedClaim*), empty when it made none. Recording it does not change
	// IsContained (the bot may act on a claim while the call runs, #438); it
	// is there so that a conversation which reads as contained can be told
	// apart from one where the caller was promised something that never
	// happened.
	UnbackedClaims []string `json:"unbackedClaims,omitempty"`

	UserData map[string]any `json:"userData,omitempty"`
	Tech     map[string]any `json:"tech,omitempty"`
	Legs     []Leg          `json:"legs"`

	// WrapUp is the after-call work filed against this call: the requesting
	// agent's own on an agent's listing, the primary agent's (else the latest)
	// on everyone else's. Nil when nobody filed one. It is attached on read,
	// not written with the row, because it can be filed before the row exists.
	WrapUp *WrapUp `json:"wrapUp,omitempty"`
}

// WrapUp is one agent's after-call work for one call.
//
// The platform opens it when the call ends and the agent confirms it, so a
// finished call always has one and IsConfirmed is what separates a record
// somebody looked at from one still standing on its defaults. The label is
// captured at filing time, so the record survives later edits to the
// vocabulary.
type WrapUp struct {
	CallID           uuid.UUID `json:"callId"`
	AgentID          uuid.UUID `json:"agentId"`
	DispositionCode  string    `json:"dispositionCode"`
	DispositionLabel string    `json:"dispositionLabel"`
	Note             string    `json:"note"`
	IsConfirmed      bool      `json:"isConfirmed"`
	CreatedAt        time.Time `json:"createdAt"`

	// The AI draft, kept apart from what the agent files and kept after they
	// confirm. All three are absent until a draft exists. A draft that
	// suggests no disposition has DraftNote and DraftGeneratedAt and no
	// DraftDispositionCode.
	DraftDispositionCode string     `json:"draftDispositionCode,omitempty"`
	DraftNote            *string    `json:"draftNote,omitempty"`
	DraftGeneratedAt     *time.Time `json:"draftGeneratedAt,omitempty"`
}

// Leg is one hop of a call's journey, in order, for the detail view.
type Leg struct {
	Kind        string `json:"kind"` // TRUNK | DIALING | BOT | QUEUE | AGENT
	Label       string `json:"label"`
	DurationSec int    `json:"durationSec"`
	Note        string `json:"note,omitempty"`
}

// Where a call's recording is: the contract's RecordingState.
const (
	RecordingStateNone    = "NONE"
	RecordingStatePending = "PENDING"
	RecordingStateStored  = "STORED"
	RecordingStateFailed  = "FAILED"
)

// recordingWait is how long after a call ended a recording that is not stored
// still reads as on its way. A call that is still up has not ended, however
// long ago its row was written (CDR.CallEndsByAt). The spool sweep first touches a file 5 minutes
// after it was last written (telephony's spoolMinAge), so an ordinary retry
// finishes inside it.
const recordingWait = 10 * time.Minute

// callEnd is when the call of a row ended, or ends at the latest: the instant
// the wait for its recording counts from.
func callEnd(endedAt, callEndsByAt time.Time) time.Time {
	if !callEndsByAt.IsZero() {
		return callEndsByAt
	}
	return endedAt
}

// recordingStateAt derives a row's RecordingState as of now. A stored object
// always wins: the sweep goes on retrying after the wait is over.
func recordingStateAt(isStarted, hasRecording bool, endedAt, now time.Time) string {
	switch {
	case hasRecording:
		return RecordingStateStored
	case !isStarted:
		return RecordingStateNone
	case now.Sub(endedAt) <= recordingWait:
		return RecordingStatePending
	}
	return RecordingStateFailed
}

// CDR statuses.
const (
	CDRStatusAnswered = "ANSWERED"
	CDRStatusNoAnswer = "NO_ANSWER"
	CDRStatusBusy     = "BUSY"
	CDRStatusFailed   = "FAILED"
)

// What a bot can claim without a tool call behind it: the whole vocabulary of
// cdrs.unbacked_claims, held to the contract's UnbackedClaim enum by
// TestEveryUnbackedClaimIsOneTheContractNames and to the column's CHECK by
// TestTheUnbackedClaimsColumnTakesTheWholeVocabulary.
const (
	// UnbackedClaimTransfer: transferring or connecting the caller.
	UnbackedClaimTransfer = "TRANSFER"
	// UnbackedClaimLookup: looking something up or checking it.
	UnbackedClaimLookup = "LOOKUP"
	// UnbackedClaimMessage: a message or callback request saved.
	UnbackedClaimMessage = "MESSAGE"
	// UnbackedClaimFarewell: a goodbye while nothing was ending the call.
	UnbackedClaimFarewell = "FAREWELL"
)

// UnbackedClaims is that vocabulary in full.
var UnbackedClaims = []string{
	UnbackedClaimTransfer, UnbackedClaimLookup, UnbackedClaimMessage, UnbackedClaimFarewell,
}

// InsertCDR writes the ledger row, or replaces one that saw less of the call.
//
// Retirement runs from more than one place, so a second write for the same
// call has to be safe. What the two rows say goes before their endings: the
// row of a call handed on never stands against the final one (#1042,
// ledger.sql).
func (l *LedgerStore) InsertCDR(ctx context.Context, cdr CDR) error {
	userData, err := marshalOr(cdr.UserData, "{}")
	if err != nil {
		return fmt.Errorf("encode userData: %w", err)
	}
	tech, err := marshalOr(cdr.Tech, "{}")
	if err != nil {
		return fmt.Errorf("encode tech: %w", err)
	}
	legs, err := marshalOr(cdr.Legs, "[]")
	if err != nil {
		return fmt.Errorf("encode legs: %w", err)
	}

	var missed *string
	if cdr.MissedReason != "" {
		missed = &cdr.MissedReason
	}
	agentIDs := cdr.AgentIDs
	if agentIDs == nil {
		agentIDs = []uuid.UUID{}
	}
	unbackedClaims := cdr.UnbackedClaims
	if unbackedClaims == nil {
		unbackedClaims = []string{}
	}

	// The callee in canonical form, for an outbound call that has one: what the
	// daily dial cap counts an ad-hoc call by. NULL when the dialled string does
	// not canonicalise, and for every other kind of call.
	var calleeE164 *string
	if cdr.CallType == "OUTBOUND" {
		if n, err := phonenum.Canonical(cdr.ToNumber, l.defaultCountryCode); err == nil {
			calleeE164 = &n
		}
	}

	params := queries.InsertCDRParams{
		CallID:         cdr.CallID,
		StartedAt:      stamp(cdr.StartedAt),
		AnsweredAt:     stamp(cdr.AnsweredAt),
		EndedAt:        stamp(cdr.EndedAt),
		CallType:       cdr.CallType,
		Language:       cdr.Language,
		FromNumber:     cdr.FromNumber,
		ToNumber:       cdr.ToNumber,
		Did:            cdr.DID,
		FlowID:         cdr.FlowID,
		QueueID:        cdr.QueueID,
		AgentIds:       agentIDs,
		PrimaryAgentID: cdr.PrimaryAgentID,
		RingSec:        int32(cdr.RingSec),
		BotSec:         int32(cdr.BotSec),
		QueueWaitSec:   int32(cdr.QueueWaitSec),
		TalkSec:        int32(cdr.TalkSec),
		BillSec:        int32(cdr.BillSec),
		TotalSec:       int32(cdr.TotalSec),
		Status:         cdr.Status,
		HangupCause:    cdr.HangupCause,
		MissedReason:   missed,
		Disposition:    cdr.Disposition,
		IsContained:    cdr.IsContained,
		HasRecording:   cdr.HasRecording,
		UserData:       userData,
		Tech:           tech,
		Legs:           legs,
		UnbackedClaims: unbackedClaims,
		ToNumberE164:   calleeE164,

		IsRecordingStarted: cdr.IsRecordingStarted,
		CallEndsByAt: pgtype.Timestamptz{
			Time: cdr.CallEndsByAt, Valid: !cdr.CallEndsByAt.IsZero()},
	}

	// The row and the deliveries it owes go together. A CDR that exists with
	// no delivery queued is a call the customer is never told about, with
	// nothing anywhere recording the omission — which is the failure this
	// transaction exists to prevent (design 09 §2).
	//
	// The enqueue runs only when the write actually changed the ledger. This
	// upsert declines when an existing row already saw more of the call, and
	// queueing off a write that changed nothing would post the customer a
	// duplicate of a CDR they already hold.
	if l.pool == nil {
		if _, err := l.q.InsertCDR(ctx, params); !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		return nil
	}
	// A callback that was dialled from learns how the call went in the same
	// write. Announced only once the transaction holds: a screen told about
	// an outcome the ledger then rolled back would show a call that never
	// happened.
	var settled []Callback
	var finished *campaign.Finished
	var filed *Callback
	err = txFor(ctx, l.pool, func(q *queries.Queries) error {
		written, err := q.InsertCDR(ctx, params)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // declined: the row there knows more of the call
		}
		if err != nil {
			return err
		}
		// The delivery says what the row now says, which keeps an object or a
		// start recorded before this write.
		cdr.HasRecording = written.HasRecording
		cdr.RecordingState = recordingStateAt(written.IsRecordingStarted, written.HasRecording,
			cdr.EndedAt, l.clock())
		// The outcome is read back from the row just written, by the statement
		// a mark for this call runs too, and under the lock the mark takes:
		// a mark written at the same moment is either seen here or sees this
		// row (MarkCallbackAttempt).
		if err := lockCallAttempt(ctx, q, cdr.CallID); err != nil {
			return err
		}
		rows, err := q.SettleCallbackAttempt(ctx, queries.SettleCallbackAttemptParams{CallID: cdr.CallID})
		if err != nil {
			return err
		}
		for _, row := range rows {
			cb, err := l.named(ctx, q, callbackFromRow(row))
			if err != nil {
				return err
			}
			settled = append(settled, cb)
		}
		// The attempt a campaign made of this call learns its outcome in the
		// same transaction, so it never disagrees with the ledger (design 10
		// section 5.4). Nothing is done when the write declined: that row
		// knew less than the one already there.
		if finished, filed, err = l.attempts.fromCDR(ctx, q, cdr); err != nil {
			return err
		}
		// The row carries the campaign of that attempt (InsertCDR copies it);
		// the deliveries below are filtered and written from the same fact,
		// and carry the lead the attempt holds now. A lead still being judged
		// holds them until the judgement's bound (design 10 section 11.1).
		var hold *time.Time
		switch row, err := q.CampaignOfCall(ctx, cdr.CallID); {
		case errors.Is(err, pgx.ErrNoRows):
			cdr.CampaignID = nil
			setCDRLead(&cdr, nil, nil, nil, nil, nil)
		case err != nil:
			return fmt.Errorf("read the call's campaign: %w", err)
		default:
			cdr.CampaignID = &row.CampaignID
			setCDRLead(&cdr, row.LeadIntent, row.DeclaredLeadIntent, row.LeadVerdict, row.LeadVerdictReason,
				row.LeadVerdictCause)
			hold = leadJudgeHold(row.LeadVerdict, row.LeadJudgeDeadlineAt)
		}
		return enqueueFor(ctx, q, deliveredCDR(cdr), hold)
	})
	if err == nil && finished != nil && l.onAttemptFinished != nil {
		l.onAttemptFinished(*finished)
	}
	if err == nil {
		announceFiled(l.onCallbackFiled, filed)
	}
	if err == nil && l.onCallbackSettled != nil {
		for _, cb := range settled {
			l.onCallbackSettled(cb)
		}
	}
	return err
}

// setCDRLead puts a campaign attempt's lead columns on a CDR.
func setCDRLead(cdr *CDR, lead, declared, verdict, reason, cause *string) {
	cdr.LeadIntent = campaign.LeadIntent(deref(lead))
	cdr.DeclaredLeadIntent = campaign.LeadIntent(deref(declared))
	cdr.LeadVerdict = campaign.LeadVerdict(deref(verdict))
	cdr.LeadVerdictReason = deref(reason)
	cdr.LeadVerdictCause = campaign.LeadVerdictCause(deref(cause))
}

// deliveredCDR is the CDR as a webhook delivery carries it: a verdict still
// PENDING goes out as NOT_JUDGED, the lead that stands if no verdict replaces
// the delivery before its hold ends, and the cause the sweep writes then.
func deliveredCDR(cdr CDR) CDR {
	if cdr.LeadVerdict == campaign.VerdictPending {
		cdr.LeadVerdict = campaign.VerdictNotJudged
		cdr.LeadVerdictCause = campaign.CauseDeadlinePassed
	}
	return cdr
}

// leadJudgeHold is when a delivery of a call whose lead is still being judged
// is first due: the judgement's deadline plus the margin between the deadline
// and the hold, both counted from the CDR's write. Nil when nothing is owed.
func leadJudgeHold(verdict *string, deadline pgtype.Timestamptz) *time.Time {
	if campaign.LeadVerdict(deref(verdict)) != campaign.VerdictPending || !deadline.Valid {
		return nil
	}
	at := deadline.Time.Add(campaign.LeadJudgeHold - campaign.LeadJudgeDeadline)
	return &at
}

// attachLeads fills the campaign lead of every CDR whose call recorded one, as
// the delivery that told a subscriber about the call carries it.
func attachLeads(ctx context.Context, q *queries.Queries, cdrs []CDR) error {
	ids := make([]uuid.UUID, 0, len(cdrs))
	for _, c := range cdrs {
		if c.CampaignID != nil {
			ids = append(ids, c.CallID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := q.CampaignLeadsOfCalls(ctx, ids)
	if err != nil {
		return fmt.Errorf("read the calls' leads: %w", err)
	}
	byCall := make(map[uuid.UUID]queries.CampaignLeadsOfCallsRow, len(rows))
	for _, r := range rows {
		byCall[r.CallID] = r
	}
	for i := range cdrs {
		if r, ok := byCall[cdrs[i].CallID]; ok {
			setCDRLead(&cdrs[i], r.LeadIntent, r.DeclaredLeadIntent, r.LeadVerdict, r.LeadVerdictReason,
				r.LeadVerdictCause)
		}
	}
	return nil
}

// CDRFilter narrows a ledger listing. Zero values mean "any".
type CDRFilter struct {
	From    time.Time
	To      time.Time
	QueueID *uuid.UUID
	// CampaignID keeps the calls placed for one campaign.
	CampaignID *uuid.UUID
	// LeadIntents keeps the calls whose campaign attempt holds one of these
	// effective leads (campaign_attempts.lead_intent, the lead the CDR and the
	// CSV export carry after any verdict). Empty means any; a call with no
	// lead matches only when it is empty.
	LeadIntents []campaign.LeadIntent
	// AgentID keeps the calls this agent was a party to. It also decides
	// whose wrap-up rides on each row: an agent's own listing shows what
	// they filed, everyone else's shows the primary agent's.
	AgentID *uuid.UUID
	Status  string
	DID     string
	// FromNumber matches as a substring, for finding a caller.
	FromNumber string
	// ToNumber matches as a substring of the called number, as FromNumber
	// does of the caller's.
	ToNumber string
	// Number matches as a substring of either end, whichever way the call went.
	Number string
	// BillSecMin and BillSecMax bound the billed seconds, both inclusive; nil
	// is no bound.
	BillSecMin *int
	BillSecMax *int
	// Supervised keeps the calls these agents and queues were involved in, and
	// the AI calls that involved nobody. Nil is a reader who sees every call;
	// an empty set is not nil, and covers only those AI calls.
	Supervised *events.Supervised
	Limit      int
	Offset     int
}

// listParams is the filter as the listing statement takes it, with no page
// and no cursor. The page, the count and the export all start from it, so
// what one of them selects the others select too.
func (f CDRFilter) listParams() queries.ListCDRsParams {
	var leadIntents []string
	if len(f.LeadIntents) > 0 {
		leadIntents = make([]string, 0, len(f.LeadIntents))
		for _, intent := range f.LeadIntents {
			if intent != "" {
				leadIntents = append(leadIntents, string(intent))
			}
		}
		if len(leadIntents) == 0 {
			leadIntents = nil
		}
	}
	params := queries.ListCDRsParams{
		FromAt:      stamp(f.From),
		ToAt:        stamp(f.To),
		QueueID:     f.QueueID,
		CampaignID:  f.CampaignID,
		LeadIntents: leadIntents,
		AgentID:     f.AgentID,
		Status:      f.Status,
		Did:         f.DID,
		FromNumber:  f.FromNumber,
		ToNumber:    f.ToNumber,
		Number:      f.Number,
		BillSecMin:  seconds32(f.BillSecMin),
		BillSecMax:  seconds32(f.BillSecMax),
	}
	params.SupervisedAgentIds, params.SupervisedQueueIds = supervisedParams(f.Supervised)
	return params
}

// supervisedParams is a supervised set as the statements take it: NULL for no
// set, and never NULL for a set that holds nothing.
func supervisedParams(set *events.Supervised) (agentIDs, queueIDs []uuid.UUID) {
	if set == nil {
		return nil, nil
	}
	return append([]uuid.UUID{}, set.AgentIDs...), append([]uuid.UUID{}, set.QueueIDs...)
}

// seconds32 narrows a bound to the column's int, saturating: a bound past
// what the column can hold bounds nothing more than its largest value does.
func seconds32(v *int) *int32 {
	if v == nil {
		return nil
	}
	n := int32(min(max(*v, math.MinInt32), math.MaxInt32))
	return &n
}

// CDRTotals is what a whole filter selects, over every call it matches rather
// than a page.
type CDRTotals struct {
	// Total is how many calls the filter selects and BillSecTotal the seconds
	// they were billed for.
	Total        int64
	BillSecTotal int64
	// RecordingCount is how many recordings still stored (deleted_at IS NULL,
	// never cdrs.has_recording) those calls hold, and RecordingBytes their
	// size as recorded in recordings.size_bytes.
	RecordingCount int64
	RecordingBytes int64
}

// CDRPage is one page of the ledger, with what the whole filter selects.
type CDRPage struct {
	Items []CDR
	CDRTotals
}

// CountCDRs is what the filter selects in all, with no page. It carries the
// listing's filter, so it agrees with ListCDRs and ExportCDRs.
func (l *LedgerStore) CountCDRs(ctx context.Context, filter CDRFilter) (CDRTotals, error) {
	params := filter.listParams()
	totals, err := l.q.CountCDRs(ctx, queries.CountCDRsParams{
		FromAt:      params.FromAt,
		ToAt:        params.ToAt,
		QueueID:     params.QueueID,
		CampaignID:  params.CampaignID,
		LeadIntents: params.LeadIntents,
		AgentID:     params.AgentID,
		Status:      params.Status,
		Did:         params.Did,
		FromNumber:  params.FromNumber,
		ToNumber:    params.ToNumber,
		Number:      params.Number,
		BillSecMin:  params.BillSecMin,
		BillSecMax:  params.BillSecMax,

		SupervisedAgentIds: params.SupervisedAgentIds,
		SupervisedQueueIds: params.SupervisedQueueIds,
	})
	if err != nil {
		return CDRTotals{}, err
	}
	return CDRTotals{Total: totals.Total, BillSecTotal: totals.BillSecTotal,
		RecordingCount: totals.RecordingCount, RecordingBytes: totals.RecordingBytesTotal}, nil
}

// ListCDRs pages through the ledger, newest first, with the totals for paging.
func (l *LedgerStore) ListCDRs(ctx context.Context, filter CDRFilter) (CDRPage, error) {
	if filter.Limit <= 0 {
		filter.Limit = 50
	}

	params := filter.listParams()
	params.PageLimit = int32(filter.Limit)
	params.PageOffset = int32(filter.Offset)
	rows, err := l.q.ListCDRs(ctx, params)
	if err != nil {
		return CDRPage{}, err
	}
	totals, err := l.CountCDRs(ctx, filter)
	if err != nil {
		return CDRPage{}, err
	}

	out := make([]CDR, 0, len(rows))
	for _, row := range rows {
		out = append(out, fromRow(row, l.clock()))
	}
	if err := restoreRecorded(ctx, l.q, out); err != nil {
		return CDRPage{}, err
	}
	if err := l.attachWrapUps(ctx, out, filter.AgentID); err != nil {
		return CDRPage{}, err
	}
	if err := attachLeads(ctx, l.q, out); err != nil {
		return CDRPage{}, err
	}
	return CDRPage{Items: out, CDRTotals: totals}, nil
}

// cdrExportBatch is how many calls the export reads per statement.
const cdrExportBatch = 1000

// CDRExport reads every call a filter selects, newest first, a batch at a
// time; see ExportCDRs.
type CDRExport struct {
	q      *queries.Queries
	now    func() time.Time
	params queries.ListCDRsParams
	isDone bool
}

// ExportCDRs reads every call the filter selects, in the order ListCDRs pages
// through them, with no page bound. The filter's Limit and Offset are ignored.
//
// It reads through the listing's own statement, one batch after the last row
// read rather than at an offset, so a batch costs the same at the end of a
// large window as at its start, and no statement or connection is held between
// batches: a reader that stops reading holds nothing in the database. Each
// batch is a statement of its own, so a call written while the export runs is
// in the file when it is older than the batches still to be read, not
// otherwise. A row carries its campaign lead (LeadIntent) and no wrap-up.
func (l *LedgerStore) ExportCDRs(filter CDRFilter) *CDRExport {
	params := filter.listParams()
	params.PageLimit = cdrExportBatch
	return &CDRExport{q: l.q, now: l.clock, params: params}
}

// Next returns the next batch, newest first, and an empty one once every call
// the filter selects has been read.
func (e *CDRExport) Next(ctx context.Context) ([]CDR, error) {
	if e.isDone {
		return nil, nil
	}
	rows, err := e.q.ListCDRs(ctx, e.params)
	if err != nil {
		return nil, err
	}
	if len(rows) < int(e.params.PageLimit) {
		e.isDone = true
	}
	if len(rows) == 0 {
		return nil, nil
	}
	out := make([]CDR, 0, len(rows))
	for _, row := range rows {
		out = append(out, fromRow(row, e.now()))
	}
	if err := restoreRecorded(ctx, e.q, out); err != nil {
		return nil, err
	}
	if err := attachLeads(ctx, e.q, out); err != nil {
		return nil, err
	}

	// The next batch starts after the last row read. The window's end moves
	// down to that row as well, one microsecond (the column's resolution)
	// past it so the rows that share its started_at stay in: the time bound
	// is what the index scan starts from, the cursor only orders the tie.
	last := rows[len(rows)-1]
	callID := last.CallID
	e.params.BeforeCallID = &callID
	e.params.BeforeStartedAt = last.StartedAt
	e.params.ToAt = pgtype.Timestamptz{Time: last.StartedAt.Time.Add(time.Microsecond), Valid: true}
	return out, nil
}

// attachWrapUps puts the wrap-up filed against each call on its row: the
// named agent's own when one is asked for, otherwise the primary agent's,
// otherwise the most recent. One query for the page, matched in memory.
func (l *LedgerStore) attachWrapUps(ctx context.Context, cdrs []CDR, forAgent *uuid.UUID) error {
	if len(cdrs) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, 0, len(cdrs))
	for _, cdr := range cdrs {
		ids = append(ids, cdr.CallID)
	}
	rows, err := l.q.ListWrapUpsForCalls(ctx, ids)
	if err != nil {
		return err
	}
	byCall := make(map[uuid.UUID][]WrapUp, len(rows))
	for _, row := range rows {
		byCall[row.CallID] = append(byCall[row.CallID], wrapUpFromRow(row))
	}
	for i := range cdrs {
		cdrs[i].WrapUp = pickWrapUp(byCall[cdrs[i].CallID], forAgent, cdrs[i].PrimaryAgentID)
	}
	return nil
}

// pickWrapUp chooses which agent's filing represents a call. Candidates
// arrive newest first, so the fallback is the latest one.
func pickWrapUp(candidates []WrapUp, forAgent, primaryAgent *uuid.UUID) *WrapUp {
	if len(candidates) == 0 {
		return nil
	}
	if forAgent != nil {
		for i := range candidates {
			if candidates[i].AgentID == *forAgent {
				return &candidates[i]
			}
		}
		// An agent's own listing shows their own filing or none: somebody
		// else's disposition is not what they said about the call.
		return nil
	}
	if primaryAgent != nil {
		for i := range candidates {
			if candidates[i].AgentID == *primaryAgent {
				return &candidates[i]
			}
		}
	}
	return &candidates[0]
}

// HasCDR reports whether a call already finished into the ledger.
func (l *LedgerStore) HasCDR(ctx context.Context, callID uuid.UUID) (bool, error) {
	_, err := l.q.GetCDR(ctx, callID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// GetCDR reads one call, with the primary agent's wrap-up on it.
func (l *LedgerStore) GetCDR(ctx context.Context, callID uuid.UUID) (CDR, error) {
	row, err := l.q.GetCDR(ctx, callID)
	if err != nil {
		return CDR{}, err
	}
	return l.withFilings(ctx, row)
}

// GetSupervisedCDR is GetCDR for a supervisor: pgx.ErrNoRows for a call they do
// not cover, exactly as for one the ledger does not hold.
func (l *LedgerStore) GetSupervisedCDR(ctx context.Context, callID uuid.UUID, set events.Supervised) (CDR, error) {
	agentIDs, queueIDs := supervisedParams(&set)
	row, err := l.q.GetSupervisedCDR(ctx, queries.GetSupervisedCDRParams{
		CallID: callID, SupervisedAgentIds: agentIDs, SupervisedQueueIds: queueIDs})
	if err != nil {
		return CDR{}, err
	}
	return l.withFilings(ctx, row)
}

// withFilings is a row with its primary agent's wrap-up and its campaign lead.
func (l *LedgerStore) withFilings(ctx context.Context, row queries.Cdr) (CDR, error) {
	out := []CDR{fromRow(row, l.clock())}
	if err := restoreRecorded(ctx, l.q, out); err != nil {
		return CDR{}, err
	}
	if err := l.attachWrapUps(ctx, out, nil); err != nil {
		return CDR{}, err
	}
	if err := attachLeads(ctx, l.q, out); err != nil {
		return CDR{}, err
	}
	return out[0], nil
}

func fromRow(row queries.Cdr, now time.Time) CDR {
	cdr := CDR{
		CallID:         row.CallID,
		StartedAt:      row.StartedAt.Time,
		EndedAt:        row.EndedAt.Time,
		CallType:       row.CallType,
		Language:       row.Language,
		FromNumber:     row.FromNumber,
		ToNumber:       row.ToNumber,
		DID:            row.Did,
		FlowID:         row.FlowID,
		QueueID:        row.QueueID,
		CampaignID:     row.CampaignID,
		AgentIDs:       row.AgentIds,
		PrimaryAgentID: row.PrimaryAgentID,
		RingSec:        int(row.RingSec),
		BotSec:         int(row.BotSec),
		QueueWaitSec:   int(row.QueueWaitSec),
		TalkSec:        int(row.TalkSec),
		BillSec:        int(row.BillSec),
		TotalSec:       int(row.TotalSec),
		Status:         row.Status,
		HangupCause:    row.HangupCause,
		Disposition:    row.Disposition,
		IsContained:    row.IsContained,
		HasRecording:   row.HasRecording,
		UnbackedClaims: row.UnbackedClaims,

		IsRecordingStarted: row.IsRecordingStarted,
		CallEndsByAt:       row.CallEndsByAt.Time,
		RecordingState: recordingStateAt(row.IsRecordingStarted, row.HasRecording,
			callEnd(row.EndedAt.Time, row.CallEndsByAt.Time), now),
	}
	if row.AnsweredAt.Valid {
		cdr.AnsweredAt = row.AnsweredAt.Time
	}
	if row.MissedReason != nil {
		cdr.MissedReason = *row.MissedReason
	}
	_ = json.Unmarshal(row.UserData, &cdr.UserData)
	_ = json.Unmarshal(row.Tech, &cdr.Tech)
	_ = json.Unmarshal(row.Legs, &cdr.Legs)
	return cdr
}

//
// Transcripts.
//

// Speakers, kinds and sources, byte-identical across the stack.
const (
	SpeakerCustomer   = "CUSTOMER"
	SpeakerBot        = "BOT"
	SpeakerHumanAgent = "HUMAN_AGENT"

	TranscriptKindText       = "TEXT"
	TranscriptKindToolCall   = "TOOL_CALL"
	TranscriptKindToolResult = "TOOL_RESULT"

	// TranscriptSourceModel is the conversational engine's own transcript of
	// the AI leg; TranscriptSourceASR is a separate recognition of streamed
	// audio. The hybrid of the two is only auditable if the line says which.
	TranscriptSourceModel = "MODEL"
	TranscriptSourceASR   = "ASR"
)

// TranscriptLine is one thing said or done on a call, in either phase.
type TranscriptLine struct {
	Seq        int            `json:"seq"`
	OccurredAt time.Time      `json:"occurredAt"`
	Speaker    string         `json:"speaker"`
	Kind       string         `json:"kind"`
	Content    map[string]any `json:"content"`
	PartyID    *uuid.UUID     `json:"partyId,omitempty"`
	AgentID    *uuid.UUID     `json:"agentId,omitempty"`
	OffsetMs   int            `json:"offsetMs"`
	// SpeechStartMs is when the caller's words were said, as an offset from
	// the answer like OffsetMs, when the provider reported it. A caller's
	// transcription trails its speech, so OffsetMs — the arrival offset —
	// can land after the bot's reaction to the words (#587). Nil for every
	// line nobody knows a speaking time for.
	SpeechStartMs *int32 `json:"speechStartMs,omitempty"`
	Language      string `json:"language,omitempty"`
	Source        string `json:"source"`
	Provider      string `json:"provider,omitempty"`
	UtteranceID   string `json:"utteranceId,omitempty"`
}

func (l *TranscriptLine) params(callID uuid.UUID) (queries.InsertTranscriptLineParams, error) {
	content, err := marshalOr(l.Content, "{}")
	if err != nil {
		return queries.InsertTranscriptLineParams{}, fmt.Errorf("encode transcript %d: %w", l.Seq, err)
	}
	source := l.Source
	if source == "" {
		source = TranscriptSourceModel
	}
	return queries.InsertTranscriptLineParams{
		CallID:        callID,
		Seq:           int32(l.Seq),
		OccurredAt:    stamp(l.OccurredAt),
		Speaker:       l.Speaker,
		Kind:          l.Kind,
		Content:       content,
		PartyID:       l.PartyID,
		AgentID:       l.AgentID,
		OffsetMs:      int32(l.OffsetMs),
		SpeechStartMs: l.SpeechStartMs,
		Language:      l.Language,
		Source:        source,
		Provider:      l.Provider,
		UtteranceID:   l.UtteranceID,
	}, nil
}

// InsertTranscriptLine writes one line as it is spoken. A redelivered final is
// dropped by the idempotency index rather than duplicated.
func (l *LedgerStore) InsertTranscriptLine(ctx context.Context, callID uuid.UUID, line TranscriptLine) error {
	arg, err := line.params(callID)
	if err != nil {
		return err
	}
	return l.q.InsertTranscriptLine(ctx, arg)
}

// LastTranscriptSeq returns the highest stored seq for a call, or 0 when no
// lines are stored yet. A transcript actor opened after a restart continues
// from this number so new lines do not collide on uq_transcripts_call_id_seq
// (#1267).
func (l *LedgerStore) LastTranscriptSeq(ctx context.Context, callID uuid.UUID) (int, error) {
	rows, err := l.q.ListTranscriptBefore(ctx, queries.ListTranscriptBeforeParams{
		CallID:    callID,
		PageLimit: 1,
	})
	if err != nil {
		return 0, err
	}
	if len(rows) == 0 {
		return 0, nil
	}
	return int(rows[0].Seq), nil
}

// ListTranscript reads a call's transcript in order.
func (l *LedgerStore) ListTranscript(ctx context.Context, callID uuid.UUID) ([]TranscriptLine, error) {
	rows, err := l.q.ListTranscripts(ctx, callID)
	if err != nil {
		return nil, err
	}
	return transcriptLines(rows), nil
}

// ListTranscriptSince reads the lines after a cursor, for the backfill that
// closes the gap between an agent's snapshot and their live tail.
func (l *LedgerStore) ListTranscriptSince(ctx context.Context, callID uuid.UUID, sinceSeq, limit int) ([]TranscriptLine, error) {
	rows, err := l.q.ListTranscriptSince(ctx, queries.ListTranscriptSinceParams{
		CallID: callID,
		Seq:    int32(sinceSeq),
		Limit:  int32(limit),
	})
	if err != nil {
		return nil, err
	}
	return transcriptLines(rows), nil
}

// ListTranscriptBefore reads the newest limit lines of a call (when beforeSeq
// is nil) or the newest limit lines strictly before *beforeSeq, returned in
// ascending seq order.
func (l *LedgerStore) ListTranscriptBefore(ctx context.Context, callID uuid.UUID, beforeSeq *int64, limit int) ([]TranscriptLine, error) {
	var maxSeq *int32
	if beforeSeq != nil {
		if *beforeSeq <= math.MinInt32 {
			v := int32(math.MinInt32)
			maxSeq = &v
		} else if *beforeSeq <= math.MaxInt32 {
			v := int32(*beforeSeq - 1)
			maxSeq = &v
		}
		// Values above math.MaxInt32 exceed every int4 seq; leave maxSeq nil.
	}
	rows, err := l.q.ListTranscriptBefore(ctx, queries.ListTranscriptBeforeParams{
		CallID:    callID,
		MaxSeq:    maxSeq,
		PageLimit: int32(limit),
	})
	if err != nil {
		return nil, err
	}
	lines := transcriptLines(rows)
	slices.Reverse(lines)
	return lines, nil
}

func transcriptLines(rows []queries.Transcript) []TranscriptLine {
	out := make([]TranscriptLine, 0, len(rows))
	for _, row := range rows {
		line := TranscriptLine{
			Seq:           int(row.Seq),
			OccurredAt:    row.OccurredAt.Time,
			Speaker:       row.Speaker,
			Kind:          row.Kind,
			PartyID:       row.PartyID,
			AgentID:       row.AgentID,
			OffsetMs:      int(row.OffsetMs),
			SpeechStartMs: row.SpeechStartMs,
			Language:      row.Language,
			Source:        row.Source,
			Provider:      row.Provider,
			UtteranceID:   row.UtteranceID,
		}
		_ = json.Unmarshal(row.Content, &line.Content)
		out = append(out, line)
	}
	return out
}

//
// After-call work: the vocabulary, and what agents file against calls.
//

// Disposition is one word an agent can file a call under.
type Disposition struct {
	Code  string `json:"code"`
	Label string `json:"label"`
}

// ListDispositions reads the enabled vocabulary in the order agents see it.
// One flat list: with a handful of words there is nothing to group, and a
// grouping is one more thing to navigate before reaching the word they want.
func (l *LedgerStore) ListDispositions(ctx context.Context) ([]Disposition, error) {
	rows, err := l.q.ListEnabledDispositions(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Disposition, 0, len(rows))
	for _, d := range rows {
		out = append(out, Disposition{Code: d.Code, Label: d.Label})
	}
	return out, nil
}

// ErrUnknownDisposition reports a code the vocabulary does not have, or has
// disabled: an agent cannot file under a word that is not on the list.
var ErrUnknownDisposition = errors.New("unknown disposition")

// DefaultDispositionCode is what the platform files on an agent's behalf when
// after-call work begins. It is the ordinary outcome, so confirming it is one
// press for the ordinary call; anything else the agent has to say, they say by
// changing it.
const DefaultDispositionCode = "RESOLVED"

// OpenWrapUp starts the record for a call whose after-call work has just
// begun: the default disposition, no note, unconfirmed.
//
// This is what makes "a finished call always has a wrap-up" true. It is not an
// overwrite — a record that already exists may carry what the agent typed, and
// a second opening must not take that from them.
func (l *LedgerStore) OpenWrapUp(ctx context.Context, callID, agentID uuid.UUID) error {
	code, label, err := l.defaultDisposition(ctx)
	if err != nil {
		return err
	}
	return l.q.OpenWrapUp(ctx, queries.OpenWrapUpParams{
		CallID: callID, AgentID: agentID,
		DispositionCode: code, DispositionLabel: label,
	})
}

func (l *LedgerStore) GetWrapUp(ctx context.Context, callID, agentID uuid.UUID) (WrapUp, error) {
	row, err := l.q.GetWrapUp(ctx, queries.GetWrapUpParams{CallID: callID, AgentID: agentID})
	if err != nil {
		return WrapUp{}, err
	}
	return wrapUpFromRow(row), nil
}

// ConfirmWrapUp records the agent's confirmation, changing only what they sent.
//
// A nil field means "leave it": the record already carries a disposition, and
// pressing Done without touching anything is an agent saying the defaults are
// right. The record is created here too, for the case where after-call work
// never opened one — a restart between the call ending and the agent
// answering — so a confirmation is never refused for want of a row.
func (l *LedgerStore) ConfirmWrapUp(ctx context.Context, callID, agentID uuid.UUID,
	dispositionCode, note *string) (WrapUp, error) {
	code, label, err := l.defaultDisposition(ctx)
	if err != nil {
		return WrapUp{}, err
	}
	noteValue := ""

	current, err := l.GetWrapUp(ctx, callID, agentID)
	switch {
	case err == nil:
		code, label, noteValue = current.DispositionCode, current.DispositionLabel, current.Note
	case !errors.Is(err, pgx.ErrNoRows):
		return WrapUp{}, err
	}

	if dispositionCode != nil && *dispositionCode != "" {
		d, err := l.q.GetDisposition(ctx, *dispositionCode)
		if errors.Is(err, pgx.ErrNoRows) {
			return WrapUp{}, fmt.Errorf("%w: %q", ErrUnknownDisposition, *dispositionCode)
		}
		if err != nil {
			return WrapUp{}, err
		}
		code, label = d.Code, d.Label
	}
	if note != nil {
		noteValue = *note
	}

	row, err := l.q.UpsertWrapUp(ctx, queries.UpsertWrapUpParams{
		CallID: callID, AgentID: agentID, Note: noteValue,
		DispositionCode: code, DispositionLabel: label, IsConfirmed: true,
	})
	if err != nil {
		return WrapUp{}, err
	}
	return wrapUpFromRow(row), nil
}

// defaultDisposition is what a record is opened with: DefaultDispositionCode
// where the installation still has it, otherwise the first word on its own
// list. A vocabulary somebody emptied leaves the code blank rather than
// blocking the call from being recorded at all.
func (l *LedgerStore) defaultDisposition(ctx context.Context) (code, label string, err error) {
	d, err := l.q.GetDisposition(ctx, DefaultDispositionCode)
	if err == nil {
		return d.Code, d.Label, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", "", err
	}
	items, err := l.q.ListEnabledDispositions(ctx)
	if err != nil {
		return "", "", err
	}
	if len(items) == 0 {
		return "", "", nil
	}
	return items[0].Code, items[0].Label, nil
}

// SaveWrapUpDraft writes an AI draft onto the agent's unconfirmed record. It
// reports false, with no error, when there was nothing to write to: the agent
// already confirmed, a draft is already there, or no record exists. That is the
// whole of the idempotency, so the caller publishes only on true.
//
// code is the suggested disposition or nil. It is re-checked against the
// enabled vocabulary inside the statement: a code disabled since the prompt was
// built is stored as no suggestion, and the note is kept.
func (l *LedgerStore) SaveWrapUpDraft(ctx context.Context, callID, agentID uuid.UUID,
	code *string, note string) (WrapUp, bool, error) {
	row, err := l.q.SaveWrapUpDraft(ctx, queries.SaveWrapUpDraftParams{
		CallID: callID, AgentID: agentID, DispositionCode: code, Note: &note,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return WrapUp{}, false, nil
	}
	if err != nil {
		return WrapUp{}, false, err
	}
	return wrapUpFromRow(row), true, nil
}

func wrapUpFromRow(row queries.WrapUp) WrapUp {
	out := WrapUp{
		CallID: row.CallID, AgentID: row.AgentID,
		DispositionCode: row.DispositionCode, DispositionLabel: row.DispositionLabel,
		Note: row.Note, IsConfirmed: row.IsConfirmed, CreatedAt: row.CreatedAt.Time,
	}
	if row.DraftGeneratedAt.Valid {
		at := row.DraftGeneratedAt.Time
		out.DraftGeneratedAt = &at
		note := ""
		if row.DraftNote != nil {
			note = *row.DraftNote
		}
		out.DraftNote = &note
		if row.DraftDispositionCode != nil {
			out.DraftDispositionCode = *row.DraftDispositionCode
		}
	}
	return out
}

// Callback is a promise to ring someone back.
type Callback struct {
	ID          uuid.UUID  `json:"id"`
	CallID      *uuid.UUID `json:"callId,omitempty"`
	QueueID     *uuid.UUID `json:"queueId,omitempty"`
	PhoneNumber string     `json:"phoneNumber"`
	Message     string     `json:"message"`
	// CallerName is the name the caller gave the bot, as the bot heard it;
	// empty when none was given.
	CallerName string     `json:"callerName,omitempty"`
	Status     string     `json:"status"`
	CreatedAt  time.Time  `json:"createdAt"`
	HandledBy  *uuid.UUID `json:"handledBy,omitempty"`
	// HandledByName is that user's display name; empty when nobody handled
	// the callback or the user has since been deleted.
	HandledByName string     `json:"handledByName,omitempty"`
	HandledAt     *time.Time `json:"handledAt,omitempty"`
	// The last call placed to keep this callback, and how it went. Status
	// stays empty while that call is still up.
	LastAttemptCallID *uuid.UUID `json:"lastAttemptCallId,omitempty"`
	LastAttemptAt     *time.Time `json:"lastAttemptAt,omitempty"`
	LastAttemptStatus string     `json:"lastAttemptStatus,omitempty"`
	// LeadIntent is the lead a campaign call filed the callback for; empty on
	// one the bot took from a caller.
	LeadIntent string `json:"leadIntent,omitempty"`
}

// Callback statuses.
const (
	CallbackStatusOpen      = "OPEN"
	CallbackStatusDone      = "DONE"
	CallbackStatusDismissed = "DISMISSED"
)

// InsertCallback records a promise to call back.
func (l *LedgerStore) InsertCallback(ctx context.Context, callID, queueID *uuid.UUID, phoneNumber, message, callerName string) (Callback, error) {
	id, err := uuid.NewV7()
	if err != nil {
		return Callback{}, err
	}
	row, err := l.q.InsertCallback(ctx, queries.InsertCallbackParams{
		ID: id, CallID: callID, QueueID: queueID,
		PhoneNumber: phoneNumber, Message: message, CallerName: nullableText(callerName),
	})
	if err != nil {
		return Callback{}, err
	}
	return callbackFromRow(row), nil
}

// CallbackSave is what SaveCallCallback did.
type CallbackSave int

const (
	CallbackUnchanged CallbackSave = iota
	CallbackCreated
	CallbackUpdated
)

// SaveCallCallback records what a caller asked the bot to pass on. A call has
// at most one callback that is still to be done (#1184): a later message of
// the call is added to it, whoever has claimed it, and a new one is filed when
// there is none or it has been completed. isNumberChosen says that the caller
// asked for phoneNumber; a number used for want of one never replaces the one
// there. queueID is a new callback's: one already filed stays in its queue, or
// in none. The callback is returned when it was created or updated.
//
// The row decides, not the session: one call can have two bot sessions. They
// run one after the other, and so do the tools of each, so two first messages
// of one call never meet here.
func (l *LedgerStore) SaveCallCallback(ctx context.Context, callID uuid.UUID, queueID *uuid.UUID,
	phoneNumber string, isNumberChosen bool, message, callerName string) (Callback, CallbackSave, error) {
	var saved Callback
	save := CallbackUnchanged
	err := txFor(ctx, l.pool, func(q *queries.Queries) error {
		row, err := q.LockCallbackToDo(ctx, callID)
		if errors.Is(err, pgx.ErrNoRows) {
			save = CallbackCreated
			return nil
		}
		if err != nil {
			return err
		}
		before := callbackFromRow(row)
		after := before
		after.Message = addedMessage(before.Message, message)
		if callerName != "" {
			after.CallerName = callerName
		}
		if isNumberChosen {
			after.PhoneNumber = phoneNumber
		}
		if after == before {
			return nil
		}
		save = CallbackUpdated
		updated, err := q.UpdateCallbackDetail(ctx, queries.UpdateCallbackDetailParams{
			ID: row.ID, PhoneNumber: after.PhoneNumber, Message: after.Message,
			CallerName: nullableText(after.CallerName),
		})
		if err != nil {
			return err
		}
		saved = callbackFromRow(updated.Callback)
		saved.HandledByName = updated.HandledByName
		return nil
	})
	if err == nil && save == CallbackCreated {
		saved, err = l.InsertCallback(ctx, &callID, queueID, phoneNumber, message, callerName)
	}
	if err != nil {
		return Callback{}, CallbackUnchanged, err
	}
	return saved, save, nil
}

// addedMessage is a callback's message with a later one added on a line of its
// own, unless it is there already, word for word. A later text that only
// extends, shortens or corrects an earlier one is added too: it may be a
// correction ("invoice 12", after "invoice 123"), and nothing here can tell.
func addedMessage(message, later string) string {
	switch {
	case later == "" || strings.Contains("\n"+message+"\n", "\n"+later+"\n"):
		return message
	case message == "":
		return later
	}
	return message + "\n" + later
}

// ListCallbacks pages the work queue; an empty status lists everything, and
// a nil callID every call's callbacks. The total counts the rows matching the
// same filters, whatever the page.
func (l *LedgerStore) ListCallbacks(ctx context.Context, status string, callID *uuid.UUID, limit, offset int) ([]Callback, int64, error) {
	if limit <= 0 {
		limit = 50
	}
	total, err := l.q.CountCallbacks(ctx, queries.CountCallbacksParams{Status: status, CallID: callID})
	if err != nil {
		return nil, 0, err
	}
	rows, err := l.q.ListCallbacks(ctx, queries.ListCallbacksParams{
		Status: status, CallID: callID, PageLimit: int32(limit), PageOffset: int32(offset),
	})
	if err != nil {
		return nil, 0, err
	}
	out := make([]Callback, 0, len(rows))
	for _, row := range rows {
		cb := callbackFromRow(row.Callback)
		if row.HandledByName != nil {
			cb.HandledByName = *row.HandledByName
		}
		out = append(out, cb)
	}
	return out, total, nil
}

// ClaimCallback marks an OPEN callback as being worked by one agent. A second
// claim loses: the row is only updated while still OPEN.
func (l *LedgerStore) ClaimCallback(ctx context.Context, id, userID uuid.UUID) (Callback, error) {
	row, err := l.q.ClaimCallback(ctx, queries.ClaimCallbackParams{ID: id, HandledBy: &userID})
	if err != nil {
		return Callback{}, err
	}
	return l.named(ctx, l.q, callbackFromRow(row))
}

// ReleaseCallback puts a CLAIMED callback back in the pool. Only the holder
// may let it go: the row is updated only while they are the one on it, so a
// colleague cannot quietly take it away and a stale screen cannot reopen a
// callback somebody has since finished.
func (l *LedgerStore) ReleaseCallback(ctx context.Context, id, userID uuid.UUID) (Callback, error) {
	row, err := l.q.ReleaseCallback(ctx, queries.ReleaseCallbackParams{ID: id, HandledBy: &userID})
	if err != nil {
		return Callback{}, err
	}
	return l.named(ctx, l.q, callbackFromRow(row))
}

// IsCallbackHeldBy reports whether userID holds the callback: it is CLAIMED,
// by them. A dial made to keep a callback asks this before anything is sent,
// and writes nothing; MarkCallbackAttempt asks again when the call is placed.
func (l *LedgerStore) IsCallbackHeldBy(ctx context.Context, id, userID uuid.UUID) (bool, error) {
	return l.q.IsCallbackHeldBy(ctx, queries.IsCallbackHeldByParams{ID: id, UserID: userID})
}

// MarkCallbackAttempt notes on a callback that a call was placed to keep it:
// written once the dial has placed the call (or could not confirm it), never
// before, so a dial refused before anything is sent leaves the last attempt
// as it was (#478). Only its holder may: the row is updated only while
// CLAIMED by userID, else pgx.ErrNoRows, so a dial for a callback somebody
// else took, or that was released while the call was being placed, is not
// recorded against the wrong person's work.
//
// The call may already have ended by then: an originate the switch fails at
// once has its placement-failure CDR written while the request is still on
// its way here, and that CDR found no callback to settle. So the mark takes
// the outcome from the call's CDR when there is one, by the same statement the
// CDR's own transaction settles with, and has none otherwise. Both run under
// lockCallAttempt, taken first: a single statement would not do, because
// under READ COMMITTED the mark could read the CDR before its transaction
// commits while that transaction's settle reads the callback before the mark
// commits, and neither would see the other.
func (l *LedgerStore) MarkCallbackAttempt(ctx context.Context, id, callID, userID uuid.UUID) (Callback, error) {
	var marked Callback
	err := txFor(ctx, l.pool, func(q *queries.Queries) error {
		if err := lockCallAttempt(ctx, q, callID); err != nil {
			return err
		}
		row, err := q.MarkCallbackAttempt(ctx, queries.MarkCallbackAttemptParams{
			ID: id, LastAttemptCallID: &callID, HandledBy: &userID,
		})
		if err != nil {
			return err
		}
		settled, err := q.SettleCallbackAttempt(ctx, queries.SettleCallbackAttemptParams{
			CallID: callID, CallbackID: &id,
		})
		if err != nil {
			return err
		}
		if len(settled) == 1 {
			row = settled[0]
		}
		marked, err = l.named(ctx, q, callbackFromRow(row))
		return err
	})
	if err != nil {
		return Callback{}, err
	}
	return marked, nil
}

// lockCallAttempt takes, until the transaction ends, the lock that serialises
// the writers of one call's callback attempt: MarkCallbackAttempt and the
// settle in InsertCDR. Two call ids that share a key only wait for each other.
func lockCallAttempt(ctx context.Context, q *queries.Queries, callID uuid.UUID) error {
	return q.LockCallAttempt(ctx, queries.LockCallAttemptParams{
		LockClass: callAttemptLockClass,
		// The last four bytes: random in a UUIDv7, and any id still spreads.
		LockKey: int32(binary.BigEndian.Uint32(callID[12:])),
	})
}

// HandleCallback closes a callback as done or dismissed.
func (l *LedgerStore) HandleCallback(ctx context.Context, id uuid.UUID, status string, handledBy uuid.UUID) (Callback, error) {
	row, err := l.q.HandleCallback(ctx, queries.HandleCallbackParams{
		ID: id, Status: status, HandledBy: &handledBy,
	})
	if err != nil {
		return Callback{}, err
	}
	return l.named(ctx, l.q, callbackFromRow(row))
}

// named fills in the display name of the user who handled the callback. A
// handler that no longer exists leaves it empty; any other failure is the
// caller's to see.
func (l *LedgerStore) named(ctx context.Context, q *queries.Queries, cb Callback) (Callback, error) {
	if cb.HandledBy == nil {
		return cb, nil
	}
	u, err := q.GetUserByID(ctx, *cb.HandledBy)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return cb, nil
	case err != nil:
		return cb, err
	}
	cb.HandledByName = u.DisplayName
	return cb, nil
}

func callbackFromRow(row queries.Callback) Callback {
	cb := Callback{
		ID: row.ID, CallID: row.CallID, QueueID: row.QueueID,
		PhoneNumber: row.PhoneNumber, Message: row.Message,
		Status: row.Status, CreatedAt: row.CreatedAt.Time,
		HandledBy: row.HandledBy,
	}
	if row.CallerName != nil {
		cb.CallerName = *row.CallerName
	}
	if row.HandledAt.Valid {
		at := row.HandledAt.Time
		cb.HandledAt = &at
	}
	cb.LastAttemptCallID = row.LastAttemptCallID
	if row.LastAttemptAt.Valid {
		at := row.LastAttemptAt.Time
		cb.LastAttemptAt = &at
	}
	if row.LastAttemptStatus != nil {
		cb.LastAttemptStatus = *row.LastAttemptStatus
	}
	cb.LeadIntent = deref(row.LeadIntent)
	return cb
}

//
// Recordings, queue events, audit.
//

const (
	RecordingBackendFS = "FS"
	RecordingBackendS3 = "S3"
)

// Recording is one stored audio artifact.
type Recording struct {
	ID          uuid.UUID `json:"id"`
	CallID      uuid.UUID `json:"callId"`
	Backend     string    `json:"backend"`
	Bucket      string    `json:"bucket,omitempty"`
	ObjectKey   string    `json:"objectKey"`
	SizeBytes   int64     `json:"sizeBytes"`
	DurationSec int       `json:"durationSec"`
	Format      string    `json:"format"`
	CreatedAt   time.Time `json:"createdAt"`
}

// InsertRecording records where a call's audio landed.
func (l *LedgerStore) InsertRecording(ctx context.Context, r Recording) (Recording, error) {
	if r.ID == uuid.Nil {
		id, err := uuid.NewV7()
		if err != nil {
			return Recording{}, err
		}
		r.ID = id
	}
	if r.Format == "" {
		r.Format = "WAV"
	}
	row, err := l.q.InsertRecording(ctx, queries.InsertRecordingParams{
		ID: r.ID, CallID: r.CallID, Backend: r.Backend, Bucket: r.Bucket,
		ObjectKey: r.ObjectKey, SizeBytes: r.SizeBytes,
		DurationSec: int32(r.DurationSec), Format: r.Format,
	})
	if err != nil {
		return Recording{}, err
	}
	return recordingFromRow(row), nil
}

// BookedRecordingCallIDs returns the calls among ids that already have a
// recording row, including one retention has marked deleted.
func (l *LedgerStore) BookedRecordingCallIDs(ctx context.Context, ids []uuid.UUID) ([]uuid.UUID, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	return l.q.BookedRecordingCallIDs(ctx, ids)
}

// GetRecording reads one artifact that still exists.
func (l *LedgerStore) GetRecording(ctx context.Context, id uuid.UUID) (Recording, error) {
	row, err := l.q.GetRecording(ctx, id)
	if err != nil {
		return Recording{}, err
	}
	return recordingFromRow(row), nil
}

func (l *LedgerStore) RecordingsByCall(ctx context.Context, callID uuid.UUID) ([]Recording, error) {
	rows, err := l.q.ListRecordingsByCall(ctx, callID)
	if err != nil {
		return nil, err
	}
	out := make([]Recording, 0, len(rows))
	for _, row := range rows {
		out = append(out, recordingFromRow(row))
	}
	return out, nil
}

// LiveRecordingsOf lists the recordings still stored of the given calls, each
// call's in the order the recording export numbers them (created_at, id).
func (l *LedgerStore) LiveRecordingsOf(ctx context.Context, callIDs []uuid.UUID) ([]Recording, error) {
	if len(callIDs) == 0 {
		return nil, nil
	}
	rows, err := l.q.ListRecordingsByCalls(ctx, callIDs)
	if err != nil {
		return nil, err
	}
	out := make([]Recording, 0, len(rows))
	for _, row := range rows {
		out = append(out, recordingFromRow(row))
	}
	return out, nil
}

func recordingFromRow(row queries.Recording) Recording {
	return Recording{
		ID: row.ID, CallID: row.CallID, Backend: row.Backend, Bucket: row.Bucket,
		ObjectKey: row.ObjectKey, SizeBytes: row.SizeBytes,
		DurationSec: int(row.DurationSec), Format: row.Format,
		CreatedAt: row.CreatedAt.Time,
	}
}

// QualityReview is one reviewer's scoring of one recording.
type QualityReview struct {
	ID          uuid.UUID      `json:"id"`
	RecordingID uuid.UUID      `json:"recordingId"`
	CallID      uuid.UUID      `json:"callId"`
	ReviewerID  uuid.UUID      `json:"reviewerId"`
	Scores      map[string]int `json:"scores"`
	TotalScore  int            `json:"totalScore"`
	Notes       string         `json:"notes"`
	CreatedAt   time.Time      `json:"createdAt"`
}

func (l *LedgerStore) InsertQualityReview(ctx context.Context, review QualityReview) (QualityReview, error) {
	id, err := uuid.NewV7()
	if err != nil {
		return QualityReview{}, err
	}
	scores, err := marshalOr(review.Scores, "{}")
	if err != nil {
		return QualityReview{}, err
	}
	row, err := l.q.InsertQualityReview(ctx, queries.InsertQualityReviewParams{
		ID: id, RecordingID: review.RecordingID, CallID: review.CallID,
		ReviewerID: review.ReviewerID, Scores: scores,
		TotalScore: int16(review.TotalScore), Notes: review.Notes,
	})
	if err != nil {
		return QualityReview{}, err
	}
	return reviewFromRow(row), nil
}

// ReviewsByCall lists a call's reviews, newest first.
func (l *LedgerStore) ReviewsByCall(ctx context.Context, callID uuid.UUID) ([]QualityReview, error) {
	rows, err := l.q.ListQualityReviewsByCall(ctx, callID)
	if err != nil {
		return nil, err
	}
	out := make([]QualityReview, 0, len(rows))
	for _, row := range rows {
		out = append(out, reviewFromRow(row))
	}
	return out, nil
}

func reviewFromRow(row queries.QualityReview) QualityReview {
	review := QualityReview{
		ID: row.ID, RecordingID: row.RecordingID, CallID: row.CallID,
		ReviewerID: row.ReviewerID, TotalScore: int(row.TotalScore),
		Notes: row.Notes, CreatedAt: row.CreatedAt.Time,
	}
	_ = json.Unmarshal(row.Scores, &review.Scores)
	return review
}

// MarkRecorded flips the ledger row's recording flag once audio is stored.
func (l *LedgerStore) MarkRecorded(ctx context.Context, callID uuid.UUID) error {
	return l.q.UpdateCDRHasRecording(ctx, callID)
}

// MarkRecordingStarted records on a row already written that a recording
// started. A call with no row yet is left alone: the row's writer carries the
// fact (CDR.IsRecordingStarted).
func (l *LedgerStore) MarkRecordingStarted(ctx context.Context, callID uuid.UUID) error {
	return l.q.MarkRecordingStarted(ctx, callID)
}

// restoreRecorded counts a stored object on a row that was never flagged for
// it: the flag is written after the object is booked and is not retried, and it
// matches no row when the object is booked first. The recording's own row is
// what says an object was stored, so it is asked whenever the flag says no.
func restoreRecorded(ctx context.Context, q *queries.Queries, cdrs []CDR) error {
	var unflagged []uuid.UUID
	for _, cdr := range cdrs {
		if !cdr.HasRecording {
			unflagged = append(unflagged, cdr.CallID)
		}
	}
	if len(unflagged) == 0 {
		return nil
	}
	booked, err := q.BookedRecordingCallIDs(ctx, unflagged)
	if err != nil {
		return err
	}
	for i := range cdrs {
		if slices.Contains(booked, cdrs[i].CallID) {
			cdrs[i].HasRecording = true
			cdrs[i].RecordingState = RecordingStateStored
		}
	}
	return nil
}

// MarkCallEnded records when the call of a row written while it was up did end
// (CDR.CallEndsByAt). A call with no such row is left alone.
func (l *LedgerStore) MarkCallEnded(ctx context.Context, callID uuid.UUID, endedAt time.Time) error {
	return l.q.MarkCallEnded(ctx, queries.MarkCallEndedParams{CallID: callID,
		EndedAt: pgtype.Timestamptz{Time: endedAt, Valid: true}})
}

// MarkCallEndedBy records which side ended the carrier-facing leg of a call
// whose row does not say (CDRTechEndedBy), and on the campaign attempt the row
// finished. The bot writes the row of a call it finishes, and only the switch
// knows how the leg ended. A row that says already is left alone. No webhook
// delivery follows: the one queued with the row stands.
func (l *LedgerStore) MarkCallEndedBy(ctx context.Context, callID uuid.UUID, endedBy string) error {
	return txFor(ctx, l.pool, func(q *queries.Queries) error {
		n, err := q.MarkCallEndedBy(ctx, queries.MarkCallEndedByParams{CallID: callID, EndedBy: endedBy})
		if err != nil || n == 0 {
			return err
		}
		return q.SetAttemptEndedBy(ctx, queries.SetAttemptEndedByParams{CallID: callID, EndedBy: endedBy})
	})
}

// SetClock replaces the clock a row's RecordingState is derived with, and the
// one that says whether a reported call can still be up. For tests.
func (l *LedgerStore) SetClock(now func() time.Time) { l.now = now }

func (l *LedgerStore) clock() time.Time {
	if l.now != nil {
		return l.now()
	}
	return time.Now()
}

const (
	QueueEventJoined    = "JOINED"
	QueueEventLeft      = "LEFT"
	QueueEventOffered   = "OFFERED"
	QueueEventBridged   = "BRIDGED"
	QueueEventAbandoned = "ABANDONED"
)

// InsertQueueEvent records one member movement.
func (l *LedgerStore) InsertQueueEvent(ctx context.Context, occurredAt time.Time,
	callID *uuid.UUID, queueID uuid.UUID, event string, agentID *uuid.UUID, waitMs int) error {
	return l.q.InsertQueueEvent(ctx, queries.InsertQueueEventParams{
		OccurredAt: stamp(occurredAt), CallID: callID, QueueID: queueID,
		Event: event, AgentID: agentID, WaitMs: int32(waitMs),
	})
}

// Audit records an administrative action against who did it.
func (l *LedgerStore) Audit(ctx context.Context, who AuditSubject,
	action, targetKind, targetID string, detail map[string]any, ip string) error {
	encoded, err := marshalOr(detail, "{}")
	if err != nil {
		return err
	}
	var addr *netip.Addr
	if parsed, parseErr := netip.ParseAddr(ip); parseErr == nil {
		addr = &parsed
	}
	return l.q.InsertAuditLog(ctx, queries.InsertAuditLogParams{
		ActorID: who.ActorID, Action: action,
		TargetKind: targetKind, TargetID: targetID,
		Detail: encoded, IP: addr,
		SubjectKind: nullableText(who.Kind), SubjectID: who.ID,
		SubjectName: who.Name, AgentID: who.AgentID,
	})
}

// nullableText keeps an unset subject out of the column as NULL rather than
// as an empty string: a row written before keys existed and a row whose
// subject is genuinely unknown are the same fact, and both are "nothing here"
// rather than "a kind whose name is the empty string".
func nullableText(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

//
// Reports.
//

// Overview is the headline numbers for a period.
type Overview struct {
	TotalCalls        int     `json:"totalCalls"`
	AnsweredCalls     int     `json:"answeredCalls"`
	AbandonedCalls    int     `json:"abandonedCalls"`
	ContainedCalls    int     `json:"containedCalls"`
	QueueCalls        int     `json:"queueCalls"`
	AnsweredWithinSLA int     `json:"answeredWithinSla"`
	AvgWaitSec        float64 `json:"avgWaitSec"`
	AvgTalkSec        float64 `json:"avgTalkSec"`
	AvgBotSec         float64 `json:"avgBotSec"`
}

// QueueReport is one queue's period numbers.
type QueueReport struct {
	QueueID           *uuid.UUID `json:"queueId"`
	TotalCalls        int        `json:"totalCalls"`
	AnsweredCalls     int        `json:"answeredCalls"`
	AbandonedCalls    int        `json:"abandonedCalls"`
	AnsweredWithinSLA int        `json:"answeredWithinSla"`
	AvgWaitSec        float64    `json:"avgWaitSec"`
	MaxWaitSec        int        `json:"maxWaitSec"`
	AvgTalkSec        float64    `json:"avgTalkSec"`
}

// DailyReport is one day's counts, for charts.
type DailyReport struct {
	// Day is the calendar date, as its midnight in UTC whatever the zone it was
	// cut in.
	Day            time.Time `json:"day"`
	TotalCalls     int       `json:"totalCalls"`
	AnsweredCalls  int       `json:"answeredCalls"`
	ContainedCalls int       `json:"containedCalls"`
	AbandonedCalls int       `json:"abandonedCalls"`
}

// ReportOverview aggregates the period's headline numbers.
func (l *LedgerStore) ReportOverview(ctx context.Context, from, to time.Time, queueID *uuid.UUID) (Overview, error) {
	row, err := l.q.ReportOverview(ctx, queries.ReportOverviewParams{
		StartedAt: stamp(from), StartedAt_2: stamp(to), QueueID: queueID, Now: stamp(l.clock()),
	})
	if err != nil {
		return Overview{}, err
	}
	return Overview{
		TotalCalls:        int(row.TotalCalls),
		AnsweredCalls:     int(row.AnsweredCalls),
		AbandonedCalls:    int(row.AbandonedCalls),
		ContainedCalls:    int(row.ContainedCalls),
		QueueCalls:        int(row.QueueCalls),
		AnsweredWithinSLA: int(row.AnsweredWithinSla),
		AvgWaitSec:        row.AvgWaitSec,
		AvgTalkSec:        row.AvgTalkSec,
		AvgBotSec:         row.AvgBotSec,
	}, nil
}

func (l *LedgerStore) ReportByQueue(ctx context.Context, from, to time.Time) ([]QueueReport, error) {
	rows, err := l.q.ReportByQueue(ctx, queries.ReportByQueueParams{
		StartedAt: stamp(from), StartedAt_2: stamp(to), Now: stamp(l.clock()),
	})
	if err != nil {
		return nil, err
	}
	out := make([]QueueReport, 0, len(rows))
	for _, row := range rows {
		out = append(out, QueueReport{
			QueueID:           row.QueueID,
			TotalCalls:        int(row.TotalCalls),
			AnsweredCalls:     int(row.AnsweredCalls),
			AbandonedCalls:    int(row.AbandonedCalls),
			AnsweredWithinSLA: int(row.AnsweredWithinSla),
			AvgWaitSec:        row.AvgWaitSec,
			MaxWaitSec:        int(row.MaxWaitSec),
			AvgTalkSec:        row.AvgTalkSec,
		})
	}
	return out, nil
}

// AgentDay is one agent's own day: what they handled, and what the time went
// on. The totals ride along with the averages so every number on the screen
// can be checked against them rather than believed.
type AgentDay struct {
	CallsHandled int `json:"callsHandled"`
	TalkSec      int `json:"talkSec"`
	WrapUpSec    int `json:"wrapUpSec"`
	SignedInSec  int `json:"signedInSec"`
	AvgHandleSec int `json:"avgHandleSec"`
	AvgWrapUpSec int `json:"avgWrapUpSec"`
	OccupancyPct int `json:"occupancyPct"`

	// The after-call records opened for this agent, and how many of them they
	// confirmed. Since the platform opens one per finished call, the share is
	// how much of the day's after-call work somebody actually looked at.
	WrapUpsOpened    int `json:"wrapUpsOpened"`
	WrapUpsConfirmed int `json:"wrapUpsConfirmed"`
	ConfirmedPct     int `json:"confirmedPct"`
}

// ReportAgentDay aggregates one agent's window from the ledger and their
// presence history.
//
// Handle time is talk plus after-call work, which is what the agent was busy
// with; occupancy is that against the time they were signed in at all. The
// averages are derived here rather than in SQL so the arithmetic — including
// what happens on a day with no calls — is testable without a database.
func (l *LedgerStore) ReportAgentDay(ctx context.Context, agentID uuid.UUID, from, to time.Time) (AgentDay, error) {
	row, err := l.q.ReportAgentToday(ctx, queries.ReportAgentTodayParams{
		FromAt: stamp(from), ToAt: stamp(to), AgentID: &agentID,
	})
	if err != nil {
		return AgentDay{}, err
	}
	return agentDay(int(row.CallsHandled), int(row.TalkSec), int(row.WrapUpSec),
		int(row.WrapUps), int(row.SignedInSec),
		int(row.WrapUpsOpened), int(row.WrapUpsConfirmed)), nil
}

// agentDay derives the averages. Separated from the query because every
// interesting case is a division by something that can be zero.
func agentDay(callsHandled, talkSec, wrapUpSec, wrapUps, signedInSec,
	wrapUpsOpened, wrapUpsConfirmed int) AgentDay {
	day := AgentDay{
		CallsHandled: callsHandled, TalkSec: talkSec,
		WrapUpSec: wrapUpSec, SignedInSec: signedInSec,
		WrapUpsOpened: wrapUpsOpened, WrapUpsConfirmed: wrapUpsConfirmed,
	}
	if wrapUpsOpened > 0 {
		day.ConfirmedPct = wrapUpsConfirmed * 100 / wrapUpsOpened
	}
	busy := talkSec + wrapUpSec
	if callsHandled > 0 {
		day.AvgHandleSec = busy / callsHandled
	}
	if wrapUps > 0 {
		day.AvgWrapUpSec = wrapUpSec / wrapUps
	}
	if signedInSec > 0 {
		// Busy can exceed signed-in time by a second or two at the edges of
		// the window — a call that started before it, a rounded interval — and
		// an occupancy over 100% reads as a bug rather than as rounding.
		day.OccupancyPct = min(100, busy*100/signedInSec)
	}
	return day
}

// ReportDaily aggregates per calendar day of zone. The days are cut here and not
// in the query, whose session has a zone of its own.
func (l *LedgerStore) ReportDaily(ctx context.Context, from, to time.Time, zone *time.Location) ([]DailyReport, error) {
	span, err := l.q.ReportDailySpan(ctx, queries.ReportDailySpanParams{
		StartedFrom: stamp(from), StartedTo: stamp(to),
	})
	if err != nil {
		return nil, err
	}
	if !span.FirstAt.Valid {
		return []DailyReport{}, nil
	}
	// DayStarts leaves its end out, and the last call belongs to a day.
	end := span.LastAt.Time.Add(time.Microsecond)
	days := campaign.ReportFilter{From: &span.FirstAt.Time, To: &end, Zone: zone}.DayStarts()
	starts := make([]pgtype.Timestamptz, len(days))
	for i, day := range days {
		starts[i] = stamp(day)
	}
	rows, err := l.q.ReportDaily(ctx, queries.ReportDailyParams{
		DayStarts: starts, FirstAt: span.FirstAt, LastAt: span.LastAt,
	})
	if err != nil {
		return nil, err
	}
	out := make([]DailyReport, 0, len(rows))
	for _, row := range rows {
		// width_bucket counts from 1.
		y, m, d := days[row.Day-1].In(zone).Date()
		out = append(out, DailyReport{
			Day:            time.Date(y, m, d, 0, 0, 0, 0, time.UTC),
			TotalCalls:     int(row.TotalCalls),
			AnsweredCalls:  int(row.AnsweredCalls),
			ContainedCalls: int(row.ContainedCalls),
			AbandonedCalls: int(row.AbandonedCalls),
		})
	}
	return out, nil
}

//
// Helpers.
//

// stamp converts a time to its column form; the zero time becomes NULL.
func stamp(t time.Time) pgtype.Timestamptz {
	if t.IsZero() {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{Time: t, Valid: true}
}

// marshalOr encodes v, mapping nil to a JSON zero value so columns never hold
// the string "null".
func marshalOr(v any, empty string) ([]byte, error) {
	if v == nil {
		return []byte(empty), nil
	}
	encoded, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	if string(encoded) == "null" {
		return []byte(empty), nil
	}
	return encoded, nil
}

// QueueEvent is one movement of a caller through a queue.
//
// The CDR says how a call ended; these say how routing behaved on the way
// there. A call offered once and a call offered thirty-three times are the
// same abandoned row in the CDR.
type QueueEvent struct {
	OccurredAt time.Time
	QueueID    uuid.UUID
	Event      string
	AgentID    *uuid.UUID
	WaitMs     int
}

// QueueEventsByCall reads one call's journey through the queues, oldest first.
func (l *LedgerStore) QueueEventsByCall(ctx context.Context, callID uuid.UUID) ([]QueueEvent, error) {
	rows, err := l.q.QueueEventsByCall(ctx, &callID)
	if err != nil {
		return nil, err
	}
	out := make([]QueueEvent, 0, len(rows))
	for _, row := range rows {
		out = append(out, QueueEvent{
			OccurredAt: row.OccurredAt.Time,
			QueueID:    row.QueueID,
			Event:      row.Event,
			AgentID:    row.AgentID,
			WaitMs:     int(row.WaitMs),
		})
	}
	return out, nil
}

// AuditEntry is one recorded change, with the actor's name resolved.
type AuditEntry struct {
	ID            int64
	OccurredAt    time.Time
	ActorID       *uuid.UUID
	ActorUsername string
	Action        string
	TargetKind    string
	TargetID      string
	Detail        map[string]any
	IP            string

	// Who authenticated, and as whom. SubjectKind is USER or API_KEY;
	// SubjectID lives in that kind's own id space, which is why the kind is
	// read alongside it and never inferred. SubjectName was snapshotted at
	// write time so a revoked key and a deleted account are both still
	// nameable. AgentID is the agent identity the request acted as — the
	// difference between "Mina went ready" and "the CRM put Mina ready".
	SubjectKind string
	SubjectID   *uuid.UUID
	SubjectName string
	AgentID     *uuid.UUID
}

// AuditSubject is who a recorded action is attributed to. It travels with the
// action rather than being derived from it: by the time the row is written,
// the request has finished and there is nothing left to ask.
type AuditSubject struct {
	// ActorID is the user account, nil where no signed-in account made the
	// request. This column is not repurposed, because GET /audit-logs already
	// returns it.
	ActorID *uuid.UUID

	Kind    string
	ID      *uuid.UUID
	Name    string
	AgentID *uuid.UUID
}

// AuditFilter narrows the trail. A zero field is no constraint.
type AuditFilter struct {
	ActorID      *uuid.UUID
	ActionPrefix string
	From, To     time.Time
	Limit        int
	Offset       int
}

// ListAuditLogs pages the audit trail, newest first, with the total matching
// the filter so a page can say how much it is a page of.
func (l *LedgerStore) ListAuditLogs(ctx context.Context, f AuditFilter) ([]AuditEntry, int64, error) {
	if f.Limit <= 0 {
		f.Limit = 50
	}
	prefix := (*string)(nil)
	if f.ActionPrefix != "" {
		prefix = &f.ActionPrefix
	}
	from, to := stampOrNull(f.From), stampOrNull(f.To)

	rows, err := l.q.ListAuditLogs(ctx, queries.ListAuditLogsParams{
		Limit: int32(f.Limit), Offset: int32(f.Offset),
		ActorID: f.ActorID, ActionPrefix: prefix, FromAt: from, ToAt: to,
	})
	if err != nil {
		return nil, 0, err
	}
	total, err := l.q.CountAuditLogs(ctx, queries.CountAuditLogsParams{
		ActorID: f.ActorID, ActionPrefix: prefix, FromAt: from, ToAt: to,
	})
	if err != nil {
		return nil, 0, err
	}

	out := make([]AuditEntry, 0, len(rows))
	for _, row := range rows {
		entry := AuditEntry{
			ID: row.ID, OccurredAt: row.OccurredAt.Time, ActorID: row.ActorID,
			ActorUsername: row.ActorUsername, Action: row.Action,
			TargetKind: row.TargetKind, TargetID: row.TargetID,
			SubjectKind: row.SubjectKind, SubjectID: row.SubjectID,
			SubjectName: row.SubjectName, AgentID: row.AgentID,
		}
		if row.IP != nil {
			entry.IP = row.IP.String()
		}
		// A detail that will not unmarshal is reported as empty rather than
		// failing the page: one unreadable row must not hide every other
		// change an operator is looking for.
		if len(row.Detail) > 0 {
			_ = json.Unmarshal(row.Detail, &entry.Detail)
		}
		out = append(out, entry)
	}
	return out, total, nil
}

// stampOrNull renders a zero time as SQL NULL, which the filters read as "no
// constraint".
func stampOrNull(t time.Time) pgtype.Timestamptz {
	if t.IsZero() {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{Time: t, Valid: true}
}

// ExpiredRecordings lists recordings past their retention period, oldest
// first.
func (s *LedgerStore) ExpiredRecordings(ctx context.Context, retentionDays, limit int) (
	[]recording.Expired, error) {
	rows, err := s.q.ExpiredRecordings(ctx, queries.ExpiredRecordingsParams{
		RetentionDays: int32(retentionDays),
		MaxRows:       int32(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("list expired recordings: %w", err)
	}
	out := make([]recording.Expired, 0, len(rows))
	for _, r := range rows {
		out = append(out, recording.Expired{ID: r.ID, Key: r.ObjectKey})
	}
	return out, nil
}

func (s *LedgerStore) MarkRecordingDeleted(ctx context.Context, id uuid.UUID) error {
	if err := s.q.MarkRecordingDeleted(ctx, id); err != nil {
		return fmt.Errorf("mark recording %s deleted: %w", id, err)
	}
	return nil
}

// MarkTranscriptHeard folds into a stored line's content how much of it the
// caller heard — "NONE" or "PARTIAL", and playedMs for PARTIAL — learned only
// after the row was written (#579).
func (l *LedgerStore) MarkTranscriptHeard(ctx context.Context, callID uuid.UUID, seq int, heard string, playedMs *int32) error {
	patch := map[string]any{"heard": heard}
	if playedMs != nil {
		patch["playedMs"] = *playedMs
	}
	raw, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	return l.q.UpdateTranscriptLineContent(ctx, queries.UpdateTranscriptLineContentParams{
		CallID: callID,
		Seq:    int32(seq),
		Patch:  raw,
	})
}
