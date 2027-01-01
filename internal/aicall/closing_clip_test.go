// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/media"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/transcript"
	"github.com/rasonyang/ai-native-callcenter/internal/voice"
)

// Issue #382: the fixed line of a closing phase entered through a tool is
// played from a clip, and the model is asked for no second turn.

// clipFlow classifies with a slot tool. Its closing phases say a fixed line
// (cutLine), a templated one, or nothing; "maybe" is a phase the call goes on
// from, with a line of its own.
const clipFlow = `{
	"id": "clip-test",
	"specVersion": "v2",
	"initialNode": "offer",
	"global": {"persona": "You renew plans.", "closingTarget": "not_interested",
		"alwaysAllowedTools": ["hangup"],
		"transitions": [{"on": "TOOL_RESULT", "tool": "hangup", "target": "not_interested"}]},
	"tools": {
		"classify": {"kind": "slot", "slot": "answer", "description": "Record the decision.",
			"enum": ["decline", "stop", "named", "silent", "maybe", "unclear"]},
		"book": {"description": "Book it.", "parameters": {"type": "object"},
			"http": {"method": "POST", "path": "/book", "timeoutMs": 9000}}
	},
	"nodes": {
		"offer": {
			"instruction": "Offer the renewal.",
			"tools": ["classify", "book"],
			"transitions": [
				{"on": "NO_INPUT", "target": "not_interested"},
				{"on": "TOOL_RESULT", "tool": "book", "target": "not_interested"},
				{"on": "TOOL_RESULT", "tool": "classify", "condition": {"slot": "answer", "op": "EQ", "value": "decline"}, "target": "not_interested"},
				{"on": "TOOL_RESULT", "tool": "classify", "condition": {"slot": "answer", "op": "EQ", "value": "named"}, "target": "named"},
				{"on": "TOOL_RESULT", "tool": "classify", "condition": {"slot": "answer", "op": "EQ", "value": "silent"}, "target": "silent"},
				{"on": "TOOL_RESULT", "tool": "classify", "condition": {"slot": "answer", "op": "EQ", "value": "maybe"}, "target": "maybe"}
			]
		},
		"maybe": {"instruction": "Explain.", "announce": "Let me explain the offer.", "tools": ["classify"]},
		"not_interested": {"instruction": "Close.", "announce": "` + cutLine + `", "isTerminal": true,
			"tools": ["classify", "hangup"], "lead": {"intent": "NONE"}},
		"named": {"instruction": "Close.", "announce": "Goodbye {slots.answer}.", "isTerminal": true,
			"tools": ["hangup"], "lead": {"intent": "NONE"}},
		"silent": {"instruction": "Close.", "isTerminal": true, "tools": ["hangup"], "lead": {"intent": "NONE"}},
		"do_not_call": {"instruction": "Close.", "announce": "We will not call you again.", "isTerminal": true,
			"lead": {"intent": "DO_NOT_CALL", "notes": "Asked not to be called."}}
	}
}`

// clipAudio is a line's audio of frames, in the pieces a provider sends.
func clipAudio(frames int) [][]byte {
	var audio [][]byte
	for ; frames > 0; frames -= 5 {
		audio = append(audio, toneBytes(qwenFrameBytes*min(frames, 5)))
	}
	return audio
}

// haveClip gives the call's deployment the clip of line, the flow's.
func (r *leadRig) haveClip(line string, frames int) {
	engine := r.runtime.Engine()
	r.o.clips.mu.Lock()
	defer r.o.clips.mu.Unlock()
	r.o.clips.clips[r.o.clips.key(engine.Spec(), engine.Lang(), line)] =
		&lineClip{text: line, audio: clipAudio(frames)}
}

// clipCall is a campaign call (an inbound one with opts.isInbound) on clipFlow
// whose closing line is said from a clip, or by the model: the same call either
// way, for what must not depend on it.
type clipCall struct {
	*leadRig
	isClip bool
	line   string
	frames int
	// queued is how many frames had gone to the leg at the last cut.
	queued int
}

func newClipCall(t *testing.T, isClip bool, opts leadRigOptions, line string, frames int) *clipCall {
	t.Helper()
	opts.isQuiet, opts.lang = true, "en"
	if opts.flow == "" {
		opts.flow = strings.Replace(clipFlow, cutLine, line, 1)
	}
	c := &clipCall{leadRig: newLeadRig(t, opts), isClip: isClip, line: line, frames: frames}
	c.actions.mu.Lock()
	c.actions.graceCap = time.Minute
	c.actions.mu.Unlock()
	c.leg.manual()
	if isClip {
		c.haveClip(line, frames)
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the call's log:\n%s", c.logs.String())
		}
	})
	return c
}

// answers is how many tool calls have been answered, with or without a turn.
func (c *clipCall) answers() int {
	return len(c.model.recordedToolResults()) + len(c.quiet.quietResults())
}

func (c *clipCall) awaitAnswers(t *testing.T, n int) {
	t.Helper()
	waitLong(t, fmt.Sprintf("%d answers", n), func() bool { return c.answers() >= n })
}

// closes has the caller decline and the tool move the call, up to the line
// being queued for the caller in full.
func (c *clipCall) closes(t *testing.T) {
	t.Helper()
	c.callerSpoke("u1")
	c.final("u1", "I don't need it.")
	c.started()
	c.call("fc_1", "classify", `{"value":"decline"}`)
	c.ended()
	c.awaitAnswers(t, 1)
	c.lineIsSaid(t, 0)
}

// lineIsSaid waits for the line, behind frames of audio: played by the platform with nothing more from
// the provider, or made by the model when it is asked to.
func (c *clipCall) lineIsSaid(t *testing.T, behind int) {
	t.Helper()
	if !c.isClip {
		c.turnOf(c.line, c.frames)
	}
	waitLong(t, "the line to be queued", func() bool { return c.leg.Pending() == behind+c.frames })
	waitLong(t, "the line to count as spoken", c.actions.isLineSpokenForTest)
}

