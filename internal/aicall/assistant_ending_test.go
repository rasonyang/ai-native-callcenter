// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/obs"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

// #743: a call the rule recognises as a phone's call assistant playing the
// customer is ended through global.closingTarget, waiting for the bot's reply
// in progress, never over an ending under way, and keeps no HIGH or MEDIUM
// lead. Each test is a campaign call on leadGuardFlow (closingTarget "bye",
// announce 「再见。」) through drive, with the scripted assistant of
// assistant_shape_test.go on the callee's side.

// linelessLeadFlow is leadGuardFlow whose closing target has no line of its
// own (#739); noTargetLeadFlow has no closing target at all.
var (
	linelessLeadFlow = strings.Replace(leadGuardFlow, `"announce": {"en": "Goodbye.", "zh": "再见。"}, `, "", 1)
	noTargetLeadFlow = strings.Replace(leadGuardFlow, `, "closingTarget": "bye"`, "", 1)
)

const (
	assistantEndingLog = "a call assistant playing the customer answered; ending the call through " +
		"the flow's closing target"
	assistantWaitLog      = "a call assistant playing the customer was recognised; waiting for the bot to finish its turn"
	assistantUnderwayLog  = "this changes nothing"
	assistantNoTargetLog  = "the flow has no closing target; the call is marked and runs on"
	assistantBackstopLog  = "the bot held the floor with no progress for the whole wait for a call assistant's ending"
	assistantProgressLog  = "a call assistant's ending is still waiting: the bot is still taking its turn"
	assistantPendingLog   = "this changes nothing unless the transfer never runs"
	assistantWithdrawnLog = "lead withdrawn: a call assistant played the customer on this call"
)

