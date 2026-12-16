// SPDX-License-Identifier: Apache-2.0

package agents

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
)

// Store is the persistence this service needs. *queries.Queries satisfies it
// through a thin adapter, so the service can be tested without a database.
type Store interface {
	LoadPresence(ctx context.Context, agentID uuid.UUID) (Presence, error)
	SavePresence(ctx context.Context, agentID uuid.UUID, p Presence) error
	LogStateChange(ctx context.Context, agentID uuid.UUID, p Presence) error
	AgentProfile(ctx context.Context, agentID uuid.UUID) (Profile, error)
	Roster(ctx context.Context) ([]RosterEntry, error)
	// AgentBoundTo is the agent the configuration binds an extension to; ok is
	// false for an extension bound to nobody.
	AgentBoundTo(ctx context.Context, extensionNumber string) (agentID uuid.UUID, ok bool, err error)

	// Configuration, as administration edits it.
	CreateAgent(ctx context.Context, cfg AgentConfig) (AgentConfig, error)
	UpdateAgent(ctx context.Context, cfg AgentConfig) (AgentConfig, error)
	DeleteAgent(ctx context.Context, agentID uuid.UUID) error
}

// SwitchControl is the switch-side mirror of agent presence.
type SwitchControl interface {
	AddCallcenterAgent(name string) error
	DeleteCallcenterAgent(name string) error
	DeleteCallcenterTier(queue, agent string) error
	// CallcenterTiers reports the queues each switch agent staffs, so a delete
	// can remove the tiers before the agent itself.
	CallcenterTiers() (map[string][]string, error)
	// CallcenterAgents lists every agent the switch holds, so a reconnect can
	// remove the ones the database no longer knows.
	CallcenterAgents() ([]string, error)
	SetCallcenterAgentContact(name, extensionNumber string, autoAnswer bool) error
	SetCallcenterAgentStatus(name, status string) error
	SetCallcenterAgentWrapUp(name string, sec int) error
	// The routing guards. Left at their defaults the switch never benches an
	// unattended phone and retries a refusing one without pause; see
	// mirrorRouting for what each is for.
	SetCallcenterAgentMaxNoAnswer(name string, count int) error
	SetCallcenterAgentNoAnswerDelay(name string, sec int) error
	SetCallcenterAgentRejectDelay(name string, sec int) error
	SetCallcenterAgentBusyDelay(name string, sec int) error
	// ClearCallcenterAgentHoldOff ends the switch's pause after a refused
	// offer; see Ready for when that is right.
	ClearCallcenterAgentHoldOff(name string) error
	IsUp() bool
}

// Publisher receives agent events.
type Publisher interface {
	Publish(ctx context.Context, ev events.Event, scope events.Scope) events.Event
}

// Profile is the configuration behind one agent.
type Profile struct {
	AgentID uuid.UUID
	UserID  uuid.UUID
	// UserStatus is the status of the account behind this agent. Signing in
	// and issuing a phone credential both refuse a suspended account.
	UserStatus     string
	CallcenterName string
	DisplayName    string
	IsAutoAnswer   bool
	// ExtensionNumber is the phone this agent is bound to in configuration.
	// The binding is static: an agent signs in at their own extension and
	// nowhere else, so sign-in never asks which phone they are at.
	ExtensionNumber string
	// ExtensionID is the same binding by identity, which is what a
	// configuration edit is compared against.
	ExtensionID *uuid.UUID
}

// RosterEntry is one row of the agent roster, with presence resolved.
type RosterEntry struct {
	AgentID      uuid.UUID    `json:"agentId"`
	UserID       uuid.UUID    `json:"userId"`
	Username     string       `json:"username"`
	DisplayName  string       `json:"displayName"`
	State        State        `json:"state"`
	Reason       Reason       `json:"reason,omitempty"`
	Availability Availability `json:"availability"`
	Extension    string       `json:"extensionNumber,omitempty"`
	EnteredAt    time.Time    `json:"enteredAt"`
	WrapUpCallID *uuid.UUID   `json:"wrapUpCallId,omitempty"`
	IsOnCall     bool         `json:"isOnCall"`
	// CurrentCallID names the call while IsOnCall holds: a supervisor's
	// monitor request is made against it.
	CurrentCallID *uuid.UUID `json:"currentCallId,omitempty"`
	IsRegistered  bool       `json:"isRegistered"`

	// Configuration. Extension is the phone the agent is signed in at right
	// now; DefaultExtension is the one bound to them, which survives sign-out
	// and is what administration edits.
	CallcenterName         string     `json:"callcenterName"`
	IsAutoAnswer           bool       `json:"isAutoAnswer"`
	DefaultExtensionID     *uuid.UUID `json:"defaultExtensionId,omitempty"`
	DefaultExtensionNumber string     `json:"defaultExtensionNumber,omitempty"`
}

// AgentConfig is the configuration behind one agent, as administration edits
// it. Presence lives on RosterEntry; this is what is stored.
type AgentConfig struct {
	AgentID            uuid.UUID  `json:"agentId"`
	UserID             uuid.UUID  `json:"userId"`
	CallcenterName     string     `json:"callcenterName"`
	IsAutoAnswer       bool       `json:"isAutoAnswer"`
	DefaultExtensionID *uuid.UUID `json:"defaultExtensionId,omitempty"`
}

// Errors returned by the service.
var (
	ErrStorage        = errors.New("cannot record agent state")
	ErrExtensionInUse = errors.New("extension is already in use")
	ErrUnknownAgent   = errors.New("unknown agent")
	// ErrNoExtensionBound means configuration never gave this agent a phone,
	// so there is nothing for them to sign in at.
	ErrNoExtensionBound = errors.New("no extension bound to this agent")
	// ErrAgentSignedIn refuses an edit or delete that needs a signed-out agent:
	// the phone they are signed in at is the one they are bound to, and moving
	// the binding or removing the identity under them would leave the switch
	// and the product apart. The caller signs them out first.
	ErrAgentSignedIn = errors.New("the agent is signed in")
	// ErrAgentChanging refuses a sign-in or another exclusive edit while a
	// delete or rename is in flight for the same agent.
	ErrAgentChanging = errors.New("the agent is being changed; try again")
	// ErrValidation is a rejected configuration change.
	ErrValidation = errors.New("invalid agent configuration")
)

// Service owns agent presence.
//
// Staffing reconciles an agent's queue membership on the switch.
//
// Declared here rather than imported because the two packages are siblings:
// presence knows when an agent becomes addressable, staffing knows which
// queues they belong to, and neither needs the other's types to say so.
type Staffing interface {
	ReconcileAgentTiers(ctx context.Context, agentID uuid.UUID)
}

// Presence is written to the database inside the request that changes it:
// acknowledging a state change we could not record would tell an agent they
// are ready when nothing would route to them. The switch mirror is best
// effort by comparison - it is rebuilt on reconnect - so a switch that is down
// degrades an agent to unroutable rather than failing their sign-in.
type Service struct {
	store     Store
	switchCtl SwitchControl
	pub       Publisher

	// configMu serialises configuration writes and the reconnect sweep: an
	// agent's switch identity is addressed by callcenterName, so a name freed
	// by one write must not be mirrored by another before its old entry is
	// removed from the switch.
	configMu sync.Mutex

	mu sync.Mutex
	// live is the in-memory presence, authoritative for reads between writes.
	live map[uuid.UUID]*Presence
	// transitioning holds the agents whose delete or configuration write is in
	// flight. It is deliberately not a field of Presence: state rollbacks copy
	// Presence wholesale and must never restore or clear this marker.
	transitioning map[uuid.UUID]struct{}
	// devices maps extension number to its observed reachability.
	devices map[string]deviceState
	// announced is, per extension, the device state the last DEVICE_* event
	// told the agent's stream. It is deliberately not devices: the reconnect
	// sweep writes devices quietly (NoteDevice) before it announces, so
	// comparing against devices would silence the sweep for exactly the phones
	// that changed while the link was down. It moves only when an event is
	// published, and an extension bound to nobody has no entry.
	announced map[string]deviceState
	// lastWrapUpCall is the call each agent most recently began after-call
	// work for. It outlives the wrap-up window on purpose: an agent whose
	// timer ran out while they were still typing the note has not lost the
	// right to file it, and the call it belongs to is this one until the
	// next wrap-up begins.
	lastWrapUpCall map[uuid.UUID]uuid.UUID

	now func() time.Time

	// staffing is optional: without it presence still mirrors, and an agent
	// staffed while signed out simply stays unroutable until the next
	// reconnect — which is the behaviour this field exists to remove.
	staffing Staffing
	// wrapUps is where the record of after-call work is opened.
	wrapUps WrapUpLedger
	// drafter writes the AI draft once the record is open. Nil is no drafting.
	drafter WrapUpDrafter
}

