// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
	"github.com/rasonyang/ai-native-callcenter/internal/store/queries"
)

// LeadJudgeStore is what the judge of campaign leads reads and writes
// (internal/leadjudge, design 10 section 11.1). The attempt rows are its
// queue: a CDR marks a judgement owed (attemptFinisher.fromCDR), a verdict or
// the deadline settles it.
type LeadJudgeStore struct {
	pool *pgxpool.Pool
	q    *queries.Queries
	// instanceID is the owner whose owed judgements the scan requests.
	instanceID string
	onFiled    func(Callback)
}

func (s *Store) LeadJudgements() *LeadJudgeStore {
	return &LeadJudgeStore{pool: s.Pool, q: s.Queries, instanceID: s.InstanceID, onFiled: s.OnCallbackFiled}
}

// LeadJudgement is one owed (or settled) judgement and what it reads besides
// the transcript.
type LeadJudgement struct {
	CallID uuid.UUID
	// Verdict is PENDING while the judgement is owed; empty when none was.
	Verdict campaign.LeadVerdict
	// DeclaredLeadIntent and LeadNotes are the lead the flow recorded: the
	// intent of the phase it reached, or of the model's record_lead, and its
	// rendered notes.
	DeclaredLeadIntent campaign.LeadIntent
	LeadNotes          string
	// Language is the call's, from its CDR.
	Language string
	// BotSec is the CDR's time the callee spent with the bot; 0 when the CDR
	// has none.
	BotSec int
	// BillSec is the CDR's billed time, answer to end; 0 when the CDR has none.
	BillSec int
	// DeadlineAt is when a verdict stops being accepted.
	DeadlineAt time.Time
}

// LeadJudgement reads the judgement of one call. campaign.ErrNoAttempt when
// no attempt carries the call.
func (j *LeadJudgeStore) LeadJudgement(ctx context.Context, callID uuid.UUID) (LeadJudgement, error) {
	att, err := j.q.GetAttemptByCall(ctx, callID)
	if errors.Is(err, pgx.ErrNoRows) {
		return LeadJudgement{}, campaign.ErrNoAttempt
	}
	if err != nil {
		return LeadJudgement{}, err
	}
	out := LeadJudgement{
		CallID:             callID,
		Verdict:            campaign.LeadVerdict(deref(att.LeadVerdict)),
		DeclaredLeadIntent: campaign.LeadIntent(deref(att.DeclaredLeadIntent)),
		LeadNotes:          deref(att.LeadNotes),
		DeadlineAt:         att.LeadJudgeDeadlineAt.Time,
	}
	row, err := j.q.GetCDR(ctx, callID)
	switch {
	case err == nil:
		out.Language, out.BotSec, out.BillSec = row.Language, int(row.BotSec), int(row.BillSec)
	case !errors.Is(err, pgx.ErrNoRows):
		return LeadJudgement{}, err
	}
	return out, nil
}

// ListTranscript reads a call's transcript in order.
func (j *LeadJudgeStore) ListTranscript(ctx context.Context, callID uuid.UUID) ([]TranscriptLine, error) {
	rows, err := j.q.ListTranscripts(ctx, callID)
	if err != nil {
		return nil, err
	}
	return transcriptLines(rows), nil
}

// PendingLeadJudgement is an owed judgement still in time. It became owed
// campaign.LeadJudgeDeadline before DeadlineAt, when the call's CDR was
// written.
type PendingLeadJudgement struct {
	CallID uuid.UUID
	// DeclaredLeadIntent is the lead the flow recorded (NONE when none). HIGH
	// and MEDIUM mark a call judged for its declared lead; any other value a
	// call judged only for its duration (see IsDeclaredLead).
	DeclaredLeadIntent campaign.LeadIntent
	DeadlineAt         time.Time
}

// IsDeclaredLead reports whether the call declared a HIGH or MEDIUM lead: the
// class a judge under load takes before calls judged only for their duration.
func (p PendingLeadJudgement) IsDeclaredLead() bool {
	return campaign.IsLeadJudgeable(p.DeclaredLeadIntent)
}

