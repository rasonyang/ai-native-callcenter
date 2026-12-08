// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"slices"
	"strings"
	"testing"

	"github.com/rasonyang/ai-native-callcenter/internal/config"
	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/media"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// #733: the response that was to say the opening made a tool call and nothing
// else (live: qwen, record_lead with no interest, no audio, no words). The
// callee heard nothing, the lead was written before anyone had spoken, and the
// opening was never said. A call the opening's own response makes before any
// of it is audible is not run when the response ends with nothing audible: it
// is refused without asking for a turn, and the opening is said.

// openingCallNotRun is the line that says one of the opening's own calls was
// not run.
const openingCallNotRun = "the opening's own tool call is not run: nothing of the opening was heard"

// openingCallsAnswered is the line that says their refusals went out.
const openingCallsAnswered = "the opening's own tool calls are answered with a refusal"

// noInterestArgs is record_lead with no interest, as the live call's opening
// made it.
const noInterestArgs = `{"intent":"NONE","notes":"尚未通话。"}`

// toolOnlyResponse is a response with one tool call in it and nothing else:
// no audio, no words. isSpokenLine says it answers a line asked for (the
// replay).
func (r *unplayedOpeningRig) toolOnlyResponse(isSpokenLine bool, id, tool, args string) {
	r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted, IsSpokenLine: isSpokenLine}
	r.model.events <- provider.Event{Type: provider.EventTypeToolCall, ToolCallID: id, ToolName: tool, ToolArgs: args}
	r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
}

// saysTheOpening is a response that says the opening's words and plays them,
// its words ahead of its audio as qwen sends them. call, when not nil, is a
// tool call the response makes before its words (isCallFirst) or after its
// audio.
func (r *unplayedOpeningRig) saysTheOpening(isSpokenLine bool, call *provider.Event, isCallFirst bool) {
	frameBytes := 2 * media.RateProviderOut / 50
	r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted, IsSpokenLine: isSpokenLine}
	if call != nil && isCallFirst {
		r.model.events <- *call
	}
	r.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: r.opening}
	r.model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: toneBytes(25 * frameBytes)}
	if call != nil && !isCallFirst {
		r.model.events <- *call
	}
	r.model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: r.opening, IsFinal: true}
	r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
}

// assertOpeningCallsRefused checks that the calls ids were each answered with
// the opening's refusal, without asking for a turn, in order, and that nothing
// was answered the ordinary way.
func (r *unplayedOpeningRig) assertOpeningCallsRefused(ids ...string) {
	r.t.Helper()
	got := r.quiet.quietResults()
	if len(got) != len(ids) {
		r.t.Fatalf("answered quietly %v, want the calls %v", got, ids)
	}
	for i, result := range got {
		if result.id != ids[i] || !strings.Contains(result.output, `"ok":"0"`) ||
			!strings.Contains(result.output, "还没有听到你说的任何话") {
			r.t.Errorf("answer %d = %s %s, want the opening's refusal of %s", i, result.id, result.output, ids[i])
		}
	}
	if got := r.model.recordedToolResults(); len(got) != 0 {
		r.t.Errorf("answered with a turn: %v", got)
	}
}

// notRunTurns are the turns of the lines that say an opening's call was not
// run, in order.
func (r *unplayedOpeningRig) notRunTurns() []float64 {
	var turns []float64
	for _, rec := range logRecords(r.t, r.logs) {
		if rec["msg"] == openingCallNotRun {
			turn, _ := rec["turn"].(float64)
			turns = append(turns, turn)
		}
	}
	return turns
}

// awaitToolRows waits for the transcript's tool rows to be want, each "KIND
// name", and returns the rows.
func (r *unplayedOpeningRig) awaitToolRows(want ...string) []store.TranscriptLine {
	r.t.Helper()
	var rows []store.TranscriptLine
	var got []string
	waitLong(r.t, "the transcript's tool rows", func() bool {
		rows, got = nil, nil
		for _, line := range r.transcripts.get(r.callID) {
			if line.Kind == store.TranscriptKindToolCall || line.Kind == store.TranscriptKindToolResult {
				rows = append(rows, line)
				got = append(got, line.Kind+" "+line.Content["name"].(string))
			}
		}
		return slices.Equal(got, want)
	})
	return rows
}

