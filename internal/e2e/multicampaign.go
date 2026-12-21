// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/calleesim"
	"github.com/rasonyang/ai-native-callcenter/internal/mockprovider"
	"github.com/rasonyang/ai-native-callcenter/internal/phonenum"
)

// MultiCampaignConfig is everything the two-instance campaign driver needs.
type MultiCampaignConfig struct {
	Case string
	// API and API2 are the two application REST bases; ReadyURL/ReadyURL2
	// their ops listeners.
	API, API2               string
	ReadyURL, ReadyURL2     string
	MetricsURL, MetricsURL2 string
	// CalleeSim is the simulator's report base; MockProvider the mock
	// provider's HTTP base.
	CalleeSim, MockProvider string
	// ComposeConfig is the resolved compose configuration (JSON).
	ComposeConfig string
	// ScenarioFile is the generated merged scenario; FlowFile the flow spec.
	ScenarioFile, FlowFile string
	Username, Password     string
	// Switch1IP, Switch2IP are the two switches' addresses: the simulator
	// records each INVITE's source in remoteAddr.
	Switch1IP, Switch2IP string
	OutDir               string
	Wait                 time.Duration
	// SafetyScan is the dialer's AICC SafetyScan default: the sweep period
	// the breaker and turning-ids cases wait out.
	SafetyScan time.Duration
	// SinceUnix is read before the simulator was restarted for this case; the
	// driver waits for a report whose StartedAt is at or after it and empty.
	SinceUnix int64
}

// MultiReport is what a multi-campaign case writes to report.json.
type MultiReport struct {
	Case        string         `json:"case"`
	Passed      bool           `json:"passed"`
	StartedAt   time.Time      `json:"startedAt"`
	FinishedAt  time.Time      `json:"finishedAt"`
	DurationSec float64        `json:"durationSec"`
	Checks      []string       `json:"checks"`
	Failures    []string       `json:"failures"`
	Data        map[string]any `json:"data,omitempty"`
}

// MultiCampaignCases are the cases of #982, in the order the issue's checks
// list them.
var MultiCampaignCases = []string{
	"two-campaigns", "move", "crash-restarted", "crash-not-restarted", "breaker", "turning-ids-on",
}

type multiDriver struct {
	cfg      MultiCampaignConfig
	c1, c2   *httpc
	chk      Checks
	rep      *MultiReport
	scenario *calleesim.Scenario
	runErr   error
}

func (d *multiDriver) logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "[multi %s %s] %s\n", d.cfg.Case, time.Now().UTC().Format("15:04:05"), fmt.Sprintf(format, args...))
}

