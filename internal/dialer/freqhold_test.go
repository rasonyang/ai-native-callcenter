// SPDX-License-Identifier: Apache-2.0

package dialer

import (
	"context"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
)

// #593: a frequency-held contact whose own retry time comes before the hold
// lifts would sit at the head of the list reporting a nextDialAt at which the
// dialer only defers it. The dialer defers it to the hold's release as soon as
// it sees it, like refill would when the retry time came, so the first report
// already names a time a call can go out.

// The gap case of the issue: B dials, the call ends unanswered and the contact
// is due again at noon; A touches the same number at 10:30, so B may not dial
// it for 24 h. From 10:30 the report is WAITING_FREQUENCY with nextDialAt at
// the hold's end — not noon, a time at which nothing could be placed.
func TestAHeldContactIsDeferredToTheFrequencyReleaseAtTheFirstReport(t *testing.T) {
	r := newRig(t, opts{})
	specs := numbers("76", 1)
	n := specs[0].number
	a := r.otherCampaign("A", specs)
	b := r.newCampaign("B", nil)
	r.importContacts(b, specs)
	r.start(b)

	// B's own dial ends unanswered; the contact is due again at noon.
	r.end(r.placer.liveCalls()[0], endNoAnswer)
	r.settle()
	r.setNextAttempt(b, n, ny(t, "2026-06-01 12:00"))
	// A touches the number at 10:30; the 24 h window binds until 10:30
	// tomorrow.
	r.at(ny(t, "2026-06-01 10:30"))
	r.dialed(a, n, campaign.OutcomeNoAnswer, r.clock.Now())
	r.dialer().Wake()
	r.tick(time.Second)

	release := ny(t, "2026-06-02 10:30")
	p := r.progress(b)
	if p.Activity != campaign.ActivityWaitingFrequency || p.NextDialAt == nil || !p.NextDialAt.Equal(release) {
		t.Fatalf("progress = %+v, want WAITING_FREQUENCY until %v", p, release)
	}
	ct := r.contactOf(b, n)
	if ct.NextAttemptAt == nil || !ct.NextAttemptAt.Equal(release) {
		t.Errorf("the contact is due %v, want the release %v", ct.NextAttemptAt, release)
	}
	if _, freqHeld := r.marks(b, n); !freqHeld {
		t.Error("the deferred contact carries no frequency mark")
	}
	if got := r.placer.placedTo(n); got != 1 {
		t.Errorf("placed %d times, want 1: nothing dialled at a mere retry time", got)
	}

	// Listing the number re-arms the mark: the contact is due at once and is
	// dialled.
	r.listTestNumber(n)
	if got := r.placer.placedTo(n); got != 2 {
		t.Errorf("placed %d times after listing, want the 2nd", got)
	}
	if _, freqHeld := r.marks(b, n); freqHeld {
		t.Error("the mark survived the listing")
	}
	r.noViolations()
}

