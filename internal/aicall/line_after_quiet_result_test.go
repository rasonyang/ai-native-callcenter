// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/obs"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

// Issue #797, item 3: on an engine that puts a mid-call line's direction in
// the conversation (Profile.NeedsDirectedLineInConversation, qwen) and can
// answer a tool call without a turn, a batch whose last move went into a phase
// the call goes on from with a line of its own answers its results without
// asking for a turn, then asks for the line. There is no result turn for the
// line to cancel, and none of it to leak. Each test says how the model was
// given the results (SendToolResult asks for a turn, SendToolResultQuietly
// does not) and whether the line was asked for (SpeakText).

// lineAfterQuietFlow starts in welcome, whose slot tools move the call into
// offer (a phase it goes on from, with a line of its own) or plain (one
// without a line), or move nothing. No phase declares isCallerNext: the rule
// does not need one. hangup leads to the closing phase, whose line rides in
// the tool's result.
const lineAfterQuietFlow = `{
	"id": "line-after-quiet-test",
	"specVersion": "v2",
	"initialNode": "welcome",
	"global": {
		"persona": "You answer the phone.",
		"closingTarget": "bye",
		"maxTurnsWithoutTool": 2,
		"alwaysAllowedTools": ["hangup", "take_message"],
		"transitions": [{"on": "TOOL_RESULT", "tool": "hangup", "target": "bye"}]
	},
	"tools": {
		"note": {"kind": "slot", "slot": "note", "description": "Record a note."},
		"note_name": {"kind": "slot", "slot": "name", "description": "Record the caller's name."},
		"pick_plain": {"kind": "slot", "slot": "plan", "description": "Record the plan."}
	},
	"nodes": {
		"welcome": {
			"instruction": "Greet the caller.",
			"tools": ["note", "note_name", "pick_plain"],
			"transitions": [
				{"on": "TOOL_RESULT", "tool": "note_name", "target": "offer"},
				{"on": "TOOL_RESULT", "tool": "pick_plain", "target": "plain"}
			]
		},
		"offer": {
			"instruction": "Ask whether the caller is interested.",
			"announce": {"en": "Our offer this week is two for one.", "zh": "本周的优惠是买二送一。"},
			"tools": ["note"]
		},
		"plain": {"instruction": "Ask what they think.", "tools": ["note"]},
		"bye": {
			"instruction": "Close the call.",
			"announce": {"en": "Thank you, goodbye.", "zh": "谢谢，再见。"},
			"tools": [], "isTerminal": true
		}
	}
}`

// quietLineLog is the line that says a batch's results went without a turn
// ahead of the phase's line.
const quietLineLog = "tool results sent without asking for a turn, then the phase's line"

// lineNotAskedLog is the WARN of a line that could not be asked for after the
// results went without a turn.
const lineNotAskedLog = "the phase's line could not be asked for after the batch's results went without a turn"

// errLineNotSent is a provider whose connection is gone when the line is asked
// for.
var errLineNotSent = errors.New("the provider connection is closed")

// lineFailingModel is a quiet model whose SpeakText fails.
type lineFailingModel struct{ *quietModel }

func (m *lineFailingModel) SpeakText(text string, isClosing bool) error {
	_ = m.quietModel.SpeakText(text, isClosing)
	return errLineNotSent
}

// lineModelKind is the model a test's call talks to.
type lineModelKind int

const (
	quietLineModel   lineModelKind = iota // answers quietly (the Realtime client)
	plainLineModel                        // cannot (doubao, gemini)
	failingLineModel                      // answers quietly; asking for a line fails
)

// newLineAfterQuietHarness drives a call on flowJSON in lang over a model of
// kind, on profile.
func newLineAfterQuietHarness(t *testing.T, profile provider.Profile, kind lineModelKind,
	flowJSON, lang string, cfg Config) *quietHarness {
	t.Helper()
	h := &quietHarness{}
	wrap := func(m *fakeModel) provider.VoiceSession {
		switch kind {
		case plainLineModel:
			return m
		case failingLineModel:
			h.quiet = &quietModel{fakeModel: m}
			return &lineFailingModel{quietModel: h.quiet}
		}
		h.quiet = &quietModel{fakeModel: m}
		return h.quiet
	}
	h.claimsHarness = newClaimsHarnessModel(t, profile, flowJSON, lang, "", cfg, wrap, nil)
	return h
}

