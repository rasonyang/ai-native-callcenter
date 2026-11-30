// SPDX-License-Identifier: Apache-2.0

// Package calleeshape counts the shape of the callee's side of a call (design
// 10 section 11.1). A phone's call assistant that answers for its owner and
// plays the customer never says what it is: read as text it is a careful
// customer who asks one question after another. What gives it away is its
// shape, which a model cannot count reliably from a transcript: the same long
// sentence said again word for word, a run of questions, no short spoken
// reply. This package counts that shape and nothing else: it reads text,
// decides no verdict, and imports nothing of the platform.
//
// Two callers use it, each with its own limits: the post-call lead judge
// (internal/leadjudge), which decides MACHINE in code on a verbatim repeat or
// on the assistant shape over the whole call, and the in-call rule (#743),
// which applies the same counts, with lower limits, to the turns heard so far
// while the call runs. The shape's lines are therefore a
// parameter (ShapeLimits); only the repeat length and the short-turn size are
// fixed here.
//
// Lengths are counted in the call language's unit: normalised runes on a
// Chinese call, where one Han character is about one word, and words on any
// other, where ten letters are two or three words ("how much is it", "sorry,
// what was that" are things a person says twice).
package calleeshape

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MinRepeatedSize is the shortest callee sentence, in the call language's
// unit (runes on a Chinese call, words on any other), whose verbatim repeat in
// a later turn counts as a repetition (Repetition), and the shortest one
// HasNearRepeat compares. Provisional: it was set from one deployment's
// labelled sample of Chinese calls, on which no call outside the assistant set
// repeated a normalised sentence this long in two turns, while shorter repeats
// occur in ordinary calls, people and voicemail alike. It awaits more field
// shape statistics and may move.
const MinRepeatedSize = 10

// ShortTurnSize is the longest callee turn, in the call language's unit,
// counted as a short spoken reply.
const ShortTurnSize = 5

// keypadPrefix starts the callee row a keypress writes (internal/aicall's
// recorder: "[keypad] N"). It is not speech, so it is never a turn.
const keypadPrefix = "[keypad]"