// The calling window applies to the release as it does to any dial time: a
// hold that ends while the window is shut releases at its next opening.
func TestAFrequencyReleaseOutsideTheCallingHoursMovesToTheOpening(t *testing.T) {
	r := newRig(t, opts{outer: "09:00-18:00", start: ny(t, "2026-06-01 08:00")})
	specs := numbers("77", 1)
	n := specs[0].number
	a := r.otherCampaign("A", specs)
	b := r.newCampaign("B", nil)
	r.importContacts(b, specs)
	r.start(b)
	// The window is shut at 08:00, so B's first dial waits for 09:00.
	r.tick(time.Second)
	if got := r.placer.placedTo(n); got != 0 {
		t.Fatalf("%d placements before the window opens, want 0", got)
	}
	r.at(ny(t, "2026-06-01 09:00"))
	r.end(r.placer.liveCalls()[0], endNoAnswer)
	r.settle()
	r.setNextAttempt(b, n, ny(t, "2026-06-01 12:00"))

	// A touches the number at 10:30: the hold ends at 10:30 tomorrow, inside
	// the window, so the release stays.
	r.at(ny(t, "2026-06-01 10:30"))
	r.dialed(a, n, campaign.OutcomeNoAnswer, r.clock.Now())
	r.dialer().Wake()
	r.tick(time.Second)
	if release := ny(t, "2026-06-02 10:30"); true {
		p := r.progress(b)
		if p.Activity != campaign.ActivityWaitingFrequency || p.NextDialAt == nil || !p.NextDialAt.Equal(release) {
			t.Fatalf("progress = %+v, want WAITING_FREQUENCY until %v", p, release)
		}
	}

	// A second contact, held by a touch at 08:30 this morning (written for
	// another campaign so B's only dial stands): the hold ends at 08:30
	// tomorrow, before the window opens, and the release is the 09:00
	// opening.
	specs2 := numbers("78", 1)
	n2 := specs2[0].number
	a2 := r.otherCampaign("A2", specs2)
	r.importContacts(b, specs2)
	r.dialed(a2, n2, campaign.OutcomeNoAnswer, ny(t, "2026-06-01 08:30"))
	r.setNextAttempt(b, n2, ny(t, "2026-06-01 12:00"))
	r.dialer().Wake()
	r.tick(time.Second)

	release := ny(t, "2026-06-02 09:00")
	ct := r.contactOf(b, n2)
	if ct.NextAttemptAt == nil || !ct.NextAttemptAt.Equal(release) {
		t.Errorf("the window-bound contact is due %v, want the opening %v", ct.NextAttemptAt, release)
	}
	if _, freqHeld := r.marks(b, n2); !freqHeld {
		t.Error("the window-bound contact carries no frequency mark")
	}
	// It is now the earliest pending contact: the report names the opening,
	// and the contact is dialled there.
	if p := r.progress(b); p.Activity != campaign.ActivityWaitingFrequency || p.NextDialAt == nil || !p.NextDialAt.Equal(release) {
		t.Errorf("progress = %+v, want WAITING_FREQUENCY until the opening %v", p, release)
	}
	r.at(release)
	if got := r.placer.placedTo(n2); got != 1 {
		t.Errorf("the window-bound contact was placed %d times at the opening, want 1", got)
	}
	r.noViolations()
}

// With the held contact deferred out of the way, the earliest pending one
// left is an unheld contact and the report is its own retry time.
func TestAnUnheldContactAheadOfTheReleaseKeepsTheRetryReport(t *testing.T) {
	r := newRig(t, opts{})
	specs := numbers("79", 2)
	held, free := specs[0].number, specs[1].number
	a := r.otherCampaign("A", specs[:1])
	b := r.newCampaign("B", nil)
	r.importContacts(b, specs)
	r.start(b)
	r.endAll(func(string) string { return endNoAnswer })
	r.settle()

	// B1 retried at noon and held by A's 10:30 touch; B2 retried tomorrow at
	// 10:05 — after B's own touch on it (10:0x + 24 h), before the hold on
	// the shared number lifts (10:30 tomorrow).
	r.setNextAttempt(b, held, ny(t, "2026-06-01 12:00"))
	freeAt := ny(t, "2026-06-02 10:05")
	r.setNextAttempt(b, free, freeAt)
	r.at(ny(t, "2026-06-01 10:30"))
	r.dialed(a, held, campaign.OutcomeNoAnswer, r.clock.Now())
	r.dialer().Wake()
	r.tick(time.Second)

	p := r.progress(b)
	if p.Activity != campaign.ActivityWaitingRetry || p.NextDialAt == nil || !p.NextDialAt.Equal(freeAt) {
		t.Fatalf("progress = %+v, want WAITING_RETRY until the unheld contact's %v", p, freeAt)
	}
	if ct := r.contactOf(b, held); ct.NextAttemptAt == nil || !ct.NextAttemptAt.Equal(ny(t, "2026-06-02 10:30")) {
		t.Errorf("the held contact is due %v, want its release", ct.NextAttemptAt)
	}
	if ct := r.contactOf(b, free); ct.NextAttemptAt == nil || !ct.NextAttemptAt.Equal(freeAt) {
		t.Errorf("the unheld contact moved to %v, want %v kept", ct.NextAttemptAt, freeAt)
	}
	if _, freqHeld := r.marks(b, free); freqHeld {
		t.Error("the unheld contact was marked")
	}
	r.noViolations()
}

