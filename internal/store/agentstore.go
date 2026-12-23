// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/rasonyang/ai-native-callcenter/internal/agents"
	"github.com/rasonyang/ai-native-callcenter/internal/store/queries"
)

// AgentStore adapts the generated queries to the agents service, keeping
// database types out of the domain package.
type AgentStore struct {
	q    *queries.Queries
	pool *pgxpool.Pool
}

// Agents returns the agent-facing view of the store.
func (s *Store) Agents() *AgentStore { return &AgentStore{q: s.Queries, pool: s.Pool} }

// LoadPresence reads an agent's stored presence with their phone. An agent who
// has never signed in reads as logged out rather than as missing.
func (a *AgentStore) LoadPresence(ctx context.Context, agentID uuid.UUID) (agents.Presence, error) {
	return loadPresence(ctx, a.q, agentID)
}

func loadPresence(ctx context.Context, q *queries.Queries, agentID uuid.UUID) (agents.Presence, error) {
	row, err := q.GetAgentPresence(ctx, agentID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return agents.Presence{}, nil
		}
		return agents.Presence{}, fmt.Errorf("%w: get agent presence: %w", agents.ErrStorage, err)
	}
	p := agents.Presence{
		EnteredAt:         row.EnteredAt.Time,
		WrapUpCallID:      row.WrapUpCallID,
		LastWrapUpCallID:  row.LastWrapUpCallID,
		IsRegistered:      row.IsRegistered,
		IsDeviceInService: row.IsInService,
	}
	if row.State != nil {
		p.State = agents.State(*row.State)
	}
	if row.Reason != nil {
		p.Reason = agents.Reason(*row.Reason)
	}
	if row.ExtensionNumber != nil {
		p.ExtensionNumber = *row.ExtensionNumber
	}
	if row.BoundExtensionNumber != nil {
		p.BoundExtensionNumber = *row.BoundExtensionNumber
	}
	if row.OnCallInstanceID != nil {
		p.OnCallInstanceID = *row.OnCallInstanceID
	}
	return p, nil
}

