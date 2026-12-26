// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/config"
	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/media"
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
	call := provider.Event{Type: provider.EventTypeToolCall, ToolCallID: "fc_1", ToolName: "hangup", ToolArgs: "{}"}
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
		// A call the response made before any of it was audible is not run
		// (#733): the opening played nothing all the same.
		{"it made only a tool call", []provider.Event{call, {Type: provider.EventTypeResponseDone}}, true},
		{"it made a tool call, then spoke", []provider.Event{call, tone, {Type: provider.EventTypeResponseDone}}, false},
		{"it spoke, then made a tool call", []provider.Event{tone, call, {Type: provider.EventTypeResponseDone}}, false},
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
			// Its calls are refused exactly when the opening played nothing
			// because of them; a call after audio ran at once.
			wantRefused := tc.want && slices.ContainsFunc(tc.events, func(e provider.Event) bool {
				return e.Type == provider.EventTypeToolCall
			})
			if done.isOpeningCallRefused != wantRefused {
				t.Errorf("isOpeningCallRefused = %v, want %v", done.isOpeningCallRefused, wantRefused)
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
	session, model := openingCall(t)
	session.mu.Lock()
	session.openingReplays = 1
	session.mu.Unlock()
	if got := session.SayUnplayedOpeningAgain(1); got != replayBudgetSpent {
		t.Errorf("the opening said again over a spent budget was refused for %q, want %q", got, replayBudgetSpent)
	}
	if got := model.spokenLines(); len(got) != 0 {
		t.Errorf("said %v over a spent budget", got)
	}
}

//
// #857: an opening that played nothing on a call that listens first.
//
// The opening's TURN_DONE is released at the end of the wait for the callee's
// greeting, while the uplink still listens for its grace and nothing may be
// asked of the model. The replay is owed until the grace ends and judged again
// then; every refusal says why.
//

// seedCampaignFlow is the seed flow of a campaign follow-up, which listens
// first (global.isCallerFirst). Its entry phase's announce is the opening, and
// its NO_INPUT rule moves the call to finish, whose announce is the goodbye.
const seedCampaignFlow = "../seed/flows/campaign_lead_followup.json"

// unplayedOpeningOwed is the line that owes the replay until the call stops
// listening.
const unplayedOpeningOwed = "the opening played nothing; it is owed until the call stops listening for the callee"

// unplayedOpeningCall is the call an unplayedOpeningRig places.
type unplayedOpeningCall struct {
	// isInbound makes it a call to the flow's DID; otherwise it is a campaign
	// call the platform placed to a customer.
	isInbound bool
	// isNotCallerFirst clears the seed flow's global.isCallerFirst.
	isNotCallerFirst bool
	// noInput is the dead-air timeout, as Config.NoInput: negative turns the
	// watch off.
	noInput time.Duration
	// isQuiet gives the model a way to answer a tool call without asking for a
	// turn (provider.QuietToolAnswerer), as the Realtime client has.
	isQuiet bool
	// flowJSON replaces the seed campaign flow.
	flowJSON []byte
}

// unplayedOpeningRig is a call on the seed campaign flow in zh on the qwen
// profile, built as runCall builds it (orchestrator.go) and driven by the
// orchestrator's loop, with an uplink clock the test owns: the wait for the
// callee's greeting and its grace end only on the slots the test plays.
type unplayedOpeningRig struct {
	*ownedUplink
	t       *testing.T
	session *Session
	model   *fakeModel
	runtime *flow.Runtime
	actions *callActions
	logs    *lockedBuffer
	// quiet is the model as the session has it when the call isQuiet, nil
	// otherwise.
	quiet *quietModel
	// leads are the campaign attempt's lead writes; transcripts and callID
	// the call's transcript.
	leads       *guardLeads
	transcripts *fakeTranscripts
	callID      uuid.UUID
	// opening and goodbye are the flow's own lines as the call says them: the
	// entry phase's announce and that of its closing target.
	opening, goodbye string
}

