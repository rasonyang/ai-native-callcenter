// SPDX-License-Identifier: Apache-2.0

//go:build e2e

package e2e

import (
	"context"
	"flag"
	"os"
	"testing"
	"time"
)

var (
	multiCase       = flag.String("e2e.case", "", "which multi-campaign case to run (two-campaigns, move, crash-restarted, crash-not-restarted, breaker, turning-ids-on)")
	multiAPI2       = flag.String("e2e.api2", "", "second application REST base")
	multiReady2     = flag.String("e2e.ready2", "", "second application readiness URL")
	multiMetrics2   = flag.String("e2e.metrics2", "", "second application metrics exposition")
	multiSwitch1IP  = flag.String("e2e.switch1-ip", "", "first switch IP, the simulator's remoteAddr for its INVITEs")
	multiSwitch2IP  = flag.String("e2e.switch2-ip", "", "second switch IP")
	multiSafetyScan = flag.Duration("e2e.safety-scan", 60*time.Second, "the dialer SafetyScan period")
	multiSinceUnix  = flag.Int64("e2e.since-unix", 0, "simulator restart time: the report must start at or after this")
)

func TestMultiCampaign(t *testing.T) {
	cfg := MultiCampaignConfig{
		Case: *multiCase, API: *flagAPI, API2: *multiAPI2,
		ReadyURL: *flagReady, ReadyURL2: *multiReady2,
		MetricsURL: *flagMetrics, MetricsURL2: *multiMetrics2,
		CalleeSim: *flagCalleeSim, MockProvider: *flagMockProvider,
		ComposeConfig: *flagCompose, ScenarioFile: *flagScenario, FlowFile: *flagFlow,
		Username: *flagUsername, Password: os.Getenv("E2E_PASSWORD"),
		Switch1IP: *multiSwitch1IP, Switch2IP: *multiSwitch2IP,
		OutDir: *flagOut, Wait: *flagWait, SafetyScan: *multiSafetyScan, SinceUnix: *multiSinceUnix,
	}
	for name, value := range map[string]string{
		"-e2e.case": cfg.Case, "-e2e.api": cfg.API, "-e2e.api2": cfg.API2,
		"-e2e.ready": cfg.ReadyURL, "-e2e.ready2": cfg.ReadyURL2,
		"-e2e.metrics": cfg.MetricsURL, "-e2e.metrics2": cfg.MetricsURL2,
		"-e2e.calleesim": cfg.CalleeSim, "-e2e.mockprovider": cfg.MockProvider,
		"-e2e.compose-config": cfg.ComposeConfig, "-e2e.scenario": cfg.ScenarioFile,
		"-e2e.flow": cfg.FlowFile, "-e2e.username": cfg.Username, "-e2e.out": cfg.OutDir,
		"-e2e.switch1-ip": cfg.Switch1IP, "-e2e.switch2-ip": cfg.Switch2IP,
		"E2E_PASSWORD": cfg.Password,
	} {
		if value == "" {
			t.Fatalf("%s is required; run make e2e-multi-campaign", name)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := RunMultiCampaign(ctx, cfg); err != nil {
		t.Fatalf("multi-campaign %s: %v", cfg.Case, err)
	}
}
