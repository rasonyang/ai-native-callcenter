// SPDX-License-Identifier: Apache-2.0

package agents

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func (f *fakeSwitch) commandList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.commands...)
}

func (f *fakeSwitch) clearCommands() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commands = nil
}

func (f *fakeSwitch) addTier(queue, agent string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.tiers == nil {
		f.tiers = map[string][]string{}
	}
	f.tiers[agent] = append(f.tiers[agent], queue)
	f.commands = append(f.commands, "tier add "+queue+" "+agent)
}

func TestDeletingASignedOutAgentRemovesItsTiersThenTheAgent(t *testing.T) {
	t.Parallel()
	svc, store, sw, pub, agentID := newTestService(t)
	ctx := context.Background()
	sw.tiers = map[string][]string{"agent-1001": {"support-en", "support-zh"}}

	if err := svc.DeleteAgent(ctx, agentID); err != nil {
		t.Fatalf("DeleteAgent() error = %v", err)
	}

	store.mu.Lock()
	_, inStore := store.profiles[agentID]
	store.mu.Unlock()
	if inStore {
		t.Error("the agent row survived the delete")
	}
	if len(pub.types()) != 0 {
		t.Errorf("published %v on delete", pub.types())
	}
	if !sw.seen("agent del agent-1001") {
		t.Fatalf("the switch was never told to delete the agent: %v", sw.commandList())
	}
	agentIdx := sw.lastIndex("agent del agent-1001")
	for _, queue := range []string{"support-en", "support-zh"} {
		command := "tier del " + queue + " agent-1001"
		if !sw.seen(command) {
			t.Errorf("tier %s was not removed: %v", queue, sw.commandList())
			continue
		}
		if idx := sw.lastIndex(command); idx > agentIdx {
			t.Errorf("%q came after agent del: %v", command, sw.commandList())
		}
	}
	tiers, _ := sw.CallcenterTiers()
	if len(tiers["agent-1001"]) != 0 {
		t.Errorf("tiers left on the switch: %v", tiers["agent-1001"])
	}
}

func TestDeletingAnAgentRemovesOnlyThatName(t *testing.T) {
	t.Parallel()
	svc, store, sw, _, base := newTestService(t)
	ctx := context.Background()
	profiles := map[string]Profile{
		"agent-wei":           {AgentID: uuid.Must(uuid.NewV7()), CallcenterName: "agent-wei"},
		"agent-wei2":          {AgentID: uuid.Must(uuid.NewV7()), CallcenterName: "agent-wei2"},
		"agent-wei@aicc.test": {AgentID: uuid.Must(uuid.NewV7()), CallcenterName: "agent-wei@aicc.test"},
	}
	ids := map[string]uuid.UUID{}
	sw.tiers = map[string][]string{}
	for name, profile := range profiles {
		id := profile.AgentID
		ids[name] = id
		if name == "agent-wei" {
			// The original profile stays at its own id; replace its name.
			_ = base
		}
		store.profiles[id] = profile
		sw.tiers[name] = []string{"queue-" + name}
	}
	delete(store.profiles, base)

	if err := svc.DeleteAgent(ctx, ids["agent-wei@aicc.test"]); err != nil {
		t.Fatalf("DeleteAgent() error = %v", err)
	}
	commands := sw.commandList()
	if len(commands) != 2 ||
		commands[0] != "tier del queue-agent-wei@aicc.test agent-wei@aicc.test" ||
		commands[1] != "agent del agent-wei@aicc.test" {
		t.Fatalf("commands = %q, want only the named agent's tier and agent", commands)
	}
	for _, survivor := range []string{"agent-wei", "agent-wei2"} {
		if _, ok := store.profiles[ids[survivor]]; !ok {
			t.Errorf("deleting agent-wei@aicc.test removed %s", survivor)
		}
		if got := sw.tiers[survivor]; len(got) != 1 {
			t.Errorf("%s tiers changed to %v", survivor, got)
		}
	}
}

