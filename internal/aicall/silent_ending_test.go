// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/media"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

//
// Issue #739: a terminal phase says its announce and nothing else. A move into
// one with no announce asks the model for no turn: the tool result goes into
// the conversation without one, nothing the model says after the move is
// played, and the armed ending runs once the audio already queued has been
// heard, not on the grace cap.
//

// silentFlow ends in terminal phases with no line of their own: a slot tool
// that reports a machine (the flow's own FLOW_END), the model's hangup, and a
// transfer, each into one.
const silentFlow = `{
	"id": "silent-end-test",
	"specVersion": "v2",
	"initialNode": "offer",
	"global": {
		"persona": "You call customers.",
		"alwaysAllowedTools": ["hangup", "transfer_to_agent"],
		"transitions": [
			{"on": "TOOL_RESULT", "tool": "hangup", "target": "machine_end"},
			{"on": "TOOL_RESULT", "tool": "transfer_to_agent",
			 "condition": {"slot": "result.ok", "op": "EQ", "value": "1"}, "target": "handoff"}
		]
	},
	"tools": {
		"report_machine": {"kind": "slot", "slot": "machine", "description": "Report that a machine answered.",
			"enum": ["VOICEMAIL", "ASSISTANT"]}
	},
	"nodes": {
		"offer": {"instruction": "Make the offer.", "tools": ["report_machine"],
			"transitions": [{"on": "TOOL_RESULT", "tool": "report_machine", "target": "machine_end"}]},
		"machine_end": {"instruction": "Say nothing and call no tool.", "tools": [], "isTerminal": true},
		"handoff": {"instruction": "Say nothing; the caller is being put through.", "tools": [], "isTerminal": true}
	}
}`

const (
	reportMachine  = `{"value":"VOICEMAIL"}`
	silentTransfer = `{"queue":"support","reason":"BILLING","summary":"needs help"}`
	// silentEndingLog is the line the silent ending runs with.
	silentEndingLog = "the call's closing phase says nothing; running the armed action now that " +
		"the audio already queued has played"
)

// silentHarness is one call on silentFlow through drive, over a model that can
// answer a tool call without a turn (quiet) or one that cannot. The grace cap
// is a minute, so a call that ends within the test did not end on it.
// sessionLogs is the session's own log; logs, drive's.
type silentHarness struct {
	*claimsHarness
	quiet       *quietModel
	sessionLogs *syncBuffer
}

func newSilentHarness(t *testing.T, profile provider.Profile, isQuietModel bool) *silentHarness {
	t.Helper()
	return newSilentHarnessWith(t, profile, isQuietModel, silentFlow, "", time.Minute)
}

// newSilentHarnessWith is newSilentHarness on a flow of the test's own, whose
// HTTP tools call backendURL, with a grace cap of the test's choosing.
func newSilentHarnessWith(t *testing.T, profile provider.Profile, isQuietModel bool,
	flowJSON, backendURL string, graceCap time.Duration) *silentHarness {
	t.Helper()
	h := &silentHarness{sessionLogs: &syncBuffer{}}
	wrap := func(m *fakeModel) provider.VoiceSession {
		if !isQuietModel {
			return m
		}
		h.quiet = &quietModel{fakeModel: m}
		return h.quiet
	}
	cfg := Config{BargeGuard: -1, NoInput: -1,
		Logger: slog.New(slog.NewTextHandler(h.sessionLogs, nil))}
	h.claimsHarness = newClaimsHarnessModel(t, profile, flowJSON, "en", backendURL, cfg, wrap,
		func(c *claimsHarness) { c.actions.graceCap = graceCap })
	return h
}

// isWatched reports whether the silent ending's watch has started
// (callActions.endOnceHeard): drive has closed the moving response's batch.
func (h *silentHarness) isWatched() bool {
	h.actions.mu.Lock()
	defer h.actions.mu.Unlock()
	return h.actions.isSilentWatched
}

// awaitLog waits for a line of drive's log or the session's.
func (h *silentHarness) awaitLog(t *testing.T, logs *syncBuffer, needle string) {
	t.Helper()
	waitFor(t, "the log line "+needle, func() bool { return strings.Contains(logs.String(), needle) })
}

// sends is quietHarness.sends: how the model was given results, lines and
// cues, without the instruction updates.
func (h *silentHarness) sends() string {
	var kept []string
	for _, call := range h.model.recordedCalls() {
		if call != "UpdateInstructions" {
			kept = append(kept, call)
		}
	}
	return strings.Join(kept, ",")
}

