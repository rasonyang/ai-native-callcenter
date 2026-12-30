// SPDX-License-Identifier: Apache-2.0

package agents

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/esl"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
)

// Store is the persistence this service needs. *queries.Queries satisfies it
// through a thin adapter, so the service can be tested without a database.
type Store interface {
	// LoadPresence reads an agent's stored presence with their phone; an agent
	// who never signed in, or who does not exist, reads as signed out.
	LoadPresence(ctx context.Context, agentID uuid.UUID) (Presence, error)
	// ChangePresence applies one transition to the stored presence as one
	// transaction: the row is locked, apply decides against it, and the result
	// is written with its history and returned. An error from apply writes
	// nothing and comes back as it is, with the presence it was decided
	// against. signInAt is the extension a sign-in is for, else empty; one held
	// by another agent is ErrExtensionInUse.
	ChangePresence(ctx context.Context, agentID uuid.UUID, signInAt string, apply func(*Presence) error) (Presence, error)
	AgentSignedInAt(ctx context.Context, extensionNumber string) (agentID uuid.UUID, ok bool, err error)
	AgentNamed(ctx context.Context, callcenterName string) (agentID uuid.UUID, ok bool, err error)
	SignedInAgents(ctx context.Context) ([]uuid.UUID, error)
	// SaveCall stores that the instance carries a call of the agent's, beside
	// the other instances that do; ClearCall forgets that instance's alone, and
	// ClearCallsExcept forgets all of an instance's but the agents' in onCall.
	SaveCall(ctx context.Context, agentID uuid.UUID, instanceID string) error
	ClearCall(ctx context.Context, agentID uuid.UUID, instanceID string) error
	ClearCallsExcept(ctx context.Context, instanceID string, onCall []uuid.UUID) error
	// LoadDevice is what a switch last said about a phone; ok is false for one
	// no switch has mentioned.
	LoadDevice(ctx context.Context, extensionNumber string) (d Device, ok bool, err error)
	SaveDevice(ctx context.Context, extensionNumber string, d Device) error
	// Now is the database's clock, the one every instance shares.
	Now(ctx context.Context) (time.Time, error)
	// MarkUnlistedDevices marks as not registered the phones that are neither
	// in listed nor observed since, and returns the ones it changed.
	MarkUnlistedDevices(ctx context.Context, since time.Time, listed []string) ([]string, error)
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
	// The routing guards; see maxNoAnswerBeforeBenched for what each is for.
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
	// IsDeviceInService is not on the wire: availability is derived from it.
	IsDeviceInService bool `json:"-"`

	// Configuration. Extension is the phone the agent is signed in at right
	// now; DefaultExtensionNumber is the one bound to them, which survives
	// sign-out and is what administration edits.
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
	// ErrOnCall refuses an agent's own sign-out while they are on a call.
	ErrOnCall = errors.New("the agent is on a call")
)

// Staffing reconciles an agent's queue membership on the switch.
type Staffing interface {
	ReconcileAgentTiers(ctx context.Context, agentID uuid.UUID)
}

