// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/rasonyang/ai-native-callcenter/internal/agents"
	"github.com/rasonyang/ai-native-callcenter/internal/store/queries"
)

// AgentStore adapts the generated queries to the agents service, keeping
// database types out of the domain package.
type AgentStore struct{ q *queries.Queries }

// Agents returns the agent-facing view of the store.
func (s *Store) Agents() *AgentStore { return &AgentStore{q: s.Queries} }

// LoadPresence reads an agent's persisted presence. An agent who has never
// signed in reads as logged out rather than as missing.
func (a *AgentStore) LoadPresence(ctx context.Context, agentID uuid.UUID) (agents.Presence, error) {
	row, err := a.q.GetAgentState(ctx, agentID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return agents.Presence{}, nil
		}
		return agents.Presence{}, fmt.Errorf("get agent state: %w", err)
	}
	return presenceFromRow(row), nil
}

// SavePresence writes an agent's presence.
func (a *AgentStore) SavePresence(ctx context.Context, agentID uuid.UUID, p agents.Presence) error {
	var reason *string
	if p.Reason != "" {
		s := string(p.Reason)
		reason = &s
	}
	var extension *string
	if p.ExtensionNumber != "" {
		e := p.ExtensionNumber
		extension = &e
	}

	_, err := a.q.UpsertAgentState(ctx, queries.UpsertAgentStateParams{
		AgentID:         agentID,
		State:           string(p.CurrentState()),
		Reason:          reason,
		ExtensionNumber: extension,
		EnteredAt:       timestamp(p.EnteredAt),
		WrapUpCallID:    p.WrapUpCallID,
	})
	if err != nil {
		return fmt.Errorf("upsert agent state: %w", err)
	}
	return nil
}

// LogStateChange closes the previous history row and opens a new one, so
// occupancy reporting sees contiguous intervals.
func (a *AgentStore) LogStateChange(ctx context.Context, agentID uuid.UUID, p agents.Presence) error {
	if err := a.q.CloseAgentStateLog(ctx, queries.CloseAgentStateLogParams{
		AgentID:  agentID,
		ExitedAt: timestamp(p.EnteredAt),
	}); err != nil {
		return fmt.Errorf("close agent state log: %w", err)
	}

	var reason *string
	if p.Reason != "" {
		s := string(p.Reason)
		reason = &s
	}
	if _, err := a.q.OpenAgentStateLog(ctx, queries.OpenAgentStateLogParams{
		AgentID:   agentID,
		State:     string(p.CurrentState()),
		Reason:    reason,
		EnteredAt: timestamp(p.EnteredAt),
	}); err != nil {
		return fmt.Errorf("open agent state log: %w", err)
	}
	return nil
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
		if ext, err := a.q.GetExtension(ctx, *row.DefaultExtensionID); err == nil {
			profile.ExtensionNumber = ext.Number
		}
		profile.ExtensionID = row.DefaultExtensionID
	}
	return profile, nil
}

// AgentBoundTo reads which agent the configuration binds an extension to. The
// binding is unique (uq_agents_default_extension), so there is at most one;
// ok is false for an extension bound to nobody.
func (a *AgentStore) AgentBoundTo(ctx context.Context, extensionNumber string) (agentID uuid.UUID, ok bool, err error) {
	id, err := a.q.GetAgentByExtensionNumber(ctx, extensionNumber)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, false, nil
	}
	if err != nil {
		return uuid.Nil, false, fmt.Errorf("get agent by extension: %w", err)
	}
	return id, true, nil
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
		out = append(out, entry)
	}
	return out, nil
}

func presenceFromRow(row queries.AgentState) agents.Presence {
	p := agents.Presence{
		State:     agents.State(row.State),
		EnteredAt: row.EnteredAt.Time,
	}
	if row.Reason != nil {
		p.Reason = agents.Reason(*row.Reason)
	}
	if row.ExtensionNumber != nil {
		p.ExtensionNumber = *row.ExtensionNumber
	}
	p.WrapUpCallID = row.WrapUpCallID
	return p
}

func timestamp(t time.Time) pgtype.Timestamptz {
	if t.IsZero() {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{Time: t, Valid: true}
}
