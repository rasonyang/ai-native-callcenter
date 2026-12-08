// SPDX-License-Identifier: Apache-2.0

package dialer

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
)

// A number put on the list of test numbers lifts the holds of the contacts
// waiting on it (#846). A lifted contact is due where the window re-arm's rule
// puts it: the later of now and its retry time, moved to its schedule's next
// opening in its own zone. Never at once only because a hold had moved it.

// heldRow is what the re-arm decides on: the due time, the retry policy's time
// and the two marks.
type heldRow struct {
	next, retry       *time.Time
	capHeld, freqHeld bool
}

func (r *rig) heldRow(c campaign.Campaign, number string) heldRow {
	r.t.Helper()
	var out heldRow
	if err := r.st.Pool.QueryRow(context.Background(),
		`SELECT next_attempt_at, retry_at, is_daily_cap_held, is_frequency_held
		   FROM campaign_contacts WHERE campaign_id = $1 AND number_e164 = $2`, c.ID, number).
		Scan(&out.next, &out.retry, &out.capHeld, &out.freqHeld); err != nil {
		r.t.Fatalf("contact %s: %v", number, err)
	}
	return out
}

func (h heldRow) String() string {
	at := func(t *time.Time) string {
		if t == nil {
			return "none"
		}
		return t.In(newYork).Format("Jan 2 15:04:05 MST")
	}
	return fmt.Sprintf("due %s retry %s cap %v freq %v", at(h.next), at(h.retry), h.capHeld, h.freqHeld)
}

// lifted says whether the contact is due at at, carries no mark and still has
// the retry time retry (nil: none).
func (h heldRow) lifted(at time.Time, retry *time.Time) bool {
	if h.next == nil || !h.next.Equal(at) || h.capHeld || h.freqHeld {
		return false
	}
	if retry == nil {
		return h.retry == nil
	}
	return h.retry != nil && h.retry.Equal(*retry)
}

// look runs a pass at the fake clock's time.
func (r *rig) look() {
	r.t.Helper()
	r.dialer().Wake()
	r.settle()
}

// placedAt lists when each call to the number was placed, in order.
func (r *rig) placedAt(number string) []time.Time {
	var out []time.Time
	for _, p := range r.placer.placedCalls() {
		if p.Req.To == number {
			out = append(out, p.At)
		}
	}
	return out
}

// wantPlacedAt checks every placement to the number so far.
func (r *rig) wantPlacedAt(number string, want ...time.Time) {
	r.t.Helper()
	got := r.placedAt(number)
	ok := len(got) == len(want)
	for i := 0; ok && i < len(got); i++ {
		ok = got[i].Equal(want[i])
	}
	if !ok {
		r.t.Errorf("%s placed at %v, want %v", number, got, want)
	}
}

// capEarly gives the number two ad-hoc dials, 5 and 10 minutes after the
// clock's time, so with the campaign's own call it has the cap's three dials
// today, and runs a pass 15 minutes after it: the dialer sees the contact
// capped and defers it to the release before its retry time has come, with
// the cap's mark (#577).
func (r *rig) capEarly(c campaign.Campaign, number string) {
	r.t.Helper()
	t0 := r.clock.Now()
	r.adHocCall(number, t0.Add(5*time.Minute), endNoAnswer)
	r.adHocCall(number, t0.Add(10*time.Minute), endNoAnswer)
	r.clock.Set(t0.Add(15 * time.Minute))
	r.look()
	if got := r.heldRow(c, number); !got.capHeld || got.next == nil || got.retry == nil || !got.next.After(*got.retry) {
		r.t.Fatalf("precondition: %s is %v, want deferred to the release ahead of its retry time, with the cap's mark", number, got)
	}
}

func atTime(p *time.Time, want time.Time) bool { return p != nil && p.Equal(want) }

