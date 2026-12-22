// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/esl"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
)

// MultiWaitingConfig is what the driver of #984's overlay cases needs.
type MultiWaitingConfig struct {
	API, API2           string
	ReadyURL, ReadyURL2 string
	// ESL, ESL2 are the two switches' event sockets.
	ESL, ESL2, ESLPassword string
	ComposeConfig          string
	Username, Password     string
	OutDir                 string
	Wait                   time.Duration
}

// waitingCaller is one caller put into the queue: the switch it waits on, the
// number it is called and calls from, and the call id it is given.
type waitingCaller struct {
	Service string    `json:"service"`
	Number  string    `json:"number"`
	CallID  uuid.UUID `json:"callId"`
}

// Numbers of deploy/e2e/scenario.json that answer and never hang up.
var (
	waitingNumbers1 = []string{"+12025550101", "+12025550119"}
	waitingNumbers2 = []string{"+8613988886601", "+8613988886619", "+12025550215"}
)

var waitingScopes = []string{"config:read", "config:write", "calls:read:own", "calls:read:all"}

type waitingInstance struct {
	name    string
	c       *httpc
	switchC *esl.Client
	callers []waitingCaller
}

// RunMultiWaiting runs the two cases of #984 on the two-instance overlay: each
// instance's waiting line holds its own switch's callers, and a resume point of
// the other instance is answered with SYSTEM_RESET. e2e.sh places the calls
// and restarts the applications when asked.
func RunMultiWaiting(ctx context.Context, cfg MultiWaitingConfig) error {
	composeJSON, err := os.ReadFile(cfg.ComposeConfig)
	if err != nil {
		return fmt.Errorf("read compose config: %w", err)
	}
	if err := CheckComposeConfig(composeJSON); err != nil {
		return err
	}
	started := time.Now()
	d := &multiDriver{
		cfg: MultiCampaignConfig{Case: "waiting", OutDir: cfg.OutDir, Wait: cfg.Wait},
		rep: &MultiReport{Case: "waiting", StartedAt: started.UTC(), Data: map[string]any{}},
	}
	runErr := d.caseWaiting(ctx, cfg)
	rep := d.rep
	rep.FinishedAt = time.Now().UTC()
	rep.DurationSec = rep.FinishedAt.Sub(started).Seconds()
	rep.Checks = nonNil(d.chk.checks)
	failures := append([]string{}, d.chk.failures...)
	if runErr != nil {
		failures = append(failures, "run error: "+runErr.Error())
	}
	rep.Failures = nonNil(failures)
	rep.Passed = len(rep.Failures) == 0
	if err := writeJSON(filepath.Join(cfg.OutDir, "report.json"), rep); err != nil {
		return err
	}
	if !rep.Passed {
		return fmt.Errorf("%d assertion(s) failed: %s", len(rep.Failures), strings.Join(rep.Failures, "; "))
	}
	return nil
}

