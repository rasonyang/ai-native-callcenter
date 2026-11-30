// SPDX-License-Identifier: Apache-2.0

package e2e

import (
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

func TestAssistantScenarioCoversTheCase(t *testing.T) {
	forEachForm(t, func(t *testing.T, form phonenum.DialForm) {
		if err := CheckScenarioCoversCases(loadScenarioFor(t, form), []Region{AssistantRegion}, AssistantCases, form); err != nil {
			t.Error(err)
		}
	})
}

func loadProviderScenario(t *testing.T) *mockprovider.Scenario {
	t.Helper()
	sc, err := mockprovider.LoadScenario("../../deploy/e2e/provider-scenario.json")
	if err != nil {
		t.Fatal(err)
	}
	return sc
}

// The scripts as committed are what the driver accepts, and the flow renders
// their markers.
func TestAssistantScriptsInProviderScenario(t *testing.T) {
	sc := loadProviderScenario(t)
	if err := checkAssistantScripts(sc); err != nil {
		t.Fatal(err)
	}
	flow, err := os.ReadFile("../../deploy/e2e/flow.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckProviderScenarioCoversCases(sc, flow, AssistantCases); err != nil {
		t.Fatal(err)
	}
}

// hearIndex is the step index of the n-th HEAR (from 1) of a script.
func hearIndex(t *testing.T, s *mockprovider.Script, n int) int {
	t.Helper()
	for i, st := range s.Steps {
		if st.Op == mockprovider.OpHear {
			n--
			if n == 0 {
				return i
			}
		}
	}
	t.Fatalf("script %q has no HEAR number %d", s.Name, n)
	return -1
}

// Each change below would make the case vacuous or not the case, and the
// driver refuses it before it places a call.
func TestCheckAssistantScriptsRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		mutate func(t *testing.T, a, c *mockprovider.Script)
		want   string
	}{
		"the assistant does not repeat itself": {func(t *testing.T, a, c *mockprovider.Script) {
			a.Steps[hearIndex(t, a, assistantRepeatTurn)].Text = "每个月包含的通话分钟数是多少呢？"
		}, "first repeats a sentence"},
		"the control repeats itself": {func(t *testing.T, a, c *mockprovider.Script) {
			c.Steps[hearIndex(t, c, assistantRepeatTurn)].Text = a.Steps[hearIndex(t, a, assistantRepeatTurn)].Text
		}, "the control must not"},
		"the lead is recorded after the repeat": {func(t *testing.T, a, c *mockprovider.Script) {
			for _, s := range []*mockprovider.Script{a, c} {
				var tool, await mockprovider.Step
				var rest []mockprovider.Step
				for _, st := range s.Steps {
					switch st.Op {
					case mockprovider.OpCallTool:
						tool = st
					case mockprovider.OpAwaitToolResult:
						await = st
					default:
						rest = append(rest, st)
					}
				}
				s.Steps = append(rest, tool, await)
			}
		}, "record before turn"},
		"the lead is HIGH": {func(t *testing.T, a, c *mockprovider.Script) {
			for i, st := range a.Steps {
				if st.Op == mockprovider.OpCallTool {
					a.Steps[i].Args = []byte(`{"intent":"HIGH","notes":"` + assistantLeadNotes + `"}`)
				}
			}
		}, "records HIGH"},
		"the control gives one short reply": {func(t *testing.T, a, c *mockprovider.Script) {
			a.Steps[hearIndex(t, a, 5)].Text = "那开通以后需要先交预存款吗？"
			c.Steps[hearIndex(t, c, 5)].Text = "那开通以后需要先交预存款吗？"
		}, "short replies"},
		"the scripts differ elsewhere": {func(t *testing.T, a, c *mockprovider.Script) {
			c.Steps[hearIndex(t, c, 6)].Text = "那开通以后每个月一共要交多少钱？"
		}, "differ only in callee turn"},
		"a script ends the session": {func(t *testing.T, a, c *mockprovider.Script) {
			a.Steps = append(a.Steps, mockprovider.Step{Op: mockprovider.OpEndSession})
			c.Steps = append(c.Steps, mockprovider.Step{Op: mockprovider.OpEndSession})
		}, "ends the session"},
		"the scripts fall silent before the callee hangs up": {func(t *testing.T, a, c *mockprovider.Script) {
			a.Steps, c.Steps = a.Steps[:hearIndex(t, a, 7)], c.Steps[:hearIndex(t, c, 7)]
		}, "less than the callee's"},
	} {
		t.Run(name, func(t *testing.T) {
			sc := loadProviderScenario(t)
			a := sc.Pick(strings.Replace(ScriptMarker, "%s", AssistantRepeats.Script, 1))
			c := sc.Pick(strings.Replace(ScriptMarker, "%s", AssistantControl.Script, 1))
			if a == nil || c == nil || a == c {
				t.Fatal("the scenario has no assistant and control scripts")
			}
			a.Steps = append([]mockprovider.Step(nil), a.Steps...)
			c.Steps = append([]mockprovider.Step(nil), c.Steps...)
			tc.mutate(t, a, c)
			err := checkAssistantScripts(sc)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want a refusal naming %q, got %v", tc.want, err)
			}
		})
	}
}