// The issue's table: a NO_ANSWER at 10:00 retried after two hours, capped and
// deferred at 10:15, listed at 10:31. It is dialled at 12:00, as the contact
// with the same history that no hold moved.
func TestAListedNumberWaitsForTheRetryTimeOfAContactTheCapDeferredEarly(t *testing.T) {
	r := capRig(t, opts{}) // Monday 10:00 New York, 09:00-18:00, a cap of 3
	specs := numbers("31", 2)
	capped, control := specs[0].number, specs[1].number
	b := r.newCampaign("B", nil) // NO_ANSWER is retried after 2 h
	r.importContacts(b, specs)
	r.start(b)
	r.endAll(func(string) string { return endNoAnswer })
	retry := ny(t, "2026-06-01 12:00")
	r.capEarly(b, capped)
	if got := r.heldRow(b, control); !got.lifted(retry, &retry) {
		t.Fatalf("precondition: the control is %v, want due at its retry time %v", got, retry)
	}

	r.clock.Set(ny(t, "2026-06-01 10:31"))
	r.listTestNumber(capped)
	r.listTestNumber(control)
	if got := r.placer.placedTo(capped); got != 1 {
		t.Errorf("the lifted contact was placed %d times by 10:31, want only its 10:00 call: its retry time is 12:00", got)
	}
	if got := r.heldRow(b, capped); !got.lifted(retry, &retry) {
		t.Errorf("the lifted contact is %v, want due at its retry time %v, unmarked, the retry time kept", got, retry)
	}
	if got := r.heldRow(b, control); !got.lifted(retry, &retry) {
		t.Errorf("the control is %v, want it kept at %v", got, retry)
	}
	if p := r.progress(b); p.Activity != campaign.ActivityWaitingRetry || !atTime(p.NextDialAt, retry) {
		t.Errorf("progress = %+v, want WAITING_RETRY until %v", p, retry)
	}

	r.at(retry.Add(-time.Minute))
	if got := r.placer.total(); got != 2 {
		t.Fatalf("%d placed before 12:00, want the two 10:00 calls", got)
	}
	r.at(retry)
	r.wantPlacedAt(capped, ny(t, "2026-06-01 10:00"), retry)
	r.wantPlacedAt(control, ny(t, "2026-06-01 10:00"), retry)
	r.noViolations()
}

// The same contact listed after its retry time has passed is dialled at once.
func TestAListedNumberDialsACapDeferredContactWhoseRetryTimeHasPassed(t *testing.T) {
	r := capRig(t, opts{})
	specs := numbers("32", 1)
	n := specs[0].number
	b := r.newCampaign("B", nil)
	r.importContacts(b, specs)
	r.start(b)
	r.endAll(func(string) string { return endNoAnswer })
	r.capEarly(b, n)
	r.at(ny(t, "2026-06-01 12:30"))
	if got := r.placer.placedTo(n); got != 1 {
		t.Fatalf("precondition: placed %d times, want the held contact left alone at its retry time", got)
	}

	r.listTestNumber(n)
	r.wantPlacedAt(n, ny(t, "2026-06-01 10:00"), ny(t, "2026-06-01 12:30"))
	r.noViolations()
}

// A contact never tried has no retry time: listed, it is due at once if its
// window is open, else at the window's next opening.
func TestAListedNumberDialsACapHeldContactNeverTriedAsSoonAsItsWindowAllows(t *testing.T) {
	for _, tc := range []struct{ name, listAt, wantAt string }{
		{"listed inside the window", "2026-06-01 10:31", "2026-06-01 10:31"},
		{"listed after the window closed", "2026-06-01 18:30", "2026-06-02 09:00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := capRig(t, opts{})
			specs := numbers("33", 1)
			n := specs[0].number
			a := r.otherCampaign("A", specs)
			for i := 0; i < 3; i++ {
				r.dialed(a, n, campaign.OutcomeNoAnswer, ny(t, fmt.Sprintf("2026-06-01 0%d:00", 6+i)))
			}
			b := r.newCampaign("B", nil)
			r.importContacts(b, specs)
			r.start(b)
			if got := r.heldRow(b, n); !got.capHeld || got.retry != nil {
				t.Fatalf("precondition: %v, want held by the cap with no retry time", got)
			}

			listAt, wantAt := ny(t, tc.listAt), ny(t, tc.wantAt)
			r.clock.Set(listAt)
			r.listTestNumber(n)
			if !wantAt.Equal(listAt) {
				if got := r.heldRow(b, n); !got.lifted(wantAt, nil) {
					t.Errorf("listed at %s: %v, want due %v, unmarked", tc.listAt, got, wantAt)
				}
				if p := r.progress(b); p.Activity != campaign.ActivityWaitingWindow || !atTime(p.NextDialAt, wantAt) {
					t.Errorf("progress = %+v, want WAITING_WINDOW until %v", p, wantAt)
				}
				r.at(wantAt.Add(-time.Minute))
				if got := r.placer.placedTo(n); got != 0 {
					t.Fatalf("placed %d times before the window opened", got)
				}
				r.at(wantAt)
			}
			r.wantPlacedAt(n, wantAt)
			r.noViolations()
		})
	}
}

