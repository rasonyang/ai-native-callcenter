// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"log/slog"
	"strings"
	"time"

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
// (judgeValue), and the first that settles it does:
//
//   - a caller line with a value of the same sort: it agrees, contradicts or
//     leaves the value unverified (flow.CompareSpokenValue);
//   - a yes ("对", "yes") to a bot line that said such a value: the caller
//     confirmed that one, whatever was transcribed before. A bot line with
//     another value contradicts only when no caller line has the recorded one,
//     because a price the bot mentioned is no read-back;
//   - "不对" to a bot line that said the recorded value contradicts it;
//   - a yes to anything else, or a line about another sort of value ("下个月"
//     for a budget), says nothing: the one before it is read.
//
// Any other line may be the value misheard, so nothing before it can contradict
// the value; it can still agree with it.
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
}

// onBotSaid keeps a final line of the bot's for the yes that may follow it.
func (g *valueGuard) onBotSaid(turn int, text string) {
	if n := len(g.said); n > 0 && g.said[n-1].turn == turn {
		g.said[n-1].text += " " + text
		return
	}
	g.said = append(g.said, saidTurn{turn: turn, text: text})
}

// lineBefore is what the bot last said before an utterance and after the one
// before it, empty for nothing.
func (g *valueGuard) lineBefore(afterTurn, previousAfterTurn int) string {
	for i := len(g.said) - 1; i >= 0; i-- {
		if turn := g.said[i].turn; turn <= afterTurn {
			if turn <= previousAfterTurn {
				break
			}
			return g.said[i].text
		}
	}
	return ""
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
		refusal = runtime.RefuseAsContradicted(event.ToolName)
	}
	log.Info("a slot value was compared with the caller's words", "tool", event.ToolName, "slot", slot,
		"turn", event.Turn, "verdict", outcome, "waitedMs", waited.Milliseconds())
	obs.RecordSlotValue(outcome, o.cfg.Profile.Name)
	return refusal, isContradicted
}

// judgeValue compares a value with the caller's lines, the latest first, and
// with what the bot had said before each (see the top of this file).
func (g *valueGuard) judgeValue(language, value string, lines []callerLine) flow.SpokenVerdict {
	for i, line := range lines {
		if verdict := flow.CompareSpokenValue(value, line.text); verdict != flow.SpokenNothing {
			return verdict
		}
		previousAfterTurn := 0
		if i+1 < len(lines) {
			previousAfterTurn = lines[i+1].afterTurn
		}
		readBack := flow.CompareSpokenValue(value, g.lineBefore(line.afterTurn, previousAfterTurn))
		earlier := lines[i+1:]
		switch isYes := startsWith(confirmations, language, line.text); {
		case startsWith(denials, language, line.text) && readBack == flow.SpokenAgrees:
			return flow.SpokenContradicts
		case isYes && readBack == flow.SpokenAgrees:
			return flow.SpokenAgrees
		case isYes && readBack == flow.SpokenContradicts:
			if isSaidIn(value, earlier) {
				return flow.SpokenAgrees
			}
			return flow.SpokenContradicts
		case isYes && readBack == flow.SpokenNothing, flow.HasSpokenValue(line.text):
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

// confirmations and denials are what a caller answers a read-back with, per
// language and in compact form (compactAck), beside the acknowledgements. A
// bare "no" is not a denial: it also declines "anything else?" after a value.
var (
	confirmations = map[string][]string{
		"zh": append([]string{"对的", "对啊", "是啊", "没错", "没问题", "确认", "正确", "就是", "就这样"},
			acknowledgements["zh"]...),
		"en": append([]string{"yes", "yup", "correct", "thatsright", "thatscorrect", "exactly"},
			acknowledgements["en"]...),
	}
	denials = map[string][]string{
		"zh": {"不对", "错了", "不是这个"},
		"en": {"wrong", "thatswrong", "thatsnotright", "notright"},
	}
)

// startsWith reports whether the first clause of a caller line is made only of
// the phrases of the call's language, and the line asks nothing.
func startsWith(phrases map[string][]string, language, text string) bool {
	segments := ackSegments(text)
	return len(segments) > 0 && !strings.ContainsAny(text, "?？") &&
		isPhraseRun(phrases[flow.Lang(language)], segments[0], ackRunMaxPhrases)
}

// contradictedResult is toolResult for a value that was recorded while the
// caller's transcript contradicts it.
func (r *callRecorder) contradictedResult(name, output, movedTo string) {
	content := map[string]any{"name": name, "output": flow.TranscriptOutput(output), "isValueContradicted": true}
	if movedTo != "" {
		content["movedTo"] = movedTo
	}
	r.add(store.SpeakerBot, store.TranscriptKindToolResult, name, content, "", 0, 0, time.Time{}, time.Time{})
}
