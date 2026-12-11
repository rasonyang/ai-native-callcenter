// SPDX-License-Identifier: Apache-2.0

package provider

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/media"
)

// This measures, against the real provider, a phase's line asked for after a
// tool has moved the call into a phase the conversation goes on from (#351).
// It costs money, so it is skipped unless AICC_LIVE_PROVIDER_TEST and the
// profile's key are set.
//
// Live call 01a17c7d-b4d4-7870-883e-b82a9553f3c6 (2026-10-27, qwen): an
// outbound flow's entry phase recorded the caller's agreement with a slot tool
// and moved to a phase the conversation goes on from, whose announce was a
// fixed line and whose instruction said that any reply, agreement included,
// means hangup. The line's turn called hangup, the client kept the call back
// (onLineCall), and the caller heard nine seconds of silence until they spoke.
//
// testdata/line_after_move_flow.json is a flow of that shape in the NovaNet
// Broadband world, in both languages: a speed-upgrade call whose entry phase
// has four slot tools, one of which (confirm_upgrade) moves the call to a
// phase whose line confirms the booking and whose instruction says what to
// call on the caller's next words. testdata/line_after_move.json is that flow
// as flow.Runtime renders it (the entry phase's standing instructions, opening
// line and tools, the slot tool's output on the caller's agreement, its hint
// the new phase's instruction, and the new phase's instructions and line),
// written by flow.TestRenderLineAfterMoveSession. How often it draws the
// defect on main is in qwen-findings W-Q10. testdata/q_agree_zh.pcm ("好的。",
// macOS say, voice Tingting) and testdata/q_agree_en.pcm ("Okay, sure.", voice
// Samantha) are the caller, 16 kHz mono PCM16.
//
// One session per run, driven as the orchestrator drives a call: the caller
// agrees; on the slot tool's call the instructions are re-pinned and the
// result is sent; when that response ends the line is asked for (SpeakText,
// not closing, as closeToolBatch does). The caller answers the line 4 s after
// the last line turn ends, with the same agreement, and the phase's
// instruction says that reply is a hangup. A line turn must hand out no call
// and must say the line; what the client did is read from its log. A run in
// which the turn the result asked for calls a tool before the line pre-empts
// it is counted apart and not measured: the orchestrator would run that call
// and leave the phase.
//
// That turn is the one #357 is about: the client has decided to cancel it for
// the line, and a call it finishes before the cancel lands is held back and
// taken out of the conversation (onCancelledCall), never handed out. A run
// where it is handed out counts as a failure (early), and the calls held back
// are counted from the client's log (heldBack).
//
// Two arms, chosen by AICC_LIVE_LINE_ARM (#797, item 3):
//
//   - ordinary (the default): the result is sent at the call and asks for its
//     own turn, which the line then cancels, as above. It is how the
//     orchestrator answers on a profile that cannot answer ahead of the line.
//   - quiet: the result waits for the moving response's end and goes without
//     a turn (SendToolResultQuietly), then the line is asked for, its
//     direction in the conversation as a caller message (lineRequestLocked).
//     It is how the orchestrator answers on qwen since #797 item 3
//     (closeToolBatch). The arm fails if a turn other than the line's plays
//     audio or words between the move and the line, or if the provider reports
//     an error after the move: the case it measures is a request qwen accepts
//     and a line with nothing ahead of it.
//   - both: the ordinary arm, then the quiet one, each its own subtest.
//
// Each run logs, per arm, the turns made between the move and the line's
// (result turns), their audio and words, and the provider's errors after the
// move; the RESULT line sums them.
//
//	AICC_LIVE_PROVIDER_TEST=1 AICC_LIVE_RUNS=10 go test -count=1 -run 'LiveQwenLineAfterMove/zh' -v ./internal/provider/
//	AICC_LIVE_PROVIDER_TEST=1 AICC_LIVE_LINE_ARM=both AICC_LIVE_RUNS=3 go test -count=1 -run 'LiveQwenLineAfterMove/zh' -v ./internal/provider/
//
// AICC_LIVE_RUNS (default 3) is how many sessions each language opens per arm.
// AICC_LIVE_LINE_FIXTURE names another file of the same shape in place of
// testdata/line_after_move.json: a deployment's own flow rendered the same
// way (flow.TestRenderLineAfterMoveSession), which stays on the machine that
// measures it. A language it lacks is skipped.
func TestLiveQwenLineAfterMove(t *testing.T) {
	for _, language := range []string{"zh", "en"} {
		t.Run(language, func(t *testing.T) { runLineAfterMove(t, liveProfile(QwenProfile()), language) })
	}
}

