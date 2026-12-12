// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/media"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

// ackLoopFlow models the probe flow from #635: an outbound flow with an
// opening that ends in a question, an agreement slot tool moving talk ->
// high_lead (a non-terminal phase that asks "anything else?"), a closingTarget
// with its own announce, and no maxTurnsWithoutTool (0, off).
const ackLoopFlow = `{
	"id": "ack-loop-test",
	"specVersion": "v2",
	"initialNode": "talk",
	"global": {
		"persona": {"zh": "你是外呼助手。", "en": "You are an outbound assistant."},
		"isCallerFirst": true,
		"closingTarget": "finish",
		"alwaysAllowedTools": ["hangup"]
	},
	"tools": {
		"customer_answer": {
			"kind": "slot",
			"slot": "answer",
			"description": {"zh": "记录客户答复。", "en": "Record the customer's answer."},
			"enum": ["agree", "decline"]
		},
		"note": {
			"kind": "slot",
			"slot": "note",
			"description": {"zh": "记录备注。", "en": "Record a note."}
		}
	},
	"nodes": {
		"talk": {
			"announce": {
				"zh": "您好，我是安，给您来电是想介绍一下您套餐的续约优惠。现在续约可以享受八折，请问您需要吗？",
				"en": "Hello, this is Ann calling about a renewal offer for your plan. You can get 20 percent off, would you like it?"
			},
			"instruction": {"zh": "听客户答复并调用 customer_answer。", "en": "Listen and call customer_answer."},
			"tools": ["customer_answer", "note"],
			"transitions": [
				{"on": "TOOL_RESULT", "tool": "customer_answer", "condition": {"slot": "answer", "op": "EQ", "value": "agree"}, "target": "high_lead"},
				{"on": "TOOL_RESULT", "tool": "customer_answer", "condition": {"slot": "answer", "op": "EQ", "value": "decline"}, "target": "finish"}
			]
		},
		"high_lead": {
			"instruction": {"zh": "问对方还有没有别的事。", "en": "Ask whether there is anything else."},
			"lead": {"intent": "HIGH", "notes": "agreed"},
			"tools": ["note"]
		},
		"finish": {
			"announce": {"zh": "感谢您的时间，再见。", "en": "Thank you for your time, goodbye."},
			"instruction": {"zh": "结束通话。", "en": "End the call."},
			"isTerminal": true
		}
	}
}`

// ackLoopSilentFlow is a flow whose closingTarget has no announce
// (silent terminal, #739).
const ackLoopSilentFlow = `{
	"id": "ack-loop-silent-test",
	"specVersion": "v2",
	"initialNode": "talk",
	"global": {
		"persona": {"zh": "你是外呼助手。", "en": "You are an outbound assistant."},
		"closingTarget": "finish",
		"alwaysAllowedTools": ["hangup"]
	},
	"nodes": {
		"talk": {
			"instruction": {"zh": "问对方还有没有别的事。", "en": "Ask whether there is anything else."},
			"tools": []
		},
		"finish": {
			"instruction": {"zh": "静默结束。", "en": "End silently."},
			"isTerminal": true
		}
	}
}`

// ackLoopNoTargetFlow has no closingTarget.
const ackLoopNoTargetFlow = `{
	"id": "ack-loop-no-target-test",
	"specVersion": "v2",
	"initialNode": "talk",
	"global": {
		"persona": {"zh": "你是外呼助手。", "en": "You are an outbound assistant."},
		"alwaysAllowedTools": ["hangup"]
	},
	"nodes": {
		"talk": {
			"instruction": {"zh": "问对方还有没有别的事。", "en": "Ask whether there is anything else."},
			"tools": []
		}
	}
}`

type ackLoopRig struct {
	session       *Session
	leg           *fakeLeg
	model         *fakeModel
	sw            *orderedSwitch
	runtime       *flow.Runtime
	actions       *callActions
	logs          *syncBuffer
	wait          *verdictWait
	replay        *holdClock
	opening       string
	driveDone     chan struct{}
	playbackCount atomic.Int64
}

