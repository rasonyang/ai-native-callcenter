// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/config"
	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/media"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

// #449: while a tool call is unanswered the wait is the bot's, not the
// caller's silence. The dead-air clock runs only while no call is owed an
// answer, and starts from zero when the last owed call is answered. No test
// here asserts an upper bound on real time.

const (
	toolWaitNoInput = 100 * time.Millisecond
	// toolHeld is how long a test holds a call unanswered: over three
	// timeouts, and not a multiple of one.
	toolHeld = 350 * time.Millisecond
)

// eachEngine is eachProfile and doubao, which it leaves out.
func eachEngine(t *testing.T, run func(t *testing.T, profile provider.Profile)) {
	t.Helper()
	eachProfile(t, run)
	t.Run("doubao", func(t *testing.T) { run(t, provider.DoubaoProfile()) })
}

type toolWaitRig struct {
	session *Session
	leg     *fakeLeg
	model   *quietModel
}

// startToolWaitRig is a session with a dead-air watch on a model that can
// answer a tool call quietly; wrap, when not nil, stands between the two.
func startToolWaitRig(t *testing.T, profile provider.Profile, noInput time.Duration,
	wrap func(*quietModel) provider.VoiceSession) *toolWaitRig {
	t.Helper()
	r := &toolWaitRig{}
	r.session, r.leg, _ = startBridgeModel(t, profile, Config{BargeGuard: -1, NoInput: noInput},
		func(m *fakeModel) provider.VoiceSession {
			r.model = &quietModel{fakeModel: m}
			if wrap != nil {
				return wrap(r.model)
			}
			return r.model
		})
	awaitBridgeEvent(t, r.session, EventTypeReady)
	return r
}

func audioDelta() provider.Event {
	return provider.Event{Type: provider.EventTypeAudioDelta, Audio: make([]byte, media.FrameSamples*2*5)}
}

func toolCall(id string) provider.Event {
	return provider.Event{Type: provider.EventTypeToolCall, ToolCallID: id, ToolName: "lookup", ToolArgs: `{}`}
}

// turn is one model response that says and calls what it is given.
func (r *toolWaitRig) turn(events ...provider.Event) {
	r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	for _, event := range events {
		r.model.events <- event
	}
	r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
}

// heard runs one response and waits until the caller has heard all of it,
// which is when its dead-air watch starts.
func (r *toolWaitRig) heard(t *testing.T, events ...provider.Event) {
	t.Helper()
	r.turn(events...)
	r.awaitWithoutDeadAir(t, EventTypePlaybackDone)
}

func (r *toolWaitRig) awaitWithoutDeadAir(t *testing.T, want EventType) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case event := <-r.session.Events():
			if event.Type == want {
				return
			}
			if event.Type == EventTypeNoInput {
				t.Fatalf("NO_INPUT while waiting for %s", want)
			}
		case <-deadline:
			t.Fatalf("no %s event arrived", want)
		}
	}
}

func (r *toolWaitRig) noDeadAir(t *testing.T, window time.Duration) {
	t.Helper()
	deadline := time.After(window)
	for {
		select {
		case event := <-r.session.Events():
			if event.Type == EventTypeNoInput {
				t.Fatal("NO_INPUT when no silence of the caller's was running")
			}
		case <-deadline:
			return
		}
	}
}

// answerThenOneDeadAir answers id, whose result's turn is then heard, followed
// by a silent caller: one NO_INPUT, and no second. The turn has begun before
// the answer is given, so that however long the test takes to send it is not
// counted as the caller's silence.
func (r *toolWaitRig) answerThenOneDeadAir(t *testing.T, id string) {
	t.Helper()
	before := r.session.currentTurn()
	r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	waitFor(t, "the result's turn to begin", func() bool { return r.session.currentTurn() > before })
	r.answer(t, id)
	r.model.events <- audioDelta()
	r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
	r.awaitWithoutDeadAir(t, EventTypePlaybackDone)
	awaitBridgeEvent(t, r.session, EventTypeNoInput)
	r.noDeadAir(t, toolHeld)
}

// deadAirAFullTimeoutAfter waits for the one NO_INPUT and checks it came no
// sooner than a whole timeout after answered.
func (r *toolWaitRig) deadAirAFullTimeoutAfter(t *testing.T, answered time.Time, timeout time.Duration) {
	t.Helper()
	awaitBridgeEvent(t, r.session, EventTypeNoInput)
	if waited := time.Since(answered); waited < timeout {
		t.Errorf("NO_INPUT %v after the answer, want a full %v", waited, timeout)
	}
	r.noDeadAir(t, toolHeld)
}

