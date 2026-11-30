// SPDX-License-Identifier: Apache-2.0

package leadjudge

// The shape of the callee's side of a call, counted in code (design 10
// section 11.1). A phone's call assistant that answers for its owner and plays
// the customer never says what it is: read as text it is a careful customer
// who asks one question after another. What gives it away is its shape, which
// the model cannot count reliably from the transcript: the same long sentence
// said again word for word, a run of questions, no short spoken reply. Two
// shapes decide the call in code, in this order: a verbatim repeat, then a run
// of long question turns with no short reply after the greeting. Every other
// call reaches the model, with the counts as facts beside the transcript.
//
// Lengths are counted in the call language's unit: normalised runes on a
// Chinese call, where one Han character is about one word, and words on any
// other, where ten letters are two or three words ("how much is it", "sorry,
// what was that" are things a person says twice).

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// minRepeatedRunes is the shortest callee sentence, in the call language's
// unit (runes on a Chinese call, words on any other), whose verbatim repeat in
// a later turn decides MACHINE in code. Provisional: it was set from one
// deployment's labelled sample of Chinese calls, on which no call outside the
// assistant set repeated a normalised sentence this long in two turns, while
// shorter repeats occur in ordinary calls, people and voicemail alike. It
// awaits more field shape statistics and may move.
const minRepeatedRunes = 10

// shortTurnSize is the longest callee turn, in the call language's unit,
// counted as a short spoken reply.
const shortTurnSize = 5

// The assistant-shape rule's lines: a call is MACHINE in code when the callee
// took at least minShapeTurns turns, at least minShapeQuestions of them ending
// in a question, with a median turn of at least minShapeMedian (the call
// language's unit), and at most maxShapeShortReplies turns of shortTurnSize or
// fewer after the first shapeGreetingTurns (the greeting exchange, where an
// assistant says "hello" too). A person who asks many questions answers in
// short turns somewhere; an assistant playing the customer does not.
// Provisional: the numbers were set from one deployment's labelled sample of
// Chinese calls, on which the rule fired on no call labelled as not a machine,
// and they await more field shape statistics. On any other call the same
// numbers are applied in words, where they are not calibrated.
const (
	minShapeTurns        = 6
	minShapeQuestions    = 4
	minShapeMedian       = 10
	maxShapeShortReplies = 1
	shapeGreetingTurns   = 2
)

// keypadPrefix starts the callee row a keypress writes (internal/aicall's
// recorder: "[keypad] N"). It is not speech, so it is never a turn.
const keypadPrefix = "[keypad]"

// foldWidth folds the full-width forms (U+FF01 to U+FF5E) to their ASCII
// counterparts, so "ＯＫ？" and "OK?" read alike. internal/aicall has its own;
// this package does not import it.
func foldWidth(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 0xFF01 && r <= 0xFF5E {
			return r - 0xFEE0
		}
		return r
	}, s)
}

// isKept reports whether r is part of a sentence's normalised form: a letter,
// a digit or a Han character.
func isKept(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.Is(unicode.Han, r)
}

