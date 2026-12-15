// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/auth"
)

// csrfHeader must accompany a mutating request made with the session cookie.
// Requiring a custom header makes the request non-simple, so a cross-origin
// caller is stopped by the browser's preflight; SameSite=Lax on the cookie is
// the second layer.
//
// It is asked of the cookie and only of the cookie. That header exists to
// protect a credential the browser attaches by itself; a key is presented
// deliberately on every request and has no cookie to abuse. Which operations
// want it is not decided here — the contract says so operation by operation
// (NeedsCSRF), and this server obeys the contract.
const csrfHeader = "X-AICC-Csrf"

// actAsAgentHeader names the agent a key is working as. A key belongs to a
// system, not to a person, so the agent it acts for is a fact about the
// request rather than about the credential.
//
// A session may never send it. An account is already bound to at most one
// agent identity, so the header could only ever mean "act as somebody else",
// and that is not a capability this product has.
const actAsAgentHeader = "X-AICC-Agent-ID"

// bearerPrefix is the one credential presentation an API key uses. There is
// no X-AICC-Api-Key header any more: a bearer token is what every HTTP client
// already knows how to send, and the contract declares it as http/bearer.
const bearerPrefix = "Bearer "

// KeySubject is an authenticated API key: who it is and what it may do.
// Scopes come from the key's own grant, written down when it was issued —
// a key's capabilities are never derived from a role.
type KeySubject struct {
	KeyID   uuid.UUID
	Name    string
	Scopes  []string
	AgentID uuid.UUID
}

// KeyAuthenticator resolves a presented secret into the key that holds it,
// and records that the key was used. Any error means the credential does not
// authenticate; the caller is told INVALID_CREDENTIALS and nothing more,
// because "revoked" and "never existed" are the same answer to whoever is
// holding a secret they should not have.
//
// Nil until commit ④ installs the store-backed implementation. A deployment
// without one simply has no keys, and says so with the same 401.
type KeyAuthenticator interface {
	AuthenticateKey(ctx context.Context, secret string) (KeySubject, error)
}

// authenticate resolves the request's credential into an AuthContext.
//
// One middleware for both kinds. The old pair — requireSession, and a
// requireSessionOrAPIKey bolted onto the two routes a machine was allowed to
// reach — encoded "which credentials may reach this route" in the routing
// table, where the contract could not see it. It is the contract's answer
// now (enforceContract), and this function's only job is to say who is
// asking.
func (s *Server) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if secret, ok := bearerSecret(r); ok {
			ac, done := s.authenticateKey(w, r, secret)
			if done {
				return
			}
			next.ServeHTTP(w, r.WithContext(contextWithAuth(r.Context(), ac)))
			return
		}
		ac, done := s.authenticateSession(w, r)
		if done {
			return
		}
		next.ServeHTTP(w, r.WithContext(contextWithAuth(r.Context(), ac)))
	})
}

// bearerSecret returns the secret presented in the Authorization header.
//
// A presented bearer is answered on its own terms and never falls back to the
// cookie: a caller who sent a key meant to authenticate with it, and letting
// them continue into the session path would answer "no session" to what is
// really a bad credential.
func bearerSecret(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	if len(h) <= len(bearerPrefix) || !strings.EqualFold(h[:len(bearerPrefix)], bearerPrefix) {
		return "", false
	}
	return strings.TrimSpace(h[len(bearerPrefix):]), true
}

