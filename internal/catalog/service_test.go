// SPDX-License-Identifier: Apache-2.0

package catalog

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// tierCall is one staffing command the service sent to the switch.
type tierCall struct {
	queue, agent    string
	level, position int
}

type fakeSwitch struct {
	isUp bool
	// onSwitch is what the switch already believes, keyed by agent. Queue names
	// are returned unchanged, including any legacy domain-qualified names.
	onSwitch map[string][]string
	added    []tierCall
	removed  []tierCall
	set      []tierCall
}

func (f *fakeSwitch) ReloadQueue(string) error               { return nil }
func (f *fakeSwitch) LoadedQueues() ([]string, error)        { return nil, nil }
func (f *fakeSwitch) UnloadQueue(string) error               { return nil }
func (f *fakeSwitch) HasWaitingCallers(string) (bool, error) { return false, nil }
func (f *fakeSwitch) IsUp() bool                             { return f.isUp }
func (f *fakeSwitch) AddCallcenterTier(queue, agent string, level, position int) error {
	f.added = append(f.added, tierCall{queue, agent, level, position})
	return nil
}
func (f *fakeSwitch) DeleteCallcenterTier(queue, agent string) error {
	f.removed = append(f.removed, tierCall{queue: queue, agent: agent})
	return nil
}

func (f *fakeSwitch) SetCallcenterTier(queue, agent string, _, want TierNumbers) error {
	f.set = append(f.set, tierCall{queue, agent, want.Level, want.Position})
	return nil
}

// CallcenterTierNumbers reports every tier at level 1, position 1. Tiers with
// other numbers are tested through the real adapter (internal/telephony).
func (f *fakeSwitch) CallcenterTierNumbers() (map[string]map[string]TierNumbers, error) {
	out := map[string]map[string]TierNumbers{}
	for agent, queues := range f.onSwitch {
		out[agent] = map[string]TierNumbers{}
		for _, queue := range queues {
			out[agent][queue] = TierNumbers{Level: 1, Position: 1}
		}
	}
	return out, nil
}

// fakeStore carries only what SyncTiers reads.
type fakeStore struct {
	Store
	queues   []Queue
	staffing map[uuid.UUID][]QueueAgent
}

func (f *fakeStore) ListQueues(context.Context) ([]Queue, error) { return f.queues, nil }
func (f *fakeStore) ListQueueAgents(_ context.Context, queueID uuid.UUID) ([]QueueAgent, error) {
	return f.staffing[queueID], nil
}

type fakeNames struct{ missing, unreadable uuid.UUID }

func (f fakeNames) CallcenterName(_ context.Context, agentID uuid.UUID) (string, error) {
	switch agentID {
	case f.missing:
		return "", fmt.Errorf("%w: no such agent", ErrNotFound)
	case f.unreadable:
		return "", errors.New("connection refused")
	}
	return "agent-" + agentID.String()[32:], nil
}

// captureLogs collects what the service logs until the test ends.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	logs := &bytes.Buffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return logs
}

// A switch restart forgets its tiers. Presence is already rebuilt on reconnect;
// without this the agent exists on the switch but staffs nothing, so the queue
// has nobody to offer to and every caller waits out max_wait_time and abandons
// — while our own database still says the agent staffs the queue. The failure
// is invisible from this side, which is why it is restored unconditionally.
func TestSyncTiersRestoresEveryQueuesStaffing(t *testing.T) {
	t.Parallel()
	support, sales := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	alice, bob := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())

	store := &fakeStore{
		queues: []Queue{{ID: support, Name: "support-en", IsEnabled: true}, {ID: sales, Name: "sales", IsEnabled: true}},
		staffing: map[uuid.UUID][]QueueAgent{
			support: {{AgentID: alice, Level: 1, Position: 1}, {AgentID: bob, Level: 2, Position: 1}},
			sales:   {{AgentID: alice, Level: 1, Position: 3}},
		},
	}
	sw := &fakeSwitch{isUp: true}
	svc := NewService(store, sw, fakeNames{})

	svc.SyncTiers(context.Background(), nil)

	if len(sw.added) != 3 {
		t.Fatalf("restored %d tiers, want 3: %+v", len(sw.added), sw.added)
	}
	// Level and position are carried through, not defaulted: they are the
	// order in which a queue widens its search.
	var found bool
	for _, c := range sw.added {
		if c.queue == "sales" && c.level == 1 && c.position == 3 {
			found = true
		}
	}
	if !found {
		t.Errorf("the sales tier lost its level/position: %+v", sw.added)
	}
}

