// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/rasonyang/ai-native-callcenter/internal/agents"
	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
)

type loginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type loginResponse struct {
	User               auth.Identity `json:"user"`
	IsDeviceRegistered bool          `json:"isDeviceRegistered"`
	DeviceAccount      *string       `json:"deviceAccount"`
}

// deviceOf answers what the switch holds for ac's agent identity.
func (s *Server) deviceOf(r *http.Request, ac AuthContext) (isRegistered bool, account *string, err error) {
	if s.agents == nil || !ac.IsAgent() {
		return false, nil, nil
	}
	// Registration is a fact about the phone, not about presence: the agent
	// has not necessarily signed in (POST /agent/login), and the phone is on
	// the desk regardless. The number the phone registers as is the one bound
	// to the agent; a session is only ever issued for that extension.
	ext, err := s.agents.BoundExtensionFor(r.Context(), ac.AgentID)
	if err != nil || ext == "" {
		return false, nil, err
	}
	if isRegistered, _, _, err := s.agents.DeviceAtExtension(r.Context(), ext); err != nil || !isRegistered {
		return false, nil, err
	}
	return true, &ext, nil
}

func (s *Server) Login(w http.ResponseWriter, r *http.Request) {
	var req loginRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, CodeValidationFailed, "malformed request body", nil)
		return
	}
	req.Username = strings.TrimSpace(req.Username)
	if req.Username == "" || req.Password == "" {
		writeError(w, http.StatusUnprocessableEntity, CodeValidationFailed,
			"username and password are required", map[string]any{"field": "username"})
		return
	}

	ip, _ := netip.ParseAddr(clientIP(r, s.trustedProxies))
	token, id, err := s.auth.Login(r.Context(), req.Username, req.Password, r.UserAgent(), ip)
	switch {
	case errors.Is(err, auth.ErrInvalidCredentials):
		writeError(w, http.StatusUnauthorized, CodeInvalidCredentials, "invalid credentials", nil)
		return
	case errors.Is(err, auth.ErrUserSuspended):
		writeError(w, http.StatusForbidden, CodeUserSuspended, "user suspended", nil)
		return
	case err != nil:
		slog.ErrorContext(r.Context(), "login failed", "error", err)
		writeError(w, http.StatusServiceUnavailable, CodeStorageDown, "cannot issue session", nil)
		return
	}

	// The request is anonymous, so the agent behind the account is looked up
	// here. Having none is an answer (pgx.ErrNoRows); a read that fails is
	// logged and never refuses the login.
	var ac AuthContext
	ac.AgentID, err = s.agentDir.AgentIDForUser(r, id.UserID)
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	resp := loginResponse{User: id}
	if err == nil {
		resp.IsDeviceRegistered, resp.DeviceAccount, err = s.deviceOf(r, ac)
	}
	if err != nil {
		slog.WarnContext(r.Context(), "cannot read the agent's phone for the login", "userId", id.UserID, "error", err)
	}

	s.setSessionCookie(w, token)
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) Logout(w http.ResponseWriter, r *http.Request) {
	// Signing out of the page signs the whole agent out: presence, a
	// monitoring leg at their phone, the phone, then the web session. Presence
	// is asked first, and an agent on a call is refused with nothing undone.
	if ac, ok := authFrom(r.Context()); ok && ac.IsAgent() {
		if err := s.signOwnAgentOut(r, ac.AgentID); errors.Is(err, agents.ErrOnCall) {
			writeAgentOnCall(w)
			return
		}
	}
	if cookie, err := r.Cookie(s.cfg.SessionCookie); err == nil {
		if err := s.auth.Logout(r.Context(), cookie.Value); err != nil {
			slog.ErrorContext(r.Context(), "logout failed", "error", err)
		}
	}
	s.clearSessionCookie(w)
	w.WriteHeader(http.StatusNoContent)
}

func writeAgentOnCall(w http.ResponseWriter) {
	writeError(w, http.StatusConflict, CodeAgentOnCall, "the agent is on a call", nil)
}

// signOwnAgentOut is signAgentOut for an agent signing themselves out. The one
// error it returns is agents.ErrOnCall, having changed nothing; every other
// failure is logged and continued past, as there.
func (s *Server) signOwnAgentOut(r *http.Request, agentID uuid.UUID) error {
	const reason = "logout"
	// Read before presence forgets the seat they are signed in at.
	phone := s.phoneToStopMonitoringAt(r, agentID, reason)
	if s.agents != nil {
		_, err := s.agents.SignOut(r.Context(), agentID)
		if errors.Is(err, agents.ErrOnCall) {
			return err
		}
		logPresenceSignOut(r, agentID, reason, err)
	}
	s.endMonitoringAt(r, phone)
	s.revokeSIPSession(r, agentID, reason)
	return nil
}

// signAgentOut ends everything an agent's sign-out ends, on a call or not: a
// monitoring leg at their phone, presence, then the phone credential.
//
// Shared by password reset and user suspension. Every failure here is logged
// and continued past: the password change or suspension must still take effect
// when the agent service or the credential store cannot be reached, and the
// states left behind expire by themselves (or, for a suspended account, can be
// retried by saving it again).
//
// Presence goes before the credential, and a live run decided it. Revoking the
// credential flushes the registration, the switch answers with
// sofia::unregister, and a READY agent losing their phone is moved to NOT_READY
// with reason DEVICE_LOST — which is true of a phone that crashed and a lie
// about a person who is being signed out. Signing presence out first means the
// DEVICE_UNREGISTERED that follows finds nobody READY and has nothing to report.
func (s *Server) signAgentOut(r *http.Request, agentID uuid.UUID, reason string) {
	s.endMonitoringAt(r, s.phoneToStopMonitoringAt(r, agentID, reason))
	if s.agents != nil {
		_, err := s.agents.Logout(r.Context(), agentID)
		logPresenceSignOut(r, agentID, reason, err)
	}
	s.revokeSIPSession(r, agentID, reason)
}

