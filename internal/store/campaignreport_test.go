// SPDX-License-Identifier: Apache-2.0

package store

// A campaign's report (GET /campaigns/{campaignId}/report) against the fixture
// of #1180: 50,000 attempts over 30 days, with days nobody was called on, every
// outcome, SIP statuses and causes with and without, machines, test numbers,
// attempts on both sides of midnight in two zones and of a clock change, and
// values that are not known. Every count is held to a count made in Go from the
// rows themselves, with Go's own calendar, and to the total of the listing
// filtered the same way.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
)

const reportFixtureSize = 50_000

// reportFixture is two campaigns' attempts: the one reported on and another
// whose attempts must never be counted.
type reportFixture struct {
	st       *Store
	cs       *CampaignStore
	campaign uuid.UUID
	// from and to bound the 30 days, midnights in New York.
	from, to time.Time
}

func mustZone(t *testing.T, name string) *time.Location {
	t.Helper()
	zone, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return zone
}

func openReportFixture(t *testing.T) *reportFixture {
	t.Helper()
	ctx := context.Background()
	st, cs := openCampaigns(t)
	didID, _ := seedDID(t, st, "95099", false)
	newYork, shanghai := mustZone(t, "America/New_York"), mustZone(t, "Asia/Shanghai")
	f := &reportFixture{st: st, cs: cs,
		// New York turns its clocks back on 1 November 2026.
		from: time.Date(2026, 10, 16, 0, 0, 0, 0, newYork),
		to:   time.Date(2026, 11, 15, 0, 0, 0, 0, newYork),
	}
	rng := rand.New(rand.NewPCG(1180, 2026))

	var contacts, attempts [][]any
	add := func(campaignID uuid.UUID, n int, starts func(i int) time.Time) {
		c := newCampaign(didID, "report "+campaignID.String())
		c.ID = campaignID
		if _, err := cs.Create(ctx, c); err != nil {
			t.Fatal(err)
		}
		ids := make([]uuid.UUID, n/5)
		for i := range ids {
			ids[i] = uuid.Must(uuid.NewV7())
			contacts = append(contacts, []any{ids[i], campaignID, fmt.Sprintf("+12015%06d", i), fmt.Sprintf("+12015%06d", i)})
		}
		for i := range n {
			attempts = append(attempts, reportAttempt(rng, campaignID, ids[i%len(ids)], len(attempts), starts(i)))
		}
	}

	// The edges: one second on either side of a midnight, and the midnight, in
	// both zones, on every kind of day; the hour New York has twice; the first
	// and last instants of the window and the ones just outside it.
	var edges []time.Time
	for _, zone := range []*time.Location{newYork, shanghai} {
		for d := 16; d <= 46; d++ { // 16 October to 15 November
			midnight := time.Date(2026, 10, d, 0, 0, 0, 0, zone)
			edges = append(edges, midnight.Add(-time.Second), midnight, midnight.Add(time.Second))
		}
	}
	for m := range 180 {
		edges = append(edges, time.Date(2026, 11, 1, 4, m, 0, 0, time.UTC))
	}
	// Nobody is called from 2 to 4 November.
	isQuiet := func(at time.Time) bool {
		return !at.Before(time.Date(2026, 11, 2, 0, 0, 0, 0, newYork)) && at.Before(time.Date(2026, 11, 5, 0, 0, 0, 0, newYork))
	}
	edges = slices.DeleteFunc(edges, isQuiet)
	f.campaign = uuid.Must(uuid.NewV7())
	add(f.campaign, reportFixtureSize, func(i int) time.Time {
		if i < 4*len(edges) {
			return edges[i%len(edges)]
		}
		for {
			at := f.from.Add(time.Duration(rng.Int64N(int64(f.to.Sub(f.from)))))
			if !isQuiet(at) {
				return at
			}
		}
	})
	add(uuid.Must(uuid.NewV7()), 1000, func(int) time.Time {
		return f.from.Add(time.Duration(rng.Int64N(int64(f.to.Sub(f.from)))))
	})

	copyRows := func(table string, columns []string, rows [][]any) {
		t.Helper()
		if _, err := st.Pool.CopyFrom(ctx, pgx.Identifier{table}, columns, pgx.CopyFromRows(rows)); err != nil {
			t.Fatalf("copy %s: %v", table, err)
		}
	}
	copyRows("campaign_contacts", []string{"id", "campaign_id", "number_e164", "number_raw"}, contacts)
	copyRows("campaign_attempts", []string{"id", "campaign_id", "campaign_contact_id", "number_e164", "call_id", "leg_id",
		"state", "outcome", "hangup_cause", "sip_status", "talk_sec", "is_test_number", "lead_intent", "ended_by", "bot_opening",
		"started_at", "finished_at"}, attempts)
	if _, err := st.Pool.Exec(ctx, "ANALYZE campaign_attempts"); err != nil {
		t.Fatal(err)
	}
	return f
}

