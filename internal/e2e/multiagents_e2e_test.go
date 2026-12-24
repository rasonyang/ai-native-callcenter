// SPDX-License-Identifier: Apache-2.0

//go:build e2e

// The agent cases of #983 (internal/e2e/multiagents.go). e2e.sh multi-agents
// runs this on the two-instance overlay.

package e2e

import (
	"context"
	"os"
	"testing"
)

func TestMultiAgents(t *testing.T) {
	cfg := MultiAgentsConfig{
		API: *flagAPI, API2: *multiAPI2, ReadyURL: *flagReady, ReadyURL2: *multiReady2,
		ESL: *flagESL, ESL2: *waitingESL2, ESLPassword: os.Getenv("ESL_PASSWORD"),
		ComposeConfig: *flagCompose, Username: *flagUsername, Password: os.Getenv("E2E_PASSWORD"),
		OutDir: *flagOut, Wait: *flagWait,
	}
	for name, value := range map[string]string{
		"-e2e.api": cfg.API, "-e2e.api2": cfg.API2, "-e2e.ready": cfg.ReadyURL, "-e2e.ready2": cfg.ReadyURL2,
		"-e2e.esl": cfg.ESL, "-e2e.esl2": cfg.ESL2, "-e2e.compose-config": cfg.ComposeConfig,
		"-e2e.username": cfg.Username, "-e2e.out": cfg.OutDir,
		"ESL_PASSWORD": cfg.ESLPassword, "E2E_PASSWORD": cfg.Password,
	} {
		if value == "" {
			t.Fatalf("%s is required; run make e2e-multi-agents", name)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := RunMultiAgents(ctx, cfg); err != nil {
		t.Fatalf("multi-agents: %v", err)
	}
}
