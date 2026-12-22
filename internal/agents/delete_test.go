// SPDX-License-Identifier: Apache-2.0

package agents

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// hookedStore lets a test pause inside a store write or before or after a
// roster read, which is how the sign-in and reconnect races are made
// deterministic.
type hookedStore struct {
	*fakeStore
	beforeDelete func(uuid.UUID)
	beforeUpdate func(uuid.UUID)
	onRoster     func()
	profileHook  func(call int, p Profile) (Profile, error)
	profileMu    sync.Mutex
	profileCalls int
	saveHook     func(call int) error
	afterSave    func(call int) // once the change is committed
	saveMu       sync.Mutex
	saveCalls    int
}

func (h *hookedStore) ChangePresence(ctx context.Context, id uuid.UUID, signInAt string, apply func(*Presence) error) (Presence, error) {
	var call int
	p, err := h.changePresence(ctx, id, signInAt, apply, func(ctx context.Context, id uuid.UUID, p Presence) error {
		if h.saveHook != nil || h.afterSave != nil { // counted from when a hook is set
			h.saveMu.Lock()
			h.saveCalls++
			call = h.saveCalls
			h.saveMu.Unlock()
		}
		if h.saveHook != nil {
			if err := h.saveHook(call); err != nil {
				return err
			}
		}
		return h.SavePresence(ctx, id, p)
	})
	if err == nil && h.afterSave != nil {
		h.afterSave(call)
	}
	return p, err
}

func (h *hookedStore) AgentProfile(ctx context.Context, id uuid.UUID) (Profile, error) {
	p, err := h.fakeStore.AgentProfile(ctx, id)
	if err != nil || h.profileHook == nil {
		return p, err
	}
	h.profileMu.Lock()
	h.profileCalls++
	call := h.profileCalls
	h.profileMu.Unlock()
	return h.profileHook(call, p)
}

func (h *hookedStore) DeleteAgent(ctx context.Context, id uuid.UUID) error {
	if h.beforeDelete != nil {
		h.beforeDelete(id)
	}
	return h.fakeStore.DeleteAgent(ctx, id)
}

func (h *hookedStore) UpdateAgent(ctx context.Context, cfg AgentConfig) (AgentConfig, error) {
	if h.beforeUpdate != nil {
		h.beforeUpdate(cfg.AgentID)
	}
	return h.fakeStore.UpdateAgent(ctx, cfg)
}

func (h *hookedStore) Roster(ctx context.Context) ([]RosterEntry, error) {
	if h.onRoster != nil {
		h.onRoster()
	}
	return h.fakeStore.Roster(ctx)
}