func TestSyncTiersDoesNothingWhenTheSwitchIsDown(t *testing.T) {
	t.Parallel()
	queueID := uuid.Must(uuid.NewV7())
	store := &fakeStore{
		queues:   []Queue{{ID: queueID, Name: "support-en", IsEnabled: true}},
		staffing: map[uuid.UUID][]QueueAgent{queueID: {{AgentID: uuid.Must(uuid.NewV7()), Level: 1, Position: 1}}},
	}
	sw := &fakeSwitch{isUp: false}
	NewService(store, sw, fakeNames{}).SyncTiers(context.Background(), nil)

	if len(sw.added) != 0 {
		t.Errorf("sent %d commands to a switch that is down", len(sw.added))
	}
}

// An agent that no longer exists must not stop the queues behind it from being
// restored: one stale row would otherwise cost the whole call centre its
// routing.
func TestSyncTiersSkipsAMissingAgentAndKeepsGoing(t *testing.T) {
	t.Parallel()
	queueID := uuid.Must(uuid.NewV7())
	gone, present := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	store := &fakeStore{
		queues: []Queue{{ID: queueID, Name: "support-en", IsEnabled: true}},
		staffing: map[uuid.UUID][]QueueAgent{
			queueID: {{AgentID: gone, Level: 1, Position: 1}, {AgentID: present, Level: 1, Position: 2}},
		},
	}
	sw := &fakeSwitch{isUp: true}
	NewService(store, sw, fakeNames{missing: gone}).SyncTiers(context.Background(), nil)

	if len(sw.added) != 1 {
		t.Fatalf("restored %d tiers, want 1: %+v", len(sw.added), sw.added)
	}
	if sw.added[0].position != 2 {
		t.Errorf("restored the wrong tier: %+v", sw.added[0])
	}
}

// A name that cannot be read says nothing about the agent: taken for a deleted
// one, they would lose every queue on the switch (#1114).
func TestSyncTiersChangesNothingWhenAnAgentsNameCannotBeRead(t *testing.T) {
	support, sales := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	alice, bob, carol := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	store := &fakeStore{
		queues: []Queue{{ID: support, Name: "support-en", IsEnabled: true}, {ID: sales, Name: "sales", IsEnabled: true}},
		staffing: map[uuid.UUID][]QueueAgent{
			support: {{AgentID: alice, Level: 1, Position: 1}, {AgentID: bob, Level: 1, Position: 2}},
			sales:   {{AgentID: bob, Level: 1, Position: 1}, {AgentID: carol, Level: 1, Position: 2}},
		},
	}
	nameOf := func(id uuid.UUID) string {
		name, _ := fakeNames{}.CallcenterName(context.Background(), id)
		return name
	}
	// Carol's tier is missing, so a pass that went on would add it.
	sw := &fakeSwitch{isUp: true, onSwitch: map[string][]string{
		nameOf(alice): {"support-en"},
		nameOf(bob):   {"support-en", "sales"},
	}}

	_, err := NewService(store, sw, fakeNames{unreadable: bob}).SyncTiers(context.Background(), nil)

	if len(sw.removed) != 0 || len(sw.added) != 0 || len(sw.set) != 0 {
		t.Errorf("removed %+v, added %+v and set %+v, want no change", sw.removed, sw.added, sw.set)
	}
	if err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Errorf("SyncTiers() error = %v, want the failed read", err)
	}

	// The next pass, with the read working, restores what was missing.
	NewService(store, sw, fakeNames{}).SyncTiers(context.Background(), nil)
	if len(sw.removed) != 0 || len(sw.added) != 1 || sw.added[0].agent != nameOf(carol) {
		t.Errorf("then removed %+v and added %+v, want carol's tier added", sw.removed, sw.added)
	}
}

func TestSigningInLogsANameThatCannotBeRead(t *testing.T) {
	queueID, agentID := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	store := &fakeStore{
		queues:   []Queue{{ID: queueID, Name: "support-en", IsEnabled: true}},
		staffing: map[uuid.UUID][]QueueAgent{queueID: {{AgentID: agentID, Level: 1, Position: 1}}},
	}
	for name, tc := range map[string]struct {
		names  fakeNames
		logged bool
	}{
		"the read fails":    {fakeNames{unreadable: agentID}, true},
		"the agent is gone": {fakeNames{missing: agentID}, false},
	} {
		t.Run(name, func(t *testing.T) {
			sw := &fakeSwitch{isUp: true}
			logs := captureLogs(t)

			NewService(store, sw, tc.names).ReconcileAgentTiers(context.Background(), agentID)

			if len(sw.removed) != 0 || len(sw.added) != 0 {
				t.Errorf("removed %+v and added %+v, want no command", sw.removed, sw.added)
			}
			if got := strings.Contains(logs.String(), agentID.String()); got != tc.logged {
				t.Errorf("logged = %v, want %v: %s", got, tc.logged, logs)
			}
		})
	}
}

