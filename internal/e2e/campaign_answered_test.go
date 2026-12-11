// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/calleesim"
	"github.com/rasonyang/ai-native-callcenter/internal/mockprovider"
	"github.com/rasonyang/ai-native-callcenter/internal/phonenum"
)

// The mock provider's scenario, the flow and the cases are three files that
// must agree; the driver refuses a run when they do not.
func TestProviderScenarioFileCoversEveryScriptedCase(t *testing.T) {
	sc, err := mockprovider.LoadScenario("../../deploy/e2e/provider-scenario.json")
	if err != nil {
		t.Fatal(err)
	}
	flow, err := os.ReadFile("../../deploy/e2e/flow.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckProviderScenarioCoversCases(sc, flow, AllCases); err != nil {
		t.Fatal(err)
	}
	scripted := 0
	for _, cs := range AllCases {
		if cs.Script != "" {
			scripted++
		}
	}
	if scripted != 3 {
		t.Fatalf("%d scripted cases, want 3 (C01, C13, C14)", scripted)
	}
}

func TestProviderScenarioRefusals(t *testing.T) {
	flow := []byte(`{"initialNode":"a","nodes":{"a":{"instruction":{"en":"x E2E script: {slots.userData.e2eScript}.","zh":"y E2E script: {slots.userData.e2eScript}."}}}}`)
	// C13 and C14 are the machine-answered cases (issue #664): each says its
	// machine line after the opening.
	machines := `
		{"name":"voicemail","instructionsContain":"E2E script: C13_MACHINE_VOICEMAIL.","steps":[
			{"op":"SPEAK","durationSec":1},{"op":"HEAR","text":"Please leave a message after the tone."},
			{"op":"CALL_TOOL","toolName":"record_lead","args":{"intent":"NONE","notes":"e2e C13: machine: voicemail"}},
			{"op":"AWAIT_TOOL_RESULT"},{"op":"END_SESSION"}]},
		{"name":"lead then assistant","instructionsContain":"E2E script: C14_LEAD_BEFORE_MACHINE.","steps":[
			{"op":"SPEAK","durationSec":1},{"op":"HEAR","text":"Yes, call me back."},
			{"op":"CALL_TOOL","toolName":"record_lead","args":{"intent":"HIGH","notes":"e2e C14: the customer asked to be called back"}},
			{"op":"AWAIT_TOOL_RESULT"},{"op":"HEAR","text":"Hi, the person you're calling is using a screening service."},{"op":"END_SESSION"}]},`
	good := `{"scripts":[
		{"name":"lead","instructionsContain":"E2E script: C01_LEAD_HIGH.","steps":[
			{"op":"HEAR","text":"Yes, call me back."},
			{"op":"CALL_TOOL","toolName":"record_lead","args":{"intent":"HIGH","notes":"e2e C01: the customer asked to be called back"}},
			{"op":"AWAIT_TOOL_RESULT"},{"op":"END_SESSION"}]},` + machines + `
		{"name":"default","steps":[{"op":"SPEAK","durationSec":1}]}]}`
	for name, tc := range map[string]struct {
		scenario, flow string
		want           string // "" passes
	}{
		"good":              {good, string(flow), ""},
		"no marker in flow": {good, `{"initialNode":"a","nodes":{"a":{"instruction":{"en":"x","zh":"y"}}}}`, "entry instruction"},
		"no default": {`{"scripts":[{"name":"lead","instructionsContain":"E2E script: C01_LEAD_HIGH.","steps":[
			{"op":"CALL_TOOL","toolName":"record_lead","args":{"intent":"HIGH","notes":"e2e C01: the customer asked to be called back"}},
			{"op":"AWAIT_TOOL_RESULT"},{"op":"END_SESSION"}]},` + strings.TrimSuffix(strings.TrimSpace(machines), ",") + `]}`, string(flow), "default script"},
		"default calls a tool": {`{"scripts":[
			{"name":"lead","instructionsContain":"E2E script: C01_LEAD_HIGH.","steps":[
				{"op":"CALL_TOOL","toolName":"record_lead","args":{"intent":"HIGH","notes":"e2e C01: the customer asked to be called back"}},
				{"op":"AWAIT_TOOL_RESULT"},{"op":"END_SESSION"}]},` + machines + `
			{"name":"default","steps":[{"op":"SPEAK","durationSec":1},{"op":"CALL_TOOL","toolName":"hangup"}]}]}`, string(flow), "neither call a tool"},
		"wrong notes": {strings.Replace(good, "asked to be called back", "said no", 1), string(flow), "does not record_lead"},
		"never ends":  {strings.Replace(good, `{"op":"AWAIT_TOOL_RESULT"},{"op":"END_SESSION"}`, `{"op":"AWAIT_TOOL_RESULT"}`, 1), string(flow), "must end the call"},
		// The platform refuses a HIGH lead the callee's words do not back (#612).
		"hears nothing": {strings.Replace(good, `{"op":"HEAR","text":"Yes, call me back."},`, `{"op":"SPEAK","durationSec":1},`, 1), string(flow), "without hearing the callee"},
		// The bot marks a machine by the callee's words (#664): a case that
		// expects a mark must hear its kind's line, after the opening, and a
		// case that expects none must hear no machine line.
		"no machine line":                 {strings.Replace(good, `{"op":"HEAR","text":"Please leave a message after the tone."},`, ``, 1), string(flow), "never says the VOICEMAIL line"},
		"machine line before the opening": {strings.Replace(good, `{"op":"SPEAK","durationSec":1},{"op":"HEAR","text":"Please leave`, `{"op":"HEAR","text":"Please leave`, 1), string(flow), "must speak the opening before the VOICEMAIL line"},
		"a machine line the case does not expect": {strings.Replace(good, `{"op":"HEAR","text":"Yes, call me back."},
			{"op":"CALL_TOOL","toolName":"record_lead","args":{"intent":"HIGH","notes":"e2e C01`, `{"op":"HEAR","text":"Yes, call me back."},{"op":"HEAR","text":"Please leave a message after the tone."},
			{"op":"CALL_TOOL","toolName":"record_lead","args":{"intent":"HIGH","notes":"e2e C01`, 1), string(flow), "C01: script \"lead\" says the VOICEMAIL line"},
	} {
		t.Run(name, func(t *testing.T) {
			sc, err := mockprovider.ParseScenario([]byte(tc.scenario))
			if err != nil {
				t.Fatal(err)
			}
			err = CheckProviderScenarioCoversCases(sc, []byte(tc.flow), AllCases)
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("refused: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("got %v, want a refusal naming %q", err, tc.want)
			}
		})
	}
}

