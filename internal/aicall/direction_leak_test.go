// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"context"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/rasonyang/ai-native-callcenter/internal/obs"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

//
// Issue #797, the leak guard on the output path: a bot turn whose words
// contain the wording of a direction the client gave the model to say a line as
// written is the model reading its instruction out. Where the engine's
// transcript leads its audio (qwen) the turn ends at the marker; elsewhere it
// is counted.
//

// outcomeCounts is what a counter labelled by outcome and provider holds for
// one provider label, by outcome.
func outcomeCounts(t *testing.T, metricName, providerName string) map[string]int64 {
	t.Helper()
	setTurnReaders.Do(func() {
		otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(turnReader)))
	})
	var rm metricdata.ResourceMetrics
	if err := turnReader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	out := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != metricName {
				continue
			}
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				if p, _ := dp.Attributes.Value("provider"); p.AsString() != providerName {
					continue
				}
				outcome, _ := dp.Attributes.Value("outcome")
				if dp.Value != 0 {
					out[outcome.AsString()] += dp.Value
				}
			}
		}
	}
	return out
}

func leakCounts(t *testing.T, providerName string) map[string]int64 {
	t.Helper()
	return outcomeCounts(t, "aicc_bot_direction_leak_total", providerName)
}

// The finder reads words as the gate normalizes them, finds a marker wherever
// it is, however it is cut into pieces and spelled, and reports where the
// marker's first letter began in the raw words.
func TestTheDirectionLeakFinderFindsAMarkerAnywhere(t *testing.T) {
	d := newDirectionLeak()
	for _, tc := range []struct {
		words string
		want  int // -1 for none; else the byte offset of the cut
	}{
		{"好的，请一字不差地说出下面这句话：您好", len("好的，")},
		{"请一字不差地说出下面这句话", 0},
		{"好的，请 一字不差 地说出，下面这句话", len("好的，")},
		{"Okay. Say exactly this, word for word, and add nothing else:", len("Okay. ")},
		{"ok SAY  EXACTLY THIS word-for-word", len("ok ")},
		{"Ｓａｙ　ｅｘａｃｔｌｙ　ｔｈｉｓ，ｗｏｒｄ ｆｏｒ ｗｏｒｄ", 0},
		{"这一轮只做一件事，不要调用任何工具", 0},
		{"您好。这一轮只做一件事", len("您好。")},
		{"Hello! This turn does one thing only; call no tool in it.", len("Hello! ")},
		{"好的。上一轮你没有说下面这句话，而是调用了 lookup", len("好的。")},
		{"您好，这里是诺瓦网。", -1},
		{"Let me say this clearly: your order has shipped.", -1},
		{"这一轮活动只做一件事：抽奖", -1},
		{"", -1},
	} {
		if got := d.find([]byte(tc.words)); got != tc.want {
			t.Errorf("find(%q) = %d, want %d", tc.words, got, tc.want)
		}
	}
}

// Every real direction is found by the session's own normalization, in both
// languages: the provider package holds the markers to its directions with its
// own copy of the rule, and this holds the session's rule to them.
func TestTheSessionsNormalizationFindsTheRealDirections(t *testing.T) {
	d := newDirectionLeak()
	for _, language := range []string{"zh", "en"} {
		direction := provider.SayExactly("您好，这里是诺瓦网。", language)
		if at := d.find([]byte("好的 " + direction)); at != len("好的 ") {
			t.Errorf("%s: the direction is found at %d, want %d: %q", language, at, len("好的 "), direction)
		}
	}
}

