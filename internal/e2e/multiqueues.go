// SPDX-License-Identifier: Apache-2.0

// The queue cases of #985 on the two-instance overlay: a queue written through
// instance 1 reaches switch 2 when POST /queues/reload is called on instance 2.
// And those of #1000: a queue disabled through the instance whose switch its
// callers wait on. e2e.sh multi-queues runs it, places the queue callers and
// stops and starts instance 2 when the driver asks.

package e2e

import (
	"context"
	"fmt"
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
)

// The numbers the callee simulator answers with a tone and never hangs up, in
// the fictional range: one for every caller, one for the agent's phone.
const (
	queueCallerNumber = "+12025550101"
	queueAgentNumber  = "+12025550119"
)

// queueCallerName holds mod_callcenter's column separator, which the switch
// prints as it is in a member listing.
const queueCallerName = "ACME|Sales"

// queueProbeAgent is an agent only the switch knows.
const queueProbeAgent = "e2e-probe"

// MultiQueuesConfig is what the queue cases need to know.
type MultiQueuesConfig struct {
	API, API2           string
	ReadyURL, ReadyURL2 string
	Switch1ESL          string
	Switch2ESL          string
	ESLPassword         string
	ComposeConfig       string
	Username, Password  string
	OutDir              string
	Wait                time.Duration
}

type queuesDriver struct {
	*multiDriver
	// reloader holds queues:reload and nothing else, on instance 2.
	reloader *httpc
	sw1, sw2 *esl.Client
}

// RunMultiQueues runs the cases and writes report.json under cfg.OutDir.
func RunMultiQueues(ctx context.Context, cfg MultiQueuesConfig) error {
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
	rep := &MultiReport{Case: "queues", StartedAt: started.UTC(), Data: map[string]any{}}
	d := &queuesDriver{multiDriver: &multiDriver{rep: rep, cfg: MultiCampaignConfig{
		Case: "queues", API: cfg.API, API2: cfg.API2, ReadyURL: cfg.ReadyURL, ReadyURL2: cfg.ReadyURL2,
		Username: cfg.Username, Password: cfg.Password, OutDir: cfg.OutDir, Wait: cfg.Wait,
	}}}
	runErr := d.queueCases(ctx, cfg)

	rep.FinishedAt = time.Now().UTC()
	rep.DurationSec = rep.FinishedAt.Sub(rep.StartedAt).Seconds()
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
	if !rep.Passed {
		return fmt.Errorf("%d failure(s): %s", len(rep.Failures), strings.Join(rep.Failures, "; "))
	}
	return nil
}

func (d *queuesDriver) queueCases(ctx context.Context, cfg MultiQueuesConfig) error {
	if err := d.login(ctx, 1); err != nil {
		return err
	}
	if err := d.login(ctx, 2); err != nil {
		return err
	}
	d.reloader = &httpc{base: cfg.API2, client: newClient()}
	if err := d.reloader.signInWithKey(ctx, cfg.Username, cfg.Password, "e2e-queues-reload",
		[]string{"queues:reload"}); err != nil {
		return err
	}
	for _, s := range []struct {
		addr string
		into **esl.Client
	}{{cfg.Switch1ESL, &d.sw1}, {cfg.Switch2ESL, &d.sw2}} {
		if err := checkSwitch(ctx, s.addr, cfg.ESLPassword); err != nil {
			return err
		}
		client, err := esl.Dial(ctx, s.addr, cfg.ESLPassword)
		if err != nil {
			return err
		}
		defer client.Close()
		*s.into = client
	}

	tag := strconv.FormatInt(time.Now().Unix()%1_000_000, 10)
	if err := d.queueLifeCycle(ctx, "mq-a-"+tag); err != nil {
		return fmt.Errorf("cases 1 to 4: %w", err)
	}
	if err := d.queueRemovedWhileACallerWaits(ctx, "case 5", "deleted", "mq-b-"+tag, d.deleteQueue); err != nil {
		return fmt.Errorf("case 5: %w", err)
	}
	if err := d.queueChangesMissed(ctx, "mq-c-"+tag, "mq-d-"+tag); err != nil {
		return fmt.Errorf("case 6: %w", err)
	}
	if err := d.queueRemovedWhileACallerWaits(ctx, "case 7", "disabled", "mq-e-"+tag, d.disableQueue(d.c1)); err != nil {
		return fmt.Errorf("case 7: %w", err)
	}
	if err := d.queueDisabledOnItsOwnSwitch(ctx, "mq-f-"+tag, "mq-g-"+tag, "mq-h-"+tag); err != nil {
		return fmt.Errorf("cases 8 to 12: %w", err)
	}
	return nil
}