// RunMultiCampaign runs one case (or all cases when cfg.Case is "" or "all")
// and writes each case's report under OutDir. It refuses before sending
// anything when the configuration is not the isolated environment.
func RunMultiCampaign(ctx context.Context, cfg MultiCampaignConfig) error {
	if cfg.Wait <= 0 {
		cfg.Wait = 5 * time.Minute
	}
	if cfg.SafetyScan <= 0 {
		cfg.SafetyScan = 60 * time.Second
	}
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
	scenario, err := calleesim.LoadScenario(cfg.ScenarioFile)
	if err != nil {
		return fmt.Errorf("load generated scenario: %w", err)
	}
	var cases []string
	if cfg.Case == "" || cfg.Case == "all" {
		cases = MultiCampaignCases
	} else {
		ok := false
		for _, c := range MultiCampaignCases {
			if c == cfg.Case {
				ok = true
				break
			}
		}
		if !ok {
			return fmt.Errorf("unknown multi-campaign case %q (want one of %s)", cfg.Case, strings.Join(MultiCampaignCases, ", "))
		}
		cases = []string{cfg.Case}
	}
	for _, name := range cases {
		one := cfg
		if cfg.Case == "" || cfg.Case == "all" {
			one.OutDir = filepath.Join(cfg.OutDir, name)
			if err := os.MkdirAll(one.OutDir, 0o755); err != nil {
				return err
			}
		}
		one.Case = name
		started := time.Now()
		rep := &MultiReport{Case: name, StartedAt: started.UTC(), Data: map[string]any{}}
		d := &multiDriver{cfg: one, rep: rep, scenario: scenario}
		err := d.run(ctx)
		if err != nil {
			d.runErr = err
		}
		rep.FinishedAt = time.Now().UTC()
		rep.DurationSec = rep.FinishedAt.Sub(rep.StartedAt).Seconds()
		rep.Checks = nonNil(d.chk.checks)
		failures := append([]string{}, d.chk.failures...)
		if d.runErr != nil {
			failures = append(failures, "run error: "+d.runErr.Error())
		}
		rep.Failures = nonNil(failures)
		rep.Passed = len(rep.Failures) == 0
		if werr := writeJSON(filepath.Join(one.OutDir, "report.json"), rep); werr != nil && err == nil {
			err = werr
		}
		if rep.Passed {
			fmt.Fprintf(os.Stderr, "[multi %s] PASSED in %.1f s (%d checks)\n", name, rep.DurationSec, len(rep.Checks))
		} else {
			fmt.Fprintf(os.Stderr, "[multi %s] FAILED in %.1f s:\n  %s\n", name, rep.DurationSec, strings.Join(rep.Failures, "\n  "))
		}
		if err == nil && !rep.Passed {
			err = fmt.Errorf("%s: %d assertion(s) failed: %s", name, len(rep.Failures), strings.Join(rep.Failures, "; "))
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (d *multiDriver) run(ctx context.Context) error {
	if err := d.waitSimulatorFresh(ctx); err != nil {
		return err
	}
	needsBoth := d.cfg.Case != "turning-ids-on"
	if err := d.login(ctx, 1); err != nil {
		return err
	}
	if needsBoth {
		if err := d.login(ctx, 2); err != nil {
			return err
		}
	}
	switch d.cfg.Case {
	case "two-campaigns":
		return d.caseTwoCampaigns(ctx)
	case "move":
		return d.caseMove(ctx)
	case "crash-restarted":
		return d.caseCrashRestarted(ctx)
	case "crash-not-restarted":
		return d.caseCrashNotRestarted(ctx)
	case "breaker":
		return d.caseBreaker(ctx)
	case "turning-ids-on":
		return d.caseTurningIDsOn(ctx)
	default:
		return fmt.Errorf("unknown case %q", d.cfg.Case)
	}
}

func (d *multiDriver) waitSimulatorFresh(ctx context.Context) error {
	deadline := time.Now().Add(d.cfg.Wait)
	for {
		var r calleesim.Report
		if err := d.getJSON(ctx, d.cfg.CalleeSim+"/report", &r); err == nil {
			sinceOK := d.cfg.SinceUnix <= 0 || r.StartedAt.Unix() >= d.cfg.SinceUnix
			if sinceOK && len(r.Dialogs) == 0 && !r.Failed {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the simulator did not restart fresh within %s", d.cfg.Wait)
		}
		if err := sleep(ctx, 250*time.Millisecond); err != nil {
			return err
		}
	}
}

func (d *multiDriver) login(ctx context.Context, instance int) error {
	if instance == 1 && d.c1 != nil {
		return nil
	}
	if instance == 2 && d.c2 != nil {
		return nil
	}
	base, ready, key := d.cfg.API, d.cfg.ReadyURL, "e2e-multi-sw1"
	if instance == 2 {
		base, ready, key = d.cfg.API2, d.cfg.ReadyURL2, "e2e-multi-sw2"
	}
	key = fmt.Sprintf("%s-%s", key, d.cfg.Case)
	c := &httpc{base: base, client: newClient()}
	if err := waitReady(ctx, c.client, ready, d.cfg.Wait); err != nil {
		return err
	}
	if err := c.signInWithKey(ctx, d.cfg.Username, d.cfg.Password, key, campaignScopes); err != nil {
		return err
	}
	if instance == 1 {
		d.c1 = c
	} else {
		d.c2 = c
	}
	return nil
}

func (d *multiDriver) getJSON(ctx context.Context, url string, out any) error {
	return httpGetJSON(ctx, url, out)
}

func httpGetJSON(ctx context.Context, url string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := newClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New(resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (d *multiDriver) simulator(ctx context.Context) (calleesim.Report, error) {
	var r calleesim.Report
	if err := d.getJSON(ctx, d.cfg.CalleeSim+"/report", &r); err != nil {
		return r, fmt.Errorf("simulator report: %w", err)
	}
	return r, nil
}

func (d *multiDriver) providerStats(ctx context.Context) (mockprovider.Stats, error) {
	var s mockprovider.Stats
	if err := d.getJSON(ctx, d.cfg.MockProvider+mockprovider.StatsPath, &s); err != nil {
		return s, fmt.Errorf("mock provider stats: %w", err)
	}
	return s, nil
}

func (d *multiDriver) poll(ctx context.Context, what string, timeout time.Duration, fn func(context.Context) (bool, error)) error {
	deadline := time.Now().Add(timeout)
	var last error
	for {
		ok, err := fn(ctx)
		if err == nil && ok {
			return nil
		}
		if err != nil {
			last = err
			if ctx.Err() != nil {
				return ctx.Err()
			}
		}
		if time.Now().After(deadline) {
			if last != nil {
				return fmt.Errorf("timed out waiting for %s: %w", what, last)
			}
			return fmt.Errorf("timed out waiting for %s", what)
		}
		if err := sleep(ctx, time.Second); err != nil {
			return err
		}
	}
}

func (d *multiDriver) must(ctx context.Context, c *httpc, method, path string, in, out any, ok ...int) error {
	return c.do(ctx, method, path, in, out, ok...)
}

func (d *multiDriver) createFlowAndDID(ctx context.Context, c *httpc, label string) (api.DID, error) {
	seq := multiDIDSeq.Add(1)
	slug := fmt.Sprintf("e2e-multi-%s-%d", label, time.Now().UnixNano())
	var lastErr error
	for try := 0; try < 3; try++ {
		number := fmt.Sprintf("95%06d", (time.Now().UnixNano()/1000+seq+int64(try))%1_000_000)
		did, err := c.publishFlowAndDIDWith(ctx, d.cfg.FlowFile, slug+"-"+fmt.Sprint(try),
			"e2e multi "+label+" "+number, api.DIDWrite{Number: number})
		if err == nil {
			return did, nil
		}
		lastErr = err
	}
	return api.DID{}, lastErr
}

var multiDIDSeq atomic.Int64

func (d *multiDriver) createCampaign(ctx context.Context, c *httpc, didID uuid.UUID, name, tz, cc string,
	maxConcurrent, ring int, policy *api.CampaignRetryPolicyWrite) (api.Campaign, error) {
	var cam api.Campaign
	if err := c.do(ctx, http.MethodPost, "/campaigns", api.CampaignWrite{
		Name: name, DIDID: didID, TimeZone: tz,
		CallingWindow:      api.CampaignCallingWindow{Days: allDays, Ranges: []api.CampaignTimeRange{{Start: "00:00", End: "24:00"}}},
		MaxConcurrent:      &maxConcurrent,
		RingTimeoutSec:     &ring,
		DefaultCountryCode: &cc,
		RetryPolicy:        policy,
	}, &cam, http.StatusCreated); err != nil {
		return api.Campaign{}, err
	}
	return cam, nil
}

func multiRetryPolicy() *api.CampaignRetryPolicyWrite {
	maxAttempts, maxSystemRetries := 2, 2
	intervals := api.CampaignIntervalSec{
		"NO_ANSWER": 60, "BUSY": 60, "REJECTED": 60, "UNKNOWN": 60, "MACHINE_ANSWERED": 60,
	}
	outcomes := []api.CampaignRetryOutcome{
		api.CampaignRetryOutcomeNOANSWER, api.CampaignRetryOutcomeBUSY, api.CampaignRetryOutcomeUNKNOWN,
	}
	base, factor, capSec := 60, 1, 60
	return &api.CampaignRetryPolicyWrite{
		MaxAttempts: &maxAttempts, MaxSystemRetries: &maxSystemRetries,
		RetryOutcomes: &outcomes, IntervalSec: &intervals,
		TransientBackoff: &api.CampaignBackoffWrite{BaseSec: &base, Factor: &factor, CapSec: &capSec},
	}
}

func (d *multiDriver) importRows(ctx context.Context, c *httpc, campaignID string, rows []api.CampaignContactRow) (api.CampaignImportResult, error) {
	var imp api.CampaignImportResult
	if err := c.do(ctx, http.MethodPost, "/campaigns/"+campaignID+"/contacts",
		api.CampaignContactsImport{Contacts: rows}, &imp, http.StatusOK); err != nil {
		return imp, err
	}
	return imp, nil
}

func (d *multiDriver) moveCampaign(ctx context.Context, c *httpc, campaignID, action string) (api.Campaign, error) {
	var cam api.Campaign
	if err := c.do(ctx, http.MethodPost, "/campaigns/"+campaignID+"/"+action, nil, &cam, http.StatusOK); err != nil {
		return api.Campaign{}, err
	}
	return cam, nil
}

func (d *multiDriver) getCampaign(ctx context.Context, c *httpc, id string) (api.Campaign, error) {
	var cam api.Campaign
	if err := c.do(ctx, http.MethodGet, "/campaigns/"+id, nil, &cam, http.StatusOK); err != nil {
		return api.Campaign{}, err
	}
	return cam, nil
}

func (d *multiDriver) allContacts(ctx context.Context, c *httpc, id string) ([]api.CampaignContact, error) {
	var all []api.CampaignContact
	for offset := 0; ; {
		var page api.CampaignContactList
		if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/campaigns/%s/contacts?limit=200&offset=%d", id, offset), nil, &page, http.StatusOK); err != nil {
			return nil, err
		}
		all = append(all, page.Items...)
		if len(page.Items) == 0 || len(all) >= page.Total {
			return all, nil
		}
		offset += len(page.Items)
	}
}

func (d *multiDriver) allAttempts(ctx context.Context, c *httpc, id string) ([]api.CampaignAttempt, error) {
	var all []api.CampaignAttempt
	for offset := 0; ; {
		var page api.CampaignAttemptList
		if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/campaigns/%s/attempts?limit=200&offset=%d", id, offset), nil, &page, http.StatusOK); err != nil {
			return nil, err
		}
		all = append(all, page.Items...)
		if len(page.Items) == 0 || len(all) >= page.Total {
			return all, nil
		}
		offset += len(page.Items)
	}
}

func (d *multiDriver) allCDRs(ctx context.Context, c *httpc, campaignID string) ([]api.CDR, error) {
	var all []api.CDR
	for offset := 0; ; {
		var page api.CDRList
		path := fmt.Sprintf("/cdrs?limit=200&offset=%d&campaignId=%s", offset, campaignID)
		if err := c.do(ctx, http.MethodGet, path, nil, &page, http.StatusOK); err != nil {
			return nil, err
		}
		all = append(all, page.Items...)
		if len(page.Items) == 0 || len(all) >= page.Total {
			return all, nil
		}
		offset += len(page.Items)
	}
}

func (d *multiDriver) waitCampaign(ctx context.Context, c *httpc, id string, timeout time.Duration, done func(api.Campaign) bool) (api.Campaign, error) {
	var out api.Campaign
	err := d.poll(ctx, "campaign "+id, timeout, func(ctx context.Context) (bool, error) {
		cam, err := d.getCampaign(ctx, c, id)
		if err != nil {
			return false, err
		}
		out = cam
		return done(cam), nil
	})
	return out, err
}

func (d *multiDriver) writeOwners(owners [][2]string) {
	var b strings.Builder
	for _, o := range owners {
		// e2e.sh checks these against owner_instance_id with psql.
		fmt.Fprintf(&b, "%s %s\n", o[0], o[1])
	}
	_ = os.WriteFile(filepath.Join(d.cfg.OutDir, "owners.txt"), []byte(b.String()), 0o644)
}

func (d *multiDriver) writeFile(name, value string) {
	_ = os.WriteFile(filepath.Join(d.cfg.OutDir, name), []byte(value), 0o644)
}

func (d *multiDriver) ask(ctx context.Context, action string) error {
	req := filepath.Join(d.cfg.OutDir, "request")
	ack := filepath.Join(d.cfg.OutDir, "ack")
	_ = os.Remove(ack)
	if err := os.WriteFile(req, []byte(action), 0o644); err != nil {
		return err
	}
	d.logf("asking e2e.sh to %s", action)
	deadline := time.Now().Add(20 * time.Minute)
	for {
		if b, err := os.ReadFile(ack); err == nil && strings.TrimSpace(string(b)) == action {
			_ = os.Remove(req)
			_ = os.Remove(ack)
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("e2e.sh did not acknowledge %q", action)
		}
		if err := sleep(ctx, 200*time.Millisecond); err != nil {
			return err
		}
	}
}

func dialogRemoteHost(d calleesim.DialogRecord) string {
	host, _, err := net.SplitHostPort(d.RemoteAddr)
	if err == nil {
		return host
	}
	return d.RemoteAddr
}

func sortDialogs(list []calleesim.DialogRecord) {
	sort.SliceStable(list, func(i, j int) bool { return list[i].InviteAfterStartMs < list[j].InviteAfterStartMs })
}

func sortAttempts(list []api.CampaignAttempt) {
	sort.SliceStable(list, func(i, j int) bool { return list[i].StartedAt.Before(list[j].StartedAt) })
}

func describeErrors(failures []string) string {
	if len(failures) == 0 {
		return "none"
	}
	return strings.Join(failures, "; ")
}

// CanonicalContactNumber is the canonical E.164 number an imported raw row
// names with the campaign's country code, for the driver's checks.
func CanonicalContactNumber(raw, countryCode string) string {
	n, err := phonenum.Canonical(raw, countryCode)
	if err != nil {
		return ""
	}
	return n
}
