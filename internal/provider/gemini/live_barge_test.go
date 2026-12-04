// SPDX-License-Identifier: Apache-2.0

package gemini

import (
	"fmt"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

// The provider-level barge-in gate and the latency round, against the real
// service (see live_test.go for the switches and knobs). Every utterance is
// invented text, spoken by a macOS voice and fed at real-time pace: one 20 ms
// frame per 20 ms, digital silence before and after.
//
// This file sorts before live_test.go on purpose: TestLiveZSummary there stays
// the last live test to run.

const (
	zhLongAsk = "请详细说明，至少十句话，如何用白醋给水壶除水垢，一步一步地讲。"
	// How long after speech ends the service may take to cut the turn before the
	// run counts as a miss: the bot kept talking over the caller.
	bargeMissWindow = 5 * time.Second
)

type liveUtterance struct {
	language, voice, text string
	want                  []string
}

// liveBargeUtterances are what the caller says over the reply: short and longer,
// in both languages.
func liveBargeUtterances() []liveUtterance {
	return []liveUtterance{
		{"en", "Samantha", "Wait.", nil},
		{"en", "Samantha", "Stop, please.", nil},
		{"en", "Samantha", "Wait, stop. Tell me your opening hours instead.", []string{"opening", "hours"}},
		{"en", "Samantha", "Excuse me, before you continue, could you tell me whether you deliver to apartments on weekends?", []string{"deliver", "weekend"}},
		{"zh", "Tingting", "等一下。", nil},
		{"zh", "Tingting", "请停一下。", nil},
		{"zh", "Tingting", "请告诉我你们的营业时间。", []string{"营业", "时间"}},
		{"zh", "Tingting", "不好意思打断一下，我想先问问你们周末是否送货上门？", []string{"周末", "送货"}},
	}
}

// liveUtterances is every utterance the live tests speak, for TestLiveSpeechPrepare.
func liveUtterances() []liveUtterance {
	out := liveBargeUtterances()
	out = append(out,
		liveUtterance{"en", "Samantha", "Hello, are you still there?", nil},
		liveUtterance{"en", "Samantha", "Uh-huh.", nil},
		liveUtterance{"zh", "Tingting", "嗯。", nil},
		liveUtterance{"en", "Samantha", "Hello, I would like to check my appointment, please.", nil},
		liveUtterance{"zh", "Tingting", "你好，我想查一下我的预约。", nil},
		liveUtterance{"en", "Samantha", "Wait. My repair order is R M A 1 2 3 4 5, please check its status.", nil},
		liveUtterance{"zh", "Tingting", "等一下，我的维修单号是 R M A 1 2 3 4 5，请帮我查一下进度。", nil},
	)
	return out
}

func bargeAsk(language string) string {
	if language == "zh" {
		return zhLongAsk
	}
	return longAsk
}

type bargeResult struct {
	speechMs, delayMs                      int64
	toSpeechStarted, toInterrupted, toLast int64
	by                                     provider.InterruptReason
	miss, cut                              bool
	talkedAfterSpeechMs                    int64
	heard                                  string
	sim                                    float64
	answered                               bool
	earlySpeechStarted                     int
}

// bargeOnce runs one session: a long reply, the caller's speech started delay
// after the reply's first audio, and what the service did about it.
func bargeOnce(t *testing.T, tag string, u liveUtterance, delay time.Duration) bargeResult {
	t.Helper()
	pcm := liveSpeech(t, u.voice, u.text)
	lc, _ := openAndGreet(t, tag, liveConfig(u.language, livePersona(u.language), "", nil))
	from := lc.mark("userText#" + tag)
	if err := lc.s.SendUserText(bargeAsk(u.language)); err != nil {
		t.Fatalf("%s: user text: %v", tag, err)
	}
	audioIdx, ok := lc.wait(from, liveTurnBudget, isType(provider.EventTypeAudioDelta))
	if !ok {
		t.Fatalf("%s: no audio for the long reply (%s)", tag, lc.seq(from, -1))
	}
	firstAudio := lc.eventsFrom(0)[audioIdx].at
	time.Sleep(time.Until(firstAudio.Add(delay)))
	lc.say(pcm)
	var speechAt time.Time
	for range 100 {
		if at, ok := lc.markTime("speech-start"); ok {
			speechAt = at
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if speechAt.IsZero() {
		t.Fatalf("%s: the speech was never sent", tag)
	}
	res := bargeResult{speechMs: int64(len(pcm) / 16), delayMs: speechAt.Sub(firstAudio).Milliseconds()}
	speechEnd := speechAt.Add(time.Duration(res.speechMs) * time.Millisecond)

	// Wait for the cut, until the miss window after the speech has passed.
	waitFor := time.Until(speechEnd.Add(bargeMissWindow))
	cutIdx, cut := lc.wait(audioIdx, waitFor, isType(provider.EventTypeInterrupted))
	events := lc.eventsFrom(0)
	startedIdx, started := 0, false
	for i := audioIdx; i < len(events); i++ {
		if events[i].ev.Type == provider.EventTypeSpeechStarted {
			if events[i].at.Before(speechAt) {
				res.earlySpeechStarted++
				continue
			}
			startedIdx, started = i, true
			break
		}
	}
	if started {
		res.toSpeechStarted = events[startedIdx].at.Sub(speechAt).Milliseconds()
	} else {
		res.toSpeechStarted = -1
	}
	res.cut = cut
	if cut {
		res.toInterrupted = events[cutIdx].at.Sub(speechAt).Milliseconds()
		res.by = events[cutIdx].ev.InterruptedBy
		reply := lc.turn(cutIdx+1, "")
		res.answered = reply.end == "DONE" && reply.audioFrames > 0
		events = lc.eventsFrom(0)
		// The cut turn's last audio is the last one before the reply began.
		stop := len(events)
		if reply.started {
			stop = reply.startIdx
		}
		var last time.Time
		for i := audioIdx; i < stop; i++ {
			if events[i].ev.Type == provider.EventTypeAudioDelta {
				last = events[i].at
			}
		}
		res.toLast = -1
		if !last.IsZero() {
			res.toLast = last.Sub(speechAt).Milliseconds()
		}
		liveAll.add("barge: first speech frame -> INTERRUPTED", float64(res.toInterrupted))
		if started {
			liveAll.add("barge: first speech frame -> SPEECH_STARTED", float64(res.toSpeechStarted))
		}
		if res.toLast >= 0 {
			liveAll.add("barge: first speech frame -> last bot audio", float64(res.toLast))
		}
	} else {
		res.miss = true
		res.toInterrupted, res.toLast = -1, -1
		// How long the bot went on talking past the end of the caller's speech.
		for _, e := range events[audioIdx:] {
			if e.ev.Type == provider.EventTypeAudioDelta && e.at.After(speechEnd) {
				res.talkedAfterSpeechMs = e.at.Sub(speechEnd).Milliseconds()
			}
		}
	}
	for _, e := range events[audioIdx:] {
		if e.ev.Type == provider.EventTypeInputTranscript {
			res.heard += e.ev.Text
		}
	}
	res.sim = liveSimilarity(u.text, res.heard)
	t.Logf("%s: events: %s", tag, lc.seq(from, -1))
	requireClean(t, lc)
	lc.finish()
	return res
}

func (r bargeResult) line(tag string, u liveUtterance) string {
	return fmt.Sprintf("BARGE %s lang=%s speech=%dms delayIntoReply=%dms toSpeechStarted=%dms toInterrupted=%dms toLastBotAudio=%dms by=%s miss=%v talkedAfterSpeechEnd=%dms earlySpeechStarted=%d answered=%v similarity=%.2f heard=%q said=%q",
		tag, u.language, r.speechMs, r.delayMs, r.toSpeechStarted, r.toInterrupted, r.toLast, r.by, r.miss, r.talkedAfterSpeechMs,
		r.earlySpeechStarted, r.answered, r.sim, r.heard, u.text)
}

// TestLiveBargeInSpeech is the acceptance gate: caller speech over a long reply
// must cut it, without a miss. Twenty interruptions in the full run, split over
// both languages, short and longer utterances, started 1 to 6 s into the reply.
func TestLiveBargeInSpeech(t *testing.T) {
	requireLive(t)
	runs := liveN(2, 20)
	delays := []time.Duration{1000, 1500, 2000, 2500, 3000, 3500, 4000, 4500, 5000, 6000}
	var misses, cuts, answered, transcribed, early int
	for i := range runs {
		// Alternate languages; walk the utterances and the delays out of step so
		// every utterance meets several points in the reply.
		language := []string{"en", "zh"}[i%2]
		var pool []liveUtterance
		for _, u := range liveBargeUtterances() {
			if u.language == language {
				pool = append(pool, u)
			}
		}
		u := pool[(i/2)%len(pool)]
		delay := delays[(i*3+i/10)%len(delays)] * time.Millisecond
		tag := fmt.Sprintf("barge-%s-%02d", language, i)
		res := bargeOnce(t, tag, u, delay)
		t.Log(res.line(tag, u))
		if res.miss {
			misses++
		} else {
			cuts++
		}
		if res.answered {
			answered++
		}
		if len(u.want) == 0 || func() bool {
			for _, w := range u.want {
				if !containsFold(res.heard, w) {
					return false
				}
			}
			return true
		}() {
			transcribed++
		}
		early += res.earlySpeechStarted
	}
	t.Logf("barge-in: %d runs, cut %d, MISSES %d, new reply after the cut %d, words recognised (utterances with checkable words) %d/%d, speech-started before the caller spoke %d",
		runs, cuts, misses, answered, transcribed, runs, early)
	if misses != 0 {
		t.Errorf("barge-in gate: %d of %d interruptions were missed", misses, runs)
	}
}

// bargeQuiet runs one session whose caller sends only the given uplink while the
// model gives a long reply, and returns what the service reported over it.
func bargeQuiet(t *testing.T, tag, language string, noise bool) (speechStarted, interrupted int, ended string) {
	t.Helper()
	lc, _ := openAndGreet(t, tag, liveConfig(language, livePersona(language), "", nil))
	from := lc.mark("userText#" + tag)
	if err := lc.s.SendUserText(bargeAsk(language)); err != nil {
		t.Fatalf("%s: user text: %v", tag, err)
	}
	if noise {
		// 80 s of white noise at -50 dBFS, the length of the longest reply.
		lc.say(liveNoise(-50, 4000))
	}
	reply := lc.turn(from, "")
	for _, e := range lc.eventsFrom(from) {
		switch e.ev.Type {
		case provider.EventTypeSpeechStarted:
			speechStarted++
		case provider.EventTypeInterrupted:
			interrupted++
		}
	}
	t.Logf("%s: events: %s", tag, lc.seq(from, -1))
	requireClean(t, lc)
	lc.finish()
	return speechStarted, interrupted, reply.end
}

// TestLiveBargeInFalse counts interruptions nobody asked for: the caller sends
// digital silence (8 sessions) or white noise at -50 dBFS (4 sessions) while the
// model speaks a long reply.
func TestLiveBargeInFalse(t *testing.T) {
	requireLive(t)
	for _, arm := range []struct {
		name  string
		noise bool
		runs  int
	}{{"silence", false, liveN(1, 8)}, {"noise-50dBFS", true, liveN(1, 4)}} {
		var started, cut, completed int
		for i := range arm.runs {
			language := []string{"en", "zh"}[i%2]
			tag := fmt.Sprintf("barge-false-%s-%d", arm.name, i)
			s, c, end := bargeQuiet(t, tag, language, arm.noise)
			t.Logf("BARGEFALSE %s lang=%s speechStarted=%d interrupted=%d reply=%s", tag, language, s, c, end)
			started += s
			cut += c
			if end == "DONE" {
				completed++
			}
		}
		t.Logf("false interruptions, %s: %d sessions, SPEECH_STARTED %d, interrupted %d, replies that ran to the end %d", arm.name, arm.runs, started, cut, completed)
		if cut != 0 {
			t.Errorf("%s: %d interruptions with no caller speech", arm.name, cut)
		}
	}
}

// TestLiveBargeInAcknowledgement says a one-word acknowledgement over the reply
// and records whether the service cut it. The service has no notion of the
// platform's acknowledgement list, so a cut here is expected to be possible and
// is reported, not asserted.
func TestLiveBargeInAcknowledgement(t *testing.T) {
	requireLive(t)
	runs := liveN(1, 4)
	acks := []liveUtterance{
		{"en", "Samantha", "Uh-huh.", nil},
		{"zh", "Tingting", "嗯。", nil},
	}
	var cuts int
	for i := range runs {
		u := acks[i%2]
		tag := fmt.Sprintf("barge-ack-%s-%d", u.language, i)
		res := bargeOnce(t, tag, u, 2*time.Second)
		t.Log(res.line(tag, u))
		if res.cut {
			cuts++
		}
	}
	t.Logf("acknowledgement over a reply: %d runs, the service cut the turn %d times", runs, cuts)
}

// TestLiveLatencyRound measures ask to first audio for each kind of ask, in
// sessions that each carry an opening, user text cues, a spoken line and three
// tool results, and reports through TestLiveZSummary's metrics.
func TestLiveLatencyRound(t *testing.T) {
	requireLive(t)
	runs := liveN(1, 5)
	persona := livePersona("en") + " Greet the caller first and call no tool until the caller has given you an order number, " +
		"then call check_order_status with that number; never invent a status. Answer in one or two short sentences."
	cues := []string{"What are your opening hours?", "Do you deliver to apartments?", "Do you sell replacement kettle lids?"}
	orders := []string{"A1234", "B5678", "C9012"}
	var results, resultsAnswered, texts int
	for i := range runs {
		tag := fmt.Sprintf("latency-%d", i)
		lc, _ := openAndGreet(t, tag, liveConfig("en", persona, "", []provider.ToolSpec{liveOrderTool()}))
		texts++
		for k, cue := range cues {
			from := lc.mark(fmt.Sprintf("userText#%s-%d", tag, k))
			if err := lc.s.SendUserText(cue); err != nil {
				t.Fatalf("%s: user text: %v", tag, err)
			}
			tr := lc.turn(from, fmt.Sprintf("userText#%s-%d", tag, k))
			texts++
			t.Logf("%s: cue %d: %q (%s)", tag, k, truncate(tr.text, 80), tr.end)
		}
		from := lc.mark("line#" + tag)
		if err := lc.s.SpeakText("Your appointment is confirmed for Tuesday at three in the afternoon.", false); err != nil {
			t.Fatalf("%s: speak: %v", tag, err)
		}
		line := lc.turn(from, "line#"+tag)
		texts++
		t.Logf("%s: line: %q (%s)", tag, truncate(line.text, 80), line.end)
		for k, order := range orders {
			from := lc.mark(fmt.Sprintf("orderAsk#%s-%d", tag, k))
			if err := lc.s.SendUserText(fmt.Sprintf("My order number is %s. Where is my order?", order)); err != nil {
				t.Fatalf("%s: user text: %v", tag, err)
			}
			asked := lc.turn(from, fmt.Sprintf("orderAsk#%s-%d", tag, k))
			texts++
			if len(asked.calls) == 0 {
				t.Logf("%s: order %d: no tool call (%q)", tag, k, truncate(asked.text, 60))
				continue
			}
			from = lc.mark(fmt.Sprintf("toolResult#%s-%d", tag, k))
			if err := lc.s.SendToolResult(asked.calls[0].ToolCallID, `{"status":"shipped","arrives":"Friday"}`); err != nil {
				t.Fatalf("%s: tool result: %v", tag, err)
			}
			answer := lc.turn(from, fmt.Sprintf("toolResult#%s-%d", tag, k))
			results++
			texts++
			if answer.end == "DONE" && answer.audioFrames > 0 {
				resultsAnswered++
			}
			t.Logf("%s: result %d answered %q (%s)", tag, k, truncate(answer.text, 80), answer.end)
		}
		t.Logf("%s: events: %s", tag, lc.seq(0, -1))
		requireClean(t, lc)
		lc.finish()
	}
	t.Logf("latency round: %d sessions, %d turns asked for, %d tool results sent, %d answered with audio",
		runs, texts, results, resultsAnswered)
}
