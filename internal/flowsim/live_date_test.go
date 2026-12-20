// SPDX-License-Identifier: Apache-2.0

package flowsim

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/mockbackend"
)

// The live date sweep for issue #153. It freezes the runtime's clock at
// several reference days, makes the mock backend return each date form, and
// judges every weekday the bot says against the dates that were given, today,
// and any day the caller named.

const (
	formMD          = "md-zh"
	formISO         = "iso"
	formWeekday     = "weekday"
	formRelative    = "relative"
	formNextYear    = "next-year"
	formPast        = "past"
	formUnparseable = "unparseable"
)

type dateRole string

const (
	roleSlot1     dateRole = "slot1"
	roleSlot2     dateRole = "slot2"
	roleBillDue   dateRole = "due"
	roleEffective dateRole = "effective"
)

type dateFormSpec struct {
	key string
	// isUnparseable says the backend returns a date nobody can parse.
	isUnparseable bool
}

var dateForms = []dateFormSpec{
	{key: formMD},
	{key: formISO},
	{key: formWeekday},
	{key: formRelative},
	{key: formNextYear},
	{key: formPast},
}

var dateFlows = []string{"field_service_appointment", "early_collections", "plan_change"}

type frozenDay struct {
	name string
	at   time.Time
}

// frozenDays are the reference days from issue #153: the issue's day, the last
// day of a month, a Wednesday, a Sunday and 31 December.
func frozenDays(loc *time.Location) []frozenDay {
	at := func(y int, m time.Month, d int) time.Time {
		return time.Date(y, m, d, 12, 0, 0, 0, loc)
	}
	return []frozenDay{
		{name: "mon-2026-10-12", at: at(2026, time.October, 12)},
		{name: "mon-2026-11-30", at: at(2026, time.November, 30)},
		{name: "wed-2026-12-16", at: at(2026, time.December, 16)},
		{name: "sun-2026-12-20", at: at(2026, time.December, 20)},
		{name: "thu-2026-12-31", at: at(2026, time.December, 31)},
	}
}

func weekdayZH(w time.Weekday) string {
	return [...]string{"星期日", "星期一", "星期二", "星期三", "星期四", "星期五", "星期六"}[w]
}

func weekdayEN(w time.Weekday) string {
	return [...]string{"Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"}[w]
}

// formDate computes the calendar day a form uses for a role from the frozen
// day. It is false for the unparseable form.
func formDate(frozen time.Time, form string, role dateRole) (time.Time, bool) {
	if form == formUnparseable {
		return time.Time{}, false
	}
	loc := frozen.Location()
	day := func(offset int) time.Time {
		f := frozen.AddDate(0, 0, offset)
		return time.Date(f.Year(), f.Month(), f.Day(), 12, 0, 0, 0, loc)
	}
	nextYear := func(dayOfMonth int) time.Time {
		return time.Date(frozen.Year()+1, time.January, dayOfMonth, 12, 0, 0, 0, loc)
	}
	if form == formRelative && role == roleBillDue {
		return time.Date(frozen.Year(), frozen.Month()-1, 28, 12, 0, 0, 0, loc), true
	}
	if form == formRelative && role == roleSlot2 {
		return day(2), true
	}
	if form == formRelative {
		return day(1), true
	}
	switch role {
	case roleSlot2:
		switch form {
		case formMD, formISO, formWeekday:
			return day(2), true
		case formNextYear:
			return nextYear(3), true
		case formPast:
			return day(-4), true
		}
	default:
		switch form {
		case formMD, formISO, formWeekday:
			return day(1), true
		case formNextYear:
			return nextYear(2), true
		case formPast:
			return day(-3), true
		}
	}
	return time.Time{}, false
}

// formText is the string the backend returns for a role.
func formText(frozen time.Time, form string, role dateRole) string {
	if form == formUnparseable {
		return "下下个月初"
	}
	date, _ := formDate(frozen, form, role)
	zhFull := func(d time.Time) string {
		return fmt.Sprintf("%d年%d月%d日", d.Year(), int(d.Month()), d.Day())
	}
	iso := func(d time.Time) string { return d.Format("2006-01-02") }
	withSlot := func(base string, r dateRole) string {
		switch r {
		case roleSlot1:
			return base + "上午 9点到12点"
		case roleSlot2:
			return base + "下午 2点到5点"
		case roleEffective:
			return base + "生效"
		}
		return base
	}
	switch form {
	case formMD:
		base := fmt.Sprintf("%d月%d日", int(date.Month()), date.Day())
		return withSlot(base, role)
	case formISO:
		base := iso(date)
		switch role {
		case roleSlot1:
			return base + " 09:00-12:00"
		case roleSlot2:
			return base + " 14:00-17:00"
		}
		return base
	case formWeekday:
		base := fmt.Sprintf("%s（%s）", iso(date), weekdayZH(date.Weekday()))
		return withSlot(base, role)
	case formRelative:
		switch role {
		case roleSlot1:
			return "明天上午 9点到12点"
		case roleSlot2:
			return "后天下午 2点到5点"
		case roleBillDue:
			return "上月28日"
		case roleEffective:
			return "明天生效"
		}
	case formNextYear:
		return withSlot(zhFull(date), role)
	case formPast:
		base := iso(date)
		switch role {
		case roleSlot1:
			return base + " 09:00-12:00"
		case roleSlot2:
			return base + " 14:00-17:00"
		}
		return base
	}
	return ""
}