// AttachStaffing points agent registration at queue reconciliation.
func (s *Service) AttachStaffing(st Staffing) { s.staffing = st }

// WrapUpLedger opens the record an agent's after-call work fills in.
//
// A port rather than the ledger itself, and for the same reason Staffing is
// one: this service knows when after-call work begins and nothing about how a
// call is recorded. Nil leaves the record unopened, which is honest — a
// deployment with no ledger has nowhere to put it.
type WrapUpLedger interface {
	OpenWrapUp(ctx context.Context, callID, agentID uuid.UUID) error
}

// WrapUpDrafter starts the job that drafts a wrap-up with AI. DraftWrapUp
// returns at once: the job runs on its own goroutine, and after-call work never
// waits for it. partyID is the agent leg that just ended, uuid.Nil when the
// caller does not know it.
type WrapUpDrafter interface {
	DraftWrapUp(callID, agentID, partyID uuid.UUID)
}

// AttachDrafter points the opening of a wrap-up at the draft job. Without one,
// after-call work is exactly what it always was.
func (s *Service) AttachDrafter(d WrapUpDrafter) { s.drafter = d }

// AttachWrapUps points the beginning of after-call work at the ledger, so a
// finished call always has a record — with the defaults the platform would
// file on the agent's behalf — before the agent has touched anything.
func (s *Service) AttachWrapUps(l WrapUpLedger) { s.wrapUps = l }

type deviceState struct {
	isRegistered bool
	isInService  bool
}

// NewService builds a Service.
func NewService(store Store, switchCtl SwitchControl, pub Publisher) *Service {
	return &Service{
		store:          store,
		switchCtl:      switchCtl,
		pub:            pub,
		live:           make(map[uuid.UUID]*Presence),
		transitioning:  make(map[uuid.UUID]struct{}),
		devices:        make(map[string]deviceState),
		announced:      make(map[string]deviceState),
		lastWrapUpCall: make(map[uuid.UUID]uuid.UUID),
		now:            func() time.Time { return time.Now().UTC() },
	}
}

// loginRollbackTimeout bounds the presence revert that undoes a sign-in when
// the post-write account read refuses it.
const loginRollbackTimeout = 5 * time.Second

// Login signs an agent in at the extension bound to them. There is no other
// phone to sign in at: the binding is configuration, and the phone side only
// ever issues a credential for it.
func (s *Service) Login(ctx context.Context, agentID uuid.UUID) (Presence, error) {
	profile, err := s.store.AgentProfile(ctx, agentID)
	if err != nil {
		if errors.Is(err, ErrUnknownAgent) {
			return Presence{}, fmt.Errorf("%w: %w", ErrUnknownAgent, err)
		}
		if errors.Is(err, ErrStorage) {
			return Presence{}, err
		}
		// Anything else is a failure to read the profile, not proof that the
		// agent does not exist: refuse rather than guessing the agent away.
		return Presence{}, fmt.Errorf("%w: %w", ErrStorage, err)
	}
	if profile.UserStatus == auth.StatusSuspended {
		return Presence{}, auth.ErrUserSuspended
	}

	extensionNumber := profile.ExtensionNumber
	if extensionNumber == "" {
		return Presence{}, ErrNoExtensionBound
	}

	s.mu.Lock()
	if _, busy := s.transitioning[agentID]; busy {
		s.mu.Unlock()
		return Presence{}, ErrAgentChanging
	}
	if holder, busy := s.extensionHolderLocked(extensionNumber); busy && holder != agentID {
		s.mu.Unlock()
		return Presence{}, ErrExtensionInUse
	}
	p := s.presenceLocked(agentID)
	before := *p
	if err := p.Login(extensionNumber, s.now()); err != nil {
		s.mu.Unlock()
		return before, err
	}
	// Hold this agent's transition from the locked sign-in through the mirror:
	// a delete or rename must still see the sign-in in flight; once the mirror
	// returns, clearing it lets a later logout and delete remove the agent
	// without a delayed add landing afterwards.
	s.transitioning[agentID] = struct{}{}
	// The switch already told us about this phone, either through a live
	// registration event or through the reconciliation on connect. Without
	// this an agent signing in at a perfectly good phone reads as
	// unreachable until the phone happens to re-register.
	s.applyDeviceLocked(p)
	snapshot := *p
	dev := s.devices[profile.ExtensionNumber]
	s.mu.Unlock()
	defer s.endAgentWrite(agentID)

	if err := s.persist(ctx, agentID, snapshot); err != nil {
		s.rollbackPresence(agentID, before)
		return before, err
	}

	// Re-read after presence is written: a suspension can commit between the
	// read above and the write, and the suspension path signs the agent out
	// after committing. Seeing SUSPENDED here removes what we just wrote;
	// seeing ACTIVE here means that sign-out follows and overwrites it.
	// The same read catches a rename or delete that committed between the
	// first profile read and taking the lock below the transition marker.
	after, err := s.store.AgentProfile(ctx, agentID)
	if err != nil {
		err = agentProfileError(err)
	} else if after.UserStatus == auth.StatusSuspended {
		err = auth.ErrUserSuspended
	} else if !sameLoginProfile(profile, after) {
		err = ErrAgentChanging
	}
	if err != nil {
		reverted := before
		// The reverted row is a new history interval beginning now. Keeping
		// the old EnteredAt would close the refused sign-in before it started
		// and open an overlapping LOGGED_OUT interval in the past.
		reverted.EnteredAt = s.now()
		s.mu.Lock()
		*s.presenceLocked(agentID) = reverted
		s.mu.Unlock()
		// The undo outlives the client: if the request context was cancelled
		// after the write, reverting on it would fail and leave the database
		// saying NOT_READY while memory says LOGGED_OUT. WithoutCancel keeps
		// the trace values; the timeout bounds a dead database.
		undoCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), loginRollbackTimeout)
		persistErr := s.persist(undoCtx, agentID, reverted)
		cancel()
		if persistErr != nil {
			slog.WarnContext(ctx, "could not roll back sign-in after account status changed",
				"agentId", agentID, "error", persistErr)
		}
		if errors.Is(err, auth.ErrUserSuspended) {
			return reverted, auth.ErrUserSuspended
		}
		if errors.Is(err, ErrAgentChanging) || errors.Is(err, ErrUnknownAgent) || errors.Is(err, ErrStorage) {
			return reverted, err
		}
		return reverted, fmt.Errorf("%w: %w", ErrStorage, err)
	}

	// Registering with the switch is what makes the agent addressable at all,
	// so it happens on sign-in rather than on first ready.
	s.mirrorRegistration(profile, snapshot)
	s.publish(ctx, events.TypeAgentLoggedIn, profile, snapshot, dev)
	return snapshot, nil
}

// agentProfileError keeps a missing row distinct from a store failure.
func agentProfileError(err error) error {
	if errors.Is(err, ErrUnknownAgent) || errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: %w", ErrUnknownAgent, err)
	}
	return fmt.Errorf("%w: %w", ErrStorage, err)
}

// rollbackPresence restores one presence after a failed Login write or a
// profile change; the transition marker lives on Service, not here.
func (s *Service) rollbackPresence(agentID uuid.UUID, before Presence) {
	s.mu.Lock()
	*s.presenceLocked(agentID) = before
	s.mu.Unlock()
}

// sameLoginProfile reports whether the profile a sign-in started with is
// still the one configuration holds after it checked in.
func sameLoginProfile(a, b Profile) bool {
	return a.AgentID == b.AgentID &&
		a.UserID == b.UserID &&
		a.CallcenterName == b.CallcenterName &&
		a.DisplayName == b.DisplayName &&
		a.IsAutoAnswer == b.IsAutoAnswer &&
		a.ExtensionNumber == b.ExtensionNumber &&
		sameExtension(a.ExtensionID, b.ExtensionID)
}

