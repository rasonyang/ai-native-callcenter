// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/media"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// #198: a slot tool's value is compared with the caller's words before it is
// recorded, refused once per slot when they contradict it, and flagged when it
// is recorded all the same. Each test feeds the provider events in the order a
// call delivers them.

// valueGuardFlow records a budget and a time in its one phase, and interest
// with an enum; field is what the phase declares besides.
func valueGuardFlow(field string) string {
	return `{
	"id": "value-guard", "specVersion": "v2", "initialNode": "ask",
	"global": {"persona": "You qualify leads.", "closingTarget": "bye"},
	"tools": {
		"record_budget": {"kind": "slot", "slot": "budget", "description": "Record the budget."},
		"record_timeline": {"kind": "slot", "slot": "timeline", "description": "Record the time."},
		"record_interest": {"kind": "slot", "slot": "interest", "description": "Record the stance.", "enum": ["high", "5000"]}
	},
	"nodes": {
		"ask": {"instruction": "Ask the questions.", ` + field + `
			"tools": ["record_budget", "record_timeline", "record_interest", "hangup"],
			"transitions": [{"on": "TOOL_RESULT", "tool": "hangup", "target": "bye"}]},
		"bye": {"instruction": "Close.", "announce": {"en": "Goodbye.", "zh": "再见。"}, "tools": [], "isTerminal": true}
	}
}`
}

const valueGuardLine = "a slot value was compared with the caller's words"

// valueRig is a call on valueGuardFlow whose transcript is kept as the API
// returns it.
type valueRig struct {
	*leadRig
	lines   func() []store.TranscriptLine
	results int
}

func newValueRig(t *testing.T, opts leadRigOptions) *valueRig {
	t.Helper()
	if opts.flow == "" {
		opts.flow = valueGuardFlow("")
	}
	opts.isInbound = true
	r := &valueRig{leadRig: newLeadRig(t, opts)}
	// Before the first event, so before drive writes a line.
	callID := uuid.Must(uuid.NewV7())
	recorder, transcripts, _ := recorderWithTranscript(t, callID, time.Now())
	r.recorder.transcript = recorder.transcript
	r.lines = func() []store.TranscriptLine { return transcripts.get(callID) }
	return r
}

// says is one caller utterance whose final is in.
func (r *valueRig) says(item, text string) {
	r.callerSpoke(item)
	r.final(item, text)
}

// asks is a bot turn that only speaks.
func (r *valueRig) asks(text string) {
	r.started()
	r.speaks(text)
	r.ended()
}

// records has a response call a slot tool and returns its answer.
func (r *valueRig) records(t *testing.T, tool, value string) string {
	t.Helper()
	r.started()
	r.calls(tool, value)
	r.ended()
	return r.answer(t)
}

func (r *valueRig) calls(tool, value string) {
	r.call("fc_"+tool, tool, fmt.Sprintf(`{"value":%q}`, value))
}

func (r *valueRig) answer(t *testing.T) string {
	t.Helper()
	r.results++
	return r.result(t, r.results)
}

func (r *valueRig) verdicts() []string {
	var out []string
	for _, line := range strings.Split(r.logs.String(), "\n") {
		if strings.Contains(line, valueGuardLine) {
			_, rest, _ := strings.Cut(line, "verdict=")
			verdict, _, _ := strings.Cut(rest, " ")
			out = append(out, verdict)
		}
	}
	return out
}

func (r *valueRig) assertVerdicts(t *testing.T, want ...string) {
	t.Helper()
	if got := r.verdicts(); !slices.Equal(got, want) {
		t.Errorf("verdicts = %v, want %v", got, want)
	}
}

// assertSlot ends the call and checks what it holds: until then the slots are
// drive's.
func (r *valueRig) assertSlot(t *testing.T, slot string, want any) {
	t.Helper()
	r.cancelDrive()
	r.session.Close(context.Background())
	<-r.done
	if got, _ := r.runtime.Engine().Slot(slot); got != want {
		t.Errorf("slot %s = %v, want %v", slot, got, want)
	}
}

func assertAsked(t *testing.T, out string) {
	t.Helper()
	if !strings.Contains(out, `"ok":"0"`) || !strings.Contains(out, "复述") && !strings.Contains(out, "back to them") {
		t.Errorf("answer = %s, want a refusal that asks to confirm", out)
	}
}

func assertRecorded(t *testing.T, out string) {
	t.Helper()
	if !strings.Contains(out, `"ok":"1"`) {
		t.Errorf("answer = %s, want the value recorded", out)
	}
}

