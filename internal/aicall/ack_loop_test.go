// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"strconv"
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
	"github.com/rasonyang/ai-native-callcenter/internal/store"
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

// ackLoopToolFlow is ackLoopFlow's pitch with an agreement that moves the call
// to a phase with no lead and no line, and a price lookup over HTTP.
const ackLoopToolFlow = `{
	"id": "ack-loop-tool-test",
	"specVersion": "v2",
	"initialNode": "talk",
	"global": {
		"persona": {"zh": "你是外呼助手。", "en": "You are an outbound assistant."},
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
		"lookup_price": {
			"description": {"zh": "查询价格。", "en": "Look up the price."},
			"parameters": {"type": "object", "properties": {"q": {"type": "string"}}, "required": ["q"]},
			"http": {"path": "/kb", "body": {"q": "{args.q}"},
				"successWhen": {"path": "retCode", "equals": "000000"},
				"result": {"answer": "data.answer"}}
		}
	},
	"nodes": {
		"talk": {
			"announce": {
				"zh": "您好，我是安，给您来电是想介绍一下您套餐的续约优惠。现在续约可以享受八折，请问您需要吗？",
				"en": "Hello, this is Ann calling about a renewal offer for your plan. You can get 20 percent off, would you like it?"
			},
			"instruction": {"zh": "听客户答复并调用 customer_answer。", "en": "Listen and call customer_answer."},
			"tools": ["customer_answer", "lookup_price"],
			"transitions": [
				{"on": "TOOL_RESULT", "tool": "customer_answer", "condition": {"slot": "answer", "op": "EQ", "value": "agree"}, "target": "agreed"}
			]
		},
		"agreed": {
			"instruction": {"zh": "确认办理并问对方还有没有别的事。", "en": "Confirm and ask whether there is anything else."},
			"tools": []
		},
		"finish": {
			"announce": {"zh": "感谢您的时间，再见。", "en": "Thank you for your time, goodbye."},
			"instruction": {"zh": "结束通话。", "en": "End the call."},
			"isTerminal": true
		}
	}
}`

// ackQuestion is a caller's real question, said over the bot.
const ackQuestion = "等一下，我想问下价格是多少？"

// ackLoopGivenUpLog is the line that says a waiting ending was given up.
const ackLoopGivenUpLog = "acknowledgement-cut loop ending given up; the run starts over"

// ackFloorClock controls Orchestrator.budgetAfter in tests so floor-wait
// backstops fire deterministically without sleeping. With gate set, arming
// holds drive until the gate closes.
type ackFloorClock struct {
	mu     sync.Mutex
	armed  []time.Duration
	fireCh chan time.Time
	gate   chan struct{}
}

func newAckFloorClock() *ackFloorClock {
	return &ackFloorClock{fireCh: make(chan time.Time, 4)}
}

func (c *ackFloorClock) after(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	c.armed = append(c.armed, d)
	gate := c.gate
	c.mu.Unlock()
	if gate != nil {
		<-gate
	}
	return c.fireCh
}

// holdArming has the next arming hold drive until the returned gate closes.
func (c *ackFloorClock) holdArming() chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gate = make(chan struct{})
	return c.gate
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
	transcripts   *fakeTranscripts
	callID        uuid.UUID
	driveDone     chan struct{}
	playbackCount atomic.Int64
}

func newAckLoopRig(t *testing.T, flowJSON, language string, isCallerFirst bool) *ackLoopRig {
	t.Helper()
	return newAckLoopRigOn(t, flowJSON, language, isCallerFirst, "", nil)
}

