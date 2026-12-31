// SPDX-License-Identifier: Apache-2.0

package campaign

import (
	"cmp"
	"slices"
	"time"

	"github.com/google/uuid"
)

// EndedBy is which side ended the customer's leg of an attempt's call: the
// CDR's tech.endedBy. Empty is not known.
type EndedBy string

const (
	// EndedByPeer: the far end, the callee or the carrier in between.
	EndedByPeer EndedBy = "PEER"
	// EndedByPlatform: this platform.
	EndedByPlatform EndedBy = "PLATFORM"
)

// AllEndedBy is both sides, in the order the contract declares them.
func AllEndedBy() []EndedBy { return []EndedBy{EndedByPeer, EndedByPlatform} }

// BotOpening is what became of the bot's opening line on a call placed to a
// customer: the CDR's userData.botOpening, decided by the bot's session when
// the call ends (design 02 section 6). Empty is not known.
type BotOpening string

const (
	// BotOpeningHeard: heard to its final clause.
	BotOpeningHeard BotOpening = "HEARD"
	// BotOpeningLeftDuring: the call ended with the opening unheard, and no
	// later turn of the bot had been heard either.
	BotOpeningLeftDuring BotOpening = "LEFT_DURING"
	// BotOpeningSpokenOver: never heard to that point, but the conversation
	// went on.
	BotOpeningSpokenOver BotOpening = "SPOKEN_OVER"
	// BotOpeningNone: the flow has no opening line.
	BotOpeningNone BotOpening = "NO_OPENING"
)

// AllBotOpenings is every value, in the order the contract declares them.
func AllBotOpenings() []BotOpening {
	return []BotOpening{BotOpeningHeard, BotOpeningLeftDuring, BotOpeningSpokenOver, BotOpeningNone}
}

// IsValid reports whether o is one of the values; empty is not.
func (o BotOpening) IsValid() bool { return slices.Contains(AllBotOpenings(), o) }

// TalkBand is a band of talk time in seconds, both ends inclusive; MaxSec is
// nil on the last, which has no upper end.
type TalkBand struct {
	MinSec int
	MaxSec *int
}

// TalkBands are the bands a report counts talk time in, shortest first.
func TalkBands() []TalkBand {
	starts := []int{0, 6, 11, 21, 31, 61, 121}
	out := make([]TalkBand, len(starts))
	for i, start := range starts {
		out[i].MinSec = start
		if i+1 < len(starts) {
			end := starts[i+1] - 1
			out[i].MaxSec = &end
		}
	}
	return out
}

// The report's window when a client names none, and the longest it may name,
// in calendar days.
const (
	reportDefaultDays = 7
	reportMaxDays     = 92
)

// ReportFilter is which attempts a report counts, by when they began.
type ReportFilter struct {
	// From (inclusive) and To (exclusive): nil means the default, which
	// Service.Report fills in before the repository sees the filter.
	From, To *time.Time
	// IsTestNumber: nil every attempt, else only those whose IsTestNumber is
	// equal.
	IsTestNumber *bool
	// Zone is the zone a day is cut in, the deployment's.
	Zone *time.Location
}

// withWindow is the filter with its window filled in and checked. now is the
// moment the default window ends on the day of.
func (f ReportFilter) withWindow(now time.Time) (ReportFilter, error) {
	dayStart := func(t time.Time, days int) time.Time {
		y, m, d := t.In(f.Zone).Date()
		return wallClock(y, m, d+days, 0, true, f.Zone)
	}
	if f.To == nil {
		to := dayStart(now, 1)
		f.To = &to
	}
	if f.From == nil {
		from := dayStart(f.To.Add(-1), 1-reportDefaultDays)
		f.From = &from
	}
	if !f.From.Before(*f.To) {
		return f, unreadable("from", "WINDOW_EMPTY", "from must be earlier than to")
	}
	if f.To.After(f.From.In(f.Zone).AddDate(0, 0, reportMaxDays)) {
		return f, unreadable("from", "WINDOW_TOO_LONG", "a report covers at most %d days", reportMaxDays)
	}
	return f, nil
}

// Report is where a campaign's calls were lost over a window, and day by day.
// Like the outcome summary it is counted from the attempts when it is read, and
// every count is the total of ListAttempts with the same filters.
type Report struct {
	CampaignID uuid.UUID
	From, To   time.Time
	Zone       *time.Location
	// Days is every calendar day of the window in Zone, oldest first.
	Days []ReportDay
	// Unanswered and Answered hold only combinations that occurred.
	Unanswered []UnansweredCount
	Answered   []AnsweredCount
	// Openings counts the ANSWERED attempts by what became of the opening
	// line; the empty key is not known.
	Openings map[BotOpening]int
}

