// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

// #798: a bot turn that ended with nothing played left the dead-air watch
// unarmed for the rest of the call, and an opening of which nothing was played
// ran silent. A cancelled turn, a refused or never-created request and an
// abandoned response count as silence continuing; an opening that played
// nothing is said again once.

const nothingPlayedNoInput = 60 * time.Millisecond

const nothingPlayedOpening = "您好，我是测试助手，请问您方便说话吗？"

// silentQwenCall starts a call whose first turn was heard and whose first
// NO_INPUT has been reported: the watcher now waits for a marker.
func silentQwenCall(t *testing.T) (*Session, *fakeModel) {
	t.Helper()
	session, _, model := startBridgeWith(t, provider.QwenProfile(),
		Config{BargeGuard: -1, NoInput: nothingPlayedNoInput})
	awaitBridgeEvent(t, session, EventTypeReady)
	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: pcmTone(200)}
	model.events <- provider.Event{Type: provider.EventTypeResponseDone}
	awaitBridgeEvent(t, session, EventTypePlaybackDone)
	awaitBridgeEvent(t, session, EventTypeNoInput)
	return session, model
}

// awaitSecondNoInput waits for the next NO_INPUT and fails on a PLAYBACK_DONE
// before it: a turn that played nothing never has one.
func awaitSecondNoInput(t *testing.T, session *Session) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case event := <-session.Events():
			switch event.Type {
			case EventTypeNoInput:
				return
			case EventTypePlaybackDone:
				t.Fatal("a turn that played nothing published PLAYBACK_DONE")
			}
		case <-deadline:
			t.Fatal("no second NO_INPUT: the dead-air watch was not armed again")
		}
	}
}

func TestATurnCancelledWithNothingPlayedLeavesTheSilenceWatched(t *testing.T) {
	for name, by := range map[string]provider.InterruptReason{
		"by the application making room": provider.InterruptReasonSystem,
		"by the provider on speech":      provider.InterruptReasonSpeech,
	} {
		t.Run(name, func(t *testing.T) {
			session, model := silentQwenCall(t)
			model.events <- provider.Event{Type: provider.EventTypeResponseStarted, IsSpokenLine: true}
			model.events <- provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: by}
			awaitSecondNoInput(t, session)
		})
	}
}

// The caller taking the floor is not silence.
func TestACutOfAudiblePlaybackByTheCallerIsNotSilence(t *testing.T) {
	session, model := silentQwenCall(t)
	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: pcmTone(400)}
	model.events <- provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech}
	model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: "u1"}
	expectNoEvent(t, session, EventTypeNoInput, 8*nothingPlayedNoInput)
}

func TestACutWhileTheCallerSpeaksIsNotSilence(t *testing.T) {
	session, model := silentQwenCall(t)
	model.events <- provider.Event{Type: provider.EventTypeResponseStarted, IsSpokenLine: true}
	model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: "u1"}
	model.events <- provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech}
	expectNoEvent(t, session, EventTypeNoInput, 8*nothingPlayedNoInput)
}

// Speech that starts after the silence was armed makes the watch stale.
func TestSpeechAfterAnUnplayedTurnCancelsTheWatch(t *testing.T) {
	session, model := silentQwenCall(t)
	model.events <- provider.Event{Type: provider.EventTypeResponseStarted, IsSpokenLine: true}
	model.events <- provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSystem}
	model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: "u1"}
	expectNoEvent(t, session, EventTypeNoInput, 8*nothingPlayedNoInput)
}

func TestARefusedRequestLeavesTheSilenceWatched(t *testing.T) {
	session, model := silentQwenCall(t)
	model.events <- provider.Event{Type: provider.EventTypeError, Text: "invalid_value",
		Err: io.ErrUnexpectedEOF, IsResponseNotMade: true}
	awaitSecondNoInput(t, session)
}

// An error that is no request's refusal says nothing about the silence.
func TestAnErrorThatRefusedNoRequestDoesNotArmTheWatch(t *testing.T) {
	session, model := silentQwenCall(t)
	model.events <- provider.Event{Type: provider.EventTypeError, Text: "invalid_value", Err: io.ErrUnexpectedEOF}
	expectNoEvent(t, session, EventTypeNoInput, 8*nothingPlayedNoInput)
}

