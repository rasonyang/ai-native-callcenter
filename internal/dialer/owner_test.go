// SPDX-License-Identifier: Apache-2.0

package dialer

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
)

// A DIALING attempt no flight and no live call holds is settled by the sweep
// once it is past the bound the switch allows the leg: ring timeout +
// MaxCallDuration + BackstopMargin. The instance's own campaigns are swept,
// and a CANCELLED campaign's attempts whatever their owner, because a
// cancelled campaign cannot be paused and resumed through another instance to
// move its owner. An attempt past the bound that a flight or a live call holds,
// or that belongs to another instance's non-cancelled campaign, is left alone.
func TestTheSweepSettlesOnlyOwnStaleUnownedAttempts(t *testing.T) {
	for _, tc := range []struct {
		name       string
		instanceID string
		otherID    string
	}{
		{"with an id", "sw1", "sw2"},
		{"without an id", "", "sw1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			r := newRig(t, opts{
				instanceID: tc.instanceID, maxCallDuration: 60 * time.Second, safetyScan: 10 * time.Second,
			})
			r.settle()
			t0 := r.clock.Now()

			own := r.newCampaign("own", func(s *camSpec) { s.max = 4; s.ring = 30 })
			ownContacts := r.importContacts(own, numbers("70", 4))
			if _, err := r.st.Campaigns().Start(ctx, own.ID); err != nil {
				t.Fatal(err)
			}
			other := r.newCampaign("other", func(s *camSpec) { s.max = 1; s.ring = 30 })
			otherContacts := r.importContacts(other, numbers("71", 1))
			if _, err := r.st.Pool.Exec(ctx,
				`UPDATE campaigns SET status = 'RUNNING', owner_instance_id = $2, started_at = now(), updated_at = now() WHERE id = $1`,
				other.ID, tc.otherID); err != nil {
				t.Fatal(err)
			}
			cancelled := r.newCampaign("cancelled", func(s *camSpec) { s.max = 1; s.ring = 30 })
			cancelledContacts := r.importContacts(cancelled, numbers("72", 1))
			if _, err := r.st.Pool.Exec(ctx,
				`UPDATE campaigns SET status = 'CANCELLED', owner_instance_id = $2, started_at = now(), finished_at = now(), updated_at = now() WHERE id = $1`,
				cancelled.ID, tc.otherID); err != nil {
				t.Fatal(err)
			}
			unowned := r.newCampaign("cancelled unowned", func(s *camSpec) { s.max = 1; s.ring = 30 })
			unownedContacts := r.importContacts(unowned, numbers("73", 1))
			if _, err := r.st.Pool.Exec(ctx,
				`UPDATE campaigns SET status = 'CANCELLED', started_at = now(), finished_at = now(), updated_at = now() WHERE id = $1`,
				unowned.ID); err != nil {
				t.Fatal(err)
			}

			// The bound at the sweep time t1: 30 s ring + 60 s
			// MaxCallDuration + 30 s BackstopMargin.
			const bound = 30*time.Second + 60*time.Second + 30*time.Second
			t1 := t0.Add(10 * time.Second)
			begin := func(contact campaign.Contact, startedAt time.Time) campaign.Attempt {
				t.Helper()
				att, err := r.st.Attempts().Begin(ctx, contact.ID, startedAt)
				if err != nil {
					t.Fatalf("begin attempt: %v", err)
				}
				return att
			}
			stale := begin(ownContacts[0], t1.Add(-bound-time.Second))
			inside := begin(ownContacts[1], t1.Add(-bound+time.Second))
			flown := begin(ownContacts[2], t1.Add(-bound-10*time.Second))
			live := begin(ownContacts[3], t1.Add(-bound-10*time.Second))
			foreign := begin(otherContacts[0], t1.Add(-bound-10*time.Second))
			cancelledStale := begin(cancelledContacts[0], t1.Add(-bound-10*time.Second))
			unownedStale := begin(unownedContacts[0], t1.Add(-bound-10*time.Second))

			// A flight the backstop has not looked at yet, and a call the
			// registry holds live although the dialer has no flight for it.
			if err := r.dialer().run(ctx, func(context.Context) {
				d := r.dialer()
				d.flights[flown.CallID] = &flight{
					attemptID: flown.ID, contactID: flown.ContactID, campaignID: flown.CampaignID,
					callID: flown.CallID, startedAt: flown.StartedAt, ring: 30 * time.Second,
					nextCheck: t1.Add(time.Hour),
				}
				d.inflight[flown.CampaignID]++
				d.ringing++
				d.ringBy(flown.CampaignID, 1)
				obsInFlight(false, 1)
			}); err != nil {
				t.Fatal(err)
			}
			r.placer.markLive(live.CallID, live.Number, t0)

			r.clock.Set(t1)
			r.settle()

			got, err := r.st.Attempts().Get(ctx, stale.CallID)
			if err != nil || got.State != campaign.AttemptFinished || got.Outcome != campaign.OutcomeUnknown {
				t.Errorf("stale own attempt past the bound = %+v, %v; want FINISHED/UNKNOWN", got, err)
			}
			staleContact := r.contactOf(own, stale.Number)
			if staleContact.Attempts != 1 || staleContact.SystemFailures != 0 ||
				staleContact.Status != campaign.ContactActive || staleContact.LastOutcome != campaign.OutcomeUnknown {
				t.Errorf("the stale attempt's contact = %+v, want ACTIVE, one attempt and UNKNOWN", staleContact)
			}
			if staleContact.NextAttemptAt == nil {
				t.Error("the stale attempt's contact has no retry time")
			} else if want := t1.Add(24 * time.Hour); staleContact.NextAttemptAt.Sub(want).Abs() > time.Second {
				t.Errorf("the retry is at %s, want %s (UNKNOWN's 24 h interval)", staleContact.NextAttemptAt, want)
			}
			got, err = r.st.Attempts().Get(ctx, cancelledStale.CallID)
			if err != nil || got.State != campaign.AttemptFinished || got.Outcome != campaign.OutcomeUnknown {
				t.Errorf("cancelled campaign's stale attempt past the bound = %+v, %v; want FINISHED/UNKNOWN", got, err)
			}
			cancelledContact := r.contactOf(cancelled, cancelledStale.Number)
			if cancelledContact.Attempts != 1 || cancelledContact.SystemFailures != 0 ||
				cancelledContact.Status != campaign.ContactActive || cancelledContact.LastOutcome != campaign.OutcomeUnknown {
				t.Errorf("the cancelled stale attempt's contact = %+v, want ACTIVE, one attempt and UNKNOWN", cancelledContact)
			}
			if cancelledContact.NextAttemptAt == nil {
				t.Error("the cancelled stale attempt's contact has no retry time")
			} else if want := t1.Add(24 * time.Hour); cancelledContact.NextAttemptAt.Sub(want).Abs() > time.Second {
				t.Errorf("the cancelled stale attempt's retry is at %s, want %s (UNKNOWN's 24 h interval)", cancelledContact.NextAttemptAt, want)
			}
			got, err = r.st.Attempts().Get(ctx, unownedStale.CallID)
			if err != nil || got.State != campaign.AttemptFinished || got.Outcome != campaign.OutcomeUnknown {
				t.Errorf("unowned cancelled campaign's stale attempt past the bound = %+v, %v; want FINISHED/UNKNOWN", got, err)
			}
			if unownedContact := r.contactOf(unowned, unownedStale.Number); unownedContact.Attempts != 1 ||
				unownedContact.Status != campaign.ContactActive || unownedContact.LastOutcome != campaign.OutcomeUnknown {
				t.Errorf("the unowned cancelled stale attempt's contact = %+v, want ACTIVE, one attempt and UNKNOWN", unownedContact)
			}
			for name, att := range map[string]campaign.Attempt{
				"1 s inside the bound": inside,
				"in flights":           flown,
				"live and not flown":   live,
				"another instance's":   foreign,
			} {
				got, err := r.st.Attempts().Get(ctx, att.CallID)
				if err != nil || got.State != campaign.AttemptDialing || got.Outcome != "" {
					t.Errorf("%s: attempt = %+v, %v; want still DIALING", name, got, err)
				}
			}
			if got := r.placer.total(); got != 0 {
				t.Errorf("the sweep placed %d call(s)", got)
			}
		})
	}
}

