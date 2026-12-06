// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/obs"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

//
// Issue #797, part B: the line of a non-terminal phase is asked for through
// sayPhaseLine, and the turn that was asked to say it is judged by its words
// (phase_line.go). One that did not say it is asked for once more.
//

const phaseLineText = "Our offer this week is two for one."

// phaseLineFlow starts in a phase with a line of its own that is not terminal;
// "welcome" moves into it on a slot tool, for the drive-level test.
const phaseLineFlow = `{
	"id": "phase-line-test",
	"specVersion": "v2",
	"initialNode": "welcome",
	"global": {
		"persona": "You answer the phone.",
		"alwaysAllowedTools": ["hangup"],
		"transitions": [{"on": "TOOL_RESULT", "tool": "hangup", "target": "finish"}]
	},
	"tools": {
		"note_name": {"kind": "slot", "slot": "name", "description": "record the caller's name"}
	},
	"nodes": {
		"welcome": {"instruction": "Greet the caller.", "tools": ["note_name"],
			"transitions": [{"on": "TOOL_RESULT", "tool": "note_name", "target": "offer"}]},
		"offer": {
			"instruction": "Ask whether the caller is interested.",
			"announce": {"en": "Our offer this week is two for one.", "zh": "本周的优惠是买二送一。"},
			"tools": []
		},
		"finish": {"instruction": "Say goodbye.", "announce": {"en": "Goodbye.", "zh": "再见。"},
			"tools": [], "isTerminal": true}
	}
}`

// lineRig is a session over the fakes with the call's orchestrator, runtime
// and actions, in the phase "offer", but no drive loop: the test hands the
// loop's events to the phase line's handlers, as drive does.
type lineRig struct {
	*talkRig
	o       *Orchestrator
	runtime *flow.Runtime
	actions *callActions
	log     *slog.Logger
}

// newLineRig starts at "offer" (the flow's initial node is changed for the
// rig), so the phase's line is the current one.
func newLineRig(t *testing.T, profile provider.Profile) *lineRig {
	t.Helper()
	r := newTalkRig(t, profile, talkConfig(), talkTools...)
	o := testOrchestrator(t, &fakeSwitch{})
	o.cfg.Profile = profile
	spec, err := flow.Load([]byte(strings.Replace(phaseLineFlow, `"initialNode": "welcome"`,
		`"initialNode": "offer"`, 1)))
	if err != nil {
		t.Fatalf("load flow: %v", err)
	}
	log := slog.New(slog.NewTextHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	engine := flow.NewEngine(spec, "en", nil, log)
	actions := &callActions{orchestrator: o, session: r.session, log: log, callerChannel: "chan-9"}
	runtime := flow.NewRuntime(engine, actions, flow.NewBackend(""), nil, log)
	return &lineRig{talkRig: r, o: o, runtime: runtime, actions: actions, log: log}
}

func (r *lineRig) ask(t *testing.T) {
	t.Helper()
	if !r.o.sayPhaseLine(r.session, r.runtime, r.actions, r.log) {
		t.Fatal("the phase's line was not asked for")
	}
}

// lineTurn is one response that says (or does not say) the line: a spoken-line
// turn as a provider starts one.
func lineTurn(deltas []string, chunks int, seed int, isAskedAgain bool) []provider.Event {
	events := talkTurn(deltas, chunks, seed)
	events[0].IsSpokenLine, events[0].IsLineAskedAgain = true, isAskedAgain
	return events
}

// judge hands a TURN_DONE to the watch, as drive does.
func (r *lineRig) judge(done Event, madeToolCall bool) {
	r.o.onPhaseLineTurnDone(done, madeToolCall, r.session, r.runtime, r.actions, r.log)
}

// heard hands a PLAYBACK_DONE to the watch.
func (r *lineRig) heard(done Event) {
	r.o.onPhaseLinePlaybackDone(done, r.session, r.runtime, r.actions, r.log)
}

func phaseLineCounts(t *testing.T, name string) map[string]int64 {
	t.Helper()
	return outcomeCounts(t, "aicc_bot_phase_line_total", name)
}

// A line whose turn says it is not asked for again, and counts SAID. A turn
// with no transcript counts as said when it played.
func TestAPhaseLineThatWasSaidIsNotAskedAgain(t *testing.T) {
	t.Parallel()
	for name, script := range map[string][]provider.Event{
		"as written":                 lineTurn([]string{"Our offer this week ", "is two for one."}, 4, 1, false),
		"as best the engine said it": lineTurn([]string{"our offer this week is 2 for one"}, 4, 1, false),
		"with no transcript":         lineTurn(nil, 4, 1, false),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newLineRig(t, talkProfile(provider.OpenAIProfile(), false))
			r.ask(t)
			r.send(script...)
			done := r.turnDone(t, 1)
			if !done.isPhaseLine {
				t.Fatal("the line's turn was not taken for the line's")
			}
			r.judge(done, false)
			r.heard(r.playbackDone(t, 1))
			if lines := r.model.spokenLines(); len(lines) != 1 || lines[0] != phaseLineText {
				t.Errorf("spoken lines = %q, want the one ask", lines)
			}
			if got := phaseLineCounts(t, r.name); got[obs.PhaseLineSaid] != 1 || len(got) != 1 {
				t.Errorf("counts = %v, want one SAID", got)
			}
			if _, _, _, isActive := r.actions.phaseLine.current(); isActive {
				t.Error("the watch is still on")
			}
		})
	}
}