func TestDeletingASignedInAgentIsRefusedAndChangesNothing(t *testing.T) {
	t.Parallel()
	svc, store, sw, pub, agentID := newTestService(t)
	ctx := context.Background()
	svc.ObserveDevice(ctx, "1001", SignalRegistered)
	if _, err := svc.Login(ctx, agentID); err != nil {
		t.Fatal(err)
	}
	sw.tiers = map[string][]string{"agent-1001": {"support-en"}}
	sw.clearCommands()
	before := svc.Presence(agentID)
	told := len(pub.types())

	err := svc.DeleteAgent(ctx, agentID)
	if !errors.Is(err, ErrAgentSignedIn) {
		t.Fatalf("DeleteAgent() error = %v, want ErrAgentSignedIn", err)
	}
	if !strings.Contains(err.Error(), "sign the agent out") || !strings.Contains(err.Error(), "delete") {
		t.Errorf("refusal %q does not say to sign the agent out before deleting", err)
	}
	store.mu.Lock()
	_, inStore := store.profiles[agentID]
	store.mu.Unlock()
	if !inStore {
		t.Error("a refused delete removed the row")
	}
	if got := svc.Presence(agentID); got.State != before.State || got.ExtensionNumber != before.ExtensionNumber {
		t.Errorf("presence changed on a refused delete: %+v, want %+v", got, before)
	}
	if saved, _ := store.LoadPresence(ctx, agentID); saved.State != before.State {
		t.Errorf("persisted presence changed to %s", saved.State)
	}
	if commands := sw.commandList(); len(commands) != 0 {
		t.Errorf("a refused delete sent switch commands: %v", commands)
	}
	if n := len(pub.types()) - told; n != 0 {
		t.Errorf("a refused delete published %d events", n)
	}

	// Force-logout is the same presence transition as signing out; then the
	// delete goes through and leaves nothing behind.
	if _, err := svc.Logout(ctx, agentID); err != nil {
		t.Fatal(err)
	}
	if err := svc.DeleteAgent(ctx, agentID); err != nil {
		t.Fatalf("DeleteAgent() after sign-out error = %v", err)
	}
	store.mu.Lock()
	_, inStore = store.profiles[agentID]
	store.mu.Unlock()
	if inStore {
		t.Error("the row survived the delete after sign-out")
	}
	if !sw.seen("tier del support-en agent-1001") || !sw.seen("agent del agent-1001") {
		t.Errorf("switch commands after sign-out and delete = %v", sw.commandList())
	}
}

func TestDeleteStillSucceedsWhenTheSwitchIsDownOrRefuses(t *testing.T) {
	t.Parallel()
	t.Run("switch down, then reconnect removes it", func(t *testing.T) {
		t.Parallel()
		svc, store, sw, _, agentID := newTestService(t)
		ctx := context.Background()
		sw.up = false
		if err := svc.DeleteAgent(ctx, agentID); err != nil {
			t.Fatalf("DeleteAgent() with the switch down error = %v", err)
		}
		store.mu.Lock()
		_, inStore := store.profiles[agentID]
		store.mu.Unlock()
		if inStore {
			t.Error("the row survived a delete with the switch down")
		}
		if commands := sw.commandList(); len(commands) != 0 {
			t.Errorf("commands sent while the switch was down: %v", commands)
		}

		// The switch still holds the agent when the link returns.
		sw.up = true
		sw.agents = []string{"agent-1001"}
		sw.tiers = map[string][]string{"agent-1001": {"support-en"}}
		svc.SyncSwitch(ctx)
		if !sw.seen("tier del support-en agent-1001") || !sw.seen("agent del agent-1001") {
			t.Errorf("next reconnect did not remove the agent: %v", sw.commandList())
		}
		if len(sw.agents) != 0 {
			t.Errorf("switch still holds agents %v", sw.agents)
		}
	})

	t.Run("agent del fails, then reconnect removes it", func(t *testing.T) {
		t.Parallel()
		svc, store, sw, _, agentID := newTestService(t)
		ctx := context.Background()
		sw.agents = []string{"agent-1001"}
		sw.tiers = map[string][]string{"agent-1001": {"support-en"}}
		sw.deleteAgentErr = errors.New("switch refused")
		if err := svc.DeleteAgent(ctx, agentID); err != nil {
			t.Fatalf("DeleteAgent() with a refusing switch error = %v", err)
		}
		store.mu.Lock()
		_, inStore := store.profiles[agentID]
		store.mu.Unlock()
		if inStore {
			t.Error("the row survived a delete whose switch command failed")
		}
		if !sw.seen("agent del agent-1001") {
			t.Errorf("the switch was not asked to delete the agent: %v", sw.commandList())
		}
		sw.deleteAgentErr = nil
		sw.clearCommands()
		svc.SyncSwitch(ctx)
		if !sw.seen("agent del agent-1001") {
			t.Errorf("next reconnect did not retry agent del: %v", sw.commandList())
		}
		if len(sw.agents) != 0 {
			t.Errorf("switch still holds agents %v", sw.agents)
		}
	})
}

// fixedStaffing stands in for catalog reconciliation on a rename: when the
// agent is mirrored under its new name it records the tier under that name.
type fixedStaffing struct {
	sw    *fakeSwitch
	agent string
}

func (f fixedStaffing) ReconcileAgentTiers(context.Context, uuid.UUID) {
	f.sw.addTier("support-en", f.agent)
}