// The two variants are what they say: each replacement found its text.
func TestTheAssistantEndingFlowsAreWhatTheySay(t *testing.T) {
	for name, f := range map[string]string{"lineless": linelessLeadFlow, "targetless": noTargetLeadFlow} {
		if f == leadGuardFlow {
			t.Fatalf("the %s flow is leadGuardFlow: the replacement found nothing", name)
		}
		if _, err := flow.Load([]byte(f)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if strings.Contains(linelessLeadFlow, "再见") || !strings.Contains(linelessLeadFlow, `"closingTarget": "bye"`) {
		t.Error("the lineless flow still has the line, or lost its closing target")
	}
	if strings.Contains(noTargetLeadFlow, "closingTarget") {
		t.Error("the targetless flow still has a closing target")
	}
}

// newShapeRig is newLeadRig whose orchestrator counts under a provider name
// of the test's own: the counts are global, and a call whose count lands after
// its test has moved on must not be read as the next test's.
func newShapeRig(t *testing.T, opts leadRigOptions) *leadRig {
	t.Helper()
	opts.profileName = "qwen-" + strings.ReplaceAll(t.Name(), "/", "-")
	return newLeadRig(t, opts)
}

// exchange is one callee turn heard in full: the utterance, its final, and the
// bot's reply played to its end.
func (r *leadRig) exchange(item, callee string) {
	r.callerSpoke(item)
	r.final(item, callee)
	r.started()
	r.speaks(botReply)
	r.ended()
}

// assistantUpToItsLastTurn plays the scripted assistant's first four turns,
// each answered, and the fifth utterance's speech, whose final the test sends.
func (r *leadRig) assistantUpToItsLastTurn() {
	script := assistantScript()
	for i, line := range script[:4] {
		r.exchange("a"+string(rune('1'+i)), line)
	}
	r.callerSpoke("a5")
}

// lastAssistantFinal is the fifth turn's final: the one the rule fires on.
func (r *leadRig) lastAssistantFinal() { r.final("a5", assistantScript()[4]) }

// playLine plays the closing line's own turn to its end.
func (r *leadRig) playLine(text string) {
	r.send(provider.Event{Type: provider.EventTypeResponseStarted, IsSpokenLine: true})
	r.speaks(text)
	r.ended()
}

// shapeCount is how many recognised calls a test added, by rule and outcome,
// on the rig's provider.
func (r *leadRig) shapeCount(t *testing.T, before map[string]int64, rule, outcome string) int64 {
	t.Helper()
	key := rule + "/" + outcome + "/" + r.o.cfg.Profile.Name
	return readAssistantShapeCalls(t)[key] - before[key]
}

// assertOneCount checks the call was counted once, with this rule and outcome:
// it waits for the count, which drive makes once it has decided, and then
// checks there is no other.
func (r *leadRig) assertOneCount(t *testing.T, before map[string]int64, rule, outcome string) {
	t.Helper()
	waitFor(t, "the call's count", func() bool { return r.shapeCount(t, before, rule, outcome) >= 1 })
	var total int64
	for key, n := range readAssistantShapeCalls(t) {
		if strings.HasSuffix(key, "/"+r.o.cfg.Profile.Name) {
			total += n - before[key]
		}
	}
	if got := r.shapeCount(t, before, rule, outcome); got != 1 || total != 1 {
		t.Errorf("%s/%s counted %d times, %d counts in all; want one", rule, outcome, got, total)
	}
}

// awaitDriveDone waits for drive to return, which it does once the call has
// ended and whatever it was doing is done.
func (r *leadRig) awaitDriveDone(t *testing.T) {
	t.Helper()
	select {
	case <-r.done:
	case <-time.After(2 * time.Second):
		t.Fatal("drive did not return after the call ended")
	}
}

// isFinished reports whether the bot ended the call with the flow's ending.
func (r *leadRig) isFinished() bool {
	return r.sw.indexOf("set chan-9 aicc_bot_finished=FLOW_END") >= 0
}

// A recognised call is ended through the closing target, once: its announce
// is said as a closing line, the ending is locked, and the call ends once the
// line has been heard. No lead is written.
func TestARecognisedCallEndsThroughTheClosingTargetsLine(t *testing.T) {
	before := readAssistantShapeCalls(t)
	r := newShapeRig(t, leadRigOptions{})
	r.assistantUpToItsLastTurn()
	r.lastAssistantFinal()

	waitFor(t, "the closing line", func() bool { return len(r.model.spokenLines()) == 1 })
	if got := r.model.spokenLines(); !slices.Equal(got, []string{"再见。"}) {
		t.Errorf("spoken = %v, want the closing target's announce", got)
	}
	if got := r.model.spokenLinesClosing(); len(got) != 1 || !got[0] {
		t.Errorf("the announce was not asked for as a closing line: %v", got)
	}
	if r.node() != "bye" || !r.actions.isArmed() {
		t.Errorf("node %q, armed %v; want the closing target, armed", r.node(), r.actions.isArmed())
	}
	waitFor(t, "the ending to be locked", r.actions.isEndingDecided)

	r.playLine("再见。")
	waitFor(t, "the call to end", r.session.isClosed)
	if !r.isFinished() {
		t.Errorf("the switch saw %v, want the flow's ending", r.sw.recorded())
	}
	if n := r.logs.count(assistantEndingLog); n != 1 {
		t.Errorf("%d ending lines, want one:\n%s", n, r.logs.String())
	}
	r.assertOneCount(t, before, obs.AssistantShapeRuleShape, obs.AssistantShapeOutcomeEnded)
	r.assertMarked(t, obs.MachineCustomerPlayingAssistant)
	if got := r.leads.intents(); len(got) != 0 {
		t.Errorf("leads written = %v, want none", got)
	}
	// The mark reaches the row the bot writes as a machine-answered call's
	// (#664): its kind is CUSTOMER_PLAYING_ASSISTANT.
	if got := r.awaitEnd(t).UserData["botMachineKind"]; got != obs.MachineCustomerPlayingAssistant {
		t.Errorf("userData.botMachineKind = %v, want %s", got, obs.MachineCustomerPlayingAssistant)
	}
}

// A closing target with no line of its own ends the recognised call in
// silence (#739): nothing is said, no goodbye is asked for, and the call ends
// once what is queued has played.
func TestARecognisedCallEndsInSilenceAtALinelessTarget(t *testing.T) {
	before := readAssistantShapeCalls(t)
	r := newShapeRig(t, leadRigOptions{flow: linelessLeadFlow})
	r.assistantUpToItsLastTurn()
	r.lastAssistantFinal()

	waitFor(t, "the call to end", r.session.isClosed)
	r.awaitDriveDone(t)
	if !r.isFinished() {
		t.Errorf("the switch saw %v, want the flow's ending", r.sw.recorded())
	}
	if got := r.model.spokenLines(); len(got) != 0 {
		t.Errorf("spoken = %v, want nothing", got)
	}
	for _, cue := range r.model.recordedUserText() {
		if strings.Contains(cue, "道别") {
			t.Errorf("a goodbye was asked for: %q", cue)
		}
	}
	if r.node() != "bye" {
		t.Errorf("node = %q, want the closing target", r.node())
	}
	if !strings.Contains(r.logs.String(), "nothing is asked of the model") {
		t.Errorf("the silent ending was not taken:\n%s", r.logs.String())
	}
	r.assertOneCount(t, before, obs.AssistantShapeRuleShape, obs.AssistantShapeOutcomeEnded)
}

// The ending waits for the bot's reply in progress: nothing is said over it,
// and the closing line is asked for once the caller has heard the reply.
func TestTheEndingWaitsForTheReplyInProgress(t *testing.T) {
	r := newShapeRig(t, leadRigOptions{})
	r.assistantUpToItsLastTurn()
	r.started()
	r.speaks("这个问题我来为您解答。")
	r.lastAssistantFinal()

	r.awaitLog(t, assistantWaitLog)
	if got := r.model.spokenLines(); len(got) != 0 {
		t.Fatalf("spoken = %v over the reply in progress", got)
	}
	r.ended()
	waitFor(t, "the closing line", func() bool { return len(r.model.spokenLines()) == 1 })
	if r.node() != "bye" {
		t.Errorf("node = %q, want the closing target", r.node())
	}
	if n := r.logs.count(assistantEndingLog); n != 1 {
		t.Errorf("%d ending lines, want one", n)
	}
}

// waits are the durations drive's clock has been asked for and not fired.
func (c *manualClock) pendingWaits() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []time.Duration
	for _, w := range c.waits {
		out = append(out, w.d)
	}
	return out
}

// awaitWait waits for drive to ask its clock for a wait of d.
func (c *manualClock) awaitWait(t *testing.T, d time.Duration) {
	t.Helper()
	waitFor(t, fmt.Sprintf("a wait of %v", d), func() bool { return slices.Contains(c.pendingWaits(), d) })
}

// A floor that is stuck does not keep a recognised call: a response open that
// queues nothing for the whole wait is ended at the backstop. The closing line
// pre-empts it; a target with no line seals the call and ends it once the
// stuck turn is over and what it queued has played, not at once.
func TestTheBackstopEndsARecognisedCallOnAStuckFloor(t *testing.T) {
	for _, tc := range []struct {
		name, flow string
		isLineless bool
	}{
		{"closing line", leadGuardFlow, false},
		{"no line", linelessLeadFlow, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := readAssistantShapeCalls(t)
			clock := &manualClock{}
			r := newShapeRig(t, leadRigOptions{flow: tc.flow, clock: clock})
			r.assistantUpToItsLastTurn()
			// A response opens and makes nothing.
			r.started()
			r.lastAssistantFinal()
			r.awaitLog(t, assistantWaitLog)

			clock.fire(t, assistantFloorWait)
			r.awaitLog(t, assistantBackstopLog)
			if tc.isLineless {
				waitFor(t, "the ending to be locked", r.actions.isEndingDecided)
				if r.session.isClosed() {
					t.Fatal("the call ended over the stuck turn; the drain watch should end it")
				}
				if !r.session.isSealedNow() {
					t.Error("the call was not sealed")
				}
				r.ended()
				waitFor(t, "the call to end", r.session.isClosed)
				r.awaitDriveDone(t)
				if got := r.model.spokenLines(); len(got) != 0 {
					t.Errorf("spoken = %v, want nothing", got)
				}
				if !strings.Contains(r.logs.String(), silentEndingLog) {
					t.Errorf("the call did not end by the silent ending's drain watch:\n%s", r.logs.String())
				}
			} else {
				waitFor(t, "the closing line", func() bool { return len(r.model.spokenLines()) == 1 })
				waitFor(t, "the ending to be locked", r.actions.isEndingDecided)
			}
			r.assertOneCount(t, before, obs.AssistantShapeRuleShape, obs.AssistantShapeOutcomeEnded)
		})
	}
}