// turnOf is a turn of the model's that says words in frames of audio.
func (c *clipCall) turnOf(words string, frames int) {
	c.started()
	c.send(provider.Event{Type: provider.EventTypeOutputTranscript, Text: words, IsFinal: true})
	for _, audio := range clipAudio(frames) {
		c.send(provider.Event{Type: provider.EventTypeAudioDelta, Audio: audio})
	}
	c.ended()
}

// cutsIn has the caller speak with left frames of the line unplayed, and waits
// until the call has judged it, which the log line says.
func (c *clipCall) cutsIn(t *testing.T, item string, left int, log string) {
	t.Helper()
	c.leg.play(c.leg.Pending() - left)
	c.queued = len(c.leg.sentFrames())
	c.speechStarted(item)
	waitLong(t, log, func() bool { return c.logs.count(log) == 1 })
}

func (c *clipCall) saysThen(item, words string) {
	c.speechStopped(item)
	c.final(item, words)
}

// isLineSaidAgain waits for the line being asked for again after a cut, and
// says it.
func (c *clipCall) isLineSaidAgain(t *testing.T, behind int) {
	t.Helper()
	if !c.isClip {
		waitLong(t, "the line to be asked for again", func() bool { return len(c.model.spokenLines()) == 1 })
	}
	c.lineIsSaid(t, behind)
}

// isOver reports whether the flow or its hangup has ended the call.
func (c *clipCall) isOver() bool {
	return slices.ContainsFunc(c.sw.recorded(), func(op string) bool {
		return strings.HasPrefix(op, "set chan-9 aicc_bot_finished=")
	})
}

func (c *clipCall) playsOut() { c.leg.play(c.leg.Pending()) }

// assertEnded checks the flow's own ending, the leads, and how much the caller
// was sent after the last cut.
func (c *clipCall) assertEnded(t *testing.T, sent int, leads ...string) store.CDR {
	t.Helper()
	waitLong(t, "the call to end", c.isOver)
	cdr := c.awaitEnd(t)
	if cdr.HangupCause != "NORMAL_CLEARING" || !cdr.IsContained {
		t.Errorf("hangup cause = %s, contained = %v; want the flow's own ending", cdr.HangupCause, cdr.IsContained)
	}
	if got := c.leads.intents(); !slices.Equal(got, leads) {
		t.Errorf("leads written = %v, want %v", got, leads)
	}
	if got := len(c.leg.sentFrames()) - c.queued; got != sent {
		t.Errorf("the caller was sent %d frames, want %d", got, sent)
	}
	if c.isClip {
		if got := c.model.recordedToolResults(); len(got) > 0 && strings.Contains(got[0].output, c.line) {
			t.Errorf("the model was asked for the line: %s", got[0].output)
		}
		if got := c.model.spokenLines(); len(got) != 0 {
			t.Errorf("the model was asked for the line: %q", got)
		}
	}
	return cdr
}

// Lines of about 10, 40 and 120 characters, at the pace a Chinese voice says
// them. The provider sends nothing after the response that called the tool.
func TestAClosingLineIsPlayedFromItsClip(t *testing.T) {
	for _, tc := range []struct {
		line   string
		frames int
	}{
		{"好的，那就不打扰您了。", 110},
		{"好的，已经为您记录下来，稍后会有同事和您联系，感谢您选择诺瓦网络，祝您生活愉快，再见。", 390},
		{"好的，您的续约申请已经为您登记好了，新的套餐会从下个月一号开始生效，原来的流量和通话时长都会保留到月底。" +
			"如果您之后还有其他问题，可以随时在工作时间拨打我们的客服热线，或者打开手机应用里的在线客服。" +
			"感谢您一直以来对诺瓦网络的支持，祝您生活愉快，再见。", 1180},
	} {
		t.Run(fmt.Sprint(len([]rune(tc.line)), " characters"), func(t *testing.T) {
			t.Parallel()
			c := newClipCall(t, true, leadRigOptions{}, tc.line, tc.frames)
			callID := uuid.Must(uuid.NewV7())
			recorder, lines, flush := recorderWithTranscript(t, callID, time.Now())
			rest := 600 * time.Millisecond
			if tc.frames > 1000 {
				// The cap, far below what this line takes, runs out on it.
				c.actions.mu.Lock()
				c.actions.graceCap = 3 * time.Second
				c.actions.mu.Unlock()
				rest = 3500 * time.Millisecond
			}
			c.recorder.transcript = recorder.transcript
			c.closes(t)

			result := c.quiet.quietResults()
			if len(result) != 1 || !strings.Contains(result[0].output, tc.line) ||
				!strings.Contains(result[0].output, "Do not say it") {
				t.Errorf("the tool was answered with %+v; want the model told the line is being said", result)
			}
			if asked := c.requests(); !slices.Equal(asked, []string{"UpdateInstructions", "SendToolResultQuietly"}) {
				t.Errorf("requests to the provider = %v; want no turn asked for", asked)
			}
			time.Sleep(rest)
			c.leg.play(tc.frames - 1)
			time.Sleep(600 * time.Millisecond)
			if c.isOver() {
				t.Fatal("the call ended before the last frame was heard")
			}
			c.leg.play(1)
			c.assertEnded(t, tc.frames, "NONE")
			flush()

			var said []string
			for _, line := range lines.get(callID) {
				if line.Speaker == store.SpeakerBot && line.Content["text"] != nil { // not the tool's rows
					said = append(said, fmt.Sprint(line.Content["text"]))
					if heard, isCut := line.Content["heard"]; isCut {
						t.Errorf("the line is marked as cut, heard %q", heard)
					}
				}
			}
			if !slices.Equal(said, []string{tc.line}) {
				t.Errorf("the transcript has the bot saying %q, want the line once", said)
			}
		})
	}
}

// requests are the calls made on the provider's session.
func (c *clipCall) requests() []string { return c.model.recordedCalls() }

