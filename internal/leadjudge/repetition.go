// SPDX-License-Identifier: Apache-2.0

package leadjudge

// The shape of the callee's side of a call, counted in code (design 10
// section 11.1) by internal/calleeshape, which the in-call rule (#743) shares
// with its own limits. A phone's call assistant that answers for its owner and
// plays the customer never says what it is: read as text it is a careful
// customer who asks one question after another. What gives it away is its
// shape, which the model cannot count reliably from the transcript: the same
// long sentence said again word for word, a run of questions, no short spoken
// reply. Two shapes decide the call in code, in this order: a verbatim repeat,
// then a run of long question turns with no short reply after the greeting.
// Every other call reaches the model, with the counts as facts beside the
// transcript.
//
// This file keeps the judge's own part: its limits, its reasons and its facts.
// sentence and turn are calleeshape's, in this package's own fields, so the
// judge's tests build them as before; the conversion is a copy per call.

import (
	"fmt"

	"github.com/rasonyang/ai-native-callcenter/internal/calleeshape"
)

// minRepeatedRunes is the shortest callee sentence, in the call language's
// unit (runes on a Chinese call, words on any other), whose verbatim repeat in
// a later turn decides MACHINE in code: calleeshape.MinRepeatedSize, which
// says how it was set.
const minRepeatedRunes = calleeshape.MinRepeatedSize

// shortTurnSize is the longest callee turn, in the call language's unit,
// counted as a short spoken reply.
const shortTurnSize = calleeshape.ShortTurnSize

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
// numbers are applied in words, where they are not calibrated. They are the
// judge's, over the whole call; the in-call rule has its own.
const (
	minShapeTurns        = 6
	minShapeQuestions    = 4
	minShapeMedian       = 10
	maxShapeShortReplies = 1
	shapeGreetingTurns   = 2
)

// shapeLimits are the lines above as calleeshape takes them.
var shapeLimits = calleeshape.ShapeLimits{
	MinTurns:        minShapeTurns,
	MinQuestions:    minShapeQuestions,
	MinMedian:       minShapeMedian,
	MaxShortReplies: maxShapeShortReplies,
	GreetingTurns:   shapeGreetingTurns,
}

// foldWidth folds the full-width forms to their ASCII counterparts
// (calleeshape.FoldWidth).
func foldWidth(s string) string { return calleeshape.FoldWidth(s) }

// normalise is the form sentences are compared in (calleeshape.Normalise).
func normalise(s string) string { return calleeshape.Normalise(s) }

// sentence is one callee sentence (calleeshape.Sentence): its normalised
// form, its length in the call language's unit, and the rune that ended it (0
// at the end of its turn).
type sentence struct {
	norm string
	size int
	end  rune
}

func (s sentence) shape() calleeshape.Sentence {
	return calleeshape.Sentence{Norm: s.norm, Size: s.size, End: s.end}
}

func sentenceOf(s calleeshape.Sentence) sentence {
	return sentence{norm: s.Norm, size: s.Size, end: s.End}
}

// sentencesOf splits one callee turn into its sentences, empty ones dropped.
// lang ("zh" or "en") picks the unit of their length.
func sentencesOf(text, lang string) []sentence {
	ss := calleeshape.SentencesOf(text, lang)
	if ss == nil {
		return nil
	}
	out := make([]sentence, len(ss))
	for i, s := range ss {
		out[i] = sentenceOf(s)
	}
	return out
}

// turn is one callee row that carries words (calleeshape.Turn). stretch
// counts the bot lines before it, so two turns of one stretch had no bot line
// between them: a sentence said again only after the bot spoke counts as said
// again.
type turn struct {
	stretch   int
	size      int
	sentences []sentence
}

// shapeTurns is turns as calleeshape reads them.
func shapeTurns(turns []turn) []calleeshape.Turn {
	if turns == nil {
		return nil
	}
	out := make([]calleeshape.Turn, len(turns))
	for i, t := range turns {
		ss := make([]calleeshape.Sentence, len(t.sentences))
		for j, s := range t.sentences {
			ss[j] = s.shape()
		}
		out[i] = calleeshape.Turn{Stretch: t.stretch, Size: t.size, Sentences: ss}
	}
	return out
}

// calleeTurns reads the callee's spoken turns in order. A keypad row, and a
// row with no letter or digit, is not one.
func calleeTurns(in []line, lang string) []turn {
	ls := make([]calleeshape.Line, len(in))
	for i, l := range in {
		ls[i] = calleeshape.Line{IsCallee: l.isCallee, Text: l.text}
	}
	ts := calleeshape.TurnsOf(ls, lang)
	if ts == nil {
		return nil
	}
	out := make([]turn, len(ts))
	for i, t := range ts {
		ss := make([]sentence, len(t.Sentences))
		for j, s := range t.Sentences {
			ss[j] = sentenceOf(s)
		}
		out[i] = turn{stretch: t.Stretch, size: t.Size, sentences: ss}
	}
	return out
}

// repetition is the code's half of the machine check: the most times one
// callee sentence of at least minRepeatedRunes was said in separate turns, and
// that sentence's length. Two or more is not something a person does on a
// phone; below two there is no repetition.
func repetition(turns []turn) (times, size int) {
	return calleeshape.Repetition(shapeTurns(turns))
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
	return calleeshape.AssistantShape(shapeTurns(turns), lang, shapeLimits)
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
	ts := shapeTurns(turns)
	f := callFacts{botSec: max(botSec, 0), turns: len(ts), medianTurn: calleeshape.MedianSize(ts)}
	for _, t := range ts {
		if calleeshape.IsQuestion(t.Sentences[len(t.Sentences)-1], lang) {
			f.questions++
		}
		if t.Size <= shortTurnSize {
			f.shortTurns++
		}
	}
	for norm, r := range calleeshape.Repeats(ts) {
		if r.Times >= 2 && r.Size < minRepeatedRunes && r.Size > f.longestRepeat && !isSounds(norm) {
			f.longestRepeat = r.Size
		}
	}
	f.isNearRepeat = calleeshape.HasNearRepeat(ts)
	return f
}

// isQuestion reports whether a turn's last sentence asks something
// (calleeshape.IsQuestion).
func isQuestion(s sentence, lang string) bool { return calleeshape.IsQuestion(s.shape(), lang) }

// isWithinEdits reports whether the Levenshtein distance between a and b is
// at most limit (calleeshape.IsWithinEdits, which allocates nothing).
func isWithinEdits(a, b []rune, limit int, scratch []int) bool {
	return calleeshape.IsWithinEdits(a, b, limit, scratch)
}
