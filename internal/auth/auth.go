// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/netip"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/rasonyang/ai-native-callcenter/internal/store/queries"
)

// Role is the authorization level of a user.
type Role string

// Roles, ordered by privilege.
const (
	RoleAgent      Role = "AGENT"
	RoleSupervisor Role = "SUPERVISOR"
	RoleAdmin      Role = "ADMIN"
)

var roleRank = map[Role]int{RoleAgent: 1, RoleSupervisor: 2, RoleAdmin: 3}

// Valid reports whether r is a known role.
func (r Role) Valid() bool { _, ok := roleRank[r]; return ok }

// Status values of a user account.
const (
	StatusActive    = "ACTIVE"
	StatusSuspended = "SUSPENDED"
)

// Identity is the authenticated principal carried through a request.
type Identity struct {
	UserID      uuid.UUID `json:"userId"`
	Username    string    `json:"username"`
	DisplayName string    `json:"displayName"`
	Role        Role      `json:"role"`
	// Locale is the stored preference, or DefaultLocale when there is none.
	Locale string `json:"locale"`
}

// DefaultLocale is what an account that never chose a UI locale reads as,
// everywhere the account is read (owner decisions on #289). Saving such an
// account back unchanged stores it, which reads the same.
const DefaultLocale = "en"

// localeOf is the stored locale, or the default where none was chosen.
func localeOf(stored *string) string {
	if stored == nil || *stored == "" {
		return DefaultLocale
	}
	return *stored
}

// Errors returned by the service. Handlers map them to API error codes.
var (
	ErrInvalidCredentials = errors.New("invalid credentials")
	ErrSessionExpired     = errors.New("session expired")
	ErrUserSuspended      = errors.New("user suspended")
)

// SessionEnd reports sessions that stopped being accepted. A non-nil
// SessionID names one browser session (a sign-out); a zero SessionID means
// every session of UserID ended (a password change).
type SessionEnd struct {
	UserID    uuid.UUID
	SessionID uuid.UUID
}

// Service issues and validates sessions.
type Service struct {
	q          *queries.Queries
	sessionTTL time.Duration

	mu           sync.RWMutex
	onSessionEnd func(SessionEnd)
}

// NewService builds a Service.
func NewService(q *queries.Queries, sessionTTL time.Duration) *Service {
	return &Service{q: q, sessionTTL: sessionTTL}
}

// OnSessionEnded registers the listener told when sessions stop being
// accepted. It is set once at composition; nil means nobody is listening
// (a CLI command changing a password needs no live stream ended).
func (s *Service) OnSessionEnded(fn func(SessionEnd)) {
	s.mu.Lock()
	s.onSessionEnd = fn
	s.mu.Unlock()
}

func (s *Service) sessionEnded(end SessionEnd) {
	s.mu.RLock()
	fn := s.onSessionEnd
	s.mu.RUnlock()
	if fn != nil && end.UserID != uuid.Nil {
		fn(end)
	}
}

// Login verifies credentials and issues a session token.
//
// The returned token is the raw cookie value; only its SHA-256 digest is
// stored, so a database leak cannot be replayed as a session.
func (s *Service) Login(ctx context.Context, username, password, userAgent string, ip netip.Addr) (token string, id Identity, err error) {
	user, err := s.q.GetUserByUsername(ctx, username)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// Spend comparable time on unknown users so timing does not leak
			// which usernames exist.
			_, _ = VerifyPassword(password, dummyHash)
			return "", Identity{}, ErrInvalidCredentials
		}
		return "", Identity{}, fmt.Errorf("get user: %w", err)
	}

	ok, err := VerifyPassword(password, user.PasswordHash)
	if err != nil || !ok {
		return "", Identity{}, ErrInvalidCredentials
	}
	if user.Status == StatusSuspended {
		return "", Identity{}, ErrUserSuspended
	}

	token, hash, err := newToken()
	if err != nil {
		return "", Identity{}, err
	}

	var ipVal *netip.Addr
	if ip.IsValid() {
		ipVal = &ip
	}
	var uaVal *string
	if userAgent != "" {
		uaVal = &userAgent
	}

	if _, err := s.q.CreateSession(ctx, queries.CreateSessionParams{
		ID:        uuid.Must(uuid.NewV7()),
		UserID:    user.ID,
		TokenHash: hash,
		UserAgent: uaVal,
		IP:        ipVal,
		ExpiresAt: pgtype.Timestamptz{Time: time.Now().Add(s.sessionTTL), Valid: true},
	}); err != nil {
		return "", Identity{}, fmt.Errorf("create session: %w", err)
	}

	if err := s.q.TouchUserLogin(ctx, user.ID); err != nil {
		return "", Identity{}, fmt.Errorf("touch login: %w", err)
	}

	return token, identityOf(user), nil
}