// assistantFixture is a run that passes every check; each case below breaks
// one thing. The assistant's attempt is MACHINE_ANSWERED and its CDR marked
// CUSTOMER_PLAYING_ASSISTANT; the control's attempt is ANSWERED and its CDR
// carries no mark.
func assistantFixture() assistantObservation {
	done := api.CampaignContactStatusDONE
	medium, none := api.CampaignLeadIntentMEDIUM, api.CampaignLeadIntentNONE
	zh := assistantLanguage
	invite := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	call := func(cs Case, endMs float64, by string, lead api.CampaignLeadIntent, seen []LeadSeen) assistantCall {
		callID := uuid.New()
		number := AssistantRegion.Number(cs)
		l := lead
		outcome := api.CampaignOutcome(cs.Steps[0].Outcome)
		userData := map[string]interface{}{ScriptSlot: cs.Script}
		if kind := cs.Steps[0].MachineKind; kind != "" {
			userData[userDataMachineKind] = kind
		}
		att := api.CampaignAttempt{CallID: callID, Number: number, State: attemptFinished, Outcome: &outcome, LeadIntent: &l}
		ack := invite.Add(400 * time.Millisecond)
		d := calleesim.DialogRecord{
			Number: number, InviteAt: invite, AckAt: &ack,
			Final: &calleesim.FinalRecord{Status: 200, SentAt: invite.Add(300 * time.Millisecond), AfterInviteMs: 300},
			End: &calleesim.EndRecord{Method: calleesim.EndedWithBye, By: by,
				At: invite.Add(time.Duration(300+endMs) * time.Millisecond), AfterInviteMs: 300 + endMs},
		}
		return assistantCall{
			Case: cs, Key: number, Attempts: []api.CampaignAttempt{att},
			Contact: &api.CampaignContact{Number: number, Status: done, LeadIntent: &l},
			CDRs:    []api.CDR{{CallID: callID, Status: api.CDRStatusANSWERED, Language: &zh, LeadIntent: &l, UserData: &userData}},
			Dialogs: []calleesim.DialogRecord{d}, Leads: seen,
		}
	}
	return assistantObservation{
		DID: api.DID{Number: "95123456", Language: zh},
		Assistant: call(AssistantRepeats, 31_000, calleesim.EndedByCaller, none,
			[]LeadSeen{{AfterStartMs: 4000, Intent: ""}, {AfterStartMs: 14_500, Intent: "MEDIUM"}, {AfterStartMs: 25_000, Intent: "NONE"}}),
		Control: call(AssistantControl, 80_002, calleesim.EndedByCallee, medium,
			[]LeadSeen{{AfterStartMs: 4000, Intent: ""}, {AfterStartMs: 14_500, Intent: "MEDIUM"}}),
		Shape:      map[string]float64{labelKey(map[string]string{"outcome": "ENDED", "rule": "REPETITION"}): 1},
		Machine:    map[string]float64{labelKey(map[string]string{"category": "CUSTOMER_PLAYING_ASSISTANT"}): 1},
		ShapeTotal: 1, MachineTotal: 1,
		Mock: mockStatsDelta{Sessions: 2, ToolCalls: 2, ToolResults: 2},
	}
}

// The cases expect what the owner decided on 2026-11-30: the assistant's
// attempt is MACHINE_ANSWERED with the kind CUSTOMER_PLAYING_ASSISTANT, the
// control's ANSWERED with no kind.
func TestAssistantCasesExpectTheMachineOutcome(t *testing.T) {
	a, c := AssistantRepeats.Steps, AssistantControl.Steps
	if len(a) != 1 || a[0].Outcome != "MACHINE_ANSWERED" || a[0].MachineKind != "CUSTOMER_PLAYING_ASSISTANT" {
		t.Errorf("%s expects %+v, want MACHINE_ANSWERED marked CUSTOMER_PLAYING_ASSISTANT", AssistantRepeats.ID, a)
	}
	if len(c) != 1 || c[0].Outcome != "ANSWERED" || c[0].MachineKind != "" {
		t.Errorf("%s expects %+v, want ANSWERED with no mark", AssistantControl.ID, c)
	}
	for _, cs := range AssistantCases {
		if st := cs.Steps[0]; st.Provisional != 180 || st.SIPStatus != 200 || st.FinalAfterMs != 300 || st.ByeAfterMs != assistantCalleeByeMs {
			t.Errorf("%s: the callee's answer is %+v, want assistantStep's", cs.ID, st)
		}
	}
}