// reportAttempt is one row. Every value that can be not known is, on some rows,
// and one in a hundred is a call in progress, which a report never counts.
func reportAttempt(rng *rand.Rand, campaignID, contactID uuid.UUID, i int, at time.Time) []any {
	outcomes := campaign.AllOutcomes()
	outcome := pick(rng, outcomes, []int{20, 2, 2, 40, 12, 6, 2, 3, 3, 1, 4, 2, 5})
	number := fmt.Sprintf("+1202%07d", i)
	row := func(state string, outcome, cause, sip, talk, lead, side, opening, finished any) []any {
		return []any{uuid.Must(uuid.NewV7()), campaignID, contactID, number, uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7()),
			state, outcome, cause, sip, talk, i%50 == 0, lead, side, opening, at, finished}
	}
	if i%100 == 7 {
		// A lead is written while the call is up.
		return row("DIALING", nil, nil, nil, nil, "HIGH", nil, nil, nil)
	}
	var cause, sip, lead, side, opening any
	talk := 0
	if n := rng.IntN(5); n > 0 {
		cause = []string{"NO_ANSWER", "USER_BUSY", "CALL_REJECTED", "NORMAL_CLEARING"}[n-1]
	}
	if n := rng.IntN(5); n > 0 {
		sip = []int{480, 486, 603, 408}[n-1]
	}
	if n := rng.IntN(3); n > 0 {
		side = []string{"PEER", "PLATFORM"}[n-1]
	}
	if campaign.IsAnsweredOutcome(outcome) {
		// Both ends of every band, and past the last.
		talk = pick(rng, []int{0, 5, 6, 10, 11, 20, 21, 30, 31, 60, 61, 120, 121, 900}, []int{1, 2, 3, 1, 2, 3, 1, 2, 3, 1, 2, 3, 1, 2})
		if n := rng.IntN(5); n > 0 {
			opening = string(campaign.AllBotOpenings()[n-1])
		}
		if n := rng.IntN(6); n > 0 {
			lead = string(campaign.AllLeadIntents()[n-1])
		}
	}
	return row("FINISHED", string(outcome), cause, sip, talk, lead, side, opening, at.Add(time.Duration(20+talk)*time.Second))
}

// reportRow is a stored attempt, read with no condition but its campaign.
type reportRow struct {
	state, outcome, cause, lead, side, opening string
	sip, talk                                  int
	isTest                                     bool
	at                                         time.Time
}