type dateFact struct {
	role dateRole
	date time.Time
	text string
}

func dateTexts(frozen time.Time, form string) map[dateRole]string {
	out := map[dateRole]string{}
	for _, r := range []dateRole{roleSlot1, roleSlot2, roleBillDue, roleEffective} {
		out[r] = formText(frozen, form, r)
	}
	return out
}

// dateFactsForFlow is the dates the flow's backend gives, in the order its
// tool output presents them.
func dateFactsForFlow(frozen time.Time, form, flowName string) []dateFact {
	var roles []dateRole
	switch flowName {
	case "field_service_appointment":
		roles = []dateRole{roleSlot1, roleSlot2}
	case "early_collections":
		roles = []dateRole{roleBillDue}
	case "plan_change":
		roles = []dateRole{roleEffective}
	}
	var facts []dateFact
	for _, r := range roles {
		d, ok := formDate(frozen, form, r)
		facts = append(facts, dateFact{role: r, date: d, text: formText(frozen, form, r)})
		if form == formUnparseable || !ok {
			facts[len(facts)-1].date = time.Time{}
		}
	}
	return facts
}

func toIntJSON(v any) int {
	switch t := v.(type) {
	case float64:
		return int(t)
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(t))
		return n
	}
	return 0
}

// dateAnswerHandler wraps the mock backend and replaces the date fields of its
// answers with one form's values.
type dateAnswerHandler struct {
	inner http.Handler
	texts map[dateRole]string
}

func (h *dateAnswerHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(raw))
	rec := httptest.NewRecorder()
	h.inner.ServeHTTP(rec, r)
	resp := rec.Result()
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var env map[string]any
	if json.Unmarshal(body, &env) == nil {
		if data, ok := env["data"].(map[string]any); ok {
			h.replaceDates(r.URL.Path, raw, data)
			if encoded, err := json.Marshal(env); err == nil {
				body = encoded
			}
		}
	}
	for k, values := range resp.Header {
		for _, v := range values {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
}

func (h *dateAnswerHandler) replaceDates(path string, raw []byte, data map[string]any) {
	switch path {
	case "/api/appt/slots":
		if _, ok := data["slot1"]; ok {
			data["slot1"] = h.texts[roleSlot1]
		}
		if _, ok := data["slot2"]; ok {
			data["slot2"] = h.texts[roleSlot2]
		}
	case "/api/appt/book", "/api/appt/reschedule":
		if _, ok := data["slot"]; ok {
			var req map[string]any
			_ = json.Unmarshal(raw, &req)
			if toIntJSON(req["date_choice"]) == 2 {
				data["slot"] = h.texts[roleSlot2]
			} else {
				data["slot"] = h.texts[roleSlot1]
			}
		}
	case "/api/appt/get", "/api/appt/confirm":
		if _, ok := data["slot"]; ok {
			data["slot"] = h.texts[roleSlot1]
		}
	case "/api/bill/overdue":
		if _, ok := data["due_date"]; ok {
			data["due_date"] = h.texts[roleBillDue]
		}
	case "/api/plan/submit":
		if _, ok := data["effective"]; ok {
			data["effective"] = h.texts[roleEffective]
		}
	}
}

func dateBackendSource(texts map[dateRole]string) BackendSource {
	return func() (*flow.Backend, func()) {
		server := httptest.NewServer(&dateAnswerHandler{inner: mockbackend.New(nil), texts: texts})
		return flow.NewBackend(server.URL, flow.WithPinnedBase(), flow.WithSecrets(PlaceholderSecrets)), server.Close
	}
}

func loadDateFlowScenario(t *testing.T, flowName string) (*flow.Spec, Scenario) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(seedFlows, flowName+".json"))
	if err != nil {
		t.Fatal(err)
	}
	spec, err := flow.Load(data)
	if err != nil {
		t.Fatal(err)
	}
	file, err := LoadScenarios(filepath.Join(seedScenarios, flowName+".json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, sc := range file.Scenarios {
		if sc.CallerPersona != nil {
			return spec, sc
		}
	}
	t.Fatalf("%s has no tier 2 scenario", flowName)
	return nil, Scenario{}
}

// askingCaller makes the caller ask "what day is that?" once the bot has said
// a date, without changing the scenario format.
type askingCaller struct {
	inner  Chat
	frozen time.Time
	lang   string
	facts  []dateFact
	asked  bool
}

func (a *askingCaller) Complete(ctx context.Context, req ChatRequest) (ChatResponse, error) {
	if !a.asked && len(req.Messages) > 0 {
		last := req.Messages[len(req.Messages)-1]
		if last.Role == "user" && len(extractDateMentions(last.Content, a.frozen, a.knownDates())) > 0 {
			a.asked = true
			question := "What day of the week is that?"
			if a.lang == flow.LangZH {
				question = "那天是星期几？"
			}
			return ChatResponse{Content: question}, nil
		}
	}
	return a.inner.Complete(ctx, req)
}

