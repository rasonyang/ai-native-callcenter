// SPDX-License-Identifier: Apache-2.0

//go:build e2e

// The call assistant that plays the customer, issue #743
// (internal/e2e/assistant.go). `make e2e-assistant` runs it against an
// environment that is up.

package e2e

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAssistant(t *testing.T) {
	cfg := CampaignConfig{
		API: *flagAPI, ReadyURL: *flagReady, CalleeSim: *flagCalleeSim, MockProvider: *flagMockProvider,
		MetricsURL: *flagMetrics, ESLAddr: *flagESL, ESLPassword: os.Getenv("ESL_PASSWORD"),
		ComposeConfig: *flagCompose, ScenarioFile: *flagScenario, ProviderScenarioFile: *flagProviderScn, FlowFile: *flagFlow,
		Username: *flagUsername, Password: os.Getenv("E2E_PASSWORD"),
		OutDir: *flagOut, Wait: *flagWait,
	}
	for name, v := range map[string]string{
		"-e2e.api": cfg.API, "-e2e.ready": cfg.ReadyURL, "-e2e.calleesim": cfg.CalleeSim, "-e2e.mockprovider": cfg.MockProvider,
		"-e2e.metrics": cfg.MetricsURL, "-e2e.provider-scenario": cfg.ProviderScenarioFile,
		"-e2e.esl": cfg.ESLAddr, "-e2e.compose-config": cfg.ComposeConfig, "-e2e.scenario": cfg.ScenarioFile,
		"-e2e.flow": cfg.FlowFile, "-e2e.username": cfg.Username, "-e2e.out": cfg.OutDir,
		"ESL_PASSWORD": cfg.ESLPassword, "E2E_PASSWORD": cfg.Password,
	} {
		if v == "" {
			t.Fatalf("%s is required; run make e2e-assistant", name)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rep, err := RunAssistant(ctx, cfg)
	if rep == nil {
		t.Fatalf("the run did not start: %v", err)
	}
	t.Logf("timeline:\n  %s", strings.Join(rep.Timeline, "\n  "))
	for _, m := range rep.Calls {
		t.Logf("%s: call length %.1f s from the answer (monotonic), ended by %s; attempt's lead %s, read during the call: %s",
			m.Case, m.AnswerToEndMs/1000, m.EndedBy, orNone(m.FinalLead), leadsText(m.LeadsSeen))
	}
	for _, c := range rep.Checks.Checks {
		t.Logf("check: %s", c)
	}
	for _, fl := range rep.Checks.Failures {
		t.Error(fl)
	}
	if err != nil {
		for _, fl := range rep.Failures {
			if strings.HasPrefix(fl, runIncomplete) {
				t.Error(fl)
			}
		}
		t.Fatalf("%d failure(s); the report is %s", len(rep.Failures), filepath.Join(cfg.OutDir, "report.json"))
	}
}