// normalise is the form sentences are compared in: full-width folded, lower
// case, and only letters, digits and Han characters kept, so punctuation,
// spacing and a transcriber's choice of width do not tell two sayings apart.
func normalise(s string) string {
	var b strings.Builder
	for _, r := range foldWidth(s) {
		if isKept(r) {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

// wordCount counts the words of a folded sentence: runs of kept runes, an
// apostrophe joining ("I'll" is one).
func wordCount(s string) int {
	return len(strings.FieldsFunc(s, func(r rune) bool { return !isKept(r) && r != '\'' && r != '’' }))
}

// isSentenceEnd reports whether r, after folding, ends a sentence. The full
// stop "." does not: it is also a decimal point, and English sentences stay
// whole until a question mark, an exclamation mark, a semicolon or the turn's
// end.
func isSentenceEnd(r rune) bool {
	switch r {
	case '。', '!', '?', ';', '\n', '\r':
		return true
	}
	return false
}

// sentence is one callee sentence in normalised form, its length in the call
// language's unit, and the rune that ended it (0 at the end of its turn).
type sentence struct {
	norm string
	size int
	end  rune
}

// sentencesOf splits one callee turn into its sentences, empty ones dropped.
// lang ("zh" or "en") picks the unit of their length.
func sentencesOf(text, lang string) []sentence {
	text = foldWidth(text)
	var out []sentence
	add := func(piece string, end rune) {
		n := normalise(piece)
		if n == "" {
			return
		}
		size := runes(n)
		if lang != "zh" {
			size = wordCount(piece)
		}
		out = append(out, sentence{norm: n, size: size, end: end})
	}
	start := 0
	for i, r := range text {
		if isSentenceEnd(r) {
			add(text[start:i], r)
			start = i + utf8.RuneLen(r)
		}
	}
	add(text[start:], 0)
	return out
}

// turn is one callee row that carries words. stretch counts the bot lines
// before it, so two turns of one stretch had no bot line between them: a
// sentence said again only after the bot spoke counts as said again.
type turn struct {
	stretch   int
	size      int
	sentences []sentence
}

// calleeTurns reads the callee's spoken turns in order. A keypad row, and a
// row with no letter or digit, is not one.
func calleeTurns(in []line, lang string) []turn {
	var out []turn
	stretch := 0
	for _, l := range in {
		if !l.isCallee {
			stretch++
			continue
		}
		if strings.HasPrefix(l.text, keypadPrefix) {
			continue
		}
		ss := sentencesOf(l.text, lang)
		if len(ss) == 0 {
			continue
		}
		size := 0
		for _, s := range ss {
			size += s.size
		}
		out = append(out, turn{stretch: stretch, size: size, sentences: ss})
	}
	return out
}

// repeat is how often one sentence was said: in how many stretches, the last
// one it was counted in, and its length.
type repeat struct {
	times, last, size int
}

// repeats counts, for every callee sentence, the stretches it was said in. A
// sentence said twice inside one turn, or in two turns with no bot line
// between them, is counted once.
func repeats(turns []turn) map[string]repeat {
	out := map[string]repeat{}
	for _, t := range turns {
		for _, s := range t.sentences {
			r, seen := out[s.norm]
			if seen && r.last == t.stretch {
				continue
			}
			out[s.norm] = repeat{times: r.times + 1, last: t.stretch, size: max(r.size, s.size)}
		}
	}
	return out
}

// repetition is the code's half of the machine check: the most times one
// callee sentence of at least minRepeatedRunes was said in separate turns, and
// that sentence's length. Two or more is not something a person does on a
// phone; below two there is no repetition.
func repetition(turns []turn) (times, size int) {
	for _, r := range repeats(turns) {
		if r.size < minRepeatedRunes || r.times < 2 {
			continue
		}
		if r.times > times || (r.times == times && r.size > size) {
			times, size = r.times, r.size
		}
	}
	return times, size
}

// repetitionReason is the reason written with the MACHINE decided in code for
// a callee who said the same long sentence again. The sentence is not quoted.
func repetitionReason(lang string, times int) string {
	if lang == "zh" {
		return fmt.Sprintf("由重复判定：被叫在不同的轮次里把同一句长句一字不差地说了%d次，真人打电话不会这样。", times)
	}
	return fmt.Sprintf("Decided by repetition: the callee said the same long sentence word for word %d times, each in a separate turn, which a person on a phone does not do.", times)
}

// hasAssistantShape is the code's second machine check, after repetition:
// whether the callee's turns have a call assistant's shape (the lines above),
// with what it counted: turns, question turns, the median turn and the short
// replies after the greeting exchange. The short replies here leave the
// greeting out; the shortTurns fact the model reads counts every turn.
func hasAssistantShape(turns []turn, lang string) (ok bool, t, q, m, s int) {
	t, m = len(turns), medianSize(turns)
	for i, tn := range turns {
		if isQuestion(tn.sentences[len(tn.sentences)-1], lang) {
			q++
		}
		if i >= shapeGreetingTurns && tn.size <= shortTurnSize {
			s++
		}
	}
	ok = t >= minShapeTurns && q >= minShapeQuestions && m >= minShapeMedian && s <= maxShapeShortReplies
	return ok, t, q, m, s
}

// shapeReason is the reason written with the MACHINE the shape rule decides:
// what it counted, in the call's language, quoting nothing.
func shapeReason(lang string, t, q, m, s int) string {
	if lang == "zh" {
		short := "问候之后没有一句简短的口语回答"
		if s > 0 {
			short = fmt.Sprintf("问候之后只有%d句简短的口语回答", s)
		}
		return fmt.Sprintf("由说话方式判定：被叫说了%d轮，其中%d轮是问句，发言普遍很长（中位长度%d个字），%s，这是扮成客户的来电助理，不是真人。", t, q, m, short)
	}
	short := "no short spoken reply"
	switch {
	case s == 1:
		short = "only one short spoken reply"
	case s > 1:
		short = fmt.Sprintf("only %d short spoken replies", s)
	}
	return fmt.Sprintf("Decided by shape: %d callee turns, %d of them questions, long turns (median %d words) and %s after the greeting, which is a call assistant playing the customer, not a person.", t, q, m, short)
}

// callFacts are what the model is told about the callee's side of the call
// beside the transcript, counted over the whole call, not the part of it the
// prompt keeps. They are data about who is speaking; the system prompt says
// how to weigh them.
type callFacts struct {
	// botSec is the CDR's time with the bot; 0 is unknown and not shown.
	botSec int
	// turns, questions and shortTurns count the callee's spoken turns, those
	// that end in a question and those of shortTurnSize or fewer.
	turns, questions, shortTurns int
	// medianTurn is the median length of the callee's turns, in the call
	// language's unit: an assistant's turns are long, a person's short, however
	// many questions either asks. 0 when there is no turn.
	medianTurn int
	// longestRepeat is the length of the longest callee sentence said in more
	// than one turn below minRepeatedRunes (greetings and sounds aside); 0
	// when none was.
	longestRepeat int
	// isNearRepeat: two callee sentences of minRepeatedRunes or more, said in
	// separate turns, are nearly the same without being the same.
	isNearRepeat bool
}

// factsOf counts the facts of a call.
func factsOf(turns []turn, lang string, botSec int) callFacts {
	f := callFacts{botSec: max(botSec, 0), turns: len(turns), medianTurn: medianSize(turns)}
	for _, t := range turns {
		if isQuestion(t.sentences[len(t.sentences)-1], lang) {
			f.questions++
		}
		if t.size <= shortTurnSize {
			f.shortTurns++
		}
	}
	for norm, r := range repeats(turns) {
		if r.times >= 2 && r.size < minRepeatedRunes && r.size > f.longestRepeat && !isSounds(norm) {
			f.longestRepeat = r.size
		}
	}
	f.isNearRepeat = hasNearRepeat(turns)
	return f
}

// medianSize is the median length of the turns, the mean of the two middle
// ones (rounded down) when their number is even; 0 for none.
func medianSize(turns []turn) int {
	if len(turns) == 0 {
		return 0
	}
	sizes := make([]int, len(turns))
	for i, t := range turns {
		sizes[i] = t.size
	}
	slices.Sort(sizes)
	mid := len(sizes) / 2
	if len(sizes)%2 == 1 {
		return sizes[mid]
	}
	return (sizes[mid-1] + sizes[mid]) / 2
}

// zhQuestionEnds and zhQuestionWords mark a Chinese sentence as a question
// without its question mark, which a transcriber often leaves out.
var (
	zhQuestionEnds  = []string{"吗", "呢", "么"}
	zhQuestionWords = []string{"多少", "怎么", "什么", "几"}
)

// isQuestion reports whether a turn's last sentence asks something: it ends
// in a question mark, or, on a Chinese call, ends in a question particle or
// holds a question word.
func isQuestion(s sentence, lang string) bool {
	if s.end == '?' {
		return true
	}
	if lang != "zh" {
		return false
	}
	for _, e := range zhQuestionEnds {
		if strings.HasSuffix(s.norm, e) {
			return true
		}
	}
	for _, w := range zhQuestionWords {
		if strings.Contains(s.norm, w) {
			return true
		}
	}
	return false
}

// hasNearRepeat reports whether two callee sentences of minRepeatedRunes or
// more, said in separate turns, differ by an edit distance of at most a fifth
// of the longer one's normalised runes and are not the same (a verbatim repeat
// is the code's). Pairs whose lengths alone differ by more than that are
// skipped before any distance is computed, and one scratch buffer serves every
// pair.
func hasNearRepeat(turns []turn) bool {
	type long struct {
		norm    string
		rs      []rune
		stretch int
	}
	var ls []long
	for _, t := range turns {
		for _, s := range t.sentences {
			if s.size >= minRepeatedRunes {
				ls = append(ls, long{norm: s.norm, rs: []rune(s.norm), stretch: t.stretch})
			}
		}
	}
	var scratch []int
	for i := range ls {
		for j := i + 1; j < len(ls); j++ {
			a, b := ls[i], ls[j]
			if a.stretch == b.stretch || a.norm == b.norm {
				continue
			}
			// A fifth of the longer one's length: 20%.
			limit := max(len(a.rs), len(b.rs)) / 5
			if d := len(a.rs) - len(b.rs); d > limit || -d > limit {
				continue
			}
			if need := 2 * (len(b.rs) + 1); cap(scratch) < need {
				scratch = make([]int, need)
			}
			if isWithinEdits(a.rs, b.rs, limit, scratch) {
				return true
			}
		}
	}
	return false
}

// isWithinEdits reports whether the Levenshtein distance between a and b is
// at most limit. It keeps two rows of the table in scratch (at least
// 2*(len(b)+1) ints) and stops as soon as a whole row is past the limit.
func isWithinEdits(a, b []rune, limit int, scratch []int) bool {
	prev, cur := scratch[:len(b)+1], scratch[len(b)+1:2*(len(b)+1)]
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		best := cur[0]
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
			best = min(best, cur[j])
		}
		if best > limit {
			return false
		}
		prev, cur = cur, prev
	}
	return prev[len(b)] <= limit
}
