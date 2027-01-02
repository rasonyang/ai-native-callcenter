// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/esl"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// twoBotsRig drives a call whose caller can meet more than one bot, the way the
// switch and the bots do it: every leg is known by what its own events carry,
// and each bot stamps the caller's channel over what the one before it stamped.
type twoBotsRig struct {
	t        *testing.T
	c        *Coordinator
	registry *Registry
	ledger   *memoryLedger
	reached  chan struct{}
	logs     *logCapture

	callID                 uuid.UUID
	firstFlow, secondFlow  uuid.UUID
	support, sales, agent  uuid.UUID
	direction, destination string
	// caller is what the caller's channel carries now.
	caller map[string]string
	// unreadable is the channel whose dump fails.
	unreadable string
}

const (
	firstSlug, secondSlug = "novanet_support", "mobile_support"
	firstDID, secondDID   = "95002", "95012"
	customer              = "13800138000"
)

func newTwoBotsRig(t *testing.T) *twoBotsRig {
	t.Helper()
	id := func() uuid.UUID { return uuid.Must(uuid.NewV7()) }
	r := &twoBotsRig{t: t, ledger: &memoryLedger{}, reached: make(chan struct{}), logs: &logCapture{},
		callID: id(), firstFlow: id(), secondFlow: id(), support: id(), sales: id(), agent: id(),
		direction: "inbound", destination: firstDID}
	r.caller = map[string]string{
		"variable_aicc_call_id": r.callID.String(), "variable_aicc_did": firstDID,
		"variable_aicc_language": "zh", "Caller-Destination-Number": firstDID,
	}
	r.attach(NewRegistry(nullPublisher{}), nil)
	return r
}

// attach puts a registry and its assembler behind the events to come, which is
// also what a restart does.
func (r *twoBotsRig) attach(registry *Registry, adapter *Adapter) {
	r.t.Cleanup(registry.Shutdown)
	a := NewCDRAssembler(r.ledger, &flowsByDID{
		staticQueues: staticQueues{"support-zh": r.support, "support-en": r.sales},
		flows:        map[string]*uuid.UUID{firstDID: &r.firstFlow, secondDID: &r.secondFlow},
	}, finishedStorage{reached: r.reached}, slog.New(r.logs))
	a.flushWait = 0
	registry.OnCallFinished = a.CallFinished
	r.registry = registry
	r.c = NewCoordinator(registry, adapter, signedInDirectory{"1001": r.agent}, nullPublisher{})
}

// channel is the id of the channel a test calls by name: a listing takes uuids
// only.
func channel(name string) string {
	if _, err := uuid.Parse(name); err == nil || name == "" {
		return name
	}
	return uuid.NewSHA1(uuid.Nil, []byte(name)).String()
}

func (r *twoBotsRig) handle(ev SwitchEvent) {
	ev.ChannelID, ev.OtherChannelID = channel(ev.ChannelID), channel(ev.OtherChannelID)
	ev.MemberChannelID = channel(ev.MemberChannelID)
	r.c.Handle(r.t.Context(), ev)
}

func (r *twoBotsRig) onCaller(name string, sec int) {
	r.handle(raw(name, "caller", r.direction, stampedAt(sec, r.caller)))
}

func (r *twoBotsRig) arrives() {
	r.onCaller("CHANNEL_CREATE", 0)
	r.onCaller("CHANNEL_ANSWER", 0)
}

// botLegVars is what the switch has on a leg it dials at a bot: aicc_did is
// exported from the caller's channel and stays the number they dialled, and the
// number of this bot is in the INVITE's header (testdata/events/two_bots_overflow.jsonl).
func (r *twoBotsRig) botLegVars(did string) map[string]string {
	return map[string]string{
		"variable_aicc_call_id": r.callID.String(), "variable_aicc_did": r.caller["variable_aicc_did"],
		"variable_aicc_language": "zh", "variable_sip_h_X-AICC-DID": did, "Caller-Destination-Number": did,
	}
}

func (r *twoBotsRig) onBot(name, bot, did string, sec int, extra map[string]string) {
	vars := merged(r.botLegVars(did), extra)
	if name != "CHANNEL_CREATE" {
		vars["variable_sip_call_id"] = "sip-" + bot
	}
	r.handle(raw(name, bot, "outbound", stampedAt(sec, vars)))
}

