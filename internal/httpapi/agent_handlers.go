// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/rasonyang/ai-native-callcenter/internal/agents"
	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// AgentDirectory resolves the agent behind a signed-in user, and the person
// behind an agent identity.
type AgentDirectory interface {
	AgentIDForUser(r *http.Request, userID uuid.UUID) (uuid.UUID, error)
	// UserIDForAgent is the other direction, for AuthContext.ActorUserID.
	UserIDForAgent(r *http.Request, agentID uuid.UUID) (uuid.UUID, error)
	// QueuesForAgent lists the queues the agent staffs. The event stream needs
	// it to decide which queue-scoped events reach this subscriber.
	QueuesForAgent(r *http.Request, agentID uuid.UUID) ([]uuid.UUID, error)
	// AgentsForQueues lists every agent staffing any of the queues, once each.
	// With QueuesForAgent it is what a supervisor covers (supervisedSet).
	AgentsForQueues(r *http.Request, queueIDs []uuid.UUID) ([]uuid.UUID, error)
}

// presenceOf renders presence on the contract type.
//
// Timestamps are truncated to the second: presence moves in whole seconds and
// a screen renders it that way, so the sub-second digits would be noise on
// every event.
// The agent id is not part of agents.Presence — that type is a state, not an
// identity — so it is passed alongside. The cockpit needs it: on a call between
// two extensions both parties carry an agentId, and without knowing which one
// is the reader the screen picks the wrong side.
func presenceOf(agentID uuid.UUID, p agents.Presence) api.Presence {
	out := api.Presence{
		AgentID:      agentID,
		State:        api.AgentState(p.CurrentState()),
		Availability: api.Availability(p.Availability()),
		EnteredAt:    p.EnteredAt.UTC().Truncate(time.Second),
	}
	if p.Reason != "" {
		reason := api.NotReadyReason(p.Reason)
		out.Reason = &reason
	}
	if p.ExtensionNumber != "" {
		out.ExtensionNumber = &p.ExtensionNumber
	}
	out.WrapUpCallID = p.WrapUpCallID
	// The phone, as the switch last described it. deviceAccount names the
	// account the registration is held for, which is the extension the agent
	// is signed in at; it is null while there is no registration, so a screen
	// never has to guess whether a number it can see is actually reachable.
	out.IsDeviceRegistered = p.IsRegistered
	if p.IsRegistered && p.ExtensionNumber != "" {
		account := p.ExtensionNumber
		out.DeviceAccount = &account
	}
	return out
}

// presenceView is presenceOf as the agent reads it: the extension is theirs
// whether or not they have signed in.
//
// The agent's extension is the one signed in at, or the bound one when nobody
// is. extensionNumber names it either way, so a page knows whose phone it
// holds before anybody signs in; it is absent only when no extension is bound.
// Whether the agent is signed in is state's to say, not extensionNumber's.
//
// The registration in p is the one stored for that same extension. Nothing is
// read here: p may be the answer to a change already committed, and a read
// that failed now would report that change as refused.
func (s *Server) presenceView(agentID uuid.UUID, p agents.Presence) api.Presence {
	if p.ExtensionNumber == "" {
		p.ExtensionNumber = p.BoundExtensionNumber
	}
	out := presenceOf(agentID, p)
	if s.cfg.SIPDomain != "" {
		domain := s.cfg.SIPDomain
		out.SIPDomain = &domain
	}
	return out
}

// writePresenceUnread answers a request that needed an agent's stored presence
// or phone and could not read it.
func writePresenceUnread(w http.ResponseWriter, r *http.Request, err error) {
	slog.ErrorContext(r.Context(), "agent presence not read", "error", err)
	writeError(w, http.StatusServiceUnavailable, CodeStorageDown, "cannot read the agent's presence", nil)
}

func (s *Server) agentIDFor(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	return requireAgent(w, r)
}

func (s *Server) AgentLogin(w http.ResponseWriter, r *http.Request) {
	agentID, ok := s.agentIDFor(w, r)
	if !ok {
		return
	}
	// The body is optional and has no properties: an agent signs in at the
	// extension configuration binds to them. A request that names one, or
	// anything else, is refused here rather than quietly corrected, before
	// presence is touched.
	if r.ContentLength != 0 {
		var req map[string]json.RawMessage
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, CodeValidationFailed, "malformed request body", nil)
			return
		}
		if len(req) > 0 {
			writeError(w, http.StatusUnprocessableEntity, CodeValidationFailed,
				"sign-in takes no properties: the agent signs in at the extension bound to them", nil)
			return
		}
	}

	p, err := s.agents.Login(r.Context(), agentID)
	s.writePresence(w, r, agentID, p, err)
}

