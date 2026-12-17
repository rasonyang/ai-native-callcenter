// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// fallbackRig drives a call the way the switch sends it: normalized events
// through the coordinator, and the finished snapshot into the CDR assembler.
type fallbackRig struct {
	t        *testing.T
	c        *Coordinator
	ledger   *memoryLedger
	reached  chan struct{}
	callID   uuid.UUID
	flowID   uuid.UUID
	queueID  uuid.UUID
	caller   string
	bot      string
	exported map[string]string
	flow     map[string]string
	started  map[string]string
}

func newFallbackRig(t *testing.T, agents AgentLookup) *fallbackRig {
	t.Helper()
	r := &fallbackRig{
		t:       t,
		ledger:  &memoryLedger{},
		reached: make(chan struct{}),
		callID:  uuid.Must(uuid.NewV7()),
		flowID:  uuid.Must(uuid.NewV7()),
		queueID: uuid.Must(uuid.NewV7()),
		caller:  "caller",
		bot:     "bot",
	}
	r.exported = map[string]string{
		"variable_aicc_call_id":     r.callID.String(),
		"variable_aicc_did":         "95001",
		"variable_aicc_language":    "en",
		"Caller-Context":            "public",
		"Caller-Caller-ID-Number":   "13800138000",
		"Caller-Destination-Number": "95001",
	}
	r.flow = merged(r.exported, map[string]string{
		"variable_aicc_flow_id":   r.flowID.String(),
		"variable_aicc_flow_slug": "novanet_support",
	})
	r.started = merged(r.flow, map[string]string{"variable_aicc_bot_started": "true"})

	directory := &flowsByDID{
		staticQueues: staticQueues{"support": r.queueID},
		flows:        map[string]*uuid.UUID{"95001": &r.flowID},
	}
	a := NewCDRAssembler(r.ledger, directory, finishedStorage{reached: r.reached}, quietLog())
	a.flushWait = 0
	registry := NewRegistry(nullPublisher{})
	t.Cleanup(registry.Shutdown)
	registry.OnCallFinished = a.CallFinished
	r.c = NewCoordinator(registry, nil, agents, nullPublisher{})
	return r
}

func (r *fallbackRig) handle(ev SwitchEvent) { r.c.Handle(r.t.Context(), ev) }

func (r *fallbackRig) callerEvent(name string, sec int, vars map[string]string) {
	r.handle(raw(name, r.caller, "inbound", stampedAt(sec, vars)))
}

func (r *fallbackRig) botEvent(name string, sec int, vars map[string]string) {
	r.handle(raw(name, r.bot, "outbound", stampedAt(sec, vars)))
}

func (r *fallbackRig) startBot(answered int) {
	r.callerEvent("CHANNEL_CREATE", 0, r.exported)
	r.callerEvent("CHANNEL_ANSWER", 0, r.exported)
	r.botEvent("CHANNEL_CREATE", answered, r.exported)
	r.botEvent("CHANNEL_ANSWER", answered, r.exported)
	r.botEvent("CHANNEL_BRIDGE", answered,
		merged(r.exported, map[string]string{"Other-Leg-Unique-ID": r.caller}))
}

func (r *fallbackRig) endBot(sec int) {
	r.botEvent("CHANNEL_HANGUP_COMPLETE", sec, r.exported)
}

func (r *fallbackRig) endCaller(sec int, vars map[string]string) {
	r.callerEvent("CHANNEL_HANGUP_COMPLETE", sec, vars)
}

func (r *fallbackRig) queueJoin(sec int) { r.handle(qJoin("support", sec)) }

func (r *fallbackRig) queueBridge(joined, sec int) {
	r.handle(qBridge("support", joined, sec))
}

func (r *fallbackRig) queueLeft(joined, sec int, cause, reason string) {
	r.handle(qLeft("support", joined, sec, cause, reason))
}

func (r *fallbackRig) agentCreate(channel, extension string, sec int) {
	r.handle(raw("CHANNEL_CREATE", channel, "outbound", stampedAt(sec, map[string]string{
		"variable_dialed_user":            extension,
		"variable_cc_member_session_uuid": r.caller,
		"variable_aicc_call_id":           r.callID.String(),
		"Caller-Context":                  "aicc",
		"Caller-Caller-ID-Number":         "13800138000",
		"Caller-Destination-Number":       extension,
	})))
}

