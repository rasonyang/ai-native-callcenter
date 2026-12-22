// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/rasonyang/ai-native-callcenter/internal/events"
)

// Each row has one reason, and only one, to be a supervisor's or not (#979).
// The page, its totals and the read of one call must agree on every row.
func TestACallIsASupervisorsForAnyOneReason(t *testing.T) {
	t.Parallel()
	st := revisionStore(t)
	ctx := context.Background()
	agent, other := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	queue, elsewhere := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	team := &events.Supervised{AgentIDs: []uuid.UUID{agent}, QueueIDs: []uuid.UUID{queue}}

	rows := []struct {
		name              string
		columns           string // of cdrs, beyond the ones every row has
		value             any
		passedThrough     *uuid.UUID // the queue in queue_events
		isTeams, isNobody bool       // seen by the team; seen by a supervisor of nothing
	}{
		{"its primary agent", "primary_agent_id", agent, nil, true, false},
		{"an agent who was on it", "agent_ids", []uuid.UUID{other, agent}, nil, true, false},
		{"its first queue", "queue_id", queue, nil, true, false},
		{"a later queue", "queue_id", elsewhere, &queue, true, false},
		{"an AI call by its flow", "flow_id", uuid.Must(uuid.NewV7()), nil, true, true},
		{"an AI call by its campaign", "campaign_id", uuid.Must(uuid.NewV7()), nil, true, true},
		{"an AI call by its time with the bot", "bot_sec", 7, nil, true, true},
		{"another team's agent", "primary_agent_id", other, nil, false, false},
		{"another team's queue", "queue_id", elsewhere, nil, false, false},
		{"an AI call another team's queue had", "flow_id", uuid.Must(uuid.NewV7()), &elsewhere, false, false},
		{"an AI call handed to another team's queue it never joined", "bot_sec, queue_id", elsewhere, nil, false, false},
		{"no agent, no queue and no AI", "language", "zh", nil, false, false},
	}
	var teams, nobodys []string
	callIDs := map[uuid.UUID]string{}
	for i, r := range rows {
		value := "$3"
		if r.columns == "bot_sec, queue_id" {
			value = "7, $3"
		}
		id := uuid.Must(uuid.NewV7())
		callIDs[id] = r.name
		if _, err := st.Pool.Exec(ctx, `INSERT INTO cdrs (call_id, call_type, from_number, to_number, started_at,
			ended_at, status, `+r.columns+`) VALUES ($1, 'INBOUND', '13800000001', '95001',
			now() - make_interval(mins => $2), now(), 'ANSWERED', `+value+`)`, id, len(rows)-i, r.value); err != nil {
			t.Fatalf("%s: %v", r.name, err)
		}
		if r.passedThrough != nil {
			if _, err := st.Pool.Exec(ctx, `INSERT INTO queue_events (occurred_at, call_id, queue_id, event)
				VALUES (now(), $1, $2, 'JOINED')`, id, *r.passedThrough); err != nil {
				t.Fatalf("%s: %v", r.name, err)
			}
		}
		if r.isTeams {
			teams = append(teams, r.name)
		}
		if r.isNobody {
			nobodys = append(nobodys, r.name)
		}
	}
	all := make([]string, len(rows))
	for i, r := range rows {
		all[i] = r.name
	}

	for _, tc := range []struct {
		who  string
		set  *events.Supervised
		want []string
	}{
		{"whoever sees every call", nil, all},
		{"the team's supervisor", team, teams},
		{"a supervisor of nothing", &events.Supervised{}, nobodys},
	} {
		page, err := st.Ledger().ListCDRs(ctx, CDRFilter{Supervised: tc.set, Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, cdr := range page.Items {
			got = append(got, callIDs[cdr.CallID])
		}
		slices.Reverse(got) // newest first
		if !slices.Equal(got, tc.want) || page.Total != int64(len(tc.want)) {
			t.Errorf("%s sees %q, %d in all; want %q", tc.who, got, page.Total, tc.want)
		}
		if tc.set == nil {
			continue
		}
		for id, name := range callIDs {
			_, err := st.Ledger().GetSupervisedCDR(ctx, id, *tc.set)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				t.Fatal(err)
			}
			if sees := err == nil; sees != slices.Contains(tc.want, name) {
				t.Errorf("%s reads %q: %v", tc.who, name, sees)
			}
		}
	}
}