// What the caller is sent is, frame for frame, what the same audio from the
// model is, in both laws.
func TestAClipSoundsAsTheModelsOwnTurn(t *testing.T) {
	sent := map[media.Law][]byte{}
	for _, law := range []media.Law{media.LawMu, media.LawAlaw} {
		var got [2][]byte
		for i, isClip := range []bool{true, false} {
			leg, model := newFakeLeg(law), newFakeModel()
			leg.manual()
			session, err := New(leg, model, provider.QwenProfile(), quietConfig())
			if err != nil {
				t.Fatal(err)
			}
			if err := session.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { session.Close(context.Background()) })
			if isClip {
				session.PlayClip(clipCue{lineClip: &lineClip{text: cutLine, audio: clipAudio(100)}})
			} else {
				model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
				model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: cutLine, IsFinal: true}
				for _, audio := range clipAudio(100) {
					model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: audio}
				}
				model.events <- provider.Event{Type: provider.EventTypeResponseDone}
			}
			waitLong(t, "the line to be queued", func() bool { return leg.Pending() == 100 })
			got[i] = bytes.Join(leg.sentFrames(), nil)
		}
		if !bytes.Equal(got[0], got[1]) {
			t.Errorf("law %v: the clip and the model's own audio differ on the leg", law)
		}
		sent[law] = got[0]
	}
	if bytes.Equal(sent[media.LawMu], sent[media.LawAlaw]) {
		t.Error("both laws sent the same bytes")
	}
}

// A clip's turn is logged as one and stays out of the latency histograms.
func TestAClipsTurnIsNotInTheLatencyHistograms(t *testing.T) {
	for _, isClip := range []bool{true, false} {
		profile := provider.QwenProfile()
		profile.Name = fmt.Sprintf("qwen-clip-latency-%v", isClip)
		before := readTurnCounts(t, profile.Name)
		logs := &syncBuffer{}
		c := newClipCall(t, isClip, leadRigOptions{profile: profile, sessionLogs: logs}, cutLine, 50)
		c.closes(t)
		after := readTurnCounts(t, profile.Name)
		want := int64(1)
		if isClip {
			want = 0
		}
		if after.latency-before.latency != want || after.firstAudio-before.firstAudio != want {
			t.Errorf("isClip=%v: the histograms gained %d and %d turns, want %d", isClip,
				after.latency-before.latency, after.firstAudio-before.firstAudio, want)
		}
		if n := strings.Count(logs.String(), fmt.Sprintf("isClip=%v", isClip)); n != 1 {
			t.Errorf("isClip=%v: %d latency lines say so, want 1:\n%s", isClip, n, logs.String())
		}
	}
}

// The caller speaks over the line: the same is heard, recorded and ended
// whether the platform plays it or the model says it.
func TestSpeechOverTheLineIsTheSameForAClip(t *testing.T) {
	const frames, answer = 300, 50
	const firstCut = "caller spoke over the closing line; answering them"
	stop := [2]string{"classify", `{"value":"stop"}`}
	record := closingRequestRoutes["record_lead"]
	request := func(c *clipCall, t *testing.T, route [2]string) {
		before := c.answers()
		c.saysThen("u2", "Don't call me again.")
		c.started()
		c.call("fc_2", route[0], route[1])
		c.ended()
		c.awaitAnswers(t, before+1)
		waitLong(t, "the answer's turn to be noted", c.session.isTurnGenerating)
		c.turnOf(requestAnswer, answer)
		waitLong(t, "the answer to be queued", func() bool { return c.leg.Pending() == answer })
		if c.isOver() {
			t.Error("the call ended before the answer was heard")
		}
		c.playsOut()
	}
	cases := map[string]struct {
		isInbound bool
		lead      func(c *clipCall, t *testing.T)
		sent      int
		leads     []string
	}{
		"a question": {lead: func(c *clipCall, t *testing.T) {
			c.cutsIn(t, "u2", 200, firstCut)
			c.saysThen("u2", "What does it cost?")
			c.turnOf("It costs ten a month.", answer)
			waitLong(t, "the answer to be queued", func() bool { return c.leg.Pending() >= answer })
			c.isLineSaidAgain(t, answer)
			c.playsOut()
		}, sent: answer + frames, leads: []string{"NONE"}},
		"an acknowledgement": {lead: func(c *clipCall, t *testing.T) {
			c.cutsIn(t, "u2", 200, firstCut)
			c.saysThen("u2", "mm-hm")
		}, leads: []string{"NONE"}},
		"a second interruption": {lead: func(c *clipCall, t *testing.T) {
			c.cutsIn(t, "u2", 200, firstCut)
			c.saysThen("u2", "What does it cost?")
			c.turnOf("It costs ten a month.", answer)
			waitLong(t, "the answer to be queued", func() bool { return c.leg.Pending() >= answer })
			c.isLineSaidAgain(t, answer)
			c.cutsIn(t, "u3", 200, "a second interruption over the closing line")
			c.saysThen("u3", "And for two lines?")
			c.turnOf("Eighteen a month.", answer)
			waitLong(t, "the answer to be queued", func() bool { return c.leg.Pending() == answer })
			c.playsOut()
		}, sent: answer, leads: []string{"NONE"}},
		"an early request through the slot tool": {lead: func(c *clipCall, t *testing.T) {
			c.cutsIn(t, "u2", 200, firstCut)
			request(c, t, stop)
		}, sent: answer, leads: []string{"NONE", "DO_NOT_CALL"}},
		"an early request through record_lead": {lead: func(c *clipCall, t *testing.T) {
			c.cutsIn(t, "u2", 200, firstCut)
			request(c, t, record)
		}, sent: answer, leads: []string{"NONE", "DO_NOT_CALL"}},
		"a late request through the slot tool": {lead: func(c *clipCall, t *testing.T) {
			c.cutsIn(t, "u2", 35, heardOutLog)
			request(c, t, stop)
		}, sent: answer, leads: []string{"NONE", "DO_NOT_CALL"}},
		"a late request through record_lead": {lead: func(c *clipCall, t *testing.T) {
			c.cutsIn(t, "u2", 35, heardOutLog)
			request(c, t, record)
		}, sent: answer, leads: []string{"NONE", "DO_NOT_CALL"}},
		"a late goodbye": {lead: func(c *clipCall, t *testing.T) {
			c.cutsIn(t, "u2", 35, heardOutLog)
			c.saysThen("u2", "Okay, bye.")
			c.turnOf("Bye.", answer)
		}, leads: []string{"NONE"}},
		"the last of the line, on an inbound call": {isInbound: true, lead: func(c *clipCall, t *testing.T) {
			c.cutsIn(t, "u2", 35, "caller spoke after the closing line")
		}},
	}
	for name, tc := range cases {
		for _, isClip := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/isClip=%v", name, isClip), func(t *testing.T) {
				t.Parallel()
				c := newClipCall(t, isClip, leadRigOptions{isInbound: tc.isInbound,
					flow: strings.Replace(clipFlow, `{"slot": "answer", "op": "EQ", "value": "named"}, "target": "named"`,
						`{"slot": "answer", "op": "EQ", "value": "stop"}, "target": "do_not_call"`, 1)}, cutLine, frames)
				c.closes(t)
				tc.lead(c, t)
				c.assertEnded(t, tc.sent, tc.leads...)
			})
		}
	}
}