func TestAssessAssistant(t *testing.T) {
	chk, ms := assessAssistant(assistantFixture())
	if len(chk.Failures) != 0 {
		t.Fatalf("the passing fixture fails: %v", chk.Failures)
	}
	if len(ms) != 2 || ms[0].AnswerToEndMs != 31_000 || ms[0].FinalLead != "NONE" || ms[1].FinalLead != "MEDIUM" {
		t.Fatalf("measures: %+v", ms)
	}

	medium, high := api.CampaignLeadIntentMEDIUM, api.CampaignLeadIntentHIGH
	for name, tc := range map[string]struct {
		mutate func(o *assistantObservation)
		want   string
	}{
		"the assistant's call runs to the callee's BYE": {func(o *assistantObservation) {
			o.Assistant.Dialogs[0].End.By = calleesim.EndedByCallee
			o.Assistant.Dialogs[0].End.AfterInviteMs = 300 + assistantCalleeByeMs
		}, "the platform hung up the assistant's call"},
		"the platform ends the assistant's call late": {func(o *assistantObservation) {
			o.Assistant.Dialogs[0].End.AfterInviteMs = 300 + 65_000
		}, "within 50 s"},
		"the assistant's lead stays MEDIUM": {func(o *assistantObservation) {
			o.Assistant.Attempts[0].LeadIntent = &medium
			o.Assistant.Contact.LeadIntent = &medium
		}, "neither HIGH nor MEDIUM at the end"},
		"the assistant's CDR has HIGH": {func(o *assistantObservation) {
			o.Assistant.CDRs[0].LeadIntent = &high
		}, "the CDR's lead"},
		"the assistant's attempt is ANSWERED": {func(o *assistantObservation) {
			answered := api.CampaignOutcome("ANSWERED")
			o.Assistant.Attempts[0].Outcome = &answered
		}, "A1-N1: the attempt is FINISHED and MACHINE_ANSWERED"},
		"the assistant's CDR is not marked": {func(o *assistantObservation) {
			delete(*o.Assistant.CDRs[0].UserData, userDataMachineKind)
		}, "A1-N1: the CDR carries the bot's machine mark"},
		"the assistant's CDR is marked by wording": {func(o *assistantObservation) {
			(*o.Assistant.CDRs[0].UserData)[userDataMachineKind] = machineKindCallAssistant
		}, "userData.botMachineKind CUSTOMER_PLAYING_ASSISTANT"},
		"the control's attempt is MACHINE_ANSWERED": {func(o *assistantObservation) {
			machine := api.CampaignOutcome(outcomeMachineAnswered)
			o.Control.Attempts[0].Outcome = &machine
		}, "A1-N2: the attempt is FINISHED and ANSWERED"},
		"the control's CDR is marked": {func(o *assistantObservation) {
			(*o.Control.CDRs[0].UserData)[userDataMachineKind] = machineKindCustomerPlayingAssistant
		}, "A1-N2: the CDR carries no machine mark"},
		"the lead was never stored": {func(o *assistantObservation) {
			o.Assistant.Leads = []LeadSeen{{Intent: ""}, {AfterStartMs: 25_000, Intent: "NONE"}}
		}, "was stored on the attempt"},
		"the control is ended by the platform": {func(o *assistantObservation) {
			o.Control.Dialogs[0].End.By = calleesim.EndedByCaller
			o.Control.Dialogs[0].End.AfterInviteMs = 300 + 31_000
		}, "the control ran until the callee hung up"},
		"the control loses its lead": {func(o *assistantObservation) {
			none := api.CampaignLeadIntentNONE
			o.Control.Attempts[0].LeadIntent = &none
		}, "keeps its MEDIUM lead"},
		"the control is recognised too": {func(o *assistantObservation) {
			o.ShapeTotal = 2
		}, "the control was not recognised"},
		"the call is marked by wording": {func(o *assistantObservation) {
			o.Machine[labelKey(map[string]string{"category": "CALL_ASSISTANT"})] = 1
			o.MachineTotal = 2
		}, "neither call was marked by wording"},
		"the DID is in English": {func(o *assistantObservation) {
			o.DID.Language = "en"
		}, "the only language the rule judges"},
		"a script went unclaimed": {func(o *assistantObservation) {
			o.Mock.Unmatched = 1
		}, "each claimed by a script"},
	} {
		t.Run(name, func(t *testing.T) {
			o := assistantFixture()
			tc.mutate(&o)
			chk, _ := assessAssistant(o)
			found := false
			for _, f := range chk.Failures {
				if strings.Contains(f, tc.want) {
					found = true
				}
			}
			if !found {
				t.Fatalf("want a failure naming %q, got %v", tc.want, chk.Failures)
			}
		})
	}
}

func TestCounterMoves(t *testing.T) {
	before := Metrics{MetricAssistantShapeCalls: {
		{Labels: map[string]string{"rule": "SHAPE", "outcome": "ENDED", "provider": "openai"}, Value: 3},
	}}
	after := Metrics{MetricAssistantShapeCalls: {
		{Labels: map[string]string{"rule": "SHAPE", "outcome": "ENDED", "provider": "openai"}, Value: 3},
		{Labels: map[string]string{"rule": "REPETITION", "outcome": "ENDED", "provider": "openai"}, Value: 1},
	}}
	moves, total := counterMoves(before, after, MetricAssistantShapeCalls)
	want := labelKey(map[string]string{"rule": "REPETITION", "outcome": "ENDED"})
	if total != 1 || len(moves) != 1 || moves[want] != 1 {
		t.Fatalf("moves %v, total %v", moves, total)
	}
}
