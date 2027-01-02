// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/echoprobe"
	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/media"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

//
// #1259: words that began over the bot's audio and that the measurement judged to
// be its own echo are no answer, so no interest is recorded on them.
//

// echoLeadFlow is leadGuardFlow with a third answer, which moves into a phase
// that declares a MEDIUM lead.
var echoLeadFlow = strings.NewReplacer(
	`"enum": ["agree", "decline"]`, `"enum": ["agree", "decline", "maybe"]`,
	`{"on": "TOOL_RESULT", "tool": "hangup", "target": "bye"}`,
	`{"on": "TOOL_RESULT", "tool": "classify", "condition": {"slot": "answer", "op": "EQ", "value": "maybe"}, "target": "undecided"},
				{"on": "TOOL_RESULT", "tool": "hangup", "target": "bye"}`,
	`"declined": {`, `"undecided": {"instruction": "Offer a callback.", "tools": ["note"],
			"lead": {"intent": "MEDIUM", "notes": "Undecided."}},
		"declined": {`).Replace(leadGuardFlow)

// heardAs is a measurement that has heard a call whose next interruption it
// judges as want: the bot's own audio echoDelaySlots late, that and then a
// caller over it, or nothing.
func heardAs(t *testing.T, want echoprobe.Verdict) *echoprobe.Monitor {
	t.Helper()
	const slots = 160
	start := time.Unix(1_000_000, 0)
	probe := echoprobe.New(echoprobe.Config{Start: start, Law: media.LawMu})
	if want != echoprobe.VerdictUnknown {
		bot := scriptedBot(slots)
		echo := echoOf(bot)
		r := rand.New(rand.NewSource(11))
		for k := range slots {
			probe.PushReference(bot[k], start.Add(time.Duration(k)*uplinkSlot))
			up := echo(k)
			if want == echoprobe.VerdictNotEcho && k >= slots-30 {
				up = randomFrame(r, 0x08)
			}
			probe.FeedUplink(up)
		}
	}
	if got := probe.Judge().Verdict; got != want {
		t.Fatalf("the measurement says %s, want %s", got, want)
	}
	return probe
}

// echoRig is a campaign call on a leg that plays when the test says so.
type echoRig struct{ tailRig }

func newEchoRig(t *testing.T, profile provider.Profile) echoRig {
	t.Helper()
	logs := &syncBuffer{}
	r := echoRig{tailRig{&guardedOpeningRig{sessionLogs: logs, leadRig: newLeadRig(t,
		leadRigOptions{profile: profile, flow: echoLeadFlow, sessionLogs: logs})}}}
	r.leg.manual()
	return r
}

// asks has the bot ask its question, 4 s of it, of which 0.9 s has played.
func (r echoRig) asks(t *testing.T) {
	t.Helper()
	r.started()
	r.send(provider.Event{Type: provider.EventTypeOutputTranscript, Text: "请问可以安排专员给您回电吗？", IsFinal: true})
	r.audio(200)
	r.leg.awaitQueued(t, 198)
	r.leg.play(45)
}

// hears makes the next interruption's verdict want.
func (r echoRig) hears(t *testing.T, want echoprobe.Verdict) { r.session.echo.Store(heardAs(t, want)) }

// cutBy has the question cut with the given verdict, by the utterance item,
// in the order qwen reports it: the cut first.
func (r echoRig) cutBy(t *testing.T, want echoprobe.Verdict, item string) {
	t.Helper()
	r.hears(t, want)
	r.cutThenSpeech(item)
	waitFor(t, "the question to be cut", func() bool { return r.leg.Pending() == 0 })
}

// answers has a response of its own make one tool call, and returns its answer.
func (r echoRig) answers(t *testing.T, tool, args string) string {
	t.Helper()
	before := len(r.model.recordedToolResults())
	r.started()
	r.call(fmt.Sprintf("fc_%d", before), tool, args)
	out := r.result(t, before+1)
	r.ended()
	return out
}