// assertNoLead fails when the attempt has a lead.
func (r *unplayedOpeningRig) assertNoLead() {
	r.t.Helper()
	if got := r.leads.intents(); len(got) != 0 {
		r.t.Errorf("leads written = %v, want none", got)
	}
}

// The issue's call: a campaign call that listens first, whose opening response
// is one record_lead call and nothing else. The call is not run; its refusal
// is not sent while the call listens; once the grace ends it goes out quietly,
// then the opening is asked for, and it plays with nothing more from the
// callee.
func TestAnOpeningThatIsOnlyAToolCallIsSaidWhenTheGraceEnds(t *testing.T) {
	r := newUnplayedOpeningRig(t, unplayedOpeningCall{isQuiet: true, noInput: -1})
	if !r.session.cfg.IsCallerFirst {
		t.Fatal("the campaign call does not listen first")
	}
	r.toolOnlyResponse(false, "fc_1", flow.ToolRecordLead, noInterestArgs)
	waitLong(t, "the pump to hold the opening", func() bool { return len(r.model.events) == 0 })
	r.play(scenario(slots('n', 800), slots('v', 400), slots('n', 300)))
	r.awaitLine(openingCallNotRun)
	r.awaitLine(unplayedOpeningOwed)
	r.play(slots('n', 780))
	if r.record("caller-first grace ended") != nil {
		t.Fatal("the grace ended before 800 ms")
	}
	r.assertNothingSentYet("in the grace")
	r.assertNoLead()

	r.play("n")
	r.awaitReplay()
	if got := r.model.recordedCalls(); !slices.Equal(got, []string{"SendToolResultQuietly", "SpeakText"}) {
		t.Errorf("the model was asked %v, want the refusal quietly, then the opening", got)
	}
	r.assertOpeningCallsRefused("fc_1")
	if r.lineAt("caller-first grace ended") > r.lineAt(openingCallsAnswered) {
		t.Error("the refusal was sent before the grace ended")
	}
	if got := r.refusals(); len(got) != 0 {
		t.Errorf("the replay was refused for %v", got)
	}
	if got := r.notRunTurns(); !slices.Equal(got, []float64{1}) {
		t.Errorf("lines saying the opening's call was not run, by turn: %v, want one for turn 1", got)
	}
	rec := r.record(openingCallNotRun)
	if rec["tool"] != flow.ToolRecordLead || rec["args"] != nil || rec["toolArgs"] != nil {
		t.Errorf("the line = %v, want the tool's name and none of its arguments", rec)
	}
	if r.session.isOpeningHeard() {
		t.Error("the opening counts as heard before it has played")
	}

	// The opening plays: the call's first audio, the callee silent since.
	r.saysTheOpening(true, nil, false)
	waitLong(t, "the opening to be heard", r.session.isOpeningHeard)
	if got := r.model.spokenLines(); len(got) != 1 {
		t.Errorf("said %q, want the opening once", got)
	}
	rows := r.awaitToolRows("TOOL_CALL record_lead", "TOOL_RESULT record_lead")
	if out, _ := rows[1].Content["output"].(string); !strings.Contains(out, `"ok":"0"`) {
		t.Errorf("the TOOL_RESULT row = %v, want the refusal", rows[1].Content)
	}
	r.assertNoLead()
}