// A case whose attempts behave differently needs a simulator that has never
// answered its number; one that only saw other numbers is fine.
func TestCheckSimulatorUnused(t *testing.T) {
	forEachForm(t, func(t *testing.T, form phonenum.DialForm) {
		c04 := Regions[0].DialKey(AnsweredCases[2], form)
		c03 := Regions[0].DialKey(DefaultCases[0], form)
		if err := checkSimulatorUnused(calleesim.Report{Dialogs: []calleesim.DialogRecord{{Number: c03}}}, Regions, AllCases, form); err != nil {
			t.Fatalf("refused a simulator that never saw a stepped number: %v", err)
		}
		err := checkSimulatorUnused(calleesim.Report{Dialogs: []calleesim.DialogRecord{{Number: c04}}}, Regions, AllCases, form)
		if err == nil || !strings.Contains(err.Error(), "US C04") {
			t.Fatalf("got %v, want a refusal naming US C04", err)
		}
	})
}

func TestCheckScenarioRefusesAMismatchedStep(t *testing.T) {
	forEachForm(t, func(t *testing.T, form phonenum.DialForm) {
		s := loadScenarioFor(t, form)
		key := Regions[1].DialKey(AnsweredCases[2], form)
		s.Numbers[key] = s.Numbers[key][:1] // C04 loses its answered attempt
		err := CheckScenarioCoversCases(s, Regions, AllCases, form)
		if err == nil || !strings.Contains(err.Error(), "CN C04") {
			t.Fatalf("got %v, want a refusal naming CN C04", err)
		}
	})
}

func TestParseMetrics(t *testing.T) {
	text := `# HELP aicc_bot_slots x
# TYPE aicc_bot_slots gauge
aicc_bot_slots{otel_scope_name="aicc",otel_scope_schema_url="",otel_scope_version="",state="IN_USE"} 0
aicc_bot_slots{otel_scope_name="aicc",otel_scope_schema_url="",otel_scope_version="",state="RESERVED"} 2
aicc_did_outbound_in_use{did="95000001",otel_scope_name="aicc"} 1
aicc_provider_sessions_started_total{otel_scope_name="aicc",provider="openai"} 7
aicc_campaign_attempts_total{outcome="BUSY",note="a \"quoted\", value"} 3
go_goroutines 19
aicc_bare 4.5 1700000000000
`
	m, err := ParseMetrics(text)
	if err != nil {
		t.Fatal(err)
	}
	if v, n := m.Sum(MetricBotSlots, map[string]string{"state": "RESERVED"}); v != 2 || n != 1 {
		t.Fatalf("RESERVED = %v over %d series", v, n)
	}
	if v, n := m.Sum(MetricBotSlots, nil); v != 2 || n != 2 {
		t.Fatalf("bot slots sum %v over %d series", v, n)
	}
	if v, n := m.Sum(MetricProviderSessions, nil); v != 7 || n != 1 {
		t.Fatalf("sessions %v over %d", v, n)
	}
	got := m.Find(MetricCampaignAttempts, map[string]string{"outcome": "BUSY"})
	if len(got) != 1 || got[0].Labels["note"] != `a "quoted", value` || got[0].Value != 3 {
		t.Fatalf("quoted label: %+v", got)
	}
	if _, ok := got[0].Labels["otel_scope_name"]; ok {
		t.Fatal("the exporter's scope labels are kept")
	}
	if _, ok := m["go_goroutines"]; ok {
		t.Fatal("a family that is not the application's is kept")
	}
	if v, _ := m.Sum("aicc_bare", nil); v != 4.5 {
		t.Fatalf("bare series %v", v)
	}
	if _, n := m.Sum("aicc_absent", nil); n != 0 {
		t.Fatal("an absent family has series")
	}
	if _, err := ParseMetrics(`aicc_x{a="unterminated} 1`); err == nil {
		t.Fatal("an unterminated label value parsed")
	}
}

// fakeRun builds a run's view by hand: one region with C03 (busy twice) and
// C04 (busy, then answered), and the counters given.
func fakeRun(t *testing.T, form phonenum.DialForm) *RunView {
	t.Helper()
	r := Regions[0]
	base := time.Date(2026, 10, 17, 8, 0, 0, 0, time.UTC)
	dlg := func(key string, at time.Duration, provisional, final int) calleesim.DialogRecord {
		d := calleesim.DialogRecord{Number: key, InviteAt: base.Add(at), Final: &calleesim.FinalRecord{Status: final, SentAt: base.Add(at + time.Second)}}
		if provisional != 0 {
			d.Provisionals = []calleesim.ProvisionalRecord{{Status: provisional}}
		}
		return d
	}
	c03, c04 := DefaultCases[0], AnsweredCases[2]
	k03, k04 := r.DialKey(c03, form), r.DialKey(c04, form)
	busy, answered := api.CampaignOutcome("BUSY"), api.CampaignOutcome("ANSWERED")
	attempt := func(o *api.CampaignOutcome) api.CampaignAttempt {
		end := base.Add(time.Minute)
		return api.CampaignAttempt{ID: uuid.Must(uuid.NewV7()), CallID: uuid.Must(uuid.NewV7()), State: attemptFinished, Outcome: o,
			StartedAt: base, FinishedAt: &end}
	}
	a03 := []api.CampaignAttempt{attempt(&busy), attempt(&busy)}
	a04 := []api.CampaignAttempt{attempt(&busy), attempt(&answered)}
	cdr := func(a api.CampaignAttempt, bot bool) api.CDR {
		c := api.CDR{CallID: a.CallID}
		if bot {
			c.Legs = []api.Leg{{Kind: "BOT"}}
		}
		return c
	}
	v := &RunView{
		Form:  form,
		Cases: []Case{c03, c04},
		Dialogs: []calleesim.DialogRecord{
			dlg(k03, 0, 180, 486), dlg(k04, 0, 180, 486), dlg(k03, 61*time.Second, 180, 486), dlg(k04, 61*time.Second, 180, 200),
		},
		Regions: []RegionView{{
			Region: r, DID: api.DID{Number: "95000001"},
			Contacts: []ContactView{{Case: c03, Number: r.Number(c03), Attempts: a03}, {Case: c04, Number: r.Number(c04), Attempts: a04}},
			CDRs:     []api.CDR{cdr(a03[0], false), cdr(a03[1], false), cdr(a04[0], false), cdr(a04[1], true)},
		}},
		Provider: ProviderCount{Before: mockprovider.Stats{Total: 5}, After: mockprovider.Stats{Total: 6}},
	}
	v.MetricsBefore, _ = ParseMetrics("aicc_provider_sessions_started_total{provider=\"openai\"} 5\naicc_campaign_attempts_total{outcome=\"BUSY\"} 10\n")
	v.MetricsAfter, _ = ParseMetrics(`aicc_provider_sessions_started_total{provider="openai"} 6
aicc_campaign_attempts_total{outcome="BUSY"} 13
aicc_campaign_attempts_total{outcome="ANSWERED"} 1
aicc_bot_slots{state="IN_USE"} 0
aicc_bot_slots{state="RESERVED"} 0
aicc_did_outbound_in_use{did="95000001"} 0
`)
	return v
}

