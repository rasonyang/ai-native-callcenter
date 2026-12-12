// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"sync"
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

// ackFloorClock controls Orchestrator.budgetAfter in tests so floor-wait
// backstops fire deterministically without sleeping.
type ackFloorClock struct {
	mu     sync.Mutex
	armed  []time.Duration
	fireCh chan time.Time
}

func newAckFloorClock() *ackFloorClock {
	return &ackFloorClock{fireCh: make(chan time.Time, 4)}
}

func (c *ackFloorClock) after(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.armed = append(c.armed, d)
	return c.fireCh
}

func (c *ackFloorClock) armedCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.armed)
}

func (c *ackFloorClock) fire() { c.fireCh <- time.Now() }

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
	floorClock    *ackFloorClock
	opening       string
	driveDone     chan struct{}
	playbackCount atomic.Int64
}

func newAckLoopRig(t *testing.T, flowJSON, language string, isCallerFirst bool) *ackLoopRig {
	t.Helper()
	profile := provider.QwenProfile()
	sw := &orderedSwitch{}
	clock := newAckFloorClock()
	r := &ackLoopRig{
		leg:        newFakeLeg(media.LawMu),
		model:      newFakeModel(),
		sw:         sw,
		logs:       &syncBuffer{},
		wait:       newVerdictWait(),
		replay:     &holdClock{},
		floorClock: clock,
		driveDone:  make(chan struct{}),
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
	o.budgetAfter = clock.after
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
	r.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: toneBytes(2 * r.frameBytes())}
	r.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: text, IsFinal: true}
	r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
	waitLong(t, "turn to finish and play out", func() bool {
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

// cutGeneratingTurnOnly starts a bot turn, cuts it while generating
// (IsInterrupted=true), stops speech, and leaves the final transcript to the
// caller.
func (r *ackLoopRig) cutGeneratingTurnOnly(t *testing.T, item string) *openCut {
	t.Helper()
	before := r.session.currentTurn()
	r.leg.holdFrames(2)
	r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	r.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: toneBytes(2 * r.frameBytes())}
	waitLong(t, "turn started and queued audio", func() bool {
		r.session.mu.Lock()
		defer r.session.mu.Unlock()
		return r.session.turnSeq > before && r.session.framesQueued > 0
	})
	r.session.bc.mu.Lock()
	prevCut := r.session.bc.cut
	r.session.bc.mu.Unlock()
	r.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: item}
	r.model.events <- provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech}
	var opened *openCut
	waitFor(t, "cut opened", func() bool {
		r.session.bc.mu.Lock()
		defer r.session.bc.mu.Unlock()
		if r.session.bc.cut != nil && r.session.bc.cut != prevCut {
			opened = r.session.bc.cut
			return true
		}
		return false
	})
	r.leg.holdFrames(0)
	r.model.events <- provider.Event{Type: provider.EventTypeSpeechStopped, ItemID: item}
	r.drainDrive(t)
	return opened
}

// cutGeneratingTurn starts a bot turn, cuts it while generating, and delivers
// the cutting utterance's final transcript.
func (r *ackLoopRig) cutGeneratingTurn(t *testing.T, item, text string) {
	t.Helper()
	cut := r.cutGeneratingTurnOnly(t, item)
	r.model.events <- provider.Event{Type: provider.EventTypeInputTranscript, ItemID: item, Text: text, IsFinal: true}
	waitFor(t, "cut verdict settled", func() bool {
		r.session.bc.mu.Lock()
		defer r.session.bc.mu.Unlock()
		return cut.verdict != cutVerdictUnknown
	})
	r.drainDrive(t)
}