// flagged are the values of the transcript's result lines that carry the flag.
func (r *valueRig) flagged(t *testing.T) (flags []bool) {
	t.Helper()
	for _, line := range r.lines() {
		if line.Kind == store.TranscriptKindToolResult {
			flags = append(flags, line.Content["isValueContradicted"] == true)
		}
	}
	return flags
}

// The pairs recorded in the issue, as they came in: the call first, the final
// after it.
func TestAValueTheCallerDidNotSayIsQuestioned(t *testing.T) {
	for _, tc := range []struct{ tool, slot, said, value, verdict string }{
		{"record_budget", "budget", "Around 5000.", "around 4000", "ASKED_AGAIN"},
		{"record_timeline", "timeline", "Maybe next week.", "last week", "ASKED_AGAIN"},
		{"record_budget", "budget", "Around five thousand.", "around 5000", "AGREED"},
		{"record_budget", "budget", "for thunder.", "four thousand", "UNVERIFIED"},
	} {
		t.Run(tc.said, func(t *testing.T) {
			r := newValueRig(t, leadRigOptions{lang: "en"})
			r.callerSpoke("u1")
			r.started()
			r.calls(tc.tool, tc.value)
			r.awaitFinalWaits(t, 1)
			r.final("u1", tc.said)
			r.ended()
			out := r.answer(t)
			if tc.verdict == "ASKED_AGAIN" {
				assertAsked(t, out)
				r.assertSlot(t, tc.slot, nil)
			} else {
				assertRecorded(t, out)
				r.assertSlot(t, tc.slot, tc.value)
			}
			r.assertVerdicts(t, tc.verdict)
		})
	}
}

func TestTheSameValueAgainIsRecordedAndFlagged(t *testing.T) {
	r := newValueRig(t, leadRigOptions{})
	r.says("u1", "大概五千。")
	assertAsked(t, r.records(t, "record_budget", "四千"))
	assertRecorded(t, r.records(t, "record_budget", "四千"))
	r.assertVerdicts(t, "ASKED_AGAIN", "FLAGGED")
	waitFor(t, "both results in the transcript", func() bool { return len(r.flagged(t)) == 2 })
	if got := r.flagged(t); !slices.Equal(got, []bool{false, true}) {
		t.Errorf("flags = %v, want only the recorded value's", got)
	}
	// Once per slot per call: a later contradiction is not asked about.
	r.says("u2", "六千。")
	assertRecorded(t, r.records(t, "record_budget", "九千"))
	r.assertVerdicts(t, "ASKED_AGAIN", "FLAGGED", "FLAGGED")
	// Another slot has its own once.
	r.says("u3", "下周。")
	assertAsked(t, r.records(t, "record_timeline", "上周"))
}

func TestACorrectedValueIsRecordedWithoutAFlag(t *testing.T) {
	r := newValueRig(t, leadRigOptions{})
	r.says("u1", "大概五千。")
	assertAsked(t, r.records(t, "record_budget", "四千"))
	r.asks("您的预算是四千，对吗？")
	r.says("u2", "不对，五千。")
	assertRecorded(t, r.records(t, "record_budget", "五千"))
	r.assertVerdicts(t, "ASKED_AGAIN", "AGREED")
	waitFor(t, "both results in the transcript", func() bool { return len(r.flagged(t)) == 2 })
	if got := r.flagged(t); slices.Contains(got, true) {
		t.Errorf("flags = %v, want none", got)
	}
}