func newUnplayedOpeningRig(t *testing.T, call unplayedOpeningCall) *unplayedOpeningRig {
	t.Helper()
	profile := provider.QwenProfile()
	leg := newFakeLeg(media.LawMu)
	r := &unplayedOpeningRig{ownedUplink: newOwnedUplink(t, leg), t: t, model: newFakeModel(), logs: &lockedBuffer{},
		leads: &guardLeads{}, callID: uuid.Must(uuid.NewV7())}
	log := slog.New(slog.NewJSONHandler(r.logs, nil))

	o, err := NewOrchestrator(OrchestratorConfig{
		Catalog: &fakeCatalog{queues: []catalog.Queue{}}, Flows: fakeFlows{}, Switch: &orderedSwitch{},
		Profile: profile, Leads: r.leads, NoInput: call.noInput, Logger: log,
	})
	if err != nil {
		t.Fatalf("new orchestrator: %v", err)
	}
	flowJSON := call.flowJSON
	if flowJSON == nil {
		flowJSON = seedCampaignFlowJSON(t, !call.isNotCallerFirst)
	}
	spec, err := flow.Load(flowJSON)
	if err != nil {
		t.Fatalf("load flow: %v", err)
	}
	facts := testFacts()
	if !call.isInbound {
		facts.callType, facts.isPlacedToCustomer = callTypeOutbound, true
	}
	engine := flow.NewEngine(spec, "zh", nil, log)
	var recorder *callRecorder
	recorder, r.transcripts, _ = recorderWithTranscript(t, r.callID, time.Now())
	r.actions = &callActions{orchestrator: o, log: log, callerChannel: "chan-9", recorder: recorder, facts: facts}
	if !call.isInbound {
		r.actions.campaignID, r.actions.attemptID = "c-1", "a-1"
	}
	r.runtime = flow.NewRuntime(engine, r.actions, flow.NewBackend(""), nil, log)
	if r.actions.isCampaign() {
		r.runtime.Deny(campaignDeniedTools...)
		r.runtime.OfferRecordLead(t.Context())
	}

	cfg := o.sessionConfig(sessionConfigFor(spec, r.runtime, "zh"), r.actions.isArmed, log)
	cfg.OnCutAcknowledged = r.actions.onCutAcknowledged
	cfg.IsClosingLine = r.actions.isClosingLine
	cfg.CampaignID = r.actions.campaignID
	cfg.IsCallerFirst = listensFirst(spec, facts)
	cfg.IsPlacedToCustomer = facts.isOutboundToCustomer()
	r.opening = cfg.Session.OpeningText
	r.goodbye = spec.Nodes[spec.Global.ClosingTarget].Announce.For("zh")
	if r.opening == "" || r.goodbye == "" {
		t.Fatalf("the seed flow has no opening (%q) or goodbye (%q)", r.opening, r.goodbye)
	}

	var model provider.VoiceSession = r.model
	if call.isQuiet {
		r.quiet = &quietModel{fakeModel: r.model}
		model = r.quiet
	}
	session, err := New(leg, model, profile, cfg)
	if err != nil {
		t.Fatalf("new session: %v", err)
	}
	r.install(session)
	r.actions.session = session
	r.session = session
	if err := session.Start(t.Context()); err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { session.Close(context.Background()) })
	awaitBridgeEvent(t, session, EventTypeReady)
	r.awaitFirstRead()

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	// Before the transcript is closed (recorderWithTranscript's cleanup, which
	// runs after this one): drive writes to it until it returns, and returns
	// once the session's events are closed.
	t.Cleanup(func() {
		cancel()
		session.Close(context.Background())
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("drive did not return after the session closed")
		}
	})
	go func() {
		defer close(done)
		o.drive(ctx, session, r.runtime, r.actions, recorder, sessionBudget{}, log)
		r.actions.disarm()
	}()
	return r
}