// PendingLeadJudgements lists up to limit owed judgements still in time:
// calls that declared a HIGH or MEDIUM lead first, then calls judged only for
// their duration, each by soonest deadline.
func (j *LeadJudgeStore) PendingLeadJudgements(ctx context.Context, limit int) ([]PendingLeadJudgement, error) {
	rows, err := j.q.PendingLeadJudgements(ctx, queries.PendingLeadJudgementsParams{
		OwnerInstanceID: optionalText(j.instanceID), RowLimit: int32(limit),
	})
	if err != nil {
		return nil, err
	}
	out := make([]PendingLeadJudgement, 0, len(rows))
	for _, r := range rows {
		out = append(out, PendingLeadJudgement{
			CallID: r.CallID, DeclaredLeadIntent: campaign.LeadIntent(deref(r.DeclaredLeadIntent)),
			DeadlineAt: r.LeadJudgeDeadlineAt.Time,
		})
	}
	return out, nil
}

// ApplyLeadVerdict settles an owed judgement with a verdict, in one
// transaction: the verdict, its reason and, for NOT_JUDGED, its cause (required
// then, refused with any other verdict), the effective lead it leaves
// (campaign.LeadAfterVerdict), the contact's lead while this attempt is still
// its latest, the callback that lead files if the campaign calls it back, and
// the call's webhook deliveries rebuilt from the rows and released. A call that declared no lead and is not
// CONFIRMED keeps no lead: its attempt's lead stays unset.
//
// It applies only while the judgement is PENDING and its deadline (the
// database's clock) has not passed. applied is false, and nothing is written,
// when it is too late, already settled, or there is no such attempt: a late
// verdict is discarded so the record agrees with what the receiver was sent.
func (j *LeadJudgeStore) ApplyLeadVerdict(ctx context.Context, callID uuid.UUID, verdict campaign.LeadVerdict,
	reason string, cause campaign.LeadVerdictCause) (lead campaign.LeadIntent, applied bool, err error) {
	if !verdict.IsFinal() {
		return "", false, fmt.Errorf("campaign: %q is not a verdict", verdict)
	}
	if isNotJudged := verdict == campaign.VerdictNotJudged; isNotJudged != (cause != "") ||
		(cause != "" && !cause.IsValid()) {
		return "", false, fmt.Errorf("campaign: cause %q does not go with verdict %q (NOT_JUDGED takes one cause, no other verdict any)", cause, verdict)
	}
	var filed *Callback
	err = txFor(ctx, j.pool, func(q *queries.Queries) error {
		att, err := q.LockAttemptByCall(ctx, callID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("lock attempt: %w", err)
		}
		if campaign.LeadVerdict(deref(att.LeadVerdict)) != campaign.VerdictPending {
			return nil
		}
		declared := campaign.LeadIntent(deref(att.DeclaredLeadIntent))
		after := campaign.LeadAfterVerdict(declared, verdict)
		// A lead that stays as declared is not written: a call that declared
		// none holds no lead (NULL), not NONE.
		var written *string
		if after != declared {
			written = textPtr(string(after))
		}
		row, err := q.SettleLeadVerdict(ctx, queries.SettleLeadVerdictParams{
			ID: att.ID, LeadVerdict: textPtr(string(verdict)), LeadVerdictReason: textPtr(reason),
			LeadVerdictCause: textPtr(string(cause)), LeadIntent: written,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("settle the verdict: %w", err)
		}
		if filed, err = settleJudgedLead(ctx, q, row, declared); err != nil {
			return err
		}
		if err := releaseJudgedDeliveries(ctx, q, row); err != nil {
			return err
		}
		lead, applied = after, true
		return nil
	})
	if err != nil {
		return "", false, err
	}
	announceFiled(j.onFiled, filed)
	return lead, applied, nil
}

// ExpireLeadJudgements settles up to limit owed judgements whose deadline has
// passed as NOT_JUDGED, cause DEADLINE_PASSED: the declared lead stands and
// files its callback if the campaign calls it back. Their webhook deliveries are left as they are: queued while the
// verdict was awaited, they already say NOT_JUDGED, and go out by themselves
// when their hold ends. It returns the calls it settled.
func (j *LeadJudgeStore) ExpireLeadJudgements(ctx context.Context, limit int) ([]uuid.UUID, error) {
	ids, err := j.q.ExpiredLeadJudgements(ctx, int32(limit))
	if err != nil {
		return nil, err
	}
	var settled []uuid.UUID
	for _, callID := range ids {
		var ok bool
		var filed *Callback
		err := txFor(ctx, j.pool, func(q *queries.Queries) error {
			row, err := q.ExpireLeadJudgement(ctx, callID)
			if errors.Is(err, pgx.ErrNoRows) {
				// A verdict, or another sweep, got there first.
				return nil
			}
			if err != nil {
				return fmt.Errorf("expire the judgement: %w", err)
			}
			ok = true
			filed, err = settleJudgedLead(ctx, q, row, campaign.LeadIntent(deref(row.DeclaredLeadIntent)))
			return err
		})
		if err != nil {
			return settled, err
		}
		announceFiled(j.onFiled, filed)
		if ok {
			settled = append(settled, callID)
		}
	}
	return settled, nil
}

// settleJudgedLead applies a settled judgement beyond the attempt row, in the
// caller's transaction: the contact's lead when it moved and this attempt is
// still the contact's latest, and the callback leadSideEffects held back while
// the judgement was owed, if the campaign calls the final lead back. Retry and
// redial state are not recomputed: the call was answered. The callback comes
// back for the caller to announce once its transaction holds.
func settleJudgedLead(ctx context.Context, q *queries.Queries, row queries.CampaignAttempt, declared campaign.LeadIntent) (*Callback, error) {
	lead := campaign.LeadIntent(deref(row.LeadIntent))
	if lead == "" {
		// A call that declared none holds no lead; its contact's lead is not
		// this verdict's to change.
		lead = declared
	}
	if lead != declared {
		if _, err := q.SetContactLeadOfAttempt(ctx, queries.SetContactLeadOfAttemptParams{
			ID: row.CampaignContactID, LeadIntent: textPtr(string(lead)), AttemptID: row.ID,
		}); err != nil {
			return nil, fmt.Errorf("move the contact's lead: %w", err)
		}
	}
	if !isInterest(lead) {
		return nil, nil
	}
	camRow, err := q.GetCampaign(ctx, row.CampaignID)
	if err != nil {
		return nil, fmt.Errorf("get campaign: %w", err)
	}
	cam, err := campaignOfGet(camRow)
	if err != nil {
		return nil, err
	}
	return leadSideEffects(ctx, q, row, cam, lead)
}

// releaseJudgedDeliveries rebuilds the call's webhook payload from the ledger
// row and the settled attempt and queues it due now: a delivery still held
// unattempted has its payload replaced, as a fuller CDR's would be, and goes
// out at once with the final lead, or is dropped when the subscription's
// leadIntent does not list that lead.
func releaseJudgedDeliveries(ctx context.Context, q *queries.Queries, row queries.CampaignAttempt) error {
	cdrRow, err := q.GetCDR(ctx, row.CallID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the CDR: %w", err)
	}
	rows := []CDR{fromRow(cdrRow, time.Now())}
	if err := restoreRecorded(ctx, q, rows); err != nil {
		return fmt.Errorf("read the CDR's recording: %w", err)
	}
	cdr := rows[0]
	campaignID := row.CampaignID
	cdr.CampaignID = &campaignID
	setCDRLead(&cdr, row.LeadIntent, row.DeclaredLeadIntent, row.LeadVerdict, row.LeadVerdictReason,
		row.LeadVerdictCause)
	return enqueueFor(ctx, q, deliveredCDR(cdr), nil)
}