// lineAfterMoveSession is one language of testdata/line_after_move.json.
type lineAfterMoveSession struct {
	Instructions      string     `json:"instructions"`
	Opening           string     `json:"opening"`
	Tools             []ToolSpec `json:"tools"`
	Temperature       *float64   `json:"temperature,omitempty"`
	AgreeTool         string     `json:"agreeTool"`
	AgreeOutput       string     `json:"agreeOutput"`
	PhaseInstructions string     `json:"phaseInstructions"`
	PhaseLine         string     `json:"phaseLine"`
}

// lineAfterMoveRun is what one session did.
type lineAfterMoveRun struct {
	isMoved     bool          // the model called the slot tool on the agreement
	lineTurns   int           // turns started as a spoken line
	lineAudio   int           // audio bytes of those turns
	lineAfter   time.Duration // from asking for the line to its first audio
	lineText    string        // their transcript
	handedOut   []string      // calls handed out in a line's turn
	isReplied   bool          // the caller answered the line
	isHungUp    bool          // the model called hangup on that answer
	keptBack    int           // calls a line's turn made that the client kept back
	heldBack    int           // calls of a turn the client had cancelled, kept back
	askedAgain  int           // lines the client asked for again
	givenUp     int           // lines asked again whose turn called a tool too
	takenOut    int           // directions of a line asked again taken back out
	echoes      int           // conversation.item.deleted the provider sent, any item
	otherTools  []string      // calls in no line's turn other than the expected two
	beforeLine  []string      // calls handed out after the move and before any line turn
	replyText   string        // what the model said after the caller's answer
	isLineSaid  bool
	firstSilent bool // the first line turn carried no audio
	// resultTurns are the turns started after the move and before the first
	// line turn: the result's own turn on the ordinary arm, which the line
	// cancels; nothing asks for one on the quiet arm. resultAudio and
	// resultText are what they handed out.
	resultTurns int
	resultAudio int
	resultText  string
	// errors are the provider's errors after the move, notMade those that
	// refused a request for a turn (Event.IsResponseNotMade), lineRetried the
	// lines the client asked again for want of a caller message (#798).
	errors      []string
	notMade     int
	lineRetried int
}

// lineAfterMoveArm is one way the move's result is answered ahead of the line.
type lineAfterMoveArm struct {
	name    string
	isQuiet bool
}

// lineAfterMoveArms are the arms AICC_LIVE_LINE_ARM names: ordinary (the
// default), quiet, or both.
func lineAfterMoveArms(t *testing.T) []lineAfterMoveArm {
	t.Helper()
	ordinary := lineAfterMoveArm{name: "ordinary"}
	quiet := lineAfterMoveArm{name: "quiet", isQuiet: true}
	switch v := os.Getenv("AICC_LIVE_LINE_ARM"); v {
	case "", "ordinary":
		return []lineAfterMoveArm{ordinary}
	case "quiet":
		return []lineAfterMoveArm{quiet}
	case "both":
		return []lineAfterMoveArm{ordinary, quiet}
	default:
		t.Fatalf("AICC_LIVE_LINE_ARM=%q: want ordinary, quiet or both", v)
		return nil
	}
}

func runLineAfterMove(t *testing.T, profile Profile, language string) {
	runLineAfterMoveWith(t, profile, language, "")
}