// The case this exists for: an agent staffed while signed out. mod_callcenter
// refuses a tier for an agent it does not know, so the staffing never reached
// the switch and nothing retried it. Signing in registers the agent, and the
// tier has to follow — otherwise they are Available, in a queue, and offered
// nothing, with our own database insisting they are staffed.
func TestSigningInAddsTheTierThatCouldNotBeAddedWhileSignedOut(t *testing.T) {
	t.Parallel()
	queueID, agentID := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	store := &fakeStore{
		queues:   []Queue{{ID: queueID, Name: "support-en", IsEnabled: true}},
		staffing: map[uuid.UUID][]QueueAgent{queueID: {{AgentID: agentID, Level: 1, Position: 2}}},
	}
	// The switch knows the agent now, but holds no tier for them.
	sw := &fakeSwitch{isUp: true, onSwitch: map[string][]string{}}
	svc := NewService(store, sw, fakeNames{})

	svc.ReconcileAgentTiers(context.Background(), agentID)

	if len(sw.added) != 1 {
		t.Fatalf("added %d tiers, want 1: %+v", len(sw.added), sw.added)
	}
	if sw.added[0].queue != "support-en" || sw.added[0].level != 1 || sw.added[0].position != 2 {
		t.Errorf("tier = %+v, want support-en at level 1 position 2 — the level and "+
			"position are the queue's search order, not defaults", sw.added[0])
	}
	if len(sw.removed) != 0 {
		t.Errorf("removed %+v while adding a missing tier", sw.removed)
	}
}

// The mirror case, and the worse of the two: a queue unstaffed while the agent
// was signed out leaves the switch still offering them its calls.
func TestSigningInRemovesATierThisSystemNoLongerHolds(t *testing.T) {
	t.Parallel()
	queueID, agentID := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	store := &fakeStore{
		queues: []Queue{{ID: queueID, Name: "support-en", IsEnabled: true}},
		// Nobody staffs it any more.
		staffing: map[uuid.UUID][]QueueAgent{queueID: {}},
	}
	sw := &fakeSwitch{isUp: true, onSwitch: map[string][]string{
		"agent-" + agentID.String()[32:]: {"support-en"},
	}}
	svc := NewService(store, sw, fakeNames{})

	svc.ReconcileAgentTiers(context.Background(), agentID)

	if len(sw.removed) != 1 || sw.removed[0].queue != "support-en" {
		t.Fatalf("removed %+v, want the stale support-en tier — an agent taking "+
			"calls for a queue they were removed from is the worse failure", sw.removed)
	}
	if len(sw.added) != 0 {
		t.Errorf("added %+v while removing a stale tier", sw.added)
	}
}

// Staffing nothing is a normal state, not a fault. The invariant is desired
// against actual, and zero against zero satisfies it.
func TestAnAgentWhoStaffsNothingStaysAtZero(t *testing.T) {
	t.Parallel()
	agentID := uuid.Must(uuid.NewV7())
	store := &fakeStore{
		queues:   []Queue{{ID: uuid.Must(uuid.NewV7()), Name: "support-en", IsEnabled: true}},
		staffing: map[uuid.UUID][]QueueAgent{},
	}
	sw := &fakeSwitch{isUp: true, onSwitch: map[string][]string{}}
	NewService(store, sw, fakeNames{}).ReconcileAgentTiers(context.Background(), agentID)

	if len(sw.added) != 0 || len(sw.removed) != 0 {
		t.Errorf("added %+v removed %+v; staffing nothing is a legitimate state",
			sw.added, sw.removed)
	}
}