func newAckLoopRig(t *testing.T, flowJSON, language string, isCallerFirst bool) *ackLoopRig {
	t.Helper()
	profile := provider.QwenProfile()
	sw := &orderedSwitch{}
	r := &ackLoopRig{
		leg:       newFakeLeg(media.LawMu),
		model:     newFakeModel(),
		sw:        sw,
		logs:      &syncBuffer{},
		wait:      newVerdictWait(),
		replay:    &holdClock{},
		driveDone: make(chan struct{}),
	}
	log := slog.New(slog.NewTextHandler(r.logs, nil))

	o, err := NewOrchestrator(OrchestratorConfig{
		Catalog: &fakeCatalog{queues: []catalog.Queue{
			{ID: uuid.Must(uuid.NewV7()), Name: "support", ExtNumber: "7001", IsEnabled: true},
		}},
		Flows:   fakeFlows{},
		Switch:  sw,
		Profile: profile,
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("new orchestrator: %v", err)
	}
	spec, err := flow.Load([]byte(flowJSON))
	if err != nil {
		t.Fatalf("load flow: %v", err)
	}
	engine := flow.NewEngine(spec, language, nil, log)
	recorder := newStartedRecorder(uuid.Must(uuid.NewV7()), time.Now(), nil)
	facts := testFacts()
	facts.callType, facts.isPlacedToCustomer = callTypeOutbound, true
	r.actions = &callActions{orchestrator: o, log: log, callerChannel: "chan-635", recorder: recorder, facts: facts}
	r.runtime = flow.NewRuntime(engine, r.actions, flow.NewBackend(""), nil, log)
	r.opening = r.runtime.Announce()

	session, err := New(r.leg, r.model, withoutToolTalkHold(profile), Config{
		Session: provider.SessionConfig{
			Instructions: r.runtime.Instructions(),
			Language:     language,
			Turn:         provider.DefaultTurnDetection(),
			OpeningText:  r.opening,
		},
		BargeGuard:        -1,
		NoInput:           -1,
		IsCallerFirst:     isCallerFirst,
		OnCutAcknowledged: r.actions.onCutAcknowledged,
		IsEndingArmed:     r.actions.isArmed,
		Logger:            log,
	})
	if err != nil {
		t.Fatalf("new session: %v", err)
	}
	session.cutWait = r.wait.after
	session.holdAfter = r.replay.after
	session.afterPlaybackDone = func() { r.playbackCount.Add(1) }
	if isCallerFirst {
		session.uplinkTicks = make(chan time.Time)
	}
	r.actions.session = session
	r.session = session
	if err := session.Start(t.Context()); err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() {
		session.Close(context.Background())
		<-r.driveDone
	})
	awaitBridgeEvent(t, session, EventTypeReady)

	go func() {
		defer close(r.driveDone)
		o.drive(t.Context(), session, r.runtime, r.actions, recorder, sessionBudget{}, log)
		r.actions.disarm()
	}()
	return r
}

// finalNode closes the session, waits for drive to stop owning the flow engine,
// and returns the final phase id without racing drive.
func (r *ackLoopRig) finalNode(t *testing.T) string {
	t.Helper()
	r.session.Close(context.Background())
	<-r.driveDone
	return r.runtime.Engine().NodeID()
}

func (r *ackLoopRig) frameBytes() int { return 2 * media.RateProviderOut / 50 }

func (r *ackLoopRig) drainDrive(t *testing.T) {
	t.Helper()
	waitFor(t, "model events drained", func() bool { return len(r.model.events) == 0 })
	waitFor(t, "session events drained", func() bool { return len(r.session.events) == 0 })
}

