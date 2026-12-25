// SPDX-License-Identifier: Apache-2.0

package flow

import (
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"testing"
)

// leadFlow's only phase allows hangup and nothing else, and the flow lists no
// always-allowed tool: record_lead has to be offered and callable without
// either.
const leadFlow = `{
	"id": "lead-test",
	"specVersion": "v2",
	"initialNode": "talk",
	"global": {"persona": "You call people."},
	"nodes": {
		"talk": {"instruction": "Talk.", "tools": ["hangup"]}
	}
}`

func leadRuntime(t *testing.T, actions *fakeActions, isCampaign bool, flowJSON string) *Runtime {
	t.Helper()
	spec, err := Load([]byte(flowJSON))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	r := NewRuntime(NewEngine(spec, "en", nil, log), actions, NewBackend(""), nil, log)
	if isCampaign {
		r.Deny("transfer_to_agent", "take_message")
		r.OfferRecordLead(t.Context())
	}
	return r
}

func TestRecordLeadIsOfferedOnACampaignCallInAnyPhase(t *testing.T) {
	t.Parallel()
	for name, flowJSON := range map[string]string{"not in the allowlist": leadFlow, "wildcard": denyFlow} {
		r := leadRuntime(t, &fakeActions{}, true, flowJSON)
		if !slices.Contains(offered(r), ToolRecordLead) {
			t.Errorf("%s: record_lead not offered on a campaign call: %v", name, offered(r))
		}
	}
}

func TestRecordLeadIsNeverOfferedOutsideACampaignCall(t *testing.T) {
	t.Parallel()
	for name, flowJSON := range map[string]string{"not in the allowlist": leadFlow, "wildcard": denyFlow} {
		actions := &fakeActions{}
		r := leadRuntime(t, actions, false, flowJSON)
		if slices.Contains(offered(r), ToolRecordLead) {
			t.Errorf("%s: record_lead offered on a non-campaign call: %v", name, offered(r))
		}
		output, _ := r.Dispatch(t.Context(), ToolRecordLead, `{"intent":"HIGH"}`)
		if decodeOutput(t, output)["ok"] != "0" || len(actions.leads) != 0 {
			t.Errorf("%s: a non-campaign call reached RecordLead: %s %v", name, output, actions.leads)
		}
	}
}

func TestRecordLeadHasBilingualDescriptionsAndAnEnum(t *testing.T) {
	t.Parallel()
	en := builtinSchemas(LangEN, nil)[ToolRecordLead]
	zh := builtinSchemas(LangZH, nil)[ToolRecordLead]
	if en.Description.For(LangEN) == "" || zh.Description.For(LangZH) == "" ||
		en.Description.For(LangEN) == zh.Description.For(LangZH) {
		t.Error("record_lead needs a description in each language")
	}
	for _, intent := range LeadIntents {
		if !strings.Contains(string(en.ModelParameters()), `"`+intent+`"`) {
			t.Errorf("schema lacks %s: %s", intent, en.ModelParameters())
		}
	}
}

func TestRecordLeadPassesAValidLeadToTheActionsAndLeavesThePhaseAlone(t *testing.T) {
	t.Parallel()
	actions := &fakeActions{}
	r := leadRuntime(t, actions, true, leadFlow)
	r.OnNoInput() // one silence so far
	output, moved := r.Dispatch(t.Context(), ToolRecordLead, `{"intent":"high","notes":"  send the offer  "}`)
	if decodeOutput(t, output)["ok"] != "1" || moved != "" {
		t.Fatalf("output %s moved %q", output, moved)
	}
	if len(actions.leads) != 1 || actions.leads[0] != (LeadRequest{Intent: "HIGH", Notes: "send the offer"}) {
		t.Fatalf("leads = %v", actions.leads)
	}
	if turns, ok := r.Engine().Slots()["turns"]; ok && turns != 0 {
		t.Errorf("record_lead counted as a turn: %v", turns)
	}
	// Bookkeeping, not progress: the run of silence a NO_INPUT rule counts
	// goes on (docs/flow-authoring.md 5.4).
	if count := r.Engine().Slots()["noInput.count"]; count != 1 {
		t.Errorf("noInput.count = %v after record_lead, want the silence still counted", count)
	}
}

