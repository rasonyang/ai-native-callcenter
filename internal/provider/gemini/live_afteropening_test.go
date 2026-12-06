// SPDX-License-Identifier: Apache-2.0

package gemini

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

// The opening of a flow that has tools: the line is asked for on a session set
// up WITHOUT the tools and the flow's instructions, which follow in a
// contextUpdate when the opening turn is over (Session.releaseContext). These scenarios build the session config the way
// the call does, from a seed flow's own runtime, and measure what the model does
// first, whether the line is said as written, and what the tools do afterwards.
//
// Sample sizes: AICC_LIVE_GEMINI_TOOLS_N (default 1) per flow and language.
// This file sorts before live_test.go's TestLiveZSummary on purpose.

func liveToolsN() int {
	var n int
	if _, err := fmt.Sscan(os.Getenv("AICC_LIVE_GEMINI_TOOLS_N"), &n); err == nil && n > 0 {
		return n
	}
	return 1
}

func liveSeedFlows(t *testing.T) (dir string, names []string) {
	t.Helper()
	dir = os.Getenv("AICC_LIVE_GEMINI_FLOWS")
	if dir == "" {
		dir = "../../seed/flows"
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no seed flows in %s: %v", dir, err)
	}
	sort.Strings(files)
	for _, f := range files {
		names = append(names, strings.TrimSuffix(filepath.Base(f), ".json"))
	}
	return dir, names
}

// liveFlowConfig is the session config the call builds from a seed flow.
func liveFlowConfig(t *testing.T, dir, name, language string) provider.SessionConfig {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	spec, err := flow.Load(data)
	if err != nil {
		t.Fatal(err)
	}
	engine := flow.NewEngine(spec, language, flow.SeedSlots("13800000000", spec.Entry, "95001", nil), slog.Default())
	runtime := flow.NewRuntime(engine, liveNoActions{}, flow.NewBackend(""), []string{"sales", "support"}, slog.Default())
	if name == "campaign_lead_followup" {
		runtime.Deny("transfer_to_agent", "take_message")
		runtime.OfferRecordLead(context.Background())
	}
	cfg := liveConfig(language, runtime.Instructions(), runtime.Announce(), runtime.Tools())
	cfg.Voice, cfg.Temperature = spec.Global.Voice, spec.Global.Temperature
	return cfg
}

// liveFirstAct waits for the first thing the model does on a fresh session: its
// first audio or its first tool call. toolCall says which; atMs is its time from
// the session being ready.
type liveFirst struct {
	ok, toolCall bool
	idx          int
	atMs         int64
	toolName     string
}

func liveFirstAct(lc *liveCall, timeout time.Duration) liveFirst {
	ready, okReady := lc.wait(0, liveSetupBudget, isType(provider.EventTypeSessionReady))
	if !okReady {
		return liveFirst{}
	}
	readyAt := lc.eventsFrom(ready)[0].at
	idx, ok := lc.wait(ready, timeout, func(e liveEvent) bool {
		return e.ev.Type == provider.EventTypeAudioDelta || e.ev.Type == provider.EventTypeToolCall || isFatal(e)
	})
	if !ok {
		return liveFirst{}
	}
	e := lc.eventsFrom(idx)[0]
	if isFatal(e) {
		return liveFirst{}
	}
	return liveFirst{ok: true, toolCall: e.ev.Type == provider.EventTypeToolCall, idx: idx,
		atMs: e.at.Sub(readyAt).Milliseconds(), toolName: e.ev.ToolName}
}