func run(check func(context.Context, *RunView, *Checks), v *RunView) *Checks {
	var c Checks
	check(context.Background(), v, &c)
	return &c
}

func TestInvariantsHoldOnAConsistentRun(t *testing.T) {
	forEachForm(t, func(t *testing.T, form phonenum.DialForm) {
		for name, check := range map[string]func(context.Context, *RunView, *Checks){
			"sessions": CheckProviderSessions, "no-invite-after-answer": CheckNoInviteAfterAnswer,
			"capacity": CheckCapacityReleased, "finished-once": CheckAttemptsFinishedOnce,
			"finished-not-before-started": CheckFinishedNotBeforeStarted,
		} {
			if c := run(check, fakeRun(t, form)); c.Failed() || len(c.checks) == 0 {
				t.Errorf("%s: %d checks, failures %v", name, len(c.checks), c.failures)
			}
		}
	})
}

func TestProviderSessionsInvariantFails(t *testing.T) {
	forEachForm(t, func(t *testing.T, form phonenum.DialForm) {
		v := fakeRun(t, form)
		v.Provider.After.Total = 7 // one session more than answered calls: one opened on a ring
		if c := run(CheckProviderSessions, v); !c.Failed() {
			t.Error("an extra mock session passed")
		}
		v = fakeRun(t, form)
		v.MetricsAfter[MetricProviderSessions][0].Value = 5 // the application opened none
		if c := run(CheckProviderSessions, v); !c.Failed() {
			t.Error("a missing application session passed")
		}
		v = fakeRun(t, form)
		v.Regions[0].CDRs[0].Legs = []api.Leg{{Kind: "BOT"}} // a busy call that reached the bot
		if c := run(CheckProviderSessions, v); !c.Failed() {
			t.Error("a bot leg on a call that only rang passed")
		}
		empty := &RunView{Cases: AllCases, Regions: fakeRun(t, form).Regions}
		if c := run(CheckProviderSessions, empty); !c.Failed() {
			t.Error("a run with no dialogs passed")
		}
	})
}

func TestNoInviteAfterAnswerFails(t *testing.T) {
	forEachForm(t, func(t *testing.T, form phonenum.DialForm) {
		v := fakeRun(t, form)
		k04 := v.Dialogs[3].Number
		redial := v.Dialogs[3]
		redial.InviteAt = redial.InviteAt.Add(time.Minute)
		redial.Final = &calleesim.FinalRecord{Status: 486}
		v.Dialogs = append(v.Dialogs, redial)
		if c := run(CheckNoInviteAfterAnswer, v); !c.Failed() {
			t.Errorf("an INVITE to %s after its answer passed", k04)
		}
		v = fakeRun(t, form)
		v.Dialogs = v.Dialogs[:3] // C04 never answered
		if c := run(CheckNoInviteAfterAnswer, v); !c.Failed() {
			t.Error("a run that answered fewer numbers than its cases passed")
		}
	})
}

func TestCapacityInvariantFails(t *testing.T) {
	forEachForm(t, func(t *testing.T, form phonenum.DialForm) {
		v := fakeRun(t, form)
		v.MetricsAfter[MetricBotSlots][0].Value = 1
		if c := run(CheckCapacityReleased, v); !c.Failed() {
			t.Error("a bot slot left in use passed")
		}
		v = fakeRun(t, form)
		delete(v.MetricsAfter, MetricDIDOutboundInUse)
		if c := run(CheckCapacityReleased, v); !c.Failed() {
			t.Error("a DID with no line series passed")
		}
	})
}

func TestFinishedOnceInvariantFails(t *testing.T) {
	forEachForm(t, func(t *testing.T, form phonenum.DialForm) {
		v := fakeRun(t, form)
		v.MetricsAfter[MetricCampaignAttempts][1].Value = 14 // BUSY counted once more than the attempts
		if c := run(CheckAttemptsFinishedOnce, v); !c.Failed() {
			t.Error("a second finish passed")
		}
		v = fakeRun(t, form)
		v.Regions[0].Contacts[1].Attempts[1].State = "DIALING"
		if c := run(CheckAttemptsFinishedOnce, v); !c.Failed() {
			t.Error("an unfinished attempt passed")
		}
	})
}

