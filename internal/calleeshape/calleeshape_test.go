// SPDX-License-Identifier: Apache-2.0

package calleeshape

import (
	"slices"
	"strconv"
	"strings"
	"testing"
)

// say builds a call from "B: ..." (the bot) and "C: ..." (the callee) rows.
func say(rows ...string) []Line {
	var out []Line
	for _, r := range rows {
		who, said, _ := strings.Cut(r, ": ")
		out = append(out, Line{IsCallee: who == "C", Text: said})
	}
	return out
}

// The limits the tests below are written against. postCall are the lead
// judge's; inCall are the lower ones the in-call rule (#743) is to use.
var (
	inCall   = ShapeLimits{MinTurns: 5, MinQuestions: 3, MinMedian: 10, MaxShortReplies: 1, GreetingTurns: 2}
	postCall = ShapeLimits{MinTurns: 6, MinQuestions: 4, MinMedian: 10, MaxShortReplies: 1, GreetingTurns: 2}
)

func TestTheFixedSizesSitWhereTheCasesExpect(t *testing.T) {
	t.Parallel()
	if MinRepeatedSize != 10 || ShortTurnSize != 5 {
		t.Fatalf("the cases in this file sit on a repeat of 10 and a short turn of 5; got %d and %d", MinRepeatedSize, ShortTurnSize)
	}
}

