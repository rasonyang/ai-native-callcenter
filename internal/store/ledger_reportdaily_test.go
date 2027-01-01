// SPDX-License-Identifier: Apache-2.0

package store

// The daily report counts a call on the day it started in the deployment's
// zone, whatever zone the database session is in (#1216). Every row is held to
// a count made in Go from the calls themselves, with Go's own calendar.
//
// Needs a real server (AICC_TEST_DATABASE_URL).

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pressly/goose/v3"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
)

// openLedgerInZone is a ledger whose every database session runs in zone.
func openLedgerInZone(t *testing.T, zone string) *LedgerStore {
	t.Helper()
	ctx := context.Background()
	dsn := scratchDB(t)
	db := openScratch(t, dsn)
	gooseFor(t)
	if err := goose.UpContext(ctx, db, "migrations"); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("timezone", zone)
	u.RawQuery = q.Encode()
	st, err := Open(ctx, u.String(), 4)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(st.Close)
	var session string
	if err := st.Pool.QueryRow(ctx, "SHOW timezone").Scan(&session); err != nil || session != zone {
		t.Fatalf("the session runs in %q (%v), want %s", session, err, zone)
	}
	return st.Ledger()
}

// dailyCall is a call of one of the kinds the daily report counts apart.
func dailyCall(t *testing.T, l *LedgerStore, kind int, at time.Time) CDR {
	t.Helper()
	c := CDR{CallID: uuid.Must(uuid.NewV7()), StartedAt: at, EndedAt: at.Add(time.Minute), CallType: "INBOUND",
		Status: "NO_ANSWER", FromNumber: "+12015550100", ToNumber: "95099", HangupCause: "NORMAL_CLEARING", TotalSec: 60}
	switch kind % 4 {
	case 0:
		c.Status, c.AnsweredAt = "ANSWERED", at.Add(time.Second)
	case 1:
		c.Status, c.AnsweredAt, c.IsContained = "ANSWERED", at.Add(time.Second), true
	case 2:
		c.MissedReason = "ABANDONED_WAITING"
	}
	if err := l.InsertCDR(context.Background(), c); err != nil {
		t.Fatalf("insert the call at %s: %v", at, err)
	}
	return c
}

// countedByDay is what the report must say of the calls in [from, to).
func countedByDay(calls []CDR, from, to time.Time, zone *time.Location) []string {
	days := map[string]*DailyReport{}
	for _, c := range calls {
		if c.StartedAt.Before(from) || !c.StartedAt.Before(to) {
			continue
		}
		date := c.StartedAt.In(zone).Format(time.DateOnly)
		if days[date] == nil {
			days[date] = &DailyReport{}
		}
		d := days[date]
		d.TotalCalls++
		if c.Status == "ANSWERED" {
			d.AnsweredCalls++
		}
		if c.IsContained {
			d.ContainedCalls++
		}
		if c.MissedReason != "" {
			d.AbandonedCalls++
		}
	}
	out := []string{}
	for date, d := range days {
		out = append(out, dailyLine(date, *d))
	}
	slices.Sort(out)
	return out
}

func dailyLine(date string, d DailyReport) string {
	return fmt.Sprintf("%s calls %d answered %d contained %d abandoned %d",
		date, d.TotalCalls, d.AnsweredCalls, d.ContainedCalls, d.AbandonedCalls)
}

func reportedByDay(t *testing.T, l *LedgerStore, from, to time.Time, zone *time.Location) []string {
	t.Helper()
	rows, err := l.ReportDaily(context.Background(), from, to, zone)
	if err != nil {
		t.Fatalf("the daily report in %s: %v", zone, err)
	}
	out := []string{}
	for _, row := range rows {
		if _, offset := row.Day.Zone(); offset != 0 || !row.Day.Equal(row.Day.Truncate(24*time.Hour)) {
			t.Errorf("day = %s, want a date written as its midnight in UTC", row.Day)
		}
		out = append(out, dailyLine(row.Day.Format(time.DateOnly), row))
	}
	return out
}