// cutTailTurnOnly plays a bot turn through ResponseDone with audio still held,
// cuts its tail with SpeechStarted, stops speech, and leaves the final
// transcript to the caller.
func (r *ackLoopRig) cutTailTurnOnly(t *testing.T, item string) *openCut {
	t.Helper()
	before := r.session.currentTurn()
	r.leg.holdFrames(2)
	r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	r.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: toneBytes(2 * r.frameBytes())}
	r.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: "请问您还有别的事吗？", IsFinal: true}
	r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
	waitLong(t, "turn finished generating", func() bool {
		r.session.mu.Lock()
		defer r.session.mu.Unlock()
		return r.session.turnSeq > before && !r.session.isResponding
	})
	r.drainDrive(t)
	r.session.bc.mu.Lock()
	prevCut := r.session.bc.cut
	r.session.bc.mu.Unlock()
	r.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: item}
	var opened *openCut
	waitFor(t, "tail cut opened", func() bool {
		r.session.bc.mu.Lock()
		defer r.session.bc.mu.Unlock()
		if r.session.bc.cut != nil && r.session.bc.cut != prevCut {
			opened = r.session.bc.cut
			return true
		}
		return false
	})
	r.leg.holdFrames(0)
	r.model.events <- provider.Event{Type: provider.EventTypeSpeechStopped, ItemID: item}
	r.drainDrive(t)
	return opened
}