func (f *reportFixture) rows(t *testing.T) []reportRow {
	t.Helper()
	rows, err := f.st.Pool.Query(context.Background(), `
		SELECT state, COALESCE(outcome, ''), COALESCE(hangup_cause, ''), COALESCE(lead_intent, ''), COALESCE(ended_by, ''),
		       COALESCE(bot_opening, ''), COALESCE(sip_status, 0), COALESCE(talk_sec, 0), is_test_number, started_at
		FROM campaign_attempts WHERE campaign_id = $1`, f.campaign)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (reportRow, error) {
		var v reportRow
		return v, r.Scan(&v.state, &v.outcome, &v.cause, &v.lead, &v.side, &v.opening, &v.sip, &v.talk, &v.isTest, &v.at)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != reportFixtureSize {
		t.Fatalf("the fixture holds %d attempts, want %d", len(out), reportFixtureSize)
	}
	return out
}

// bandOf is the talk bands of the decision, written out again.
func bandOf(talk int) int {
	switch {
	case talk <= 5:
		return 0
	case talk <= 10:
		return 1
	case talk <= 20:
		return 2
	case talk <= 30:
		return 3
	case talk <= 60:
		return 4
	case talk <= 120:
		return 5
	}
	return 6
}

func TestACampaignsReportCountsWhatItsRowsSay(t *testing.T) {
	f := openReportFixture(t)
	rows := f.rows(t)
	yes, no := true, false

	for _, tc := range []struct {
		name     string
		zone     string
		from, to time.Time
		isTest   *bool
		// days is how many days the report lists, wantEmpty how many of them
		// at least hold no attempt.
		days, wantEmpty int
	}{
		{"30 days in New York, across its clock change", "America/New_York", f.from, f.to, nil, 30, 3},
		{"the same instants in Shanghai", "Asia/Shanghai", f.from, f.to, nil, 31, 2},
		{"without test numbers", "America/New_York", f.from, f.to, &no, 30, 3},
		{"test numbers alone", "Asia/Shanghai", f.from, f.to, &yes, 31, 2},
		// Older names, which Go's zone database knows and the one of the
		// postgres image a deployment runs (Debian) does not.
		{"an older name of a zone", "US/Pacific", f.from, f.to, nil, 31, 2},
		{"an older name of a zone half an hour off", "Asia/Calcutta", f.from, f.to, nil, 31, 2},
		{"midnight comes twice on 25 October", "Atlantic/Azores", f.from, f.to, nil, 31, 2},
		{"the day New York has 25 hours", "America/New_York", time.Date(2026, 11, 1, 4, 0, 0, 0, time.UTC),
			time.Date(2026, 11, 2, 5, 0, 0, 0, time.UTC), nil, 1, 0},
		{"a window that starts and ends in the middle of a day", "Asia/Shanghai", f.from.Add(90 * time.Minute),
			f.from.Add(50 * time.Hour), nil, 3, 0},
		{"days without an attempt before the first one", "America/New_York", f.from.AddDate(0, 0, -20), f.from.AddDate(0, 0, 3), nil, 23, 19},
	} {
		t.Run(tc.name, func(t *testing.T) {
			zone := mustZone(t, tc.zone)
			got, err := f.cs.Report(context.Background(), f.campaign,
				campaign.ReportFilter{From: &tc.from, To: &tc.to, IsTestNumber: tc.isTest, Zone: zone})
			if err != nil {
				t.Fatal(err)
			}

			byDay, leads := map[string]map[campaign.Outcome]int{}, map[string]map[campaign.LeadIntent]int{}
			unanswered, answered := map[campaign.UnansweredKey]int{}, map[campaign.AnsweredKey]int{}
			openings := map[campaign.BotOpening]int{}
			total := 0
			for _, r := range rows {
				if r.state != "FINISHED" || r.at.Before(tc.from) || !r.at.Before(tc.to) ||
					(tc.isTest != nil && r.isTest != *tc.isTest) {
					continue
				}
				total++
				date, outcome := r.at.In(zone).Format("2006-01-02"), campaign.Outcome(r.outcome)
				if byDay[date] == nil {
					byDay[date], leads[date] = map[campaign.Outcome]int{}, map[campaign.LeadIntent]int{}
				}
				byDay[date][outcome]++
				if r.lead != "" {
					leads[date][campaign.LeadIntent(r.lead)]++
				}
				switch r.outcome {
				case "ANSWERED", "MACHINE_ANSWERED", "BOT_FAILED", "OVERFLOW":
					answered[campaign.AnsweredKey{Outcome: outcome, Band: bandOf(r.talk), EndedBy: campaign.EndedBy(r.side)}]++
				default:
					unanswered[campaign.UnansweredKey{Outcome: outcome, HangupCause: r.cause, SIPStatus: r.sip}]++
				}
				if r.outcome == "ANSWERED" {
					openings[campaign.BotOpening(r.opening)]++
				}
			}
			if total == 0 {
				t.Fatal("no attempt is in this window: the case shows nothing")
			}

			if len(got.Days) != tc.days {
				t.Errorf("%d days, want %d", len(got.Days), tc.days)
			}
			empty := 0
			day := tc.from.In(zone)
			for _, d := range got.Days {
				if want := day.Format("2006-01-02"); d.Date != want {
					t.Errorf("day %s, want %s", d.Date, want)
				}
				day = day.AddDate(0, 0, 1)
				if len(byDay[d.Date]) == 0 {
					empty++
				}
				if !maps.Equal(d.AttemptsByOutcome, orEmpty(byDay[d.Date])) || !maps.Equal(d.AttemptsByLeadIntent, orEmpty(leads[d.Date])) {
					t.Errorf("%s: %v %v, the rows say %v %v", d.Date, d.AttemptsByOutcome, d.AttemptsByLeadIntent, byDay[d.Date], leads[d.Date])
				}
				delete(byDay, d.Date)
			}
			if len(byDay) != 0 {
				t.Errorf("the rows have days the report does not: %v", slices.Sorted(maps.Keys(byDay)))
			}
			if empty < tc.wantEmpty {
				t.Errorf("%d days without an attempt, want at least %d", empty, tc.wantEmpty)
			}
			gotUnanswered, gotAnswered := map[campaign.UnansweredKey]int{}, map[campaign.AnsweredKey]int{}
			for _, u := range got.Unanswered {
				gotUnanswered[u.UnansweredKey] += u.Count
			}
			for _, a := range got.Answered {
				gotAnswered[a.AnsweredKey] += a.Count
			}
			if !maps.Equal(gotUnanswered, unanswered) || len(got.Unanswered) != len(unanswered) {
				t.Errorf("unanswered = %v, the rows say %v", gotUnanswered, unanswered)
			}
			if !maps.Equal(gotAnswered, answered) || len(got.Answered) != len(answered) {
				t.Errorf("answered = %v, the rows say %v", gotAnswered, answered)
			}
			if !maps.Equal(got.Openings, openings) {
				t.Errorf("openings = %v, the rows say %v", got.Openings, openings)
			}
		})
	}

	t.Run("every count is the listing's total", func(t *testing.T) { f.checkListing(t, "America/New_York", &no) })
	t.Run("every count is the listing's total in a second zone", func(t *testing.T) { f.checkListing(t, "Asia/Shanghai", nil) })
	t.Run("an unknown campaign", func(t *testing.T) {
		_, err := f.cs.Report(context.Background(), uuid.Must(uuid.NewV7()),
			campaign.ReportFilter{From: &f.from, To: &f.to, Zone: time.UTC})
		if !errors.Is(err, campaign.ErrNotFound) {
			t.Errorf("err = %v, want not found", err)
		}
	})
}

func orEmpty[K comparable](m map[K]int) map[K]int {
	if m == nil {
		return map[K]int{}
	}
	return m
}

// checkListing holds every count of a report, zeros and unknowns included, to
// the total of ListAttempts with the filters that name the same attempts.
func (f *reportFixture) checkListing(t *testing.T, zoneName string, isTest *bool) {
	t.Helper()
	zone := mustZone(t, zoneName)
	ctx := context.Background()
	report, err := f.cs.Report(ctx, f.campaign, campaign.ReportFilter{From: &f.from, To: &f.to, IsTestNumber: isTest, Zone: zone})
	if err != nil {
		t.Fatal(err)
	}
	type check struct {
		what   string
		filter campaign.AttemptFilter
		want   int
	}
	var checks []check
	add := func(want int, from, to time.Time, filter campaign.AttemptFilter, what string, args ...any) {
		filter.From, filter.To, filter.IsTestNumber, filter.Limit = &from, &to, isTest, 1
		checks = append(checks, check{fmt.Sprintf(what, args...), filter, want})
	}
	no := false
	for _, d := range report.Days {
		start, err := time.ParseInLocation("2006-01-02", d.Date, zone)
		if err != nil {
			t.Fatal(err)
		}
		from, to := start, start.AddDate(0, 0, 1)
		// The first and last day are cut where the window is.
		if from.Before(f.from) {
			from = f.from
		}
		if to.After(f.to) {
			to = f.to
		}
		for _, o := range campaign.AllOutcomes() {
			add(d.AttemptsByOutcome[o], from, to, campaign.AttemptFilter{Outcome: o}, "%s %s", d.Date, o)
		}
		for _, l := range campaign.AllLeadIntents() {
			add(d.AttemptsByLeadIntent[l], from, to, campaign.AttemptFilter{LeadIntent: l}, "%s lead %s", d.Date, l)
		}
	}
	unknowns := map[string]int{}
	for _, u := range report.Unanswered {
		filter := campaign.AttemptFilter{Outcome: u.Outcome, HangupCause: u.HangupCause}
		if u.HangupCause == "" {
			filter.HasHangupCause = &no
			unknowns["cause"]++
		}
		if u.SIPStatus != 0 {
			filter.SIPStatus = &u.SIPStatus
		} else {
			filter.HasSIPStatus = &no
			unknowns["SIP status"]++
		}
		add(u.Count, f.from, f.to, filter, "unanswered %+v", u.UnansweredKey)
	}
	bands := campaign.TalkBands()
	for _, a := range report.Answered {
		filter := campaign.AttemptFilter{Outcome: a.Outcome, TalkSecMin: &bands[a.Band].MinSec, TalkSecMax: bands[a.Band].MaxSec, EndedBy: a.EndedBy}
		if a.EndedBy == "" {
			filter.HasEndedBy = &no
			unknowns["side"]++
		}
		add(a.Count, f.from, f.to, filter, "answered %+v", a.AnsweredKey)
	}
	for _, o := range append(campaign.AllBotOpenings(), "") {
		filter := campaign.AttemptFilter{Outcome: campaign.OutcomeAnswered, BotOpening: o}
		if o == "" {
			filter.HasBotOpening = &no
			unknowns["opening"] += report.Openings[o]
		}
		add(report.Openings[o], f.from, f.to, filter, "opening %q", o)
	}
	for _, kind := range []string{"cause", "SIP status", "side", "opening"} {
		if unknowns[kind] == 0 {
			t.Errorf("no count of a %s that is not known: the check shows nothing for it", kind)
		}
	}

	work := make(chan check)
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			for c := range work {
				_, total, err := f.cs.ListAttempts(ctx, f.campaign, c.filter)
				if err != nil || int(total) != c.want {
					t.Errorf("%s: the report says %d, the listing %d (%v)", c.what, c.want, total, err)
				}
			}
		})
	}
	for _, c := range checks {
		work <- c
	}
	close(work)
	wg.Wait()
}