// A window narrowed while the contact was held leaves its retry time (17:30)
// after the close (17:00): listed at 16:31 it waits for the next morning's
// opening, where the window re-arm put the contact no hold had moved.
func TestAListedNumberMovesAHeldContactsRetryTimeIntoTheWindow(t *testing.T) {
	r := capRig(t, opts{start: ny(t, "2026-06-01 15:30")})
	specs := numbers("34", 2)
	capped, control := specs[0].number, specs[1].number
	b := r.newCampaign("B", nil)
	r.importContacts(b, specs)
	r.start(b)
	r.endAll(func(string) string { return endNoAnswer }) // retry 17:30, inside 09:00-18:00
	retry := ny(t, "2026-06-01 17:30")
	r.capEarly(b, capped)

	r.clock.Set(ny(t, "2026-06-01 16:00"))
	narrow := calling(everyDay, "09:00", "17:00")
	r.patch(b, campaign.Patch{CallingWindow: &narrow})
	morning := ny(t, "2026-06-02 09:00")
	if got := r.heldRow(b, control); !got.lifted(morning, &retry) {
		t.Fatalf("precondition: the control is %v, want moved by the window re-arm to %v", got, morning)
	}
	if got := r.heldRow(b, capped); !got.capHeld {
		t.Fatalf("precondition: the held contact is %v, want it kept with its mark", got)
	}

	r.clock.Set(ny(t, "2026-06-01 16:31"))
	r.listTestNumber(capped)
	if got := r.placer.placedTo(capped); got != 1 {
		t.Errorf("the lifted contact was placed %d times at 16:31, want none before its retry time", got)
	}
	if got := r.heldRow(b, capped); !got.lifted(morning, &retry) {
		t.Errorf("the lifted contact is %v, want due %v like the control, the retry time kept", got, morning)
	}
	// The window is open at 16:31: what the campaign waits for is its contacts'
	// retry time, which the window moved to the morning.
	if p := r.progress(b); p.Activity != campaign.ActivityWaitingRetry || !atTime(p.NextDialAt, morning) {
		t.Errorf("progress at 16:31 = %+v, want WAITING_RETRY until %v", p, morning)
	}
	r.at(ny(t, "2026-06-01 17:01"))
	if p := r.progress(b); p.Activity != campaign.ActivityWaitingWindow || !atTime(p.NextDialAt, morning) {
		t.Errorf("progress at 17:01 = %+v, want WAITING_WINDOW until %v", p, morning)
	}
	r.at(morning.Add(-time.Minute))
	if got := r.placer.total(); got != 2 {
		t.Fatalf("%d placed before the morning's opening, want the two 15:30 calls", got)
	}
	r.at(morning)
	r.wantPlacedAt(capped, ny(t, "2026-06-01 15:30"), morning)
	r.wantPlacedAt(control, ny(t, "2026-06-01 15:30"), morning)
	r.noViolations()
}