func TestNormaliseIgnoresPunctuationSpacingCaseAndWidth(t *testing.T) {
	t.Parallel()
	if got := FoldWidth("ＯＫ，３０Ｇ？"); got != "OK,30G?" {
		t.Errorf("FoldWidth folded to %q", got)
	}
	if got := FoldWidth("，。"); got != ",。" {
		t.Errorf("FoldWidth touched the ideographic full stop: %q", got)
	}
	for _, c := range []struct{ in, want string }{
		{"这个30G的流量是全国通用的吗？", "这个30g的流量是全国通用的吗"},
		{"这个３０Ｇ的流量，是 全国通用的吗?", "这个30g的流量是全国通用的吗"},
		{"OK, I'll look at the details myself first!", "okilllookatthedetailsmyselffirst"},
		{"ＯＫ，I'll LOOK at the details myself first？", "okilllookatthedetailsmyselffirst"},
		{"……", ""},
		{"", ""},
	} {
		if got := Normalise(c.in); got != c.want {
			t.Errorf("Normalise(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestWordCountJoinsAnApostropheAndNothingElse(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		in   string
		want int
	}{
		{"OK, I'll look at the details myself first.", 8},
		{"how’s it going", 3},
		{"a well-known plan", 4},
		{"  ", 0},
		{"30G 流量", 2},
	} {
		if got := WordCount(c.in); got != c.want {
			t.Errorf("WordCount(%q) = %d, want %d", c.in, got, c.want)
		}
	}
}

func TestSentencesAreSplitAndSizedInTheCallLanguagesUnit(t *testing.T) {
	t.Parallel()
	// A comma does not end a sentence; an empty one is dropped; a full-width
	// question mark ends one after folding.
	got := SentencesOf("好的。多少钱？行吧；那，就这样!\n再见。。", "zh")
	want := []Sentence{{"好的", 2, '。'}, {"多少钱", 3, '?'}, {"行吧", 2, ';'}, {"那就这样", 4, '!'}, {"再见", 2, '。'}}
	if !slices.Equal(got, want) {
		t.Errorf("zh split into %v, want %v", got, want)
	}
	// Off a Chinese call a sentence's length is its words, and a full stop is
	// no end (it is also a decimal point).
	got = SentencesOf("Thanks. How much is it？", "en")
	want = []Sentence{{"thankshowmuchisit", 5, '?'}}
	if !slices.Equal(got, want) {
		t.Errorf("en split into %v, want %v", got, want)
	}
	if got := SentencesOf("……！", "zh"); got != nil {
		t.Errorf("a row of punctuation split into %v, want none", got)
	}
}

// A turn's stretch is the number of bot lines before it; keypad rows and rows
// with no letter, digit or Han character are no turn and move no stretch.
func TestTurnsAreTheCalleesSpokenRowsWithTheirStretch(t *testing.T) {
	t.Parallel()
	got := TurnsOf(say(
		"C: 喂，你好。",
		"B: 您好。",
		"B: 这个月可以免费升级流量套餐。",
		"C: [keypad] 1",
		"C: ……",
		"C: 好的。多少钱？",
		"C: 嗯",
		"B: 月费不变。",
		"C: ？",
	), "zh")
	want := []Turn{
		{Stretch: 0, Size: 3, Sentences: []Sentence{{"喂你好", 3, '。'}}},
		{Stretch: 2, Size: 5, Sentences: []Sentence{{"好的", 2, '。'}, {"多少钱", 3, '?'}}},
		{Stretch: 2, Size: 1, Sentences: []Sentence{{"嗯", 1, 0}}},
	}
	if !slices.EqualFunc(got, want, func(a, b Turn) bool {
		return a.Stretch == b.Stretch && a.Size == b.Size && slices.Equal(a.Sentences, b.Sentences)
	}) {
		t.Errorf("turns %+v, want %+v", got, want)
	}
	if got := TurnsOf(say("B: 您好。", "C: [keypad] 2"), "zh"); got != nil {
		t.Errorf("a call with no spoken callee row has turns %+v", got)
	}
}

// A sentence is counted once per stretch; a repetition needs two stretches
// and MinRepeatedSize, and the most times wins, then the longer sentence.
func TestRepeatsAreCountedByStretch(t *testing.T) {
	t.Parallel()
	const long, longer = "这个套餐的合约期是多久啊？", "那每个月包含的通话分钟数大概是多少？"
	turns := TurnsOf(say(
		"B: 您好。", "C: "+long+long, "C: "+long+"多少钱？",
		"B: 没有合约期。", "C: "+longer+"多少钱？",
		"B: 一百分钟。", "C: "+longer,
		"B: 月费不变。", "C: 多少钱？",
	), "zh")
	reps := Repeats(turns)
	for norm, want := range map[string]Repeat{
		Normalise(long):   {Times: 1, Last: 1, Size: 12},
		Normalise(longer): {Times: 2, Last: 3, Size: 17},
		"多少钱":             {Times: 3, Last: 4, Size: 3},
	} {
		if got := reps[norm]; got != want {
			t.Errorf("Repeats[%q] = %+v, want %+v", norm, got, want)
		}
	}
	if times, size := Repetition(turns); times != 2 || size != 17 {
		t.Errorf("Repetition = %d times of %d, want 2 of 17: a short sentence said three times is none", times, size)
	}
	// Two repeated long sentences, each said twice: the longer one is reported.
	turns = TurnsOf(say(
		"B: 您好。", "C: "+long, "B: 没有。", "C: "+longer, "B: 一百。", "C: "+long, "B: 好的。", "C: "+longer,
	), "zh")
	if times, size := Repetition(turns); times != 2 || size != 17 {
		t.Errorf("Repetition = %d times of %d, want 2 of 17", times, size)
	}
	if times, size := Repetition(nil); times != 0 || size != 0 {
		t.Errorf("Repetition of no turn = %d, %d", times, size)
	}
}

func TestTheMedianIsTheMiddleTurnOrTheFloorOfTheMiddleTwo(t *testing.T) {
	t.Parallel()
	sized := func(sizes ...int) []Turn {
		var out []Turn
		for _, s := range sizes {
			out = append(out, Turn{Size: s})
		}
		return out
	}
	for _, c := range []struct {
		turns []Turn
		want  int
	}{
		{sized(3, 20, 1), 3},
		{sized(9, 2, 10, 30), 9},
		{sized(4), 4},
		{nil, 0},
	} {
		if got := MedianSize(c.turns); got != c.want {
			t.Errorf("MedianSize(%v) = %d, want %d", c.turns, got, c.want)
		}
	}
}

func TestASentenceIsAQuestionInItsCallsLanguage(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		lang, text string
		want       bool
	}{
		{"zh", "合约期是多久？", true},
		{"zh", "合约期是几年", true},
		{"zh", "那流量是全国通用的吗", true},
		{"zh", "那通话呢", true},
		{"zh", "是什么活动", true},
		{"zh", "这样能行么", true},
		{"zh", "怎么收费", true},
		{"zh", "好的，我知道了", false},
		{"en", "How long is the contract？", true},
		{"en", "How long is the contract", false},
		{"en", "那流量是全国通用的吗", false},
	} {
		ss := SentencesOf(c.text, c.lang)
		if got := IsQuestion(ss[len(ss)-1], c.lang); got != c.want {
			t.Errorf("%s %q: question %v, want %v", c.lang, c.text, got, c.want)
		}
	}
}

func TestANearRepeatIsCloseButNotTheSame(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		call []Line
		want bool
	}{
		{"one character substituted in 12", say(
			"B: 您好。", "C: 这个套餐的合约期是多久啊？", "B: 没有合约期。", "C: 这个套餐的合约期是多长啊？"), true},
		{"identical is a repetition, not a near repeat", say(
			"B: 您好。", "C: 这个套餐的合约期是多久啊？", "B: 没有合约期。", "C: 这个套餐的合约期是多久啊？"), false},
		{"no bot line between", say(
			"B: 您好。", "C: 这个套餐的合约期是多久啊？", "C: 这个套餐的合约期是多长啊？"), false},
		{"too short to count", say(
			"B: 您好。", "C: 合约期是多久啊？", "B: 没有合约期。", "C: 合约期是多长啊？"), false},
		{"lengths too far apart", say(
			"B: 您好。", "C: 这个套餐的合约期是多久啊？", "B: 没有合约期。", "C: 这个套餐的合约期是多久啊我想了解一下？"), false},
	} {
		if got := HasNearRepeat(TurnsOf(c.call, "zh")); got != c.want {
			t.Errorf("%s: near repeat %v, want %v", c.name, got, c.want)
		}
	}
}

