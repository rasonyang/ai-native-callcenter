// SPDX-License-Identifier: Apache-2.0

package outbound

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
	"github.com/rasonyang/ai-native-callcenter/internal/esl"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
)

// cdrBook is the ledger the assembler writes to.
type cdrBook struct {
	mu   sync.Mutex
	cdrs []store.CDR
}

func (b *cdrBook) InsertCDR(_ context.Context, c store.CDR) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.cdrs = append(b.cdrs, c)
	return nil
}
func (b *cdrBook) InsertQueueEvent(context.Context, time.Time, *uuid.UUID, uuid.UUID, string, *uuid.UUID, int) error {
	return nil
}
func (b *cdrBook) InsertRecording(_ context.Context, r store.Recording) (store.Recording, error) {
	return r, nil
}
func (b *cdrBook) MarkRecorded(context.Context, uuid.UUID) error { return nil }

func (b *cdrBook) BookedRecordingCallIDs(context.Context, []uuid.UUID) ([]uuid.UUID, error) {
	return nil, nil
}

func (b *cdrBook) all() []store.CDR {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]store.CDR(nil), b.cdrs...)
}

// hangup delivers the switch's hangup for a channel it held, as the listing
// described it, and marks the channel gone on the switch.
func (r *recoveryRig) hangup(t *testing.T, id, cause string, at time.Time) {
	t.Helper()
	r.sw.mu.Lock()
	raw := r.sw.dumps[id]
	r.sw.ended[id] = true
	r.sw.mu.Unlock()
	var h map[string]string
	if err := json.Unmarshal([]byte(raw), &h); err != nil {
		t.Fatal(err)
	}
	h["Event-Name"] = "CHANNEL_HANGUP_COMPLETE"
	h["Hangup-Cause"] = cause
	h["Event-Date-Timestamp"] = strconv.FormatInt(at.UnixMicro(), 10)
	ev, ok := telephony.Normalize(esl.NewEvent(h, ""))
	if !ok {
		t.Fatalf("hangup of %s did not normalize", id)
	}
	r.coord.Handle(context.Background(), ev)
	r.svc.HandleSwitchEvent(ev)
}

// A bot call that outlived the process has no session to write its row. The
// bot's story died with the process, so the row falls to the telephony path;
// without it the call vanishes from the ledger (live 2026-10-12, call
// 01a12ee6): the reap ended both legs and nothing recorded the call.
func TestAReapedBotCallStillGetsItsCDR(t *testing.T) {
	for name, botFirst := range map[string]bool{"customer hangs up first": false, "bot leg hangs up first": true} {
		t.Run(name, func(t *testing.T) {
			rig := newRecoveryRig(t)
			book := &cdrBook{}
			rig.coord.AttachCDR(telephony.NewCDRAssembler(book, nil, nil,
				slog.New(slog.NewTextHandler(io.Discard, nil))))
			cust, bot := deadBot(rig, nil)

			rep := rig.reconcile(t)
			if rep.OrphanedBot != 1 {
				t.Fatalf("report = %+v, want the bot call reaped", rep)
			}

			end := t0.Add(95 * time.Second)
			first, second := cust, bot
			if botFirst {
				first, second = bot, cust
			}
			rig.hangup(t, first, ReconcileCause, end)
			rig.hangup(t, second, ReconcileCause, end.Add(10*time.Millisecond))

			deadline := time.Now().Add(2 * time.Second)
			for len(book.all()) == 0 && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			time.Sleep(50 * time.Millisecond) // a second row would show up by now
			got := book.all()
			if len(got) != 1 {
				t.Fatalf("%d CDRs written, want exactly 1", len(got))
			}
			cdr := got[0]
			if cdr.HangupCause != ReconcileCause {
				t.Errorf("hangupCause = %q, want %q", cdr.HangupCause, ReconcileCause)
			}
			if cdr.AnsweredAt.IsZero() {
				t.Errorf("answeredAt = %v, want the switch's answer time", cdr.AnsweredAt)
			}
			if len(cdr.Legs) != 1 || cdr.Legs[0].Kind != "BOT" || cdr.Legs[0].DurationSec <= 0 {
				t.Errorf("legs = %+v, want the bot's leg with its duration", cdr.Legs)
			}
		})
	}
}

// cdrQueues serves one queue to the waiting-line reconcile.
type cdrQueues struct{ q telephony.QueueSummary }