// qwenLineProfile is qwen under a name of the test's own, so the counters it
// reads are its own.
func qwenLineProfile() provider.Profile { return talkProfile(provider.QwenProfile(), false) }

// lineTurnSays plays one turn the provider made as a spoken line: its words,
// then its audio.
func (h *quietHarness) lineTurnSays(text string) {
	h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted, IsSpokenLine: true}
	h.said(text)
	h.audio()
	h.ended()
}

// quietIDs are the ids of the results sent quietly, in order.
func (h *quietHarness) quietIDs() []string {
	var ids []string
	for _, result := range h.quiet.quietResults() {
		ids = append(ids, result.id)
	}
	return ids
}

// The move's result goes without a turn, after the response has ended, and the
// line is asked for after it: no turn is asked for the result, and the bot
// holds no floor for one. Whether the response spoke or only made the call.
func TestAMoveIntoAPhaseLineIsAnsweredWithoutATurnThenTheLine(t *testing.T) {
	for name, isSpoken := range map[string]bool{"the response spoke": true, "the response only made the call": false} {
		t.Run(name, func(t *testing.T) {
			h := newLineAfterQuietHarness(t, qwenLineProfile(), quietLineModel, lineAfterQuietFlow, "en",
				quietConfig())

			h.started()
			if isSpoken {
				h.said("Thanks, Ann.")
				h.audio()
			}
			h.toolCall("fc_name", "note_name", `{"value":"Ann"}`)
			settle()
			if got := h.sends(); got != "" {
				t.Fatalf("sends = %q while the response is open, want none: the answer waits for its end", got)
			}
			h.ended()
			h.awaitSends(t, "SendToolResultQuietly,SpeakText")

			if got := h.model.recordedToolResults(); len(got) != 0 {
				t.Errorf("a result asked for a turn: %v", got)
			}
			got := h.quiet.quietResults()
			if len(got) != 1 || got[0].id != "fc_name" || !strings.Contains(got[0].output, `"ok":"1"`) {
				t.Fatalf("quiet results = %v, want the move's answer", got)
			}
			if hint := hintOf(t, got[0].output); !strings.Contains(hint, "Ask whether the caller is interested.") {
				t.Errorf("hint = %q, want the new phase's instruction", hint)
			}
			if lines := h.model.spokenLines(); len(lines) != 1 || lines[0] != phaseLineText {
				t.Errorf("spoken lines = %q, want the phase's line once", lines)
			}
			if closing := h.model.spokenLinesClosing(); closing[0] {
				t.Error("the phase's line was asked for as a closing line")
			}
			if h.holdsTheFloor() {
				t.Error("the bot holds the floor for a result turn nobody asked for")
			}
			h.awaitLog(t, quietLineLog)
		})
	}
}

// Every answer of the batch goes quietly, in the order of the calls, ahead of
// the line: a slot answer after the move, and one held before it in a flow
// that holds slot answers (isCallerNext).
func TestTheAnswersOfABatchOwingALineAllGoQuietlyInOrder(t *testing.T) {
	t.Run("the move, then a slot tool", func(t *testing.T) {
		h := newLineAfterQuietHarness(t, qwenLineProfile(), quietLineModel, lineAfterQuietFlow, "en",
			quietConfig())

		h.answered("Thanks, Ann.", [2]string{"note_name", `{"value":"Ann"}`}, [2]string{"note", `{"value":"n"}`})
		h.awaitSends(t, "SendToolResultQuietly,SendToolResultQuietly,SpeakText")
		if got, want := h.quietIDs(), []string{"fc_note_namea", "fc_noteb"}; !slices.Equal(got, want) {
			t.Errorf("quiet results = %v, want %v", got, want)
		}
	})
	t.Run("a held slot answer, then the move", func(t *testing.T) {
		h := newLineAfterQuietHarness(t, qwenLineProfile(), quietLineModel, quietFlow, "en", quietConfig())

		h.answered("Let me think.", [2]string{"note", `{"value":"n"}`}, [2]string{"classify", `{"value":"decline"}`})
		h.awaitSends(t, "SendToolResultQuietly,SendToolResultQuietly,SpeakText")
		if got, want := h.quietIDs(), []string{"fc_notea", "fc_classifyb"}; !slices.Equal(got, want) {
			t.Errorf("quiet results = %v, want %v", got, want)
		}
		if lines := h.model.spokenLines(); len(lines) != 1 || lines[0] != "Let me recap the offer." {
			t.Errorf("spoken lines = %q, want the recap once", lines)
		}
	})
}