// newAckLoopRigOn is newAckLoopRig with the flow's HTTP tools served from
// backendURL and, when waitLines is set, the wait line's clock in the test's
// hands.
func newAckLoopRigOn(t *testing.T, flowJSON, language string, isCallerFirst bool,
	backendURL string, waitLines *waitClock) *ackLoopRig {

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
	if waitLines != nil {
		o.toolWaitDue = waitLines.start
	}
	spec, err := flow.Load([]byte(flowJSON))
	if err != nil {
		t.Fatalf("load flow: %v", err)
	}
	engine := flow.NewEngine(spec, language, nil, log)
	r.callID = uuid.Must(uuid.NewV7())
	recorder, transcripts, _ := recorderWithTranscript(t, r.callID, time.Now())
	r.transcripts = transcripts
	facts := testFacts()
	facts.callType, facts.isPlacedToCustomer = callTypeOutbound, true
	r.actions = &callActions{orchestrator: o, log: log, callerChannel: "chan-635", recorder: recorder, facts: facts}
	r.runtime = flow.NewRuntime(engine, r.actions, flow.NewBackend(backendURL), nil, log)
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

// callerLines is how many caller lines drive has recorded.
func (r *ackLoopRig) callerLines() int {
	n := 0
	for _, line := range r.transcripts.get(r.callID) {
		if line.Speaker == store.SpeakerCustomer {
			n++
		}
	}
	return n
}

// sendFinal delivers an utterance's final transcript and waits until drive has
// recorded it: empty channels alone do not show that, as the session takes the
// model's event before it queues its own. A blank final leaves no line, and
// counts and resets nothing either.
func (r *ackLoopRig) sendFinal(t *testing.T, item, text string) {
	t.Helper()
	before := r.callerLines()
	r.model.events <- provider.Event{Type: provider.EventTypeInputTranscript, ItemID: item, Text: text, IsFinal: true}
	if strings.TrimSpace(text) != "" {
		waitFor(t, "drive to record the final", func() bool { return r.callerLines() > before })
	}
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
	return r.cutTheTurn(t, item)
}

// cutTheTurn has the caller's speech (item) cut the turn being made, the engine
// cancelling it, and stops the speech; the final transcript is left to the
// caller. It returns the cut the session opened.
func (r *ackLoopRig) cutTheTurn(t *testing.T, item string) *openCut {
	t.Helper()
	prevCut := r.openCutNow()
	r.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: item}
	r.model.events <- provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech}
	opened := r.awaitCutAfter(t, prevCut)
	r.leg.holdFrames(0)
	r.model.events <- provider.Event{Type: provider.EventTypeSpeechStopped, ItemID: item}
	r.drainDrive(t)
	return opened
}

// openCutNow is the session's open cut.
func (r *ackLoopRig) openCutNow() *openCut {
	r.session.bc.mu.Lock()
	defer r.session.bc.mu.Unlock()
	return r.session.bc.cut
}

// awaitCutAfter waits for the session to open a cut other than prev.
func (r *ackLoopRig) awaitCutAfter(t *testing.T, prev *openCut) *openCut {
	t.Helper()
	var opened *openCut
	waitFor(t, "cut opened", func() bool {
		opened = r.openCutNow()
		return opened != nil && opened != prev
	})
	return opened
}

// verdictOf is a cut's verdict.
func (r *ackLoopRig) verdictOf(cut *openCut) cutVerdict {
	r.session.bc.mu.Lock()
	defer r.session.bc.mu.Unlock()
	return cut.verdict
}

// finalOf delivers an utterance's final transcript and lets drive take it in.
func (r *ackLoopRig) finalOf(t *testing.T, item, text string) {
	t.Helper()
	r.sendFinal(t, item, text)
	r.drainDrive(t)
}

// cutGeneratingTurn starts a bot turn, cuts it while generating, and delivers
// the cutting utterance's final transcript.
func (r *ackLoopRig) cutGeneratingTurn(t *testing.T, item, text string) {
	t.Helper()
	cut := r.cutGeneratingTurnOnly(t, item)
	r.sendFinal(t, item, text)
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
	r.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: "好的，请问您还有别的事吗？", IsFinal: true}
	r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
	waitLong(t, "turn finished generating", func() bool {
		r.session.mu.Lock()
		defer r.session.mu.Unlock()
		return r.session.turnSeq > before && !r.session.isResponding
	})
	r.drainDrive(t)
	return r.cutTheTail(t, item)
}

// cutTheTail has the caller's speech (item) cut the playing tail of a turn that
// has finished generating, and stops the speech; the final transcript is left
// to the caller.
func (r *ackLoopRig) cutTheTail(t *testing.T, item string) *openCut {
	t.Helper()
	prevCut := r.openCutNow()
	r.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: item}
	opened := r.awaitCutAfter(t, prevCut)
	r.leg.holdFrames(0)
	r.model.events <- provider.Event{Type: provider.EventTypeSpeechStopped, ItemID: item}
	r.drainDrive(t)
	return opened
}

// finishAndCutTheTail ends the turn being made with its audio still held, and
// has the caller's speech (item) cut its tail.
func (r *ackLoopRig) finishAndCutTheTail(t *testing.T, item string) *openCut {
	t.Helper()
	r.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: "请问您还有别的事吗？", IsFinal: true}
	r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
	waitLong(t, "turn finished generating", func() bool {
		r.session.mu.Lock()
		defer r.session.mu.Unlock()
		return !r.session.isResponding
	})
	r.drainDrive(t)
	return r.cutTheTail(t, item)
}