func (d *multiDriver) caseWaiting(ctx context.Context, cfg MultiWaitingConfig) error {
	one := &waitingInstance{name: "instance 1"}
	two := &waitingInstance{name: "instance 2"}
	for _, side := range []struct {
		in               *waitingInstance
		api, ready, addr string
		service          string
		numbers          []string
	}{
		{one, cfg.API, cfg.ReadyURL, cfg.ESL, "freeswitch", waitingNumbers1},
		{two, cfg.API2, cfg.ReadyURL2, cfg.ESL2, "freeswitch2", waitingNumbers2},
	} {
		side.in.c = &httpc{base: side.api, client: newClient()}
		if err := waitReady(ctx, side.in.c.client, side.ready, cfg.Wait); err != nil {
			return err
		}
		if err := side.in.c.signInWithKey(ctx, cfg.Username, cfg.Password, "e2e-waiting", waitingScopes); err != nil {
			return err
		}
		switchC, err := esl.Dial(ctx, side.addr, cfg.ESLPassword)
		if err != nil {
			return fmt.Errorf("event socket of %s: %w", side.service, err)
		}
		defer switchC.Close()
		side.in.switchC = switchC
		for _, number := range side.numbers {
			side.in.callers = append(side.in.callers,
				waitingCaller{Service: side.service, Number: number, CallID: uuid.Must(uuid.NewV7())})
		}
	}
	// Whatever is still up goes, so the environment is left without callers.
	defer func() {
		for _, in := range []*waitingInstance{one, two} {
			for _, caller := range in.callers {
				_, _ = in.switchC.API("hupall NORMAL_CLEARING aicc_call_id " + caller.CallID.String())
			}
		}
	}()

	maxWait, noRecording := 3600, false
	var queue api.Queue
	if err := one.c.do(ctx, http.MethodPost, "/queues", api.QueueWrite{
		Name:       fmt.Sprintf("e2e-waiting-%d", time.Now().UnixNano()),
		MaxWaitSec: &maxWait, MaxWaitNoAgentSec: &maxWait, IsRecordingEnabled: &noRecording,
	}, &queue, http.StatusCreated); err != nil {
		return fmt.Errorf("create queue: %w", err)
	}
	var lines strings.Builder
	for _, caller := range append(slices.Clone(one.callers), two.callers...) {
		fmt.Fprintf(&lines, "%s %s %s %s\n", caller.Service, caller.Number, queue.ExtNumber, caller.CallID)
	}
	d.writeFile("callers", lines.String())
	d.rep.Data["callers"] = append(slices.Clone(one.callers), two.callers...)
	if err := d.ask(ctx, "queue-callers"); err != nil {
		return err
	}
	// Live joins first: each caller is in a queue before anything restarts.
	for _, in := range []*waitingInstance{one, two} {
		if err := d.poll(ctx, in.name+"'s callers in the queue", time.Minute, func(ctx context.Context) (bool, error) {
			got, err := waitingLineOf(ctx, in.c)
			return maps.Equal(got, lineFor(in.callers)), err
		}); err != nil {
			return err
		}
	}

	if err := d.ask(ctx, "restart-apps"); err != nil {
		return err
	}
	// e2e.sh answers once both applications logged their reconcile, so one
	// read is the rebuilt line.
	for _, in := range []*waitingInstance{one, two} {
		if err := d.checkLine(ctx, in, "after the restart", in.callers); err != nil {
			return err
		}
	}

	// One hang-up on each switch, seen on each instance's own stream: the
	// first case's last step, and the events the second case resumes across.
	tap1, err := openEventTap(ctx, cfg.API, cfg.Username, cfg.Password)
	if err != nil {
		return err
	}
	defer func() { _, _ = tap1.stop() }()
	tap2, err := openEventTap(ctx, cfg.API2, cfg.Username, cfg.Password)
	if err != nil {
		return err
	}
	defer func() { _, _ = tap2.stop() }()

	gone2 := two.callers[2]
	if err := d.hangUp(two, gone2); err != nil {
		return err
	}
	if err := d.waitLeft(ctx, tap2, queue.ID, gone2.CallID); err != nil {
		return err
	}
	if err := d.checkLine(ctx, two, "after one hang-up on switch 2", two.callers[:2]); err != nil {
		return err
	}
	if err := d.checkLine(ctx, one, "after one hang-up on switch 2", one.callers); err != nil {
		return err
	}
	for _, ev := range tapped(tap1) {
		d.chk.That(ev.CallID == nil || *ev.CallID != gone2.CallID,
			"instance 1's stream carries nothing of switch 2's caller (%s seq %d)", ev.Type, ev.Seq)
	}
	gone1 := one.callers[1]
	if err := d.hangUp(one, gone1); err != nil {
		return err
	}
	if err := d.waitLeft(ctx, tap1, queue.ID, gone1.CallID); err != nil {
		return err
	}

	seen1, seen2 := tapped(tap1), tapped(tap2)
	id1, id2 := seen1[0].Seq, seen2[0].Seq
	d.rep.Data["instance1EventId"], d.rep.Data["instance2EventId"] = id1, id2
	d.logf("instance 1 issued %d, instance 2 issued %d", id1, id2)

	type resume struct {
		name  string
		api   string
		after int64
		own   *eventTap // nil for the other instance's id
		last  waitingCaller
		tap   *eventTap
	}
	resumes := []*resume{
		{name: "instance 2 resumed with instance 1's id", api: cfg.API2, after: id1, last: two.callers[0]},
		{name: "instance 1 resumed with instance 2's id", api: cfg.API, after: id2, last: one.callers[0]},
		{name: "instance 1 resumed with its own id", api: cfg.API, after: id1, own: tap1, last: one.callers[0]},
		{name: "instance 2 resumed with its own id", api: cfg.API2, after: id2, own: tap2, last: two.callers[0]},
	}
	for _, r := range resumes {
		tap, err := openEventTapAfter(ctx, r.api, cfg.Username, cfg.Password, strconv.FormatInt(r.after, 10))
		if err != nil {
			return err
		}
		defer func() { _, _ = tap.stop() }()
		r.tap = tap
	}
	// A live event after the resumed streams are open, so that "one reset" and
	// "replayed" are read once the history is behind them.
	for _, side := range []*waitingInstance{one, two} {
		if err := d.hangUp(side, side.callers[0]); err != nil {
			return err
		}
	}
	for _, r := range resumes {
		if err := d.waitLeft(ctx, r.tap, queue.ID, r.last.CallID); err != nil {
			return fmt.Errorf("%s: %w", r.name, err)
		}
		if r.own != nil {
			if err := d.waitLeft(ctx, r.own, queue.ID, r.last.CallID); err != nil {
				return err
			}
		}
		got := tapped(r.tap)
		resets := 0
		for _, ev := range got {
			if ev.Type == events.TypeSystemReset {
				resets++
			}
		}
		upTo := func(list []events.Event) []int64 {
			var seqs []int64
			for _, ev := range list {
				if ev.Seq <= r.after {
					continue
				}
				seqs = append(seqs, ev.Seq)
				if isLeft(ev, queue.ID, r.last.CallID) {
					break
				}
			}
			return seqs
		}
		if r.own == nil {
			left := 0
			for _, ev := range got {
				if ev.Type == events.TypeQueueLeft {
					left++
				}
			}
			d.chk.That(resets == 1 && got[0].Type == events.TypeSystemReset,
				"%s: exactly one SYSTEM_RESET, first (%d, first frame %s)", r.name, resets, got[0].Type)
			d.chk.That(left == 1, "%s: nothing replayed, one QUEUE_LEFT, the live one (%d)", r.name, left)
			continue
		}
		want, have := upTo(tapped(r.own)), upTo(got)
		d.chk.That(resets == 0, "%s: no SYSTEM_RESET (%d)", r.name, resets)
		d.chk.That(len(want) > 1 && slices.Equal(want, have),
			"%s: the later events are replayed (%v, want %v)", r.name, have, want)
	}
	return nil
}