func (r echoRig) agreesNow(t *testing.T) string {
	t.Helper()
	return r.answers(t, "classify", `{"value":"agree"}`)
}

// assertEcho checks the n-th judged call was refused for the echo and nothing
// was recorded.
func (r echoRig) assertEcho(t *testing.T, n int, out, reason string) {
	t.Helper()
	r.assertRefused(t, out, reason)
	r.assertLine(t, n, "guard=B", "verdict=ECHO", "isRefused=true")
}

const (
	askAgain  = "完整地再问一遍"
	closeCall = "不要再问了"
	// askNothing is the refusal over an ending under way.
	askNothing = "通话正在结束,什么都不用再问"
	// noise is what an engine makes of an echo.
	noise = "嗯那个三点。"
)

// The case of the issue: the question is cut after 0.9 s by its own echo, the
// engine writes a few words down, and the model takes them for a yes.
func TestTheBotsOwnEchoIsNoAgreement(t *testing.T) {
	r := newEchoRig(t, provider.Profile{})
	r.asks(t)
	r.cutBy(t, echoprobe.VerdictEcho, "u1")
	r.final("u1", noise)
	r.assertEcho(t, 1, r.agreesNow(t), askAgain)
}

// What the caller turn began with, what the engine wrote down and what the
// model then called. Every tool is called on an echo; on the other cuts only
// the agreement, since the guard judges the four tools that record interest
// alike and the rest never reach it.
func TestInterestOnACutByItsVerdict(t *testing.T) {
	const noCut echoprobe.Verdict = ""
	type outcome struct {
		verdict   string
		isRefused bool
	}
	ran, echo := outcome{"WORDS", false}, outcome{"ECHO", true}
	declined := outcome{"DECLINED", true}
	blank, late := outcome{"BLANK_FINAL", true}, outcome{"NO_FINAL", true}
	words := []struct {
		name, text string
		isLate     bool
		// isAck says a cut with these words is a bare acknowledgement: a tool
		// that moves the call is refused for that first, on any cut (#403).
		isAck bool
		// want is the outcome by the cut's verdict.
		want map[echoprobe.Verdict]outcome
	}{
		{"unrelated words", noise, false, false, map[echoprobe.Verdict]outcome{
			echoprobe.VerdictEcho: echo, echoprobe.VerdictNotEcho: ran, echoprobe.VerdictUnknown: ran, noCut: ran}},
		{"a yes", "可以", false, true, map[echoprobe.Verdict]outcome{
			echoprobe.VerdictEcho: echo, echoprobe.VerdictNotEcho: ran, echoprobe.VerdictUnknown: ran, noCut: ran}},
		{"a longer yes", "可以，你安排吧。", false, false, map[echoprobe.Verdict]outcome{
			echoprobe.VerdictEcho: echo, echoprobe.VerdictNotEcho: ran, echoprobe.VerdictUnknown: ran, noCut: ran}},
		{"a refusal", "不用了，谢谢。", false, false, map[echoprobe.Verdict]outcome{
			echoprobe.VerdictEcho: declined, echoprobe.VerdictNotEcho: declined, echoprobe.VerdictUnknown: declined, noCut: declined}},
		{"blank", "", false, false, map[echoprobe.Verdict]outcome{
			echoprobe.VerdictEcho: echo, echoprobe.VerdictNotEcho: blank, echoprobe.VerdictUnknown: blank, noCut: blank}},
		{"none in time", "", true, false, map[echoprobe.Verdict]outcome{
			echoprobe.VerdictEcho: echo, echoprobe.VerdictNotEcho: late, echoprobe.VerdictUnknown: late, noCut: late}},
	}
	tools := []struct {
		tool, args string
		// lead is what the call records when it runs, isInterest whether the
		// guard judges it.
		lead       string
		isInterest bool
	}{
		{"classify", `{"value":"agree"}`, "HIGH", true},
		{"classify", `{"value":"maybe"}`, "MEDIUM", true},
		{flow.ToolRecordLead, `{"intent":"HIGH","notes":"n"}`, "HIGH", true},
		{flow.ToolRecordLead, `{"intent":"MEDIUM","notes":"n"}`, "MEDIUM", true},
		{"classify", `{"value":"decline"}`, "LOW", false},
		{flow.ToolRecordLead, `{"intent":"LOW","notes":"n"}`, "LOW", false},
		{flow.ToolRecordLead, `{"intent":"NONE","notes":"n"}`, "NONE", false},
		{flow.ToolRecordLead, `{"intent":"DO_NOT_CALL","notes":"n"}`, "DO_NOT_CALL", false},
		{flow.ToolHangup, `{"reason":"CALLER_ASKED_TO_END"}`, "", false},
	}
	for _, cut := range []echoprobe.Verdict{echoprobe.VerdictEcho, echoprobe.VerdictNotEcho, echoprobe.VerdictUnknown, noCut} {
		for _, w := range words {
			for i, call := range tools {
				if cut != echoprobe.VerdictEcho && i > 0 {
					continue
				}
				name := fmt.Sprintf("%s/%s/%s %s", cut, w.name, call.tool, call.args)
				if cut == noCut {
					name = "no cut" + name
				}
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					r := newEchoRig(t, provider.Profile{})
					r.asks(t)
					if cut == noCut {
						r.ended()
						r.leg.play(r.leg.Pending())
						r.callerSpoke("u1")
					} else {
						r.cutBy(t, cut, "u1")
					}
					if w.isLate {
						// Whichever wait the call makes runs out at once.
						r.cut.expire()
						r.finalWait.expire()
					} else {
						r.final("u1", w.text)
					}
					out := r.answers(t, call.tool, call.args)

					var want []string
					if call.lead != "" {
						want = []string{call.lead}
					}
					wantOK, wantLines := `"ok":"1"`, 0
					switch {
					case w.isAck && cut != noCut && call.tool != flow.ToolRecordLead:
						want, wantOK = nil, `"ok":"0"`
					case call.isInterest:
						wantLines = 1
						o := w.want[cut]
						r.assertLine(t, 1, "verdict="+o.verdict, fmt.Sprintf("isRefused=%v", o.isRefused))
						if o.isRefused {
							want, wantOK = nil, `"ok":"0"`
						}
					}
					if !strings.Contains(out, wantOK) {
						t.Errorf("tool result = %s, want %s", out, wantOK)
					}
					if got := r.leads.intents(); !slices.Equal(got, want) {
						t.Errorf("leads written = %v, want %v", got, want)
					}
					if got := len(r.guardLines()); got != wantLines {
						t.Errorf("%d decision lines, want %d", got, wantLines)
					}
				})
			}
		}
	}
}