// decideWhileReplyHolds decides an acknowledgement-loop ending that has to wait
// for the floor: acknowledgement cuts up to the limit and one more, whose final
// (lastFinal) arrives while the bot's reply to it is being made with its audio
// held on the leg. That reply is still the turn in progress when it returns.
func (r *ackLoopRig) decideWhileReplyHolds(t *testing.T, lastFinal string) {
	t.Helper()
	r.botSpeaksAndPlaysOut(t, r.opening)
	for i := 0; i < ackLoopLimit; i++ {
		r.cutGeneratingTurn(t, "u"+strconv.Itoa(i), "好的。")
		if r.actions.isArmed() {
			t.Fatalf("ending armed after only %d acknowledgement cuts", i+1)
		}
	}
	cut := r.cutGeneratingTurnOnly(t, "uLast")
	r.leg.holdFrames(4)
	r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	r.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: toneBytes(5 * r.frameBytes())}
	waitFor(t, "the reply to the last cut to hold the floor", r.session.isHoldingTheFloor)
	r.finalOf(t, "uLast", lastFinal)
	waitFor(t, "the last cut judged", func() bool { return r.verdictOf(cut) != cutVerdictUnknown })
	waitFor(t, "the ending to wait for the floor", func() bool { return r.floorClock.armedCount() == 1 })
	if lines := r.model.spokenLines(); len(lines) != 0 {
		t.Fatalf("asked for the closing line while the floor was busy: %v", lines)
	}
}

// cutTailTurn cuts a turn's playing tail and delivers the cutting utterance's
// final transcript.
func (r *ackLoopRig) cutTailTurn(t *testing.T, item, text string) {
	t.Helper()
	cut := r.cutTailTurnOnly(t, item)
	r.sendFinal(t, item, text)
	waitFor(t, "tail cut verdict settled", func() bool {
		r.session.bc.mu.Lock()
		defer r.session.bc.mu.Unlock()
		return cut.verdict != cutVerdictUnknown
	})
	r.drainDrive(t)
}

// ackCuts cuts n turns while they are made, each with its own utterance
// (prefix0, prefix1, ...) whose final is text.
func (r *ackLoopRig) ackCuts(t *testing.T, prefix string, n int, text string) {
	t.Helper()
	for i := 0; i < n; i++ {
		r.cutGeneratingTurn(t, prefix+strconv.Itoa(i), text)
	}
}