func newHookedService(t *testing.T) (*Service, *hookedStore, *fakeStore, *fakeSwitch, uuid.UUID) {
	t.Helper()
	store := newFakeStore()
	sw := &fakeSwitch{up: true}
	agentID := uuid.Must(uuid.NewV7())
	store.profiles[agentID] = Profile{
		AgentID: agentID, UserID: uuid.Must(uuid.NewV7()), CallcenterName: "agent-1001",
		DisplayName: "Wei", ExtensionNumber: "1001",
	}
	hooked := &hookedStore{fakeStore: store}
	return NewService(hooked, sw, &fakePublisher{}), hooked, store, sw, agentID
}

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
	before := presenceOf(t, svc, agentID)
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
	if got := presenceOf(t, svc, agentID); got.State != before.State || got.ExtensionNumber != before.ExtensionNumber {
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

// A name that reaches the switch after the reconnect list was read must not be
// mistaken for a leftover: the switch is read before the database.
func TestSyncSwitchReadsTheSwitchBeforeTheDatabase(t *testing.T) {
	t.Parallel()
	svc, hooked, _, sw, _ := newHookedService(t)
	ctx := context.Background()
	sw.agents = []string{"agent-1001"}
	hooked.onRoster = func() {
		sw.mu.Lock()
		sw.agents = append(sw.agents, "agent-created-during-sweep")
		sw.mu.Unlock()
	}

	svc.SyncSwitch(ctx)

	if sw.seen("agent del agent-created-during-sweep") {
		t.Errorf("the agent created after the switch list was read was deleted: %v", sw.commandList())
	}
	sw.mu.Lock()
	found := false
	for _, name := range sw.agents {
		if name == "agent-created-during-sweep" {
			found = true
		}
	}
	sw.mu.Unlock()
	if !found {
		t.Errorf("switch agents = %v, want the concurrently created agent kept", sw.agents)
	}
}

func TestALoginCannotLandWhileADeleteIsInFlight(t *testing.T) {
	t.Parallel()
	svc, hooked, store, sw, agentID := newHookedService(t)
	ctx := context.Background()
	sw.tiers = map[string][]string{"agent-1001": {"support-en"}}
	entered, release := make(chan struct{}), make(chan struct{})
	hooked.beforeDelete = func(uuid.UUID) {
		close(entered)
		<-release
	}

	deleteDone := make(chan error, 1)
	go func() { deleteDone <- svc.DeleteAgent(ctx, agentID) }()
	<-entered

	loginDone := make(chan error, 1)
	go func() {
		_, err := svc.Login(ctx, agentID)
		loginDone <- err
	}()
	select {
	case err := <-loginDone:
		if !errors.Is(err, ErrAgentChanging) {
			t.Errorf("Login() during delete error = %v, want ErrAgentChanging", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Login was not refused while DeleteAgent was in flight")
	}
	close(release)
	if err := <-deleteDone; err != nil {
		t.Fatalf("DeleteAgent() error = %v", err)
	}

	store.mu.Lock()
	_, inStore := store.profiles[agentID]
	store.mu.Unlock()
	if inStore {
		t.Error("the row survived the delete")
	}
	if !presenceOf(t, svc, agentID).IsLoggedOut() {
		t.Errorf("presence = %+v, want LOGGED_OUT — a login landed during the delete", presenceOf(t, svc, agentID))
	}
	if !sw.seen("agent del agent-1001") {
		t.Errorf("switch commands = %v, want agent del", sw.commandList())
	}
}

func TestALoginCannotLandWhileARenameIsInFlight(t *testing.T) {
	t.Parallel()
	svc, hooked, store, sw, agentID := newHookedService(t)
	ctx := context.Background()
	sw.agents = []string{"agent-1001"}
	sw.tiers = map[string][]string{"agent-1001": {"support-en"}}
	entered, release := make(chan struct{}), make(chan struct{})
	hooked.beforeUpdate = func(uuid.UUID) {
		close(entered)
		<-release
	}

	updateDone := make(chan error, 1)
	go func() {
		_, err := svc.UpdateAgent(ctx, AgentConfig{AgentID: agentID, CallcenterName: "agent-renamed"})
		updateDone <- err
	}()
	<-entered

	loginDone := make(chan error, 1)
	go func() {
		_, err := svc.Login(ctx, agentID)
		loginDone <- err
	}()
	select {
	case err := <-loginDone:
		if !errors.Is(err, ErrAgentChanging) {
			t.Errorf("Login() during rename error = %v, want ErrAgentChanging", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Login was not refused while UpdateAgent was in flight")
	}
	close(release)
	if err := <-updateDone; err != nil {
		t.Fatalf("UpdateAgent() error = %v", err)
	}

	store.mu.Lock()
	name := store.profiles[agentID].CallcenterName
	store.mu.Unlock()
	if name != "agent-renamed" {
		t.Errorf("stored name = %q, want agent-renamed", name)
	}
	if !presenceOf(t, svc, agentID).IsLoggedOut() {
		t.Errorf("presence = %+v, want LOGGED_OUT — a login landed during the rename", presenceOf(t, svc, agentID))
	}
	if !sw.seen("agent del agent-1001") {
		t.Errorf("old name was not removed: %v", sw.commandList())
	}
}

// Login reads the profile before taking s.mu. A rename that finishes in that
// gap must not let the agent sign in under the replaced name.
func TestLoginRacingWithARenameIsRefused(t *testing.T) {
	t.Parallel()
	svc, hooked, store, sw, agentID := newHookedService(t)
	ctx := context.Background()
	sw.agents = []string{"agent-1001"}
	profileRead, renameDone := make(chan struct{}), make(chan struct{})
	hooked.profileHook = func(call int, p Profile) (Profile, error) {
		if call == 1 {
			close(profileRead)
			<-renameDone
		}
		return p, nil
	}

	loginDone := make(chan error, 1)
	go func() {
		_, err := svc.Login(ctx, agentID)
		loginDone <- err
	}()
	<-profileRead
	if _, err := svc.UpdateAgent(ctx, AgentConfig{AgentID: agentID, CallcenterName: "agent-renamed"}); err != nil {
		t.Fatalf("UpdateAgent() rename error = %v", err)
	}
	close(renameDone)
	select {
	case err := <-loginDone:
		if !errors.Is(err, ErrAgentChanging) {
			t.Errorf("Login() racing with rename error = %v, want ErrAgentChanging", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Login did not finish after the rename")
	}

	if !presenceOf(t, svc, agentID).IsLoggedOut() {
		t.Errorf("presence = %+v, want LOGGED_OUT — the racing sign-in survived", presenceOf(t, svc, agentID))
	}
	store.mu.Lock()
	name := store.profiles[agentID].CallcenterName
	store.mu.Unlock()
	if name != "agent-renamed" {
		t.Errorf("stored name = %q, want agent-renamed", name)
	}
	if sw.seen("agent add agent-1001") {
		t.Errorf("the old name was mirrored onto the switch: %v", sw.commandList())
	}
	if !sw.seen("agent add agent-renamed") {
		t.Errorf("the new name was not mirrored: %v", sw.commandList())
	}
}

// A delete that commits after Login's first profile read but before Login
// takes the lock is caught by the foreign key when presence is persisted, and
// the sign-in answers ErrStorage without mirroring the deleted agent.
func TestLoginRacingWithACommittedDeleteAnswersStorageFailure(t *testing.T) {
	t.Parallel()
	svc, hooked, store, sw, agentID := newHookedService(t)
	ctx := context.Background()
	sw.agents = []string{"agent-1001"}
	profileRead, deleteDone := make(chan struct{}), make(chan struct{})
	hooked.profileHook = func(call int, p Profile) (Profile, error) {
		if call == 1 {
			close(profileRead)
			<-deleteDone
		}
		return p, nil
	}

	loginDone := make(chan error, 1)
	go func() {
		_, err := svc.Login(ctx, agentID)
		loginDone <- err
	}()
	<-profileRead
	if err := svc.DeleteAgent(ctx, agentID); err != nil {
		t.Fatalf("DeleteAgent() error = %v", err)
	}
	close(deleteDone)

	select {
	case err := <-loginDone:
		if !errors.Is(err, ErrStorage) {
			t.Errorf("Login() racing with a committed delete error = %v, want ErrStorage", err)
		}
		if errors.Is(err, ErrAgentChanging) {
			t.Errorf("Login() racing with a committed delete error = %v, must not be ErrAgentChanging", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Login did not finish after the delete committed")
	}
	if !presenceOf(t, svc, agentID).IsLoggedOut() {
		t.Errorf("presence = %+v, want LOGGED_OUT after the failed sign-in", presenceOf(t, svc, agentID))
	}
	store.mu.Lock()
	_, inStore := store.profiles[agentID]
	_, saved := store.presence[agentID]
	store.mu.Unlock()
	if inStore || saved {
		t.Errorf("profile in store=%v, presence in store=%v; want the deleted agent left absent", inStore, saved)
	}
	if sw.seen("agent add agent-1001") {
		t.Errorf("the failed sign-in mirrored the deleted agent: %v", sw.commandList())
	}
	if !sw.seen("agent del agent-1001") {
		t.Errorf("the delete did not remove the switch entry: %v", sw.commandList())
	}
}

// DeleteAgent marks the transition before reading the profile, so a rename
// cannot slip in between the read and the delete.
func TestDeleteHoldsTheTransitionWhileReadingTheProfile(t *testing.T) {
	t.Parallel()
	svc, hooked, store, sw, agentID := newHookedService(t)
	ctx := context.Background()
	sw.agents = []string{"agent-1001"}
	profileRead, release := make(chan struct{}), make(chan struct{})
	hooked.profileHook = func(call int, p Profile) (Profile, error) {
		if call == 1 {
			close(profileRead)
			<-release
		}
		return p, nil
	}

	deleteDone := make(chan error, 1)
	go func() { deleteDone <- svc.DeleteAgent(ctx, agentID) }()
	<-profileRead
	renameErr := make(chan error, 1)
	go func() {
		_, err := svc.UpdateAgent(ctx, AgentConfig{AgentID: agentID, CallcenterName: "agent-renamed"})
		renameErr <- err
	}()
	close(release)
	if err := <-deleteDone; err != nil {
		t.Fatalf("DeleteAgent() error = %v", err)
	}
	select {
	case err := <-renameErr:
		if err == nil {
			t.Error("the rename racing with DeleteAgent succeeded")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("UpdateAgent did not finish after DeleteAgent released the config lock")
	}
	store.mu.Lock()
	_, inStore := store.profiles[agentID]
	store.mu.Unlock()
	if inStore {
		t.Error("the row survived the delete")
	}
	if sw.seen("agent add agent-renamed") {
		t.Errorf("the blocked rename still mirrored its name: %v", sw.commandList())
	}
	if !sw.seen("agent del agent-1001") {
		t.Errorf("the delete did not remove the old name: %v", sw.commandList())
	}
}

// Configuration writes and the reconnect sweep share one mutex, so a rename
// waits for the update in flight before reading the profile it changes.
func TestUpdateHoldsTheTransitionWhileReadingTheProfile(t *testing.T) {
	t.Parallel()
	svc, hooked, store, sw, agentID := newHookedService(t)
	ctx := context.Background()
	sw.agents = []string{"agent-1001"}
	profileRead, release := make(chan struct{}), make(chan struct{})
	hooked.profileHook = func(call int, p Profile) (Profile, error) {
		if call == 1 {
			close(profileRead)
			<-release
		}
		return p, nil
	}

	updateDone := make(chan error, 1)
	go func() {
		_, err := svc.UpdateAgent(ctx, AgentConfig{AgentID: agentID, CallcenterName: "agent-renamed"})
		updateDone <- err
	}()
	<-profileRead
	secondDone := make(chan error, 1)
	go func() {
		_, err := svc.UpdateAgent(ctx, AgentConfig{AgentID: agentID, CallcenterName: "agent-other"})
		secondDone <- err
	}()
	close(release)
	if err := <-updateDone; err != nil {
		t.Fatalf("first UpdateAgent() error = %v", err)
	}
	if err := <-secondDone; err != nil {
		t.Fatalf("second UpdateAgent() error = %v", err)
	}
	store.mu.Lock()
	name := store.profiles[agentID].CallcenterName
	store.mu.Unlock()
	if name != "agent-other" {
		t.Errorf("stored name = %q, want agent-other", name)
	}
	sw.mu.Lock()
	agents := append([]string(nil), sw.agents...)
	sw.mu.Unlock()
	if len(agents) != 1 || agents[0] != "agent-other" {
		t.Errorf("switch agents = %v, want only the sequentially renamed agent-other", agents)
	}
}

func TestLoginDoesNotHoldThePresenceLockAcrossItsProfileReRead(t *testing.T) {
	t.Parallel()
	svc, hooked, _, _, agentID := newHookedService(t)
	ctx := context.Background()
	reRead, release := make(chan struct{}), make(chan struct{})
	hooked.profileHook = func(call int, p Profile) (Profile, error) {
		if call == 2 {
			close(reRead)
			<-release
		}
		return p, nil
	}

	loginDone := make(chan error, 1)
	go func() {
		_, err := svc.Login(ctx, agentID)
		loginDone <- err
	}()
	<-reRead
	presenceRead := make(chan struct{})
	go func() {
		_ = presenceOf(t, svc, agentID)
		close(presenceRead)
	}()
	select {
	case <-presenceRead:
	case <-time.After(2 * time.Second):
		t.Error("Presence blocked behind Login's profile re-read")
	}
	close(release)
	if err := <-loginDone; err != nil {
		t.Fatalf("Login() error = %v", err)
	}
}

// A state rollback must not restore a transition marker that was active when
// the change captured its before-snapshot.
func TestAStateRollbackDoesNotRestoreAnUpdateTransitionMarker(t *testing.T) {
	t.Parallel()
	svc, hooked, store, _, agentID := newHookedService(t)
	ctx := context.Background()
	ext := uuid.Must(uuid.NewV7())
	store.mu.Lock()
	prof := store.profiles[agentID]
	prof.ExtensionID = &ext
	store.profiles[agentID] = prof
	store.mu.Unlock()
	svc.ObserveDevice(ctx, "1001", SignalRegistered)
	if _, err := svc.Login(ctx, agentID); err != nil {
		t.Fatalf("Login() setup error = %v", err)
	}

	updateEntered, releaseUpdate := make(chan struct{}), make(chan struct{})
	hooked.beforeUpdate = func(uuid.UUID) {
		close(updateEntered)
		<-releaseUpdate
	}
	updateDone := make(chan error, 1)
	go func() {
		_, err := svc.UpdateAgent(ctx, AgentConfig{
			AgentID: agentID, CallcenterName: "agent-1001", IsAutoAnswer: true,
			DefaultExtensionID: &ext,
		})
		updateDone <- err
	}()
	<-updateEntered

	saveEntered, releaseSave := make(chan struct{}), make(chan struct{})
	hooked.saveHook = func(call int) error {
		if call == 1 {
			close(saveEntered)
			<-releaseSave
			return errors.New("database is down")
		}
		return nil
	}
	readyDone := make(chan error, 1)
	go func() {
		_, err := svc.Ready(ctx, agentID)
		readyDone <- err
	}()
	<-saveEntered
	close(releaseUpdate)
	if err := <-updateDone; err != nil {
		t.Fatalf("UpdateAgent() error = %v", err)
	}
	close(releaseSave)
	select {
	case err := <-readyDone:
		if !errors.Is(err, ErrStorage) {
			t.Errorf("Ready() error = %v, want ErrStorage", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Ready did not finish after the save hook released")
	}

	if _, err := svc.Logout(ctx, agentID); err != nil {
		t.Fatalf("Logout() after ready rollback error = %v", err)
	}
	if _, err := svc.Login(ctx, agentID); err != nil {
		t.Fatalf("Login() after ready rollback error = %v, want no stuck transition marker", err)
	}
}

// A failed Login releases its own transition marker, while a config write
// started during the sign-in is refused rather than overlapping it.
func TestALoginRollbackReleasesItsTransitionMarker(t *testing.T) {
	t.Parallel()
	svc, hooked, store, _, agentID := newHookedService(t)
	ctx := context.Background()
	ext := uuid.Must(uuid.NewV7())
	store.mu.Lock()
	prof := store.profiles[agentID]
	prof.ExtensionID = &ext
	store.profiles[agentID] = prof
	store.mu.Unlock()

	loginSave, releaseLoginSave := make(chan struct{}), make(chan struct{})
	hooked.saveHook = func(call int) error {
		if call == 1 {
			close(loginSave)
			<-releaseLoginSave
			return errors.New("database is down")
		}
		return nil
	}
	loginDone := make(chan error, 1)
	go func() {
		_, err := svc.Login(ctx, agentID)
		loginDone <- err
	}()
	<-loginSave

	cfg := AgentConfig{
		AgentID: agentID, CallcenterName: "agent-1001", IsAutoAnswer: true,
		DefaultExtensionID: &ext,
	}
	if _, err := svc.UpdateAgent(ctx, cfg); !errors.Is(err, ErrAgentChanging) {
		t.Errorf("UpdateAgent() during Login error = %v, want ErrAgentChanging", err)
	}

	close(releaseLoginSave)
	select {
	case err := <-loginDone:
		if !errors.Is(err, ErrStorage) {
			t.Errorf("Login() error = %v, want ErrStorage", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Login did not finish after the save hook released")
	}

	if _, err := svc.UpdateAgent(ctx, cfg); err != nil {
		t.Errorf("UpdateAgent() after Login rollback error = %v, want the marker released", err)
	}
}

// A roster poll between Login's unlock and persist must leave the in-flight
// sign-in standing, and the sign-in's transition must still keep a delete out
// until the sign-in finishes.
func TestARosterDuringSignInCannotLetADeleteThrough(t *testing.T) {
	t.Parallel()
	svc, hooked, store, sw, agentID := newHookedService(t)
	ctx := context.Background()
	saveEntered, releaseSave := make(chan struct{}), make(chan struct{})
	hooked.afterSave = func(call int) {
		if call == 1 {
			close(saveEntered)
			<-releaseSave
		}
	}

	loginDone := make(chan error, 1)
	go func() {
		_, err := svc.Login(ctx, agentID)
		loginDone <- err
	}()
	<-saveEntered
	if _, err := svc.Roster(ctx); err != nil {
		t.Fatalf("Roster() error = %v", err)
	}
	if p := presenceOf(t, svc, agentID); p.CurrentState() != StateNotReady {
		t.Fatalf("setup: Roster overwrote the in-flight sign-in: %+v", p)
	}
	if err := svc.DeleteAgent(ctx, agentID); !errors.Is(err, ErrAgentChanging) {
		t.Errorf("DeleteAgent() during Login error = %v, want ErrAgentChanging", err)
	}
	store.mu.Lock()
	_, inStore := store.profiles[agentID]
	store.mu.Unlock()
	if !inStore {
		t.Error("the row was deleted while Login was in flight")
	}
	if sw.seen("agent del agent-1001") {
		t.Errorf("the in-flight sign-in's agent was deleted from the switch: %v", sw.commandList())
	}

	close(releaseSave)
	select {
	case err := <-loginDone:
		if err != nil {
			t.Fatalf("Login() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Login did not finish after the save hook released")
	}
	if !sw.seen("agent add agent-1001") {
		t.Errorf("the completed sign-in was not mirrored: %v", sw.commandList())
	}
}

// A slow sign-in's switch mirror is still protected by its transition: a
// logout and delete during the mirror must not let a delayed agent add land
// after the delete.
func TestADeleteDuringASlowSignInMirrorIsRefused(t *testing.T) {
	t.Parallel()
	svc, _, store, sw, agentID := newHookedService(t)
	ctx := context.Background()
	addEntered, releaseAdd := make(chan struct{}), make(chan struct{})
	sw.beforeAddAgent = func(name string) {
		if name == "agent-1001" {
			close(addEntered)
			<-releaseAdd
		}
	}

	loginDone := make(chan error, 1)
	go func() {
		_, err := svc.Login(ctx, agentID)
		loginDone <- err
	}()
	select {
	case <-addEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("Login did not reach the switch mirror")
	}
	if _, err := svc.Logout(ctx, agentID); err != nil {
		t.Fatalf("Logout() during Login's mirror error = %v", err)
	}
	if err := svc.DeleteAgent(ctx, agentID); !errors.Is(err, ErrAgentChanging) {
		t.Errorf("DeleteAgent() while Login mirrored error = %v, want ErrAgentChanging", err)
	}
	store.mu.Lock()
	_, inStore := store.profiles[agentID]
	store.mu.Unlock()
	if !inStore {
		t.Error("the row was deleted while Login was mirroring")
	}
	close(releaseAdd)
	select {
	case err := <-loginDone:
		if err != nil {
			t.Fatalf("Login() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Login did not finish after the mirror released")
	}

	if err := svc.DeleteAgent(ctx, agentID); err != nil {
		t.Fatalf("DeleteAgent() after Login returned error = %v", err)
	}
	sw.mu.Lock()
	agents := append([]string(nil), sw.agents...)
	sw.mu.Unlock()
	for _, name := range agents {
		if name == "agent-1001" {
			t.Errorf("the deleted agent is still on the switch: %v", agents)
		}
	}
}

func TestLoginPostWriteReadErrorsKeepTheirMeaning(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
		want error
	}{
		{"missing row", fmt.Errorf("get agent: %w", pgx.ErrNoRows), ErrUnknownAgent},
		{"storage failure", errors.New("connection reset"), ErrStorage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			svc, hooked, store, sw, agentID := newHookedService(t)
			ctx := context.Background()
			hooked.profileHook = func(call int, p Profile) (Profile, error) {
				if call == 2 {
					return Profile{}, tc.err
				}
				return p, nil
			}
			_, err := svc.Login(ctx, agentID)
			if !errors.Is(err, tc.want) {
				t.Errorf("Login() error = %v, want %v", err, tc.want)
			}
			if errors.Is(err, ErrAgentChanging) {
				t.Errorf("Login() error = %v, must not be reported as ErrAgentChanging", err)
			}
			if !presenceOf(t, svc, agentID).IsLoggedOut() {
				t.Errorf("presence = %+v, want LOGGED_OUT after the failed re-read", presenceOf(t, svc, agentID))
			}
			store.mu.Lock()
			saved := store.presence[agentID]
			store.mu.Unlock()
			if !saved.IsLoggedOut() {
				t.Errorf("persisted presence = %+v, want the sign-in rolled back", saved)
			}
			if sw.seen("agent add agent-1001") {
				t.Errorf("the re-read failure mirrored the agent: %v", sw.commandList())
			}
		})
	}
}