// A switch that already agrees is left alone — the reconcile must be idempotent,
// because it runs on every registration.
func TestAMatchingSwitchIsNotTouched(t *testing.T) {
	t.Parallel()
	queueID, agentID := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	name := "agent-" + agentID.String()[32:]
	store := &fakeStore{
		queues:   []Queue{{ID: queueID, Name: "support-en", IsEnabled: true}},
		staffing: map[uuid.UUID][]QueueAgent{queueID: {{AgentID: agentID, Level: 1, Position: 1}}},
	}
	sw := &fakeSwitch{isUp: true, onSwitch: map[string][]string{name: {"support-en"}}}
	NewService(store, sw, fakeNames{}).ReconcileAgentTiers(context.Background(), agentID)

	if len(sw.added) != 0 || len(sw.removed) != 0 || len(sw.set) != 0 {
		t.Errorf("a matching switch was changed: added %+v removed %+v set %+v", sw.added, sw.removed, sw.set)
	}
}

// Reconnect converges every agent either side knows about, not only the ones
// this system staffs. An agent the switch still holds a tier for and this
// system does not is the one that leaves the switch offering calls on behalf of
// nobody.
func TestReconnectRemovesATierForAnAgentThisSystemDoesNotStaff(t *testing.T) {
	t.Parallel()
	queueID, staffed := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	store := &fakeStore{
		queues:   []Queue{{ID: queueID, Name: "support-en", IsEnabled: true}},
		staffing: map[uuid.UUID][]QueueAgent{queueID: {{AgentID: staffed, Level: 1, Position: 1}}},
	}
	sw := &fakeSwitch{isUp: true, onSwitch: map[string][]string{
		// Staffed here and known to the switch: nothing to do.
		"agent-" + staffed.String()[32:]: {"support-en"},
		// Known only to the switch. There is no agent id to look up, and none
		// is needed: the tier is deleted by the name the switch reported.
		"agent-ghost": {"support-en"},
	}}

	NewService(store, sw, fakeNames{}).SyncTiers(context.Background(), nil)

	if len(sw.added) != 0 {
		t.Errorf("added %+v; both sides already agreed on the staffed agent", sw.added)
	}
	if len(sw.removed) != 1 || sw.removed[0].agent != "agent-ghost" {
		t.Fatalf("removed %+v, want only the ghost's tier", sw.removed)
	}
}

// notOnSwitchError mimics what the adapter returns for an agent the switch has
// not met yet.
type notOnSwitchError struct{}

func (notOnSwitchError) Error() string          { return "the switch does not know this agent yet" }
func (notOnSwitchError) AgentNotOnSwitch() bool { return true }

type deferringSwitch struct{ *fakeSwitch }

func (d deferringSwitch) AddCallcenterTier(string, string, int, int) error {
	return notOnSwitchError{}
}

// mod_callcenter only knows agents who are signed in, so a tier for anyone
// staffed while signed out cannot be held yet. That is the ordinary state, not
// drift: their sign-in applies it. Counting it as a failure would have every
// reconnect report a problem nothing could have fixed, which is how a warning
// becomes background noise and then becomes unread.
func TestATierForAnAgentTheSwitchHasNotMetIsDeferredNotFailed(t *testing.T) {
	t.Parallel()
	queueID, agentID := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	store := &fakeStore{
		queues:   []Queue{{ID: queueID, Name: "support-en", IsEnabled: true}},
		staffing: map[uuid.UUID][]QueueAgent{queueID: {{AgentID: agentID, Level: 1, Position: 1}}},
	}
	base := &fakeSwitch{isUp: true, onSwitch: map[string][]string{}}
	svc := NewService(store, deferringSwitch{base}, fakeNames{})

	got := svc.converge(context.Background(), slog.Default(), "agent-wei",
		map[string]QueueAgent{"support-en": {Level: 1, Position: 1}}, map[string]TierNumbers{})

	if got.deferred != 1 {
		t.Errorf("deferred = %d, want 1", got.deferred)
	}
	if got.failed != 0 {
		t.Errorf("failed = %d, want 0 — a tier the switch cannot hold yet is not "+
			"drift, and counting it as such reports a problem on every reconnect "+
			"that nothing could have fixed", got.failed)
	}
	if got.added != 0 || got.removed != 0 {
		t.Errorf("changed something: %+v", got)
	}

	// And through the public path, nothing reaches the switch.
	svc.ReconcileAgentTiers(context.Background(), agentID)
	if len(base.added) != 0 || len(base.removed) != 0 {
		t.Errorf("added %+v removed %+v; neither should have happened", base.added, base.removed)
	}
	_ = queueID
}

// honestSwitch actually does what it is told, so its tier list changes. The
// bare fakeSwitch does not, which is not laziness — it is mod_callcenter,
// which answers +OK to `tier del` for a tier that was never there.
type honestSwitch struct{ *fakeSwitch }