func (r *ackLoopRig) botSpeaksAndPlaysOut(t *testing.T, text string) int {
	t.Helper()
	beforeTurn := r.session.currentTurn()
	beforePlayed := r.playbackCount.Load()
	r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	r.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: toneBytes(5 * r.frameBytes())}
	r.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: text, IsFinal: true}
	r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
	waitFor(t, "turn to finish and play out", func() bool {
		return r.session.currentTurn() > beforeTurn && r.playbackCount.Load() > beforePlayed
	})
	r.drainDrive(t)
	return r.session.currentTurn()
}

// cutOpeningInFinalClause plays the held opening until 100 ms remain (inside
// its final clause), cuts it with speech, and starts the model's reply turn.
func (r *ackLoopRig) cutOpeningInFinalClause(t *testing.T, item string) {
	t.Helper()
	r.leg.holdFrames(1 << 20)
	r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	for sent := 0; sent < heldOpeningFrames; sent += 50 {
		r.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: toneBytes(50 * r.frameBytes())}
	}
	r.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: r.opening, IsFinal: true}
	r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
	waitLong(t, "pump to hold opening", func() bool { return len(r.model.events) == 0 })

	r.session.endListening("TIMEOUT", callerFirstWait, noSpeech)
	waitLong(t, "held opening released", func() bool {
		r.session.mu.Lock()
		defer r.session.mu.Unlock()
		return r.session.turnSeq == 1 && !r.session.isResponding && r.session.framesQueued >= heldOpeningFrames-2
	})
	// Leave 5 frames (100 ms) unplayed, inside the final clause "请问您需要吗？".
	r.leg.holdFrames(5)
	r.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: item}
	waitFor(t, "cut recorded", func() bool {
		r.session.bc.mu.Lock()
		defer r.session.bc.mu.Unlock()
		return r.session.bc.cut != nil
	})
	r.leg.holdFrames(0)
	r.model.events <- provider.Event{Type: provider.EventTypeSpeechStopped, ItemID: item}
	r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	waitFor(t, "reply turn started", func() bool { return r.session.currentTurn() == 2 })
}

// cutGeneratingTurn has the bot speak while generating and cuts it with item
// (provider-cancelled turn: IsInterrupted=true).
func (r *ackLoopRig) cutGeneratingTurn(t *testing.T, item, text string) {
	t.Helper()
	before := r.session.currentTurn()
	r.leg.holdFrames(4)
	r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	r.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: toneBytes(5 * r.frameBytes())}
	waitFor(t, "turn started and queued audio", func() bool {
		r.session.mu.Lock()
		defer r.session.mu.Unlock()
		return r.session.turnSeq > before && r.session.framesQueued > 0
	})
	r.session.bc.mu.Lock()
	prevCut := r.session.bc.cut
	r.session.bc.mu.Unlock()
	r.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: item}
	r.model.events <- provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech}
	waitFor(t, "cut opened", func() bool {
		r.session.bc.mu.Lock()
		defer r.session.bc.mu.Unlock()
		return r.session.bc.cut != nil && r.session.bc.cut != prevCut
	})
	r.leg.holdFrames(0)
	r.model.events <- provider.Event{Type: provider.EventTypeSpeechStopped, ItemID: item}
	r.model.events <- provider.Event{Type: provider.EventTypeInputTranscript, ItemID: item, Text: text, IsFinal: true}
	waitFor(t, "cut verdict settled", func() bool {
		r.session.bc.mu.Lock()
		defer r.session.bc.mu.Unlock()
		return r.session.bc.cut != nil && r.session.bc.cut != prevCut && r.session.bc.cut.verdict != cutVerdictUnknown
	})
	r.drainDrive(t)
}

