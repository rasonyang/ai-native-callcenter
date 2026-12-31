// SPDX-License-Identifier: Apache-2.0

package campaign

import (
	"slices"
	"testing"
	"time"
)

// Every instant of a day is in it, and in no other, whatever the zone's clock
// does at midnight.
func TestADayOfAReportStartsAtItsFirstInstant(t *testing.T) {
	for _, tc := range []struct {
		name, zone string
		from, to   string
		want       []string
	}{
		{"a day of 23 hours", "America/New_York", "2026-03-07T05:00:00Z", "2026-03-10T04:00:00Z",
			[]string{"2026-03-07T05:00:00Z", "2026-03-08T05:00:00Z", "2026-03-09T04:00:00Z"}},
		{"a day whose midnight is skipped starts at one", "Africa/Cairo", "2026-04-22T22:00:00Z", "2026-04-25T21:00:00Z",
			[]string{"2026-04-22T22:00:00Z", "2026-04-23T22:00:00Z", "2026-04-24T21:00:00Z"}},
		{"a day with two midnights starts at the first", "America/Havana", "2025-11-01T04:00:00Z", "2025-11-04T05:00:00Z",
			[]string{"2025-11-01T04:00:00Z", "2025-11-02T04:00:00Z", "2025-11-03T05:00:00Z"}},
		{"a window inside one day", "Asia/Kolkata", "2026-11-01T20:00:00Z", "2026-11-01T21:00:00Z",
			[]string{"2026-11-01T18:30:00Z"}},
		{"a window that ends just after midnight", "Asia/Kolkata", "2026-11-01T18:30:00Z", "2026-11-02T18:30:01Z",
			[]string{"2026-11-01T18:30:00Z", "2026-11-02T18:30:00Z"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			zone, err := time.LoadLocation(tc.zone)
			if err != nil {
				t.Fatal(err)
			}
			from, err := time.Parse(time.RFC3339, tc.from)
			if err != nil {
				t.Fatal(err)
			}
			to, err := time.Parse(time.RFC3339, tc.to)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, start := range (ReportFilter{From: &from, To: &to, Zone: zone}).DayStarts() {
				got = append(got, start.UTC().Format(time.RFC3339))
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("days start at %v, want %v", got, tc.want)
			}
		})
	}
}
