// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

// #743: a call ended through a closing target that has an announce, because its
// callee is a call assistant, says nothing after that announce. Every turn after
// the line is muted, none is asked for, and the ending runs when the line has
// played, whatever a muted turn is doing then. Live: qwen split the assistant's
// utterance in two finals; the second arrived while the line played, became an
// owed turn, was answered behind the line, and the call ended 7 s late with the
// answer heard.

const (
	sealLine       = "再见。"
	sealAnswerText = "合约期的具体时长我这边不太确定，稍后会有同事联系您详细说明。"
)

// lineAsked drives a recognised call to the point the closing line is asked
// for, and returns the number of frames sent so far.
func (r *leadRig) lineAsked(t *testing.T) (sent int) {
	t.Helper()
	r.assistantUpToItsLastTurn()
	r.lastAssistantFinal()
	waitFor(t, "the closing line", func() bool { return len(r.model.spokenLines()) == 1 })
	return len(r.leg.sentFrames())
}

// lineGenerated is the line's own turn, generated in full and not yet played:
// the leg reports queued frames until released.
func (r *leadRig) lineGenerated(t *testing.T, sent int) {
	t.Helper()
	r.send(provider.Event{Type: provider.EventTypeResponseStarted, IsSpokenLine: true})
	r.speaks(sealLine)
	r.leg.holdFrames(30)
	r.ended()
	waitFor(t, "the line's audio", func() bool { return len(r.leg.sentFrames()) > sent })
}

// owedTurn is a turn the provider makes after the line, as it owes the caller
// whose second final arrived while the line was open: it speaks, and is not
// ended.
func (r *leadRig) owedTurn(t *testing.T, item string) (turn int) {
	t.Helper()
	r.final(item, "请问合约期是多长时间呢？")
	lineTurn := r.session.currentTurn()
	r.started()
	waitFor(t, "the owed turn", func() bool { return r.session.currentTurn() > lineTurn })
	r.speaks(sealAnswerText)
	return lineTurn + 1
}

// settle gives what was sent time to be handled, for a negative check.
func (r *leadRig) settle() { time.Sleep(60 * time.Millisecond) }

func (r *leadRig) assertNothingAfterTheLine(t *testing.T, sent, turn int) {
	t.Helper()
	r.settle()
	if got := len(r.leg.sentFrames()); got != sent+1 {
		t.Errorf("%d frames sent, want %d: the line only", got, sent+1)
	}
	if !r.session.isMutedTurn(turn) {
		t.Errorf("turn %d, made after the line, was not muted", turn)
	}
	if r.session.isMutedTurn(turn - 1) {
		t.Errorf("turn %d, the line's, was muted", turn-1)
	}
	if got := len(r.model.spokenLines()); got != 1 {
		t.Errorf("%d lines asked for, want the closing line only: %v", got, r.model.spokenLines())
	}
	if got := r.model.recordedUserText(); len(got) != 0 {
		t.Errorf("cues sent after the line: %v", got)
	}
	if strings.Contains(r.logs.String(), sealAnswerText) && !strings.Contains(r.logs.String(), "left a muted turn's words out") {
		t.Errorf("the muted turn's words were recorded:\n%s", r.logs.String())
	}
}

// The live sequence: the line is generated, the callee's second final arrives
// while it plays, and the provider answers it. The answer is muted, the line is
// not, and the call ends the moment the line has played, though the answer's
// turn is still being generated.
func TestAnOwedTurnAfterTheClosingLineIsMutedAndDoesNotDelayTheEnding(t *testing.T) {
	r := newShapeRig(t, leadRigOptions{})
	sent := r.lineAsked(t)
	r.lineGenerated(t, sent)
	turn := r.owedTurn(t, "a6")
	r.assertNothingAfterTheLine(t, sent, turn)
	if r.session.isClosed() {
		t.Fatal("the call ended before the line had played")
	}

	r.leg.holdFrames(0)
	waitFor(t, "the call to end on the line", r.session.isClosed)
	if !r.isFinished() {
		t.Errorf("the switch saw %v, want the flow's ending", r.sw.recorded())
	}
	if got := len(r.leg.sentFrames()); got != sent+1 {
		t.Errorf("%d frames sent by the end, want %d", got, sent+1)
	}
}