// ChangePresence applies one transition to an agent's stored presence in one
// transaction: the row is locked, handed to apply, and written back with its
// history. An error from apply changes nothing and is returned as it is, with
// the presence it was decided against.
//
// signInAt is the extension a sign-in is for, empty for every other change:
// sign-ins at one extension wait for each other, and one made while another
// agent holds it is agents.ErrExtensionInUse.
func (a *AgentStore) ChangePresence(ctx context.Context, agentID uuid.UUID, signInAt string,
	apply func(*agents.Presence) error) (agents.Presence, error) {
	failed := func(what string, err error) (agents.Presence, error) {
		return agents.Presence{}, fmt.Errorf("%w: %s: %w", agents.ErrStorage, what, err)
	}
	tx, err := a.pool.Begin(ctx)
	if err != nil {
		return failed("begin presence change", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := a.q.WithTx(tx)

	if err := q.EnsureAgentState(ctx, agentID); err != nil {
		return failed("create agent state", err)
	}
	if err := q.LockAgentState(ctx, agentID); err != nil {
		return failed("lock agent state", err)
	}
	before, err := loadPresence(ctx, q, agentID)
	if err != nil {
		return agents.Presence{}, err
	}
	if signInAt != "" {
		if err := q.LockExtension(ctx, signInAt); err != nil {
			return failed("lock extension", err)
		}
		holder, err := q.GetAgentSignedInAt(ctx, &signInAt)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return failed("read who holds the extension", err)
		}
		if err == nil && holder != agentID {
			return before, agents.ErrExtensionInUse
		}
	}

	p := before
	if err := apply(&p); err != nil {
		return before, err
	}
	row, err := q.UpdateAgentState(ctx, queries.UpdateAgentStateParams{
		AgentID:          agentID,
		State:            string(p.CurrentState()),
		Reason:           optional(string(p.Reason)),
		ExtensionNumber:  optional(p.ExtensionNumber),
		EnteredAt:        timestamp(p.EnteredAt),
		WrapUpCallID:     p.WrapUpCallID,
		LastWrapUpCallID: p.LastWrapUpCallID,
	})
	if err != nil {
		return failed("update agent state", err)
	}
	// What the caller goes on to report is what every instance now reads.
	p.EnteredAt = row.EnteredAt.Time
	logStateChange(ctx, tx, a.q, agentID, p)
	if err := tx.Commit(ctx); err != nil {
		return failed("commit presence change", err)
	}
	return p, nil
}

// logStateChange closes the previous history row and opens a new one, so
// occupancy reporting sees contiguous intervals. History is for reporting:
// losing a row must not fail the agent's request, so it is written in a
// savepoint and a failure is only logged.
func logStateChange(ctx context.Context, tx pgx.Tx, q *queries.Queries, agentID uuid.UUID, p agents.Presence) {
	err := pgx.BeginFunc(ctx, tx, func(savepoint pgx.Tx) error {
		q := q.WithTx(savepoint)
		if err := q.CloseAgentStateLog(ctx, queries.CloseAgentStateLogParams{
			AgentID:  agentID,
			ExitedAt: timestamp(p.EnteredAt),
		}); err != nil {
			return fmt.Errorf("close agent state log: %w", err)
		}
		if _, err := q.OpenAgentStateLog(ctx, queries.OpenAgentStateLogParams{
			AgentID:   agentID,
			State:     string(p.CurrentState()),
			Reason:    optional(string(p.Reason)),
			EnteredAt: timestamp(p.EnteredAt),
		}); err != nil {
			return fmt.Errorf("open agent state log: %w", err)
		}
		return nil
	})
	if err != nil {
		slog.WarnContext(ctx, "agent state history not recorded", "agentId", agentID, "error", err)
	}
}

// SaveCall stores that the instance carries the agent's call.
func (a *AgentStore) SaveCall(ctx context.Context, agentID uuid.UUID, instanceID string) error {
	if err := a.q.SetAgentCallInstance(ctx, queries.SetAgentCallInstanceParams{
		AgentID: agentID, InstanceID: instanceID,
	}); err != nil {
		return fmt.Errorf("%w: save the agent's call: %w", agents.ErrStorage, err)
	}
	return nil
}

// ClearCall forgets the agent's call where it is still stored as the instance's.
func (a *AgentStore) ClearCall(ctx context.Context, agentID uuid.UUID, instanceID string) error {
	if err := a.q.ClearAgentCallInstance(ctx, queries.ClearAgentCallInstanceParams{
		AgentID: agentID, InstanceID: instanceID,
	}); err != nil {
		return fmt.Errorf("%w: clear the agent's call: %w", agents.ErrStorage, err)
	}
	return nil
}

// ClearCallsExcept forgets every call stored as the instance's but those of the
// agents in onCall.
func (a *AgentStore) ClearCallsExcept(ctx context.Context, instanceID string, onCall []uuid.UUID) error {
	if err := a.q.ClearAgentCallsExcept(ctx, queries.ClearAgentCallsExceptParams{
		InstanceID: instanceID,
		// Never nil: a NULL array compares as unknown and would clear nothing.
		OnCall: append([]uuid.UUID{}, onCall...),
	}); err != nil {
		return fmt.Errorf("%w: clear the calls no longer carried: %w", agents.ErrStorage, err)
	}
	return nil
}

// AgentSignedInAt reads who is signed in at an extension; ok is false when
// nobody is.
func (a *AgentStore) AgentSignedInAt(ctx context.Context, extensionNumber string) (agentID uuid.UUID, ok bool, err error) {
	id, err := a.q.GetAgentSignedInAt(ctx, &extensionNumber)
	return found(id, err, "get agent signed in at an extension")
}

// AgentNamed reads the agent mod_callcenter knows by a name.
func (a *AgentStore) AgentNamed(ctx context.Context, callcenterName string) (agentID uuid.UUID, ok bool, err error) {
	id, err := a.q.GetAgentByCallcenterName(ctx, callcenterName)
	return found(id, err, "get agent by callcenter name")
}

// SignedInAgents lists every agent who is signed in.
func (a *AgentStore) SignedInAgents(ctx context.Context) ([]uuid.UUID, error) {
	ids, err := a.q.ListSignedInAgents(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: list signed-in agents: %w", agents.ErrStorage, err)
	}
	return ids, nil
}

// LoadDevice reads what a switch last said about a phone; ok is false when no
// switch has mentioned it.
func (a *AgentStore) LoadDevice(ctx context.Context, extensionNumber string) (d agents.Device, ok bool, err error) {
	row, err := a.q.GetExtensionDevice(ctx, extensionNumber)
	if errors.Is(err, pgx.ErrNoRows) {
		return agents.Device{}, false, nil
	}
	if err != nil {
		return agents.Device{}, false, fmt.Errorf("%w: get extension device: %w", agents.ErrStorage, err)
	}
	return agents.Device{IsRegistered: row.IsRegistered, IsInService: row.IsInService}, true, nil
}

// SaveDevice records what a switch just said about a phone.
func (a *AgentStore) SaveDevice(ctx context.Context, extensionNumber string, d agents.Device) error {
	if err := a.q.UpsertExtensionDevice(ctx, queries.UpsertExtensionDeviceParams{
		ExtensionNumber: extensionNumber,
		IsRegistered:    d.IsRegistered,
		IsInService:     d.IsInService,
	}); err != nil {
		return fmt.Errorf("%w: save extension device: %w", agents.ErrStorage, err)
	}
	return nil
}

// Now is the database's clock, which every instance shares.
func (a *AgentStore) Now(ctx context.Context) (time.Time, error) {
	now, err := a.q.GetDatabaseTime(ctx)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: read the database's clock: %w", agents.ErrStorage, err)
	}
	return now.Time, nil
}

