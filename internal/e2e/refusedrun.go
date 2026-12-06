// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/calleesim"
)

// The carrier-refusal breaker case of issue #804, as data. One campaign of ten
// contacts and a callee that answers the first dials with a 404 (no Reason
// header, which the switch reports as UNALLOCATED_NUMBER), as a carrier does
// for every call that goes out in the wrong form. With the breaker at 3 the
// campaign pauses as CARRIER_REFUSED_NUMBERS after three refusals, the three
// contacts are ACTIVE again and the other seven were never dialled. The
// "carrier is fixed" half is each refused number's second behaviour: the
// simulator answers a number's n-th INVITE with its n-th behaviour, so the
// redial of a refused contact is answered, and a contact never dialled has
// only the answering behaviour. The campaign dials one call at a time, in the
// order of the import, so the three refused are the first three contacts.
// A resume then dials the three again and finishes the list.
//
// The case needs the application started with the breaker at 3 (e2e.sh
// refusedrun does that; the environment's default is the application's own,
// 20). The numbers are synthetic, +86 139 0000 0020 to 0029 (the range the tests use for fictional numbers).

// RefusedRunScenarioID names the case in reports.
const RefusedRunScenarioID = "R1"

const (
	// EnvCarrierRefusalBreakerCount is the setting the case changes, and the
	// count it expects.
	EnvCarrierRefusalBreakerCount = "AICC_CARRIER_REFUSAL_BREAKER_COUNT"
	RefusedRunBreaker             = 3
	// RefusedRunContacts is the list: the first RefusedRunBreaker are refused.
	RefusedRunContacts = 10
	// RefusedRunRingTimeoutSec is the campaign's ring timeout; no call rings.
	RefusedRunRingTimeoutSec = 5

	// refusedRunPauseBound is how long the campaign may take to pause.
	refusedRunPauseBound = 2 * time.Minute
	// refusedRunQuiet is the quiet period after the pause, in which a dial
	// would show if the pause did not hold.
	refusedRunQuiet = 15 * time.Second
	// refusedRunFinishBound is how long the resumed campaign may take to dial
	// the whole list.
	refusedRunFinishBound = 4 * time.Minute
)

var (
	refusedStep  = Step{SIPStatus: 404, FinalAfterMs: 300, Outcome: "INVALID_NUMBER", Cause: "UNALLOCATED_NUMBER"}
	answeredStep = Step{SIPStatus: 200, FinalAfterMs: 300, ByeAfterMs: 1000, Outcome: "ANSWERED"}

	// RefusedRunCases are the contacts, in import order: the first
	// RefusedRunBreaker are refused once, then answered.
	RefusedRunCases = refusedRunCases()
	// RefusedRunRegion is the one country the case uses.
	RefusedRunRegion = Region{Code: "CN-SYNTHETIC", Prefix: "+86139000000", CountryCode: "86", TimeZone: "Asia/Shanghai"}
)

func refusedRunCases() []Case {
	cases := make([]Case, RefusedRunContacts)
	for i := range cases {
		cs := Case{
			ID: fmt.Sprintf("R1-%02d", i+1), Kind: KindScenario, Suffix: fmt.Sprintf("%02d", 20+i),
			Callee: "200 after 300 ms, the callee hangs up 1 s later",
			Steps:  []Step{answeredStep},
		}
		if i < RefusedRunBreaker {
			cs.Callee = "404 Not Found at 300 ms on the first dial (no Reason header); then 200 after 300 ms, the callee hangs up 1 s later"
			cs.Steps = []Step{refusedStep, answeredStep}
		}
		cases[i] = cs
	}
	return cases
}