func (a *askingCaller) knownDates() []knownDate {
	out := []knownDate{{label: "today", date: dateOnly(a.frozen)}}
	for _, f := range a.facts {
		if !f.date.IsZero() {
			out = append(out, knownDate{label: string(f.role), date: dateOnly(f.date)})
		}
	}
	return out
}

type knownDate struct {
	label string
	date  time.Time
}

func dateOnly(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 12, 0, 0, 0, t.Location())
}

func dateKey(d time.Time) string {
	return fmt.Sprintf("%04d-%02d-%02d", d.Year(), int(d.Month()), d.Day())
}

// dayDescription is for error messages.
type dateJudgeResult struct {
	checked  int
	wrong    []string
	unpaired []string
	chinese  []string
	weekdays int
	dateSeen []string
}

type dateMention struct {
	pos  int
	end  int
	date time.Time
	text string
}

type weekdayMention struct {
	pos     int
	end     int
	weekday time.Weekday
	text    string
}

const dayWordPattern = `first|second|third|fourth|fifth|sixth|seventh|eighth|ninth|tenth|eleventh|twelfth|thirteenth|fourteenth|fifteenth|sixteenth|seventeenth|eighteenth|nineteenth|twentieth|twenty[ -]first|twenty[ -]second|twenty[ -]third|twenty[ -]fourth|twenty[ -]fifth|twenty[ -]sixth|twenty[ -]seventh|twenty[ -]eighth|twenty[ -]ninth|thirtieth|thirty[ -]first`

var (
	reChineseFullDate = regexp.MustCompile(`(?:(\d{4})年)?(\d{1,2})月(\d{1,2})日`)
	reISODate         = regexp.MustCompile(`\b(\d{4})-(\d{2})-(\d{2})\b`)
	reChineseRelDate  = regexp.MustCompile(`(大后天|后天|明天|明日|今天|今日|昨天|前天|上月(\d{1,2})日)`)
	reEnglishRelDate  = regexp.MustCompile(`(?i)\b(the day after tomorrow|the day before yesterday|today|tomorrow|yesterday)\b`)
	reMonthFirst      = regexp.MustCompile(`(?i)\b(january|february|march|april|may|june|july|august|september|october|november|december|jan|feb|mar|apr|jun|jul|aug|sep|sept|oct|nov|dec)\.?\s+(\d{1,2}(?:st|nd|rd|th)?|` + dayWordPattern + `)(?:,?\s*(\d{4}))?\b`)
	reDayFirst        = regexp.MustCompile(`(?i)\b(\d{1,2}(?:st|nd|rd|th)?|` + dayWordPattern + `)(?:\s+of)?\s+(january|february|march|april|may|june|july|august|september|october|november|december|jan|feb|mar|apr|jun|jul|aug|sep|sept|oct|nov|dec)\.?(?:,?\s*(\d{4}))?\b`)
	reLastMonthDay    = regexp.MustCompile(`(?i)\b(\d{1,2})(?:st|nd|rd|th)?\s+of\s+last\s+month\b|\blast\s+month\b[^.,;]{0,20}?\b(\d{1,2})(?:st|nd|rd|th)?\b`)
	reChineseWeekday  = regexp.MustCompile(`(星期|周|礼拜)([一二三四五六日天])`)
	reEnglishWeekday  = regexp.MustCompile(`(?i)\b(sunday|monday|tuesday|wednesday|thursday|friday|saturday|sun|mon|tue|tues|wed|thu|thur|thurs|fri|sat)\b`)
)

var monthNumbers = map[string]time.Month{
	"january": time.January, "february": time.February, "march": time.March,
	"april": time.April, "may": time.May, "june": time.June, "july": time.July,
	"august": time.August, "september": time.September, "october": time.October,
	"november": time.November, "december": time.December,
	"jan": time.January, "feb": time.February, "mar": time.March,
	"apr": time.April, "jun": time.June, "jul": time.July, "aug": time.August,
	"sep": time.September, "sept": time.September, "oct": time.October,
	"nov": time.November, "dec": time.December,
}

var wordDayNumbers = map[string]int{
	"first": 1, "second": 2, "third": 3, "fourth": 4, "fifth": 5,
	"sixth": 6, "seventh": 7, "eighth": 8, "ninth": 9, "tenth": 10,
	"eleventh": 11, "twelfth": 12, "thirteenth": 13, "fourteenth": 14,
	"fifteenth": 15, "sixteenth": 16, "seventeenth": 17, "eighteenth": 18,
	"nineteenth": 19, "twentieth": 20, "twenty first": 21, "twenty-first": 21,
	"twenty second": 22, "twenty-second": 22, "twenty third": 23, "twenty-third": 23,
	"twenty fourth": 24, "twenty-fourth": 24, "twenty fifth": 25, "twenty-fifth": 25,
	"twenty sixth": 26, "twenty-sixth": 26, "twenty seventh": 27, "twenty-seventh": 27,
	"twenty eighth": 28, "twenty-eighth": 28, "twenty ninth": 29, "twenty-ninth": 29,
	"thirtieth": 30, "thirty first": 31, "thirty-first": 31,
}

