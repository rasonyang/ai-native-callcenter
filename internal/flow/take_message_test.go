// SPDX-License-Identifier: Apache-2.0

package flow

import (
	"encoding/json"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
)

const takeMessageFlow = `{
	"id": "take-message-test",
	"specVersion": "v2",
	"initialNode": "talk",
	"global": {"persona": "You answer for a service desk."},
	"nodes": {
		"talk": {"instruction": "Take the caller's message.", "tools": ["take_message"]}
	}
}`

func takeMessageRuntime(t *testing.T, lang string, actions *fakeActions) *Runtime {
	t.Helper()
	spec, err := Load([]byte(takeMessageFlow))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return NewRuntime(NewEngine(spec, lang, nil, log), actions, NewBackend(""), nil, log)
}

// take_message hands the caller's name to the application when the model gave
// one, and leaves it empty when the model did not.
func TestTakeMessageHandsTheCallersNameToTheActions(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, args string
		want       MessageRequest
	}{
		{
			"with a caller name",
			`{"message":"宽带报修，请明天回电","callerName":"张伟","callbackNumber":"13800138000"}`,
			MessageRequest{Message: "宽带报修，请明天回电", CallerName: "张伟", CallbackNumber: "13800138000"},
		},
		{
			"without a caller name",
			`{"message":"call me back"}`,
			MessageRequest{Message: "call me back"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			actions := &fakeActions{}
			r := takeMessageRuntime(t, LangEN, actions)
			output, moved := r.Dispatch(t.Context(), ToolTakeMessage, tc.args)
			if !IsToolOutputOK(output) || moved != "" {
				t.Fatalf("dispatch = %s, moved %q; want success in place", output, moved)
			}
			if len(actions.messages) != 1 || actions.messages[0] != tc.want {
				t.Errorf("messages = %+v, want one %+v", actions.messages, tc.want)
			}
		})
	}
}

// The schema offered to the model in either language has the optional
// callerName argument, and message stays the only required one.
func TestTakeMessageOffersCallerNameAsOptionalInBothLanguages(t *testing.T) {
	t.Parallel()
	for _, lang := range []string{LangEN, LangZH} {
		r := takeMessageRuntime(t, lang, &fakeActions{})
		var spec json.RawMessage
		for _, tool := range r.Tools() {
			if tool.Name == ToolTakeMessage {
				spec = tool.Parameters
			}
		}
		if spec == nil {
			t.Fatalf("%s: take_message was not offered", lang)
		}
		var schema struct {
			Properties map[string]struct {
				Type        string `json:"type"`
				Description string `json:"description"`
			} `json:"properties"`
			Required []string `json:"required"`
		}
		if err := json.Unmarshal(spec, &schema); err != nil {
			t.Fatalf("%s: take_message's parameters are not a schema: %v\n%s", lang, err, spec)
		}
		name, ok := schema.Properties["callerName"]
		if !ok || name.Type != "string" || !strings.Contains(name.Description, "never guess") {
			t.Errorf("%s: callerName = %+v, want a string that is never guessed", lang, name)
		}
		if slices.Contains(schema.Required, "callerName") || !slices.Equal(schema.Required, []string{"message"}) {
			t.Errorf("%s: required = %v, want [message]", lang, schema.Required)
		}
		if !strings.Contains(schema.Properties["message"].Description, "own arguments") {
			t.Errorf("%s: message description does not keep the name and number out: %q",
				lang, schema.Properties["message"].Description)
		}
		description := ""
		for _, tool := range r.Tools() {
			if tool.Name == ToolTakeMessage {
				description = tool.Description
			}
		}
		want := "own arguments"
		if lang == LangZH {
			want = "来电者说了自己的姓名时填入 callerName，不要写进留言"
		}
		if !strings.Contains(description, want) {
			t.Errorf("%s: take_message's description does not say where a given name goes: %q", lang, description)
		}
	}
}