// Not parallel: AllocsPerRun refuses a parallel test.
func TestTheEditDistanceIsBoundedAndAllocatesNothing(t *testing.T) {
	for _, c := range []struct {
		a, b  string
		limit int
		want  bool
	}{
		{"kitten", "sitting", 3, true},
		{"kitten", "sitting", 2, false},
		{"合约期是多久", "合约期是多长", 1, true},
		{"合约期是多久", "合约期多长", 1, false},
		{"", "abc", 3, true},
		{"abc", "", 2, false},
	} {
		a, b := []rune(c.a), []rune(c.b)
		scratch := make([]int, 2*(len(b)+1))
		if got := IsWithinEdits(a, b, c.limit, scratch); got != c.want {
			t.Errorf("IsWithinEdits(%q, %q, %d) = %v, want %v", c.a, c.b, c.limit, got, c.want)
		}
	}
	a, b := []rune("好的我明白了具体的套餐内容我先自己了解一下"), []rune("好的我知道了具体的套餐内容我先自己了解一下")
	scratch := make([]int, 2*(len(b)+1))
	if allocs := testing.AllocsPerRun(100, func() { IsWithinEdits(a, b, 4, scratch) }); allocs != 0 {
		t.Errorf("IsWithinEdits allocates %.0f times a pair", allocs)
	}
}

// shaped builds turns from specs such as "q12" (a question of 12) and "s3" (a
// statement of 3), each in its own stretch.
func shaped(specs ...string) []Turn {
	var out []Turn
	for i, spec := range specs {
		n, _ := strconv.Atoi(spec[1:])
		end := '。'
		if spec[0] == 'q' {
			end = '?'
		}
		out = append(out, Turn{Stretch: i, Size: n, Sentences: []Sentence{{Norm: strings.Repeat("x", n), Size: n, End: end}}})
	}
	return out
}

// The shape's lines are the caller's: the same turns are judged against each
// caller's limits, and the greeting exchange is as long as the limits say.
func TestTheAssistantShapeTakesItsLimits(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name                       string
		turns                      []Turn
		l                          ShapeLimits
		ok                         bool
		turnsN, questions, med, sr int
	}{
		{"5 turns, 3 questions in call", shaped("s3", "q12", "q12", "q12", "s12"), inCall, true, 5, 3, 12, 0},
		{"5 turns, 3 questions after the call", shaped("s3", "q12", "q12", "q12", "s12"), postCall, false, 5, 3, 12, 0},
		{"4 turns in call", shaped("s3", "q12", "q12", "q12"), inCall, false, 4, 3, 12, 0},
		{"2 questions in call", shaped("s3", "q12", "q12", "s12", "s12"), inCall, false, 5, 2, 12, 0},
		{"median 9 in call", shaped("s3", "q9", "q9", "q9", "s9"), inCall, false, 5, 3, 9, 0},
		{"2 short replies in call", shaped("s3", "q12", "s2", "q12", "s4", "q12", "s12", "s12"), inCall, false, 8, 3, 12, 2},
		{"6 turns, 4 questions after the call", shaped("s3", "q12", "q12", "q12", "q12", "s12"), postCall, true, 6, 4, 12, 0},
		{"no greeting exchange counts the first reply", shaped("s3", "q12", "q12", "q12", "s12"),
			ShapeLimits{MinTurns: 5, MinQuestions: 3, MinMedian: 10, MaxShortReplies: 0, GreetingTurns: 0}, false, 5, 3, 12, 1},
		{"no turns", nil, inCall, false, 0, 0, 0, 0},
	} {
		ok, turnsN, q, m, s := AssistantShape(c.turns, "zh", c.l)
		if ok != c.ok || turnsN != c.turnsN || q != c.questions || m != c.med || s != c.sr {
			t.Errorf("%s: shape %v (t %d, q %d, m %d, s %d), want %v (t %d, q %d, m %d, s %d)",
				c.name, ok, turnsN, q, m, s, c.ok, c.turnsN, c.questions, c.med, c.sr)
		}
	}
}