// A reply longer than the wait plays to its end before the ending: the
// backstop covers the audio queued for the caller, and audio played since it
// was set is progress that keeps the ending waiting. The closing line comes
// only once the caller has heard the whole reply.
func TestALongReplyPlaysToItsEndBeforeTheEnding(t *testing.T) {
	clock := &manualClock{}
	r := newShapeRig(t, leadRigOptions{clock: clock})
	r.assistantUpToItsLastTurn()
	r.started()
	r.speaks("这个问题我来为您详细解答一下。")
	// Fifteen seconds of the reply are queued for the caller.
	r.leg.holdFrames(750)
	r.lastAssistantFinal()
	r.awaitLog(t, assistantWaitLog)
	// The backstop covers what is queued, plus the drain margin.
	clock.awaitWait(t, 15*time.Second+lineDrainMargin)
	r.ended()

	// Eleven seconds of it have played when the backstop comes due.
	r.leg.holdFrames(200)
	clock.fire(t, 15*time.Second+lineDrainMargin)
	r.awaitLog(t, assistantProgressLog)
	clock.awaitWait(t, assistantFloorWait)
	if got := r.model.spokenLines(); len(got) != 0 {
		t.Fatalf("spoken = %v while the reply still played", got)
	}
	if strings.Contains(r.logs.String(), assistantBackstopLog) {
		t.Fatal("the backstop took a reply that was playing for a stuck floor")
	}

	// The rest plays; the ending follows the reply's own playback.
	r.leg.holdFrames(0)
	waitFor(t, "the closing line", func() bool { return len(r.model.spokenLines()) == 1 })
	if n := r.logs.count(assistantEndingLog); n != 1 || strings.Contains(r.logs.String(), "isForced=true") {
		t.Errorf("%d ending lines, or a forced one:\n%s", n, r.logs.String())
	}
}