// Whichever comes first, drive judging the tool-only opening's end or the
// grace's end, the refusal goes once, then the opening once, never before the
// grace has ended, and nothing goes toward the provider while the call
// listens.
func TestAToolOnlyOpeningIsSaidOnceWhicheverComesFirstItsEndOrTheGracesEnd(t *testing.T) {
	r := newUnplayedOpeningRig(t, unplayedOpeningCall{isQuiet: true, noInput: -1})
	r.toolOnlyResponse(false, "fc_1", flow.ToolRecordLead, noInterestArgs)
	waitLong(t, "the pump to hold the opening", func() bool { return len(r.model.events) == 0 })
	// The greeting, then the whole grace, with no wait for drive between them.
	r.play(scenario(slots('n', 800), slots('v', 400), slots('n', 300), slots('n', 800)))
	r.awaitLine("caller-first grace ended")
	r.awaitReplay()
	settle()
	t.Logf("the opening's end was judged while the call listened: %v", r.record(unplayedOpeningOwed) != nil)
	if got := r.model.recordedCalls(); !slices.Equal(got, []string{"SendToolResultQuietly", "SpeakText"}) {
		t.Errorf("the model was asked %v, want the refusal quietly, then the opening", got)
	}
	r.assertOpeningCallsRefused("fc_1")
	if r.lineAt("caller-first grace ended") > r.lineAt(openingCallsAnswered) {
		t.Error("the refusal was sent before the grace ended")
	}
	if got := len(r.model.receivedAudio()); got != 0 {
		t.Errorf("the model was sent %d frames while the call listened", got)
	}
	if got := r.refusals(); len(got) != 0 {
		t.Errorf("the replay was refused for %v", got)
	}
	r.assertNoLead()
}