func (h *silentHarness) send(events ...provider.Event) {
	for _, e := range events {
		h.model.events <- e
	}
}

func started() provider.Event { return provider.Event{Type: provider.EventTypeResponseStarted} }
func ended() provider.Event   { return provider.Event{Type: provider.EventTypeResponseDone} }

// oneFrame is one 20 ms frame on a G.711 passthrough profile (openai).
func oneFrame() provider.Event {
	return provider.Event{Type: provider.EventTypeAudioDelta, Audio: make([]byte, media.FrameSamples)}
}

func botWords(text string) provider.Event {
	return provider.Event{Type: provider.EventTypeOutputTranscript, Text: text, IsFinal: true}
}

func callOf(name, args string) provider.Event {
	return provider.Event{Type: provider.EventTypeToolCall, ToolCallID: "fc_" + name, ToolName: name, ToolArgs: args}
}

func (h *silentHarness) isCallEnded() bool { return h.session.isClosed() }

func (h *silentHarness) isResponding() bool {
	h.session.mu.Lock()
	defer h.session.mu.Unlock()
	return h.session.isResponding
}

func (h *silentHarness) stillUp(t *testing.T, why string) {
	t.Helper()
	settle()
	if h.isCallEnded() {
		t.Fatal(why)
	}
}

// On a Realtime-style model each way into a closing phase with no line of its
// own (the flow's FLOW_END after a slot tool, the model's own hangup, a
// transfer) answers the call without a turn, sends no cue and no line, and
// ends the call as soon as the response that made the move has ended and what
// it queued has played. The response's own words play whole.
func TestAMoveIntoAClosingPhaseWithNoLineAsksForNoTurnAndEndsOnceHeard(t *testing.T) {
	for _, tc := range []struct {
		name, tool, args, words string
		// finished is the mark the bot's ending leaves on the caller's
		// channel, "" for none; transfer says the caller is put through.
		finished   string
		isTransfer bool
	}{
		{"flow end", "report_machine", reportMachine, "", "FLOW_END", false},
		{"hangup", flow.ToolHangup, goodbyeHangup, "", "HANGUP", false},
		{"transfer", flow.ToolTransferToAgent, silentTransfer, "I am putting you through now.", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newSilentHarness(t, provider.OpenAIProfile(), true)

			events := []provider.Event{started()}
			if tc.words != "" {
				events = append(events, botWords(tc.words))
			}
			events = append(events, oneFrame(), oneFrame(), callOf(tc.tool, tc.args), ended())
			h.send(events...)

			waitFor(t, "the call to end", h.isCallEnded)
			if got := h.sends(); got != "SendToolResultQuietly" {
				t.Errorf("sends = %s, want the result alone, without a turn", got)
			}
			if got := h.quiet.quietResults(); len(got) != 1 || !strings.Contains(got[0].output, "Current phase:") {
				t.Errorf("quiet results = %v, want the one result, with the new phase's instruction", got)
			}
			if n := len(h.leg.sentFrames()); n != 2 {
				t.Errorf("%d frames played, want the response's own 2", n)
			}
			logs := h.logs.String()
			if !strings.Contains(logs, silentEndingLog) || strings.Contains(logs, "at the cap") {
				t.Errorf("the call did not end on its silent ending:\n%s", logs)
			}
			mark := h.sw.indexOf("set chan-9 aicc_bot_finished=")
			switch {
			case tc.finished == "" && mark >= 0:
				t.Errorf("the caller's channel was marked finished over a transfer: %v", h.sw.recorded())
			case tc.finished != "" && h.sw.indexOf("set chan-9 aicc_bot_finished="+tc.finished) < 0:
				t.Errorf("no %s mark on the caller's channel: %v", tc.finished, h.sw.recorded())
			}
			if isTransferred := h.sw.indexOf("transfer chan-9→7001") >= 0; isTransferred != tc.isTransfer {
				t.Errorf("transferred = %v, want %v: %v", isTransferred, tc.isTransfer, h.sw.recorded())
			}
		})
	}
}

