// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
	"github.com/rasonyang/ai-native-callcenter/internal/store/queries"
)

// DialerStore is everything the dialer's actor reads and writes. It adds the
// admission queries to the campaign and attempt stores, and keeps the clock
// out of SQL: every time that decides something is passed in.
type DialerStore struct {
	pool      *pgxpool.Pool
	q         *queries.Queries
	campaigns *CampaignStore
	attempts  *AttemptStore
}

// Dialer returns the dialer's store.
func (s *Store) Dialer() *DialerStore {
	return &DialerStore{pool: s.Pool, q: s.Queries, campaigns: s.Campaigns(), attempts: s.Attempts()}
}

// RunningCampaigns lists the campaigns that dial, oldest start first.
func (d *DialerStore) RunningCampaigns(ctx context.Context) ([]campaign.Campaign, error) {
	rows, err := d.q.ListRunningCampaigns(ctx)
	if err != nil {
		return nil, fmt.Errorf("list running campaigns: %w", err)
	}
	out := make([]campaign.Campaign, 0, len(rows))
	for _, r := range rows {
		c, err := campaignOf(r.Campaign, r.DidNumber)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

// Campaign reads one campaign.
func (d *DialerStore) Campaign(ctx context.Context, id uuid.UUID) (campaign.Campaign, error) {
	return d.campaigns.Get(ctx, id)
}

// Start, Pause, Resume and Cancel are the conditional status updates of the
// campaign store; the dialer's actor is the only caller.
func (d *DialerStore) Start(ctx context.Context, id uuid.UUID) (campaign.Campaign, error) {
	return d.campaigns.Start(ctx, id)
}

func (d *DialerStore) Pause(ctx context.Context, id uuid.UUID) (campaign.Campaign, error) {
	return d.campaigns.Pause(ctx, id)
}

func (d *DialerStore) Resume(ctx context.Context, id uuid.UUID) (campaign.Campaign, error) {
	return d.campaigns.Resume(ctx, id)
}

func (d *DialerStore) Cancel(ctx context.Context, id uuid.UUID) (campaign.Campaign, error) {
	return d.campaigns.Cancel(ctx, id)
}

// Due returns the campaign's contacts that are due at now and pass every
// filter that SQL can apply: ACTIVE, not on the do-not-call list, no attempt
// in flight for the number anywhere, and not reached by another campaign
// within frequency. The calling window is the caller's to apply.
func (d *DialerStore) Due(ctx context.Context, campaignID uuid.UUID, now time.Time,
	frequency time.Duration, limit int) ([]campaign.Contact, error) {
	rows, err := d.q.DueCampaignContacts(ctx, queries.DueCampaignContactsParams{
		CampaignID: campaignID, Now: ts(now), FrequencySec: frequency.Seconds(), RowLimit: int32(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("due contacts of %s: %w", campaignID, err)
	}
	out := make([]campaign.Contact, 0, len(rows))
	for _, r := range rows {
		c, err := contactOf(r)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

// HeldByFrequency returns due contacts another campaign reached within the
// window, with the time of that touch.
func (d *DialerStore) HeldByFrequency(ctx context.Context, campaignID uuid.UUID, now time.Time,
	frequency time.Duration, limit int) ([]campaign.Held, error) {
	rows, err := d.q.HeldByFrequency(ctx, queries.HeldByFrequencyParams{
		CampaignID: campaignID, Now: ts(now), FrequencySec: frequency.Seconds(), RowLimit: int32(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("held contacts of %s: %w", campaignID, err)
	}
	out := make([]campaign.Held, len(rows))
	for i, r := range rows {
		out[i] = campaign.Held{ContactID: r.ID, TimeZone: deref(r.TimeZone), LastTouch: r.LastTouch.Time}
	}
	return out, nil
}

// Defer moves contacts to a later due time, leaving the mark of the hold that
// moved them (campaign.HoldNone for a calling window's deferral) and clearing
// the other. A contact that is no longer waiting (claimed for a dial,
// finished) or whose time is already later is left alone.
func (d *DialerStore) Defer(ctx context.Context, ids []uuid.UUID, at []time.Time, hold campaign.HoldKind) error {
	if len(ids) == 0 {
		return nil
	}
	ats := make([]pgtype.Timestamptz, len(at))
	for i, t := range at {
		ats[i] = ts(t)
	}
	_, err := d.q.DeferContacts(ctx, queries.DeferContactsParams{Ids: ids, Ats: ats, Hold: string(hold)})
	return err
}

// Waiting pages the campaign's ACTIVE contacts that are due later than now and
// carry no hold mark, in id order after afterID (uuid.Nil for the first page),
// at most limit of them: what a re-arm judges again after a calling window or
// the outer hours changed.
func (d *DialerStore) Waiting(ctx context.Context, campaignID uuid.UUID, now time.Time,
	afterID uuid.UUID, limit int) ([]campaign.Waiting, error) {
	rows, err := d.q.ListWaitingContacts(ctx, queries.ListWaitingContactsParams{
		CampaignID: campaignID, Now: ts(now), AfterID: afterID, RowLimit: int32(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("waiting contacts of %s: %w", campaignID, err)
	}
	out := make([]campaign.Waiting, len(rows))
	for i, r := range rows {
		out[i] = campaign.Waiting{
			ContactID: r.ID, CampaignID: campaignID, TimeZone: deref(r.TimeZone),
			NextAttemptAt: r.NextAttemptAt.Time, RetryAt: timeOrNil(r.RetryAt),
		}
	}
	return out, nil
}

// Rearm moves each judged contact to its new due time (at is parallel to
// judged) and reports how many it moved. A contact whose due time, retry time
// or marks are no longer what was judged (claimed for a dial, settled again,
// held, finished) is left alone, and no contact's retry time or marks are
// written.
func (d *DialerStore) Rearm(ctx context.Context, judged []campaign.Waiting, at []time.Time) (int, error) {
	if len(judged) != len(at) {
		return 0, fmt.Errorf("rearm: %d contacts and %d times", len(judged), len(at))
	}
	if len(judged) == 0 {
		return 0, nil
	}
	ids, judgedAts, retryAts, ats := judgedArrays(judged, at)
	n, err := d.q.RearmContacts(ctx, queries.RearmContactsParams{Ids: ids, JudgedAts: judgedAts, RetryAts: retryAts, Ats: ats})
	if err != nil {
		return 0, fmt.Errorf("rearm contacts: %w", err)
	}
	return int(n), nil
}

// judgedArrays is what a guarded re-arm writes, as parallel arrays: each
// judged contact's id, the due time and retry time it was judged from (a NULL
// retry time for none), and its new due time.
func judgedArrays(judged []campaign.Waiting, at []time.Time) (ids []uuid.UUID, judgedAts, retryAts, ats []pgtype.Timestamptz) {
	n := len(judged)
	ids = make([]uuid.UUID, n)
	judgedAts, retryAts, ats = make([]pgtype.Timestamptz, n), make([]pgtype.Timestamptz, n), make([]pgtype.Timestamptz, n)
	for i, w := range judged {
		ids[i], judgedAts[i], ats[i] = w.ContactID, ts(w.NextAttemptAt), ts(at[i])
		if w.RetryAt != nil {
			retryAts[i] = ts(*w.RetryAt)
		}
	}
	return ids, judgedAts, retryAts, ats
}

// Pending says where the campaign's contact list stands at now.
func (d *DialerStore) Pending(ctx context.Context, campaignID uuid.UUID, now time.Time) (campaign.Pending, error) {
	r, err := d.q.CampaignPending(ctx, queries.CampaignPendingParams{CampaignID: campaignID, Now: ts(now)})
	if err != nil {
		return campaign.Pending{}, fmt.Errorf("pending contacts of %s: %w", campaignID, err)
	}
	return campaign.Pending{
		ActiveTotal: int(r.ActiveTotal), DueNow: int(r.DueNow), AllTotal: int(r.AllTotal),
		NextFuture: timeOrNil(r.NextFuture),
	}, nil
}

// FrequencyHold is when the cross-campaign frequency window stops holding the
// contact back, nil when no other campaign's touch within the window does (a
// number on the list of test numbers is never held).
func (d *DialerStore) FrequencyHold(ctx context.Context, contactID uuid.UUID, now time.Time,
	frequency time.Duration) (*time.Time, error) {
	r, err := d.q.ContactFrequencyTouch(ctx, queries.ContactFrequencyTouchParams{
		ContactID: contactID, Now: ts(now), FrequencySec: frequency.Seconds(),
	})
	if err != nil {
		return nil, fmt.Errorf("frequency hold of contact %s: %w", contactID, err)
	}
	if !r.Valid {
		return nil, nil
	}
	end := r.Time.Add(frequency)
	return &end, nil
}

// HeldOnTestNumbers lists the contacts of RUNNING campaigns that the frequency
// window or the daily dial cap deferred (and only those: the ones carrying a
// mark) and whose number is on the list of test numbers: ACTIVE, due later than
// now, the number not being dialled anywhere. The caller judges when each is
// due once lifted, and writes it with RearmHeld.
func (d *DialerStore) HeldOnTestNumbers(ctx context.Context, now time.Time) ([]campaign.Waiting, error) {
	rows, err := d.q.ListHeldOnTestNumbers(ctx, ts(now))
	if err != nil {
		return nil, fmt.Errorf("held contacts on test numbers: %w", err)
	}
	out := make([]campaign.Waiting, len(rows))
	for i, r := range rows {
		out[i] = campaign.Waiting{
			ContactID: r.ID, CampaignID: r.CampaignID, TimeZone: deref(r.TimeZone),
			NextAttemptAt: r.NextAttemptAt.Time, RetryAt: timeOrNil(r.RetryAt),
		}
	}
	return out, nil
}

// RearmHeld lifts the holds of contacts HeldOnTestNumbers listed: each judged
// contact gets its new due time (at is parallel to judged) and loses its mark,
// and the count lifted is returned. A contact whose due time or retry time is
// no longer what was judged, that carries no mark any more, whose number left
// the list, whose number is being dialled or whose campaign is no longer
// RUNNING is left alone. No retry time is written.
func (d *DialerStore) RearmHeld(ctx context.Context, judged []campaign.Waiting, at []time.Time) (int, error) {
	if len(judged) != len(at) {
		return 0, fmt.Errorf("rearm held: %d contacts and %d times", len(judged), len(at))
	}
	if len(judged) == 0 {
		return 0, nil
	}
	ids, judgedAts, retryAts, ats := judgedArrays(judged, at)
	n, err := d.q.RearmHeldContacts(ctx, queries.RearmHeldContactsParams{Ids: ids, JudgedAts: judgedAts, RetryAts: retryAts, Ats: ats})
	if err != nil {
		return 0, fmt.Errorf("rearm held contacts: %w", err)
	}
	return int(n), nil
}

// DialsToday counts, for each (number, day start) pair, the dials of the number
// since the day start up to now: the campaign attempts in flight or whose
// outcome counts (campaign.CountsTowardsDailyCap), from any campaign, and the
// ad-hoc outbound calls in the ledger. The result is parallel to the input. A
// number on the list of test numbers is never capped, so it counts as zero.
func (d *DialerStore) DialsToday(ctx context.Context, numbers []string, dayStarts []time.Time, now time.Time) ([]int, error) {
	if len(numbers) != len(dayStarts) {
		return nil, fmt.Errorf("dials today: %d numbers and %d day starts", len(numbers), len(dayStarts))
	}
	if len(numbers) == 0 {
		return nil, nil
	}
	starts := make([]pgtype.Timestamptz, len(dayStarts))
	for i, t := range dayStarts {
		starts[i] = ts(t)
	}
	var uncounted []string
	for _, o := range campaign.AllOutcomes() {
		if !campaign.CountsTowardsDailyCap(o) {
			uncounted = append(uncounted, string(o))
		}
	}
	rows, err := d.q.DialsTodayByNumber(ctx, queries.DialsTodayByNumberParams{
		Now: ts(now), UncountedOutcomes: uncounted, Numbers: numbers, DayStarts: starts,
	})
	if err != nil {
		return nil, fmt.Errorf("dials today: %w", err)
	}
	type key struct {
		number string
		day    int64
	}
	counts := make(map[key]int, len(rows))
	for _, r := range rows {
		counts[key{r.NumberE164, r.DayStart.Time.UnixMicro()}] = int(r.Dials)
	}
	out := make([]int, len(numbers))
	for i := range numbers {
		out[i] = counts[key{numbers[i], dayStarts[i].UnixMicro()}] // absent: listed, zero
	}
	return out, nil
}

// EarliestPending is the ACTIVE contact that is due first, nil if none waits.
func (d *DialerStore) EarliestPending(ctx context.Context, campaignID uuid.UUID) (*campaign.Contact, error) {
	r, err := d.q.EarliestPendingContact(ctx, campaignID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	c, err := contactOf(r)
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// Complete moves a RUNNING campaign with no ACTIVE contact to COMPLETED. It
// reports whether it did.
func (d *DialerStore) Complete(ctx context.Context, campaignID uuid.UUID, at time.Time) (bool, error) {
	n, err := d.q.CompleteCampaign(ctx, queries.CompleteCampaignParams{CampaignID: campaignID, At: ts(at)})
	return n > 0, err
}

// PauseFor pauses a RUNNING campaign on behalf of a breaker.
func (d *DialerStore) PauseFor(ctx context.Context, campaignID uuid.UUID, reason campaign.PauseReason) (bool, error) {
	r := string(reason)
	n, err := d.q.PauseCampaignFor(ctx, queries.PauseCampaignForParams{CampaignID: campaignID, Reason: &r})
	return n > 0, err
}

// PauseForCarrierRefusals pauses a RUNNING campaign as CARRIER_REFUSED_NUMBERS
// and puts the contacts of the run that tripped it back to ACTIVE, due at now,
// in one transaction (#804). A campaign that is not RUNNING is left alone and
// nothing is revived. It reports whether it paused and how many contacts went
// back; a contact that is no longer INVALID_NUMBER is not one of them.
func (d *DialerStore) PauseForCarrierRefusals(ctx context.Context, campaignID uuid.UUID,
	attemptIDs []uuid.UUID, now time.Time) (bool, int, error) {
	var paused bool
	var revived int64
	err := txFor(ctx, d.pool, func(q *queries.Queries) error {
		r := string(campaign.PauseCarrierRefusedNumbers)
		n, err := q.PauseCampaignFor(ctx, queries.PauseCampaignForParams{CampaignID: campaignID, Reason: &r})
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		paused = true
		revived, err = q.ReviveRefusedContacts(ctx, queries.ReviveRefusedContactsParams{
			CampaignID: campaignID, AttemptIds: attemptIDs, Now: ts(now),
		})
		return err
	})
	if err != nil {
		return false, 0, err
	}
	return paused, int(revived), nil
}

// ReviveLateRefusal puts a contact back to ACTIVE, due at now, when its
// attempt is a carrier refusal that finished after its campaign was paused as
// CARRIER_REFUSED_NUMBERS and is the contact's first. One conditional
// statement: any other campaign state, reason or contact history revives
// nothing (#804).
func (d *DialerStore) ReviveLateRefusal(ctx context.Context, contactID, attemptID uuid.UUID, now time.Time) (bool, error) {
	n, err := d.q.ReviveLateRefusal(ctx, queries.ReviveLateRefusalParams{
		ContactID: contactID, AttemptID: &attemptID, Now: ts(now), RefusalCauses: campaign.CarrierRefusalCauses(),
	})
	return n > 0, err
}

// RecentAttemptsSince is the facts the carrier-refusal breaker reads of the
// campaign's finished attempts since a time, newest first, up to limit.
func (d *DialerStore) RecentAttemptsSince(ctx context.Context, campaignID uuid.UUID,
	since time.Time, limit int) ([]campaign.RecentAttempt, error) {
	rows, err := d.q.RecentAttemptFactsSince(ctx, queries.RecentAttemptFactsSinceParams{
		CampaignID: campaignID, Since: ts(since), RowLimit: int32(limit), RefusalCauses: campaign.CarrierRefusalCauses(),
	})
	if err != nil {
		return nil, err
	}
	out := make([]campaign.RecentAttempt, 0, len(rows))
	for _, r := range rows {
		if r.Outcome == nil {
			continue
		}
		out = append(out, campaign.RecentAttempt{
			AttemptID: r.AttemptID, ContactID: r.ContactID, IsLatest: r.IsLatest, Outcome: campaign.Outcome(*r.Outcome),
			HangupCause: deref(r.HangupCause), HadEarlierRefusal: r.HadEarlierRefusal,
		})
	}
	return out, nil
}

// DNCContacts returns up to limit waiting contacts of running campaigns whose
// number is on the do-not-call list.
func (d *DialerStore) DNCContacts(ctx context.Context, limit int) ([]uuid.UUID, error) {
	return d.q.DueDNCContacts(ctx, int32(limit))
}

// MarkDialingDNC makes the contacts of calls already in flight DNC, so no
// retry follows. The calls are not touched.
func (d *DialerStore) MarkDialingDNC(ctx context.Context) error {
	_, err := d.q.MarkDialingContactsDNC(ctx)
	return err
}

// Dialing lists every attempt in flight.
func (d *DialerStore) Dialing(ctx context.Context) ([]campaign.DialingAttempt, error) {
	rows, err := d.q.ListDialingAttempts(ctx)
	if err != nil {
		return nil, fmt.Errorf("list dialing attempts: %w", err)
	}
	out := make([]campaign.DialingAttempt, len(rows))
	for i, r := range rows {
		out[i] = campaign.DialingAttempt{Attempt: attemptOf(r.CampaignAttempt), RingTimeoutSec: int(r.RingTimeoutSec)}
	}
	return out, nil
}

// RecentOutcomesSince is the campaign's finished attempts since a time, newest
// first, up to limit.
func (d *DialerStore) RecentOutcomesSince(ctx context.Context, campaignID uuid.UUID,
	since time.Time, limit int) ([]campaign.Outcome, error) {
	rows, err := d.q.RecentAttemptOutcomesSince(ctx, queries.RecentAttemptOutcomesSinceParams{
		CampaignID: campaignID, Since: ts(since), RowLimit: int32(limit),
	})
	if err != nil {
		return nil, err
	}
	out := make([]campaign.Outcome, 0, len(rows))
	for _, o := range rows {
		if o != nil {
			out = append(out, campaign.Outcome(*o))
		}
	}
	return out, nil
}

// Begin, SetJob, Finish, Void and FinishFromLedger are the attempt store's.
func (d *DialerStore) Begin(ctx context.Context, contactID uuid.UUID, now time.Time) (campaign.Attempt, error) {
	return d.attempts.Begin(ctx, contactID, now)
}

func (d *DialerStore) SetJob(ctx context.Context, callID uuid.UUID, jobID string) error {
	return d.attempts.SetJob(ctx, callID, jobID)
}

func (d *DialerStore) Finish(ctx context.Context, callID uuid.UUID, e campaign.Ending) (*campaign.Finished, error) {
	return d.attempts.Finish(ctx, callID, e)
}

func (d *DialerStore) Void(ctx context.Context, callID uuid.UUID, now time.Time) error {
	return d.attempts.Void(ctx, callID, now)
}

func (d *DialerStore) FinishFromLedger(ctx context.Context, callID uuid.UUID) (bool, error) {
	return d.attempts.FinishFromLedger(ctx, callID)
}

// FinishFromLedger finishes a DIALING attempt from its call's CDR, when one
// exists, by the same routine the CDR's own insert runs. It reports whether a
// CDR was found. An attempt that is no longer DIALING is left alone.
func (a *AttemptStore) FinishFromLedger(ctx context.Context, callID uuid.UUID) (bool, error) {
	var (
		found bool
		done  *campaign.Finished
	)
	err := txFor(ctx, a.pool, func(q *queries.Queries) error {
		att, err := q.LockAttemptByCall(ctx, callID)
		if errors.Is(err, pgx.ErrNoRows) {
			return campaign.ErrNoAttempt
		}
		if err != nil {
			return err
		}
		row, err := q.GetCDR(ctx, callID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		if att.State != string(campaign.AttemptDialing) {
			return nil
		}
		done, err = a.finish.apply(ctx, q, att, endingFromCDR(fromRow(row)))
		return err
	})
	if err == nil && done != nil && a.onFinish != nil {
		a.onFinish(*done)
	}
	return found, err
}

// ListAttempts pages a campaign's attempts, newest first. f.PhoneNumber is
// canonical E.164 by now and is matched exactly against the number dialled.
func (c *CampaignStore) ListAttempts(ctx context.Context, campaignID uuid.UUID,
	f campaign.AttemptFilter) ([]campaign.Attempt, int64, error) {
	if f.Limit <= 0 {
		f.Limit = 50
	}
	rows, err := c.q.ListCampaignAttempts(ctx, queries.ListCampaignAttemptsParams{
		CampaignID: campaignID, ContactID: f.ContactID, Outcome: string(f.Outcome), IsTestNumber: f.IsTestNumber,
		NumberE164: f.PhoneNumber, PageLimit: int32(f.Limit), PageOffset: int32(f.Offset),
	})
	if err != nil {
		return nil, 0, fmt.Errorf("list attempts of %s: %w", campaignID, err)
	}
	total, err := c.q.CountCampaignAttempts(ctx, queries.CountCampaignAttemptsParams{
		CampaignID: campaignID, ContactID: f.ContactID, Outcome: string(f.Outcome), IsTestNumber: f.IsTestNumber,
		NumberE164: f.PhoneNumber,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("count attempts of %s: %w", campaignID, err)
	}
	out := make([]campaign.Attempt, len(rows))
	for i, r := range rows {
		out[i] = attemptOf(r)
	}
	return out, total, nil
}