func (c cdrQueues) QueueByName(_ context.Context, name string) (telephony.QueueSummary, bool) {
	if name == c.q.Name {
		return c.q, true
	}
	return telephony.QueueSummary{}, false
}

func (c cdrQueues) Queues(context.Context) ([]telephony.QueueSummary, error) {
	return []telephony.QueueSummary{c.q}, nil
}

// cdrQueueCommander answers the queue-member listing and uuid_getvar for a
// queued caller, and everything else from the switch.
type cdrQueueCommander struct {
	sw      *liveSwitch
	members string
	vars    map[string]string
}

func (c *cdrQueueCommander) API(cmd string) (string, error) {
	if strings.HasPrefix(cmd, "callcenter_config queue list members ") {
		return c.members, nil
	}
	if after, ok := strings.CutPrefix(cmd, "uuid_getvar "); ok {
		fields := strings.Fields(after)
		if len(fields) == 2 {
			if v, ok := c.vars[fields[1]]; ok {
				return v, nil
			}
		}
		return "_undef_", nil
	}
	return c.sw.API(cmd)
}

func (c *cdrQueueCommander) BgAPI(cmd string) (string, error) { return c.sw.BgAPI(cmd) }
func (c *cdrQueueCommander) IsUp() bool                       { return c.sw.IsUp() }

// An AI outbound call handed to a queue and adopted after a restart must keep
// the type and the two numbers its live call recorded: OUTBOUND, from the DID
// to the dialled customer number. A transfer to the queue rewrote the leg's
// destination to the queue extension, and a customer still queued had no call
// type stamped on the channel to read.
func TestAnAdoptedHandedOverAICallKeepsItsCDRTypeAndNumbers(t *testing.T) {
	for _, tc := range []struct {
		name   string
		queued bool
	}{
		{name: "bridged to an agent"},
		{name: "waiting in the queue", queued: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newRecoveryRig(t)
			book := &cdrBook{}
			assembler := telephony.NewCDRAssembler(book, nil, nil,
				slog.New(slog.NewTextHandler(io.Discard, nil)))
			call := uuid.Must(uuid.NewV7())
			cust := uuid.Must(uuid.NewV7())
			agent := uuid.Must(uuid.NewV7())
			vars := aiVars(call, "95099", "en", "13800000014")
			vars["aicc_dest"] = "7000"
			vars["aicc_bot_sec"] = "10"

			if tc.queued {
				queueID := uuid.Must(uuid.NewV7())
				joined := t0.Add(-90 * time.Second)
				started := joined.Add(-19 * time.Second)
				members := "queue|instance_id|uuid|session_uuid|cid_number|cid_name|system_epoch|joined_epoch|rejoined_epoch|bridge_epoch|abandoned_epoch|base_score|skill_score|serving_agent|serving_system|state|score\n" +
					fmt.Sprintf("support-en|single_box|%s|%s|%s|caller|%d|%d|0|0|0|0|0|agent-wei|single_box|Waiting|50\n+OK\n",
						uuid.Must(uuid.NewV7()), cust.String(), "18688886669", started.Unix(), joined.Unix())
				wcmd := &cdrQueueCommander{sw: rig.sw, members: members, vars: map[string]string{
					"aicc_call_id":   call.String(),
					"aicc_language":  "en",
					"aicc_did":       "95099",
					"aicc_placed_by": telephony.PlacedByDialAI,
					"aicc_placed_to": "13800000014",
					"aicc_bot_sec":   "10",
				}}
				coord := telephony.NewCoordinator(rig.registry, telephony.NewAdapter(wcmd, "aicc.test"), noAgentsAtAll{}, rig.pub)
				coord.AttachQueues(cdrQueues{q: telephony.QueueSummary{
					ID: queueID, Name: "support-en", DisplayName: "Support", SLAThresholdSec: 20,
				}})
				coord.AttachCDR(assembler)
				rig.coord = coord
				rig.sw.add(t0, chanSpec{id: cust, callState: "ACTIVE", answered: true,
					application: "callcenter", age: 100 * time.Second, vars: vars})
				coord.ReconcileWaiting(context.Background())
				rig.reconcile(t)
			} else {
				rig.coord.AttachCDR(assembler)
				rig.sw.add(t0, chanSpec{id: cust, callState: "ACTIVE", answered: true,
					application: "bridge", age: 90 * time.Second, peer: agent.String(), vars: vars})
				rig.sw.add(t0, chanSpec{id: agent, callState: "ACTIVE", answered: true,
					application: "bridge", age: 85 * time.Second, peer: cust.String(),
					vars: map[string]string{
						"aicc_call_id": call.String(), "aicc_extension": "1007", "aicc_dest": "1007",
					}})
				rig.reconcile(t)
			}

			end := t0.Add(95 * time.Second)
			if tc.queued {
				rig.hangup(t, cust.String(), "NORMAL_CLEARING", end)
			} else {
				rig.hangup(t, agent.String(), "NORMAL_CLEARING", end)
				rig.hangup(t, cust.String(), "NORMAL_CLEARING", end.Add(10*time.Millisecond))
			}

			deadline := time.Now().Add(2 * time.Second)
			for len(book.all()) == 0 && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			time.Sleep(30 * time.Millisecond) // a second row would show up by now
			got := book.all()
			if len(got) != 1 {
				t.Fatalf("%d CDRs written, want exactly 1", len(got))
			}
			cdr := got[0]
			if cdr.CallType != "OUTBOUND" || cdr.FromNumber != "95099" || cdr.ToNumber != "13800000014" {
				t.Errorf("cdr = callType %q from %q to %q, want OUTBOUND from 95099 to 13800000014",
					cdr.CallType, cdr.FromNumber, cdr.ToNumber)
			}
		})
	}
}