// A window with a gap (09:00-12:00 and 14:00-18:00) and a retry time inside
// the gap (13:00): listed at 11:31, the contact waits for 14:00, not for 13:00
// and not inside the first part.
func TestAListedNumberHoldsAContactWhoseRetryFallsInTheWindowsGap(t *testing.T) {
	r := capRig(t, opts{start: ny(t, "2026-06-01 11:00")})
	specs := numbers("35", 1)
	n := specs[0].number
	b := r.newCampaign("B", func(s *camSpec) { s.window = calling(everyDay, "09:00", "12:00", "14:00", "18:00") })
	r.importContacts(b, specs)
	r.start(b)
	r.endAll(func(string) string { return endNoAnswer })
	retry, afternoon := ny(t, "2026-06-01 13:00"), ny(t, "2026-06-01 14:00")
	if got := r.heldRow(b, n); !got.lifted(afternoon, &retry) {
		t.Fatalf("precondition: settled %v, want retry 13:00 moved to 14:00", got)
	}
	r.capEarly(b, n)

	r.clock.Set(ny(t, "2026-06-01 11:31"))
	r.listTestNumber(n)
	if got := r.placer.placedTo(n); got != 1 {
		t.Errorf("placed %d times at 11:31, want none before 14:00", got)
	}
	if got := r.heldRow(b, n); !got.lifted(afternoon, &retry) {
		t.Errorf("the lifted contact is %v, want due %v, unmarked, the retry time kept", got, afternoon)
	}
	if p := r.progress(b); p.Activity != campaign.ActivityWaitingRetry || !atTime(p.NextDialAt, afternoon) {
		t.Errorf("progress at 11:31 = %+v, want WAITING_RETRY until %v", p, afternoon)
	}
	r.at(ny(t, "2026-06-01 12:30"))
	if p := r.progress(b); p.Activity != campaign.ActivityWaitingWindow || !atTime(p.NextDialAt, afternoon) {
		t.Errorf("progress at 12:30 = %+v, want WAITING_WINDOW until %v", p, afternoon)
	}
	r.at(afternoon.Add(-time.Minute))
	if got := r.placer.placedTo(n); got != 1 {
		t.Fatalf("placed %d times before 14:00", got)
	}
	r.at(afternoon)
	r.wantPlacedAt(n, ny(t, "2026-06-01 11:00"), afternoon)
	r.noViolations()
}

// The re-arm also runs when a campaign resumes and when the dialer starts: a
// number listed while the campaign was paused, or while the dialer was down,
// lifts the contact to its retry time then, not to that moment.
func TestANumberListedWhileTheCampaignCouldNotDialFollowsTheRetryTime(t *testing.T) {
	for _, how := range []string{"resume", "restart"} {
		t.Run(how, func(t *testing.T) {
			r := capRig(t, opts{})
			specs := numbers("36", 1)
			n := specs[0].number
			b := r.newCampaign("B", nil)
			r.importContacts(b, specs)
			r.start(b)
			r.endAll(func(string) string { return endNoAnswer })
			retry := ny(t, "2026-06-01 12:00")
			r.capEarly(b, n)
			release := *r.heldRow(b, n).next

			switch how {
			case "resume":
				r.clock.Set(ny(t, "2026-06-01 10:20"))
				if _, err := r.dialer().Pause(context.Background(), b.ID); err != nil {
					t.Fatal(err)
				}
				r.settle()
				r.clock.Set(ny(t, "2026-06-01 10:25"))
				r.listTestNumber(n)
				if got := r.heldRow(b, n); !got.capHeld || !atTime(got.next, release) {
					t.Fatalf("listed while paused: %v, want it kept held until %v", got, release)
				}
				r.clock.Set(ny(t, "2026-06-01 10:31"))
				if _, err := r.dialer().Resume(context.Background(), b.ID); err != nil {
					t.Fatal(err)
				}
				r.settle()
			case "restart":
				r.clock.Set(ny(t, "2026-06-01 10:25"))
				r.stopDialer()
				if _, _, err := r.st.TestNumbers().Add(context.Background(), n, "", nil); err != nil {
					t.Fatal(err)
				}
				r.clock.Set(ny(t, "2026-06-01 10:31"))
				r.startDialer()
				r.settle()
			}
			if got := r.placer.placedTo(n); got != 1 {
				t.Errorf("placed %d times at 10:31, want none before the retry time 12:00", got)
			}
			if got := r.heldRow(b, n); !got.lifted(retry, &retry) {
				t.Errorf("%v, want due at its retry time %v, unmarked", got, retry)
			}
			r.at(retry)
			r.wantPlacedAt(n, ny(t, "2026-06-01 10:00"), retry)
			r.noViolations()
		})
	}
}

