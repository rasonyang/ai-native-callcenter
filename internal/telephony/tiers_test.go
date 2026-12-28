// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
)

// A queue is called what it is called (C1).
func TestAQueueNameCarriesNoDomain(t *testing.T) {
	t.Parallel()
	a := NewAdapter(nil, "aicc.demo")
	if got := a.QueueName("support-en"); got != "support-en" {
		t.Fatalf("QueueName = %q, want the name itself", got)
	}
}

func TestParseCallcenterAgentsReadsNamesFromTheListing(t *testing.T) {
	t.Parallel()
	out := "name|instance_id|uuid|type|contact|status|state|max_no_answer\n" +
		"agent-wei|single_box||callback|{leg_timeout=30}user/1008@aicc.test|Available|Waiting|2\n" +
		"agent-wei2|single_box||callback||Logged Out|Waiting|2\n" +
		"malformed row without a delimiter\n" +
		"+OK\n"
	got := parseCallcenterAgents(out)
	want := []string{"agent-wei", "agent-wei2"}
	if len(got) != len(want) {
		t.Fatalf("parseCallcenterAgents() = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("name %d = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestParseTiersSkipsTheHeaderAndTheStatusLine(t *testing.T) {
	t.Parallel()
	out := "queue|agent|state|level|position\n" +
		"support-en@aicc.demo|agent-wei|Ready|1|2\n" +
		"malformed|row\n" +
		"+OK\n"
	tiers := parseTiers(out)
	if len(tiers) != 1 {
		t.Fatalf("parsed %d tiers, want 1: %+v", len(tiers), tiers)
	}
	got := tiers[0]
	if got.Queue != "support-en@aicc.demo" || got.Agent != "agent-wei" ||
		got.Level != 1 || got.Position != 2 {
		t.Errorf("tier = %+v", got)
	}
}

// Exercise both entry points through the real adapter: a fake SwitchControl
// returning bare names would hide the very bug this test must catch.
func TestQueueStaffingRepairsDomainQualifiedTiers(t *testing.T) {
	const queue = "support-zh"
	const legacy = queue + "@192.0.2.10"
	const agent = "agent-ben"
	queueID, agentID := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	bareRow := Tier{Queue: queue, Agent: agent, Level: 2, Position: 5}
	legacyRow := Tier{Queue: legacy, Agent: agent, Level: 1, Position: 3}
	add := "callcenter_config tier add support-zh agent-ben 2 5"
	del := "callcenter_config tier del support-zh@192.0.2.10 agent-ben"

	for _, reconnect := range []bool{false, true} {
		path := "sign-in"
		if reconnect {
			path = "reconnect"
		}
		for _, tc := range []struct {
			name           string
			rows           []Tier
			staffed        bool
			commands       []string
			added, removed int
		}{
			{"only qualified", []Tier{legacyRow}, true, []string{add, del}, 1, 1},
			{"both names", []Tier{legacyRow, bareRow}, true, []string{del}, 0, 1},
			{"no longer staffed", []Tier{legacyRow}, false, []string{del}, 0, 1},
			{"only bare", []Tier{bareRow}, true, nil, 0, 0},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				// All calls are synchronous; no socket or background goroutine.
				rows := slices.Clone(tc.rows)
				var commands []string
				commander := &fakeCommander{up: true, replyFor: func(cmd string) (string, error) {
					switch cmd {
					case "callcenter_config tier list":
						var out strings.Builder
						out.WriteString("queue|agent|state|level|position\n")
						for _, row := range rows {
							fmt.Fprintf(&out, "%s|%s|Ready|%d|%d\n", row.Queue, row.Agent, row.Level, row.Position)
						}
						out.WriteString("+OK\n")
						return out.String(), nil
					case add:
						commands = append(commands, cmd)
						rows = append(rows, bareRow)
					case del:
						commands = append(commands, cmd)
						rows = slices.DeleteFunc(rows, func(row Tier) bool {
							return row.Queue == legacy && row.Agent == agent
						})
					default:
						return "", fmt.Errorf("unexpected switch command: %s", cmd)
					}
					return "+OK", nil
				}}
				store := &tierStaffingStore{queue: catalog.Queue{ID: queueID, Name: queue}}
				if tc.staffed {
					store.members = []catalog.QueueAgent{{AgentID: agentID, Level: bareRow.Level, Position: bareRow.Position}}
				}
				var logs bytes.Buffer
				previous := slog.Default()
				slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
				t.Cleanup(func() { slog.SetDefault(previous) })
				svc := catalog.NewService(store, NewAdapter(commander, "aicc.demo"), tierStaffingNames{})
				if reconnect {
					svc.SyncTiers(context.Background())
				} else {
					svc.ReconcileAgentTiers(context.Background(), agentID)
				}
				if !slices.Equal(commands, tc.commands) {
					t.Errorf("commands = %q, want %q", commands, tc.commands)
				}
				var want []Tier
				if tc.staffed {
					want = []Tier{bareRow}
				}
				if !slices.Equal(rows, want) {
					t.Errorf("switch tiers = %+v, want %+v", rows, want)
				}
				counts := fmt.Sprintf("added=%d removed=%d", tc.added, tc.removed)
				if !strings.Contains(logs.String(), counts) || strings.Contains(logs.String(), "isVerified=false") {
					t.Errorf("log must report verified %s: %s", counts, logs.String())
				}
			})
		}
	}
}

type tierStaffingStore struct {
	catalog.Store
	queue   catalog.Queue
	members []catalog.QueueAgent
}

func (s *tierStaffingStore) ListQueues(context.Context) ([]catalog.Queue, error) {
	return []catalog.Queue{s.queue}, nil
}

func (s *tierStaffingStore) ListQueueAgents(context.Context, uuid.UUID) ([]catalog.QueueAgent, error) {
	return s.members, nil
}

type tierStaffingNames struct{}

func (tierStaffingNames) CallcenterName(context.Context, uuid.UUID) (string, error) {
	return "agent-ben", nil
}
