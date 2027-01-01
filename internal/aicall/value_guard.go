// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/obs"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// The value guard (#198). On qwen the model recorded a budget of 4000 for a
// caller whose transcript read "Around 5000.": it hears the audio itself, and
// nothing compared the two. So a slot tool's value that holds a number, an
// amount or a date (flow.Runtime.SpokenSlotValue) is compared with the caller's
// words before the tool runs. A value that contradicts them is refused once per
// slot and call, as a conversation that has the model say the value back; the
// next value is recorded whatever it is, and marked in the transcript while it
// still contradicts them. Nothing is recorded by a refused call.
//
// The transcript is evidence and not the truth. What is missing, blank, garbled
// or not understood refuses nothing, and an ending under way or a terminal
// phase, where no turn is left to ask in, never refuses.
//
// The evidence is not the last utterance alone: after a read-back that is "对".
// The lines are read from the utterance the call answers backwards
// (judgeValue), and the first that settles it does. What the caller said after
// one bot turn is one reply to it, however turn detection split it ("嗯" and
// "不对。"), and a bot turn counts for the clauses the caller heard:
//
//   - a caller line with a value of the same sort: it agrees, contradicts or
//     leaves the value unverified (flow.CompareSpokenValue). After a plain yes
//     to the recorded value it does not contradict ("对，买iPhone 15。"): the
//     number may be of something else;
//   - a yes ("对", "yes") to a bot line that said such a value: the caller
//     confirmed that one, whatever was transcribed before. A bot line with
//     another value contradicts only when no caller line has the recorded one,
//     because a price the bot mentioned is no read-back;
//   - "不对" to a bot line that said the recorded value contradicts it, and so
//     does a bare "no" when that value is what the bot asked about;
//   - a yes to anything else, or a line about another sort of value ("下个月"
//     for a budget), says nothing: the one before it is read.
//
// Any other line may be the value misheard, so nothing before it can contradict
// the value; it can still agree with it.
//
// A refused value is not lost when the call moves on before the caller has
// spoken again (keepRefused): it is recorded, flagged, ahead of the tool that
// moves the call.
//
// Two limits. Keypresses are not evidence, so a value corrected on the keypad
// can be asked about once. And a code is compared as one number: pieces of it
// ("6001" of 10086001) contradict it.
//
// It runs after the guards that judge whether the tool may act at all (hangup,
// cut, interest): one of those refuses first, and spends nothing here. The final
// of the utterance is waited for as the lead guard does, and only for a value
// there is something to compare in. One line per judged call and one count,
// never the value or the words.

// saidTurn is what one bot turn said.
type saidTurn struct {
	turn int
	text string
}

// valueGuard is the value guard's state across one call, owned by drive.
type valueGuard struct {
	// asked are the slots a value was refused for.
	asked map[string]bool
	// said are the bot's turns with words, in order.
	said []saidTurn
	// cuts is how much of a turn the caller cut they had heard, from 0 to 1.
	cuts map[int]float64
	// refused are the values refused since the caller last spoke.
	refused []refusedValue
}

// refusedValue is a slot tool call whose value was refused.
type refusedValue struct {
	slot  string
	event Event
}

// onBotSaid keeps a final line of the bot's for the yes that may follow it.
func (g *valueGuard) onBotSaid(turn int, text string) {
	if n := len(g.said); n > 0 && g.said[n-1].turn == turn {
		g.said[n-1].text += " " + text
		return
	}
	g.said = append(g.said, saidTurn{turn: turn, text: text})
}

// onBargeIn notes how much of a turn the caller heard before they cut it. Its
// text may be final only later.
func (g *valueGuard) onBargeIn(cut Event) {
	if total := cut.Played + cut.Unplayed; cut.Unplayed > 0 && total > 0 {
		if g.cuts == nil {
			g.cuts = map[int]float64{}
		}
		g.cuts[cut.Turn] = max(0, float64(cut.Played)/float64(total))
	}
}

