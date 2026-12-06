// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"strings"
	"testing"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/obs"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

//
// Issue #739, the backstop on the output path: a bot turn whose words begin
// with the phase preamble, the label the runtime puts ahead of a phase's
// instruction, is the model reading its instructions out. Where the engine's
// transcript leads its audio (qwen) it is held and dropped unheard, as a turn
// of tool talk is; elsewhere it is counted.
//

// preambleCounts is what aicc_bot_phase_preamble_total holds for one provider
// label, by verdict.
func preambleCounts(t *testing.T, providerName string) map[string]int64 {
	t.Helper()
	return verdictCounts(t, "aicc_bot_phase_preamble_total", providerName)
}

// The judge reads a turn's words by their start, as they come: a preamble whole
// at the start, its colon included, matches whatever follows; words that are
// still its start are open; anything else has diverged for good, the label
// without its colon and the preamble later in the words included. The colon
// may be full- or half-width, and white space and other punctuation do not
// count.
func TestThePreambleJudgeReadsTheStartOfATurnsWords(t *testing.T) {
	for _, tc := range []struct {
		deltas            []string
		isMatched, isOpen bool
	}{
		{[]string{"当前环节：\n请不要说话，也不要调用工具。"}, true, false},
		{[]string{"当前", "环节", "：请稍候"}, true, false},
		{[]string{"当", "前环节", ":"}, true, false},
		{[]string{"当前环节 ：", "请稍候"}, true, false},
		{[]string{"Current phase:\nSay nothing."}, true, false},
		{[]string{"current ", "PHASE: say nothing"}, true, false},
		{[]string{"Current phase :"}, true, false},
		{[]string{"Ｃｕｒｒｅｎｔ　ｐｈａｓｅ："}, true, false},
		{[]string{"当前"}, false, true},
		{[]string{"当", "前环节"}, false, true},
		{[]string{"Current phase"}, false, true},
		{[]string{"", " ", "\n"}, false, true},
		{[]string{"当前环节需要先核实您的身份。"}, false, false},
		{[]string{"当前环节", "需要先核实您的身份。"}, false, false},
		{[]string{"当前环节，请稍候。"}, false, false},
		{[]string{"Current phase of your order: shipped."}, false, false},
		{[]string{"current phase", " is complete"}, false, false},
		{[]string{"：当前环节："}, false, false},
		{[]string{"当然可以。"}, false, false},
		{[]string{"当", "然可以。"}, false, false},
		{[]string{"好的。当前环节：请稍候。"}, false, false},
		{[]string{"Currently, we offer two plans."}, false, false},
		{[]string{"您好"}, false, false},
	} {
		p := newPreambleWords()
		for _, d := range tc.deltas {
			p.add(d)
		}
		isOpen := !p.isMatched && !p.isDiverged
		if p.isMatched != tc.isMatched || isOpen != tc.isOpen {
			t.Errorf("%q: matched %v, open %v; want %v, %v", tc.deltas, p.isMatched, isOpen,
				tc.isMatched, tc.isOpen)
		}
	}
	// Every preamble the runtime writes is one the judge knows.
	for _, preamble := range flow.PhasePreambles() {
		p := newPreambleWords()
		p.add(preamble + "x")
		if !p.isMatched {
			t.Errorf("the runtime's preamble %q is not matched", preamble)
		}
	}
}