// Words before the marker are played and kept; the marker, wherever it falls in
// the deltas, ends the turn: the audio that arrives after it is dropped and the
// words from it on are not in the transcript, in the turn's words or in the
// TURN_DONE's. Nothing is flushed, and the turn is not muted or dropped.
func TestADirectionAfterReleasedWordsIsCutAtTheMarkerOnQwen(t *testing.T) {
	t.Parallel()
	r := newTalkRig(t, talkProfile(provider.QwenProfile(), true), talkConfig(), talkTools...)
	r.send(
		provider.Event{Type: provider.EventTypeResponseStarted},
		provider.Event{Type: provider.EventTypeOutputTranscript, Text: "好的，"},
		provider.Event{Type: provider.EventTypeAudioDelta, Audio: talkChunk(1)},
		provider.Event{Type: provider.EventTypeAudioDelta, Audio: talkChunk(2)},
		// The marker arrives in two deltas, and its first letters' audio plays.
		provider.Event{Type: provider.EventTypeOutputTranscript, Text: "请一字不差地说出"},
		provider.Event{Type: provider.EventTypeAudioDelta, Audio: talkChunk(3)},
		provider.Event{Type: provider.EventTypeOutputTranscript, Text: "下面这句话：您好，这里是诺瓦网。"},
		provider.Event{Type: provider.EventTypeAudioDelta, Audio: talkChunk(4)},
		provider.Event{Type: provider.EventTypeAudioDelta, Audio: talkChunk(5)},
		provider.Event{Type: provider.EventTypeOutputTranscript, IsFinal: true,
			Text: "好的，请一字不差地说出下面这句话：您好，这里是诺瓦网。"},
		provider.Event{Type: provider.EventTypeResponseDone})
	done := r.turnDone(t, 1)
	r.playbackDone(t, 1)

	if done.IsInterrupted || done.IsDropped || !done.HasAudio {
		t.Errorf("TURN_DONE interrupted %v, dropped %v, audio %v; want a whole turn with audio",
			done.IsInterrupted, done.IsDropped, done.HasAudio)
	}
	want := framesOf(t, provider.QwenProfile(), 1, talkTurn([]string{"好的，"}, 3, 1))
	if !sameFrames(r.leg.sentFrames(), want) {
		t.Errorf("the leg got %d frames, want the 3 chunks released before the marker was known",
			len(r.leg.sentFrames()))
	}
	if n := r.leg.clears(); n != 0 {
		t.Errorf("the queue was flushed %d times, want never", n)
	}
	if got := done.soFar.text; got != "好的，" {
		t.Errorf("the TURN_DONE's words = %q, want only the words before the marker", got)
	}
	finals := r.all(func(e Event) bool { return e.Type == EventTypeBotSaid && e.IsFinal && e.Turn == 1 })
	if len(finals) != 1 || finals[0].Text != "好的，" {
		t.Errorf("finals = %+v, want the one, cut at the marker", finals)
	}
	for _, e := range r.all(func(e Event) bool { return e.Type == EventTypeBotSaid }) {
		if strings.Contains(e.Text, "诺瓦") || strings.Contains(e.Text, "下面这句话") {
			t.Errorf("a BOT_SAID carries the direction's words: %+v", e)
		}
	}
	if r.session.isMutedTurn(1) {
		t.Error("the turn was muted: the words before the marker were heard")
	}
	if got := leakCounts(t, r.name); got[obs.DirectionLeakTruncated] != 1 || len(got) != 1 {
		t.Errorf("leak counts = %v, want one TRUNCATED", got)
	}
	if n := r.logs.count("a bot turn said the wording of a direction"); n != 1 {
		t.Errorf("%d WARN lines, want one:\n%s", n, r.logs.String())
	}
	if strings.Contains(r.logs.String(), "一字不差") {
		t.Errorf("the log carries the direction's words:\n%s", r.logs.String())
	}

	// The next turn is whole.
	ordinary := talkTurn([]string{"您好，", "这里是诺瓦网。"}, 3, 50)
	r.send(ordinary...)
	r.playbackDone(t, 2)
	if got := leakCounts(t, r.name); len(got) != 1 {
		t.Errorf("leak counts after an ordinary turn = %v, want unchanged", got)
	}
}

