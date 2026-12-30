// SPDX-License-Identifier: Apache-2.0

package flowsim

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
)

func failingBackends() (*flow.Backend, func()) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	return flow.NewBackend(server.URL), server.Close
}

// A backend that fails the lookup at the start (global.onStart, #84) leaves the
// seed flow's caller with its ordinary greeting, in both languages, and with a
// flow that can look again.
func TestTheSeedFlowsGreetingSurvivesAFailedLookup(t *testing.T) {
	file, err := ParseScenarios([]byte(`{"scenarios":[
	 {"name":"en","lang":"en","caller":"91234567","steps":[
	   {"say":"Hello?","expect":{"phase":"welcome","announce":"Welcome to the StarCom field-service hotline.",
	     "slots":{"appt_lookup.ok":"0","appt_lookup.calls":1}}},
	   {"call":"appt_lookup","expect":{"phase":"welcome","isOk":false}}],
	  "expect":{"path":["welcome"],"toolsRun":["appt_lookup","appt_lookup"]}},
	 {"name":"zh","lang":"zh","caller":"91234567","steps":[
	   {"say":"喂?","expect":{"phase":"welcome","announce":"星讯上门服务热线,语音助手为您服务。",
	     "slots":{"appt_lookup.ok":"0","appt_lookup.calls":1}}}],
	  "expect":{"path":["welcome"]}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range Run(context.Background(), fieldService(t), failingBackends, file.Scenarios) {
		if !r.Passed() {
			t.Errorf("%s: %s", r.Scenario, r.Failure)
		}
	}
}

// Tier 2 opens with the line of the phase the lookup moved the call to, and a
// lookup that ends the call without one asks no model to greet.
func TestAModelRunOpensAfterTheLookup(t *testing.T) {
	bot := queue(tool("hangup", `{"reason":"CALLER_GOODBYE"}`))
	sc := scenarioOf(t, `{"name":"known","lang":"en","caller":"91234567","callerPersona":{"goal":"check the visit"},
		"model":{"visits":["manage"]}}`)
	reports := RunModel(context.Background(), fieldService(t), MockBackends(),
		ModelConfig{Bot: bot, Caller: queue(text("hi")), Runs: 1, MaxCallerTurns: 1}, []Scenario{sc})
	if reports[0].Passed != 1 {
		t.Fatalf("the run failed: %+v", reports[0].Runs)
	}
	first := bot.requests[0]
	if !slices.ContainsFunc(first.Messages, func(m ChatMessage) bool {
		return m.Role == "assistant" && strings.Contains(m.Content, "StarCom X1 phone screen repair")
	}) {
		t.Errorf("the model was not shown the opening the lookup chose: %+v", first.Messages)
	}

	spec, err := flow.Load([]byte(`{"id":"gone","specVersion":"v2","initialNode":"welcome",
		"global":{"persona":"p","onStart":"appt_lookup"},
		"tools":{"appt_lookup":{"description":"d","http":{"path":"/api/appt/get",
			"body":{"phone":"{slots.caller}"},"result":{"found":"data.found"}}}},
		"nodes":{"welcome":{"announce":"Hello.","instruction":"Help.","tools":[],"transitions":[
			{"on":"TOOL_RESULT","tool":"appt_lookup","target":"over"}]},
			"over":{"instruction":"Say nothing.","tools":[],"isTerminal":true}}}`))
	if err != nil {
		t.Fatal(err)
	}
	silent := &fakeChat{answer: func(int, ChatRequest) (ChatResponse, error) { return text("Hello!"), nil }}
	sc = scenarioOf(t, `{"name":"over","caller":"13600001111","callerPersona":{"goal":"anything"},"model":{"phase":"over"}}`)
	reports = RunModel(context.Background(), spec, MockBackends(),
		ModelConfig{Bot: silent, Caller: queue(text("hi")), Runs: 1, MaxCallerTurns: 1}, []Scenario{sc})
	if reports[0].Passed != 1 {
		t.Errorf("the run failed: %+v", reports[0].Runs)
	}
	if n := len(silent.requests); n != 0 {
		t.Errorf("the bot's model was asked %d times on a call that ended in silence", n)
	}
}