// #635 case 1: 「嗯」 cuts the opening in its final clause, and the agreement
// tool is refused as an acknowledgement with text that names no answer word as
// an example and invites a short "好的"/"好" reply. The bot then asks a
// question that plays in full, the callee answers 「好的。」, and the
// agreement tool on that answer runs.
func TestAcknowledgementCutInFinalClauseRefusesAndLaterHaoDeRuns(t *testing.T) {
	r := newAckLoopRig(t, ackLoopFlow, "zh", true)
	r.cutOpeningInFinalClause(t, "u1")

	r.model.events <- provider.Event{Type: provider.EventTypeInputTranscript, ItemID: "u1", Text: "嗯", IsFinal: true}
	r.model.events <- provider.Event{Type: provider.EventTypeToolCall, ToolCallID: "fc_1", ToolName: "customer_answer", ToolArgs: `{"value":"agree"}`}
	r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}

	waitFor(t, "refusal sent", func() bool { return len(r.model.recordedToolResults()) >= 1 })
	refusal := r.model.recordedToolResults()[0].output
	if !strings.Contains(refusal, `"ok":"0"`) {
		t.Fatalf("first tool result = %s, want refusal", refusal)
	}
	if strings.Contains(refusal, "如“嗯”“好的”") {
		t.Errorf("refusal must not name an answer word as an example of an acknowledgement: %s", refusal)
	}
	for _, want := range []string{"只是应了一声", "打断了你", "请重新把问题问一遍", "简短的“好的”或“好”也算数"} {
		if !strings.Contains(refusal, want) {
			t.Errorf("refusal %s lacks %q", refusal, want)
		}
	}
	if got := r.model.spokenLines(); len(got) != 0 {
		t.Fatalf("final-clause cut replayed the opening: %v", got)
	}

	// The bot now asks its question again and it plays in full.
	r.botSpeaksAndPlaysOut(t, "您是想了解这个续约优惠吗？")

	// The callee answers 「好的。」 after playback finished; the tool runs.
	r.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: "u2"}
	r.model.events <- provider.Event{Type: provider.EventTypeSpeechStopped, ItemID: "u2"}
	r.model.events <- provider.Event{Type: provider.EventTypeInputTranscript, ItemID: "u2", Text: "好的。", IsFinal: true}
	r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	r.model.events <- provider.Event{Type: provider.EventTypeToolCall, ToolCallID: "fc_2", ToolName: "customer_answer", ToolArgs: `{"value":"agree"}`}
	r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}

	waitFor(t, "agreement tool to run", func() bool { return len(r.model.recordedToolResults()) >= 2 })
	if out := r.model.recordedToolResults()[1].output; !strings.Contains(out, `"ok":"1"`) {
		t.Fatalf("second tool result = %s, want ok=1", out)
	}
	if got := r.finalNode(t); got != "high_lead" {
		t.Fatalf("call is in %q after 「好的。」, want high_lead", got)
	}
}

// #635 case 2 (cuts while generating): a callee who cuts every bot turn with
// 「好的。」 while the bot answers with no tool call cannot hold the call open
// even when maxTurnsWithoutTool is off: after ackLoopLimit consecutive
// acknowledgement-only replies the call reaches closingTarget, says its
// closing line and ends.
func TestAcknowledgementCutLoopWhileGeneratingReachesClosingTarget(t *testing.T) {
	r := newAckLoopRig(t, ackLoopFlow, "zh", false)
	// Opening plays in full, so subsequent cuts are ordinary later-turn cuts.
	r.botSpeaksAndPlaysOut(t, r.opening)
	// First cut starts the acknowledgement-only run.
	r.cutGeneratingTurn(t, "u0", "好的。")

	// Replies 1..ackLoopLimit-1 do not arm an ending yet.
	for i := 1; i < ackLoopLimit; i++ {
		r.cutGeneratingTurn(t, "u"+string(rune('0'+i)), "好的。")
		if r.actions.isArmed() {
			t.Fatalf("ending armed after only %d ack-only replies", i)
		}
	}

	// Reply ackLoopLimit is cut too -> reaches closingTarget immediately.
	r.cutGeneratingTurn(t, "uFinal", "好的。")
	waitFor(t, "closing line asked", func() bool { return len(r.model.spokenLines()) == 1 })
	if got := r.model.spokenLines()[0]; got != "感谢您的时间，再见。" {
		t.Errorf("closing line = %q, want finish announce", got)
	}

	// Even if the provider starts an uninvited reply to the last 「好的。」
	// before the closing line, the seal mutes it; the closing line plays and
	// ends the call.
	uninvitedTurn := r.session.currentTurn() + 1
	r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	r.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: toneBytes(5 * r.frameBytes())}
	r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
	waitFor(t, "uninvited turn muted", func() bool { return r.session.isMutedTurn(uninvitedTurn) })

	r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted, IsSpokenLine: true}
	r.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: toneBytes(5 * r.frameBytes())}
	r.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: "感谢您的时间，再见。", IsFinal: true}
	r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}

	waitFor(t, "call to hang up after closing line", r.session.isClosed)
	if got := r.finalNode(t); got != "finish" {
		t.Errorf("final node = %q, want finish", got)
	}
	if !strings.Contains(r.logs.String(), "caller answered a run of turns with acknowledgements only") {
		t.Errorf("expected acknowledgement-loop close log:\n%s", r.logs.String())
	}
}