// answered is the bot turn an utterance answers, the latest up to afterTurn of
// which the caller heard anything, and the words of it they heard.
func (g *valueGuard) answered(afterTurn int) (turn int, heard string) {
	for i := len(g.said) - 1; i >= 0; i-- {
		if g.said[i].turn > afterTurn {
			continue
		}
		heard = g.said[i].text
		if share, isCut := g.cuts[g.said[i].turn]; isCut {
			heard = heardClauses(heard, share)
		}
		if heard != "" {
			return g.said[i].turn, heard
		}
	}
	return 0, ""
}

// heardClauses are the whole clauses in the first share of a text. A number
// heard in part is another number, so a clause cut short does not count; the
// question a read-back ends on ("对吗", "right") is a clause of its own.
func heardClauses(text string, share float64) string {
	runes := []rune(text)
	end := 0
	for i := 1; i <= int(share*float64(len(runes))); i++ {
		isMark := strings.ContainsRune(clauseMarks, runes[i-1]) &&
			(i == len(runes) || !unicode.IsDigit(runes[i]))
		if isMark || i < len(runes) && readBackQuestion.MatchString(string(runes[i:])) {
			end = i
		}
	}
	return string(runes[:end])
}

const clauseMarks = ",，、.。!！?？;；…"

// readBackQuestion is what a read-back ends on after the value.
var readBackQuestion = regexp.MustCompile(
	`(?i)^[\s,，]*(?:对吗|对吧|对不对|是吗|是吧|是不是|没错吧|(?:is that |that's |am i )?(?:right|correct))\s*[?？.。]*\s*$`)

// asksAbout reports whether a bot line ends on a question about the value, and
// not on another one after it ("5000, got it. Anything else?").
func asksAbout(value, text string) bool {
	for i := range text {
		if readBackQuestion.MatchString(text[i:]) {
			text = text[:i]
			break
		}
	}
	text = strings.TrimRight(text, clauseMarks+" ")
	for i, r := range text {
		if next := i + utf8.RuneLen(r); strings.ContainsRune(clauseMarks, r) && !unicode.IsDigit(rune(text[next])) {
			return asksAbout(value, text[next:])
		}
	}
	return flow.CompareSpokenValue(value, text) == flow.SpokenAgrees
}

// judgeSlotValue judges a tool call that is about to run. refusal is the answer
// when it must not; isContradicted says it runs with a value that contradicts
// the caller's words. A call with no value to compare gets neither, at once.
func (o *Orchestrator) judgeSlotValue(event Event, g *valueGuard, session *Session, runtime *flow.Runtime,
	actions *callActions, log *slog.Logger) (refusal string, isContradicted bool) {

	slot, value, ok := runtime.SpokenSlotValue(event.ToolName, event.ToolArgs)
	if !ok {
		return "", false
	}
	verdict := flow.SpokenUnverified
	var waited time.Duration
	if event.answered != nil {
		if event.cut != nil {
			session.spendFinalWaitAfterCut(event.answered, event.cut)
		}
		waited = session.awaitCallerFinal(event.answered)
		verdict = g.judgeValue(session.cfg.Session.Language, value, session.callerLinesUpTo(event.answered))
	}

	outcome := obs.SlotValueUnverified
	switch {
	case verdict == flow.SpokenAgrees:
		outcome = obs.SlotValueAgreed
	case verdict != flow.SpokenContradicts:
	case g.asked[slot] || actions.IsEndingUnderway() || runtime.Engine().IsTerminal():
		outcome, isContradicted = obs.SlotValueFlagged, true
	default:
		outcome = obs.SlotValueAskedAgain
		if g.asked == nil {
			g.asked = map[string]bool{}
		}
		g.asked[slot] = true
		g.refused = append(g.refused, refusedValue{slot: slot, event: event})
		refusal = runtime.RefuseAsContradicted(event.ToolName)
	}
	log.Info("a slot value was compared with the caller's words", "tool", event.ToolName, "slot", slot,
		"turn", event.Turn, "verdict", outcome, "waitedMs", waited.Milliseconds())
	obs.RecordSlotValue(outcome, o.cfg.Profile.Name)
	return refusal, isContradicted
}

