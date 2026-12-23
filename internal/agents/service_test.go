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

	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
)

type fakeStore struct {
	mu       sync.Mutex
	presence map[uuid.UUID]Presence
	profiles map[uuid.UUID]Profile
	devices  map[string]Device
	// changing holds one lock per agent, taken for a whole ChangePresence like
	// the row lock of the real store.
	changing map[uuid.UUID]*sync.Mutex
	logs     int
	// stateChanges records the presence persisted through each LogStateChange,
	// in order, so a test can inspect the history rows a transition writes.
	stateChanges []Presence
	saveErr      error
	profErr      error
	rosterErr    error
	// extNumbers maps an extension id to its number, for the bindings a test
	// edits through UpdateAgent.
	extNumbers map[uuid.UUID]string
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		presence: map[uuid.UUID]Presence{},
		profiles: map[uuid.UUID]Profile{},
		devices:  map[string]Device{},
		changing: map[uuid.UUID]*sync.Mutex{},
	}
}

func (f *fakeStore) LoadPresence(_ context.Context, id uuid.UUID) (Presence, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.presenceLocked(id), nil
}

// presenceLocked is the stored presence with the phone of the extension signed
// in at, or bound.
func (f *fakeStore) presenceLocked(id uuid.UUID) Presence {
	p := f.presence[id]
	ext := p.ExtensionNumber
	if ext == "" {
		ext = f.profiles[id].ExtensionNumber
	}
	dev := f.devices[ext]
	p.IsRegistered, p.IsDeviceInService = dev.IsRegistered, dev.IsInService
	return p
}

func (f *fakeStore) ChangePresence(ctx context.Context, id uuid.UUID, signInAt string, apply func(*Presence) error) (Presence, error) {
	return f.changePresence(ctx, id, signInAt, apply, f.SavePresence)
}

func (f *fakeStore) changePresence(ctx context.Context, id uuid.UUID, signInAt string, apply func(*Presence) error,
	save func(context.Context, uuid.UUID, Presence) error) (Presence, error) {
	f.mu.Lock()
	row := f.changing[id]
	if row == nil {
		row = &sync.Mutex{}
		f.changing[id] = row
	}
	f.mu.Unlock()
	row.Lock()
	defer row.Unlock()

	f.mu.Lock()
	before := f.presenceLocked(id)
	for other, p := range f.presence {
		if signInAt != "" && other != id && p.ExtensionNumber == signInAt && !p.IsLoggedOut() {
			f.mu.Unlock()
			return before, ErrExtensionInUse
		}
	}
	f.mu.Unlock()
	p := before
	if err := apply(&p); err != nil {
		return before, err
	}
	if err := save(ctx, id, p); err != nil {
		return Presence{}, fmt.Errorf("%w: %w", ErrStorage, err)
	}
	if err := f.LogStateChange(ctx, id, p); err != nil {
		return Presence{}, fmt.Errorf("%w: %w", ErrStorage, err)
	}
	return p, nil
}

func (f *fakeStore) AgentSignedInAt(_ context.Context, number string) (uuid.UUID, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, p := range f.presence {
		if p.ExtensionNumber == number && !p.IsLoggedOut() {
			return id, true, nil
		}
	}
	return uuid.Nil, false, nil
}

func (f *fakeStore) AgentNamed(_ context.Context, name string) (uuid.UUID, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, prof := range f.profiles {
		if prof.CallcenterName == name {
			return id, true, nil
		}
	}
	return uuid.Nil, false, nil
}

func (f *fakeStore) SignedInAgents(context.Context) ([]uuid.UUID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ids []uuid.UUID
	for id, p := range f.presence {
		if !p.IsLoggedOut() {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// No test on this fake gives the service an instance id, so no call is stored.
func (f *fakeStore) SaveCall(context.Context, uuid.UUID, string) error           { return nil }
func (f *fakeStore) ClearCall(context.Context, uuid.UUID, string) error          { return nil }
func (f *fakeStore) ClearCallsExcept(context.Context, string, []uuid.UUID) error { return nil }

func (f *fakeStore) LoadDevice(_ context.Context, number string) (Device, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, ok := f.devices[number]
	return d, ok, nil
}

func (f *fakeStore) SaveDevice(_ context.Context, number string, d Device) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.devices[number] = d
	return nil
}

// The sweep's clock and marking are the database's own, tested on a real one.
func (f *fakeStore) Now(context.Context) (time.Time, error) {
	return time.Time{}, errors.New("unused")
}

func (f *fakeStore) MarkUnlistedDevices(context.Context, time.Time, []string) ([]string, error) {
	return nil, errors.New("unused")
}

// presenceOf reads an agent's presence.
func presenceOf(t *testing.T, svc *Service, agentID uuid.UUID) Presence {
	t.Helper()
	p, err := svc.Presence(context.Background(), agentID)
	if err != nil {
		t.Fatalf("Presence() error = %v", err)
	}
	return p
}

// wrapUpCallOf reads the call an agent last wrapped up.
func wrapUpCallOf(t *testing.T, svc *Service, agentID uuid.UUID) (uuid.UUID, bool) {
	t.Helper()
	callID, ok, err := svc.WrapUpCall(context.Background(), agentID)
	if err != nil {
		t.Fatalf("WrapUpCall() error = %v", err)
	}
	return callID, ok
}

// deviceAt reads what the switch last said about a phone.
func deviceAt(t *testing.T, svc *Service, number string) (isRegistered, isInService, isKnown bool) {
	t.Helper()
	isRegistered, isInService, isKnown, err := svc.DeviceAtExtension(context.Background(), number)
	if err != nil {
		t.Fatalf("DeviceAtExtension() error = %v", err)
	}
	return isRegistered, isInService, isKnown
}

// noteDevice records a phone quietly.
func noteDevice(t *testing.T, svc *Service, number string, isRegistered, isInService bool) {
	t.Helper()
	if err := svc.NoteDevice(context.Background(), number, isRegistered, isInService); err != nil {
		t.Fatalf("NoteDevice() error = %v", err)
	}
}

func (f *fakeStore) SavePresence(_ context.Context, id uuid.UUID, p Presence) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.saveErr != nil {
		return f.saveErr
	}
	if _, ok := f.profiles[id]; !ok {
		return fmt.Errorf("upsert agent state: foreign key violation: agent %s does not exist", id)
	}
	f.presence[id] = p
	return nil
}

func (f *fakeStore) LogStateChange(_ context.Context, id uuid.UUID, p Presence) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.profiles[id]; !ok {
		return fmt.Errorf("open agent state log: foreign key violation: agent %s does not exist", id)
	}
	f.logs++
	f.stateChanges = append(f.stateChanges, p)
	return nil
}

func (f *fakeStore) AgentProfile(_ context.Context, id uuid.UUID) (Profile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.profErr != nil {
		return Profile{}, f.profErr
	}
	p, ok := f.profiles[id]
	if !ok {
		return Profile{}, fmt.Errorf("%w: no such agent", ErrUnknownAgent)
	}
	return p, nil
}

func (f *fakeStore) AgentBoundTo(_ context.Context, number string) (uuid.UUID, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, prof := range f.profiles {
		if prof.ExtensionNumber == number {
			return id, true, nil
		}
	}
	return uuid.Nil, false, nil
}

func (f *fakeStore) CreateAgent(_ context.Context, cfg AgentConfig) (AgentConfig, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cfg.AgentID = uuid.Must(uuid.NewV7())
	f.profiles[cfg.AgentID] = Profile{
		AgentID:        cfg.AgentID,
		UserID:         cfg.UserID,
		CallcenterName: cfg.CallcenterName,
		IsAutoAnswer:   cfg.IsAutoAnswer,
	}
	return cfg, nil
}

func (f *fakeStore) UpdateAgent(_ context.Context, cfg AgentConfig) (AgentConfig, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	prof, ok := f.profiles[cfg.AgentID]
	if !ok {
		return AgentConfig{}, errors.New("no such agent")
	}
	prof.CallcenterName = cfg.CallcenterName
	prof.IsAutoAnswer = cfg.IsAutoAnswer
	prof.ExtensionID = cfg.DefaultExtensionID
	if cfg.DefaultExtensionID == nil {
		prof.ExtensionNumber = ""
	} else if n, ok := f.extNumbers[*cfg.DefaultExtensionID]; ok {
		prof.ExtensionNumber = n
	}
	f.profiles[cfg.AgentID] = prof
	return cfg, nil
}

func (f *fakeStore) DeleteAgent(_ context.Context, agentID uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.profiles, agentID)
	delete(f.presence, agentID)
	return nil
}