// queueLifeCycle is cases 1 to 4: one queue created, changed, staffed and
// deleted through instance 1.
func (d *queuesDriver) queueLifeCycle(ctx context.Context, name string) error {
	// 1: a new queue needs no call.
	queue, err := d.createQueue(ctx, name, 180)
	if err != nil {
		return err
	}
	if _, loaded, err := d.loadedQueue(d.sw2, name); err != nil {
		return err
	} else if loaded {
		return fmt.Errorf("switch 2 had %s loaded before any caller", name)
	}
	caller, err := d.queueCaller(ctx, name, queue.ExtNumber, "")
	if err != nil {
		return err
	}
	d.chk.That(caller["state"] == "Waiting",
		"case 1: without the operation, a call to %s on switch 2 entered %s (member state %q)",
		queue.ExtNumber, name, caller["state"])

	// 2: a change reaches switch 2 only through the operation.
	if err := d.updateQueue(ctx, queue, api.StrategyROUNDROBIN, 240); err != nil {
		return err
	}
	if err := d.wantLoaded("case 2: after the change and before the operation", d.sw2, name, "longest-idle-agent", "180"); err != nil {
		return err
	}
	answer, err := d.reload(ctx)
	if err != nil {
		return err
	}
	d.chk.That(slices.Contains(answer.Reloaded, name), "case 2: the answer reloaded %v, with %s", answer.Reloaded, name)
	if err := d.wantLoaded("case 2: after the operation on instance 2", d.sw2, name, "round-robin", "240"); err != nil {
		return err
	}

	// 3: the operation leaves a waiting caller where they are.
	before, err := d.member(name)
	if err != nil {
		return err
	}
	if _, err := d.reload(ctx); err != nil {
		return err
	}
	after, err := d.member(name)
	if err != nil {
		return err
	}
	d.chk.That(after["state"] == "Waiting" && after["session_uuid"] == before["session_uuid"] &&
		after["joined_epoch"] == before["joined_epoch"],
		"case 3: the caller is still waiting after the operation: state %q, channel %s (was %s), joined %s (was %s)",
		after["state"], after["session_uuid"], before["session_uuid"], after["joined_epoch"], before["joined_epoch"])
	if err := d.answerTheCaller(ctx, "case 3", name); err != nil {
		return err
	}

	// 4: a deleted queue nobody waits in leaves both switches.
	for i, sw := range []*esl.Client{d.sw1, d.sw2} {
		_, loaded, err := d.loadedQueue(sw, name)
		if err != nil {
			return err
		}
		d.chk.That(loaded, "case 4: switch %d has %s loaded before the delete", i+1, name)
	}
	if err := d.deleteQueue(ctx, queue); err != nil {
		return err
	}
	for i, want := range []bool{false, true} {
		sw := []*esl.Client{d.sw1, d.sw2}[i]
		_, loaded, err := d.loadedQueue(sw, name)
		if err != nil {
			return err
		}
		d.chk.That(loaded == want, "case 4: after the delete through instance 1, switch %d lists %s: %t (want %t)",
			i+1, name, loaded, want)
	}
	if answer, err = d.reload(ctx); err != nil {
		return err
	}
	d.chk.That(slices.Contains(answer.Unloaded, name), "case 4: the answer unloaded %v, with %s", answer.Unloaded, name)
	for i, sw := range []*esl.Client{d.sw1, d.sw2} {
		_, loaded, err := d.loadedQueue(sw, name)
		if err != nil {
			return err
		}
		d.chk.That(!loaded, "case 4: switch %d no longer lists %s", i+1, name)
	}
	return nil
}