// The provider is not told how much of a clip was heard: the item it would trim
// is another turn's. Of a line it made, it is.
func TestACutClipTrimsNothingAtTheProvider(t *testing.T) {
	for isClip, want := range map[bool]int{true: -1, false: 2000} {
		c := newClipCall(t, isClip, leadRigOptions{}, cutLine, 300)
		c.closes(t)
		c.cutsIn(t, "u2", 200, "caller spoke over the closing line")
		if got := c.model.recordedInterrupts(); len(got) != 1 || got[0].playedMs != want {
			t.Errorf("isClip=%v: the provider was told %+v, want playedMs %d", isClip, got, want)
		}
	}
}

// Speech that begins with the clip is inside the barge-in guard and cuts
// nothing, and the clip can end before the customer does. They are heard out.
func TestACustomerWhoSpeaksAsTheClipStartsIsHeardOut(t *testing.T) {
	const log = "the closing line played out while the customer was speaking"
	for name, tc := range map[string]struct {
		then  func(c *clipCall, t *testing.T)
		sent  int
		leads []string
	}{
		"a request": {func(c *clipCall, t *testing.T) {
			c.saysThen("u2", "And don't call me again.")
			c.started()
			c.call("fc_2", closingRequestRoutes["record_lead"][0], closingRequestRoutes["record_lead"][1])
			c.ended()
			c.awaitAnswers(t, 2)
			c.turnOf(requestAnswer, 50)
			waitLong(t, "the answer to be queued", func() bool { return c.leg.Pending() == 50 })
			c.playsOut()
		}, 50, []string{"NONE", "DO_NOT_CALL"}},
		"the line's own echo": {func(c *clipCall, t *testing.T) {
			c.speechStopped("u2")
			c.turnOf("Goodbye!", 50)
		}, 0, []string{"NONE"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newClipCall(t, true, leadRigOptions{bargeGuard: time.Hour}, cutLine, 100)
			c.closes(t)
			c.leg.play(1)
			c.speechStarted("u2")
			waitLong(t, "the speech to be noted", func() bool { return c.session.hasWordsAfter(1) })
			c.playsOut()
			waitLong(t, "the customer to be heard out", func() bool { return c.logs.count(log) == 1 })
			c.queued = len(c.leg.sentFrames())
			tc.then(c, t)
			c.assertEnded(t, tc.sent, tc.leads...)
		})
	}
}

// Tools in one response, and a response that had begun to speak: one goodbye
// is heard, whatever the order.
func TestOneGoodbyeIsHeardAfterABatch(t *testing.T) {
	lead := [2]string{flow.ToolRecordLead, `{"intent":"LOW","notes":"Too dear."}`}
	bye := [2]string{flow.ToolHangup, goodbyeHangup}
	spec := strings.Replace(clipFlow, `"tools": ["classify", "hangup"], "lead": {"intent": "NONE"}`,
		`"tools": ["classify", "hangup"]`, 1)
	for name, tc := range map[string]struct {
		calls  [][2]string
		spoken int
		leads  []string
	}{
		"record_lead, then hangup":                 {[][2]string{lead, bye}, 0, []string{"LOW"}},
		"hangup, then record_lead":                 {[][2]string{bye, lead}, 0, []string{"LOW"}},
		"record_lead twice, then hangup":           {[][2]string{lead, lead, bye}, 0, []string{"LOW", "LOW"}},
		"record_lead, hangup, a slow tool":         {[][2]string{lead, bye, {"book", "{}"}}, 0, []string{"LOW"}},
		"a hangup twice":                           {[][2]string{bye, bye}, 0, nil},
		"words, then hangup":                       {[][2]string{bye}, 30, nil},
		"words, then record_lead, and then hangup": {[][2]string{lead, bye}, 30, []string{"LOW"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newClipCall(t, true, leadRigOptions{flow: spec}, cutLine, 100)
			c.callerSpoke("u1")
			c.final("u1", "It is too dear for me, goodbye.")
			c.started()
			if tc.spoken > 0 {
				c.send(provider.Event{Type: provider.EventTypeOutputTranscript, Text: "I see. Goodbye.", IsFinal: true})
				for _, audio := range clipAudio(tc.spoken) {
					c.send(provider.Event{Type: provider.EventTypeAudioDelta, Audio: audio})
				}
				waitLong(t, "the words to be queued", func() bool { return c.leg.Pending() == tc.spoken })
				c.leg.play(10)
			}
			for i, call := range tc.calls {
				c.call(fmt.Sprintf("fc_%d", i), call[0], call[1])
			}
			c.ended()
			waitLong(t, "the line to be queued", func() bool { return c.leg.Pending() == 100 })
			c.awaitAnswers(t, len(tc.calls)) // a slow tool's comes after the line
			for _, result := range c.quiet.quietResults() {
				if strings.Contains(result.output, "You have not said your closing line") {
					t.Errorf("the model was told it owes the line: %s", result.output)
				}
			}
			if got := c.quiet.quietResults(); len(got) != len(tc.calls) || len(c.model.recordedToolResults()) != 0 {
				t.Errorf("answers without a turn = %+v, with one = %+v; want all %d without",
					got, c.model.recordedToolResults(), len(tc.calls))
			}
			c.playsOut()
			c.assertEnded(t, tc.spoken+100, tc.leads...)
		})
	}
}