func (f *fakeStore) Roster(context.Context) ([]RosterEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.rosterErr != nil {
		return nil, f.rosterErr
	}
	out := make([]RosterEntry, 0, len(f.profiles))
	for id, prof := range f.profiles {
		p := f.presenceLocked(id)
		entry := RosterEntry{
			AgentID: id, UserID: prof.UserID, DisplayName: prof.DisplayName,
			State: p.CurrentState(), Reason: p.Reason, Extension: p.ExtensionNumber,
			EnteredAt: p.EnteredAt, WrapUpCallID: p.WrapUpCallID,
			CallcenterName:         prof.CallcenterName,
			DefaultExtensionNumber: prof.ExtensionNumber,
			IsRegistered:           p.IsRegistered, IsDeviceInService: p.IsDeviceInService,
		}
		out = append(out, entry)
	}
	return out, nil
}

type fakeSwitch struct {
	mu       sync.Mutex
	commands []string
	up       bool
	// tiers and agents are the switch's runtime state; a successful tier del
	// or agent del removes the entry, and a failed agent del leaves it.
	tiers          map[string][]string
	agents         []string
	tiersErr       error
	agentsErr      error
	deleteAgentErr error
	beforeAddAgent func(name string)
}

func (f *fakeSwitch) record(format string, args ...any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commands = append(f.commands, strings.TrimSpace(fmt.Sprintf(format, args...)))
	return nil
}

func (f *fakeSwitch) AddCallcenterAgent(name string) error {
	if f.beforeAddAgent != nil {
		f.beforeAddAgent(name)
	}
	if err := f.record("agent add %s", name); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, existing := range f.agents {
		if existing == name {
			return nil
		}
	}
	f.agents = append(f.agents, name)
	return nil
}

func (f *fakeSwitch) DeleteCallcenterAgent(name string) error {
	if err := f.record("agent del %s", name); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deleteAgentErr != nil {
		return f.deleteAgentErr
	}
	kept := f.agents[:0]
	for _, existing := range f.agents {
		if existing != name {
			kept = append(kept, existing)
		}
	}
	f.agents = kept
	delete(f.tiers, name)
	return nil
}

func (f *fakeSwitch) DeleteCallcenterTier(queue, agent string) error {
	if err := f.record("tier del %s %s", queue, agent); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.tiers == nil {
		return nil
	}
	kept := f.tiers[agent][:0]
	for _, q := range f.tiers[agent] {
		if q != queue {
			kept = append(kept, q)
		}
	}
	f.tiers[agent] = kept
	return nil
}

func (f *fakeSwitch) CallcenterTiers() (map[string][]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.tiersErr != nil {
		return nil, f.tiersErr
	}
	out := make(map[string][]string, len(f.tiers))
	for agent, queues := range f.tiers {
		out[agent] = append([]string(nil), queues...)
	}
	return out, nil
}

func (f *fakeSwitch) CallcenterAgents() ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.agentsErr != nil {
		return nil, f.agentsErr
	}
	return append([]string(nil), f.agents...), nil
}

func (f *fakeSwitch) SetCallcenterAgentMaxNoAnswer(name string, count int) error {
	return f.record("max_no_answer %s %d", name, count)
}

func (f *fakeSwitch) SetCallcenterAgentNoAnswerDelay(name string, sec int) error {
	return f.record("no_answer_delay_time %s %d", name, sec)
}

func (f *fakeSwitch) ClearCallcenterAgentHoldOff(name string) error {
	return f.record("holdoff_clear %s", name)
}

func (f *fakeSwitch) SetCallcenterAgentRejectDelay(name string, sec int) error {
	return f.record("reject_delay_time %s %d", name, sec)
}

func (f *fakeSwitch) SetCallcenterAgentBusyDelay(name string, sec int) error {
	return f.record("busy_delay_time %s %d", name, sec)
}

func (f *fakeSwitch) SetCallcenterAgentContact(name, ext string, auto bool) error {
	return f.record("contact %s %s auto=%v", name, ext, auto)
}

func (f *fakeSwitch) SetCallcenterAgentStatus(name, status string) error {
	return f.record("status %s %s", name, status)
}

func (f *fakeSwitch) SetCallcenterAgentWrapUp(name string, sec int) error {
	return f.record("wrapup %s %d", name, sec)
}

func (f *fakeSwitch) IsUp() bool { return f.up }

// count is how many recorded commands contain substr.
func (f *fakeSwitch) count(substr string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.commands {
		if strings.Contains(c, substr) {
			n++
		}
	}
	return n
}

// lastIndex is the position of the latest command containing substr, or -1.
func (f *fakeSwitch) lastIndex(substr string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.commands) - 1; i >= 0; i-- {
		if strings.Contains(f.commands[i], substr) {
			return i
		}
	}
	return -1
}

func (f *fakeSwitch) seen(substr string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.commands {
		if strings.Contains(c, substr) {
			return true
		}
	}
	return false
}

type fakePublisher struct {
	mu     sync.Mutex
	events []events.Event
}

func (f *fakePublisher) Publish(_ context.Context, ev events.Event, _ events.Scope) events.Event {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, ev)
	return ev
}

// lastPayload is the body of the most recent event, which is what a browser
// actually receives.
func (f *fakePublisher) lastPayload(t *testing.T) map[string]any {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.events) == 0 {
		t.Fatal("nothing was published")
	}
	return f.events[len(f.events)-1].Payload
}

func (f *fakePublisher) types() []events.Type {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]events.Type, 0, len(f.events))
	for _, ev := range f.events {
		out = append(out, ev.Type)
	}
	return out
}

func newTestService(t *testing.T) (*Service, *fakeStore, *fakeSwitch, *fakePublisher, uuid.UUID) {
	t.Helper()
	store := newFakeStore()
	sw := &fakeSwitch{up: true}
	pub := &fakePublisher{}

	agentID := uuid.Must(uuid.NewV7())
	store.profiles[agentID] = Profile{
		AgentID: agentID, UserID: uuid.Must(uuid.NewV7()), CallcenterName: "agent-1001",
		DisplayName: "Wei", ExtensionNumber: "1001",
	}
	return NewService(store, sw, pub), store, sw, pub, agentID
}

func TestLoginPersistsMirrorsAndPublishes(t *testing.T) {
	t.Parallel()
	svc, store, sw, pub, agentID := newTestService(t)
	ctx := context.Background()

	p, err := svc.Login(ctx, agentID)
	if err != nil {
		t.Fatalf("Login() error = %v", err)
	}
	if p.State != StateNotReady || p.Reason != ReasonLogin {
		t.Errorf("presence = %s(%s), want NOT_READY(LOGIN)", p.State, p.Reason)
	}

	saved, _ := store.LoadPresence(ctx, agentID)
	if saved.State != StateNotReady || saved.ExtensionNumber != "1001" {
		t.Errorf("persisted presence = %+v", saved)
	}
	if !sw.seen("agent add agent-1001") {
		t.Error("agent was not registered with the switch")
	}
	if !sw.seen("contact agent-1001 1001") {
		t.Error("agent contact was not set on the switch")
	}
	if !sw.seen("wrapup agent-1001 0") {
		t.Error("switch wrap-up timer was not disabled: after-call work is ours")
	}
	if !sw.seen("status agent-1001 On Break") {
		t.Error("switch status was not mirrored")
	}
	if got := pub.types(); len(got) != 1 || got[0] != events.TypeAgentLoggedIn {
		t.Errorf("published %v, want one AGENT_LOGGED_IN", got)
	}
}

type profileReply struct {
	profile Profile
	err     error
}

type sequencedProfileStore struct {
	*fakeStore
	replies []profileReply
}

func (f *sequencedProfileStore) AgentProfile(_ context.Context, _ uuid.UUID) (Profile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.replies) == 0 {
		return Profile{}, errors.New("no such agent")
	}
	r := f.replies[0]
	f.replies = f.replies[1:]
	return r.profile, r.err
}

func TestLoginRefusesASuspendedAccountWithoutChangingPresence(t *testing.T) {
	t.Parallel()
	svc, store, sw, pub, agentID := newTestService(t)
	profile := store.profiles[agentID]
	profile.UserStatus = auth.StatusSuspended
	store.profiles[agentID] = profile

	if _, err := svc.Login(context.Background(), agentID); !errors.Is(err, auth.ErrUserSuspended) {
		t.Fatalf("Login() error = %v, want ErrUserSuspended", err)
	}
	if p := presenceOf(t, svc, agentID); !p.IsLoggedOut() || p.ExtensionNumber != "" {
		t.Errorf("presence = %+v, want logged out with no extension", p)
	}
	if got := sw.commands; len(got) != 0 {
		t.Errorf("switch commands = %v, want none", got)
	}
	if got := pub.types(); len(got) != 0 {
		t.Errorf("published %v, want nothing", got)
	}

	// Setting the account back to ACTIVE lets the next sign-in through.
	profile.UserStatus = auth.StatusActive
	store.profiles[agentID] = profile
	if _, err := svc.Login(context.Background(), agentID); err != nil {
		t.Fatalf("Login() after reactivation = %v", err)
	}
}