// A turn that starts after the refusal is the answer, not silence.
func TestARefusalFollowedByATurnDoesNotFireOverIt(t *testing.T) {
	session, model := silentQwenCall(t)
	model.events <- provider.Event{Type: provider.EventTypeError, Text: "x", Err: io.ErrUnexpectedEOF,
		IsResponseNotMade: true}
	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	expectNoEvent(t, session, EventTypeNoInput, 8*nothingPlayedNoInput)
}

const nudgeFlow = `{
	"id": "nudge-798",
	"specVersion": "v2",
	"initialNode": "opening",
	"global": {"persona": "You call people.", "closingTarget": "finish"},
	"nodes": {
		"opening": {"instruction": "Open.", "tools": [],
			"announce": {"en": "Hello, this is a test call.", "zh": "您好，这是测试电话。"},
			"transitions": [{"on": "NO_INPUT", "condition": {"slot": "noInput.count", "op": "GTE", "value": 1}, "target": "nudge"}]},
		"nudge": {"instruction": "Check they are there.", "tools": [],
			"announce": {"en": "Are you still there?", "zh": "请问您还在吗？"},
			"transitions": [{"on": "NO_INPUT", "condition": {"slot": "noInput.count", "op": "GTE", "value": 2}, "target": "finish"}]},
		"finish": {"instruction": "Say goodbye.", "tools": [], "isTerminal": true,
			"announce": {"en": "Goodbye.", "zh": "再见。"}}
	}
}`

// The report of the bug: the first silence moves the call into a phase with a
// line, the engine refuses the line, and the second silence still counts and
// ends the call.
func TestASecondNoInputFiresWhenTheFirstOnesLineNeverCame(t *testing.T) {
	session, model := silentQwenCall(t)
	o := testOrchestrator(t, &fakeSwitch{})
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	spec, err := flow.Load([]byte(nudgeFlow))
	if err != nil {
		t.Fatalf("load flow: %v", err)
	}
	engine := flow.NewEngine(spec, "zh", nil, log)
	actions := &callActions{orchestrator: o, session: session, log: log}
	actions.recorder = newStartedRecorder(uuid.Must(uuid.NewV7()), time.Now(), nil)
	runtime := flow.NewRuntime(engine, actions, flow.NewBackend(""), nil, log)

	o.handleDeadAir(session, runtime, actions, false, nil, nil, "", session.currentTurn(), log)
	if engine.NodeID() != "nudge" {
		t.Fatalf("after the first silence the call is in %q, want nudge", engine.NodeID())
	}
	if got := model.spokenLines(); len(got) != 1 || got[0] != "请问您还在吗？" {
		t.Fatalf("spoken lines = %v, want the phase's line", got)
	}
	// The provider refuses the line.
	model.events <- provider.Event{Type: provider.EventTypeError, Text: "invalid_value",
		Err: io.ErrUnexpectedEOF, IsResponseNotMade: true}
	awaitSecondNoInput(t, session)

	o.handleDeadAir(session, runtime, actions, false, nil, nil, "", session.currentTurn(), log)
	if engine.NodeID() != "finish" {
		t.Errorf("after the second silence the call is in %q, want finish", engine.NodeID())
	}
}

// openingCall starts a qwen session with an opening line and returns it with
// the events of its first turn not yet sent.
func openingCall(t *testing.T) (*Session, *fakeModel) {
	t.Helper()
	session, _, model := startBridgeWith(t, provider.QwenProfile(),
		Config{BargeGuard: -1, NoInput: nothingPlayedNoInput})
	session.cfg.Session.OpeningText = nothingPlayedOpening
	awaitBridgeEvent(t, session, EventTypeReady)
	return session, model
}

// awaitTurnDone returns the next TURN_DONE, and the final BOT_SAIDs before it.
func awaitTurnDone(t *testing.T, session *Session) (Event, []Event) {
	t.Helper()
	var finals []Event
	deadline := time.After(2 * time.Second)
	for {
		select {
		case event := <-session.Events():
			switch {
			case event.Type == EventTypeBotSaid && event.IsFinal:
				finals = append(finals, event)
			case event.Type == EventTypeTurnDone:
				return event, finals
			}
		case <-deadline:
			t.Fatal("no TURN_DONE")
		}
	}
}

