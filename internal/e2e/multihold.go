// SPDX-License-Identifier: Apache-2.0

// The cases of #980 on the two-instance overlay: an agent in a queue call on
// switch 1 stays In a queue call when switch 2 loads mod_callcenter. e2e.sh
// multi-hold runs it, places the queue callers, hands over instance 1's log and
// restarts what the driver asks.

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/esl"
)

// holdRepairMsg is the line an application logs when it puts an agent back.
const holdRepairMsg = `"msg":"agent in a queue call was reset on the switch; put back"`

// holdProbeUser is the account behind the probe agent. The probe is an agent
// the database knows: an application removes from the shared call-centre
// database, at every switch connect, the agents it does not, and case 3
// restarts one.
const holdProbeUser = "e2e-probe"

// holdWrapUpSec keeps the probe out of the next offer for a moment after a
// call, so that Waiting can be seen before the second caller takes them.
const holdWrapUpSec = 5

type holdDriver struct {
	*queuesDriver
	cfg MultiQueuesConfig
	// probe is the probe's callcenter name.
	probe   string
	probeID uuid.UUID
}

// RunMultiHold runs the cases and writes report.json under cfg.OutDir.
func RunMultiHold(ctx context.Context, cfg MultiQueuesConfig) error {
	if err := os.MkdirAll(cfg.OutDir, 0o755); err != nil {
		return err
	}
	composeJSON, err := os.ReadFile(cfg.ComposeConfig)
	if err != nil {
		return fmt.Errorf("read compose config: %w", err)
	}
	if err := CheckComposeConfig(composeJSON); err != nil {
		return err
	}
	started := time.Now()
	rep := &MultiReport{Case: "hold", StartedAt: started.UTC(), Data: map[string]any{}}
	d := &holdDriver{cfg: cfg, queuesDriver: &queuesDriver{multiDriver: &multiDriver{
		rep: rep, cfg: MultiCampaignConfig{Case: "hold", OutDir: cfg.OutDir, Wait: cfg.Wait}}}}
	runErr := d.holdCases(ctx)

	rep.FinishedAt = time.Now().UTC()
	rep.DurationSec = rep.FinishedAt.Sub(started).Seconds()
	rep.Checks = nonNil(d.chk.checks)
	failures := append([]string{}, d.chk.failures...)
	if runErr != nil {
		failures = append(failures, runIncomplete+runErr.Error())
	}
	rep.Failures = nonNil(failures)
	rep.Passed = len(rep.Failures) == 0
	if err := writeJSON(filepath.Join(cfg.OutDir, "report.json"), rep); err != nil {
		return err
	}
	for _, check := range rep.Checks {
		d.logf("check: %s", check)
	}
	for _, failure := range rep.Failures {
		d.logf("FAILED: %s", failure)
	}
	if !rep.Passed {
		return fmt.Errorf("%d failure(s): %s", len(rep.Failures), strings.Join(rep.Failures, "; "))
	}
	return nil
}

func (d *holdDriver) holdCases(ctx context.Context) error {
	d.c1 = &httpc{base: d.cfg.API, client: newClient()}
	if err := waitReady(ctx, d.c1.client, d.cfg.ReadyURL, d.cfg.Wait); err != nil {
		return err
	}
	if err := d.c1.do(ctx, http.MethodPost, "/auth/login",
		api.LoginRequest{Username: d.cfg.Username, Password: d.cfg.Password}, nil, http.StatusOK); err != nil {
		return err
	}
	for _, s := range []struct {
		addr string
		into **esl.Client
	}{{d.cfg.Switch1ESL, &d.sw1}, {d.cfg.Switch2ESL, &d.sw2}} {
		if err := checkSwitch(ctx, s.addr, d.cfg.ESLPassword); err != nil {
			return err
		}
		client, err := esl.Dial(ctx, s.addr, d.cfg.ESLPassword)
		if err != nil {
			return err
		}
		*s.into = client
	}
	defer func() { d.sw1.Close(); d.sw2.Close() }()
	if err := d.addProbe(ctx); err != nil {
		return err
	}

	tag := strconv.FormatInt(time.Now().Unix()%1_000_000, 10)
	if err := d.heldCall(ctx, "case 1", "mh-a-"+tag, d.reloadSwitch2); err != nil {
		return fmt.Errorf("case 1: %w", err)
	}
	if err := d.heldCall(ctx, "case 2", "mh-b-"+tag, d.restartSwitch2); err != nil {
		return fmt.Errorf("case 2: %w", err)
	}
	if err := d.ask(ctx, "start-aicc2"); err != nil {
		return fmt.Errorf("case 2: %w", err)
	}
	if err := d.heldCall(ctx, "case 3", "mh-c-"+tag, d.restartAppThenReload); err != nil {
		return fmt.Errorf("case 3: %w", err)
	}
	if err := d.undisturbedCall(ctx, "case 4", "mh-d-"+tag); err != nil {
		return fmt.Errorf("case 4: %w", err)
	}
	if err := d.ownReloadCall(ctx, "case 5", "mh-e-"+tag); err != nil {
		return fmt.Errorf("case 5: %w", err)
	}
	return nil
}