// seedCampaignFlowJSON is the seed campaign flow, with its
// global.isCallerFirst set as asked.
func seedCampaignFlowJSON(t *testing.T, isCallerFirst bool) []byte {
	t.Helper()
	data, err := os.ReadFile(seedCampaignFlow)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	doc["global"].(map[string]any)["isCallerFirst"] = isCallerFirst
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// emptyResponse is a response with nothing in it: no audio, no words, no tool
// call. isSpokenLine says it answers a line asked for (the replay).
func (r *unplayedOpeningRig) emptyResponse(isSpokenLine bool) {
	r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted, IsSpokenLine: isSpokenLine}
	r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
}

// emptyOpeningHeldThroughAGreeting holds the opening's empty response for the
// callee, who says "喂" and falls silent (800 ms of line noise, 400 ms of
// voice, 300 ms of quiet): the wait ends with the greeting, the response is
// released inside the grace, and its TURN_DONE owes the replay.
func (r *unplayedOpeningRig) emptyOpeningHeldThroughAGreeting() {
	r.t.Helper()
	r.emptyResponse(false)
	// Both events are on the pump's side of the channel, so both are held.
	waitLong(r.t, "the pump to hold the opening", func() bool { return len(r.model.events) == 0 })
	r.play(scenario(slots('n', 800), slots('v', 400), slots('n', 300)))
	if got := r.record("caller-first wait ended")["reason"]; got != "GREETING" {
		r.t.Fatalf("the wait ended with %v, want GREETING", got)
	}
	r.awaitLine(unplayedOpeningOwed)
	if held := r.record("the opening was held for the callee"); held["heldEvents"] != float64(2) ||
		held["heldAudioBytes"] != float64(0) {
		r.t.Fatalf("the held opening = %v, want its two events and no audio", held)
	}
}

// record is the first log record with the message, nil before there is one.
func (r *unplayedOpeningRig) record(msg string) map[string]any {
	for _, rec := range logRecords(r.t, r.logs) {
		if rec["msg"] == msg {
			return rec
		}
	}
	return nil
}

// lineAt is where the first log record with the message is, -1 for none.
func (r *unplayedOpeningRig) lineAt(msg string) int {
	return slices.IndexFunc(logRecords(r.t, r.logs), func(rec map[string]any) bool { return rec["msg"] == msg })
}

func (r *unplayedOpeningRig) awaitLine(msg string) {
	r.t.Helper()
	waitLong(r.t, "the line "+msg, func() bool { return r.record(msg) != nil })
}

// refusals are the reasons of the lines that refused the replay, in order.
func (r *unplayedOpeningRig) refusals() []string {
	var out []string
	for _, rec := range logRecords(r.t, r.logs) {
		if rec["msg"] == unplayedOpeningRefused {
			reason, _ := rec["reason"].(string)
			out = append(out, reason)
		}
	}
	return out
}

// assertNothingSentYet fails when anything has gone toward the provider: an
// audio frame, a line, a cue or any other request.
func (r *unplayedOpeningRig) assertNothingSentYet(when string) {
	r.t.Helper()
	if got := len(r.model.receivedAudio()); got != 0 {
		r.t.Fatalf("%s: the model was sent %d frames", when, got)
	}
	if got := r.model.recordedCalls(); len(got) != 0 {
		r.t.Fatalf("%s: the model was asked %v", when, got)
	}
}

// awaitReplay waits for the opening to be asked for again, and fails on any
// other line.
func (r *unplayedOpeningRig) awaitReplay() {
	r.t.Helper()
	waitLong(r.t, "the opening to be said again", func() bool { return len(r.model.spokenLines()) >= 1 })
	if got := r.model.spokenLines(); len(got) != 1 || got[0] != r.opening {
		r.t.Fatalf("said %q, want the opening once, as written", got)
	}
}

// The production minimum of the dead-air timeout is longer than the grace's
// cap: the watch the unplayed opening's release arms cannot fire while its
// replay is owed, so no NO_INPUT overtakes the replay on any deployment.
func TestNoDeadAirTimeoutEndsBeforeTheGraceAfterTheWaitToOpen(t *testing.T) {
	if config.MinBotNoInputTimeout <= listenGraceCap {
		t.Errorf("the shortest dead-air timeout (%v) is not longer than the grace's cap (%v)",
			config.MinBotNoInputTimeout, listenGraceCap)
	}
}