// A response still generating audio when its tool call arrives finishes, and
// is heard, first (turn end is not playback end). With nothing queued at all,
// the response still being generated keeps the call up, and it ends only once
// the response has ended. With the response's audio still queued at its end,
// the call stays up until that has played. Through drive the first holds
// because the watch starts only at the batch's close; the watch's own rule for
// a turn still being generated is TestTheSilentEndingsWatchWaitsForTheTurnItWasSealedAfter.
func TestASilentEndingWaitsForTheArmingResponseToBeHeard(t *testing.T) {
	t.Run("still being generated", func(t *testing.T) {
		h := newSilentHarness(t, provider.OpenAIProfile(), true)

		h.send(started(), oneFrame(), callOf("report_machine", reportMachine), oneFrame())
		waitFor(t, "the result", func() bool { return len(h.quiet.quietResults()) == 1 })
		waitFor(t, "the audio after the call to be queued", func() bool { return len(h.leg.sentFrames()) == 2 })
		// Nothing is queued (the fake leg plays at once): only the response
		// still being generated keeps the call up.
		h.stillUp(t, "the call ended while its response was still being generated")

		h.send(oneFrame(), ended())
		waitFor(t, "the call to end", h.isCallEnded)
		if n := len(h.leg.sentFrames()); n != 3 {
			t.Errorf("%d frames played, want all 3 of the response's", n)
		}
		if got := h.sends(); got != "SendToolResultQuietly" {
			t.Errorf("sends = %s, want the result alone", got)
		}
	})
	t.Run("still playing", func(t *testing.T) {
		h := newSilentHarness(t, provider.OpenAIProfile(), true)

		h.leg.holdFrames(3)
		h.send(started(), oneFrame(), callOf("report_machine", reportMachine), oneFrame(), oneFrame(), ended())
		waitFor(t, "the watch to start at the response's end", h.isWatched)
		h.stillUp(t, "the call ended before the response's audio had played")

		h.leg.holdFrames(0)
		waitFor(t, "the call to end", h.isCallEnded)
		if n := len(h.leg.sentFrames()); n != 3 {
			t.Errorf("%d frames played, want all 3 of the response's", n)
		}
	})
}

// The watch itself (Session.whenPlayedOut): it waits for the turn the session
// was sealed after to finish being generated, even with nothing queued, and
// then for the queue to drain.
func TestTheSilentEndingsWatchWaitsForTheTurnItWasSealedAfter(t *testing.T) {
	session, leg, model := startBridge(t, provider.OpenAIProfile())
	awaitBridgeEvent(t, session, EventTypeReady)

	model.events <- started()
	model.events <- oneFrame()
	waitFor(t, "the turn's audio to be queued", func() bool { return len(leg.sentFrames()) == 1 })
	session.sealAfter(session.currentTurn())
	ran := make(chan struct{})
	session.whenPlayedOut(func() { close(ran) })
	neverFired(t, ran, "the watch ran while its turn was still being generated, with nothing queued")

	leg.holdFrames(2)
	model.events <- ended()
	awaitBridgeEvent(t, session, EventTypeTurnDone)
	neverFired(t, ran, "the watch ran with the turn's audio still queued")

	leg.holdFrames(0)
	select {
	case <-ran:
	case <-time.After(2 * time.Second):
		t.Fatal("the watch never ran once the turn had ended and played")
	}
}

// Nothing after the move reaches the caller, and nothing asks for it: a turn
// the provider makes by itself (it answered the caller) is muted and its words
// stay out of the transcript, and dead air sends no cue. Dead air means nothing
// is playing, so the ending waiting for the queue runs then.
func TestNothingAfterTheMoveIsHeardOrAskedFor(t *testing.T) {
	h := newSilentHarness(t, provider.OpenAIProfile(), true)

	h.leg.holdFrames(5) // the arming response is still playing throughout
	h.send(started(), oneFrame(), callOf("report_machine", reportMachine), ended())
	waitFor(t, "the result", func() bool { return len(h.quiet.quietResults()) == 1 })

	h.send(started(), botWords("Current phase: say nothing."), oneFrame(), oneFrame(), ended())
	h.awaitLog(t, h.logs, "left a muted turn's words out of the transcript")
	waitFor(t, "the later turn to end", func() bool { return h.session.currentTurn() == 2 && !h.isResponding() })
	if !h.session.isMutedTurn(2) {
		t.Error("the later turn is not muted")
	}
	if n := len(h.leg.sentFrames()); n != 1 {
		t.Errorf("%d frames played, want the arming response's 1 alone", n)
	}
	if h.isCallEnded() {
		t.Fatal("the call ended while the arming response was still playing")
	}

	h.session.emit(Event{Type: EventTypeNoInput, Turn: 2})
	waitFor(t, "the call to end", h.isCallEnded)
	if got := h.sends(); got != "SendToolResultQuietly" {
		t.Errorf("sends = %s, want no cue, no line and no turn after the result", got)
	}
	if !strings.Contains(h.logs.String(), "dead air while the call ends in a phase that says nothing") {
		t.Errorf("the dead air was not handled as the silent ending's:\n%s", h.logs.String())
	}
}