// keepRefused records the values refused since the caller last spoke, flagged,
// before a tool that can move the call runs: the caller will not be asked, and
// the tool may read the slots. A value of the same slot that runs now replaces
// the refused one.
func (o *Orchestrator) keepRefused(event Event, g *valueGuard, runtime *flow.Runtime,
	recorder *callRecorder, log *slog.Logger) {

	slot := runtime.Engine().Spec().Tools[event.ToolName].Slot
	g.refused = slices.DeleteFunc(g.refused, func(v refusedValue) bool {
		return v.slot == slot || v.event.answered != event.answered
	})
	if !runtime.CanMoveOnTool(event.ToolName) {
		return
	}
	for _, v := range g.refused {
		recorder.contradictedResult(v.event.ToolName, runtime.RecordSlotValue(v.event.ToolName, v.event.ToolArgs), "")
		log.Info("a refused slot value was recorded, because the call may move on before the caller is asked",
			"tool", v.event.ToolName, "slot", v.slot, "movedBy", event.ToolName, "verdict", obs.SlotValueFlagged)
		obs.RecordSlotValue(obs.SlotValueFlagged, o.cfg.Profile.Name)
	}
	g.refused = nil
}

// judgeValue compares a value with the caller's lines, the latest first, and
// with what the bot had said before each (see the top of this file).
func (g *valueGuard) judgeValue(language, value string, lines []callerLine) flow.SpokenVerdict {
	for i, line := range lines {
		turn, asked := g.answered(line.afterTurn)
		readBack := flow.CompareSpokenValue(value, asked)
		earlier := lines[i+1:]
		reply := line.text
		for _, before := range earlier {
			if t, _ := g.answered(before.afterTurn); t != turn {
				break
			}
			if !isQuestion(before.text) {
				reply = before.text + "。" + reply
			}
		}
		answer, own := readAnswer(language, reply), readAnswer(language, line.text)

		if verdict := flow.CompareSpokenValue(value, line.text); verdict != flow.SpokenNothing {
			if verdict == flow.SpokenContradicts && answer == answerPlainYes && readBack == flow.SpokenAgrees {
				return flow.SpokenUnverified
			}
			return verdict
		}
		// The reply is a yes only when its last words are one: words that are
		// missing or garbled may take back the yes before them.
		isOwnYes := own == answerYes || own == answerPlainYes
		isYes := isOwnYes && (answer == answerYes || answer == answerPlainYes)
		switch {
		case readBack == flow.SpokenAgrees && (answer == answerDenial || answer == answerNo && asksAbout(value, asked)):
			return flow.SpokenContradicts
		case readBack == flow.SpokenAgrees && answer == answerNo:
			return flow.SpokenUnverified
		case readBack == flow.SpokenAgrees && isYes:
			return flow.SpokenAgrees
		case readBack == flow.SpokenContradicts && isYes:
			if isSaidIn(value, earlier) {
				return flow.SpokenAgrees
			}
			return flow.SpokenContradicts
		case isOwnYes && (readBack == flow.SpokenNothing || !isYes),
			flow.HasSpokenValue(line.text):
			continue
		}
		if isSaidIn(value, earlier) {
			return flow.SpokenAgrees
		}
		return flow.SpokenUnverified
	}
	return flow.SpokenUnverified
}

// isSaidIn reports whether the latest of the lines with such a value agrees.
func isSaidIn(value string, lines []callerLine) bool {
	for _, line := range lines {
		if verdict := flow.CompareSpokenValue(value, line.text); verdict != flow.SpokenNothing {
			return verdict == flow.SpokenAgrees
		}
	}
	return false
}