// An attempt's startedAt is the dialer's clock and its finishedAt the
// switch's (issue #704): C12's line refusal, ended sooner than the switch's
// clock was behind, read as ending 51 ms before it began.
func TestFinishedNotBeforeStartedInvariant(t *testing.T) {
	forEachForm(t, func(t *testing.T, form phonenum.DialForm) {
		v := fakeRun(t, form)
		a := &v.Regions[0].Contacts[1].Attempts[0]
		early := a.StartedAt.Add(-51 * time.Millisecond)
		a.FinishedAt = &early
		c := run(CheckFinishedNotBeforeStarted, v)
		if !c.Failed() {
			t.Fatal("an attempt that finished before it started passed")
		}
		if want := fmt.Sprintf("%s %s attempt 1 (%s): finished", v.Regions[0].Region.Code, v.Regions[0].Contacts[1].Case.ID, a.CallID); !strings.Contains(c.failures[0], want) {
			t.Errorf("the failure %q does not name the attempt (%q)", c.failures[0], want)
		}

		// The store's clamp: an end at the start itself holds.
		v = fakeRun(t, form)
		a = &v.Regions[0].Contacts[1].Attempts[0]
		at := a.StartedAt
		a.FinishedAt = &at
		if c := run(CheckFinishedNotBeforeStarted, v); c.Failed() {
			t.Errorf("an attempt that finished as it started failed: %v", c.failures)
		}

		// An attempt with no end is not this check's; one with none at all fails.
		v = fakeRun(t, form)
		v.Regions[0].Contacts[1].Attempts[1].State = "DIALING"
		v.Regions[0].Contacts[1].Attempts[1].FinishedAt = nil
		if c := run(CheckFinishedNotBeforeStarted, v); c.Failed() {
			t.Errorf("an attempt still DIALING failed the check: %v", c.failures)
		}
		for i := range v.Regions[0].Contacts {
			v.Regions[0].Contacts[i].Attempts = nil
		}
		if c := run(CheckFinishedNotBeforeStarted, v); !c.Failed() {
			t.Error("a run with no finished attempt passed")
		}
	})
}

// The clocks (issue #504). The driver, the callee simulator and the dialer read
// the host's wall clock; an attempt's finishedAt and a contact's nextAttemptAt
// are stamped from the switch's, which parts ways with it. A check that orders
// one against the other passes or fails with the offset. These tests build a
// run whose switch-stamped fields are moved by `sw` and leave everything else
// alone. The steps of the wall clock itself are clocks_test.go's (#515).

// failureKey is a failure without the timestamps and durations it prints.
func failureKey(f string) string { return strings.SplitN(f, " (", 2)[0] }

func failureKeys(fs []string) []string {
	out := make([]string, 0, len(fs))
	for _, f := range fs {
		out = append(out, failureKey(f))
	}
	return out
}

// c10Fixture is a C10 run's pieces, to adjust before assessListedMidRun.
type c10Fixture struct {
	rv      RegionView
	cv      ContactView
	key     string
	dialogs []calleesim.DialogRecord
	control []calleesim.DialogRecord
	cdrs    map[string][]api.CDR
	readAt  time.Time
	takenMs float64
}

func (f *c10Fixture) assess() ScenarioResult {
	return assessListedMidRun(f.rv, f.cv, f.key, f.dialogs, f.control, f.cdrs, f.readAt, f.takenMs)
}

// c10Run2 is C10 US as the second `make e2e-campaign` run on one environment
// recorded it (2026-11-07), the switch's clock 1.135 s ahead of the host's
// and moved a further sw. isEarly lists the number before the driver had seen
// attempt 1 finish (50 ms before the callee's 486 on the wall clock), instead
// of after (268 ms after it). Both clocks agree.
func c10Run2(sw time.Duration, isEarly bool) ScenarioResult {
	return c10Run2Fixture(sw, isEarly).assess()
}

func c10Run2Fixture(sw time.Duration, isEarly bool) *c10Fixture {
	r := Regions[0]
	cs := caseByID(AllCases, "C10")
	base := time.Date(2026, 11, 7, 1, 28, 0, 0, time.UTC)
	at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }
	sat := func(ms int) *time.Time { t := at(ms).Add(sw); return &t } // switch-stamped
	did := "95000001"
	rv := RegionView{Region: r, DID: api.DID{Number: did}}
	busy, skipped := api.CampaignOutcome("BUSY"), api.CampaignOutcome(listedSkipOutcome)
	busyCause, dncCause := "USER_BUSY", listedSkipCause
	skippedAt := at(19500)

	a1 := api.CampaignAttempt{ID: uuid.Must(uuid.NewV7()), CallID: uuid.Must(uuid.NewV7()), Number: r.Number(cs), State: attemptFinished,
		Outcome: &busy, HangupCause: &busyCause, StartedAt: at(17850), FinishedAt: sat(20050)}
	a2 := api.CampaignAttempt{ID: uuid.Must(uuid.NewV7()), CallID: uuid.Must(uuid.NewV7()), Number: r.Number(cs), State: attemptFinished,
		Outcome: &skipped, HangupCause: &dncCause, StartedAt: at(19400), FinishedAt: &skippedAt} // the dialer finishes a skip
	campaignID := uuid.Must(uuid.NewV7())
	key := r.DialKey(cs, phonenum.FormE164)
	cdrEnd := sat(20050)
	cdrs := map[string][]api.CDR{a1.CallID.String(): {{CallID: a1.CallID, HangupCause: &busyCause, ToNumber: key, DID: &did,
		CallType: "OUTBOUND", CampaignID: &campaignID, EndedAt: *cdrEnd}}}

	posted := at(19183)
	// What the driver had read before it posted: attempt 1 finished.
	seen := a1
	if isEarly {
		posted = at(18865) // 50 ms before the 486
		seen.State, seen.Outcome, seen.HangupCause, seen.FinishedAt = "DIALING", nil, nil, nil
	}
	next := sat(80050)
	lastOutcome := skipped
	af := api.CampaignContact{Number: r.Number(cs), Status: "ACTIVE", Attempts: 1, NextAttemptAt: next, LastOutcome: &busy}
	final := api.CampaignContact{Number: r.Number(cs), Status: "DNC", Attempts: 1, LastOutcome: &lastOutcome}
	cv := ContactView{Case: cs, Number: r.Number(cs), Attempts: []api.CampaignAttempt{a1, a2}, AfterFirst: &af, Contact: &final,
		Listing: &Listing{PostedAt: posted, ListedAt: posted.Add(7 * time.Millisecond), ConfirmedAt: posted.Add(17 * time.Millisecond),
			IsOnList: true, NextAttemptAt: *next, FirstAttempt: &seen, ContactBefore: &af}}
	dlg := calleesim.DialogRecord{Number: key, InviteAt: at(17900), InviteHeaders: map[string]string{"from": "<sip:" + did + "@10.0.0.11>"},
		Provisionals: []calleesim.ProvisionalRecord{{Status: 180, SentAt: at(18115)}}, Final: &calleesim.FinalRecord{Status: 486, SentAt: at(18915)}}
	// The control, C03, is busy the same way and dialled again a minute later.
	ctl1 := calleesim.DialogRecord{InviteAt: at(17900), Final: &calleesim.FinalRecord{Status: 486, SentAt: at(18900)}}
	ctl2 := calleesim.DialogRecord{InviteAt: at(79000), Final: &calleesim.FinalRecord{Status: 486, SentAt: at(79900)}}
	for _, d := range []*calleesim.DialogRecord{&dlg, &ctl1, &ctl2} {
		onBothClocks(d)
	}
	readAt := at(90000)
	return &c10Fixture{rv: rv, cv: cv, key: key, dialogs: []calleesim.DialogRecord{dlg}, control: []calleesim.DialogRecord{ctl1, ctl2},
		cdrs: cdrs, readAt: readAt, takenMs: durMs(readAt.Sub(testSimStart))}
}