// A line that was not said, with audio the caller is hearing, is asked for once
// more when that audio has played, with the same text, as a phase line again;
// the second turn that says it counts SAID_AGAIN.
func TestAPhaseLineThatWasNotSaidIsAskedOnceMoreAfterItsPlayback(t *testing.T) {
	t.Parallel()
	r := newLineRig(t, talkProfile(provider.OpenAIProfile(), false))
	r.ask(t)
	r.send(lineTurn([]string{"Sure, one moment please."}, 4, 1, false)...)
	done := r.turnDone(t, 1)
	r.judge(done, false)
	if lines := r.model.spokenLines(); len(lines) != 1 {
		t.Fatalf("spoken lines = %q: asked again before the caller heard the turn", lines)
	}
	r.heard(r.playbackDone(t, 1))
	lines := r.model.spokenLines()
	if len(lines) != 2 || lines[1] != phaseLineText {
		t.Fatalf("spoken lines = %q, want the line once more", lines)
	}
	if closing := r.model.spokenLinesClosing(); closing[0] || closing[1] {
		t.Errorf("closing flags = %v, want a line that does not end the call", closing)
	}

	// The turn that answers the ask is the line's again, and says it.
	r.send(lineTurn([]string{"Our offer this week is two for one."}, 4, 20, false)...)
	again := r.turnDone(t, 2)
	if !again.isPhaseLine {
		t.Fatal("the line asked for again was not taken for the line's turn")
	}
	r.judge(again, false)
	r.heard(r.playbackDone(t, 2))
	if lines := r.model.spokenLines(); len(lines) != 2 {
		t.Errorf("spoken lines = %q, want no third ask", lines)
	}
	if got := phaseLineCounts(t, r.name); got[obs.PhaseLineAskedAgain] != 1 || got[obs.PhaseLineSaidAgain] != 1 || len(got) != 2 {
		t.Errorf("counts = %v, want one ASKED_AGAIN and one SAID_AGAIN", got)
	}
}

// A turn that played nothing leaves nobody anything to hear first: the line is
// asked for at once.
func TestAPhaseLineTurnThatPlayedNothingIsAskedAtOnce(t *testing.T) {
	t.Parallel()
	for name, script := range map[string][]provider.Event{
		"other words, no audio": lineTurn([]string{"Sure."}, 0, 1, false),
		"no words, no audio":    lineTurn(nil, 0, 1, false),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newLineRig(t, talkProfile(provider.OpenAIProfile(), false))
			r.ask(t)
			r.send(script...)
			r.judge(r.turnDone(t, 1), false)
			if lines := r.model.spokenLines(); len(lines) != 2 || lines[1] != phaseLineText {
				t.Errorf("spoken lines = %q, want the line once more at once", lines)
			}
		})
	}
}

