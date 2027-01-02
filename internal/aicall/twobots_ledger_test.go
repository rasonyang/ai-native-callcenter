// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
)

// twoBotsCall is a caller who spoke to novanet_support for 17 s, waited 299 s
// in vain and spoke to mobile_support for 48 s, with the writers of its row:
// each bot's own and the human path's.
type twoBotsCall struct {
	*recordingRig
	switchCall
	first, second *callFacts
	// write is each writer by name.
	write map[string]func()
}

func newTwoBotsCall(t *testing.T, r *recordingRig, secondHandsOver bool) *twoBotsCall {
	t.Helper()
	r.at(0)
	c := &twoBotsCall{recordingRig: r, switchCall: r.call(events.CallTypeInbound, ""), first: testFacts(), second: testFacts()}
	c.second.flowSlug = "mobile_support"
	r.answer(c.switchCall)
	secondLeg := "bot2-" + c.id.String()
	if err := r.reg.BindChannel(secondLeg, c.id); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	at := func(sec int) time.Time { return began.Add(time.Duration(sec) * time.Second) }
	on := func(ev telephony.SwitchEvent) {
		if ev.OccurredAt.IsZero() {
			ev.OccurredAt = r.now()
		}
		r.reg.Dispatch(ev)
	}
	// serves is a bot leg that is up from one second to another, and the
	// session on it with its recorder.
	serves := func(leg string, facts *callFacts, from, to int, handsOver bool) *callRecorder {
		if err := r.reg.Do(c.id, func(call *telephony.Call) {
			if call.PartyByChannel(leg) == nil {
				call.AddParty(leg, "95012", at(from))
			}
			call.PartyByChannel(leg).IsBotLeg = true
		}); err != nil {
			t.Fatal(err)
		}
		on(telephony.SwitchEvent{Kind: telephony.KindChannelAnswer, ChannelID: leg, SIPCallID: "sip-" + leg, OccurredAt: at(from)})
		on(telephony.SwitchEvent{Kind: telephony.KindChannelBridge, ChannelID: leg, OtherChannelID: c.caller, OccurredAt: at(from)})
		r.reg.BotSessionOpened(c.id, "sip-"+leg, facts.flowID, facts.flowSlug)()
		recorder := newStartedRecorder(c.id, began, nil)
		recorder.isRecordingStarted, recorder.callEndsBy = r.reg.RecordingFactsOf(c.id)
		recorder.botAnsweredAt, recorder.endedAt = at(from), at(to)
		if handsOver {
			recorder.markTransferred("", "wants a person")
			recorder.markHandedOver(uuid.Must(uuid.NewV7()))
		}
		on(telephony.SwitchEvent{Kind: telephony.KindChannelHangup, ChannelID: leg, HangupCause: "NORMAL_CLEARING", OccurredAt: at(to)})
		return recorder
	}
	queued := func(queue string, from, to int, reason string) {
		if err := r.reg.Do(c.id, func(call *telephony.Call) {
			call.QueueStays = append(call.QueueStays, telephony.QueueFacts{Name: queue, JoinedAt: at(from), LeftAt: at(to),
				Cause: "Cancel", CancelReason: reason})
		}); err != nil {
			t.Fatal(err)
		}
	}

	firstBot := serves(c.bot, c.first, 0, 17, true)
	queued("support", 17, 316, "TIMEOUT")
	secondBot := serves(secondLeg, c.second, 317, 365, secondHandsOver)
	// What the caller's channel carries at the end: the second bot's stamps,
	// and a duration only of the last one that handed over.
	share := telephony.BotShare{FlowID: c.second.flowID, FlowSlug: c.second.flowSlug, DID: "95001",
		Sec: 17, IsStamped: true, IsSessionStarted: true}
	end := 365
	if secondHandsOver {
		share.Sec, end = 48, 380
		queued("sales", 365, end, "BREAK_OUT")
	}
	c.write = map[string]func(){
		"first bot":  func() { firstBot.finish(r.ledger, c.first, discard()); r.firstRead() },
		"second bot": func() { secondBot.finish(r.ledger, c.second, discard()); r.firstRead() },
		"human path": func() {
			on(telephony.SwitchEvent{Kind: telephony.KindChannelHangup, ChannelID: c.caller,
				HangupCause: "NORMAL_CLEARING", OccurredAt: at(end), Bot: share})
			r.firstRead()
		},
	}
	return c
}