func TestLoginRefusesWhenAccountStatusCannotBeRead(t *testing.T) {
	t.Parallel()
	svc, store, sw, pub, agentID := newTestService(t)
	store.profErr = fmt.Errorf("%w: database is down", ErrStorage)

	if _, err := svc.Login(context.Background(), agentID); !errors.Is(err, ErrStorage) {
		t.Fatalf("Login() error = %v, want ErrStorage", err)
	}
	if !presenceOf(t, svc, agentID).IsLoggedOut() {
		t.Error("presence changed when the account could not be read")
	}
	if len(sw.commands) != 0 || len(pub.events) != 0 {
		t.Errorf("switch commands=%v events=%v, want none", sw.commands, pub.types())
	}
}

// A suspension that commits after the pre-sign-in read but before presence is
// written must not leave the agent signed in. The post-write read sees it and
// rolls presence back without mirroring or publishing.
func TestLoginRollsBackWhenSuspensionCommitsDuringSignIn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"suspended", auth.ErrUserSuspended},
		{"store failure", fmt.Errorf("%w: database is down", ErrStorage)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			base := newFakeStore()
			sw := &fakeSwitch{up: true}
			pub := &fakePublisher{}
			agentID := uuid.Must(uuid.NewV7())
			active := Profile{
				AgentID: agentID, UserID: uuid.Must(uuid.NewV7()), UserStatus: auth.StatusActive,
				CallcenterName: "agent-1001", DisplayName: "Wei", ExtensionNumber: "1001",
			}
			suspended := active
			suspended.UserStatus = auth.StatusSuspended
			base.profiles[agentID] = active

			second := profileReply{profile: active, err: tc.err}
			if errors.Is(tc.err, auth.ErrUserSuspended) {
				second = profileReply{profile: suspended}
			}
			store := &sequencedProfileStore{
				fakeStore: base,
				replies:   []profileReply{{profile: active}, second},
			}

			svc := NewService(store, sw, pub)
			if _, err := svc.Login(context.Background(), agentID); !errors.Is(err, tc.err) {
				t.Fatalf("Login() error = %v, want %v", err, tc.err)
			}
			if p := presenceOf(t, svc, agentID); !p.IsLoggedOut() || p.ExtensionNumber != "" {
				t.Errorf("presence = %+v, want logged out", p)
			}
			saved, _ := base.LoadPresence(context.Background(), agentID)
			if !saved.IsLoggedOut() || saved.ExtensionNumber != "" {
				t.Errorf("persisted presence = %+v, want logged out", saved)
			}
			if len(sw.commands) != 0 {
				t.Errorf("switch commands = %v, want none", sw.commands)
			}
			if got := pub.types(); len(got) != 0 {
				t.Errorf("published %v, want nothing", got)
			}
		})
	}
}

type cancelMidLoginStore struct {
	*fakeStore
	profile Profile
	cancel  context.CancelFunc
	saves   int
}

func (s *cancelMidLoginStore) AgentProfile(ctx context.Context, _ uuid.UUID) (Profile, error) {
	if err := ctx.Err(); err != nil {
		return Profile{}, fmt.Errorf("%w: %w", ErrStorage, err)
	}
	return s.profile, nil
}

func (s *cancelMidLoginStore) ChangePresence(ctx context.Context, id uuid.UUID, signInAt string, apply func(*Presence) error) (Presence, error) {
	return s.changePresence(ctx, id, signInAt, apply, s.SavePresence)
}

func (s *cancelMidLoginStore) SavePresence(ctx context.Context, id uuid.UUID, p Presence) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.fakeStore.SavePresence(ctx, id, p); err != nil {
		return err
	}
	s.saves++
	if s.saves == 1 {
		s.cancel()
	}
	return nil
}

// The extension bound to the agent changes between the sign-in's first read
// and its write: they would stand at a phone that is no longer theirs.
func TestLoginRollsBackWhenTheExtensionIsReboundDuringSignIn(t *testing.T) {
	t.Parallel()
	agentID := uuid.Must(uuid.NewV7())
	profile := Profile{AgentID: agentID, CallcenterName: "agent-1001", ExtensionNumber: "1001"}
	rebound := profile
	rebound.ExtensionNumber = "1002"
	store := &sequencedProfileStore{fakeStore: newFakeStore(), replies: []profileReply{{profile: profile}, {profile: rebound}}}
	store.profiles[agentID] = rebound
	sw, pub := &fakeSwitch{up: true}, &fakePublisher{}
	svc := NewService(store, sw, pub)

	if _, err := svc.Login(context.Background(), agentID); !errors.Is(err, ErrAgentChanging) {
		t.Errorf("Login() error = %v, want ErrAgentChanging", err)
	}
	if p := presenceOf(t, svc, agentID); !p.IsLoggedOut() {
		t.Errorf("presence = %+v, want LOGGED_OUT", p)
	}
	if len(sw.commandList()) != 0 || len(pub.types()) != 0 {
		t.Errorf("the switch was told %v and the stream %v, want nothing", sw.commandList(), pub.types())
	}
}

// A client that disconnects after the sign-in write still gets its rollback
// persisted: the post-write read fails on the cancelled request context, and
// history must be reverted on its own uncancelled context so memory and the
// database agree.
func TestLoginRollbackSurvivesCancelledRequestContext(t *testing.T) {
	t.Parallel()
	base := newFakeStore()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	agentID := uuid.Must(uuid.NewV7())
	profile := Profile{
		AgentID: agentID, UserID: uuid.Must(uuid.NewV7()), UserStatus: auth.StatusActive,
		CallcenterName: "agent-1001", DisplayName: "Wei", ExtensionNumber: "1001",
	}
	base.profiles[agentID] = profile
	st := &cancelMidLoginStore{
		fakeStore: base,
		profile:   profile,
		cancel:    cancel,
	}
	sw := &fakeSwitch{up: true}
	pub := &fakePublisher{}
	svc := NewService(st, sw, pub)

	if _, err := svc.Login(ctx, agentID); !errors.Is(err, context.Canceled) {
		t.Fatalf("Login() error = %v, want context.Canceled", err)
	}
	if p := presenceOf(t, svc, agentID); !p.IsLoggedOut() || p.ExtensionNumber != "" {
		t.Errorf("presence = %+v, want logged out", p)
	}
	saved, err := base.LoadPresence(context.Background(), agentID)
	if err != nil {
		t.Fatal(err)
	}
	if !saved.IsLoggedOut() || saved.ExtensionNumber != "" {
		t.Errorf("persisted presence = %+v, want logged out after rollback", saved)
	}
	if st.saves != 2 {
		t.Errorf("presence saves = %d, want sign-in plus rollback", st.saves)
	}
	if len(sw.commands) != 0 {
		t.Errorf("switch commands = %v, want none", sw.commands)
	}
	if got := pub.types(); len(got) != 0 {
		t.Errorf("published %v, want nothing", got)
	}
}