// requireOpen ends the test's call and fails it unless the call is still in
// node with no line asked for: not moved to its closing target.
func (r *ackLoopRig) requireOpen(t *testing.T, node string) {
	t.Helper()
	if got := r.finalNode(t); got != node {
		t.Errorf("node = %q, want %s", got, node)
	}
	if lines := r.model.spokenLines(); len(lines) != 0 {
		t.Errorf("lines asked for %v, want none: the call was closed", lines)
	}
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

// #635 case 2: a callee cuts every bot turn while it is made with 「好的。」.
// The fifth acknowledgement cut decides the ending, which waits for the floor:
// one more cut's final (an acknowledgement or blank) that arrives while the
// bot's reply holds the floor takes nothing, and the reply's PLAYBACK_DONE
// moves the call to closingTarget, seals uninvited turns, has the closing line
// said and hangs up.
func TestAcknowledgementCutLoopWhileGeneratingWaitsForVerdictAndFloor(t *testing.T) {
	for _, tc := range []struct {
		name      string
		finalText string
	}{
		{"one more acknowledgement", "好的。"},
		{"one more blank cut", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newAckLoopRig(t, ackLoopFlow, "zh", false)
			r.decideWhileReplyHolds(t, tc.finalText)

			// The reply finishes and drains: PLAYBACK_DONE frees the floor and
			// the closing line is asked for.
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

// When the floor stays busy so no PLAYBACK_DONE comes, the one-shot
// ackLoopFloorWait backstop forces the closing line and ends the call.
func TestAcknowledgementCutLoopFloorBackstopForcesClose(t *testing.T) {
	r := newAckLoopRig(t, ackLoopFlow, "zh", false)
	r.decideWhileReplyHolds(t, "好的。")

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
// cuts its playing tail with 「好的。」, so PLAYBACK_DONE never fires. The fifth
// cut decides the ending; the next cut's 「好的。」, arriving with the floor
// free, takes it, and cutting the closing line ends the call at once. Each cut
// falls in the final clause of a finished turn that ends in a question, as
// every cut of the loop in #635 did: they count, or that loop is unbounded.
func TestAcknowledgementTailCutLoopReachesClosingTarget(t *testing.T) {
	r := newAckLoopRig(t, ackLoopFlow, "zh", false)
	r.botSpeaksAndPlaysOut(t, r.opening)

	for i := 0; i < ackLoopLimit; i++ {
		r.cutTailTurn(t, "u"+strconv.Itoa(i), "好的。")
		if r.actions.isArmed() {
			t.Fatalf("ending armed after only %d tail cuts", i+1)
		}
	}

	// The next turn's tail is cut: the decided ending waits for the cut's words.
	cut := r.cutTailTurnOnly(t, "uCut")
	if r.actions.isArmed() || len(r.model.spokenLines()) != 0 {
		t.Fatal("ending taken before the cutting utterance's transcript arrived")
	}

	// The final confirms 「好的。」 with the floor free: the closing line.
	r.finalOf(t, "uCut", "好的。")
	waitFor(t, "the cut judged an acknowledgement", func() bool { return r.verdictOf(cut) == cutVerdictAck })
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

// What starts the run over: substantive words, a non-cut reply, a keypress, a
// NO_INPUT silence, a tool call that succeeds; a refused moving tool, or a tool
// that fails, does not. Without the reset, each case below reaches
// ackLoopLimit, and the reply that plays out last would take the ending.
func TestAcknowledgementLoopResetConditions(t *testing.T) {
	t.Run("substantive words reset the run", func(t *testing.T) {
		r := newAckLoopRig(t, ackLoopFlow, "zh", false)
		r.botSpeaksAndPlaysOut(t, r.opening)
		r.ackCuts(t, "a", ackLoopLimit-1, "好的。")
		r.cutGeneratingTurn(t, "words", "请问优惠持续多久？")
		r.ackCuts(t, "b", ackLoopLimit-1, "嗯，好的。")
		r.botSpeaksAndPlaysOut(t, "优惠持续到本月底。")
		r.requireOpen(t, "talk")
		// No ending waited, so none was given up.
		if n := r.logs.count(ackLoopGivenUpLog); n != 0 {
			t.Errorf("%d given-up lines, want none:\n%s", n, r.logs.String())
		}
	})

	t.Run("non-cut reply resets the run", func(t *testing.T) {
		r := newAckLoopRig(t, ackLoopFlow, "zh", false)
		r.botSpeaksAndPlaysOut(t, r.opening)
		r.ackCuts(t, "a", ackLoopLimit-1, "好的。")
		// A reply plays out cleanly, then the caller answers 「好的。」 (not a cut).
		r.botSpeaksAndPlaysOut(t, "请问您需要吗？")
		r.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: "ok1"}
		r.model.events <- provider.Event{Type: provider.EventTypeSpeechStopped, ItemID: "ok1"}
		r.finalOf(t, "ok1", "好的。")
		r.botSpeaksAndPlaysOut(t, "好的，那我再确认一下。")
		r.ackCuts(t, "b", ackLoopLimit-1, "好的。")
		r.botSpeaksAndPlaysOut(t, "请问您还有别的问题吗？")
		r.requireOpen(t, "talk")
	})

	t.Run("a keypress resets the run", func(t *testing.T) {
		r := newAckLoopRig(t, ackLoopFlow, "zh", false)
		r.botSpeaksAndPlaysOut(t, r.opening)
		r.ackCuts(t, "a", ackLoopLimit-1, "好的。")
		r.session.emit(Event{Type: EventTypeDigit, Text: "1"})
		r.drainDrive(t)
		r.ackCuts(t, "b", ackLoopLimit-1, "好的。")
		r.botSpeaksAndPlaysOut(t, "请问您还有别的问题吗？")
		r.requireOpen(t, "talk")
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
		r.requireOpen(t, "talk")
	})

	t.Run("a tool call that succeeds resets the run", func(t *testing.T) {
		r := newAckLoopRig(t, ackLoopFlow, "zh", false)
		r.botSpeaksAndPlaysOut(t, r.opening)
		// The ending is decided and waits; a non-moving tool runs and gives it up.
		r.ackCuts(t, "a", ackLoopLimit, "好的。")
		r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
		r.model.events <- provider.Event{Type: provider.EventTypeToolCall, ToolCallID: "fc_note", ToolName: "note", ToolArgs: `{"value":"heard"}`}
		r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
		waitFor(t, "note tool answered", func() bool { return len(r.model.recordedToolResults()) >= 1 })
		r.botSpeaksAndPlaysOut(t, "好的，我记下了。")
		r.ackCuts(t, "b", ackLoopLimit-1, "好的。")
		r.botSpeaksAndPlaysOut(t, "请问您还有别的问题吗？")
		r.requireOpen(t, "talk")
	})

	for _, tc := range []struct {
		name, flow, tool, args string
	}{
		// A bare customer_answer call, refused by RefuseAsAcknowledgement.
		{"a refused moving tool", ackLoopFlow, "customer_answer", `{"value":"agree"}`},
		// A lookup with no backend to reach: it runs, fails and moves nothing.
		{"a tool that fails", ackLoopToolFlow, "lookup_price", `{"q":"price"}`},
	} {
		t.Run(tc.name+" on an ack cut does not reset the run", func(t *testing.T) {
			// The wait line's clock is the test's, and never fires.
			r := newAckLoopRigOn(t, tc.flow, "zh", false, "", &waitClock{})
			r.botSpeaksAndPlaysOut(t, r.opening)

			// Each cycle: callee cuts with 「好的。」 -> model makes the tool call,
			// answered with ok "0" -> next iteration's cutGeneratingTurn is the
			// spoken reply to that answer, cut by the next 「好的。」.
			for i := 1; i <= ackLoopLimit; i++ {
				id := "c" + strconv.Itoa(i)
				r.cutGeneratingTurn(t, id, "好的。")
				r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
				r.model.events <- provider.Event{Type: provider.EventTypeToolCall, ToolCallID: "fc_" + id, ToolName: tc.tool, ToolArgs: tc.args}
				r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
				waitFor(t, "tool call answered", func() bool { return len(r.model.recordedToolResults()) >= i })
				if out := r.model.recordedToolResults()[i-1].output; !strings.Contains(out, `"ok":"0"`) {
					t.Fatalf("result %d = %s, want ok=0", i, out)
				}
				r.drainDrive(t)
			}
			// The fifth cut decided the ending, and the call in the reply to it
			// did not give it up: the reply to its answer plays out and takes it.
			r.botSpeaksAndPlaysOut(t, "请问您要不要考虑这个续约优惠？")
			waitFor(t, "closing line asked despite repeated calls that did nothing", func() bool { return len(r.model.spokenLines()) == 1 })
			if got := r.finalNode(t); got != "finish" {
				t.Fatalf("node = %q, want finish", got)
			}
		})
	}
}

// A silent closingTarget (no announce) ends the call without asking for a line
// or cue when the decided ending is taken: here by one more cut's 「好的。」
// arriving with the floor free.
func TestAcknowledgementLoopWithSilentClosingTargetEndsWithoutLine(t *testing.T) {
	r := newAckLoopRig(t, ackLoopSilentFlow, "zh", false)
	r.ackCuts(t, "u", ackLoopLimit, "好的。")
	cut := r.cutGeneratingTurnOnly(t, "uFinal")
	r.finalOf(t, "uFinal", "好的。")
	waitFor(t, "the cut judged an acknowledgement", func() bool { return r.verdictOf(cut) == cutVerdictAck })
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
	r.ackCuts(t, "u", ackLoopLimit+2, "好的。")
	if r.session.isClosed() {
		t.Fatal("call closed without a closingTarget")
	}
	if got := r.finalNode(t); got != "talk" {
		t.Fatalf("node = %q, want talk", got)
	}
}

// #635 review round 2, finding 1: an acknowledgement-loop ending that waits for
// the floor gives way to a caller who says something real. A question cuts the
// reply the ending waits on, the model answers it and the answer plays out: the
// call goes on, and the run starts again from nothing.
func TestAWaitingAckLoopEndingGivesWayToAQuestion(t *testing.T) {
	for _, tc := range []struct {
		name string
		cut  func(r *ackLoopRig, t *testing.T, item string) *openCut
	}{
		{"the question cuts the reply while it is made", (*ackLoopRig).cutTheTurn},
		{"the question cuts the reply's tail", (*ackLoopRig).finishAndCutTheTail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newAckLoopRig(t, ackLoopFlow, "zh", false)
			r.decideWhileReplyHolds(t, "好的。")
			tc.cut(r, t, "q")
			r.finalOf(t, "q", ackQuestion)
			r.botSpeaksAndPlaysOut(t, "价格是每月九十九元。")
			if lines := r.model.spokenLines(); len(lines) != 0 {
				t.Fatalf("the call was closed after the caller's question: %v", lines)
			}
			// One acknowledgement cut after that is the first of a new run.
			r.cutGeneratingTurn(t, "after", "好的。")
			r.botSpeaksAndPlaysOut(t, "请问您还有别的问题吗？")
			r.requireOpen(t, "talk")
			if n := r.logs.count(ackLoopGivenUpLog); n != 1 ||
				r.logs.count(ackLoopGivenUpLog+`" reason=CALLER_WORDS `) != 1 {
				t.Errorf("want one given-up line, for CALLER_WORDS:\n%s", r.logs.String())
			}
		})
	}

	t.Run("the answer outlasts the floor wait", func(t *testing.T) {
		r := newAckLoopRig(t, ackLoopFlow, "zh", false)
		r.decideWhileReplyHolds(t, "好的。")
		r.cutTheTurn(t, "q")
		r.finalOf(t, "q", ackQuestion)
		// The answer holds the floor past the backstop of the ending it gave up.
		played := r.playbackCount.Load()
		r.leg.holdFrames(4)
		r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
		r.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: toneBytes(5 * r.frameBytes())}
		waitFor(t, "the answer to hold the floor", r.session.isHoldingTheFloor)
		r.floorClock.fire()
		r.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: "价格是每月九十九元。", IsFinal: true}
		r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
		r.leg.holdFrames(0)
		waitLong(t, "the answer to play out", func() bool { return r.playbackCount.Load() > played })
		r.drainDrive(t)
		r.requireOpen(t, "talk")
	})
}

// A cut whose words are not known yet may be a question: while one waits for its
// final transcript the floor is not free. The answer to a question that cut the
// reply the ending waits on plays out before the question's transcript comes;
// the question then gives the ending up, and an acknowledgement there instead
// takes it at once.
func TestAWaitingAckLoopEndingWaitsForTheWordsOfACut(t *testing.T) {
	t.Run("a question", func(t *testing.T) {
		r := newAckLoopRig(t, ackLoopFlow, "zh", false)
		r.decideWhileReplyHolds(t, "好的。")
		r.cutTheTurn(t, "q")
		r.botSpeaksAndPlaysOut(t, "价格是每月九十九元。")
		r.finalOf(t, "q", ackQuestion)
		r.requireOpen(t, "talk")
	})

	t.Run("an acknowledgement", func(t *testing.T) {
		r := newAckLoopRig(t, ackLoopFlow, "zh", false)
		r.decideWhileReplyHolds(t, "好的。")
		r.cutTheTurn(t, "q")
		r.botSpeaksAndPlaysOut(t, "好的，那我再介绍一下。")
		if lines := r.model.spokenLines(); len(lines) != 0 {
			t.Fatalf("the call was closed before the cut's words were known: %v", lines)
		}
		r.finalOf(t, "q", "好的。")
		waitFor(t, "the closing line", func() bool { return len(r.model.spokenLines()) == 1 })
		if got := r.model.spokenLines()[0]; got != "感谢您的时间，再见。" {
			t.Errorf("closing line = %q, want the closing target's announce", got)
		}
	})
}

// An acknowledgement that judges the last open cut does not take a waiting
// ending while the caller has said something since whose words are not in yet:
// they may be a question, and here they are, so the ending is given up.
func TestAWaitingAckLoopEndingWaitsForTheCallersWords(t *testing.T) {
	r := newAckLoopRig(t, ackLoopFlow, "zh", false)
	r.decideWhileReplyHolds(t, "好的。")
	r.cutTheTurn(t, "x1")
	r.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: "x2"}
	r.model.events <- provider.Event{Type: provider.EventTypeSpeechStopped, ItemID: "x2"}
	r.finalOf(t, "x1", "好的。")
	if lines := r.model.spokenLines(); len(lines) != 0 {
		t.Fatalf("the call was closed before the caller's last words were known: %v", lines)
	}
	r.finalOf(t, "x2", ackQuestion)
	r.botSpeaksAndPlaysOut(t, "价格是每月九十九元。")
	r.requireOpen(t, "talk")
}

// drive can read the call behind the session. Here it is held deciding the
// ending while the caller coughs (a blank final) and then asks a question, both
// taken in by the session: the cough's final, read first, does not take the
// ending while the question is still on its way, and the question gives it up.
func TestAWaitingAckLoopEndingWaitsForWordsDriveHasNotRead(t *testing.T) {
	r := newAckLoopRig(t, ackLoopFlow, "zh", false)
	r.botSpeaksAndPlaysOut(t, r.opening)
	r.ackCuts(t, "u", ackLoopLimit-1, "好的。")
	r.cutGeneratingTurnOnly(t, "uLast")
	gate := r.floorClock.holdArming()
	r.model.events <- provider.Event{Type: provider.EventTypeInputTranscript, ItemID: "uLast", Text: "好的。", IsFinal: true}
	waitFor(t, "drive to decide the ending", func() bool { return r.floorClock.armedCount() == 1 })
	for _, u := range []struct{ item, text string }{{"y1", ""}, {"y2", ackQuestion}} {
		r.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: u.item}
		r.model.events <- provider.Event{Type: provider.EventTypeSpeechStopped, ItemID: u.item}
		r.model.events <- provider.Event{Type: provider.EventTypeInputTranscript, ItemID: u.item, Text: u.text, IsFinal: true}
	}
	waitFor(t, "the session to take in the question", func() bool {
		r.session.ct.mu.Lock()
		defer r.session.ct.mu.Unlock()
		u := r.session.ct.byID("y2")
		return u != nil && u.isFinal
	})
	close(gate)
	r.drainDrive(t)
	r.botSpeaksAndPlaysOut(t, "价格是每月九十九元。")
	r.requireOpen(t, "talk")
}