// #635 case 2 (tail cuts): each bot turn finishes generating before the callee
// cuts its playing tail with 「好的。」, so PLAYBACK_DONE never fires. On the
// ackLoopLimit-th reply the bot is allowed to play until either it finishes or
// the callee cuts its tail; the tail cut closes the call through closingTarget,
// and cutting the closing line with another 「好的。」 ends the call at once.
func TestAcknowledgementTailCutLoopReachesClosingTarget(t *testing.T) {
	r := newAckLoopRig(t, ackLoopFlow, "zh", false)
	// Opening plays in full so the loop runs on later turns.
	r.botSpeaksAndPlaysOut(t, r.opening)

	cutTail := func(item string) {
		before := r.session.currentTurn()
		r.leg.holdFrames(4)
		r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
		r.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: toneBytes(5 * r.frameBytes())}
		r.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: "请问您还有别的事吗？", IsFinal: true}
		r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
		waitFor(t, "turn finished generating", func() bool {
			r.session.mu.Lock()
			defer r.session.mu.Unlock()
			return r.session.turnSeq > before && !r.session.isResponding
		})
		r.drainDrive(t)
		r.session.bc.mu.Lock()
		prevCut := r.session.bc.cut
		r.session.bc.mu.Unlock()
		r.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: item}
		waitFor(t, "tail cut opened", func() bool {
			r.session.bc.mu.Lock()
			defer r.session.bc.mu.Unlock()
			return r.session.bc.cut != nil && r.session.bc.cut != prevCut
		})
		r.leg.holdFrames(0)
		r.model.events <- provider.Event{Type: provider.EventTypeSpeechStopped, ItemID: item}
		r.model.events <- provider.Event{Type: provider.EventTypeInputTranscript, ItemID: item, Text: "好的。", IsFinal: true}
		waitFor(t, "tail cut verdict settled", func() bool {
			r.session.bc.mu.Lock()
			defer r.session.bc.mu.Unlock()
			return r.session.bc.cut != nil && r.session.bc.cut != prevCut && r.session.bc.cut.verdict != cutVerdictUnknown
		})
		r.drainDrive(t)
	}

	// First cut starts the loop, then ackLoopLimit-1 replies cut in their tail.
	cutTail("u0")
	for i := 1; i < ackLoopLimit; i++ {
		cutTail("u" + string(rune('0'+i)))
		if r.actions.isArmed() {
			t.Fatalf("ending armed after only %d tail-cut replies", i)
		}
	}

	// The ackLoopLimit-th reply finishes generating while playing; it waits for
	// PLAYBACK_DONE or BARGE_IN rather than cutting the bot off mid-sentence.
	before := r.session.currentTurn()
	r.leg.holdFrames(4)
	r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	r.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: toneBytes(5 * r.frameBytes())}
	r.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: "请问您还有别的事吗？", IsFinal: true}
	r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
	waitFor(t, "crossing turn finished generating", func() bool {
		r.session.mu.Lock()
		defer r.session.mu.Unlock()
		return r.session.turnSeq > before && !r.session.isResponding
	})
	r.drainDrive(t)
	if r.actions.isArmed() {
		t.Fatal("ending armed before playback or cut of crossing turn")
	}

	// Callee cuts the crossing turn's tail -> moves to finish immediately.
	r.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: "uCut"}
	waitFor(t, "closing line asked", func() bool { return len(r.model.spokenLines()) == 1 })
	r.leg.holdFrames(0)

	// Callee cuts the closing line itself with another 「好的。」 -> call ends
	// immediately instead of restarting the closing line.
	r.leg.holdFrames(4)
	r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted, IsSpokenLine: true}
	r.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: toneBytes(5 * r.frameBytes())}
	waitFor(t, "closing line started", func() bool { return r.session.isLineStarted() })
	r.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: "uCutLine"}
	waitFor(t, "call to end when closing line is cut", r.session.isClosed)
	r.leg.holdFrames(0)
	if got := r.finalNode(t); got != "finish" {
		t.Errorf("final node = %q, want finish", got)
	}
}