func TestAYesAfterAnEchoIsRecorded(t *testing.T) {
	t.Run("once asked again", func(t *testing.T) {
		r := newEchoRig(t, provider.Profile{})
		r.asks(t)
		r.cutBy(t, echoprobe.VerdictEcho, "u1")
		r.final("u1", noise)
		r.assertEcho(t, 1, r.agreesNow(t), askAgain)
		r.asks(t)
		r.ended()
		r.leg.play(r.leg.Pending())
		r.callerSpoke("u2")
		r.final("u2", "可以")
		r.assertAgreed(t, r.agreesNow(t))
	})
	t.Run("as words of its own before the response", func(t *testing.T) {
		r := newEchoRig(t, provider.Profile{})
		r.asks(t)
		r.cutBy(t, echoprobe.VerdictEcho, "u1")
		r.final("u1", noise)
		r.callerSpoke("u2")
		r.final("u2", "可以")
		r.assertAgreed(t, r.agreesNow(t))
		r.assertLine(t, 1, "verdict=WORDS", "callerTurn=2")
	})
}

// A short question is over before the barge-in guard is, so its echo cuts
// nothing, comes back whole and is answered by the engine all the same. Only
// the verdict ECHO refuses it.
func TestAnEchoInsideTheBargeInGuardIsNoAgreement(t *testing.T) {
	for _, verdict := range []echoprobe.Verdict{echoprobe.VerdictEcho, echoprobe.VerdictNotEcho, echoprobe.VerdictUnknown} {
		t.Run(string(verdict), func(t *testing.T) {
			r := newEchoRig(t, provider.Profile{})
			r.session.cfg.BargeGuard = time.Hour
			r.asks(t)
			r.hears(t, verdict)
			r.saysInsideTheGuard(t, "u1", "请问您看可以吗？")
			r.ended()
			r.leg.play(r.leg.Pending())
			out := r.agreesNow(t)
			if verdict != echoprobe.VerdictEcho {
				r.assertAgreed(t, out)
				return
			}
			r.assertEcho(t, 1, out, askAgain)
			if r.leg.clears() != 0 {
				t.Error("the ignored speech cut the bot")
			}
		})
	}
}

