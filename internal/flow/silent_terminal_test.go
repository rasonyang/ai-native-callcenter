// SPDX-License-Identifier: Apache-2.0

package flow

import (
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"
)

// silentTerminalFlow moves on a slot tool into one of four terminal phases:
// one with a line, one without, one whose line renders empty because the slot
// it quotes was never recorded on this call, and one whose line renders to
// white space alone for the same reason.
const silentTerminalFlow = `{
	"id": "silent-terminal",
	"specVersion": "v2",
	"initialNode": "offer",
	"global": {"persona": "You call customers."},
	"tools": {
		"route": {"kind": "slot", "slot": "route", "description": "Route the call.",
			"enum": ["said", "silent", "empty", "blank"]},
		"note": {"kind": "slot", "slot": "note", "description": "Note something."},
		"other": {"kind": "slot", "slot": "other", "description": "Note something else."}
	},
	"nodes": {
		"offer": {"instruction": "Make the offer.", "tools": ["route", "note", "other"],
			"transitions": [
				{"on": "TOOL_RESULT", "tool": "route", "condition": {"slot": "route", "op": "EQ", "value": "said"}, "target": "said"},
				{"on": "TOOL_RESULT", "tool": "route", "condition": {"slot": "route", "op": "EQ", "value": "silent"}, "target": "silent"},
				{"on": "TOOL_RESULT", "tool": "route", "condition": {"slot": "route", "op": "EQ", "value": "empty"}, "target": "empty"},
				{"on": "TOOL_RESULT", "tool": "route", "condition": {"slot": "route", "op": "EQ", "value": "blank"}, "target": "blank"}
			]},
		"said": {"instruction": "Say goodbye.", "announce": {"en": "Goodbye.", "zh": "再见。"},
			"tools": [], "isTerminal": true},
		"silent": {"instruction": "Say nothing and call no tool.", "tools": [], "isTerminal": true},
		"empty": {"instruction": "Say nothing.", "announce": "{slots.note}", "tools": [], "isTerminal": true},
		"blank": {"instruction": "Say nothing.", "announce": {"en": " {slots.note} {slots.other}\n", "zh": "{slots.note}　{slots.other}"},
			"tools": [], "isTerminal": true}
	}
}`

func silentTerminalRuntime(t *testing.T, lang string) *Runtime {
	t.Helper()
	spec, err := Load([]byte(silentTerminalFlow))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return NewRuntime(NewEngine(spec, lang, nil, log), &fakeActions{}, NewBackend(""), nil, log)
}

// A terminal phase says its announce and nothing else (#739): the call is in a
// silent one when the phase is terminal and its line renders empty, or to
// white space alone, for the call's language; Announce then says "" too, so
// every test of whether a phase has a line agrees. A phase the call goes on
// from is never silent, whatever its announce.
func TestATerminalPhaseWhoseLineRendersEmptyIsSilent(t *testing.T) {
	for _, lang := range []string{LangEN, LangZH} {
		for route, want := range map[string]bool{"said": false, "silent": true, "empty": true, "blank": true} {
			r := silentTerminalRuntime(t, lang)
			if r.Engine().IsSilentTerminal() {
				t.Fatalf("%s/%s: the entry phase is silent before any move", lang, route)
			}
			if _, moved := r.Dispatch(t.Context(), "route", `{"value":"`+route+`"}`); moved != route {
				t.Fatalf("%s/%s: moved to %q", lang, route, moved)
			}
			if got := r.Engine().IsSilentTerminal(); got != want {
				t.Errorf("%s/%s: silent = %v, want %v", lang, route, got, want)
			}
			if isLine := r.Announce() != ""; isLine == want {
				t.Errorf("%s/%s: Announce() = %q, which disagrees with silent = %v", lang, route, r.Announce(), want)
			}
		}
	}
}

// The preambles handed to the output path are the labels the runtime writes,
// in every language: the hint of a move begins with the call's own.
func TestThePhasePreamblesAreTheLabelsTheRuntimeWrites(t *testing.T) {
	preambles := PhasePreambles()
	for _, lang := range []string{LangZH, LangEN} {
		r := silentTerminalRuntime(t, lang)
		output, _ := r.Dispatch(t.Context(), "route", `{"value":"silent"}`)
		var result struct {
			Hint string `json:"hint"`
		}
		if err := json.Unmarshal([]byte(output), &result); err != nil {
			t.Fatalf("%s: output %s: %v", lang, output, err)
		}
		found := false
		for _, preamble := range preambles {
			if strings.HasPrefix(result.Hint, preamble) {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: hint %q begins with none of %q", lang, result.Hint, preambles)
		}
		if !strings.HasSuffix(r.Instructions(), "Say nothing and call no tool.") {
			t.Errorf("%s: the standing instructions do not end in the phase's", lang)
		}
	}
	preambles[0] = "changed"
	if PhasePreambles()[0] == "changed" {
		t.Error("a caller changed the runtime's preambles")
	}
}

// What docs/flow-authoring.md 4.6 tells authors: a rule on transfer_to_agent
// with no condition fires on the tool's result whatever it was, a refusal (a
// closed queue) included, so a terminal phase with no line of its own reached
// that way ends the call in silence and transfers nobody. Conditioned on
// result.ok, a refusal stays in the phase and the model explains it.
func TestARuleOnATransferWithNoConditionMovesOnARefusalToo(t *testing.T) {
	const flowJSON = `{
		"id": "transfer-rule",
		"specVersion": "v2",
		"initialNode": "talk",
		"global": {"persona": "You answer the phone.", "alwaysAllowedTools": ["transfer_to_agent"],
			"transitions": [{"on": "TOOL_RESULT", "tool": "transfer_to_agent" CONDITION, "target": "handoff"}]},
		"nodes": {
			"talk": {"instruction": "Help the caller.", "tools": []},
			"handoff": {"instruction": "Say nothing.", "tools": [], "isTerminal": true}
		}
	}`
	for condition, wantMoved := range map[string]string{
		"": "handoff",
		`, "condition": {"slot": "result.ok", "op": "EQ", "value": "1"}`: "",
	} {
		spec, err := Load([]byte(strings.Replace(flowJSON, "CONDITION", condition, 1)))
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		log := slog.New(slog.NewTextHandler(io.Discard, nil))
		r := NewRuntime(NewEngine(spec, LangEN, nil, log), &fakeActions{refuseTransfer: true},
			NewBackend(""), nil, log)
		output, moved := r.Dispatch(t.Context(), ToolTransferToAgent,
			`{"queue":"support","reason":"BILLING","summary":"needs help"}`)
		if IsToolOutputOK(output) {
			t.Fatalf("condition %q: the refused transfer answered ok: %s", condition, output)
		}
		if moved != wantMoved {
			t.Errorf("condition %q: moved to %q, want %q", condition, moved, wantMoved)
		}
		if isSilent := r.Engine().IsSilentTerminal(); isSilent != (wantMoved != "") {
			t.Errorf("condition %q: silent = %v", condition, isSilent)
		}
	}
}