// An answer that went out with a turn before the move (a slot answer in a flow
// that holds none) has asked for the batch's turn: the rest ride on it, as
// today, and the line pre-empts it.
func TestAnAnswerThatAlreadyAskedForATurnKeepsTheBatchOnTodaysPath(t *testing.T) {
	h := newLineAfterQuietHarness(t, qwenLineProfile(), quietLineModel, lineAfterQuietFlow, "en", quietConfig())

	h.answered("Thanks, Ann.", [2]string{"note", `{"value":"n"}`}, [2]string{"note_name", `{"value":"Ann"}`})
	h.awaitSends(t, "SendToolResult,SendToolResult,SpeakText")
	if got := h.quiet.quietResults(); len(got) != 0 {
		t.Errorf("answered quietly: %v", got)
	}
}

// A later move of the batch into a phase without a line takes the line back:
// the answers held for it go the ordinary way, as they went at the call before,
// even into a phase where the caller speaks next.
func TestALaterMoveThatDropsTheLineReleasesTheAnswersTheOrdinaryWay(t *testing.T) {
	t.Run("into a phase without a line", func(t *testing.T) {
		h := newLineAfterQuietHarness(t, qwenLineProfile(), quietLineModel, lineAfterQuietFlow, "en",
			quietConfig())

		h.answered("Thanks, Ann.", [2]string{"note_name", `{"value":"Ann"}`}, [2]string{"pick_plain", `{"value":"basic"}`})
		h.awaitSends(t, "SendToolResult,SendToolResult")
		settle()
		if got := h.sends(); got != "SendToolResult,SendToolResult" {
			t.Errorf("sends = %s, want the two answers and no line", got)
		}
		if got := h.quiet.quietResults(); len(got) != 0 {
			t.Errorf("answered quietly: %v", got)
		}
	})
	t.Run("into a phase where the caller speaks next", func(t *testing.T) {
		h := newLineAfterQuietHarness(t, qwenLineProfile(), quietLineModel, quietFlow, "en", quietConfig())

		h.answered("Let me think.", [2]string{"classify", `{"value":"decline"}`}, [2]string{"ask", `{"value":"q"}`})
		h.awaitSends(t, "SendToolResult,SendToolResult")
		settle()
		if got := h.sends(); got != "SendToolResult,SendToolResult" {
			t.Errorf("sends = %s, want the two answers and no line", got)
		}
		if got, want := idsOf(h.model.recordedToolResults()), []string{"fc_classifya", "fc_askb"}; !slices.Equal(got, want) {
			t.Errorf("results went out as %v, want %v", got, want)
		}
	})
}

func idsOf(results []toolResult) []string {
	var ids []string
	for _, result := range results {
		ids = append(ids, result.id)
	}
	return ids
}

// An ending already armed keeps today's path: the answer asks for its turn at
// the call, and the line still follows the batch.
func TestAnArmedEndingKeepsTheLineOnTodaysPath(t *testing.T) {
	h := newLineAfterQuietHarness(t, qwenLineProfile(), quietLineModel, quietFlow, "en", quietConfig())

	h.started()
	h.toolCall("fc_h", flow.ToolHangup, goodbyeHangup)
	h.ended()
	h.awaitSends(t, "SendToolResult")
	if !h.actions.isArmed() {
		t.Fatal("hangup did not arm the ending")
	}

	h.started()
	h.said("Let me think.")
	h.audio()
	h.toolCall("fc_c", "classify", `{"value":"decline"}`)
	h.awaitSends(t, "SendToolResult,SendToolResult")
	h.ended()
	h.awaitSends(t, "SendToolResult,SendToolResult,SpeakText")
	if got := h.quiet.quietResults(); len(got) != 0 {
		t.Errorf("a result was sent quietly over an armed ending: %v", got)
	}
}