// A refused sign-in for an agent who signed out earlier must not write the
// rollback at the old sign-out timestamp: the history row would close the
// refused NOT_READY interval before it began and overlap the previous one.
func TestLoginRollbackStampsStateHistoryAtRollbackTime(t *testing.T) {
	t.Parallel()
	base := newFakeStore()
	agentID := uuid.Must(uuid.NewV7())
	active := Profile{
		AgentID: agentID, UserID: uuid.Must(uuid.NewV7()), UserStatus: auth.StatusActive,
		CallcenterName: "agent-1001", DisplayName: "Wei", ExtensionNumber: "1001",
	}
	suspended := active
	suspended.UserStatus = auth.StatusSuspended
	base.profiles[agentID] = active
	st := &sequencedProfileStore{
		fakeStore: base,
		replies: []profileReply{
			{profile: active},    // first sign-in, pre-write read
			{profile: active},    // first sign-in, post-write read
			{profile: active},    // sign-out
			{profile: active},    // refused sign-in, pre-write read
			{profile: suspended}, // refused sign-in, post-write read
		},
	}
	svc := NewService(st, &fakeSwitch{up: true}, &fakePublisher{})
	ctx := context.Background()

	signedOutAt := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
	recoveryAt := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	clock := signedOutAt
	svc.now = func() time.Time { return clock }

	if _, err := svc.Login(ctx, agentID); err != nil {
		t.Fatalf("first Login() = %v", err)
	}
	if _, err := svc.Logout(ctx, agentID); err != nil {
		t.Fatalf("Logout() = %v", err)
	}
	clock = recoveryAt

	if _, err := svc.Login(ctx, agentID); !errors.Is(err, auth.ErrUserSuspended) {
		t.Fatalf("refused Login() error = %v, want ErrUserSuspended", err)
	}
	if !presenceOf(t, svc, agentID).IsLoggedOut() {
		t.Error("presence is not logged out after the refused sign-in")
	}
	base.mu.Lock()
	changes := append([]Presence(nil), base.stateChanges...)
	base.mu.Unlock()
	if len(changes) != 4 {
		t.Fatalf("state history rows = %d, want 4: %+v", len(changes), changes)
	}
	refused, rolledBack := changes[2], changes[3]
	if refused.CurrentState() != StateNotReady || !refused.EnteredAt.Equal(recoveryAt) {
		t.Errorf("refused sign-in row = %+v, want NOT_READY entered at %v", refused, recoveryAt)
	}
	if rolledBack.CurrentState() != StateLoggedOut || !rolledBack.EnteredAt.Equal(recoveryAt) {
		t.Errorf("rollback row = %+v, want LOGGED_OUT entered at %v, not backdated to %v",
			rolledBack, recoveryAt, signedOutAt)
	}
	if rolledBack.EnteredAt.Before(refused.EnteredAt) {
		t.Errorf("rollback row starts at %v, before the refused sign-in row at %v",
			rolledBack.EnteredAt, refused.EnteredAt)
	}
}