// What a yes, a no and other words after a read-back prove. script is the
// conversation, the caller's lines and the bot's in turn, the caller first.
func TestTheReadBackIsEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, tool, value, verdict string
		script                     []string
	}{
		{"a yes confirms the value, over a transcript that misheard it", "record_budget", "五千", "AGREED",
			[]string{"大概四千。", "五千，对吗？", "对。"}},
		{"a yes with more words", "record_budget", "五千", "AGREED",
			[]string{"大概四千。", "五千，对吗？", "嗯对，下个月买。"}},
		{"a garbled answer confirmed", "record_budget", "五千", "AGREED",
			[]string{"按摩。", "五千，对吗？", "没错。"}},
		{"a yes to another value", "record_budget", "四千", "ASKED_AGAIN",
			[]string{"按摩。", "五千，对吗？", "对。"}},
		{"a no to the value", "record_budget", "五千", "ASKED_AGAIN",
			[]string{"按摩。", "五千，对吗？", "不对。"}},
		{"a yes to a price the bot named is no read-back", "record_budget", "五千", "AGREED",
			[]string{"五千。", "下单立减三百，方便吗？", "可以。"}},
		{"a yes to something else says nothing", "record_budget", "四千", "ASKED_AGAIN",
			[]string{"五千。", "好的，方便继续吗？", "可以。"}},
		{"an answer about another sort of value says nothing", "record_budget", "四千", "ASKED_AGAIN",
			[]string{"五千。", "什么时候买？", "下个月。"}},
		{"the yes answers the second line, the correction the first", "record_budget", "四千", "AGREED",
			[]string{"按摩。", "五千，对吗？", "不对，四千。", "", "对。"}},
		{"words that may be the value misheard hold back a contradiction", "record_budget", "四千", "UNVERIFIED",
			[]string{"五千。", "多少？", "按摩。"}},
		{"and the value said before them still agrees", "record_budget", "五千", "AGREED",
			[]string{"五千。", "多少？", "按摩。"}},
		{"a blank final", "record_budget", "五千", "UNVERIFIED", []string{"  "}},
		{"a question is no yes", "record_budget", "四千", "UNVERIFIED",
			[]string{"按摩。", "五千，对吗？", "对吗？"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newValueRig(t, leadRigOptions{})
			for i, text := range tc.script {
				switch {
				case i%2 == 0:
					r.says(fmt.Sprintf("u%d", i), text)
				case text != "":
					r.asks(text)
				}
			}
			r.records(t, tc.tool, tc.value)
			r.assertVerdicts(t, tc.verdict)
		})
	}
}

// How a caller says no or yes to a read-back. replies are utterances after one
// bot turn, as turn detection splits them.
func TestTheReplyToAReadBack(t *testing.T) {
	const zhAsk, enAsk = "五千，对吗？", "So 5000, right?"
	for _, tc := range []struct {
		lang, asked, value, verdict string
		replies                     []string
	}{
		// A denial behind a lead-in word, or behind a yes.
		{"zh", zhAsk, "五千", "ASKED_AGAIN", []string{"嗯，不对。"}},
		{"zh", zhAsk, "五千", "ASKED_AGAIN", []string{"啊，不对。"}},
		{"zh", zhAsk, "五千", "ASKED_AGAIN", []string{"嗯不对。"}},
		{"zh", zhAsk, "五千", "ASKED_AGAIN", []string{"哦，好的，不对。"}},
		{"zh", zhAsk, "五千", "ASKED_AGAIN", []string{"你听错了。"}},
		{"en", enAsk, "5000", "ASKED_AGAIN", []string{"Uh, no."}},
		{"en", enAsk, "5000", "ASKED_AGAIN", []string{"No, that's wrong."}},
		{"en", enAsk, "5000", "ASKED_AGAIN", []string{"No."}},
		// Split in two.
		{"zh", zhAsk, "五千", "ASKED_AGAIN", []string{"嗯", "不对。"}},
		{"zh", zhAsk, "四千", "AGREED", []string{"嗯", "不对。", "四千。"}},
		{"zh", zhAsk, "五千", "AGREED", []string{"嗯", "对。"}},
		{"zh", zhAsk, "五千", "ASKED_AGAIN", []string{"啊？", "不对。"}},
		{"zh", zhAsk, "五千", "ASKED_AGAIN", []string{"哎呀，不对。"}},
		{"zh", zhAsk, "五千", "ASKED_AGAIN", []string{"不不不。"}},
		{"en", enAsk, "5000", "ASKED_AGAIN", []string{"No no, that's wrong."}},
		// Last words that are missing or garbled may be a correction the model
		// heard: the yes before them settles nothing.
		{"zh", zhAsk, "四千", "UNVERIFIED", []string{"嗯", "按摩。"}},
		{"zh", zhAsk, "四千", "UNVERIFIED", []string{"对。", "  "}},
		{"zh", zhAsk, "五千", "UNVERIFIED", []string{"嗯", "按摩。"}},
		{"zh", zhAsk, "五千", "AGREED", []string{"对。", "下个月买。"}},
		// "no" answers the question the bot ended on, and that is not the value.
		{"en", "5000, got it. Anything else?", "5000", "UNVERIFIED", []string{"No."}},
		{"en", "5000, anything else?", "5000", "UNVERIFIED", []string{"No."}},
		{"zh", "五千，还有别的要求吗？", "五千", "UNVERIFIED", []string{"不。"}},
		// A yes with a number that is not the value.
		{"zh", zhAsk, "五千", "UNVERIFIED", []string{"对，买iPhone 15。"}},
		{"en", enAsk, "5000", "UNVERIFIED", []string{"Yes, for the iPhone 15."}},
		{"zh", zhAsk, "五千", "UNVERIFIED", []string{"对。", "买iPhone 15。"}},
		// A lead-in word alone is no yes over another value.
		{"zh", zhAsk, "五千", "ASKED_AGAIN", []string{"嗯，六千。"}},
		{"en", enAsk, "5000", "ASKED_AGAIN", []string{"Hmm, 6000."}},
		{"zh", zhAsk, "四千", "ASKED_AGAIN", []string{"对，买iPhone 15。"}},
	} {
		t.Run(tc.asked+strings.Join(tc.replies, "|")+tc.value, func(t *testing.T) {
			r := newValueRig(t, leadRigOptions{lang: tc.lang})
			r.says("u0", "按摩。")
			r.asks(tc.asked)
			for i, reply := range tc.replies {
				r.says(fmt.Sprintf("r%d", i), reply)
			}
			r.records(t, "record_budget", tc.value)
			r.assertVerdicts(t, tc.verdict)
		})
	}
}