// Completed (non-cut) acknowledgement-only turns also reach closingTarget at
// PLAYBACK_DONE of the ackLoopLimit-th reply.
func TestAcknowledgementCompletedTurnsLoopReachesClosingTargetAtPlaybackDone(t *testing.T) {
	r := newAckLoopRig(t, ackLoopFlow, "zh", false)
	r.botSpeaksAndPlaysOut(t, r.opening)

	for i := 1; i <= ackLoopLimit; i++ {
		id := "u" + string(rune('0'+i))
		r.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: id}
		r.model.events <- provider.Event{Type: provider.EventTypeSpeechStopped, ItemID: id}
		r.model.events <- provider.Event{Type: provider.EventTypeInputTranscript, ItemID: id, Text: "好的。", IsFinal: true}
		waitFor(t, "final drained", func() bool { return len(r.model.events) == 0 })
		r.botSpeaksAndPlaysOut(t, "请问您还有别的事吗？")
		if i < ackLoopLimit && r.actions.isArmed() {
			t.Fatalf("ending armed after only %d replies", i)
		}
	}
	waitFor(t, "closing line asked", func() bool { return len(r.model.spokenLines()) == 1 })
	if got := r.finalNode(t); got != "finish" {
		t.Errorf("final node = %q, want finish", got)
	}
}