// Authenticate resolves a session token to its identity.
func (s *Service) Authenticate(ctx context.Context, token string) (Identity, error) {
	id, _, err := s.AuthenticateSession(ctx, token)
	return id, err
}

// AuthenticatedSession is what a valid session token resolves to: who the
// account is, which session row it is, and when that session expires.
type AuthenticatedSession struct {
	Identity  Identity
	SessionID uuid.UUID
	ExpiresAt time.Time
}

// AuthenticateSessionInfo resolves a session token to its identity, row and
// expiry. The row id is what lets a stream end with *this* session's sign-out
// while another session of the same account keeps streaming.
func (s *Service) AuthenticateSessionInfo(ctx context.Context, token string) (AuthenticatedSession, error) {
	row, err := s.q.GetSessionByTokenHash(ctx, hashToken(token))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return AuthenticatedSession{}, ErrSessionExpired
		}
		return AuthenticatedSession{}, fmt.Errorf("get session: %w", err)
	}
	if row.User.Status == StatusSuspended {
		return AuthenticatedSession{}, ErrUserSuspended
	}
	return AuthenticatedSession{
		Identity:  identityOf(row.User),
		SessionID: row.Session.ID,
		ExpiresAt: row.Session.ExpiresAt.Time,
	}, nil
}

// AuthenticateSession is Authenticate plus when the session stops being
// accepted.
//
// A sibling rather than a wider Authenticate, so no existing caller has to
// care. The expiry exists because a credential minted *for* a session must
// not outlive it: a phone's SIP session follows the browser's, and the only
// place that knows when the browser's ends is the row this query already
// reads. Deriving it from "now plus the TTL" at the point of issue would hand
// a phone a fresh twelve hours in the eleventh hour of a session.
func (s *Service) AuthenticateSession(ctx context.Context, token string) (Identity, time.Time, error) {
	info, err := s.AuthenticateSessionInfo(ctx, token)
	if err != nil {
		return Identity{}, time.Time{}, err
	}
	return info.Identity, info.ExpiresAt, nil
}

// Logout revokes a single session and tells the listener which one ended.
// Other sessions of the same account are untouched.
func (s *Service) Logout(ctx context.Context, token string) error {
	hash := hashToken(token)
	// Read the row before deleting it so the notification can name the one
	// session that ended. A missing or unreadable row still gets deleted: the
	// delete is the revocation and must not depend on the lookup.
	row, _ := s.q.GetSessionByTokenHash(ctx, hash)
	if err := s.q.DeleteSession(ctx, hash); err != nil {
		return err
	}
	if row.Session.ID != uuid.Nil {
		s.sessionEnded(SessionEnd{UserID: row.User.ID, SessionID: row.Session.ID})
	}
	return nil
}

// PurgeExpiredSessions deletes sessions past their expiry and reports how many
// rows were removed.
func (s *Service) PurgeExpiredSessions(ctx context.Context) (int64, error) {
	return s.q.DeleteExpiredSessions(ctx)
}

func identityOf(u queries.User) Identity {
	return Identity{
		UserID:      u.ID,
		Username:    u.Username,
		DisplayName: u.DisplayName,
		Role:        Role(u.Role),
		Locale:      localeOf(u.Locale),
	}
}

// newToken returns a fresh session token and its stored digest.
func newToken() (token string, hash []byte, err error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", nil, fmt.Errorf("read token: %w", err)
	}
	token = base64.RawURLEncoding.EncodeToString(buf)
	return token, hashToken(token), nil
}

func hashToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// dummyHash is a valid argon2id hash of a random value, used to equalize the
// cost of the unknown-user path.
const dummyHash = "$argon2id$v=19$m=65536,t=1,p=4$c29tZXNhbHR2YWx1ZXh4$Q2hlY2tzdW1QbGFjZWhvbGRlclZhbHVlMDAwMDAwMDA"
