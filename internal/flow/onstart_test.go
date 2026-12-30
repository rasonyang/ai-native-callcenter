// SPDX-License-Identifier: Apache-2.0

package flow

import (
	"context"
	"strings"
	"testing"
)

// onStartSpec is a flow whose global section names a tool to run at the start.
// lookup is the HTTP block of the tool "lookup"; global is added to global.
func onStartSpec(onStart, lookup, global string) string {
	return `{"id": "on-start", "specVersion": "v2", "initialNode": "welcome",
	"global": {"persona": "p", "onStart": "` + onStart + `"` + global + `},
	"tools": {
		"lookup": {"description": "d", "parameters": {"type": "object", "properties": {"id": {"type": "string"}}, "required": ["id"]},
			"http": ` + lookup + `},
		"other": {"description": "d", "http": {"path": "/other", "result": {"region": "data.region"}}},
		"note": {"kind": "slot", "slot": "topic", "description": "d"}
	},
	"nodes": {
		"welcome": {"announce": "Hello.", "instruction": "Help.", "tools": ["other", "note"],
			"transitions": [{"on": "TOOL_RESULT", "tool": "lookup", "condition": {"slot": "result.known", "op": "EQ", "value": "1"}, "target": "known"}]},
		"known": {"instruction": "Known.", "tools": []},
		"keen": {"instruction": "Keen.", "tools": [], "lead": {"intent": "HIGH"}},
		"cold": {"instruction": "Cold.", "tools": [], "lead": {"intent": "LOW"}}
	}}`
}

const plainLookup = `{"path": "/lookup", "result": {"known": "data.known"}}`

// Load refuses a lookup at the start that cannot run then, naming the field
// and what is wrong with it.
func TestLoadChecksTheLookupAtTheStart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, onStart, lookup, global, want string
	}{
		{"a tool that does not exist", "lookpu", plainLookup, "", `global.onStart names unknown tool "lookpu"`},
		{"a slot tool", "note", plainLookup, "", `global.onStart names the slot tool "note"`},
		{"a built-in", ToolHangup, plainLookup, "", `global.onStart names the built-in tool "hangup"`},
		{"an argument in the path", "lookup", `{"path": "/lookup/{args.id}"}`, "",
			`global.onStart: tool "lookup" path references {args.id}`},
		{"an argument in the query", "lookup", `{"path": "/lookup", "query": {"q": "{args.id}"}}`, "",
			`global.onStart: tool "lookup" query parameter "q" references {args.id}`},
		{"an argument in a query written in the path", "lookup", `{"path": "/lookup?q={args.id}"}`, "",
			`global.onStart: tool "lookup" query parameter "q" references {args.id}`},
		{"an argument deep in the body", "lookup", `{"path": "/lookup", "body": {"a": {"b": ["x {args.id}"]}}}`, "",
			`global.onStart: tool "lookup" body references {args.id}`},
		{"a tool with no http block", "lookup", `null`, "", `tool "lookup"`},
		{"a slot another tool writes", "lookup", `{"path": "/lookup", "body": {"r": "{slots.other.region}"}}`, "",
			`global.onStart: tool "lookup" body references {slots.other.region}, which nothing has written at the start of the call`},
		{"a slot the engine writes later", "lookup", `{"path": "/lookup", "query": {"t": "{slots.lastTool}"}}`, "",
			`references {slots.lastTool}, which nothing has written at the start of the call`},
		{"an offer in an opening that may have no line", "lookup", plainLookup, `, "isOfferInOpening": true`,
			`global.isOfferInOpening is set but global.onStart can move the call to phase "known", which has no announce`},
		{"an interest nobody has spoken for", "lookup", plainLookup,
			`, "transitions": [{"on": "TOOL_RESULT", "tool": "lookup", "target": "keen"}]`,
			`global.onStart can move the call to phase "keen", which declares a HIGH lead`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load([]byte(onStartSpec(tc.onStart, tc.lookup, tc.global)))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Load = %v, want an error containing %q", err, tc.want)
			}
		})
	}

	everything := `{"path": "/lookup/{slots.did}", "query": {"l": "{slots.language}"}, "body": {"phone": "{slots.caller}",
		"entry": "{slots.entry}", "lang": "{slots.lang}", "order": "{slots.userData.order.id}"}, "result": {"known": "data.known"}}`
	spec, err := Load([]byte(onStartSpec("lookup", everything,
		`, "transitions": [{"on": "TOOL_RESULT", "tool": "lookup", "target": "cold"}]`)))
	if err != nil {
		t.Fatalf("a lookup of what a call starts with: %v", err)
	}
	if spec.Global.OnStart != "lookup" {
		t.Errorf("OnStart = %q", spec.Global.OnStart)
	}
}

// A withheld number in the path is refused before a request is made, as any
// tool's empty path value is, and the call stays in its entry phase.
func TestTheLookupOfNoNumberInThePathIsNotMade(t *testing.T) {
	t.Parallel()
	spec, err := Load([]byte(onStartSpec("lookup", `{"path": "/lookup/{slots.caller}", "result": {"known": "data.known"}}`, "")))
	if err != nil {
		t.Fatal(err)
	}
	logs := &logCapture{}
	r := NewRuntime(NewEngine(spec, LangEN, SeedSlots("", "", "95001", nil), logs.logger()),
		&fakeActions{}, NewBackend("http://127.0.0.1:1"), nil, logs.logger())
	output, moved := r.RunOnStart(context.Background())
	if moved != "" || !strings.Contains(output, "slots.caller") || r.Engine().slots["lookup.ok"] != "0" {
		t.Errorf("output = %s, moved to %q, ok = %v", output, moved, r.Engine().slots["lookup.ok"])
	}
	if strings.Contains(logs.String(), "http tool") {
		t.Errorf("a request was made: %s", logs.String())
	}
}
