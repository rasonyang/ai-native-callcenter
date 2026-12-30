// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// startingCall is a call whose bot leg answered and whose session had not
// started when the caller's leg ended with cause. The flow is in no stamp.
func startingCall(callType events.CallType, cause string) writtenCall {
	return writtenCall{
		callType: callType,
		legs: []cdrEventLeg{
			{channelID: "caller", number: "13800138000", createdAt: at(0)},
			{channelID: "bot", number: "95001", isBotLeg: true, createdAt: atMs(500)},
		},
		bot: BotShare{DID: "95001"},
		events: []SwitchEvent{
			answerAt("caller", atMs(400)),
			answerAt("bot", atMs(1500)),
			bridgeAt("caller", "bot", atMs(1500)),
			hangupAt("caller", cause, atMs(2200)),
			hangupAt("bot", "NORMAL_CLEARING", atMs(2210)),
		},
	}
}

// checkStartRow holds what the row of a startingCall says, whatever ended it.
func checkStartRow(t *testing.T, got eventRead, cause string, flowID uuid.UUID) {
	t.Helper()
	row := got.row
	if !got.hasRow || row.Status != store.CDRStatusAnswered || row.HangupCause != cause {
		t.Errorf("row = %s, hangupCause %s (there: %v), want ANSWERED and %s", row.Status, row.HangupCause, got.hasRow, cause)
	}
	if len(row.Legs) != 1 || row.Legs[0].Kind != "BOT" {
		t.Errorf("legs = %+v, want the BOT hop", row.Legs)
	}
	if row.FlowID == nil || *row.FlowID != flowID {
		t.Errorf("flowId = %v, want the number's %s", row.FlowID, flowID)
	}
	if reason, isThere := row.UserData["botReason"]; isThere {
		t.Errorf("userData.botReason = %v, want none", reason)
	}
}

// The row of a caller who left while the bot was starting has the cause of the
// caller's leg (#1181), whether the bot said so before the call ended or is
// still to say it.
func TestTheRowOfACallerWhoLeftWhileTheBotWasStarting(t *testing.T) {
	t.Parallel()
	for _, callType := range []events.CallType{events.CallTypeInbound, events.CallTypeOutbound} {
		for _, cause := range []string{"NORMAL_CLEARING", "MEDIA_TIMEOUT"} {
			for _, isToldFirst := range []bool{true, false} {
				rig, asked, _ := boundRig(t)
				flowID, callID := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
				rig.assembler.queues = &flowsByDID{flows: map[string]*uuid.UUID{"95001": &flowID}}
				call := startingCall(callType, cause)
				ended := rig.registry.BotSessionRuns(callID)
				if isToldFirst {
					last := len(call.events) - 2
					hangups := call.events[last:]
					call.events = call.events[:last]
					rig.finishAs(t, callID, call)
					rig.registry.CallerLeft(callID)
					ended()
					rig.play(t, hangups...)
				} else {
					rig.finishAs(t, callID, call)
					awaitAsked(t, asked)
					rig.noEvent(t, "before the bot had said what it knows")
					if len(rig.ledger.entered) != 0 {
						t.Error("the row was written before the bot had said what it knows")
					}
					rig.registry.CallerLeft(callID)
					ended()
				}
				checkStartRow(t, rig.event(t), cause, flowID)
				rig.noSecond(t)
				if n := len(rig.ledger.entered); n != 1 {
					t.Errorf("%d rows were written, want one", n)
				}
				waitFor(t, func() bool { return !rig.registry.hasCallerLeft(callID) })
			}
		}
	}
}

// A bot that never says anything holds the row back for the one bound and no
// longer, and the row is that of a failed start. What it says afterwards writes
// no second row and is not kept.
func TestTheRowDoesNotWaitForeverForTheBotToSayWhoEndedTheCall(t *testing.T) {
	t.Parallel()
	rig, asked, out := boundRig(t)
	flowID, callID := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	rig.assembler.queues = &flowsByDID{flows: map[string]*uuid.UUID{"95001": &flowID}}
	ended := rig.registry.BotSessionRuns(callID)
	rig.finishAs(t, callID, startingCall(events.CallTypeInbound, "NORMAL_CLEARING"))
	if d := awaitAsked(t, asked); d != botRowWait {
		t.Errorf("the wait is bounded by %s, want %s", d, botRowWait)
	}
	// One tick: a second wait would find no more of them.
	out <- time.Time{}
	checkStartRow(t, rig.event(t), BotStartFailed, flowID)
	waitFor(t, func() bool { return !rig.registry.IsLive(callID) })
	rig.registry.CallerLeft(callID)
	ended()
	rig.noSecond(t)
	if n := len(rig.ledger.entered); n != 1 {
		t.Errorf("%d rows were written, want one", n)
	}
	if rig.registry.hasCallerLeft(callID) {
		t.Error("what was said after the row was written is still held")
	}
}

// Control: with no bot session on the call (an ACK that never arrived, a number
// with no flow) nothing is waited for, and the start failed.
func TestABotThatHasNoSessionIsNotWaitedFor(t *testing.T) {
	t.Parallel()
	rig, asked, _ := boundRig(t)
	flowID := uuid.Must(uuid.NewV7())
	rig.assembler.queues = &flowsByDID{flows: map[string]*uuid.UUID{"95001": &flowID}}
	rig.finish(t, startingCall(events.CallTypeInbound, "NORMAL_CLEARING"))
	checkStartRow(t, rig.event(t), BotStartFailed, flowID)
	if len(asked) != 0 {
		t.Error("the row waited for a session that never was")
	}
}

// A call that goes without a CDR takes what was said of its caller with it.
func TestACallThatIsRetiredKeepsNothingOfItsCaller(t *testing.T) {
	t.Parallel()
	rig := newWrittenRig(t)
	callID := uuid.Must(uuid.NewV7())
	call := startingCall(events.CallTypeInbound, "NORMAL_CLEARING")
	call.events = slices.Clone(call.events[:3])
	rig.finishAs(t, callID, call)
	rig.registry.CallerLeft(callID)
	if !rig.registry.hasCallerLeft(callID) {
		t.Fatal("the registry did not take it for a live call")
	}
	rig.registry.Retire(callID)
	waitFor(t, func() bool { return !rig.registry.IsLive(callID) })
	if rig.registry.hasCallerLeft(callID) {
		t.Error("still held after the call was gone")
	}
}