// A caller who goes silent once the ending is decided frees the floor: the
// NO_INPUT takes the ending.
func TestAWaitingAckLoopEndingIsTakenAtASilence(t *testing.T) {
	r := newAckLoopRig(t, ackLoopFlow, "zh", false)
	r.botSpeaksAndPlaysOut(t, r.opening)
	r.ackCuts(t, "u", ackLoopLimit, "好的。")
	waitFor(t, "the ending to wait for the floor", func() bool { return r.floorClock.armedCount() == 1 })
	r.session.emit(Event{Type: EventTypeNoInput, Turn: r.session.currentTurn()})
	waitFor(t, "the closing line", func() bool { return len(r.model.spokenLines()) == 1 })
	if got := r.model.spokenLines()[0]; got != "感谢您的时间，再见。" {
		t.Errorf("closing line = %q, want the closing target's announce", got)
	}
}

// #635 review round 2, finding 2: while the ending waits, a tool call that
// succeeds is progress and gives it up. A reply that moves the call on, or a
// slow lookup whose wait line plays out (and whose backstop comes due) while it
// runs, is not closed over.
func TestAWaitingAckLoopEndingGivesWayToAToolThatRuns(t *testing.T) {
	t.Run("a tool that moves the call on", func(t *testing.T) {
		r := newAckLoopRig(t, ackLoopToolFlow, "zh", false)
		r.decideWhileReplyHolds(t, "好的。")
		// The reply to the last cut records an agreement: refused, the cut was
		// only an acknowledgement.
		r.model.events <- provider.Event{Type: provider.EventTypeToolCall, ToolCallID: "fc_1", ToolName: "customer_answer", ToolArgs: `{"value":"agree"}`}
		r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
		waitFor(t, "the refusal", func() bool { return len(r.model.recordedToolResults()) >= 1 })
		if out := r.model.recordedToolResults()[0].output; !strings.Contains(out, `"ok":"0"`) {
			t.Fatalf("first result = %s, want the acknowledgement refusal", out)
		}
		// The turn that answers the refusal records it again, and it runs.
		r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
		r.model.events <- provider.Event{Type: provider.EventTypeToolCall, ToolCallID: "fc_2", ToolName: "customer_answer", ToolArgs: `{"value":"agree"}`}
		r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
		waitFor(t, "the agreement", func() bool { return len(r.model.recordedToolResults()) >= 2 })
		if out := r.model.recordedToolResults()[1].output; !strings.Contains(out, `"ok":"1"`) {
			t.Fatalf("second result = %s, want ok=1", out)
		}
		// The held reply plays out, then the answer to the result.
		r.leg.holdFrames(0)
		r.botSpeaksAndPlaysOut(t, "好的，已经为您办理，请问还有别的需要吗？")
		r.requireOpen(t, "agreed")
		if n := r.logs.count(ackLoopGivenUpLog); n != 1 || r.logs.count(ackLoopGivenUpLog+`" reason=TOOL `) != 1 {
			t.Errorf("want one given-up line, for TOOL:\n%s", r.logs.String())
		}
	})

	t.Run("a slow lookup with a wait line", func(t *testing.T) {
		backend := newSlowBackend(t)
		waitLines := &waitClock{}
		r := newAckLoopRigOn(t, ackLoopToolFlow, "zh", false, backend.server.URL, waitLines)
		r.decideWhileReplyHolds(t, "好的。")
		// The reply to the last cut looks the price up; the backend is slow.
		r.model.events <- provider.Event{Type: provider.EventTypeToolCall, ToolCallID: "fc_1", ToolName: "lookup_price", ToolArgs: `{"q":"price"}`}
		r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
		backend.awaitRequest(t, "/kb")
		r.leg.holdFrames(0)
		waitLong(t, "the reply to play out", r.session.isQuiet)
		waitLines.fire(t, 1)
		waitFor(t, "the wait line", func() bool { return len(r.model.spokenLines()) == 1 })
		// The ending's backstop comes due while the lookup runs.
		r.floorClock.fire()
		played := r.playbackCount.Load()
		r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted, IsSpokenLine: true}
		r.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: toneBytes(2 * r.frameBytes())}
		r.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: defaultWaitLines["zh"], IsFinal: true}
		r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
		waitLong(t, "the wait line to play out", func() bool { return r.playbackCount.Load() > played })
		backend.answer()
		waitFor(t, "the lookup's result", func() bool { return len(r.model.recordedToolResults()) >= 1 })
		r.drainDrive(t)
		r.botSpeaksAndPlaysOut(t, "价格是每月九十九元。")
		if node := r.finalNode(t); node != "talk" {
			t.Errorf("node = %q, want talk", node)
		}
		if lines := r.model.spokenLines(); len(lines) != 1 {
			t.Errorf("lines = %v, want the wait line only", lines)
		}
		if n := r.logs.count(ackLoopGivenUpLog); n != 1 || r.logs.count(ackLoopGivenUpLog+`" reason=TOOL `) != 1 {
			t.Errorf("want one given-up line, for TOOL:\n%s", r.logs.String())
		}
	})
}

