// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"strings"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

// A hangup that names an act of the caller, on a call where the caller has only
// been silent (#1186): what follows the refusal.

const (
	callerSilentLog       = "hangup refused: the caller has not spoken or pressed a key"
	callerSilentPassedLog = "its refusal needs a turn, letting it through"
	declinedHangup        = `{"reason":"CALLER_DECLINED_MORE_HELP"}`
)

// The two texts of the refusal (flow.Runtime.RefuseWhileCallerSilent).
var (
	silentRefusalAsksForATurn = map[string]string{
		"en": "In one short sentence, check that they are there", "zh": "用一句简短的话确认对方是否在线"}
	silentRefusalSentQuietly = map[string]string{
		"en": "If they stay silent, check that they are there", "zh": "对方一直沉默时"}
)

type silentRig struct {
	*quietHarness
	clock *graceClock
}

// newSilentRig is a call that has had one NO_INPUT and no act of the caller.
func newSilentRig(t *testing.T, lang string, isQuietModel bool, cfg Config) *silentRig {
	t.Helper()
	r := &silentRig{quietHarness: &quietHarness{}, clock: &graceClock{}}
	wrap := func(m *fakeModel) provider.VoiceSession {
		if !isQuietModel {
			return m
		}
		r.quiet = &quietModel{fakeModel: m}
		return r.quiet
	}
	r.claimsHarness = newClaimsHarnessModel(t, provider.QwenProfile(), guardFlow, lang, "", cfg, wrap,
		func(h *claimsHarness) { h.o.budgetAfter = r.clock.after })
	r.silence(t, 1)
	return r
}

// silence is the n-th NO_INPUT of the call, once its cue has been sent.
func (r *silentRig) silence(t *testing.T, n int) {
	t.Helper()
	r.session.emit(Event{Type: EventTypeNoInput})
	r.awaitUserTexts(t, n)
}

func (r *silentRig) bareHangup(args string) {
	r.started()
	r.toolCall("fc_h", flow.ToolHangup, args)
	r.ended()
}

func (r *silentRig) refusals() int { return r.logs.count(callerSilentLog) }

func (r *silentRig) assertGoesOn(t *testing.T) {
	t.Helper()
	settle()
	if r.node() != "welcome" || r.actions.isArmed() || r.session.isClosed() {
		t.Errorf("node %q, armed %v, closed %v: want the call to go on", r.node(), r.actions.isArmed(),
			r.session.isClosed())
	}
}

// The issue's call: a hangup at the second silence is refused, the bot asks
// again, and the third silence closes the call with the flow's line. The record
// has no reason of the caller's.
func TestASilentCallEndsAtTheThirdSilenceAfterARefusedHangup(t *testing.T) {
	for _, lang := range farewellLangs {
		t.Run(lang, func(t *testing.T) {
			r := newSilentRig(t, lang, true, quietConfig())
			r.turn("Are you still there?", "", "")
			r.silence(t, 2)
			r.bareHangup(declinedHangup)
			result := r.awaitResults(t, 1)[0]
			if !strings.Contains(result.output, silentRefusalAsksForATurn[lang]) ||
				strings.Contains(result.output, refusalAsksForATurn[lang]) {
				t.Errorf("refusal = %s, want the silent caller's text that asks for a turn", result.output)
			}
			r.turn("Hello, are you there?", "", "")
			r.assertGoesOn(t)

			r.session.emit(Event{Type: EventTypeNoInput})
			waitFor(t, "the closing phase", func() bool { return r.actions.isArmed() })
			r.lineTurnSays(guardClosingLines[lang])
			cdr := r.awaitEnd(t)
			if r.node() != "farewell" {
				t.Errorf("node = %q, want farewell", r.node())
			}
			if reason, ok := cdr.UserData["botReason"]; ok {
				t.Errorf("botReason = %v, want none", reason)
			}
		})
	}
}

// A goodbye with a refused hangup ends the call as a goodbye without a hangup
// does: after the grace, with no closing line, no cue and no reason of the
// caller's. The words may come before the call or after it.
func TestAGoodbyeWithARefusedHangupEndsTheCall(t *testing.T) {
	for _, lang := range farewellLangs {
		for _, isCallFirst := range []bool{false, true} {
			name := lang + " words first"
			if isCallFirst {
				name = lang + " call first"
			}
			t.Run(name, func(t *testing.T) {
				r := newSilentRig(t, lang, true, quietConfig())
				r.started()
				if isCallFirst {
					r.toolCall("fc_h", flow.ToolHangup, goodbyeHangup)
				}
				r.delta(bye(lang))
				r.said(bye(lang))
				r.audio()
				if !isCallFirst {
					r.toolCall("fc_h", flow.ToolHangup, goodbyeHangup)
				}
				r.ended()

				r.clock.awaitWaits(t, ownFarewellGrace, 1)
				if n := len(r.model.recordedToolResults()); n != 0 {
					t.Errorf("%d results asked for a turn, want none", n)
				}
				r.clock.fireNewest(t, ownFarewellGrace)
				waitFor(t, "the call to be hung up", r.session.isClosed)
				cdr := r.awaitEnd(t)
				if r.refusals() != 1 || r.node() != "farewell" {
					t.Errorf("refusals %d, node %q: want one refusal and the closing target", r.refusals(), r.node())
				}
				if reason, ok := cdr.UserData["botReason"]; ok {
					t.Errorf("botReason = %v, want none", reason)
				}
				if lines, cues := r.model.spokenLines(), r.model.recordedUserText(); len(lines) != 0 || len(cues) != 1 {
					t.Errorf("lines %q, cues %q: want only the first silence's cue", lines, cues)
				}
			})
		}
	}
}