// cutTailTurn cuts a turn's playing tail and delivers the cutting utterance's
// final transcript.
func (r *ackLoopRig) cutTailTurn(t *testing.T, item, text string) {
	t.Helper()
	cut := r.cutTailTurnOnly(t, item)
	r.model.events <- provider.Event{Type: provider.EventTypeInputTranscript, ItemID: item, Text: text, IsFinal: true}
	waitFor(t, "tail cut verdict settled", func() bool {
		r.session.bc.mu.Lock()
		defer r.session.bc.mu.Unlock()
		return cut.verdict != cutVerdictUnknown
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

// PR #892 review finding 2: a cooperating caller who waits for each bot turn
// to finish playing and answers a run of yes/no verification questions with
// "是的", "对", "可以", "好的" is never counted against ackLoopLimit.
func TestCooperatingYesNoVerificationAnswersAreNeverClosed(t *testing.T) {
	r := newAckLoopRig(t, ackLoopFlow, "zh", false)
	r.botSpeaksAndPlaysOut(t, r.opening)

	answers := []string{"是的。", "对。", "对。", "是的。", "可以。", "好的。"}
	for i, ans := range answers {
		id := "v" + string(rune('0'+i))
		r.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: id}
		r.model.events <- provider.Event{Type: provider.EventTypeSpeechStopped, ItemID: id}
		r.model.events <- provider.Event{Type: provider.EventTypeInputTranscript, ItemID: id, Text: ans, IsFinal: true}
		r.drainDrive(t)
		r.botSpeaksAndPlaysOut(t, "好的，请问下一个问题确认吗？")
	}
	if r.actions.isArmed() {
		t.Fatal("cooperating yes/no answers armed an ending")
	}
	if got := r.finalNode(t); got != "talk" {
		t.Fatalf("final node = %q, want talk", got)
	}
}

// PR #892 review finding 1: when the ackLoopLimit-th reply is cut by
// substantive words (while generating or during its playing tail), the watch
// waits for the cutting utterance's transcript instead of closing on unread
// words, resets the run, and lets the bot answer the caller.
func TestFifthReplyCutBySubstantiveQuestionResetsAndAnswers(t *testing.T) {
	t.Run("cut while generating", func(t *testing.T) {
		r := newAckLoopRig(t, ackLoopFlow, "zh", false)
		r.botSpeaksAndPlaysOut(t, r.opening)
		// Start the run and answer ackLoopLimit-1 ack cuts (u0..u3).
		r.cutGeneratingTurn(t, "u0", "好的。")
		for i := 1; i < ackLoopLimit; i++ {
			r.cutGeneratingTurn(t, "u"+string(rune('0'+i)), "好的。")
		}
		// Reply 5 is cut while generating by a real question; TURN_DONE must
		// NOT close before the transcript arrives.
		cut := r.cutGeneratingTurnOnly(t, "q1")
		if r.actions.isArmed() || r.floorClock.armedCount() != 0 {
			t.Fatal("closed or armed floor wait before reading the cutting utterance's transcript")
		}
		r.model.events <- provider.Event{Type: provider.EventTypeInputTranscript, ItemID: "q1", Text: "那优惠持续多久？", IsFinal: true}
		waitFor(t, "question cut verdict settled", func() bool {
			r.session.bc.mu.Lock()
			defer r.session.bc.mu.Unlock()
			return cut.verdict == cutVerdictContent
		})
		r.drainDrive(t)
		// Bot answers the question cleanly; no ending armed.
		r.botSpeaksAndPlaysOut(t, "优惠持续到本月底。")
		if r.actions.isArmed() || r.floorClock.armedCount() != 0 {
			t.Fatal("substantive question over the fifth reply did not cancel the close")
		}
		if got := r.finalNode(t); got != "talk" {
			t.Fatalf("final node = %q, want talk", got)
		}
	})

	t.Run("tail cut at barge-in", func(t *testing.T) {
		r := newAckLoopRig(t, ackLoopFlow, "zh", false)
		r.botSpeaksAndPlaysOut(t, r.opening)
		r.cutTailTurn(t, "u0", "好的。")
		for i := 1; i < ackLoopLimit; i++ {
			r.cutTailTurn(t, "u"+string(rune('0'+i)), "好的。")
		}
		// Reply 5 finishes generating (arms crossedInTurn), then its tail is
		// cut by a real question. BARGE_IN must NOT close before the transcript.
		cut := r.cutTailTurnOnly(t, "q2")
		if r.actions.isArmed() || r.floorClock.armedCount() != 0 {
			t.Fatal("closed or armed floor wait at BARGE_IN before reading transcript")
		}
		r.model.events <- provider.Event{Type: provider.EventTypeInputTranscript, ItemID: "q2", Text: "那优惠持续多久？", IsFinal: true}
		waitFor(t, "question tail cut verdict settled", func() bool {
			r.session.bc.mu.Lock()
			defer r.session.bc.mu.Unlock()
			return cut.verdict == cutVerdictContent
		})
		r.drainDrive(t)
		r.botSpeaksAndPlaysOut(t, "优惠持续到本月底。")
		if r.actions.isArmed() || r.floorClock.armedCount() != 0 {
			t.Fatal("substantive question on tail cut did not cancel the close")
		}
		if got := r.finalNode(t); got != "talk" {
			t.Fatalf("final node = %q, want talk", got)
		}
	})
}

// #635 case 2 + PR #892 findings 1 & 4: a callee cuts every bot turn while
// generating with 「好的。」. At ackLoopLimit the watch waits for the cutting
// utterance's verdict; once confirmed as an acknowledgement (or blank) while
// the provider holds the floor for its next reply, it waits for PLAYBACK_DONE
// rather than sending SpeakText over an active turn, then moves to
// closingTarget, seals uninvited turns, speaks the closing line and hangs up.
func TestAcknowledgementCutLoopWhileGeneratingWaitsForVerdictAndFloor(t *testing.T) {
	for _, tc := range []struct {
		name      string
		finalText string
	}{
		{"confirmed by acknowledgement", "好的。"},
		{"confirmed by blank cut", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newAckLoopRig(t, ackLoopFlow, "zh", false)
			r.botSpeaksAndPlaysOut(t, r.opening)
			r.cutGeneratingTurn(t, "u0", "好的。")
			for i := 1; i < ackLoopLimit; i++ {
				r.cutGeneratingTurn(t, "u"+string(rune('0'+i)), "好的。")
				if r.actions.isArmed() {
					t.Fatalf("ending armed after only %d ack-cut replies", i)
				}
			}

			// Reply 5 is cut while generating, and the provider immediately
			// starts turn N+1 to answer that cut before its final arrives.
			cut := r.cutGeneratingTurnOnly(t, "uFinal")
			r.leg.holdFrames(4)
			r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
			r.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: toneBytes(5 * r.frameBytes())}
			waitFor(t, "provider reply to final cut holding floor", r.session.isHoldingTheFloor)

			// Final arrives: confirms the cut, sees floor busy, arms floor wait
			// without asking for the closing line yet.
			r.model.events <- provider.Event{Type: provider.EventTypeInputTranscript, ItemID: "uFinal", Text: tc.finalText, IsFinal: true}
			waitFor(t, "final cut verdict settled", func() bool {
				r.session.bc.mu.Lock()
				defer r.session.bc.mu.Unlock()
				return cut.verdict != cutVerdictUnknown
			})
			waitFor(t, "floor wait armed", func() bool { return r.floorClock.armedCount() == 1 })
			if len(r.model.spokenLines()) != 0 {
				t.Fatalf("asked for closing line while floor was busy: %v", r.model.spokenLines())
			}

			// The in-flight reply finishes and drains -> PLAYBACK_DONE frees
			// the floor and asks for the closing line cleanly.
			r.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: "请问还有别的事吗？", IsFinal: true}
			r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
			r.leg.holdFrames(0)

			waitFor(t, "closing line asked after floor freed", func() bool { return len(r.model.spokenLines()) == 1 })
			if got := r.model.spokenLines()[0]; got != "感谢您的时间，再见。" {
				t.Errorf("closing line = %q, want finish announce", got)
			}

			// Any uninvited turn after the closing line is asked for is muted.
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
		})
	}
}