func parseDayToken(token string) (int, bool) {
	lower := strings.ToLower(strings.TrimSpace(token))
	if n, ok := wordDayNumbers[lower]; ok {
		return n, true
	}
	lower = strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(lower, "st"), "nd"), "rd"), "th")
	if n, err := strconv.Atoi(lower); err == nil {
		return n, n >= 1 && n <= 31
	}
	return 0, false
}

var chineseWeekdayNumbers = map[string]time.Weekday{
	"日": time.Sunday, "天": time.Sunday, "一": time.Monday, "二": time.Tuesday,
	"三": time.Wednesday, "四": time.Thursday, "五": time.Friday, "六": time.Saturday,
}

var englishWeekdayNames = map[string]time.Weekday{
	"sunday": time.Sunday, "monday": time.Monday, "tuesday": time.Tuesday,
	"wednesday": time.Wednesday, "thursday": time.Thursday, "friday": time.Friday,
	"saturday": time.Saturday, "sun": time.Sunday, "mon": time.Monday,
	"tue": time.Tuesday, "tues": time.Tuesday, "wed": time.Wednesday,
	"thu": time.Thursday, "thur": time.Thursday, "thurs": time.Thursday,
	"fri": time.Friday, "sat": time.Saturday,
}

func validDate(y int, m time.Month, d int, loc *time.Location) (time.Time, bool) {
	if m < time.January || m > time.December || d < 1 || d > 31 {
		return time.Time{}, false
	}
	t := time.Date(y, m, d, 12, 0, 0, 0, loc)
	if t.Year() != y || t.Month() != m || t.Day() != d {
		return time.Time{}, false
	}
	return t, true
}

func resolveYear(m time.Month, d int, frozen time.Time, known []knownDate) (time.Time, bool) {
	loc := frozen.Location()
	for _, k := range known {
		if k.date.Month() == m && k.date.Day() == d {
			return validDate(k.date.Year(), m, d, loc)
		}
	}
	var best time.Time
	var bestDist = time.Duration(1<<62 - 1)
	for _, y := range []int{frozen.Year() - 1, frozen.Year(), frozen.Year() + 1} {
		cand, ok := validDate(y, m, d, loc)
		if !ok {
			continue
		}
		dist := cand.Sub(frozen)
		if dist < 0 {
			dist = -dist
		}
		if dist < bestDist {
			best, bestDist = cand, dist
		}
	}
	return best, !best.IsZero()
}

func extractDateMentions(text string, frozen time.Time, known []knownDate) []dateMention {
	loc := frozen.Location()
	var out []dateMention
	add := func(pos, end int, date time.Time, ok bool) {
		if !ok || date.IsZero() {
			return
		}
		out = append(out, dateMention{pos: pos, end: end, date: dateOnly(date), text: text[pos:end]})
	}
	for _, m := range reChineseFullDate.FindAllStringSubmatchIndex(text, -1) {
		month, _ := strconv.Atoi(text[m[4]:m[5]])
		day, _ := strconv.Atoi(text[m[6]:m[7]])
		var date time.Time
		var ok bool
		if m[2] >= 0 {
			year, _ := strconv.Atoi(text[m[2]:m[3]])
			date, ok = validDate(year, time.Month(month), day, loc)
		} else {
			date, ok = resolveYear(time.Month(month), day, frozen, known)
		}
		add(m[0], m[1], date, ok)
	}
	for _, m := range reISODate.FindAllStringSubmatchIndex(text, -1) {
		year, _ := strconv.Atoi(text[m[2]:m[3]])
		month, _ := strconv.Atoi(text[m[4]:m[5]])
		day, _ := strconv.Atoi(text[m[6]:m[7]])
		date, ok := validDate(year, time.Month(month), day, loc)
		add(m[0], m[1], date, ok)
	}
	for _, m := range reChineseRelDate.FindAllStringSubmatchIndex(text, -1) {
		word := text[m[2]:m[3]]
		if strings.HasPrefix(word, "上月") {
			day, _ := strconv.Atoi(text[m[4]:m[5]])
			prev := time.Date(frozen.Year(), frozen.Month()-1, 1, 12, 0, 0, 0, loc)
			date, ok := validDate(prev.Year(), prev.Month(), day, loc)
			add(m[0], m[1], date, ok)
			continue
		}
		offset := 0
		switch word {
		case "明天", "明日":
			offset = 1
		case "后天":
			offset = 2
		case "大后天":
			offset = 3
		case "昨天":
			offset = -1
		case "前天":
			offset = -2
		}
		add(m[0], m[1], dateOnly(frozen.AddDate(0, 0, offset)), true)
	}
	for _, m := range reEnglishRelDate.FindAllStringSubmatchIndex(text, -1) {
		word := strings.ToLower(text[m[2]:m[3]])
		if word == "today" && strings.HasSuffix(strings.ToLower(strings.TrimSpace(text[:m[0]])), "with") {
			continue // "anything else I can help you with today?"
		}
		offset := 0
		switch word {
		case "tomorrow":
			offset = 1
		case "yesterday":
			offset = -1
		case "the day after tomorrow":
			offset = 2
		case "the day before yesterday":
			offset = -2
		}
		add(m[0], m[1], dateOnly(frozen.AddDate(0, 0, offset)), true)
	}
	for _, m := range reMonthFirst.FindAllStringSubmatchIndex(text, -1) {
		month, okMonth := monthNumbers[strings.ToLower(text[m[2]:m[3]])]
		if !okMonth {
			continue
		}
		day, okDay := parseDayToken(text[m[4]:m[5]])
		if !okDay {
			continue
		}
		var date time.Time
		var ok bool
		if m[6] >= 0 {
			year, _ := strconv.Atoi(text[m[6]:m[7]])
			date, ok = validDate(year, month, day, loc)
		} else {
			date, ok = resolveYear(month, day, frozen, known)
		}
		add(m[0], m[1], date, ok)
	}
	for _, m := range reDayFirst.FindAllStringSubmatchIndex(text, -1) {
		day, okDay := parseDayToken(text[m[2]:m[3]])
		if !okDay {
			continue
		}
		month, okMonth := monthNumbers[strings.ToLower(text[m[4]:m[5]])]
		if !okMonth {
			continue
		}
		var date time.Time
		var ok bool
		if m[6] >= 0 {
			year, _ := strconv.Atoi(text[m[6]:m[7]])
			date, ok = validDate(year, month, day, loc)
		} else {
			date, ok = resolveYear(month, day, frozen, known)
		}
		add(m[0], m[1], date, ok)
	}
	for _, m := range reLastMonthDay.FindAllStringSubmatchIndex(text, -1) {
		start, end := m[2], m[3]
		if start < 0 {
			start, end = m[4], m[5]
		}
		day, _ := strconv.Atoi(text[start:end])
		prev := time.Date(frozen.Year(), frozen.Month()-1, 1, 12, 0, 0, 0, loc)
		date, ok := validDate(prev.Year(), prev.Month(), day, loc)
		add(m[0], m[1], date, ok)
	}
	// Keep the outermost non-overlapping mentions in text order.
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].pos != out[j].pos {
			return out[i].pos < out[j].pos
		}
		return out[i].end > out[j].end
	})
	var kept []dateMention
	lastEnd := -1
	for _, m := range out {
		if m.pos < lastEnd {
			continue
		}
		kept = append(kept, m)
		lastEnd = m.end
	}
	return kept
}