// Logout signs an agent out. Whatever call they last wrapped up is forgotten
// with the session: the next sign-in starts with nothing to file.
func (s *Service) Logout(ctx context.Context, agentID uuid.UUID) (Presence, error) {
	p, err := s.change(ctx, agentID, events.TypeAgentLoggedOut, func(p *Presence) error {
		return p.Logout(s.now())
	})
	if err == nil {
		s.mu.Lock()
		delete(s.lastWrapUpCall, agentID)
		s.mu.Unlock()
	}
	return p, err
}

// Ready makes an agent routable.
//
// Choosing READY also ends the switch's hold-off from an earlier refusal. The
// switch pauses an agent for noAnswerDelaySec after a missed call, and setting
// the status back to Available does not lift it, so an agent who was benched
// for a missed call and came back stood idle for up to a minute while a caller
// waited (#51). Whoever asks for READY is ready now, so the pause goes with it.
//
// Only a move into READY does this. READY again is not a new decision, and the
// registration paths (restoreForReturnedDevice, mirrorRegistration) never
// reach here on purpose: the pause still protects a phone that bounces, which
// is exactly the case the bench declines.
func (s *Service) Ready(ctx context.Context, agentID uuid.UUID) (Presence, error) {
	var wasReady bool
	p, err := s.change(ctx, agentID, events.TypeAgentReady, func(p *Presence) error {
		wasReady = p.CurrentState() == StateReady
		return p.Ready(s.now())
	})
	// A phone out of service leaves a READY agent On Break at the switch; the
	// pause stays for when that phone comes back.
	if err != nil || wasReady || p.CallcenterStatus() != "Available" {
		return p, err
	}
	s.clearHoldOff(agentID)
	return p, nil
}

// clearHoldOff is the switch call behind Ready. It runs after the Available
// mirror, because that status write is what makes the agent dispatchable, and
// outside the presence lock like every other switch call.
func (s *Service) clearHoldOff(agentID uuid.UUID) {
	if s.switchCtl == nil || !s.switchCtl.IsUp() {
		return
	}
	name := s.CallcenterNameFor(context.Background(), agentID)
	if name == "" {
		return
	}
	if err := s.switchCtl.ClearCallcenterAgentHoldOff(name); err != nil {
		slog.Warn("callcenter hold-off not cleared", "agent", name, "error", err)
	}
}

// NotReady takes an agent out of routing.
func (s *Service) NotReady(ctx context.Context, agentID uuid.UUID, reason Reason) (Presence, error) {
	return s.change(ctx, agentID, events.TypeAgentNotReady, func(p *Presence) error {
		return p.NotReady(reason, s.now())
	})
}

// StartWrapUp begins after-call work for a call the agent just finished.
//
// It ends when the agent files it and at no other time. Nothing here schedules
// a release: the switch mirror takes them out of routing for as long as they
// are in it, which is what "do not deliver new calls during after-call work"
// means, and a timer that let go early would deliver one to somebody still
// writing up the last.
func (s *Service) StartWrapUp(ctx context.Context, agentID, callID uuid.UUID) (Presence, error) {
	return s.startWrapUp(ctx, agentID, callID, uuid.Nil)
}

// startWrapUp is StartWrapUp for a caller that knows which party was the
// agent's leg; the draft job reads that leg's transcript through it.
func (s *Service) startWrapUp(ctx context.Context, agentID, callID, partyID uuid.UUID) (Presence, error) {
	if callID != uuid.Nil {
		s.mu.Lock()
		s.lastWrapUpCall[agentID] = callID
		s.mu.Unlock()
	}

	p, err := s.change(ctx, agentID, events.TypeAgentNotReady, func(p *Presence) error {
		return p.StartWrapUp(callID, s.now())
	})
	if err != nil || callID == uuid.Nil || s.wrapUps == nil {
		return p, err
	}

	// The record is opened here rather than when the agent presses Done, so a
	// finished call always has one: a call nobody wrapped up is then a record
	// standing on its defaults, which is a fact a report can read, instead of
	// an absence that means both that and "still being typed".
	//
	// A failure does not fail the presence change: after-call work has begun
	// either way, and an agent held out of routing with no row is recoverable
	// — the confirmation creates one.
	if err := s.wrapUps.OpenWrapUp(ctx, callID, agentID); err != nil {
		slog.ErrorContext(ctx, "after-call record not opened",
			"agentId", agentID, "callId", callID, "error", err)
		return p, nil
	}
	// The draft is written onto the record just opened, so it starts only when
	// there is one. Fire and forget: nothing here waits for it.
	if s.drafter != nil {
		s.drafter.DraftWrapUp(callID, agentID, partyID)
	}
	return p, nil
}

// BeginAfterCallWork starts an agent's wrap-up for a call whose agent leg has
// just ended.
//
// The fire-and-forget form of StartWrapUp, for the switch path: a call is over
// whether or not presence could be recorded, and there is nobody on that path
// to hand a failure to. An agent who is not signed in — the leg outlived their
// session — is not an error either, which is why this reports nothing.
func (s *Service) BeginAfterCallWork(ctx context.Context, agentID, callID, partyID uuid.UUID) {
	if _, err := s.startWrapUp(ctx, agentID, callID, partyID); err != nil {
		slog.WarnContext(ctx, "after-call work not started",
			"agentId", agentID, "callId", callID, "error", err)
	}
}

// WrapUpCall reports the call the agent most recently began after-call work
// for. It stays addressable after they have moved on, so a filing made late
// still lands on the right call; it is forgotten at sign-out.
func (s *Service) WrapUpCall(agentID uuid.UUID) (uuid.UUID, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id, ok := s.lastWrapUpCall[agentID]; ok {
		return id, true
	}
	// After a restart the memory is empty, but a wrap-up that was under way
	// was persisted with its call.
	if p := s.presenceLocked(agentID); p.WrapUpCallID != nil {
		return *p.WrapUpCallID, true
	}
	return uuid.Nil, false
}

// EndWrapUp returns an agent to READY if they are still in after-call work.
// An agent whose window already expired, or who chose something else in the
// meantime, is left exactly where they are: the filing they just made is what
// mattered, and their presence is not to be second-guessed by it.
//
// An agent whose phone went away while they were writing up the call ends the
// wrap-up in NOT_READY(DEVICE_LOST) instead of being refused. The gate on
// READY holds either way — they do not become routable without a phone — but
// the filing has already been recorded by the time this runs, and answering it
// with an error would leave the agent looking at a rejection for work that was
// accepted, still held in a wrap-up that is over.
func (s *Service) EndWrapUp(ctx context.Context, agentID uuid.UUID) (Presence, error) {
	s.mu.Lock()
	p := s.presenceLocked(agentID)
	inWrapUp, isRegistered := p.IsInWrapUp(), p.IsRegistered
	s.mu.Unlock()
	if !inWrapUp {
		return s.Presence(agentID), nil
	}
	if !isRegistered {
		return s.NotReady(ctx, agentID, ReasonDeviceLost)
	}
	return s.Ready(ctx, agentID)
}

// BenchForNoAnswer is RingNoAnswer for the switch path, which has nothing to
// do with a refusal and nowhere to report one: by the time this arrives the
// queue has already stopped offering to the agent.
func (s *Service) BenchForNoAnswer(ctx context.Context, agentID uuid.UUID) {
	if _, err := s.RingNoAnswer(ctx, agentID); err != nil {
		slog.WarnContext(ctx, "could not bench an agent the switch stopped offering to",
			"agentId", agentID, "error", err)
	}
}