// A contact whose own retry time comes after the hold's release is not moved
// and carries no mark: at its retry time the number is free to dial.
func TestAContactWhoseRetryComesAfterTheFrequencyReleaseIsNotMoved(t *testing.T) {
	r := newRig(t, opts{})
	specs := numbers("80", 1)
	n := specs[0].number
	a := r.otherCampaign("A", specs)
	b := r.newCampaign("B", nil)
	r.importContacts(b, specs)
	r.start(b)
	r.end(r.placer.liveCalls()[0], endNoAnswer)
	r.settle()

	// A touches at 10:30 (hold until tomorrow 10:30); the contact's own retry
	// is tomorrow at 11:00, later still.
	r.at(ny(t, "2026-06-01 10:30"))
	r.dialed(a, n, campaign.OutcomeNoAnswer, r.clock.Now())
	later := ny(t, "2026-06-02 11:00")
	r.setNextAttempt(b, n, later)
	r.dialer().Wake()
	r.tick(time.Second)

	ct := r.contactOf(b, n)
	if ct.NextAttemptAt == nil || !ct.NextAttemptAt.Equal(later) {
		t.Errorf("the contact is due %v, want its own retry time %v kept", ct.NextAttemptAt, later)
	}
	if _, freqHeld := r.marks(b, n); freqHeld {
		t.Error("a contact whose retry is after the release was marked")
	}
	p := r.progress(b)
	if p.Activity != campaign.ActivityWaitingRetry || p.NextDialAt == nil || !p.NextDialAt.Equal(later) {
		t.Errorf("progress = %+v, want WAITING_RETRY until %v", p, later)
	}
	r.noViolations()
}