func TestRecordLeadRefusesAnInvalidIntentAndStoresNothing(t *testing.T) {
	t.Parallel()
	for _, args := range []string{`{"intent":"BANANAS"}`, `{"intent":""}`, `{}`, `{"intent":5}`, `{"intent":"HIGH MEDIUM"}`} {
		actions := &fakeActions{}
		r := leadRuntime(t, actions, true, leadFlow)
		output, _ := r.Dispatch(t.Context(), ToolRecordLead, args)
		decoded := decodeOutput(t, output)
		if decoded["ok"] != "0" || decoded["error"] == nil || len(actions.leads) != 0 {
			t.Errorf("%s: output %s leads %v, want a tool error and nothing written", args, output, actions.leads)
		}
	}
}

func TestRecordLeadNotesAreCappedByRunes(t *testing.T) {
	t.Parallel()
	for name, unit := range map[string]string{"english": "a", "chinese": "客", "emoji": "😀"} {
		for _, n := range []int{MaxLeadNotesRunes - 1, MaxLeadNotesRunes, MaxLeadNotesRunes + 50} {
			actions := &fakeActions{}
			r := leadRuntime(t, actions, true, leadFlow)
			r.Dispatch(t.Context(), ToolRecordLead,
				`{"intent":"LOW","notes":"`+strings.Repeat(unit, n)+`"}`)
			if len(actions.leads) != 1 {
				t.Fatalf("%s %d: leads = %v", name, n, actions.leads)
			}
			want := min(n, MaxLeadNotesRunes)
			if got := len([]rune(actions.leads[0].Notes)); got != want {
				t.Errorf("%s %d runes: stored %d, want %d", name, n, got, want)
			}
		}
	}
}

// #1040: on a call that records no lead, record_lead's refusal says so and
// takes back a promise already made. It carries no hint, because the phase's
// instruction asks for the tool and the promise again, and like any refusal it
// moves nothing and counts nothing.
func TestRecordLeadOnACallThatRecordsNoLeadIsRefusedWithoutAPromise(t *testing.T) {
	t.Parallel()
	for lang, want := range map[string][]string{
		LangEN: {"this call records no lead", "nothing was stored", "Do not call record_lead again",
			"anyone will call back or follow up", "their wish was noted", "will not be called again",
			"correct it now in one short sentence", "say only that it cannot be arranged on this call",
			"hangup still works"},
		LangZH: {"这通电话不记录意向", "没有保存", "不要再调用 record_lead", "会有人回电或跟进", "已经记下对方的意愿",
			"以后不会再来电", "用一句短话更正", "只说这通电话里安排不了", "hangup 仍然可以使用"},
	} {
		actions := &fakeActions{}
		r, _ := declaredLeadRuntime(t, actions, false, leadFlow, lang, nil)
		r.OnNoInput() // one silence so far
		node := r.Engine().NodeID()
		output, moved := r.Dispatch(t.Context(), ToolRecordLead, `{"intent":"HIGH","notes":"call me back"}`)
		got := decodeOutput(t, output)
		if got["ok"] != "0" || got["hint"] != nil {
			t.Errorf("%s: %s, want ok 0 and no hint", lang, output)
		}
		for _, phrase := range want {
			if !strings.Contains(asString(got["error"]), phrase) {
				t.Errorf("%s: %s lacks %q", lang, output, phrase)
			}
		}
		if moved != "" || r.Engine().NodeID() != node {
			t.Errorf("%s: the refusal moved the call to %q", lang, r.Engine().NodeID())
		}
		slots := r.Engine().Slots()
		if turns, ok := slots["turns"]; ok && turns != 0 {
			t.Errorf("%s: the refusal counted as a turn: %v", lang, turns)
		}
		if count := slots["noInput.count"]; count != 1 {
			t.Errorf("%s: noInput.count = %v after the refusal, want the silence still counted", lang, count)
		}
		wantLeads(t, actions.leads)
		dispatchOK(t, r, ToolHangup, `{"reason":"CALLER_GOODBYE"}`)
	}
}

