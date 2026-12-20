// SPDX-License-Identifier: Apache-2.0

package flow

import (
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func dateRuleRuntime(t *testing.T, lang string, now func() time.Time) *Runtime {
	t.Helper()
	engine := NewEngine(loadTestFlow(t), lang, nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	r := NewRuntime(engine, &fakeActions{}, nil, nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.SetClock(now)
	return r
}

// The date rule carries the frozen date, weekday and zone in both languages,
// with no time of day.
func TestTheDateRuleCarriesTheFrozenDateWeekdayAndZone(t *testing.T) {
	t.Parallel()
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	frozen := time.Date(2026, time.December, 20, 17, 0, 0, 0, shanghai)
	for _, tc := range []struct {
		lang string
		want string
	}{
		{LangZH, "今天是2026年12月20日，星期日（时区 Asia/Shanghai）。" +
			"工具返回日期时，用通话的语言说出这个日期，日期不变，也不要自己加上星期几；" +
			"常见日期和明确相对日期（如明天、上月28日）要翻译，调用工具时填的日期也用通话语言。" +
			"含糊或无法解释的日期文字（如“下下个月初”）不是可翻译的日期，要一字不改地照念原文，不翻译，也不加星期几。" +
			"来电者明确问某天是星期几时，从下面这14天里查；所问日期不在其中时，绝不要说星期几，只说日期；拿不准也只说日期。\n" +
			"接下来的14天：2026年12月20日星期日、2026年12月21日星期一、2026年12月22日星期二、2026年12月23日星期三、" +
			"2026年12月24日星期四、2026年12月25日星期五、2026年12月26日星期六、2026年12月27日星期日、" +
			"2026年12月28日星期一、2026年12月29日星期二、2026年12月30日星期三、2026年12月31日星期四、" +
			"2027年1月1日星期五、2027年1月2日星期六。"},
		{LangEN, "Today is Sunday, 20 December 2026 (time zone Asia/Shanghai). " +
			"Say a date a tool result gives in the caller's language, keeping the same day and never adding a weekday of your own; " +
			"translate normal dates and explicit relative dates (such as 明天 or 上月28日), and use the caller's language in date arguments to tools too. " +
			"Never write Chinese characters in an English call, in speech or in tool arguments. " +
			"A vague or uninterpretable date text (such as 下下个月初) is not a date to translate: repeat its text exactly as given, with no translation and no weekday. " +
			"Only when the caller explicitly asks what day of the week a date is, read it from the next 14 days below; " +
			"if the requested date is not one of those 14 days, never name a weekday — say only the date; if you are not sure, give only the date.\n" +
			"Next 14 days: Sunday 20 December 2026; Monday 21 December 2026; Tuesday 22 December 2026; Wednesday 23 December 2026; " +
			"Thursday 24 December 2026; Friday 25 December 2026; Saturday 26 December 2026; Sunday 27 December 2026; " +
			"Monday 28 December 2026; Tuesday 29 December 2026; Wednesday 30 December 2026; Thursday 31 December 2026; " +
			"Friday 1 January 2027; Saturday 2 January 2027."},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			t.Parallel()
			r := dateRuleRuntime(t, tc.lang, func() time.Time { return frozen })
			got := r.Instructions()
			if !strings.Contains(got, tc.want) {
				t.Errorf("instructions lack the date rule:\nwant: %s\ngot:\n%s", tc.want, got)
			}
			if strings.Contains(got, "17:00") || strings.Contains(got, "12:00") {
				t.Errorf("the date rule carries a time of day:\n%s", got)
			}
		})
	}
}

// The zone is the time value's own: 17:00 UTC on 20 December 2026 is Monday
// 21 December in Asia/Shanghai and still Sunday 20 December in UTC.
func TestTheDateRuleReadsTheZonesDate(t *testing.T) {
	t.Parallel()
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	instant := time.Date(2026, time.December, 20, 17, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		loc  *time.Location
		want string
	}{
		{"Shanghai", shanghai, "今天是2026年12月21日，星期一（时区 Asia/Shanghai）。"},
		{"UTC", time.UTC, "今天是2026年12月20日，星期日（时区 UTC）。"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := dateRuleRuntime(t, LangZH, func() time.Time { return instant.In(tc.loc) })
			if got := r.Instructions(); !strings.Contains(got, tc.want) {
				t.Errorf("instructions lack %q:\n%s", tc.want, got)
			}
		})
	}
	en := dateRuleRuntime(t, LangEN, func() time.Time { return instant.In(shanghai) })
	if got := en.Instructions(); !strings.Contains(got, "Today is Monday, 21 December 2026 (time zone Asia/Shanghai).") {
		t.Errorf("English Shanghai rule:\n%s", got)
	}
}

// Two renderings on one day are equal; across 31 December to 1 January the
// next rendering has the new date and weekday, and IsInstructionStale stays
// false because the phase's own text did not change.
func TestTheDateRuleFollowsTheClockAcrossNewYear(t *testing.T) {
	t.Parallel()
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, time.December, 31, 23, 59, 0, 0, shanghai)
	r := dateRuleRuntime(t, LangZH, func() time.Time { return now })
	first := r.Instructions()
	if !strings.Contains(first, "今天是2026年12月31日，星期四（时区 Asia/Shanghai）。") {
		t.Fatalf("first render lacks 31 December 2026:\n%s", first)
	}
	if again := r.Instructions(); again != first {
		t.Errorf("two renderings on one day differ:\n%s\n---\n%s", first, again)
	}
	now = time.Date(2027, time.January, 1, 0, 1, 0, 0, shanghai)
	if r.IsInstructionStale() {
		t.Error("IsInstructionStale is true after midnight with the phase unchanged")
	}
	next := r.Instructions()
	if !strings.Contains(next, "今天是2027年1月1日，星期五（时区 Asia/Shanghai）。") {
		t.Errorf("the render after midnight lacks 1 January 2027:\n%s", next)
	}
	if next == first {
		t.Error("the render after midnight did not change the date")
	}
	if r.IsInstructionStale() {
		t.Error("IsInstructionStale is true after the new date was rendered")
	}
}