// An echo is no answer at all: unlike words that were not caught, a later
// response on the same caller turn is refused too, and is the same echo turn
// to the bound.
func TestALaterResponseOnAnEchoIsRefusedToo(t *testing.T) {
	r := newEchoRig(t, provider.Profile{})
	r.asks(t)
	r.cutBy(t, echoprobe.VerdictEcho, "u1")
	r.final("u1", "")
	for n := 1; n <= 4; n++ {
		r.assertEcho(t, n, r.agreesNow(t), askAgain)
	}
}

// On a loudspeaker the question asked again is cut by its echo again: the third
// such turn closes the call. Words of the caller's own are still an answer.
func TestTheThirdEchoTurnClosesTheCall(t *testing.T) {
	r := newEchoRig(t, provider.Profile{})
	for n, reason := range []string{askAgain, askAgain, closeCall} {
		item := fmt.Sprintf("u%d", n+1)
		r.asks(t)
		r.cutBy(t, echoprobe.VerdictEcho, item)
		r.final(item, noise)
		out := r.agreesNow(t)
		r.assertEcho(t, n+1, out, reason)
		if isAsked := strings.Contains(out, "Offer the renewal."); isAsked == (reason == closeCall) {
			t.Errorf("turn %d: tool result = %s, phase instruction present = %v", n+1, out, isAsked)
		}
	}
	r.callerSpoke("u4")
	r.final("u4", "可以")
	r.assertAgreed(t, r.agreesNow(t))
}

// Over an ending under way an echo is refused as a refusal is, also on a call
// marked as answered by a machine, whose own refusal does not hold there.
func TestOverAnEndingUnderwayAnEchoIsRefused(t *testing.T) {
	for _, words := range []string{noise, "请在提示音后录制留言"} {
		t.Run(words, func(t *testing.T) {
			r := newEchoRig(t, provider.Profile{})
			r.asks(t)
			r.actions.mu.Lock()
			r.actions.isEndingLocked = true
			r.actions.mu.Unlock()
			r.cutBy(t, echoprobe.VerdictEcho, "u1")
			r.final("u1", words)
			r.assertEcho(t, 1, r.answers(t, flow.ToolRecordLead, `{"intent":"HIGH","notes":"n"}`), askNothing)
			r.assertLine(t, 1, "isEndingUnderway=true")
		})
	}
}

// A machine's mark keeps its own refusal where it refuses.
func TestAMachinesMarkComesBeforeTheEcho(t *testing.T) {
	r := newEchoRig(t, provider.Profile{})
	r.asks(t)
	r.cutBy(t, echoprobe.VerdictEcho, "u1")
	r.final("u1", "请在提示音后录制留言")
	r.assertRefused(t, r.agreesNow(t), "录音或自动助理")
	r.assertLine(t, 1, "verdict=MACHINE_WORDING", "isRefused=true")
}

