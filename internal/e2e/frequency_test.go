// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"strings"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/phonenum"
)

func TestHoldCheck(t *testing.T) {
	touch := time.Date(2026, 11, 16, 10, 0, 0, 0, time.UTC)
	window := 24 * time.Hour
	at := func(d time.Duration) *time.Time { v := touch.Add(window + d); return &v }
	for _, tc := range []struct {
		name    string
		got     *time.Time
		wantErr string
	}{
		{"exact", at(0), ""},
		{"within slack", at(1500 * time.Millisecond), ""},
		{"early", at(-5 * time.Second), "off by"},
		{"late", at(time.Minute), "off by"},
		{"absent", nil, "absent"},
	} {
		err := HoldCheck(tc.got, touch, window, 2*time.Second)
		if tc.wantErr == "" && err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
		if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
			t.Errorf("%s: got %v, want %q", tc.name, err, tc.wantErr)
		}
	}
}

func TestFrequencyScenarioCoversTheCases(t *testing.T) {
	forEachForm(t, func(t *testing.T, form phonenum.DialForm) {
		if err := CheckScenarioCoversCases(loadScenarioFor(t, form), []Region{FrequencyRegion}, FrequencyCases, form); err != nil {
			t.Error(err)
		}
	})
}

// The N3 step (#593): C's first WAITING_FREQUENCY read must name D's touch
// plus the window, never C's own retry time, which is what the dialer
// reported before the fix.
func TestAssessFrequencyGap(t *testing.T) {
	window := 24 * time.Hour
	ownEnd := time.Date(2026, 12, 8, 10, 0, 5, 0, time.UTC)
	touch := ownEnd.Add(20 * time.Second)
	release := touch.Add(window)
	ownRetry := ownEnd.Add(FrequencyGapRetrySec * time.Second)
	busy, answered := api.CampaignOutcomeBUSY, api.CampaignOutcomeANSWERED
	waiting := api.CampaignActivityWAITINGFREQUENCY
	observe := func(nextDialAt, nextAttemptAt time.Time) frequencyGapObservation {
		return frequencyGapObservation{
			Window: window,
			Own: api.CampaignAttempt{State: attemptFinished, Outcome: &busy, IsTouched: true,
				StartedAt: ownEnd.Add(-time.Second), FinishedAt: &ownEnd},
			Touch: api.CampaignAttempt{State: attemptFinished, Outcome: &answered, IsTouched: true, IsTestNumber: true,
				StartedAt: touch, FinishedAt: ptr(touch.Add(4 * time.Second))},
			Held: api.Campaign{Status: api.CampaignStatusRUNNING, Activity: &waiting, NextDialAt: &nextDialAt},
			Contact: api.CampaignContact{Status: api.CampaignContactStatusACTIVE, Attempts: 1,
				NextAttemptAt: &nextAttemptAt, FrequencyHoldEndsAt: ptr(release)},
			OwnAttempts: 1, Invites: 2,
		}
	}

	if got := assessFrequencyGap(observe(release, release)); len(got.Failures) != 0 {
		t.Errorf("the release reported from the first read fails: %v", got.Failures)
	}

	// Before #593 the first read carried C's own retry time and the contact
	// was still due then.
	got := assessFrequencyGap(observe(ownRetry, ownRetry))
	want := []string{"C's nextDialAt at its first WAITING_FREQUENCY read is D's N3 start + window", "C's N3 contact's nextAttemptAt is D's N3 start + window"}
	if len(got.Failures) != len(want) {
		t.Fatalf("failures %v, want the %d about nextDialAt and nextAttemptAt", got.Failures, len(want))
	}
	for i, w := range want {
		if !strings.HasPrefix(got.Failures[i], w) || !strings.Contains(got.Failures[i], "off by") {
			t.Errorf("failure %d is %q, want it to start %q and say how far off", i, got.Failures[i], w)
		}
	}

	// A step that went wrong before the read is not taken for a pass.
	o := observe(release, release)
	o.Touch.IsTestNumber, o.Invites = false, 3
	if got := assessFrequencyGap(o); len(got.Failures) != 2 {
		t.Errorf("failures %v, want D's attempt not flagged and the third INVITE", got.Failures)
	}
}