func TestListedMidRunOnRun2sData(t *testing.T) {
	res := c10Run2(0, false)
	if !res.Passed || len(res.Failures) != 0 {
		t.Fatalf("run 2's data failed: %v", res.Failures)
	}
	if got := res.Attempts[0].SwitchOffsetMs; got == nil || *got != 1135 {
		t.Fatalf("switch offset %v, want 1135 ms (finishedAt 20.050 minus the 486 at 18.915)", got)
	}
	if res.Attempts[1].SwitchOffsetMs != nil {
		t.Fatal("the skipped attempt, which has no dialog, has a switch offset")
	}
	// Listed before the driver had seen attempt 1 finish: neither order with
	// the callee's response nor with its INVITE is established.
	early := c10Run2(0, true)
	if early.Passed || len(early.Failures) != 2 || !strings.Contains(early.Failures[0], "listed at or after the callee's final response") ||
		!strings.Contains(early.Failures[1], "the only INVITE") {
		t.Fatalf("a listing before attempt 1 was seen finished: passed %v, failures %v", early.Passed, early.Failures)
	}
}

// The switch's clock, ahead or behind by 10 s, changes nothing: same verdict,
// same checks, same failing check.
func TestListedMidRunDoesNotDependOnTheSwitchClock(t *testing.T) {
	for _, isEarly := range []bool{false, true} {
		want := c10Run2(0, isEarly)
		for _, sw := range []time.Duration{10 * time.Second, -10 * time.Second} {
			got := c10Run2(sw, isEarly)
			if got.Passed != want.Passed || len(got.Checks) != len(want.Checks) || len(got.Failures) != len(want.Failures) ||
				strings.Join(failureKeys(got.Failures), "\n") != strings.Join(failureKeys(want.Failures), "\n") {
				t.Errorf("early=%v switch %+v: passed %v, %d checks, failures %q; unshifted: passed %v, %d checks, failures %q",
					isEarly, sw, got.Passed, len(got.Checks), got.Failures, want.Passed, len(want.Checks), want.Failures)
			}
		}
	}
}

// Without the callee's final response there is no clock to anchor on: the
// checks that need it fail, they are not skipped.
func TestListedMidRunWithoutAFinalResponseFails(t *testing.T) {
	r := Regions[0]
	cs := caseByID(AllCases, "C10")
	now := time.Date(2026, 11, 7, 1, 28, 0, 0, time.UTC)
	cv := ContactView{Case: cs, Number: r.Number(cs), Listing: &Listing{PostedAt: now, ListedAt: now, ConfirmedAt: now, IsOnList: true}}
	res := assessListedMidRun(RegionView{Region: r}, cv, "k", []calleesim.DialogRecord{{InviteAt: now}}, nil, nil, now, 1e9)
	for _, want := range []string{"listed at or after the callee's final response", "listed before the retry came due", "control's second INVITE", "read after the retry came due"} {
		found := false
		for _, f := range res.Failures {
			found = found || strings.Contains(f, want)
		}
		if !found {
			t.Errorf("no failure names %q: %q", want, res.Failures)
		}
	}
}

// A check that reads the switch's clock says so, and the others do not move
// with it: on a shifted switch clock every failure carries the marker, and
// the checks made are the same.
func requireOnlySwitchTimeMoves(t *testing.T, run func(sw time.Duration) ScenarioResult) {
	t.Helper()
	want := run(0)
	if !want.Passed {
		t.Fatalf("the unshifted run failed: %v", want.Failures)
	}
	for _, sw := range []time.Duration{10 * time.Second, -10 * time.Second} {
		got := run(sw)
		if len(got.Checks) != len(want.Checks) {
			t.Errorf("switch %+v: %d checks, want %d", sw, len(got.Checks), len(want.Checks))
		}
		for _, f := range got.Failures {
			if !strings.HasSuffix(f, switchTime) {
				t.Errorf("switch %+v: a check that is not marked as switch time failed: %s", sw, f)
			}
		}
	}
}

// steppedFixture is a stepped case's pieces, to adjust before
// assessSteppedContact.
type steppedFixture struct {
	rv         RegionView
	cv         ContactView
	key        string
	dialogs    []calleesim.DialogRecord
	cdrs       map[string][]api.CDR
	observedAt time.Time
}

func (f *steppedFixture) assess() ScenarioResult {
	return assessSteppedContact(f.rv, f.cv, f.key, f.dialogs, f.cdrs, nil, f.observedAt)
}