// phoneToStopMonitoringAt is the phone an agent listens in from, or empty when
// there is none or nothing can end a monitoring leg.
//
// A supervisor listening in hears the call over an established dialog, which
// neither the presence sign-out nor the revoked credential ends: it kept a
// signed-out phone on the call until the call ended (#203). The phone is the
// one they listen from, so it is resolved before presence is signed out,
// because that forgets the seat they were signed in at.
func (s *Server) phoneToStopMonitoringAt(r *http.Request, agentID uuid.UUID, reason string) string {
	if s.agents == nil || s.calls == nil {
		return ""
	}
	extension, err := s.monitoringPhoneOf(r.Context(), agentID)
	if err != nil {
		slog.ErrorContext(r.Context(), "could not end the agent's monitoring on "+reason,
			"agentId", agentID, "error", err)
	}
	return extension
}

func (s *Server) endMonitoringAt(r *http.Request, extension string) {
	if extension != "" {
		s.calls.EndMonitoring(r.Context(), extension)
	}
}

// logPresenceSignOut logs a presence sign-out that failed. Already signed out
// is the state the sign-out asks for, not a failure: a person who signed out of
// the cockpit and then out of the page is the ordinary way this happens.
func logPresenceSignOut(r *http.Request, agentID uuid.UUID, reason string, err error) {
	if err != nil && !errors.Is(err, agents.ErrNotLoggedIn) {
		slog.ErrorContext(r.Context(), "could not sign the agent out of presence on "+reason,
			"agentId", agentID, "error", err)
	}
}

// revokeSIPSession ends the agent's phone credential. Leaving it behind would
// keep a closed tab registered and ringing for whatever is left of the
// session's lifetime, which is the exact thing one-session-per-agent exists to
// prevent.
func (s *Server) revokeSIPSession(r *http.Request, agentID uuid.UUID, reason string) {
	if s.sipSessions == nil {
		return
	}
	if err := s.sipSessions.Revoke(r.Context(), agentID); err != nil {
		slog.ErrorContext(r.Context(), "could not revoke the sip session on "+reason,
			"agentId", agentID, "error", err)
	}
}

func (s *Server) GetMe(w http.ResponseWriter, r *http.Request) {
	ac, ok := mustAuth(w, r)
	if !ok {
		return
	}
	isRegistered, account, err := s.deviceOf(r, ac)
	if err != nil {
		writePresenceUnread(w, r, err)
		return
	}
	scopes := ac.Scopes()
	if scopes == nil {
		scopes = []string{}
	}
	slices.Sort(scopes)
	me := api.MeResponse{
		Subject: api.AuthSubject{
			Kind: api.AuthSubjectKind(ac.Kind),
			ID:   ac.SubjectID,
			Name: ac.SubjectName,
		},
		Scopes:             scopes,
		QueueIDs:           []uuid.UUID{},
		IsDeviceRegistered: isRegistered,
		DeviceAccount:      account,
	}
	if ac.Kind == SubjectUser {
		id := ac.User
		me.User = &api.Identity{
			UserID:      id.UserID,
			Username:    id.Username,
			DisplayName: id.DisplayName,
			Role:        api.Role(id.Role),
			Locale:      id.Locale,
		}
	}
	if ac.IsAgent() {
		agentID := ac.AgentID
		me.AgentID = &agentID
		queueIDs, err := s.agentDir.QueuesForAgent(r, agentID)
		if err != nil {
			slog.ErrorContext(r.Context(), "cannot resolve staffed queues", "error", err, "agentId", agentID)
			writeError(w, http.StatusInternalServerError, CodeStorageDown, "cannot read your queues", nil)
			return
		}
		if queueIDs != nil {
			me.QueueIDs = queueIDs
		}
	}
	writeJSON(w, http.StatusOK, me)
}

func (s *Server) GetSystemHealth(w http.ResponseWriter, _ *http.Request) {
	// Trunks are read here rather than managed anywhere: a gateway is defined
	// in the switch's own profile configuration, which this application does
	// not write (migration 00021). An operator whose outbound calls are
	// failing needs to know whether the trunk is there, and the switch is the
	// only thing that knows.
	//
	// An empty list when the switch cannot be reached, not an error: the rest
	// of this answer is still true, and a screen that fails wholesale because
	// one card cannot be filled tells the reader less than one that says so.
	trunks := []telephony.Trunk{}
	if s.trunks != nil {
		if found, err := s.trunks.Trunks(); err == nil {
			trunks = found
		} else {
			slog.Warn("cannot read the switch's trunks", "error", err)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sseClients": s.hub.SubscriberCount(),
		"oldestSeq":  s.hub.OldestSeq(),
		"trunks":     trunks,
	})
}

func (s *Server) setSessionCookie(w http.ResponseWriter, token string) {
	http.SetCookie(w, &http.Cookie{
		Name:     s.cfg.SessionCookie,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   s.cfg.SecureCookies,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(s.cfg.SessionTTL.Seconds()),
	})
}

func (s *Server) clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     s.cfg.SessionCookie,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   s.cfg.SecureCookies,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
}