// A line dropped by the leak guard (a turn that read its direction aloud and
// played nothing) is a turn that played nothing: asked for at once, and the
// direction's words are in none of what the watch judges.
func TestAPhaseLineTurnDroppedForADirectionIsAskedAtOnce(t *testing.T) {
	t.Parallel()
	r := newLineRig(t, talkProfile(provider.QwenProfile(), true))
	r.ask(t)
	r.send(lineTurn([]string{"这一轮只做一件事，", "不要调用任何工具。", "Our offer"}, 4, 1, false)...)
	done := r.turnDone(t, 1)
	if !done.IsDropped || !done.isPhaseLine {
		t.Fatalf("TURN_DONE dropped %v, phase line %v; want the dropped line turn", done.IsDropped, done.isPhaseLine)
	}
	r.judge(done, false)
	if lines := r.model.spokenLines(); len(lines) != 2 || lines[1] != phaseLineText {
		t.Errorf("spoken lines = %q, want the line once more", lines)
	}
}

// A second turn that does not say the line is logged at WARN with the node, and
// nothing more is asked.
func TestASecondMissOfThePhaseLineIsLoggedAndNothingMoreIsAsked(t *testing.T) {
	t.Parallel()
	r := newLineRig(t, talkProfile(provider.OpenAIProfile(), false))
	r.ask(t)
	r.send(lineTurn([]string{"Sure."}, 0, 1, false)...)
	r.judge(r.turnDone(t, 1), false)
	r.send(lineTurn([]string{"Okay, anything else?"}, 4, 9, false)...)
	r.judge(r.turnDone(t, 2), false)
	r.heard(r.playbackDone(t, 2))
	if lines := r.model.spokenLines(); len(lines) != 2 {
		t.Errorf("spoken lines = %q, want two asks and no third", lines)
	}
	if n := r.logs.count("the phase line was not said"); n != 1 || !strings.Contains(r.logs.String(), "node=offer") {
		t.Errorf("%d WARN lines for the second miss, want one naming the node:\n%s", n, r.logs.String())
	}
	if got := phaseLineCounts(t, r.name); got[obs.PhaseLineNotSaid] != 1 || got[obs.PhaseLineAskedAgain] != 1 || len(got) != 2 {
		t.Errorf("counts = %v, want one ASKED_AGAIN and one NOT_SAID", got)
	}
}

// When the provider asks for the line again itself after a turn that called a
// tool and said nothing (W-Q10), the watch follows that turn and asks nothing
// on top of it. The order is the Realtime client's: the line turn's call is
// withheld (no TOOL_CALL), the second ask is in flight before the first turn's
// end is reported, and that end carries IsLineAskedAgain. A miss on the second
// turn is the last: NOT_SAID, judged only when that turn ends.
func TestTheProvidersOwnSecondAskOfThePhaseLineIsFollowedNotDoubled(t *testing.T) {
	t.Parallel()
	for name, isSaid := range map[string]bool{"said": true, "missed": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newLineRig(t, talkProfile(provider.OpenAIProfile(), false))
			r.ask(t)
			r.send(
				provider.Event{Type: provider.EventTypeResponseStarted, IsSpokenLine: true},
				provider.Event{Type: provider.EventTypeResponseDone, IsLineAskedAgain: true})
			first := r.turnDone(t, 1)
			if !first.isPhaseLine || !first.isLineReasked || first.HasAudio {
				t.Fatalf("first TURN_DONE = %+v, want the line's turn, flagged, with no audio", first)
			}
			r.judge(first, false)
			if lines := r.model.spokenLines(); len(lines) != 1 {
				t.Fatalf("spoken lines = %q: the session asked on top of the provider's second ask", lines)
			}
			if got := phaseLineCounts(t, r.name); len(got) != 0 {
				t.Errorf("counts = %v after the first end, want none", got)
			}

			words := "Our offer this week is two for one."
			if !isSaid {
				words = "Okay, anything else?"
			}
			r.send(lineTurn([]string{words}, 4, 1, true)...)
			second := r.turnDone(t, 2)
			if !second.isPhaseLine || second.isLineReasked {
				t.Fatalf("second TURN_DONE = %+v, want the followed line turn, not flagged", second)
			}
			r.judge(second, false)
			r.heard(r.playbackDone(t, 2))
			if lines := r.model.spokenLines(); len(lines) != 1 {
				t.Errorf("spoken lines = %q, want only the first ask", lines)
			}
			got := phaseLineCounts(t, r.name)
			if isSaid && (got[obs.PhaseLineSaidAgain] != 1 || len(got) != 1) {
				t.Errorf("counts = %v, want one SAID_AGAIN", got)
			}
			if !isSaid {
				if got[obs.PhaseLineNotSaid] != 1 || len(got) != 1 {
					t.Errorf("counts = %v, want one NOT_SAID", got)
				}
				if n := r.logs.count("the phase line was not said"); n != 1 {
					t.Errorf("%d WARN lines, want one:\n%s", n, r.logs.String())
				}
			}
		})
	}
}