// MarkUnlistedDevices marks as not registered every phone that is not in
// listed and has not been observed since, and returns the ones it changed.
func (a *AgentStore) MarkUnlistedDevices(ctx context.Context, since time.Time, listed []string) ([]string, error) {
	lost, err := a.q.MarkUnlistedDevices(ctx, queries.MarkUnlistedDevicesParams{
		Since: timestamp(since),
		// Never nil: a NULL array compares as unknown and would mark nothing.
		Listed: append([]string{}, listed...),
	})
	if err != nil {
		return nil, fmt.Errorf("%w: mark unlisted devices: %w", agents.ErrStorage, err)
	}
	return lost, nil
}

func found(id uuid.UUID, err error, what string) (uuid.UUID, bool, error) {
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, false, nil
	}
	if err != nil {
		return uuid.Nil, false, fmt.Errorf("%w: %s: %w", agents.ErrStorage, what, err)
	}
	return id, true, nil
}

// AgentProfile reads the configuration behind one agent.
func (a *AgentStore) AgentProfile(ctx context.Context, agentID uuid.UUID) (agents.Profile, error) {
	row, err := a.q.GetAgent(ctx, agentID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return agents.Profile{}, fmt.Errorf("%w: get agent: %w", agents.ErrUnknownAgent, err)
		}
		return agents.Profile{}, fmt.Errorf("%w: get agent: %w", agents.ErrStorage, err)
	}
	user, err := a.q.GetUserByID(ctx, row.UserID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return agents.Profile{}, fmt.Errorf("%w: get agent user: %w", agents.ErrUnknownAgent, err)
		}
		return agents.Profile{}, fmt.Errorf("%w: get agent user: %w", agents.ErrStorage, err)
	}
	profile := agents.Profile{
		AgentID:        row.ID,
		UserID:         row.UserID,
		UserStatus:     user.Status,
		CallcenterName: row.CallcenterName,
		DisplayName:    user.DisplayName,
		IsAutoAnswer:   row.IsAutoAnswer,
	}
	// The bound phone is configuration, not a sign-in choice. A missing
	// binding is not an error here: the caller reports it when the agent
	// tries to sign in.
	if row.DefaultExtensionID != nil {
		ext, err := a.q.GetExtension(ctx, *row.DefaultExtensionID)
		if err != nil {
			return agents.Profile{}, fmt.Errorf("%w: get agent extension: %w", agents.ErrStorage, err)
		}
		profile.ExtensionNumber = ext.Number
		profile.ExtensionID = row.DefaultExtensionID
	}
	return profile, nil
}