func TestAnOpeningOfWhichNothingWasPlayedIsFlagged(t *testing.T) {
	tone := provider.Event{Type: provider.EventTypeAudioDelta, Audio: pcmTone(300)}
	silence := provider.Event{Type: provider.EventTypeAudioDelta, Audio: pcmSilence(300)}
	words := provider.Event{Type: provider.EventTypeOutputTranscript, Text: "您好，", IsFinal: true}
	for _, tc := range []struct {
		name   string
		events []provider.Event
		want   bool
	}{
		{"abandoned, words and no audio", []provider.Event{words,
			{Type: provider.EventTypeResponseDone, IsAbandoned: true}}, true},
		{"completed with nothing", []provider.Event{{Type: provider.EventTypeResponseDone}}, true},
		{"completed over silence only", []provider.Event{silence, {Type: provider.EventTypeResponseDone}}, true},
		{"cancelled by the application", []provider.Event{words,
			{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSystem}}, true},
		{"completed with audio", []provider.Event{tone, {Type: provider.EventTypeResponseDone}}, false},
		{"abandoned after audio", []provider.Event{tone,
			{Type: provider.EventTypeResponseDone, IsAbandoned: true}}, false},
		{"cancelled on speech (#610's)", []provider.Event{words,
			{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech}}, false},
		{"the caller spoke over it", []provider.Event{{Type: provider.EventTypeSpeechStarted, ItemID: "u1"},
			{Type: provider.EventTypeResponseDone, IsAbandoned: true}}, false},
		{"it made a tool call", []provider.Event{{Type: provider.EventTypeToolCall, ToolCallID: "fc_1",
			ToolName: "hangup", ToolArgs: "{}"}, {Type: provider.EventTypeResponseDone}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session, model := openingCall(t)
			model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
			for _, event := range tc.events {
				model.events <- event
			}
			done, _ := awaitTurnDone(t, session)
			if done.isOpeningUnplayed != tc.want {
				t.Errorf("isOpeningUnplayed = %v, want %v", done.isOpeningUnplayed, tc.want)
			}
		})
	}
}

// The turn after the opening is no opening.
func TestATurnThatIsNotTheOpeningIsNeverFlagged(t *testing.T) {
	session, model := openingCall(t)
	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: pcmTone(300)}
	model.events <- provider.Event{Type: provider.EventTypeResponseDone}
	awaitTurnDone(t, session)
	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{Type: provider.EventTypeResponseDone, IsAbandoned: true}
	done, _ := awaitTurnDone(t, session)
	if done.isOpeningUnplayed {
		t.Error("a later turn that played nothing was taken for the opening")
	}
}

// #754's gap: an abandoned response nothing audible of which reached the leg
// is a turn nobody heard, its words included, in either order.
func TestAnAbandonedTurnThatPlayedNothingIsUnheard(t *testing.T) {
	words := provider.Event{Type: provider.EventTypeOutputTranscript, Text: "好的，再见。", IsFinal: true}
	abandoned := provider.Event{Type: provider.EventTypeResponseDone, IsAbandoned: true}
	for _, tc := range []struct {
		name      string
		events    []provider.Event
		isUnheard bool
	}{
		{"nothing queued", []provider.Event{words, abandoned}, true},
		{"only silence queued", []provider.Event{{Type: provider.EventTypeAudioDelta, Audio: pcmSilence(200)},
			words, abandoned}, true},
		{"audible audio queued", []provider.Event{{Type: provider.EventTypeAudioDelta, Audio: pcmTone(200)},
			words, abandoned}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session, _, model := startBridgeWith(t, provider.QwenProfile(), Config{BargeGuard: -1, NoInput: -1})
			awaitBridgeEvent(t, session, EventTypeReady)
			model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
			for _, event := range tc.events {
				model.events <- event
			}
			done, finals := awaitTurnDone(t, session)
			if len(finals) != 1 || finals[0].isUnheard != tc.isUnheard {
				t.Fatalf("finals = %+v, want one with isUnheard = %v", finals, tc.isUnheard)
			}
			if tc.isUnheard && done.soFar.text != "" {
				t.Errorf("the turn's words %q ride on its end although nobody heard them", done.soFar.text)
			}
		})
	}
}