// Two campaign calls whose legs the switch dropped as the pass listed its
// channels. The hangup of one is handled after the pass and is its ending, with
// the switch's cause; the other's never arrives, and its call is closed when the
// wait for it ends. Each gives its line back once (#1048).
func TestAPlacedCallThatEndsAsTheChannelsAreListedKeepsItsCauseAndGivesItsLineBackOnce(t *testing.T) {
	t.Parallel()
	rig := newRecoveryRig(t)
	book := &cdrBook{}
	rig.coord.AttachCDR(telephony.NewCDRAssembler(book, nil, nil, slog.New(slog.DiscardHandler)))
	// The hooks as the application composes them.
	write := rig.registry.OnCallFinished
	rig.registry.OnCallFinished = func(snap telephony.Snapshot) {
		write(snap)
		rig.svc.CallEnded(snap.CallID)
	}
	rig.registry.OnCallRetired = rig.svc.CallEnded
	var freed atomic.Int32
	rig.svc.SetLinesFreedObserver(func() { freed.Add(1) })
	heard, heardLeg := addPlaced(rig)
	lost, lostLeg := addPlaced(rig)
	rig.reconcile(t)
	if n := rig.svc.LinesInUse("95099"); n != 2 {
		t.Fatalf("%d lines in use for two ringing calls, want 2", n)
	}

	rig.sw.end(heardLeg)
	rig.sw.end(lostLeg)
	time.Sleep(5 * time.Millisecond) // a channel bound after the reading began is left alone
	rig.reconcile(t)
	if n := rig.svc.LinesInUse("95099"); n != 2 {
		t.Errorf("%d lines in use during the wait, want 2", n)
	}
	rig.hangup(t, heardLeg, "USER_BUSY", rig.clock.now())

	// The wait is the real one.
	for deadline := time.Now().Add(20 * time.Second); (len(book.all()) < 2 || freed.Load() < 2) && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	want := map[uuid.UUID]struct {
		cause   string
		outcome campaign.Outcome
	}{
		heard: {"USER_BUSY", campaign.OutcomeBusy},
		lost:  {telephony.VanishedCause, campaign.OutcomeUnknown},
	}
	for _, cdr := range waitCDRs(t, book, 2) {
		outcome := campaign.Classify(campaign.CallEnd{CallID: cdr.CallID, HangupCause: cdr.HangupCause})
		if w := want[cdr.CallID]; cdr.HangupCause != w.cause || outcome != w.outcome {
			t.Errorf("a call ended %q, an attempt %s; want %q, %s", cdr.HangupCause, outcome, w.cause, w.outcome)
		}
	}
	if n := rig.svc.LinesInUse("95099"); n != 0 {
		t.Errorf("%d lines still in use, want 0", n)
	}
	if n := freed.Load(); n != 2 {
		t.Errorf("lines given back %d times, want once for each call", n)
	}
}
