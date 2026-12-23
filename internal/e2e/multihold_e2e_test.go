// SPDX-License-Identifier: Apache-2.0

//go:build e2e

// The cases of #980 (internal/e2e/multihold.go). e2e.sh multi-hold runs this
// on the two-instance overlay.

package e2e

import (
	"context"
	"os"
	"testing"
)

func TestMultiHold(t *testing.T) {
	cfg := MultiQueuesConfig{
		API: *flagAPI, ReadyURL: *flagReady,
		Switch1ESL: *flagESL, Switch2ESL: *waitingESL2, ESLPassword: os.Getenv("ESL_PASSWORD"),
		ComposeConfig: *flagCompose, Username: *flagUsername, Password: os.Getenv("E2E_PASSWORD"),
		OutDir: *flagOut, Wait: *flagWait,
	}
	for name, value := range map[string]string{
		"-e2e.api": cfg.API, "-e2e.ready": cfg.ReadyURL,
		"-e2e.esl": cfg.Switch1ESL, "-e2e.esl2": cfg.Switch2ESL, "-e2e.compose-config": cfg.ComposeConfig,
		"-e2e.username": cfg.Username, "-e2e.out": cfg.OutDir,
		"ESL_PASSWORD": cfg.ESLPassword, "E2E_PASSWORD": cfg.Password,
	} {
		if value == "" {
			t.Fatalf("%s is required; run make e2e-multi-hold", name)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := RunMultiHold(ctx, cfg); err != nil {
		t.Fatalf("multi-hold: %v", err)
	}
}