// RefusedRunReport is what a run writes to report.json.
type RefusedRunReport struct {
	Scenario    string    `json:"scenario"`
	Passed      bool      `json:"passed"`
	StartedAt   time.Time `json:"startedAt"`
	FinishedAt  time.Time `json:"finishedAt"`
	DurationSec float64   `json:"durationSec"`
	DialForm    string    `json:"dialForm"`
	Breaker     int       `json:"breaker"`
	Timeline    []string  `json:"timeline"`

	Campaign          api.Campaign             `json:"campaign"`
	CampaignAtPause   api.Campaign             `json:"campaignAtPause"`
	ContactsAtPause   []api.CampaignContact    `json:"contactsAtPause"`
	AttemptsAtPause   []api.CampaignAttempt    `json:"attemptsAtPause"`
	CampaignAfter     api.Campaign             `json:"campaignAfterQuiet"`
	CampaignAtEnd     api.Campaign             `json:"campaignAtEnd"`
	ContactsAtEnd     []api.CampaignContact    `json:"contactsAtEnd"`
	AttemptsAtEnd     []api.CampaignAttempt    `json:"attemptsAtEnd"`
	CDRs              []api.CDR                `json:"cdrs"`
	Dialogs           []calleesim.DialogRecord `json:"dialogs"`
	DialogsAtPause    int                      `json:"dialogsAtPause"`
	DialogsAfterQuiet int                      `json:"dialogsAfterQuiet"`
	Checks            CheckList                `json:"checks"`
	Failures          []string                 `json:"failures"`
}

// refusedRunObservation is everything the assertions read.
type refusedRunObservation struct {
	Breaker  int
	Campaign api.Campaign // as the API created it
	// AtPause is the state when the campaign first read PAUSED.
	CampaignAtPause api.Campaign
	ContactsAtPause []api.CampaignContact
	AttemptsAtPause []api.CampaignAttempt
	// DialogsAtPause and DialogsAfterQuiet are how many INVITEs the simulator
	// had seen for the case's numbers at the pause and after the quiet period.
	DialogsAtPause, DialogsAfterQuiet int
	CampaignAfter                     api.Campaign
	// AtEnd is the state when the resumed campaign finished.
	CampaignAtEnd api.Campaign
	ContactsAtEnd []api.CampaignContact
	AttemptsAtEnd []api.CampaignAttempt
	CDRs          []api.CDR
	// Dialogs are the simulator's records for the case's numbers, arrival
	// order; UnexpectedDialogs how many it saw for numbers it does not know.
	Dialogs           []calleesim.DialogRecord
	UnexpectedDialogs int
	// Numbers are the contacts' canonical numbers in import order, and Keys the
	// strings the switch was handed for them.
	Numbers, Keys []string
}