// AgentBoundTo reads which agent the configuration binds an extension to. The
// binding is unique (uq_agents_default_extension), so there is at most one;
// ok is false for an extension bound to nobody.
func (a *AgentStore) AgentBoundTo(ctx context.Context, extensionNumber string) (agentID uuid.UUID, ok bool, err error) {
	id, err := a.q.GetAgentByExtensionNumber(ctx, extensionNumber)
	return found(id, err, "get agent by extension")
}

// CreateAgent stores a new agent identity.
func (a *AgentStore) CreateAgent(ctx context.Context, cfg agents.AgentConfig) (agents.AgentConfig, error) {
	row, err := a.q.CreateAgent(ctx, queries.CreateAgentParams{
		ID:                 uuid.Must(uuid.NewV7()),
		UserID:             cfg.UserID,
		CallcenterName:     cfg.CallcenterName,
		IsAutoAnswer:       cfg.IsAutoAnswer,
		DefaultExtensionID: cfg.DefaultExtensionID,
	})
	if err != nil {
		return agents.AgentConfig{}, fmt.Errorf("create agent: %w", err)
	}
	return agentConfigOf(row), nil
}

// UpdateAgent rewrites one agent's configuration.
func (a *AgentStore) UpdateAgent(ctx context.Context, cfg agents.AgentConfig) (agents.AgentConfig, error) {
	row, err := a.q.UpdateAgent(ctx, queries.UpdateAgentParams{
		ID:                 cfg.AgentID,
		CallcenterName:     cfg.CallcenterName,
		IsAutoAnswer:       cfg.IsAutoAnswer,
		DefaultExtensionID: cfg.DefaultExtensionID,
	})
	if err != nil {
		return agents.AgentConfig{}, fmt.Errorf("update agent: %w", err)
	}
	return agentConfigOf(row), nil
}

// DeleteAgent removes an agent identity. Removing nothing is reported as
// pgx.ErrNoRows, which is this package's word for a 404 — deleting an agent
// that is not there used to answer 204 (C34).
func (a *AgentStore) DeleteAgent(ctx context.Context, agentID uuid.UUID) error {
	rows, err := a.q.DeleteAgent(ctx, agentID)
	if err != nil {
		return fmt.Errorf("delete agent: %w", err)
	}
	if rows == 0 {
		return pgx.ErrNoRows
	}
	return nil
}

func agentConfigOf(row queries.Agent) agents.AgentConfig {
	return agents.AgentConfig{
		AgentID:            row.ID,
		UserID:             row.UserID,
		CallcenterName:     row.CallcenterName,
		IsAutoAnswer:       row.IsAutoAnswer,
		DefaultExtensionID: row.DefaultExtensionID,
	}
}

// Roster reads every agent with their persisted presence.
func (a *AgentStore) Roster(ctx context.Context) ([]agents.RosterEntry, error) {
	rows, err := a.q.ListAgentRoster(ctx)
	if err != nil {
		return nil, fmt.Errorf("list agent roster: %w", err)
	}

	out := make([]agents.RosterEntry, 0, len(rows))
	for _, row := range rows {
		entry := agents.RosterEntry{
			AgentID:            row.AgentID,
			UserID:             row.UserID,
			Username:           row.Username,
			DisplayName:        row.DisplayName,
			State:              agents.State(row.State),
			EnteredAt:          row.EnteredAt.Time,
			CallcenterName:     row.CallcenterName,
			IsAutoAnswer:       row.IsAutoAnswer,
			DefaultExtensionID: row.DefaultExtensionID,
		}
		if row.DefaultExtensionNumber != nil {
			entry.DefaultExtensionNumber = *row.DefaultExtensionNumber
		}
		if row.Reason != nil {
			entry.Reason = agents.Reason(*row.Reason)
		}
		if row.ExtensionNumber != nil {
			entry.Extension = *row.ExtensionNumber
		}
		entry.WrapUpCallID = row.WrapUpCallID
		entry.IsRegistered, entry.IsDeviceInService = row.IsRegistered, row.IsInService
		out = append(out, entry)
	}
	return out, nil
}

func timestamp(t time.Time) pgtype.Timestamptz {
	if t.IsZero() {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{Time: t, Valid: true}
}