// After the hit every call that would record an interest is refused, while
// the ending waits and over the ending too, unlike a call marked by wording
// alone (TestOverAnEndingUnderwayAMachinesMarkDoesNotRefuse). No lead is
// written.
func TestAGuardedCallAfterTheHitIsRefusedOverTheEndingToo(t *testing.T) {
	r := newShapeRig(t, leadRigOptions{})
	r.assistantUpToItsLastTurn()
	r.started()
	r.speaks("好的，这个套餐很适合您。")
	r.lastAssistantFinal()
	r.awaitLog(t, assistantWaitLog)

	// The reply in progress moves into the HIGH phase.
	r.agree("fc_1")
	r.assertRefused(t, r.result(t, 1), "不是客户本人")
	r.assertLine(t, 1, "tool=classify", "verdict=ASSISTANT_SHAPE", "isRefused=true",
		"isEndingUnderway=false", "isAssistantShape=true")
	r.ended()
	// The refusal asked for a turn; the ending waits for that one too.
	r.started()
	r.speaks("好的，那我们先不办理。")
	r.ended()
	waitFor(t, "the closing line", func() bool { return len(r.model.spokenLines()) == 1 })

	// The closing line's response records a HIGH lead: refused over the
	// ending under way.
	r.send(provider.Event{Type: provider.EventTypeResponseStarted, IsSpokenLine: true})
	r.call("fc_2", flow.ToolRecordLead, `{"intent":"HIGH","notes":"wants it"}`)
	out := r.result(t, 2)
	if !strings.Contains(out, `"ok":"0"`) || !strings.Contains(out, "不是客户本人") {
		t.Errorf("record_lead over the ending = %s, want a refusal", out)
	}
	r.assertLine(t, 2, "tool=record_lead", "verdict=ASSISTANT_SHAPE", "isRefused=true",
		"isEndingUnderway=true", "isAssistantShape=true")
	if got := r.leads.intents(); len(got) != 0 {
		t.Errorf("leads written = %v, want none", got)
	}
}

// A HIGH or MEDIUM lead the call recorded before the hit is withdrawn to NONE
// at the hit, so the attempt finishes with no lead above LOW; from then on a
// HIGH or MEDIUM lead is not stored whoever writes it, and a LOW one is.
func TestAnEarlierInterestIsWithdrawnAtTheHit(t *testing.T) {
	for _, intent := range []string{flow.LeadHigh, flow.LeadMedium} {
		t.Run(intent, func(t *testing.T) {
			r := newShapeRig(t, leadRigOptions{
				flow: strings.Replace(leadGuardFlow, `"intent": "HIGH"`, `"intent": "`+intent+`"`, 1)})
			r.callerSpoke("u1")
			r.final("u1", "好的，可以办。")
			r.started()
			r.speaks("好的，已经为您登记。")
			r.agree("fc_1")
			r.ended()
			if out := r.result(t, 1); !strings.Contains(out, `"ok":"1"`) || r.node() != "agreed" {
				t.Fatalf("the agreement did not run: node %q, result %s", r.node(), out)
			}
			r.started()
			r.speaks(botReply)
			r.ended()
			for i, q := range assistantQuestions {
				item := "q" + string(rune('1'+i))
				if i < len(assistantQuestions)-1 {
					r.exchange(item, q)
					continue
				}
				r.callerSpoke(item)
				r.final(item, q)
			}

			waitFor(t, "the closing line", func() bool { return len(r.model.spokenLines()) == 1 })
			r.guardLeadsWritten(t, intent, flow.LeadNone)
			r.leads.mu.Lock()
			notes := r.leads.writes[1].Notes
			r.leads.mu.Unlock()
			if notes != "" {
				t.Errorf("the withdrawal kept the notes %q", notes)
			}
			var lines []string
			for _, line := range strings.Split(r.logs.String(), "\n") {
				if strings.Contains(line, assistantWithdrawnLog) {
					lines = append(lines, line)
				}
			}
			if len(lines) != 1 || !strings.Contains(lines[0], "withdrawnIntent="+intent) ||
				!strings.Contains(lines[0], "intent=NONE") {
				t.Errorf("withdrawal lines = %q", lines)
			}

			// Written after the hit, whoever by: interest is not stored.
			for _, later := range []string{flow.LeadHigh, flow.LeadMedium} {
				result, err := r.actions.RecordLead(t.Context(), flow.LeadRequest{Intent: later})
				if err != nil || result.IsOK {
					t.Errorf("a %s lead after the hit = %+v, %v; want it not recorded", later, result, err)
				}
			}
			if result, _ := r.actions.RecordLead(t.Context(), flow.LeadRequest{Intent: flow.LeadLow}); !result.IsOK {
				t.Errorf("a LOW lead after the hit = %+v, want it recorded", result)
			}
			r.guardLeadsWritten(t, intent, flow.LeadNone, flow.LeadLow)
		})
	}
}