// A muted turn that has ended with nothing to play leaves the line to end the
// call as before: no delay, no second ending.
func TestAMutedTurnThatEndedBeforeTheLinePlayedChangesNothing(t *testing.T) {
	r := newShapeRig(t, leadRigOptions{})
	sent := r.lineAsked(t)
	r.lineGenerated(t, sent)
	turn := r.owedTurn(t, "a6")
	r.ended()
	r.assertNothingAfterTheLine(t, sent, turn)

	r.leg.holdFrames(0)
	waitFor(t, "the call to end on the line", r.session.isClosed)
	if n := r.logs.count(assistantEndingLog); n != 1 {
		t.Errorf("%d ending lines, want one", n)
	}
}

// The callee's final arrives after the line finished generating and before it
// has played, and the provider makes no turn for it: nothing is asked for, and
// the call ends when the line has played.
func TestACallerFinalAfterTheLineIsGeneratedAsksForNothing(t *testing.T) {
	r := newShapeRig(t, leadRigOptions{})
	sent := r.lineAsked(t)
	r.lineGenerated(t, sent)
	r.final("a6", "请问合约期是多长时间呢？")
	r.settle()
	if got := r.model.recordedUserText(); len(got) != 0 {
		t.Errorf("cues sent after the line: %v", got)
	}
	if got := r.model.spokenLines(); len(got) != 1 {
		t.Errorf("lines = %v, want the closing line only", got)
	}
	if r.session.isClosed() {
		t.Fatal("the call ended before the line had played")
	}
	r.leg.holdFrames(0)
	waitFor(t, "the call to end on the line", r.session.isClosed)
}

// A turn the provider makes by itself before the line's turn starts is muted,
// and the line, told by the provider's word that it is one, is not.
func TestATurnAheadOfTheLineIsMutedAndTheLineIsNot(t *testing.T) {
	r := newShapeRig(t, leadRigOptions{})
	sent := r.lineAsked(t)
	ahead := r.session.currentTurn() + 1
	r.started()
	r.speaks(sealAnswerText)
	waitFor(t, "the turn ahead of the line", func() bool { return r.session.currentTurn() == ahead })
	r.ended()
	r.lineGenerated(t, sent)
	r.settle()
	if !r.session.isMutedTurn(ahead) || r.session.isMutedTurn(ahead+1) {
		t.Errorf("muted: ahead %v, line %v; want true, false",
			r.session.isMutedTurn(ahead), r.session.isMutedTurn(ahead+1))
	}
	if got := len(r.leg.sentFrames()); got != sent+1 {
		t.Errorf("%d frames sent, want the line's one beyond %d", got, sent)
	}
	r.leg.holdFrames(0)
	waitFor(t, "the call to end on the line", r.session.isClosed)
}

// The ending waits for the reply in progress, then the line, and the same seal
// holds after the line.
func TestTheSealHoldsWhenTheEndingWaitedForTheFloor(t *testing.T) {
	r := newShapeRig(t, leadRigOptions{})
	r.assistantUpToItsLastTurn()
	r.started()
	r.speaks("这个问题我来为您解答。")
	r.lastAssistantFinal()
	r.awaitLog(t, assistantWaitLog)
	r.ended()
	waitFor(t, "the closing line", func() bool { return len(r.model.spokenLines()) == 1 })
	sent := len(r.leg.sentFrames())

	r.lineGenerated(t, sent)
	turn := r.owedTurn(t, "a6")
	r.assertNothingAfterTheLine(t, sent, turn)
	r.leg.holdFrames(0)
	waitFor(t, "the call to end on the line", r.session.isClosed)
}