// The mark refuses nothing by its wording alone once the call is ending, and
// the echo does: a later call of the response the mark has refused is still on
// the echo.
func TestAnEchoOutlivesAMachinesMarkInItsResponse(t *testing.T) {
	r := newEchoRig(t, provider.Profile{})
	r.asks(t)
	r.cutBy(t, echoprobe.VerdictEcho, "u1")
	r.final("u1", "请在提示音后录制留言")
	r.started()
	r.call("fc_1", "classify", `{"value":"agree"}`)
	r.assertRefused(t, r.result(t, 1), "录音或自动助理")
	r.actions.mu.Lock()
	r.actions.isEndingLocked = true
	r.actions.mu.Unlock()
	r.call("fc_2", flow.ToolRecordLead, `{"intent":"HIGH","notes":"n"}`)
	r.assertEcho(t, 2, r.result(t, 2), askNothing)
	r.assertLine(t, 2, "isSameResponse=true", "isEndingUnderway=true")
}

// The opening not heard keeps its own refusal.
func TestAnOpeningCutByItsEchoIsSaidAgain(t *testing.T) {
	r := newLaterRig(t, provider.Profile{}, "zh", false)
	r.telling(t, 1, false)
	r.guardPasses()
	r.session.echo.Store(heardAs(t, echoprobe.VerdictEcho))
	r.cutThenSpeech("u1")
	waitFor(t, "the opening to be cut", func() bool { return r.leg.Pending() == 0 })
	r.assertRefused(t, r.agrees(t, "u1", noise), "开场白会再对他说一遍")
	r.assertLine(t, 1, "guard=A", "verdict=OPENING_UNHEARD")
}

