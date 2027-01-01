// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/config"
)

func TestTheAgentsOwnDayDefaultsToTodayInTheDeploymentsZone(t *testing.T) {
	zone, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	// 00:30 on 31 December in Shanghai: still the 30th in UTC.
	now := time.Date(2026, 12, 30, 16, 30, 0, 0, time.UTC)
	srv := &Server{cfg: config.Config{TimeZone: zone}, now: func() time.Time { return now }}

	from, to := srv.agentDayWindow(nil, nil)
	wantFrom := time.Date(2026, 12, 30, 16, 0, 0, 0, time.UTC)
	if !from.Equal(wantFrom) {
		t.Errorf("from = %s, want midnight in Asia/Shanghai (%s)", from, wantFrom)
	}
	if !to.Equal(now) {
		t.Errorf("to = %s, want now (%s)", to, now)
	}

	// A given bound is used as it is.
	explicitFrom := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	explicitTo := time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)
	from, to = srv.agentDayWindow(&explicitFrom, &explicitTo)
	if !from.Equal(explicitFrom) || !to.Equal(explicitTo) {
		t.Errorf("given window = %s..%s, want %s..%s", from, to, explicitFrom, explicitTo)
	}
}