// answersWithoutASession is a bot leg that comes up and nothing more: the
// number's flow could not be read, or the ACK was lost.
func (r *twoBotsRig) answersWithoutASession(bot, did string, sec int) {
	r.onBot("CHANNEL_CREATE", bot, did, sec, nil)
	r.onBot("CHANNEL_ANSWER", bot, did, sec, nil)
	r.onBot("CHANNEL_BRIDGE", bot, did, sec, map[string]string{"Other-Leg-Unique-ID": "caller"})
}

// answers is a bot leg that comes up and the session that is opened on it. The
// session stamps its flow on the caller's channel before it has started.
func (r *twoBotsRig) answers(bot, did string, sec int) (start func()) {
	r.answersWithoutASession(bot, did, sec)
	flow, slug := r.firstFlow, firstSlug
	if did == secondDID {
		flow, slug = r.secondFlow, secondSlug
	}
	r.caller["variable_aicc_flow_id"], r.caller["variable_aicc_flow_slug"] = flow.String(), slug
	started := r.registry.BotSessionOpened(r.callID, "sip-"+bot, &flow, slug)
	return func() {
		started()
		r.caller["variable_aicc_bot_started"] = "true"
	}
}

func (r *twoBotsRig) talks(bot, did string, from, to int) {
	r.answers(bot, did, from)()
	r.onBot("CHANNEL_HANGUP_COMPLETE", bot, did, to, nil)
}

// handsOver is talks, ended by the bot sending the caller to a queue.
func (r *twoBotsRig) handsOver(bot, did string, from, to int) {
	r.answers(bot, did, from)()
	r.caller["variable_aicc_bot_sec"] = fmt.Sprint(to - from)
	r.onBot("CHANNEL_HANGUP_COMPLETE", bot, did, to, nil)
}

func (r *twoBotsRig) timesOut(queue string, from, to int) {
	r.handle(qJoin(queue, from))
	r.handle(qLeft(queue, from, to, "Cancel", "TIMEOUT"))
}

// agentTakes is a queue that bridges the caller to the agent at 1001.
func (r *twoBotsRig) agentTakes(queue string, joined, answered, end int) {
	r.handle(qJoin(queue, joined))
	leg := map[string]string{"variable_dialed_user": "1001", "variable_cc_member_session_uuid": "caller",
		"Caller-Destination-Number": "1001", "Caller-Context": "aicc", "Other-Leg-Unique-ID": "caller"}
	r.handle(raw("CHANNEL_CREATE", "agent", "outbound", stampedAt(joined+1, leg)))
	r.handle(raw("CHANNEL_ANSWER", "agent", "outbound", stampedAt(answered, leg)))
	r.handle(raw("CHANNEL_BRIDGE", "agent", "outbound", stampedAt(answered, leg)))
	r.handle(qBridge(queue, joined, answered))
	r.handle(qLeft(queue, joined, end, "Terminated", ""))
	r.handle(raw("CHANNEL_HANGUP_COMPLETE", "agent", "outbound", stampedAt(end, leg)))
}

// row is the one row this path wrote.
func (r *twoBotsRig) row() store.CDR {
	r.t.Helper()
	select {
	case <-r.reached:
	case <-time.After(5 * time.Second):
		r.t.Fatal("the finished call never reached the assembler")
	}
	r.ledger.mu.Lock()
	defer r.ledger.mu.Unlock()
	if len(r.ledger.cdrs) != 1 {
		r.t.Fatalf("wrote %d rows, want 1", len(r.ledger.cdrs))
	}
	return r.ledger.cdrs[0]
}

// inbound is the row of a caller who was answered at 0 and left at end, before
// what the case says of it.
func (r *twoBotsRig) inbound(end int) store.CDR {
	return store.CDR{
		CallID: r.callID, StartedAt: at(0), AnsweredAt: at(0), EndedAt: at(end),
		CallType: "INBOUND", Language: "zh", FromNumber: customer, ToNumber: firstDID, DID: firstDID,
		FlowID: &r.firstFlow, QueueID: &r.support,
		BillSec: end, TotalSec: end, HangupCause: "NORMAL_CLEARING",
		Status: store.CDRStatusNoAnswer, MissedReason: MissedAbandonedWaiting,
		Tech: map[string]any{"callerChannelId": channel("caller")},
	}
}

