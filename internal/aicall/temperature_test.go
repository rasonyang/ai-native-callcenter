// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

func TestTemperatureWarningMatchesProviderSupport(t *testing.T) {
	for _, tc := range []struct {
		profile   provider.Profile
		isIgnored bool
	}{
		{provider.GeminiProfile(), false},
		{provider.QwenProfile(), false},
		{provider.OpenAIProfile(), true},
		{provider.GrokProfile(), true},
		{provider.GatewayProfile(), true},
		{provider.DoubaoProfile(), true},
	} {
		t.Run(tc.profile.Name, func(t *testing.T) {
			for _, temperature := range []float64{0, 0.4, 1.9} {
				t.Run(strconv.FormatFloat(temperature, 'f', -1, 64), func(t *testing.T) {
					// The warning is process-wide; each case starts a fresh process's
					// allowance. These cases must not run in parallel.
					ignoredTemperatureOnce = sync.Once{}
					t.Cleanup(func() { ignoredTemperatureOnce = sync.Once{} })
					var logs strings.Builder
					log := slog.New(slog.NewTextHandler(&logs, nil))
					warnIgnoredTemperature(nil, tc.profile, log)
					if logs.Len() != 0 {
						t.Fatalf("an unset temperature logged a warning: %s", logs.String())
					}

					source := strings.Replace(driveFlow, `"global": {`,
						`"global": {"temperature": `+strconv.FormatFloat(temperature, 'f', -1, 64)+`,`, 1)
					spec, err := flow.Load([]byte(source))
					if err != nil {
						t.Fatal(err)
					}
					for range 2 {
						warnIgnoredTemperature(spec.Global.Temperature, tc.profile, log)
					}
					want := 0
					if tc.isIgnored {
						want = 1
					}
					if got := strings.Count(logs.String(), "flow sets global.temperature but this provider has no such setting; it is ignored"); got != want {
						t.Fatalf("warnings = %d, want %d: %s", got, want, logs.String())
					}
					if tc.isIgnored && (!strings.Contains(logs.String(), "level=WARN") ||
						!strings.Contains(logs.String(), "provider="+tc.profile.Name)) {
						t.Errorf("warning lost its level or provider: %s", logs.String())
					}
				})
			}
		})
	}
}