// A caller who answers inside the grace is not hung up on.
func TestACallerWhoAnswersTheGoodbyeOfARefusedHangupKeepsTheCall(t *testing.T) {
	r := newSilentRig(t, "en", true, quietConfig())
	r.answered(bye("en"), [2]string{flow.ToolHangup, goodbyeHangup})
	r.clock.awaitWaits(t, ownFarewellGrace, 1)
	// Read from the channel is enough: the call loop takes the grace only after it
	// has handled the words.
	r.session.emit(Event{Type: EventTypeCustomerSaid, Text: "Wait, I am here.", IsFinal: true,
		SpokenAt: time.Now()})
	waitFor(t, "the caller's words to be read", func() bool { return len(r.session.Events()) == 0 })
	r.clock.fireNewest(t, ownFarewellGrace)
	r.assertGoesOn(t)
}

// A model that answers each refusal with the same bare hangup is refused
// without a turn from the second one on, so the next silence is counted.
func TestARepeatedHangupOfASilentCallerAsksForNoTurn(t *testing.T) {
	for _, lang := range farewellLangs {
		t.Run(lang, func(t *testing.T) {
			r := newSilentRig(t, lang, true, quietConfig())
			for n := 1; n <= 3; n++ {
				r.bareHangup(declinedHangup)
				r.awaitResults(t, n)
			}
			settle()
			quiet := r.quiet.quietResults()
			if asked := len(r.model.recordedToolResults()); asked != 1 || len(quiet) != 2 {
				t.Fatalf("%d results asked for a turn and %d did not, want 1 and 2", asked, len(quiet))
			}
			if !strings.Contains(quiet[0].output, silentRefusalSentQuietly[lang]) {
				t.Errorf("refusal = %s, want the text that goes without a turn", quiet[0].output)
			}
			if r.holdsTheFloor() {
				t.Error("the bot holds the floor after a refusal that asked for no turn")
			}

			// The next silence allows one more turn.
			r.silence(t, 2)
			r.bareHangup(declinedHangup)
			waitFor(t, "the refusal after the next silence to ask for a turn",
				func() bool { return len(r.model.recordedToolResults()) == 2 })
			r.assertGoesOn(t)
		})
	}
}

// The same with the session's own dead-air watch: it runs after the quiet
// refusal and reports the next silence.
func TestDeadAirIsReportedAfterARepeatedHangup(t *testing.T) {
	cfg := quietConfig()
	cfg.NoInput = 300 * time.Millisecond
	r := newSilentRig(t, "en", true, cfg)
	r.bareHangup(declinedHangup)
	r.awaitResults(t, 1)
	r.bareHangup(declinedHangup)
	r.awaitResults(t, 2)
	r.awaitUserTexts(t, 2)
}

// The reason is read as the runtime reads it.
func TestASilentCallersHangupReasonIsReadAsTheRuntimeReadsIt(t *testing.T) {
	for _, reason := range []string{"caller_goodbye", " CALLER_GOODBYE", "Caller_Asked_To_End "} {
		t.Run(reason, func(t *testing.T) {
			r := newSilentRig(t, "en", true, quietConfig())
			r.bareHangup(`{"reason":"` + reason + `"}`)
			r.awaitResults(t, 1)
			r.assertGoesOn(t)
			if r.refusals() != 1 {
				t.Errorf("%d refusals, want 1:\n%s", r.refusals(), r.logs.String())
			}
		})
	}
}

// Another tool call before the hangup does not exempt it.
func TestASilentCallersHangupAfterAnotherToolIsRefused(t *testing.T) {
	r := newSilentRig(t, "en", true, quietConfig())
	r.started()
	r.toolCall("fc_n", "note", `{"value":"nobody spoke"}`)
	r.toolCall("fc_h", flow.ToolHangup, declinedHangup)
	r.ended()
	r.awaitResults(t, 2)
	r.assertGoesOn(t)
	if r.refusals() != 1 {
		t.Errorf("%d refusals, want 1:\n%s", r.refusals(), r.logs.String())
	}
}

// Two hangups in one response are both refused: the first one's refusal asks for
// no turn of its own, so it does not let the second through.
func TestASecondHangupOfASilentCallersResponseIsRefused(t *testing.T) {
	for _, lang := range farewellLangs {
		t.Run(lang, func(t *testing.T) {
			r := newSilentRig(t, lang, true, quietConfig())
			r.started()
			r.toolCall("fc_1", flow.ToolHangup, declinedHangup)
			r.toolCall("fc_2", flow.ToolHangup, declinedHangup)
			r.ended()
			r.awaitResults(t, 2)
			r.assertGoesOn(t)
			if r.refusals() != 2 {
				t.Errorf("%d refusals, want 2:\n%s", r.refusals(), r.logs.String())
			}
			if r.holdsTheFloor() {
				t.Error("the bot holds the floor after refusals that asked for no turn")
			}
		})
	}
}