// A later call of the batch that ends the call puts the closing line in its own
// result, as ever: the answer held for the earlier move's line goes the
// ordinary way ahead of it, and no phase line is asked for.
func TestAMoveIntoAClosingPhaseKeepsItsLineInTheResult(t *testing.T) {
	h := newLineAfterQuietHarness(t, qwenLineProfile(), quietLineModel, lineAfterQuietFlow, "en", quietConfig())

	h.started()
	h.toolCall("fc_name", "note_name", `{"value":"Ann"}`)
	h.toolCall("fc_h", flow.ToolHangup, goodbyeHangup)
	h.awaitSends(t, "SendToolResult,SendToolResult")
	h.ended()
	settle()
	if got := h.sends(); got != "SendToolResult,SendToolResult" {
		t.Errorf("sends = %s, want the two answers and no line", got)
	}
	results := h.model.recordedToolResults()
	if got, want := idsOf(results), []string{"fc_name", "fc_h"}; !slices.Equal(got, want) {
		t.Fatalf("results went out as %v, want %v", got, want)
	}
	if hint := hintOf(t, results[1].output); !strings.Contains(hint, "Thank you, goodbye.") {
		t.Errorf("the closing result's hint = %q, want the closing line", hint)
	}
	if got := h.quiet.quietResults(); len(got) != 0 {
		t.Errorf("answered quietly: %v", got)
	}
}

// An engine whose line does not carry its direction in the conversation, or
// one that cannot answer without a turn, keeps today's path: the answer asks
// for its turn at the call, and the line pre-empts that turn.
func TestEnginesWithoutTheDirectedLineOrAQuietAnswerKeepTodaysPath(t *testing.T) {
	for _, tc := range []struct {
		name    string
		profile provider.Profile
		kind    lineModelKind
	}{
		{"openai, which answers quietly", provider.OpenAIProfile(), quietLineModel},
		{"doubao, which cannot", provider.DoubaoProfile(), plainLineModel},
		{"qwen on a model that cannot", provider.QwenProfile(), plainLineModel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLineAfterQuietHarness(t, tc.profile, tc.kind, lineAfterQuietFlow, "en", quietConfig())

			h.started()
			h.said("Thanks, Ann.")
			h.audio()
			h.toolCall("fc_name", "note_name", `{"value":"Ann"}`)
			h.awaitSends(t, "SendToolResult")
			h.ended()
			h.awaitSends(t, "SendToolResult,SpeakText")
			if h.quiet != nil {
				if got := h.quiet.quietResults(); len(got) != 0 {
					t.Errorf("answered quietly: %v", got)
				}
			}
			if strings.Contains(h.logs.String(), quietLineLog) {
				t.Error("the quiet close was logged")
			}
		})
	}
}

// A session sealed before the batch closes cannot say the line: the answers go
// the ordinary way, as at the call before, and the line is refused as before.
func TestASessionSealedBeforeTheBatchClosesGoesTheOrdinaryWay(t *testing.T) {
	h := newLineAfterQuietHarness(t, qwenLineProfile(), quietLineModel, lineAfterQuietFlow, "en", quietConfig())

	reinstructions := func() int {
		n := 0
		for _, call := range h.model.recordedCalls() {
			if call == "UpdateInstructions" {
				n++
			}
		}
		return n
	}
	before := reinstructions()
	h.started()
	h.said("Thanks, Ann.")
	h.audio()
	h.toolCall("fc_name", "note_name", `{"value":"Ann"}`)
	// The move has been made (the phase re-pinned), so the call was judged
	// before the seal.
	waitFor(t, "the move", func() bool { return reinstructions() > before })
	h.session.sealAfter(h.session.currentTurn())
	h.ended()
	h.awaitSends(t, "SendToolResult")
	settle()
	if got := h.sends(); got != "SendToolResult" {
		t.Errorf("sends = %s, want the answer with a turn and no line", got)
	}
	if got := h.quiet.quietResults(); len(got) != 0 {
		t.Errorf("answered quietly: %v", got)
	}
}