// addProbe creates the probe's account through instance 1, once per
// environment, and reads the name the switch knows the agent by.
func (d *holdDriver) addProbe(ctx context.Context) error {
	if err := d.c1.do(ctx, http.MethodPost, "/users", api.UserCreate{
		Username: holdProbeUser, Password: "e2e-" + holdProbeUser, Role: api.RoleAGENT,
	}, nil, http.StatusCreated, http.StatusConflict); err != nil {
		return err
	}
	var list api.RosterList
	if err := d.c1.do(ctx, http.MethodGet, "/agents", nil, &list, http.StatusOK); err != nil {
		return err
	}
	for _, row := range list.Items {
		if row.Username == holdProbeUser {
			d.probe, d.probeID = row.CallcenterName, row.AgentID
			return nil
		}
	}
	return fmt.Errorf("GET /agents has no row for %s", holdProbeUser)
}

// heldCall is cases 1 to 3: the probe is in a queue call on switch 1, reset
// makes another switch load mod_callcenter, and a second caller enters.
func (d *holdDriver) heldCall(ctx context.Context, label, name string,
	reset func(context.Context, string) error) (err error) {
	queue, err := d.staffedQueue(ctx, name, holdWrapUpSec)
	if err != nil {
		return err
	}
	var callIDs []uuid.UUID
	defer func() { d.cleanUp(ctx, queue, callIDs) }()

	firstID, first, err := d.answeredCall(ctx, queue)
	if err != nil {
		return err
	}
	callIDs = append(callIDs, firstID)
	if err := reset(ctx, label); err != nil {
		return err
	}
	d.wantProbeState(ctx, label+": after the reset", "In a queue call", 10*time.Second)

	secondID, err := d.callInto(ctx, queue)
	if err != nil {
		return err
	}
	callIDs = append(callIDs, secondID)
	var second map[string]string
	if err := d.poll(ctx, "the second caller in "+name, time.Minute, func(context.Context) (bool, error) {
		rows, err := d.members(name)
		for _, row := range rows {
			if row["session_uuid"] != first {
				second = row
				return true, err
			}
		}
		return false, err
	}); err != nil {
		return err
	}
	// Ten seconds in the queue: the dispatcher offers within one.
	for range 10 {
		row, err := d.memberByChannel(name, second["session_uuid"])
		if err != nil {
			return err
		}
		second = row
		if row["state"] != "Waiting" || row["serving_agent"] != "" {
			break
		}
		if err := sleep(ctx, time.Second); err != nil {
			return err
		}
	}
	d.chk.That(second["state"] == "Waiting" && second["serving_agent"] == "",
		"%s: the second caller's state is %q, offered to %q", label, second["state"], second["serving_agent"])

	if err := switchCommand(d.sw1, "uuid_kill "+first); err != nil {
		return err
	}
	var state, tier string
	err = d.poll(ctx, "the probe Waiting with its tier Ready", 4*time.Second, func(context.Context) (bool, error) {
		var err error
		if state, err = d.probeState(); err != nil {
			return false, err
		}
		tier, err = d.probeTier(name)
		return state == "Waiting" && tier == "Ready", err
	})
	d.chk.That(err == nil, "%s: the first call over, the probe is %q and its tier %q", label, state, tier)

	if err := d.wantAnswered(ctx, label+": the second caller", name, second["session_uuid"]); err != nil {
		return err
	}
	if err := switchCommand(d.sw1, "uuid_kill "+second["session_uuid"]); err != nil {
		return err
	}
	d.wantStaysWaiting(ctx, label)

	lines, err := d.repairLines(ctx, firstID)
	if err != nil {
		return err
	}
	d.chk.That(len(lines) > 0, "%s: instance 1's log names the agent %s and the call %s in %d repair line(s)",
		label, d.probe, firstID, len(lines))
	return nil
}