// c04Fixture is C04 (busy, then answered a minute later), with the
// switch-stamped fields moved by sw. Both of the simulator's clocks agree.
func c04Fixture(sw time.Duration) *steppedFixture {
	r := Regions[0]
	cs := caseByID(AllCases, "C04")
	base := time.Date(2026, 11, 7, 1, 30, 0, 0, time.UTC)
	at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }
	sat := func(ms int) *time.Time { t := at(ms).Add(sw); return &t }
	did := "95000001"
	rv := RegionView{Region: r, DID: api.DID{Number: did}}
	busy, answered := api.CampaignOutcome("BUSY"), api.CampaignOutcome("ANSWERED")
	busyCause, normal := "USER_BUSY", "NORMAL_CLEARING"
	a1 := api.CampaignAttempt{ID: uuid.Must(uuid.NewV7()), CallID: uuid.Must(uuid.NewV7()), Number: r.Number(cs), State: attemptFinished,
		Outcome: &busy, HangupCause: &busyCause, StartedAt: at(100), FinishedAt: sat(2285)}
	a2 := api.CampaignAttempt{ID: uuid.Must(uuid.NewV7()), CallID: uuid.Must(uuid.NewV7()), Number: r.Number(cs), State: attemptFinished,
		Outcome: &answered, HangupCause: &normal, StartedAt: at(62300), FinishedAt: sat(66800)}
	key := r.DialKey(cs, phonenum.FormE164)
	answeredAt := sat(62600)
	cdrs := map[string][]api.CDR{
		a1.CallID.String(): {{CallID: a1.CallID, HangupCause: &busyCause, ToNumber: key, DID: &did, CallType: "OUTBOUND", EndedAt: *sat(2285)}},
		a2.CallID.String(): {{CallID: a2.CallID, HangupCause: &normal, ToNumber: key, DID: &did, CallType: "OUTBOUND", EndedAt: *sat(66800),
			AnsweredAt: answeredAt, Legs: []api.Leg{{Kind: "BOT"}}}},
	}
	af := api.CampaignContact{Number: r.Number(cs), Status: "ACTIVE", Attempts: 1, NextAttemptAt: sat(62285), LastOutcome: &busy}
	final := api.CampaignContact{Number: r.Number(cs), Status: "DONE", Attempts: 2, LastOutcome: &answered}
	cv := ContactView{Case: cs, Number: r.Number(cs), Attempts: []api.CampaignAttempt{a1, a2}, AfterFirst: &af, Contact: &final}
	from := map[string]string{"from": "<sip:" + did + "@10.0.0.11>"}
	d1 := calleesim.DialogRecord{Number: key, InviteAt: at(150), InviteHeaders: from,
		Provisionals: []calleesim.ProvisionalRecord{{Status: 180}}, Final: &calleesim.FinalRecord{Status: 486, SentAt: at(1150)}}
	ackAt := at(62650)
	d2 := calleesim.DialogRecord{Number: key, InviteAt: at(62350), InviteHeaders: from,
		Provisionals: []calleesim.ProvisionalRecord{{Status: 180}}, Final: &calleesim.FinalRecord{Status: 200, SentAt: at(62600)},
		AckAt: &ackAt, End: &calleesim.EndRecord{Method: calleesim.EndedWithBye, By: calleesim.EndedByCallee, At: at(65650)},
		Downlink: calleesim.Downlink{Energy: []calleesim.EnergyBucket{{PeakRMS: 3000}}}}
	onBothClocks(&d1)
	onBothClocks(&d2)
	return &steppedFixture{rv: rv, cv: cv, key: key, dialogs: []calleesim.DialogRecord{d1, d2}, cdrs: cdrs, observedAt: at(130000)}
}

func TestSteppedContactReadsTheSwitchClockOnlyWhereMarked(t *testing.T) {
	requireOnlySwitchTimeMoves(t, func(sw time.Duration) ScenarioResult { return c04Fixture(sw).assess() })
}

func TestRetriedContactReadsTheSwitchClockOnlyWhereMarked(t *testing.T) {
	requireOnlySwitchTimeMoves(t, func(sw time.Duration) ScenarioResult {
		r := Regions[0]
		cs := caseByID(AllCases, "C03")
		base := time.Date(2026, 11, 7, 1, 31, 0, 0, time.UTC)
		at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }
		sat := func(ms int) *time.Time { t := at(ms).Add(sw); return &t }
		did := "95000001"
		rv := RegionView{Region: r, DID: api.DID{Number: did}}
		busy := api.CampaignOutcome("BUSY")
		cause := "USER_BUSY"
		a1 := api.CampaignAttempt{ID: uuid.Must(uuid.NewV7()), CallID: uuid.Must(uuid.NewV7()), Number: r.Number(cs), State: attemptFinished,
			Outcome: &busy, HangupCause: &cause, StartedAt: at(100), FinishedAt: sat(2285)}
		a2 := api.CampaignAttempt{ID: uuid.Must(uuid.NewV7()), CallID: uuid.Must(uuid.NewV7()), Number: r.Number(cs), State: attemptFinished,
			Outcome: &busy, HangupCause: &cause, StartedAt: at(62300), FinishedAt: sat(63500)}
		key := r.DialKey(cs, phonenum.FormE164)
		cdr := func(a api.CampaignAttempt, end int) []api.CDR {
			return []api.CDR{{CallID: a.CallID, HangupCause: &cause, ToNumber: key, DID: &did, CallType: "OUTBOUND", EndedAt: *sat(end)}}
		}
		cdrs := map[string][]api.CDR{a1.CallID.String(): cdr(a1, 2285), a2.CallID.String(): cdr(a2, 63500)}
		af := api.CampaignContact{Number: r.Number(cs), Status: "ACTIVE", Attempts: 1, NextAttemptAt: sat(62285), LastOutcome: &busy}
		final := api.CampaignContact{Number: r.Number(cs), Status: "EXHAUSTED", Attempts: 2, LastOutcome: &busy}
		cv := ContactView{Case: cs, Number: r.Number(cs), Attempts: []api.CampaignAttempt{a1, a2}, AfterFirst: &af, Contact: &final}
		from := map[string]string{"from": "<sip:" + did + "@10.0.0.11>"}
		dlg := func(inv, fin int) calleesim.DialogRecord {
			return calleesim.DialogRecord{Number: key, InviteAt: at(inv), InviteHeaders: from, Provisionals: []calleesim.ProvisionalRecord{{Status: 180}},
				Final: &calleesim.FinalRecord{Status: 486, SentAt: at(fin)}}
		}
		var findings []string
		return assessContact(rv, cv, key, []calleesim.DialogRecord{dlg(150, 1150), dlg(62350, 63350)}, cdrs, at(130000), &findings)
	})
}

