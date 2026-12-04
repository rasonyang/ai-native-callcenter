// SPDX-License-Identifier: Apache-2.0

package dialer

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
	"github.com/rasonyang/ai-native-callcenter/internal/outbound"
)

// contactRow reads the columns a revived contact must satisfy.
type contactRow struct {
	status                string
	attempts, sysFailures int
	nextAttemptAt         *time.Time
	retryAt               *time.Time
	isFrequencyHeld       bool
	isDailyCapHeld        bool
	lastOutcome           *string
}

func (r *rig) contactRow(c campaign.Campaign, number string) contactRow {
	r.t.Helper()
	var row contactRow
	err := r.st.Pool.QueryRow(context.Background(),
		`SELECT status, attempts, system_failures, next_attempt_at, retry_at, is_frequency_held, is_daily_cap_held, last_outcome
		 FROM campaign_contacts WHERE campaign_id = $1 AND number_e164 = $2`, c.ID, number).
		Scan(&row.status, &row.attempts, &row.sysFailures, &row.nextAttemptAt, &row.retryAt,
			&row.isFrequencyHeld, &row.isDailyCapHeld, &row.lastOutcome)
	if err != nil {
		r.t.Fatal(err)
	}
	return row
}

// refuseNext ends the oldest live call as the carrier refusing the number.
func (r *rig) refuseNext() placed {
	r.t.Helper()
	call := r.placer.liveCalls()[0]
	r.clock.Advance(time.Second)
	r.end(call, endInvalid)
	r.settle()
	return call
}

// A carrier that answers every INVITE with a 404 because the call goes out in
// the wrong form looks, call by call, like a list of unallocated numbers. The
// Nth refusal in a row pauses the campaign with its own reason and puts the run
// back to ACTIVE, due at once, so a resume after the fix dials them again
// (#804). The rest of the list is never dialled.
func TestARunOfCarrierRefusalsPausesTheCampaignAndPutsTheRunBack(t *testing.T) {
	const n = 3
	var logs lockedLog
	r := newRig(t, opts{refusalN: n, log: slog.New(slog.NewTextHandler(&logs, nil))})
	c := r.newCampaign("Refused", func(s *camSpec) { s.max = 1 })
	list := numbers("46", 30)
	r.importContacts(c, list)
	r.start(c)

	var refused []string
	for i := 0; i < n-1; i++ {
		refused = append(refused, r.refuseNext().Req.To)
	}
	if got := r.campaignNow(c); got.Status != campaign.StatusRunning {
		t.Fatalf("paused after %d refusals: %s/%s", n-1, got.Status, got.PauseReason)
	}
	refused = append(refused, r.refuseNext().Req.To)
	got := r.campaignNow(c)
	if got.Status != campaign.StatusPaused || got.PauseReason != campaign.PauseCarrierRefusedNumbers {
		t.Fatalf("status %s/%s after %d refusals, want PAUSED/CARRIER_REFUSED_NUMBERS", got.Status, got.PauseReason, n)
	}
	if k := logs.count("campaign paused: the carrier refused a run of numbers"); k != 1 {
		t.Errorf("the pause was logged %d times, want once", k)
	}
	if k := logs.count("contactsPutBack=3"); k != 1 {
		t.Errorf("the log does not say 3 contacts went back")
	}

	// Paused is paused, and the rest of the list was never dialled.
	r.tick(6 * time.Hour)
	if total := r.placer.total(); total != n {
		t.Errorf("%d calls placed, want exactly %d", total, n)
	}
	for _, num := range refused {
		row := r.contactRow(c, num)
		if row.status != "ACTIVE" || row.attempts != 0 || row.sysFailures != 0 || row.nextAttemptAt == nil ||
			row.retryAt != nil || row.isFrequencyHeld || row.isDailyCapHeld || row.lastOutcome == nil || *row.lastOutcome != "INVALID_NUMBER" {
			t.Errorf("contact %s after the pause = %+v, want ACTIVE, nothing spent, due, INVALID_NUMBER kept as history", num, row)
		}
	}

	// The operator fixes the dial form and resumes: the run is dialled again,
	// and the carrier now answers.
	if _, err := r.dialer().Resume(context.Background(), c.ID); err != nil {
		t.Fatal(err)
	}
	r.settle()
	r.runOut(func(number string) string { return endAnswered })
	for _, num := range refused {
		if k := r.placer.placedTo(num); k != 2 {
			t.Errorf("%s was dialled %d times in all, want 2", num, k)
		}
		if row := r.contactRow(c, num); row.status != "DONE" {
			t.Errorf("%s ended %s, want DONE", num, row.status)
		}
	}
	r.noViolations()
}