func (r *fallbackRig) agentAnswer(channel string, sec int) {
	r.handle(raw("CHANNEL_ANSWER", channel, "outbound", stampedAt(sec, nil)))
}

func (r *fallbackRig) agentBridge(channel string, sec int) {
	r.handle(raw("CHANNEL_BRIDGE", channel, "outbound", stampedAt(sec, map[string]string{
		"Other-Leg-Unique-ID": r.caller,
	})))
}

func (r *fallbackRig) agentHangup(channel, cause string, sec int) {
	r.handle(raw("CHANNEL_HANGUP_COMPLETE", channel, "outbound", stampedAt(sec, map[string]string{
		"Hangup-Cause": cause,
	})))
}

func (r *fallbackRig) rows() []store.CDR {
	r.t.Helper()
	select {
	case <-r.reached:
	case <-time.After(5 * time.Second):
		r.t.Fatal("the finished call never reached the assembler")
	}
	r.ledger.mu.Lock()
	defer r.ledger.mu.Unlock()
	return slices.Clone(r.ledger.cdrs)
}

type fallbackWant struct {
	status         string
	agentIDs       []uuid.UUID
	primaryAgentID *uuid.UUID
	queueID        *uuid.UUID
	queueWaitSec   int
	talkSec        int
	botSec         int
	endedAt        time.Time
	flowID         *uuid.UUID
	legs           []string
}

func uuidPtrEqual(a, b *uuid.UUID) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func assertFallbackRow(t *testing.T, got store.CDR, want fallbackWant) {
	t.Helper()
	if got.Status != want.status {
		t.Errorf("status = %s, want %s", got.Status, want.status)
	}
	if !slices.Equal(got.AgentIDs, want.agentIDs) {
		t.Errorf("agentIds = %v, want %v", got.AgentIDs, want.agentIDs)
	}
	if !uuidPtrEqual(got.PrimaryAgentID, want.primaryAgentID) {
		t.Errorf("primaryAgentId = %v, want %v", got.PrimaryAgentID, want.primaryAgentID)
	}
	if !uuidPtrEqual(got.QueueID, want.queueID) {
		t.Errorf("queueId = %v, want %v", got.QueueID, want.queueID)
	}
	if got.QueueWaitSec != want.queueWaitSec {
		t.Errorf("queueWaitSec = %d, want %d", got.QueueWaitSec, want.queueWaitSec)
	}
	if got.TalkSec != want.talkSec {
		t.Errorf("talkSec = %d, want %d", got.TalkSec, want.talkSec)
	}
	if got.BotSec != want.botSec {
		t.Errorf("botSec = %d, want %d", got.BotSec, want.botSec)
	}
	if !got.EndedAt.Equal(want.endedAt) {
		t.Errorf("endedAt = %s, want %s", got.EndedAt, want.endedAt)
	}
	if !uuidPtrEqual(got.FlowID, want.flowID) {
		t.Errorf("flowId = %v, want %v", got.FlowID, want.flowID)
	}
	if j := journey(got.Legs); !slices.Equal(j, want.legs) {
		t.Errorf("legs = %v, want %v", j, want.legs)
	}
}