func (d *multiDriver) hangUp(in *waitingInstance, caller waitingCaller) error {
	out, err := in.switchC.API("hupall NORMAL_CLEARING aicc_call_id " + caller.CallID.String())
	if err != nil {
		return fmt.Errorf("hang up %s: %w", caller.Number, err)
	}
	d.logf("hung up %s on %s: %s", caller.Number, caller.Service, strings.TrimSpace(out))
	return nil
}

// checkLine reads an instance's waiting line once and holds it to callers.
func (d *multiDriver) checkLine(ctx context.Context, in *waitingInstance, when string, callers []waitingCaller) error {
	got, err := waitingLineOf(ctx, in.c)
	if err != nil {
		return err
	}
	want := lineFor(callers)
	d.chk.That(maps.Equal(got, want), "%s %s: GET /calls/waiting lists %v, want %v", in.name, when, got, want)
	return nil
}

// waitingLineOf is GET /calls/waiting as number → call id.
func waitingLineOf(ctx context.Context, c *httpc) (map[string]uuid.UUID, error) {
	var list api.WaitingCallList
	if err := c.do(ctx, http.MethodGet, "/calls/waiting", nil, &list, http.StatusOK); err != nil {
		return nil, err
	}
	line := map[string]uuid.UUID{}
	for _, call := range list.Items {
		line[call.FromNumber] = call.CallID
	}
	return line, nil
}

func lineFor(callers []waitingCaller) map[string]uuid.UUID {
	line := map[string]uuid.UUID{}
	for _, caller := range callers {
		line[caller.Number] = caller.CallID
	}
	return line
}

// tapped is what a stream has carried so far.
func tapped(t *eventTap) []events.Event {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []events.Event
	for _, data := range t.data {
		var ev events.Event
		if json.Unmarshal(data, &ev) == nil {
			out = append(out, ev)
		}
	}
	return out
}

func isLeft(ev events.Event, queueID, callID uuid.UUID) bool {
	return ev.Type == events.TypeQueueLeft && ev.QueueID != nil && *ev.QueueID == queueID &&
		ev.CallID != nil && *ev.CallID == callID
}

// waitLeft waits until the stream carried the caller's QUEUE_LEFT and the
// queue's count after it.
func (d *multiDriver) waitLeft(ctx context.Context, t *eventTap, queueID, callID uuid.UUID) error {
	return d.poll(ctx, "QUEUE_LEFT and QUEUE_COUNT for "+callID.String(), time.Minute, func(context.Context) (bool, error) {
		left := false
		for _, ev := range tapped(t) {
			left = left || isLeft(ev, queueID, callID)
			if left && ev.Type == events.TypeQueueCount && ev.QueueID != nil && *ev.QueueID == queueID {
				return true, nil
			}
		}
		return false, nil
	})
}