// A contact the breaker put back and the carrier refuses again is settled for
// good: its second refusal neither counts nor is put back, or a block of
// numbers that really is unallocated would pause the campaign again on every
// resume, for ever (#804).
func TestASecondRefusalOfAContactIsNotCountedAndNotPutBack(t *testing.T) {
	const n = 3
	r := newRig(t, opts{refusalN: n})
	c := r.newCampaign("Twice", func(s *camSpec) { s.max = 1 })
	r.importContacts(c, numbers("45", 30))
	r.start(c)
	var first []string
	for i := 0; i < n; i++ {
		first = append(first, r.refuseNext().Req.To)
	}
	if got := r.campaignNow(c); got.PauseReason != campaign.PauseCarrierRefusedNumbers {
		t.Fatalf("status %s/%s, want the pause", got.Status, got.PauseReason)
	}
	if _, err := r.dialer().Resume(context.Background(), c.ID); err != nil {
		t.Fatal(err)
	}
	r.settle()

	// The same numbers come back refused: nothing pauses, nothing is put back.
	// Each is skipped by the breaker, so the run holds none of them.
	r.runOut(func(number string) string {
		if contains(first, number) {
			return endInvalid
		}
		return endAnswered
	})
	if got := r.campaignNow(c); got.Status == campaign.StatusPaused {
		t.Fatalf("the second refusals paused the campaign again: %s", got.PauseReason)
	}
	for _, num := range first {
		if row := r.contactRow(c, num); row.status != "INVALID_NUMBER" {
			t.Errorf("contact %s = %s after its second refusal, want INVALID_NUMBER for good", num, row.status)
		}
		if k := r.placer.placedTo(num); k != 2 {
			t.Errorf("%s was dialled %d times, want 2", num, k)
		}
	}
}

// runOut ends every call as kind says, one at a time, until none is live.
func (r *rig) runOut(kind func(number string) string) {
	r.t.Helper()
	for i := 0; i < 200; i++ {
		live := r.placer.liveCalls()
		if len(live) == 0 {
			return
		}
		r.clock.Advance(time.Second)
		r.end(live[0], kind(live[0].Req.To))
		r.settle()
	}
	r.t.Fatal("the campaign never ran out")
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// A call that was already ringing when the breaker tripped finishes after the
// pause. If the carrier refuses it as well it is put back too; a pause by an
// operator, or by another breaker, puts nothing back (#804). A restart in
// between changes nothing: the decision is the database's.
func TestARefusalThatFinishesAfterThePauseIsPutBackOnlyForThatPause(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, r *rig, c campaign.Campaign)
		restart bool
		want    string
	}{
		{name: "after the breaker", want: "ACTIVE"},
		{name: "after the breaker and a restart", restart: true, want: "ACTIVE"},
		{name: "after a manual pause", want: "INVALID_NUMBER", prepare: func(t *testing.T, r *rig, c campaign.Campaign) {
			if _, err := r.dialer().Pause(context.Background(), c.ID); err != nil {
				t.Fatal(err)
			}
			r.settle()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, opts{refusalN: 2})
			c := r.newCampaign("Late", func(s *camSpec) { s.max = 3 })
			r.importContacts(c, numbers("44", 30))
			r.start(c)
			if len(r.placer.liveCalls()) != 3 {
				t.Fatalf("%d calls ringing, want 3", len(r.placer.liveCalls()))
			}
			live := r.placer.liveCalls()
			if tc.prepare != nil {
				tc.prepare(t, r, c)
			}
			r.clock.Advance(time.Second)
			r.end(live[0], endInvalid)
			r.end(live[1], endInvalid)
			r.settle()
			if tc.prepare == nil {
				if got := r.campaignNow(c); got.PauseReason != campaign.PauseCarrierRefusedNumbers {
					t.Fatalf("status %s/%s, want the pause", got.Status, got.PauseReason)
				}
			}
			if tc.restart {
				r.restart()
				r.settle()
			}
			r.clock.Advance(time.Second)
			r.end(live[2], endInvalid)
			r.settle()
			if row := r.contactRow(c, live[2].Req.To); row.status != tc.want {
				t.Errorf("the late refusal's contact is %s, want %s", row.status, tc.want)
			}
			if tc.want == "INVALID_NUMBER" {
				if row := r.contactRow(c, live[0].Req.To); row.status != "INVALID_NUMBER" {
					t.Errorf("a refusal before a manual pause was put back: %s", row.status)
				}
			}
		})
	}
}

// A revision that turns an attempt into a carrier refusal is judged like a
// first finish (#804): the first record said the callee did not answer, the
// channel's own said the carrier refused the number.
func TestARevisionToACarrierRefusalIsJudgedByTheBreaker(t *testing.T) {
	r := newRig(t, opts{refusalN: 1})
	c := r.newCampaign("Revised", func(s *camSpec) { s.max = 1 })
	r.importContacts(c, numbers("43", 10))
	r.start(c)
	call := r.placer.liveCalls()[0]
	ctx := context.Background()
	r.clock.Advance(time.Second)
	first := cdrFor(call.Req.CallID, call.Req.To, endNoAnswer, call.At, r.clock.Now())
	if err := r.st.Ledger().InsertCDR(ctx, first); err != nil {
		t.Fatal(err)
	}
	r.settle()
	if got := r.campaignNow(c); got.Status != campaign.StatusRunning {
		t.Fatalf("a NO_ANSWER paused the campaign: %s/%s", got.Status, got.PauseReason)
	}
	r.clock.Advance(time.Second)
	if err := r.st.Ledger().InsertCDR(ctx, cdrFor(call.Req.CallID, call.Req.To, endInvalid, call.At, r.clock.Now())); err != nil {
		t.Fatal(err)
	}
	r.placer.drop(call.Req.CallID)
	r.settle()
	if got := r.campaignNow(c); got.Status != campaign.StatusPaused || got.PauseReason != campaign.PauseCarrierRefusedNumbers {
		t.Fatalf("status %s/%s after the revision, want PAUSED/CARRIER_REFUSED_NUMBERS", got.Status, got.PauseReason)
	}
	if row := r.contactRow(c, call.Req.To); row.status != "ACTIVE" {
		t.Errorf("the revised contact is %s, want ACTIVE", row.status)
	}
}