// A contact in Los Angeles on a New York campaign: its retry time 17:30 is
// inside its own 09:00-18:00 and outside the campaign zone's (20:30 in New
// York). Listed at 16:00 in Los Angeles, it is due at its 17:30, judged in its
// own zone.
func TestAListedNumberJudgesAHeldContactInItsOwnZone(t *testing.T) {
	la := mustZone(t, "America/Los_Angeles")
	local := func(s string) time.Time {
		t.Helper()
		v, err := time.ParseInLocation("2006-01-02 15:04", s, la)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	r := capRig(t, opts{start: local("2026-06-01 15:30")}) // 18:30 in New York
	specs := numbers("37", 1)
	specs[0].zone = "America/Los_Angeles"
	n := specs[0].number
	b := r.newCampaign("B", nil) // New York
	r.importContacts(b, specs)
	r.start(b)
	r.endAll(func(string) string { return endNoAnswer })
	retry := local("2026-06-01 17:30")
	if got := r.heldRow(b, n); !got.lifted(retry, &retry) {
		t.Fatalf("precondition: settled %v, want due at its retry time %v", got, retry)
	}
	r.capEarly(b, n)

	r.clock.Set(local("2026-06-01 16:00"))
	r.listTestNumber(n)
	if got := r.placer.placedTo(n); got != 1 {
		t.Errorf("placed %d times at 16:00, want none before its retry time", got)
	}
	if got := r.heldRow(b, n); !got.lifted(retry, &retry) {
		t.Errorf("the lifted contact is %v, want due at %v in its own zone, unmarked", got, retry)
	}
	if p := r.progress(b); p.Activity != campaign.ActivityWaitingRetry || !atTime(p.NextDialAt, retry) {
		t.Errorf("progress = %+v, want WAITING_RETRY until %v", p, retry)
	}
	r.at(retry.Add(-time.Minute))
	if got := r.placer.placedTo(n); got != 1 {
		t.Fatalf("placed %d times before its retry time", got)
	}
	r.at(retry)
	r.wantPlacedAt(n, local("2026-06-01 15:30"), retry)
	r.noViolations()
}

// The frequency window's mark is set only on a due contact (refill's
// deferral), so its retry time has already passed: listed inside its window
// it is dialled at once, listed after the window closed at the next opening,
// as before #846.
func TestAListedNumberLiftsAFrequencyHeldContactAsBefore(t *testing.T) {
	for _, tc := range []struct{ name, listAt, wantAt string }{
		{"listed inside the window", "2026-06-01 12:30", "2026-06-01 12:30"},
		{"listed after the window closed", "2026-06-01 18:30", "2026-06-02 09:00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, opts{}) // a frequency window of 24 h, no cap
			specs := numbers("38", 1)
			n := specs[0].number
			a := r.otherCampaign("A", specs)
			b := r.newCampaign("B", nil)
			r.importContacts(b, specs)
			r.start(b)
			r.endAll(func(string) string { return endNoAnswer })
			retry := ny(t, "2026-06-01 12:00")
			r.at(ny(t, "2026-06-01 11:00"))
			r.dialed(a, n, campaign.OutcomeNoAnswer, r.clock.Now()) // A reaches the number
			r.at(retry)
			if got := r.heldRow(b, n); !got.freqHeld || !atTime(got.next, ny(t, "2026-06-02 11:00")) || !atTime(got.retry, retry) {
				t.Fatalf("precondition: %v, want held by A's touch until 11:00 tomorrow, the retry time kept", got)
			}

			listAt, wantAt := ny(t, tc.listAt), ny(t, tc.wantAt)
			r.clock.Set(listAt)
			r.listTestNumber(n)
			if !wantAt.Equal(listAt) {
				if got := r.heldRow(b, n); got.next == nil || !got.next.Equal(wantAt) || got.freqHeld {
					t.Errorf("listed at %s: %v, want due %v, unmarked", tc.listAt, got, wantAt)
				}
				if p := r.progress(b); p.Activity != campaign.ActivityWaitingWindow || !atTime(p.NextDialAt, wantAt) {
					t.Errorf("progress = %+v, want WAITING_WINDOW until %v", p, wantAt)
				}
				r.at(wantAt)
			}
			r.wantPlacedAt(n, ny(t, "2026-06-01 10:00"), wantAt)
			r.noViolations()
		})
	}
}