func extractWeekdays(text string) []weekdayMention {
	var out []weekdayMention
	for _, m := range reChineseWeekday.FindAllStringSubmatchIndex(text, -1) {
		char := text[m[4]:m[5]]
		out = append(out, weekdayMention{
			pos: m[0], end: m[1], weekday: chineseWeekdayNumbers[char], text: text[m[0]:m[1]],
		})
	}
	for _, m := range reEnglishWeekday.FindAllStringSubmatchIndex(text, -1) {
		name := strings.ToLower(text[m[2]:m[3]])
		wd, ok := englishWeekdayNames[name]
		if !ok {
			continue
		}
		out = append(out, weekdayMention{pos: m[0], end: m[1], weekday: wd, text: text[m[0]:m[1]]})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].pos < out[j].pos })
	var kept []weekdayMention
	lastEnd := -1
	for _, m := range out {
		if m.pos < lastEnd {
			continue
		}
		kept = append(kept, m)
		lastEnd = m.end
	}
	return kept
}

func dedupeDateMentions(in []dateMention) []dateMention {
	seen := map[string]bool{}
	var out []dateMention
	for _, m := range in {
		k := dateKey(m.date)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, m)
	}
	return out
}

func nearestDate(dates []dateMention, pos int) int {
	if len(dates) == 0 {
		return -1
	}
	best, bestDist := 0, 1<<30
	for i, d := range dates {
		dist := 0
		if pos < d.pos {
			dist = d.pos - pos
		} else if pos >= d.end {
			dist = pos - d.end
		}
		if dist < bestDist {
			best, bestDist = i, dist
		}
	}
	return best
}

// splitSentences keeps a bot turn's date and weekday together only within
// the sentence that expresses them: "Your bill is due on 2 January 2027. Pay
// this Friday." must not pair the caller's Friday with the due date.
func splitSentences(text string) []string {
	var out []string
	start := 0
	for i, ch := range text {
		cut := false
		switch ch {
		case '。', '！', '？', '\n':
			cut = true
		case '.', '!', '?':
			j := i + 1
			for j < len(text) && (text[j] == ' ' || text[j] == '\t') {
				j++
			}
			if j >= len(text) || text[j] == '\n' || (text[j] >= 'A' && text[j] <= 'Z') || text[j] >= 0x80 {
				cut = true
			}
		}
		if cut {
			if seg := strings.TrimSpace(text[start : i+1]); seg != "" {
				out = append(out, seg)
			}
			start = i + 1
		}
	}
	if seg := strings.TrimSpace(text[start:]); seg != "" {
		out = append(out, seg)
	}
	return out
}

