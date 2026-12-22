// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/auth"
)

// SubjectKind is what authenticated a request. There are two kinds and they
// are equals: a person signed in with a browser session, and a system holding
// an API key. Business code reads capabilities, never this — the kind exists
// because a record of who did something has to say which of the two it was,
// and because a handful of operations are genuinely about a session.
type SubjectKind string

const (
	// SubjectUser is a person, authenticated by the session cookie.
	SubjectUser SubjectKind = "USER"
	// SubjectKey is a system, authenticated by a bearer API key. The value is
	// API_KEY, not KEY: it is stored in audit_logs.subject_kind and read by
	// people, and "KEY" beside "USER" reads like a kind of person.
	SubjectKey SubjectKind = "API_KEY"
)

// AuthContext is who is making a request and what they may do. It is built
// once, by the authentication middleware, and is the only thing a handler
// asks about authorization: no handler reads a role, and none re-derives an
// agent identity.
//
// Roles have not disappeared from the product — an account still has one, and
// /auth/me still reports it — but a role is now only the map that turns a
// login into scopes (grantedScopes). Nothing downstream of this type branches
// on one.
type AuthContext struct {
	// Kind is USER or KEY.
	Kind SubjectKind

	// SubjectID identifies the subject within its kind: a user id, or a key
	// id. The two are different spaces and must never be mixed in one column
	// — which is why the audit trail records the kind beside the id.
	SubjectID uuid.UUID

	// SubjectName is what to call the subject in a log line or an audit row:
	// a username, or a key's name.
	SubjectName string

	// SessionID identifies the browser session row that authenticated this
	// request; zero for an API key. A stream is keyed by it so signing out of
	// one session ends that session's stream and leaves the account's other
	// sessions streaming.
	SessionID uuid.UUID

	// SessionExpiresAt is when a browser session stops being accepted. Zero
	// for a key, which does not expire on a clock — it is revoked, or it is
	// not.
	//
	// It is here because a credential minted for a session has to end with it:
	// an agent's phone is signed in for exactly as long as the person is, and
	// the alternative — "now plus the session TTL" at the moment of issue —
	// quietly extends a session that is nearly over.
	SessionExpiresAt time.Time

	// User is the account behind a browser session. A key has none, and the
	// zero value is the honest answer rather than an invented account. Only
	// the operations that are genuinely about a session read it.
	User auth.Identity

	// AgentID is the agent identity this request acts as, or uuid.Nil when
	// the subject acts as no agent. For a session it is the agent bound to
	// the account, resolved once here rather than thirteen times downstream.
	// For a key it is the agent named in X-AICC-Agent-ID.
	//
	// It is separate from SubjectID on purpose: a supervisor is a subject
	// with no agent, and a key acting for an agent is one subject working as
	// somebody else's identity. Collapsing the two is what made "is this
	// call yours?" ask about the account instead of the agent.
	AgentID uuid.UUID

	// ActorUserID is the person this request's work is recorded against.
	//
	// Three columns predate keys and mean "a user did this":
	// callbacks.handled_by, contacts.updated_by, quality_reviews.reviewer_id.
	// A key working as an agent writes that agent's person into them, so the
	// columns keep meaning exactly what they always meant and no key id ever
	// enters the user id space (ruling 2). It is uuid.Nil for a key naming no
	// agent, which those columns take as "nobody" — they are provenance, not
	// authorization.
	//
	// For a session it is the signed-in account, which is SubjectID. The
	// separate field is not redundancy: it is the difference between "who
	// authenticated" and "whose work this is", and collapsing them is what
	// would let a key id be written where a person is expected.
	ActorUserID uuid.UUID

	// scopes is what this subject may do, sorted and deduplicated.
	scopes []string
}

// widenedBy names, for a range of reads, the wider ranges that include it: a
// credential granted only a wider one reaches an operation that names the
// narrower. No range of calls:read includes calls:read:own, which is reading
// as an agent and not a smaller view of the floor.
var widenedBy = map[string][]string{
	api.ScopeCallsReadQueue:   {api.ScopeCallsReadAll},
	api.ScopeHistoryReadQueue: {api.ScopeHistoryReadAll},
	api.ScopeHistoryReadOwn:   {api.ScopeHistoryReadQueue, api.ScopeHistoryReadAll},
}

// Has reports whether the subject holds a scope, or a range that includes it.
func (a AuthContext) Has(scope string) bool {
	if slices.Contains(a.scopes, scope) {
		return true
	}
	return slices.ContainsFunc(widenedBy[scope], func(wider string) bool {
		return slices.Contains(a.scopes, wider)
	})
}

// IsAgent reports whether this request acts as an agent identity.
func (a AuthContext) IsAgent() bool { return a.AgentID != uuid.Nil }

// Scopes returns what the subject holds, for the answer /auth/me gives and
// for an audit row. The copy keeps a caller from editing the request's own
// authorization.
func (a AuthContext) Scopes() []string { return slices.Clone(a.scopes) }

type contextKey int

const (
	authKey contextKey = iota
	// requestNoteKey carries the request log's note (request_log.go).
	requestNoteKey
)

// authFrom returns the AuthContext carried by ctx.
func authFrom(ctx context.Context) (AuthContext, bool) {
	ac, ok := ctx.Value(authKey).(AuthContext)
	return ac, ok
}

// contextWithAuth attaches an AuthContext to ctx.
func contextWithAuth(ctx context.Context, ac AuthContext) context.Context {
	noteSubject(ctx, ac)
	return context.WithValue(ctx, authKey, ac)
}

// IsActingForAPerson reports whether this request has a person to record its
// work against: a signed-in account, or a key naming the agent it works for.
// A key that named nobody has not.
func (a AuthContext) IsActingForAPerson() bool { return a.ActorUserID != uuid.Nil }

// actorOrNil is ActorUserID for a nullable provenance column: nil rather than
// a zero uuid, so "nobody" is stored as nothing and not as an id that looks
// like an account.
func (a AuthContext) actorOrNil() *uuid.UUID {
	if a.ActorUserID == uuid.Nil {
		return nil
	}
	id := a.ActorUserID
	return &id
}