// guardLeadsWritten checks the leads the call wrote, in order.
func (r *leadRig) guardLeadsWritten(t *testing.T, want ...string) {
	t.Helper()
	if got := r.leads.intents(); !slices.Equal(got, want) {
		t.Errorf("leads written = %v, want %v", got, want)
	}
}

// A hit while an ending is armed, or after the ending has been decided,
// changes nothing: nothing is said, the call does not move, and the call is
// counted as one whose ending was under way.
func TestAHitOverAnEndingUnderwayChangesNothing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		ending func(t *testing.T, r *leadRig, ran *atomic.Bool)
	}{
		{"armed", func(t *testing.T, r *leadRig, ran *atomic.Bool) {
			// Armed once the fourth reply is over, so its playback cannot
			// run the ending.
			waitFor(t, "the fourth reply to end", func() bool {
				r.session.mu.Lock()
				defer r.session.mu.Unlock()
				return r.session.turnSeq == 4 && !r.session.isResponding
			})
			r.actions.mu.Lock()
			r.actions.graceCap = time.Hour
			r.actions.mu.Unlock()
			r.actions.arm(t.Context(), func() { ran.Store(true) })
		}},
		{"locked", func(t *testing.T, r *leadRig, _ *atomic.Bool) {
			r.actions.lockEnding()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := readAssistantShapeCalls(t)
			r := newShapeRig(t, leadRigOptions{})
			var ran atomic.Bool
			r.assistantUpToItsLastTurn()
			tc.ending(t, r, &ran)
			r.lastAssistantFinal()

			// Logged once drive has decided; nothing it does after that
			// says or moves anything. No later turn is played, so the armed
			// ending is not run by one.
			r.awaitLog(t, assistantUnderwayLog)
			if got := r.model.spokenLines(); len(got) != 0 {
				t.Errorf("spoken = %v, want nothing", got)
			}
			if r.node() != "offer" || r.session.isClosed() || ran.Load() {
				t.Errorf("node %q, closed %v, armed ending ran %v; want nothing changed",
					r.node(), r.session.isClosed(), ran.Load())
			}
			if n := r.logs.count(assistantEndingLog); n != 0 {
				t.Errorf("%d ending lines, want none", n)
			}
			r.assertOneCount(t, before, obs.AssistantShapeRuleShape, obs.AssistantShapeOutcomeEndingUnderway)
			r.assertMarked(t, obs.MachineCustomerPlayingAssistant)
		})
	}
}

// A flow without a closing target has nowhere to end the call: it is marked
// and runs on, and it records no interest.
func TestARecognisedCallWithNoClosingTargetIsMarkedAndRunsOn(t *testing.T) {
	before := readAssistantShapeCalls(t)
	r := newShapeRig(t, leadRigOptions{flow: noTargetLeadFlow})
	r.assistantUpToItsLastTurn()
	r.lastAssistantFinal()
	r.awaitLog(t, assistantNoTargetLog)

	r.started()
	r.agree("fc_1")
	r.ended()
	r.assertRefused(t, r.result(t, 1), "不是客户本人")
	if got := r.model.spokenLines(); len(got) != 0 || r.session.isClosed() || r.actions.isArmed() {
		t.Errorf("spoken %v, closed %v, armed %v; want the call running on", got, r.session.isClosed(),
			r.actions.isArmed())
	}
	r.assertOneCount(t, before, obs.AssistantShapeRuleShape, obs.AssistantShapeOutcomeNoClosingTarget)
	r.assertMarked(t, obs.MachineCustomerPlayingAssistant)
}

// A call marked by wording alone (#409) is never ended by this code: it runs
// on, marked, with nothing said and nothing counted.
func TestACallMarkedByWordingAloneIsNotEnded(t *testing.T) {
	before := readAssistantShapeCalls(t)
	r := newShapeRig(t, leadRigOptions{})
	r.exchange("w1", "您好，我是机主的智能助理，机主现在不方便接听。")
	r.exchange("w2", "好的。")
	r.exchange("w3", "我会转告他的。")
	r.callerSpoke("w4")
	r.final("w4", "嗯。")
	r.probe(t)

	r.assertMarked(t, obs.MachineCallAssistant)
	if got := r.model.spokenLines(); len(got) != 0 || r.session.isClosed() || r.actions.isArmed() ||
		r.node() != "offer" {
		t.Errorf("spoken %v, closed %v, armed %v, node %q; want the call running on", got,
			r.session.isClosed(), r.actions.isArmed(), r.node())
	}
	if _, ok := r.session.assistantShapeHit(); ok {
		t.Error("the rule recognised a call marked by wording only")
	}
	for key, n := range readAssistantShapeCalls(t) {
		if strings.HasSuffix(key, "/"+r.o.cfg.Profile.Name) && n != before[key] {
			t.Errorf("%s counted on a call marked by wording only", key)
		}
	}
}