// The words of an abandoned turn that arrive after it ended are flagged too.
func TestAnAbandonedTurnsLateFinalIsUnheard(t *testing.T) {
	session, _, model := startBridgeWith(t, provider.QwenProfile(), Config{BargeGuard: -1, NoInput: -1})
	awaitBridgeEvent(t, session, EventTypeReady)
	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{Type: provider.EventTypeResponseDone, IsAbandoned: true}
	awaitTurnDone(t, session)
	model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: "您好，", IsFinal: true}
	event := awaitBridgeEvent(t, session, EventTypeBotSaid)
	if !event.isUnheard {
		t.Error("the late final of an abandoned turn that played nothing was judged as heard")
	}
}

// openingDrive runs the opening call through the orchestrator's loop.
func openingDrive(t *testing.T) (*claimsHarness, *fakeTranscripts, uuid.UUID) {
	t.Helper()
	callID := uuid.Must(uuid.NewV7())
	var transcripts *fakeTranscripts
	h := newClaimsHarnessSetup(t, provider.QwenProfile(), claimsFlow, "zh", "",
		Config{BargeGuard: -1, NoInput: nothingPlayedNoInput}, func(c *claimsHarness) {
			c.recorder, transcripts, _ = recorderWithTranscript(t, callID, time.Now())
			c.actions.recorder = c.recorder
			c.session.cfg.Session.OpeningText = nothingPlayedOpening
		})
	return h, transcripts, callID
}

// Call B of the report: the opening's first words reach the transcript and no
// audio reaches the line. The words are unheard, the opening is said again
// once, and if the replay plays nothing too the silence is watched instead of
// the opening said a third time.
func TestAnAbandonedOpeningIsSaidAgainOnceAndTheSilenceWatched(t *testing.T) {
	h, transcripts, callID := openingDrive(t)

	h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	h.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: "您好，", IsFinal: true}
	h.model.events <- provider.Event{Type: provider.EventTypeResponseDone, IsAbandoned: true}
	h.awaitBotRow(t, transcripts, callID, "您好，")
	waitFor(t, "the opening to be said again", func() bool { return len(h.model.spokenLines()) == 1 })
	if got := h.model.spokenLines(); got[0] != nothingPlayedOpening {
		t.Errorf("said %q, want the opening as rendered", got[0])
	}
	if n := h.logs.count("left an unheard turn's words out of every judgement"); n != 1 {
		t.Errorf("the abandoned opening's words were left out of the judgements %d times, want once", n)
	}

	// The replay plays nothing either.
	h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted, IsSpokenLine: true}
	h.model.events <- provider.Event{Type: provider.EventTypeResponseDone, IsAbandoned: true}
	waitFor(t, "the silence to be watched again", func() bool { return len(h.model.recordedUserText()) >= 1 })
	settle()
	if got := h.model.spokenLines(); len(got) != 1 {
		t.Errorf("said %v, want the opening said again once and never a third time", got)
	}
	if h.session.isOpeningHeard() {
		t.Error("an opening that played nothing counts as heard")
	}
	if n := h.session.openingReplayCount(); n != 1 {
		t.Errorf("the opening was said again %d times, want 1", n)
	}
}

// An opening that is heard is not said again, and the watch is armed after its
// playback as ever.
func TestAnOpeningThatPlayedIsNotSaidAgain(t *testing.T) {
	h, _, _ := openingDrive(t)
	h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	h.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: pcmTone(300)}
	h.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
	waitFor(t, "the watch to fire after the playback", func() bool { return len(h.model.recordedUserText()) >= 1 })
	if got := h.model.spokenLines(); len(got) != 0 {
		t.Errorf("said %v, want nothing: the opening was heard", got)
	}
}

// The opening is not said again once the flow has left the entry phase.
func TestAnUnplayedOpeningIsNotSaidAgainOnceTheCallMovedOn(t *testing.T) {
	h, _, _ := openingDrive(t)
	h.runtime.Engine().Spec().InitialNode = "elsewhere"
	h.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	h.model.events <- provider.Event{Type: provider.EventTypeResponseDone, IsAbandoned: true}
	settle()
	if got := h.model.spokenLines(); len(got) != 0 {
		t.Errorf("said %v, want nothing: the call has left its entry phase", got)
	}
}

// One replay budget for every path: an opening already said again for another
// reason is not said again for this one.
func TestAnUnplayedOpeningSharesTheReplayBudget(t *testing.T) {
	session, _ := openingCall(t)
	session.mu.Lock()
	session.openingReplays = 1
	session.mu.Unlock()
	if session.SayUnplayedOpeningAgain(1) {
		t.Error("the opening was said again over a spent budget")
	}
}