func TestRenamingASignedOutAgentMirrorsTheNewNameThenRemovesTheOldOne(t *testing.T) {
	t.Parallel()
	svc, store, sw, _, agentID := newTestService(t)
	ctx := context.Background()
	sw.agents = []string{"agent-1001"}
	sw.tiers = map[string][]string{"agent-1001": {"support-en"}}

	if _, err := svc.Login(ctx, agentID); err != nil {
		t.Fatal(err)
	}
	sw.clearCommands()
	rename := AgentConfig{AgentID: agentID, CallcenterName: "agent-renamed"}
	if _, err := svc.UpdateAgent(ctx, rename); !errors.Is(err, ErrAgentSignedIn) {
		t.Fatalf("UpdateAgent() rename while signed in error = %v, want ErrAgentSignedIn", err)
	}
	if commands := sw.commandList(); len(commands) != 0 {
		t.Errorf("a refused rename sent commands: %v", commands)
	}
	if got := store.profiles[agentID].CallcenterName; got != "agent-1001" {
		t.Errorf("refused rename changed the stored name to %q", got)
	}

	if _, err := svc.Logout(ctx, agentID); err != nil {
		t.Fatal(err)
	}
	sw.clearCommands()
	svc.AttachStaffing(fixedStaffing{sw: sw, agent: "agent-renamed"})
	if _, err := svc.UpdateAgent(ctx, rename); err != nil {
		t.Fatalf("UpdateAgent() rename while signed out error = %v", err)
	}
	if got := store.profiles[agentID].CallcenterName; got != "agent-renamed" {
		t.Errorf("stored name = %q, want agent-renamed", got)
	}
	commands := sw.commandList()
	if !sw.seen("agent add agent-renamed") || !sw.seen("tier add support-en agent-renamed") {
		t.Errorf("the new name was not mirrored with its tiers: %v", commands)
	}
	if !sw.seen("tier del support-en agent-1001") || !sw.seen("agent del agent-1001") {
		t.Errorf("the old name was not removed: %v", commands)
	}
	addNew := sw.lastIndex("agent add agent-renamed")
	tierNew := sw.lastIndex("tier add support-en agent-renamed")
	tierOld := sw.lastIndex("tier del support-en agent-1001")
	agentOld := sw.lastIndex("agent del agent-1001")
	if addNew < 0 || tierNew < addNew || tierNew > tierOld || tierOld > agentOld {
		t.Errorf("order = addNew %d tierNew %d tierOld %d agentOld %d in %v",
			addNew, tierNew, tierOld, agentOld, commands)
	}
}

func TestSyncSwitchRemovesAgentsOnlyTheSwitchHolds(t *testing.T) {
	t.Parallel()
	svc, store, sw, _, signedOutID := newTestService(t)
	ctx := context.Background()
	signedInID := uuid.Must(uuid.NewV7())
	store.profiles[signedInID] = Profile{
		AgentID: signedInID, CallcenterName: "agent-1002", DisplayName: "Li",
		ExtensionNumber: "1002",
	}
	if _, err := svc.Login(ctx, signedInID); err != nil {
		t.Fatal(err)
	}
	sw.agents = []string{"agent-1001", "agent-1002", "agent-ghost", "agent-ghost2"}
	sw.tiers = map[string][]string{
		"agent-1001":   {"support-en"},
		"agent-ghost":  {"support-en", "support-zh"},
		"agent-ghost2": {"sales"},
	}
	sw.clearCommands()

	svc.SyncSwitch(ctx)

	for _, ghost := range []string{"agent-ghost", "agent-ghost2"} {
		if !sw.seen("agent del " + ghost) {
			t.Errorf("stale switch agent %s was not removed: %v", ghost, sw.commandList())
		}
	}
	for _, known := range []string{"agent-1001", "agent-1002"} {
		for _, command := range sw.commandList() {
			if command == "agent del "+known {
				t.Errorf("SyncSwitch removed %s, which the database still holds: %v", known, sw.commandList())
			}
		}
	}
	if _, ok := store.profiles[signedOutID]; !ok {
		t.Error("the signed-out database agent was removed")
	}
	if len(sw.agents) != 2 {
		t.Errorf("switch agents = %v, want only the two database agents", sw.agents)
	}
}

func TestSyncSwitchRemovesNothingWhenTheAgentListReadFails(t *testing.T) {
	t.Parallel()
	svc, _, sw, _, agentID := newTestService(t)
	ctx := context.Background()
	if _, err := svc.Login(ctx, agentID); err != nil {
		t.Fatal(err)
	}
	sw.tiers = map[string][]string{"agent-ghost": {"support-en"}}
	sw.agentsErr = errors.New("switch did not answer")
	sw.clearCommands()

	svc.SyncSwitch(ctx)

	for _, command := range sw.commandList() {
		if strings.Contains(command, "agent del") || strings.Contains(command, "tier del") {
			t.Errorf("a failed agent list read removed something: %q", command)
		}
	}
}

func TestSyncSwitchDistinguishesAgentNamesByCase(t *testing.T) {
	t.Parallel()
	svc, store, sw, _, base := newTestService(t)
	ctx := context.Background()
	profile := store.profiles[base]
	profile.CallcenterName = "Agent-Case"
	store.profiles[base] = profile
	sw.agents = []string{"Agent-Case", "agent-case"}
	sw.clearCommands()

	svc.SyncSwitch(ctx)

	commands := sw.commandList()
	if !sw.seen("agent del agent-case") {
		t.Errorf("the differently-cased switch agent was not removed: %v", commands)
	}
	for _, command := range commands {
		if command == "agent del Agent-Case" {
			t.Errorf("the database's own name was removed: %v", commands)
		}
	}
}