// answerTheCaller makes an agent available on switch 2 and checks the waiting
// caller is offered to them and bridged. aicc does not know the agent; it and
// the calls are removed afterwards.
func (d *queuesDriver) answerTheCaller(ctx context.Context, label, name string) (err error) {
	defer func() {
		if _, delErr := d.sw2.API("callcenter_config agent del " + queueProbeAgent); delErr != nil && err == nil {
			err = delErr
		}
	}()
	for _, cmd := range []string{
		"callcenter_config agent add " + queueProbeAgent + " callback",
		"callcenter_config agent set contact " + queueProbeAgent + " sofia/gateway/e2e_calleesim/" + queueAgentNumber,
		"callcenter_config tier add " + name + " " + queueProbeAgent + " 1 1",
		"callcenter_config agent set status " + queueProbeAgent + " Available",
	} {
		if err := switchCommand(d.sw2, cmd); err != nil {
			return err
		}
	}
	var member map[string]string
	var bond string
	err = d.poll(ctx, "the caller answered by the agent", time.Minute, func(context.Context) (bool, error) {
		if member, err = d.member(name); err != nil {
			return false, err
		}
		if member["state"] != "Answered" {
			return false, nil
		}
		bond, err = d.sw2.API("uuid_getvar " + member["session_uuid"] + " signal_bond")
		bond = strings.TrimSpace(bond)
		return err == nil && bond != "" && bond != "_undef_" && !strings.HasPrefix(bond, "-ERR"), err
	})
	if err != nil {
		return fmt.Errorf("%w (member %v, signal_bond %q)", err, member, bond)
	}
	d.chk.That(member["serving_agent"] == queueProbeAgent,
		"%s: the caller was offered to %q and bridged to channel %s", label, member["serving_agent"], bond)
	return d.hangUp(ctx, member["session_uuid"])
}

// queueRemovedWhileACallerWaits is cases 5 and 7: a queue the switch can no
// longer load, deleted or disabled through instance 1 under a waiting caller.
func (d *queuesDriver) queueRemovedWhileACallerWaits(ctx context.Context, label, how, name string,
	remove func(context.Context, api.Queue) error) error {
	const maxWaitSec = 45
	queue, err := d.createQueue(ctx, name, maxWaitSec)
	if err != nil {
		return err
	}
	// The deleted queue's caller has a name with a separator in it.
	callerName := ""
	if how == "deleted" {
		callerName = queueCallerName
	}
	caller, err := d.queueCaller(ctx, name, queue.ExtNumber, callerName)
	if err != nil {
		return err
	}
	if callerName != "" {
		d.chk.That(caller["cid_name"] == callerName, "%s: switch 2 lists the caller's name as %q", label, caller["cid_name"])
	}
	if err := remove(ctx, queue); err != nil {
		return err
	}
	answer, err := d.reload(ctx)
	if err != nil {
		return err
	}
	d.chk.That(slices.Equal(answer.Kept, []string{name}) && !slices.Contains(answer.Unloaded, name),
		"%s: %s with a caller waiting, the answer kept %v and unloaded %v", label, how, answer.Kept, answer.Unloaded)
	_, loaded, err := d.loadedQueue(d.sw2, name)
	if err != nil {
		return err
	}
	d.chk.That(loaded, "%s: switch 2 still lists %s", label, name)

	if err := d.callerOverflows(ctx, label, how, name, caller, maxWaitSec); err != nil {
		return err
	}

	if answer, err = d.reload(ctx); err != nil {
		return err
	}
	d.chk.That(slices.Contains(answer.Unloaded, name) && len(answer.Kept) == 0,
		"%s: called again, the answer unloaded %v and kept %v", label, answer.Unloaded, answer.Kept)
	if _, loaded, err = d.loadedQueue(d.sw2, name); err != nil {
		return err
	}
	d.chk.That(!loaded, "%s: switch 2 no longer lists %s", label, name)
	return nil
}