// c12Fixture builds a C12 contact (402 at 50 ms before any ring, LINE_REJECTED,
// retried once after RetryIntervalSec) for the given region. When clamp is
// true, the switch clock sits 3 s behind the host clock so the call's real end
// (cdr.EndedAt) is before startedAt while finishedAt is held at startedAt
// (#704); when clamp is false, the call's end is after startedAt and both
// stamps match. nextShift moves nextAttemptAt away from cdr.EndedAt + interval.
func c12Fixture(r Region, clamp bool, nextShift time.Duration) (ScenarioResult, []ProbeRow) {
	cs := caseByID(AllCases, "C12")
	base := time.Date(2026, 11, 24, 9, 0, 0, 0, time.UTC)
	at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }
	did := "95000001"
	rv := RegionView{Region: r, DID: api.DID{Number: did}}
	key := r.DialKey(cs, phonenum.FormE164)
	outcome := api.CampaignOutcome("LINE_REJECTED")
	cause := causeCallRejected
	status402 := 402
	tech := map[string]interface{}{"endedBy": "PEER", "sipStatus": float64(402)}

	start1 := at(100)
	simEnd1 := at(150) // 402 at 50 ms on the simulator / host clock
	cdrEnd1 := simEnd1
	fin1 := cdrEnd1
	if clamp {
		// Switch clock 3000 ms behind host clock: cdr.EndedAt is 2950 ms before
		// startedAt, and the store clamps finishedAt to startedAt (#704).
		cdrEnd1 = simEnd1.Add(-3 * time.Second)
		fin1 = start1
	}
	next1 := cdrEnd1.Add(RetryIntervalSec*time.Second + nextShift)

	start2 := at(60500)
	simEnd2 := at(60550)
	cdrEnd2 := simEnd2
	fin2 := cdrEnd2
	if clamp {
		cdrEnd2 = simEnd2.Add(-3 * time.Second)
		fin2 = start2
	}

	a1 := api.CampaignAttempt{
		ID: uuid.Must(uuid.NewV7()), CallID: uuid.Must(uuid.NewV7()), Number: r.Number(cs),
		State: attemptFinished, Outcome: &outcome, HangupCause: &cause, SIPStatus: &status402,
		StartedAt: start1, FinishedAt: &fin1,
	}
	a2 := api.CampaignAttempt{
		ID: uuid.Must(uuid.NewV7()), CallID: uuid.Must(uuid.NewV7()), Number: r.Number(cs),
		State: attemptFinished, Outcome: &outcome, HangupCause: &cause, SIPStatus: &status402,
		StartedAt: start2, FinishedAt: &fin2,
	}
	cdrOf := func(a api.CampaignAttempt, end time.Time) []api.CDR {
		return []api.CDR{{CallID: a.CallID, HangupCause: &cause, ToNumber: key, DID: &did, CallType: "OUTBOUND", EndedAt: end, Tech: &tech}}
	}
	cdrs := map[string][]api.CDR{
		a1.CallID.String(): cdrOf(a1, cdrEnd1),
		a2.CallID.String(): cdrOf(a2, cdrEnd2),
	}
	af := api.CampaignContact{Number: r.Number(cs), Status: "ACTIVE", SystemFailures: 1, NextAttemptAt: &next1, LastOutcome: &outcome}
	final := api.CampaignContact{Number: r.Number(cs), Status: "EXHAUSTED", SystemFailures: 2, LastOutcome: &outcome}
	cv := ContactView{Case: cs, Number: r.Number(cs), Attempts: []api.CampaignAttempt{a1, a2}, AfterFirst: &af, Contact: &final}
	from := map[string]string{"from": "<sip:" + did + "@10.0.0.11>"}
	dialogs := []calleesim.DialogRecord{
		{Number: key, InviteAt: start1.Add(10 * time.Millisecond), InviteHeaders: from, Final: &calleesim.FinalRecord{Status: 402, SentAt: simEnd1}},
		{Number: key, InviteAt: start2.Add(10 * time.Millisecond), InviteHeaders: from, Final: &calleesim.FinalRecord{Status: 402, SentAt: simEnd2}},
	}
	var findings []string
	res := assessContact(rv, cv, key, dialogs, cdrs, at(130000), &findings)
	return res, probeRows([]ScenarioResult{res}, AllCases)
}