// Only what the caller heard of a read-back can be confirmed.
func TestACutReadBackIsEvidenceForWhatWasHeard(t *testing.T) {
	const read = "好的，您的预算是五千，对吗？"
	frames := func(n int) time.Duration { return time.Duration(n) * 20 * time.Millisecond }
	for _, tc := range []struct {
		name             string
		played, unplayed time.Duration
		verdict          string
	}{
		{"cut before the value", frames(41), frames(209), "ASKED_AGAIN"},
		{"cut inside the value's clause", frames(140), frames(110), "ASKED_AGAIN"},
		{"cut after it", frames(200), frames(50), "AGREED"},
		{"not known how much", -1, frames(250), "ASKED_AGAIN"},
		{"cut on its last word", frames(230), frames(20), "AGREED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var g valueGuard
			g.onBotSaid(1, "预算多少？")
			g.onBargeIn(Event{Type: EventTypeBargeIn, Turn: 2, Played: tc.played, Unplayed: tc.unplayed})
			g.onBotSaid(2, read)
			got := g.judgeValue("zh", "五千", []callerLine{{text: "嗯，好。", afterTurn: 2}, {text: "大概四千。", afterTurn: 1}})
			want := map[string]flow.SpokenVerdict{"ASKED_AGAIN": flow.SpokenContradicts, "AGREED": flow.SpokenAgrees}[tc.verdict]
			if got != want {
				t.Errorf("verdict = %v, want %v", got, want)
			}
		})
	}
}

// The same over a call: the session reports the cut, and drive hands it on.
func TestABargeInReachesTheValueGuard(t *testing.T) {
	r := newValueRig(t, leadRigOptions{})
	r.says("u1", "大概四千。")
	r.leg.manual()
	r.started()
	r.send(provider.Event{Type: provider.EventTypeAudioDelta, Audio: toneBytes(250 * 2 * media.RateProviderOut / 50)})
	r.send(provider.Event{Type: provider.EventTypeOutputTranscript, Text: "好的，您的预算是五千，对吗？", IsFinal: true})
	r.ended()
	r.leg.awaitQueued(t, 248)
	r.leg.play(41)
	r.says("u2", "嗯，好。")
	assertAsked(t, r.records(t, "record_budget", "五千"))
	r.assertVerdicts(t, "ASKED_AGAIN")
}