// A refused tool call does not reset the acknowledgement-only run, whereas
// substantive caller words or a tool that runs do reset it.
func TestAcknowledgementLoopResetConditions(t *testing.T) {
	t.Run("substantive words reset the run", func(t *testing.T) {
		r := newAckLoopRig(t, ackLoopFlow, "zh", false)
		r.botSpeaksAndPlaysOut(t, r.opening)
		// ackLoopLimit-1 ack-only turns (u0, a1..a_{N-2}) answered by cuts,
		// then substantive words cut the N-1th reply and reset the run.
		r.cutGeneratingTurn(t, "u0", "好的。")
		for i := 1; i < ackLoopLimit-1; i++ {
			r.cutGeneratingTurn(t, "a"+string(rune('0'+i)), "好的。")
		}
		// Substantive words reset the count to 0 (after counting the 4th reply).
		r.cutGeneratingTurn(t, "words", "请问优惠持续多久？")
		// Now ackLoopLimit-1 fresh ack-only replies still stay in talk.
		r.cutGeneratingTurn(t, "b0", "嗯，好的。")
		for i := 1; i < ackLoopLimit; i++ {
			r.cutGeneratingTurn(t, "b"+string(rune('0'+i)), "嗯，好的。")
		}
		if r.actions.isArmed() {
			t.Fatal("ending armed despite reset by substantive words")
		}
		if got := r.finalNode(t); got != "talk" {
			t.Fatalf("node = %q, want talk after reset by substantive words", got)
		}
	})

	t.Run("a tool that runs resets the run", func(t *testing.T) {
		r := newAckLoopRig(t, ackLoopFlow, "zh", false)
		r.botSpeaksAndPlaysOut(t, r.opening)
		for i := 1; i < ackLoopLimit; i++ {
			id := "a" + string(rune('0'+i))
			r.model.events <- provider.Event{Type: provider.EventTypeInputTranscript, ItemID: id, Text: "好的。", IsFinal: true}
			r.botSpeaksAndPlaysOut(t, "请问您需要吗？")
		}
		// A non-moving tool runs and resets the count.
		r.model.events <- provider.Event{Type: provider.EventTypeInputTranscript, ItemID: "t1", Text: "好的。", IsFinal: true}
		r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
		r.model.events <- provider.Event{Type: provider.EventTypeToolCall, ToolCallID: "fc_note", ToolName: "note", ToolArgs: `{"value":"heard"}`}
		r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
		waitFor(t, "note tool answered", func() bool { return len(r.model.recordedToolResults()) >= 1 })
		r.botSpeaksAndPlaysOut(t, "好的，我记下了。")

		for i := 1; i < ackLoopLimit; i++ {
			id := "b" + string(rune('0'+i))
			r.model.events <- provider.Event{Type: provider.EventTypeInputTranscript, ItemID: id, Text: "好的。", IsFinal: true}
			r.botSpeaksAndPlaysOut(t, "请问您需要吗？")
		}
		if r.actions.isArmed() {
			t.Fatal("ending armed despite tool reset")
		}
		if got := r.finalNode(t); got != "talk" {
			t.Fatalf("node = %q, want talk after tool reset", got)
		}
	})

	t.Run("a refused moving tool on an ack cut does not reset the run", func(t *testing.T) {
		r := newAckLoopRig(t, ackLoopFlow, "zh", false)
		r.botSpeaksAndPlaysOut(t, r.opening)

		for i := 1; i <= ackLoopLimit; i++ {
			id := "c" + string(rune('0'+i))
			// Cut the bot with 「好的。」 and have the model try customer_answer
			// (which is refused by RefuseAsAcknowledgement).
			r.cutGeneratingTurn(t, id, "好的。")
			r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
			r.model.events <- provider.Event{Type: provider.EventTypeToolCall, ToolCallID: "fc_" + id, ToolName: "customer_answer", ToolArgs: `{"value":"agree"}`}
			r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
			waitFor(t, "refusal answered", func() bool { return len(r.model.recordedToolResults()) >= i })
		}
		waitFor(t, "closing line asked despite repeated refused calls", func() bool { return len(r.model.spokenLines()) == 1 })
		if got := r.finalNode(t); got != "finish" {
			t.Fatalf("node = %q, want finish", got)
		}
	})
}

// A silent closingTarget (no announce) ends the call without asking for a line
// or cue once the acknowledgement loop hits its limit.
func TestAcknowledgementLoopWithSilentClosingTargetEndsWithoutLine(t *testing.T) {
	r := newAckLoopRig(t, ackLoopSilentFlow, "zh", false)
	r.cutGeneratingTurn(t, "u0", "好的。")
	for i := 1; i < ackLoopLimit; i++ {
		r.cutGeneratingTurn(t, "u"+string(rune('0'+i)), "好的。")
	}
	// The ackLoopLimit-th reply is cut while generating: the silent target
	// closes the session as soon as that turn ends, so nothing further is sent
	// to the model channel after Interrupted.
	before := r.session.currentTurn()
	r.leg.holdFrames(4)
	r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	r.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: toneBytes(5 * r.frameBytes())}
	waitFor(t, "final turn started and queued audio", func() bool {
		r.session.mu.Lock()
		defer r.session.mu.Unlock()
		return r.session.turnSeq > before && r.session.framesQueued > 0
	})
	r.session.bc.mu.Lock()
	prevCut := r.session.bc.cut
	r.session.bc.mu.Unlock()
	r.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: "uFinal"}
	r.model.events <- provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech}
	waitFor(t, "final cut opened", func() bool {
		r.session.bc.mu.Lock()
		defer r.session.bc.mu.Unlock()
		return r.session.bc.cut != nil && r.session.bc.cut != prevCut
	})
	r.leg.holdFrames(0)
	waitFor(t, "call to close", r.session.isClosed)
	if got := r.finalNode(t); got != "finish" {
		t.Fatalf("node = %q, want finish", got)
	}
	if got := r.model.spokenLines(); len(got) != 0 {
		t.Errorf("silent closingTarget asked for lines %v, want none", got)
	}
	if got := r.model.recordedUserText(); len(got) != 0 {
		t.Errorf("silent closingTarget sent cues %v, want none", got)
	}
}

