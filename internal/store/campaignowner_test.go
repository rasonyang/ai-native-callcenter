// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
)

// withInstance is another instance's view of the same database: the same pool
// and queries, with its own id.
func withInstance(st *Store, instanceID string) *Store {
	other := *st
	other.InstanceID = instanceID
	return &other
}

// ownerOf reads a campaign's owner as it is stored: nil is NULL, never "".
func ownerOf(t *testing.T, st *Store, id uuid.UUID) *string {
	t.Helper()
	var owner *string
	if err := st.Pool.QueryRow(context.Background(),
		`SELECT owner_instance_id FROM campaigns WHERE id = $1`, id).Scan(&owner); err != nil {
		t.Fatalf("read campaign %s owner: %v", id, err)
	}
	return owner
}

func startOwnedCampaign(t *testing.T, st *Store, didID uuid.UUID, owner, name, prefix string) (campaign.Campaign, []campaign.Contact) {
	t.Helper()
	ctx := context.Background()
	inst := withInstance(st, owner)
	c, err := inst.Campaigns().Create(ctx, newCampaign(didID, name))
	if err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	if _, err := inst.Campaigns().ImportContacts(ctx, c.ID, contactsFor(prefix, 1)); err != nil {
		t.Fatalf("import contacts of %s: %v", name, err)
	}
	got, err := inst.Campaigns().Start(ctx, c.ID)
	if err != nil {
		t.Fatalf("start %s: %v", name, err)
	}
	contacts, _, err := inst.Campaigns().ListContacts(ctx, c.ID, campaign.ContactFilter{Limit: 10})
	if err != nil {
		t.Fatalf("contacts of %s: %v", name, err)
	}
	return got, contacts
}