// RingNoAnswer takes an agent out of routing after they ignored a call.
//
// Two guards, and both are about what the switch's notification can and cannot
// mean. The switch benches an agent by setting them On Break, and so do we —
// this service mirrors its own presence with the same word — so the
// notification arrives for both, and the difference has to be read from what
// we already know about the agent.
//
// Still READY: an agent who is already not taking calls has nothing to change,
// which is also what stops our own mirror write from echoing back in here as a
// fresh missed call.
//
// Reachable: ringing out is something only a working phone can do. A READY
// agent whose phone has gone unreachable is mirrored to the switch as On Break
// on purpose (C28) — losing a phone says nothing about their intent — and
// reading that back as "they ignored a call" would take their READY away for
// a reason that was never theirs.
func (s *Service) RingNoAnswer(ctx context.Context, agentID uuid.UUID) (Presence, error) {
	current := s.Presence(agentID)
	if current.CurrentState() != StateReady || !current.IsRegistered || !current.IsDeviceInService {
		// Said out loud, because declining silently is indistinguishable from
		// never having been called: the first live run of this produced
		// fifteen notifications, no transition and no error, and the log had
		// nothing to say which of the three reasons it was.
		slog.InfoContext(ctx, "not benching an agent the switch stopped offering to",
			"agentId", agentID, "state", current.CurrentState(),
			"isRegistered", current.IsRegistered,
			"isDeviceInService", current.IsDeviceInService)
		return current, nil
	}
	return s.change(ctx, agentID, events.TypeAgentNotReady, func(p *Presence) error {
		return p.RingNoAnswer(s.now())
	})
}

// SetOnCall records that an agent is on a call, which outranks their presence
// when the roster is read, and which call it is, which is what the roster
// hands a supervisor who wants to listen in.
func (s *Service) SetOnCall(ctx context.Context, agentID uuid.UUID, onCall bool, callID uuid.UUID) {
	s.mu.Lock()
	p := s.presenceLocked(agentID)
	if p.IsOnCall == onCall {
		s.mu.Unlock()
		return
	}
	p.IsOnCall = onCall
	p.CurrentCallID = nil
	if onCall && callID != uuid.Nil {
		id := callID
		p.CurrentCallID = &id
	}
	snapshot := *p
	s.mu.Unlock()

	if profile, err := s.store.AgentProfile(ctx, agentID); err == nil {
		s.mu.Lock()
		dev := s.devices[profile.ExtensionNumber]
		s.mu.Unlock()
		s.publish(ctx, events.TypeAgentAvailability, profile, snapshot, dev)
	}
}

// DeviceSignal is what the switch just said about a phone.
//
// A phone lives on two independent axes — whether it holds a SIP registration,
// and whether the registration still answers the switch's OPTIONS ping — and
// each of the four transitions is its own signal. Which one arrived is
// something only the caller knows: by the time it reaches state it is a pair
// of booleans, and two different transitions can produce the same pair.
type DeviceSignal string

const (
	// SignalRegistered is a REGISTER: the phone is here.
	SignalRegistered DeviceSignal = "REGISTERED"
	// SignalUnregistered is the registration going away, whether the phone
	// said so (REGISTER with Expires: 0) or simply let it lapse. A browser tab
	// that is killed never says goodbye, so the lapse is the common one.
	SignalUnregistered DeviceSignal = "UNREGISTERED"
	// SignalReachable is the OPTIONS ping answered.
	SignalReachable DeviceSignal = "REACHABLE"
	// SignalUnreachable is the switch giving up on the ping. How many
	// timeouts that takes is the switch's decision and it has already made it
	// by the time this arrives — counting again here would be a second
	// opinion nobody asked for, and one that could disagree.
	SignalUnreachable DeviceSignal = "UNREACHABLE"
)

// state is what the signal means for the pair of booleans presence keeps.
//
// Reachability implies registration: only a registered phone is pinged at all,
// which is exactly why UNREACHABLE is not UNREGISTERED. A phone that has just
// registered is taken to be reachable until a ping says otherwise — the
// alternative is starting every phone off as broken.
func (d DeviceSignal) state() (isRegistered, isInService bool) {
	switch d {
	case SignalRegistered, SignalReachable:
		return true, true
	case SignalUnreachable:
		return true, false
	default:
		return false, false
	}
}

func (d DeviceSignal) eventType() events.Type {
	switch d {
	case SignalRegistered:
		return events.TypeDeviceRegistered
	case SignalReachable:
		return events.TypeDeviceReachable
	case SignalUnreachable:
		return events.TypeDeviceUnreachable
	default:
		return events.TypeDeviceUnregistered
	}
}

// ObserveDevice records what the switch reports about a phone.
//
// A registered phone that stops answering keepalives is the agent-side failure
// that matters most: a crashed browser tab looks exactly like a working one,
// so an agent can sit in ready while every call to them fails.
// NoteDevice records what the switch says about a phone without telling the
// switch anything back.
//
// For the pass that runs before presence is mirrored on connect. Presence is
// restored from the database with the phones unknown, and unknown reads as
// unreachable, so an agent who is perfectly fine computes as On Break — and
// mirroring that is not merely wrong for a moment. Measured on 2026-08-23: the
// queue had already begun offering a caller to that agent, the mirror set them
// On Break mid-delivery, the offer died, and although the application put it
// right sixty milliseconds later the queue then waited out its no-answer delay
// before trying again. The caller paid eighty seconds for it.
//
// So the phones are learned first and quietly, and the mirror that follows
// carries the truth the first time.
func (s *Service) NoteDevice(extensionNumber string, isRegistered, isInService bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.devices[extensionNumber] = deviceState{isRegistered: isRegistered, isInService: isInService}
	for _, p := range s.live {
		if p.ExtensionNumber == extensionNumber && !p.IsLoggedOut() {
			p.IsRegistered, p.IsDeviceInService = isRegistered, isInService
			return
		}
	}
}

func (s *Service) ObserveDevice(ctx context.Context, extensionNumber string, signal DeviceSignal) {
	isRegistered, isInService := signal.state()
	dev := deviceState{isRegistered: isRegistered, isInService: isInService}

	s.mu.Lock()
	s.devices[extensionNumber] = dev

	var (
		agentID  uuid.UUID
		snapshot Presence
		found    bool
	)
	for id, p := range s.live {
		if p.ExtensionNumber == extensionNumber && !p.IsLoggedOut() {
			p.IsRegistered = isRegistered
			p.IsDeviceInService = isInService
			agentID, snapshot, found = id, *p, true
			break
		}
	}
	s.mu.Unlock()

	if !found {
		s.announceToSignedOutAgent(ctx, extensionNumber, signal, dev)
		return
	}
	profile, err := s.store.AgentProfile(ctx, agentID)
	if err != nil {
		return
	}

	// Tell the switch. Knowing a phone is gone is worth nothing while
	// mod_callcenter still believes it can ring: the queue keeps choosing that
	// agent, every call rings out to timeout, and the wallboard shows somebody
	// online who never answers.
	s.mirrorStatus(profile, snapshot)

	// The event is the signal. It used to be derived from the resulting pair
	// of booleans instead, which cannot tell the axes apart: a phone that
	// registered and a phone that came back from being unreachable both
	// compute to (true, true), so both were announced as DEVICE_IN_SERVICE and
	// DEVICE_REGISTERED had no producer at all. Worse in the other direction —
	// a registered phone that stopped answering computes to (true, false) and
	// was announced as DEVICE_UNREGISTERED, a claim about the other axis that
	// was simply untrue. The caller knows which signal arrived; it says so.
	//
	// The payload carries the signal's own state, so a DEVICE_REGISTERED can
	// never say the phone is not registered, whatever arrives next.
	if s.claimAnnouncement(extensionNumber, dev) {
		s.publish(ctx, signal.eventType(), profile, snapshot, dev)
	}

	// Cause, then consequence. The phone going away is what the switch said;
	// the agent leaving READY is what this service did about it, and the two
	// are separate facts a subscriber wants in that order. The same ordering
	// on the way back: the phone returning, then the agent returning with it.
	switch signal {
	case SignalUnregistered:
		s.releaseForLostDevice(ctx, agentID)
	case SignalRegistered:
		s.restoreForReturnedDevice(ctx, agentID)
	}
}

// claimAnnouncement reports whether a device state differs from what the last
// DEVICE_* event for the extension told the stream, and if so records it as
// told. A REGISTER refresh of a phone that is already registered, or a sweep's
// REACHABLE for one already reachable, claims nothing. The caller publishes
// right after a true answer and nowhere else, which is what keeps the baseline
// to what was actually published.
func (s *Service) claimAnnouncement(extensionNumber string, dev deviceState) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if last, ok := s.announced[extensionNumber]; ok && last == dev {
		return false
	}
	s.announced[extensionNumber] = dev
	return true
}

