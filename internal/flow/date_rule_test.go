// SPDX-License-Identifier: Apache-2.0

package flow

import (
	"fmt"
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

func wantDateListZH(frozen time.Time) string {
	weekdays := [...]string{"星期日", "星期一", "星期二", "星期三", "星期四", "星期五", "星期六"}
	parts := make([]string, 0, 45)
	for day := -31; day <= 13; day++ {
		d := frozen.AddDate(0, 0, day)
		parts = append(parts, fmt.Sprintf("%d年%d月%d日%s", d.Year(), int(d.Month()), d.Day(), weekdays[d.Weekday()]))
	}
	return strings.Join(parts, "、")
}

func wantDateListEN(frozen time.Time) string {
	weekdays := [...]string{"Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"}
	parts := make([]string, 0, 45)
	for day := -31; day <= 13; day++ {
		d := frozen.AddDate(0, 0, day)
		parts = append(parts, fmt.Sprintf("%s %d %s %d", weekdays[d.Weekday()], d.Day(), d.Month().String(), d.Year()))
	}
	return strings.Join(parts, "; ")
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
			"常见日期和明确相对日期（如明天、上月28日）要翻译；" +
			"含糊或无法解释的日期文字（如“下下个月初”）不是可翻译的日期，要一字不改地照念原文，不翻译，也不加星期几。" +
			"来电者明确问某天是星期几时，从下面这张日期表里查；所问日期不在表中时，绝不要说星期几，只说日期；拿不准也只说日期。\n" +
			"日期表（今天前31天到今天后13天）：" + wantDateListZH(frozen) + "。"},
		{LangEN, "Today is Sunday, 20 December 2026 (time zone Asia/Shanghai). " +
			"Say a date a tool result gives in the caller's language, keeping the same day and never adding a weekday of your own; " +
			"translate normal dates and explicit relative dates (such as 明天 or 上月28日). " +
			"Never write Chinese characters in an English call, except when repeating a date text you cannot interpret exactly as a tool gave it. " +
			"A vague or uninterpretable date text (such as 下下个月初) is not a date to translate: repeat its text exactly as given, with no translation and no weekday. " +
			"Only when the caller explicitly asks what day of the week a date is, read it from the date list below; " +
			"if the requested date is not in the list, never name a weekday — say only the date; if you are not sure, give only the date.\n" +
			"Date list (31 days before to 13 days after today): " + wantDateListEN(frozen) + "."},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			t.Parallel()
			r := dateRuleRuntime(t, tc.lang, func() time.Time { return frozen })
			got := r.Instructions()
			if !strings.Contains(got, tc.want) {
				t.Errorf("instructions lack the date rule:\nwant: %s\ngot:\n%s", tc.want, got)
			}
			// The list spans 31 days before to 13 days after today.
			if !strings.Contains(tc.want, "2026年11月19日星期四") && !strings.Contains(tc.want, "Thursday 19 November 2026") {
				t.Errorf("the date list does not start 31 days back: %s", tc.want)
			}
			if !strings.Contains(tc.want, "2027年1月2日星期六") && !strings.Contains(tc.want, "Saturday 2 January 2027") {
				t.Errorf("the date list does not end 13 days ahead: %s", tc.want)
			}
			if i := strings.Index(tc.want, "日期表（"); i >= 0 {
				if got := strings.Count(tc.want[i:], "、"); got != 44 {
					t.Errorf("zh date list has %d separators, want 44", got)
				}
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