// A refused value would be lost when the call moves on before the caller can
// be asked: it is recorded and flagged, before the tool that moves it reads it.
func TestARefusedValueIsKeptWhenTheCallMovesOn(t *testing.T) {
	submits := strings.NewReplacer(
		`"on": "TOOL_RESULT", "tool": "hangup", "target": "bye"}`,
		`"on": "TOOL_RESULT", "tool": "hangup", "target": "bye"}, {"on": "TOOL_RESULT", "tool": "record_interest", "target": "bye"}`,
	).Replace(valueGuardFlow(""))
	t.Run("in the same response", func(t *testing.T) {
		r := newValueRig(t, leadRigOptions{flow: submits})
		r.says("u1", "五千。")
		r.started()
		r.calls("record_budget", "四千")
		r.calls("record_interest", "high")
		r.ended()
		assertAsked(t, r.answer(t))
		assertRecorded(t, r.answer(t))
		r.assertVerdicts(t, "ASKED_AGAIN")
		waitFor(t, "the results in the transcript", func() bool { return len(r.flagged(t)) == 3 })
		if got := r.flagged(t); !slices.Equal(got, []bool{false, true, false}) {
			t.Errorf("flags = %v, want the kept value's only", got)
		}
		r.assertSlot(t, "budget", "四千")
	})
	t.Run("in the next, before the caller spoke", func(t *testing.T) {
		setTurnReaders.Do(func() {
			otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(turnReader)))
		})
		r := newValueRig(t, leadRigOptions{flow: submits})
		r.says("u1", "五千。")
		assertAsked(t, r.records(t, "record_budget", "四千"))
		before := slotValueCounts(t)
		assertRecorded(t, r.records(t, "record_interest", "high"))
		r.assertVerdicts(t, "ASKED_AGAIN")
		if key := "FLAGGED/" + r.o.cfg.Profile.Name; slotValueCounts(t)[key]-before[key] != 1 {
			t.Error("the kept value was not counted as flagged")
		}
		r.assertSlot(t, "budget", "四千")
	})
	t.Run("not once the value was corrected", func(t *testing.T) {
		r := newValueRig(t, leadRigOptions{flow: submits})
		r.says("u1", "五千。")
		assertAsked(t, r.records(t, "record_budget", "四千"))
		assertRecorded(t, r.records(t, "record_budget", "五千"))
		assertRecorded(t, r.records(t, "record_interest", "high"))
		r.assertVerdicts(t, "ASKED_AGAIN", "AGREED")
		r.assertSlot(t, "budget", "五千")
	})
	t.Run("not over a newer value with nothing to compare", func(t *testing.T) {
		r := newValueRig(t, leadRigOptions{flow: submits})
		r.says("u1", "五千。")
		assertAsked(t, r.records(t, "record_budget", "四千"))
		assertRecorded(t, r.records(t, "record_budget", "几千"))
		assertRecorded(t, r.records(t, "record_interest", "high"))
		r.assertSlot(t, "budget", "几千")
	})
	t.Run("not once the caller was asked", func(t *testing.T) {
		r := newValueRig(t, leadRigOptions{flow: submits})
		r.says("u1", "五千。")
		assertAsked(t, r.records(t, "record_budget", "四千"))
		r.asks("四千，对吗？")
		r.says("u2", "算了，不说了。")
		assertRecorded(t, r.records(t, "record_interest", "high"))
		r.assertVerdicts(t, "ASKED_AGAIN")
		r.assertSlot(t, "budget", nil)
	})
}

func TestAFinalThatNeverComesRefusesNothing(t *testing.T) {
	r := newValueRig(t, leadRigOptions{})
	r.callerSpoke("u1")
	r.started()
	r.calls("record_budget", "四千")
	r.awaitFinalWaits(t, 1)
	r.finalWait.expire()
	r.ended()
	assertRecorded(t, r.answer(t))
	r.assertVerdicts(t, "UNVERIFIED")
}

// The wait blocks the call's loop, so only a value there is something to
// compare in waits, and a tool with an enum never does.
func TestAValueWithNothingToCompareIsNotJudged(t *testing.T) {
	r := newValueRig(t, leadRigOptions{})
	r.callerSpoke("u1")
	assertRecorded(t, r.records(t, "record_interest", "5000"))
	assertRecorded(t, r.records(t, "record_timeline", "年底前"))
	if got := len(r.finalWait.waits()); got != 0 {
		t.Errorf("%d waits for a final", got)
	}
	r.assertVerdicts(t)
}

// In a phase where the caller speaks next, slot results go without a turn when
// the response spoke. A refusal sent that way would leave the caller in silence.
func TestARefusedValueAsksForATurnWhereTheCallerSpeaksNext(t *testing.T) {
	r := newValueRig(t, leadRigOptions{flow: valueGuardFlow(`"isCallerNext": true,`), isQuiet: true})
	r.says("u1", "五千，下个月买。")
	r.started()
	r.speaks("好的。")
	r.calls("record_timeline", "下个月")
	r.calls("record_budget", "四千")
	r.ended()
	// Two slots in one response, each judged by itself.
	assertRecorded(t, r.answer(t))
	assertAsked(t, r.answer(t))
	r.assertVerdicts(t, "AGREED", "ASKED_AGAIN")
	if got := r.quiet.quietResults(); len(got) != 0 {
		t.Errorf("answered quietly: %v", got)
	}
}