// The issue's call: the callee's greeting ends the wait, and the opening's
// response, held meanwhile, has nothing in it. The opening is asked for once
// the grace has ended, not before, and nothing goes toward the provider while
// the call listens.
func TestAnUnplayedOpeningOnACallThatListensFirstIsSaidWhenTheGraceEnds(t *testing.T) {
	setup := func(t *testing.T) *unplayedOpeningRig {
		// The deployment's shortest dead-air timeout, so that the watch that
		// takes over from a replay that plays nothing is the one a call has.
		r := newUnplayedOpeningRig(t, unplayedOpeningCall{noInput: config.MinBotNoInputTimeout})
		if !r.session.cfg.IsCallerFirst {
			t.Fatal("the campaign call does not listen first")
		}
		r.emptyOpeningHeldThroughAGreeting()
		r.play(slots('n', 780))
		if r.record("caller-first grace ended") != nil {
			t.Fatal("the grace ended before 800 ms")
		}
		r.assertNothingSentYet("in the grace")
		r.play("n")
		r.awaitReplay()
		if r.lineAt("caller-first grace ended") > r.lineAt("the opening played nothing; saying it again") {
			t.Error("the opening was said again before the grace ended")
		}
		if r.session.isOpeningHeard() {
			t.Error("the opening counts as heard before its replay has played")
		}
		if got := r.refusals(); len(got) != 0 {
			t.Errorf("the replay was refused for %v", got)
		}
		return r
	}

	t.Run("the replay plays", func(t *testing.T) {
		r := setup(t)
		frameBytes := 2 * media.RateProviderOut / 50
		r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted, IsSpokenLine: true}
		r.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: r.opening}
		r.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: toneBytes(25 * frameBytes)}
		r.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: r.opening, IsFinal: true}
		r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
		waitLong(t, "the replay to be heard", r.session.isOpeningHeard)
		if got := r.model.spokenLines(); len(got) != 1 {
			t.Errorf("said %q, want the opening once", got)
		}
	})

	t.Run("the replay plays nothing too", func(t *testing.T) {
		r := setup(t)
		r.emptyResponse(true)
		waitLong(t, "the replay's refusal", func() bool { return len(r.refusals()) > 0 })
		if got := r.refusals(); !slices.Equal(got, []string{string(replayBudgetSpent)}) {
			t.Errorf("refusals = %v, want one for the spent budget", got)
		}
		// The re-armed dead-air watch takes over: the flow's NO_INPUT rule
		// moves the call to its goodbye.
		waitLong(t, "the silence to be handled", func() bool { return len(r.model.spokenLines()) >= 2 })
		if got := r.model.spokenLines(); len(got) != 2 || got[0] != r.opening || got[1] != r.goodbye {
			t.Errorf("said %q, want the opening once and then the goodbye", got)
		}
		if r.session.isOpeningHeard() {
			t.Error("an opening that played nothing twice counts as heard")
		}
		if n := r.session.openingReplayCount(); n != 1 {
			t.Errorf("the opening was said again %d times, want 1", n)
		}
		owed := 0
		for _, rec := range logRecords(r.t, r.logs) {
			if rec["msg"] == unplayedOpeningOwed {
				owed++
			}
		}
		if owed != 1 {
			t.Errorf("the replay was owed %d times, want once: the spent one is never owed", owed)
		}
	})
}

// A callee who goes on speaking extends the grace to its cap: the replay waits
// for the cap, and nothing goes toward the provider meanwhile.
func TestAnUnplayedOpeningWaitsOutAGraceTheCalleeExtends(t *testing.T) {
	r := newUnplayedOpeningRig(t, unplayedOpeningCall{noInput: -1})
	r.emptyOpeningHeldThroughAGreeting()
	r.play(slots('v', 1480))
	if r.record("caller-first grace ended") != nil {
		t.Fatal("the grace ended before its cap")
	}
	r.assertNothingSentYet("in the grace, the callee speaking")
	r.play("v")
	r.awaitReplay()
	if line := r.record("caller-first grace ended"); line["graceMs"] != float64(1500) || line["isCapped"] != true {
		t.Errorf("grace line = %v, want 1500 ms capped", line)
	}
}