func TestReadyMirrorsAvailableToTheSwitch(t *testing.T) {
	t.Parallel()
	svc, _, sw, pub, agentID := newTestService(t)
	ctx := context.Background()

	// The switch knows this phone before anybody signs in at it: registration
	// events and the reconcile on connect both land here. Signing in without
	// it would be an agent at a phone nothing has ever heard from, which is
	// unreachable by the same rule the wallboard uses.
	svc.ObserveDevice(ctx, "1001", SignalRegistered)
	if _, err := svc.Login(ctx, agentID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Ready(ctx, agentID); err != nil {
		t.Fatalf("Ready() error = %v", err)
	}
	if !sw.seen("status agent-1001 Available") {
		t.Error("ready was not mirrored as Available")
	}
	types := pub.types()
	if types[len(types)-1] != events.TypeAgentReady {
		t.Errorf("last event = %s, want AGENT_READY", types[len(types)-1])
	}
}

func TestStorageFailureRollsBackAndReportsError(t *testing.T) {
	t.Parallel()
	svc, store, sw, _, agentID := newTestService(t)
	ctx := context.Background()

	svc.ObserveDevice(ctx, "1001", SignalRegistered)
	if _, err := svc.Login(ctx, agentID); err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	store.saveErr = errors.New("database is down")
	store.mu.Unlock()

	before := presenceOf(t, svc, agentID)
	_, err := svc.Ready(ctx, agentID)
	if !errors.Is(err, ErrStorage) {
		t.Fatalf("Ready() error = %v, want ErrStorage", err)
	}
	after := presenceOf(t, svc, agentID)
	if after.State != before.State {
		t.Errorf("state moved to %s despite the write failing: an agent must never be told they are ready when nothing would route to them", after.State)
	}
	if sw.seen("status agent-1001 Available") {
		t.Error("switch was told the agent is available although the change was not recorded")
	}
}

// A sign-in the store could not record never happened: the agent holds no
// extension, nobody was told, and signing in again works once the store is
// back. Kept in memory alone, it made every later sign-in answer "already
// logged in" until the process restarted (#860).
func TestASignInThatCouldNotBeRecordedLeavesTheAgentSignedOut(t *testing.T) {
	t.Parallel()
	svc, store, sw, pub, agentID := newTestService(t)
	ctx := context.Background()

	store.mu.Lock()
	store.saveErr = errors.New("database is down")
	store.mu.Unlock()

	if _, err := svc.Login(ctx, agentID); !errors.Is(err, ErrStorage) {
		t.Fatalf("Login() error = %v, want ErrStorage", err)
	}
	if p := presenceOf(t, svc, agentID); !p.IsLoggedOut() || p.ExtensionNumber != "" {
		t.Errorf("presence after the failed sign-in = %+v, want signed out with no extension", p)
	}
	if sw.seen("agent add agent-1001") {
		t.Error("the switch was told about an agent whose sign-in was not recorded")
	}
	for _, typ := range pub.types() {
		if typ == events.TypeAgentLoggedIn {
			t.Error("AGENT_LOGGED_IN was published for a sign-in that was not recorded")
		}
	}

	store.mu.Lock()
	store.saveErr = nil
	store.mu.Unlock()

	p, err := svc.Login(ctx, agentID)
	if err != nil {
		t.Fatalf("Login() once the store is back = %v, want the agent signed in", err)
	}
	if p.State != StateNotReady || p.Reason != ReasonLogin || p.ExtensionNumber != "1001" {
		t.Errorf("presence = %+v, want NOT_READY(LOGIN) at 1001", p)
	}
}

func TestOneExtensionOneAgent(t *testing.T) {
	t.Parallel()
	svc, store, _, _, first := newTestService(t)
	ctx := context.Background()

	second := uuid.Must(uuid.NewV7())
	store.profiles[second] = Profile{AgentID: second, CallcenterName: "agent-1002", DisplayName: "Li", ExtensionNumber: "1001"}

	if _, err := svc.Login(ctx, first); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Login(ctx, second); !errors.Is(err, ErrExtensionInUse) {
		t.Fatalf("second Login() error = %v, want ErrExtensionInUse", err)
	}

	// Once the first agent signs out, the desk is free again.
	if _, err := svc.Logout(ctx, first); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Login(ctx, second); err != nil {
		t.Fatalf("Login() after the desk was freed error = %v", err)
	}
}

// After-call work does not let go by itself. The agent files it, and until
// they do the switch keeps them out of routing — an agent released by a clock
// would be handed the next call while still writing up the last.
func TestWrapUpDoesNotEndByItself(t *testing.T) {
	t.Parallel()
	store := newFakeStore()
	sw := &fakeSwitch{up: true}
	agentID := uuid.Must(uuid.NewV7())
	store.profiles[agentID] = Profile{
		AgentID: agentID, CallcenterName: "agent-1001", DisplayName: "Wei", ExtensionNumber: "1001",
	}
	svc := NewService(store, sw, &fakePublisher{})
	ctx := context.Background()

	// The phone is known good before sign-in, as it is in production: an agent
	// at a phone nothing has heard from is unreachable, and would be mirrored
	// On Break whatever they had chosen.
	svc.ObserveDevice(ctx, "1001", SignalRegistered)
	if _, err := svc.Login(ctx, agentID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.StartWrapUp(ctx, agentID, uuid.Must(uuid.NewV7())); err != nil {
		t.Fatalf("StartWrapUp() error = %v", err)
	}
	if got := presenceOf(t, svc, agentID); got.Reason != ReasonAfterCallWork {
		t.Fatalf("reason = %s, want AFTER_CALL_WORK", got.Reason)
	}
	// The switch is told at once: "no new calls during after-call work" is the
	// mirror's job, not the browser's.
	if !sw.seen("status agent-1001 On Break") {
		t.Errorf("the switch was told %v, want the agent taken out of routing", sw.commands)
	}

	time.Sleep(300 * time.Millisecond)
	if got := presenceOf(t, svc, agentID); got.State != StateNotReady || got.Reason != ReasonAfterCallWork {
		t.Fatalf("presence = %s(%s) without anybody filing anything", got.State, got.Reason)
	}

	if _, err := svc.EndWrapUp(ctx, agentID); err != nil {
		t.Fatal(err)
	}
	if got := presenceOf(t, svc, agentID); got.State != StateReady {
		t.Errorf("state = %s after filing, want READY", got.State)
	}
	if !sw.seen("status agent-1001 Available") {
		t.Errorf("the switch was told %v, want the agent routable again", sw.commands)
	}
}

// A phone that stops answering has to reach the switch, or the queue keeps
// choosing an agent whose number will not ring: every call rings out to
// timeout, is offered again, and nothing on any screen says why. Knowing it in
// the roster is not enough — mod_callcenter is what picks who gets the call.
//
// The event has to say what happened, too. Publishing the in-service type in
// both directions meant a phone's death was announced as DEVICE_IN_SERVICE
// carrying DEVICE_UNREACHABLE in its payload: anything filtering on type was
// told the opposite of the truth.
// A phone that goes away is announced, mirrored, and now also takes the agent
// out of routing.
//
// READY used to stand through a lost registration — losing a phone says
// nothing about the agent's intent — with only the switch mirror keeping the
// queue off it. That left the agent reading READY on their own screen while
// nothing could reach them, and no word anywhere saying why. The intent
// argument survives in the reason: DEVICE_LOST is the platform saying what
// happened, not an agent's own choice put in their mouth.
func TestALostPhoneTakesTheAgentOutOfRoutingUnderItsOwnReason(t *testing.T) {
	t.Parallel()
	svc, store, sw, pub, agentID := newTestService(t)
	ctx := context.Background()

	svc.ObserveDevice(ctx, "1001", SignalRegistered)
	if _, err := svc.Login(ctx, agentID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Ready(ctx, agentID); err != nil {
		t.Fatal(err)
	}
	if !sw.seen("status agent-1001 Available") {
		t.Fatalf("the agent never became routable: %v", sw.commands)
	}

	// The phone goes. The agent has chosen nothing.
	svc.ObserveDevice(ctx, "1001", SignalUnregistered)

	got := presenceOf(t, svc, agentID)
	if got.CurrentState() != StateNotReady || got.Reason != ReasonDeviceLost {
		t.Errorf("presence = %s/%s, want NOT_READY/DEVICE_LOST",
			got.CurrentState(), got.Reason)
	}
	if saved, _ := store.LoadPresence(ctx, agentID); saved.Reason != ReasonDeviceLost {
		t.Errorf("persisted reason = %q, want DEVICE_LOST — a reload would put "+
			"them back where the phone is not", saved.Reason)
	}
	last := ""
	for _, c := range sw.commands {
		if strings.HasPrefix(c, "status agent-1001 ") {
			last = c
		}
	}
	if last != "status agent-1001 On Break" {
		t.Errorf("the switch was last told %q, want On Break — it will otherwise keep offering to a phone that cannot ring", last)
	}

	// Cause and consequence, in that order and both said out loud: the switch
	// reported the phone, the platform reports what it did about the agent.
	types := pub.types()
	if len(types) < 2 {
		t.Fatalf("published %v, want the phone and the presence change", types)
	}
	if types[len(types)-2] != events.TypeDeviceUnregistered {
		t.Errorf("the phone's loss was announced as %s, want %s",
			types[len(types)-2], events.TypeDeviceUnregistered)
	}
	if types[len(types)-1] != events.TypeAgentNotReady {
		t.Errorf("last event = %s, want AGENT_NOT_READY — without it the agent's "+
			"own screen still reads READY", types[len(types)-1])
	}

	// What happens when the phone comes back is
	// TestAReturnedPhoneWithdrawsTheReasonThePlatformSet.
}

// The platform set DEVICE_LOST on its own, so the platform withdraws it on its
// own: a phone that registers again puts the agent back where they last chose
// to stand, which was READY. Live on 2026-09-22 a laptop slept through its
// registration lease and came back with the phone ready and the agent still
// reading "Phone lost", counting how long the platform had been wrong.
func TestAReturnedPhoneWithdrawsTheReasonThePlatformSet(t *testing.T) {
	t.Parallel()
	svc, store, sw, pub, agentID := newTestService(t)
	ctx := context.Background()

	svc.ObserveDevice(ctx, "1001", SignalRegistered)
	if _, err := svc.Login(ctx, agentID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Ready(ctx, agentID); err != nil {
		t.Fatal(err)
	}
	svc.ObserveDevice(ctx, "1001", SignalUnregistered)
	if got := presenceOf(t, svc, agentID); got.Reason != ReasonDeviceLost {
		t.Fatalf("presence = %s/%s, want NOT_READY/DEVICE_LOST before the phone returns",
			got.CurrentState(), got.Reason)
	}
	told := len(pub.types())

	// Unlock: the extension registers again.
	svc.ObserveDevice(ctx, "1001", SignalRegistered)

	got := presenceOf(t, svc, agentID)
	if got.CurrentState() != StateReady || got.Reason != "" {
		t.Errorf("presence = %s/%s, want READY — the phone the platform took them "+
			"out for is back, so its own reason is withdrawn",
			got.CurrentState(), got.Reason)
	}
	if saved, _ := store.LoadPresence(ctx, agentID); saved.State != StateReady {
		t.Errorf("persisted state = %q, want READY — a reload would leave them "+
			"out of routing at a working phone", saved.State)
	}

	// Cause, then consequence: the phone's return, then the agent's.
	if got := pub.types()[told:]; len(got) != 2 ||
		got[0] != events.TypeDeviceRegistered || got[1] != events.TypeAgentReady {
		t.Errorf("published %v, want DEVICE_REGISTERED then AGENT_READY", got)
	}

	last := ""
	for _, c := range sw.commands {
		if strings.HasPrefix(c, "status agent-1001 ") {
			last = c
		}
	}
	if last != "status agent-1001 Available" {
		t.Errorf("the switch was last told %q, want Available — no queue would "+
			"deliver to the agent otherwise", last)
	}
}

// DEVICE_LOST is the only reason the platform withdraws, because it is the
// only one it set. A phone coming back says nothing about a break.
func TestAReturnedPhoneSaysNothingAboutAReasonTheAgentChose(t *testing.T) {
	t.Parallel()
	for _, reason := range []Reason{
		ReasonBreak, ReasonLunch, ReasonTraining, ReasonLogin,
		ReasonSystem, ReasonSupervisor,
	} {
		t.Run(string(reason), func(t *testing.T) {
			t.Parallel()
			svc, _, _, pub, agentID := newTestService(t)
			ctx := t.Context()

			svc.ObserveDevice(ctx, "1001", SignalRegistered)
			if _, err := svc.Login(ctx, agentID); err != nil {
				t.Fatal(err)
			}
			if _, err := svc.NotReady(ctx, agentID, reason); err != nil {
				t.Fatal(err)
			}
			before := presenceOf(t, svc, agentID)

			// The phone goes and comes back around the agent's own decision.
			svc.ObserveDevice(ctx, "1001", SignalUnregistered)
			if got := presenceOf(t, svc, agentID); got.Reason != reason {
				t.Fatalf("reason = %s, want %s left alone by the phone's loss", got.Reason, reason)
			}
			told := len(pub.types())
			svc.ObserveDevice(ctx, "1001", SignalRegistered)

			after := presenceOf(t, svc, agentID)
			if after.CurrentState() != StateNotReady || after.Reason != reason ||
				after.EnteredAt != before.EnteredAt {
				t.Errorf("presence = %s/%s entered %v, want %s left exactly as it was",
					after.CurrentState(), after.Reason, after.EnteredAt, reason)
			}
			if got := pub.types()[told:]; len(got) != 1 || got[0] != events.TypeDeviceRegistered {
				t.Errorf("published %v, want DEVICE_REGISTERED alone — the agent's "+
					"own decision did not move", got)
			}
		})
	}
}

// After-call work is unfiled work, not a platform reason: the agent is out of
// routing until they file it, whatever their phone does in the meantime.
func TestAReturnedPhoneDoesNotEndWrapUp(t *testing.T) {
	t.Parallel()
	svc, _, _, pub, agentID := newTestService(t)
	ctx := context.Background()

	svc.ObserveDevice(ctx, "1001", SignalRegistered)
	if _, err := svc.Login(ctx, agentID); err != nil {
		t.Fatal(err)
	}
	callID := uuid.Must(uuid.NewV7())
	if _, err := svc.StartWrapUp(ctx, agentID, callID); err != nil {
		t.Fatal(err)
	}
	svc.ObserveDevice(ctx, "1001", SignalUnregistered)
	told := len(pub.types())

	svc.ObserveDevice(ctx, "1001", SignalRegistered)

	got := presenceOf(t, svc, agentID)
	if !got.IsInWrapUp() {
		t.Errorf("presence = %s/%s, want the after-call work still open",
			got.CurrentState(), got.Reason)
	}
	if got.WrapUpCallID == nil || *got.WrapUpCallID != callID {
		t.Error("the after-call work lost the call it is for")
	}
	if got := pub.types()[told:]; len(got) != 1 || got[0] != events.TypeDeviceRegistered {
		t.Errorf("published %v, want DEVICE_REGISTERED alone", got)
	}
}

// A state event means a state changed: a phone re-registering under an agent
// who is already READY has nothing to say about their presence.
func TestARegistrationForAReadyAgentPublishesNoPresenceChange(t *testing.T) {
	t.Parallel()
	svc, _, _, pub, agentID := newTestService(t)
	ctx := context.Background()

	svc.ObserveDevice(ctx, "1001", SignalRegistered)
	if _, err := svc.Login(ctx, agentID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Ready(ctx, agentID); err != nil {
		t.Fatal(err)
	}
	before := presenceOf(t, svc, agentID)
	told := len(pub.types())

	// A re-REGISTER is routine: the lease is refreshed every few minutes.
	svc.ObserveDevice(ctx, "1001", SignalRegistered)

	if after := presenceOf(t, svc, agentID); after.EnteredAt != before.EnteredAt {
		t.Error("the routine re-registration restamped a READY the agent never left")
	}
	// The stream was told the phone registered when it first did; a refresh of
	// a phone that is already registered changes nothing it was told.
	if got := pub.types()[told:]; len(got) != 0 {
		t.Errorf("published %v, want nothing for an unchanged phone", got)
	}
}

// An agent already out of routing has nothing to change, and a state event
// means a state changed.
func TestALostPhoneSaysNothingAboutAnAgentWhoWasNotReadyAnyway(t *testing.T) {
	t.Parallel()
	svc, _, _, pub, agentID := newTestService(t)
	ctx := context.Background()

	svc.ObserveDevice(ctx, "1001", SignalRegistered)
	if _, err := svc.Login(ctx, agentID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.NotReady(ctx, agentID, ReasonLunch); err != nil {
		t.Fatal(err)
	}
	before := presenceOf(t, svc, agentID)
	told := len(pub.types())

	svc.ObserveDevice(ctx, "1001", SignalUnregistered)

	after := presenceOf(t, svc, agentID)
	if after.Reason != ReasonLunch || after.EnteredAt != before.EnteredAt {
		t.Errorf("presence = %s/%s entered %v, want lunch left exactly as it was",
			after.CurrentState(), after.Reason, after.EnteredAt)
	}
	// The phone's loss is still announced; the agent's presence is not,
	// because it did not move.
	if got := pub.types()[told:]; len(got) != 1 || got[0] != events.TypeDeviceUnregistered {
		t.Errorf("published %v, want DEVICE_UNREGISTERED alone", got)
	}
}

// Registration is the axis that decides READY; reachability is not. A phone
// that stopped answering the switch's ping is still a phone the agent holds,
// and taking their READY for it would read a transport failure as a decision.
// The derived DEVICE_UNREACHABLE is what says so, and it is enough.
func TestAPhoneThatStopsAnsweringIsNotAPhoneThatWentAway(t *testing.T) {
	t.Parallel()
	svc, _, _, pub, agentID := newTestService(t)
	ctx := context.Background()

	svc.ObserveDevice(ctx, "1001", SignalRegistered)
	if _, err := svc.Login(ctx, agentID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Ready(ctx, agentID); err != nil {
		t.Fatal(err)
	}
	svc.ObserveDevice(ctx, "1001", SignalUnreachable)

	got := presenceOf(t, svc, agentID)
	if got.CurrentState() != StateReady {
		t.Errorf("state = %s, want READY", got.CurrentState())
	}
	if got.Availability() != AvailDeviceUnreachable {
		t.Errorf("availability = %s, want DEVICE_UNREACHABLE", got.Availability())
	}
	types := pub.types()
	if types[len(types)-1] != events.TypeDeviceUnreachable {
		t.Errorf("last event = %s, want DEVICE_UNREACHABLE alone", types[len(types)-1])
	}
}

// The two axes have four names between them and each one says which axis moved.
//
// Before, four transitions shared three names and two of them lied: a phone
// that registered was announced as DEVICE_IN_SERVICE — a claim about
// reachability — and a registered phone that stopped answering the switch's
// ping was announced as DEVICE_UNREGISTERED, which is a claim about the other
// axis and is not true. The second is the one that matters: a dead browser tab
// is still registered and looks exactly like a working one.
func TestEachDeviceSignalIsAnnouncedUnderItsOwnName(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		signal DeviceSignal
		want   events.Type
	}{
		{SignalRegistered, events.TypeDeviceRegistered},
		{SignalUnregistered, events.TypeDeviceUnregistered},
		{SignalReachable, events.TypeDeviceReachable},
		{SignalUnreachable, events.TypeDeviceUnreachable},
	} {
		t.Run(string(tt.signal), func(t *testing.T) {
			t.Parallel()
			svc, _, _, pub, agentID := newTestService(t)
			ctx := context.Background()
			if _, err := svc.Login(ctx, agentID); err != nil {
				t.Fatal(err)
			}
			svc.ObserveDevice(ctx, "1001", tt.signal)

			types := pub.types()
			if got := types[len(types)-1]; got != tt.want {
				t.Errorf("%s was announced as %s, want %s", tt.signal, got, tt.want)
			}
		})
	}
}

// Reachability implies registration, which is the whole reason UNREACHABLE is
// not UNREGISTERED: only a registered phone is pinged at all. A phone that has
// stopped answering is still one an agent could be signed in at, and the
// remedy is different — reconnect the tab, not sign in again.
func TestAnUnreachablePhoneIsStillARegisteredOne(t *testing.T) {
	t.Parallel()
	svc, _, _, _, agentID := newTestService(t)
	ctx := context.Background()
	if _, err := svc.Login(ctx, agentID); err != nil {
		t.Fatal(err)
	}

	svc.ObserveDevice(ctx, "1001", SignalUnreachable)
	if p := presenceOf(t, svc, agentID); !p.IsRegistered || p.IsDeviceInService {
		t.Errorf("registered=%v inService=%v, want registered but out of service",
			p.IsRegistered, p.IsDeviceInService)
	}
	svc.ObserveDevice(ctx, "1001", SignalUnregistered)
	if p := presenceOf(t, svc, agentID); p.IsRegistered {
		t.Error("an unregistered phone still reads as registered")
	}
}

func TestRosterResolvesAvailability(t *testing.T) {
	t.Parallel()
	svc, _, _, _, agentID := newTestService(t)
	ctx := context.Background()

	svc.ObserveDevice(ctx, "1001", SignalRegistered)
	if _, err := svc.Login(ctx, agentID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Ready(ctx, agentID); err != nil {
		t.Fatal(err)
	}
	svc.SetOnCall(ctx, agentID, true, uuid.Must(uuid.NewV7()), "leg")

	rows, err := svc.Roster(ctx)
	if err != nil {
		t.Fatalf("Roster() error = %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("roster has %d rows", len(rows))
	}
	if rows[0].Availability != AvailOnCall {
		t.Errorf("availability = %s, want ON_CALL to outrank ready", rows[0].Availability)
	}
	if !rows[0].IsRegistered {
		t.Error("roster lost the registration fact")
	}
}

func TestSwitchDownDoesNotBlockSignIn(t *testing.T) {
	t.Parallel()
	store := newFakeStore()
	sw := &fakeSwitch{up: false} // switch link is down
	agentID := uuid.Must(uuid.NewV7())
	store.profiles[agentID] = Profile{AgentID: agentID, CallcenterName: "agent-1001", ExtensionNumber: "1001"}
	svc := NewService(store, sw, &fakePublisher{})

	if _, err := svc.Login(context.Background(), agentID); err != nil {
		t.Fatalf("Login() error = %v, want sign-in to succeed with the switch down", err)
	}
	if len(sw.commands) != 0 {
		t.Errorf("commands were sent to a down switch: %v", sw.commands)
	}
}

func TestSyncSwitchRebuildsAfterReconnect(t *testing.T) {
	t.Parallel()
	svc, _, sw, _, agentID := newTestService(t)
	ctx := context.Background()

	if _, err := svc.Login(ctx, agentID); err != nil {
		t.Fatal(err)
	}
	sw.mu.Lock()
	sw.commands = nil // the switch restarted and forgot everything
	sw.mu.Unlock()

	svc.SyncSwitch(ctx)
	if !sw.seen("agent add agent-1001") || !sw.seen("contact agent-1001 1001") {
		t.Errorf("presence was not rebuilt on the switch: %v", sw.commands)
	}
}

func TestUnknownAgentIsRejected(t *testing.T) {
	t.Parallel()
	svc, _, _, _, _ := newTestService(t)
	if _, err := svc.Login(context.Background(), uuid.Must(uuid.NewV7())); !errors.Is(err, ErrUnknownAgent) {
		t.Errorf("Login() error = %v, want ErrUnknownAgent", err)
	}
}

// Every one of the switch's own protections against an unanswered phone ships
// disabled, and the queue's behaviour when they are is the failure this
// campaign kept meeting: calls delivered to a handset nobody is holding, each
// ringing to timeout before the next attempt, and a refusing phone retried
// with no pause at all.
func TestAnAgentTheSwitchLearnsAboutComesWithItsRoutingGuards(t *testing.T) {
	t.Parallel()
	svc, _, sw, _, agentID := newTestService(t)

	if _, err := svc.Login(t.Context(), agentID); err != nil {
		t.Fatalf("login: %v", err)
	}

	for _, want := range []string{
		"max_no_answer agent-1001 2",
		"no_answer_delay_time agent-1001 60",
		"reject_delay_time agent-1001 60",
		"busy_delay_time agent-1001 60",
	} {
		if !sw.seen(want) {
			t.Errorf("the switch was never told %q; without it the queue keeps "+
				"offering to a phone that is not being answered", want)
		}
	}
}

// The switch benches an agent by setting them On Break, and so do we. Both
// arrive here as the same notification, so what separates them is what this
// service already believes about the agent.
func TestBeingBenchedByTheSwitchIsReadAgainstWhatWeAlreadyKnow(t *testing.T) {
	t.Parallel()
	t.Run("a ready agent at a working phone is taken out of routing", func(t *testing.T) {
		t.Parallel()
		svc, _, _, pub, agentID := newTestService(t)
		if _, err := svc.Login(t.Context(), agentID); err != nil {
			t.Fatalf("login: %v", err)
		}
		svc.ObserveDevice(t.Context(), "1001", SignalRegistered)
		if _, err := svc.Ready(t.Context(), agentID); err != nil {
			t.Fatalf("ready: %v", err)
		}

		got, err := svc.RingNoAnswer(t.Context(), agentID)
		if err != nil {
			t.Fatalf("ring-no-answer: %v", err)
		}
		if got.CurrentState() != StateNotReady || got.Reason != ReasonSystem {
			t.Errorf("presence = %s/%s, want NOT_READY/SYSTEM — a phone that is not "+
				"being answered has to stop absorbing the queue",
				got.CurrentState(), got.Reason)
		}
		if !hasType(pub.types(), events.TypeAgentNotReady) {
			t.Error("nothing was published; the agent's own screen would not say why " +
				"they stopped receiving calls")
		}
	})

	t.Run("our own mirror echoing back changes nothing", func(t *testing.T) {
		t.Parallel()
		svc, _, _, _, agentID := newTestService(t)
		if _, err := svc.Login(t.Context(), agentID); err != nil {
			t.Fatalf("login: %v", err)
		}
		svc.ObserveDevice(t.Context(), "1001", SignalRegistered)
		if _, err := svc.Ready(t.Context(), agentID); err != nil {
			t.Fatalf("ready: %v", err)
		}
		if _, err := svc.RingNoAnswer(t.Context(), agentID); err != nil {
			t.Fatalf("first: %v", err)
		}
		before := presenceOf(t, svc, agentID)

		// The transition mirrors On Break down to the switch, which announces
		// it back. Reading that as a second missed call would restart the
		// clock on an agent who is already benched.
		if _, err := svc.RingNoAnswer(t.Context(), agentID); err != nil {
			t.Fatalf("echo: %v", err)
		}
		if got := presenceOf(t, svc, agentID); got.EnteredAt != before.EnteredAt {
			t.Error("the echo was taken for a fresh miss and moved the agent again")
		}
	})

	// The premise moved with the zero-config phone: a lost registration now
	// takes the agent out of routing itself, under its own reason. What has
	// not moved is that the On Break it mirrors must not come back as a missed
	// call — that would restamp the reason as SYSTEM and blame the agent for a
	// phone that went away on its own.
	t.Run("a lost phone is not an ignored call", func(t *testing.T) {
		t.Parallel()
		svc, _, _, _, agentID := newTestService(t)
		svc.ObserveDevice(t.Context(), "1001", SignalRegistered)
		if _, err := svc.Login(t.Context(), agentID); err != nil {
			t.Fatalf("login: %v", err)
		}
		if _, err := svc.Ready(t.Context(), agentID); err != nil {
			t.Fatalf("ready: %v", err)
		}
		svc.ObserveDevice(t.Context(), "1001", SignalUnregistered)

		got, err := svc.RingNoAnswer(t.Context(), agentID)
		if err != nil {
			t.Fatalf("ring-no-answer: %v", err)
		}
		if got.CurrentState() != StateNotReady || got.Reason != ReasonDeviceLost {
			t.Errorf("presence = %s/%s, want NOT_READY/DEVICE_LOST — the On Break "+
				"we mirrored for a phone that went away was read back as the agent "+
				"ignoring a call", got.CurrentState(), got.Reason)
		}
	})
}

func hasType(types []events.Type, want events.Type) bool {
	for _, t := range types {
		if t == want {
			return true
		}
	}
	return false
}

// The phone is a fact the presence carries and every agent event states: a
// cockpit that has to know whether the extension it shows can actually ring
// reads it from the event it already has, not from a second request.
func TestEveryAgentEventStatesWhetherThePhoneIsRegistered(t *testing.T) {
	t.Parallel()
	svc, _, _, pub, agentID := newTestService(t)
	ctx := context.Background()

	// What the switch's sofia::register reaches this service as.
	svc.ObserveDevice(ctx, "1001", SignalRegistered)
	// Registration is a fact about the phone: known before anybody signs in.
	if isRegistered, isInService, isKnown := deviceAt(t, svc, "1001"); !isRegistered || !isInService || !isKnown {
		t.Errorf("DeviceAtExtension = %v/%v/%v before the agent signed in, want a "+
			"known registered phone in service", isRegistered, isInService, isKnown)
	}

	if _, err := svc.Login(ctx, agentID); err != nil {
		t.Fatal(err)
	}
	if isRegistered, isInService, _ := deviceAt(t, svc, "1001"); !isRegistered || !isInService {
		t.Errorf("DeviceAtExtension = %v/%v after sign-in, want a registered phone in service",
			isRegistered, isInService)
	}

	payload := pub.lastPayload(t)
	if payload["isDeviceRegistered"] != true {
		t.Errorf("isDeviceRegistered = %v, want true", payload["isDeviceRegistered"])
	}
	if payload["deviceAccount"] != "1001" {
		t.Errorf("deviceAccount = %v, want the extension the registration is held for",
			payload["deviceAccount"])
	}

	// And null rather than absent when there is none: a screen cannot tell an
	// omitted key from "the switch holds no phone for them".
	svc.ObserveDevice(ctx, "1001", SignalUnregistered)
	payload = pub.lastPayload(t)
	if payload["isDeviceRegistered"] != false {
		t.Errorf("isDeviceRegistered = %v, want false", payload["isDeviceRegistered"])
	}
	account, present := payload["deviceAccount"]
	if !present || account != nil {
		t.Errorf("deviceAccount = %v (present=%v), want an explicit null", account, present)
	}
}

// READY is refused outright when the switch holds no registration, and the
// refusal changes nothing: no row is written, no event is published, and the
// agent stays exactly where they were.
func TestReadyIsRefusedWithoutAPhoneAndChangesNothing(t *testing.T) {
	t.Parallel()
	svc, store, sw, pub, agentID := newTestService(t)
	ctx := context.Background()

	if _, err := svc.Login(ctx, agentID); err != nil {
		t.Fatal(err)
	}
	before := presenceOf(t, svc, agentID)
	told := len(pub.types())
	store.mu.Lock()
	logs := store.logs
	store.mu.Unlock()

	if _, err := svc.Ready(ctx, agentID); !errors.Is(err, ErrDeviceNotRegistered) {
		t.Fatalf("Ready() error = %v, want ErrDeviceNotRegistered", err)
	}
	if got := presenceOf(t, svc, agentID); got.CurrentState() != before.CurrentState() {
		t.Errorf("state = %s, want the agent left in %s", got.CurrentState(), before.CurrentState())
	}
	if saved, _ := store.LoadPresence(ctx, agentID); saved.CurrentState() != StateNotReady {
		t.Errorf("persisted state = %s, want NOT_READY", saved.CurrentState())
	}
	store.mu.Lock()
	wroteHistory := store.logs != logs
	store.mu.Unlock()
	if wroteHistory {
		t.Error("a state change was recorded in history although none happened")
	}
	if got := pub.types()[told:]; len(got) != 0 {
		t.Errorf("published %v, want nothing — no transition, no event", got)
	}
	if sw.seen("status agent-1001 Available") {
		t.Error("the switch was told the agent is available at a phone that is not there")
	}

	// The phone arrives and the same request is accepted.
	svc.ObserveDevice(ctx, "1001", SignalRegistered)
	p, err := svc.Ready(ctx, agentID)
	if err != nil {
		t.Fatalf("Ready() after the phone registered: %v", err)
	}
	if p.CurrentState() != StateReady {
		t.Errorf("state = %s, want READY", p.CurrentState())
	}
}

// A restart restores READY from the database and learns the phones back from
// the switch. An agent whose phone did not come back with it must not come
// back routable — the reconciliation runs before SyncSwitch, so the mirror
// that follows carries the corrected presence the first time.
//
// The caller runs the two in that order, and runs the release only when it
// actually read the registrations (cmd/aicc/wiring.go); here they are both
// run, which is the case where the read succeeded.
func TestReconnectReleasesAnAgentWhosePhoneDidNotComeBack(t *testing.T) {
	t.Parallel()
	t.Run("no registration: the agent is released and it is announced", func(t *testing.T) {
		t.Parallel()
		svc, store, sw, pub, agentID := newTestService(t)
		ctx := context.Background()
		store.presence[agentID] = Presence{
			State: StateReady, ExtensionNumber: "1001", EnteredAt: now,
		}
		if err := svc.Restore(ctx); err != nil {
			t.Fatal(err)
		}

		svc.ReleaseAgentsWithoutPhones(ctx)
		svc.SyncSwitch(ctx)

		got := presenceOf(t, svc, agentID)
		if got.CurrentState() != StateNotReady || got.Reason != ReasonDeviceLost {
			t.Errorf("presence = %s/%s, want NOT_READY/DEVICE_LOST — a restart "+
				"brought back a READY agent at a phone that is not there",
				got.CurrentState(), got.Reason)
		}
		notReady := 0
		for _, ty := range pub.types() {
			if ty == events.TypeAgentNotReady {
				notReady++
			}
		}
		if notReady != 1 {
			t.Errorf("published %d AGENT_NOT_READY, want exactly one", notReady)
		}
		if sw.seen("status agent-1001 Available") {
			t.Errorf("the switch was told Available at some point: %v", sw.commands)
		}
	})

	t.Run("the phone is there: nothing happens", func(t *testing.T) {
		t.Parallel()
		svc, store, sw, pub, agentID := newTestService(t)
		ctx := context.Background()
		store.presence[agentID] = Presence{
			State: StateReady, ExtensionNumber: "1001", EnteredAt: now,
		}
		// The quiet pass the caller runs first, which is what makes the
		// difference between the two halves of this test.
		noteDevice(t, svc, "1001", true, true)
		if err := svc.Restore(ctx); err != nil {
			t.Fatal(err)
		}

		svc.ReleaseAgentsWithoutPhones(ctx)
		svc.SyncSwitch(ctx)

		if got := presenceOf(t, svc, agentID); got.CurrentState() != StateReady {
			t.Errorf("state = %s, want READY left alone", got.CurrentState())
		}
		if got := pub.types(); len(got) != 0 {
			t.Errorf("published %v, want nothing — nothing changed", got)
		}
		if !sw.seen("status agent-1001 Available") {
			t.Errorf("the agent was not mirrored as available: %v", sw.commands)
		}
	})
}

// SyncSwitch is the mirror pass and nothing else. The release is a separate
// call because it is the half that is only truthful when the caller actually
// read the switch's registrations — a failed read leaves presence alone, and
// this is what makes "leave it alone" reachable.
func TestSyncSwitchAloneReleasesNobody(t *testing.T) {
	t.Parallel()
	svc, store, _, pub, agentID := newTestService(t)
	ctx := context.Background()
	store.presence[agentID] = Presence{
		State: StateReady, ExtensionNumber: "1001", EnteredAt: now,
	}
	if err := svc.Restore(ctx); err != nil {
		t.Fatal(err)
	}

	svc.SyncSwitch(ctx)

	if got := presenceOf(t, svc, agentID); got.CurrentState() != StateReady {
		t.Errorf("state = %s, want READY untouched — the mirror pass must not "+
			"sign anybody off on its own", got.CurrentState())
	}
	for _, ty := range pub.types() {
		if ty == events.TypeAgentNotReady {
			t.Errorf("published %v, want no sign-off from the mirror pass", pub.types())
			break
		}
	}
}

// The switch pauses an agent after a missed call and setting Available does
// not lift it (#51). An agent who chooses READY is ready now.
func TestChoosingReadyEndsTheSwitchHoldOffFromAMissedCall(t *testing.T) {
	t.Parallel()
	t.Run("a benched agent returning to READY is cleared after Available", func(t *testing.T) {
		t.Parallel()
		svc, _, sw, _, agentID := newTestService(t)
		ctx := t.Context()
		svc.ObserveDevice(ctx, "1001", SignalRegistered)
		if _, err := svc.Login(ctx, agentID); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.Ready(ctx, agentID); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.RingNoAnswer(ctx, agentID); err != nil {
			t.Fatal(err)
		}
		cleared := sw.count("holdoff_clear agent-1001")

		if _, err := svc.Ready(ctx, agentID); err != nil {
			t.Fatal(err)
		}
		if got := sw.count("holdoff_clear agent-1001"); got != cleared+1 {
			t.Fatalf("hold-off clears = %d, want %d: the agent would idle until the "+
				"switch's pause ran out", got, cleared+1)
		}
		if sw.lastIndex("holdoff_clear agent-1001") < sw.lastIndex("status agent-1001 Available") {
			t.Error("hold-off cleared before the Available mirror")
		}
	})

	t.Run("READY again is not a new decision", func(t *testing.T) {
		t.Parallel()
		svc, _, sw, _, agentID := newTestService(t)
		ctx := t.Context()
		svc.ObserveDevice(ctx, "1001", SignalRegistered)
		if _, err := svc.Login(ctx, agentID); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.Ready(ctx, agentID); err != nil {
			t.Fatal(err)
		}
		before := sw.count("holdoff_clear")
		if _, err := svc.Ready(ctx, agentID); err != nil {
			t.Fatal(err)
		}
		if got := sw.count("holdoff_clear"); got != before {
			t.Errorf("READY to READY cleared the hold-off %d more time(s)", got-before)
		}
	})

	t.Run("READY on an unreachable phone keeps the switch's pause", func(t *testing.T) {
		t.Parallel()
		svc, _, sw, _, agentID := newTestService(t)
		ctx := t.Context()
		svc.ObserveDevice(ctx, "1001", SignalRegistered)
		if _, err := svc.Login(ctx, agentID); err != nil {
			t.Fatal(err)
		}
		svc.ObserveDevice(ctx, "1001", SignalUnreachable)
		before := sw.count("holdoff_clear")

		p, err := svc.Ready(ctx, agentID)
		if err != nil {
			t.Fatal(err)
		}
		if p.CallcenterStatus() == "Available" {
			t.Fatal("an unreachable phone was mirrored Available")
		}
		if got := sw.count("holdoff_clear"); got != before {
			t.Errorf("READY on an unreachable phone cleared the hold-off %d time(s); "+
				"it still protects that phone when it comes back", got-before)
		}
	})

	t.Run("a phone that comes back keeps the switch's pause", func(t *testing.T) {
		t.Parallel()
		svc, _, sw, _, agentID := newTestService(t)
		ctx := t.Context()
		svc.ObserveDevice(ctx, "1001", SignalRegistered)
		if _, err := svc.Login(ctx, agentID); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.Ready(ctx, agentID); err != nil {
			t.Fatal(err)
		}
		before := sw.count("holdoff_clear")

		svc.ObserveDevice(ctx, "1001", SignalUnregistered)
		svc.ObserveDevice(ctx, "1001", SignalRegistered)

		if got := presenceOf(t, svc, agentID); got.CurrentState() != StateReady {
			t.Fatalf("state = %s, want READY restored by the returning phone", got.CurrentState())
		}
		if got := sw.count("holdoff_clear"); got != before {
			t.Errorf("a registration cleared the hold-off %d time(s); it still "+
				"protects a phone that bounces", got-before)
		}
	})
}

// An account with no agent identity has no phone bound to it, which is an
// answer and not a failure.
func TestNoPhoneIsBoundToAnAgentWhoDoesNotExist(t *testing.T) {
	t.Parallel()
	svc := NewService(newFakeStore(), &fakeSwitch{}, &fakePublisher{})
	if ext, err := svc.BoundExtensionFor(context.Background(), uuid.Must(uuid.NewV7())); ext != "" || err != nil {
		t.Errorf("BoundExtensionFor() = %q, %v, want none and no error", ext, err)
	}
}