// The number the platform itself refused to dial (outbound.ErrBadNumber) is
// INVALID_NUMBER with no carrier behind it, and is no evidence about the
// carrier: a list full of malformed numbers pauses nothing (#804).
func TestThePlatformsOwnInvalidNumberIsNotACarrierRefusal(t *testing.T) {
	r := newRig(t, opts{refusalN: 3})
	c := r.newCampaign("Malformed", func(s *camSpec) { s.max = 1 })
	r.importContacts(c, numbers("42", 10))
	r.placer.setFail(func(outbound.AIDialRequest) error { return outbound.ErrBadNumber })
	r.start(c)
	r.tick(time.Minute)
	if got := r.campaignNow(c); got.Status == campaign.StatusPaused {
		t.Fatalf("malformed numbers paused the campaign: %s", got.PauseReason)
	}
	if n := len(r.attempts(c)); n != 10 {
		t.Errorf("%d attempts, want all 10 settled", n)
	}
}

// The trunk breaker is unchanged: a carrier refusal of the number still breaks
// its run of system failures (#804).
func TestACarrierRefusalStillBreaksTheTrunkBreakersRun(t *testing.T) {
	r := newRig(t, opts{trunkN: 3, refusalN: 1000})
	c := r.newCampaign("Trunk", func(s *camSpec) { s.max = 1 })
	r.importContacts(c, numbers("41", 30))
	r.start(c)
	for _, kind := range []string{endPlacement, endPlacement, endInvalid, endPlacement, endPlacement} {
		r.clock.Advance(time.Second)
		r.end(r.placer.liveCalls()[0], kind)
		r.settle()
		if got := r.campaignNow(c); got.Status != campaign.StatusRunning {
			t.Fatalf("paused after %s: %s/%s", kind, got.Status, got.PauseReason)
		}
	}
	r.clock.Advance(time.Second)
	r.end(r.placer.liveCalls()[0], endPlacement)
	r.settle()
	if got := r.campaignNow(c); got.PauseReason != campaign.PauseTrunkFailure {
		t.Fatalf("status %s/%s after three failures in a row, want PAUSED/TRUNK_FAILURE", got.Status, got.PauseReason)
	}
}

// After a restart the dialer's memory of the campaign's last resume is gone
// (since is zero), so the run reaches back past it to the first refusals of
// the run that paused the campaign. Those contacts were put back and refused
// again; the breaker must not count them, trip a second time and put back
// contacts the carrier has now refused twice (#804).
func TestARestartDoesNotLetTheBreakerCountARefusalThatWasSupersededByAResume(t *testing.T) {
	const n = 3
	r := newRig(t, opts{refusalN: n})
	c := r.newCampaign("Restarted", func(s *camSpec) { s.max = 1 })
	list := numbers("40", n)
	r.importContacts(c, list)
	r.start(c)
	for i := 0; i < n; i++ {
		r.refuseNext()
	}
	if got := r.campaignNow(c); got.PauseReason != campaign.PauseCarrierRefusedNumbers {
		t.Fatalf("status %s/%s, want the pause", got.Status, got.PauseReason)
	}
	if _, err := r.dialer().Resume(context.Background(), c.ID); err != nil {
		t.Fatal(err)
	}
	r.settle()
	if len(r.placer.liveCalls()) != 1 {
		t.Fatalf("%d calls live after the resume, want the first revived contact's", len(r.placer.liveCalls()))
	}

	// The application restarts with a call in flight: a new dialer, with an
	// empty since and an empty halted.
	r.restart()
	r.settle()
	r.runOut(func(string) string { return endInvalid })

	if got := r.campaignNow(c); got.Status == campaign.StatusPaused {
		t.Fatalf("the second refusals paused the campaign again: %s", got.PauseReason)
	}
	for _, spec := range list {
		if row := r.contactRow(c, spec.number); row.status != "INVALID_NUMBER" {
			t.Errorf("contact %s = %s after its second refusal, want INVALID_NUMBER for good", spec.number, row.status)
		}
		if k := r.placer.placedTo(spec.number); k != 2 {
			t.Errorf("%s was dialled %d times, want 2", spec.number, k)
		}
	}
}