// A line the provider cannot be asked for once the results went without a
// turn leaves no turn owed: the silence after the response is watched, and the
// dead air is answered with a cue.
func TestALineThatCannotBeAskedForLeavesTheSilenceWatched(t *testing.T) {
	h := newLineAfterQuietHarness(t, qwenLineProfile(), failingLineModel, lineAfterQuietFlow, "en",
		Config{BargeGuard: -1, NoInput: 150 * time.Millisecond})

	h.answered("Thanks, Ann.", [2]string{"note_name", `{"value":"Ann"}`})
	h.awaitSends(t, "SendToolResultQuietly,SpeakText,SendUserText")
	h.awaitLog(t, lineNotAskedLog)
	if got := h.model.recordedUserText(); len(got) != 1 || !strings.Contains(got[0], silentCueMarker) {
		t.Errorf("user text = %q, want the dead-air cue", got)
	}
}

// As above, for a moving response that was only the call: nothing of it was
// queued for the caller, so the silence after it is watched although no audio
// of the response is on its way, and the dead air is answered with a cue.
func TestALineThatCannotBeAskedForAfterABareCallLeavesTheSilenceWatched(t *testing.T) {
	h := newLineAfterQuietHarness(t, qwenLineProfile(), failingLineModel, lineAfterQuietFlow, "en",
		Config{BargeGuard: -1, NoInput: 150 * time.Millisecond})

	h.started()
	h.toolCall("fc_name", "note_name", `{"value":"Ann"}`)
	h.ended()
	h.awaitSends(t, "SendToolResultQuietly,SpeakText,SendUserText")
	h.awaitLog(t, lineNotAskedLog)
	if got := h.model.recordedUserText(); len(got) != 1 || !strings.Contains(got[0], silentCueMarker) {
		t.Errorf("user text = %q, want the dead-air cue", got)
	}
}

// The line's turn is judged as the phase's line: a turn that said something
// else is followed by the line once more, after the caller heard it, and the
// second turn that says it counts SAID_AGAIN. Nothing more is asked.
func TestTheLineAfterQuietResultsIsJudgedAndAskedOnceMore(t *testing.T) {
	profile := qwenLineProfile()
	// The reader is in place before anything is counted.
	phaseLineCounts(t, profile.Name)
	h := newLineAfterQuietHarness(t, profile, quietLineModel, lineAfterQuietFlow, "en", quietConfig())

	h.answered("Thanks, Ann.", [2]string{"note_name", `{"value":"Ann"}`})
	h.awaitSends(t, "SendToolResultQuietly,SpeakText")
	h.lineTurnSays("Sure, one moment please.")
	waitFor(t, "the line asked for once more", func() bool { return len(h.model.spokenLines()) == 2 })
	h.lineTurnSays(phaseLineText)
	waitFor(t, "the line's outcome", func() bool {
		return phaseLineCounts(t, profile.Name)[obs.PhaseLineSaidAgain] == 1
	})
	settle()
	if lines := h.model.spokenLines(); len(lines) != 2 || lines[1] != phaseLineText {
		t.Errorf("spoken lines = %q, want the line twice", lines)
	}
	if got := phaseLineCounts(t, profile.Name); got[obs.PhaseLineAskedAgain] != 1 || len(got) != 2 {
		t.Errorf("counts = %v, want one ASKED_AGAIN and one SAID_AGAIN", got)
	}
	if got := h.sends(); got != "SendToolResultQuietly,SpeakText,SpeakText" {
		t.Errorf("sends = %s, want nothing but the two asks after the quiet answer", got)
	}
}

