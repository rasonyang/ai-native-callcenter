// SPDX-License-Identifier: Apache-2.0

package flowsim

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestResolveLiveRefusesWithoutTheSwitchOrAKey(t *testing.T) {
	if _, err := ResolveLive(env(map[string]string{"ALIYUN_API_KEY": "k"}), "", "", ""); err == nil || !strings.Contains(err.Error(), EnvLive) {
		t.Errorf("without %s: err = %v", EnvLive, err)
	}
	if _, err := ResolveLive(env(map[string]string{EnvLive: "1"}), "", "", ""); err == nil || !strings.Contains(err.Error(), "ALIYUN_API_KEY") {
		t.Errorf("without a key: err = %v", err)
	}
	if _, err := ResolveLive(env(map[string]string{EnvLive: "true", "ALIYUN_API_KEY": "k"}), "", "", ""); err == nil {
		t.Error("only 1 switches it on")
	}
}

func TestResolveLiveEndpointAndModels(t *testing.T) {
	base := map[string]string{EnvLive: "1", "ALIYUN_API_KEY": "k"}
	with := func(extra map[string]string) map[string]string {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	tests := []struct {
		name     string
		env      map[string]string
		flag     string
		wantBase string
		wantErr  bool
	}{
		{name: "qwen profile host", env: base,
			wantBase: "https://dashscope.aliyuncs.com/compatible-mode/v1"},
		{name: "provider endpoint on dashscope", env: with(map[string]string{"AICC_PROVIDER_ENDPOINT": "wss://dashscope-intl.aliyuncs.com/api-ws/v1/realtime"}),
			wantBase: "https://dashscope-intl.aliyuncs.com/compatible-mode/v1"},
		{name: "provider endpoint elsewhere is ignored", env: with(map[string]string{"AICC_PROVIDER_ENDPOINT": "wss://api.openai.com/v1/realtime"}),
			wantBase: "https://dashscope.aliyuncs.com/compatible-mode/v1"},
		// A workspace deployment is a <workspace>.<region>.maas.aliyuncs.com
		// host, which carries no "dashscope" in it. Matching on that word alone
		// sent the run to the public host without saying so (#1251).
		{name: "provider endpoint on a workspace host", env: with(map[string]string{"AICC_PROVIDER_ENDPOINT": "wss://ws-abc123.cn-beijing.maas.aliyuncs.com/api-ws/v1/realtime"}),
			wantBase: "https://ws-abc123.cn-beijing.maas.aliyuncs.com/compatible-mode/v1"},
		// The match is on the endpoint's name, not on its parsed host, so an
		// endpoint that names a DashScope host without a scheme still reaches
		// chatBase and fails there, instead of silently falling back.
		{name: "provider endpoint on dashscope without a scheme", env: with(map[string]string{"AICC_PROVIDER_ENDPOINT": "dashscope-intl.aliyuncs.com/api-ws/v1/realtime"}),
			wantErr: true},
		{name: "provider endpoint on a dashscope proxy", env: with(map[string]string{"AICC_PROVIDER_ENDPOINT": "wss://dashscope.proxy.example.net/api-ws/v1/realtime"}),
			wantBase: "https://dashscope.proxy.example.net/compatible-mode/v1"},
		// Another Aliyun host is another provider: a self-hosted pai-eas engine
		// is not Qwen, so the run keeps the qwen profile's host.
		{name: "provider endpoint on another aliyun host is ignored", env: with(map[string]string{"AICC_PROVIDER_ENDPOINT": "wss://123.cn-hangzhou.pai-eas.aliyuncs.com/v1/realtime"}),
			wantBase: "https://dashscope.aliyuncs.com/compatible-mode/v1"},
		{name: "env override", env: with(map[string]string{EnvEndpoint: "https://example.test/x/v1"}),
			wantBase: "https://example.test/x/v1"},
		{name: "flag beats env", env: with(map[string]string{EnvEndpoint: "https://example.test/x/v1"}), flag: "http://127.0.0.1:9/v1",
			wantBase: "http://127.0.0.1:9/v1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ResolveLive(env(tt.env), tt.flag, "", "")
			if tt.wantErr {
				if err == nil {
					t.Fatalf("base = %q, want an error", got.BaseURL)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.BaseURL != tt.wantBase {
				t.Errorf("base = %q, want %q", got.BaseURL, tt.wantBase)
			}
			if got.BotModel != DefaultBotModel || got.CallerModel != DefaultCallerModel || got.APIKey != "k" {
				t.Errorf("defaults = %+v", got)
			}
		})
	}

	got, err := ResolveLive(env(with(map[string]string{EnvBotModel: "bot-env", EnvCallerModel: "caller-env"})), "", "bot-flag", "")
	if err != nil || got.BotModel != "bot-flag" || got.CallerModel != "caller-env" {
		t.Errorf("models = %+v, %v", got, err)
	}

	// The default caller is a model that answers, not the "qwen-turbo" alias,
	// which returns 404 model_not_found on some accounts and hosts and stopped
	// every tier 2 run at its first request (#1251).
	def, err := ResolveLive(env(base), "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if def.CallerModel == "qwen-turbo" {
		t.Error("the default caller is qwen-turbo, which does not resolve on every account")
	}
	if def.CallerModel == "" {
		t.Error("the default caller is empty")
	}
}

// Every seed flow has a tier 2 scenario, so a sweep covers all of them.
func TestEverySeedFlowHasAModelScenario(t *testing.T) {
	files, _ := filepath.Glob(filepath.Join(seedScenarios, "*.json"))
	if len(files) == 0 {
		t.Fatal("no scenario files")
	}
	for _, f := range files {
		file, err := LoadScenarios(f)
		if err != nil {
			t.Fatal(err)
		}
		var n int
		for _, s := range file.Scenarios {
			if s.CallerPersona != nil {
				n++
			}
		}
		if n == 0 {
			t.Errorf("%s has no scenario with a callerPersona", filepath.Base(f))
		}
	}
}

// TestLiveSeedScenarios is the opt-in real run, like the live provider tests:
// it spends money on the Qwen chat API and runs only with AICC_LIVE_FLOWSIM=1
// and ALIYUN_API_KEY, and needs -count=1 so Go does not serve a cached pass.
//
//	AICC_LIVE_FLOWSIM=1 go test -count=1 -run Live -v ./internal/flowsim/
func TestLiveSeedScenarios(t *testing.T) {
	if os.Getenv(EnvLive) != "1" {
		t.Skipf("set %s=1 to run model-driven scenarios (spends money)", EnvLive)
	}
	live, err := ResolveLive(os.Getenv, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	backend := MockBackends()
	budget, cfg := live.Chats(300, 1_000_000)
	cfg.Runs, cfg.MaxCallerTurns = 1, DefaultCallerTurns

	files, _ := filepath.Glob(filepath.Join(seedFlows, "*.json"))
	for _, flowFile := range files {
		stem := strings.TrimSuffix(filepath.Base(flowFile), ".json")
		data, err := os.ReadFile(flowFile)
		if err != nil {
			t.Fatal(err)
		}
		spec, err := flow.Load(data)
		if err != nil {
			t.Fatal(err)
		}
		scenarios, err := LoadScenarios(filepath.Join(seedScenarios, stem+".json"))
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range RunModel(context.Background(), spec, backend, cfg, scenarios.Scenarios) {
			var out strings.Builder
			WriteModel(&out, stem, []ModelReport{r}, false)
			t.Log("\n" + out.String())
			if !r.Succeeded() {
				t.Errorf("%s / %s: %d of %d runs passed", stem, r.Scenario, r.Passed, len(r.Runs))
			}
		}
	}
	calls, tokens := budget.Usage()
	t.Logf("spent %d model requests, %d tokens", calls, tokens)
}