// Two dialers on one database each dial only the campaign their own instance
// owns. After a Pause through the owner and a Resume through the other, the
// other owns and dials the campaign, the calls the old owner still has up stay
// untouched past the ring timeout and end from their CDRs, each finished once
// and with no UNKNOWN.
func TestTwoDialersDialOnlyTheirOwnCampaignsAndACampaignMovesOnResume(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	finished := map[uuid.UUID][]campaign.Finished{}
	r1 := newRig(t, opts{
		instanceID: "sw1", maxCallDuration: 60 * time.Second, safetyScan: 10 * time.Second,
		onFinished: func(f campaign.Finished) {
			mu.Lock()
			finished[f.CallID] = append(finished[f.CallID], f)
			mu.Unlock()
		},
	})
	r1.settle()
	r2 := r1.secondInstance(t, "sw2", "95098", opts{maxCallDuration: 60 * time.Second, safetyScan: 10 * time.Second})
	r2.settle()

	a := r1.newCampaign("A", func(s *camSpec) { s.max = 2; s.ring = 30 })
	r1.importContacts(a, numbers("80", 3))
	b := r2.newCampaign("B", func(s *camSpec) { s.max = 1; s.ring = 30 })
	r2.importContacts(b, numbers("81", 3))
	r1.start(a)
	r2.start(b)

	owner := func(id uuid.UUID) *string {
		t.Helper()
		var o *string
		if err := r1.st.Pool.QueryRow(ctx, `SELECT owner_instance_id FROM campaigns WHERE id = $1`, id).Scan(&o); err != nil {
			t.Fatal(err)
		}
		return o
	}
	if o := owner(a.ID); o == nil || *o != "sw1" {
		t.Fatalf("campaign A's owner after Start through sw1 is %v, want sw1", o)
	}
	if o := owner(b.ID); o == nil || *o != "sw2" {
		t.Fatalf("campaign B's owner after Start through sw2 is %v, want sw2", o)
	}

	r1Calls := r1.placer.placedCalls()
	r2Calls := r2.placer.placedCalls()
	if len(r1Calls) != 2 {
		t.Fatalf("sw1 placed %d calls, want campaign A's 2", len(r1Calls))
	}
	for _, c := range r1Calls {
		if c.Req.CampaignID != a.ID {
			t.Errorf("sw1 placed a call for campaign %s, want only A %s", c.Req.CampaignID, a.ID)
		}
	}
	if len(r2Calls) != 1 {
		t.Fatalf("sw2 placed %d calls, want campaign B's 1", len(r2Calls))
	}
	for _, c := range r2Calls {
		if c.Req.CampaignID != b.ID {
			t.Errorf("sw2 placed a call for campaign %s, want only B %s", c.Req.CampaignID, b.ID)
		}
	}
	r1CallsBeforeMove := len(r1.placer.placedCalls())
	oldCalls := r1.placer.liveCalls()
	if len(oldCalls) != 2 {
		t.Fatalf("sw1 has %d calls up, want 2", len(oldCalls))
	}

	// Pause through the owner, then Resume through the other instance: the
	// campaign moves, and instance 1 must place nothing more for it.
	if _, err := r1.dialer().Pause(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	r1.settle()
	if o := owner(a.ID); o == nil || *o != "sw1" {
		t.Errorf("Pause through sw1 changed the owner to %v, want sw1", o)
	}
	if _, err := r2.dialer().Resume(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	r2.settle()
	if o := owner(a.ID); o == nil || *o != "sw2" {
		t.Errorf("Resume through sw2 left the owner %v, want sw2", o)
	}
	if got := len(r1.placer.placedCalls()); got != r1CallsBeforeMove {
		t.Errorf("sw1 placed %d call(s) after the campaign moved, want none (total %d, before %d)",
			got-r1CallsBeforeMove, got, r1CallsBeforeMove)
	}
	moved := r2.placer.placedCalls()[len(r2Calls):]
	if len(moved) != 1 || moved[0].Req.CampaignID != a.ID {
		t.Fatalf("sw2 placed %v after the Resume, want A's one remaining call", moved)
	}

	// Past the ring timeout plus BackstopMargin, but inside the switch's
	// bound: the old owner's calls are talking on its switch, so the new
	// owner's sweep must leave them alone.
	// Advance past the ring timeout + BackstopMargin (60 s) and short of the
	// sweep's bound (ring + MaxCallDuration + margin = 120 s).
	r1.clock.Advance(90 * time.Second)
	r1.settle()
	r2.settle()
	for _, c := range oldCalls {
		att, err := r1.st.Attempts().Get(ctx, c.Req.CallID)
		if err != nil || att.State != campaign.AttemptDialing || att.Outcome != "" {
			t.Errorf("old owner's talking call past ring timeout + BackstopMargin = %+v, %v; want still DIALING", att, err)
		}
	}

	// The old owner's calls end with their CDRs: each attempt is finished
	// once from its CDR, and never as UNKNOWN.
	for _, c := range oldCalls {
		r1.end(c, endAnswered)
	}
	r1.settle()
	r2.settle()
	for _, c := range oldCalls {
		att, err := r1.st.Attempts().Get(ctx, c.Req.CallID)
		if err != nil || att.State != campaign.AttemptFinished || att.Outcome != campaign.OutcomeAnswered {
			t.Errorf("old owner's call after its CDR = %+v, %v; want FINISHED/ANSWERED", att, err)
		}
		mu.Lock()
		events := append([]campaign.Finished(nil), finished[c.Req.CallID]...)
		mu.Unlock()
		if len(events) != 1 || events[0].IsRevision || events[0].Outcome != campaign.OutcomeAnswered {
			t.Errorf("call %s was finished %d time(s) (%+v), want once from its CDR and not as a revision", c.Req.CallID, len(events), events)
		}
	}
	r1.noViolations()
	r2.noViolations()
}