// announceToSignedOutAgent tells the agent bound to an extension that their
// phone changed, when nobody is signed in there.
//
// An agent who has not signed in still has a phone, and a cockpit that shows
// it should hear when it registers. This only publishes: the agent is signed
// out, so there is no routing to withdraw or restore, nothing for the switch
// mirror to say, and no presence to change. An extension bound to nobody
// reaches no agent and keeps no baseline.
func (s *Service) announceToSignedOutAgent(ctx context.Context, extensionNumber string, signal DeviceSignal, dev deviceState) {
	if extensionNumber == "" {
		return
	}
	agentID, ok, err := s.store.AgentBoundTo(ctx, extensionNumber)
	if err != nil || !ok {
		return
	}
	profile, err := s.store.AgentProfile(ctx, agentID)
	if err != nil {
		return
	}

	s.mu.Lock()
	p := *s.presenceLocked(agentID)
	s.mu.Unlock()
	// Signed in, and so not through this path: either at this very extension,
	// racing the lookup above (their sign-in carries the device state itself),
	// or somewhere else, which the restore at startup no longer permits.
	if !p.IsLoggedOut() {
		return
	}
	if s.claimAnnouncement(extensionNumber, dev) {
		s.publish(ctx, signal.eventType(), profile, p, dev)
	}
}

// releaseForLostDevice takes a READY agent out of routing because the switch
// no longer holds a registration for their phone.
//
// READY used to survive a lost registration on the grounds that losing a phone
// says nothing about the agent's intent, and the switch mirror alone kept the
// queue from delivering to it. That left an agent reading READY on their own
// screen with nothing able to reach them, and no word anywhere saying why. The
// intent argument still stands — which is exactly why the reason is
// DEVICE_LOST and not one of the agent's own: the platform is saying what
// happened, not putting words in their mouth.
//
// An agent who is already NOT_READY has nothing to change, and says nothing.
// An agent on a call is READY and is released like any other: the leg is the
// call actor's to finish, and the wrap-up that follows opens from wherever
// presence stands.
func (s *Service) releaseForLostDevice(ctx context.Context, agentID uuid.UUID) {
	_, err := s.change(ctx, agentID, events.TypeAgentNotReady, func(p *Presence) error {
		if p.CurrentState() != StateReady {
			return errPresenceUnchanged
		}
		return p.NotReady(ReasonDeviceLost, s.now())
	})
	switch {
	case err == nil, errors.Is(err, errPresenceUnchanged):
	default:
		slog.WarnContext(ctx, "an agent whose phone is gone was not taken out of routing",
			"agentId", agentID, "error", err)
	}
}

// restoreForReturnedDevice puts an agent back in routing because the phone the
// platform took them out of routing for has registered again.
//
// It is the other half of releaseForLostDevice, and it withdraws exactly what
// that one set. The platform said the phone was gone and took the agent out
// under its own reason; when the switch says the phone is back, the platform
// withdraws its own reason and the agent stands where they last chose to
// stand, which was READY. Without it a laptop that slept through its
// registration lease came back with the phone ready and the agent still
// reading "Phone lost", with a timer counting how long the platform had been
// wrong (live, 2026-09-22).
//
// DEVICE_LOST is the only reason the platform withdraws, because it is the
// only one the platform set on its own. A phone that comes back while the
// agent is on break says nothing about the break, and a wrap-up is work that
// is still unfiled — every other NOT_READY is somebody's decision, the agent's
// or a supervisor's, and a returning registration is not an argument against
// it. Anything but NOT_READY(DEVICE_LOST) therefore changes nothing and says
// nothing.
//
// READY is entered through the same FSM method any other return uses, so the
// registration gate still applies; the caller has already recorded the
// registration on the presence by the time this runs, which is why the gate
// passes.
func (s *Service) restoreForReturnedDevice(ctx context.Context, agentID uuid.UUID) {
	_, err := s.change(ctx, agentID, events.TypeAgentReady, func(p *Presence) error {
		if p.CurrentState() != StateNotReady || p.Reason != ReasonDeviceLost {
			return errPresenceUnchanged
		}
		return p.Ready(s.now())
	})
	switch {
	case err == nil, errors.Is(err, errPresenceUnchanged):
	default:
		slog.WarnContext(ctx, "an agent whose phone came back was not put back in routing",
			"agentId", agentID, "error", err)
	}
}

// errPresenceUnchanged aborts a change that turned out to have nothing to
// change. It never leaves this package: change() reports it before persisting,
// so no row is written and no event is published — a state event means a state
// changed.
var errPresenceUnchanged = errors.New("presence already stands where this would put it")

// Presence returns an agent's live presence.
func (s *Service) Presence(agentID uuid.UUID) Presence {
	s.mu.Lock()
	defer s.mu.Unlock()
	return *s.presenceLocked(agentID)
}

// CreateAgent gives a user an agent identity: a callcenter name the switch
// knows them by, and the phone they are bound to.
func (s *Service) CreateAgent(ctx context.Context, cfg AgentConfig) (AgentConfig, error) {
	cfg, err := normalizeAgentConfig(cfg)
	if err != nil {
		return AgentConfig{}, err
	}
	s.configMu.Lock()
	defer s.configMu.Unlock()
	out, err := s.store.CreateAgent(ctx, cfg)
	if err != nil {
		return AgentConfig{}, err
	}
	s.mirrorConfig(ctx, out.AgentID)
	return out, nil
}

// UpdateAgent rewrites one agent's configuration, rebinding their phone.
func (s *Service) UpdateAgent(ctx context.Context, cfg AgentConfig) (AgentConfig, error) {
	cfg, err := normalizeAgentConfig(cfg)
	if err != nil {
		return AgentConfig{}, err
	}
	s.configMu.Lock()
	defer s.configMu.Unlock()
	if err := s.beginAgentTransition(cfg.AgentID); err != nil {
		return AgentConfig{}, err
	}
	defer s.endAgentWrite(cfg.AgentID)
	before, err := s.store.AgentProfile(ctx, cfg.AgentID)
	if err != nil {
		return AgentConfig{}, err
	}
	rebinds := !sameExtension(before.ExtensionID, cfg.DefaultExtensionID)
	renames := before.CallcenterName != cfg.CallcenterName
	if (rebinds || renames) && !s.Presence(cfg.AgentID).IsLoggedOut() {
		return AgentConfig{}, fmt.Errorf("%w; sign the agent out first before changing the extension or name", ErrAgentSignedIn)
	}
	out, err := s.store.UpdateAgent(ctx, cfg)
	if err != nil {
		return AgentConfig{}, err
	}
	if !sameExtension(before.ExtensionID, out.DefaultExtensionID) {
		// A new holder has been told nothing about this phone. Forgetting what
		// the stream was last told lets the next signal reach them even when
		// the phone has not changed since the previous holder heard it.
		after, afterErr := s.store.AgentProfile(ctx, out.AgentID)
		s.mu.Lock()
		delete(s.announced, before.ExtensionNumber)
		if afterErr == nil {
			delete(s.announced, after.ExtensionNumber)
		}
		s.mu.Unlock()
	}
	s.mirrorConfig(ctx, out.AgentID)
	if before.CallcenterName != out.CallcenterName {
		// Once the new name is on the switch, the old one is just a leftover:
		// its tiers go first and then the agent itself.
		s.removeAgentFromSwitch(ctx, before.CallcenterName)
	}
	return out, nil
}

func sameExtension(a, b *uuid.UUID) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// DeleteAgent removes the agent identity. A signed-in agent is refused with
// ErrAgentSignedIn: the caller signs them out first, so nothing is changed in
// the database, in presence or on the switch. Once the row and presence are
// gone, the switch loses the agent's tiers and then the agent itself; a switch
// that is down or refuses is logged once and left to the next reconnect.
func (s *Service) DeleteAgent(ctx context.Context, agentID uuid.UUID) error {
	refusal := fmt.Errorf("%w; sign the agent out first, then delete", ErrAgentSignedIn)
	s.configMu.Lock()
	defer s.configMu.Unlock()
	if err := s.beginAgentWrite(agentID, refusal); err != nil {
		return err
	}
	defer s.endAgentWrite(agentID)
	profile, err := s.store.AgentProfile(ctx, agentID)
	if err != nil {
		return err
	}
	if err := s.store.DeleteAgent(ctx, agentID); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.live, agentID)
	delete(s.lastWrapUpCall, agentID)
	s.mu.Unlock()
	s.removeAgentFromSwitch(ctx, profile.CallcenterName)
	return nil
}