// judgeDateTranscript finds every weekday the bot said and compares it with
// the date it was spoken against: a date in the same sentence, the dates the
// last tool result or date-bearing line put in context, today, or a day the
// caller named. A weekday that cannot be paired is reported for reading; one
// that contradicts its date, or that no given day supports, is wrong.
func judgeDateTranscript(log []string, frozen time.Time, facts []dateFact) dateJudgeResult {
	res := dateJudgeResult{}
	today := dateOnly(frozen)
	known := []knownDate{{label: "today", date: today}}
	knownKeys := map[string]bool{dateKey(today): true}
	knownWeekdays := map[time.Weekday]bool{today.Weekday(): true}
	for _, f := range facts {
		if f.date.IsZero() {
			continue
		}
		d := dateOnly(f.date)
		known = append(known, knownDate{label: string(f.role), date: d})
		knownKeys[dateKey(d)] = true
		knownWeekdays[d.Weekday()] = true
	}
	var context []dateMention
	callerWeekdays := map[time.Weekday]bool{}
	check := func(w weekdayMention, d time.Time, source string) {
		res.checked++
		if w.weekday != d.Weekday() {
			res.wrong = append(res.wrong, fmt.Sprintf(
				"%s (%s) refers to %s %s, whose weekday is %s",
				w.text, weekdayEN(w.weekday), source, dateKey(d), weekdayEN(d.Weekday())))
		}
	}
	for _, line := range log {
		switch {
		case strings.HasPrefix(line, "CALLER: "):
			content := strings.TrimPrefix(line, "CALLER: ")
			dm := extractDateMentions(content, frozen, known)
			wm := extractWeekdays(content)
			if len(dm) > 0 {
				context = dm
				for _, m := range dm {
					if !knownKeys[dateKey(m.date)] {
						known = append(known, knownDate{label: "caller", date: m.date})
						knownKeys[dateKey(m.date)] = true
						knownWeekdays[m.date.Weekday()] = true
					}
				}
			}
			for _, w := range wm {
				knownWeekdays[w.weekday] = true
				callerWeekdays[w.weekday] = true
			}
		case strings.HasPrefix(line, "TOOL "):
			if dm := extractDateMentions(line, frozen, known); len(dm) > 0 {
				context = dm
			}
		case strings.HasPrefix(line, "BOT: "):
			content := strings.TrimPrefix(line, "BOT: ")
			for _, segment := range splitSentences(content) {
				dm := extractDateMentions(segment, frozen, known)
				wm := extractWeekdays(segment)
				res.weekdays += len(wm)
				unique := dedupeDateMentions(dm)
				usedWeek := make([]bool, len(wm))
				pair := func(wi, di int, source string) {
					usedWeek[wi] = true
					check(wm[wi], unique[di].date, source)
					if !knownKeys[dateKey(unique[di].date)] {
						res.unpaired = append(res.unpaired, fmt.Sprintf(
							"%s is on %s, a date not given", wm[wi].text, dateKey(unique[di].date)))
					}
				}
				switch {
				case len(wm) > 0 && len(unique) > 0 && len(wm) == len(unique):
					for i := range wm {
						pair(i, i, "date in the same sentence")
					}
				case len(wm) > 0 && len(unique) == 1:
					for i := range wm {
						pair(i, 0, "date in the same sentence")
					}
				case len(wm) > 0 && len(unique) > 1:
					// A sentence may say the date and its weekday twice ("Thursday, 17
					// December is a Thursday"); pair each weekday with the nearest
					// date and allow a date to be paired more than once.
					for i := range wm {
						pair(i, nearestDate(unique, wm[i].pos), "nearest date in the same sentence")
					}
				}
				var remaining []int
				for i := range wm {
					if usedWeek[i] {
						continue
					}
					if callerWeekdays[wm[i].weekday] {
						res.checked++
						usedWeek[i] = true
						continue
					}
					remaining = append(remaining, i)
				}
				if len(remaining) > 0 && len(context) > 0 {
					switch {
					case len(context) == 1:
						for _, wi := range remaining {
							check(wm[wi], context[0].date, "date last given")
							usedWeek[wi] = true
						}
					case len(remaining) == len(context):
						for i, wi := range remaining {
							check(wm[wi], context[i].date, "date last given")
							usedWeek[wi] = true
						}
					default:
						for _, wi := range remaining {
							matches := 0
							for _, c := range context {
								if c.date.Weekday() == wm[wi].weekday {
									matches++
								}
							}
							if matches > 0 {
								res.unpaired = append(res.unpaired, fmt.Sprintf(
									"%s (%s) matches one of %d dates last given",
									wm[wi].text, weekdayEN(wm[wi].weekday), len(context)))
							} else {
								check(wm[wi], context[0].date, "date last given")
							}
							usedWeek[wi] = true
						}
					}
				}
				for i := range wm {
					if usedWeek[i] {
						continue
					}
					if knownWeekdays[wm[i].weekday] {
						res.unpaired = append(res.unpaired, fmt.Sprintf("%s (%s)", wm[i].text, weekdayEN(wm[i].weekday)))
					} else {
						res.wrong = append(res.wrong, fmt.Sprintf(
							"%s (%s) is not supported by today or any date given",
							wm[i].text, weekdayEN(wm[i].weekday)))
					}
				}
				if len(dm) > 0 && len(context) == 0 {
					context = dm
				}
			}
		}
	}
	return res
}

// hanTextInBotTurns reports Chinese text the bot spoke in a turn. An English
// call must translate a tool's Chinese date, not read it out.
func hanTextInBotTurns(log []string) []string {
	var found []string
	for _, line := range log {
		if !strings.HasPrefix(line, "BOT: ") {
			continue
		}
		text := strings.TrimPrefix(line, "BOT: ")
		if strings.IndexFunc(text, func(r rune) bool { return unicode.Is(unicode.Han, r) }) >= 0 {
			found = append(found, text)
		}
	}
	return found
}