// An opening whose response ends empty after the wait has ended, inside the
// grace, takes the same path: owed, then said when the grace ends.
func TestAnOpeningThatEndsEmptyInsideTheGraceIsSaidWhenItEnds(t *testing.T) {
	r := newUnplayedOpeningRig(t, unplayedOpeningCall{noInput: -1})
	r.play(slots('n', 2000))
	if got := r.record("caller-first wait ended")["reason"]; got != "TIMEOUT" {
		t.Fatalf("the wait ended with %v, want TIMEOUT", got)
	}
	r.emptyResponse(false)
	r.awaitLine(unplayedOpeningOwed)
	r.play(slots('n', 780))
	r.assertNothingSentYet("in the grace")
	r.play("n")
	r.awaitReplay()
}

// The other order: an opening whose response ends empty once the grace is over
// is said again at its TURN_DONE, as on a call that does not listen first.
func TestAnOpeningThatEndsEmptyAfterTheGraceIsSaidAgainAtOnce(t *testing.T) {
	r := newUnplayedOpeningRig(t, unplayedOpeningCall{noInput: -1})
	r.play(slots('n', 2800))
	r.awaitLine("caller-first grace ended")
	r.emptyResponse(false)
	r.awaitReplay()
	if r.record(unplayedOpeningOwed) != nil {
		t.Error("the replay was owed on a call that no longer listens")
	}
}

// Judged again when the grace ends: a call that has moved on meanwhile does not
// say the opening again, and the line that refuses it says why.
func TestAnUnplayedOpeningOwedThroughTheGraceIsRefusedWhenTheCallMovedOn(t *testing.T) {
	for _, tc := range []struct {
		name   string
		moveOn func(r *unplayedOpeningRig)
		want   replayRefusal
	}{
		{"the flow left its entry phase", func(r *unplayedOpeningRig) {
			// drive reads it next when the grace's end wakes it, after the
			// ticks below: the test's write comes first.
			r.runtime.Engine().Spec().InitialNode = "finish"
		}, replayLeftEntryPhase},
		{"an ending is armed", func(r *unplayedOpeningRig) {
			r.actions.arm(r.t.Context(), func() {})
		}, replayEnding},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newUnplayedOpeningRig(t, unplayedOpeningCall{noInput: -1})
			r.emptyOpeningHeldThroughAGreeting()
			r.play(slots('n', 400))
			tc.moveOn(r)
			r.play(slots('n', 400))
			r.awaitLine("caller-first grace ended")
			waitLong(t, "the replay's refusal", func() bool { return len(r.refusals()) > 0 })
			if got := r.refusals(); !slices.Equal(got, []string{string(tc.want)}) {
				t.Errorf("refusals = %v, want one for %s", got, tc.want)
			}
			settle()
			if got := r.model.spokenLines(); len(got) != 0 {
				t.Errorf("said %q, want nothing: the call has moved on", got)
			}
		})
	}
}

// Unchanged where the call does not listen first: the replay goes out at the
// opening's TURN_DONE, with no slot of the uplink played.
func TestAnUnplayedOpeningIsSaidAgainAtItsEndOnACallThatDoesNotListenFirst(t *testing.T) {
	for _, tc := range []struct {
		name string
		call unplayedOpeningCall
	}{
		{"a campaign call on a flow that does not listen first",
			unplayedOpeningCall{isNotCallerFirst: true, noInput: -1}},
		{"an inbound call on a flow that listens first", unplayedOpeningCall{isInbound: true, noInput: -1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newUnplayedOpeningRig(t, tc.call)
			if r.session.cfg.IsCallerFirst {
				t.Fatal("the call listens first")
			}
			r.emptyResponse(false)
			r.awaitReplay()
			if r.record(unplayedOpeningOwed) != nil {
				t.Error("the replay was owed on a call that does not listen")
			}
		})
	}
}