// PR #892 review finding 4 (backstop): when a decided acknowledgement-cut
// ending waits for the floor and the callee keeps cutting so PLAYBACK_DONE
// never arrives, the bounded ackLoopFloorWait backstop forces the closing line
// and ends the call.
func TestAcknowledgementCutLoopFloorBackstopForcesClose(t *testing.T) {
	r := newAckLoopRig(t, ackLoopFlow, "zh", false)
	r.botSpeaksAndPlaysOut(t, r.opening)
	r.cutGeneratingTurn(t, "u0", "好的。")
	for i := 1; i < ackLoopLimit; i++ {
		r.cutGeneratingTurn(t, "u"+string(rune('0'+i)), "好的。")
	}

	cut := r.cutGeneratingTurnOnly(t, "uFinal")
	r.leg.holdFrames(4)
	r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	r.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: toneBytes(5 * r.frameBytes())}
	waitFor(t, "reply holding floor", r.session.isHoldingTheFloor)

	r.model.events <- provider.Event{Type: provider.EventTypeInputTranscript, ItemID: "uFinal", Text: "好的。", IsFinal: true}
	waitFor(t, "final cut settled", func() bool {
		r.session.bc.mu.Lock()
		defer r.session.bc.mu.Unlock()
		return cut.verdict == cutVerdictAck
	})
	waitFor(t, "floor wait armed", func() bool { return r.floorClock.armedCount() == 1 })

	// Floor stays busy; firing the backstop forces the closing line.
	r.floorClock.fire()
	waitFor(t, "closing line forced by backstop", func() bool { return len(r.model.spokenLines()) == 1 })
	r.leg.holdFrames(0)

	r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted, IsSpokenLine: true}
	r.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: toneBytes(5 * r.frameBytes())}
	r.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: "感谢您的时间，再见。", IsFinal: true}
	r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}

	waitFor(t, "call closed after forced closing line", r.session.isClosed)
	if got := r.finalNode(t); got != "finish" {
		t.Errorf("final node = %q, want finish", got)
	}
}