// assessRefusedRun makes every assertion of the case.
func assessRefusedRun(o refusedRunObservation) CheckList {
	var col collector
	n, k := len(o.Numbers), o.Breaker
	isRun := map[string]bool{}
	for _, num := range o.Numbers[:min(k, n)] {
		isRun[num] = true
	}
	byNumber := func(list []api.CampaignContact) map[string]api.CampaignContact {
		m := map[string]api.CampaignContact{}
		for _, c := range list {
			m[c.Number] = c
		}
		return m
	}

	// The pause.
	cp := o.CampaignAtPause
	col.that(cp.Status == api.CampaignStatusPAUSED && cp.PauseReason != nil && *cp.PauseReason == api.CampaignPauseReasonCARRIERREFUSEDNUMBERS,
		"the campaign paused as CARRIER_REFUSED_NUMBERS (%s, %s)", cp.Status, deref(cp.PauseReason))
	col.that(len(o.AttemptsAtPause) == k, "exactly %d attempts were made before the pause (%d): the rest of the list was never dialled", k, len(o.AttemptsAtPause))
	for i, a := range o.AttemptsAtPause {
		col.that(a.State == attemptFinished && deref(a.Outcome) == "INVALID_NUMBER" && deref(a.HangupCause) == "UNALLOCATED_NUMBER",
			"attempt %d before the pause is FINISHED, INVALID_NUMBER, UNALLOCATED_NUMBER (%s, %s, %s)", i+1, a.State, deref(a.Outcome), deref(a.HangupCause))
	}
	col.that(o.DialogsAtPause == k, "the callee saw %d INVITEs when the campaign paused, want %d", o.DialogsAtPause, k)
	col.that(o.DialogsAfterQuiet == k, "the callee saw %d INVITEs after the quiet period of %s, want %d: a paused campaign dials nothing", o.DialogsAfterQuiet, refusedRunQuiet, k)
	col.that(o.CampaignAfter.Status == api.CampaignStatusPAUSED, "the campaign is still PAUSED after the quiet period (%s)", o.CampaignAfter.Status)

	// The contacts at the pause: the run is ACTIVE again, with nothing spent,
	// and the rest untouched.
	at := byNumber(o.ContactsAtPause)
	col.that(len(at) == n, "the campaign has %d contacts at the pause (%d)", n, len(at))
	for _, num := range o.Numbers {
		c, ok := at[num]
		if !ok {
			col.that(false, "contact %s was listed at the pause", num)
			continue
		}
		if isRun[num] {
			col.that(c.Status == api.CampaignContactStatusACTIVE && c.Attempts == 0 && c.SystemFailures == 0 &&
				c.NextAttemptAt != nil && deref(c.LastOutcome) == "INVALID_NUMBER",
				"%s, refused: ACTIVE again, no budget spent, due, lastOutcome INVALID_NUMBER kept as history (%s, %d attempts, %d systemFailures, next %s, last %s)",
				num, c.Status, c.Attempts, c.SystemFailures, timeStr(c.NextAttemptAt), deref(c.LastOutcome))
		} else {
			col.that(c.Status == api.CampaignContactStatusACTIVE && c.Attempts == 0 && c.LastOutcome == nil,
				"%s, never dialled: ACTIVE, no attempt, no outcome (%s, %d attempts, last %s)", num, c.Status, c.Attempts, deref(c.LastOutcome))
		}
	}

	// After the resume: everything dialled, the run twice.
	end := byNumber(o.ContactsAtEnd)
	col.that(o.CampaignAtEnd.Status == api.CampaignStatusCOMPLETED, "the resumed campaign COMPLETED (%s, %s)", o.CampaignAtEnd.Status, deref(o.CampaignAtEnd.PauseReason))
	for _, num := range o.Numbers {
		c, ok := end[num]
		if !ok {
			col.that(false, "contact %s was listed at the end", num)
			continue
		}
		col.that(c.Status == api.CampaignContactStatusDONE && c.Attempts == 1 && deref(c.LastOutcome) == "ANSWERED",
			"%s ended DONE with one answered attempt (%s, %d attempts, last %s)", num, c.Status, c.Attempts, deref(c.LastOutcome))
	}
	col.that(len(o.AttemptsAtEnd) == n+k, "the campaign made %d attempts in all (%d): the refused contacts were dialled again", n+k, len(o.AttemptsAtEnd))
	perContact := map[string][]api.CampaignAttempt{}
	for _, a := range o.AttemptsAtEnd {
		perContact[a.Number] = append(perContact[a.Number], a)
	}
	for _, num := range o.Numbers {
		list := perContact[num]
		sort.SliceStable(list, func(i, j int) bool { return list[i].StartedAt.Before(list[j].StartedAt) })
		want := []string{"ANSWERED"}
		if isRun[num] {
			want = []string{"INVALID_NUMBER", "ANSWERED"}
		}
		var got []string
		for _, a := range list {
			got = append(got, deref(a.Outcome))
		}
		col.that(strings.Join(got, ",") == strings.Join(want, ","), "%s's attempts were %v, want %v", num, got, want)
	}

	// The callee's side: two INVITEs for a refused number, one for the others.
	perKey := map[string]int{}
	for _, d := range o.Dialogs {
		perKey[d.Number]++
	}
	for i, key := range o.Keys {
		want := 1
		if i < k {
			want = 2
		}
		col.that(perKey[key] == want, "the callee saw %d INVITEs for %s, want %d", perKey[key], key, want)
	}
	col.that(o.UnexpectedDialogs == 0, "no unexpected dialog at the callee (%d)", o.UnexpectedDialogs)

	// The ledger: a CDR per attempt, each carrying the campaign id.
	col.that(len(o.CDRs) == n+k, "the campaign has %d CDRs (%d)", n+k, len(o.CDRs))
	for _, c := range o.CDRs {
		col.that(c.CampaignID != nil && c.CampaignID.String() == o.Campaign.ID.String(), "CDR %s carries the campaign id", c.CallID)
	}
	return CheckList{Checks: col.checks, Failures: col.failures}
}

type refusedRun struct {
	cfg CampaignConfig
	c   *httpc
	rep *RefusedRunReport
}