// Whichever comes first, drive judging the opening's TURN_DONE or the grace's
// end, the opening is said again once, never before the grace has ended, and
// nothing goes toward the provider while the call listens.
func TestAnUnplayedOpeningIsSaidOnceWhicheverComesFirstItsEndOrTheGracesEnd(t *testing.T) {
	r := newUnplayedOpeningRig(t, unplayedOpeningCall{noInput: -1})
	r.emptyResponse(false)
	waitLong(t, "the pump to hold the opening", func() bool { return len(r.model.events) == 0 })
	// The greeting, then the whole grace, with no wait for drive between them.
	r.play(scenario(slots('n', 800), slots('v', 400), slots('n', 300), slots('n', 800)))
	r.awaitLine("caller-first grace ended")
	r.awaitReplay()
	settle()
	t.Logf("the opening's end was judged while the call listened: %v", r.record(unplayedOpeningOwed) != nil)
	if got := r.model.spokenLines(); len(got) != 1 {
		t.Errorf("said %q, want the opening once", got)
	}
	if r.lineAt("caller-first grace ended") > r.lineAt("the opening played nothing; saying it again") {
		t.Error("the opening was said again before the grace ended")
	}
	if got := r.model.recordedCalls(); !slices.Equal(got, []string{"SpeakText"}) {
		t.Errorf("the model was asked %v, want the opening's line alone", got)
	}
	if got := len(r.model.receivedAudio()); got != 0 {
		t.Errorf("the model was sent %d frames while the call listened", got)
	}
	if got := r.refusals(); len(got) != 0 {
		t.Errorf("the replay was refused for %v", got)
	}
}

//
// #1016: the replay of an opening that played nothing spends none of the budget
// for a cut.
//

// The lines of a refusal that promises the opening, and of one that does not.
const (
	promisesTheOpening = "开场白会再对他说一遍"
	asksTheQuestion    = "请重新把问题问一遍"
)

// cutByTheCallee has the callee speak over the telling the model has just been
// asked for while it is audible: the telling is turn, the engine cuts it, and
// the model's reply to the callee starts.
func (r *unplayedOpeningRig) cutByTheCallee(turn int, item string) {
	r.t.Helper()
	frameBytes := 2 * media.RateProviderOut / 50
	r.leg.holdFrames(40)
	r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted, IsSpokenLine: true}
	r.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: toneBytes(10 * frameBytes)}
	r.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: item}
	r.model.events <- provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonSpeech}
	waitLong(r.t, "the cut of the telling", func() bool {
		r.session.bc.mu.Lock()
		defer r.session.bc.mu.Unlock()
		return r.session.bc.cut != nil && r.session.bc.cut.event.Turn == turn
	})
	r.leg.holdFrames(0)
	r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
}

// callsAndHears is the reply to a cut calling a tool and the final transcript of
// the words that cut arriving; the reply is still being made.
func (r *unplayedOpeningRig) callsAndHears(item, words, id, tool, args string) {
	r.model.events <- provider.Event{Type: provider.EventTypeToolCall, ToolCallID: id, ToolName: tool, ToolArgs: args}
	r.model.events <- provider.Event{Type: provider.EventTypeInputTranscript, ItemID: item, Text: words, IsFinal: true}
}

// replyEnds ends the response in progress.
func (r *unplayedOpeningRig) replyEnds() {
	r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
}

// toolAnswer waits for the answer to the call id.
func (r *unplayedOpeningRig) toolAnswer(id string) string {
	r.t.Helper()
	var out string
	waitLong(r.t, "the answer to "+id, func() bool {
		for _, result := range r.model.recordedToolResults() {
			if result.id == id {
				out = result.output
				return true
			}
		}
		return false
	})
	return out
}

// awaitHandled waits for drive to have handled every event sent so far: it
// takes them in order, so a later call answered proves it.
func (r *unplayedOpeningRig) awaitHandled() {
	r.t.Helper()
	r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	r.model.events <- provider.Event{Type: provider.EventTypeToolCall, ToolCallID: "fc_probe", ToolName: "probe", ToolArgs: "{}"}
	r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
	r.toolAnswer("fc_probe")
}