// Both holds at once: the frequency window and the daily dial cap bind on the
// same contact, whose own retry time comes before either releases it. The
// hold that releases last names the activity, and nextDialAt, the stored due
// time and the one mark the contact carries (ck_campaign_contacts_one_hold)
// name that hold too, so a call goes out at the reported time and nothing at
// the other hold's release. Before #593 the early deferral always used the
// cap's release and mark, so with the frequency hold releasing last the
// campaign reported WAITING_FREQUENCY with the cap's release as nextDialAt, a
// time at which the dialer only moved the contact on to the frequency
// release.
func TestWithBothHoldsTheLaterReleaseNamesTheReportTheDueTimeAndTheMark(t *testing.T) {
	for _, tc := range []struct {
		name      string
		prefix    string
		frequency time.Duration
		// touchAt is when A touches the number and B reaches the cap. With
		// isCapFirst the dialer judges the cap one pass before A's touch.
		touchAt    string
		isCapFirst bool
		activity   campaign.Activity
		// release is the later of the two releases, earlier the other.
		release, earlier string
		isFrequencyMark  bool
	}{
		{
			// A's touch at 10:30 holds the number until 10:30 tomorrow; the
			// cap lets it go at 09:00 tomorrow, the window's opening.
			name: "frequency hold later than the cap", prefix: "89", frequency: 24 * time.Hour,
			touchAt: "2026-06-01 10:30", activity: campaign.ActivityWaitingFrequency,
			release: "2026-06-02 10:30", earlier: "2026-06-02 09:00", isFrequencyMark: true,
		},
		{
			// The same, with the cap seen first: the contact already waits at
			// the cap's release with the cap's mark when A's touch comes.
			name: "frequency hold later than the cap, bound after the cap's deferral", prefix: "90", frequency: 24 * time.Hour,
			touchAt: "2026-06-01 10:30", isCapFirst: true, activity: campaign.ActivityWaitingFrequency,
			release: "2026-06-02 10:30", earlier: "2026-06-02 09:00", isFrequencyMark: true,
		},
		{
			// A 4 h window: A's touch at 10:30 holds the number until 14:30
			// today; the cap holds it until 09:00 tomorrow.
			name: "cap later than the frequency hold", prefix: "91", frequency: 4 * time.Hour,
			touchAt: "2026-06-01 10:30", activity: campaign.ActivityWaitingDailyCap,
			release: "2026-06-02 09:00", earlier: "2026-06-01 14:30", isFrequencyMark: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, opts{dailyCap: 3, frequency: tc.frequency})
			specs := numbers(tc.prefix, 1)
			n := specs[0].number
			a := r.otherCampaign("A", specs)
			b := r.newCampaign("B", nil)
			r.importContacts(b, specs)
			r.start(b)

			// B's dial at 10:00 ends unanswered; the contact is due again at
			// noon, before either hold ends.
			r.end(r.placer.liveCalls()[0], endNoAnswer)
			r.settle()
			r.setNextAttempt(b, n, ny(t, "2026-06-01 12:00"))
			r.at(ny(t, tc.touchAt))
			// Two more dials of B's today make three, the cap.
			for i := 0; i < 2; i++ {
				r.dialed(b, n, campaign.OutcomeNoAnswer, r.clock.Now())
			}
			if tc.isCapFirst {
				r.dialer().Wake()
				r.settle()
				if ct := r.contactOf(b, n); ct.NextAttemptAt == nil || !ct.NextAttemptAt.Equal(ny(t, tc.earlier)) {
					t.Fatalf("before A's touch the contact is due %v, want the cap's release %v", ct.NextAttemptAt, tc.earlier)
				}
				if capHeld, _ := r.marks(b, n); !capHeld {
					t.Fatal("before A's touch the contact carries no cap mark")
				}
			}
			r.dialed(a, n, campaign.OutcomeNoAnswer, r.clock.Now())
			r.dialer().Wake()
			r.tick(time.Second)

			release, earlier := ny(t, tc.release), ny(t, tc.earlier)
			p := r.progress(b)
			if p.Activity != tc.activity {
				t.Errorf("activity = %s, want %s", p.Activity, tc.activity)
			}
			if p.NextDialAt == nil || !p.NextDialAt.Equal(release) {
				t.Errorf("nextDialAt = %v, want the later release %v", p.NextDialAt, release)
			}
			if ct := r.contactOf(b, n); ct.NextAttemptAt == nil || !ct.NextAttemptAt.Equal(release) {
				t.Errorf("the contact is due %v, want the later release %v", ct.NextAttemptAt, release)
			}
			wantMark := map[bool]string{true: "the frequency hold's", false: "the cap's"}[tc.isFrequencyMark]
			if capHeld, freqHeld := r.marks(b, n); freqHeld != tc.isFrequencyMark || capHeld == tc.isFrequencyMark {
				t.Errorf("marks: dailyCap %v frequency %v, want only %s", capHeld, freqHeld, wantMark)
			}
			var both int
			if err := r.st.Pool.QueryRow(context.Background(),
				`SELECT count(*) FROM campaign_contacts WHERE is_frequency_held AND is_daily_cap_held`).Scan(&both); err != nil {
				t.Fatal(err)
			}
			if both != 0 {
				t.Errorf("%d contacts carry both marks, want none", both)
			}

			// Nothing goes out at the other hold's release; the call goes out
			// at the reported one.
			r.at(earlier)
			if got := r.placer.placedTo(n); got != 1 {
				t.Errorf("placed %d times at the earlier release %v, want only B's first dial", got, earlier)
			}
			r.at(release)
			if got := r.placer.placedTo(n); got != 2 {
				t.Errorf("placed %d times at the later release %v, want the second dial", got, release)
			}
			r.noViolations()
		})
	}
}