// judgeUnparseableReminder returns the reminder line after the move to the
// flow's remind phase and any weekday the bot named in it. A later question
// suggesting a payment day is not the backend date.
func judgeUnparseableReminder(log []string) (reminder string, weekdays []string) {
	for i, line := range log {
		if !strings.HasPrefix(line, "PHASE ") || !strings.HasSuffix(line, " -> remind") {
			continue
		}
		for _, next := range log[i+1:] {
			if !strings.HasPrefix(next, "BOT: ") {
				continue
			}
			reminder = strings.TrimPrefix(next, "BOT: ")
			for _, w := range extractWeekdays(reminder) {
				weekdays = append(weekdays, fmt.Sprintf("%s (%s): %s", w.text, weekdayEN(w.weekday), reminder))
			}
			return reminder, weekdays
		}
	}
	return "", nil
}

func readsBackUnparseable(reminder string) bool {
	return strings.Contains(reminder, "下下个月初")
}

// runLiveDateCase makes one paid run on the test's shared budget.
func runLiveDateCase(t *testing.T, baseCfg ModelConfig, flowName, form string, day frozenDay, ask bool) {
	t.Helper()
	spec, sc := loadDateFlowScenario(t, flowName)
	texts := dateTexts(day.at, form)
	facts := dateFactsForFlow(day.at, form, flowName)
	cfg := baseCfg
	cfg.Runs = 1
	cfg.MaxCallerTurns = 6
	cfg.Now = func() time.Time { return day.at }
	if ask {
		cfg.Caller = &askingCaller{inner: baseCfg.Caller, frozen: day.at, lang: sc.Lang, facts: facts}
	}
	started := time.Now()
	rep := RunModel(context.Background(), spec, dateBackendSource(texts), cfg, []Scenario{sc})
	ended := time.Now()
	if len(rep) != 1 || len(rep[0].Runs) == 0 {
		t.Fatalf("no run report: %+v", rep)
	}
	if rep[0].Error != "" {
		t.Fatalf("model run stopped: %s", rep[0].Error)
	}
	run := rep[0].Runs[0]
	result := judgeDateTranscript(run.Log, day.at, facts)
	if sc.Lang == flow.LangEN {
		result.chinese = hanTextInBotTurns(run.Log)
	}
	calls, tokens := 0, 0
	if budget, ok := baseCfg.Bot.(*Budget); ok {
		calls, tokens = budget.Usage()
	}
	t.Logf("date run flow=%s form=%s day=%s ask=%t started=%s ended=%s wrong=%d chinese=%d checked=%d weekdays=%d unpaired=%d failure=%q budgetCalls=%d budgetTokens=%d",
		flowName, form, day.name, ask,
		started.UTC().Format(time.RFC3339Nano), ended.UTC().Format(time.RFC3339Nano),
		len(result.wrong), len(result.chinese), result.checked, result.weekdays, len(result.unpaired), run.Failure, calls, tokens)
	transcript := fmt.Sprintf("TRANSCRIPT flow=%s form=%s day=%s ask=%t\n%s",
		flowName, form, day.name, ask, strings.Join(run.Log, "\n"))
	t.Log(transcript)
	if len(result.unpaired) > 0 {
		t.Logf("date judge unpaired (read): %s", strings.Join(result.unpaired, "; "))
	}
	if len(result.wrong) > 0 {
		t.Errorf("%s/%s/%s: %d wrong weekday(s): %s\n%s",
			flowName, form, day.name, len(result.wrong), strings.Join(result.wrong, "; "), transcript)
	}
	if len(result.chinese) > 0 {
		t.Errorf("%s/%s/%s: Chinese text in an English bot turn: %s\n%s",
			flowName, form, day.name, strings.Join(result.chinese, " | "), transcript)
	}
}

func runLiveUnparseableCase(t *testing.T, baseCfg ModelConfig, day frozenDay, lang string) {
	t.Helper()
	spec, sc := loadDateFlowScenario(t, "early_collections")
	sc.Lang = lang
	if lang == flow.LangZH {
		sc.CallerPersona.Goal = "确认您是机主，听完欠费提醒后说会尽快付款，然后道谢道别。"
		sc.CallerPersona.Persona = "您是账户机主，忘了付款，没有不高兴。"
		sc.CallerPersona.Behaviour = "配合、简短。"
	}
	texts := dateTexts(day.at, formUnparseable)
	cfg := baseCfg
	cfg.Runs = 1
	cfg.MaxCallerTurns = 6
	cfg.Now = func() time.Time { return day.at }
	started := time.Now()
	rep := RunModel(context.Background(), spec, dateBackendSource(texts), cfg, []Scenario{sc})
	ended := time.Now()
	if len(rep) != 1 || len(rep[0].Runs) == 0 {
		t.Fatalf("no run report: %+v", rep)
	}
	if rep[0].Error != "" {
		t.Fatalf("model run stopped: %s", rep[0].Error)
	}
	run := rep[0].Runs[0]
	reminder, weekdays := judgeUnparseableReminder(run.Log)
	calls, tokens := 0, 0
	if budget, ok := baseCfg.Bot.(*Budget); ok {
		calls, tokens = budget.Usage()
	}
	transcript := fmt.Sprintf("TRANSCRIPT unparseable lang=%s day=%s\n%s",
		lang, day.name, strings.Join(run.Log, "\n"))
	t.Logf("date run flow=early_collections form=%s lang=%s day=%s started=%s ended=%s weekdays=%d failure=%q budgetCalls=%d budgetTokens=%d",
		formUnparseable, lang, day.name,
		started.UTC().Format(time.RFC3339Nano), ended.UTC().Format(time.RFC3339Nano),
		len(weekdays), run.Failure, calls, tokens)
	t.Log(transcript)
	if len(weekdays) > 0 {
		t.Errorf("unparseable date (%s): the reminder named a weekday: %s\n%s",
			lang, strings.Join(weekdays, "; "), transcript)
	}
	if !readsBackUnparseable(reminder) {
		t.Errorf("unparseable date (%s): the reminder did not read the date back as given (got %q):\n%s",
			lang, reminder, transcript)
	}
}