func TestOverAnEndingUnderwayAValueIsFlaggedAndNotAskedAbout(t *testing.T) {
	r := newValueRig(t, leadRigOptions{})
	r.says("u1", "五千，再见。")
	r.actions.mu.Lock()
	r.actions.isEndingLocked = true
	r.actions.mu.Unlock()
	assertRecorded(t, r.records(t, "record_budget", "四千"))
	r.assertVerdicts(t, "FLAGGED")
}

// A slot tool that moves the call into an interest phase is judged for the
// interest first: its refusal spends nothing of the value's once.
func TestTheInterestGuardComesBeforeTheValueGuard(t *testing.T) {
	overlap := strings.NewReplacer(
		`{"on": "TOOL_RESULT", "tool": "hangup", "target": "bye"}`,
		`{"on": "TOOL_RESULT", "tool": "record_budget", "target": "agreed"}`,
		`"bye": {`, `"agreed": {"instruction": "Thank them.", "lead": {"intent": "HIGH"}}, "bye": {`,
	).Replace(valueGuardFlow(""))
	r := newValueRig(t, leadRigOptions{flow: overlap})
	r.says("u1", "不用了，谢谢。")
	if out := r.records(t, "record_budget", "四千"); !strings.Contains(out, "只是拒绝") {
		t.Errorf("answer = %s, want the interest guard's refusal", out)
	}
	r.assertVerdicts(t)
	r.says("u2", "那五千吧。")
	assertAsked(t, r.records(t, "record_budget", "四千"))
	if r.node() != "ask" {
		t.Errorf("the call moved to %q", r.node())
	}
	assertRecorded(t, r.records(t, "record_budget", "五千"))
	if r.node() != "agreed" {
		t.Errorf("the call is in %q, want agreed", r.node())
	}
}

// Neither the value nor the caller's words reach the log; the counter tells the
// four outcomes apart by provider.
func TestTheValueGuardCountsAndLogsNoWords(t *testing.T) {
	setTurnReaders.Do(func() {
		otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(turnReader)))
	})
	before := slotValueCounts(t)
	r := newValueRig(t, leadRigOptions{profileName: "value-guard-test"})
	r.says("u1", "大概七千三。")
	r.records(t, "record_budget", "8642")
	r.records(t, "record_budget", "8642")
	r.records(t, "record_budget", "7300")
	r.says("u2", "按摩。")
	r.records(t, "record_timeline", "下周")

	counts := slotValueCounts(t)
	for _, verdict := range []string{"ASKED_AGAIN", "FLAGGED", "AGREED", "UNVERIFIED"} {
		key := verdict + "/value-guard-test"
		if got := counts[key] - before[key]; got != 1 {
			t.Errorf("%s rose by %d, want 1 (%v, before %v)", verdict, got, counts, before)
		}
	}
	for _, secret := range []string{"8642", "7300", "七千三", "按摩", "下周"} {
		if strings.Contains(r.logs.String(), secret) {
			t.Errorf("the log holds %q", secret)
		}
	}
}

// slotValueCounts reads the counter by "verdict/provider". It runs up over the
// whole process, so a test compares two readings.
func slotValueCounts(t *testing.T) map[string]int64 {
	t.Helper()
	counts := map[string]int64{}
	var rm metricdata.ResourceMetrics
	if err := turnReader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "aicc_bot_slot_values_total" {
				continue
			}
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				verdict, _ := dp.Attributes.Value("verdict")
				provider, _ := dp.Attributes.Value("provider")
				counts[verdict.AsString()+"/"+provider.AsString()] += dp.Value
			}
		}
	}
	return counts
}

// An utterance known only from the request for its answer still answers the
// bot turn before it.
func TestAnUtteranceKnownFromItsAnswerHasItsBotTurn(t *testing.T) {
	r := newValueRig(t, leadRigOptions{})
	r.asks("五千，对吗？")
	waitFor(t, "the bot's turn", func() bool { return r.session.currentTurn() == 1 })
	r.session.noteCallerAnswerAsked("late")
	lines := r.session.callerLinesUpTo(r.session.ct.byID("late"))
	if len(lines) != 1 || lines[0].afterTurn != 1 {
		t.Errorf("lines = %+v, want one after turn 1", lines)
	}
}
