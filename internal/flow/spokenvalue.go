// SPDX-License-Identifier: Apache-2.0

package flow

import (
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// This file compares a value a slot tool records with a line of the call's
// transcript (#198): "around 4000" against "Around 5000.". It reads numbers,
// amounts and the few date forms of the issue, in Chinese and English, whatever
// the language of the call, and it knows nothing of who said the line or when:
// the application chooses the lines (internal/aicall/value_guard.go).
//
// The transcript is evidence and not the truth, and a false contradiction makes
// the bot ask again what the caller has just said clearly. So a contradiction
// needs one value of the same kind on each side, both fully understood, that
// cannot be the same. Everything else that does not agree is unverified: a form
// that is not understood ("几千", "a couple thousand"), several values with none
// of them corrected, a value inside a range, a thousand left out ("fifteen" for
// 15,000), a date said in another way ("Friday" for a day of the month).
//
// A correction names two values ("五千，不对，四千"). Only what follows the last
// correction counts; a line that ends in one ("五千，不对") says nothing. Of
// several values with no correction the last is taken for agreement, and the
// others prove nothing either way.

// SpokenVerdict is what a line of the transcript says about a recorded value.
type SpokenVerdict int

const (
	// SpokenNothing: the line holds nothing of the value's sort.
	SpokenNothing SpokenVerdict = iota
	SpokenAgrees
	SpokenContradicts
	// SpokenUnverified: the line holds something of the sort, and it neither
	// agrees nor contradicts for certain.
	SpokenUnverified
)

// spokenKind is what a number counts. Numbers and amounts are one kind; the
// others are dates and spans of time, and a value of one of them says nothing
// about a value of another.
type spokenKind string

const (
	spokenNumber  spokenKind = "number"
	spokenDay     spokenKind = "day"     // of the month
	spokenMonth   spokenKind = "month"   // of the year
	spokenWeekday spokenKind = "weekday" // 1 is Monday
	spokenWeek    spokenKind = "week"    // 0 is this one, 1 the next
	spokenMonthAt spokenKind = "monthAt" // the same, for a month
	spokenDays    spokenKind = "days"
	spokenWeeks   spokenKind = "weeks"
	spokenMonths  spokenKind = "months"
	spokenYears   spokenKind = "years"
)

// spokenFact is one value in a text, a range when lo and hi differ.
type spokenFact struct {
	kind   spokenKind
	lo, hi float64
	// scale is the largest unit it was said in (1000 for "5k"), 1 for none.
	scale      float64
	start, end int
}

func (f spokenFact) equals(g spokenFact) bool {
	return math.Abs(f.lo-g.lo) < 1e-6 && math.Abs(f.hi-g.hi) < 1e-6
}

func (f spokenFact) overlaps(g spokenFact) bool { return f.lo <= g.hi && g.lo <= f.hi }

// spokenText is a text as read.
type spokenText struct {
	facts []spokenFact
	// isUnclear says it holds a number that was not understood.
	isUnclear bool
	// corrections are where its corrections end, in order.
	corrections []int
}

// HasSpokenValue reports whether a slot value holds anything
// CompareSpokenValue can compare: a number, an amount or a date.
func HasSpokenValue(value string) bool { return len(readSpoken(value).facts) > 0 }

// CompareSpokenValue says whether text, a line of the transcript, agrees with
// value, contradicts it, or neither.
func CompareSpokenValue(value, text string) SpokenVerdict {
	v, t := readSpoken(value), readSpoken(text)
	isDate, isNumber := false, false
	for _, f := range v.facts {
		isDate = isDate || f.kind != spokenNumber
		isNumber = isNumber || f.kind == spokenNumber
	}
	isOfSort := func(f spokenFact) bool {
		return f.kind == spokenNumber && isNumber || f.kind != spokenNumber && isDate
	}
	said := slices.DeleteFunc(slices.Clone(t.facts), func(f spokenFact) bool { return !isOfSort(f) })
	if len(said) == 0 {
		if t.isUnclear && isNumber {
			return SpokenUnverified
		}
		return SpokenNothing
	}
	if n := len(t.corrections); n > 0 {
		said = slices.DeleteFunc(said, func(f spokenFact) bool { return f.start < t.corrections[n-1] })
		if len(said) == 0 {
			return SpokenUnverified
		}
	}

	verdict := SpokenUnverified
	for _, kind := range kindsOf(v.facts) {
		recorded, heard := ofKind(v.facts, kind), ofKind(said, kind)
		if len(recorded) != 1 || len(heard) == 0 {
			continue
		}
		r, last := recorded[0], heard[len(heard)-1]
		switch {
		case r.equals(last) && (len(heard) == 1 || !t.isUnclear):
			verdict = SpokenAgrees
		case len(heard) == 1 && !t.isUnclear && !r.overlaps(last) && !isThousandLeftOut(r, last):
			return SpokenContradicts
		}
	}
	return verdict
}

// isThousandLeftOut reports whether one of two amounts is the other with its
// unit left unsaid: "fifteen" for 15,000, "四十" for 四十万.
func isThousandLeftOut(a, b spokenFact) bool {
	if a.kind != spokenNumber {
		return false
	}
	if a.lo > b.lo {
		a, b = b, a
	}
	if a.scale != 1 || a.lo <= 0 || a.lo >= 100 {
		return false
	}
	ratio := b.lo / a.lo
	return ratio == 1e3 || ratio == 1e4
}

func kindsOf(facts []spokenFact) []spokenKind {
	var kinds []spokenKind
	for _, f := range facts {
		if !slices.Contains(kinds, f.kind) {
			kinds = append(kinds, f.kind)
		}
	}
	return kinds
}

func ofKind(facts []spokenFact, kind spokenKind) []spokenFact {
	var out []spokenFact
	for _, f := range facts {
		if f.kind == kind {
			out = append(out, f)
		}
	}
	return out
}

var (
	spokenThousands = regexp.MustCompile(`(\d)[,，](\d{3})`)
	// zhDecimal is a decimal said aloud, with the unit that tells it from a
	// time of day: "三点五万", and not "三点五十".
	zhDecimal = regexp.MustCompile(`([零一二两三四五六七八九十\d]+)点([零一二三四五六七八九\d]+)( ?[万亿])`)
	// spokenQuestionForms contain a correction's words and are none.
	spokenQuestionForms = strings.NewReplacer("对不对", "，", "是不是", "，", "没错", "，", "不好意思", "，")

	zhWeekday = regexp.MustCompile(`(?:周|星期|礼拜)([一二三四五六日天])`)
	zhWeek    = regexp.MustCompile(`(上上|下下|上|下|这|本)一?个?(?:周|星期|礼拜)`)
	zhMonthAt = regexp.MustCompile(`(上上|下下|上|下|这|本)一?个?月`)
	enWeekday = regexp.MustCompile(`\b(mon|tues|wednes|thurs|fri|satur|sun)days?\b`)
	enPeriod  = regexp.MustCompile(`\b(last|this|next) (week|month)\b`)

	// spokenCorrection is a correction said between two values. "不是" and "no"
	// are one only when they stand alone or lead straight to the new value.
	spokenCorrection = regexp.MustCompile(`不对|不不|说错|错了|[哦噢啊]不|应该是|改成|不是[，,。.\s]|不是，?是|不[，,。]` +
		`|\bno[,.!]|\bno (?:it'?s )?|\bsorry\b|\bactually\b|\bi mean\b|\bmake that\b|\brather\b|\bwait\b`)
	spokenNotThis = regexp.MustCompile(`(?:不是|\bnot )\s*$`)
	spokenNoMore  = regexp.MustCompile(`^(?:more|less|problem|idea|one|need|longer|later)\b`)

	spokenRangeJoin   = regexp.MustCompile(`^\s*(?:到|至|或者?|还是|-|~|～|—+|to|or)\s*$`)
	spokenBetweenJoin = regexp.MustCompile(`^\s*(?:和|与|and)\s*$`)
	spokenBetween     = regexp.MustCompile(`\bbetween\s*$`)

	spokenUnitSuffix = regexp.MustCompile(`^\s*(?:(号|日)|(个月|months?\b)|(月)|(天|days?\b)|(个?(?:星期|周|礼拜)|weeks?\b)|(年|years?\b))`)
	enDaySuffix      = regexp.MustCompile(`^(?:st|nd|rd|th)\b`)
	enMonthBefore    = regexp.MustCompile(`\b(jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec)` +
		`(?:uary|ruary|ch|il|e|y|ust|t|tember|ober|ember)?\.? (?:the )?$`)
	// spokenNoCount follows a number that counts nothing here: a time of day,
	// or 十分.
	spokenNoCount = regexp.MustCompile(`^\s*(?:点|分|o'?clock|[ap]\.?m\b)`)
	zhOrdinal     = regexp.MustCompile(`(?:第|百分之)$`)
	enVague       = regexp.MustCompile(`\b(?:couple|few|several|dozens?|half a|hundreds|thousands|millions)\b`)
)

var (
	spokenWeekdays = map[string]float64{"一": 1, "二": 2, "三": 3, "四": 4, "五": 5, "六": 6, "日": 7, "天": 7,
		"mon": 1, "tues": 2, "wednes": 3, "thurs": 4, "fri": 5, "satur": 6, "sun": 7}
	spokenPeriods = map[string]float64{"上上": -2, "上": -1, "这": 0, "本": 0, "下": 1, "下下": 2,
		"last": -1, "this": 0, "next": 1}
	spokenMonthNames = map[string]float64{"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6,
		"jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12}
)

// maxNumberWords is more words than any number a caller says is made of: it
// keeps a long utterance from being read again from each of its words.
const maxNumberWords = 24

// before is the end of the text ahead of i, as much as any pattern here needs.
func before(s string, i int) string { return s[max(0, i-32):i] }

// readSpoken finds the values of a text.
func readSpoken(text string) spokenText {
	s := strings.ToLower(text)
	s = strings.Map(func(r rune) rune {
		if r >= '０' && r <= '９' {
			return r - '０' + '0'
		}
		return r
	}, s)
	// Twice: one pass takes every other comma of 1,234,567.
	s = spokenThousands.ReplaceAllString(spokenThousands.ReplaceAllString(s, "$1$2"), "$1$2")
	s = spokenQuestionForms.Replace(s)
	s = zhDecimal.ReplaceAllStringFunc(s, writeDecimal)

	var out spokenText
	s = out.readCalendar(s)
	out.isUnclear = enVague.MatchString(s)
	out.readNumbers(s)
	out.joinRanges(s)
	out.readCorrections(s)
	// A bare number under ten counts nothing worth comparing: "一个", "this
	// one", the 星 of 三星, the "five" of "five, no, four thousand".
	out.facts = slices.DeleteFunc(out.facts, func(f spokenFact) bool {
		return f.kind == spokenNumber && f.scale == 1 && f.hi < 10
	})
	slices.SortStableFunc(out.facts, func(a, b spokenFact) int { return a.start - b.start })
	return out
}

// writeDecimal writes a zhDecimal in figures: "三点五万" is "3.5万". One whose
// whole part is no numeral stays as it is.
func writeDecimal(said string) string {
	m := zhDecimal.FindStringSubmatch(said)
	whole, err := strconv.Atoi(m[1])
	if err != nil {
		f, end, isUnclear := readZHNumber(m[1], 0)
		if end != len(m[1]) || isUnclear || f.lo != f.hi {
			return said
		}
		whole = int(f.lo)
	}
	fraction := strings.Map(func(r rune) rune {
		if zhDigits[r] != 0 {
			return '0' + rune(max(zhDigits[r], 0))
		}
		return r
	}, m[2])
	return strconv.Itoa(whole) + "." + fraction + m[3]
}

// readCalendar takes the weekdays and the weeks and months counted from this
// one, and returns the text with them blanked, so that "周五" is no number.
func (t *spokenText) readCalendar(s string) string {
	blanked := []byte(s)
	add := func(kind spokenKind, value float64, at []int) {
		t.facts = append(t.facts, spokenFact{kind: kind, lo: value, hi: value, scale: 1, start: at[0], end: at[1]})
		for i := at[0]; i < at[1]; i++ {
			blanked[i] = ' '
		}
	}
	for _, m := range zhWeekday.FindAllStringSubmatchIndex(s, -1) {
		// "一周五天" is a week and five days.
		if before, _ := utf8.DecodeLastRuneInString(s[:m[0]]); zhDigits[before] == 0 && before != '个' {
			add(spokenWeekday, spokenWeekdays[s[m[2]:m[3]]], m)
		}
	}
	for _, m := range zhWeek.FindAllStringSubmatchIndex(s, -1) {
		add(spokenWeek, spokenPeriods[s[m[2]:m[3]]], m)
	}
	for _, m := range zhMonthAt.FindAllStringSubmatchIndex(s, -1) {
		add(spokenMonthAt, spokenPeriods[s[m[2]:m[3]]], m)
	}
	for _, m := range enWeekday.FindAllStringSubmatchIndex(s, -1) {
		add(spokenWeekday, spokenWeekdays[s[m[2]:m[3]]], m)
	}
	for _, m := range enPeriod.FindAllStringSubmatchIndex(s, -1) {
		kind := spokenWeek
		if s[m[4]:m[5]] == "month" {
			kind = spokenMonthAt
		}
		add(kind, spokenPeriods[s[m[2]:m[3]]], m)
	}
	return string(blanked)
}

// readNumbers takes the numbers, each with what it counts.
func (t *spokenText) readNumbers(s string) {
	for i := 0; i < len(s); {
		f, end, isUnclear := readZHNumber(s, i)
		if end == i {
			f, end, isUnclear = readENNumber(s, i)
		}
		if end == i {
			_, size := utf8.DecodeRuneInString(s[i:])
			i += size
			continue
		}
		start := i
		i = end
		if isUnclear {
			t.isUnclear = true
			continue
		}
		if f.scale == 0 || zhOrdinal.MatchString(before(s, start)) || spokenNoCount.MatchString(s[end:]) {
			continue
		}
		f.start, f.end = start, end
		if f.kind == "" {
			f.kind = spokenNumber
		}
		if m := spokenUnitSuffix.FindStringSubmatchIndex(s[end:]); m != nil && f.kind != spokenDay {
			for n, kind := range []spokenKind{spokenDay, spokenMonths, spokenMonth, spokenDays, spokenWeeks, spokenYears} {
				if m[2*n+2] >= 0 {
					f.kind = kind
				}
			}
			f.end = end + m[1]
			// "一年半", "三个月半".
			if half := "半"; m[2] < 0 && m[6] < 0 && strings.HasPrefix(s[f.end:], half) {
				f.lo, f.hi, f.end = f.lo+0.5, f.hi+0.5, f.end+len(half)
			}
			i = f.end
		} else if m := enDaySuffix.FindStringIndex(s[end:]); m != nil {
			f.kind, f.end = spokenDay, end+m[1]
			i = f.end
		} else if n := len(t.facts); n > 0 && t.facts[n-1].kind == spokenMonth && t.facts[n-1].end == start &&
			f.scale == 1 && f.hi <= 31 && !strings.HasPrefix(s[end:], "个") {
			// "十二月十五", with no 号.
			f.kind = spokenDay
		}
		if m := enMonthBefore.FindStringSubmatch(before(s, start)); m != nil && f.scale == 1 && f.hi <= 31 {
			f.kind = spokenDay
			t.facts = append(t.facts, spokenFact{kind: spokenMonth, lo: spokenMonthNames[m[1]],
				hi: spokenMonthNames[m[1]], scale: 1, start: start, end: start})
		}
		t.facts = append(t.facts, f)
	}
}

// joinRanges makes one range of two values with "to", "or" or "到" between
// them, or "and" after "between": "三到五千", "between four and five thousand".
// The first takes the unit of the second when it was said without one.
func (t *spokenText) joinRanges(s string) {
	var out []spokenFact
	slices.SortStableFunc(t.facts, func(a, b spokenFact) int { return a.start - b.start })
	for _, f := range t.facts {
		if n := len(out); n > 0 && out[n-1].end <= f.start {
			a, between := out[n-1], s[out[n-1].end:f.start]
			isJoined := spokenRangeJoin.MatchString(between) || spokenBetweenJoin.MatchString(between) &&
				(spokenBetween.MatchString(before(s, a.start)) || strings.HasPrefix(s[f.end:], "之间"))
			if isJoined && (a.kind == f.kind || a.kind == spokenNumber && a.scale == 1) {
				if a.scale == 1 && f.scale > 1 && a.hi*f.scale <= f.hi {
					a.lo, a.hi = a.lo*f.scale, a.hi*f.scale
				}
				if a.lo <= f.hi {
					out[n-1] = spokenFact{kind: f.kind, lo: a.lo, hi: f.hi, scale: max(a.scale, f.scale),
						start: a.start, end: f.end}
					continue
				}
			}
		}
		out = append(out, f)
	}
	t.facts = out
}

// readCorrections finds where the speaker took a value back. "不是五千" and "not
// 5000" name a value to deny it: it is dropped, or, after another value, where
// "五千不是四千" may be either, the text is unclear.
func (t *spokenText) readCorrections(s string) {
	for i := 0; i < len(t.facts); i++ {
		f := t.facts[i]
		if f.kind == spokenNumber && f.scale == 1 && f.hi < 10 || !spokenNotThis.MatchString(before(s, f.start)) {
			continue
		}
		if i > 0 {
			t.isUnclear = true
			continue
		}
		t.facts = slices.Delete(t.facts, i, i+1)
		i--
	}
	for _, m := range spokenCorrection.FindAllStringIndex(s, -1) {
		if s[m[0]:m[1]] == "no " && spokenNoMore.MatchString(s[m[1]:]) {
			continue
		}
		t.corrections = append(t.corrections, m[1])
	}
}

var (
	zhDigits = map[rune]float64{'零': -1, '〇': -1, '一': 1, '二': 2, '两': 2, '三': 3, '四': 4, '五': 5, '六': 6,
		'七': 7, '八': 8, '九': 9}
	zhScales  = map[rune]float64{'十': 10, '百': 100, '千': 1e3, '万': 1e4, '亿': 1e8}
	asciiForm = regexp.MustCompile(`^\d+(?:\.\d+)?`)
)

// zhToken is one digit, figure or unit of a Chinese numeral.
type zhToken struct {
	r     rune
	value float64
	scale float64
}

// readZHNumber reads the Chinese numeral at i ("一万五", "两三千", "5千", "一零零一");
// end is i when there is none, and scale is 0 on one that is no number ("千万别").
func readZHNumber(s string, i int) (f spokenFact, end int, isUnclear bool) {
	var tokens []zhToken
	isVague, isHan, isSoftEnd := false, false, false
	end = i
	for end < len(s) {
		r, size := utf8.DecodeRuneInString(s[end:])
		switch {
		case zhDigits[r] != 0:
			tokens = append(tokens, zhToken{r: r, value: max(zhDigits[r], 0)})
			isHan = true
		case zhScales[r] != 0:
			tokens = append(tokens, zhToken{r: r, scale: zhScales[r]})
			isHan = true
		case strings.ContainsRune("几多来余数半", r):
			if len(tokens) == 0 && r != '几' && r != '数' {
				return f, i, false
			}
			// "五千多" is about 5000; "十几", "十多万" and "几千" are not known.
			next, _ := utf8.DecodeRuneInString(s[end+size:])
			switch {
			case zhScales[next] != 0:
				isVague = true
			case len(tokens) == 0:
				return f, i, false
			case r == '几' || r == '半':
				isVague = isVague || tokens[len(tokens)-1].scale > 0
				isSoftEnd = true
			default:
				isSoftEnd = true
			}
		default:
			number := asciiForm.FindString(s[end:])
			if number == "" {
				isSoftEnd = true
				break
			}
			size = len(number)
			value, _ := strconv.ParseFloat(number, 64)
			tokens = append(tokens, zhToken{r: '0', value: value})
			// A space may stand between a figure and its unit: "5 千".
			rest := strings.TrimLeft(s[end+size:], " ")
			if next, _ := utf8.DecodeRuneInString(rest); zhScales[next] != 0 {
				size = len(s) - end - len(rest)
			}
		}
		if isSoftEnd {
			break
		}
		end += size
	}
	switch {
	case !isHan && !isVague:
		return f, i, false
	case isVague:
		return f, end, true
	case tokens[0].scale > 0 && tokens[0].r != '十':
		return f, end, len(tokens) > 1 && tokens[1].scale == 0
	}

	// 两三千, 三五千, 两三个月: a range of two neighbouring digits.
	if len(tokens) >= 2 && isHanDigit(tokens[0]) && isHanDigit(tokens[1]) &&
		(len(tokens) == 2 || tokens[2].scale > 0) {
		a, b := tokens[0].value, tokens[1].value
		if b != a+1 && (a != 3 || b != 5) {
			return f, end, true
		}
		scale := 1.0
		for _, token := range tokens[2:] {
			if token.scale == 0 {
				return f, end, true
			}
			scale *= token.scale
		}
		return spokenFact{lo: a * scale, hi: b * scale, scale: scale}, end, false
	}
	value, scale, ok := zhValue(tokens)
	if ok && isShorthand(tokens) {
		// "五千三个月" is 5000 and three months, not 5300.
		next, _ := utf8.DecodeRuneInString(strings.TrimLeft(s[end:], " "))
		ok = !strings.ContainsRune("个月天周年号日台部位", next) || next == utf8.RuneError
	}
	return spokenFact{lo: value, hi: value, scale: scale}, end, !ok
}

func isHanDigit(t zhToken) bool { return t.scale == 0 && t.r != '0' && t.value > 0 }

// isShorthand says a numeral leaves out its last unit: 一千五, 一万五.
func isShorthand(tokens []zhToken) bool {
	n := len(tokens)
	return n >= 2 && tokens[n-1].scale == 0 && tokens[n-1].value > 0 && tokens[n-1].value < 10 && tokens[n-2].scale >= 100
}

// zhValue is what a numeral's tokens add up to.
func zhValue(tokens []zhToken) (value, scale float64, ok bool) {
	scale = 1
	isDigits := !slices.ContainsFunc(tokens, func(t zhToken) bool { return t.scale > 0 })
	if isDigits && len(tokens) > 1 {
		// Digits said one by one: 一零零八.
		for _, t := range tokens {
			if t.r == '0' || len(tokens) < 3 {
				return 0, 1, false
			}
			value = value*10 + t.value
		}
		return value, 1, true
	}
	section, digit, isDigit, lastScale := 0.0, 0.0, false, math.Inf(1)
	for _, t := range tokens {
		switch {
		case t.scale == 0:
			if isDigit && digit > 0 {
				return 0, 1, false
			}
			digit, isDigit = t.value, true
		case t.scale >= 1e4:
			section += digit
			if section == 0 {
				return 0, 1, false
			}
			value = (value + section) * t.scale
			if t.scale == 1e4 && scale >= 1e8 {
				return 0, 1, false
			}
			section, digit, isDigit, lastScale = 0, 0, false, t.scale
			scale = max(scale, t.scale)
		default:
			if !isDigit || digit == 0 {
				if t.scale != 10 || isDigit {
					return 0, 1, false
				}
				digit = 1
			}
			if t.scale >= lastScale && lastScale < 1e4 {
				return 0, 1, false
			}
			section += digit * t.scale
			digit, isDigit, lastScale = 0, false, t.scale
			scale = max(scale, t.scale)
		}
	}
	if isShorthand(tokens) {
		digit *= lastScale / 10
	}
	if scale == 10 {
		scale = 1
	}
	return value + section + digit, scale, true
}

var (
	enUnits = map[string]float64{"zero": 0, "one": 1, "two": 2, "three": 3, "four": 4, "five": 5, "six": 6,
		"seven": 7, "eight": 8, "nine": 9}
	enTeens = map[string]float64{"ten": 10, "eleven": 11, "twelve": 12, "thirteen": 13, "fourteen": 14, "fifteen": 15,
		"sixteen": 16, "seventeen": 17, "eighteen": 18, "nineteen": 19}
	enTens = map[string]float64{"twenty": 20, "thirty": 30, "forty": 40, "fifty": 50, "sixty": 60, "seventy": 70,
		"eighty": 80, "ninety": 90}
	enScales   = map[string]float64{"thousand": 1e3, "grand": 1e3, "k": 1e3, "million": 1e6}
	enOrdinals = map[string]float64{"first": 1, "second": 2, "third": 3, "fourth": 4, "fifth": 5, "sixth": 6,
		"seventh": 7, "eighth": 8, "ninth": 9, "tenth": 10, "eleventh": 11, "twelfth": 12, "thirteenth": 13,
		"fourteenth": 14, "fifteenth": 15, "sixteenth": 16, "seventeenth": 17, "eighteenth": 18, "nineteenth": 19,
		"twentieth": 20, "thirtieth": 30, "fortieth": 40, "fiftieth": 50}
	enWord = regexp.MustCompile(`^(?:\d+(?:\.\d+)?|[a-z]+)`)
	enGap  = regexp.MustCompile(`^(?: |-)?`)
)

// readENNumber reads the number at i in figures or English words ("5000", "5k",
// "four and a half thousand", "the fourteenth"); end is i when there is none.
func readENNumber(s string, i int) (f spokenFact, end int, isUnclear bool) {
	if i > 0 && (isASCIIWord(s[i-1]) || s[i-1] == '.') {
		return f, i, false
	}
	type word struct {
		text string
		end  int
	}
	var words []word
	for at := i; len(words) < maxNumberWords; {
		w := enWord.FindString(s[at:])
		if w == "" {
			break
		}
		at += len(w)
		words = append(words, word{w, at})
		if w[0] >= '0' && w[0] <= '9' {
			// "5k": the unit follows with no gap.
			if at < len(s) && s[at] == 'k' {
				continue
			}
		}
		gap := enGap.FindString(s[at:])
		if gap == "" {
			break
		}
		at += len(gap)
	}
	if len(words) == 0 {
		return f, i, false
	}

	// Digits said one by one: "one zero zero one".
	digits, n := 0.0, 0
	for ; n < len(words); n++ {
		unit, ok := enUnits[words[n].text]
		if !ok {
			break
		}
		digits = digits*10 + unit
	}
	if n >= 3 {
		return spokenFact{lo: digits, hi: digits, scale: 1}, words[n-1].end, false
	}

	total, group, hasGroup, scale, last := 0.0, 0.0, false, 1.0, math.Inf(1)
	n = 0
loop:
	for ; n < len(words); n++ {
		w := words[n].text
		number, isFigure := strconv.ParseFloat(w, 64)
		unit, isUnit := enUnits[w]
		teen, isTeen := enTeens[w]
		ten, isTen := enTens[w]
		ordinal, isOrdinal := enOrdinals[w]
		under100 := math.Mod(group, 100)
		switch {
		case isFigure == nil && w[0] <= '9':
			if n > 0 {
				break loop
			}
			group, hasGroup = number, true
		case isUnit && (!hasGroup || under100 == 0 || under100 >= 20 && math.Mod(group, 10) == 0):
			group, hasGroup = group+unit, true
		case isTeen && (!hasGroup || under100 == 0):
			group, hasGroup = group+teen, true
		case isTen && (!hasGroup || under100 == 0):
			group, hasGroup = group+ten, true
		case isUnit || isTeen || isTen:
			isUnclear = true
			break loop
		case isOrdinal && !hasGroup && total == 0 && ordinal > 3,
			isOrdinal && hasGroup && total == 0 && ordinal < 10 && group >= 20 && under100 == group:
			return spokenFact{kind: spokenDay, lo: group + ordinal, hi: group + ordinal, scale: 1}, words[n].end, false
		case w == "hundred" && hasGroup && group > 0 && group < 100:
			group *= 100
			scale = max(scale, 100)
		case w == "point" && hasGroup && group == math.Trunc(group) && n+1 < len(words) && isENDigit(words[n+1].text):
			// "four point two five thousand".
			for place := 0.1; n+1 < len(words) && isENDigit(words[n+1].text); place /= 10 {
				n++
				group += enUnits[words[n].text] * place
			}
		case enScales[w] != 0 && hasGroup && enScales[w] < last:
			total += group * enScales[w]
			last = enScales[w]
			scale = max(scale, last)
			group, hasGroup = 0, false
		case enScales[w] != 0 && hasGroup:
			isUnclear = true
			break loop
		case w == "a" && !hasGroup && total == 0 && n+1 < len(words) &&
			(words[n+1].text == "hundred" || words[n+1].text != "k" && enScales[words[n+1].text] != 0):
			group, hasGroup = 1, true
		case w == "and" && hasGroup && n+2 < len(words) && words[n+1].text == "a" && words[n+2].text == "half":
			group += 0.5
			n += 2
		case w == "and" && hasGroup && group >= 100 && under100 == 0 && n+1 < len(words) && isUnderHundred(words[n+1].text) &&
			!spokenBetween.MatchString(before(s, i)):
		default:
			break loop
		}
	}
	if n == 0 {
		return f, i, false
	}
	if isUnclear {
		return f, words[n].end, true
	}
	return spokenFact{lo: total + group, hi: total + group, scale: scale}, words[n-1].end, false
}

func isENDigit(w string) bool {
	_, ok := enUnits[w]
	return ok
}

func isUnderHundred(w string) bool {
	return enUnits[w] > 0 || enTeens[w] > 0 || enTens[w] > 0
}

func isASCIIWord(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= '0' && b <= '9'
}