// The hit rides on an acknowledgement's final as on any other, and drive
// takes one hit per call: a second one changes nothing and is not counted.
func TestAHitOnAnAcknowledgementEndsTheCallOnce(t *testing.T) {
	before := readAssistantShapeCalls(t)
	r := newShapeRig(t, leadRigOptions{})
	hit := assistantHit{rule: obs.AssistantShapeRuleRepetition, calleeTurn: 4, turns: 4, questions: 4,
		medianTurn: 13, repeatTimes: 2, sentenceLength: 13}
	r.session.emit(Event{Type: EventTypeCustomerSaid, Text: "嗯。", IsFinal: true, IsBackchannel: true,
		assistantShape: &hit})
	waitFor(t, "the closing line", func() bool { return len(r.model.spokenLines()) == 1 })
	second := hit
	r.session.emit(Event{Type: EventTypeCustomerSaid, Text: "嗯。", IsFinal: true, IsBackchannel: true,
		assistantShape: &second})
	r.probe(t)

	if got := r.model.spokenLines(); len(got) != 1 {
		t.Errorf("spoken = %v, want the closing line once", got)
	}
	if n := r.logs.count(assistantEndingLog); n != 1 {
		t.Errorf("%d ending lines, want one", n)
	}
	r.assertOneCount(t, before, obs.AssistantShapeRuleRepetition, obs.AssistantShapeOutcomeEnded)
}

// A recognised call that ends by itself while its ending waits for the floor
// is counted once, as one whose ending was under way.
func TestACallThatEndsWhileTheEndingWaitsIsCountedOnce(t *testing.T) {
	before := readAssistantShapeCalls(t)
	r := newShapeRig(t, leadRigOptions{})
	r.assistantUpToItsLastTurn()
	r.started()
	r.speaks("这个问题我来为您解答。")
	r.lastAssistantFinal()
	r.awaitLog(t, assistantWaitLog)

	r.session.Close(t.Context())
	select {
	case <-r.done:
	case <-time.After(2 * time.Second):
		t.Fatal("drive did not return after the call ended")
	}
	r.assertOneCount(t, before, obs.AssistantShapeRuleShape, obs.AssistantShapeOutcomeEndingUnderway)
	if !strings.Contains(r.logs.String(), "the call ended while a call assistant's ending waited") {
		t.Errorf("no line for the call that ended first:\n%s", r.logs.String())
	}
}

// An ending the model arms while the rule's ending waits for the floor is the
// one: at the playback the wait was for, the rule's ending changes nothing,
// and the armed hangup ends the call after its own line.
func TestAnEndingArmedWhileTheWaitRunsIsTheOne(t *testing.T) {
	before := readAssistantShapeCalls(t)
	r := newShapeRig(t, leadRigOptions{})
	r.assistantUpToItsLastTurn()
	r.started()
	r.lastAssistantFinal()
	r.awaitLog(t, assistantWaitLog)

	// The response in progress, which has said nothing, hangs up.
	r.call("fc_1", flow.ToolHangup, goodbyeHangup)
	r.result(t, 1)
	r.ended()
	r.awaitLog(t, assistantUnderwayLog)
	if n := r.logs.count(assistantEndingLog); n != 0 {
		t.Errorf("%d ending lines, want none: the model's hangup is the ending", n)
	}
	r.assertOneCount(t, before, obs.AssistantShapeRuleShape, obs.AssistantShapeOutcomeEndingUnderway)

	// The hangup's line, which rides in its answer on this engine, is heard.
	r.playLine("再见。")
	waitFor(t, "the call to end", r.session.isClosed)
	if got := r.sw.indexOf("set chan-9 aicc_bot_finished=HANGUP"); got < 0 {
		t.Errorf("the switch saw %v, want the model's hangup", r.sw.recorded())
	}
}