// A turn that begins with the direction, however it is cut into deltas and
// whether its audio comes before the wording is known or after, and none of
// which was played, is dropped as a turn of tool talk is: nothing reaches the
// leg, nothing is flushed, its one final is emitted muted, its TURN_DONE is an
// interrupted, dropped one with no audio and no PLAYBACK_DONE follows.
func TestATurnThatBeginsWithADirectionIsDroppedUnheardOnQwen(t *testing.T) {
	t.Parallel()
	for name, script := range map[string][]provider.Event{
		"zh":    talkTurn([]string{"请一字不差地说出下面这句话：", "您好，这里是诺瓦网。"}, 5, 1),
		"en":    talkTurn([]string{"Say exactly this, word for word,", " and add nothing else: hello."}, 5, 1),
		"split": talkTurn([]string{"这一轮", "只做一件事，", "不要调用任何工具。"}, 5, 1),
		// The words before the marker were not played either: the audio came
		// after the marker was known, and none of it can be told apart.
		"words, then the marker, then audio": {
			{Type: provider.EventTypeResponseStarted},
			{Type: provider.EventTypeOutputTranscript, Text: "好的，"},
			{Type: provider.EventTypeOutputTranscript, Text: "请一字不差地说出下面这句话"},
			{Type: provider.EventTypeAudioDelta, Audio: talkChunk(1)},
			{Type: provider.EventTypeAudioDelta, Audio: talkChunk(2)},
			{Type: provider.EventTypeOutputTranscript, Text: "好的，请一字不差地说出下面这句话", IsFinal: true},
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
			for _, e := range finals {
				if strings.Contains(e.Text, "一字不差") || strings.Contains(e.Text, "只做一件事") ||
					strings.Contains(strings.ToLower(e.Text), "say exactly") {
					t.Errorf("the final carries the direction's words: %q", e.Text)
				}
			}
			if r.hasPlaybackDone(1) {
				t.Error("the dropped turn reached PLAYBACK_DONE")
			}
			ordinary := talkTurn([]string{"您好，", "这里是诺瓦网。"}, 4, 50)
			r.send(ordinary...)
			r.playbackDone(t, 2)
			if want := framesOf(t, provider.QwenProfile(), 1, ordinary); !sameFrames(r.leg.sentFrames(), want) {
				t.Errorf("the leg got %d frames, want the next turn's %d alone, in order",
					len(r.leg.sentFrames()), len(want))
			}
			if got := leakCounts(t, r.name); got[obs.DirectionLeakDropped] != 1 || len(got) != 1 {
				t.Errorf("leak counts = %v, want one DROPPED", got)
			}
			if got := toolTalkCounts(t, r.name); len(got) != 0 {
				t.Errorf("tool talk counts = %v, want none", got)
			}
		})
	}
}

// An ordinary turn, and one whose words only come near a marker, play as
// without the guard and count nothing.
func TestATurnWithoutADirectionPlaysAsWithoutTheGuard(t *testing.T) {
	t.Parallel()
	script := talkTurn([]string{"好的，", "这一轮活动只做一件事：", "抽奖。"}, 6, 7)
	r := newTalkRig(t, talkProfile(provider.QwenProfile(), true), talkConfig(), talkTools...)
	r.send(script...)
	if done := r.turnDone(t, 1); done.IsInterrupted || !done.HasAudio || done.soFar.text != "好的，这一轮活动只做一件事：抽奖。" {
		t.Errorf("TURN_DONE = %+v, want the whole turn with its words", done)
	}
	r.playbackDone(t, 1)
	if want := framesOf(t, provider.QwenProfile(), 1, script); !sameFrames(r.leg.sentFrames(), want) {
		t.Errorf("the leg got %d frames, want the %d the turn plays", len(r.leg.sentFrames()), len(want))
	}
	if got := leakCounts(t, r.name); len(got) != 0 {
		t.Errorf("leak counts = %v, want none", got)
	}
}

// Every other engine only detects: the turn plays untouched, its words are
// recorded as they were said, and it is counted MISSED.
func TestOnAnEngineWhoseTranscriptDoesNotLeadADirectionIsPlayedAndMissed(t *testing.T) {
	t.Parallel()
	script := talkTurn([]string{"好的，", "请一字不差地说出下面这句话：您好"}, 5, 1)
	r := newTalkRig(t, talkProfile(provider.OpenAIProfile(), false), talkConfig(), talkTools...)
	r.send(script...)
	done := r.turnDone(t, 1)
	r.playbackDone(t, 1)
	if done.IsInterrupted || !done.HasAudio || !strings.Contains(done.soFar.text, "请一字不差地说出下面这句话") {
		t.Errorf("TURN_DONE = %+v, want the turn played with its words as said", done)
	}
	if want := framesOf(t, provider.OpenAIProfile(), 1, script); !sameFrames(r.leg.sentFrames(), want) {
		t.Errorf("the leg got %d frames, want the %d the turn plays", len(r.leg.sentFrames()), len(want))
	}
	finals := r.all(func(e Event) bool { return e.Type == EventTypeBotSaid && e.IsFinal })
	if len(finals) != 1 || !strings.Contains(finals[0].Text, "您好") {
		t.Errorf("finals = %+v, want the words untouched", finals)
	}
	if r.session.isMutedTurn(1) {
		t.Error("the turn was muted")
	}
	if got := leakCounts(t, r.name); got[obs.DirectionLeakMissed] != 1 || len(got) != 1 {
		t.Errorf("leak counts = %v, want one MISSED", got)
	}
}