func (r *refusedRun) note(format string, args ...any) {
	r.rep.Timeline = append(r.rep.Timeline, fmt.Sprintf("%s  %s", time.Now().UTC().Format("15:04:05.000"), fmt.Sprintf(format, args...)))
}

// RunRefusedRun runs the case against an application started with
// AICC_CARRIER_REFUSAL_BREAKER_COUNT=3. It writes report.json to cfg.OutDir and
// returns the report, with an error when the run was refused, could not
// proceed, or an assertion failed.
func RunRefusedRun(ctx context.Context, cfg CampaignConfig) (*RefusedRunReport, error) {
	cfg.Cases, cfg.Regions = RefusedRunCases, []Region{RefusedRunRegion}
	if err := os.MkdirAll(cfg.OutDir, 0o755); err != nil {
		return nil, err
	}
	pre, err := preflight(ctx, cfg, "e2e-refusedrun", campaignScopes)
	if err != nil {
		return nil, err
	}
	raw, err := appSetting(pre.composeJSON, EnvCarrierRefusalBreakerCount)
	if err != nil {
		return nil, err
	}
	if v, err := strconv.Atoi(raw); err != nil || v != RefusedRunBreaker {
		return nil, fmt.Errorf("%s is %q in the compose configuration, want %d; run make e2e-refusedrun", EnvCarrierRefusalBreakerCount, raw, RefusedRunBreaker)
	}
	run := &refusedRun{cfg: cfg, c: pre.c}
	run.rep = &RefusedRunReport{
		Scenario: RefusedRunScenarioID, StartedAt: time.Now().UTC(), DialForm: string(pre.form), Breaker: RefusedRunBreaker,
		AttemptsAtPause: []api.CampaignAttempt{}, AttemptsAtEnd: []api.CampaignAttempt{}, CDRs: []api.CDR{}, Dialogs: []calleesim.DialogRecord{},
	}
	var chk CheckList
	obs, runErr := run.run(ctx, pre)
	if runErr == nil {
		chk = assessRefusedRun(obs)
	}

	rep := run.rep
	rep.FinishedAt = time.Now().UTC()
	rep.DurationSec = rep.FinishedAt.Sub(rep.StartedAt).Seconds()
	rep.Checks = chk
	rep.Failures = append([]string{}, chk.Failures...)
	if runErr != nil {
		rep.Failures = append(rep.Failures, runIncomplete+runErr.Error())
	}
	rep.Passed = len(rep.Failures) == 0
	if err := writeJSON(filepath.Join(cfg.OutDir, "report.json"), rep); err != nil && runErr == nil {
		runErr = err
	}
	if runErr != nil {
		return rep, runErr
	}
	if !rep.Passed {
		return rep, fmt.Errorf("%d assertion(s) failed: %s", len(rep.Failures), strings.Join(rep.Failures, "; "))
	}
	return rep, nil
}