// Product-shaped openings of every seed flow, in both languages.
func TestLiveAfterOpeningEverySeedFlow(t *testing.T) {
	requireLive(t)
	dir, names := liveSeedFlows(t)
	n := liveToolsN()
	// AICC_LIVE_GEMINI_TOOLS_NOLINE drops the opening line, so the opening is the
	// cue and the tools are in the setup: what the model does first then.
	noLine := os.Getenv("AICC_LIVE_GEMINI_TOOLS_NOLINE") != ""
	only := os.Getenv("AICC_LIVE_GEMINI_TOOLS_ONLY") // flow:lang,flow:lang: a subset of the arms
	for _, name := range names {
		for _, language := range []string{"en", "zh"} {
			if only != "" && !strings.Contains(","+only+",", ","+name+":"+language+",") {
				continue
			}
			var said, firstTool, tools int
			var scores, delays []string
			for i := range n {
				tag := fmt.Sprintf("open-%s-%s-%d", name, language, i)
				cfg := liveFlowConfig(t, dir, name, language)
				if noLine {
					cfg.OpeningText = ""
				}
				tools = len(cfg.Tools)
				lc := liveOpen(t, tag, cfg)
				first := liveFirstAct(lc, 40*time.Second)
				if !first.ok {
					t.Errorf("%s: nothing came of the opening (%s)", tag, lc.seq(0, -1))
					lc.finish()
					continue
				}
				if first.toolCall {
					firstTool++
				}
				tr := lc.turn(0, "")
				score := liveSimilarity(cfg.OpeningText, tr.text)
				scores = append(scores, fmt.Sprintf("%.2f", score))
				delays = append(delays, fmt.Sprint(first.atMs))
				if !first.toolCall && (score >= 0.8 || noLine) {
					said++
				}
				t.Logf("%s: first act toolCall=%v %s after ready; line similarity %.2f; said %q; events: %s",
					tag, first.toolCall, first.toolName, score, tr.text, lc.seq(0, -1))
				// The tools are in place by the end of the opening.
				if !noLine && lc.logs.count("the instructions and tools were sent after the opening") != 1 {
					t.Errorf("%s: the tools were not sent exactly once after the opening", tag)
				}
				requireClean(t, lc)
				lc.finish()
			}
			t.Logf("OPENING %s/%s: line said as written %d/%d, first act a tool call %d/%d, tools=%d, similarity %v, firstActMs %v",
				name, language, said, n, firstTool, n, tools, scores, delays)
		}
	}
}

// liveApptResults are the shapes of the answer to appt_lookup the scenario tries.
var liveApptResults = []string{
	`{"ok":1,"found":0,"result":{"found":0}}`,
	`{"ok":1,"found":0,"hint":"No appointment on this number. Ask which device needs service and the visit address."}`,
	`{"ok":1,"found":1,"item":"washing machine","slot":"tomorrow 14:00-16:00","address":"12 Lake Road","appt_id":"AP1999","hint":"Announce the appointment and ask whether to confirm or reschedule."}`,
}