// A bot session that started, whose leg then ended without a handover: the
// caller goes to the fallback queue, and this path writes the row with the
// queue, the agent, the talk time and the call's real end.
func TestACutBotSessionFallbackQueueWritesTheHumanRow(t *testing.T) {
	t.Parallel()

	t.Run("queue, an agent answers, the caller hangs up", func(t *testing.T) {
		t.Parallel()
		for _, order := range []struct {
			name          string
			joinBeforeEnd bool
			joinSec       int
			wantWaitSec   int
		}{
			{"the queue join before the bot leg's release", true, 9, 5},
			{"the queue join after the bot leg's release", false, 11, 3},
		} {
			t.Run(order.name, func(t *testing.T) {
				t.Parallel()
				agentID := uuid.Must(uuid.NewV7())
				r := newFallbackRig(t, signedInDirectory{"1001": agentID})
				r.startBot(1)
				if order.joinBeforeEnd {
					r.queueJoin(order.joinSec)
					r.endBot(10)
				} else {
					r.endBot(10)
					r.queueJoin(order.joinSec)
				}
				r.agentCreate("agent1", "1001", 12)
				r.agentAnswer("agent1", 15)
				r.agentBridge("agent1", 15)
				r.queueBridge(order.joinSec, 15)
				r.queueLeft(order.joinSec, 30, "Terminated", "")
				r.endCaller(30, r.started)
				r.agentHangup("agent1", "NORMAL_CLEARING", 30)

				rows := r.rows()
				if len(rows) != 1 {
					t.Fatalf("wrote %d rows, want 1", len(rows))
				}
				assertFallbackRow(t, rows[0], fallbackWant{
					status:         store.CDRStatusAnswered,
					agentIDs:       []uuid.UUID{agentID},
					primaryAgentID: &agentID,
					queueID:        &r.queueID,
					queueWaitSec:   order.wantWaitSec,
					talkSec:        15,
					botSec:         9,
					endedAt:        at(30),
					flowID:         &r.flowID,
					legs: []string{
						"BOT:novanet_support:9",
						fmt.Sprintf("QUEUE:support:%d", order.wantWaitSec),
						"AGENT:1001:15",
					},
				})
			})
		}
	})

	t.Run("queue, the caller gives up", func(t *testing.T) {
		t.Parallel()
		r := newFallbackRig(t, signedInDirectory{})
		r.startBot(1)
		r.endBot(10)
		r.queueJoin(11)
		r.queueLeft(11, 20, "Cancel", "BREAK_OUT")
		r.endCaller(20, r.started)

		rows := r.rows()
		if len(rows) != 1 {
			t.Fatalf("wrote %d rows, want 1", len(rows))
		}
		assertFallbackRow(t, rows[0], fallbackWant{
			status:       store.CDRStatusNoAnswer,
			queueID:      &r.queueID,
			queueWaitSec: 8,
			talkSec:      0,
			botSec:       9,
			endedAt:      at(20),
			flowID:       &r.flowID,
			legs:         []string{"BOT:novanet_support:9", "QUEUE:support:BREAK_OUT"},
		})
	})

	t.Run("queue, the first agent does not answer and a second does", func(t *testing.T) {
		t.Parallel()
		firstID, secondID := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
		r := newFallbackRig(t, signedInDirectory{"1002": firstID, "1001": secondID})
		r.startBot(1)
		r.endBot(10)
		r.queueJoin(11)
		r.agentCreate("agent-a", "1002", 12)
		r.agentHangup("agent-a", "NO_ANSWER", 15)
		r.agentCreate("agent-b", "1001", 16)
		r.agentAnswer("agent-b", 18)
		r.agentBridge("agent-b", 18)
		r.queueBridge(11, 18)
		r.queueLeft(11, 30, "Terminated", "")
		r.endCaller(30, r.started)
		r.agentHangup("agent-b", "NORMAL_CLEARING", 30)

		rows := r.rows()
		if len(rows) != 1 {
			t.Fatalf("wrote %d rows, want 1", len(rows))
		}
		assertFallbackRow(t, rows[0], fallbackWant{
			status:         store.CDRStatusAnswered,
			agentIDs:       []uuid.UUID{firstID, secondID},
			primaryAgentID: &secondID,
			queueID:        &r.queueID,
			queueWaitSec:   6,
			talkSec:        12,
			botSec:         9,
			endedAt:        at(30),
			flowID:         &r.flowID,
			legs: []string{
				"BOT:novanet_support:9", "QUEUE:support:6",
				"AGENT:1002:did not answer", "AGENT:1001:12",
			},
		})
	})

	t.Run("no fallback queue, the call ends", func(t *testing.T) {
		t.Parallel()
		r := newFallbackRig(t, signedInDirectory{})
		r.startBot(1)
		r.endBot(10)
		r.endCaller(20, r.started)

		if rows := r.rows(); len(rows) != 0 {
			t.Fatalf("wrote %d rows, want none: the bot owns this call's row", len(rows))
		}
	})
}