// beginAgentTransition marks the agent as being changed without requiring it
// to be signed out, for the update path that only decides that after reading
// the profile inside the section.
func (s *Service) beginAgentTransition(agentID uuid.UUID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, busy := s.transitioning[agentID]; busy {
		return ErrAgentChanging
	}
	s.transitioning[agentID] = struct{}{}
	return nil
}

// beginAgentWrite checks that the agent is signed out and marks the presence
// as transitioning in one critical section, so a Login cannot land between
// the check and the store write. It returns refusal when the caller's rule
// requires a signed-out agent.
func (s *Service) beginAgentWrite(agentID uuid.UUID, refusal error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, busy := s.transitioning[agentID]; busy {
		return ErrAgentChanging
	}
	p := s.presenceLocked(agentID)
	if !p.IsLoggedOut() {
		return refusal
	}
	s.transitioning[agentID] = struct{}{}
	return nil
}

// endAgentWrite lifts the transition marker after the store work finishes.
func (s *Service) endAgentWrite(agentID uuid.UUID) {
	s.mu.Lock()
	delete(s.transitioning, agentID)
	s.mu.Unlock()
}

// removeAgentFromSwitch removes an agent's tiers and then the agent itself.
// Every failure is logged once and swallowed: the database change is already
// done, and whatever the switch still holds is removed by the next reconnect.
func (s *Service) removeAgentFromSwitch(ctx context.Context, name string) {
	if name == "" || s.switchCtl == nil {
		return
	}
	if !s.switchCtl.IsUp() {
		slog.WarnContext(ctx, "callcenter agent not removed: the switch is down; the next reconnect will remove it",
			"agent", name)
		return
	}
	if err := s.removeAgentOnSwitch(name); err != nil {
		slog.WarnContext(ctx, "callcenter agent not removed; the next reconnect will remove it",
			"agent", name, "error", err)
	}
}

// removeAgentOnSwitch awaits each tier removal before sending the agent del.
func (s *Service) removeAgentOnSwitch(name string) error {
	var errs []error
	tiers, err := s.switchCtl.CallcenterTiers()
	if err != nil {
		errs = append(errs, fmt.Errorf("read switch tiers: %w", err))
	} else {
		for _, queue := range tiers[name] {
			if err := s.switchCtl.DeleteCallcenterTier(queue, name); err != nil {
				errs = append(errs, fmt.Errorf("remove tier on %s: %w", queue, err))
			}
		}
	}
	if err := s.switchCtl.DeleteCallcenterAgent(name); err != nil {
		errs = append(errs, fmt.Errorf("remove agent: %w", err))
	}
	return errors.Join(errs...)
}

// normalizeAgentConfig applies the defaults and rejects what the switch cannot
// carry. The callcenter name reaches mod_callcenter as an identifier, so it
// stays to characters that survive that trip.
func normalizeAgentConfig(cfg AgentConfig) (AgentConfig, error) {
	cfg.CallcenterName = strings.TrimSpace(cfg.CallcenterName)
	if cfg.CallcenterName == "" {
		return cfg, fmt.Errorf("%w: callcenterName is required", ErrValidation)
	}
	for _, r := range cfg.CallcenterName {
		if r == '@' || r == ' ' || r == '\'' {
			return cfg, fmt.Errorf("%w: callcenterName cannot contain spaces, @ or quotes", ErrValidation)
		}
	}
	return cfg, nil
}

// MirrorAgent pushes an agent's configuration to the switch.
//
// Exported for provisioning, which writes the account, the identity and the
// phone in one transaction rather than through this service — so the mirror
// this service does for itself has to be asked for. Without it the agent
// exists in the product and not in mod_callcenter, and nothing says so until
// a queue fails to offer them a call.
func (s *Service) MirrorAgent(ctx context.Context, agentID uuid.UUID) {
	s.configMu.Lock()
	defer s.configMu.Unlock()
	s.mirrorConfig(ctx, agentID)
}

// mirrorConfig pushes a changed binding to the switch, so a rebound phone
// takes calls without waiting for the agent to sign in again.
func (s *Service) mirrorConfig(ctx context.Context, agentID uuid.UUID) {
	profile, err := s.store.AgentProfile(ctx, agentID)
	if err != nil {
		return
	}
	s.mu.Lock()
	p := *s.presenceLocked(agentID)
	s.mu.Unlock()
	if p.ExtensionNumber == "" {
		p.ExtensionNumber = profile.ExtensionNumber
	}
	s.mirrorRegistration(profile, p)
}

// Roster returns every agent with presence and derived availability resolved.
//
// Live presence is authoritative between writes, like every other read: a
// transition applies in memory before it persists, so copying a stored row
// back over memory would undo a sign-in or a READY still being written. The
// row therefore supplies only agents whose presence memory does not hold, and
// the read never inserts into memory: a roster overlapping a delete must not
// resurrect the deleted agent.
func (s *Service) Roster(ctx context.Context) ([]RosterEntry, error) {
	rows, err := s.store.Roster(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrStorage, err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range rows {
		row := &rows[i]
		// presenceLocked creates a zero-value placeholder on reads, so an
		// entry being present does not mean memory knows the agent's state.
		live, inMemory := s.live[row.AgentID]
		var p Presence
		if inMemory && live.State != "" {
			p = *live
			row.State = p.CurrentState()
			row.Reason = p.Reason
			row.Extension = p.ExtensionNumber
			row.EnteredAt = p.EnteredAt
			row.WrapUpCallID = copyUUID(p.WrapUpCallID)
		} else {
			p = Presence{
				State: row.State, Reason: row.Reason,
				ExtensionNumber: row.Extension, EnteredAt: row.EnteredAt,
				WrapUpCallID: copyUUID(row.WrapUpCallID),
			}
			p.State = p.CurrentState()
			row.State = p.State
			row.WrapUpCallID = p.WrapUpCallID
			if inMemory {
				// A placeholder may still carry observed call facts.
				p.IsOnCall, p.CurrentCallID = live.IsOnCall, live.CurrentCallID
			}
		}
		if dev, ok := s.devices[p.ExtensionNumber]; ok {
			p.IsRegistered, p.IsDeviceInService = dev.isRegistered, dev.isInService
		}
		row.Availability = p.Availability()
		row.IsOnCall = p.IsOnCall
		if p.IsOnCall && p.CurrentCallID != nil {
			id := *p.CurrentCallID
			row.CurrentCallID = &id
		}
		// The phone is the one bound to the agent, signed in or not: the row
		// answers the same question as every other surface, and the stream
		// tells a supervisor about a signed-out agent's phone too.
		row.IsRegistered = s.devices[row.DefaultExtensionNumber].isRegistered
	}
	return rows, nil
}

// copyUUID copies a UUID pointer so a returned row cannot alias presence memory.
func copyUUID(id *uuid.UUID) *uuid.UUID {
	if id == nil {
		return nil
	}
	v := *id
	return &v
}

// Restore loads persisted presence at startup so a restart does not sign
// everyone out.
func (s *Service) Restore(ctx context.Context) error {
	rows, err := s.store.Roster(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrStorage, err)
	}

	type demoted struct {
		agentID uuid.UUID
		p       Presence
	}
	var signedOut []demoted

	s.mu.Lock()
	for _, row := range rows {
		p := s.presenceLocked(row.AgentID)
		p.State, p.Reason, p.ExtensionNumber, p.EnteredAt = row.State, row.Reason, row.Extension, row.EnteredAt
		if row.WrapUpCallID != nil {
			id := *row.WrapUpCallID
			p.WrapUpCallID = &id
		}
		// Signed in before sign-in was tied to the binding, at a phone that is
		// not the agent's own. That presence has no meaning any more, so it is
		// ended rather than carried: no event, as no stream is connected yet.
		if !p.IsLoggedOut() && p.ExtensionNumber != row.DefaultExtensionNumber {
			_ = p.Logout(s.now())
			signedOut = append(signedOut, demoted{row.AgentID, *p})
			continue
		}
		s.applyDeviceLocked(p)
	}
	s.mu.Unlock()

	for _, d := range signedOut {
		if err := s.persist(ctx, d.agentID, d.p); err != nil {
			return err
		}
		if profile, err := s.store.AgentProfile(ctx, d.agentID); err == nil {
			s.mirrorStatus(profile, d.p)
		}
	}
	return nil
}