// runLineAfterMoveWith is runLineAfterMove with the phase's line replaced when
// line is not empty.
func runLineAfterMoveWith(t *testing.T, profile Profile, language, line string) {
	requireLive(t, profile)
	runs := 3
	if v, err := strconv.Atoi(os.Getenv("AICC_LIVE_RUNS")); err == nil && v > 0 {
		runs = v
	}
	path := "testdata/line_after_move.json"
	if other := os.Getenv("AICC_LIVE_LINE_FIXTURE"); other != "" {
		path = other
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var fixtures map[string]lineAfterMoveSession
	if err := json.Unmarshal(data, &fixtures); err != nil {
		t.Fatal(err)
	}
	fx, ok := fixtures[language]
	if !ok {
		t.Skipf("%s has no %s session", path, language)
	}
	if line != "" {
		fx.PhaseLine = line
	}
	input, output := profile.FormatsFor(media.LawMu)
	agree := readMidClip(t, input, "q_agree_"+language)
	cfg := SessionConfig{
		Instructions: fx.Instructions,
		OpeningText:  fx.Opening,
		Language:     language,
		Turn:         DefaultTurnDetection(),
		InputFormat:  input,
		OutputFormat: output,
		Tools:        fx.Tools,
		Temperature:  fx.Temperature,
	}
	for _, arm := range lineAfterMoveArms(t) {
		t.Run(arm.name, func(t *testing.T) {
			measureLineAfterMove(t, profile, language, arm, fx, cfg, agree, runs)
		})
	}
}

// measureLineAfterMove opens runs sessions on one arm and reports what they
// did.
func measureLineAfterMove(t *testing.T, profile Profile, language string, arm lineAfterMoveArm,
	fx lineAfterMoveSession, cfg SessionConfig, agree []byte, runs int) {

	// moved counts the runs that measure the line: the model took the
	// agreement and the result's turn did not act before the line.
	moved, early, said, kept, again, given, silent, hungUp, handedOut := 0, 0, 0, 0, 0, 0, 0, 0, 0
	// What came between the move and the line, and what the provider refused,
	// over every run that moved.
	resultTurns, resultHeard, errorRuns, notMade, retried := 0, 0, 0, 0, 0
	for run := 1; run <= runs; run++ {
		tap := &liveLogTap{}
		c := openLiveCall(t, profile, slog.New(tap), cfg)
		r := c.lineAfterMoveRound(t, fx, agree, arm.isQuiet)
		r.keptBack = tap.count("the turn asked for a line called a tool;")
		r.heldBack = tap.count("a response this client cancelled called a tool;")
		r.askedAgain = tap.count("asking for the line once more")
		r.givenUp = tap.count("giving it up")
		r.takenOut = tap.count("took the direction of the line asked again out")
		r.echoes = tap.count("the provider removed an item from the conversation")
		r.lineRetried = tap.count("the provider refused a line for want of a caller message;")
		tap.print(t)
		c.close(t)
		r.isLineSaid = r.lineAudio > 0 &&
			strings.Contains(midNormalize(r.lineText), midNormalize(fx.PhaseLine))
		t.Logf("[%s/%s #%d] moved=%v beforeLine=%v lineTurns=%d firstSilent=%v said=%v after=%v text=%q "+
			"keptBack=%d heldBack=%d askedAgain=%d givenUp=%d takenOut=%d deletedEchoes=%d handedOut=%v other=%v replied=%v hungUp=%v reply=%q "+
			"resultTurns=%d resultAudio=%d resultText=%q errors=%q notMade=%d lineRetried=%d",
			language, arm.name, run, r.isMoved, r.beforeLine, r.lineTurns, r.firstSilent, r.isLineSaid,
			r.lineAfter.Round(time.Millisecond), r.lineText, r.keptBack, r.heldBack, r.askedAgain, r.givenUp, r.takenOut, r.echoes,
			r.handedOut, r.otherTools, r.isReplied, r.isHungUp, r.replyText,
			r.resultTurns, r.resultAudio, r.resultText, r.errors, r.notMade, r.lineRetried)
		handedOut += len(r.handedOut)
		if !r.isMoved {
			continue
		}
		resultTurns += r.resultTurns
		if r.resultAudio > 0 || strings.TrimSpace(r.resultText) != "" {
			resultHeard++
		}
		if len(r.errors) > 0 {
			errorRuns++
		}
		notMade += r.notMade
		retried += r.lineRetried
		if len(r.beforeLine) > 0 {
			early++
			continue
		}
		moved++
		if r.isLineSaid {
			said++
		}
		if r.keptBack > 0 {
			kept++
		}
		if r.askedAgain > 0 {
			again++
		}
		if r.givenUp > 0 {
			given++
		}
		if r.firstSilent {
			silent++
		}
		if r.isHungUp {
			hungUp++
		}
	}
	t.Logf("[%s/%s/%s] RESULT measured %d/%d (the result's turn acted before the line in %d); line said %d/%d; "+
		"first line turn silent %d; a line turn's call kept back %d; asked again %d; given up %d; "+
		"calls handed out in a line's turn %d; hangup on the caller's answer %d/%d; "+
		"turns between the move and the line %d, runs where one handed out audio or words %d; "+
		"runs with a provider error after the move %d (requests not made %d, lines asked again for want of a caller message %d)",
		profile.Name, language, arm.name, moved, runs, early, said, moved, silent, kept, again, given, handedOut, hungUp, moved,
		resultTurns, resultHeard, errorRuns, notMade, retried)
	// A call the result's turn made before the line's cancel reached it is not
	// handed out (#357): the phase is unchanged and the line is still said.
	if early != 0 {
		t.Errorf("%d runs handed out a call of the turn the line cancelled, before the line", early)
	}
	if handedOut != 0 {
		t.Errorf("%d calls were handed out in a line's turn", handedOut)
	}
	if said != moved {
		t.Errorf("the line was said in %d of %d runs that moved", said, moved)
	}
	// What the line leaves in the history must not change the turn after it.
	if hungUp != moved {
		t.Errorf("the caller's answer to the line was met with hangup in %d of %d runs", hungUp, moved)
	}
	if arm.isQuiet {
		// Nothing asks for a turn ahead of the line: no fragment can play.
		if resultHeard != 0 {
			t.Errorf("a turn other than the line's handed out audio or words after the quiet result in %d runs", resultHeard)
		}
		// The request after a quiet result is one qwen accepts.
		if errorRuns != 0 || retried != 0 {
			t.Errorf("the provider reported an error after the move in %d runs (lines asked again %d)", errorRuns, retried)
		}
	}
}

// lineAfterMoveRound plays the greeting out, has the caller agree, drives the
// move and the line as the orchestrator does, has the caller answer the line,
// and reads until 3 s after the turn that answers them ends (or 60 s).
//
// isQuiet answers the move's result as closeToolBatch does on qwen (#797): not
// at the call, but at the moving response's end, without a turn, right before
// the line is asked for. Otherwise it is sent at the call and asks for a turn.
func (c *midCall) lineAfterMoveRound(t *testing.T, fx lineAfterMoveSession, agree []byte,
	isQuiet bool) lineAfterMoveRun {
	t.Helper()
	opening := c.expectReply(t, "opening")
	t.Logf("opening: %q", opening.text)
	c.say(agree)

	var r lineAfterMoveRun
	var askedAt time.Time
	var replyAt, quietAt <-chan time.Time
	isLineAsked := false
	moveCallID := ""
	turn := "" // "line", "reply", "result", "other"
	deadline := time.After(60 * time.Second)
	for {
		select {
		case <-deadline:
			t.Logf("no end within 60 s")
			return r
		case <-quietAt:
			return r
		case <-replyAt:
			replyAt = nil
			r.isReplied = true
			c.say(agree)
			// A model that answers nothing still ends the run.
			quietAt = time.After(12 * time.Second)
		case ev, ok := <-c.session.Events():
			if !ok {
				t.Fatal("the session ended")
			}
			switch ev.Type {
			case EventTypeToolCall:
				t.Logf("TOOL_CALL %s %s (turn %s)", ev.ToolName, ev.ToolArgs, turn)
				switch {
				case turn == "line":
					r.handedOut = append(r.handedOut, ev.ToolName)
				case !r.isMoved && ev.ToolName == fx.AgreeTool:
					r.isMoved = true
					// A turn that ended before the move (an opening the
					// watchdog gave up on, then said late) armed the end of
					// the run; the move is what the run is for.
					quietAt = nil
					if err := c.session.UpdateInstructions(fx.PhaseInstructions); err != nil {
						t.Fatalf("update instructions: %v", err)
					}
					if isQuiet {
						// Held for the line: answered when the response ends.
						moveCallID = ev.ToolCallID
						break
					}
					if err := c.session.SendToolResult(ev.ToolCallID, fx.AgreeOutput); err != nil {
						t.Fatalf("send tool result: %v", err)
					}
				case r.isReplied && ev.ToolName == liveHangupTool:
					r.isHungUp = true
				case r.isMoved && r.lineTurns == 0:
					// The turn the slot tool's result asked for acted before
					// the line pre-empted it. The orchestrator would run that
					// call and leave the phase: not the case under test.
					r.beforeLine = append(r.beforeLine, ev.ToolName)
				default:
					r.otherTools = append(r.otherTools, ev.ToolName)
				}
			case EventTypeResponseStarted:
				replyAt = nil
				switch {
				case ev.IsSpokenLine:
					turn = "line"
					r.lineTurns++
				case r.isReplied:
					turn = "reply"
				case r.isMoved && r.lineTurns == 0:
					// A turn after the move, ahead of the line's: the result's
					// own on the ordinary arm, which the line cancels; nothing
					// asks for one on the quiet arm.
					turn = "result"
					r.resultTurns++
				default:
					turn = "other"
				}
				t.Logf("turn started: %s", turn)
			case EventTypeAudioDelta:
				switch turn {
				case "line":
					if r.lineAudio == 0 {
						r.lineAfter = time.Since(askedAt)
					}
					r.lineAudio += len(ev.Audio)
				case "result":
					r.resultAudio += len(ev.Audio)
				}
			case EventTypeOutputTranscript:
				if !ev.IsFinal {
					break
				}
				switch turn {
				case "line":
					r.lineText += ev.Text
				case "reply":
					r.replyText += ev.Text
				case "result":
					r.resultText += ev.Text
					t.Logf("said (%s): %q", turn, ev.Text)
				default:
					t.Logf("said (%s): %q", turn, ev.Text)
				}
			case EventTypeResponseDone, EventTypeInterrupted:
				t.Logf("turn ended: %s (%s)", turn, ev.Type)
				switch {
				case turn == "line":
					if r.lineTurns == 1 && r.lineAudio == 0 {
						r.firstSilent = true
					}
					if !r.isReplied {
						replyAt = time.After(4 * time.Second)
					}
				case r.isReplied:
					quietAt = time.After(3 * time.Second)
				case r.isMoved && !isLineAsked:
					// closeToolBatch: the batch's response is over, so the
					// line its move left owed is asked for now, on the quiet
					// arm right after the result goes without a turn.
					if isQuiet {
						if err := c.session.SendToolResultQuietly(moveCallID, fx.AgreeOutput); err != nil {
							t.Fatalf("send tool result quietly: %v", err)
						}
					}
					isLineAsked, askedAt = true, time.Now()
					if err := c.session.SpeakText(fx.PhaseLine, false); err != nil {
						t.Fatalf("speak: %v", err)
					}
				case !r.isMoved:
					// The model did not take the agreement as one: not the
					// case under test.
					quietAt = time.After(2 * time.Second)
				}
			case EventTypeError:
				t.Logf("provider error (fatal=%v, notMade=%v): %v", ev.IsFatal, ev.IsResponseNotMade, ev.Err)
				if r.isMoved {
					r.errors = append(r.errors, fmt.Sprint(ev.Err))
					if ev.IsResponseNotMade {
						r.notMade++
					}
				}
			}
		}
	}
}

// liveHangupTool is the built-in the phase tells the model to call
// on the caller's answer; the provider package does not know flow's names.
const liveHangupTool = "hangup"

// liveTwoSentenceLine is a non-terminal phase's line of the shape #797 met: a
// sentence carrying the value a slot tool recorded, then a fixed one.
const liveTwoSentenceLine = "好的，已经为您登记了，今晚零点起网速就是 500 兆。路由器不用动，也不会收取任何额外费用。"

// TestLiveQwenTwoSentenceLineAfterMove counts a non-terminal two-sentence line
// said as written on the tool path (#797): the line is asked for with its
// direction as a caller message ahead of the override, and the message is taken
// out when the line's turn ends. Costs money; zh only. AICC_LIVE_LINE_ARM
// chooses how the move's result is answered, as for TestLiveQwenLineAfterMove.
//
//	AICC_LIVE_PROVIDER_TEST=1 AICC_LIVE_RUNS=3 go test -count=1 -run 'TestLiveQwenTwoSentenceLineAfterMove' -v ./internal/provider/
//	AICC_LIVE_PROVIDER_TEST=1 AICC_LIVE_LINE_ARM=both AICC_LIVE_RUNS=3 go test -count=1 -run 'TestLiveQwenTwoSentenceLineAfterMove' -v ./internal/provider/
func TestLiveQwenTwoSentenceLineAfterMove(t *testing.T) {
	runLineAfterMoveWith(t, liveProfile(QwenProfile()), "zh", liveTwoSentenceLine)
}

// TestLiveQwenLineAfterNoInput counts a non-terminal line said as written on
// the no-input path (#797): the callee spoke early in the call, then two
// check-ins went unanswered, and the flow's own line is asked for. So the
// conversation holds a caller message and #798's rule does not apply; the
// first-ask form is what puts the line's direction in. Each line turn's
// direction must be taken out when the turn ends (the provider's
// conversation.item.deleted). Costs money; zh only.
//
//	AICC_LIVE_PROVIDER_TEST=1 AICC_LIVE_RUNS=3 go test -count=1 -run 'TestLiveQwenLineAfterNoInput' -v ./internal/provider/
func TestLiveQwenLineAfterNoInput(t *testing.T) {
	profile := liveProfile(QwenProfile())
	requireLive(t, profile)
	runs := 3
	if v, err := strconv.Atoi(os.Getenv("AICC_LIVE_RUNS")); err == nil && v > 0 {
		runs = v
	}
	const finalLine = "好的，我先把这件事记下了。后续有消息会短信通知您。"
	checkIns := []string{"请问您还在吗？", "喂，请问您还能听到我说话吗？"}
	input, output := profile.FormatsFor(media.LawMu)
	hello := readMidClip(t, input, "q_hello_zh")

	said, items, deleted := 0, 0, 0
	for run := 1; run <= runs; run++ {
		tap := &liveLogTap{}
		c := openLiveCall(t, profile, slog.New(tap), SessionConfig{
			Instructions: "你是 NovaNet 宽带的回访专员，用中文简短自然地和用户通话。",
			OpeningText:  "您好，我是 NovaNet 宽带的回访专员，请问您现在方便说话吗？",
			Language:     "zh",
			Turn:         DefaultTurnDetection(),
			InputFormat:  input,
			OutputFormat: output,
		})
		opening := c.expectReply(t, "opening")
		t.Logf("[run %d] opening: %q", run, opening.text)
		// The callee speaks once, so the conversation holds a caller message.
		c.say(hello)
		reply := c.expectReply(t, "reply to the callee")
		t.Logf("[run %d] reply: %q", run, reply.text)

		lines := append(append([]string(nil), checkIns...), finalLine)
		for i, line := range lines {
			before := tap.count("the provider removed an item from the conversation")
			time.Sleep(1 * time.Second)
			if err := c.session.SpeakText(line, false); err != nil {
				t.Fatalf("speak: %v", err)
			}
			got := c.expectReply(t, "line")
			// The deletion's echo can trail the turn's end.
			time.Sleep(500 * time.Millisecond)
			echoes := tap.count("the provider removed an item from the conversation") - before
			isSaid := got.audio > 0 && strings.Contains(midNormalize(got.text), midNormalize(line))
			t.Logf("[run %d line %d] said=%v tools=%d deletedEchoes=%d text=%q", run, i+1, isSaid, len(got.tools), echoes, got.text)
			if i == len(lines)-1 {
				items++
				if isSaid {
					said++
				}
			}
			if echoes > 0 {
				deleted++
			}
		}
		tap.print(t)
		c.close(t)
	}
	t.Logf("RESULT qwen/zh no-input: final line said %d/%d; line turns whose direction was deleted %d/%d (check-ins included)",
		said, items, deleted, items*3)
	if said != items {
		t.Errorf("the line was said as written in %d of %d runs", said, items)
	}
}