// #635 review round 2, finding 3: in a tight loop the caller cuts each turn
// before the transcript of the previous cut arrives, so each cut replaces one no
// final has judged. Those finals still count, and the loop reaches the closing
// target; a question among them is words and starts the run again.
func TestAnAckLoopWithLateFinalsReachesTheClosingTarget(t *testing.T) {
	// lateFinals cuts a turn per final, each final arriving after the next cut.
	lateFinals := func(r *ackLoopRig, t *testing.T, finals []string) {
		t.Helper()
		r.botSpeaksAndPlaysOut(t, r.opening)
		r.cutGeneratingTurnOnly(t, "x0")
		for i := 1; i < len(finals); i++ {
			r.cutGeneratingTurnOnly(t, "x"+strconv.Itoa(i))
			r.finalOf(t, "x"+strconv.Itoa(i-1), finals[i-1])
		}
	}

	t.Run("acknowledgements", func(t *testing.T) {
		r := newAckLoopRig(t, ackLoopFlow, "zh", false)
		finals := make([]string, ackLoopLimit+1)
		for i := range finals {
			finals[i] = "好的。"
		}
		lateFinals(r, t, finals)
		if lines := r.model.spokenLines(); len(lines) != 0 {
			t.Fatalf("closed while the last cut's words were unknown: %v", lines)
		}
		r.finalOf(t, "x"+strconv.Itoa(len(finals)-1), "好的。")
		waitFor(t, "the closing line", func() bool { return len(r.model.spokenLines()) == 1 })
		r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted, IsSpokenLine: true}
		r.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: toneBytes(5 * r.frameBytes())}
		r.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: "感谢您的时间，再见。", IsFinal: true}
		r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
		waitFor(t, "the call to end after the closing line", r.session.isClosed)
		if node := r.finalNode(t); node != "finish" {
			t.Errorf("node = %q, want finish", node)
		}
	})

	t.Run("a question among them", func(t *testing.T) {
		r := newAckLoopRig(t, ackLoopFlow, "zh", false)
		finals := []string{"好的。", "好的。", ackQuestion, "好的。", "好的。", "好的。", "好的。"}
		lateFinals(r, t, finals)
		r.finalOf(t, "x"+strconv.Itoa(len(finals)-1), finals[len(finals)-1])
		r.botSpeaksAndPlaysOut(t, "请问您还有别的问题吗？")
		r.requireOpen(t, "talk")
	})
}