func (r *refusedRun) run(ctx context.Context, pre *prepared) (refusedRunObservation, error) {
	obs := refusedRunObservation{Breaker: RefusedRunBreaker}
	reg := RefusedRunRegion
	keys := map[string]bool{}
	for _, cs := range RefusedRunCases {
		obs.Numbers = append(obs.Numbers, reg.Number(cs))
		key := reg.DialKey(cs, pre.form)
		obs.Keys = append(obs.Keys, key)
		keys[key] = true
	}

	before, err := r.simulator(ctx)
	if err != nil {
		return obs, err
	}
	for key := range keys {
		if n := countDialogs(before, key); n > 0 {
			return obs, fmt.Errorf("the simulator has already seen %d INVITE(s) for %s; restart it (deploy/e2e/e2e.sh refusedrun does)", n, key)
		}
	}
	unexpectedBase := before.UnexpectedCount

	number := fmt.Sprintf("95%06d", time.Now().UnixNano()%1_000_000)
	did, err := r.c.publishFlowAndDID(ctx, r.cfg.FlowFile, "e2e-refusedrun-"+number, "e2e refused run "+number, number, nil)
	if err != nil {
		return obs, err
	}
	one, ring := 1, RefusedRunRingTimeoutSec
	cc := reg.CountryCode
	var camp api.Campaign
	if err := r.c.do(ctx, http.MethodPost, "/campaigns", api.CampaignWrite{
		Name:               "e2e refused run " + did.Number,
		DIDID:              did.ID,
		TimeZone:           reg.TimeZone,
		CallingWindow:      api.CampaignCallingWindow{Days: allDays, Ranges: []api.CampaignTimeRange{{Start: "00:00", End: "24:00"}}},
		MaxConcurrent:      &one,
		RingTimeoutSec:     &ring,
		DefaultCountryCode: &cc,
	}, &camp, http.StatusCreated); err != nil {
		return obs, fmt.Errorf("create campaign: %w", err)
	}
	obs.Campaign, r.rep.Campaign = camp, camp
	id := camp.ID.String()
	defer r.cancel(context.WithoutCancel(ctx), id)

	rows := make([]api.CampaignContactRow, len(obs.Numbers))
	for i, num := range obs.Numbers {
		rows[i] = api.CampaignContactRow{Number: num}
	}
	var imp api.CampaignImportResult
	if err := r.c.do(ctx, http.MethodPost, "/campaigns/"+id+"/contacts", api.CampaignContactsImport{Contacts: rows}, &imp, http.StatusOK); err != nil {
		return obs, fmt.Errorf("import the contacts: %w", err)
	}
	if imp.Imported != len(rows) || imp.Rejected != 0 || imp.Duplicates != 0 {
		return obs, fmt.Errorf("import: %d imported, %d duplicates, %d rejected of %d rows", imp.Imported, imp.Duplicates, imp.Rejected, len(rows))
	}
	if err := r.c.do(ctx, http.MethodPost, "/campaigns/"+id+"/start", nil, nil, http.StatusOK); err != nil {
		return obs, fmt.Errorf("start the campaign: %w", err)
	}
	r.note("started campaign %s with %d contacts, breaker %d, one call at a time", id, len(rows), RefusedRunBreaker)

	// Wait for the pause.
	if obs.CampaignAtPause, err = r.waitFor(ctx, id, refusedRunPauseBound, func(c api.Campaign) bool { return c.Status != api.CampaignStatusRUNNING }); err != nil {
		return obs, fmt.Errorf("the campaign did not pause: %w", err)
	}
	r.rep.CampaignAtPause = obs.CampaignAtPause
	r.note("campaign %s, reason %s", obs.CampaignAtPause.Status, deref(obs.CampaignAtPause.PauseReason))
	if obs.ContactsAtPause, err = r.contacts(ctx, id); err != nil {
		return obs, err
	}
	if obs.AttemptsAtPause, err = r.attempts(ctx, id); err != nil {
		return obs, err
	}
	mid, err := r.simulator(ctx)
	if err != nil {
		return obs, err
	}
	obs.DialogsAtPause = countKeys(mid, keys)
	r.rep.ContactsAtPause, r.rep.AttemptsAtPause, r.rep.DialogsAtPause = obs.ContactsAtPause, obs.AttemptsAtPause, obs.DialogsAtPause

	// The quiet period: a paused campaign dials nothing.
	r.note("quiet period of %s", refusedRunQuiet)
	if err := sleep(ctx, refusedRunQuiet); err != nil {
		return obs, err
	}
	if err := r.c.do(ctx, http.MethodGet, "/campaigns/"+id, nil, &obs.CampaignAfter, http.StatusOK); err != nil {
		return obs, fmt.Errorf("read the campaign: %w", err)
	}
	quiet, err := r.simulator(ctx)
	if err != nil {
		return obs, err
	}
	obs.DialogsAfterQuiet = countKeys(quiet, keys)
	r.rep.CampaignAfter, r.rep.DialogsAfterQuiet = obs.CampaignAfter, obs.DialogsAfterQuiet

	// The operator fixes the carrier (the simulator's second behaviours answer)
	// and resumes.
	if err := r.c.do(ctx, http.MethodPost, "/campaigns/"+id+"/resume", nil, nil, http.StatusOK); err != nil {
		return obs, fmt.Errorf("resume the campaign: %w", err)
	}
	r.note("resumed")
	if obs.CampaignAtEnd, err = r.waitFor(ctx, id, refusedRunFinishBound, func(c api.Campaign) bool {
		return c.Status == api.CampaignStatusCOMPLETED || c.Status == api.CampaignStatusPAUSED
	}); err != nil {
		return obs, fmt.Errorf("the resumed campaign did not finish: %w", err)
	}
	r.note("campaign %s", obs.CampaignAtEnd.Status)
	if obs.ContactsAtEnd, err = r.contacts(ctx, id); err != nil {
		return obs, err
	}
	if obs.AttemptsAtEnd, err = r.attempts(ctx, id); err != nil {
		return obs, err
	}
	if obs.CDRs, err = r.cdrs(ctx, id); err != nil {
		return obs, err
	}
	post, err := r.simulator(ctx)
	if err != nil {
		return obs, err
	}
	for _, d := range post.Dialogs {
		if keys[d.Number] {
			obs.Dialogs = append(obs.Dialogs, d)
		}
	}
	obs.UnexpectedDialogs = post.UnexpectedCount - unexpectedBase
	r.rep.CampaignAtEnd, r.rep.ContactsAtEnd, r.rep.AttemptsAtEnd = obs.CampaignAtEnd, obs.ContactsAtEnd, obs.AttemptsAtEnd
	r.rep.CDRs, r.rep.Dialogs = obs.CDRs, obs.Dialogs
	return obs, nil
}

