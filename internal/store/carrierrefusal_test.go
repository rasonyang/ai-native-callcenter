// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
)

// refuse dials the contact once and ends the attempt as the carrier refusing
// the number (a switch cause the cause table maps to INVALID_NUMBER).
func (e *attemptEnv) refuse(t *testing.T, ct campaign.Contact, at time.Time, cause string) campaign.Attempt {
	t.Helper()
	a := e.begin(t, ct, at)
	if _, err := e.attempts.Finish(context.Background(), a.CallID, campaign.Ending{
		Outcome: campaign.OutcomeInvalidNumber, HangupCause: cause, EndedAt: at.Add(time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	return a
}

type contactCols struct {
	Status                 string
	Attempts, SysFailures  int
	NextAttemptAt, RetryAt *time.Time
	IsFrequencyHeld        bool
	IsDailyCapHeld         bool
	LastOutcome            *string
	LastAttemptID          *uuid.UUID
}

func (e *attemptEnv) cols(t *testing.T, id uuid.UUID) contactCols {
	t.Helper()
	var c contactCols
	err := e.st.Pool.QueryRow(context.Background(),
		`SELECT status, attempts, system_failures, next_attempt_at, retry_at, is_frequency_held, is_daily_cap_held,
		        last_outcome, last_attempt_id
		 FROM campaign_contacts WHERE id = $1`, id).
		Scan(&c.Status, &c.Attempts, &c.SysFailures, &c.NextAttemptAt, &c.RetryAt, &c.IsFrequencyHeld,
			&c.IsDailyCapHeld, &c.LastOutcome, &c.LastAttemptID)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (e *attemptEnv) campaignState(t *testing.T, id uuid.UUID) (campaign.Status, campaign.PauseReason) {
	t.Helper()
	got, err := e.cs.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return got.Status, got.PauseReason
}

// The pause and the run's contacts going back to ACTIVE are one transaction,
// and the revived row satisfies everything the contact table says of an ACTIVE
// contact (#804).
func TestTheCarrierRefusalPauseRevivesTheRunInOneTransaction(t *testing.T) {
	ctx := context.Background()
	e := openAttempts(t)
	c, contacts := e.campaign(t, "Refused", "5", 5, nil)
	d := e.st.Dialer()
	t0 := ny(t, "2026-06-01 10:00")
	now := t0.Add(time.Hour)

	var run, attemptIDs []uuid.UUID
	for i := 0; i < 3; i++ {
		a := e.refuse(t, contacts[i], t0.Add(time.Duration(i)*time.Minute), "UNALLOCATED_NUMBER")
		run = append(run, contacts[i].ID)
		attemptIDs = append(attemptIDs, a.ID)
	}
	// A contact the run does not hold, settled DONE; and a bad number of the
	// platform's own in the run, which is not revived by the id list alone.
	done := e.begin(t, contacts[3], t0)
	if _, err := e.attempts.Finish(ctx, done.CallID, campaign.Ending{Outcome: campaign.OutcomeAnswered, EndedAt: t0.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	before := e.cols(t, contacts[0].ID)
	if before.Status != "INVALID_NUMBER" || before.NextAttemptAt != nil {
		t.Fatalf("a refused contact before the pause = %+v", before)
	}

	paused, revived, err := d.PauseForCarrierRefusals(ctx, c.ID, append(slices.Clone(attemptIDs), done.ID), now)
	if err != nil || !paused || revived != 3 {
		t.Fatalf("PauseForCarrierRefusals = %v, %d, %v; want true, 3, nil (the DONE contact is not put back)", paused, revived, err)
	}
	if st, reason := e.campaignState(t, c.ID); st != campaign.StatusPaused || reason != campaign.PauseCarrierRefusedNumbers {
		t.Fatalf("campaign = %s/%s", st, reason)
	}
	for _, id := range run {
		got := e.cols(t, id)
		if got.Status != "ACTIVE" || got.Attempts != 0 || got.SysFailures != 0 ||
			got.NextAttemptAt == nil || !got.NextAttemptAt.Equal(now) || got.RetryAt != nil ||
			got.IsFrequencyHeld || got.IsDailyCapHeld ||
			got.LastOutcome == nil || *got.LastOutcome != "INVALID_NUMBER" || got.LastAttemptID == nil {
			t.Errorf("revived contact = %+v", got)
		}
	}
	if got := e.cols(t, contacts[3].ID); got.Status != "DONE" {
		t.Errorf("the DONE contact is %s", got.Status)
	}
	if got := e.cols(t, contacts[4].ID); got.Status != "ACTIVE" {
		t.Errorf("an untouched contact is %s", got.Status)
	}

	// The revived contact can be dialled and its second refusal settles it.
	e.refuse(t, contacts[0], now.Add(time.Minute), "UNALLOCATED_NUMBER")
	if got := e.cols(t, contacts[0].ID); got.Status != "INVALID_NUMBER" || got.Attempts != 0 {
		t.Errorf("after the second refusal = %+v", got)
	}
}

// A campaign that is not RUNNING is not paused again and nothing is put back:
// an operator's pause, a completed or cancelled campaign, another breaker's
// pause all keep their reason and their contacts.
func TestTheCarrierRefusalPauseOfACampaignThatIsNotRunningRevivesNothing(t *testing.T) {
	ctx := context.Background()
	e := openAttempts(t)
	c, contacts := e.campaign(t, "Manual", "6", 2, nil)
	t0 := ny(t, "2026-06-01 10:00")
	a := e.refuse(t, contacts[0], t0, "UNALLOCATED_NUMBER")
	if _, err := e.cs.Pause(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	paused, revived, err := e.st.Dialer().PauseForCarrierRefusals(ctx, c.ID, []uuid.UUID{a.ID}, t0.Add(time.Hour))
	if err != nil || paused || revived != 0 {
		t.Fatalf("PauseForCarrierRefusals = %v, %d, %v; want false, 0, nil", paused, revived, err)
	}
	if st, reason := e.campaignState(t, c.ID); st != campaign.StatusPaused || reason != campaign.PauseManual {
		t.Errorf("campaign = %s/%s, want PAUSED/MANUAL", st, reason)
	}
	if got := e.cols(t, contacts[0].ID); got.Status != "INVALID_NUMBER" {
		t.Errorf("the contact is %s, want INVALID_NUMBER", got.Status)
	}
}

// The late finisher's revive is one conditional statement: it needs the
// campaign PAUSED for CARRIER_REFUSED_NUMBERS, the attempt to be the contact's
// latest and a carrier refusal, and the contact to have no earlier one.
func TestALateRefusalIsPutBackOnlyUnderItsConditions(t *testing.T) {
	ctx := context.Background()
	e := openAttempts(t)
	d := e.st.Dialer()
	t0 := ny(t, "2026-06-01 10:00")
	now := t0.Add(time.Hour)

	pauseForRefusals := func(t *testing.T, c campaign.Campaign) {
		t.Helper()
		if paused, _, err := d.PauseForCarrierRefusals(ctx, c.ID, nil, now); err != nil || !paused {
			t.Fatalf("pause = %v, %v", paused, err)
		}
	}
	tests := []struct {
		name  string
		setup func(t *testing.T, c campaign.Campaign, ct campaign.Contact) campaign.Attempt
		want  bool
	}{
		{"first refusal under the pause", func(t *testing.T, c campaign.Campaign, ct campaign.Contact) campaign.Attempt {
			a := e.begin(t, ct, t0)
			pauseForRefusals(t, c)
			e.finish(t, a, "UNALLOCATED_NUMBER", t0)
			return a
		}, true},
		{"a 484", func(t *testing.T, c campaign.Campaign, ct campaign.Contact) campaign.Attempt {
			a := e.begin(t, ct, t0)
			pauseForRefusals(t, c)
			e.finish(t, a, "INVALID_NUMBER_FORMAT", t0)
			return a
		}, true},
		{"the campaign is running", func(t *testing.T, c campaign.Campaign, ct campaign.Contact) campaign.Attempt {
			return e.refuse(t, ct, t0, "UNALLOCATED_NUMBER")
		}, false},
		{"a manual pause", func(t *testing.T, c campaign.Campaign, ct campaign.Contact) campaign.Attempt {
			a := e.begin(t, ct, t0)
			if _, err := e.cs.Pause(ctx, c.ID); err != nil {
				t.Fatal(err)
			}
			e.finish(t, a, "UNALLOCATED_NUMBER", t0)
			return a
		}, false},
		{"the platform's own invalid number", func(t *testing.T, c campaign.Campaign, ct campaign.Contact) campaign.Attempt {
			a := e.begin(t, ct, t0)
			pauseForRefusals(t, c)
			e.finish(t, a, "INVALID_NUMBER", t0)
			return a
		}, false},
		{"the contact's second refusal", func(t *testing.T, c campaign.Campaign, ct campaign.Contact) campaign.Attempt {
			first := e.refuse(t, ct, t0, "UNALLOCATED_NUMBER")
			if _, _, err := d.PauseForCarrierRefusals(ctx, c.ID, []uuid.UUID{first.ID}, now); err != nil {
				t.Fatal(err)
			}
			a := e.begin(t, ct, now.Add(time.Minute))
			e.finish(t, a, "UNALLOCATED_NUMBER", now.Add(time.Minute))
			return a
		}, false},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, contacts := e.campaign(t, "Late"+tt.name, string(rune('0'+i)), 1, nil)
			a := tt.setup(t, c, contacts[0])
			got, err := d.ReviveLateRefusal(ctx, contacts[0].ID, a.ID, now.Add(2*time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("ReviveLateRefusal = %v, want %v", got, tt.want)
			}
			wantStatus := "INVALID_NUMBER"
			if tt.want {
				wantStatus = "ACTIVE"
			}
			if cols := e.cols(t, contacts[0].ID); cols.Status != wantStatus {
				t.Errorf("contact = %s, want %s", cols.Status, wantStatus)
			}
		})
	}

	t.Run("an attempt that is not the contact's latest", func(t *testing.T) {
		c, contacts := e.campaign(t, "Stale", "9", 1, nil)
		old := e.refuse(t, contacts[0], t0, "UNALLOCATED_NUMBER")
		if _, _, err := d.PauseForCarrierRefusals(ctx, c.ID, []uuid.UUID{old.ID}, now); err != nil {
			t.Fatal(err)
		}
		// Back to ACTIVE; its next attempt ends otherwise, then the old attempt
		// is asked about: the contact is not INVALID_NUMBER, so nothing moves.
		a := e.begin(t, contacts[0], now.Add(time.Minute))
		if _, err := e.attempts.Finish(ctx, a.CallID, campaign.Ending{Outcome: campaign.OutcomeNoAnswer, HangupCause: "NO_ANSWER", EndedAt: now.Add(2 * time.Minute)}); err != nil {
			t.Fatal(err)
		}
		if got, err := d.ReviveLateRefusal(ctx, contacts[0].ID, old.ID, now.Add(time.Hour)); err != nil || got {
			t.Errorf("ReviveLateRefusal = %v, %v; want false, nil", got, err)
		}
	})
}

func (e *attemptEnv) finish(t *testing.T, a campaign.Attempt, cause string, at time.Time) {
	t.Helper()
	if _, err := e.attempts.Finish(context.Background(), a.CallID, campaign.Ending{
		Outcome: campaign.OutcomeInvalidNumber, HangupCause: cause, EndedAt: at.Add(time.Second),
	}); err != nil {
		t.Fatal(err)
	}
}

// The facts the breaker reads: newest first, since a time, with whether the
// contact had an earlier carrier refusal anywhere in the campaign.
func TestTheBreakersFactsCarryTheContactsEarlierRefusals(t *testing.T) {
	ctx := context.Background()
	e := openAttempts(t)
	d := e.st.Dialer()
	c, contacts := e.campaign(t, "Facts", "8", 4, nil)
	t0 := ny(t, "2026-06-01 10:00")

	first := e.refuse(t, contacts[0], t0, "UNALLOCATED_NUMBER")                 // t0+1s
	platform := e.refuse(t, contacts[1], t0.Add(time.Minute), "INVALID_NUMBER") // the platform's own
	noAnswer := e.begin(t, contacts[2], t0.Add(2*time.Minute))
	if _, err := e.attempts.Finish(ctx, noAnswer.CallID, campaign.Ending{
		Outcome: campaign.OutcomeNoAnswer, HangupCause: "NO_ANSWER", EndedAt: t0.Add(3 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.PauseForCarrierRefusals(ctx, c.ID, []uuid.UUID{first.ID}, t0.Add(4*time.Minute)); err != nil {
		t.Fatal(err)
	}
	second := e.refuse(t, contacts[0], t0.Add(5*time.Minute), "NUMBER_CHANGED") // its second refusal

	got, err := d.RecentAttemptsSince(ctx, c.ID, t0, 100)
	if err != nil {
		t.Fatal(err)
	}
	want := []campaign.RecentAttempt{
		{AttemptID: second.ID, ContactID: contacts[0].ID, Outcome: campaign.OutcomeInvalidNumber, HangupCause: "NUMBER_CHANGED", HadEarlierRefusal: true, IsLatest: true},
		{AttemptID: noAnswer.ID, ContactID: contacts[2].ID, Outcome: campaign.OutcomeNoAnswer, HangupCause: "NO_ANSWER", IsLatest: true},
		{AttemptID: platform.ID, ContactID: contacts[1].ID, Outcome: campaign.OutcomeInvalidNumber, HangupCause: "INVALID_NUMBER", IsLatest: true},
		// Superseded: the contact was put back and dialled again.
		{AttemptID: first.ID, ContactID: contacts[0].ID, Outcome: campaign.OutcomeInvalidNumber, HangupCause: "UNALLOCATED_NUMBER"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("facts = %+v\nwant   %+v", got, want)
	}
	// The run reads only what came after its start, and the limit bounds it.
	if got, _ := d.RecentAttemptsSince(ctx, c.ID, t0.Add(2*time.Minute), 100); len(got) != 2 {
		t.Errorf("%d facts since the second minute, want 2", len(got))
	}
	if got, _ := d.RecentAttemptsSince(ctx, c.ID, t0, 1); len(got) != 1 {
		t.Errorf("%d facts under a limit of 1", len(got))
	}
	// The earlier refusal is the campaign's, not the run's: a start after it
	// still sees the second refusal as a repeat.
	got, _ = d.RecentAttemptsSince(ctx, c.ID, t0.Add(5*time.Minute), 100)
	if len(got) != 1 || !got[0].HadEarlierRefusal {
		t.Errorf("facts since the second refusal = %+v, want it flagged as a repeat", got)
	}
}

// The pause puts a contact back only while the counted attempt is still its
// latest: an attempt the contact has been dialled since is a refusal the
// contact has answered for twice, and it is never put back again (#804).
func TestTheCarrierRefusalPauseNeverPutsBackAContactThatWasDialledSince(t *testing.T) {
	ctx := context.Background()
	e := openAttempts(t)
	d := e.st.Dialer()
	c, contacts := e.campaign(t, "Twice", "7", 1, nil)
	t0 := ny(t, "2026-06-01 10:00")
	now := t0.Add(time.Hour)

	first := e.refuse(t, contacts[0], t0, "UNALLOCATED_NUMBER")
	if paused, revived, err := d.PauseForCarrierRefusals(ctx, c.ID, []uuid.UUID{first.ID}, now); err != nil || !paused || revived != 1 {
		t.Fatalf("first pause = %v, %d, %v", paused, revived, err)
	}
	if _, err := e.cs.Resume(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	second := e.refuse(t, contacts[0], now.Add(time.Minute), "UNALLOCATED_NUMBER")
	if got := e.cols(t, contacts[0].ID); got.Status != "INVALID_NUMBER" {
		t.Fatalf("after the second refusal the contact is %s", got.Status)
	}

	// A breaker that counted the first refusal again (the stale run) pauses the
	// campaign and puts nothing back.
	paused, revived, err := d.PauseForCarrierRefusals(ctx, c.ID, []uuid.UUID{first.ID}, now.Add(time.Hour))
	if err != nil || !paused || revived != 0 {
		t.Fatalf("PauseForCarrierRefusals = %v, %d, %v; want true, 0, nil", paused, revived, err)
	}
	if got := e.cols(t, contacts[0].ID); got.Status != "INVALID_NUMBER" || got.LastAttemptID == nil || *got.LastAttemptID != second.ID {
		t.Errorf("the contact = %+v, want INVALID_NUMBER, its latest attempt the second", got)
	}
}