func TestStartAndResumeWriteTheOwnerAndOtherMovesLeaveIt(t *testing.T) {
	ctx := context.Background()
	st, _ := openCampaigns(t)
	didID, _ := seedDID(t, st, "95099", false)

	// No id: Start writes NULL, never the empty string; Pause leaves it.
	plain, err := st.Campaigns().Create(ctx, newCampaign(didID, "no id"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := withInstance(st, "").Campaigns().Start(ctx, plain.ID); err != nil {
		t.Fatal(err)
	}
	if owner := ownerOf(t, st, plain.ID); owner != nil {
		t.Errorf("Start with no id wrote owner %q, want NULL", *owner)
	}
	if _, err := withInstance(st, "").Campaigns().Pause(ctx, plain.ID); err != nil {
		t.Fatal(err)
	}
	if owner := ownerOf(t, st, plain.ID); owner != nil {
		t.Errorf("Pause changed the owner to %q, want NULL", *owner)
	}

	// Resume through an instance with an id moves the owner to it.
	if _, err := withInstance(st, "sw1").Campaigns().Resume(ctx, plain.ID); err != nil {
		t.Fatal(err)
	}
	if owner := ownerOf(t, st, plain.ID); owner == nil || *owner != "sw1" {
		t.Errorf("Resume through sw1 left owner %v, want sw1", owner)
	}
	// Resume with no id clears it again.
	if _, err := withInstance(st, "").Campaigns().Pause(ctx, plain.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := withInstance(st, "").Campaigns().Resume(ctx, plain.ID); err != nil {
		t.Fatal(err)
	}
	if owner := ownerOf(t, st, plain.ID); owner != nil {
		t.Errorf("Resume with no id wrote owner %q, want NULL", *owner)
	}

	// Start through sw1 writes it; Pause, a breaker's PauseFor and a
	// carrier-refusal pause leave it as it is; Resume through sw2 moves it.
	c, _ := startOwnedCampaign(t, st, didID, "sw1", "owned", "10")
	if owner := ownerOf(t, st, c.ID); owner == nil || *owner != "sw1" {
		t.Fatalf("Start through sw1 wrote owner %v, want sw1", owner)
	}
	if _, err := withInstance(st, "sw2").Campaigns().Pause(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	if owner := ownerOf(t, st, c.ID); owner == nil || *owner != "sw1" {
		t.Errorf("Pause changed owner to %v, want sw1", owner)
	}
	if _, err := withInstance(st, "sw2").Campaigns().Resume(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	if owner := ownerOf(t, st, c.ID); owner == nil || *owner != "sw2" {
		t.Errorf("Resume through sw2 wrote owner %v, want sw2", owner)
	}
	if paused, err := withInstance(st, "sw1").Dialer().PauseFor(ctx, c.ID, campaign.PauseTrunkFailure); err != nil || !paused {
		t.Fatalf("breaker pause = %v, %v", paused, err)
	}
	if owner := ownerOf(t, st, c.ID); owner == nil || *owner != "sw2" {
		t.Errorf("a breaker pause changed owner to %v, want sw2", owner)
	}
	if _, err := withInstance(st, "sw1").Campaigns().Resume(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	if paused, _, err := withInstance(st, "sw2").Dialer().PauseForCarrierRefusals(ctx, c.ID, []uuid.UUID{}, time.Now()); err != nil || !paused {
		t.Fatalf("carrier refusal pause = %v, %v", paused, err)
	}
	if owner := ownerOf(t, st, c.ID); owner == nil || *owner != "sw1" {
		t.Errorf("a carrier-refusal pause changed owner to %v, want sw1", owner)
	}

	// Cancel leaves the owner.
	cancelled, _ := startOwnedCampaign(t, st, didID, "sw1", "to cancel", "11")
	if _, err := withInstance(st, "sw2").Campaigns().Cancel(ctx, cancelled.ID); err != nil {
		t.Fatal(err)
	}
	if owner := ownerOf(t, st, cancelled.ID); owner == nil || *owner != "sw1" {
		t.Errorf("Cancel changed owner to %v, want sw1", owner)
	}

	// Complete leaves the owner: the campaign is RUNNING, has a contact and
	// nothing ACTIVE left.
	done, _ := startOwnedCampaign(t, st, didID, "sw1", "to complete", "12")
	if _, err := st.Pool.Exec(ctx, `UPDATE campaign_contacts SET status = 'DONE', next_attempt_at = NULL WHERE campaign_id = $1`, done.ID); err != nil {
		t.Fatal(err)
	}
	ok, err := withInstance(st, "sw2").Dialer().Complete(ctx, done.ID, time.Now())
	if err != nil || !ok {
		t.Fatalf("Complete = %v, %v", ok, err)
	}
	if owner := ownerOf(t, st, done.ID); owner == nil || *owner != "sw1" {
		t.Errorf("Complete changed owner to %v, want sw1", owner)
	}
}

func TestOwnedQueriesReturnOnlyTheirInstanceRows(t *testing.T) {
	ctx := context.Background()
	st, _ := openCampaigns(t)
	didID, _ := seedDID(t, st, "95099", false)

	type fixture struct {
		owner    string
		campaign campaign.Campaign
		contact  campaign.Contact
		attempt  campaign.Attempt
	}
	var all []fixture
	for i, owner := range []string{"", "sw1", "sw2"} {
		prefix := fmt.Sprintf("%d", 20+i)
		c, contacts := startOwnedCampaign(t, st, didID, owner, "owner-"+owner, prefix)
		att, err := st.Attempts().Begin(ctx, contacts[0].ID, time.Now())
		if err != nil {
			t.Fatalf("begin for owner %q: %v", owner, err)
		}
		if _, err := st.Pool.Exec(ctx, `UPDATE campaign_attempts
			SET declared_lead_intent = 'HIGH', lead_verdict = 'PENDING',
			    lead_judge_deadline_at = now() + interval '1 hour'
			WHERE id = $1`, att.ID); err != nil {
			t.Fatalf("owe judgement for owner %q: %v", owner, err)
		}
		all = append(all, fixture{owner: owner, campaign: c, contact: contacts[0], attempt: att})
	}

	expected := map[string]fixture{}
	for _, f := range all {
		expected[f.owner] = f
	}
	for owner, want := range expected {
		inst := withInstance(st, owner)

		running, err := inst.Dialer().RunningCampaigns(ctx)
		if err != nil {
			t.Fatalf("running campaigns for %q: %v", owner, err)
		}
		if len(running) != 1 || running[0].ID != want.campaign.ID {
			t.Errorf("RunningCampaigns for %q = %v, want only campaign %s", owner, running, want.campaign.ID)
		}

		dialing, err := inst.Dialer().Dialing(ctx)
		if err != nil {
			t.Fatalf("dialing for %q: %v", owner, err)
		}
		if len(dialing) != 1 || dialing[0].Attempt.CallID != want.attempt.CallID {
			t.Errorf("Dialing for %q = %v, want only attempt %s", owner, dialing, want.attempt.CallID)
		}

		pending, err := inst.LeadJudgements().PendingLeadJudgements(ctx, 100)
		if err != nil {
			t.Fatalf("pending judgements for %q: %v", owner, err)
		}
		if len(pending) != 1 || pending[0].CallID != want.attempt.CallID {
			t.Errorf("PendingLeadJudgements for %q = %v, want only call %s", owner, pending, want.attempt.CallID)
		}
	}

	// The attempt of a campaign that is PAUSED is still its owner's to
	// settle: the attempts filter is by owner alone, not by campaign status.
	if _, err := withInstance(st, "sw1").Campaigns().Pause(ctx, expected["sw1"].campaign.ID); err != nil {
		t.Fatal(err)
	}
	if running, err := withInstance(st, "sw1").Dialer().RunningCampaigns(ctx); err != nil || len(running) != 0 {
		t.Errorf("RunningCampaigns after Pause = %v, %v, want none", running, err)
	}
	if dialing, err := withInstance(st, "sw1").Dialer().Dialing(ctx); err != nil || len(dialing) != 1 || dialing[0].Attempt.CallID != expected["sw1"].attempt.CallID {
		t.Errorf("Dialing after Pause = %v, %v, want the paused campaign's attempt %s", dialing, err, expected["sw1"].attempt.CallID)
	}
}