// The same opening on a call that does not listen first, or an inbound one,
// whatever the tool: nothing runs, and the refusal goes quietly at the
// opening's end, the opening right after it.
func TestAnOpeningThatIsOnlyAToolCallIsSaidAtItsEnd(t *testing.T) {
	for _, tc := range []struct {
		name       string
		call       unplayedOpeningCall
		tool, args string
	}{
		{"a campaign call on a flow that does not listen first",
			unplayedOpeningCall{isNotCallerFirst: true, isQuiet: true, noInput: -1},
			flow.ToolRecordLead, noInterestArgs},
		{"an inbound call, a hangup", unplayedOpeningCall{isInbound: true, isQuiet: true, noInput: -1},
			flow.ToolHangup, `{"reason":"FLOW_INSTRUCTED"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newUnplayedOpeningRig(t, tc.call)
			if r.session.cfg.IsCallerFirst {
				t.Fatal("the call listens first")
			}
			r.toolOnlyResponse(false, "fc_1", tc.tool, tc.args)
			r.awaitReplay()
			if got := r.model.recordedCalls(); !slices.Equal(got, []string{"SendToolResultQuietly", "SpeakText"}) {
				t.Errorf("the model was asked %v, want the refusal quietly, then the opening", got)
			}
			r.assertOpeningCallsRefused("fc_1")
			if r.record(unplayedOpeningOwed) != nil {
				t.Error("the opening was owed on a call that does not listen")
			}
			if r.actions.isArmed() || r.runtime.Engine().NodeID() != "talk" {
				t.Errorf("the call ran something: armed %v, in %q", r.actions.isArmed(), r.runtime.Engine().NodeID())
			}
			r.awaitToolRows("TOOL_CALL "+tc.tool, "TOOL_RESULT "+tc.tool)
			r.assertNoLead()
		})
	}
}

// A replay that is only a tool call too is not said again: its call is not run
// either, the refusal of the replay says why, and the dead-air watch takes
// over (the flow's NO_INPUT rule says its goodbye).
func TestAReplayThatIsOnlyAToolCallTooIsNotSaidAgain(t *testing.T) {
	r := newUnplayedOpeningRig(t, unplayedOpeningCall{isNotCallerFirst: true, isQuiet: true,
		noInput: config.MinBotNoInputTimeout})
	r.toolOnlyResponse(false, "fc_1", flow.ToolRecordLead, noInterestArgs)
	r.awaitReplay()
	r.toolOnlyResponse(true, "fc_2", flow.ToolRecordLead, noInterestArgs)
	waitLong(t, "the replay's refusal", func() bool { return len(r.refusals()) > 0 })
	if got := r.refusals(); !slices.Equal(got, []string{string(replayBudgetSpent)}) {
		t.Errorf("refusals = %v, want one for the spent budget", got)
	}
	waitLong(t, "the silence to be handled", func() bool { return len(r.model.spokenLines()) >= 2 })
	if got := r.model.spokenLines(); len(got) != 2 || got[0] != r.opening || got[1] != r.goodbye {
		t.Errorf("said %q, want the opening once and then the goodbye", got)
	}
	r.assertOpeningCallsRefused("fc_1", "fc_2")
	if got := r.notRunTurns(); !slices.Equal(got, []float64{1, 2}) {
		t.Errorf("lines saying an opening's call was not run, by turn: %v, want turns 1 and 2", got)
	}
	if n := r.session.openingReplayCount(); n != 1 {
		t.Errorf("the opening was said again %d times, want 1", n)
	}
	if r.session.isOpeningHeard() {
		t.Error("an opening that played nothing twice counts as heard")
	}
	r.assertNoLead()
}

// Where the opening cannot be said again, the opening's own call is still not
// run: it is refused quietly, and the line that refuses the replay says why.
func TestAnOpeningsOwnCallIsNotRunWhereTheOpeningCannotBeSaidAgain(t *testing.T) {
	for _, tc := range []struct {
		name   string
		moveOn func(r *unplayedOpeningRig)
		want   replayRefusal
	}{
		{"the flow left its entry phase", func(r *unplayedOpeningRig) {
			r.runtime.Engine().Spec().InitialNode = "finish"
		}, replayLeftEntryPhase},
		{"an ending is armed", func(r *unplayedOpeningRig) {
			r.actions.arm(r.t.Context(), func() {})
		}, replayEnding},
		{"the call was recognised as a call assistant", func(r *unplayedOpeningRig) {
			r.session.ct.mu.Lock()
			r.session.ct.assistantHit = &assistantHit{}
			r.session.ct.mu.Unlock()
		}, replayAssistantShape},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newUnplayedOpeningRig(t, unplayedOpeningCall{isNotCallerFirst: true, isQuiet: true, noInput: -1})
			tc.moveOn(r)
			r.toolOnlyResponse(false, "fc_1", flow.ToolRecordLead, noInterestArgs)
			waitLong(t, "the replay's refusal", func() bool { return len(r.refusals()) > 0 })
			if got := r.refusals(); !slices.Equal(got, []string{string(tc.want)}) {
				t.Errorf("refusals = %v, want one for %s", got, tc.want)
			}
			waitLong(t, "the refusal to be answered", func() bool { return len(r.quiet.quietResults()) > 0 })
			settle()
			r.assertOpeningCallsRefused("fc_1")
			if got := r.model.spokenLines(); len(got) != 0 {
				t.Errorf("said %q, want nothing", got)
			}
			if got := r.notRunTurns(); !slices.Equal(got, []float64{1}) {
				t.Errorf("lines saying the opening's call was not run, by turn: %v, want one for turn 1", got)
			}
			r.assertNoLead()
		})
	}
}

// A call outside a tool-only opening runs as before: one made in a later
// response, after the callee declined, and one the opening's own response made
// when the response was heard, before its words or after them.
func TestACallOutsideAToolOnlyOpeningRunsAsBefore(t *testing.T) {
	call := provider.Event{Type: provider.EventTypeToolCall, ToolCallID: "fc_1", ToolName: flow.ToolRecordLead,
		ToolArgs: noInterestArgs}
	for _, tc := range []struct {
		name     string
		run      func(r *unplayedOpeningRig)
		isWaited bool
	}{
		{"a later response, after the callee declined", func(r *unplayedOpeningRig) {
			r.saysTheOpening(false, nil, false)
			waitLong(r.t, "the opening to be heard", r.session.isOpeningHeard)
			r.model.events <- provider.Event{Type: provider.EventTypeSpeechStarted, ItemID: "u1"}
			r.model.events <- provider.Event{Type: provider.EventTypeSpeechStopped, ItemID: "u1"}
			r.model.events <- provider.Event{Type: provider.EventTypeInputTranscript, ItemID: "u1",
				Text: "不需要,谢谢。", IsFinal: true}
			r.model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
			r.model.events <- call
			r.model.events <- provider.Event{Type: provider.EventTypeResponseDone}
		}, false},
		{"the opening's response, its call before its words", func(r *unplayedOpeningRig) {
			r.saysTheOpening(false, &call, true)
		}, true},
		{"the opening's response, its call after its audio", func(r *unplayedOpeningRig) {
			r.saysTheOpening(false, &call, false)
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newUnplayedOpeningRig(t, unplayedOpeningCall{isNotCallerFirst: true, isQuiet: true, noInput: -1})
			tc.run(r)
			// The call's answer goes after its lead is written.
			waitLong(t, "the call's answer", func() bool { return len(r.model.recordedToolResults()) > 0 })
			if got := r.leads.intents(); !slices.Equal(got, []string{"NONE"}) {
				t.Errorf("leads written = %v, want NONE", got)
			}
			if r.record(openingCallNotRun) != nil {
				t.Error("the call was refused as the opening's own")
			}
			if isWaited := r.record("the opening's own response made a tool call before anything of it was heard; "+
				"it waits for the response's end") != nil; isWaited != tc.isWaited {
				t.Errorf("the call waited for the response's end: %v, want %v", isWaited, tc.isWaited)
			}
			settle()
			if got := r.model.spokenLines(); len(got) != 0 {
				t.Errorf("said %q, want nothing said again", got)
			}
			if got := r.quiet.quietResults(); len(got) != 0 {
				t.Errorf("answered quietly %v, want the call's own result", got)
			}
			if got := r.model.recordedToolResults(); len(got) != 1 || !strings.Contains(got[0].output, `"ok":"1"`) {
				t.Errorf("answers = %v, want the call's own", got)
			}
		})
	}
}

// An opening the tool-talk gate drops (its words only tool talk) on a call that
// listens first is said once the call stops listening, never inside the grace
// (Session.sayDroppedOpeningAgain asked for it from the session's own goroutine,
// which releases the held opening inside the grace); a call it made is not run
// and its refusal goes first.
func TestADroppedOpeningOnACallThatListensFirstIsSaidWhenTheGraceEnds(t *testing.T) {
	for _, tc := range []struct {
		name     string
		withCall bool
	}{
		{"words only", false},
		{"words and a tool call", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newUnplayedOpeningRig(t, unplayedOpeningCall{isQuiet: true, noInput: -1})
			talk := talkTurn([]string{"工具调用"}, 4, 10)
			if tc.withCall {
				done := talk[len(talk)-1]
				talk = append(talk[:len(talk)-1], provider.Event{Type: provider.EventTypeToolCall,
					ToolCallID: "fc_1", ToolName: flow.ToolRecordLead, ToolArgs: noInterestArgs}, done)
			}
			for _, event := range talk {
				r.model.events <- event
			}
			waitLong(t, "the pump to hold the opening", func() bool { return len(r.model.events) == 0 })
			r.play(scenario(slots('n', 800), slots('v', 400), slots('n', 300)))
			r.awaitLine(unplayedOpeningOwed)
			if rec := r.record(unplayedOpeningOwed); rec["isDropped"] != true {
				t.Errorf("the owed line = %v, want the dropped opening's", rec)
			}
			r.play(slots('n', 780))
			r.assertNothingSentYet("in the grace")
			r.play("n")
			r.awaitReplay()
			if r.lineAt("caller-first grace ended") > r.lineAt("the opening was dropped as tool talk; saying it again") {
				t.Error("the opening was said again before the grace ended")
			}
			want := []string{"SpeakText"}
			if tc.withCall {
				want = []string{"SendToolResultQuietly", "SpeakText"}
				r.assertOpeningCallsRefused("fc_1")
			}
			if got := r.model.recordedCalls(); !slices.Equal(got, want) {
				t.Errorf("the model was asked %v, want %v", got, want)
			}
			r.assertNoLead()
		})
	}
}