// Control: any other tool outside its phase, and record_lead withdrawn from a
// campaign call, keep the general refusal and its hint.
func TestOtherRefusedToolsKeepTheGeneralRefusal(t *testing.T) {
	t.Parallel()
	single, _ := declaredLeadRuntime(t, &fakeActions{}, false, leadFlow, LangEN, nil)
	denied, _ := declaredLeadRuntime(t, &fakeActions{}, true, leadFlow, LangEN, nil)
	denied.Deny(ToolRecordLead)
	for _, c := range []struct {
		runtime *Runtime
		tool    string
	}{{single, ToolTakeMessage}, {denied, ToolRecordLead}} {
		output, _ := c.runtime.Dispatch(t.Context(), c.tool, `{}`)
		got := decodeOutput(t, output)
		if got["ok"] != "0" || got["error"] != "the tool "+c.tool+" is not available in the current phase" ||
			!strings.Contains(asString(got["hint"]), "Talk.") {
			t.Errorf("%s: %s, want the general refusal with the phase's instruction", c.tool, output)
		}
	}
}

// #1040: the refusal that says no call back can be arranged is only for a call
// that has no way to a person. One flow may serve campaign and single calls and
// offer take_message, transfer_to_agent or an HTTP tool that books the call back
// on the single ones, in this phase or a later one; there record_lead keeps the
// general refusal, and take_message works after it. A slot tool books nothing.
func TestRecordLeadIsNotToldThereIsNoCallBackWhereTheCallOffersAPerson(t *testing.T) {
	t.Parallel()
	const general = "the tool record_lead is not available in the current phase"
	seeded, err := os.ReadFile("../seed/flows/campaign_lead_followup.json")
	if err != nil {
		t.Fatal(err)
	}
	withTools := func(talk, later string) string {
		return `{"id": "both", "specVersion": "v2", "entry": "both", "initialNode": "talk", "global": {"persona": "You call people."},
			"tools": {"book": {"description": "Book a call back.", "http": {"method": "POST", "path": "/book"}},
				"note": {"kind": "slot", "slot": "note", "description": "What they said."}},
			"nodes": {"talk": {"instruction": "Talk.", "tools": [` + talk + `],
				"transitions": [{"on": "NO_INPUT", "target": "later"}]},
				"later": {"instruction": "Later.", "tools": [` + later + `]}}}`
	}
	for name, c := range map[string]struct {
		flowJSON  string
		isGeneral bool
	}{
		"take_message here":           {withTools(`"hangup", "take_message"`, `"hangup"`), true},
		"take_message in a later one": {withTools(`"hangup"`, `"take_message"`), true},
		"transfer_to_agent later":     {withTools(`"hangup"`, `"transfer_to_agent"`), true},
		"an HTTP tool here":           {withTools(`"hangup", "book"`, `"hangup"`), true},
		"an HTTP tool later":          {withTools(`"hangup"`, `"book"`), true},
		"control: a slot tool":        {withTools(`"hangup", "note"`, `"hangup"`), false},
		"control: the seeded flow":    {string(seeded), false},
	} {
		for _, lang := range []string{LangEN, LangZH} {
			r, _ := declaredLeadRuntime(t, &fakeActions{}, false, c.flowJSON, lang, nil)
			output, _ := r.Dispatch(t.Context(), ToolRecordLead, `{"intent":"HIGH"}`)
			got := decodeOutput(t, output)
			if got["ok"] != "0" || (got["error"] == general) != c.isGeneral || (got["hint"] != nil) != c.isGeneral {
				t.Errorf("%s, %s: %s, want the general refusal: %v", name, lang, output, c.isGeneral)
			}
			if name == "take_message here" {
				dispatchOK(t, r, ToolTakeMessage, `{"message":"call me back"}`)
			}
		}
	}
}