func (r *toolWaitRig) answer(t *testing.T, id string) {
	t.Helper()
	if err := r.session.AnswerTool(id, `{"ok":true}`); err != nil {
		t.Fatal(err)
	}
}

func TestNoDeadAirWhileAToolCallIsUnanswered(t *testing.T) {
	for _, tc := range []struct {
		name string
		turn []provider.Event
	}{
		{"a tool-call turn with no audio", []provider.Event{toolCall("call-1")}},
		{"filler in the tool-call turn", []provider.Event{audioDelta(), toolCall("call-1")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachEngine(t, func(t *testing.T, profile provider.Profile) {
				r := startToolWaitRig(t, profile, toolWaitNoInput, nil)
				r.heard(t, tc.turn...)
				r.noDeadAir(t, toolHeld)
				r.answerThenOneDeadAir(t, "call-1")
			})
		})
	}
}

func TestNoDeadAirUntilEveryCallOfAResponseIsAnswered(t *testing.T) {
	eachEngine(t, func(t *testing.T, profile provider.Profile) {
		r := startToolWaitRig(t, profile, toolWaitNoInput, nil)
		r.turn(toolCall("call-1"), toolCall("call-2"))
		r.awaitWithoutDeadAir(t, EventTypeTurnDone)
		r.answer(t, "call-1")
		r.awaitWithoutDeadAir(t, EventTypePlaybackDone)
		r.noDeadAir(t, toolHeld)
		r.answerThenOneDeadAir(t, "call-2")
	})
}

// The wait line is a turn of its own and arms the watch from its own end.
func TestNoDeadAirAfterTheWaitLineWhileTheCallIsOwed(t *testing.T) {
	eachEngine(t, func(t *testing.T, profile provider.Profile) {
		r := startToolWaitRig(t, profile, toolWaitNoInput, nil)
		r.heard(t, toolCall("call-1"))
		if err := r.session.SpeakAside("One moment."); err != nil {
			t.Fatal(err)
		}
		r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted, IsSpokenLine: true}
		r.model.events <- audioDelta()
		r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
		r.awaitWithoutDeadAir(t, EventTypePlaybackDone)
		r.noDeadAir(t, toolHeld)
		r.answerThenOneDeadAir(t, "call-1")
	})
}

// An answer that asks for no turn, and one whose turn never comes: nothing
// else would watch the caller, so the silence is reported a timeout later.
func TestTheSilenceAfterAnAnswerWithNoTurnIsReportedAFullTimeoutLater(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer func(s *Session, id, output string) error
	}{
		{"a quiet answer", (*Session).AnswerToolQuietly},
		{"an answer the provider makes no turn for", (*Session).AnswerTool},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachEngine(t, func(t *testing.T, profile provider.Profile) {
				r := startToolWaitRig(t, profile, toolWaitNoInput, nil)
				r.heard(t, toolCall("call-1"))
				r.noDeadAir(t, toolHeld)
				answered := time.Now()
				if err := tc.answer(r.session, "call-1", `{"ok":true}`); err != nil {
					t.Fatal(err)
				}
				r.deadAirAFullTimeoutAfter(t, answered, toolWaitNoInput)
			})
		})
	}
}

// refusingModel fails every send of a tool result.
type refusingModel struct{ *quietModel }

var errRefusedSend = errors.New("the provider refused the send")

func (refusingModel) SendToolResult(string, string) error        { return errRefusedSend }
func (refusingModel) SendToolResultQuietly(string, string) error { return errRefusedSend }

// Nothing would ever answer the call again, so a failed send ends the wait.
func TestAFailedSendOfAToolResultBringsTheWatchBack(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer func(s *Session, id, output string) error
	}{
		{"asking for a turn", (*Session).AnswerTool},
		{"quietly", (*Session).AnswerToolQuietly},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachEngine(t, func(t *testing.T, profile provider.Profile) {
				r := startToolWaitRig(t, profile, toolWaitNoInput,
					func(m *quietModel) provider.VoiceSession { return refusingModel{m} })
				r.heard(t, toolCall("call-1"))
				r.noDeadAir(t, toolHeld)
				answered := time.Now()
				if err := tc.answer(r.session, "call-1", `{"ok":true}`); !errors.Is(err, errRefusedSend) {
					t.Fatalf("answer = %v, want the send's failure", err)
				}
				r.deadAirAFullTimeoutAfter(t, answered, toolWaitNoInput)
			})
		})
	}
}

