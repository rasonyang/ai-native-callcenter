// SPDX-License-Identifier: Apache-2.0

//go:build e2e

// The queue cases of #985 (internal/e2e/multiqueues.go). e2e.sh multi-queues
// runs this on the two-instance overlay.

package e2e

import (
	"context"
	"flag"
	"os"
	"testing"
)

var (
	queuesESL1 = flag.String("e2e.esl1", "", "first switch's event socket")
	queuesESL2 = flag.String("e2e.esl2", "", "second switch's event socket")
)

func TestMultiQueues(t *testing.T) {
	cfg := MultiQueuesConfig{
		API: *flagAPI, API2: *multiAPI2, ReadyURL: *flagReady, ReadyURL2: *multiReady2,
		Switch1ESL: *queuesESL1, Switch2ESL: *queuesESL2, ESLPassword: os.Getenv("ESL_PASSWORD"),
		ComposeConfig: *flagCompose, Username: *flagUsername, Password: os.Getenv("E2E_PASSWORD"),
		OutDir: *flagOut, Wait: *flagWait,
	}
	for name, value := range map[string]string{
		"-e2e.api": cfg.API, "-e2e.api2": cfg.API2, "-e2e.ready": cfg.ReadyURL, "-e2e.ready2": cfg.ReadyURL2,
		"-e2e.esl1": cfg.Switch1ESL, "-e2e.esl2": cfg.Switch2ESL, "-e2e.compose-config": cfg.ComposeConfig,
		"-e2e.username": cfg.Username, "-e2e.out": cfg.OutDir,
		"ESL_PASSWORD": cfg.ESLPassword, "E2E_PASSWORD": cfg.Password,
	} {
		if value == "" {
			t.Fatalf("%s is required; run make e2e-multi-queues", name)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := RunMultiQueues(ctx, cfg); err != nil {
		t.Fatalf("multi-queues: %v", err)
	}
}