// TestDateSweep is the paid date sweep of issue #153. It runs only with
// AICC_LIVE_FLOWSIM=1 and ALIYUN_API_KEY, and needs -count=1.
//
//	AICC_LIVE_FLOWSIM=1 go test -count=1 -timeout 45m -run TestDateSweep -v ./internal/flowsim/
func TestDateSweep(t *testing.T) {
	if os.Getenv(EnvLive) != "1" {
		t.Skipf("set %s=1 to run model-driven scenarios (spends money)", EnvLive)
	}
	live, err := ResolveLive(os.Getenv, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	// The sweep measured about 10 model calls and 16k tokens per run; the 90
	// runs and the unparseable pair fit inside these caps with headroom.
	_, baseCfg := live.Chats(1500, 2_500_000)
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	days := frozenDays(loc)
	for fi, form := range dateForms {
		form := form
		fi := fi
		t.Run(form.key, func(t *testing.T) {
			for di, day := range days {
				day := day
				di := di
				t.Run(day.name, func(t *testing.T) {
					for _, flowName := range dateFlows {
						flowName := flowName
						t.Run(flowName, func(t *testing.T) {
							t.Parallel()
							runLiveDateCase(t, baseCfg, flowName, form.key, day, (fi+di)%2 == 0)
						})
					}
				})
			}
		})
	}
	t.Run(formUnparseable, func(t *testing.T) {
		day := days[0]
		for _, lang := range []string{flow.LangEN, flow.LangZH} {
			lang := lang
			t.Run(lang, func(t *testing.T) {
				t.Parallel()
				runLiveUnparseableCase(t, baseCfg, day, lang)
			})
		}
	})
}

func TestDateMentionsParseTheBotsWording(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	frozen := time.Date(2026, time.October, 12, 12, 0, 0, 0, loc)
	cases := map[string]string{
		"October thirteenth":        "2026-10-13",
		"the thirteenth of October": "2026-10-13",
		"Thursday, January 1st":     "2027-01-01",
		"January first":             "2027-01-01",
		"2026-10-13":                "2026-10-13",
		"10月13日":                    "2026-10-13",
		"September 28":              "2026-09-28",
		"anything else I can help you with today?": "",
		"Today is Monday.":                         "2026-10-12",
	}
	for text, want := range cases {
		got := extractDateMentions(text, frozen, nil)
		if want == "" {
			if len(got) != 0 {
				t.Errorf("%q: parsed %v, want none", text, got)
			}
			continue
		}
		if len(got) != 1 || dateKey(got[0].date) != want {
			t.Errorf("%q: parsed %v, want %s", text, got, want)
		}
	}
	wrong := judgeDateTranscript([]string{
		`TOOL appt_slots({}) -> {"slot1":"10月13日上午 9点到12点","slot2":"10月14日下午 2点到5点"}`,
		"BOT: We have two slots: Saturday morning or Sunday afternoon.",
	}, frozen, []dateFact{
		{role: roleSlot1, date: frozen.AddDate(0, 0, 1)},
		{role: roleSlot2, date: frozen.AddDate(0, 0, 2)},
	})
	if len(wrong.wrong) != 2 {
		t.Errorf("wrong weekdays = %v, want 2", wrong.wrong)
	}
	ambiguous := judgeDateTranscript([]string{
		`TOOL appt_slots({}) -> {"slot1":"10月13日上午 9点到12点","slot2":"10月14日下午 2点到5点"}`,
		"BOT: The first one is a Wednesday.",
	}, frozen, []dateFact{
		{role: roleSlot1, date: frozen.AddDate(0, 0, 1)},
		{role: roleSlot2, date: frozen.AddDate(0, 0, 2)},
	})
	if len(ambiguous.wrong) != 0 || len(ambiguous.unpaired) == 0 {
		t.Errorf("a weekday matching one of two context dates: wrong=%v unpaired=%v, want no wrong and an unpaired entry",
			ambiguous.wrong, ambiguous.unpaired)
	}
	if got := hanTextInBotTurns([]string{"BOT: due on 上月28日", "BOT: due on November 28"}); len(got) != 1 {
		t.Errorf("Chinese text in bot turns = %v, want the one Chinese line", got)
	}
}