// assertTold checks that the opening has been asked for again n times, word for
// word, and nothing else said.
func (r *unplayedOpeningRig) assertTold(n int) {
	r.t.Helper()
	waitLong(r.t, "the opening to be asked for", func() bool { return len(r.model.spokenLines()) >= n })
	if got := r.model.spokenLines(); !slices.Equal(got, slices.Repeat([]string{r.opening}, n)) {
		r.t.Fatalf("said %q, want the opening %d times, as written", got, n)
	}
}

const hangupArgs = `{"reason":"FLOW_INSTRUCTED"}`

// unplayedThenReplayed is a call whose opening played nothing, up to the replay
// of it having been asked for: on a call that listens first the callee's
// greeting ends the wait, and the replay goes out when the grace ends.
func unplayedThenReplayed(t *testing.T, call unplayedOpeningCall) *unplayedOpeningRig {
	t.Helper()
	r := newUnplayedOpeningRig(t, call)
	if r.session.cfg.IsCallerFirst {
		r.emptyOpeningHeldThroughAGreeting()
		r.play(slots('n', 800))
	} else {
		r.emptyResponse(false)
	}
	r.awaitReplay()
	return r
}

// The issue's call: the opening plays nothing, its replay is cut early by the
// callee, and the opening is asked for a third time, the model's reply to the
// cut muted. Words over that third telling bring no fourth, and the refusal
// does not promise one.
func TestACutOfTheReplayOfAnUnplayedOpeningBringsAThirdTellingAndNoFourth(t *testing.T) {
	for _, tc := range []struct {
		name  string
		call  unplayedOpeningCall
		words string
	}{
		{"a call that listens first, a greeting", unplayedOpeningCall{noInput: -1}, "喂"},
		{"a call that does not listen first, a greeting",
			unplayedOpeningCall{isNotCallerFirst: true, noInput: -1}, "喂"},
		{"words no transcript made known", unplayedOpeningCall{noInput: -1}, ""},
		{"an acknowledgement", unplayedOpeningCall{noInput: -1}, "好"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := unplayedThenReplayed(t, tc.call)
			if isFirst := !tc.call.isNotCallerFirst; r.session.cfg.IsCallerFirst != isFirst {
				t.Fatalf("the call listens first: %v, want %v", r.session.cfg.IsCallerFirst, isFirst)
			}

			// Turn 2 is the replay, turn 3 the reply to the words that cut it.
			r.cutByTheCallee(2, "u1")
			r.callsAndHears("u1", tc.words, "fc_1", flow.ToolHangup, hangupArgs)
			if out := r.toolAnswer("fc_1"); !strings.Contains(out, promisesTheOpening) {
				t.Errorf("tool result = %s, want a refusal that says the opening is said again", out)
			}
			r.assertTold(2)
			waitLong(t, "the reply to be muted", func() bool { return r.session.isMutedTurn(3) })
			r.replyEnds()

			// Turn 4 is the third telling: the callee greets over it too.
			r.cutByTheCallee(4, "u2")
			r.callsAndHears("u2", "喂", "fc_2", flow.ToolHangup, hangupArgs)
			r.replyEnds()
			out := r.toolAnswer("fc_2")
			if !strings.Contains(out, asksTheQuestion) || strings.Contains(out, promisesTheOpening) {
				t.Errorf("tool result = %s, want a refusal that promises no opening", out)
			}
			r.awaitHandled()
			r.assertTold(2)
			if node := r.runtime.Engine().NodeID(); node != "talk" || r.actions.isArmed() {
				t.Errorf("the call ran a tool: in %q, armed %v", node, r.actions.isArmed())
			}
		})
	}
}