// An acknowledgement said over the bot is no turn of the caller's, but they have
// spoken: the hangup stands.
func TestAHangupAfterAnAcknowledgementStands(t *testing.T) {
	r := newSilentRig(t, "en", true, quietConfig())
	r.session.emit(Event{Type: EventTypeCustomerSaid, Text: "okay", IsFinal: true, IsBackchannel: true,
		SpokenAt: time.Now()})
	r.bareHangup(goodbyeHangup)
	// The ending is armed before the phase moves; the result is sent after both.
	r.awaitResults(t, 1)
	if r.node() != "farewell" || !r.actions.isArmed() || r.refusals() != 0 {
		t.Errorf("node %q, armed %v, %d refusals: want the hangup run", r.node(), r.actions.isArmed(),
			r.refusals())
	}
}

// The anything-else cue does not follow this refusal: the next silence gets the
// ordinary cue.
func TestNoAnythingElseCueFollowsASilentCallersRefusal(t *testing.T) {
	r := newSilentRig(t, "en", true, quietConfig())
	r.answered(guardAnswers["en"].statement, [2]string{flow.ToolHangup, declinedHangup})
	r.awaitSends(t, "SendUserText,SendToolResultQuietly")
	settle()
	r.session.emit(Event{Type: EventTypeNoInput})
	cues := r.awaitUserTexts(t, 2)
	if cues[1] == anythingElseCue("en") || !strings.Contains(cues[1], "repeat the current question") {
		t.Errorf("cue = %q, want the silent-caller cue", cues[1])
	}
}

// A model that cannot answer without a turn has the goodbye's hangup and a
// repeated one run, as before the rule.
func TestASilentCallersHangupOnAModelThatAlwaysTakesATurn(t *testing.T) {
	t.Run("goodbye", func(t *testing.T) {
		r := newSilentRig(t, "en", false, quietConfig())
		r.answered(bye("en"), [2]string{flow.ToolHangup, goodbyeHangup})
		r.awaitLog(t, callerSilentPassedLog)
		waitFor(t, "the hangup to run", r.actions.isArmed)
	})
	t.Run("repeat", func(t *testing.T) {
		r := newSilentRig(t, "en", false, quietConfig())
		r.bareHangup(declinedHangup)
		r.awaitResults(t, 1)
		r.assertGoesOn(t)
		r.bareHangup(declinedHangup)
		r.awaitLog(t, callerSilentPassedLog)
		waitFor(t, "the hangup to run", r.actions.isArmed)
	})
}

// The refusal cannot go without a turn after another tool call of the response,
// whose result asks for one, or once the response has ended. A goodbye's hangup
// and a repeated one run there too, and the call ends.
func TestASilentCallersHangupWhoseRefusalNeedsATurnRuns(t *testing.T) {
	endsWithReason := func(t *testing.T, r *silentRig, refusals int, reason string) {
		t.Helper()
		r.awaitLog(t, callerSilentPassedLog)
		waitFor(t, "the hangup to run", r.actions.isArmed)
		r.lineTurnSays(guardClosingLines["en"])
		cdr := r.awaitEnd(t)
		if got := cdr.UserData["botReason"]; got != reason || r.node() != "farewell" || r.refusals() != refusals {
			t.Errorf("botReason %v, node %q, %d refusals: want %s, farewell and %d", got, r.node(),
				r.refusals(), reason, refusals)
		}
	}
	note := [2]string{"note", `{"value":"nobody spoke"}`}

	t.Run("goodbye after another tool", func(t *testing.T) {
		r := newSilentRig(t, "en", true, quietConfig())
		r.answered("Thank you, goodbye.", note, [2]string{flow.ToolHangup, goodbyeHangup})
		endsWithReason(t, r, 0, "CALLER_GOODBYE")
	})
	t.Run("repeat after another tool", func(t *testing.T) {
		r := newSilentRig(t, "en", true, quietConfig())
		for n := 1; n <= 2; n++ {
			r.started()
			r.toolCall("fc_n", note[0], note[1])
			r.toolCall("fc_h", flow.ToolHangup, declinedHangup)
			r.ended()
			if n == 1 {
				r.awaitResults(t, 2)
				r.assertGoesOn(t)
			}
		}
		endsWithReason(t, r, 1, "CALLER_DECLINED_MORE_HELP")
	})
	t.Run("goodbye whose hangup is late", func(t *testing.T) {
		r := newSilentRig(t, "en", true, quietConfig())
		r.answered("Thank you, goodbye.")
		r.toolCall("fc_h", flow.ToolHangup, goodbyeHangup)
		endsWithReason(t, r, 0, "CALLER_GOODBYE")
	})
}
