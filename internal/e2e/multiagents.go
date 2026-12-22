// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/esl"
)

// MultiAgentsConfig is what the agent cases of #983 need.
type MultiAgentsConfig struct {
	API, API2           string
	ReadyURL, ReadyURL2 string
	// ESL, ESL2 are the two switches' event sockets.
	ESL, ESL2, ESLPassword string
	ComposeConfig          string
	Username, Password     string
	OutDir                 string
	Wait                   time.Duration
}

// agentInstance is one application, with the administrator and the agent
// signed in to it.
type agentInstance struct {
	name         string
	admin, agent *httpc
	switchC      *esl.Client
}

// agentAnswer is what an instance says about the agent.
type agentAnswer struct {
	State     api.AgentState `json:"state"`
	Reason    string         `json:"reason"`
	Extension string         `json:"extension"`
	EnteredAt time.Time      `json:"enteredAt"`
}

type agentsDriver struct {
	*multiDriver
	username string
	// switchName is what the call-centre database knows the agent by.
	switchName string
	ins        []*agentInstance
}

// RunMultiAgents runs the cases of #983 on the two-instance overlay: an agent
// signed in, changed and signed out through either instance reads the same on
// both. No phone registers, so READY is asked for once to see it refused.
// e2e.sh restarts instance 1's application when asked.
func RunMultiAgents(ctx context.Context, cfg MultiAgentsConfig) error {
	composeJSON, err := os.ReadFile(cfg.ComposeConfig)
	if err != nil {
		return fmt.Errorf("read compose config: %w", err)
	}
	if err := CheckComposeConfig(composeJSON); err != nil {
		return err
	}
	started := time.Now()
	rep := &MultiReport{Case: "agents", StartedAt: started.UTC(), Data: map[string]any{}}
	d := &agentsDriver{
		multiDriver: &multiDriver{rep: rep, cfg: MultiCampaignConfig{Case: "agents", OutDir: cfg.OutDir, Wait: cfg.Wait}},
		username:    fmt.Sprintf("e2e-agent-%d", started.Unix()),
	}
	runErr := d.agentCases(ctx, cfg)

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
	if !rep.Passed {
		return fmt.Errorf("%d failure(s): %s", len(rep.Failures), strings.Join(rep.Failures, "; "))
	}
	return nil
}

func (d *agentsDriver) agentCases(ctx context.Context, cfg MultiAgentsConfig) error {
	// The account is synthetic and lives as long as the environment.
	password := "e2e-" + d.username
	for i, side := range []struct{ api, ready, esl string }{
		{cfg.API, cfg.ReadyURL, cfg.ESL}, {cfg.API2, cfg.ReadyURL2, cfg.ESL2},
	} {
		in := &agentInstance{
			name:  fmt.Sprintf("instance %d", i+1),
			admin: &httpc{base: side.api, client: newClient()},
			agent: &httpc{base: side.api, client: newClient()},
		}
		if err := waitReady(ctx, in.admin.client, side.ready, cfg.Wait); err != nil {
			return err
		}
		if err := in.admin.do(ctx, http.MethodPost, "/auth/login",
			api.LoginRequest{Username: cfg.Username, Password: cfg.Password}, nil, http.StatusOK); err != nil {
			return err
		}
		if i == 0 {
			if err := in.admin.do(ctx, http.MethodPost, "/users",
				api.UserCreate{Username: d.username, Password: password, Role: api.RoleAGENT}, nil, http.StatusCreated); err != nil {
				return err
			}
		}
		if err := in.agent.do(ctx, http.MethodPost, "/auth/login",
			api.LoginRequest{Username: d.username, Password: password}, nil, http.StatusOK); err != nil {
			return err
		}
		switchC, err := esl.Dial(ctx, side.esl, cfg.ESLPassword)
		if err != nil {
			return fmt.Errorf("event socket of %s: %w", in.name, err)
		}
		defer switchC.Close()
		in.switchC = switchC
		d.ins = append(d.ins, in)
	}
	one, two := d.ins[0], d.ins[1]
	change := func(in *agentInstance, path string, body any, ok int) error {
		return in.agent.do(ctx, http.MethodPost, path, body, nil, ok)
	}

	if err := change(one, "/agent/login", nil, http.StatusOK); err != nil {
		return err
	}
	if err := d.same(ctx, "case 1: signed in through instance 1", api.AgentStateNOTREADY, "LOGIN"); err != nil {
		return err
	}

	lunch := api.NotReadyReasonLUNCH
	if err := change(two, "/agent/not-ready", api.AgentNotReadyRequest{Reason: &lunch}, http.StatusOK); err != nil {
		return err
	}
	if err := d.same(ctx, "case 2: changed through instance 2", api.AgentStateNOTREADY, "LUNCH"); err != nil {
		return err
	}
	// No phone is registered here: both instances refuse READY for it.
	for _, in := range d.ins {
		if err := change(in, "/agent/ready", nil, http.StatusConflict); err != nil {
			return err
		}
		d.chk.That(true, "case 2: %s refused READY without a registered phone (409)", in.name)
	}
	if err := d.same(ctx, "case 2: after the refused READY", api.AgentStateNOTREADY, "LUNCH"); err != nil {
		return err
	}

	// What the sign-out has to change.
	if err := d.onSwitches(ctx, "case 2", func(status string) bool { return status == "On Break" }); err != nil {
		return err
	}
	if err := change(two, "/agent/logout", nil, http.StatusOK); err != nil {
		return err
	}
	if err := d.same(ctx, "case 3: signed out through instance 2", api.AgentStateLOGGEDOUT, ""); err != nil {
		return err
	}
	if err := d.onSwitches(ctx, "case 3", func(status string) bool { return status == "Logged Out" || status == "" }); err != nil {
		return err
	}

	if err := change(two, "/agent/login", nil, http.StatusOK); err != nil {
		return err
	}
	before, err := d.presence(ctx, two)
	if err != nil {
		return err
	}
	if err := d.ask(ctx, "restart-aicc"); err != nil {
		return err
	}
	if err := d.same(ctx, "case 4: signed in through instance 2, instance 1 restarted", api.AgentStateNOTREADY, "LOGIN"); err != nil {
		return err
	}
	if err := d.onSwitches(ctx, "case 4", func(status string) bool { return status == "On Break" }); err != nil {
		return err
	}
	after, err := d.presence(ctx, one)
	if err != nil {
		return err
	}
	d.chk.That(after.EnteredAt.Equal(before.EnteredAt),
		"case 4: the sign-in is the one from before the restart (entered at %s, was %s)", after.EnteredAt, before.EnteredAt)
	return change(one, "/agent/logout", nil, http.StatusOK)
}