// #635 case 2 (tail cuts): each bot turn finishes generating before the callee
// cuts its playing tail with 「好的。」, so PLAYBACK_DONE never fires. On the
// ackLoopLimit-th reply a tail cut waits for the cutting utterance's verdict;
// once 「好的。」 arrives with the floor free, the call moves to closingTarget,
// and cutting the closing line ends the call at once.
func TestAcknowledgementTailCutLoopReachesClosingTarget(t *testing.T) {
	r := newAckLoopRig(t, ackLoopFlow, "zh", false)
	r.botSpeaksAndPlaysOut(t, r.opening)

	r.cutTailTurn(t, "u0", "好的。")
	for i := 1; i < ackLoopLimit; i++ {
		r.cutTailTurn(t, "u"+string(rune('0'+i)), "好的。")
		if r.actions.isArmed() {
			t.Fatalf("ending armed after only %d tail-cut replies", i)
		}
	}

	// Reply 5 finishes generating and its tail is cut; BARGE_IN waits for the
	// cutting utterance's transcript before deciding.
	cut := r.cutTailTurnOnly(t, "uCut")
	if r.actions.isArmed() || len(r.model.spokenLines()) != 0 {
		t.Fatal("ending armed before cutting utterance's transcript arrived")
	}

	// Final confirms 「好的。」 with the floor free -> asks for closing line.
	r.model.events <- provider.Event{Type: provider.EventTypeInputTranscript, ItemID: "uCut", Text: "好的。", IsFinal: true}
	waitFor(t, "tail cut verdict settled", func() bool {
		r.session.bc.mu.Lock()
		defer r.session.bc.mu.Unlock()
		return cut.verdict == cutVerdictAck
	})
	waitFor(t, "closing line asked", func() bool { return len(r.model.spokenLines()) == 1 })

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

// Reset conditions (including PR #892 review finding 3): substantive words, a
// non-cut reply, a NO_INPUT silence + dead-air cue, and a tool that runs all
// reset the run; a refused moving tool on an ack cut does not reset it.
func TestAcknowledgementLoopResetConditions(t *testing.T) {
	t.Run("substantive words reset the run", func(t *testing.T) {
		r := newAckLoopRig(t, ackLoopFlow, "zh", false)
		r.botSpeaksAndPlaysOut(t, r.opening)
		r.cutGeneratingTurn(t, "u0", "好的。")
		for i := 1; i < ackLoopLimit-1; i++ {
			r.cutGeneratingTurn(t, "a"+string(rune('0'+i)), "好的。")
		}
		// Substantive words cut and reset the run.
		r.cutGeneratingTurn(t, "words", "请问优惠持续多久？")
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

	t.Run("non-cut reply resets the run", func(t *testing.T) {
		r := newAckLoopRig(t, ackLoopFlow, "zh", false)
		r.botSpeaksAndPlaysOut(t, r.opening)
		// ackLoopLimit-1 ack cuts (u0, a1..a_{N-2}) answered by N-1 replies.
		r.cutGeneratingTurn(t, "u0", "好的。")
		for i := 1; i < ackLoopLimit-1; i++ {
			r.cutGeneratingTurn(t, "a"+string(rune('0'+i)), "好的。")
		}
		// Reply N-1 plays out cleanly, then caller answers "好的。" (not a cut) -> resets.
		r.botSpeaksAndPlaysOut(t, "请问您需要吗？")
		r.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: "ok1"}
		r.model.events <- provider.Event{Type: provider.EventTypeSpeechStopped, ItemID: "ok1"}
		r.model.events <- provider.Event{Type: provider.EventTypeInputTranscript, ItemID: "ok1", Text: "好的。", IsFinal: true}
		r.drainDrive(t)
		r.botSpeaksAndPlaysOut(t, "好的，那我再确认一下。")

		r.cutGeneratingTurn(t, "b0", "好的。")
		for i := 1; i < ackLoopLimit; i++ {
			r.cutGeneratingTurn(t, "b"+string(rune('0'+i)), "好的。")
		}
		if r.actions.isArmed() {
			t.Fatal("ending armed despite reset by non-cut reply")
		}
		if got := r.finalNode(t); got != "talk" {
			t.Fatalf("node = %q, want talk", got)
		}
	})

	t.Run("NO_INPUT silence breaks the consecutive run", func(t *testing.T) {
		r := newAckLoopRig(t, ackLoopFlow, "zh", false)
		r.botSpeaksAndPlaysOut(t, r.opening)
		// 2 ack cuts, then a NO_INPUT silence and dead-air cue, then 1 ack cut,
		// then NO_INPUT and cue, then 2 ack cuts: total 5 spread across
		// silences, never 5 consecutive.
		r.cutGeneratingTurn(t, "u0", "好的。")
		r.cutGeneratingTurn(t, "u1", "好的。")
		r.botSpeaksAndPlaysOut(t, "请问您需要吗？")
		r.session.emit(Event{Type: EventTypeNoInput, Turn: r.session.currentTurn()})
		r.drainDrive(t)
		r.botSpeaksAndPlaysOut(t, "您好，您还在听吗？")

		r.cutGeneratingTurn(t, "u2", "嗯。")
		r.botSpeaksAndPlaysOut(t, "请问您需要吗？")
		r.session.emit(Event{Type: EventTypeNoInput, Turn: r.session.currentTurn()})
		r.drainDrive(t)
		r.botSpeaksAndPlaysOut(t, "您好，您还在听吗？")

		r.cutGeneratingTurn(t, "u3", "好的。")
		r.cutGeneratingTurn(t, "u4", "好的。")
		r.botSpeaksAndPlaysOut(t, "请问您需要吗？")
		if r.actions.isArmed() {
			t.Fatal("acknowledgements spread across silences closed the call")
		}
		if got := r.finalNode(t); got != "talk" {
			t.Fatalf("node = %q, want talk", got)
		}
	})

	t.Run("a tool that runs resets the run", func(t *testing.T) {
		r := newAckLoopRig(t, ackLoopFlow, "zh", false)
		r.botSpeaksAndPlaysOut(t, r.opening)
		r.cutGeneratingTurn(t, "u0", "好的。")
		for i := 1; i < ackLoopLimit; i++ {
			r.cutGeneratingTurn(t, "a"+string(rune('0'+i)), "好的。")
		}
		// A non-moving tool runs and resets the count.
		r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
		r.model.events <- provider.Event{Type: provider.EventTypeToolCall, ToolCallID: "fc_note", ToolName: "note", ToolArgs: `{"value":"heard"}`}
		r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
		waitFor(t, "note tool answered", func() bool { return len(r.model.recordedToolResults()) >= 1 })
		r.botSpeaksAndPlaysOut(t, "好的，我记下了。")

		r.cutGeneratingTurn(t, "b0", "好的。")
		for i := 1; i < ackLoopLimit; i++ {
			r.cutGeneratingTurn(t, "b"+string(rune('0'+i)), "好的。")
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

		// Each cycle: callee cuts with 「好的。」 -> model makes a bare
		// customer_answer call (refused by RefuseAsAcknowledgement) -> next
		// iteration's cutGeneratingTurn is the spoken reply to the refusal,
		// cut by the next 「好的。」.
		for i := 1; i <= ackLoopLimit; i++ {
			id := "c" + string(rune('0'+i))
			r.cutGeneratingTurn(t, id, "好的。")
			r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
			r.model.events <- provider.Event{Type: provider.EventTypeToolCall, ToolCallID: "fc_" + id, ToolName: "customer_answer", ToolArgs: `{"value":"agree"}`}
			r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
			waitFor(t, "refusal answered", func() bool { return len(r.model.recordedToolResults()) >= i })
			r.drainDrive(t)
		}
		// The 5th spoken reply plays out cleanly -> closes on PLAYBACK_DONE.
		r.botSpeaksAndPlaysOut(t, "请问您要不要考虑这个续约优惠？")
		waitFor(t, "closing line asked despite repeated refused calls", func() bool { return len(r.model.spokenLines()) == 1 })
		if got := r.finalNode(t); got != "finish" {
			t.Fatalf("node = %q, want finish", got)
		}
	})
}

// A silent closingTarget (no announce) ends the call without asking for a line
// or cue once the acknowledgement-cut loop is confirmed with the floor free.
func TestAcknowledgementLoopWithSilentClosingTargetEndsWithoutLine(t *testing.T) {
	r := newAckLoopRig(t, ackLoopSilentFlow, "zh", false)
	r.cutGeneratingTurn(t, "u0", "好的。")
	for i := 1; i < ackLoopLimit; i++ {
		r.cutGeneratingTurn(t, "u"+string(rune('0'+i)), "好的。")
	}
	// Reply 5 is cut while generating, and the cutting utterance confirms
	// 「好的。」 with the floor free -> silent target ends without a line.
	cut := r.cutGeneratingTurnOnly(t, "uFinal")
	r.model.events <- provider.Event{Type: provider.EventTypeInputTranscript, ItemID: "uFinal", Text: "好的。", IsFinal: true}
	waitFor(t, "final cut settled", func() bool {
		r.session.bc.mu.Lock()
		defer r.session.bc.mu.Unlock()
		return cut.verdict == cutVerdictAck
	})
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

// Pure unit check on ackLoopWatch edge cases: out-of-order cut final before
// TURN_DONE, stale earlier cutTurn ignored, blank non-cut ignored, keypress
// reset, non-ack bot turn reset, muted/phase-line turns.
func TestAckLoopWatchEdges(t *testing.T) {
	t.Parallel()
	spec, err := flow.Load([]byte(ackLoopFlow))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	engine := flow.NewEngine(spec, "zh", nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	w := newAckLoopWatch(engine.NodeID())

	// Blank non-cut final neither increments nor resets an in-progress run.
	w.onCallerSpoke("talk", "好的。", cutFinalAck, 1)
	if w.onTurnDone(2, false, false, true, false, false, false, true, engine) {
		t.Fatal("decided after 1 turn")
	}
	w.onCallerSpoke("talk", "   ", cutFinalNone, 0)
	if w.count != 1 {
		t.Fatalf("count = %d after blank non-cut final, want 1", w.count)
	}
	// An ordinary bot turn that did not answer an ack cut resets the run.
	w.onTurnDone(3, false, false, false, false, false, false, true, engine)
	if w.count != 0 {
		t.Fatalf("count = %d after non-ack bot turn, want 0", w.count)
	}
	// Keypress resets the run.
	w.onCallerSpoke("talk", "好的。", cutFinalAck, 3)
	w.onTurnDone(4, false, false, true, false, false, false, true, engine)
	w.onCallerKeyed()
	if w.count != 0 || w.isAckCutAwaitingReply {
		t.Fatalf("keypress did not reset watch: %+v", w)
	}
	// Muted turn and phase line do not increment count.
	w.onCallerSpoke("talk", "好的。", cutFinalAck, 4)
	w.onTurnDone(5, false, false, false, false, true, false, true, engine)
	w.onCallerSpoke("talk", "好的。", cutFinalAck, 5)
	w.onTurnDone(6, false, false, false, false, false, true, true, engine)
	if w.count != 0 {
		t.Fatalf("muted/phase-line turns incremented count to %d", w.count)
	}

	// Out-of-order cut final: cutTurn 11 arrives BEFORE TurnDone(11, isCut=true)
	// reaches ackLoopLimit -> settles immediately without stalling.
	for i := 0; i < ackLoopLimit-1; i++ {
		turn := 7 + i
		w.onCallerSpoke("talk", "好的。", cutFinalAck, turn-1)
		if w.onTurnDone(turn, false, false, true, false, false, false, true, engine) {
			t.Fatalf("decided early at step %d", i)
		}
	}
	w.onCallerSpoke("talk", "好的。", cutFinalAck, 10)
	// Cut of turn 11 arrives ahead of TurnDone(11).
	w.onCallerSpoke("talk", "好的。", cutFinalAck, 11)
	if !w.onTurnDone(11, false, false, true, false, false, false, true, engine) {
		t.Fatal("out-of-order confirmed ack cut did not decide at TurnDone(11)")
	}

	// Stale cutTurn (< awaitingCutTurn) must not confirm awaitingCutTurn.
	w = newAckLoopWatch(engine.NodeID())
	for i := 0; i < ackLoopLimit; i++ {
		turn := 2 + i
		w.onCallerSpoke("talk", "好的。", cutFinalAck, turn-1)
		w.onTurnDone(turn, false, false, true, false, false, false, true, engine)
	}
	if w.awaitingCutTurn != 6 {
		t.Fatalf("awaitingCutTurn = %d, want 6", w.awaitingCutTurn)
	}
	if w.onCallerSpoke("talk", "好的。", cutFinalAck, 5) {
		t.Fatal("stale cutTurn 5 confirmed awaitingCutTurn 6")
	}
	if !w.onCallerSpoke("talk", "好的。", cutFinalAck, 6) {
		t.Fatal("matching cutTurn 6 did not confirm awaitingCutTurn 6")
	}
}