// FoldWidth folds the full-width forms (U+FF01 to U+FF5E) to their ASCII
// counterparts, so "ＯＫ？" and "OK?" read alike. internal/aicall has its own;
// this package does not import it.
func FoldWidth(s string) string {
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

// Normalise is the form sentences are compared in: full-width folded, lower
// case, and only letters, digits and Han characters kept, so punctuation,
// spacing and a transcriber's choice of width do not tell two sayings apart.
func Normalise(s string) string {
	var b strings.Builder
	for _, r := range FoldWidth(s) {
		if isKept(r) {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

// WordCount counts the words of a folded sentence: runs of kept runes, an
// apostrophe joining ("I'll" is one).
func WordCount(s string) int {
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

// Sentence is one callee sentence in normalised form, its length in the call
// language's unit, and the rune that ended it (0 at the end of its turn).
type Sentence struct {
	Norm string
	Size int
	End  rune
}

// SentencesOf splits one callee turn into its sentences, empty ones dropped.
// lang ("zh" or "en") picks the unit of their length: normalised runes on
// "zh", words on any other.
func SentencesOf(text, lang string) []Sentence {
	text = FoldWidth(text)
	var out []Sentence
	add := func(piece string, end rune) {
		n := Normalise(piece)
		if n == "" {
			return
		}
		size := utf8.RuneCountInString(n)
		if lang != "zh" {
			size = WordCount(piece)
		}
		out = append(out, Sentence{Norm: n, Size: size, End: end})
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

// Line is one row of a call's words in order: the callee's (IsCallee) or the
// bot's. Only the order of the bot's rows matters, never their words.
type Line struct {
	IsCallee bool
	Text     string
}

// Turn is one callee row that carries words. Stretch counts the bot lines
// before it, so two turns of one stretch had no bot line between them: a
// sentence said again only after the bot spoke counts as said again. Size is
// the sum of its sentences' sizes, and it has at least one sentence.
type Turn struct {
	Stretch   int
	Size      int
	Sentences []Sentence
}

// TurnsOf reads the callee's spoken turns in order. A keypad row, and a row
// with no letter, digit or Han character, is not one.
func TurnsOf(lines []Line, lang string) []Turn {
	var out []Turn
	stretch := 0
	for _, l := range lines {
		if !l.IsCallee {
			stretch++
			continue
		}
		if strings.HasPrefix(l.Text, keypadPrefix) {
			continue
		}
		ss := SentencesOf(l.Text, lang)
		if len(ss) == 0 {
			continue
		}
		size := 0
		for _, s := range ss {
			size += s.Size
		}
		out = append(out, Turn{Stretch: stretch, Size: size, Sentences: ss})
	}
	return out
}

// Repeat is how often one sentence was said: in how many stretches, the last
// one it was counted in, and its length.
type Repeat struct {
	Times, Last, Size int
}

// Repeats counts, for every callee sentence by its normalised form, the
// stretches it was said in. A sentence said twice inside one turn, or in two
// turns with no bot line between them, is counted once.
func Repeats(turns []Turn) map[string]Repeat {
	out := map[string]Repeat{}
	for _, t := range turns {
		for _, s := range t.Sentences {
			r, seen := out[s.Norm]
			if seen && r.Last == t.Stretch {
				continue
			}
			out[s.Norm] = Repeat{Times: r.Times + 1, Last: t.Stretch, Size: max(r.Size, s.Size)}
		}
	}
	return out
}

// Repetition is the most times one callee sentence of at least
// MinRepeatedSize was said in separate turns, and that sentence's length. Two
// or more is not something a person does on a phone; below two there is no
// repetition, and both results are 0.
func Repetition(turns []Turn) (times, size int) {
	for _, r := range Repeats(turns) {
		if r.Size < MinRepeatedSize || r.Times < 2 {
			continue
		}
		if r.Times > times || (r.Times == times && r.Size > size) {
			times, size = r.Times, r.Size
		}
	}
	return times, size
}

// ShapeLimits are the assistant-shape rule's lines: the callee's turns have a
// call assistant's shape when the callee took at least MinTurns turns, at
// least MinQuestions of them ending in a question, with a median turn of at
// least MinMedian (the call language's unit), and at most MaxShortReplies
// turns of ShortTurnSize or fewer after the first GreetingTurns (the greeting
// exchange, where an assistant says "hello" too). A person who asks many
// questions answers in short turns somewhere; an assistant playing the
// customer does not. Each caller sets its own: the numbers, and how they were
// calibrated, are the caller's.
type ShapeLimits struct {
	MinTurns, MinQuestions, MinMedian, MaxShortReplies, GreetingTurns int
}

// AssistantShape reports whether the callee's turns have a call assistant's
// shape under l, with what it counted: turns, question turns, the median turn
// and the short replies after the greeting exchange. The short replies here
// leave the greeting out.
func AssistantShape(ts []Turn, lang string, l ShapeLimits) (ok bool, turns, questions, median, shortReplies int) {
	turns, median = len(ts), MedianSize(ts)
	for i, t := range ts {
		if IsQuestion(t.Sentences[len(t.Sentences)-1], lang) {
			questions++
		}
		if i >= l.GreetingTurns && t.Size <= ShortTurnSize {
			shortReplies++
		}
	}
	ok = turns >= l.MinTurns && questions >= l.MinQuestions && median >= l.MinMedian && shortReplies <= l.MaxShortReplies
	return ok, turns, questions, median, shortReplies
}

// MedianSize is the median length of the turns, the mean of the two middle
// ones (rounded down) when their number is even; 0 for none.
func MedianSize(turns []Turn) int {
	if len(turns) == 0 {
		return 0
	}
	sizes := make([]int, len(turns))
	for i, t := range turns {
		sizes[i] = t.Size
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

// IsQuestion reports whether a sentence asks something: it ends in a question
// mark, or, on a Chinese call, ends in a question particle or holds a question
// word. A turn is a question by its last sentence.
func IsQuestion(s Sentence, lang string) bool {
	if s.End == '?' {
		return true
	}
	if lang != "zh" {
		return false
	}
	for _, e := range zhQuestionEnds {
		if strings.HasSuffix(s.Norm, e) {
			return true
		}
	}
	for _, w := range zhQuestionWords {
		if strings.Contains(s.Norm, w) {
			return true
		}
	}
	return false
}

// HasNearRepeat reports whether two callee sentences of MinRepeatedSize or
// more, said in separate turns, differ by an edit distance of at most a fifth
// of the longer one's normalised runes and are not the same (a verbatim repeat
// is Repetition's). Pairs whose lengths alone differ by more than that are
// skipped before any distance is computed, and one scratch buffer serves every
// pair.
func HasNearRepeat(turns []Turn) bool {
	type long struct {
		norm    string
		rs      []rune
		stretch int
	}
	var ls []long
	for _, t := range turns {
		for _, s := range t.Sentences {
			if s.Size >= MinRepeatedSize {
				ls = append(ls, long{norm: s.Norm, rs: []rune(s.Norm), stretch: t.Stretch})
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
			if IsWithinEdits(a.rs, b.rs, limit, scratch) {
				return true
			}
		}
	}
	return false
}

// IsWithinEdits reports whether the Levenshtein distance between a and b is
// at most limit. It keeps two rows of the table in scratch (at least
// 2*(len(b)+1) ints), allocates nothing, and stops as soon as a whole row is
// past the limit.
func IsWithinEdits(a, b []rune, limit int, scratch []int) bool {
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