// callerOverflows waits for a queue's one caller to leave it and checks they
// did at the maximum wait.
func (d *queuesDriver) callerOverflows(ctx context.Context, label, how, name string,
	caller map[string]string, maxWaitSec int) error {
	var member map[string]string
	var exists string
	err := d.poll(ctx, "the caller leaving the "+how+" queue", 2*time.Minute, func(context.Context) (bool, error) {
		var err error
		if member, err = d.member(name); err != nil {
			return false, err
		}
		exists, err = d.sw2.API("uuid_exists " + caller["session_uuid"])
		exists = strings.TrimSpace(exists)
		return member["state"] == "Abandoned" && exists == "false", err
	})
	if err != nil {
		return fmt.Errorf("%w (member %v, channel up: %s)", err, member, exists)
	}
	joined, _ := strconv.Atoi(member["joined_epoch"])
	left, _ := strconv.Atoi(member["abandoned_epoch"])
	d.chk.That(left-joined >= maxWaitSec && left-joined <= maxWaitSec+3,
		"%s: the caller left after %d s, the maximum wait being %d s", label, left-joined, maxWaitSec)
	// e2e.sh reads the switch's log for this queue's overflow.
	d.writeFile("overflow-queue-"+how, name)
	return nil
}

// queueDisabledOnItsOwnSwitch is cases 8 to 12 (#1000): queues disabled through
// instance 2, whose own switch holds them. Nothing calls POST /queues/reload
// before case 12.
func (d *queuesDriver) queueDisabledOnItsOwnSwitch(ctx context.Context, overflowed, answered, idle string) error {
	const maxWaitSec = 30

	// 8: the caller stays, and leaves at the maximum wait.
	queue, caller, err := d.disableUnderACaller(ctx, "case 8", overflowed, maxWaitSec)
	if err != nil {
		return err
	}
	// 9: nobody else gets in meanwhile.
	if err := d.newCallRefused(ctx, queue, caller); err != nil {
		return err
	}
	if err := d.callerOverflows(ctx, "case 8", "disabled-here", overflowed, caller, maxWaitSec); err != nil {
		return err
	}

	// 10: the caller is still offered to an agent.
	if _, _, err := d.disableUnderACaller(ctx, "case 10", answered, maxWaitSec); err != nil {
		return err
	}
	if err := d.answerTheCaller(ctx, "case 10", answered); err != nil {
		return err
	}

	// 11: a queue nobody waits in leaves the switch at once.
	if queue, err = d.createQueue(ctx, idle, maxWaitSec); err != nil {
		return err
	}
	if err := switchCommand(d.sw2, "callcenter_config queue load "+idle); err != nil {
		return err
	}
	if err := d.wantLoaded("case 11: before the disable", d.sw2, idle, "longest-idle-agent", strconv.Itoa(maxWaitSec)); err != nil {
		return err
	}
	if err := d.disableQueue(d.c2)(ctx, queue); err != nil {
		return err
	}
	_, loaded, err := d.loadedQueue(d.sw2, idle)
	if err != nil {
		return err
	}
	d.chk.That(!loaded, "case 11: disabled with nobody waiting, switch 2 lists %s: %t (want false)", idle, loaded)

	// 12: the queues kept for their callers go with the operation.
	answer, err := d.reload(ctx)
	if err != nil {
		return err
	}
	for _, name := range []string{overflowed, answered} {
		_, loaded, err := d.loadedQueue(d.sw2, name)
		if err != nil {
			return err
		}
		d.chk.That(slices.Contains(answer.Unloaded, name) && !loaded,
			"case 12: the callers gone, the answer unloaded %v, and switch 2 lists %s: %t (want false)",
			answer.Unloaded, name, loaded)
	}
	return nil
}