// authenticateSession authenticates the browser session cookie. done reports
// that the response has already been written.
func (s *Server) authenticateSession(w http.ResponseWriter, r *http.Request) (ac AuthContext, done bool) {
	cookie, err := r.Cookie(s.cfg.SessionCookie)
	if err != nil || cookie.Value == "" {
		writeError(w, http.StatusUnauthorized, CodeSessionExpired, "no session", nil)
		return AuthContext{}, true
	}

	info, err := s.auth.AuthenticateSessionInfo(r.Context(), cookie.Value)
	id, expiresAt := info.Identity, info.ExpiresAt
	switch {
	case errors.Is(err, auth.ErrSessionExpired):
		s.clearSessionCookie(w)
		writeError(w, http.StatusUnauthorized, CodeSessionExpired, "session expired", nil)
		return AuthContext{}, true
	case errors.Is(err, auth.ErrUserSuspended):
		writeError(w, http.StatusForbidden, CodeUserSuspended, "user suspended", nil)
		return AuthContext{}, true
	case err != nil:
		writeError(w, http.StatusServiceUnavailable, CodeStorageDown, "cannot verify session", nil)
		return AuthContext{}, true
	}

	// A person acts as themselves. The header is a key's way of naming the
	// agent it works for; a session sending it is asking to be somebody else,
	// and it is refused loudly rather than ignored. Ignoring it is what the
	// baseline did, and a silently discarded authorization header is the kind
	// of thing that is harmless until the day something reads it.
	if r.Header.Get(actAsAgentHeader) != "" {
		writeError(w, http.StatusForbidden, CodeAgentImpersonationNotAllowed,
			"a signed-in account acts as itself; "+actAsAgentHeader+" belongs to an API key",
			map[string]any{"header": actAsAgentHeader})
		return AuthContext{}, true
	}

	ac = AuthContext{
		Kind:             SubjectUser,
		SubjectID:        id.UserID,
		SubjectName:      id.Username,
		User:             id,
		SessionID:        info.SessionID,
		SessionExpiresAt: expiresAt,
		ActorUserID:      id.UserID,
		scopes:           grantedScopes(id.Role),
	}
	// The agent identity behind the account, resolved once. Thirteen call
	// sites used to look it up for themselves; a handler now reads a field.
	// An account with no agent keeps uuid.Nil, which is not an error here —
	// only an operation that acts as an agent refuses it, and it says
	// AGENT_REQUIRED when it does.
	if s.agentDir != nil {
		if agentID, err := s.agentDir.AgentIDForUser(r, id.UserID); err == nil {
			ac.AgentID = agentID
		}
	}
	return ac, false
}

// authenticateKey authenticates a bearer API key and resolves the agent it
// is acting for.
func (s *Server) authenticateKey(w http.ResponseWriter, r *http.Request, secret string) (ac AuthContext, done bool) {
	if s.keys == nil || secret == "" {
		writeError(w, http.StatusUnauthorized, CodeInvalidCredentials, "bad API key", nil)
		return AuthContext{}, true
	}
	subject, err := s.keys.AuthenticateKey(r.Context(), secret)
	if err != nil {
		// INVALID_CREDENTIALS rather than SESSION_EXPIRED: the code is what
		// an integration branches on, and told its session expired it would
		// go and refresh one it never had.
		writeError(w, http.StatusUnauthorized, CodeInvalidCredentials, "bad API key", nil)
		return AuthContext{}, true
	}

	ac = AuthContext{
		Kind:        SubjectKey,
		SubjectID:   subject.KeyID,
		SubjectName: subject.Name,
		AgentID:     subject.AgentID,
		scopes:      subject.Scopes,
	}
	if raw := r.Header.Get(actAsAgentHeader); raw != "" {
		agentID, err := uuid.Parse(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, CodeValidationFailed,
				actAsAgentHeader+" is not an identifier", map[string]any{"field": actAsAgentHeader})
			return AuthContext{}, true
		}
		ac.AgentID = agentID
	}
	// The person behind the agent the key is working as. Resolved here so the
	// handlers that record who did something read a field rather than each
	// asking the directory in their own way.
	if ac.AgentID != uuid.Nil && s.agentDir != nil {
		if userID, err := s.agentDir.UserIDForAgent(r, ac.AgentID); err == nil {
			ac.ActorUserID = userID
		}
	}
	return ac, false
}