func (s *Server) AgentLogout(w http.ResponseWriter, r *http.Request) {
	agentID, ok := s.agentIDFor(w, r)
	if !ok {
		return
	}
	p, err := s.agents.SignOut(r.Context(), agentID)
	s.writePresence(w, r, agentID, p, err)
}

func (s *Server) AgentReady(w http.ResponseWriter, r *http.Request) {
	agentID, ok := s.agentIDFor(w, r)
	if !ok {
		return
	}
	p, err := s.agents.Ready(r.Context(), agentID)
	s.writePresence(w, r, agentID, p, err)
}

func (s *Server) AgentNotReady(w http.ResponseWriter, r *http.Request) {
	agentID, ok := s.agentIDFor(w, r)
	if !ok {
		return
	}
	var req struct {
		Reason agents.Reason `json:"reason"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeValidationFailed,
			"reason is required", map[string]any{"field": "reason"})
		return
	}
	if req.Reason == "" {
		req.Reason = agents.ReasonBreak
	}

	p, err := s.agents.NotReady(r.Context(), agentID, req.Reason)
	s.writePresence(w, r, agentID, p, err)
}

// GetAgentWrapUp serves the record waiting on this agent.
//
// It is what a reloaded cockpit reads to know there is still after-call work
// to confirm: the state lives on the server, so refreshing the page is not a
// way past it. 204 when there is nothing.
func (s *Server) GetAgentWrapUp(w http.ResponseWriter, r *http.Request) {
	agentID, ok := s.agentIDFor(w, r)
	if !ok {
		return
	}
	callID, hasCall, err := s.agents.WrapUpCall(r.Context(), agentID)
	if err != nil {
		writePresenceUnread(w, r, err)
		return
	}
	if !hasCall || s.ledger == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	wrapUp, err := s.ledger.GetWrapUp(r.Context(), callID, agentID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// The call is known and the record is not: after-call work began
			// before this was written, or the open failed. Either way there is
			// nothing to show yet, and confirming will create one.
			w.WriteHeader(http.StatusNoContent)
			return
		}
		slog.ErrorContext(r.Context(), "cannot read the after-call record",
			"error", err, "callId", callID, "agentId", agentID)
		writeError(w, http.StatusInternalServerError, CodeStorageDown, "cannot read the wrap-up", nil)
		return
	}
	writeJSON(w, http.StatusOK, currentWrapUpToAPI(wrapUp))
}

// AgentWrapUp confirms the after-call work for the call the agent just
// finished and returns them to ready.
//
// The record already exists — the platform opened it when the call ended, with
// the disposition it would file on the agent's behalf — so this changes only
// what the agent sent and marks it confirmed. Nothing is required: pressing
// Done without touching anything is an agent saying the defaults are right,
// and that is a different fact from never having looked, which is what
// isConfirmed keeps.
//
// The call comes from the platform, never from the request: letting a client
// name one would let any agent write a disposition onto any call. The one a
// request names is only compared, so that a note is not filed on the next call.
func (s *Server) AgentWrapUp(w http.ResponseWriter, r *http.Request) {
	agentID, ok := s.agentIDFor(w, r)
	if !ok {
		return
	}
	var req api.WrapUpRequest
	// The body is optional, and one of unknown length (chunked) may turn out to
	// be empty.
	if r.ContentLength != 0 {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, CodeValidationFailed, "malformed request body", nil)
			return
		}
	}

	callID, hasCall, err := s.agents.WrapUpCall(r.Context(), agentID)
	if err != nil {
		writePresenceUnread(w, r, err)
		return
	}
	if !hasCall {
		writeError(w, http.StatusConflict, CodeAgentNotInWrapUp,
			"there is no finished call to file this against", nil)
		return
	}
	if req.CallID != nil && *req.CallID != callID {
		writeError(w, http.StatusConflict, CodeWrapUpCallMismatch,
			"the call named is not the one this would be filed against", nil)
		return
	}
	if s.ledger == nil {
		writeError(w, http.StatusServiceUnavailable, CodeStorageDown, "cannot file the wrap-up", nil)
		return
	}

	if _, err := s.ledger.ConfirmWrapUp(r.Context(), callID, agentID,
		trimmed(req.DispositionCode), trimmed(req.Note)); err != nil {
		if errors.Is(err, store.ErrUnknownDisposition) {
			writeError(w, http.StatusUnprocessableEntity, CodeValidationFailed,
				"no such disposition", map[string]any{"field": "dispositionCode"})
			return
		}
		slog.ErrorContext(r.Context(), "wrap-up not recorded",
			"error", err, "callId", callID, "agentId", agentID)
		writeError(w, http.StatusServiceUnavailable, CodeStorageDown, "cannot file the wrap-up", nil)
		return
	}

	p, err := s.agents.EndWrapUp(r.Context(), agentID, callID)
	s.writePresence(w, r, agentID, p, err)
}

// trimmed passes an optional field through, keeping the difference between
// "not sent" and "sent empty": the first leaves the record alone, the second
// is an agent clearing what was there.
func trimmed(v *string) *string {
	if v == nil {
		return nil
	}
	out := strings.TrimSpace(*v)
	return &out
}

func (s *Server) GetAgentPresence(w http.ResponseWriter, r *http.Request) {
	agentID, ok := s.agentIDFor(w, r)
	if !ok {
		return
	}
	p, err := s.agents.Presence(r.Context(), agentID)
	if err != nil {
		writePresenceUnread(w, r, err)
		return
	}
	s.writePresence(w, r, agentID, p, nil)
}

func (s *Server) ListAgents(w http.ResponseWriter, r *http.Request) {
	ac, ok := mustAuth(w, r)
	if !ok {
		return
	}
	set, ok := s.supervisedLive(w, r, ac)
	if !ok {
		return
	}
	rows, err := s.agents.Roster(r.Context())
	if err != nil {
		slog.ErrorContext(r.Context(), "roster failed", "error", err)
		writeError(w, http.StatusServiceUnavailable, CodeStorageDown, "cannot read the roster", nil)
		return
	}
	if set != nil {
		rows = slices.DeleteFunc(rows, func(row agents.RosterEntry) bool { return !set.CoversAgent(row.AgentID) })
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": rows})
}

// ForceLogoutAgent lets a supervisor sign somebody else out, which is how an
// abandoned phone stops absorbing calls.
func (s *Server) ForceLogoutAgent(w http.ResponseWriter, r *http.Request, agentID uuid.UUID) {
	ac, ok := mustAuth(w, r)
	if !ok || !s.maySuperviseAgent(w, r, ac, agentID) {
		return
	}
	p, err := s.agents.Logout(r.Context(), agentID)
	s.writePresence(w, r, agentID, p, err)
}

//
// Agent configuration. Administration owns the agent↔extension binding: it is
// static, so it is edited here rather than chosen at sign-in.
//

// CreateAgent gives an account an agent identity.
func (s *Server) CreateAgent(w http.ResponseWriter, r *http.Request) {
	var in api.AgentWrite
	if !decode(w, r, &in) {
		return
	}
	if in.UserID == nil {
		writeError(w, http.StatusUnprocessableEntity, CodeValidationFailed,
			"userId is required", map[string]any{"field": "userId"})
		return
	}
	cfg, err := s.agents.CreateAgent(r.Context(), agentConfigFrom(uuid.Nil, *in.UserID, in))
	s.writeAgentConfig(w, r, cfg, err, http.StatusCreated)
}

func (s *Server) UpdateAgent(w http.ResponseWriter, r *http.Request, agentID uuid.UUID) {
	var in api.AgentWrite
	if !decode(w, r, &in) {
		return
	}
	// The account behind an agent identity never changes; only what the
	// switch needs to reach them does.
	cfg, err := s.agents.UpdateAgent(r.Context(), agentConfigFrom(agentID, uuid.Nil, in))
	s.writeAgentConfig(w, r, cfg, err, http.StatusOK)
}

// DeleteAgent removes an agent identity, leaving the account alone.
func (s *Server) DeleteAgent(w http.ResponseWriter, r *http.Request, agentID uuid.UUID) {
	if err := s.agents.DeleteAgent(r.Context(), agentID); err != nil {
		s.writeAgentConfigError(w, r, err)
		return
	}
	s.hub.EndSupervising(uuid.Nil, agentID)
	w.WriteHeader(http.StatusNoContent)
}

func agentConfigFrom(agentID, userID uuid.UUID, in api.AgentWrite) agents.AgentConfig {
	cfg := agents.AgentConfig{
		AgentID:            agentID,
		UserID:             userID,
		CallcenterName:     in.CallcenterName,
		DefaultExtensionID: in.DefaultExtensionID,
	}
	if in.IsAutoAnswer != nil {
		cfg.IsAutoAnswer = *in.IsAutoAnswer
	}
	return cfg
}

func (s *Server) writeAgentConfig(
	w http.ResponseWriter, r *http.Request, cfg agents.AgentConfig, err error, status int,
) {
	if err != nil {
		s.writeAgentConfigError(w, r, err)
		return
	}
	writeJSON(w, status, api.Agent{
		AgentID:            cfg.AgentID,
		UserID:             cfg.UserID,
		CallcenterName:     cfg.CallcenterName,
		IsAutoAnswer:       cfg.IsAutoAnswer,
		DefaultExtensionID: cfg.DefaultExtensionID,
	})
}

// writeAgentConfigError maps configuration failures onto the API vocabulary. A
// unique violation means the operator bound a phone somebody already has, or
// gave an account a second agent identity.
func (s *Server) writeAgentConfigError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, agents.ErrValidation):
		writeError(w, http.StatusUnprocessableEntity, CodeValidationFailed, err.Error(), nil)
	case errors.Is(err, agents.ErrAgentSignedIn):
		writeError(w, http.StatusConflict, CodeConflict, err.Error(), nil)
	case errors.Is(err, agents.ErrAgentChanging):
		writeError(w, http.StatusConflict, CodeConflict, err.Error(), nil)
	case errors.Is(err, pgx.ErrNoRows):
		writeError(w, http.StatusNotFound, CodeNotFound, "no such agent", nil)
	// Here an agent names an extension that does not exist; in writeCatalogError
	// the same constraint is the delete of an extension an agent works at.
	case violatesConstraint(err, "fk_agents_extensions"):
		writeError(w, http.StatusUnprocessableEntity, CodeValidationFailed, "no such extension",
			map[string]any{"field": "defaultExtensionId", "rule": "EXTENSION_NOT_FOUND"})
	case violatesConstraint(err, "fk_agents_users"):
		writeError(w, http.StatusUnprocessableEntity, CodeValidationFailed, "no such user",
			map[string]any{"field": "userId", "rule": "USER_NOT_FOUND"})
	case isUniqueViolation(err):
		writeError(w, http.StatusConflict, CodeConflict,
			"that extension or account already has an agent", nil)
	default:
		slog.ErrorContext(r.Context(), "agent configuration failed", "error", err)
		writeError(w, http.StatusServiceUnavailable, CodeStorageDown, "cannot save the agent", nil)
	}
}

// writePresence maps service errors onto the API error vocabulary.
func (s *Server) writePresence(w http.ResponseWriter, r *http.Request, agentID uuid.UUID, p agents.Presence, err error) {
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, s.presenceView(agentID, p))
	case errors.Is(err, auth.ErrUserSuspended):
		writeError(w, http.StatusForbidden, CodeUserSuspended, "user suspended", nil)
	case errors.Is(err, agents.ErrUnknownAgent):
		writeError(w, http.StatusForbidden, CodeForbidden, "this account is not an agent", nil)
	case errors.Is(err, agents.ErrExtensionInUse):
		writeError(w, http.StatusConflict, CodeExtensionInUse,
			"another agent is signed in at that extension", nil)
	case errors.Is(err, agents.ErrNoExtensionBound):
		writeError(w, http.StatusConflict, CodeConflict,
			"no extension is bound to this agent", nil)
	case errors.Is(err, agents.ErrAlreadyLoggedIn):
		writeError(w, http.StatusConflict, CodeAgentAlreadyLoggedIn, "already signed in", nil)
	case errors.Is(err, agents.ErrAgentChanging):
		writeError(w, http.StatusConflict, CodeConflict, err.Error(), nil)
	case errors.Is(err, agents.ErrNotLoggedIn):
		writeError(w, http.StatusConflict, CodeAgentNotLoggedIn, "not signed in", nil)
	case errors.Is(err, agents.ErrOnCall):
		writeAgentOnCall(w)
	case errors.Is(err, agents.ErrDeviceNotRegistered):
		// A conflict with the state of the world, not a bad request: nothing
		// about the call was wrong, there is simply no phone to take one on.
		writeError(w, http.StatusConflict, CodeDeviceNotRegistered,
			"no phone is registered for this agent", nil)
	case errors.Is(err, agents.ErrUnknownReason):
		writeError(w, http.StatusUnprocessableEntity, CodeValidationFailed,
			"unknown not-ready reason", map[string]any{"field": "reason"})
	case errors.Is(err, agents.ErrStorage):
		slog.ErrorContext(r.Context(), "agent state not recorded", "error", err)
		writeError(w, http.StatusServiceUnavailable, CodeStorageDown,
			"cannot record the change", nil)
	default:
		slog.ErrorContext(r.Context(), "agent request failed", "error", err)
		writeError(w, http.StatusInternalServerError, CodeInternal, "unexpected error", nil)
	}
}