// disableUnderACaller puts one caller in a new queue on switch 2, disables the
// queue through instance 2, and checks that neither has moved.
func (d *queuesDriver) disableUnderACaller(ctx context.Context, label, name string,
	maxWaitSec int) (api.Queue, map[string]string, error) {
	queue, err := d.createQueue(ctx, name, maxWaitSec)
	if err != nil {
		return queue, nil, err
	}
	before, err := d.queueCaller(ctx, name, queue.ExtNumber, "")
	if err != nil {
		return queue, nil, err
	}
	if err := d.disableQueue(d.c2)(ctx, queue); err != nil {
		return queue, nil, err
	}
	if err := d.wantStillWaiting(label+": after the disable through instance 2", name, before); err != nil {
		return queue, nil, err
	}
	_, loaded, err := d.loadedQueue(d.sw2, name)
	d.chk.That(loaded, "%s: after the disable, switch 2 lists %s: %t (want true)", label, name, loaded)
	return queue, before, err
}

// newCallRefused is case 9: a disabled queue takes no new caller, and the one
// waiting in it is not disturbed.
func (d *queuesDriver) newCallRefused(ctx context.Context, queue api.Queue, waiting map[string]string) error {
	callID, err := d.callQueue(ctx, queue.ExtNumber, "")
	if err != nil {
		return err
	}
	var detail api.CDRDetail
	err = d.poll(ctx, "the refused call's CDR", 20*time.Second, func(ctx context.Context) (bool, error) {
		err := d.c2.do(ctx, http.MethodGet, "/cdrs/"+callID.String(), nil, &detail, http.StatusOK)
		return err == nil, err
	})
	if err != nil {
		return err
	}
	d.chk.That(deref(detail.CDR.HangupCause) == "UNALLOCATED_NUMBER",
		"case 9: a new call to %s ended with %s", queue.ExtNumber, deref(detail.CDR.HangupCause))
	return d.wantStillWaiting("case 9: after the refused call", queue.Name, waiting)
}

// wantStillWaiting checks a queue's one caller is the one who was there before.
func (d *queuesDriver) wantStillWaiting(when, name string, before map[string]string) error {
	after, err := d.member(name)
	d.chk.That(after["state"] == "Waiting" && after["session_uuid"] == before["session_uuid"] &&
		after["joined_epoch"] == before["joined_epoch"],
		"%s: the caller's state is %q, channel %s (was %s), joined %s (was %s)", when,
		after["state"], after["session_uuid"], before["session_uuid"], after["joined_epoch"], before["joined_epoch"])
	return err
}

// queueChangesMissed is case 6: instance 2 misses a change and a delete, and
// one call once it is back brings its switch in line.
func (d *queuesDriver) queueChangesMissed(ctx context.Context, changed, deleted string) error {
	queues := map[string]api.Queue{}
	for _, name := range []string{changed, deleted} {
		queue, err := d.createQueue(ctx, name, 60)
		if err != nil {
			return err
		}
		queues[name] = queue
		// Stands for a first caller: the switch holds the queue from here on.
		if err := switchCommand(d.sw2, "callcenter_config queue load "+name); err != nil {
			return err
		}
		if err := d.wantLoaded("case 6: before instance 2 stops", d.sw2, name, "longest-idle-agent", "60"); err != nil {
			return err
		}
	}
	if err := d.ask(ctx, "stop-aicc2"); err != nil {
		return err
	}
	if err := d.updateQueue(ctx, queues[changed], api.StrategyRANDOM, 90); err != nil {
		return err
	}
	if err := d.deleteQueue(ctx, queues[deleted]); err != nil {
		return err
	}
	if err := d.ask(ctx, "start-aicc2"); err != nil {
		return err
	}
	// Coming back changes nothing by itself.
	if err := d.wantLoaded("case 6: instance 2 back, before the operation", d.sw2, changed, "longest-idle-agent", "60"); err != nil {
		return err
	}
	_, loaded, err := d.loadedQueue(d.sw2, deleted)
	if err != nil {
		return err
	}
	d.chk.That(loaded, "case 6: instance 2 back, before the operation: switch 2 still lists the deleted %s", deleted)

	answer, err := d.reload(ctx)
	if err != nil {
		return err
	}
	d.chk.That(slices.Contains(answer.Reloaded, changed) && slices.Contains(answer.Unloaded, deleted),
		"case 6: one call reloaded %v and unloaded %v", answer.Reloaded, answer.Unloaded)

	var stored api.QueueList
	if err := d.c1.do(ctx, http.MethodGet, "/queues", nil, &stored, http.StatusOK); err != nil {
		return err
	}
	listing, err := loadedQueues(d.sw2)
	if err != nil {
		return err
	}
	for name, row := range listing {
		i := slices.IndexFunc(stored.Items, func(q api.Queue) bool { return q.Name == name })
		if i < 0 {
			d.chk.That(false, "case 6: switch 2 lists %s, which the database does not have", name)
			continue
		}
		want := switchStrategy(stored.Items[i].Strategy)
		d.chk.That(row["strategy"] == want && row["max_wait_time"] == strconv.Itoa(stored.Items[i].MaxWaitSec),
			"case 6: switch 2's %s is %s/%s s, the database's %s/%d s",
			name, row["strategy"], row["max_wait_time"], want, stored.Items[i].MaxWaitSec)
	}
	_, hasChanged := listing[changed]
	_, hasDeleted := listing[deleted]
	d.chk.That(hasChanged && !hasDeleted, "case 6: switch 2 lists %s: %t, %s: %t", changed, hasChanged, deleted, hasDeleted)
	return nil
}

