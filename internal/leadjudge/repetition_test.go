// SPDX-License-Identifier: Apache-2.0

package leadjudge

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// say builds a call from "B: ..." and "C: ..." turns, as the judge reads it.
func say(turns ...string) []line {
	var lines []store.TranscriptLine
	for _, t := range turns {
		who, said, _ := strings.Cut(t, ": ")
		if who == "B" {
			lines = append(lines, bot(said))
		} else {
			lines = append(lines, callee(said))
		}
	}
	return inputOf(lines)
}

func TestNormaliseIgnoresPunctuationSpacingCaseAndWidth(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ in, want string }{
		{"这个30G的流量是全国通用的吗？", "这个30g的流量是全国通用的吗"},
		{"这个３０Ｇ的流量，是 全国通用的吗?", "这个30g的流量是全国通用的吗"},
		{"OK, I'll look at the details myself first!", "okilllookatthedetailsmyselffirst"},
		{"ＯＫ，I'll LOOK at the details myself first？", "okilllookatthedetailsmyselffirst"},
		{"……", ""},
	} {
		if got := normalise(c.in); got != c.want {
			t.Errorf("normalise(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	// A comma does not end a sentence; an empty one is dropped.
	got := sentencesOf("好的。多少钱？行吧；那，就这样!\n再见", "zh")
	want := []sentence{{"好的", 2, '。'}, {"多少钱", 3, '?'}, {"行吧", 2, ';'}, {"那就这样", 4, '!'}, {"再见", 2, 0}}
	if !slices.Equal(got, want) {
		t.Errorf("sentencesOf split into %v, want %v", got, want)
	}
	// Off a Chinese call a sentence's length is its words.
	got = sentencesOf("OK, I'll look at the details myself first. How much is it？", "en")
	want = []sentence{{"okilllookatthedetailsmyselffirsthowmuchisit", 12, '?'}}
	if !slices.Equal(got, want) {
		t.Errorf("sentencesOf split into %v, want %v", got, want)
	}
}

// The same normalised callee sentence of minRepeatedRunes or more, said in
// two turns the bot spoke between, is a repetition; anything less is not.
func TestARepeatedLongCalleeSentenceIsDecidedInCode(t *testing.T) {
	t.Parallel()
	if minRepeatedRunes != 10 {
		t.Fatalf("the cases below sit on either side of 10 (runes in zh, words in en); minRepeatedRunes is %d", minRepeatedRunes)
	}
	for _, c := range []struct {
		name  string
		call  []line
		times int
	}{
		{"zh 10 runes, twice", say(
			"B: 您好，这个月可以免费升级流量套餐。", "C: 那这个要签几年合约啊？",
			"B: 套餐每月30G全国流量。", "C: 那这个要签几年合约啊？"), 2},
		{"zh 9 runes, twice", say(
			"B: 您好，这个月可以免费升级流量套餐。", "C: 那这个要签几年合约？",
			"B: 套餐每月30G全国流量。", "C: 那这个要签几年合约？"), 0},
		{"en 10 words, twice", say(
			"B: We have a data upgrade this month.", "C: Could you tell me how long the contract would run?",
			"B: You get 30 gigabytes.", "C: Could you tell me how long the contract would run?"), 2},
		{"en 9 words, twice", say(
			"B: We have a data upgrade this month.", "C: Could you tell me how long the contract runs?",
			"B: You get 30 gigabytes.", "C: Could you tell me how long the contract runs?"), 0},
		{"en what a person says twice on a bad line", say(
			"B: We have a data upgrade this month.", "C: Sorry, what was that? How much is it?",
			"B: You get 30 gigabytes.", "C: Sorry, what was that? How much is it?"), 0},
		{"zh width and punctuation variants", say(
			"B: 您好，这个月可以免费升级流量套餐。", "C: 好的。这个30G的流量是全国通用的吗？",
			"B: 每月还送100分钟通话。", "C: 嗯。这个３０Ｇ的流量，是 全国通用的吗?"), 2},
		{"en case and width variants", say(
			"B: We have a data upgrade this month.", "C: How long is the contract? OK, I will look at the details myself first and call you back.",
			"B: There is no contract.", "C: Does it include calls? ＯＫ，I will LOOK at the details myself first and call you back"), 2},
		{"three turns", say(
			"B: 您好。", "C: 好的，我先自己了解一下具体的套餐内容。",
			"B: 每月30G。", "C: 好的，我先自己了解一下具体的套餐内容。",
			"B: 月费不变。", "C: 好的，我先自己了解一下具体的套餐内容！"), 3},
		{"zh a short phrase", say(
			"B: 您好，这个月可以免费升级流量套餐。", "C: 多少钱？",
			"B: 每月30G全国流量。", "C: 多少钱？"), 0},
		{"en a short phrase", say(
			"B: We have a data upgrade this month.", "C: How much?",
			"B: You get 30 gigabytes.", "C: how much?"), 0},
		{"twice inside one turn", say(
			"B: 您好，这个月可以免费升级流量套餐。", "C: 那这个要签几年合约啊？那这个要签几年合约啊？"), 0},
		{"two rows with no bot line between", say(
			"B: 您好，这个月可以免费升级流量套餐。", "C: 那这个要签几年合约啊？", "C: 那这个要签几年合约啊？"), 0},
		{"the bot's lines never count", say(
			"B: 这个月老用户可以免费升级到每月30G的流量套餐。", "C: 嗯。",
			"B: 这个月老用户可以免费升级到每月30G的流量套餐。", "C: 这个月老用户可以免费升级到每月30G的流量套餐？"), 0},
		{"keypad rows never count", say(
			"B: 请输入您的号码。", "C: [keypad] 1234567890",
			"B: 请再输入一次。", "C: [keypad] 1234567890"), 0},
	} {
		lang := "zh"
		if strings.HasPrefix(c.name, "en") {
			lang = "en"
		}
		if times, _ := repetition(calleeTurns(c.call, lang)); times != c.times {
			t.Errorf("%s: said %d times, want %d", c.name, times, c.times)
		}
	}
}

// A repetition is MACHINE without a request, with a reason in the call's
// language that names repetition and how often, and quotes nothing.
func TestARepeatIsMachineWithoutARequest(t *testing.T) {
	t.Parallel()
	const repeated = "好的，我先自己了解一下具体的套餐内容，回头再联系你们。"
	for _, tc := range []struct {
		lang  string
		lines []store.TranscriptLine
		words []string
	}{
		{"zh", []store.TranscriptLine{
			bot("您好，这个月老用户可以免费升级流量套餐，请问您需要吗？"), callee("合约期是多久？" + repeated),
			bot("没有合约期。"), callee("包含通话吗？" + repeated),
			bot("包含100分钟通话。"), callee(repeated),
		}, []string{"重复", "3次"}},
		{"en", []store.TranscriptLine{
			bot("Hello, we have a free data upgrade this month. Would you like it?"),
			callee("Is there a contract? Thank you, I will look at the details myself first."),
			bot("There is no contract."),
			callee("Are calls included? Thank you, I will look at the details myself first."),
		}, []string{"repetition", "2 times"}},
	} {
		st := newFakeStore(campaign.LeadHigh, tc.lang, 10*time.Second, tc.lines...)
		llm := &fakeLLM{replies: []func(context.Context) (string, error){says(`{"verdict":"UNDECIDED","reason":"x"}`)}}
		judgeOnce(t, newTestService(st, llm), st)
		verdict, lead, reason := st.state()
		if verdict != campaign.VerdictMachine || lead != campaign.LeadNone {
			t.Errorf("%s: verdict %s lead %s, want MACHINE NONE", tc.lang, verdict, lead)
		}
		for _, w := range tc.words {
			if !strings.Contains(reason, w) {
				t.Errorf("%s: reason %q does not say %q", tc.lang, reason, w)
			}
		}
		if strings.Contains(reason, "了解一下具体的套餐内容") || strings.Contains(reason, "look at the details") {
			t.Errorf("%s: the reason quotes the sentence: %q", tc.lang, reason)
		}
		if n := len(llm.requests()); n != 0 {
			t.Errorf("%s: %d requests, want none", tc.lang, n)
		}
	}
}

// Near repetition is a fact for the model, never decided in code: two long
// callee sentences in separate turns within a fifth of the longer one's
// length in edits, and not the same.
func TestANearRepeatIsAFactForTheModel(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		call []line
		want bool
	}{
		{"one character substituted in 12", say(
			"B: 您好。", "C: 这个套餐的合约期是多久啊？",
			"B: 没有合约期。", "C: 这个套餐的合约期是多长啊？"), true},
		{"two characters changed in a long one", say(
			"B: 您好。", "C: 好的，我明白了，具体的套餐内容我先自己了解一下，回头再联系你们。",
			"B: 没有合约期。", "C: 好的，我知道了，具体的套餐内容我先自己了解一下，回头再联系你们。"), true},
		{"two different sentences", say(
			"B: 您好。", "C: 这个套餐的合约期是多久啊？",
			"B: 没有合约期。", "C: 每个月包含多少分钟的通话？"), false},
		{"identical is the code's, not a near repeat", say(
			"B: 您好。", "C: 这个套餐的合约期是多久啊？",
			"B: 没有合约期。", "C: 这个套餐的合约期是多久啊？"), false},
		{"no bot line between", say(
			"B: 您好。", "C: 这个套餐的合约期是多久啊？", "C: 这个套餐的合约期是多长啊？"), false},
		{"too short to count", say(
			"B: 您好。", "C: 合约期是多久啊？",
			"B: 没有合约期。", "C: 合约期是多长啊？"), false},
		{"lengths too far apart", say(
			"B: 您好。", "C: 这个套餐的合约期是多久啊？",
			"B: 没有合约期。", "C: 这个套餐的合约期是多久啊我想了解一下？"), false},
	} {
		turns := calleeTurns(c.call, "zh")
		if got := factsOf(turns, "zh", 0).isNearRepeat; got != c.want {
			t.Errorf("%s: near repeat %v, want %v", c.name, got, c.want)
		}
		if times, _ := repetition(turns); c.want && times >= 2 {
			t.Errorf("%s: a near repeat was decided in code", c.name)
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
		{"合约期是多久", "合约期是多久", 0, true},
		{"合约期是多久", "合约期是多长", 1, true},
		{"合约期是多久", "合约期多长", 1, false},
		{"", "abc", 3, true},
		{"abc", "", 2, false},
	} {
		a, b := []rune(c.a), []rune(c.b)
		scratch := make([]int, 2*(len(b)+1))
		if got := isWithinEdits(a, b, c.limit, scratch); got != c.want {
			t.Errorf("isWithinEdits(%q, %q, %d) = %v, want %v", c.a, c.b, c.limit, got, c.want)
		}
	}
	a, b := []rune("好的我明白了具体的套餐内容我先自己了解一下"), []rune("好的我知道了具体的套餐内容我先自己了解一下")
	scratch := make([]int, 2*(len(b)+1))
	if allocs := testing.AllocsPerRun(100, func() { isWithinEdits(a, b, 4, scratch) }); allocs != 0 {
		t.Errorf("isWithinEdits allocates %.0f times a pair", allocs)
	}
}

func TestACalleeTurnIsAQuestionByItsLastSentence(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		lang, text string
		want       bool
	}{
		{"zh", "好的，合约期是多久？", true},
		{"zh", "好的，合约期是几年", true},
		{"zh", "那流量是全国通用的吗", true},
		{"zh", "那通话呢", true},
		{"zh", "要签几年", true},
		{"zh", "是什么活动", true},
		{"zh", "这样能行么", true},
		{"zh", "多少钱？好的，我知道了。", false},
		{"zh", "好的，我先自己了解一下。", false},
		{"zh", "真的吗？！", true},
		{"en", "Thanks. How long is the contract?", true},
		{"en", "ＯＫ，how long is the contract？", true},
		{"en", "How long is the contract", false},
		{"en", "How much? Okay, I'll think about it.", false},
	} {
		ss := sentencesOf(c.text, c.lang)
		if got := isQuestion(ss[len(ss)-1], c.lang); got != c.want {
			t.Errorf("%s %q: question %v, want %v", c.lang, c.text, got, c.want)
		}
	}
}

// The facts count the callee's spoken turns over the whole call and render
// as plain lines; a line with nothing to say is left out.
func TestTheCallFactsAreCountedAndRendered(t *testing.T) {
	t.Parallel()
	call := say(
		"C: 喂，您好。",
		"B: 您好，这个月老用户可以免费升级流量套餐，请问您需要吗？",
		"C: 好的，谢谢您的介绍，这个套餐的合约期是多久啊？",
		"B: 没有合约期。",
		"C: 多少钱？",
		"B: 月费不变。",
		"C: [keypad] 1",
		"C: 多少钱？",
		"B: 月费和现在一样。",
		"C: 明白了，那每个月包含多少分钟通话，超出以后怎么收费",
		"B: 包含100分钟。",
		"C: 嗯。",
		"B: 那我先不打扰您了。",
		"C: 好的，谢谢您的介绍，这个套餐的合约期是多长啊。",
	)
	f := factsOf(calleeTurns(call, "zh"), "zh", 118)
	want := callFacts{botSec: 118, turns: 7, questions: 4, shortTurns: 4, medianTurn: 3, longestRepeat: 3, isNearRepeat: true}
	if f != want {
		t.Errorf("facts %+v, want %+v", f, want)
	}
	block := factsBlock(f, wordsFor["zh"])
	wantBlock := "通话数据（平台按整通电话统计）：\n" +
		"- 与机器人通话时长：118 秒\n" +
		"- 被叫发言轮数：7\n" +
		"- 被叫每轮发言的中位长度：3 个字\n" +
		"- 以问句结尾的被叫发言：4 轮\n" +
		"- 不超过 5 个字的被叫发言：4 轮\n" +
		"- 在另一轮又说过一遍的被叫句子，最长的：3 个字\n" +
		"- 被叫有一句话几乎一字不差地又说了一遍：是\n"
	if block != wantBlock {
		t.Errorf("zh block:\n%s\nwant:\n%s", block, wantBlock)
	}
	en := factsBlock(callFacts{turns: 2, medianTurn: 6, questions: 1}, wordsFor["en"])
	wantEN := "Call facts, counted by the platform over the whole call:\n" +
		"- callee turns: 2\n" +
		"- median length of a callee turn: 6 words\n" +
		"- callee turns that end in a question: 1\n" +
		"- callee turns of 5 words or fewer: 0\n"
	if en != wantEN {
		t.Errorf("en block with no time and no repeat:\n%s\nwant:\n%s", en, wantEN)
	}
	// The median is the middle turn's length, or the mean of the two middle
	// ones; long turns make a long median however short the greeting is.
	for _, c := range []struct {
		call []line
		want int
	}{
		{say("C: 喂。", "B: 您好。", "C: 好的，请问这个套餐的合约期是多久？", "B: 没有合约期。", "C: 好的，那每个月包含多少分钟的通话呢？"), 15},
		{say("C: 喂。", "B: 您好。", "C: 多少钱？", "B: 月费不变。", "C: 嗯。", "B: 您要办理吗？", "C: 这个呀，我再想想。"), 2},
		{nil, 0},
	} {
		if got := factsOf(calleeTurns(c.call, "zh"), "zh", 0).medianTurn; got != c.want {
			t.Errorf("median of %v = %d, want %d", c.call, got, c.want)
		}
	}
	// A repeated sound is no repeated sentence.
	if f := factsOf(calleeTurns(say("B: 您好。", "C: 嗯。", "B: 升级吗？", "C: 嗯"), "zh"), "zh", 0); f.longestRepeat != 0 {
		t.Errorf("a repeated 嗯 counts as a sentence of %d", f.longestRepeat)
	}
}

// The model is sent the facts with the transcript, the time with the bot
// from the CDR, and a call whose CDR has none leaves that line out.
func TestTheFactsReachTheModel(t *testing.T) {
	t.Parallel()
	for _, botSec := range []int{0, 42} {
		st := newFakeStore(campaign.LeadHigh, "en", 10*time.Second, acceptedCall...)
		st.j.BotSec = botSec
		llm := &fakeLLM{replies: []func(context.Context) (string, error){says(`{"verdict":"CONFIRMED","reason":"ok"}`)}}
		judgeOnce(t, newTestService(st, llm), st)
		reqs := llm.requests()
		if len(reqs) != 1 {
			t.Fatalf("%d requests, want 1", len(reqs))
		}
		user := reqs[0].User
		for _, want := range []string{"Call facts", "- callee turns: 2\n", "- callee turns that end in a question: 1\n"} {
			if !strings.Contains(user, want) {
				t.Errorf("bot %d s: the prompt lacks %q:\n%s", botSec, want, user)
			}
		}
		if has := strings.Contains(user, "- time with the bot: 42 s\n"); has != (botSec == 42) {
			t.Errorf("bot %d s: time line shown %v:\n%s", botSec, has, user)
		}
		if strings.Contains(user, "time with the bot: 0") {
			t.Errorf("an unknown time is shown as 0:\n%s", user)
		}
	}
}

// shaped builds callee turns from specs such as "q12" (a question of 12) and
// "s3" (a statement of 3), each in its own stretch, so the shape rule can be
// put exactly on its lines.
func shaped(t *testing.T, specs ...string) []turn {
	t.Helper()
	var out []turn
	for i, spec := range specs {
		n, err := strconv.Atoi(spec[1:])
		if err != nil {
			t.Fatalf("spec %q: %v", spec, err)
		}
		end := '。'
		if spec[0] == 'q' {
			end = '?'
		}
		norm := strings.Repeat("x", n)
		out = append(out, turn{stretch: i, size: n, sentences: []sentence{{norm: norm, size: n, end: end}}})
	}
	return out
}

// The shape rule fires only when every one of its four lines holds, each
// tested one below and on its line; the first two turns are the greeting
// exchange and their short replies are not counted.
func TestTheAssistantShapeRuleSitsOnItsLines(t *testing.T) {
	t.Parallel()
	if minShapeTurns != 6 || minShapeQuestions != 4 || minShapeMedian != 10 || maxShapeShortReplies != 1 || shapeGreetingTurns != 2 {
		t.Fatal("the cases below sit on the lines 6 turns, 4 questions, median 10, 1 short reply after 2 greeting turns")
	}
	for _, c := range []struct {
		name       string
		turns      []turn
		ok         bool
		t, q, m, s int
	}{
		{"on every line", shaped(t, "s3", "q12", "q12", "q12", "q12", "s12"), true, 6, 4, 12, 0},
		{"5 turns", shaped(t, "s3", "q12", "q12", "q12", "q12"), false, 5, 4, 12, 0},
		{"3 questions", shaped(t, "s3", "q12", "q12", "q12", "s12", "s12"), false, 6, 3, 12, 0},
		{"median 9", shaped(t, "s3", "q9", "q9", "q9", "q9", "s9"), false, 6, 4, 9, 0},
		{"median 10", shaped(t, "s3", "q10", "q10", "q10", "q10", "s10"), true, 6, 4, 10, 0},
		{"an even count's median is the floor of the middle two", shaped(t, "s3", "q9", "q9", "q10", "q12", "s12"), false, 6, 4, 9, 0},
		{"1 short reply after the greeting", shaped(t, "s3", "q12", "s2", "q12", "q12", "q12", "s12"), true, 7, 4, 12, 1},
		{"2 short replies after the greeting", shaped(t, "s3", "q12", "s2", "q12", "s4", "q12", "q12", "s12"), false, 8, 4, 12, 2},
		{"short replies in the greeting exchange are not counted", shaped(t, "s2", "s3", "q12", "q12", "q12", "q12", "s12"), true, 7, 4, 12, 0},
		{"a short reply on the third turn is", shaped(t, "s12", "s12", "s5", "q12", "q12", "q12", "q12"), true, 7, 4, 12, 1},
		{"a short reply of 6 is not short", shaped(t, "s3", "q12", "s6", "s6", "q12", "q12", "q12"), true, 7, 4, 12, 0},
		{"no turns", nil, false, 0, 0, 0, 0},
	} {
		ok, gotT, q, m, s := hasAssistantShape(c.turns, "zh")
		if ok != c.ok || gotT != c.t || q != c.q || m != c.m || s != c.s {
			t.Errorf("%s: shape %v (t %d, q %d, m %d, s %d), want %v (t %d, q %d, m %d, s %d)",
				c.name, ok, gotT, q, m, s, c.ok, c.t, c.q, c.m, c.s)
		}
	}
}

// From text: the unit is runes on a Chinese call and words on any other, a
// question is the call language's, and a keypad row is no turn, so it is no
// short reply either.
func TestTheAssistantShapeIsReadFromTheCall(t *testing.T) {
	t.Parallel()
	zh := []string{
		"C: 喂，您好。",
		"B: 您好，这个月老用户可以免费升级流量套餐。",
		"C: 好的，谢谢您的介绍，请问这个套餐有没有合约期的要求？",
		"B: 没有合约期。",
		"C: [keypad] 1",
		"B: 请问您还在吗？",
		"C: 明白了，那每个月包含的通话分钟数大概是多少",
		"B: 包含100分钟通话。",
		"C: 了解了，升级以后是当月生效还是下个月才生效？",
		"B: 次月生效。",
		"C: [keypad] 2",
		"C: 好的，办理之前需要预存一部分话费吗",
		"B: 不需要。",
		"C: 好的，具体的内容我先自己了解一下，回头再联系你们。",
	}
	en := []string{
		"C: Hello, good afternoon.",
		"B: Hello, we have a free data upgrade this month.",
		"C: Thank you, could you tell me whether the upgraded plan comes with a contract?",
		"B: There is no contract.",
		"C: I see, and how many minutes of calls are included in it each month?",
		"B: 100 minutes.",
		"C: Understood, does the upgrade take effect right away or only next month?",
		"B: Next month.",
		"C: Alright, is there any prepayment required before the upgrade can be done?",
		"B: No prepayment.",
		"C: Thank you, I will look into the details myself first and decide afterwards.",
	}
	// The same shape with turns of 6 to 9 words: long in letters, short in
	// words, so not an assistant's on an English call.
	enShort := []string{
		"C: Hello, good afternoon.",
		"B: Hello, we have a free data upgrade this month.",
		"C: Thanks, is there a contract with it?",
		"B: There is no contract.",
		"C: Okay, and how many minutes are included?",
		"B: 100 minutes.",
		"C: Right, does it start right away?",
		"B: Next month.",
		"C: Alright, do I need to prepay anything?",
		"B: No prepayment.",
		"C: Thanks, I will think about it then.",
	}
	for _, c := range []struct {
		name, lang string
		call       []line
		ok         bool
		t, q, m, s int
	}{
		{"zh, keypad rows aside", "zh", say(zh...), true, 6, 4, 20, 0},
		{"en in words", "en", say(en...), true, 6, 4, 12, 0},
		{"en turns long in letters, short in words", "en", say(enShort...), false, 6, 4, 7, 0},
	} {
		ok, gotT, q, m, s := hasAssistantShape(calleeTurns(c.call, c.lang), c.lang)
		if ok != c.ok || gotT != c.t || q != c.q || m != c.m || s != c.s {
			t.Errorf("%s: shape %v (t %d, q %d, m %d, s %d), want %v (t %d, q %d, m %d, s %d)",
				c.name, ok, gotT, q, m, s, c.ok, c.t, c.q, c.m, c.s)
		}
	}
}

// The shape decides MACHINE without a request, after repetition, with a
// reason in the call's language that gives the counts, quotes nothing, and
// never says "no" short reply when there was one.
func TestTheAssistantShapeIsMachineWithoutARequest(t *testing.T) {
	t.Parallel()
	zh := []store.TranscriptLine{
		callee("喂，您好。"),
		bot("您好，这个月老用户可以免费升级流量套餐。"), callee("好的，谢谢您的介绍，请问这个套餐有没有合约期的要求？"),
		bot("没有合约期。"), callee("好的。"),
		bot("还送100分钟通话。"), callee("明白了，那每个月包含的通话分钟数大概是多少"),
		bot("100分钟。"), callee("了解了，升级以后是当月生效还是下个月才生效？"),
		bot("次月生效。"), callee("好的，办理之前需要预存一部分话费吗"),
		bot("不需要。"), callee("好的，具体的内容我先自己了解一下，回头再联系你们。"),
	}
	en := []store.TranscriptLine{
		callee("Hello, good afternoon."),
		bot("Hello, we have a free data upgrade this month."),
		callee("Thank you, could you tell me whether the upgraded plan comes with a contract?"),
		bot("There is no contract."),
		callee("I see, and how many minutes of calls are included in it each month?"),
		bot("100 minutes."),
		callee("Understood, does the upgrade take effect right away or only next month?"),
		bot("Next month."),
		callee("Alright, is there any prepayment required before the upgrade can be done?"),
		bot("No prepayment."),
		callee("Thank you, I will look into the details myself first and decide afterwards."),
	}
	for _, tc := range []struct {
		lang   string
		lines  []store.TranscriptLine
		reason string
	}{
		{"zh", zh, "由说话方式判定：被叫说了7轮，其中4轮是问句，发言普遍很长（中位长度20个字），问候之后只有1句简短的口语回答，这是扮成客户的来电助理，不是真人。"},
		{"en", en, "Decided by shape: 6 callee turns, 4 of them questions, long turns (median 12 words) and no short spoken reply after the greeting, which is a call assistant playing the customer, not a person."},
	} {
		st := newFakeStore(campaign.LeadMedium, tc.lang, 10*time.Second, tc.lines...)
		llm := &fakeLLM{replies: []func(context.Context) (string, error){says(`{"verdict":"UNDECIDED","reason":"x"}`)}}
		judgeOnce(t, newTestService(st, llm), st)
		verdict, lead, reason := st.state()
		if verdict != campaign.VerdictMachine || lead != campaign.LeadNone || reason != tc.reason {
			t.Errorf("%s: verdict %s lead %s reason %q, want MACHINE NONE %q", tc.lang, verdict, lead, reason, tc.reason)
		}
		if n := len(llm.requests()); n != 0 {
			t.Errorf("%s: %d requests, want none", tc.lang, n)
		}
	}
	for _, c := range []struct {
		lang string
		s    int
		says string
	}{
		{"en", 0, "and no short spoken reply"}, {"en", 1, "and only one short spoken reply"}, {"en", 2, "and only 2 short spoken replies"},
		{"zh", 0, "没有一句简短的口语回答"}, {"zh", 1, "只有1句简短的口语回答"},
	} {
		if r := shapeReason(c.lang, 7, 5, 20, c.s); !strings.Contains(r, c.says) {
			t.Errorf("%s with %d short replies: %q does not say %q", c.lang, c.s, r, c.says)
		}
	}
	// Repetition comes first: a call with both is decided by repetition.
	repeated := "好的，具体的内容我先自己了解一下，回头再联系你们。"
	both := append(slices.Clone(zh), bot("您还有其他问题吗？"), callee(repeated))
	st := newFakeStore(campaign.LeadMedium, "zh", 10*time.Second, both...)
	judgeOnce(t, newTestService(st, &fakeLLM{replies: []func(context.Context) (string, error){says(`{"verdict":"UNDECIDED"}`)}}), st)
	if _, _, reason := st.state(); reason != repetitionReason("zh", 2) {
		t.Errorf("a call with a repeat and the shape: reason %q, want repetition's", reason)
	}
}