// The controls: every call whose writer does not change keeps the one it had.
func TestTheCutSessionRuleLeavesTheOtherWritersAlone(t *testing.T) {
	t.Parallel()

	t.Run("a call the bot kept", func(t *testing.T) {
		t.Parallel()
		r := newFallbackRig(t, signedInDirectory{})
		r.startBot(1)
		r.endCaller(30, r.started)
		r.endBot(30)
		if rows := r.rows(); len(rows) != 0 {
			t.Fatalf("wrote %d rows, want none: the bot kept the call", len(rows))
		}
	})

	t.Run("a normal handover", func(t *testing.T) {
		t.Parallel()
		agentID := uuid.Must(uuid.NewV7())
		r := newFallbackRig(t, signedInDirectory{"1001": agentID})
		r.startBot(1)
		r.endBot(10)
		r.queueJoin(11)
		r.agentCreate("agent1", "1001", 12)
		r.agentAnswer("agent1", 15)
		r.agentBridge("agent1", 15)
		r.queueBridge(11, 15)
		r.queueLeft(11, 30, "Terminated", "")
		r.endCaller(30, merged(r.started, map[string]string{"variable_aicc_bot_sec": "9"}))
		r.agentHangup("agent1", "NORMAL_CLEARING", 30)

		rows := r.rows()
		if len(rows) != 1 {
			t.Fatalf("wrote %d rows, want 1", len(rows))
		}
		assertFallbackRow(t, rows[0], fallbackWant{
			status:         store.CDRStatusAnswered,
			agentIDs:       []uuid.UUID{agentID},
			primaryAgentID: &agentID,
			queueID:        &r.queueID,
			queueWaitSec:   3,
			talkSec:        15,
			botSec:         9,
			endedAt:        at(30),
			flowID:         &r.flowID,
			legs:           []string{"BOT:novanet_support:9", "QUEUE:support:3", "AGENT:1001:15"},
		})
	})

	t.Run("#334's never-started case", func(t *testing.T) {
		t.Parallel()
		agentID := uuid.Must(uuid.NewV7())
		r := newFallbackRig(t, signedInDirectory{"1001": agentID})
		r.startBot(1)
		r.endBot(10)
		r.queueJoin(11)
		r.agentCreate("agent1", "1001", 12)
		r.agentAnswer("agent1", 15)
		r.agentBridge("agent1", 15)
		r.queueBridge(11, 15)
		r.queueLeft(11, 30, "Terminated", "")
		// The flow was stamped at the start; the session-start marker never was.
		r.endCaller(30, r.flow)
		r.agentHangup("agent1", "NORMAL_CLEARING", 30)

		rows := r.rows()
		if len(rows) != 1 {
			t.Fatalf("wrote %d rows, want 1", len(rows))
		}
		assertFallbackRow(t, rows[0], fallbackWant{
			status:         store.CDRStatusAnswered,
			agentIDs:       []uuid.UUID{agentID},
			primaryAgentID: &agentID,
			queueID:        &r.queueID,
			queueWaitSec:   3,
			talkSec:        15,
			botSec:         9,
			endedAt:        at(30),
			flowID:         &r.flowID,
			legs:           []string{"BOT:novanet_support:9", "QUEUE:support:3", "AGENT:1001:15"},
		})
		if got := rows[0].UserData["botReason"]; got != BotStartFailed {
			t.Errorf("userData.botReason = %v, want %s", got, BotStartFailed)
		}
	})

	t.Run("a caller queued before the bot answered", func(t *testing.T) {
		t.Parallel()
		r := newFallbackRig(t, signedInDirectory{})
		r.callerEvent("CHANNEL_CREATE", 0, r.exported)
		r.callerEvent("CHANNEL_ANSWER", 0, r.exported)
		r.queueJoin(2)
		r.queueLeft(2, 4, "Terminated", "")
		r.botEvent("CHANNEL_CREATE", 5, r.exported)
		r.botEvent("CHANNEL_ANSWER", 5, r.exported)
		r.botEvent("CHANNEL_BRIDGE", 5,
			merged(r.exported, map[string]string{"Other-Leg-Unique-ID": r.caller}))
		r.endBot(20)
		r.endCaller(30, r.started)
		if rows := r.rows(); len(rows) != 0 {
			t.Fatalf("wrote %d rows, want none: the queue stay predates the bot's answer", len(rows))
		}
	})
}