// Whoever cuts, and in whichever order it is reported, the echo marks the
// utterance that cut and no other.
func TestAnEchoMarksTheUtteranceThatCut(t *testing.T) {
	t.Run("the speech first, the session cuts", func(t *testing.T) {
		r := newEchoRig(t, provider.Profile{})
		r.asks(t)
		r.hears(t, echoprobe.VerdictEcho)
		r.speechThenCut("u1")
		r.final("u1", noise)
		r.assertEcho(t, 1, r.agreesNow(t), askAgain)
		if got := r.sessionLogs.String(); !strings.Contains(got, "the caller took the floor back") {
			t.Error("the session did not cut")
		}
	})
	t.Run("the speech first, with no item ids", func(t *testing.T) {
		r := newEchoRig(t, provider.Profile{})
		r.asks(t)
		r.hears(t, echoprobe.VerdictEcho)
		r.callerSpoke("")
		r.final("", noise)
		r.assertEcho(t, 1, r.agreesNow(t), askAgain)
	})
	t.Run("the speech first, the engine cuts", func(t *testing.T) {
		r := newEchoRig(t, provider.Profile{})
		r.session.cfg.BargeGuard = time.Hour
		r.asks(t)
		r.hears(t, echoprobe.VerdictEcho)
		r.speechThenCut("u1")
		r.final("u1", noise)
		r.assertEcho(t, 1, r.agreesNow(t), askAgain)
		if got := r.sessionLogs.String(); !strings.Contains(got, "the provider took the floor back") {
			t.Error("the engine did not cut")
		}
	})
	// openai holds the speech: it takes the floor once its words are known,
	// here after it has stopped and the caller has begun to speak again.
	for _, isMarked := range []bool{true, false} {
		t.Run(fmt.Sprintf("held speech, the echo answered %v", isMarked), func(t *testing.T) {
			r := newEchoRig(t, provider.OpenAIProfile())
			r.asks(t)
			r.hears(t, echoprobe.VerdictEcho)
			r.callerSpoke("u1")
			waitFor(t, "the echo to be held", func() bool {
				return strings.Contains(r.sessionLogs.String(), "holding speech over the bot's audio")
			})
			r.hears(t, echoprobe.VerdictNotEcho) // the caller, from here on
			r.speechStarted("u2")
			r.final("u1", noise)
			waitFor(t, "the echo's turn to be asked for", func() bool { return len(r.hold.answers()) == 1 })
			if isMarked {
				r.assertEcho(t, 1, r.agreesNow(t), askAgain)
				return
			}
			r.speechStopped("u2")
			r.final("u2", "可以，你安排吧。")
			waitFor(t, "the caller's turn to be asked for", func() bool { return len(r.hold.answers()) == 2 })
			r.assertAgreed(t, r.agreesNow(t))
		})
	}
	// An echo ends only after the audio it echoes: the question has played out
	// by the time the held words are known, and the speech cuts nothing.
	for _, verdict := range []echoprobe.Verdict{echoprobe.VerdictEcho, echoprobe.VerdictNotEcho, echoprobe.VerdictUnknown} {
		t.Run(fmt.Sprintf("held speech over a question that plays out, %s", verdict), func(t *testing.T) {
			r := newEchoRig(t, provider.OpenAIProfile())
			r.asks(t)
			r.ended()
			r.hears(t, verdict)
			r.callerSpoke("u1")
			waitFor(t, "the speech to be held", func() bool {
				return strings.Contains(r.sessionLogs.String(), "holding speech over the bot's audio")
			})
			r.leg.play(r.leg.Pending())
			r.final("u1", noise)
			waitFor(t, "the turn to be asked for", func() bool { return len(r.hold.answers()) == 1 })
			if out := r.agreesNow(t); verdict == echoprobe.VerdictEcho {
				r.assertEcho(t, 1, out, askAgain)
			} else {
				r.assertAgreed(t, out)
			}
			if strings.Contains(r.sessionLogs.String(), "took the floor back") {
				t.Error("the speech cut the bot; the question should have played out")
			}
		})
	}
	t.Run("an earlier turn's audio", func(t *testing.T) {
		r := newEchoRig(t, provider.Profile{})
		r.asks(t)
		r.ended()
		r.started()
		r.cutBy(t, echoprobe.VerdictEcho, "u1")
		r.final("u1", noise)
		r.assertEcho(t, 1, r.agreesNow(t), askAgain)
	})
	// The engine's word that it cancelled the question comes once the reply to
	// the echo has begun: that reply's turn is the echo's, the next is not.
	t.Run("an earlier turn's audio, told late", func(t *testing.T) {
		r := newEchoRig(t, provider.Profile{})
		r.session.cfg.BargeGuard = time.Hour
		r.asks(t)
		r.callerSpoke("u1")
		r.final("u1", noise)
		r.started()
		r.hears(t, echoprobe.VerdictEcho)
		r.send(provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech})
		waitFor(t, "the question to be cut", func() bool { return r.leg.Pending() == 0 })
		r.cut.expire() // no transcript is to come for this cut
		r.agree("fc_1")
		r.assertEcho(t, 1, r.result(t, 1), askAgain)
		r.ended()
		r.callerSpoke("u2")
		r.final("u2", "可以")
		r.assertAgreed(t, r.agreesNow(t))
	})
	// The same late word, but the cut came before its speech was told: the
	// reply in progress answers what the caller had said before the question,
	// and the echo is the utterance that starts next.
	t.Run("an earlier turn's audio, told late and before the speech", func(t *testing.T) {
		r := newEchoRig(t, provider.Profile{})
		r.callerSpoke("u0")
		r.final("u0", "你说吧。")
		r.asks(t)
		r.started()
		r.cutBy(t, echoprobe.VerdictEcho, "u1")
		r.final("u1", noise)
		r.assertEcho(t, 1, r.agreesNow(t), askAgain)
		r.assertLine(t, 1, "callerTurn=2")
	})
	// An engine that cut and reported no speech for it leaves no mark on what
	// the caller says later.
	t.Run("the speech never told", func(t *testing.T) {
		r := newEchoRig(t, provider.Profile{})
		r.asks(t)
		r.hears(t, echoprobe.VerdictEcho)
		r.send(provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech})
		waitFor(t, "the mark to wait for its speech", func() bool {
			r.session.ct.mu.Lock()
			defer r.session.ct.mu.Unlock()
			if r.session.ct.echoCutAt.IsZero() {
				return false
			}
			r.session.ct.echoCutAt = r.session.ct.echoCutAt.Add(-2 * openingCutWindow)
			return true
		})
		r.callerSpoke("u1")
		r.final("u1", "可以，你安排吧。")
		r.assertAgreed(t, r.agreesNow(t))
	})
}