// The turn the session takes for the line is the first spoken-line turn after
// the ask, and a turn of any other kind is not one.
func TestTheSessionTakesTheFirstSpokenLineTurnAfterTheAskForThePhaseLine(t *testing.T) {
	t.Parallel()
	r := newLineRig(t, talkProfile(provider.OpenAIProfile(), false))
	r.ask(t)
	// A reply that began first, while the ask was on its way, is not the line.
	r.send(talkTurn([]string{"Sure."}, 1, 1)...)
	if r.turnDone(t, 1).isPhaseLine {
		t.Error("a turn that was not a spoken line was taken for the line's")
	}
	r.send(lineTurn([]string{"Our offer this week is two for one."}, 2, 5, false)...)
	if !r.turnDone(t, 2).isPhaseLine {
		t.Error("the spoken-line turn was not taken for the line's")
	}
	// Nothing owed any more: the next spoken line is not the phase line's.
	r.send(lineTurn([]string{"Anything else?"}, 2, 9, false)...)
	if r.turnDone(t, 3).isPhaseLine {
		t.Error("a later spoken line was taken for the phase line's")
	}
}

// A closing line asked for takes the phase line still owed.
func TestAClosingLineTakesThePhaseLineStillOwed(t *testing.T) {
	t.Parallel()
	r := newLineRig(t, talkProfile(provider.OpenAIProfile(), false))
	r.ask(t)
	if err := r.session.Speak("Goodbye.", true); err != nil {
		t.Fatal(err)
	}
	r.send(lineTurn([]string{"Goodbye."}, 2, 5, false)...)
	if r.turnDone(t, 1).isPhaseLine {
		t.Error("a closing line was taken for the phase line's")
	}
}