// A keypress after the move sends no cue either. It takes the floor: what was
// still playing is flushed, the muted turn begun since notwithstanding (#1030).
//
// The keypress: in production the session asks the armed ending first
// (Config.IsEndingArmed) and only records a key pressed over it; this harness
// wires no such check, so the key reaches the session's own refusal
// (errEndingInSilence), which is what holds once the ending has run and the
// call is still sealed (a transfer the switch has not confirmed).
func TestAKeypressAfterTheMoveAsksForNothing(t *testing.T) {
	h := newSilentHarness(t, provider.OpenAIProfile(), true)

	h.leg.holdFrames(5) // the arming response is still playing
	h.send(started(), oneFrame(), callOf("report_machine", reportMachine), ended())
	waitFor(t, "the result", func() bool { return len(h.quiet.quietResults()) == 1 })
	h.send(started(), oneFrame(), ended())
	waitFor(t, "the later turn to end", func() bool { return h.session.currentTurn() == 2 && !h.isResponding() })

	h.leg.digits <- "5"
	h.awaitLog(t, h.sessionLogs, "could not report a keypress to the model")
	if !strings.Contains(h.sessionLogs.String(), "no turn is asked for") {
		t.Errorf("the keypress was refused for another reason:\n%s", h.sessionLogs.String())
	}
	waitFor(t, "the call to end", h.isCallEnded)
	if got := h.sends(); got != "SendToolResultQuietly,Interrupt" {
		t.Errorf("sends = %s, want the barge-in, and no cue, no line and no turn after the result", got)
	}
	if n := h.leg.clears(); n != 1 {
		t.Errorf("flushed %d times, want the key to flush what was playing", n)
	}
}

// A model that cannot answer a tool call without a turn (doubao, which cannot
// publish such a flow but may run a stored revision) is answered the ordinary
// way, and the turn that brings is not played and leaves no words; the call
// still ends once the arming response has been heard.
func TestWithoutAQuietAnswerTheTurnTheResultBringsIsMuted(t *testing.T) {
	h := newSilentHarness(t, provider.DoubaoProfile(), false)

	h.leg.holdFrames(5)
	h.send(started(), oneFrame(), callOf("report_machine", reportMachine), ended())
	waitFor(t, "the result", func() bool { return len(h.model.recordedToolResults()) == 1 })
	waitFor(t, "the arming turn to end", func() bool { return !h.isResponding() })
	played := len(h.leg.sentFrames())

	h.send(started(), botWords("Goodbye."), oneFrame(), oneFrame(), ended())
	h.awaitLog(t, h.logs, "left a muted turn's words out of the transcript")
	waitFor(t, "the result's turn to end", func() bool { return h.session.currentTurn() == 2 && !h.isResponding() })
	if !h.session.isMutedTurn(2) {
		t.Error("the result's turn is not muted")
	}
	if h.isCallEnded() {
		t.Fatal("the call ended while the arming response was still playing")
	}
	if got := len(h.leg.sentFrames()); got != played {
		t.Errorf("%d frames of the result's turn were played, want none", got-played)
	}

	h.leg.holdFrames(0)
	waitFor(t, "the call to end", h.isCallEnded)
	if got := h.sends(); got != "SendToolResult" {
		t.Errorf("sends = %s, want the result the ordinary way and nothing else", got)
	}
	logs := h.logs.String()
	for _, want := range []string{"takes a tool result only with a turn", silentEndingLog} {
		if !strings.Contains(logs, want) {
			t.Errorf("log lacks %q:\n%s", want, logs)
		}
	}
}