func (h honestSwitch) AddCallcenterTier(queue, agent string, level, position int) error {
	if err := h.fakeSwitch.AddCallcenterTier(queue, agent, level, position); err != nil {
		return err
	}
	h.onSwitch[agent] = append(h.onSwitch[agent], queue)
	return nil
}

func (h honestSwitch) DeleteCallcenterTier(queue, agent string) error {
	if err := h.fakeSwitch.DeleteCallcenterTier(queue, agent); err != nil {
		return err
	}
	kept := h.onSwitch[agent][:0]
	for _, q := range h.onSwitch[agent] {
		if q != queue {
			kept = append(kept, q)
		}
	}
	h.onSwitch[agent] = kept
	return nil
}

// C1: the switch says +OK for a tier that was never there, so a nil error is
// not a removal. Asserting that both sides agree afterwards cannot see this;
// only counting the switch's own before and after catches it.
func TestConvergeCountsWhatTheSwitchDidNotWhatItAccepted(t *testing.T) {
	t.Parallel()
	t.Run("a removal the switch only said +OK to is not counted", func(t *testing.T) {
		t.Parallel()
		sw := &fakeSwitch{isUp: true, onSwitch: map[string][]string{
			// The switch's staffing does not change when told to delete, which
			// is what a tier that was never really there looks like.
			"agent-wei": {"support-en"},
		}}
		svc := NewService(&fakeStore{}, sw, fakeNames{})

		got := svc.converge(context.Background(), slog.Default(), "agent-wei",
			map[string]QueueAgent{}, map[string]TierNumbers{"support-en": {1, 1}})

		if len(sw.removed) != 1 {
			t.Fatalf("the delete was not attempted at all: %+v", sw.removed)
		}
		if got.removed != 0 {
			t.Errorf("removed = %d, want 0 — the switch answered +OK and removed nothing, "+
				"and reporting work that did not happen is the whole defect", got.removed)
		}
		if !got.isVerified {
			t.Error("isVerified = false, but the switch answered the second read")
		}
	})

	t.Run("a removal that happened is counted", func(t *testing.T) {
		t.Parallel()
		base := &fakeSwitch{isUp: true, onSwitch: map[string][]string{"agent-wei": {"support-en"}}}
		svc := NewService(&fakeStore{}, honestSwitch{base}, fakeNames{})

		got := svc.converge(context.Background(), slog.Default(), "agent-wei",
			map[string]QueueAgent{}, map[string]TierNumbers{"support-en": {1, 1}})

		if got.removed != 1 {
			t.Errorf("removed = %d, want 1 — the tier is gone from the switch's own list; "+
				"refusing to count a real removal would be the opposite lie", got.removed)
		}
	})

	t.Run("an addition that happened is counted", func(t *testing.T) {
		t.Parallel()
		base := &fakeSwitch{isUp: true, onSwitch: map[string][]string{}}
		svc := NewService(&fakeStore{}, honestSwitch{base}, fakeNames{})

		got := svc.converge(context.Background(), slog.Default(), "agent-wei",
			map[string]QueueAgent{"support-en": {Level: 1, Position: 1}}, map[string]TierNumbers{})

		if got.added != 1 {
			t.Errorf("added = %d, want 1", got.added)
		}
	})

	t.Run("a second read that fails is reported as unverified", func(t *testing.T) {
		t.Parallel()
		sw := &blindSwitch{fakeSwitch: &fakeSwitch{isUp: true,
			onSwitch: map[string][]string{"agent-wei": {"support-en"}}}}
		svc := NewService(&fakeStore{}, sw, fakeNames{})

		got := svc.converge(context.Background(), slog.Default(), "agent-wei",
			map[string]QueueAgent{}, map[string]TierNumbers{"support-en": {1, 1}})

		if got.isVerified {
			t.Error("isVerified = true although the switch could not be re-read")
		}
		// The attempted count is still the best answer available; what must not
		// happen is it passing for an observation.
		if got.removed != 1 {
			t.Errorf("removed = %d, want the attempted 1 — unverified, not discarded", got.removed)
		}
	})
}

// blindSwitch takes commands but cannot be asked what it holds, which is the
// one case the counts are a claim rather than an observation.
type blindSwitch struct{ *fakeSwitch }

func (blindSwitch) CallcenterTierNumbers() (map[string]map[string]TierNumbers, error) {
	return nil, errors.New("no reply")
}