// What the watch leaves alone: a line the caller cut or spoke over, one the
// flow has left, an armed ending, a sealed session, a caller who acted, a floor
// that moved on. None of them is asked for again.
func TestAPhaseLineNotSaidIsNotAskedAgainWhenThereIsReasonNotTo(t *testing.T) {
	t.Parallel()
	notSaid := func(r *lineRig, turn int) Event {
		return Event{Type: EventTypeTurnDone, Turn: turn, HasAudio: true, isPhaseLine: true,
			soFar: responseSoFar{text: "Sure, one moment."}}
	}
	for _, tc := range []struct {
		name    string
		outcome string
		run     func(t *testing.T, r *lineRig)
	}{
		{"the caller cut the turn", obs.PhaseLineCut, func(t *testing.T, r *lineRig) {
			done := notSaid(r, 1)
			done.IsInterrupted = true
			r.judge(done, false)
		}},
		{"the caller spoke while it was made", obs.PhaseLineCut, func(t *testing.T, r *lineRig) {
			done := notSaid(r, 1)
			done.isCallerActed = true
			r.judge(done, false)
		}},
		{"the flow left the phase", obs.PhaseLineSkipped, func(t *testing.T, r *lineRig) {
			r.actions.phaseLine.asked("another-phase", phaseLineText)
			r.judge(notSaid(r, 1), false)
		}},
		{"an ending is armed", obs.PhaseLineSkipped, func(t *testing.T, r *lineRig) {
			r.actions.arm(context.Background(), func() {})
			r.judge(notSaid(r, 1), false)
		}},
		{"the session is sealed", obs.PhaseLineSkipped, func(t *testing.T, r *lineRig) {
			r.session.sealAfter(0)
			r.judge(notSaid(r, 1), false)
		}},
		{"the call ended in the meantime", obs.PhaseLineSkipped, func(t *testing.T, r *lineRig) {
			r.session.Close(context.Background())
			r.judge(notSaid(r, 1), false)
		}},
		{"the caller spoke before the turn was heard", obs.PhaseLineCut, func(t *testing.T, r *lineRig) {
			r.judge(notSaid(r, 1), false)
			r.o.onPhaseLineCallerActed(r.actions, r.log)
			r.heard(Event{Type: EventTypePlaybackDone, Turn: 1, HasAudio: true, isPhaseLine: true})
		}},
		{"another turn ended before it was heard", obs.PhaseLineSkipped, func(t *testing.T, r *lineRig) {
			r.judge(notSaid(r, 1), false)
			r.o.onPhaseLineOtherTurnDone(r.actions, r.log)
			r.heard(Event{Type: EventTypePlaybackDone, Turn: 1, HasAudio: true, isPhaseLine: true})
		}},
		{"a turn is being made when it is heard", obs.PhaseLineSkipped, func(t *testing.T, r *lineRig) {
			r.judge(notSaid(r, 1), false)
			r.send(provider.Event{Type: provider.EventTypeResponseStarted})
			awaitTalk(t, "the turn to start", r.session.isTurnGenerating)
			r.heard(Event{Type: EventTypePlaybackDone, Turn: 1, HasAudio: true, isPhaseLine: true})
		}},
		{"the playback is of another turn", "", func(t *testing.T, r *lineRig) {
			r.judge(notSaid(r, 1), false)
			r.heard(Event{Type: EventTypePlaybackDone, Turn: 7, HasAudio: true, isPhaseLine: true})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newLineRig(t, talkProfile(provider.OpenAIProfile(), false))
			r.ask(t)
			tc.run(t, r)
			if lines := r.model.spokenLines(); len(lines) != 1 {
				t.Errorf("spoken lines = %q, want only the first ask", lines)
			}
			got := phaseLineCounts(t, r.name)
			switch {
			case tc.outcome == "" && len(got) != 0:
				t.Errorf("counts = %v, want none", got)
			case tc.outcome != "" && (got[tc.outcome] != 1 || len(got) != 1):
				t.Errorf("counts = %v, want one %s", got, tc.outcome)
			}
		})
	}
}

// The judge is the opening's: the opening's verdicts are what they were.
func TestTheLineJudgeIsTheOpeningsRule(t *testing.T) {
	for _, tc := range []struct {
		line, words string
		isCut       bool
	}{
		{phaseLineText, "Our offer this week is two for one.", false},
		{phaseLineText, "Sure, one moment please.", false},
		{phaseLineText, "", false},
		{"您好，这里是诺瓦网，请问您需要吗？", "您好，这里是诺瓦网，请问您需要吗？", false},
		{"您好，这里是诺瓦网，请问您需要吗？", "请问您需要吗？", false},
		{"您好，这里是诺瓦网，请问您需要吗？", "您好，能听到我说话吗？", false},
	} {
		if got, want := judgeLineWords(tc.line, tc.words, tc.isCut), judgeOpeningWords(tc.line, tc.words, tc.isCut); got != want {
			t.Errorf("judgeLineWords(%q, %q) = %v, judgeOpeningWords says %v", tc.line, tc.words, got, want)
		}
	}
}