func assertRow(t *testing.T, got, want store.CDR) {
	t.Helper()
	show := func(cdr store.CDR) string {
		cdr.StartedAt, cdr.AnsweredAt, cdr.EndedAt = cdr.StartedAt.UTC(), cdr.AnsweredAt.UTC(), cdr.EndedAt.UTC()
		out, err := json.MarshalIndent(cdr, "", " ")
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	if g, w := show(got), show(want); g != w {
		t.Errorf("row = %s\nwant %s", g, w)
	}
}

func bot(slug string, sec int) store.Leg {
	return store.Leg{Kind: "BOT", Label: slug, DurationSec: sec}
}
func overflowed(queue string, sec int) store.Leg {
	return store.Leg{Kind: "QUEUE", Label: queue, DurationSec: sec, Note: "TIMEOUT"}
}

// A caller who met two bots has both in their record, each with its own time
// and flow; botSec is the sum and flowId the first one's (#1185).
func TestACallThatMetTwoBotsHasBothInItsRecord(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		drive func(r *twoBotsRig)
		want  func(r *twoBotsRig) store.CDR
	}{
		{"the issue's call: the second bot takes a message", func(r *twoBotsRig) {
			r.arrives()
			r.handsOver("bot1", firstDID, 0, 17)
			r.timesOut("support-zh", 17, 317)
			r.talks("bot2", secondDID, 317, 365)
			r.onCaller("CHANNEL_HANGUP_COMPLETE", 365)
		}, func(r *twoBotsRig) store.CDR {
			w := r.inbound(365)
			w.BotSec, w.QueueWaitSec = 65, 299
			w.Legs = []store.Leg{bot(firstSlug, 17), overflowed("support-zh", 299), bot(secondSlug, 48)}
			return w
		}},
		{"the caller hangs up during the second bot's first line", func(r *twoBotsRig) {
			r.arrives()
			r.handsOver("bot1", firstDID, 0, 17)
			r.timesOut("support-zh", 17, 37)
			r.answers("bot2", secondDID, 37)()
			r.onCaller("CHANNEL_HANGUP_COMPLETE", 40)
			r.onBot("CHANNEL_HANGUP_COMPLETE", "bot2", secondDID, 40, nil)
		}, func(r *twoBotsRig) store.CDR {
			w := r.inbound(40)
			w.BotSec, w.QueueWaitSec = 20, 19
			w.Legs = []store.Leg{bot(firstSlug, 17), overflowed("support-zh", 19), bot(secondSlug, 3)}
			return w
		}},
		{"the second bot hands over to a person who answers", func(r *twoBotsRig) {
			r.arrives()
			r.handsOver("bot1", firstDID, 0, 17)
			r.timesOut("support-zh", 17, 37)
			r.handsOver("bot2", secondDID, 37, 60)
			r.agentTakes("support-en", 60, 66, 90)
			r.onCaller("CHANNEL_HANGUP_COMPLETE", 90)
		}, func(r *twoBotsRig) store.CDR {
			w := r.inbound(90)
			w.Status, w.MissedReason = store.CDRStatusAnswered, ""
			w.AgentIDs, w.PrimaryAgentID = []uuid.UUID{r.agent}, &r.agent
			w.BotSec, w.QueueWaitSec, w.RingSec, w.TalkSec = 40, 19, 5, 24
			w.Legs = []store.Leg{bot(firstSlug, 17), overflowed("support-zh", 19), bot(secondSlug, 23),
				{Kind: "QUEUE", Label: "support-en", DurationSec: 5}, {Kind: "AGENT", Label: "1001", DurationSec: 24}}
			return w
		}},
		{"control: the second bot is refused", func(r *twoBotsRig) {
			r.arrives()
			r.handsOver("bot1", firstDID, 0, 17)
			r.timesOut("support-zh", 17, 37)
			r.onBot("CHANNEL_CREATE", "bot2", secondDID, 37, nil)
			r.onBot("CHANNEL_HANGUP_COMPLETE", "bot2", secondDID, 38, map[string]string{"Hangup-Cause": "USER_BUSY"})
			r.onCaller("CHANNEL_HANGUP_COMPLETE", 38)
		}, func(r *twoBotsRig) store.CDR {
			w := r.inbound(38)
			w.BotSec, w.QueueWaitSec = 17, 19
			w.Legs = []store.Leg{bot(firstSlug, 17), overflowed("support-zh", 19)}
			return w
		}},
		{"the second bot answers and never starts", func(r *twoBotsRig) {
			r.arrives()
			r.handsOver("bot1", firstDID, 0, 17)
			r.timesOut("support-zh", 17, 37)
			r.answers("bot2", secondDID, 37)
			r.onBot("CHANNEL_HANGUP_COMPLETE", "bot2", secondDID, 42, nil)
			r.onCaller("CHANNEL_HANGUP_COMPLETE", 42)
		}, func(r *twoBotsRig) store.CDR {
			w := r.inbound(42)
			w.BotSec, w.QueueWaitSec = 17, 19
			w.Legs = []store.Leg{bot(firstSlug, 17), overflowed("support-zh", 19)}
			return w
		}},
		{"the same flow on both bots is two hops", func(r *twoBotsRig) {
			r.arrives()
			r.handsOver("bot1", firstDID, 0, 17)
			r.timesOut("support-zh", 17, 37)
			r.talks("bot2", firstDID, 37, 50)
			r.onCaller("CHANNEL_HANGUP_COMPLETE", 50)
		}, func(r *twoBotsRig) store.CDR {
			w := r.inbound(50)
			w.BotSec, w.QueueWaitSec = 30, 19
			w.Legs = []store.Leg{bot(firstSlug, 17), overflowed("support-zh", 19), bot(firstSlug, 13)}
			return w
		}},
		{"the first bot is cut and the fallback queue overflows", func(r *twoBotsRig) {
			r.arrives()
			r.talks("bot1", firstDID, 0, 17) // no stamp: nothing was handed over
			r.timesOut("support-zh", 18, 38)
			r.talks("bot2", secondDID, 38, 60)
			r.onCaller("CHANNEL_HANGUP_COMPLETE", 60)
		}, func(r *twoBotsRig) store.CDR {
			w := r.inbound(60)
			w.BotSec, w.QueueWaitSec = 39, 19
			w.Legs = []store.Leg{bot(firstSlug, 17), overflowed("support-zh", 19), bot(secondSlug, 22)}
			return w
		}},
		{"the first bot answers and never starts, and its queue overflows", func(r *twoBotsRig) {
			r.arrives()
			r.answers("bot1", firstDID, 0)
			r.onBot("CHANNEL_HANGUP_COMPLETE", "bot1", firstDID, 4, nil)
			r.timesOut("support-zh", 5, 25)
			r.talks("bot2", secondDID, 25, 45)
			r.onCaller("CHANNEL_HANGUP_COMPLETE", 45)
		}, func(r *twoBotsRig) store.CDR {
			w := r.inbound(45)
			w.BotSec, w.QueueWaitSec = 24, 19
			w.Legs = []store.Leg{bot(firstSlug, 4), overflowed("support-zh", 19), bot(secondSlug, 20)}
			return w
		}},
		{"the first bot answers and opens no session, and its queue overflows", func(r *twoBotsRig) {
			r.arrives()
			r.answersWithoutASession("bot1", firstDID, 0)
			r.onBot("CHANNEL_HANGUP_COMPLETE", "bot1", firstDID, 4, nil)
			r.timesOut("support-zh", 5, 25)
			r.talks("bot2", secondDID, 25, 45)
			r.onCaller("CHANNEL_HANGUP_COMPLETE", 45)
		}, func(r *twoBotsRig) store.CDR {
			w := r.inbound(45)
			w.BotSec, w.QueueWaitSec = 24, 19
			w.Legs = []store.Leg{bot("", 4), overflowed("support-zh", 19), bot(secondSlug, 20)}
			return w
		}},
		{"the first bot is refused, and the second hands over to a person", func(r *twoBotsRig) {
			r.arrives()
			r.onBot("CHANNEL_CREATE", "bot1", firstDID, 0, nil)
			r.onBot("CHANNEL_HANGUP_COMPLETE", "bot1", firstDID, 1, map[string]string{"Hangup-Cause": "USER_BUSY"})
			r.timesOut("support-zh", 1, 21)
			r.handsOver("bot2", secondDID, 21, 44)
			r.agentTakes("support-en", 44, 50, 70)
			r.onCaller("CHANNEL_HANGUP_COMPLETE", 70)
		}, func(r *twoBotsRig) store.CDR {
			w := r.inbound(70)
			w.FlowID, w.Status, w.MissedReason = &r.secondFlow, store.CDRStatusAnswered, ""
			w.AgentIDs, w.PrimaryAgentID = []uuid.UUID{r.agent}, &r.agent
			w.BotSec, w.QueueWaitSec, w.RingSec, w.TalkSec = 23, 19, 5, 20
			w.Legs = []store.Leg{overflowed("support-zh", 19), bot(secondSlug, 23),
				{Kind: "QUEUE", Label: "support-en", DurationSec: 5}, {Kind: "AGENT", Label: "1001", DurationSec: 20}}
			return w
		}},
		{"an AI outbound call handed to a queue that overflows", func(r *twoBotsRig) {
			r.direction = "outbound"
			r.caller = merged(r.caller, map[string]string{
				"Caller-Destination-Number": customer, "variable_aicc_placed_by": PlacedByDialAI,
				"variable_aicc_placed_to": customer, "variable_aicc_flow_id": r.firstFlow.String(),
				"variable_aicc_flow_slug": firstSlug,
			})
			r.arrives()
			r.handsOver("bot1", firstDID, 1, 17)
			r.timesOut("support-zh", 17, 37)
			r.talks("bot2", secondDID, 37, 60)
			r.onCaller("CHANNEL_HANGUP_COMPLETE", 60)
		}, func(r *twoBotsRig) store.CDR {
			w := r.inbound(60)
			w.CallType, w.FromNumber, w.ToNumber = "OUTBOUND", firstDID, customer
			w.BotSec, w.QueueWaitSec = 39, 19
			w.Legs = []store.Leg{bot(firstSlug, 16), overflowed("support-zh", 19), bot(secondSlug, 23)}
			return w
		}},
		// Controls: these rows are the same without #1185.
		{"control: one bot, handed over", func(r *twoBotsRig) {
			r.arrives()
			r.handsOver("bot1", firstDID, 0, 17)
			r.agentTakes("support-zh", 17, 23, 50)
			r.onCaller("CHANNEL_HANGUP_COMPLETE", 50)
		}, func(r *twoBotsRig) store.CDR {
			w := r.inbound(50)
			w.Status, w.MissedReason = store.CDRStatusAnswered, ""
			w.AgentIDs, w.PrimaryAgentID = []uuid.UUID{r.agent}, &r.agent
			w.BotSec, w.QueueWaitSec, w.RingSec, w.TalkSec = 17, 5, 5, 27
			w.Legs = []store.Leg{bot(firstSlug, 17), {Kind: "QUEUE", Label: "support-zh", DurationSec: 5},
				{Kind: "AGENT", Label: "1001", DurationSec: 27}}
			return w
		}},
		{"control: no bot", func(r *twoBotsRig) {
			delete(r.caller, "variable_aicc_did")
			r.caller["Caller-Destination-Number"] = "7002"
			r.arrives()
			r.timesOut("support-zh", 0, 20)
			r.onCaller("CHANNEL_HANGUP_COMPLETE", 20)
		}, func(r *twoBotsRig) store.CDR {
			w := r.inbound(20)
			w.ToNumber, w.DID, w.FlowID, w.QueueWaitSec = "7002", "", nil, 19
			w.Legs = []store.Leg{overflowed("support-zh", 19)}
			return w
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newTwoBotsRig(t)
			tc.drive(r)
			assertRow(t, r.row(), tc.want(r))
			if n := r.logs.count(slog.LevelWarn, "the bot's stamped duration disagrees with its bridge"); n != 0 {
				t.Errorf("warned %d times that one bot's stamp is not the time of all", n)
			}
		})
	}
}