// An earlier answer that asked for a turn has gone out before a slow tool ran:
// the model makes that turn, and says the line in it.
func TestATurnAskedForBeforeASlowToolSaysTheLine(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"code":"0"}`)
	}))
	t.Cleanup(server.Close)
	stays := strings.Replace(clipFlow, `{"on": "TOOL_RESULT", "tool": "book", "target": "not_interested"},`, "", 1)
	h := newQuietHarnessBackend(t, stays, true, quietConfig(), server.URL, nil)
	c := &clipCall{leadRig: &leadRig{claimsHarness: h.claimsHarness, quiet: h.quiet}}
	c.haveClip(cutLine, 100)
	c.callerSpoke("u1")
	c.final("u1", "Yes. That's all, bye.")
	c.started()
	c.call("fc_0", "book", `{}`)
	c.call("fc_1", "book", `{}`)
	c.call("fc_2", flow.ToolHangup, goodbyeHangup)
	c.ended()
	c.awaitAnswers(t, 3)
	results := c.model.recordedToolResults()
	if len(results) != 3 || !strings.Contains(results[2].output, cutLine) {
		t.Errorf("answers with a turn = %+v; want all three, the last with the line", results)
	}
}

// A slow tool called after the one that ends the conversation does not hold the
// goodbye back: the caller hears it while the tool runs, once.
func TestASlowToolAfterTheClosingToolDoesNotHoldTheLine(t *testing.T) {
	running, release := make(chan struct{}, 2), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		running <- struct{}{}
		<-release
		_, _ = io.WriteString(w, `{"code":"0"}`)
	}))
	t.Cleanup(server.Close)
	letGo := sync.OnceFunc(func() { close(release) })
	t.Cleanup(letGo)
	h := newQuietHarnessBackend(t, clipFlow, true, quietConfig(), server.URL, nil)
	c := &clipCall{leadRig: &leadRig{claimsHarness: h.claimsHarness, quiet: h.quiet}}
	c.leg.manual()
	c.haveClip(cutLine, 100)
	c.callerSpoke("u1")
	c.final("u1", "No. That's all, bye.")
	c.started()
	c.call("fc_0", flow.ToolHangup, goodbyeHangup)
	c.call("fc_1", "book", `{}`)
	c.call("fc_2", "book", `{}`)
	c.ended()
	<-running
	waitLong(t, "the line while the tool runs", func() bool { return c.leg.Pending() == 100 })
	if got := c.quiet.quietResults(); len(got) != 1 || got[0].id != "fc_0" {
		t.Errorf("answers = %+v, want the hangup's", got)
	}
	letGo()
	c.awaitAnswers(t, 3)
	waitLong(t, "the line to count as spoken", c.actions.isLineSpokenForTest)
	c.playsOut()
	waitLong(t, "the call to end", c.isOver)
	if got := len(c.leg.sentFrames()); got != 100 {
		t.Errorf("the caller was sent %d frames, want the line once", got)
	}
	if got := c.model.recordedToolResults(); len(got) != 0 {
		t.Errorf("answers that asked for a turn = %+v, want none", got)
	}
}

// The caller speaks after the tool call and before its response has ended: the
// clip is not played over them, and does not count as the answer to them. They
// are answered, and the line is the model's to say.
func TestACallerWhoSpeaksBeforeTheClipIsAnsweredFirst(t *testing.T) {
	const log = "the caller spoke before the closing line's clip could start"
	for name, tc := range map[string]struct {
		isFinal bool
		then    func(c *clipCall, t *testing.T)
		sent    int
		leads   []string
	}{
		"still speaking": {false, func(c *clipCall, t *testing.T) {
			c.saysThen("u2", "How much is it?")
			c.turnOf("It costs ten a month.", 50)
			waitLong(t, "the line to be asked for", func() bool { return len(c.model.spokenLines()) == 1 })
			c.turnOf(cutLine, 100)
		}, 150, []string{"NONE"}},
		"a do-not-call request": {true, func(c *clipCall, t *testing.T) {
			c.started()
			c.call("fc_2", closingRequestRoutes["record_lead"][0], closingRequestRoutes["record_lead"][1])
			c.ended()
			c.awaitAnswers(t, 2)
			c.turnOf(requestAnswer, 50)
			waitLong(t, "the line to be asked for", func() bool { return len(c.model.spokenLines()) == 1 })
			c.turnOf(cutLine, 100)
		}, 150, []string{"NONE", "DO_NOT_CALL"}},
		"answered with a bare hangup": {true, func(c *clipCall, t *testing.T) {
			c.started()
			c.call("fc_2", flow.ToolHangup, goodbyeHangup)
			c.ended()
			waitLong(t, "the hangup to be refused for the line", func() bool {
				return slices.ContainsFunc(c.model.recordedToolResults(), func(r toolResult) bool {
					return strings.Contains(r.output, "You have not said your closing line")
				})
			})
			c.turnOf(cutLine, 100)
		}, 100, []string{"NONE"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newClipCall(t, true, leadRigOptions{}, cutLine, 100)
			c.isClip = false // the line comes from the model after all
			c.callerSpoke("u1")
			c.final("u1", "I don't need it.")
			c.started()
			c.call("fc_1", "classify", `{"value":"decline"}`)
			waitLong(t, "the clip to be chosen", func() bool { return c.logs.count("the phase's own line is played from its clip") == 1 })
			c.speechStarted("u2")
			if tc.isFinal {
				c.saysThen("u2", "And don't call me again.")
			}
			c.ended()
			waitLong(t, "the clip to be given up", func() bool { return c.logs.count(log) == 1 })
			if got := c.leg.Pending(); got != 0 {
				t.Errorf("%d frames were queued over the caller", got)
			}
			tc.then(c, t)
			waitLong(t, "the line to count as spoken", c.actions.isLineSpokenForTest)
			c.playsOut()
			c.assertEnded(t, tc.sent, tc.leads...)
		})
	}
}

// The clip is played again after an answer to the caller that had a tool call
// refused in it: that answer was made for what they said last.
func TestTheClipIsPlayedAgainAfterAnAnswerWithARefusedCall(t *testing.T) {
	c := newClipCall(t, true, leadRigOptions{}, cutLine, 300)
	c.closes(t)
	c.cutsIn(t, "u2", 200, "caller spoke over the closing line; answering them")
	c.saysThen("u2", "What does it cost?")
	c.started()
	c.send(provider.Event{Type: provider.EventTypeOutputTranscript, Text: "It costs ten a month.", IsFinal: true})
	for _, audio := range clipAudio(50) {
		c.send(provider.Event{Type: provider.EventTypeAudioDelta, Audio: audio})
	}
	c.call("fc_2", "book", `{}`)
	c.ended()
	waitLong(t, "the line again", func() bool { return c.leg.Pending() == 350 })
}

// A transfer's line is played from a clip too, and the caller is handed over
// once they have heard it.
func TestATransferWaitsForItsClip(t *testing.T) {
	c := newClipCall(t, true, leadRigOptions{isInbound: true, flow: strings.NewReplacer(
		`"alwaysAllowedTools": ["hangup"]`, `"alwaysAllowedTools": ["hangup", "transfer_to_agent"]`,
		`"transitions": [{"on": "TOOL_RESULT", "tool": "hangup", "target": "not_interested"}]`,
		`"transitions": [{"on": "TOOL_RESULT", "tool": "transfer_to_agent", "target": "not_interested"}]`).Replace(clipFlow)},
		cutLine, 100)
	c.callerSpoke("u1")
	c.final("u1", "An agent, please.")
	c.started()
	c.call("fc_1", flow.ToolTransferToAgent, `{"queue":"support","reason":"AGENT","summary":"asked for a person"}`)
	c.ended()
	waitLong(t, "the line to be queued", func() bool { return c.leg.Pending() == 100 })
	isHandedOver := func() bool { return c.sw.indexOf("transfer chan-9→7001") >= 0 }
	c.leg.play(99)
	time.Sleep(600 * time.Millisecond)
	if isHandedOver() {
		t.Fatal("the caller was handed over before the line had played")
	}
	c.leg.play(1)
	waitLong(t, "the hand-over", isHandedOver)
}

// A clip belongs to the ending that played it: a later ending's line, which
// the model says, is asked of the model again.
func TestALaterEndingDoesNotReplayAnEarlierClip(t *testing.T) {
	c := newClipCall(t, false, leadRigOptions{}, cutLine, 300)
	c.actions.useClip(&lineClip{text: "We are putting you through.", audio: clipAudio(50)})
	c.closes(t)
	c.cutsIn(t, "u2", 200, "caller spoke over the closing line; answering them")
	c.saysThen("u2", "What does it cost?")
	c.turnOf("It costs ten a month.", 50)
	waitLong(t, "the line to be asked for again", func() bool { return len(c.model.spokenLines()) == 1 })
}

// A call that is gone takes no clip and keeps nobody waiting.
func TestAClosedSessionTakesNoClip(t *testing.T) {
	c := newClipCall(t, true, leadRigOptions{}, cutLine, 100)
	c.session.Close(t.Context())
	for range 3 {
		c.session.PlayClip(clipCue{lineClip: &lineClip{text: cutLine}})
	}
}

// A clip waits for a response that is open: what that response still sends is
// not the clip's.
func TestAClipWaitsForAnOpenResponse(t *testing.T) {
	c := newClipCall(t, true, leadRigOptions{}, cutLine, 100)
	c.started()
	waitLong(t, "the response to start", c.session.isTurnGenerating)
	c.session.PlayClip(clipCue{lineClip: &lineClip{text: cutLine, audio: clipAudio(100)}})
	c.send(provider.Event{Type: provider.EventTypeOutputTranscript, Text: "One moment.", IsFinal: true})
	c.send(provider.Event{Type: provider.EventTypeAudioDelta, Audio: toneBytes(qwenFrameBytes * 20)})
	waitLong(t, "the response to be heard", func() bool { return c.leg.Pending() == 20 })
	if turn := c.session.currentTurn(); turn != 1 {
		t.Errorf("turn %d began inside the open response", turn)
	}
	c.ended()
	waitLong(t, "the clip after it", func() bool { return c.leg.Pending() == 120 && c.session.isClipTurn(2) })
}

// Without a clip, and for every line that has none by rule, the provider is
// asked for exactly what it is asked for on a profile without the trait.
func TestWithoutAClipTheProviderIsAskedForTheSame(t *testing.T) {
	respond := func(calls ...[2]string) func(c *clipCall, t *testing.T) {
		return func(c *clipCall, t *testing.T) {
			c.callerSpoke("u1")
			c.final("u1", "Hm, I don't need it, bye.")
			c.started()
			for i, call := range calls {
				c.call(fmt.Sprintf("fc_%d", i), call[0], call[1])
			}
			c.ended()
			c.awaitAnswers(t, len(calls))
		}
	}
	classify := func(value string) [2]string { return [2]string{"classify", `{"value":"` + value + `"}`} }
	spoken := func(c *clipCall, t *testing.T) {
		waitLong(t, "the line to be asked for", func() bool { return len(c.model.spokenLines()) == 1 })
	}
	lead := [2]string{flow.ToolRecordLead, `{"intent":"LOW","notes":"Too dear."}`}
	for name, tc := range map[string]struct {
		// clip is what the store holds for the fixed line: a clip, nothing yet,
		// or that it was given up.
		clip   string
		budget sessionBudget
		lead   func(c *clipCall, t *testing.T)
		// isDeferred: the first answer waits for the response's end, where the
		// turn is made anyway, so it goes out after the new phase's instruction.
		isDeferred bool
		// want is part of what was asked for, so that an empty pair does not pass.
		want string
	}{
		"a templated line": {clip: "made", lead: respond(classify("named")), want: "Goodbye named."},
		"a line in mid-call": {clip: "made", lead: func(c *clipCall, t *testing.T) {
			respond(classify("maybe"))(c, t)
			spoken(c, t)
		}, want: "Let me explain the offer."},
		"a clip not ready yet":              {lead: respond(classify("decline")), want: cutLine},
		"a clip given up":                   {clip: "given up", lead: respond(classify("decline")), want: cutLine},
		"a batch with no clip":              {lead: respond(lead, [2]string{flow.ToolHangup, goodbyeHangup}), want: cutLine},
		"tools that move nothing":           {clip: "made", lead: respond(lead, classify("unclear")), want: "fc_1"},
		"a mid-call line, batched":          {clip: "made", lead: func(c *clipCall, t *testing.T) { respond(lead, classify("maybe"))(c, t); spoken(c, t) }, isDeferred: true, want: "Let me explain"},
		"a closing phase that says nothing": {clip: "made", lead: respond(lead, classify("silent")), want: "fc_1"},
		"an ending by silence": {clip: "made", lead: func(c *clipCall, t *testing.T) {
			c.session.emit(Event{Type: EventTypeNoInput, Turn: c.session.currentTurn()})
			spoken(c, t)
		}, want: cutLine},
		"an ending by the time limit": {clip: "made", budget: sessionBudget{limitAfter: 50 * time.Millisecond, floorWait: time.Minute},
			lead: spoken, want: cutLine},
		"a caller who is speaking again": {clip: "made", lead: func(c *clipCall, t *testing.T) {
			c.callerSpoke("u1")
			c.final("u1", "I don't need it.")
			c.started()
			c.speechStarted("u2")
			c.call("fc_0", "classify", `{"value":"decline"}`)
			c.ended()
			c.awaitAnswers(t, 1)
		}, want: cutLine},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var asked [2]string
			for i, hasTrait := range []bool{true, false} {
				profile := provider.QwenProfile()
				profile.PlaysClosingLineFromClip = hasTrait
				c := newClipCall(t, false, leadRigOptions{profile: profile, budget: tc.budget}, cutLine, 100)
				if hasTrait {
					switch tc.clip {
					case "made":
						c.haveClip(cutLine, 100)
					case "given up":
						c.haveClip(cutLine, 100)
						c.o.clips.mu.Lock()
						for key := range c.o.clips.clips {
							c.o.clips.clips[key] = nil
						}
						c.o.clips.mu.Unlock()
					}
				}
				tc.lead(c, t)
				c.session.Close(t.Context())
				<-c.done
				requests := c.requests()
				if tc.isDeferred {
					slices.Sort(requests)
				}
				asked[i] = fmt.Sprintf("%q\n%+v\n%+v\n%q", requests, c.model.recordedToolResults(),
					c.quiet.quietResults(), c.model.spokenLines())
			}
			if asked[0] != asked[1] || !strings.Contains(asked[1], tc.want) {
				t.Errorf("with the trait the provider was asked for\n%s\nwithout it for\n%s\nwant the same, with %q in it",
					asked[0], asked[1], tc.want)
			}
		})
	}
}

// An engine that cannot answer without a turn has the model say the line.
func TestAModelThatCannotAnswerQuietlySaysTheLine(t *testing.T) {
	r := newLeadRig(t, leadRigOptions{flow: clipFlow, lang: "en"})
	r.haveClip(cutLine, 100)
	r.callerSpoke("u1")
	r.final("u1", "I don't need it.")
	r.started()
	r.call("fc_1", "classify", `{"value":"decline"}`)
	r.ended()
	if out := r.slowResult(t, 1); !strings.Contains(out, provider.SayExactly(cutLine, "en")[:20]) {
		t.Errorf("tool result = %s, want the model asked for the line", out)
	}
}

// A slow HTTP tool that ends the call: with the wait line said the model is to
// say the closing line too, behind it; an answer held for the batch does not
// wait for the tool.
func TestASlowToolThatEndsTheCall(t *testing.T) {
	for _, hasOtherFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("hasOtherFirst=%v", hasOtherFirst), func(t *testing.T) {
			running, release := make(chan struct{}), make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				close(running)
				<-release
				_, _ = io.WriteString(w, `{"code":"0"}`)
			}))
			t.Cleanup(server.Close)
			var done sync.Once
			t.Cleanup(func() { done.Do(func() { close(release) }) })
			due := make(chan time.Time, 1)
			h := newQuietHarnessBackend(t, clipFlow, true, quietConfig(), server.URL,
				func(h *claimsHarness) {
					h.o.toolWaitDue = func() (<-chan time.Time, func()) { return due, func() {} }
				})
			r := &leadRig{claimsHarness: h.claimsHarness, quiet: h.quiet}
			c := &clipCall{leadRig: r, isClip: true, line: cutLine}
			c.haveClip(cutLine, 100)
			c.callerSpoke("u1")
			c.final("u1", "Yes, please.")
			c.started()
			if hasOtherFirst {
				c.call("fc_0", "classify", `{"value":"unclear"}`)
			}
			c.call("fc_1", "book", `{}`)
			c.ended()
			<-running
			if hasOtherFirst {
				c.awaitAnswers(t, 1) // the tool is still running
			} else {
				waitLong(t, "the response to end", c.session.isQuiet)
				due <- time.Time{}
				waitLong(t, "the wait line", func() bool { return len(c.model.spokenLines()) == 1 })
			}
			done.Do(func() { close(release) })
			waitLong(t, "the model to be asked for the line", func() bool {
				return slices.ContainsFunc(c.model.recordedToolResults(),
					func(r toolResult) bool { return strings.Contains(r.output, cutLine) })
			})
		})
	}
}

// Two calls through the whole orchestrator: the first finds no clip and is
// followed by one session that makes it, the second plays it.
func TestTheSecondCallPlaysTheClipTheFirstHadMade(t *testing.T) {
	spec, err := flow.Load([]byte(clipFlow))
	if err != nil {
		t.Fatal(err)
	}
	spec.Global.Voice = "the-flows-voice"
	logs, ledger, lines := &syncBuffer{}, newFakeLedger(), newFakeTranscripts()
	flowID := uuid.Must(uuid.NewV7())
	calls := []*quietModel{{fakeModel: newFakeModel()}, {fakeModel: newFakeModel()}}
	maker, isFirstOver := newClipMaker(), make(chan struct{})
	maker.say = func(line string, _ int) []provider.Event {
		<-isFirstOver // no call waits for a clip
		return turnSaying(line, 10)
	}
	sessions := []provider.VoiceSession{calls[0], maker, calls[1]}
	var mu sync.Mutex
	uasCfg := voice.DefaultConfig()
	uasCfg.SIPHost, uasCfg.SIPPort = "127.0.0.1", 0
	o, err := NewOrchestrator(OrchestratorConfig{
		Catalog: &fakeCatalog{dids: []catalog.DID{{ID: uuid.Must(uuid.NewV7()), Number: "95001", Language: "en",
			FlowID: &flowID, IsEnabled: true}}},
		Flows: claimsFlows{spec}, Switch: &fakeSwitch{}, Profile: provider.QwenProfile(), UAS: uasCfg,
		Sessions: func(provider.Profile, *slog.Logger) (provider.VoiceSession, error) {
			mu.Lock()
			defer mu.Unlock()
			next := sessions[0]
			sessions = sessions[1:]
			return next, nil
		},
		Ledger: ledger, Transcripts: transcript.NewRegistry(lines, nil, discard()),
		Logger: newLogger(logs),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(o.Stop)

	for i, model := range calls {
		callID := uuid.Must(uuid.NewV7())
		sendInvite(t, o.uas.LocalPort(), fmt.Sprintf("clip-%d", i), []string{"X-AICC-Call-ID: " + callID.String()})
		waitLong(t, "the call to run", func() bool { return logs.count("ai conversation started") == i+1 })
		send := func(e provider.Event) { model.events <- e }
		send(provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: "u1"})
		send(provider.Event{Type: provider.EventTypeSpeechStopped, ItemID: "u1"})
		send(provider.Event{Type: provider.EventTypeInputTranscript, ItemID: "u1", Text: "No.", IsFinal: true})
		send(provider.Event{Type: provider.EventTypeResponseStarted})
		send(provider.Event{Type: provider.EventTypeToolCall, ToolCallID: "fc_1", ToolName: "classify", ToolArgs: `{"value":"decline"}`})
		send(provider.Event{Type: provider.EventTypeResponseDone})
		if i == 0 {
			waitLong(t, "the model to be asked for the line", func() bool { return len(model.recordedToolResults()) == 1 })
			send(provider.Event{Type: provider.EventTypeResponseStarted})
			send(provider.Event{Type: provider.EventTypeOutputTranscript, Text: cutLine, IsFinal: true})
			send(provider.Event{Type: provider.EventTypeAudioDelta, Audio: toneBytes(qwenFrameBytes * 10)})
			send(provider.Event{Type: provider.EventTypeResponseDone})
		}
		waitLong(t, "the call's row", func() bool { return len(ledger.rows()) == i+1 })
		o.cfg.Transcripts.Close(callID)
		if i == 0 {
			close(isFirstOver)
			waitLong(t, "the clips to be made", func() bool { return logs.count("made the clip of a closing line") == 2 })
		}
		if row := ledger.rows()[i]; row.HangupCause != "NORMAL_CLEARING" || !row.IsContained {
			t.Errorf("call %d ended with %s, contained %v", i+1, row.HangupCause, row.IsContained)
		}
		said := 0
		for _, line := range lines.get(callID) {
			if line.Speaker == store.SpeakerBot && line.Content["text"] == cutLine {
				said++
			}
		}
		if said != 1 {
			t.Errorf("call %d has the line %d times in its transcript, want once: %+v", i+1, said, lines.get(callID))
		}
	}
	if n := len(calls[1].quietResults()); n != 1 || len(calls[1].recordedToolResults()) != 0 {
		t.Errorf("the second call asked the model for a turn: %+v", calls[1].recordedToolResults())
	}
	o.Stop()
	if o.clips.ctx.Err() == nil {
		t.Error("the server stopped and its clips can still be made")
	}
	if cfg := maker.startCfg; cfg.Voice != "the-flows-voice" || len(cfg.Tools) != 0 {
		t.Errorf("the clips' session has voice %q and %d tools", cfg.Voice, len(cfg.Tools))
	}
	for _, said := range []string{"the tool's answer asks for the phase's own line", "the phase's own line is played from its clip"} {
		if n := logs.count(said); n != 1 {
			t.Errorf("%q logged %d times, want once: each call says which way it went", said, n)
		}
	}
}

func newLogger(b *syncBuffer) *slog.Logger { return slog.New(slog.NewTextHandler(b, nil)) }

// BenchmarkClipAudio is one chunk of a clip on its way to the leg.
func BenchmarkClipAudio(b *testing.B) {
	s, err := New(benchLeg{newFakeLeg(media.LawMu)}, newFakeModel(), provider.QwenProfile(), quietConfig())
	if err != nil {
		b.Fatal(err)
	}
	s.beginTurn(false, false)
	s.clipTurn = s.turnSeq
	s.noteBotWords(cutLine, true)
	event := provider.Event{Type: provider.EventTypeAudioDelta, Audio: toneBytes(qwenFrameBytes * 5)}
	s.handleModelEvent(event)
	b.ReportAllocs()
	for b.Loop() {
		s.handleModelEvent(event)
	}
}