// Through drive: a slot tool moves the call into the phase, the line is asked
// for, the model says something else, and the line is asked for once more
// after the caller has heard that.
func TestDriveAsksForAPhaseLineThatWasNotSaidOnce(t *testing.T) {
	h := startToolPathFull(t, provider.OpenAIProfile(), "en", phaseLineFlow, "", nil, &syncBuffer{})
	h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	h.model.events <- provider.Event{Type: provider.EventTypeToolCall, ToolCallID: "fc_1",
		ToolName: "note_name", ToolArgs: `{"value":"Ann"}`}
	h.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
	waitFor(t, "the phase's line to be asked for", func() bool { return len(h.model.spokenLines()) == 1 })

	for _, e := range lineTurn([]string{"Sure, one moment please."}, 3, 1, false) {
		h.model.events <- e
	}
	waitFor(t, "the line to be asked for once more", func() bool { return len(h.model.spokenLines()) == 2 })
	if lines := h.model.spokenLines(); lines[0] != phaseLineText || lines[1] != phaseLineText {
		t.Errorf("spoken lines = %q, want the same line twice", lines)
	}
	for _, e := range lineTurn([]string{"Our offer this week is two for one."}, 3, 9, false) {
		h.model.events <- e
	}
	time.Sleep(300 * time.Millisecond)
	if lines := h.model.spokenLines(); len(lines) != 2 {
		t.Errorf("spoken lines = %q, want no third ask", lines)
	}
}

// Through drive, in the Realtime client's order: a slot tool moves the call into
// the phase, the line is asked for, its turn ends flagged as asked again by the
// provider, and the session sends nothing of its own; the provider's turn that
// does not say the line ends the watch.
func TestDriveFollowsTheProvidersSecondAskOfAPhaseLine(t *testing.T) {
	sink := &syncBuffer{}
	h := startToolPathFull(t, provider.OpenAIProfile(), "en", phaseLineFlow, "", nil, sink)
	h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	h.model.events <- provider.Event{Type: provider.EventTypeToolCall, ToolCallID: "fc_1",
		ToolName: "note_name", ToolArgs: `{"value":"Ann"}`}
	h.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
	waitFor(t, "the phase's line to be asked for", func() bool { return len(h.model.spokenLines()) == 1 })

	h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted, IsSpokenLine: true}
	h.model.events <- provider.Event{Type: provider.EventTypeResponseDone, IsLineAskedAgain: true}
	for _, e := range lineTurn([]string{"Okay, anything else?"}, 3, 1, true) {
		h.model.events <- e
	}
	waitFor(t, "the second turn to be heard", func() bool {
		return strings.Contains(sink.String(), "the phase line was not said")
	})
	if lines := h.model.spokenLines(); len(lines) != 1 {
		t.Errorf("spoken lines = %q, want only the first ask", lines)
	}
}

// F2: SAID is counted when the caller has heard the turn, not at its end.
func TestAPhaseLineSaidIsCountedOnceTheCallerHeardIt(t *testing.T) {
	t.Parallel()
	r := newLineRig(t, talkProfile(provider.OpenAIProfile(), false))
	r.ask(t)
	r.send(lineTurn([]string{phaseLineText}, 4, 1, false)...)
	r.judge(r.turnDone(t, 1), false)
	if got := phaseLineCounts(t, r.name); len(got) != 0 {
		t.Fatalf("counts = %v before the caller heard the turn, want none", got)
	}
	r.heard(r.playbackDone(t, 1))
	if got := phaseLineCounts(t, r.name); got[obs.PhaseLineSaid] != 1 || len(got) != 1 {
		t.Errorf("counts = %v, want one SAID", got)
	}
}