// Control: a bot that keeps the call of a caller it was the only one to talk to
// writes the row itself.
func TestABotThatKeepsItsCallStillWritesTheRowItself(t *testing.T) {
	t.Parallel()
	r := newTwoBotsRig(t)
	r.arrives()
	r.talks("bot1", firstDID, 0, 17)
	r.onCaller("CHANNEL_HANGUP_COMPLETE", 17)
	<-r.reached
	r.ledger.mu.Lock()
	defer r.ledger.mu.Unlock()
	if len(r.ledger.cdrs) != 0 {
		t.Errorf("wrote %+v, want none", r.ledger.cdrs)
	}
}

// An agent calls a customer and passes them to a queue that overflows to a bot
// (the shape of #1056). The bot is a BOT hop and nobody the agent dialled, so
// the answer, the ringing, billSec and the primary agent stay the customer's
// and the agent's, and the customer's time with the bot is not talk time.
func TestAnAgentsCallWhoseCustomerOverflowsToABotHasItAsABot(t *testing.T) {
	t.Parallel()
	r := newTwoBotsRig(t)
	const line = "95555"
	phone := map[string]string{"variable_aicc_call_id": r.callID.String(), "variable_aicc_extension": "1001",
		"variable_aicc_placed_by": PlacedByDial, "variable_aicc_call_type": "OUTBOUND", "Caller-Context": "aicc",
		"Caller-Destination-Number": "1001", "Other-Leg-Unique-ID": "caller"}
	r.direction = "outbound"
	r.caller = map[string]string{"variable_aicc_call_id": r.callID.String(), "variable_aicc_did": line,
		"variable_aicc_destination": customer, "variable_aicc_placing_extension": "1001",
		"Caller-Destination-Number": customer, "Caller-Context": "aicc"}

	r.handle(raw("CHANNEL_CREATE", "phone", "outbound", stampedAt(0, phone)))
	r.handle(raw("CHANNEL_ANSWER", "phone", "outbound", stampedAt(1, phone)))
	r.onCaller("CHANNEL_CREATE", 2)
	answer := raw("CHANNEL_ANSWER", "caller", "outbound", stampedAt(10, r.caller))
	answer.RingStartedAt = at(4)
	r.handle(answer)
	r.handle(raw("CHANNEL_BRIDGE", "phone", "outbound", stampedAt(10, phone)))
	r.handle(raw("CHANNEL_UNBRIDGE", "phone", "outbound", stampedAt(30, phone)))
	r.handle(raw("CHANNEL_HANGUP_COMPLETE", "phone", "outbound", stampedAt(30, phone)))
	r.timesOut("support-zh", 30, 50)
	r.talks("bot2", secondDID, 50, 73)
	r.onCaller("CHANNEL_HANGUP_COMPLETE", 73)

	want := store.CDR{
		CallID: r.callID, StartedAt: at(0), AnsweredAt: at(10), EndedAt: at(73),
		CallType: "OUTBOUND", FromNumber: "1001", ToNumber: customer,
		FlowID: &r.secondFlow, QueueID: &r.support, AgentIDs: []uuid.UUID{r.agent}, PrimaryAgentID: &r.agent,
		RingSec: 6, BotSec: 23, QueueWaitSec: 19, TalkSec: 20, BillSec: 63, TotalSec: 73,
		Status: store.CDRStatusAnswered, HangupCause: "NORMAL_CLEARING",
		Tech: map[string]any{"callerChannelId": channel("phone"), "ringStartedAt": store.FormatRingStartedAt(at(4))},
		Legs: []store.Leg{{Kind: "AGENT", Label: "1001", DurationSec: 20}, {Kind: "TRUNK", Label: customer, DurationSec: 63},
			overflowed("support-zh", 19), bot(secondSlug, 23)},
	}
	assertRow(t, r.row(), want)
}