// A cut a later one replaces before a final judged it is kept for that final
// when the wire named its utterance and it was not a cut of the opening, the
// latest supersededLimit of them; one leaves when its final comes.
func TestReplacedCutsKeptForTheirFinals(t *testing.T) {
	kept := func(r *ackLoopRig) []string {
		r.session.bc.mu.Lock()
		defer r.session.bc.mu.Unlock()
		return slices.Clone(r.session.bc.superseded)
	}
	for _, tc := range []struct {
		name     string
		replaced func(r *ackLoopRig, t *testing.T)
		next     string
	}{
		{"a judged cut", func(r *ackLoopRig, t *testing.T) {
			r.botSpeaksAndPlaysOut(t, r.opening)
			r.cutGeneratingTurn(t, "j", "好的。")
		}, "x"},
		{"a cut of the opening", func(r *ackLoopRig, t *testing.T) {
			r.cutGeneratingTurnOnly(t, "o")
		}, "x"},
		// As on an engine whose speech events name no utterance.
		{"a cut of an utterance with no id", func(r *ackLoopRig, t *testing.T) {
			r.botSpeaksAndPlaysOut(t, r.opening)
			r.cutGeneratingTurnOnly(t, "")
		}, ""},
	} {
		t.Run(tc.name+" is not kept", func(t *testing.T) {
			r := newAckLoopRig(t, ackLoopFlow, "zh", false)
			tc.replaced(r, t)
			r.cutGeneratingTurnOnly(t, tc.next)
			if got := kept(r); len(got) != 0 {
				t.Errorf("kept %v, want none", got)
			}
		})
	}

	t.Run("the latest are kept until their finals", func(t *testing.T) {
		r := newAckLoopRig(t, ackLoopFlow, "zh", false)
		r.botSpeaksAndPlaysOut(t, r.opening)
		for i := 0; i < supersededLimit+2; i++ {
			r.cutGeneratingTurnOnly(t, "x"+strconv.Itoa(i))
		}
		// x0 is dropped; the last cut is the open one.
		var want []string
		for i := 1; i <= supersededLimit; i++ {
			want = append(want, "x"+strconv.Itoa(i))
		}
		if got := kept(r); !slices.Equal(got, want) {
			t.Errorf("kept %v, want %v", got, want)
		}
		r.finalOf(t, "x2", "好的。")
		waitFor(t, "x2 to leave", func() bool { return !slices.Contains(kept(r), "x2") })
	})
}