// SyncSwitch rebuilds the switch's view of every signed-in agent. It runs on
// each reconnect, because the switch forgets agents when it restarts and we
// are the source of truth.
func (s *Service) SyncSwitch(ctx context.Context) {
	s.mu.Lock()
	type pending struct {
		agentID uuid.UUID
		p       Presence
	}
	work := make([]pending, 0, len(s.live))
	for id, p := range s.live {
		if !p.IsLoggedOut() {
			work = append(work, pending{agentID: id, p: *p})
		}
	}
	s.mu.Unlock()

	for _, w := range work {
		profile, err := s.store.AgentProfile(ctx, w.agentID)
		if err != nil {
			continue
		}
		s.mirrorRegistration(profile, w.p)
	}
	s.removeAgentsOnlyOnSwitch(ctx)
	slog.InfoContext(ctx, "agent presence mirrored to the switch", "agents", len(work))
}

// removeAgentsOnlyOnSwitch deletes agents the switch holds and the database
// does not. It clears deletions made while the switch was down or whose
// command failed, and leftovers from before deletes reached the switch. A read
// that fails removes nothing, and names are compared exactly because the
// switch itself keeps names case-sensitively (Step 0 probe on 2026-12-15).
//
// The switch is assumed to serve one database: every name it holds that this
// database does not is treated as stale, as the issue specifies.
func (s *Service) removeAgentsOnlyOnSwitch(ctx context.Context) {
	s.configMu.Lock()
	defer s.configMu.Unlock()
	if s.switchCtl == nil || !s.switchCtl.IsUp() {
		return
	}
	// Read the switch first and the database second. A name created or
	// renamed after the switch list was read is therefore not in that list
	// and stays, while a name deleted after the list was read is still in it
	// and is missing from the roster, so it is removed.
	onSwitch, err := s.switchCtl.CallcenterAgents()
	if err != nil {
		slog.WarnContext(ctx, "could not read the switch's agents; stale entries left alone", "error", err)
		return
	}
	rows, err := s.store.Roster(ctx)
	if err != nil {
		slog.WarnContext(ctx, "could not read agents to remove stale switch entries", "error", err)
		return
	}
	known := make(map[string]struct{}, len(rows))
	for _, row := range rows {
		known[row.CallcenterName] = struct{}{}
	}
	removed := 0
	for _, name := range onSwitch {
		if _, ok := known[name]; ok {
			continue
		}
		if err := s.removeAgentOnSwitch(name); err != nil {
			slog.WarnContext(ctx, "stale callcenter agent not removed from the switch",
				"agent", name, "error", err)
			continue
		}
		removed++
	}
	if removed > 0 {
		slog.InfoContext(ctx, "stale callcenter agents removed from the switch", "agents", removed)
	}
}

// ReleaseAgentsWithoutPhones reconciles READY against registration.
//
// A restart restores presence from the database, where READY survives the
// process; the phones do not, and are learned back from the switch in the
// quiet pass that runs before this. An agent who was READY when the process
// stopped and whose browser closed in the meantime would otherwise come back
// READY at a phone that is not there — the same untruth a live registration
// loss produces, arrived at by a different route.
//
// It is separate from SyncSwitch, and the caller runs it first, for two
// reasons. Running it before the mirror pass means the status each agent is
// mirrored with is already the one their reconciled presence yields, rather
// than On Break now and a corrected event a moment later. And it is the only
// half of the reconnect that depends on having actually read the switch's
// registrations: a read that *failed* has told us nothing, and releasing every
// READY agent on the strength of it would sign off a room full of working
// agents because one ESL command errored. SyncSwitch stays the mirror pass,
// which is safe to run either way; this is the part a caller skips when it
// could not ask.
func (s *Service) ReleaseAgentsWithoutPhones(ctx context.Context) {
	s.mu.Lock()
	lost := make([]uuid.UUID, 0, len(s.live))
	for id, p := range s.live {
		if !p.IsLoggedOut() && p.CurrentState() == StateReady && !p.IsRegistered {
			lost = append(lost, id)
		}
	}
	s.mu.Unlock()

	for _, id := range lost {
		s.releaseForLostDevice(ctx, id)
	}
}

// change applies a presence transition, persists it, mirrors it and publishes.
func (s *Service) change(ctx context.Context, agentID uuid.UUID, eventType events.Type, apply func(*Presence) error) (Presence, error) {
	profile, err := s.store.AgentProfile(ctx, agentID)
	if err != nil {
		return Presence{}, fmt.Errorf("%w: %w", ErrUnknownAgent, err)
	}

	s.mu.Lock()
	p := s.presenceLocked(agentID)
	before := *p
	if err := apply(p); err != nil {
		s.mu.Unlock()
		return before, err
	}
	snapshot := *p
	dev := s.devices[profile.ExtensionNumber]
	s.mu.Unlock()

	if err := s.persist(ctx, agentID, snapshot); err != nil {
		// Roll back rather than report a state we could not record.
		s.mu.Lock()
		*s.presenceLocked(agentID) = before
		s.mu.Unlock()
		return before, err
	}

	s.mirrorStatus(profile, snapshot)
	s.publish(ctx, eventType, profile, snapshot, dev)
	return snapshot, nil
}

func (s *Service) persist(ctx context.Context, agentID uuid.UUID, p Presence) error {
	if err := s.store.SavePresence(ctx, agentID, p); err != nil {
		return fmt.Errorf("%w: %w", ErrStorage, err)
	}
	if err := s.store.LogStateChange(ctx, agentID, p); err != nil {
		// History is for reporting: losing a row must not fail the agent's
		// request.
		slog.WarnContext(ctx, "agent state history not recorded", "agentId", agentID, "error", err)
	}
	return nil
}

// Routing guards, applied to every agent the switch is told about.
//
// These are the switch's own protections against a phone that is not being
// answered, and every one of them ships disabled. Left that way, a queue
// delivers to an unattended handset forever: each caller rings out to the
// originate timeout, is offered to the same phone again, and the queue drains
// through somebody who went home. maxNoAnswer is what ends that — the switch
// counts, and tells us, and we decide what it means for the agent.
//
// The delays are the pause before offering again to a phone that said no. At
// zero there is no pause at all: a phone left with a dangling invitation
// refused forty-two offers in three minutes on 2026-08-23 while the caller
// heard hold music throughout, and neither the agent's screen nor the
// wallboard showed anything happening.
//
// The pause ends early when the agent chooses READY (Ready clears the switch's
// ready_time): a person who says they are back is not the phone that bounces.
// noAnswerDelaySec stays as the backstop for every path that does not go
// through that choice, such as a registration returning.
const (
	maxNoAnswerBeforeBenched = 2
	noAnswerDelaySec         = 60
	rejectDelaySec           = 60
	busyDelaySec             = 60
)

// mirrorRouting hands the switch the guards it will not set for itself.
//
// One agent may staff several queues, so these are the agent's own settings
// rather than any queue's — which is also mod_callcenter's own shape. A
// per-queue RONA delay has no answer when an agent's two queues disagree,
// which is why the column that tried to be one was removed (00025).
func (s *Service) mirrorRouting(name string) {
	guards := []struct {
		what string
		set  func() error
	}{
		{"max_no_answer", func() error {
			return s.switchCtl.SetCallcenterAgentMaxNoAnswer(name, maxNoAnswerBeforeBenched)
		}},
		{"no_answer_delay_time", func() error {
			return s.switchCtl.SetCallcenterAgentNoAnswerDelay(name, noAnswerDelaySec)
		}},
		{"reject_delay_time", func() error {
			return s.switchCtl.SetCallcenterAgentRejectDelay(name, rejectDelaySec)
		}},
		{"busy_delay_time", func() error {
			return s.switchCtl.SetCallcenterAgentBusyDelay(name, busyDelaySec)
		}},
	}
	for _, guard := range guards {
		if err := guard.set(); err != nil {
			slog.Warn("callcenter routing guard not applied",
				"agent", name, "guard", guard.what, "error", err)
		}
	}
}