// The same, from what the switch itself sent for such a call, captured live: the
// second bot's leg still says aicc_did=95185, the number the caller dialled,
// while it was dialled at 95012.
func TestTheSwitchsOwnEventsOfACallThatMetTwoBots(t *testing.T) {
	t.Parallel()
	captured, err := os.ReadFile(filepath.Join("testdata", "events", "two_bots_overflow.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	r := newTwoBotsRig(t)
	r.callID = uuid.MustParse("01a2d493-a3b5-7647-9768-5394d7e41589")
	first, second := uuid.MustParse("01a2d491-2ee8-7226-b69f-4f8dd7c6d589"), uuid.MustParse("01a03c5e-4a83-7ee4-a9c7-bdc84cb91dbd")
	sessions := map[string]func() func(){ // by the SIP dialog of the bot's leg
		"b20d59ba-8104-1240-0282-d9ca5c5853b8": func() func() {
			return r.registry.BotSessionOpened(r.callID, "b20d59ba-8104-1240-0282-d9ca5c5853b8", &first, "lane_1185")
		},
		"c5257167-8104-1240-0282-d9ca5c5853b8": func() func() {
			return r.registry.BotSessionOpened(r.callID, "c5257167-8104-1240-0282-d9ca5c5853b8", &second, secondSlug)
		},
	}
	for line := range strings.Lines(string(captured)) {
		var headers map[string]string
		if err := json.Unmarshal([]byte(line), &headers); err != nil {
			t.Fatal(err)
		}
		ev, ok := Normalize(esl.NewEvent(headers, ""))
		if !ok {
			t.Fatalf("not an event this reads: %s", line)
		}
		r.handle(ev)
		if open := sessions[ev.SIPCallID]; open != nil && ev.Kind == KindChannelAnswer {
			open()()
		}
	}

	got := r.row()
	if got.FlowID == nil || *got.FlowID != first {
		t.Errorf("flowId = %v, want the first bot's %s", got.FlowID, first)
	}
	if got.BotSec != 39 || got.Status != store.CDRStatusNoAnswer || got.MissedReason != MissedAbandonedWaiting || got.IsContained {
		t.Errorf("botSec %d status %s missedReason %q isContained %v", got.BotSec, got.Status, got.MissedReason, got.IsContained)
	}
	want := []store.Leg{bot("lane_1185", 11), overflowed("lane1185", 19), bot(secondSlug, 28)}
	if fmt.Sprint(got.Legs) != fmt.Sprint(want) {
		t.Errorf("legs = %v, want %v", got.Legs, want)
	}
}

// dump is a channel as the switch lists it to an application that just came up.
func dump(id, direction, peer string, created, bridged int, vars map[string]string) map[string]string {
	micros := func(sec int) string { return fmt.Sprint(at(sec).UnixMicro()) }
	d := merged(map[string]string{
		"Unique-ID": channel(id), "Call-Direction": direction, "Answer-State": "answered", "Caller-Context": "public",
		"Caller-ANI": customer, "Caller-Caller-ID-Number": customer,
		"Caller-Channel-Created-Time": micros(created), "Caller-Channel-Answered-Time": micros(created),
	}, vars)
	if peer != "" {
		d["Other-Leg-Unique-ID"], d["Caller-Channel-Bridged-Time"] = channel(peer), micros(bridged)
	}
	return d
}

// restarts is a new process that finds these channels, and this queue line, on
// the switch.
func (r *twoBotsRig) restarts(queued []string, dumps ...map[string]string) {
	r.t.Helper()
	var rows []string
	byID := map[string]string{}
	for _, d := range dumps {
		rows = append(rows, fmt.Sprintf(`{"uuid":"%s","callstate":"ACTIVE","created_epoch":"%d"}`, d["Unique-ID"], at(0).Unix()))
		byID[d["Unique-ID"]] = jsonOf(r.t, d)
	}
	members := switchHolding(map[string][]string{"support-zh": queued}, nil)
	r.attach(NewRegistry(nullPublisher{}), NewAdapter(&fakeCommander{up: true, replyFor: func(cmd string) (string, error) {
		if cmd == "show channels as json" {
			return fmt.Sprintf(`{"row_count":%d,"rows":[%s]}`, len(rows), strings.Join(rows, ",")), nil
		}
		if id, ok := strings.CutPrefix(cmd, "uuid_dump "); ok {
			if id = strings.Fields(id)[0]; id == r.unreadable {
				return "", errors.New("timeout")
			}
			return byID[id], nil
		}
		if get, ok := strings.CutPrefix(cmd, "uuid_getvar "); ok {
			if v := r.caller["variable_"+strings.Fields(get)[1]]; v != "" {
				return v, nil
			}
			return "_undef_", nil
		}
		return members(cmd)
	}}, "aicc.test"))
	r.c.AttachQueues(fakeQueues{})
	if _, err := r.c.AdoptLiveChannels(r.t.Context()); err != nil {
		r.t.Fatal(err)
	}
	r.c.ReconcileWaiting(r.t.Context())
}

// What a restart lost stays lost, and what the switch still holds is read as it
// was: the first bot's stamps while the caller waits, and the second bot's leg
// while it is up (#1185, decision 7).
func TestARestartDuringACallThatMetTwoBots(t *testing.T) {
	t.Parallel()
	toTheQueue := func(r *twoBotsRig) {
		r.arrives()
		r.handsOver("bot1", firstDID, 0, 17)
		r.handle(qJoin("support-zh", 17))
	}
	secondTalksTo := func(r *twoBotsRig, end int) {
		r.handle(qLeft("support-zh", 17, 37, "Cancel", "TIMEOUT"))
		r.talks("bot2", secondDID, 37, end)
		r.onCaller("CHANNEL_HANGUP_COMPLETE", end)
	}
	line := []string{memberRow("support-zh", channel("caller"), customer, at(17), "Waiting")}

	t.Run("in the queue", func(t *testing.T) {
		t.Parallel()
		r := newTwoBotsRig(t)
		toTheQueue(r)
		r.restarts(line, dump("caller", "inbound", "", 0, 0, r.caller))
		secondTalksTo(r, 60)
		got := r.row()
		assertRestartRow(t, got, r.firstFlow, 40, []store.Leg{bot(firstSlug, 17), overflowed("support-zh", 20), bot(secondSlug, 23)})
	})

	t.Run("in the queue, the channel read only from the queue's line", func(t *testing.T) {
		t.Parallel()
		r := newTwoBotsRig(t)
		toTheQueue(r)
		r.restarts(line)
		secondTalksTo(r, 60)
		got := r.row()
		assertRestartRow(t, got, r.firstFlow, 40, []store.Leg{bot(firstSlug, 17), overflowed("support-zh", 20), bot(secondSlug, 23)})
	})

	t.Run("with the agent, who sends the caller to a queue that overflows", func(t *testing.T) {
		t.Parallel()
		r := newTwoBotsRig(t)
		toTheQueue(r)
		r.restarts(nil,
			dump("caller", "inbound", "agent", 0, 20, r.caller),
			dump("agent", "outbound", "caller", 20, 20, map[string]string{"variable_aicc_call_id": r.callID.String(),
				"variable_dialed_user": "1001", "Caller-Destination-Number": "1001", "Caller-Context": "aicc"}))
		r.handle(raw("CHANNEL_HANGUP_COMPLETE", "agent", "outbound", stampedAt(30, nil)))
		r.timesOut("support-zh", 30, 50)
		r.talks("bot2", secondDID, 50, 60)
		r.onCaller("CHANNEL_HANGUP_COMPLETE", 60)
		got := r.row()
		assertRestartRow(t, got, r.firstFlow, 27, []store.Leg{bot(firstSlug, 17),
			{Kind: "AGENT", Label: "1001", DurationSec: 10}, overflowed("support-zh", 19), bot(secondSlug, 10)})
	})

	t.Run("with the second bot", func(t *testing.T) {
		t.Parallel()
		r := newTwoBotsRig(t)
		toTheQueue(r)
		r.handle(qLeft("support-zh", 17, 37, "Cancel", "TIMEOUT"))
		r.answers("bot2", secondDID, 37)()
		r.restarts(nil,
			dump("caller", "inbound", "bot2", 0, 37, r.caller),
			dump("bot2", "outbound", "caller", 37, 37, merged(r.botLegVars(secondDID),
				map[string]string{"variable_sip_call_id": "sip-bot2"})))
		r.onBot("CHANNEL_HANGUP_COMPLETE", "bot2", secondDID, 60, nil)
		r.onCaller("CHANNEL_HANGUP_COMPLETE", 60)
		// The first bot and the queue are what the restart lost.
		got := r.row()
		assertRestartRow(t, got, r.secondFlow, 23, []store.Leg{bot(secondSlug, 23)})
	})

	t.Run("with the second bot, whose leg cannot be read at first", func(t *testing.T) {
		t.Parallel()
		r := newTwoBotsRig(t)
		toTheQueue(r)
		r.handle(qLeft("support-zh", 17, 37, "Cancel", "TIMEOUT"))
		r.answers("bot2", secondDID, 37)()
		r.unreadable = channel("bot2")
		r.restarts(nil,
			dump("caller", "inbound", "bot2", 0, 37, r.caller),
			dump("bot2", "outbound", "caller", 37, 37, merged(r.botLegVars(secondDID),
				map[string]string{"variable_sip_call_id": "sip-bot2"})))
		r.unreadable = ""
		if _, err := r.c.AdoptLiveChannels(t.Context()); err != nil {
			t.Fatal(err)
		}
		r.onBot("CHANNEL_HANGUP_COMPLETE", "bot2", secondDID, 60, nil)
		r.onCaller("CHANNEL_HANGUP_COMPLETE", 60)
		got := r.row()
		assertRestartRow(t, got, r.secondFlow, 23, []store.Leg{bot(secondSlug, 23)})
	})

	t.Run("control: one bot, handed over, then the queue", func(t *testing.T) {
		t.Parallel()
		r := newTwoBotsRig(t)
		toTheQueue(r)
		r.restarts(line, dump("caller", "inbound", "", 0, 0, r.caller))
		r.handle(qLeft("support-zh", 17, 30, "Cancel", "BREAK_OUT"))
		r.onCaller("CHANNEL_HANGUP_COMPLETE", 30)
		got := r.row()
		assertRestartRow(t, got, r.firstFlow, 17, []store.Leg{bot(firstSlug, 17),
			{Kind: "QUEUE", Label: "support-zh", DurationSec: 13, Note: "BREAK_OUT"}})
	})
}

func assertRestartRow(t *testing.T, got store.CDR, flowID uuid.UUID, botSec int, legs []store.Leg) {
	t.Helper()
	if got.FlowID == nil || *got.FlowID != flowID || got.BotSec != botSec {
		t.Errorf("flowId %v botSec %d, want %s and %d", got.FlowID, got.BotSec, flowID, botSec)
	}
	if fmt.Sprint(got.Legs) != fmt.Sprint(legs) {
		t.Errorf("legs = %v, want %v", got.Legs, legs)
	}
}