// The flow's own way into a closing target with no line of its own, at the
// third silence (the default NO_INPUT rule): the first two silences are cued
// as ever, the third sends nothing, and the call ends.
func TestTheThirdSilenceClosesIntoATargetWithNoLineWithoutACue(t *testing.T) {
	o, session, model, engine, runtime, actions, log := deadAirHarness(t, `{
		"id": "silent-target-test",
		"specVersion": "v2",
		"initialNode": "welcome",
		"global": {"persona": "You answer the phone.", "closingTarget": "bye"},
		"nodes": {
			"welcome": {"instruction": "Greet.", "tools": []},
			"bye": {"instruction": "Say goodbye.", "tools": [], "isTerminal": true}
		}
	}`)
	actions.graceCap = time.Minute

	for range 2 {
		o.handleDeadAir(session, runtime, actions, false, nil, nil, "", session.currentTurn(), log)
	}
	if engine.IsTerminal() || len(model.recordedUserText()) != 2 {
		t.Fatalf("terminal=%v cues=%q, want two silences cued and the call open",
			engine.IsTerminal(), model.recordedUserText())
	}
	o.handleDeadAir(session, runtime, actions, false, nil, nil, "", session.currentTurn(), log)
	if engine.NodeID() != "bye" {
		t.Fatalf("node = %q, want the closing target", engine.NodeID())
	}
	waitFor(t, "the call to end", session.isClosed)
	if got := model.recordedUserText(); len(got) != 2 {
		t.Errorf("cues = %q, want no goodbye cue after the two silence cues", got)
	}
	if got := model.spokenLines(); len(got) != 0 {
		t.Errorf("lines = %q, want none", got)
	}
}

// The time limit into a closing target with no line of its own: no goodbye is
// asked for, the call ends once nothing is queued, and the CDR still says
// SESSION_LIMIT. A bot that kept the floor is hung up at once. The transfer the
// limit chooses when the number's queue is open is unchanged
// (TestTheLimitTransfersToAnOpenQueueAfterTheHandoverLine).
func TestTheLimitClosesIntoATargetWithNoLineWithoutAGoodbye(t *testing.T) {
	for _, how := range []limitEnforcement{limitFloorFree, limitCallerSilent, limitForced} {
		h := newLimitHarness(t, limitSetup{queue: "after-hours", hasClosingTarget: true, isClosingLineless: true})
		h.actions.graceCap = time.Minute

		h.enforce(how)

		if h.engine.NodeID() != "farewell" {
			t.Fatalf("how=%d: node = %q, want the closing target", how, h.engine.NodeID())
		}
		if how == limitForced && !h.session.isClosed() {
			t.Errorf("a forced limit left the call open")
		}
		waitFor(t, "the call to end", h.session.isClosed)
		if cues := h.model.recordedUserText(); len(cues) != 0 {
			t.Errorf("how=%d: cues = %v, want no goodbye cue", how, cues)
		}
		if lines := h.model.spokenLines(); len(lines) != 0 {
			t.Errorf("how=%d: lines = %v, want none", how, lines)
		}
		if got := h.sw.variable("aicc_bot_finished"); got != "FLOW_END" {
			t.Errorf("how=%d: aicc_bot_finished = %q, want FLOW_END", how, got)
		}
		if h.recorder.hangupCause != "SESSION_LIMIT" {
			t.Errorf("how=%d: hangup cause = %q, want SESSION_LIMIT", how, h.recorder.hangupCause)
		}
	}
}

// A sealed session asks the model for nothing, by any of the verbs that ask
// for a turn, and mutes every turn that starts after it; a transfer that never
// ran lifts it.
func TestASealedSessionAsksForNothingUntilItIsUnsealed(t *testing.T) {
	session, leg, model := startBridge(t, provider.OpenAIProfile())
	awaitBridgeEvent(t, session, EventTypeReady)

	session.sealAfter(session.currentTurn())
	for name, ask := range map[string]func() error{
		"cue":   func() error { return session.SendCue("(say something)") },
		"line":  func() error { return session.Speak("Goodbye.", true) },
		"aside": func() error { return session.SpeakAside("One moment.") },
	} {
		if err := ask(); err == nil {
			t.Errorf("%s: asked for a turn on a sealed session", name)
		}
	}
	model.events <- started()
	model.events <- oneFrame()
	model.events <- ended()
	awaitBridgeEvent(t, session, EventTypeTurnDone)
	if n := len(leg.sentFrames()); n != 0 {
		t.Errorf("%d frames of a turn after the seal were played", n)
	}
	if got := model.recordedCalls(); len(got) != 0 {
		t.Errorf("calls = %v, want none", got)
	}

	session.unseal()
	if err := session.SendCue("(say something)"); err != nil {
		t.Errorf("an unsealed session refused a cue: %v", err)
	}
	// The turn muted while the seal held stays muted, so a late final of it is
	// still left out of the transcript; the next one plays.
	if !session.isMutedTurn(1) {
		t.Error("a turn muted by the seal counts as heard once the seal was lifted")
	}
	model.events <- started()
	model.events <- oneFrame()
	model.events <- ended()
	awaitBridgeEvent(t, session, EventTypeTurnDone)
	if session.isMutedTurn(2) || len(leg.sentFrames()) != 1 {
		t.Errorf("muted %v, %d frames: want the turn after the lift heard", session.isMutedTurn(2), len(leg.sentFrames()))
	}
}