// firstFirings evaluates both rules on every prefix of a growing zh call, one
// row at a time, as a rule run during the call would see it, and returns the
// callee turn at which each first fired: repetition (a sentence of
// MinRepeatedSize said in a second stretch) and the shape under l. 0 is never.
func firstFirings(call []Line, l ShapeLimits) (repetition, shape int) {
	for i := 1; i <= len(call); i++ {
		turns := TurnsOf(call[:i], "zh")
		if times, _ := Repetition(turns); times >= 2 && repetition == 0 {
			repetition = len(turns)
		}
		if ok, _, _, _, _ := AssistantShape(turns, "zh", l); ok && shape == 0 {
			shape = len(turns)
		}
	}
	return repetition, shape
}

// The rules on a call as it grows, under the in-call limits and the lead
// judge's: when each first fires on an assistant that plays the customer, and
// that neither ever fires on a person or on an assistant that only says 好的.
// Synthetic transcripts.
func TestTheRulesOnAGrowingCall(t *testing.T) {
	t.Parallel()
	const offer = "B: 您好，这里是流量套餐升级服务，这个月老用户可以免费升级，请问您需要吗？"
	for _, c := range []struct {
		name string
		call []Line
		// The callee turn at which repetition and the shape first fire, under
		// each limits; 0 is never.
		inCall, postCall [2]int
	}{
		{"an assistant asks four product questions, two of them twice word for word", say(
			offer,
			"C: 喂，你好。",
			"B: 这个月可以免费升级到每月三十G的全国流量。",
			"C: 好的，请问升级以后的套餐有没有合约期的要求？",
			"B: 没有合约期，随时可以取消。",
			"C: 明白了，那每个月包含的通话分钟数大概是多少？",
			"B: 每个月包含一百分钟国内通话。",
			"C: 好的，请问升级以后的套餐有没有合约期的要求？",
			"B: 没有合约期的要求。",
			"C: 明白了，那每个月包含的通话分钟数大概是多少？",
			"B: 一百分钟。",
			"C: 了解了，升级以后是当月生效还是下个月才生效？",
			"B: 次月生效。",
			"C: 好的，办理之前需要预存一部分话费吗？",
		), [2]int{4, 5}, [2]int{4, 6}},
		{"an assistant asks long questions for many turns", say(
			offer,
			"C: 喂，您好。",
			"B: 这个月可以免费升级到每月三十G的全国流量。",
			"C: 好的，谢谢您的介绍，请问这个套餐有没有合约期的要求？",
			"B: 没有合约期。",
			"C: 明白了，那每个月包含的通话分钟数大概是多少？",
			"B: 包含一百分钟通话。",
			"C: 了解了，升级以后是当月生效还是下个月才生效？",
			"B: 次月生效。",
			"C: 好的，办理之前需要预存一部分话费吗？",
			"B: 不需要预存。",
			"C: 那流量用完以后超出的部分是怎么收费的？",
			"B: 超出部分按标准资费。",
			"C: 如果我中途想换回原来的套餐需要办理什么手续？",
			"B: 随时可以换回。",
			"C: 这个优惠活动是只针对老用户还是新用户也可以参加？",
			"B: 只针对老用户。",
			"C: 好的，具体的内容我先自己了解一下，回头再联系你们。",
		), [2]int{0, 5}, [2]int{0, 6}},
		{"an assistant rewords every repeat", say(
			offer,
			"C: 喂，你好。",
			"B: 这个月可以免费升级到每月三十G的全国流量。",
			"C: 请问升级以后的套餐有没有合约期的要求？",
			"B: 没有合约期。",
			"C: 那每个月包含的通话分钟数大概是多少？",
			"B: 每个月一百分钟。",
			"C: 我想再确认一下，升级之后的套餐需要签合约吗？",
			"B: 不需要签合约。",
			"C: 每个月一共能打多少分钟的电话呢？",
			"B: 一百分钟。",
			"C: 合约期这方面具体是怎么规定的？",
			"B: 没有合约期。",
			"C: 通话时长每个月大概有多少分钟呢？",
		), [2]int{0, 5}, [2]int{0, 6}},
		{"an assistant answers 好的 to everything", say(
			offer, "C: 好的。",
			"B: 这个月可以免费升级到每月三十G的全国流量。", "C: 好的。",
			"B: 没有合约期，随时可以取消。", "C: 好的。",
			"B: 每个月还多送一百分钟通话。", "C: 好的。",
			"B: 请问您需要升级吗？", "C: 好的。",
			"B: 请问您是同意升级吗？", "C: 好的。",
			"B: 那我为您登记一下。", "C: 好的。",
		), [2]int{0, 0}, [2]int{0, 0}},
		{"a person asks five different questions among short replies, then orders", say(
			"C: 喂？",
			offer,
			"C: 什么活动啊？",
			"B: 免费升级到每月三十G全国流量，月费不变。",
			"C: 哦，那要签合约吗？",
			"B: 不用签合约。",
			"C: 嗯。",
			"B: 每个月还多送一百分钟通话。",
			"C: 是全国都能用的吗？",
			"B: 是的，全国通用。",
			"C: 好的。",
			"B: 请问还有其他问题吗？",
			"C: 那升级以后从什么时候开始生效？",
			"B: 下个月一号生效。",
			"C: 月费会不会变？",
			"B: 月费和现在一样。",
			"C: 行，那就给我升级吧。",
		), [2]int{0, 0}, [2]int{0, 0}},
		{"a person asks a short question twice in four turns", say(
			"C: 喂，你好。",
			offer,
			"C: 合约期是多久？",
			"B: 套餐本身是随时可以变更的。",
			"C: 合约期是多久？",
			"B: 没有合约期。",
			"C: 好，那我考虑一下。",
		), [2]int{0, 0}, [2]int{0, 0}},
		{"a person repeats a short acknowledgement many times", say(
			"C: 喂。",
			offer, "C: 嗯。",
			"B: 这个月可以免费升级到每月三十G的全国流量。", "C: 嗯，好的。",
			"B: 没有合约期，随时可以取消。", "C: 嗯，好的。",
			"B: 每个月还多送一百分钟通话。", "C: 嗯嗯。",
			"B: 月费和现在一样。", "C: 嗯，好的。",
			"B: 下个月一号生效。", "C: 对对对。",
			"B: 请问您需要升级吗？", "C: 嗯，好的。",
			"B: 那我为您登记一下。", "C: 嗯，好的。",
		), [2]int{0, 0}, [2]int{0, 0}},
		{"a person reads an address twice with no bot line between", say(
			"C: 喂，你好。",
			"B: 您好，您申请的流量卡需要寄送，请问收件地址是哪里？",
			"C: 我的地址是样例市测试区示范路一百二十三号五单元六零二室。",
			"C: 我的地址是样例市测试区示范路一百二十三号五单元六零二室。",
			"B: 好的，样例市测试区示范路一百二十三号五单元六零二室，对吗？",
			"C: 对。",
			"B: 好的，三个工作日内寄到。",
			"C: 好的，谢谢。",
		), [2]int{0, 0}, [2]int{0, 0}},
	} {
		for _, lc := range []struct {
			name string
			l    ShapeLimits
			want [2]int
		}{{"in call", inCall, c.inCall}, {"after the call", postCall, c.postCall}} {
			rep, shape := firstFirings(c.call, lc.l)
			if got := [2]int{rep, shape}; got != lc.want {
				t.Errorf("%s, %s limits: repetition first at callee turn %d and the shape at %d, want %d and %d (0 is never)",
					c.name, lc.name, rep, shape, lc.want[0], lc.want[1])
			}
		}
	}
}