// Dead air while the ending waits says the floor is free: the call is ended
// then, as at the playback.
func TestDeadAirEndsARecognisedCallThatWaits(t *testing.T) {
	r := newShapeRig(t, leadRigOptions{})
	r.assistantUpToItsLastTurn()
	waitFor(t, "the fourth reply to end", func() bool {
		r.session.mu.Lock()
		defer r.session.mu.Unlock()
		return r.session.turnSeq == 4 && !r.session.isResponding
	})
	// A turn asked for and not begun holds the floor.
	if err := r.session.SendCue("（请继续。）"); err != nil {
		t.Fatal(err)
	}
	r.lastAssistantFinal()
	r.awaitLog(t, assistantWaitLog)

	r.session.emit(Event{Type: EventTypeNoInput, Turn: 4})
	waitFor(t, "the closing line", func() bool { return len(r.model.spokenLines()) == 1 })
	if r.node() != "bye" {
		t.Errorf("node = %q, want the closing target", r.node())
	}
}

// On a flow whose opening carries the offer (#715), a recognised call has no
// customer to say the opening again to: a lead move in the reply the ending
// waits for is refused as the rule's, not as an offer unheard, and the opening
// is not said again; only the closing line is.
func TestARecognisedCallHasNoOpeningSaidAgain(t *testing.T) {
	r := newShapeRig(t, leadRigOptions{opening: twoPartOpeningLine, flow: offerLeadFlowOf(true)})
	r.assistantUpToItsLastTurn()
	r.started()
	r.speaks("好的，这个套餐很适合您。")
	r.lastAssistantFinal()
	r.awaitLog(t, assistantWaitLog)
	if r.session.isOpeningHeard() {
		t.Fatal("the opening counts as heard: not the case of the test")
	}

	r.agree("fc_1")
	out := r.result(t, 1)
	r.ended()
	if !strings.Contains(out, `"ok":"0"`) || !strings.Contains(out, "不是客户本人") {
		t.Errorf("tool result = %s, want the machine's refusal", out)
	}
	r.assertLine(t, 1, "verdict=ASSISTANT_SHAPE", "isRefused=true", "isOpeningSaidAgain=false")
	if line := r.guardLines()[0]; strings.Contains(line, "guard=OFFER") {
		t.Errorf("the offer rule judged a recognised call: %s", line)
	}
	// The refusal's turn, then the ending.
	r.started()
	r.speaks("好的。")
	r.ended()
	waitFor(t, "the closing line", func() bool { return len(r.model.spokenLines()) >= 1 })
	r.probe(t)
	if got := r.model.spokenLines(); !slices.Equal(got, []string{"再见。"}) {
		t.Errorf("spoken = %v, want the closing line alone, no opening said again", got)
	}
	if r.session.openingReplayCount() != 0 {
		t.Errorf("the opening was said again %d times", r.session.openingReplayCount())
	}
}

// The withdrawal outlives the call's context, which the callee's hangup
// cancels: a hit drive handles after that still leaves the attempt with NONE.
func TestTheWithdrawalOutlivesTheCallsContext(t *testing.T) {
	r := newShapeRig(t, leadRigOptions{})
	r.callerSpoke("u1")
	r.final("u1", "好的，可以办。")
	r.started()
	r.agree("fc_1")
	r.ended()
	r.assertAgreed(t, r.result(t, 1))
	r.started()
	r.speaks(botReply)
	r.ended()

	// The call's context is cancelled, as a BYE cancels it.
	r.cancelDrive()
	for i, q := range assistantQuestions {
		item := "q" + string(rune('1'+i))
		if i < len(assistantQuestions)-1 {
			r.exchange(item, q)
			continue
		}
		r.callerSpoke(item)
		r.final(item, q)
	}
	r.awaitLog(t, assistantWithdrawnLog)
	r.guardLeadsWritten(t, flow.LeadHigh, flow.LeadNone)
}

// A hit the session made that drive never saw (the final came as drive was
// blocked and the call ended, so its event was dropped) is taken as drive
// exits: the lead is withdrawn, under the cancelled context of the hangup, and
// the call is counted once, as one whose ending was under way.
func TestAHitDriveNeverSawIsWithdrawnAsTheCallEnds(t *testing.T) {
	before := readAssistantShapeCalls(t)
	r := newShapeRig(t, leadRigOptions{})
	r.callerSpoke("u1")
	r.final("u1", "好的，可以办。")
	r.started()
	r.agree("fc_1")
	r.ended()
	r.assertAgreed(t, r.result(t, 1))

	hit := assistantHit{rule: obs.AssistantShapeRuleShape, calleeTurn: 5, turns: 5, questions: 4, medianTurn: 13}
	r.session.ct.mu.Lock()
	r.session.ct.assistantHit = &hit
	r.session.ct.mu.Unlock()
	r.cancelDrive()
	r.session.Close(t.Context())
	r.awaitDriveDone(t)

	r.guardLeadsWritten(t, flow.LeadHigh, flow.LeadNone)
	if !strings.Contains(r.logs.String(), "the call ended before a call assistant's ending could be decided") {
		t.Errorf("no line for the hit drive never saw:\n%s", r.logs.String())
	}
	r.assertOneCount(t, before, obs.AssistantShapeRuleShape, obs.AssistantShapeOutcomeEndingUnderway)
}