// A seal over a later turn that has already begun mutes it, and touches the
// leg's queue only if that turn has queued audio of its own: a turn that has
// queued nothing is fenced and what is queued ahead of it plays on; one that
// has queued audio is flushed, and the flush takes the queue ahead of it too.
func TestASealOverALaterTurnFlushesOnlyWhatThatTurnHasQueued(t *testing.T) {
	for _, tc := range []struct {
		name string
		// isQueued says the later turn queues a frame before the seal.
		isQueued bool
	}{
		{"it has queued nothing", false},
		{"it has queued audio", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session, leg, model := startBridge(t, provider.OpenAIProfile())
			awaitBridgeEvent(t, session, EventTypeReady)

			leg.holdFrames(5) // turn 1's tail is still queued for the caller
			model.events <- started()
			model.events <- oneFrame()
			model.events <- ended()
			awaitBridgeEvent(t, session, EventTypeTurnDone)
			model.events <- started()
			want := 1
			if tc.isQueued {
				model.events <- oneFrame()
				want = 2
			}
			waitFor(t, "the later turn to begin", func() bool {
				return session.currentTurn() == 2 && len(leg.sentFrames()) == want
			})
			cleared := leg.clears()

			session.sealAfter(1)

			if !session.isMutedTurn(2) {
				t.Error("the later turn is not muted")
			}
			if isFlushed := leg.clears() > cleared; isFlushed != tc.isQueued {
				t.Errorf("flushed = %v, want %v", isFlushed, tc.isQueued)
			}
			model.events <- oneFrame()
			model.events <- ended()
			awaitBridgeEvent(t, session, EventTypeTurnDone)
			if got := len(leg.sentFrames()); got != want {
				t.Errorf("%d frames reached the leg, want %d: nothing of the later turn after the seal", got, want)
			}
		})
	}
}

// slowCheckFlow moves into a closing phase with no line of its own on the
// result of a backend lookup, which a test can hold up.
const slowCheckFlow = `{
	"id": "silent-slow-check",
	"specVersion": "v2",
	"initialNode": "offer",
	"global": {"persona": "You call customers."},
	"tools": {
		"check_line": {
			"description": "Check the line.",
			"parameters": {"type": "object", "properties": {}},
			"http": {"path": "/check", "successWhen": {"path": "retCode", "equals": "000000"}}
		}
	},
	"nodes": {
		"offer": {"instruction": "Make the offer.", "tools": ["check_line"],
			"transitions": [{"on": "TOOL_RESULT", "tool": "check_line", "target": "machine_end"}]},
		"machine_end": {"instruction": "Say nothing and call no tool.", "tools": [], "isTerminal": true}
	}
}`

// The move is decided only when a slow tool returns, and by then the provider
// has started a turn of its own (it answered the caller). That turn, having
// queued nothing, is fenced: the tail of the response that made the call plays
// on, and the call ends once it has played.
func TestATurnBegunWhileTheMovingToolRanIsFencedAndTheTailPlays(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		<-release
		_ = json.NewEncoder(w).Encode(map[string]any{"retCode": "000000"})
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	h := newSilentHarnessWith(t, provider.OpenAIProfile(), true, slowCheckFlow, server.URL, time.Minute)

	h.leg.holdFrames(3) // the response's tail is still queued throughout
	h.send(started(), oneFrame(), callOf("check_line", `{}`), ended(), started())
	waitFor(t, "the provider's own turn to begin", func() bool { return h.session.currentTurn() == 2 })
	cleared := h.leg.clears()
	close(release)

	waitFor(t, "the result", func() bool { return len(h.quiet.quietResults()) == 1 })
	h.awaitLog(t, h.sessionLogs, "it had queued nothing, and what was queued before it plays on")
	if !h.session.isMutedTurn(2) {
		t.Error("the turn begun while the tool ran is not muted")
	}
	if h.leg.clears() != cleared {
		t.Error("the queue was flushed: the tail of the response that made the call was cut")
	}
	h.send(oneFrame(), ended())
	waitFor(t, "the watch to start", h.isWatched)
	h.stillUp(t, "the call ended before the tail had played")

	h.leg.holdFrames(0)
	waitFor(t, "the call to end", h.isCallEnded)
	if n := len(h.leg.sentFrames()); n != 1 {
		t.Errorf("%d frames reached the leg, want the response's 1 alone", n)
	}
}

