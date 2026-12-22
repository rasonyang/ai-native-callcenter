// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/auth"
)

// contextWithIdentity builds the AuthContext the authentication middleware
// would have built for a signed-in account, so a handler test exercises the
// handler rather than the door.
//
// The optional agent id is what the middleware resolves from the account's
// agent binding: pass one where the account takes calls, and leave it out
// where it does not — an administrator, or a supervisor who is not staffed.
// It is a parameter rather than a lookup because these tests call handlers
// directly and never pass through authentication.
func contextWithIdentity(ctx context.Context, id auth.Identity, agentID ...uuid.UUID) context.Context {
	ac := AuthContext{
		Kind:        SubjectUser,
		SubjectID:   id.UserID,
		SubjectName: id.Username,
		User:        id,
		scopes:      grantedScopes(id.Role),
	}
	if len(agentID) > 0 {
		ac.AgentID = agentID[0]
	}
	return contextWithAuth(ctx, ac)
}

// The contract decides who may reach an operation, and it is read at the
// route rather than guessed: a route the contract does not declare is refused
// rather than let through, and a subject missing the scope is told which one.
func TestTheContractDecidesWhoReachesAnOperation(t *testing.T) {
	t.Parallel()
	reached := false
	handler := (&Server{}).enforceContract(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			reached = true
			w.WriteHeader(http.StatusOK)
		}))

	tests := []struct {
		name    string
		pattern string
		method  string
		auth    *AuthContext
		want    int
		code    ErrorCode
	}{
		{
			name: "a route the contract does not declare fails closed",
			// Not in the contract at any method: guessing here is how a hole
			// opens quietly.
			pattern: "/api/v1/not-in-the-contract", method: http.MethodGet,
			auth: &AuthContext{Kind: SubjectUser, scopes: api.AllScopes},
			want: http.StatusInternalServerError, code: CodeInternal,
		},
		{
			name:    "an anonymous operation needs nothing",
			pattern: "/api/v1/auth/login", method: http.MethodPost,
			auth: nil, want: http.StatusOK,
		},
		{
			name:    "a subject without the scope is told which one",
			pattern: "/api/v1/cdrs", method: http.MethodGet,
			auth: &AuthContext{Kind: SubjectUser, scopes: grantedScopes(auth.RoleAgent)},
			want: http.StatusForbidden, code: CodeInsufficientScope,
		},
		{
			name:    "a subject with it passes",
			pattern: "/api/v1/cdrs", method: http.MethodGet,
			auth: &AuthContext{Kind: SubjectUser, scopes: grantedScopes(auth.RoleSupervisor)},
			want: http.StatusOK,
		},
		{
			name:    "a key cannot reach an operation with no bearer alternative",
			pattern: "/api/v1/auth/logout", method: http.MethodPost,
			auth: &AuthContext{Kind: SubjectKey, scopes: api.AllScopes},
			want: http.StatusUnauthorized, code: CodeInvalidCredentials,
		},
		{
			name:    "a mutating session request without the CSRF header is refused",
			pattern: "/api/v1/auth/logout", method: http.MethodPost,
			auth: &AuthContext{Kind: SubjectUser, scopes: api.AllScopes},
			want: http.StatusForbidden, code: CodeForbidden,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reached = false
			r := httptest.NewRequest(tt.method, tt.pattern, nil)
			rctx := chi.NewRouteContext()
			rctx.RoutePatterns = []string{tt.pattern}
			ctx := context.WithValue(r.Context(), chi.RouteCtxKey, rctx)
			if tt.auth != nil {
				ctx = contextWithAuth(ctx, *tt.auth)
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r.WithContext(ctx))

			if w.Code != tt.want {
				t.Fatalf("status = %d, want %d: %s", w.Code, tt.want, w.Body)
			}
			if tt.code != "" {
				if code := errorCodeOf(t, w); code != string(tt.code) {
					t.Errorf("code = %q, want %q", code, tt.code)
				}
			}
			if (w.Code == http.StatusOK) != reached {
				t.Errorf("reached the handler = %v on status %d", reached, w.Code)
			}
		})
	}
}