// Presence is stored, and the database is where it is decided and read: several
// instances may serve one agent, and each answers from there. It is written
// inside the request that changes it: acknowledging a state change we could
// not record would tell an agent they are ready when nothing would route to
// them. The switch mirror is best effort by comparison - it is rebuilt on
// reconnect - so a switch that is down degrades an agent to unroutable rather
// than failing their sign-in.
type Service struct {
	// InstanceID is AICC_INSTANCE_ID, under which the calls this instance
	// carries are stored for the others. Empty stores none: there is no other.
	InstanceID string

	store     Store
	switchCtl SwitchControl
	pub       Publisher

	// callStore keeps a leg's write of the stored call and a reconcile's clear
	// of the ended ones apart.
	callStore sync.Mutex

	// configMu serialises configuration writes and the reconnect sweep: an
	// agent's switch identity is addressed by callcenterName, so a name freed
	// by one write must not be mirrored by another before its old entry is
	// removed from the switch.
	//
	// SyncSwitch takes it for one agent at a time. Taken before a statusLock.
	configMu sync.Mutex

	// statusLocks holds a *sync.Mutex for each agent, by id; see statusLock.
	statusLocks sync.Map

	mu sync.Mutex
	// onCall holds the agents whose legs this instance carries, oldest first,
	// and no agent without one. It is a fact about a call, and a call belongs
	// to one instance.
	onCall map[uuid.UUID][]callLeg
	// transitioning holds the agents whose sign-in, delete or configuration
	// write is in flight in this process.
	transitioning map[uuid.UUID]struct{}
	// announced is, per extension, the device state the last DEVICE_* event
	// told this instance's streams. It is deliberately not the stored state:
	// the reconnect sweep writes that quietly (NoteDevice) before it announces,
	// so comparing against it would silence the sweep for exactly the phones
	// that changed while the link was down. It moves only when an event is
	// published, and an extension bound to nobody has no entry.
	announced map[string]Device
	// lastAtExtension and lastNamed are the last answers this instance had to
	// AgentAtExtension (the sign-ins it served included) and
	// AgentByCallcenterName, for when the database cannot be asked. Nothing
	// else reads them.
	lastAtExtension map[string]uuid.UUID
	lastNamed       map[string]uuid.UUID

	now func() time.Time

	// staffing is optional: without it presence still mirrors, and an agent
	// staffed while signed out simply stays unroutable until the next
	// reconnect.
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
// Nil leaves the record unopened, which is honest — a deployment with no ledger
// has nowhere to put it.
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

// AttachDrafter points the opening of a wrap-up at the draft job.
func (s *Service) AttachDrafter(d WrapUpDrafter) { s.drafter = d }

// AttachWrapUps points the beginning of after-call work at the ledger.
func (s *Service) AttachWrapUps(l WrapUpLedger) { s.wrapUps = l }

// Device is what a switch last said about a phone.
type Device struct {
	IsRegistered bool
	IsInService  bool
}

// NewService builds a Service.
func NewService(store Store, switchCtl SwitchControl, pub Publisher) *Service {
	return &Service{
		store:           store,
		switchCtl:       switchCtl,
		pub:             pub,
		onCall:          make(map[uuid.UUID][]callLeg),
		transitioning:   make(map[uuid.UUID]struct{}),
		announced:       make(map[string]Device),
		lastAtExtension: make(map[string]uuid.UUID),
		lastNamed:       make(map[string]uuid.UUID),
		now:             func() time.Time { return time.Now().UTC() },
	}
}

// loginRollbackTimeout bounds the presence revert that undoes a sign-in when
// the post-write account read refuses it.
const loginRollbackTimeout = 5 * time.Second

// switchPathTimeout bounds what one switch event may spend on the database. The
// events are consumed by one goroutine, which every call on the floor waits
// behind, and an agent's row can be held by another instance.
const switchPathTimeout = time.Second

// afterCallWorkTimeout is that bound for starting after-call work. It is longer
// because a call ends once: a phone's state is reported again, while a wrap-up
// given up on a slow database is never opened.
const afterCallWorkTimeout = 5 * time.Second

// Login signs an agent in at the extension bound to them. There is no other
// phone to sign in at: the binding is configuration, and the phone side only
// ever issues a credential for it.
func (s *Service) Login(ctx context.Context, agentID uuid.UUID) (Presence, error) {
	profile, err := s.store.AgentProfile(ctx, agentID)
	if err != nil {
		return Presence{}, agentProfileError(err)
	}
	if profile.UserStatus == auth.StatusSuspended {
		return Presence{}, auth.ErrUserSuspended
	}

	extensionNumber := profile.ExtensionNumber
	if extensionNumber == "" {
		return Presence{}, ErrNoExtensionBound
	}

	// Hold this agent's transition from the sign-in through the mirror: a
	// delete or rename must still see the sign-in in flight; once the mirror
	// returns, clearing it lets a later logout and delete remove the agent
	// without a delayed add landing afterwards.
	if err := s.beginAgentTransition(agentID); err != nil {
		return Presence{}, err
	}
	defer s.endAgentWrite(agentID)

	p, err := s.changeStored(ctx, agentID, extensionNumber, func(p *Presence) error {
		return p.Login(extensionNumber, s.now())
	})
	if err != nil {
		return p, err
	}

	// Re-read after presence is written: a suspension can commit between the
	// read above and the write, and the suspension path signs the agent out
	// after committing. Seeing SUSPENDED here removes what we just wrote;
	// seeing ACTIVE here means that sign-out follows and overwrites it.
	// The same read catches a rename, a rebinding or a delete that committed
	// between the first profile read and the transition marker.
	after, err := s.store.AgentProfile(ctx, agentID)
	if err != nil {
		err = agentProfileError(err)
	} else if after.UserStatus == auth.StatusSuspended {
		err = auth.ErrUserSuspended
	} else if !sameLoginProfile(profile, after) {
		err = ErrAgentChanging
	}
	if err != nil {
		// The undo is a sign-out like any other, a new history interval
		// beginning now. It outlives the client: if the request context was
		// cancelled after the write, undoing on it would fail and leave the
		// agent signed in. WithoutCancel keeps the trace values; the timeout
		// bounds a dead database.
		undoCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), loginRollbackTimeout)
		reverted, undoErr := s.changeStored(undoCtx, agentID, "", func(p *Presence) error {
			return p.Logout(s.now())
		})
		cancel()
		if undoErr != nil && !errors.Is(undoErr, ErrNotLoggedIn) {
			slog.WarnContext(ctx, "could not roll back sign-in after account status changed",
				"agentId", agentID, "error", undoErr)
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
	s.mirrorRegistration(profile, p)
	s.publish(ctx, events.TypeAgentLoggedIn, profile, p)
	return p, nil
}

// agentProfileError keeps a missing row distinct from a store failure.
func agentProfileError(err error) error {
	if errors.Is(err, ErrUnknownAgent) || errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: %w", ErrUnknownAgent, err)
	}
	return fmt.Errorf("%w: %w", ErrStorage, err)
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

// Logout signs an agent out, on a call or not: a supervisor's force sign-out, a
// suspension and a password reset.
func (s *Service) Logout(ctx context.Context, agentID uuid.UUID) (Presence, error) {
	return s.change(ctx, agentID, func(p *Presence) error { return p.Logout(s.now()) })
}

// SignOut is an agent signing themselves out, which is refused with ErrOnCall
// while they are on a call, whichever instances carry one. An agent already
// signed out is told that, with a leg still up or not.
func (s *Service) SignOut(ctx context.Context, agentID uuid.UUID) (Presence, error) {
	p, err := s.change(ctx, agentID, func(p *Presence) error {
		// What this instance stored about itself is left to its memory, which
		// knows better.
		isElsewhere := slices.ContainsFunc(p.OnCallInstanceIDs, func(id string) bool { return id != s.InstanceID })
		if !p.IsLoggedOut() && (isElsewhere || s.isOnCallHere(agentID)) {
			return ErrOnCall
		}
		return p.Logout(s.now())
	})
	// A database that cannot be asked does not overrule what this instance knows.
	if errors.Is(err, ErrStorage) && s.isOnCallHere(agentID) {
		return p, ErrOnCall
	}
	return p, err
}

// isOnCallHere reports whether this instance carries a leg of the agent's.
func (s *Service) isOnCallHere(agentID uuid.UUID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, onCall := s.onCall[agentID]
	return onCall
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
	return s.chooseReady(ctx, agentID, func(p *Presence) error { return p.Ready(s.now()) })
}

// chooseReady is a change that ends the switch's hold-off when it moves the
// agent into READY.
func (s *Service) chooseReady(ctx context.Context, agentID uuid.UUID, apply func(*Presence) error) (Presence, error) {
	var wasReady bool
	p, err := s.change(ctx, agentID, func(p *Presence) error {
		wasReady = p.CurrentState() == StateReady
		return apply(p)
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
// mirror, because that status write is what makes the agent dispatchable.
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
	return s.change(ctx, agentID, func(p *Presence) error { return p.NotReady(reason, s.now()) })
}

// StartWrapUp begins after-call work for a call the agent just finished.
func (s *Service) StartWrapUp(ctx context.Context, agentID, callID uuid.UUID) (Presence, error) {
	return s.startWrapUp(ctx, agentID, callID, uuid.Nil)
}

// startWrapUp is StartWrapUp for a caller that knows which party was the
// agent's leg; the draft job reads that leg's transcript through it.
func (s *Service) startWrapUp(ctx context.Context, agentID, callID, partyID uuid.UUID) (Presence, error) {
	p, err := s.change(ctx, agentID, func(p *Presence) error { return p.StartWrapUp(callID, s.now()) })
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
	// there is one.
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
	ctx, cancel := context.WithTimeout(ctx, afterCallWorkTimeout)
	defer cancel()
	if _, err := s.startWrapUp(ctx, agentID, callID, partyID); err != nil {
		slog.WarnContext(ctx, "after-call work not started",
			"agentId", agentID, "callId", callID, "error", err)
	}
}

// WrapUpCall reports the call the agent most recently began after-call work
// for. It stays addressable after they have moved on, so a filing made late
// still lands on the right call; it is forgotten at sign-out.
func (s *Service) WrapUpCall(ctx context.Context, agentID uuid.UUID) (uuid.UUID, bool, error) {
	p, err := s.store.LoadPresence(ctx, agentID)
	if err != nil || p.LastWrapUpCallID == nil {
		return uuid.Nil, false, err
	}
	return *p.LastWrapUpCallID, true, nil
}

// EndWrapUp returns an agent to READY if they are still in after-call work for
// the call they filed. An agent who chose something else in the meantime, or
// whose next call has ended since, is left exactly where they are: the filing
// they just made is what mattered, and their presence is not to be
// second-guessed by it. After-call work that names no call is ended by any
// filing.
//
// An agent whose phone went away while they were writing up the call ends the
// wrap-up in NOT_READY(DEVICE_LOST) instead of being refused. The gate on
// READY holds either way — they do not become routable without a phone — but
// the filing has already been recorded by the time this runs, and answering it
// with an error would leave the agent looking at a rejection for work that was
// accepted, still held in a wrap-up that is over.
func (s *Service) EndWrapUp(ctx context.Context, agentID, callID uuid.UUID) (Presence, error) {
	p, err := s.chooseReady(ctx, agentID, func(p *Presence) error {
		switch {
		case !p.IsInWrapUp(), p.WrapUpCallID != nil && *p.WrapUpCallID != callID:
			return errPresenceUnchanged
		case !p.IsRegistered:
			return p.NotReady(ReasonDeviceLost, s.now())
		default:
			return p.Ready(s.now())
		}
	})
	if errors.Is(err, errPresenceUnchanged) {
		return p, nil
	}
	return p, err
}

// BenchForNoAnswer is RingNoAnswer for the switch path, which has nothing to
// do with a refusal and nowhere to report one: by the time this arrives the
// queue has already stopped offering to the agent.
func (s *Service) BenchForNoAnswer(ctx context.Context, agentID uuid.UUID) {
	ctx, cancel := context.WithTimeout(ctx, switchPathTimeout)
	defer cancel()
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
// notification arrives for both, and the difference has to be read from the
// stored presence, which is written before it is mirrored.
//
// Still READY: an agent who is already not taking calls has nothing to change,
// which is also what stops our own mirror write from echoing back in here as a
// fresh missed call.
//
// Reachable: ringing out is something only a working phone can do. A READY
// agent whose phone has gone unreachable is mirrored to the switch as On Break
// on purpose — losing a phone says nothing about their intent — and
// reading that back as "they ignored a call" would take their READY away for
// a reason that was never theirs.
func (s *Service) RingNoAnswer(ctx context.Context, agentID uuid.UUID) (Presence, error) {
	p, err := s.change(ctx, agentID, func(p *Presence) error {
		if p.CurrentState() != StateReady || !p.IsRegistered || !p.IsDeviceInService {
			return errPresenceUnchanged
		}
		return p.RingNoAnswer(s.now())
	})
	if errors.Is(err, errPresenceUnchanged) {
		// Said out loud, because declining silently is indistinguishable from
		// never having been called.
		slog.InfoContext(ctx, "not benching an agent the switch stopped offering to",
			"agentId", agentID, "state", p.CurrentState(),
			"isRegistered", p.IsRegistered,
			"isDeviceInService", p.IsDeviceInService)
		return p, nil
	}
	return p, err
}

// callLeg is one of an agent's channels and the call it is on.
type callLeg struct {
	channelID string
	callID    uuid.UUID
}

// currentCall is the call of the oldest leg, or nil when there is none: a
// second call ringing a busy phone is not the conversation.
func currentCall(legs []callLeg) uuid.UUID {
	if len(legs) == 0 {
		return uuid.Nil
	}
	return legs[0].callID
}

// SetOnCall records that one of an agent's legs began or ended, or that a leg
// already known is on another call since two calls merged. The agent is on
// a call, which outranks their presence when the roster is read, until the last
// of their legs ends: a busy phone is still rung, and that leg ends while the
// conversation goes on. The call the roster hands a supervisor who wants to
// listen in is the oldest leg's. This instance carries the calls, and only its
// answers say so; the others are told no more than to refuse the agent's own
// sign-out.
func (s *Service) SetOnCall(ctx context.Context, agentID uuid.UUID, onCall bool, callID uuid.UUID, channelID string) {
	s.mu.Lock()
	legs := s.onCall[agentID]
	wasOnCall, was := len(legs) > 0, currentCall(legs)
	i := slices.IndexFunc(legs, func(l callLeg) bool { return l.channelID == channelID })
	switch {
	case onCall && i < 0:
		legs = append(legs, callLeg{channelID: channelID, callID: callID})
	case onCall:
		legs[i].callID = callID
	case !onCall && i >= 0:
		legs = slices.Delete(legs, i, i+1)
	}
	isOnCall, now := len(legs) > 0, currentCall(legs)
	if isOnCall {
		s.onCall[agentID] = legs
	} else {
		delete(s.onCall, agentID)
	}
	s.mu.Unlock()
	if isOnCall == wasOnCall && now == was {
		return
	}
	s.storeCall(ctx, agentID, isOnCall)

	ctx, cancel := context.WithTimeout(ctx, switchPathTimeout)
	defer cancel()
	profile, err := s.store.AgentProfile(ctx, agentID)
	if err != nil {
		return
	}
	p, err := s.Presence(ctx, agentID)
	if err != nil {
		slog.WarnContext(ctx, "an agent's availability was not announced", "agentId", agentID, "error", err)
		return
	}
	s.publish(ctx, events.TypeAgentAvailability, profile, p)
}

// storeCall stores, for the other instances, that this one carries a call of the
// agent's or no longer does. A write that fails is logged and the event goes on.
func (s *Service) storeCall(ctx context.Context, agentID uuid.UUID, onCall bool) {
	if s.InstanceID == "" {
		return
	}
	// A leg's end gets the longer bound: a call ends once, and nothing reports
	// it again.
	timeout, write := switchPathTimeout, s.store.SaveCall
	if !onCall {
		timeout, write = afterCallWorkTimeout, s.store.ClearCall
	}
	s.callStore.Lock()
	defer s.callStore.Unlock()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := write(ctx, agentID, s.InstanceID); err != nil {
		slog.WarnContext(ctx, "an agent's call was not stored for the other instances",
			"agentId", agentID, "isOnCall", onCall, "error", err)
	}
}

// ClearEndedCalls forgets the calls stored as this instance's that it no longer
// carries. It runs once the switch's channels have been read, which is how an
// instance that died and came back corrects itself.
func (s *Service) ClearEndedCalls(ctx context.Context) {
	if s.InstanceID == "" {
		return
	}
	s.callStore.Lock()
	defer s.callStore.Unlock()
	s.mu.Lock()
	onCall := slices.Collect(maps.Keys(s.onCall))
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, afterCallWorkTimeout)
	defer cancel()
	if err := s.store.ClearCallsExcept(ctx, s.InstanceID, onCall); err != nil {
		slog.WarnContext(ctx, "the calls this instance no longer carries are still stored", "error", err)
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
	// by the time this arrives.
	SignalUnreachable DeviceSignal = "UNREACHABLE"
)

// state is what the signal means for the pair of booleans presence keeps.
//
// Reachability implies registration: only a registered phone is pinged at all,
// which is exactly why UNREACHABLE is not UNREGISTERED. A phone that has just
// registered is taken to be reachable until a ping says otherwise — the
// alternative is starting every phone off as broken.
func (d DeviceSignal) state() Device {
	switch d {
	case SignalRegistered, SignalReachable:
		return Device{IsRegistered: true, IsInService: true}
	case SignalUnreachable:
		return Device{IsRegistered: true}
	default:
		return Device{}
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

// NoteDevice records what the switch says about a phone without telling the
// switch anything back.
//
// For the pass that runs before presence is mirrored on connect. A phone not
// yet heard of, or that registered while the link was down, reads as
// unreachable, so an agent who is perfectly fine computes as On Break, and
// mirroring that makes the queue drop an offer already on its way to them.
func (s *Service) NoteDevice(ctx context.Context, extensionNumber string, isRegistered, isInService bool) error {
	return s.store.SaveDevice(ctx, extensionNumber, Device{IsRegistered: isRegistered, IsInService: isInService})
}

// BeginPhoneSweep opens the reading of a switch's registrations: the moment, on
// the database's clock, that NoteMissingPhones compares observations with. It
// is taken before the switch is asked.
func (s *Service) BeginPhoneSweep(ctx context.Context) (time.Time, error) {
	return s.store.Now(ctx)
}

// NoteMissingPhones records, as quietly as NoteDevice, that the phones the
// switch did not list are not registered, and returns the ones that were.
// Stored observations outlive this process, so without it a phone that went
// away unheard would stay registered for ever.
//
// A phone observed since the sweep began is left alone: another switch may have
// taken its REGISTER after this one was asked. The switches are assumed to
// share one registration table, as several instances require; listed is then
// every phone there is.
func (s *Service) NoteMissingPhones(ctx context.Context, since time.Time, listed []string) ([]string, error) {
	return s.store.MarkUnlistedDevices(ctx, since, listed)
}

// AnnounceMissingPhone tells the stream about a phone NoteMissingPhones marked.
// It observes nothing: the phone may have registered again since, on any
// switch, and then there is nothing to say.
func (s *Service) AnnounceMissingPhone(ctx context.Context, extensionNumber string) {
	dev, _, err := s.store.LoadDevice(ctx, extensionNumber)
	if err != nil {
		slog.WarnContext(ctx, "a phone that is gone was not announced", "extension", extensionNumber, "error", err)
		return
	}
	if dev.IsRegistered {
		return
	}
	if profile, p, ok := s.boundAgent(ctx, extensionNumber); ok {
		s.announceDevice(ctx, extensionNumber, SignalUnregistered, profile, p)
	}
}

// ObserveDevice records what the switch reports about a phone.
//
// A registered phone that stops answering keepalives is the agent-side failure
// that matters most: a crashed browser tab looks exactly like a working one,
// so an agent can sit in ready while every call to them fails.
func (s *Service) ObserveDevice(ctx context.Context, extensionNumber string, signal DeviceSignal) {
	if extensionNumber == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, switchPathTimeout)
	defer cancel()
	if err := s.store.SaveDevice(ctx, extensionNumber, signal.state()); err != nil {
		slog.ErrorContext(ctx, "a phone's state was not recorded",
			"extension", extensionNumber, "signal", signal, "error", err)
		return
	}
	agentID, found, err := s.store.AgentSignedInAt(ctx, extensionNumber)
	if err != nil {
		slog.ErrorContext(ctx, "who is at a phone that changed could not be read",
			"extension", extensionNumber, "signal", signal, "error", err)
		return
	}
	if !found {
		s.announceToSignedOutAgent(ctx, extensionNumber, signal)
		return
	}
	profile, err := s.store.AgentProfile(ctx, agentID)
	if err != nil {
		return
	}
	p, err := s.Presence(ctx, agentID)
	if err != nil {
		slog.ErrorContext(ctx, "a phone's change was not acted on: the agent's presence could not be read",
			"extension", extensionNumber, "agentId", agentID, "signal", signal, "error", err)
		return
	}

	// Tell the switch. Knowing a phone is gone is worth nothing while
	// mod_callcenter still believes it can ring: the queue keeps choosing that
	// agent, every call rings out to timeout, and the wallboard shows somebody
	// online who never answers.
	s.mirrorStatus(profile, p)

	// The event is the signal, not the resulting pair of booleans, which
	// cannot tell the axes apart: a phone that registered and a phone that
	// came back from being unreachable both compute to (true, true).
	s.announceDevice(ctx, extensionNumber, signal, profile, p)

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
func (s *Service) claimAnnouncement(extensionNumber string, dev Device) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if last, ok := s.announced[extensionNumber]; ok && last == dev {
		return false
	}
	s.announced[extensionNumber] = dev
	return true
}

// announceDevice publishes a phone's signal unless the stream was already told
// the state it amounts to. The payload states the signal's own state.
func (s *Service) announceDevice(ctx context.Context, extensionNumber string, signal DeviceSignal, profile Profile, p Presence) {
	dev := signal.state()
	if !s.claimAnnouncement(extensionNumber, dev) {
		return
	}
	p.IsRegistered, p.IsDeviceInService = dev.IsRegistered, dev.IsInService
	s.publish(ctx, signal.eventType(), profile, p)
}

// announceToSignedOutAgent tells the agent bound to an extension that their
// phone changed, when nobody is signed in there.
//
// An agent who has not signed in still has a phone, and a cockpit that shows
// it should hear when it registers. This only publishes: the agent is signed
// out, so there is no routing to withdraw or restore, nothing for the switch
// mirror to say, and no presence to change. An extension bound to nobody
// reaches no agent and keeps no baseline.
func (s *Service) announceToSignedOutAgent(ctx context.Context, extensionNumber string, signal DeviceSignal) {
	profile, p, ok := s.boundAgent(ctx, extensionNumber)
	// Signed in, and so not through this path: either at this very extension,
	// racing the lookup above (their sign-in carries the device state itself),
	// or somewhere else, which the restore at startup no longer permits.
	if !ok || !p.IsLoggedOut() {
		return
	}
	s.announceDevice(ctx, extensionNumber, signal, profile, p)
}

// boundAgent is the agent the configuration binds an extension to, with their
// presence; ok is false for an extension bound to nobody.
func (s *Service) boundAgent(ctx context.Context, extensionNumber string) (Profile, Presence, bool) {
	agentID, ok, err := s.store.AgentBoundTo(ctx, extensionNumber)
	if err != nil || !ok {
		return Profile{}, Presence{}, false
	}
	profile, err := s.store.AgentProfile(ctx, agentID)
	if err != nil {
		return Profile{}, Presence{}, false
	}
	p, err := s.Presence(ctx, agentID)
	return profile, p, err == nil
}

// releaseForLostDevice takes a READY agent out of routing because the switch
// no longer holds a registration for their phone.
//
// Losing a phone says nothing about the agent's intent, which is why the reason
// is DEVICE_LOST and not one of the agent's own: the platform is saying what
// happened, not putting words in their mouth.
//
// An agent who is already NOT_READY has nothing to change, and says nothing.
// An agent on a call is READY and is released like any other: the leg is the
// call actor's to finish, and the wrap-up that follows opens from wherever
// presence stands.
//
// Both facts are read inside the change, so the agent is released once however
// many instances see the loss, and not at all once the phone is back.
func (s *Service) releaseForLostDevice(ctx context.Context, agentID uuid.UUID) {
	_, err := s.change(ctx, agentID, func(p *Presence) error {
		if p.CurrentState() != StateReady || p.IsRegistered {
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
// registration gate still applies; the caller has already stored the
// registration by the time this runs, which is why the gate passes.
func (s *Service) restoreForReturnedDevice(ctx context.Context, agentID uuid.UUID) {
	_, err := s.change(ctx, agentID, func(p *Presence) error {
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
// change. It never leaves this package: it aborts the change before a row is
// written or an event published — a state event means a state changed.
var errPresenceUnchanged = errors.New("presence already stands where this would put it")

// Presence returns an agent's presence as stored, with the call this instance
// carries for them, if any.
func (s *Service) Presence(ctx context.Context, agentID uuid.UUID) (Presence, error) {
	p, err := s.store.LoadPresence(ctx, agentID)
	if err != nil {
		return Presence{}, err
	}
	return s.withCall(agentID, p), nil
}

// withCall adds the call this instance carries for an agent to their presence.
func (s *Service) withCall(agentID uuid.UUID, p Presence) Presence {
	s.mu.Lock()
	defer s.mu.Unlock()
	legs := s.onCall[agentID]
	p.IsOnCall, p.CurrentCallID = len(legs) > 0, nil
	if callID := currentCall(legs); callID != uuid.Nil {
		p.CurrentCallID = &callID
	}
	return p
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
	if rebinds || renames {
		p, err := s.store.LoadPresence(ctx, cfg.AgentID)
		if err != nil {
			return AgentConfig{}, err
		}
		if !p.IsLoggedOut() {
			return AgentConfig{}, fmt.Errorf("%w; sign the agent out first before changing the extension or name", ErrAgentSignedIn)
		}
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
	s.configMu.Lock()
	defer s.configMu.Unlock()
	if err := s.beginAgentTransition(agentID); err != nil {
		return err
	}
	defer s.endAgentWrite(agentID)
	p, err := s.store.LoadPresence(ctx, agentID)
	if err != nil {
		return err
	}
	if !p.IsLoggedOut() {
		return fmt.Errorf("%w; sign the agent out first, then delete", ErrAgentSignedIn)
	}
	profile, err := s.store.AgentProfile(ctx, agentID)
	if err != nil {
		return err
	}
	if err := s.store.DeleteAgent(ctx, agentID); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.onCall, agentID)
	s.mu.Unlock()
	s.removeAgentFromSwitch(ctx, profile.CallcenterName)
	return nil
}

// beginAgentTransition marks the agent as being changed. A delete or an update
// reads whether they are signed out only after taking the marker, so a sign-in
// served by this process cannot land between that read and the write.
func (s *Service) beginAgentTransition(agentID uuid.UUID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, busy := s.transitioning[agentID]; busy {
		return ErrAgentChanging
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
	if endsPass(err) {
		return err
	}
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
	p, err := s.store.LoadPresence(ctx, agentID)
	if err != nil {
		return
	}
	if p.ExtensionNumber == "" {
		p.ExtensionNumber = profile.ExtensionNumber
	}
	s.mirrorRegistration(profile, p)
}

// Roster returns every agent with presence and derived availability resolved.
//
// Everything comes from the database, so every instance shows the same floor;
// only the call an agent is on is this instance's to add.
func (s *Service) Roster(ctx context.Context) ([]RosterEntry, error) {
	rows, err := s.store.Roster(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrStorage, err)
	}
	for i := range rows {
		row := &rows[i]
		p := s.withCall(row.AgentID, Presence{
			State: row.State, Reason: row.Reason,
			IsRegistered: row.IsRegistered, IsDeviceInService: row.IsDeviceInService,
		})
		row.Availability = p.Availability()
		row.IsOnCall, row.CurrentCallID = p.IsOnCall, p.CurrentCallID
	}
	return rows, nil
}

// Restore reads who is where at startup. Presence itself stays in the database;
// what it does there is end a presence that has no meaning any more, one at an
// extension that is not the agent's own, from before sign-in was tied to the
// binding. No event is published, as no stream is connected yet.
func (s *Service) Restore(ctx context.Context) error {
	rows, err := s.store.Roster(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrStorage, err)
	}
	for _, row := range rows {
		if row.State == StateLoggedOut {
			continue
		}
		if row.Extension == row.DefaultExtensionNumber {
			s.mu.Lock()
			s.lastAtExtension[row.Extension] = row.AgentID
			s.mu.Unlock()
			continue
		}
		// Another instance may be serving this agent: only the presence that
		// was read is ended, not what they have moved on to since.
		p, err := s.changeStored(ctx, row.AgentID, "", func(p *Presence) error {
			if p.ExtensionNumber != row.Extension {
				return errPresenceUnchanged
			}
			return p.Logout(s.now())
		})
		if errors.Is(err, errPresenceUnchanged) {
			continue
		}
		if err != nil {
			return err
		}
		if profile, err := s.store.AgentProfile(ctx, row.AgentID); err == nil {
			s.mirrorStatus(profile, p)
		}
	}
	return nil
}

// AgentSync is how one agent came out of a pass of SyncSwitch. Err is what the
// switch refused, or what could not be read, and nil when it holds the agent as
// the database does.
type AgentSync struct {
	// AgentID is uuid.Nil for what the switch holds and the database does not.
	AgentID uuid.UUID
	// Name is the switch's name for the agent, empty when it could not be read.
	Name string
	Err  error
}

// SyncSwitch rebuilds the switch's view of every signed-in agent, their tiers
// excepted, and removes the agents it alone holds. It runs on each reconnect,
// because the switch forgets agents when it restarts and we are the source of
// truth.
//
// With only, it runs again for those agents of an earlier pass and no others:
// for one who has signed out since as well, since the switch may hold them
// Available, and for uuid.Nil the removal.
//
// An error means the pass was given up, because the switch is not ready, the
// link is down or the agents cannot be read: nothing is known of any agent then.
//
// Each agent's configuration and presence are read right before they are
// mirrored, and a change made in this process meanwhile is mirrored after them.
// Another instance on the same switch can still write in between.
func (s *Service) SyncSwitch(ctx context.Context, only []uuid.UUID) ([]AgentSync, error) {
	if s.switchCtl == nil || !s.switchCtl.IsUp() {
		return nil, esl.ErrDown
	}
	isFull := only == nil
	ids := only
	if isFull {
		var err error
		if ids, err = s.store.SignedInAgents(ctx); err != nil {
			return nil, fmt.Errorf("read the signed-in agents: %w", err)
		}
	}
	var out []AgentSync
	for _, id := range ids {
		if id == uuid.Nil {
			continue
		}
		agent, ok := s.syncAgent(ctx, id, isFull, false)
		if endsPass(agent.Err) {
			return nil, agent.Err
		}
		if ok {
			out = append(out, agent)
		}
	}
	if isFull {
		slog.InfoContext(ctx, "agent presence mirrored to the switch", "agents", len(out))
	}
	if isFull || slices.Contains(only, uuid.Nil) {
		stale, signedOut := s.removeAgentsOnlyOnSwitch(ctx)
		for _, agent := range stale {
			if endsPass(agent.Err) {
				return nil, agent.Err
			}
		}
		out = append(out, stale...)
		for _, id := range signedOut {
			agent, ok := s.syncAgent(ctx, id, false, true)
			if endsPass(agent.Err) {
				return nil, agent.Err
			}
			if ok && agent.Err != nil {
				out = append(out, agent)
			}
		}
	}
	return out, nil
}

// syncAgent mirrors one agent for SyncSwitch. It reports false for one with
// nothing to mirror: deleted, or signed out when only the signed-in are asked
// for. With isStatusOnly it writes the status and nothing else.
func (s *Service) syncAgent(ctx context.Context, agentID uuid.UUID, isSignedInOnly, isStatusOnly bool) (AgentSync, bool) {
	s.configMu.Lock()
	defer s.configMu.Unlock()
	out := AgentSync{AgentID: agentID}
	profile, err := s.store.AgentProfile(ctx, agentID)
	if errors.Is(err, ErrUnknownAgent) {
		return out, false
	}
	if err != nil {
		out.Err = fmt.Errorf("read the agent: %w", err)
		return out, true
	}
	out.Name = profile.CallcenterName
	if isSignedInOnly {
		p, err := s.store.LoadPresence(ctx, agentID)
		if err != nil {
			out.Err = fmt.Errorf("read the presence: %w", err)
			return out, true
		}
		if p.IsLoggedOut() {
			return out, false
		}
	}
	setStatus := func() error {
		lock := s.statusLock(agentID)
		lock.Lock()
		defer lock.Unlock()
		// The switch events wait for this lock, so the database gets no more
		// time than they have themselves.
		ctx, cancel := context.WithTimeout(ctx, switchPathTimeout)
		defer cancel()
		p, err := s.store.LoadPresence(ctx, agentID)
		if err != nil {
			return fmt.Errorf("read the presence: %w", err)
		}
		return s.switchCtl.SetCallcenterAgentStatus(profile.CallcenterName, p.CallcenterStatus())
	}
	if isStatusOnly {
		out.Err = setStatus()
		return out, true
	}
	// Whoever is signed in is so at the extension bound to them.
	out.Err = s.mirrorAgent(profile, profile.ExtensionNumber, setStatus)
	return out, true
}

// endsPass reports an error that every further command would get too: the
// switch is not ready, or the link is down. Not ready is recognised by
// behaviour, as this package does not import the one that speaks to the switch.
func endsPass(err error) bool {
	var e interface{ SwitchNotReady() bool }
	return errors.Is(err, esl.ErrDown) || errors.As(err, &e) && e.SwitchNotReady()
}

// removeAgentsOnlyOnSwitch deletes agents the switch holds and the database
// does not. It clears deletions made while the switch was down or whose
// command failed, and leftovers from before deletes reached the switch. A read
// that fails removes nothing, and names are compared exactly because the
// switch itself keeps names case-sensitively (probed on 2026-12-15). It returns
// what is left to remove, or the one read that failed, and the agents the switch
// holds who are signed out: it may have missed that, and still hold them
// Available.
//
// The switch is assumed to serve one database: every name it holds that this
// database does not is treated as stale.
func (s *Service) removeAgentsOnlyOnSwitch(ctx context.Context) (left []AgentSync, signedOut []uuid.UUID) {
	s.configMu.Lock()
	defer s.configMu.Unlock()
	// Read the switch first and the database second. A name created or
	// renamed after the switch list was read is therefore not in that list
	// and stays, while a name deleted after the list was read is still in it
	// and is missing from the roster, so it is removed.
	onSwitch, err := s.switchCtl.CallcenterAgents()
	if err != nil {
		return []AgentSync{{Err: fmt.Errorf("read the switch's agents: %w", err)}}, nil
	}
	rows, err := s.store.Roster(ctx)
	if err != nil {
		return []AgentSync{{Err: fmt.Errorf("read the agents to remove stale switch entries: %w", err)}}, nil
	}
	known := make(map[string]RosterEntry, len(rows))
	for _, row := range rows {
		known[row.CallcenterName] = row
	}
	removed := 0
	for _, name := range onSwitch {
		if row, ok := known[name]; ok {
			if row.State == StateLoggedOut {
				signedOut = append(signedOut, row.AgentID)
			}
			continue
		}
		if err := s.removeAgentOnSwitch(name); err != nil {
			left = append(left, AgentSync{Name: name, Err: err})
			if endsPass(err) {
				break
			}
			continue
		}
		removed++
	}
	if removed > 0 {
		slog.InfoContext(ctx, "stale callcenter agents removed from the switch", "agents", removed)
	}
	return left, signedOut
}

// ReleaseAgentsWithoutPhones reconciles READY against registration.
//
// READY is stored and survives the process; what happened to the phones
// meanwhile is learned back from the switch in the quiet pass that runs before
// this. An agent who was READY when the process stopped and whose browser
// closed in the meantime would otherwise come back READY at a phone that is
// not there — the same untruth a live registration loss produces, arrived at
// by a different route.
//
// It is separate from SyncSwitch, and the caller runs it first, for two
// reasons. Running it before the mirror pass means the status each agent is
// mirrored with is already the one their reconciled presence yields, rather
// than On Break now and a corrected event a moment later. And it is the only
// half of the reconnect that depends on having actually read the switch's
// registrations: a read that *failed* has told us nothing. SyncSwitch stays the
// mirror pass, which is safe to run either way; this is the part a caller skips
// when it could not ask.
func (s *Service) ReleaseAgentsWithoutPhones(ctx context.Context) {
	rows, err := s.store.Roster(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "agents without phones were not looked for", "error", err)
		return
	}
	for _, row := range rows {
		if row.State == StateReady && !row.IsRegistered {
			s.releaseForLostDevice(ctx, row.AgentID)
		}
	}
}

// change applies a presence transition to the stored presence, then mirrors it
// and then publishes it. The mirror never runs before the commit: the switch
// echoes its own status change, and what the echo means is read from the
// stored presence (see RingNoAnswer).
func (s *Service) change(ctx context.Context, agentID uuid.UUID, apply func(*Presence) error) (Presence, error) {
	profile, err := s.store.AgentProfile(ctx, agentID)
	if err != nil {
		return Presence{}, agentProfileError(err)
	}
	p, err := s.changeStored(ctx, agentID, "", apply)
	if err != nil {
		return p, err
	}
	s.mirrorStatus(profile, p)
	eventType := events.TypeAgentNotReady
	switch p.CurrentState() {
	case StateReady:
		eventType = events.TypeAgentReady
	case StateLoggedOut:
		eventType = events.TypeAgentLoggedOut
	}
	s.publish(ctx, eventType, profile, p)
	return p, nil
}

// changeStored writes one transition, decided against the stored presence, and
// tells nobody.
func (s *Service) changeStored(ctx context.Context, agentID uuid.UUID, signInAt string, apply func(*Presence) error) (Presence, error) {
	var before Presence
	p, err := s.store.ChangePresence(ctx, agentID, signInAt, func(p *Presence) error {
		before = *p
		return apply(p)
	})
	if err != nil {
		return s.withCall(agentID, p), err
	}
	s.mu.Lock()
	if p.IsLoggedOut() {
		delete(s.lastAtExtension, before.ExtensionNumber)
	} else {
		s.lastAtExtension[p.ExtensionNumber] = agentID
	}
	s.mu.Unlock()
	return s.withCall(agentID, p), nil
}

// Routing guards, applied to every agent the switch is told about.
//
// These are the switch's own protections against a phone that is not being
// answered, and every one of them ships disabled. Left that way, a queue
// delivers to an unattended handset forever: each caller rings out to the
// originate timeout, is offered to the same phone again, and the queue drains
// through somebody who went home. maxNoAnswerBeforeBenched is what ends that —
// the switch counts, and tells us, and we decide what it means for the agent.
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

// mirrorAgent tells the switch about an agent: their entry, their settings,
// their phone and, through setStatus, their status. A step that fails does not
// keep the rest from being tried, unless none of them can work; the error is
// every step that failed.
func (s *Service) mirrorAgent(profile Profile, extensionNumber string, setStatus func() error) error {
	name := profile.CallcenterName
	steps := []func() error{
		func() error { return s.switchCtl.AddCallcenterAgent(name) },
		// After-call work is ours, so the switch's own timer stays off.
		func() error { return s.switchCtl.SetCallcenterAgentWrapUp(name, 0) },
		// The guards the switch will not set for itself. One agent may staff
		// several queues, so these are the agent's own settings rather than any
		// queue's, which is also mod_callcenter's own shape. A per-queue RONA
		// delay has no answer when an agent's two queues disagree.
		func() error { return s.switchCtl.SetCallcenterAgentMaxNoAnswer(name, maxNoAnswerBeforeBenched) },
		func() error { return s.switchCtl.SetCallcenterAgentNoAnswerDelay(name, noAnswerDelaySec) },
		func() error { return s.switchCtl.SetCallcenterAgentRejectDelay(name, rejectDelaySec) },
		func() error { return s.switchCtl.SetCallcenterAgentBusyDelay(name, busyDelaySec) },
	}
	if extensionNumber != "" {
		steps = append(steps, func() error {
			return s.switchCtl.SetCallcenterAgentContact(name, extensionNumber, profile.IsAutoAnswer)
		})
	}
	var errs []error
	for _, step := range append(steps, setStatus) {
		err := step()
		if endsPass(err) {
			return err
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// mirrorRegistration makes the switch aware of an agent and their phone, and of
// their tiers.
func (s *Service) mirrorRegistration(profile Profile, p Presence) {
	if s.switchCtl == nil || !s.switchCtl.IsUp() {
		return
	}
	err := s.mirrorAgent(profile, p.ExtensionNumber, func() error { return s.setStatus(profile, p) })
	if err != nil {
		slog.Warn("agent not fully mirrored to the switch", "agent", profile.CallcenterName, "error", err)
	}
	if endsPass(err) {
		return
	}

	// Now, and not before: mod_callcenter refuses a tier for an agent it does
	// not know, so this is the first moment one can succeed. An agent staffed
	// while signed out has no tier until here, and without a tier they are
	// Available, in a queue, and offered nothing.
	if s.staffing != nil {
		s.staffing.ReconcileAgentTiers(context.Background(), profile.AgentID)
	}
}

func (s *Service) mirrorStatus(profile Profile, p Presence) {
	if s.switchCtl == nil || !s.switchCtl.IsUp() {
		return
	}
	slog.Debug("mirroring presence to the switch",
		"agent", profile.CallcenterName, "status", p.CallcenterStatus(),
		"state", p.CurrentState(), "isRegistered", p.IsRegistered,
		"isDeviceInService", p.IsDeviceInService)
	err := s.setStatus(profile, p)
	switch {
	case endsPass(err):
		// The sync that runs once the switch can be told reads this presence.
		slog.Debug("status left to the next switch sync", "agent", profile.CallcenterName, "error", err)
	case err != nil:
		slog.Warn("callcenter status update failed", "agent", profile.CallcenterName, "error", err)
	}
}

// statusLock is held for a status write of one agent to the switch, and by
// SyncSwitch from its read of the presence on. A change is stored before it
// waits for this, so a sync that read the older state has written it by the time
// the newer one is written (#483). One agent's slow write holds up nobody else.
func (s *Service) statusLock(agentID uuid.UUID) *sync.Mutex {
	lock, _ := s.statusLocks.LoadOrStore(agentID, &sync.Mutex{})
	return lock.(*sync.Mutex)
}

func (s *Service) setStatus(profile Profile, p Presence) error {
	lock := s.statusLock(profile.AgentID)
	lock.Lock()
	defer lock.Unlock()
	return s.switchCtl.SetCallcenterAgentStatus(profile.CallcenterName, p.CallcenterStatus())
}

// publish tells the agent's stream where they stand.
func (s *Service) publish(ctx context.Context, t events.Type, profile Profile, p Presence) {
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
	// Never true with a null account: an agent with no binding has no phone to
	// name.
	if p.IsRegistered && profile.ExtensionNumber != "" {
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

// DeviceAtExtension reports what the switch last said about a phone, whether
// or not anybody is signed in at it.
//
// Registration is a fact about the phone, not about the person: NoteDevice and
// ObserveDevice store it for every endpoint the switch lists, and neither
// asks whether an agent is logged in there. That is what makes it the right
// question for a call placed by a system on behalf of an agent who never
// signed into this application — presence would answer "nobody", and the phone
// is on the desk regardless.
//
// isKnown separates "the switch says this phone is not registered" from "we
// have never heard about this extension"; a caller that conflates them
// refuses every call made before the first registration sweep.
func (s *Service) DeviceAtExtension(ctx context.Context, extensionNumber string) (isRegistered, isInService, isKnown bool, err error) {
	d, ok, err := s.store.LoadDevice(ctx, extensionNumber)
	return d.IsRegistered, d.IsInService, ok, err
}

// AgentAtExtension reports which agent is signed in at an extension, so a leg
// being delivered there can be attributed to them.
//
// It is asked on the goroutine that consumes switch events, so it must neither
// wait for the database for long nor lose the agent to a database that is
// away: when the query fails, the answer is the last one this instance had.
func (s *Service) AgentAtExtension(ctx context.Context, extensionNumber string) (uuid.UUID, bool) {
	return s.lookUp(ctx, "extension", extensionNumber, s.store.AgentSignedInAt, s.lastAtExtension)
}

// lookUp answers a question about an agent from the database, and from the last
// answer when the database fails to.
func (s *Service) lookUp(ctx context.Context, what, key string,
	ask func(context.Context, string) (uuid.UUID, bool, error), last map[string]uuid.UUID) (uuid.UUID, bool) {
	ctx, cancel := context.WithTimeout(ctx, switchPathTimeout)
	defer cancel()
	agentID, ok, err := ask(ctx, key)

	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case err != nil:
		agentID, ok = last[key]
		slog.ErrorContext(ctx, "agent lookup failed; answering with the last known agent",
			what, key, "agentId", agentID, "isKnown", ok, "error", err)
	case ok:
		last[key] = agentID
	default:
		delete(last, key)
	}
	return agentID, ok
}

// CallcenterNameFor is the switch's own name for an agent, empty when there is
// none to be had.
//
// The reverse of AgentByCallcenterName, and needed for the same reason from
// the other side: a command aimed at mod_callcenter has to name the agent the
// way mod_callcenter knows them. Empty rather than an error: a click-to-dial
// does not fail because the switch could not be told whose call it is.
func (s *Service) CallcenterNameFor(ctx context.Context, agentID uuid.UUID) string {
	profile, err := s.store.AgentProfile(ctx, agentID)
	if err != nil {
		return ""
	}
	return profile.CallcenterName
}

// BoundExtensionFor is the phone configuration binds to an agent identity,
// which is where somebody who is not signed in can still be reached.
//
// Empty when the account has no agent identity or no phone bound to it. An
// error means the database could not be asked, never that there is no phone.
func (s *Service) BoundExtensionFor(ctx context.Context, agentID uuid.UUID) (string, error) {
	profile, err := s.store.AgentProfile(ctx, agentID)
	if errors.Is(err, ErrUnknownAgent) {
		return "", nil
	}
	return profile.ExtensionNumber, err
}

// AgentByCallcenterName resolves the switch's own name for an agent. Asked on
// the switch-event path like AgentAtExtension, and answered the same way.
func (s *Service) AgentByCallcenterName(ctx context.Context, name string) (uuid.UUID, bool) {
	return s.lookUp(ctx, "callcenterName", name, s.store.AgentNamed, s.lastNamed)
}