// Issue #708: nextAttemptAt is scheduled from the switch's unclamped call end
// (cdr.EndedAt), while attempt.FinishedAt is clamped to at least startedAt
// (#704). When the switch clock is behind by more than the call lasts (3 s,
// larger than retryTolerance), the retry interval check and ProbeRow must read
// cdr.EndedAt and pass with the policy's 60 s interval; an interval that is
// actually off by 3 s must still fail whether the attempt was clamped or not.
func TestClampedFinishedAtUsesCDREndForRetryInterval(t *testing.T) {
	const key = "nextAttemptAt is its end + 60 s"

	t.Run("assessContact clamped passes and reports policy interval", func(t *testing.T) {
		res, rows := c12Fixture(Regions[0], true, 0)
		if !res.Passed {
			t.Fatalf("clamped C12 failed: %v", res.Failures)
		}
		if len(rows) != 1 {
			t.Fatalf("got %d probe rows, want 1", len(rows))
		}
		if rows[0].RetryIntervalSec == nil || *rows[0].RetryIntervalSec != RetryIntervalSec {
			t.Fatalf("probe row RetryIntervalSec = %v, want %d", rows[0].RetryIntervalSec, RetryIntervalSec)
		}
		// Clamped US and unclamped CN agree on the retry interval column.
		_, cnRows := c12Fixture(Regions[1], false, 0)
		xr := crossRegion(append(rows, cnRows...))
		if len(xr.Failures) != 0 {
			t.Fatalf("crossRegion failed between clamped US and unclamped CN: %v", xr.Failures)
		}
	})

	t.Run("assessContact clamped fails when nextAttemptAt is off by 3 s", func(t *testing.T) {
		res, _ := c12Fixture(Regions[0], true, -3*time.Second)
		if fs := verdictOf(t, res.Checks, res.Failures, key); len(fs) == 0 {
			t.Fatal("a 3 s short retry interval on a clamped attempt passed")
		}
	})

	t.Run("assessContact unclamped fails when nextAttemptAt is off by 3 s", func(t *testing.T) {
		res, _ := c12Fixture(Regions[0], false, -3*time.Second)
		if fs := verdictOf(t, res.Checks, res.Failures, key); len(fs) == 0 {
			t.Fatal("a 3 s short retry interval on an unclamped attempt passed")
		}
	})

	t.Run("assessSteppedContact clamped passes and unclamped off by 3 s fails", func(t *testing.T) {
		// Clamped C04 attempt 1: finishedAt held at startedAt, cdr.EndedAt 3 s earlier.
		f := c04Fixture(0)
		start := f.cv.Attempts[0].StartedAt
		cdrEnd := start.Add(-3 * time.Second)
		f.cv.Attempts[0].FinishedAt = &start
		f.cdrs[f.cv.Attempts[0].CallID.String()][0].EndedAt = cdrEnd
		next := cdrEnd.Add(RetryIntervalSec * time.Second)
		f.cv.AfterFirst.NextAttemptAt = &next
		res := f.assess()
		if fs := verdictOf(t, res.Checks, res.Failures, key); len(fs) != 0 {
			t.Fatalf("clamped C04 retry interval failed: %v", fs)
		}

		// Unclamped C04 attempt 1 with nextAttemptAt off by 3 s must fail.
		bad := c04Fixture(0)
		short := bad.cv.AfterFirst.NextAttemptAt.Add(-3 * time.Second)
		bad.cv.AfterFirst.NextAttemptAt = &short
		res = bad.assess()
		if fs := verdictOf(t, res.Checks, res.Failures, key); len(fs) == 0 {
			t.Fatal("unclamped C04 with a 3 s short retry interval passed")
		}
	})

	t.Run("assessListedMidRun clamped passes and unclamped off by 3 s fails", func(t *testing.T) {
		// Clamped C10 attempt 1: finishedAt held at startedAt, cdr.EndedAt 3 s earlier.
		f := c10Run2Fixture(0, false)
		start := f.cv.Attempts[0].StartedAt
		cdrEnd := start.Add(-3 * time.Second)
		f.cv.Attempts[0].FinishedAt = &start
		f.cdrs[f.cv.Attempts[0].CallID.String()][0].EndedAt = cdrEnd
		next := cdrEnd.Add(RetryIntervalSec * time.Second)
		f.cv.AfterFirst.NextAttemptAt = &next
		f.cv.Listing.NextAttemptAt = next
		res := f.assess()
		if fs := verdictOf(t, res.Checks, res.Failures, key); len(fs) != 0 {
			t.Fatalf("clamped C10 retry interval failed: %v", fs)
		}

		// Unclamped C10 attempt 1 with nextAttemptAt off by 3 s must fail.
		bad := c10Run2Fixture(0, false)
		short := bad.cv.AfterFirst.NextAttemptAt.Add(-3 * time.Second)
		bad.cv.AfterFirst.NextAttemptAt = &short
		res = bad.assess()
		if fs := verdictOf(t, res.Checks, res.Failures, key); len(fs) == 0 {
			t.Fatal("unclamped C10 with a 3 s short retry interval passed")
		}
	})
}

// Issue #707: SwitchOffsetMs and SwitchClockTable measure the switch's offset
// from the CDR's unclamped endedAt so an attempt whose finishedAt was held at
// startedAt (#704) reports its real negative offset instead of understating it
// toward zero.
func TestSwitchOffsetReadsCDREndWhenFinishedAtIsClamped(t *testing.T) {
	// C12 clamped: startedAt = t+100 ms, finishedAt = t+100 ms, dialog 402 at
	// t+150 ms, cdr.EndedAt = t-2850 ms (switch 3000 ms behind simulator).
	// Using finishedAt would report -50 ms instead of -3000 ms.
	clamped, _ := c12Fixture(Regions[0], true, 0)
	for i, a := range clamped.Attempts {
		if a.SwitchOffsetMs == nil || *a.SwitchOffsetMs != -3000 {
			t.Fatalf("clamped attempt %d SwitchOffsetMs = %v, want -3000", i+1, a.SwitchOffsetMs)
		}
	}
	table := SwitchClockTable([]ScenarioResult{clamped})
	if !strings.Contains(table, "| US | -3000 ms | -3000 ms | 2 |") {
		t.Errorf("SwitchClockTable did not report the CDR-based -3000 ms span:\n%s", table)
	}

	// Stepped attempt (assessStep) with clamped finishedAt also reads cdr.EndedAt.
	f := c04Fixture(0)
	start := f.cv.Attempts[0].StartedAt
	simEnd := f.dialogs[0].Final.SentAt
	cdrEnd := simEnd.Add(-3 * time.Second)
	f.cv.Attempts[0].FinishedAt = &start
	f.cdrs[f.cv.Attempts[0].CallID.String()][0].EndedAt = cdrEnd
	stepRes := f.assess()
	if got := stepRes.Attempts[0].SwitchOffsetMs; got == nil || *got != -3000 {
		t.Fatalf("clamped stepped attempt SwitchOffsetMs = %v, want -3000", got)
	}

	// Fallback when no CDR end is present: setSwitchOffset uses finishedAt.
	fin := simEnd.Add(-1200 * time.Millisecond)
	var ar AttemptResult
	setSwitchOffset(&ar, api.CampaignAttempt{StartedAt: start, FinishedAt: &fin}, nil, &f.dialogs[0])
	if ar.SwitchOffsetMs == nil || *ar.SwitchOffsetMs != -1200 {
		t.Fatalf("fallback without CDR SwitchOffsetMs = %v, want -1200", ar.SwitchOffsetMs)
	}
}