// On qwen a turn that begins with the preamble, in either language and however
// its words are cut into deltas, and whether its audio comes before the words
// match or after, is dropped as a turn of tool talk is: nothing reaches the
// leg, nothing is flushed, its one final is emitted muted, its TURN_DONE is an
// interrupted, dropped one with no audio, no PLAYBACK_DONE follows, and it is
// counted DROPPED once, with one WARN line.
func TestATurnThatBeginsWithThePreambleIsDroppedUnheardOnQwen(t *testing.T) {
	t.Parallel()
	for name, script := range map[string][]provider.Event{
		"zh":             talkTurn([]string{"当前环节：\n", "请不要说话，也不要调用工具。"}, 5, 1),
		"zh, split":      talkTurn([]string{"当前", "环节：请稍候"}, 5, 1),
		"en":             talkTurn([]string{"Current phase:\n", "Say nothing and call no tool."}, 5, 1),
		"en, lower case": talkTurn([]string{"current ", "phase: say nothing"}, 5, 1),
		"audio first": {
			{Type: provider.EventTypeResponseStarted},
			{Type: provider.EventTypeOutputTranscript, Text: "当前"},
			{Type: provider.EventTypeAudioDelta, Audio: talkChunk(1)},
			{Type: provider.EventTypeAudioDelta, Audio: talkChunk(2)},
			{Type: provider.EventTypeOutputTranscript, Text: "环节：请不要说话。"},
			{Type: provider.EventTypeAudioDelta, Audio: talkChunk(3)},
			{Type: provider.EventTypeOutputTranscript, Text: "当前环节：请不要说话。", IsFinal: true},
			{Type: provider.EventTypeResponseDone},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTalkRig(t, talkProfile(provider.QwenProfile(), true), talkConfig(), talkTools...)
			r.send(script...)
			done := r.turnDone(t, 1)

			if !done.IsInterrupted || !done.IsDropped || done.HasAudio {
				t.Errorf("TURN_DONE interrupted %v, dropped %v, audio %v; want a dropped turn with no audio",
					done.IsInterrupted, done.IsDropped, done.HasAudio)
			}
			if n := len(r.leg.sentFrames()); n != 0 {
				t.Errorf("%d frames reached the leg, want none", n)
			}
			if n := r.leg.clears(); n != 0 {
				t.Errorf("the queue was flushed %d times, want never", n)
			}
			finals := r.all(func(e Event) bool { return e.Type == EventTypeBotSaid && e.IsFinal && e.Turn == 1 })
			if len(finals) != 1 || !r.session.isMutedTurn(1) {
				t.Errorf("finals %v, muted %v; want the one final, of a muted turn", finals, r.session.isMutedTurn(1))
			}

			ordinary := talkTurn([]string{"您好，", "这里是诺瓦网。"}, 4, 50)
			r.send(ordinary...)
			r.playbackDone(t, 2)
			if r.hasPlaybackDone(1) {
				t.Error("the dropped turn reached PLAYBACK_DONE")
			}
			if want := framesOf(t, provider.QwenProfile(), 1, ordinary); !sameFrames(r.leg.sentFrames(), want) {
				t.Errorf("the leg got %d frames, want the next turn's %d alone, in order",
					len(r.leg.sentFrames()), len(want))
			}
			if got := preambleCounts(t, r.name); got[obs.PhasePreambleDropped] != 1 || len(got) != 1 {
				t.Errorf("preamble counts = %v, want one DROPPED", got)
			}
			if got := toolTalkCounts(t, r.name); len(got) != 0 {
				t.Errorf("tool talk counts = %v, want none", got)
			}
			if n := r.logs.count("dropped a bot turn that began with the phase preamble"); n != 1 {
				t.Errorf("%d WARN lines for the drop, want one:\n%s", n, r.logs.String())
			}
		})
	}
}

// Words that leave the preamble, the label without its colon, and words that
// only contain the preamble later on, are an ordinary turn: every frame plays
// in order, as without the gate, and nothing is counted.
func TestATurnThatDoesNotBeginWithThePreamblePlaysAsWithoutTheGate(t *testing.T) {
	t.Parallel()
	scripts := map[string][]provider.Event{
		"diverges at its second character": talkTurn([]string{"当", "然可以，", "请稍等。"}, 6, 7),
		"diverges in English":              talkTurn([]string{"Current", "ly, we offer two plans."}, 6, 7),
		"the preamble later on":            talkTurn([]string{"好的。", "当前环节：请稍候。"}, 6, 7),
		"the label with no colon":          talkTurn([]string{"当前环节需要先核实", "您的身份。"}, 6, 7),
		"the English label with no colon":  talkTurn([]string{"Current phase of your order", " is shipping."}, 6, 7),
		// Held while the words are still the label, released in order when
		// they go on without its colon.
		"held on the label, then released": {
			{Type: provider.EventTypeResponseStarted},
			{Type: provider.EventTypeOutputTranscript, Text: "当前环节"},
			{Type: provider.EventTypeAudioDelta, Audio: talkChunk(7)},
			{Type: provider.EventTypeAudioDelta, Audio: talkChunk(8)},
			{Type: provider.EventTypeOutputTranscript, Text: "需要先核实您的身份。"},
			{Type: provider.EventTypeAudioDelta, Audio: talkChunk(9)},
			{Type: provider.EventTypeOutputTranscript, Text: "当前环节需要先核实您的身份。", IsFinal: true},
			{Type: provider.EventTypeResponseDone},
		},
	}
	for name, script := range scripts {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTalkRig(t, talkProfile(provider.QwenProfile(), true), talkConfig(), talkTools...)
			r.send(script...)
			if done := r.turnDone(t, 1); done.IsInterrupted || !done.HasAudio {
				t.Errorf("TURN_DONE interrupted %v, audio %v; want a whole turn with audio",
					done.IsInterrupted, done.HasAudio)
			}
			r.playbackDone(t, 1)
			if want := framesOf(t, provider.QwenProfile(), 1, script); !sameFrames(r.leg.sentFrames(), want) {
				t.Errorf("the leg got %d frames, want the %d the turn plays without the gate",
					len(r.leg.sentFrames()), len(want))
			}
			if r.session.isMutedTurn(1) {
				t.Error("the turn was muted")
			}
			if got := preambleCounts(t, r.name); len(got) != 0 {
				t.Errorf("preamble counts = %v, want none", got)
			}
		})
	}
}