// The callee talks over the line and the provider cancels it by itself (qwen):
// the line is not said again and nothing answers them. The call ends at once
// instead of waiting out the cap.
func TestACutOverTheClosingLineEndsTheCallWithoutAnAnswer(t *testing.T) {
	r := newShapeRig(t, leadRigOptions{})
	sent := r.lineAsked(t)
	r.send(provider.Event{Type: provider.EventTypeResponseStarted, IsSpokenLine: true})
	r.send(provider.Event{Type: provider.EventTypeAudioDelta, Audio: frames(400)})
	r.leg.holdFrames(30)
	waitFor(t, "the line's audio", func() bool { return len(r.leg.sentFrames()) > sent })
	r.send(provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech})

	waitFor(t, "the call to end", r.session.isClosed)
	if got := r.model.spokenLines(); len(got) != 1 {
		t.Errorf("lines = %v, want the closing line once", got)
	}
	if got := r.model.recordedUserText(); len(got) != 0 {
		t.Errorf("cues sent: %v", got)
	}
}

// The provider cancels a muted turn while the line's tail is still queued: the
// tail is not flushed and the call does not end early.
func TestTheCancelOfAMutedTurnLeavesTheLinesTail(t *testing.T) {
	r := newShapeRig(t, leadRigOptions{})
	sent := r.lineAsked(t)
	r.lineGenerated(t, sent)
	r.owedTurn(t, "a6")
	clears := r.leg.clears()
	r.send(provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech})
	r.settle()
	if got := r.leg.clears(); got != clears {
		t.Errorf("the queue was flushed %d more times; the line's tail was cut", got-clears)
	}
	if r.session.isClosed() {
		t.Fatal("the call ended while the line was still playing")
	}
	r.leg.holdFrames(0)
	waitFor(t, "the call to end on the line", r.session.isClosed)
}

// A closing line the flow says is the call's last word: nothing else asks the
// model for a turn, but the line itself, asked for again, may.
func TestOnlyAClosingLineMayBeAskedForAfterTheSeal(t *testing.T) {
	session, _, _ := startBridgeWith(t, provider.QwenProfile(), Config{BargeGuard: -1, NoInput: -1})
	awaitBridgeEvent(t, session, EventTypeReady)
	session.sealAfterClosingLine(0)
	for name, err := range map[string]error{
		"a line":   session.Speak("x", false),
		"a cue":    session.SendCue("x"),
		"an aside": session.SpeakAside("x"),
	} {
		if !errors.Is(err, errEndingInSilence) {
			t.Errorf("%s was not refused: %v", name, err)
		}
	}
	if err := session.Speak("再见。", true); err != nil {
		t.Errorf("the closing line was refused: %v", err)
	}
}

// Lifting the seal leaves the session able to ask for turns, and the turns it
// muted stay muted; the line's own turn is heard.
func TestLiftingTheLineSealLeavesNoMuteBehind(t *testing.T) {
	session, _, model := startBridgeWith(t, provider.QwenProfile(), Config{BargeGuard: -1, NoInput: -1})
	awaitBridgeEvent(t, session, EventTypeReady)
	session.sealAfterClosingLine(0)
	turn := func(isLine bool) int {
		n := session.currentTurn()
		model.events <- provider.Event{Type: provider.EventTypeResponseStarted, IsSpokenLine: isLine}
		waitFor(t, "the turn", func() bool { return session.currentTurn() > n })
		model.events <- provider.Event{Type: provider.EventTypeResponseDone}
		return n + 1
	}
	line, after := turn(true), turn(false)
	if session.isMutedTurn(line) || !session.isMutedTurn(after) {
		t.Fatalf("muted: line %v, after %v; want false, true", session.isMutedTurn(line), session.isMutedTurn(after))
	}
	session.unseal()
	if session.isSealedNow() {
		t.Error("still sealed after the lift")
	}
	if err := session.SendCue("x"); err != nil {
		t.Errorf("a cue after the lift: %v", err)
	}
	next := turn(false)
	if session.isMutedTurn(line) || !session.isMutedTurn(after) || session.isMutedTurn(next) {
		t.Errorf("muted after the lift: line %v, after %v, next %v; want false, true, false",
			session.isMutedTurn(line), session.isMutedTurn(after), session.isMutedTurn(next))
	}
}