// ReportDay is one calendar day. A value missing from a map is zero.
type ReportDay struct {
	// Date is the day, YYYY-MM-DD.
	Date                 string
	AttemptsByOutcome    map[Outcome]int
	AttemptsByLeadIntent map[LeadIntent]int
}

// UnansweredKey is how an attempt nobody answered ended; HangupCause is empty
// and SIPStatus 0 when it has none.
type UnansweredKey struct {
	Outcome     Outcome
	HangupCause string
	SIPStatus   int
}

type UnansweredCount struct {
	UnansweredKey
	Count int
}

// AnsweredKey is how an answered attempt ended. Band is its place in
// TalkBands; EndedBy is empty when not known.
type AnsweredKey struct {
	Outcome Outcome
	Band    int
	EndedBy EndedBy
}

type AnsweredCount struct {
	AnsweredKey
	Count int
}

// ReportGroup is N finished attempts alike in everything a report counts by.
type ReportGroup struct {
	Date        string
	Outcome     Outcome
	LeadIntent  LeadIntent
	HangupCause string
	SIPStatus   int
	EndedBy     EndedBy
	BotOpening  BotOpening
	Band        int
	N           int
}

// NewReport adds the groups up. f is a filter with its window.
func NewReport(campaignID uuid.UUID, f ReportFilter, groups []ReportGroup) Report {
	out := Report{CampaignID: campaignID, From: *f.From, To: *f.To, Zone: f.Zone, Openings: map[BotOpening]int{}}
	// By calendar and not by 24 hours: a day of a clock change has 23 or 25.
	dayOf := map[string]int{}
	y, m, d := f.From.In(f.Zone).Date()
	last := f.To.Add(-1).In(f.Zone).Format(time.DateOnly)
	for day := time.Date(y, m, d, 0, 0, 0, 0, time.UTC); ; day = day.AddDate(0, 0, 1) {
		date := day.Format(time.DateOnly)
		dayOf[date] = len(out.Days)
		out.Days = append(out.Days, ReportDay{Date: date,
			AttemptsByOutcome: map[Outcome]int{}, AttemptsByLeadIntent: map[LeadIntent]int{}})
		if date >= last {
			break
		}
	}
	unanswered, answered := map[UnansweredKey]int{}, map[AnsweredKey]int{}
	for _, g := range groups {
		day := out.Days[dayOf[g.Date]]
		day.AttemptsByOutcome[g.Outcome] += g.N
		if g.LeadIntent != "" {
			day.AttemptsByLeadIntent[g.LeadIntent] += g.N
		}
		if IsAnsweredOutcome(g.Outcome) {
			answered[AnsweredKey{g.Outcome, g.Band, g.EndedBy}] += g.N
		} else {
			unanswered[UnansweredKey{g.Outcome, g.HangupCause, g.SIPStatus}] += g.N
		}
		if g.Outcome == OutcomeAnswered {
			out.Openings[g.BotOpening] += g.N
		}
	}
	for k, n := range unanswered {
		out.Unanswered = append(out.Unanswered, UnansweredCount{k, n})
	}
	for k, n := range answered {
		out.Answered = append(out.Answered, AnsweredCount{k, n})
	}
	outcomeRank := func(o Outcome) int { return slices.Index(AllOutcomes(), o) }
	slices.SortFunc(out.Unanswered, func(a, b UnansweredCount) int {
		return cmp.Or(cmp.Compare(outcomeRank(a.Outcome), outcomeRank(b.Outcome)), cmp.Compare(b.Count, a.Count),
			cmp.Compare(a.HangupCause, b.HangupCause), cmp.Compare(a.SIPStatus, b.SIPStatus))
	})
	// Not known goes last.
	sideRank := func(e EndedBy) int { return slices.Index(append(AllEndedBy(), ""), e) }
	slices.SortFunc(out.Answered, func(a, b AnsweredCount) int {
		return cmp.Or(cmp.Compare(outcomeRank(a.Outcome), outcomeRank(b.Outcome)), cmp.Compare(a.Band, b.Band),
			cmp.Compare(sideRank(a.EndedBy), sideRank(b.EndedBy)))
	})
	return out
}