// switchStrategy is mod_callcenter's spelling of a strategy.
func switchStrategy(s api.Strategy) string {
	return strings.ToLower(strings.ReplaceAll(string(s), "_", "-"))
}

func (d *queuesDriver) createQueue(ctx context.Context, name string, maxWaitSec int) (api.Queue, error) {
	strategy, noAgent, isRecordingEnabled := api.StrategyLONGESTIDLEAGENT, 0, false
	var queue api.Queue
	err := d.c1.do(ctx, http.MethodPost, "/queues", api.QueueWrite{
		Name: name, Strategy: &strategy, MaxWaitSec: &maxWaitSec, MaxWaitNoAgentSec: &noAgent,
		IsRecordingEnabled: &isRecordingEnabled,
	}, &queue, http.StatusCreated)
	return queue, err
}

func (d *queuesDriver) updateQueue(ctx context.Context, q api.Queue, strategy api.Strategy, maxWaitSec int) error {
	noAgent, isRecordingEnabled := 0, false
	return d.c1.do(ctx, http.MethodPut, "/queues/"+q.ID.String(), api.QueueWrite{
		Name: q.Name, ExtNumber: &q.ExtNumber, Strategy: &strategy, MaxWaitSec: &maxWaitSec,
		MaxWaitNoAgentSec: &noAgent, IsRecordingEnabled: &isRecordingEnabled,
	}, nil, http.StatusOK)
}

// disableQueue turns a queue off through one instance, keeping everything else
// about it.
func (d *queuesDriver) disableQueue(c *httpc) func(context.Context, api.Queue) error {
	return func(ctx context.Context, q api.Queue) error {
		isEnabled := false
		return c.do(ctx, http.MethodPut, "/queues/"+q.ID.String(), api.QueueWrite{
			Name: q.Name, ExtNumber: &q.ExtNumber, Strategy: &q.Strategy, MaxWaitSec: &q.MaxWaitSec,
			MaxWaitNoAgentSec: &q.MaxWaitNoAgentSec, IsRecordingEnabled: &q.IsRecordingEnabled,
			IsEnabled: &isEnabled,
		}, nil, http.StatusOK)
	}
}

func (d *queuesDriver) deleteQueue(ctx context.Context, q api.Queue) error {
	return d.c1.do(ctx, http.MethodDelete, "/queues/"+q.ID.String(), nil, nil, http.StatusNoContent)
}

// reload calls the operation on instance 2 with the key that holds only its
// scope.
func (d *queuesDriver) reload(ctx context.Context) (api.QueueReloadResult, error) {
	var out api.QueueReloadResult
	err := d.reloader.do(ctx, http.MethodPost, "/queues/reload", nil, &out, http.StatusOK)
	d.logf("POST /queues/reload on instance 2: %+v (%v)", out, err)
	return out, err
}