// undisturbedCall is case 4: no reload, so nothing is repaired.
func (d *holdDriver) undisturbedCall(ctx context.Context, label, name string) error {
	queue, err := d.staffedQueue(ctx, name, 0)
	if err != nil {
		return err
	}
	var callIDs []uuid.UUID
	defer func() { d.cleanUp(ctx, queue, callIDs) }()
	callID, caller, err := d.answeredCall(ctx, queue)
	if err != nil {
		return err
	}
	callIDs = append(callIDs, callID)
	// Three periods of the pass, with nothing to repair.
	if err := sleep(ctx, 6*time.Second); err != nil {
		return err
	}
	d.wantProbeState(ctx, label+": six seconds into the call", "In a queue call", time.Second)
	if err := switchCommand(d.sw1, "uuid_kill "+caller); err != nil {
		return err
	}
	d.wantStaysWaiting(ctx, label)
	lines, err := d.repairLines(ctx, callID)
	if err != nil {
		return err
	}
	d.chk.That(len(lines) == 0, "%s: instance 1's log has %d repair line(s) for the call %s", label, len(lines), callID)
	return nil
}

// ownReloadCall is case 5: switch 1, the probe's own, loads mod_callcenter
// during the call, which ends the module's hold on it. The probe is not held
// until the application reads the call from the channels again, at its restart;
// then they are put back, and when the call ends nothing but the application
// puts them Waiting.
func (d *holdDriver) ownReloadCall(ctx context.Context, label, name string) error {
	queue, err := d.staffedQueue(ctx, name, 0)
	if err != nil {
		return err
	}
	var callIDs []uuid.UUID
	defer func() { d.cleanUp(ctx, queue, callIDs) }()
	callID, caller, err := d.answeredCall(ctx, queue)
	if err != nil {
		return err
	}
	callIDs = append(callIDs, callID)
	if err := d.reload(label, d.sw1, "switch 1"); err != nil {
		return err
	}
	// Three periods of the pass.
	if err := sleep(ctx, 6*time.Second); err != nil {
		return err
	}
	d.wantProbeState(ctx, label+": after the probe's own switch reloaded", "Waiting", time.Second)
	if err := d.ask(ctx, "restart-aicc"); err != nil {
		return err
	}
	d.wantProbeState(ctx, label+": instance 1 restarted", "In a queue call", 10*time.Second)
	bond, err := d.sw1.API("uuid_getvar " + caller + " signal_bond")
	if err != nil {
		return err
	}
	bond = strings.TrimSpace(bond)
	d.chk.That(bond != "" && bond != "_undef_" && !strings.HasPrefix(bond, "-ERR"),
		"%s: the caller is still bridged, to %q", label, bond)
	if err := switchCommand(d.sw1, "uuid_kill "+caller); err != nil {
		return err
	}
	d.wantStaysWaiting(ctx, label)
	lines, err := d.repairLines(ctx, callID)
	if err != nil {
		return err
	}
	d.chk.That(len(lines) > 0, "%s: instance 1's log names the agent %s and the call %s in %d repair line(s)",
		label, d.probe, callID, len(lines))
	return nil
}