// A control: this passes without #449 too. Speech makes the watch stale, and
// answering the tool does not revive it.
func TestACallerWhoSpeaksDuringAToolIsNotReportedSilent(t *testing.T) {
	eachEngine(t, func(t *testing.T, profile provider.Profile) {
		r := startToolWaitRig(t, profile, toolWaitNoInput, nil)
		r.heard(t, toolCall("call-1"))
		r.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: "item-1"}
		r.model.events <- provider.Event{Type: provider.EventTypeSpeechStopped, ItemID: "item-1"}
		r.awaitWithoutDeadAir(t, EventTypeCallerSpeech)
		r.noDeadAir(t, toolHeld)
		r.answer(t, "call-1")
		r.noDeadAir(t, toolHeld)
	})
}

func TestAQuickToolRestartsTheDeadAirClockAtItsAnswer(t *testing.T) {
	const timeout = 400 * time.Millisecond
	eachEngine(t, func(t *testing.T, profile provider.Profile) {
		r := startToolWaitRig(t, profile, timeout, nil)
		r.heard(t, toolCall("call-1"))
		r.noDeadAir(t, timeout/2)
		answered := time.Now()
		r.answer(t, "call-1")
		r.deadAirAFullTimeoutAfter(t, answered, timeout)
	})
}

// A provider can finish a call after its response was given up. Its answer may
// wait for a turn that only the dead-air watch brings, so it is not waited for.
func TestACallFinishedAfterItsResponseEndedDoesNotStopTheWatch(t *testing.T) {
	eachEngine(t, func(t *testing.T, profile provider.Profile) {
		r := startToolWaitRig(t, profile, toolWaitNoInput, nil)
		// Audio still on its way, so the watch starts after the call is in.
		r.leg.holdFrames(5)
		r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
		r.model.events <- audioDelta()
		r.model.events <- provider.Event{Type: provider.EventTypeResponseDone, IsAbandoned: true}
		r.model.events <- toolCall("call-late")
		r.awaitWithoutDeadAir(t, EventTypeToolCall)
		r.leg.holdFrames(0)
		awaitBridgeEvent(t, r.session, EventTypeNoInput)
	})
}

// An opening's call is held for its own response's end (#733). A response
// replaced before it ended is never reported under its own number, so the call
// is refused only at the next turn's end (#998), and the dead-air watch does
// not wait for it meanwhile: the silence after the turn that replaced it is
// reported.
func TestAReplacedOpeningsCallDoesNotStopTheWatch(t *testing.T) {
	r := newUnplayedOpeningRig(t, unplayedOpeningCall{isNotCallerFirst: true, isQuiet: true,
		noInput: config.MinBotNoInputTimeout})
	r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	r.model.events <- provider.Event{Type: provider.EventTypeToolCall,
		ToolCallID: "fc_1", ToolName: flow.ToolRecordLead, ToolArgs: noInterestArgs}
	// The next response starts before the first one's cancellation arrives.
	r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	r.model.events <- provider.Event{Type: provider.EventTypeInterrupted,
		InterruptedBy: provider.InterruptReasonSpeech}
	r.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: r.opening, IsFinal: true}
	r.model.events <- audioDelta()
	r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}

	// The flow's NO_INPUT rule says its goodbye.
	waitLong(t, "the goodbye", func() bool { return slices.Contains(r.model.spokenLines(), r.goodbye) })
}

// Only a call nothing will answer stops being waited for.
func TestACallStillToBeAnsweredOutlivesALaterTurn(t *testing.T) {
	started := provider.Event{Type: provider.EventTypeResponseStarted}
	done := provider.Event{Type: provider.EventTypeResponseDone}
	for _, tc := range []struct {
		name, opening string
		isHeld        bool
		after         []provider.Event
	}{
		{"held for a response that ended", "Hello, how can I help?", true,
			[]provider.Event{done, started, audioDelta(), done}},
		{"running while its response is replaced", "", false,
			[]provider.Event{started, {Type: provider.EventTypeInterrupted,
				InterruptedBy: provider.InterruptReasonSpeech}, audioDelta(), done}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachEngine(t, func(t *testing.T, profile provider.Profile) {
				r := startToolWaitRig(t, profile, toolWaitNoInput, nil)
				r.session.cfg.Session.OpeningText = tc.opening
				r.model.events <- started
				r.model.events <- toolCall("call-1")
				if call := awaitBridgeEvent(t, r.session, EventTypeToolCall); call.isOpeningCall != tc.isHeld {
					t.Fatalf("isOpeningCall = %v, want %v", call.isOpeningCall, tc.isHeld)
				}
				for _, event := range tc.after {
					r.model.events <- event
				}
				r.awaitWithoutDeadAir(t, EventTypePlaybackDone)
				r.noDeadAir(t, toolHeld)
				r.answerThenOneDeadAir(t, "call-1")
			})
		})
	}
}