// queueCaller has e2e.sh put a caller into a queue on switch 2 and waits until
// the switch lists them as waiting.
func (d *queuesDriver) queueCaller(ctx context.Context, name, extension, callerName string) (map[string]string, error) {
	if _, err := d.callQueue(ctx, extension, callerName); err != nil {
		return nil, err
	}
	var member map[string]string
	err := d.poll(ctx, "a caller waiting in "+name, time.Minute, func(context.Context) (bool, error) {
		var err error
		member, err = d.member(name)
		return member["state"] == "Waiting", err
	})
	return member, err
}

// callQueue has e2e.sh send a caller to a queue's number on switch 2.
func (d *queuesDriver) callQueue(ctx context.Context, extension, callerName string) (uuid.UUID, error) {
	callID := uuid.Must(uuid.NewV7())
	return callID, d.ask(ctx, strings.TrimSpace(fmt.Sprintf("queue-caller freeswitch2 %s %s %s %s",
		queueCallerNumber, extension, callID, callerName)))
}

// member is the queue's one member on switch 2; an empty map when it has none.
func (d *queuesDriver) member(queue string) (map[string]string, error) {
	rows, err := switchRows(d.sw2, "callcenter_config queue list members "+queue)
	if err != nil || len(rows) == 0 {
		return map[string]string{}, err
	}
	return rows[len(rows)-1], nil
}

func (d *queuesDriver) hangUp(ctx context.Context, channel string) error {
	if err := switchCommand(d.sw2, "uuid_kill "+channel); err != nil {
		return err
	}
	return d.poll(ctx, "switch 2 without a channel", time.Minute, func(context.Context) (bool, error) {
		out, err := d.sw2.API("show channels count")
		return strings.HasPrefix(strings.TrimSpace(out), "0 total"), err
	})
}

func (d *queuesDriver) loadedQueue(sw *esl.Client, name string) (map[string]string, bool, error) {
	listing, err := loadedQueues(sw)
	row, ok := listing[name]
	return row, ok, err
}

func (d *queuesDriver) wantLoaded(when string, sw *esl.Client, name, strategy, maxWait string) error {
	row, ok, err := d.loadedQueue(sw, name)
	if err != nil {
		return err
	}
	d.chk.That(ok && row["strategy"] == strategy && row["max_wait_time"] == maxWait,
		"%s: switch 2 lists %s as %s/%s s (want %s/%s s)", when, name, row["strategy"], row["max_wait_time"], strategy, maxWait)
	return nil
}

// loadedQueues is a switch's queue listing by name, each row by column.
func loadedQueues(sw *esl.Client) (map[string]map[string]string, error) {
	rows, err := switchRows(sw, "callcenter_config queue list")
	out := map[string]map[string]string{}
	for _, row := range rows {
		out[row["name"]] = row
	}
	return out, err
}

// switchRows reads one of mod_callcenter's pipe-separated listings.
func switchRows(sw *esl.Client, command string) ([]map[string]string, error) {
	out, err := sw.API(command)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", command, err)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if strings.HasPrefix(lines[0], "-ERR") {
		return nil, fmt.Errorf("%s: %s", command, lines[0])
	}
	header := strings.Split(lines[0], "|")
	var rows []map[string]string
	for _, line := range lines[1:] {
		fields := strings.Split(line, "|")
		// A caller's name is printed unescaped: what is over belongs to it.
		if i, extra := slices.Index(header, "cid_name"), len(fields)-len(header); i >= 0 && extra > 0 {
			fields = slices.Concat(fields[:i], []string{strings.Join(fields[i:i+extra+1], "|")}, fields[i+extra+1:])
		}
		if len(fields) != len(header) {
			continue
		}
		row := map[string]string{}
		for i, column := range header {
			row[column] = fields[i]
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// switchCommand runs a command the switch must accept.
func switchCommand(sw *esl.Client, command string) error {
	out, err := sw.API(command)
	if err != nil {
		return fmt.Errorf("%s: %w", command, err)
	}
	if !strings.HasPrefix(strings.TrimSpace(out), "+OK") {
		return fmt.Errorf("%s: %s", command, strings.TrimSpace(out))
	}
	return nil
}