// staffedQueue is a queue on switch 1 that only the probe answers, and the
// probe Available at a phone the simulator plays.
func (d *holdDriver) staffedQueue(ctx context.Context, name string, wrapUpSec int) (api.Queue, error) {
	queue, err := d.createQueue(ctx, name, 600)
	if err != nil {
		return queue, err
	}
	if out, err := d.sw1.API("callcenter_config agent add " + d.probe + " callback"); err != nil {
		return queue, err
	} else if !strings.HasPrefix(out, "+OK") && !strings.Contains(out, "Agent already exist") {
		return queue, fmt.Errorf("agent add: %s", strings.TrimSpace(out))
	}
	for _, cmd := range []string{
		"callcenter_config agent set contact " + d.probe + " sofia/gateway/e2e_calleesim/" + queueAgentNumber,
		"callcenter_config agent set wrap_up_time " + d.probe + " " + strconv.Itoa(wrapUpSec),
		"callcenter_config agent set state " + d.probe + " Waiting",
		"callcenter_config agent set status " + d.probe + " Available",
	} {
		if err := switchCommand(d.sw1, cmd); err != nil {
			return queue, err
		}
	}
	return queue, d.c1.do(ctx, http.MethodPut, "/queues/"+queue.ID.String()+"/agents",
		api.StaffQueueRequest{AgentID: d.probeID}, nil, http.StatusNoContent)
}

// cleanUp takes a case's callers and queue away, so the next case starts with
// the probe on one queue and nobody waiting.
func (d *holdDriver) cleanUp(ctx context.Context, queue api.Queue, callIDs []uuid.UUID) {
	for _, id := range callIDs {
		_, _ = d.sw1.API("hupall NORMAL_CLEARING aicc_call_id " + id.String())
	}
	if err := d.deleteQueue(ctx, queue); err != nil {
		d.logf("delete %s: %v", queue.Name, err)
	}
}

// callInto has e2e.sh send a caller to a queue's number on switch 1.
func (d *holdDriver) callInto(ctx context.Context, queue api.Queue) (uuid.UUID, error) {
	callID := uuid.Must(uuid.NewV7())
	return callID, d.ask(ctx, fmt.Sprintf("queue-caller freeswitch %s %s %s",
		queueCallerNumber, queue.ExtNumber, callID))
}

// answeredCall puts one caller into the queue and waits for the probe to
// answer; it returns the call id and the caller's channel.
func (d *holdDriver) answeredCall(ctx context.Context, queue api.Queue) (uuid.UUID, string, error) {
	callID, err := d.callInto(ctx, queue)
	if err != nil {
		return callID, "", err
	}
	var channel string
	if err := d.poll(ctx, "a caller in "+queue.Name, time.Minute, func(context.Context) (bool, error) {
		rows, err := d.members(queue.Name)
		if len(rows) == 0 {
			return false, err
		}
		channel = rows[0]["session_uuid"]
		return true, err
	}); err != nil {
		return callID, "", err
	}
	if err := d.wantAnswered(ctx, "the first caller", queue.Name, channel); err != nil {
		return callID, channel, err
	}
	d.wantProbeState(ctx, "the probe answered", "In a queue call", 10*time.Second)
	return callID, channel, nil
}

// wantAnswered waits until a queue's caller is bridged to the probe.
func (d *holdDriver) wantAnswered(ctx context.Context, label, queue, channel string) error {
	var member map[string]string
	var bond string
	err := d.poll(ctx, label+" answered by the probe", time.Minute, func(context.Context) (bool, error) {
		var err error
		if member, err = d.memberByChannel(queue, channel); err != nil || member["state"] != "Answered" {
			return false, err
		}
		bond, err = d.sw1.API("uuid_getvar " + channel + " signal_bond")
		bond = strings.TrimSpace(bond)
		return err == nil && bond != "" && bond != "_undef_" && !strings.HasPrefix(bond, "-ERR"), err
	})
	if err != nil {
		return fmt.Errorf("%w (member %v, signal_bond %q)", err, member, bond)
	}
	d.chk.That(member["serving_agent"] == d.probe, "%s is answered by %q", label, member["serving_agent"])
	return nil
}

func (d *holdDriver) members(queue string) ([]map[string]string, error) {
	return switchRows(d.sw1, "callcenter_config queue list members "+queue)
}

func (d *holdDriver) memberByChannel(queue, channel string) (map[string]string, error) {
	rows, err := d.members(queue)
	for _, row := range rows {
		if row["session_uuid"] == channel {
			return row, err
		}
	}
	return map[string]string{}, err
}