// A flow with no closingTarget has nowhere to move and runs on.
func TestAcknowledgementLoopDoesNothingWithoutClosingTarget(t *testing.T) {
	r := newAckLoopRig(t, ackLoopNoTargetFlow, "zh", false)
	r.cutGeneratingTurn(t, "u0", "好的。")
	for i := 1; i <= ackLoopLimit+1; i++ {
		r.cutGeneratingTurn(t, "u"+string(rune('0'+i)), "好的。")
	}
	if r.session.isClosed() {
		t.Fatal("call closed without a closingTarget")
	}
	if got := r.finalNode(t); got != "talk" {
		t.Fatalf("node = %q, want talk", got)
	}
}

// Pure unit check on isAcknowledgementOnly and ackLoopWatch edge cases:
// questions are content, blank finals are ignored, and EN/ZH ack runs count.
func TestIsAcknowledgementOnlyAndWatchEdges(t *testing.T) {
	t.Parallel()
	cases := []struct {
		lang, text string
		want       bool
	}{
		{"zh", "好的。", true},
		{"zh", "嗯", true},
		{"zh", "嗯，好的。", true},
		{"zh", "好的？", false},
		{"zh", "好的，请问多少钱？", false},
		{"zh", "喂", false},
		{"zh", "   ", false},
		{"en", "okay.", true},
		{"en", "mm-hmm", true},
		{"en", "yeah, okay", true},
		{"en", "okay?", false},
		{"en", "okay, tell me more", false},
		{"en", "hello", false},
	}
	for _, tc := range cases {
		if got := isAcknowledgementOnly(tc.lang, tc.text); got != tc.want {
			t.Errorf("isAcknowledgementOnly(%q, %q) = %v, want %v", tc.lang, tc.text, got, tc.want)
		}
	}

	spec, err := flow.Load([]byte(ackLoopFlow))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	engine := flow.NewEngine(spec, "zh", nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	w := newAckLoopWatch("zh", engine.NodeID())

	// Blank final neither increments nor resets an in-progress run.
	w.onCallerSpoke("talk", "好的。")
	if w.onTurnDone(2, false, true, false, false, false, true, engine) {
		t.Fatal("closed after 1 turn")
	}
	w.onCallerSpoke("talk", "   ")
	if w.count != 1 {
		t.Fatalf("count = %d after blank final, want 1", w.count)
	}
	// Keypress resets the run.
	w.onCallerKeyed()
	if w.count != 0 || w.isAckAwaitingReply {
		t.Fatalf("keypress did not reset watch: %+v", w)
	}
	// Muted turn and phase line do not count.
	w.onCallerSpoke("talk", "好的。")
	w.onTurnDone(3, false, false, false, true, false, true, engine)
	w.onCallerSpoke("talk", "好的。")
	w.onTurnDone(4, false, false, false, false, true, true, engine)
	if w.count != 0 {
		t.Fatalf("muted/phase-line turns incremented count to %d", w.count)
	}
}