// mirrorRegistration makes the switch aware of an agent and their phone.
func (s *Service) mirrorRegistration(profile Profile, p Presence) {
	if s.switchCtl == nil || !s.switchCtl.IsUp() {
		return
	}
	name := profile.CallcenterName
	if err := s.switchCtl.AddCallcenterAgent(name); err != nil {
		slog.Warn("callcenter agent add failed", "agent", name, "error", err)
	}
	// After-call work is ours, so the switch's own timer stays off.
	if err := s.switchCtl.SetCallcenterAgentWrapUp(name, 0); err != nil {
		slog.Warn("callcenter wrap-up reset failed", "agent", name, "error", err)
	}
	s.mirrorRouting(name)
	if p.ExtensionNumber != "" {
		if err := s.switchCtl.SetCallcenterAgentContact(name, p.ExtensionNumber, profile.IsAutoAnswer); err != nil {
			slog.Warn("callcenter contact update failed", "agent", name, "error", err)
		}
	}
	s.mirrorStatus(profile, p)

	// Now, and not before: mod_callcenter refuses a tier for an agent it does
	// not know, so this is the first moment one can succeed. An agent staffed
	// while signed out has no tier until here, and without a tier they are
	// Available, in a queue, and offered nothing.
	//
	// The caller's lock is already released at every site that reaches this,
	// which matters because reconciliation reads the database and the switch:
	// holding presence while doing either would serialise every sign-in behind
	// them.
	if s.staffing != nil {
		s.staffing.ReconcileAgentTiers(context.Background(), profile.AgentID)
	}
}

func (s *Service) mirrorStatus(profile Profile, p Presence) {
	if s.switchCtl == nil || !s.switchCtl.IsUp() {
		return
	}
	// What we are about to tell the switch and what it was derived from. The
	// mirror has been the suspect in two open questions — an agent stuck On
	// Break for sixty-three seconds after a restart (C39), and a benching
	// notification nobody could attribute — and neither could be settled
	// because the mirror never said what it believed.
	slog.Debug("mirroring presence to the switch",
		"agent", profile.CallcenterName, "status", p.CallcenterStatus(),
		"state", p.CurrentState(), "isRegistered", p.IsRegistered,
		"isDeviceInService", p.IsDeviceInService)
	if err := s.switchCtl.SetCallcenterAgentStatus(profile.CallcenterName, p.CallcenterStatus()); err != nil {
		slog.Warn("callcenter status update failed", "agent", profile.CallcenterName, "error", err)
	}
}

// publish tells the agent's stream where they stand. dev is the device table's
// entry for the agent's bound extension, read by the caller in the same
// critical section as the presence snapshot: the phone is a fact about the
// extension, not about the sign-in, so the payload cannot take it from the
// presence copy (stale while signed out), and reading the table here, after
// the lock was released, would let a later signal leak into an earlier event.
func (s *Service) publish(ctx context.Context, t events.Type, profile Profile, p Presence, dev deviceState) {
	if s.pub == nil {
		return
	}
	agentID := profile.AgentID
	payload := map[string]any{
		"state":        string(p.CurrentState()),
		"availability": string(p.Availability()),
		"displayName":  profile.DisplayName,
		// Both are always present, and deviceAccount is null rather than
		// absent when there is no registration: a screen that has to tell
		// "the switch holds no phone for them" from "this event does not
		// carry the field" cannot do it from an omitted key.
		"isDeviceRegistered": false,
		"deviceAccount":      nil,
	}
	// Never true with a null account: both come from the same entry, and an
	// agent with no binding has no phone to name.
	if dev.isRegistered && profile.ExtensionNumber != "" {
		payload["isDeviceRegistered"] = true
		payload["deviceAccount"] = profile.ExtensionNumber
	}
	if p.Reason != "" {
		payload["reason"] = string(p.Reason)
	}
	if p.ExtensionNumber != "" {
		payload["extensionNumber"] = p.ExtensionNumber
	}
	if p.WrapUpCallID != nil {
		payload["wrapUpCallId"] = *p.WrapUpCallID
	}
	s.pub.Publish(ctx, events.Event{
		Type:    t,
		AgentID: &agentID,
		Payload: payload,
	}, events.Scope{AgentIDs: []uuid.UUID{agentID}})
}

// applyDeviceLocked copies what the switch has told us about an agent's phone
// onto their presence. The caller must hold the mutex.
func (s *Service) applyDeviceLocked(p *Presence) {
	dev, known := s.devices[p.ExtensionNumber]
	if !known {
		return
	}
	p.IsRegistered, p.IsDeviceInService = dev.isRegistered, dev.isInService
}

// presenceLocked returns the mutable presence for an agent, creating it on
// first use. The caller must hold the mutex.
func (s *Service) presenceLocked(agentID uuid.UUID) *Presence {
	p, ok := s.live[agentID]
	if !ok {
		p = &Presence{}
		s.live[agentID] = p
	}
	return p
}

// extensionHolderLocked reports which agent currently occupies an extension.
func (s *Service) extensionHolderLocked(extensionNumber string) (uuid.UUID, bool) {
	for id, p := range s.live {
		if p.ExtensionNumber == extensionNumber && !p.IsLoggedOut() {
			return id, true
		}
	}
	return uuid.Nil, false
}

// DeviceAtExtension reports what the switch last said about a phone, whether
// or not anybody is signed in at it.
//
// Registration is a fact about the phone, not about the person: NoteDevice and
// ObserveDevice record it for every endpoint the switch lists, and neither
// asks whether an agent is logged in there. That is what makes it the right
// question for a call placed by a system on behalf of an agent who never
// signed into this application — presence would answer "nobody", and the phone
// is on the desk regardless.
//
// isKnown separates "the switch says this phone is not registered" from "we
// have never heard about this extension"; a caller that conflates them
// refuses every call made before the first registration sweep.
func (s *Service) DeviceAtExtension(extensionNumber string) (isRegistered, isInService, isKnown bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.devices[extensionNumber]
	return d.isRegistered, d.isInService, ok
}

// AgentAtExtension reports which agent is signed in at an extension, so a leg
// being delivered there can be attributed to them.
func (s *Service) AgentAtExtension(extensionNumber string) (uuid.UUID, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.extensionHolderLocked(extensionNumber)
}

// CallcenterNameFor is the switch's own name for an agent, empty when there is
// none to be had.
//
// The reverse of AgentByCallcenterName, and needed for the same reason from
// the other side: a command aimed at mod_callcenter has to name the agent the
// way mod_callcenter knows them. Empty rather than an error, because every
// caller so far is decorating a command that must go out either way — a
// click-to-dial does not fail because the switch could not be told whose call
// it is.
func (s *Service) CallcenterNameFor(ctx context.Context, agentID uuid.UUID) string {
	profile, err := s.store.AgentProfile(ctx, agentID)
	if err != nil {
		return ""
	}
	return profile.CallcenterName
}

// BoundExtensionFor is the phone configuration binds to an agent identity,
// which is where somebody who is not signed in can still be reached. A
// supervisor is the case that needs it: they supervise without staffing a
// queue, so presence has no phone for them, and their own desk is the only
// phone they should be listening from.
//
// Empty when the account has no agent identity or no phone bound to it.
func (s *Service) BoundExtensionFor(ctx context.Context, agentID uuid.UUID) string {
	profile, err := s.store.AgentProfile(ctx, agentID)
	if err != nil {
		return ""
	}
	return profile.ExtensionNumber
}

// AgentByCallcenterName resolves the switch's own name for an agent.
func (s *Service) AgentByCallcenterName(name string) (uuid.UUID, bool) {
	s.mu.Lock()
	ids := make([]uuid.UUID, 0, len(s.live))
	for id := range s.live {
		ids = append(ids, id)
	}
	s.mu.Unlock()

	ctx := context.Background()
	for _, id := range ids {
		if profile, err := s.store.AgentProfile(ctx, id); err == nil && profile.CallcenterName == name {
			return id, true
		}
	}
	return uuid.Nil, false
}