// settleHandover puts the call in a handover the switch has not confirmed, as
// awaitHandover does: the ending locked, the transfer settling.
func (r *leadRig) settleHandover() {
	r.actions.mu.Lock()
	r.actions.isHandingOver = true
	r.actions.isEndingLocked = true
	r.actions.mu.Unlock()
}

// A hit while the caller is being put through leaves the call to the
// transfer, uncounted. If the transfer never runs and the conversation goes
// on, the recognised call is ended then, after the bot's reply, and counted
// once; if it runs, the call ends with it and is counted once as one whose
// ending was under way.
func TestAHitDuringAHandoverIsDecidedWhenTheHandoverSettles(t *testing.T) {
	t.Run("the transfer never runs", func(t *testing.T) {
		before := readAssistantShapeCalls(t)
		r := newShapeRig(t, leadRigOptions{})
		r.assistantUpToItsLastTurn()
		r.settleHandover()
		r.lastAssistantFinal()
		r.awaitLog(t, assistantPendingLog)
		if got := r.shapeCount(t, before, obs.AssistantShapeRuleShape, obs.AssistantShapeOutcomeEndingUnderway); got != 0 {
			t.Fatalf("counted %d times while the transfer settles", got)
		}

		r.actions.handoversFailed() <- failedHandover{queue: catalog.Queue{Name: "support"}, fromPhase: "offer"}
		r.awaitLog(t, "the transfer a call assistant's ending was left to never ran; ending the call")
		// The model is told the transfer failed; its reply plays first.
		r.started()
		r.speaks("抱歉，转接没有成功。")
		r.ended()
		waitFor(t, "the closing line", func() bool { return len(r.model.spokenLines()) == 1 })
		if r.node() != "bye" {
			t.Errorf("node = %q, want the closing target", r.node())
		}
		r.assertOneCount(t, before, obs.AssistantShapeRuleShape, obs.AssistantShapeOutcomeEnded)
	})
	t.Run("the transfer runs", func(t *testing.T) {
		before := readAssistantShapeCalls(t)
		r := newShapeRig(t, leadRigOptions{})
		r.assistantUpToItsLastTurn()
		r.settleHandover()
		r.lastAssistantFinal()
		r.awaitLog(t, assistantPendingLog)
		// The switch runs it: the bot leg ends.
		r.session.Close(t.Context())
		r.awaitDriveDone(t)
		r.assertOneCount(t, before, obs.AssistantShapeRuleShape, obs.AssistantShapeOutcomeEndingUnderway)
		if got := r.model.spokenLines(); len(got) != 0 {
			t.Errorf("spoken = %v, want nothing", got)
		}
	})
}

// The time limit coming due while the ending waits for the floor: both wait
// for the reply, the limit acts first at its playback (it says why the call
// ends), and the call ends once, through one closing line, the ending locked
// once; the rule's ending, finding it under way, changes nothing.
func TestTheTimeLimitWhileTheEndingWaitsEndsTheCallOnce(t *testing.T) {
	before := readAssistantShapeCalls(t)
	clock := &manualClock{}
	r := newShapeRig(t, leadRigOptions{clock: clock,
		budget: sessionBudget{limitAfter: time.Minute, floorWait: 30 * time.Second}})
	r.assistantUpToItsLastTurn()
	r.started()
	r.speaks("这个问题我来为您解答。")
	r.lastAssistantFinal()
	r.awaitLog(t, assistantWaitLog)

	clock.fire(t, time.Minute)
	r.awaitLog(t, "call reached its time limit; waiting for the bot to finish its turn")
	r.ended()
	waitFor(t, "the closing line", func() bool { return len(r.model.spokenLines()) == 1 })
	r.awaitLog(t, "call reached its time limit; closing it")

	r.playLine("再见。")
	waitFor(t, "the call to end", r.session.isClosed)
	r.awaitDriveDone(t)
	if got := r.model.spokenLines(); !slices.Equal(got, []string{"再见。"}) {
		t.Errorf("spoken = %v, want one closing line", got)
	}
	if n := r.logs.count(assistantEndingLog); n != 0 {
		t.Errorf("%d rule ending lines, want none: the limit ended the call", n)
	}
	if r.recorder.hangupCause != hangupCauseSessionLimit {
		t.Errorf("hangup cause = %q, want %s", r.recorder.hangupCause, hangupCauseSessionLimit)
	}
	r.assertOneCount(t, before, obs.AssistantShapeRuleShape, obs.AssistantShapeOutcomeEndingUnderway)
}