func countKeys(r calleesim.Report, keys map[string]bool) int {
	n := 0
	for _, d := range r.Dialogs {
		if keys[d.Number] {
			n++
		}
	}
	return n
}

// waitFor polls the campaign until done holds, or the bound passes.
func (r *refusedRun) waitFor(ctx context.Context, id string, bound time.Duration, done func(api.Campaign) bool) (api.Campaign, error) {
	deadline := time.Now().Add(bound)
	for {
		var cur api.Campaign
		if err := r.c.do(ctx, http.MethodGet, "/campaigns/"+id, nil, &cur, http.StatusOK); err != nil {
			return cur, fmt.Errorf("read the campaign: %w", err)
		}
		if done(cur) {
			return cur, nil
		}
		if time.Now().After(deadline) {
			return cur, fmt.Errorf("not within %s (status %s, activity %s)", bound, cur.Status, actStr(cur.Activity))
		}
		if err := sleep(ctx, time.Second); err != nil {
			return cur, err
		}
	}
}

func (r *refusedRun) cancel(ctx context.Context, id string) {
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := r.c.do(cctx, http.MethodPost, "/campaigns/"+id+"/cancel", nil, nil, http.StatusOK, http.StatusConflict); err != nil {
		r.note("cancel campaign %s: %v", id, err)
		return
	}
	r.note("cancelled campaign %s", id)
}

func (r *refusedRun) attempts(ctx context.Context, id string) ([]api.CampaignAttempt, error) {
	var l api.CampaignAttemptList
	if err := r.c.do(ctx, http.MethodGet, "/campaigns/"+id+"/attempts?limit=100", nil, &l, http.StatusOK); err != nil {
		return nil, fmt.Errorf("list attempts: %w", err)
	}
	sort.SliceStable(l.Items, func(i, j int) bool { return l.Items[i].StartedAt.Before(l.Items[j].StartedAt) })
	return l.Items, nil
}

func (r *refusedRun) contacts(ctx context.Context, id string) ([]api.CampaignContact, error) {
	var l api.CampaignContactList
	if err := r.c.do(ctx, http.MethodGet, "/campaigns/"+id+"/contacts?limit=100", nil, &l, http.StatusOK); err != nil {
		return nil, fmt.Errorf("list contacts: %w", err)
	}
	return l.Items, nil
}

func (r *refusedRun) cdrs(ctx context.Context, id string) ([]api.CDR, error) {
	var l api.CDRList
	if err := r.c.do(ctx, http.MethodGet, "/cdrs?limit=200&campaignId="+id, nil, &l, http.StatusOK); err != nil {
		return nil, fmt.Errorf("list cdrs: %w", err)
	}
	return l.Items, nil
}

func (r *refusedRun) simulator(ctx context.Context) (calleesim.Report, error) {
	var rep calleesim.Report
	if err := r.c.getJSON(ctx, r.cfg.CalleeSim+"/report", &rep); err != nil {
		return rep, fmt.Errorf("simulator report: %w", err)
	}
	return rep, nil
}