// A caller who cuts the turn's tail, speaks or presses a key after its end and
// before it was heard out makes it CUT and nothing else; so does one who did so
// while it was generated (the interrupted TURN_DONE).
func TestAPhaseLineCutBeforeItWasHeardOutIsCutNotSaid(t *testing.T) {
	t.Parallel()
	r := newLineRig(t, talkProfile(provider.OpenAIProfile(), false))
	r.ask(t)
	r.send(lineTurn([]string{phaseLineText}, 4, 1, false)...)
	r.judge(r.turnDone(t, 1), false)
	r.o.onPhaseLineCallerActed(r.actions, r.log) // BARGE_IN, CALLER_SPEECH or a key
	r.heard(Event{Type: EventTypePlaybackDone, Turn: 1, HasAudio: true, isPhaseLine: true})
	if got := phaseLineCounts(t, r.name); got[obs.PhaseLineCut] != 1 || len(got) != 1 {
		t.Errorf("counts = %v, want one CUT and no SAID", got)
	}
	if lines := r.model.spokenLines(); len(lines) != 1 {
		t.Errorf("spoken lines = %q, want only the first ask", lines)
	}
}

// A said turn that played nothing has nothing to hear: counted at its end.
func TestAPhaseLineSaidWithNoAudioIsCountedAtOnce(t *testing.T) {
	t.Parallel()
	r := newLineRig(t, talkProfile(provider.OpenAIProfile(), false))
	r.ask(t)
	r.judge(Event{Type: EventTypeTurnDone, Turn: 1, isPhaseLine: true,
		soFar: responseSoFar{text: phaseLineText}}, false)
	if got := phaseLineCounts(t, r.name); got[obs.PhaseLineSaid] != 1 || len(got) != 1 {
		t.Errorf("counts = %v, want one SAID", got)
	}
}

// F1, the live sequence: the flow's line says "已经为您登记", the model made no
// take_message call, and the claim watch must not judge the flow's own words.
// With other words in the turn, the model's claim is judged as before.
func TestTheFlowsPhaseLineIsNotJudgedAsTheModelsClaim(t *testing.T) {
	const zhLine = "好的，已经为您登记在今晚升级。升级生效的时候，您放心就好。"
	flowJSON := strings.Replace(phaseLineFlow, `"alwaysAllowedTools": ["hangup"]`,
		`"alwaysAllowedTools": ["hangup", "take_message"]`, 1)
	flowJSON = strings.Replace(flowJSON, "本周的优惠是买二送一。", zhLine, 1)
	for _, tc := range []struct {
		name, words string
		isClaimed   bool
	}{
		{"the line as written", zhLine, false},
		{"other words that claim", "好的，我已经为您登记好了，您放心。", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sink := &syncBuffer{}
			profile := talkProfile(provider.OpenAIProfile(), false)
			h := startToolPathFull(t, profile, "zh", flowJSON, "", nil, sink)
			h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
			h.model.events <- provider.Event{Type: provider.EventTypeToolCall, ToolCallID: "fc_1",
				ToolName: "note_name", ToolArgs: `{"value":"Ann"}`}
			h.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
			waitFor(t, "the phase's line to be asked for", func() bool { return len(h.model.spokenLines()) == 1 })
			// The turn that answers the tool's result is made first and says
			// nothing (the line pre-empts it); the line's turn is then not a reply
			// to a result, as the claim watch counts, and its words are judged.
			h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
			h.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
			for _, e := range lineTurn([]string{tc.words}, 3, 1, false) {
				h.model.events <- e
			}
			if tc.isClaimed {
				waitFor(t, "the claim to be judged", func() bool {
					return sink.count("the bot claimed an action no tool call backs") == 1
				})
				return
			}
			waitFor(t, "the line's outcome", func() bool {
				return phaseLineCounts(t, profile.Name)[obs.PhaseLineSaid] == 1
			})
			settle()
			if n := sink.count("the bot claimed an action"); n != 0 {
				t.Errorf("the flow's line was judged as a claim:\n%s", sink.String())
			}
			if n := sink.count("asked the bot to act on a claim"); n != 0 {
				t.Errorf("a claim cue was sent:\n%s", sink.String())
			}
			if got := h.model.recordedUserText(); len(got) != 0 {
				t.Errorf("texts sent to the model: %q", got)
			}
			if n := sink.count("the words of the phase's line turn are the flow's line"); n != 1 {
				t.Errorf("%d INFO lines for the exemption, want one:\n%s", n, sink.String())
			}
		})
	}
}