// The same from audio to refusal, on the session's real uplink: the bot's audio
// comes back 400 ms late, the measurement judges the cut and the guard the
// tool. The suppressor changes nothing about it.
func TestAnEchoHeardOnTheUplinkRefusesTheInterest(t *testing.T) {
	const slots = 160
	bot := scriptedBot(slots)
	for _, isSuppressed := range []bool{false, true} {
		t.Run(fmt.Sprintf("suppressed %v", isSuppressed), func(t *testing.T) {
			leg := &tapLeg{fakeLeg: newFakeLeg(media.LawMu)}
			v := startVirtualPumpWith(t, leg, leg.frames, provider.OpenAIProfile(), func(s *Session) {
				s.cfg.IsEchoSuppressionEnabled = isSuppressed
			})
			awaitTap(t, leg)
			playScripted(t, v, leg, bot, 0, slots, echoOf(bot))

			leg.holdFrames(3)
			v.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
			v.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: make([]byte, media.FrameSamples*8)}
			v.model.events <- provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech}
			v.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: "u1"}
			v.model.events <- provider.Event{Type: provider.EventTypeSpeechStopped, ItemID: "u1"}
			v.model.events <- provider.Event{Type: provider.EventTypeInputTranscript, ItemID: "u1", Text: noise, IsFinal: true}
			v.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
			v.model.events <- provider.Event{Type: provider.EventTypeToolCall, ToolCallID: "fc_1",
				ToolName: "classify", ToolArgs: `{"value":"agree"}`}
			call := awaitBridgeEvent(t, v.session, EventTypeToolCall)

			h := newLeadRig(t, leadRigOptions{})
			out, _, _, isRefused := h.o.refusesInterest(call, &interestGuard{}, v.session, h.runtime, h.actions, discard())
			if !isRefused || !strings.Contains(out, askAgain) {
				t.Errorf("refused = %v, tool result = %s, want it refused as an echo", isRefused, out)
			}
			if line := floorLine(t, v, "the provider took the floor back"); !strings.Contains(line, `"isEchoLikely":true`) {
				t.Errorf("interruption line %q is not judged an echo", line)
			}
		})
	}
}

// Inside the barge-in guard the echo has only just begun to come back: the
// question has played for 760 ms and returns 400 ms late, after a silence. That
// is enough for the measurement to know it.
func TestAnEchoJustBegunIsKnownInsideTheGuard(t *testing.T) {
	const silent, said = 100, 38
	bot := append(make([][]byte, silent), scriptedBot(said)...)
	leg := &tapLeg{fakeLeg: newFakeLeg(media.LawMu)}
	v := startVirtualPumpWith(t, leg, leg.frames, provider.OpenAIProfile(), func(s *Session) {
		s.cfg.BargeGuard = time.Hour
	})
	awaitTap(t, leg)
	playScripted(t, v, leg, bot, 0, silent+said, echoOf(bot))
	// Onto an idle leg, which is what the guard is measured from.
	v.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	v.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: make([]byte, media.FrameSamples*8)}
	waitFor(t, "the bot to be heard", func() bool {
		v.session.mu.Lock()
		defer v.session.mu.Unlock()
		return !v.session.audibleSince.IsZero()
	})
	leg.holdFrames(3)
	v.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: "u1"}
	awaitBridgeEvent(t, v.session, EventTypeCallerSpeech)
	if line := floorLine(t, v, ignoredInGuardLine); !strings.Contains(line, `"isEchoLikely":true`) {
		t.Errorf("the ignored speech %q is not judged an echo", line)
	}
}