func (d *holdDriver) probeState() (string, error) {
	rows, err := switchRows(d.sw1, "callcenter_config agent list")
	for _, row := range rows {
		if row["name"] == d.probe {
			return row["state"], err
		}
	}
	return "", err
}

func (d *holdDriver) probeTier(queue string) (string, error) {
	rows, err := switchRows(d.sw1, "callcenter_config tier list")
	for _, row := range rows {
		if row["queue"] == queue && row["agent"] == d.probe {
			return row["state"], err
		}
	}
	return "", err
}

// wantProbeState records whether the probe reaches a state within a bound.
func (d *holdDriver) wantProbeState(ctx context.Context, when, want string, within time.Duration) {
	var state string
	err := d.poll(ctx, "the probe "+want, within, func(context.Context) (bool, error) {
		var err error
		state, err = d.probeState()
		return state == want, err
	})
	d.chk.That(err == nil, "%s: the probe is %q (want %q)", when, state, want)
}

// wantStaysWaiting checks the call over leaves the probe Waiting, and that
// nothing puts them back into it.
func (d *holdDriver) wantStaysWaiting(ctx context.Context, label string) {
	d.wantProbeState(ctx, label+": the last call over", "Waiting", 10*time.Second)
	state := "Waiting"
	for i := 0; i < 6 && state == "Waiting"; i++ {
		if sleep(ctx, time.Second) != nil {
			return
		}
		now, err := d.probeState()
		if err != nil {
			now = err.Error()
		}
		state = now
	}
	d.chk.That(state == "Waiting", "%s: six seconds later the probe is %q", label, state)
}

// repairLines are instance 1's log lines that put the probe back into a call.
func (d *holdDriver) repairLines(ctx context.Context, callID uuid.UUID) ([]string, error) {
	if err := d.ask(ctx, "dump-aicc-log"); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(d.cfg.OutDir, "aicc.log"))
	if err != nil {
		return nil, err
	}
	var lines []string
	for line := range strings.SplitSeq(string(data), "\n") {
		if strings.Contains(line, holdRepairMsg) &&
			strings.Contains(line, `"agent":"`+d.probe+`"`) &&
			strings.Contains(line, `"callId":"`+callID.String()+`"`) {
			lines = append(lines, line)
		}
	}
	return lines, nil
}

// reloadSwitch2 makes switch 2 load mod_callcenter again, which puts every
// agent row of the shared database back to Waiting.
func (d *holdDriver) reloadSwitch2(_ context.Context, label string) error {
	return d.reload(label, d.sw2, "switch 2")
}

func (d *holdDriver) reload(label string, sw *esl.Client, which string) error {
	out, err := sw.API("reload mod_callcenter")
	if err != nil {
		return fmt.Errorf("reload mod_callcenter: %w", err)
	}
	d.logf("%s: reload mod_callcenter on %s: %q", label, which, strings.TrimSpace(out))
	if !strings.Contains(out, "+OK") {
		return fmt.Errorf("reload mod_callcenter: %s", strings.TrimSpace(out))
	}
	return nil
}

// restartSwitch2 restarts switch 2 with instance 2's application stopped, so
// one application is left on the call-centre database.
func (d *holdDriver) restartSwitch2(ctx context.Context, _ string) error {
	if err := d.ask(ctx, "stop-aicc2"); err != nil {
		return err
	}
	d.sw2.Close()
	if err := d.ask(ctx, "restart-freeswitch2"); err != nil {
		return err
	}
	return d.poll(ctx, "switch 2's event socket", time.Minute, func(ctx context.Context) (bool, error) {
		client, err := esl.Dial(ctx, d.cfg.Switch2ESL, d.cfg.ESLPassword)
		if err != nil {
			return false, err
		}
		d.sw2 = client
		return true, nil
	})
}

// restartAppThenReload restarts instance 1's application during the queue call,
// so it learns of the call from the channels alone, then reloads switch 2.
func (d *holdDriver) restartAppThenReload(ctx context.Context, label string) error {
	if err := d.ask(ctx, "restart-aicc"); err != nil {
		return err
	}
	d.wantProbeState(ctx, label+": instance 1 restarted, before the reload", "In a queue call", time.Second)
	return d.reloadSwitch2(ctx, label)
}