// The replay of an unplayed opening is cut, and the third telling plays nothing:
// the once of an opening that played nothing is used, so there is no fourth,
// and one line says why.
func TestAThirdTellingThatPlaysNothingIsNotSaidAgain(t *testing.T) {
	r := unplayedThenReplayed(t, unplayedOpeningCall{noInput: -1})
	r.cutByTheCallee(2, "u1")
	r.callsAndHears("u1", "喂", "fc_1", flow.ToolHangup, hangupArgs)
	r.assertTold(2)
	r.replyEnds()

	r.emptyResponse(true)
	waitLong(t, "the replay's refusal", func() bool { return len(r.refusals()) > 0 })
	r.awaitHandled()
	r.assertTold(2)
	if got := r.refusals(); !slices.Equal(got, []string{string(replayBudgetSpent)}) {
		t.Errorf("refusals = %v, want one for the spent budget", got)
	}
}

// Control: after the replay of an unplayed opening is cut, the third telling is
// still judged on the terms of any replay.
func TestTheThirdTellingIsNotSaidOnceTheCallMovedOnOrIsEnding(t *testing.T) {
	for _, tc := range []struct {
		name   string
		moveOn func(r *unplayedOpeningRig)
	}{
		{"the flow left its entry phase", func(r *unplayedOpeningRig) {
			r.runtime.Engine().Spec().InitialNode = "finish"
		}},
		{"an ending is armed", func(r *unplayedOpeningRig) {
			r.actions.arm(r.t.Context(), func() {})
		}},
		{"an ending is under way", func(r *unplayedOpeningRig) {
			r.actions.mu.Lock()
			r.actions.isEndingLocked = true
			r.actions.mu.Unlock()
		}},
		{"the call was recognised as a call assistant", func(r *unplayedOpeningRig) {
			r.session.ct.mu.Lock()
			r.session.ct.assistantHit = &assistantHit{}
			r.session.ct.mu.Unlock()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := unplayedThenReplayed(t, unplayedOpeningCall{noInput: -1})
			r.cutByTheCallee(2, "u1")
			tc.moveOn(r)
			r.model.events <- provider.Event{Type: provider.EventTypeInputTranscript, ItemID: "u1", Text: "喂",
				IsFinal: true}
			r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
			r.awaitLine("the opening was cut, but the call has moved on; not said again")
			r.awaitHandled()
			r.assertTold(1)
		})
	}
}

// With global.isOfferInOpening the offer rule keeps its two replays for a cut
// after the replay of an unplayed opening: a greeting over that replay takes
// the first, a call that would record interest after a cut of the third telling
// the second, and then the model is told to close the call.
func TestAnUnplayedOpeningLeavesTheOfferRuleItsTwoReplays(t *testing.T) {
	var doc map[string]any
	if err := json.Unmarshal(seedCampaignFlowJSON(t, true), &doc); err != nil {
		t.Fatal(err)
	}
	doc["global"].(map[string]any)["isOfferInOpening"] = true
	flowJSON, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	const (
		words    = "你们是做什么的"
		interest = `{"intent":"HIGH","notes":"想了解优惠。"}`
	)
	r := unplayedThenReplayed(t, unplayedOpeningCall{noInput: -1, flowJSON: flowJSON})

	r.cutByTheCallee(2, "u1")
	r.callsAndHears("u1", "喂", "fc_1", flow.ToolRecordLead, interest)
	r.assertTold(2)
	r.replyEnds()

	r.cutByTheCallee(4, "u2")
	r.callsAndHears("u2", words, "fc_2", flow.ToolRecordLead, interest)
	r.replyEnds()
	if out := r.toolAnswer("fc_2"); !strings.Contains(out, promisesTheOpening) {
		t.Errorf("tool result = %s, want a refusal that says the opening is said again", out)
	}
	r.assertTold(3)

	r.cutByTheCallee(6, "u3")
	r.callsAndHears("u3", words, "fc_3", flow.ToolRecordLead, interest)
	r.replyEnds()
	if out := r.toolAnswer("fc_3"); !strings.Contains(out, "开场白也不能再说一遍了") {
		t.Errorf("tool result = %s, want the call to be closed: the opening is not said again", out)
	}
	r.awaitHandled()
	r.assertTold(1 + maxOfferReplays)
	if got := r.leads.intents(); len(got) != 0 {
		t.Errorf("leads written = %v, want none", got)
	}
}