// callerAnswer is what a reply says to a question answered with yes or no.
type callerAnswer int

const (
	answerNone callerAnswer = iota
	// answerYes is made only of words that are also said before a no: "嗯", "uh".
	answerYes
	answerPlainYes
	// answerNo is a bare "no", which also declines "anything else?".
	answerNo
	// answerDenial says that something is wrong.
	answerDenial
)

// The words of the answers, per language and in compact form (compactAck);
// confirmations are beside the acknowledgements. A denial begins with one of
// denials; leadIns come before any answer and decide none, a longer one ahead of
// one it begins with.
var (
	confirmations = map[string][]string{
		"zh": append([]string{"对的", "对啊", "是啊", "没错", "没问题", "确认", "正确", "就是", "就这样"},
			acknowledgements["zh"]...),
		"en": append([]string{"yes", "yup", "correct", "thatsright", "thatscorrect", "exactly"},
			acknowledgements["en"]...),
	}
	denials = map[string][]string{
		"zh": {"不对", "错了", "不是这个", "说错了", "听错了", "你说错了", "你听错了", "您听错了"},
		"en": {"wrong", "thatswrong", "thatsnotright", "thatsnotcorrect", "thatsincorrect", "notright", "incorrect"},
	}
	noes = map[string][]string{
		"zh": {"不", "不是", "不是的"},
		"en": {"no", "nope", "nah"},
	}
	leadIns = map[string][]string{
		"zh": {"嗯", "哦", "噢", "啊", "呃", "额", "诶", "哎呀", "哎"},
		"en": {"uh", "oh", "um", "er", "mmm", "mm", "hmm", "hm", "well"},
	}
)

// readAnswer reads the clauses a reply begins with, up to the first that is no
// answer. A denial among them decides, then a no, then a yes; a reply that asks
// something answers nothing.
func readAnswer(language, text string) callerAnswer {
	if isQuestion(text) {
		return answerNone
	}
	lang := flow.Lang(language)
	answer := answerNone
	for _, segment := range ackSegments(text) {
		words := trimWords(leadIns[lang], segment)
		switch {
		case hasAnyPrefix(denials[lang], words), hasAnyPrefix(denials[lang], trimWords(noes[lang], words)):
			return answerDenial
		case slices.Contains(noes[lang], words), words != "" && trimWords(noes[lang], words) == "":
			answer = answerNo
		case words == "":
			if isPhraseRun(confirmations[lang], segment, ackRunMaxPhrases) {
				answer = max(answer, answerYes)
			}
		case isPhraseRun(confirmations[lang], words, ackRunMaxPhrases),
			isPhraseRun(confirmations[lang], segment, ackRunMaxPhrases):
			answer = max(answer, answerPlainYes)
		default:
			return answer
		}
	}
	return answer
}

func isQuestion(text string) bool { return strings.ContainsAny(text, "?？") }

// trimWords takes the words of a list off the front of a segment.
func trimWords(list []string, segment string) string {
	for {
		i := slices.IndexFunc(list, func(word string) bool { return strings.HasPrefix(segment, word) })
		if i < 0 {
			return segment
		}
		segment = segment[len(list[i]):]
	}
}

func hasAnyPrefix(list []string, segment string) bool {
	return slices.ContainsFunc(list, func(word string) bool { return strings.HasPrefix(segment, word) })
}

// contradictedResult is toolResult for a value that was recorded while the
// caller's transcript contradicts it.
func (r *callRecorder) contradictedResult(name, output, movedTo string) {
	content := map[string]any{"name": name, "output": flow.TranscriptOutput(output), "isValueContradicted": true}
	if movedTo != "" {
		content["movedTo"] = movedTo
	}
	r.add(store.SpeakerBot, store.TranscriptKindToolResult, name, content, "", 0, 0, time.Time{}, time.Time{}, time.Time{})
}