// Every other engine only detects: the turn plays untouched, as a whole turn
// with its PLAYBACK_DONE, and is counted MISSED.
func TestOnAnEngineWhoseTranscriptDoesNotLeadThePreambleIsPlayedAndMissed(t *testing.T) {
	t.Parallel()
	script := talkTurn([]string{"Current phase:\n", "Say nothing."}, 5, 1)
	r := newTalkRig(t, talkProfile(provider.OpenAIProfile(), false), talkConfig(), talkTools...)
	r.send(script...)
	if done := r.turnDone(t, 1); done.IsInterrupted || !done.HasAudio {
		t.Errorf("TURN_DONE interrupted %v, audio %v; want the turn played", done.IsInterrupted, done.HasAudio)
	}
	r.playbackDone(t, 1)
	if want := framesOf(t, provider.OpenAIProfile(), 1, script); !sameFrames(r.leg.sentFrames(), want) {
		t.Errorf("the leg got %d frames, want the %d the turn plays", len(r.leg.sentFrames()), len(want))
	}
	if r.session.isMutedTurn(1) {
		t.Error("the turn was muted")
	}
	if got := preambleCounts(t, r.name); got[obs.PhasePreambleMissed] != 1 || len(got) != 1 {
		t.Errorf("preamble counts = %v, want one MISSED", got)
	}
	if !strings.Contains(r.logs.String(), "began with the phase preamble was played") {
		t.Errorf("no WARN for the played preamble:\n%s", r.logs.String())
	}
}

// A turn that may hold another turn's late words is not judged for the
// preamble either: its audio plays at once, and nothing is counted.
func TestATurnThatMayHoldAnotherTurnsLateWordsIsNotJudgedForThePreamble(t *testing.T) {
	t.Parallel()
	r := newTalkRig(t, talkProfile(provider.QwenProfile(), true), talkConfig(), talkTools...)
	r.send(provider.Event{Type: provider.EventTypeResponseStarted},
		provider.Event{Type: provider.EventTypeResponseDone, IsAbandoned: true},
		provider.Event{Type: provider.EventTypeResponseStarted},
		provider.Event{Type: provider.EventTypeOutputTranscript, Text: "当前环节："},
		provider.Event{Type: provider.EventTypeAudioDelta, Audio: talkChunk(1)})
	awaitTalk(t, "the turn's audio to play at once", func() bool { return len(r.leg.sentFrames()) > 0 })
	r.send(provider.Event{Type: provider.EventTypeResponseDone})
	r.await(t, "the turn's TURN_DONE", func(e Event) bool {
		return e.Type == EventTypeTurnDone && e.Turn == 2 && e.HasAudio
	})
	if got := preambleCounts(t, r.name); len(got) != 0 {
		t.Errorf("preamble counts = %v, want the turn not judged", got)
	}
}

// Through drive, the dropped turn leaves no BOT row, as a dropped turn of tool
// talk leaves none: its words are a muted turn's. The ordinary turn after it
// ends in a tool call, which drive answers only once it has handled that turn's
// final (the model's events reach it in order), so the answer is the moment
// both turns' words have been judged.
func TestADroppedPreambleTurnLeavesNoBotRow(t *testing.T) {
	h := startMutedPath(t, talkProfile(provider.QwenProfile(), true), "zh", owedLineFlow)
	for _, e := range talkTurn([]string{"当前环节：\n", "请向来电者道别。"}, 3, 1) {
		h.model.events <- e
	}
	ordinary := talkTurn([]string{"您好，", "请问有什么可以帮您？"}, 3, 9)
	ordinary = append(ordinary[:len(ordinary)-1],
		provider.Event{Type: provider.EventTypeToolCall, ToolCallID: "fc_1", ToolName: "note_name",
			ToolArgs: `{"value":"Ann"}`},
		ordinary[len(ordinary)-1])
	for _, e := range ordinary {
		h.model.events <- e
	}
	waitFor(t, "the ordinary turn's tool call to be answered", func() bool {
		return len(h.model.recordedToolResults()) == 1
	})
	if !strings.Contains(h.logs.String(), "left a muted turn's words out of the transcript") {
		t.Errorf("the dropped turn's words were not left out:\n%s", h.logs.String())
	}
	rows := h.botLines()
	if strings.Contains(rows, "当前环节") {
		t.Errorf("a BOT row holds the preamble:\n%s", rows)
	}
	if !strings.Contains(rows, "请问有什么可以帮您") {
		t.Errorf("the ordinary turn's row is missing:\n%s", rows)
	}
}

// The judge allocates nothing per delta once its buffer has grown.
func BenchmarkPhasePreambleWords(b *testing.B) {
	p := newPreambleWords()
	b.ReportAllocs()
	for b.Loop() {
		p.reset()
		p.add("您好，")
		p.add("这里是诺瓦网。")
		p.reset()
		p.add("当前")
		p.add("环节：")
		p.add("请不要说话。")
	}
}