func TestTheDailyReportCutsItsDaysInTheDeploymentsZone(t *testing.T) {
	for _, session := range []string{"UTC", "America/Los_Angeles"} {
		t.Run("a session in "+session, func(t *testing.T) {
			ctx := context.Background()
			l := openLedgerInZone(t, session)

			// The issue's four calls, alone: one day, not two halves of two.
			shanghai := mustZone(t, "Asia/Shanghai")
			day := time.Date(2026, 6, 30, 0, 0, 0, 0, shanghai)
			for i, at := range []time.Duration{30 * time.Minute, 479 * time.Minute, 481 * time.Minute, 1410 * time.Minute} {
				dailyCall(t, l, i, day.Add(at))
			}
			want := []string{"2026-06-30 calls 4 answered 2 contained 1 abandoned 1"}
			if got := reportedByDay(t, l, day, day.AddDate(0, 0, 1), shanghai); !slices.Equal(got, want) {
				t.Errorf("one local day = %q, want %q", got, want)
			}

			// US/Pacific is an older name, which the postgres:18 image's own zone
			// database does not know.
			for i, name := range []string{"Asia/Shanghai", "America/New_York", "Asia/Kolkata", "US/Pacific"} {
				zone := mustZone(t, name)
				// 40 days of its own per zone, so that no call is another's.
				first := time.Date(2026, 7, 10, 0, 0, 0, 0, zone).AddDate(0, 0, 40*i)
				var calls []CDR
				for d := range 3 {
					for _, clock := range []string{"00:00:00", "00:30:00", "07:59:00", "08:01:00", "23:59:59"} {
						at, err := time.ParseInLocation("2006-01-02 15:04:05",
							first.AddDate(0, 0, d).Format(time.DateOnly)+" "+clock, zone)
						if err != nil {
							t.Fatal(err)
						}
						for kind := range len(calls)%4 + 1 {
							calls = append(calls, dailyCall(t, l, kind, at))
						}
					}
				}
				for _, days := range []int{1, 3, 7, 30} {
					from, to := first, first.AddDate(0, 0, days)
					got, want := reportedByDay(t, l, from, to, zone), countedByDay(calls, from, to, zone)
					if !slices.Equal(got, want) || len(got) != min(days, 3) {
						t.Errorf("%s, %d days = %q, want %q", name, days, got, want)
					}
					rows, err := l.ReportDaily(ctx, from, to, zone)
					if err != nil {
						t.Fatal(err)
					}
					overview, err := l.ReportOverview(ctx, from, to, nil)
					if err != nil {
						t.Fatal(err)
					}
					sum := 0
					for _, row := range rows {
						sum += row.TotalCalls
					}
					if sum != overview.TotalCalls || sum == 0 {
						t.Errorf("%s, %d days: the rows add up to %d calls, the overview says %d", name, days, sum, overview.TotalCalls)
					}
				}
				// A window inside one day counts that day's calls in it only.
				from, to := first.Add(time.Hour), first.Add(12*time.Hour)
				if got, want := reportedByDay(t, l, from, to, zone), countedByDay(calls, from, to, zone); !slices.Equal(got, want) || len(got) != 1 {
					t.Errorf("%s, eleven hours = %q, want %q", name, got, want)
				}
			}
		})
	}
}

// A day on which the clocks change is one row, 23 or 25 hours long.
func TestTheDailyReportOverAClockChange(t *testing.T) {
	l := openLedgerInZone(t, "UTC")
	zone := mustZone(t, "America/New_York")
	for _, c := range []struct {
		day   time.Time
		hours int
	}{
		{time.Date(2026, 3, 8, 0, 0, 0, 0, zone), 23},
		{time.Date(2026, 11, 1, 0, 0, 0, 0, zone), 25},
	} {
		from, to := c.day.AddDate(0, 0, -1), c.day.AddDate(0, 0, 2)
		if got := c.day.AddDate(0, 0, 1).Sub(c.day); got != time.Duration(c.hours)*time.Hour {
			t.Fatalf("%s lasts %s, want %d hours", c.day, got, c.hours)
		}
		// A call every half hour of the three days, both 01:30s of 1 November
		// included, and one in the last second before each midnight.
		var calls []CDR
		for at := from; at.Before(to); at = at.Add(30 * time.Minute) {
			calls = append(calls, dailyCall(t, l, len(calls), at))
		}
		for d := range 3 {
			calls = append(calls, dailyCall(t, l, len(calls), c.day.AddDate(0, 0, d).Add(-time.Second)))
		}
		got, want := reportedByDay(t, l, from, to, zone), countedByDay(calls, from, to, zone)
		if !slices.Equal(got, want) || len(got) != 3 {
			t.Errorf("around %s = %q, want %q", c.day.Format(time.DateOnly), got, want)
		}
		middle, err := l.ReportDaily(context.Background(), c.day, c.day.AddDate(0, 0, 1), zone)
		if err != nil || len(middle) != 1 || middle[0].TotalCalls != 2*c.hours+1 {
			t.Errorf("%s = %+v (%v), want one row of %d calls", c.day.Format(time.DateOnly), middle, err, 2*c.hours+1)
		}
	}
}

// The days are cut between the first and the last call, so a window of any
// length is answered, and one without calls is an empty list.
func TestTheDailyReportOfAnyWindow(t *testing.T) {
	ctx := context.Background()
	l := openLedgerInZone(t, "UTC")
	zone := mustZone(t, "Asia/Shanghai")
	ancient, distant := time.Date(1, 1, 2, 0, 0, 0, 0, time.UTC), time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)
	rows, err := l.ReportDaily(ctx, ancient, distant, zone)
	if err != nil || rows == nil || len(rows) != 0 {
		t.Errorf("no calls = %v (%v), want an empty list", rows, err)
	}
	midnight := campaign.DayStart(time.Date(2026, 12, 30, 12, 0, 0, 0, zone), 0, zone)
	dailyCall(t, l, 0, midnight)
	dailyCall(t, l, 0, midnight.AddDate(0, 0, 9))
	want := []string{"2026-12-30 calls 1 answered 1 contained 0 abandoned 0", "2027-01-08 calls 1 answered 1 contained 0 abandoned 0"}
	if got := reportedByDay(t, l, ancient, distant, zone); !slices.Equal(got, want) {
		t.Errorf("the whole ledger = %q, want %q", got, want)
	}
	// The ten days between the calls are cut, not the window's 3.6 million.
	if n := testing.AllocsPerRun(1, func() {
		if _, err := l.ReportDaily(ctx, ancient, distant, zone); err != nil {
			t.Error(err)
		}
	}); n > 100_000 {
		t.Errorf("the whole ledger took %.0f allocations, want the days between its calls only", n)
	}
}