// same checks that the agent's own presence and their roster row, on both
// instances, are one answer: the state and reason wanted, one extension and
// one entry time.
func (d *agentsDriver) same(ctx context.Context, when string, state api.AgentState, reason string) error {
	var first, firstRow agentAnswer
	for i, in := range d.ins {
		p, err := d.presence(ctx, in)
		if err != nil {
			return err
		}
		row, err := d.rosterRow(ctx, in)
		if err != nil {
			return err
		}
		if i == 0 {
			first, firstRow = p, row
			d.rep.Data[when] = p
		}
		d.chk.That(p.State == state && p.Reason == reason && p.Extension != "" &&
			p.Extension == first.Extension && p.EnteredAt.Equal(first.EnteredAt),
			"%s: %s's GET /agent/presence is %s(%s) at %s since %s", when, in.name, p.State, p.Reason, p.Extension, p.EnteredAt)
		// A signed-out agent's presence still names their phone; the row's
		// extension is the one signed in at. The presence gives the entry time
		// in whole seconds.
		wantRowExtension := first.Extension
		if state == api.AgentStateLOGGEDOUT {
			wantRowExtension = ""
		}
		d.chk.That(row.State == state && row.Reason == reason && row.Extension == wantRowExtension &&
			row.EnteredAt.Equal(firstRow.EnteredAt) && row.EnteredAt.Truncate(time.Second).Equal(first.EnteredAt),
			"%s: %s's GET /agents row is %s(%s) at %q since %s", when, in.name, row.State, row.Reason, row.Extension, row.EnteredAt)
	}
	return nil
}

// onSwitches waits for the call-centre database, read through each switch, to
// hold a status wanted for the agent; "" is an agent it does not hold.
func (d *agentsDriver) onSwitches(ctx context.Context, when string, isWanted func(status string) bool) error {
	for _, in := range d.ins {
		var status string
		if err := d.poll(ctx, "the agent's status on the switch of "+in.name, 15*time.Second, func(context.Context) (bool, error) {
			rows, err := switchRows(in.switchC, "callcenter_config agent list")
			status = ""
			for _, row := range rows {
				if row["name"] == d.switchName {
					status = row["status"]
				}
			}
			return err == nil && isWanted(status), err
		}); err != nil {
			return fmt.Errorf("%s: %w (status %q)", when, err, status)
		}
		d.chk.That(true, "%s: the call-centre database read through the switch of %s has the agent as %q", when, in.name, status)
	}
	return nil
}

func (d *agentsDriver) presence(ctx context.Context, in *agentInstance) (agentAnswer, error) {
	var p api.Presence
	if err := in.agent.do(ctx, http.MethodGet, "/agent/presence", nil, &p, http.StatusOK); err != nil {
		return agentAnswer{}, fmt.Errorf("%s: %w", in.name, err)
	}
	out := agentAnswer{State: p.State, EnteredAt: p.EnteredAt}
	if p.Reason != nil {
		out.Reason = string(*p.Reason)
	}
	if p.ExtensionNumber != nil {
		out.Extension = *p.ExtensionNumber
	}
	return out, nil
}

func (d *agentsDriver) rosterRow(ctx context.Context, in *agentInstance) (agentAnswer, error) {
	var list api.RosterList
	if err := in.admin.do(ctx, http.MethodGet, "/agents", nil, &list, http.StatusOK); err != nil {
		return agentAnswer{}, fmt.Errorf("%s: %w", in.name, err)
	}
	for _, row := range list.Items {
		if row.Username != d.username {
			continue
		}
		d.switchName = row.CallcenterName
		out := agentAnswer{State: row.State, EnteredAt: row.EnteredAt}
		if row.Reason != nil {
			out.Reason = string(*row.Reason)
		}
		if row.ExtensionNumber != nil {
			out.Extension = *row.ExtensionNumber
		}
		return out, nil
	}
	return agentAnswer{}, fmt.Errorf("%s: GET /agents has no row for %s", in.name, d.username)
}