// An engine move seals after the turn of the event it was decided on, so a
// turn that began before drive handled that event is fenced too: here the
// crossing reply's PLAYBACK_DONE reaches the wall after the next turn began.
func TestAnEngineMoveFencesATurnThatBeganBeforeItsEventWasHandled(t *testing.T) {
	o, session, model, engine, runtime, actions, log, sw := wallHarness(t, false)
	actions.graceCap = time.Minute
	wall := turnsWithoutToolWatch{toolCallTurn: -1}

	model.events <- started()
	model.events <- oneFrame()
	model.events <- ended()
	awaitBridgeEvent(t, session, EventTypeTurnDone)
	for range 3 {
		replyInTurn(runtime, &wall, 1) // turn 1 crosses the wall
	}
	model.events <- started()
	waitFor(t, "the next turn to begin", func() bool { return session.currentTurn() == 2 })

	o.handlePlaybackDone(1, true, &wall, session, runtime, actions, log)

	if !engine.IsTerminal() {
		t.Fatal("the wall did not close the call")
	}
	if !session.isMutedTurn(2) {
		t.Error("the turn that began before the playback was handled is not muted")
	}
	waitFor(t, "the call to end", session.isClosed)
	if got := sw.variable("aicc_bot_finished"); got != "FLOW_END" {
		t.Errorf("aicc_bot_finished = %q, want FLOW_END", got)
	}
}

// A NO_INPUT names the last turn before the silence, which an engine move on
// it seals after.
func TestDeadAirNamesTheTurnItFollows(t *testing.T) {
	session, _, model := startBridgeWith(t, provider.OpenAIProfile(),
		Config{BargeGuard: -1, NoInput: 50 * time.Millisecond})
	awaitBridgeEvent(t, session, EventTypeReady)

	model.events <- started()
	model.events <- oneFrame()
	model.events <- ended()
	if got := awaitBridgeEvent(t, session, EventTypeNoInput).Turn; got != 1 {
		t.Errorf("NO_INPUT turn = %d, want 1", got)
	}
}

// A silent ending whose queued audio never finishes playing is ended by the
// cap, which says so at WARN; the watch never runs it.
func TestASilentEndingThatNeverPlaysOutEndsAtTheCap(t *testing.T) {
	h := newSilentHarnessWith(t, provider.OpenAIProfile(), true, silentFlow, "", 100*time.Millisecond)

	h.leg.holdFrames(5) // never drains
	h.send(started(), oneFrame(), callOf("report_machine", reportMachine), ended())
	waitFor(t, "the watch to start", h.isWatched)
	// The cap is moved out to what is queued plus the drain margin.
	h.awaitCallEnded(t, lineDrainMargin+time.Second)
	logs := h.logs.String()
	if !strings.Contains(logs, "running an armed action at the cap; the audio queued before the call's "+
		"silent ending had not finished playing") || !strings.Contains(logs, "level=WARN") {
		t.Errorf("the cap did not say it ended a silent ending:\n%s", logs)
	}
	if strings.Contains(logs, silentEndingLog) {
		t.Errorf("the watch ran an ending whose audio never played out:\n%s", logs)
	}
	if h.sw.indexOf("set chan-9 aicc_bot_finished=FLOW_END") < 0 {
		t.Errorf("no FLOW_END mark: %v", h.sw.recorded())
	}
}

func (h *silentHarness) awaitCallEnded(t *testing.T, within time.Duration) {
	t.Helper()
	select {
	case <-h.session.done:
	case <-time.After(within):
		t.Fatal("the call did not end")
	}
}