func TestParseLastEventID(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		header string
		query  string
		want   int64
	}{
		{"absent", "", "", 0},
		{"header wins", "42", "7", 42},
		{"query fallback", "", "7", 7},
		{"garbage", "not-a-number", "", 0},
		{"whitespace tolerated", " 15 ", "", 15},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			target := "/api/v1/events"
			if tt.query != "" {
				target += "?lastEventId=" + tt.query
			}
			r := httptest.NewRequest(http.MethodGet, target, nil)
			if tt.header != "" {
				r.Header.Set("Last-Event-ID", tt.header)
			}
			if got := parseLastEventID(r); got != tt.want {
				t.Errorf("parseLastEventID() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestParseTypes(t *testing.T) {
	t.Parallel()
	got := parseTypes("PARTY_RINGING, AGENT_READY ,")
	if len(got) != 2 || got[0] != "PARTY_RINGING" || got[1] != "AGENT_READY" {
		t.Errorf("parseTypes() = %v, want [PARTY_RINGING AGENT_READY]", got)
	}
	if parseTypes("") != nil {
		t.Error("parseTypes(\"\") should be nil")
	}
}

func TestClientIP(t *testing.T) {
	t.Parallel()
	trusted := []netip.Prefix{
		netip.MustParsePrefix("127.0.0.1/32"),
		netip.MustParsePrefix("10.130.0.0/24"),
		netip.MustParsePrefix("fd00::/8"),
	}
	tests := []struct {
		name    string
		remote  string
		xff     []string // X-Forwarded-For lines, in order; nil sends none
		trusted []netip.Prefix
		want    string
	}{
		{name: "v4 peer", remote: "192.168.1.5:51234", want: "192.168.1.5"},
		{name: "v6 peer", remote: "[::1]:8080", want: "::1"},
		{name: "no trusted proxies: the header is not read",
			remote: "127.0.0.1:40000", xff: []string{"203.0.113.9"}, want: "127.0.0.1"},
		{name: "a trusted peer names the client",
			remote: "127.0.0.1:40000", xff: []string{"203.0.113.9"}, trusted: trusted, want: "203.0.113.9"},
		{name: "trusted hops are skipped from the right",
			remote: "127.0.0.1:40000", xff: []string{"203.0.113.9, 10.130.0.4"}, trusted: trusted, want: "203.0.113.9"},
		{name: "what the client wrote left of its address is not read",
			remote: "127.0.0.1:40000", xff: []string{"198.51.100.1, not-an-ip, 203.0.113.9"}, trusted: trusted,
			want: "203.0.113.9"},
		{name: "several header lines are one list",
			remote: "127.0.0.1:40000", xff: []string{"198.51.100.1", "203.0.113.9, 10.130.0.4"}, trusted: trusted,
			want: "203.0.113.9"},
		{name: "a peer that is not trusted is recorded whatever the header says",
			remote: "192.0.2.7:40000", xff: []string{"203.0.113.9"}, trusted: trusted, want: "192.0.2.7"},
		{name: "a trusted peer with no header is the client",
			remote: "127.0.0.1:40000", trusted: trusted, want: "127.0.0.1"},
		{name: "a header that does not parse gives the peer",
			remote: "127.0.0.1:40000", xff: []string{"203.0.113.9:4711"}, trusted: trusted, want: "127.0.0.1"},
		{name: "an empty entry gives the peer",
			remote: "127.0.0.1:40000", xff: []string{"203.0.113.9, "}, trusted: trusted, want: "127.0.0.1"},
		{name: "every hop trusted: the left-most is the furthest known",
			remote: "127.0.0.1:40000", xff: []string{"10.130.0.9, 10.130.0.4"}, trusted: trusted, want: "10.130.0.9"},
		{name: "a v6 proxy naming a mapped v4 client",
			remote: "[fd00::2]:40000", xff: []string{"::ffff:203.0.113.9"}, trusted: trusted, want: "203.0.113.9"},
		{name: "a link-local client is recorded without its zone",
			remote: "127.0.0.1:40000", xff: []string{"fe80::1%eth0"}, trusted: trusted, want: "fe80::1"},
	}
	for _, tt := range tests {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = tt.remote
		for _, v := range tt.xff {
			r.Header.Add("X-Forwarded-For", v)
		}
		if got := clientIP(r, tt.trusted); got != tt.want {
			t.Errorf("%s: clientIP(%q, X-Forwarded-For %q) = %q, want %q", tt.name, tt.remote, tt.xff, got, tt.want)
		}
	}
}

// The grant a login hands out is derived, not invented: docs/auth/scopemap.py
// computes each role's set from what that role could reach before scopes
// existed, and this pins the result so the two cannot drift in silence.
//
// The AI-outbound scope is called out on its own because it is the one that
// bit: it is enforced inside a handler rather than by the contract's security
// block, so nothing in the routing table would have shown an agent quietly
// gaining the ability to launch outbound bot campaigns.
func TestALoginsGrantIsTheDerivedOne(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		role auth.Role
		want int
	}{
		{auth.RoleAgent, 8},
		{auth.RoleSupervisor, 22},
		{auth.RoleAdmin, 29},
	} {
		got := grantedScopes(tc.role)
		if len(got) != tc.want {
			t.Errorf("%s holds %d scopes, want %d: %v\n"+
				"Run `python3 docs/auth/scopemap.py` — it prints the derivation "+
				"and enumerates every widening and narrowing against the baseline.",
				tc.role, len(got), tc.want, got)
		}
	}
	if len(api.AllScopes) != 29 {
		t.Errorf("the vocabulary has %d scopes, want 29", len(api.AllScopes))
	}

	if slices.Contains(grantedScopes(auth.RoleAgent), api.ScopeCallsCreateAI) {
		t.Error("an agent holds calls:create:ai — starting the bot on a number is " +
			"an operations decision, not an agent's click-to-dial")
	}
	for _, role := range []auth.Role{auth.RoleSupervisor, auth.RoleAdmin} {
		if !slices.Contains(grantedScopes(role), api.ScopeCallsCreateAI) {
			t.Errorf("%s does not hold calls:create:ai, which they could do before", role)
		}
	}
}