// enforceQueryParams answers a query parameter value the contract does not
// allow as the binding answers an unreadable one: 400 VALIDATION_FAILED naming
// the field. It runs after the generated binding has accepted the request,
// and refuses what that binding lets through:
//
//   - an integer outside its declared minimum or maximum: a limit above the
//     bound reached a store, which silently served the default page (#622);
//   - a value outside its enum, including every value of an array parameter:
//     the binding reads an enum as any string, so status=ANSWERD reached a
//     store and came back as an empty page (#845);
//   - a date-time that is not RFC 3339 with an offset: the binding also takes
//     a bare date, read as UTC midnight, which moved a window by the
//     deployment's offset (#720); and a date-time given more than once, of
//     which the binding silently kept the first.
//
// What each parameter allows is the contract's, generated into
// api.QueryBoundsByRoute, api.QueryEnumsByRoute, api.QueryEnumArraysByRoute
// and api.QueryDateTimesByRoute: stated once, enforced here, never per
// handler. An empty value (status=, from=) is not checked, as it was not
// before: the binding and the handlers read it as no filter and no bound,
// which is what the contract says of an empty callback status. Each table is
// checked in name order, bounds first, so a request with several wrong values
// is always refused for the same one.
func (s *Server) enforceQueryParams(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path := contractRoute(r)
		route := method + " " + path
		query := r.URL.Query()
		refuse := func(name, message string, params map[string]any) {
			if params == nil {
				params = map[string]any{}
			}
			params["field"] = name
			writeError(w, http.StatusBadRequest, CodeValidationFailed, message, params)
		}

		bounds := api.QueryBoundsByRoute[route]
		for _, name := range slices.Sorted(maps.Keys(bounds)) {
			raw := query.Get(name)
			if raw == "" {
				continue
			}
			v, err := strconv.Atoi(raw)
			if err != nil {
				continue // a non-integer is the binding's own 400
			}
			if bound := bounds[name]; (bound.HasMin && v < bound.Min) || (bound.HasMax && v > bound.Max) {
				refuse(name, fmt.Sprintf("%s is outside the declared range", name), nil)
				return
			}
		}

		enums := api.QueryEnumsByRoute[route]
		for _, name := range slices.Sorted(maps.Keys(enums)) {
			raw := query.Get(name)
			if raw == "" || slices.Contains(enums[name], raw) {
				continue
			}
			refuse(name, fmt.Sprintf("%s must be one of %s", name, strings.Join(enums[name], ", ")),
				map[string]any{"rule": unknownValueRule(name)})
			return
		}

		enumArrays := api.QueryEnumArraysByRoute[route]
		for _, name := range slices.Sorted(maps.Keys(enumArrays)) {
			allowed := enumArrays[name]
			for _, raw := range query[name] {
				if raw == "" || slices.Contains(allowed, raw) {
					continue
				}
				refuse(name, fmt.Sprintf("%s must be one of %s", name, strings.Join(allowed, ", ")),
					map[string]any{"rule": unknownValueRule(name)})
				return
			}
		}

		for _, name := range api.QueryDateTimesByRoute[route] {
			values := query[name]
			if len(values) > 1 {
				refuse(name, fmt.Sprintf("%s takes one value, got %d", name, len(values)), nil)
				return
			}
			if len(values) == 0 || values[0] == "" {
				continue
			}
			if _, err := time.Parse(time.RFC3339, values[0]); err != nil {
				refuse(name, name+" must be an RFC 3339 date-time with an offset, such as 2026-12-01T00:00:00+08:00", nil)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// unknownValueRule is error.params.rule for a value outside a parameter's
// enum: UNKNOWN_ and the last word of the parameter's name, the noun its
// values are kinds of (status → UNKNOWN_STATUS, leadIntent → UNKNOWN_INTENT,
// lastOutcome → UNKNOWN_OUTCOME, language → UNKNOWN_LANGUAGE). They are the
// rules the campaign listings answered before this check existed (#621), so a
// client keyed on them still is.
func unknownValueRule(name string) string {
	last := max(strings.LastIndexFunc(name, unicode.IsUpper), 0)
	return "UNKNOWN_" + strings.ToUpper(name[last:])
}

// enforceContract is the authorization gate, and it reads the contract.
//
// It runs inside the generated wrapper, which is the first moment chi has
// resolved the route pattern — so the operation can be looked up by what it
// is rather than by a guard somebody remembered to place beside it. Every
// rule it applies (which credentials reach this operation, which scopes each
// must carry, whether the cookie needs a CSRF header) comes from
// docs/openapi.json, generated into api.OperationSecurityByRoute.
//
// That is the whole point of the change: the contract is the product, so the
// contract is what the server obeys. A route whose authorization lives in
// server.go is a rule the published API cannot state.
func (s *Server) enforceContract(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want, ok := api.SecurityForRoute(contractRoute(r))
		if !ok {
			// Fail closed. A route with no contract entry is a routing table
			// that has drifted from the contract, and guessing is how a hole
			// opens quietly. TestEveryMountedRouteDeclaresItsAuthorization makes this
			// unreachable; this is what happens if it ever is not.
			writeError(w, http.StatusInternalServerError, CodeInternal,
				"this route declares no security in the contract", nil)
			return
		}
		if want.IsAnonymous {
			next.ServeHTTP(w, r)
			return
		}

		ac, ok := authFrom(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, CodeSessionExpired, "no session", nil)
			return
		}

		need := want.SessionScopes
		if ac.Kind == SubjectKey {
			need = want.KeyScopes
		}
		if need == nil {
			// The credential has no alternative on this operation at all.
			// 401, not 403: what is missing is a credential this operation
			// takes, not permission. And it is said in words a machine can
			// act on — "session expired" would send an integration off to
			// refresh a session it never had.
			writeError(w, http.StatusUnauthorized, CodeInvalidCredentials,
				"this operation does not take "+credentialName(ac.Kind), nil)
			return
		}

		if want.NeedsCSRF && ac.Kind == SubjectUser && r.Header.Get(csrfHeader) == "" {
			writeError(w, http.StatusForbidden, CodeForbidden,
				"missing "+csrfHeader+" header", nil)
			return
		}

		for _, scope := range need {
			if !ac.Has(scope) {
				// INSUFFICIENT_SCOPE, not FORBIDDEN: it names what to fix.
				// A caller told only "forbidden" cannot tell a missing
				// capability from a rule about this particular row.
				writeError(w, http.StatusForbidden, CodeInsufficientScope,
					"this credential does not hold "+scope,
					map[string]any{"requiredScope": scope})
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// contractRoute is the contract's key for the route chi matched: the pattern
// with the server's own /api/v1 prefix removed, because the contract's paths
// are relative to it.
func contractRoute(r *http.Request) (method, path string) {
	pattern := chi.RouteContext(r.Context()).RoutePattern()
	return r.Method, strings.TrimPrefix(pattern, apiPrefix)
}

// apiPrefix is where the contract's paths are mounted.
const apiPrefix = "/api/v1"

func credentialName(kind SubjectKind) string {
	if kind == SubjectKey {
		return "an API key"
	}
	return "a browser session"
}

// clientIP is the address a sign-in and an audit row record for r: the peer
// of the connection, or, when that peer is one of the trusted proxies
// (AICC_TRUSTED_PROXIES), the client the proxy names in X-Forwarded-For.
//
// The header is read from the right, because each proxy appends the address it
// was reached from: the right-most entry is the one the trusted peer wrote, and
// whatever is to its left came from further away. Entries that are themselves
// trusted proxies are skipped, and the first one that is not is the client.
// What stands to the left of it was sent by the client, so it is never read.
// That holds only while the list names proxies alone: an address inside a
// trusted prefix is taken for a proxy, so a client there has the entry it
// wrote itself read as the next hop (.env.example says so).
// An entry reached on the way that is not an IP address makes the whole header
// untrustworthy, and the peer is recorded instead. When every entry is a
// trusted proxy, the left-most one is the furthest hop known.
//
// With no trusted proxies (the default) no header is read: anyone can send
// one, which is why middleware.RealIP is not used.
func clientIP(r *http.Request, trusted []netip.Prefix) string {
	host := r.RemoteAddr
	if i := strings.LastIndex(host, ":"); i > 0 {
		host = host[:i]
	}
	host = strings.Trim(host, "[]")
	if len(trusted) == 0 {
		return host
	}
	peer, err := netip.ParseAddr(host)
	if err != nil || !isTrustedProxy(peer, trusted) {
		return host
	}
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	client := peer
	for i := len(hops) - 1; i >= 0; i-- {
		hop := strings.TrimSpace(hops[i])
		if hop == "" && len(hops) == 1 {
			break // no header at all
		}
		addr, err := netip.ParseAddr(hop)
		if err != nil {
			return host
		}
		// A link-local client of the proxy carries its zone (fe80::1%eth0),
		// which neither a trusted prefix nor an inet column takes.
		client = addr.Unmap().WithZone("")
		if !isTrustedProxy(client, trusted) {
			break
		}
	}
	return client.String()
}

func isTrustedProxy(addr netip.Addr, trusted []netip.Prefix) bool {
	addr = addr.Unmap()
	for _, p := range trusted {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// requireAgent resolves the agent identity a request acts as, writing the
// refusal itself when there is none.
//
// This replaced agentIDFor, which asked the database on every call site. The
// answer is in the AuthContext now; what is left is the refusal, and it says
// AGENT_REQUIRED rather than FORBIDDEN — the caller is not being denied a
// capability, they are being told this operation works through an agent
// identity and the credential has none.
func requireAgent(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	ac, ok := authFrom(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeSessionExpired, "no session", nil)
		return uuid.Nil, false
	}
	if !ac.IsAgent() {
		writeError(w, http.StatusForbidden, CodeAgentRequired,
			"this operation acts through an agent identity and this credential has none", nil)
		return uuid.Nil, false
	}
	return ac.AgentID, true
}

// mustAuth is for the handlers that always run behind authentication. The
// second return is kept so a caller can still refuse rather than panic on a
// context that somehow carries nothing.
func mustAuth(w http.ResponseWriter, r *http.Request) (AuthContext, bool) {
	ac, ok := authFrom(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, CodeSessionExpired, "no session", nil)
		return AuthContext{}, false
	}
	return ac, true
}