// As when the line cancelled the result's turn: the line's turn is not taken
// for the reply to a result. Said as written, its words are the flow's and are
// judged for nothing; other words that claim an action are the model's own,
// and nothing backs them.
func TestTheLineAfterQuietResultsIsJudgedAsTheLineNotAsAReplyToTheResult(t *testing.T) {
	const zhLine = "好的，已经为您登记在今晚升级。升级生效的时候，您放心就好。"
	flowJSON := strings.Replace(lineAfterQuietFlow, "本周的优惠是买二送一。", zhLine, 1)
	for _, tc := range []struct {
		name, words string
		isClaimed   bool
	}{
		{"the line as written", zhLine, false},
		{"other words that claim", "好的，我已经为您登记好了，您放心。", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile := qwenLineProfile()
			phaseLineCounts(t, profile.Name)
			h := newLineAfterQuietHarness(t, profile, quietLineModel, flowJSON, "zh", quietConfig())

			h.answered("好的。", [2]string{"note_name", `{"value":"安"}`})
			h.awaitSends(t, "SendToolResultQuietly,SpeakText")
			h.lineTurnSays(tc.words)
			if tc.isClaimed {
				h.awaitLog(t, unbackedClaimLog)
				return
			}
			waitFor(t, "the line's outcome", func() bool {
				return phaseLineCounts(t, profile.Name)[obs.PhaseLineSaid] == 1
			})
			settle()
			if n := h.logs.count(unbackedClaimLog); n != 0 {
				t.Errorf("the flow's line was judged as a claim:\n%s", h.logs.String())
			}
			if got := h.model.recordedUserText(); len(got) != 0 {
				t.Errorf("texts sent to the model: %q", got)
			}
		})
	}
}

// The caller's replies after the line count towards maxTurnsWithoutTool from
// the first: three tool-less replies cross a limit of two and close the call.
// The line itself is no reply.
func TestRepliesAfterALineAfterQuietResultsCountTowardsTheWall(t *testing.T) {
	h := newLineAfterQuietHarness(t, qwenLineProfile(), quietLineModel, lineAfterQuietFlow, "en", quietConfig())

	h.callerSays("My name is Ann.")
	h.answered("Thanks, Ann.", [2]string{"note_name", `{"value":"Ann"}`})
	h.awaitSends(t, "SendToolResultQuietly,SpeakText")
	h.lineTurnSays(phaseLineText)
	for i, reply := range []string{"Yes.", "It is a good deal.", "Two for one."} {
		h.callerSays("And?")
		h.started()
		h.said(reply)
		h.audio()
		h.ended()
		if i < 2 {
			settle()
			if lines := h.model.spokenLines(); len(lines) != 1 {
				t.Fatalf("spoken lines = %q after reply %d, want only the phase's line", lines, i+1)
			}
		}
	}
	waitFor(t, "the wall to close the call", func() bool {
		return slices.Contains(h.model.spokenLines(), "Thank you, goodbye.")
	})
}

// A hangup refused in a response that was answering the caller (#484), in the
// batch whose move owes the line: the refusal goes quietly with the text for a
// refusal read with the caller's next words, the move's answer after it, then
// the line. The line, not the answer, is the last thing the caller hears: no
// anything-else cue is owed to the dead air after it.
func TestARefusedHangupInABatchOwingALineGoesQuietlyAheadOfTheLine(t *testing.T) {
	h := newLineAfterQuietHarness(t, qwenLineProfile(), quietLineModel, lineAfterQuietFlow, "en", quietConfig())

	h.answered("It costs fifty yuan a month.", [2]string{flow.ToolHangup, goodbyeHangup},
		[2]string{"note_name", `{"value":"Ann"}`})
	h.awaitSends(t, "SendToolResultQuietly,SendToolResultQuietly,SpeakText")
	got := h.quiet.quietResults()
	if ids, want := h.quietIDs(), []string{"fc_hangupa", "fc_note_nameb"}; !slices.Equal(ids, want) {
		t.Fatalf("quiet results = %v, want %v", ids, want)
	}
	if !strings.Contains(got[0].output, "Answer what they say next") ||
		strings.Contains(got[0].output, "Ask whether they need anything else") {
		t.Errorf("the refusal = %s, want the text for one read with the caller's next words", got[0].output)
	}
	// The guard learns of the batch's refusals on drive after the batch has
	// closed, which is after the line was asked for: looked at at once, its
	// log could not yet hold the cue it must not owe.
	settle()
	if strings.Contains(h.logs.String(), "gets the anything-else cue") {
		t.Errorf("an anything-else cue is owed after the line:\n%s", h.logs.String())
	}
	if h.actions.isArmed() {
		t.Error("the refused hangup armed the ending")
	}
}