// A call that met two bots has three writers, and its row is the one with every
// bot on it whichever of them comes last (#1185).
func TestTheRowOfACallThatMetTwoBotsIsTheSameInEveryOrder(t *testing.T) {
	r := newRecordingRig(t)
	ctx := context.Background()
	for _, secondHandsOver := range []bool{false, true} {
		rows := map[string]string{}
		for _, order := range [][]string{
			{"first bot", "second bot", "human path"},
			{"first bot", "human path", "second bot"},
			{"second bot", "first bot", "human path"},
			{"human path", "first bot", "second bot"},
			{"human path", "second bot", "first bot"},
		} {
			name := strings.Join(order, ", ")
			t.Run(fmt.Sprintf("the second hands over %v/%s", secondHandsOver, name), func(t *testing.T) {
				c := newTwoBotsCall(t, r, secondHandsOver)
				for _, writer := range order {
					c.write[writer]()
				}
				got, err := r.ledger.GetCDR(ctx, c.id)
				if err != nil {
					t.Fatal(err)
				}
				want := []store.Leg{{Kind: "BOT", Label: "novanet_support", DurationSec: 17},
					{Kind: "QUEUE", Label: "support", DurationSec: 299, Note: "TIMEOUT"},
					{Kind: "BOT", Label: "mobile_support", DurationSec: 48}}
				if secondHandsOver {
					want = append(want, store.Leg{Kind: "QUEUE", Label: "sales", DurationSec: 15, Note: "BREAK_OUT"})
				}
				if !slices.Equal(got.Legs, want) || got.BotSec != 65 || got.FlowID == nil || *got.FlowID != *c.first.flowID {
					t.Errorf("legs %+v botSec %d flowId %v, want %+v, 65 and the first bot's %s",
						got.Legs, got.BotSec, got.FlowID, want, c.first.flowID)
				}
				if !got.CallEndsByAt.IsZero() {
					t.Errorf("callEndsByAt = %s on the row of a call that is over", got.CallEndsByAt)
				}
				rows[name] = comparable(t, got)
			})
		}
		for name, row := range rows {
			if first := rows["first bot, second bot, human path"]; row != first {
				t.Errorf("in the order %s the row is\n%s\nand in the ordinary one\n%s", name, row, first)
			}
		}
	}
}

// comparable is a row without what differs between two calls of the same shape:
// the ids, and the moments, kept as their distance from the start.
func comparable(t *testing.T, cdr store.CDR) string {
	t.Helper()
	took := []time.Duration{cdr.AnsweredAt.Sub(cdr.StartedAt).Round(time.Second), cdr.EndedAt.Sub(cdr.StartedAt).Round(time.Second)}
	cdr.CallID, cdr.FlowID, cdr.QueueID, cdr.Tech = uuid.Nil, nil, nil, nil
	cdr.StartedAt, cdr.AnsweredAt, cdr.EndedAt = time.Time{}, time.Time{}, time.Time{}
	out, err := json.Marshal(cdr)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprint(string(out), took)
}

// The second conversation counts in the average, and the listing and the export
// find the call as they find any other.
func TestTheReportsCountBothBotsOfACall(t *testing.T) {
	r := newRecordingRig(t)
	ctx := context.Background()
	c := newTwoBotsCall(t, r, false)
	c.write["second bot"]()
	c.write["human path"]()

	from, to := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	overview, err := r.ledger.ReportOverview(ctx, from, to, nil)
	if err != nil {
		t.Fatal(err)
	}
	if overview.AvgBotSec != 65 || overview.TotalCalls != 1 || overview.AnsweredCalls != 0 || overview.ContainedCalls != 0 {
		t.Errorf("overview = %+v, want one call, not answered, not contained, 65 s with bots", overview)
	}
	filter := store.CDRFilter{From: from, To: to, Status: store.CDRStatusNoAnswer, Limit: 10}
	page, err := r.ledger.ListCDRs(ctx, filter)
	if err != nil {
		t.Fatal(err)
	}
	exported, err := r.ledger.ExportCDRs(filter).Next(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for name, cdrs := range map[string][]store.CDR{"listing": page.Items, "export": exported} {
		if len(cdrs) != 1 || cdrs[0].CallID != c.id || cdrs[0].BotSec != 65 || len(cdrs[0].Legs) != 3 {
			t.Errorf("%s = %+v, want the one call with both bots", name, cdrs)
		}
	}
}

// A session says on its own leg which flow it runs, and that its conversation
// began only once it has.
func TestASessionNamesItsFlowOnItsOwnLeg(t *testing.T) {
	for _, tc := range []struct {
		name      string
		model     provider.VoiceSession
		until     string
		isStarted bool
	}{
		{"a conversation that starts", newFakeModel(), "ai conversation started", true},
		{"a provider that cannot be opened", failingStart{newFakeModel()}, "ai call could not run", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newCDRRig(t)
			c := r.call(events.CallTypeInbound, "")
			r.reg.Dispatch(telephony.SwitchEvent{Kind: telephony.KindChannelAnswer, ChannelID: c.bot,
				SIPCallID: "sip-" + c.id.String(), OccurredAt: time.Now()})
			r.session(c, tc.model, "", tc.until)

			snap, err := r.reg.Snapshot(c.id)
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range snap.Parties {
				got := p.BotSession
				if p.ChannelID != c.bot {
					if got != (telephony.BotSession{}) {
						t.Errorf("leg %s has the session %+v, which is the bot leg's", p.ChannelID, got)
					}
					continue
				}
				if got.FlowID == nil || got.FlowSlug != "claims-test" || got.IsStarted != tc.isStarted {
					t.Errorf("session = %+v, want the flow claims-test, started %v", got, tc.isStarted)
				}
			}
		})
	}
}