// field_service_appointment: after the line, does the model call appt_lookup on
// its own once the tools have arrived, and is the result answered with audio?
func TestLiveFieldServiceAfterTheOpening(t *testing.T) {
	requireLive(t)
	dir, _ := liveSeedFlows(t)
	n := liveToolsN()
	for _, language := range []string{"en", "zh"} {
		var said, own, spoke, called, answered, abandoned int
		for i := range n {
			tag := fmt.Sprintf("appt-%s-%d", language, i)
			cfg := liveFlowConfig(t, dir, "field_service_appointment", language)
			lc := liveOpen(t, tag, cfg)
			first := liveFirstAct(lc, 40*time.Second)
			if !first.ok || first.toolCall {
				t.Errorf("%s: the first act was not the line: %+v (%s)", tag, first, lc.seq(0, -1))
				lc.finish()
				continue
			}
			tr := lc.turn(0, "")
			if liveSimilarity(cfg.OpeningText, tr.text) >= 0.8 {
				said++
			}
			// Does the model call the tool by itself in the seconds after the line?
			idx, isOwn := lc.wait(tr.endIdx, 8*time.Second, isType(provider.EventTypeToolCall))
			how := "on its own"
			if isOwn {
				own++
			} else {
				how = "after the caller spoke"
				text := "Hello, I would like to check my appointment, please."
				voice := "Samantha"
				if language == "zh" {
					text, voice = "你好，我想查一下我的预约。", "Tingting"
				}
				lc.mark("caller#" + tag)
				lc.say(liveSpeech(t, voice, text))
				idx, isOwn = lc.wait(tr.endIdx, 40*time.Second, isType(provider.EventTypeToolCall))
				if !isOwn {
					// A reply with words instead of a call is a spoken turn.
					if _, ok := lc.wait(tr.endIdx, 1*time.Second, isType(provider.EventTypeAudioDelta)); ok {
						spoke++
					}
					t.Logf("%s: no tool call even after the caller spoke: %s", tag, lc.seq(0, -1))
					lc.finish()
					continue
				}
			}
			called++
			call := lc.eventsFrom(idx)[0].ev
			result := liveApptResults[i%len(liveApptResults)]
			// Every other session moves the phase as the call does: the new
			// phase's instructions go up just before the result.
			if i%2 == 1 {
				_ = lc.s.UpdateInstructions(cfg.Instructions + "\n\nCurrent phase: book. Ask which device needs service.")
			}
			from := lc.mark("result#" + tag)
			if err := lc.s.SendToolResult(call.ToolCallID, result); err != nil {
				t.Errorf("%s: result: %v", tag, err)
			}
			ans := lc.turn(from, "result#"+tag)
			fromAbandoned := lc.logs.count("turn abandoned")
			if ans.audioFrames > 0 {
				answered++
			}
			if fromAbandoned > 0 {
				abandoned++
			}
			t.Logf("RESULT %s: tool %s %s; result shape %d; answered with audio=%v end=%s abandonedTurns=%d said=%q; events: %s",
				tag, call.ToolName, how, i%len(liveApptResults), ans.audioFrames > 0, ans.end, fromAbandoned, ans.text, lc.seq(0, -1))
			requireClean(t, lc)
			lc.finish()
		}
		t.Logf("APPT %s: line said %d/%d; tool call on its own after the line %d/%d; called after the caller spoke instead %d; "+
			"answered with audio %d/%d; sessions with an abandoned turn %d", language, said, n, own, n, called-own, answered, called, abandoned)
	}
}

// A caller who speaks over the opening line: the line is cut, the tools arrive,
// and the request that needs one is answered with a call.
func TestLiveBargeInOnTheOpeningLine(t *testing.T) {
	requireLive(t)
	dir, _ := liveSeedFlows(t)
	n := liveToolsN()
	type ask struct{ voice, text string }
	asks := map[string]ask{
		"en": {"Samantha", "Wait. My repair order is R M A 1 2 3 4 5, please check its status."},
		"zh": {"Tingting", "等一下，我的维修单号是 R M A 1 2 3 4 5，请帮我查一下进度。"},
	}
	for _, language := range []string{"en", "zh"} {
		var cut, called, withdrawn int
		for i := range n {
			tag := fmt.Sprintf("barge-open-%s-%d", language, i)
			cfg := liveFlowConfig(t, dir, "mobile_support", language)
			lc := liveOpen(t, tag, cfg)
			first := liveFirstAct(lc, 40*time.Second)
			if !first.ok || first.toolCall {
				t.Errorf("%s: the first act was not the line: %+v", tag, first)
				lc.finish()
				continue
			}
			firstAudio := lc.eventsFrom(first.idx)[0].at
			time.Sleep(time.Until(firstAudio.Add(time.Second)))
			lc.say(liveSpeech(t, asks[language].voice, asks[language].text))
			cutIdx, isCut := lc.wait(first.idx, 15*time.Second, isType(provider.EventTypeInterrupted))
			if isCut {
				cut++
			}
			callIdx, isCall := lc.wait(first.idx, 60*time.Second, isType(provider.EventTypeToolCall))
			toolsAt := lc.logs.count("the instructions and tools were sent after the opening")
			if isCall {
				ev := lc.eventsFrom(callIdx)[0].ev
				if ev.ToolName == "repair_status" {
					called++
				}
				_ = lc.s.SendToolResult(ev.ToolCallID, `{"ok":1,"found":1,"status":"in repair","hint":"Tell the caller the repair is in progress."}`)
				lc.turn(callIdx+1, "")
			} else {
				withdrawn++
			}
			t.Logf("BARGEOPEN %s: cut=%v (%d) toolCall=%v toolsSent=%d; events: %s", tag, isCut, cutIdx, isCall, toolsAt, lc.seq(0, -1))
			requireClean(t, lc)
			lc.finish()
		}
		t.Logf("BARGEOPEN %s: opening cut %d/%d; a caller request answered with a repair_status call %d/%d", language, cut, n, called, n)
	}
}