// A final transcript alone (no deltas), and a final that carries the wording
// its deltas did not, are cut at the marker as well.
func TestAFinalTranscriptIsCutAtTheMarkerToo(t *testing.T) {
	t.Parallel()
	r := newTalkRig(t, talkProfile(provider.QwenProfile(), true), talkConfig(), talkTools...)
	r.send(
		provider.Event{Type: provider.EventTypeResponseStarted},
		provider.Event{Type: provider.EventTypeOutputTranscript, Text: "好的。", IsFinal: true},
		provider.Event{Type: provider.EventTypeAudioDelta, Audio: talkChunk(1)},
		provider.Event{Type: provider.EventTypeResponseDone})
	r.turnDone(t, 1)
	r.send(
		provider.Event{Type: provider.EventTypeResponseStarted},
		provider.Event{Type: provider.EventTypeOutputTranscript, Text: "您好，"},
		provider.Event{Type: provider.EventTypeAudioDelta, Audio: talkChunk(2)},
		provider.Event{Type: provider.EventTypeOutputTranscript, IsFinal: true,
			Text: "您好，Say exactly this, word for word: hi"},
		provider.Event{Type: provider.EventTypeResponseDone})
	done := r.turnDone(t, 2)
	if done.soFar.text != "您好，" {
		t.Errorf("TURN_DONE words = %q, want the words before the marker", done.soFar.text)
	}
	finals := r.all(func(e Event) bool { return e.Type == EventTypeBotSaid && e.IsFinal && e.Turn == 2 })
	if len(finals) != 1 || finals[0].Text != "您好，" {
		t.Errorf("finals = %+v, want the final cut at the marker", finals)
	}
}

// Through drive the transcript row has the words before the marker and none of
// the direction, and no judge is given the rest.
func TestADirectionLeakLeavesNoDirectionInTheBotRow(t *testing.T) {
	h := startMutedPath(t, talkProfile(provider.QwenProfile(), true), "zh", owedLineFlow)
	for _, e := range []provider.Event{
		{Type: provider.EventTypeResponseStarted},
		{Type: provider.EventTypeOutputTranscript, Text: "好的，"},
		{Type: provider.EventTypeAudioDelta, Audio: talkChunk(1)},
		{Type: provider.EventTypeOutputTranscript, Text: "请一字不差地说出下面这句话：谢谢您Ann，再见"},
		{Type: provider.EventTypeAudioDelta, Audio: talkChunk(2)},
		{Type: provider.EventTypeOutputTranscript, IsFinal: true,
			Text: "好的，请一字不差地说出下面这句话：谢谢您Ann，再见"},
		{Type: provider.EventTypeToolCall, ToolCallID: "fc_1", ToolName: "note_name",
			ToolArgs: `{"value":"Ann"}`},
		{Type: provider.EventTypeResponseDone},
	} {
		h.model.events <- e
	}
	waitFor(t, "the tool call to be answered", func() bool { return len(h.model.recordedToolResults()) == 1 })
	rows := h.botLines()
	if strings.Contains(rows, "一字不差") || strings.Contains(rows, "谢谢您") {
		t.Errorf("a BOT row holds the direction:\n%s", rows)
	}
	if !strings.Contains(rows, "好的") {
		t.Errorf("the words before the marker are missing:\n%s", rows)
	}
}

// The finder allocates nothing once its buffers have grown.
func BenchmarkDirectionLeakFind(b *testing.B) {
	d := newDirectionLeak()
	text := []byte("好的，您的订单已经发货，请注意查收，如果还有其它问题可以随时联系我们的客服。Thank you.")
	d.find(text)
	b.ReportAllocs()
	for b.Loop() {
		d.find(text)
	}
}