//
// Through the orchestrator: an HTTP tool slower than the dead-air watch, on a
// profile with no wait line in front of it (doubao).
//

const (
	slowToolNoInput = time.Second
	slowToolTakes   = 1200 * time.Millisecond
)

// atResult is the call as it stood when the model was given the tool's result.
type atResult struct {
	deadAirLines, noInputCount int
	node                       string
}

// startSlowToolCall runs a call on flowJSON whose search_kb takes
// slowToolTakes, has the model call it, and returns once the result is sent.
func startSlowToolCall(t *testing.T, flowJSON string) (*claimsHarness, *syncBuffer, atResult) {
	t.Helper()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		select {
		case <-time.After(slowToolTakes):
		case <-req.Context().Done():
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"retCode": "000000", "data": map[string]any{"answer": "Refunds take seven days."}})
	}))
	t.Cleanup(backend.Close)

	logs := &syncBuffer{}
	h := newClaimsHarnessModel(t, provider.DoubaoProfile(), flowJSON, "en", backend.URL,
		Config{BargeGuard: -1, NoInput: slowToolNoInput, Logger: slog.New(slog.NewTextHandler(logs, nil))},
		nil, nil)
	results := make(chan atResult, 1)
	h.model.mu.Lock()
	// On the drive goroutine, which owns the engine.
	h.model.onToolResult = func() {
		engine := h.runtime.Engine()
		results <- atResult{deadAirLines: logs.count(`msg="dead air"`),
			noInputCount: noInputCount(t, engine), node: engine.NodeID()}
	}
	h.model.mu.Unlock()

	h.turn("", "search_kb", `{"q":"refund"}`)
	select {
	case got := <-results:
		return h, logs, got
	case <-time.After(5 * time.Second):
		t.Fatal("the tool was never answered")
		return nil, nil, atResult{}
	}
}

func TestASlowHTTPToolGetsNoSilentCallerCue(t *testing.T) {
	h, logs, got := startSlowToolCall(t, waitLineFlow(""))
	if got.deadAirLines != 0 || got.noInputCount != 0 {
		t.Errorf("at the result: %d `dead air` lines and noInput.count %d, want none",
			got.deadAirLines, got.noInputCount)
	}

	// The result's turn, then a caller who says nothing.
	replied := time.Now()
	h.turn("Refunds take seven days.", "", "")
	waitFor(t, "the silent-caller cue", func() bool { return len(h.model.recordedUserText()) > 0 })
	if waited := time.Since(replied); waited < slowToolNoInput {
		t.Errorf("the cue came %v after the reply, want a full %v", waited, slowToolNoInput)
	}
	time.Sleep(200 * time.Millisecond)

	if texts := h.model.recordedUserText(); len(texts) != 1 || !strings.Contains(texts[0], silentCueMarker) {
		t.Errorf("cues = %q, want one silent-caller cue", texts)
	}
	if n := noInputCount(t, h.runtime.Engine()); n != 1 {
		t.Errorf("noInput.count = %d, want 1", n)
	}
	if n := logs.count(`msg="dead air"`); n != 1 {
		t.Errorf("%d `dead air` lines, want 1", n)
	}
	if results := h.model.recordedToolResults(); len(results) != 1 {
		t.Errorf("%d tool results, want 1", len(results))
	}
}

func TestANoInputRuleDoesNotMoveTheCallDuringASlowTool(t *testing.T) {
	flowJSON := strings.Replace(waitLineFlow(""), `"transitions": [`, `"transitions": [
		{"on": "NO_INPUT", "condition": {"slot": "noInput.count", "op": "GTE", "value": 1}, "target": "closed"},`, 1)
	h, _, got := startSlowToolCall(t, flowJSON)
	if got.node != "help" || got.noInputCount != 0 {
		t.Errorf("at the result: node %q and noInput.count %d, want help and 0", got.node, got.noInputCount)
	}

	replied := time.Now()
	h.turn("Refunds take seven days.", "", "")
	waitFor(t, "the closing line", func() bool { return len(h.model.spokenLines()) > 0 })
	if waited := time.Since(replied); waited < slowToolNoInput {
		t.Errorf("the rule moved the call %v after the reply, want a full %v", waited, slowToolNoInput)
	}
}