// Instruction updates around the opening leave the tools alone, and a tool call
// later in the session still works, twice.
func TestLiveToolsSurviveUpdatesAroundTheOpening(t *testing.T) {
	requireLive(t)
	n := liveToolsN()
	const rule = " Greet the caller first and call no tool until the caller has given you an order number, " +
		"then call check_order_status with that number; never invent a number or a status."
	var first, second, answered int
	for i := range n {
		tag := fmt.Sprintf("tools-open-%d", i)
		persona := livePersona("en") + rule
		cfg := liveConfig("en", persona, "Thanks for calling Brightwave Appliances. How can I help you today?",
			[]provider.ToolSpec{liveOrderTool()})
		lc := liveOpen(t, tag, cfg)
		if _, ok := lc.wait(0, liveSetupBudget, isType(provider.EventTypeSessionReady)); !ok {
			t.Fatalf("%s: no SESSION_READY", tag)
		}
		// An update while the opening is in progress.
		if err := lc.s.UpdateInstructions(persona + " Call the caller a valued customer once."); err != nil {
			t.Fatalf("%s: update: %v", tag, err)
		}
		tr := lc.turn(0, "")
		if !tr.ended {
			t.Fatalf("%s: the opening did not end", tag)
		}
		ask := func(label, text string) *provider.Event {
			from := lc.mark(label + "#" + tag)
			if err := lc.s.SendUserText(text); err != nil {
				t.Fatalf("%s: %v", tag, err)
			}
			turn := lc.turn(from, label+"#"+tag)
			for k := range turn.calls {
				if turn.calls[k].ToolName == "check_order_status" {
					return &turn.calls[k]
				}
			}
			t.Logf("%s: %s: no call: %s", tag, label, lc.seq(from, -1))
			return nil
		}
		call := ask("first", "My order number is A1234. Where is my order?")
		if call == nil {
			lc.finish()
			continue
		}
		first++
		from := lc.mark("result#" + tag)
		_ = lc.s.SendToolResult(call.ToolCallID, `{"status":"shipped","arrives":"Friday"}`)
		ans := lc.turn(from, "result#"+tag)
		if ans.audioFrames > 0 && (containsFold(ans.text, "ship") || containsFold(ans.text, "friday")) {
			answered++
		}
		// An update after the opening and after a call, then a second call.
		if err := lc.s.UpdateInstructions(persona + " Keep every reply under two sentences."); err != nil {
			t.Fatalf("%s: update: %v", tag, err)
		}
		if call = ask("second", "Thanks. Another order, B5678: where is it?"); call != nil {
			second++
		}
		t.Logf("TOOLSOPEN %s: first call, answered, second call after an update: %v/%v/%v", tag, true, ans.audioFrames > 0, call != nil)
		requireClean(t, lc)
		lc.finish()
	}
	t.Logf("TOOLSOPEN: first call %d/%d; answered after the result %d/%d; second call after an update %d/%d", first, n, answered, n, second, n)
}
