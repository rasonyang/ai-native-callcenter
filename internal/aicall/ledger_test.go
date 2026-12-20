// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"context"
	"io"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/obs"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/transcript"
)

type fakeLedger struct {
	mu        sync.Mutex
	cdrs      []store.CDR
	callbacks []store.Callback
}

func newFakeLedger() *fakeLedger { return &fakeLedger{} }

// rows is a copy of the rows written so far, safe to read while a call's
// goroutine is still writing.
func (f *fakeLedger) rows() []store.CDR {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.cdrs)
}

func (f *fakeLedger) InsertCDR(_ context.Context, cdr store.CDR) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cdrs = append(f.cdrs, cdr)
	return nil
}

func (f *fakeLedger) InsertCallback(_ context.Context, callID, queueID *uuid.UUID, phone, message, callerName string) (store.Callback, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cb := store.Callback{ID: uuid.Must(uuid.NewV7()), CallID: callID, QueueID: queueID,
		PhoneNumber: phone, Message: message, CallerName: callerName, Status: store.CallbackStatusOpen}
	f.callbacks = append(f.callbacks, cb)
	return cb, nil
}

func testFacts() *callFacts {
	flowID := uuid.Must(uuid.NewV7())
	return &callFacts{
		callType: callTypeInbound, language: "zh", fromNumber: "13800138000",
		did: "95012", flowID: &flowID, flowSlug: "novanet_support",
	}
}

// fakeTranscripts captures what the transcript actor writes, which is where
// the transcript lives now that the recorder posts rather than accumulates.
type fakeTranscripts struct {
	mu    sync.Mutex
	lines map[uuid.UUID][]store.TranscriptLine
}

func newFakeTranscripts() *fakeTranscripts {
	return &fakeTranscripts{lines: map[uuid.UUID][]store.TranscriptLine{}}
}

func (f *fakeTranscripts) InsertTranscriptLine(_ context.Context, callID uuid.UUID, line store.TranscriptLine) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	line.Content = maps.Clone(line.Content)
	f.lines[callID] = append(f.lines[callID], line)
	return nil
}

func (f *fakeTranscripts) MarkTranscriptHeard(_ context.Context, callID uuid.UUID, seq int, heard string, playedMs *int32) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.lines[callID] {
		if f.lines[callID][i].Seq == seq {
			f.lines[callID][i].Content["heard"] = heard
			delete(f.lines[callID][i].Content, "playedMs")
			if playedMs != nil {
				f.lines[callID][i].Content["playedMs"] = *playedMs
			}
		}
	}
	return nil
}

func (f *fakeTranscripts) get(callID uuid.UUID) []store.TranscriptLine {
	f.mu.Lock()
	defer f.mu.Unlock()
	lines := append([]store.TranscriptLine(nil), f.lines[callID]...)
	for i := range lines {
		lines[i].Content = maps.Clone(lines[i].Content)
	}
	return lines
}

// recorderWithTranscript builds a recorder over a real actor, so tests exercise
// the ordering the actor owns rather than a stand-in for it.
func recorderWithTranscript(t *testing.T, callID uuid.UUID, startedAt time.Time) (*callRecorder, *fakeTranscripts, func()) {
	t.Helper()
	lines := newFakeTranscripts()
	reg := transcript.NewRegistry(lines, nil, discard())
	actor := reg.For(callID, "INBOUND", startedAt)
	var once sync.Once
	flush := func() { once.Do(func() { reg.Close(callID) }) }
	t.Cleanup(flush)
	return newStartedRecorder(callID, startedAt, actor), lines, flush
}

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// A call the bot finished itself is contained, and the ledger says so.
func TestAHangupCallWritesAContainedCDRAndTheTranscript(t *testing.T) {
	ledger := newFakeLedger()
	callID := uuid.Must(uuid.NewV7())
	recorder, transcripts, flushTranscript := recorderWithTranscript(t, callID, time.Now().Add(-30*time.Second))

	recorder.say(store.SpeakerBot, "感谢致电 NovaNet")
	recorder.say(store.SpeakerCustomer, "帮我查个问题")
	recorder.toolCall("hangup", "{}")
	recorder.toolResult("hangup", `{"ok":"1"}`, "")
	recorder.markHangup()

	recorder.finish(ledger, testFacts(), discard())

	if len(ledger.cdrs) != 1 {
		t.Fatalf("wrote %d cdrs, want 1", len(ledger.cdrs))
	}
	// A bot call never claims a recording: only an ingested object (the
	// telephony path's MarkRecorded) sets the flag, whatever the DID intends.
	if ledger.cdrs[0].HasRecording {
		t.Error("the bot ledger wrote HasRecording = true; only a stored object may set it")
	}
	cdr := ledger.cdrs[0]
	if cdr.CallID != callID || cdr.CallType != "INBOUND" || cdr.Language != "zh" {
		t.Errorf("cdr identity = %+v", cdr)
	}
	if !cdr.IsContained {
		t.Error("a call the bot closed properly was not marked contained")
	}
	if cdr.Status != store.CDRStatusAnswered || cdr.HangupCause != "NORMAL_CLEARING" {
		t.Errorf("status=%s cause=%s", cdr.Status, cdr.HangupCause)
	}
	if cdr.BotSec < 29 || cdr.TotalSec < 29 {
		t.Errorf("durations botSec=%d totalSec=%d, want ~30", cdr.BotSec, cdr.TotalSec)
	}
	if len(cdr.Legs) != 1 || cdr.Legs[0].Kind != "BOT" || cdr.Legs[0].Label != "novanet_support" {
		t.Errorf("legs = %+v", cdr.Legs)
	}

	flushTranscript()
	entries := transcripts.get(callID)
	if len(entries) != 4 {
		t.Fatalf("transcript has %d entries, want 4", len(entries))
	}
	// Order is the conversation's own, and seq is dense from 1.
	for i, e := range entries {
		if e.Seq != i+1 {
			t.Errorf("entry %d has seq %d", i, e.Seq)
		}
	}
	if entries[0].Speaker != store.SpeakerBot || entries[0].Kind != store.TranscriptKindText {
		t.Errorf("first entry = %+v", entries[0])
	}
	if entries[2].Kind != store.TranscriptKindToolCall {
		t.Errorf("third entry kind = %s", entries[2].Kind)
	}
}

// A transferred call is not finished: the human path owns the one CDR, and the
// bot writes only what it alone saw — the transcript.
func TestATransferredCallStillWritesTheRowItKnows(t *testing.T) {
	ledger := newFakeLedger()
	callID := uuid.Must(uuid.NewV7())
	queueID := uuid.Must(uuid.NewV7())
	recorder, transcripts, flushTranscript := recorderWithTranscript(t, callID, time.Now())

	recorder.say(store.SpeakerCustomer, "转人工")
	recorder.markTransferred("", "")
	recorder.markHandedOver(queueID)

	recorder.finish(ledger, testFacts(), discard())

	if len(ledger.cdrs) != 1 {
		t.Fatalf("wrote %d cdrs for a call it handed away, want the one it knows about",
			len(ledger.cdrs))
	}
	cdr := ledger.cdrs[0]
	if cdr.QueueID == nil || *cdr.QueueID != queueID {
		t.Errorf("queueId = %v, want the queue the caller was handed to", cdr.QueueID)
	}
	if cdr.Status != store.CDRStatusAnswered {
		t.Errorf("status = %s, want ANSWERED — the bot did answer this call", cdr.Status)
	}
	if cdr.IsContained {
		t.Error("a call handed to a person was marked contained")
	}
	flushTranscript()
	if len(transcripts.get(callID)) != 1 {
		t.Error("the transcript was lost with the transfer")
	}
}

// A transfer the tool accepted but the switch was never told to make — the
// caller hung up during the closing line, or the model hung up over it — is
// not a queue call. Written with the queue, the row counted in the queue's
// figures as answered with no wait (fujiezee on #44; 01a0bc55 and 01a0bd1e
// on the dev stack).
func TestATransferNeverHandedOverNamesNoQueue(t *testing.T) {
	ledger := newFakeLedger()
	recorder := newStartedRecorder(uuid.Must(uuid.NewV7()), time.Now(), nil)

	recorder.markTransferred("", "")
	recorder.finish(ledger, testFacts(), discard())

	if len(ledger.cdrs) != 1 {
		t.Fatalf("wrote %d cdrs", len(ledger.cdrs))
	}
	cdr := ledger.cdrs[0]
	if cdr.QueueID != nil {
		t.Errorf("queueId = %v for a caller who never reached the queue", *cdr.QueueID)
	}
	if cdr.IsContained {
		t.Error("a call the bot decided to hand on was marked contained")
	}
}

// A transfer the caller hung up on leaves the bot's row as the only one, so it
// carries the summary and reason the bot produced, under the keys the human
// path uses, beside the business data the call was placed with. Before, the
// row had only the business data and the summary was lost (01a0f651 and
// 01a0f664 on the dev stack).
func TestATransferNeverHandedOverKeepsTheBotsSummary(t *testing.T) {
	ledger := newFakeLedger()
	recorder := newStartedRecorder(uuid.Must(uuid.NewV7()), time.Now(), nil)
	facts := testFacts()
	facts.userData = map[string]any{"orderId": "A-1001"}

	recorder.markTransferred("Caller asked to be transferred.", "Caller requested a transfer")
	recorder.finish(ledger, facts, discard())

	if len(ledger.cdrs) != 1 {
		t.Fatalf("wrote %d cdrs", len(ledger.cdrs))
	}
	got := ledger.cdrs[0].UserData
	want := map[string]any{
		"orderId":    "A-1001",
		"botSummary": "Caller asked to be transferred.",
		"botReason":  "Caller requested a transfer",
	}
	if !maps.Equal(got, want) {
		t.Errorf("userData = %v, want %v", got, want)
	}
	if len(facts.userData) != 1 {
		t.Errorf("the call's own userData was changed: %v", facts.userData)
	}
}

// A call that never decided to transfer writes the business data it was placed
// with and nothing of the bot's.
func TestARowWithoutATransferAddsNoSummary(t *testing.T) {
	ledger := newFakeLedger()
	recorder := newStartedRecorder(uuid.Must(uuid.NewV7()), time.Now(), nil)

	recorder.markHangup()
	recorder.finish(ledger, testFacts(), discard())

	if got := ledger.cdrs[0].UserData; got != nil {
		t.Errorf("userData = %v, want none", got)
	}
}

// A claim the bot made with no tool call behind it reaches the row, each kind
// once and in a stable order.
func TestUnbackedClaimsReachTheRow(t *testing.T) {
	ledger := newFakeLedger()
	recorder := newStartedRecorder(uuid.Must(uuid.NewV7()), time.Now(), nil)

	recorder.markUnbackedClaim(store.UnbackedClaimTransfer)
	recorder.markUnbackedClaim(store.UnbackedClaimLookup)
	recorder.markUnbackedClaim(store.UnbackedClaimTransfer)
	recorder.markHangup()
	recorder.finish(ledger, testFacts(), discard())

	got := ledger.cdrs[0].UnbackedClaims
	want := []string{store.UnbackedClaimLookup, store.UnbackedClaimTransfer}
	if !slices.Equal(got, want) {
		t.Errorf("unbackedClaims = %v, want %v", got, want)
	}

	clean := newFakeLedger()
	newStartedRecorder(uuid.Must(uuid.NewV7()), time.Now(), nil).finish(clean, testFacts(), discard())
	if claims := clean.cdrs[0].UnbackedClaims; claims != nil {
		t.Errorf("a call with no claims wrote %v", claims)
	}
}

// A caller who hangs up mid-conversation is answered but not contained.
func TestACallerHangupIsAnsweredButNotContained(t *testing.T) {
	ledger := newFakeLedger()
	recorder := newStartedRecorder(uuid.Must(uuid.NewV7()), time.Now(), nil)
	recorder.say(store.SpeakerBot, "你好")

	recorder.finish(ledger, testFacts(), discard()) // no end reason: caller left

	if len(ledger.cdrs) != 1 {
		t.Fatalf("wrote %d cdrs", len(ledger.cdrs))
	}
	if ledger.cdrs[0].IsContained {
		t.Error("a caller abandonment was marked contained")
	}
	if ledger.cdrs[0].Status != store.CDRStatusAnswered {
		t.Errorf("status = %s", ledger.cdrs[0].Status)
	}
}

// A failed conversation is a FAILED row with its cause.
func TestAFailedCallWritesAFailedCDR(t *testing.T) {
	ledger := newFakeLedger()
	recorder := newStartedRecorder(uuid.Must(uuid.NewV7()), time.Now(), nil)
	recorder.markFailed("MEDIA_OR_PROVIDER_FAILURE")

	recorder.finish(ledger, testFacts(), discard())

	cdr := ledger.cdrs[0]
	if cdr.Status != store.CDRStatusFailed || cdr.HangupCause != "MEDIA_OR_PROVIDER_FAILURE" {
		t.Errorf("status=%s cause=%s", cdr.Status, cdr.HangupCause)
	}
	if cdr.IsContained {
		t.Error("a failure was marked contained")
	}
}

// A nil ledger writes nothing and panics nowhere.
func TestANilLedgerIsANoOp(t *testing.T) {
	recorder := newStartedRecorder(uuid.Must(uuid.NewV7()), time.Now(), nil)
	recorder.say(store.SpeakerBot, "hello")
	recorder.finish(nil, testFacts(), discard())
}

// take_message persists an OPEN callback, defaulting the number to the caller,
// and announces the saved row to the event stream.
func TestTakeMessagePersistsAndAnnouncesACallback(t *testing.T) {
	ledger := newFakeLedger()
	sw := &fakeSwitch{}
	actions, _, _ := testActions(t, sw)
	actions.orchestrator.cfg.Ledger = ledger
	actions.recorder = newStartedRecorder(uuid.Must(uuid.NewV7()), time.Now(), nil)
	actions.facts = testFacts()
	var announced []store.Callback
	actions.orchestrator.cfg.AnnounceCallback = func(cb store.Callback) {
		announced = append(announced, cb)
	}

	result, err := actions.TakeMessage(t.Context(), flow.MessageRequest{Message: "请明天回电"})
	if err != nil || !result.IsOK {
		t.Fatalf("take_message failed: %+v %v", result, err)
	}

	if len(ledger.callbacks) != 1 {
		t.Fatalf("saved %d callbacks", len(ledger.callbacks))
	}
	cb := ledger.callbacks[0]
	if cb.PhoneNumber != "13800138000" {
		t.Errorf("phone = %q, want the caller's number as the default", cb.PhoneNumber)
	}
	if cb.Message != "请明天回电" || cb.Status != store.CallbackStatusOpen {
		t.Errorf("callback = %+v", cb)
	}
	if len(announced) != 1 || announced[0].ID != cb.ID {
		t.Errorf("announced %+v, want the saved callback once", announced)
	}
}

// A call the bot answered and nobody else took is billed by the carrier from
// the answer, exactly like one a person took. This path writes the row for
// those calls, and it was writing zero (found in the regression pass,
// 2026-08-21: a 34-second contained call billed as free).
func TestAContainedCallIsStillBilled(t *testing.T) {
	ledger := newFakeLedger()
	recorder := newStartedRecorder(uuid.Must(uuid.NewV7()), time.Now().Add(-40*time.Second), nil)
	recorder.answeredAt = time.Now().Add(-34 * time.Second)
	recorder.markHangup()
	recorder.finish(ledger, testFacts(), discard())

	if len(ledger.cdrs) != 1 {
		t.Fatalf("wrote %d rows, want 1", len(ledger.cdrs))
	}
	got := ledger.cdrs[0]
	if got.BillSec < 33 || got.BillSec > 35 {
		t.Errorf("billSec = %d, want about 34 — the carrier charged for every second of it",
			got.BillSec)
	}
	if got.BillSec > got.TotalSec {
		t.Errorf("billSec %d exceeds totalSec %d", got.BillSec, got.TotalSec)
	}
}

// The DID is always this side of the call and the ANI is always the far side.
// Which of them is "from" therefore depends on who called whom, and writing
// every row as though the call had come in reversed every outbound one — with
// to_number always equal to the DID, so no AI outbound call could be found by
// the number it actually called (C43, measured live on 2026-08-23).
func TestTheLedgerKnowsWhichEndOfAnOutboundCallIsWhich(t *testing.T) {
	for _, tc := range []struct {
		name             string
		callType         callType
		placedToCustomer bool
		wantFrom, wantTo string
	}{
		{"a call that came in", callTypeInbound, false, "13800138000", "95012"},
		{"a call this platform placed", callTypeOutbound, true, "95012", "13800138000"},
		// An agent's call to a DID is not the bot's row to write at all; the
		// assembler's ends are checked in telephony's cdr tests.
	} {
		t.Run(tc.name, func(t *testing.T) {
			ledger := newFakeLedger()
			recorder := newStartedRecorder(uuid.Must(uuid.NewV7()), time.Now().Add(-10*time.Second), nil)
			recorder.markHangup()

			facts := testFacts()
			facts.callType = tc.callType
			facts.isPlacedToCustomer = tc.placedToCustomer
			recorder.finish(ledger, facts, discard())

			if len(ledger.cdrs) != 1 {
				t.Fatalf("wrote %d cdrs, want 1", len(ledger.cdrs))
			}
			cdr := ledger.cdrs[0]
			if cdr.FromNumber != tc.wantFrom || cdr.ToNumber != tc.wantTo {
				t.Errorf("from/to = %s/%s, want %s/%s",
					cdr.FromNumber, cdr.ToNumber, tc.wantFrom, tc.wantTo)
			}
			// The DID is the DID either way: it says which of our numbers the
			// call belongs to, not which end of it.
			if cdr.DID != "95012" {
				t.Errorf("did = %s, want 95012", cdr.DID)
			}
			// And on an outbound call the number dialled must be findable —
			// which it is not while to_number simply repeats the DID.
			if tc.placedToCustomer && cdr.ToNumber == cdr.DID {
				t.Error("to_number is the DID again; searching AI outbound calls by " +
					"the number they called finds nothing")
			}
		})
	}
}

// A tool result reaches the transcript without the hint the model was given:
// the hint is instruction text, and the transcript is read by people. The
// phase the call moved to is recorded in its place.
func TestAToolResultIsRecordedWithoutItsHint(t *testing.T) {
	callID := uuid.Must(uuid.NewV7())
	recorder, transcripts, flushTranscript := recorderWithTranscript(t, callID, time.Now())

	recorder.toolResult("transfer_to_agent",
		`{"ok":"1","queue":"support","hint":"Current phase:\nAnnounce the transfer."}`, "handoff")
	recorder.toolResult("lookup_account", `{"ok":"0","hint":"Tell the caller."}`, "")

	flushTranscript()
	entries := transcripts.get(callID)
	if len(entries) != 2 {
		t.Fatalf("transcript has %d entries, want 2", len(entries))
	}

	moved := entries[0].Content
	output, _ := moved["output"].(string)
	if strings.Contains(output, "hint") || strings.Contains(output, "Announce the transfer") {
		t.Errorf("the recorded output carries the hint: %s", output)
	}
	if !strings.Contains(output, `"queue":"support"`) {
		t.Errorf("the recorded output lost the tool's own fields: %s", output)
	}
	if moved["movedTo"] != "handoff" {
		t.Errorf("movedTo = %v, want the node the call moved to", moved["movedTo"])
	}

	stayed := entries[1].Content
	if output, _ := stayed["output"].(string); strings.Contains(output, "Tell the caller") {
		t.Errorf("the recorded output carries the hint: %s", output)
	}
	if _, ok := stayed["movedTo"]; ok {
		t.Errorf("a result that moved nowhere records movedTo = %v", stayed["movedTo"])
	}
}

// A call the time limit ended says so, and is never contained: the platform,
// not the conversation, closed it (03-data: is_contained). This is the hangup
// path; a transferred call's row is the human path's (#230).
func TestACallEndedByTheTimeLimitIsNotContained(t *testing.T) {
	ledger := newFakeLedger()
	recorder := newStartedRecorder(uuid.Must(uuid.NewV7()), time.Now(), nil)
	recorder.markSessionLimit()
	recorder.markHangup()

	recorder.finish(ledger, testFacts(), discard())

	cdr := ledger.cdrs[0]
	if cdr.Status != store.CDRStatusAnswered || cdr.HangupCause != "SESSION_LIMIT" {
		t.Errorf("status=%s cause=%s, want ANSWERED and SESSION_LIMIT", cdr.Status, cdr.HangupCause)
	}
	if cdr.IsContained {
		t.Error("a call the time limit ended was marked contained")
	}
}

// A call a machine's wording marked (#409) carries the machine's kind in the
// row the bot writes, as userData.botMachineKind (#664): the first kind
// marked, however the call ended, beside the business data it was placed with
// and the bot's own keys. The call's own userData is not changed.
func TestAMachineAnsweredCallCarriesTheMachinesKindInItsRow(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(r *callRecorder)
		// botKeys is what the ending adds beside the kind.
		botKeys map[string]any
	}{
		{"the callee hangs up", func(*callRecorder) {}, nil},
		{"the model hangs up", func(r *callRecorder) {
			r.markHangupReason(flow.HangupFlowInstructed)
			r.markHangup()
		}, map[string]any{"botReason": flow.HangupFlowInstructed}},
		{"the time limit ends it", func(r *callRecorder) {
			r.markSessionLimit()
			r.markHangup()
		}, nil},
		{"the provider fails", func(r *callRecorder) { r.markFailed(hangupCauseMediaOrProvider) }, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ledger := newFakeLedger()
			recorder := newStartedRecorder(uuid.Must(uuid.NewV7()), time.Now(), nil)
			facts := testFacts()
			facts.callType, facts.isPlacedToCustomer = callTypeOutbound, true
			facts.userData = map[string]any{"orderId": "A-1001"}

			recorder.markMachineAnswered(obs.MachineVoicemail)
			recorder.markMachineAnswered(obs.MachineCallAssistant)
			tc.end(recorder)
			recorder.finish(ledger, facts, discard())

			if len(ledger.cdrs) != 1 {
				t.Fatalf("wrote %d cdrs, want 1", len(ledger.cdrs))
			}
			want := map[string]any{"orderId": "A-1001", "botMachineKind": obs.MachineVoicemail}
			maps.Copy(want, tc.botKeys)
			if got := ledger.cdrs[0].UserData; !maps.Equal(got, want) {
				t.Errorf("userData = %v, want %v", got, want)
			}
			if len(facts.userData) != 1 {
				t.Errorf("the call's own userData was changed: %v", facts.userData)
			}
		})
	}
}

// A call no machine's wording marked writes no botMachineKind: with nothing
// of the bot's to add, its row carries the very map the call was placed with
// (no copy), and a hangup adds only its reason.
func TestAnUnmarkedCallsRowCarriesNoMachineKind(t *testing.T) {
	facts := testFacts()
	facts.userData = map[string]any{"orderId": "A-1001"}

	ledger := newFakeLedger()
	newStartedRecorder(uuid.Must(uuid.NewV7()), time.Now(), nil).finish(ledger, facts, discard())
	got := ledger.cdrs[0].UserData
	if reflect.ValueOf(got).UnsafePointer() != reflect.ValueOf(facts.userData).UnsafePointer() {
		t.Errorf("userData = %v, a copy; want the call's own map", got)
	}
	if !maps.Equal(got, map[string]any{"orderId": "A-1001"}) {
		t.Errorf("userData = %v, want the business data alone", got)
	}

	hungUp := newFakeLedger()
	recorder := newStartedRecorder(uuid.Must(uuid.NewV7()), time.Now(), nil)
	recorder.markHangupReason(flow.HangupCallerGoodbye)
	recorder.markHangup()
	recorder.finish(hungUp, facts, discard())
	want := map[string]any{"orderId": "A-1001", "botReason": flow.HangupCallerGoodbye}
	if got := hungUp.cdrs[0].UserData; !maps.Equal(got, want) {
		t.Errorf("userData = %v, want %v", got, want)
	}
}

func TestCallTypeFromHeader(t *testing.T) {
	for in, want := range map[string]callType{
		"INBOUND": callTypeInbound, "OUTBOUND": callTypeOutbound,
		"INTERNAL": callTypeInternal, "": callTypeInbound,
		"outbound": callTypeInbound, "GARBAGE": callTypeInbound,
	} {
		if got := callTypeFromHeader(in); got != want {
			t.Errorf("callTypeFromHeader(%q) = %q, want %q", in, got, want)
		}
	}
}

// A call an agent placed to a bot number is the agent's, and the human path
// writes it (#76). The bot writing it too gave a row with the bot as its only
// leg, no agent, and a containment it did not earn.
func TestACallAnAgentPlacedIsNotWrittenByTheBot(t *testing.T) {
	for name, facts := range map[string]*callFacts{
		"click-to-dial":  {callType: callTypeOutbound},
		"internal agent": {callType: callTypeInternal},
	} {
		t.Run(name, func(t *testing.T) {
			ledger := newFakeLedger()
			recorder := newStartedRecorder(uuid.Must(uuid.NewV7()), time.Now().Add(-10*time.Second), nil)
			recorder.markHangup()
			recorder.finish(ledger, facts, discard())
			if len(ledger.cdrs) != 0 {
				t.Fatalf("wrote %d cdrs, want none: the human path owns the row", len(ledger.cdrs))
			}
		})
	}
}

// The calls that are the bot's stay the bot's: a caller from outside, and the
// AI outbound bridge's call to a customer (typed OUTBOUND, but not an agent's).
func TestACallNoAgentPlacedIsStillWrittenByTheBot(t *testing.T) {
	for name, facts := range map[string]*callFacts{
		"inbound":             testFacts(),
		"placed to customer":  {callType: callTypeOutbound, isPlacedToCustomer: true},
		"outbound to the bot": {callType: callTypeOutbound, isPlacedToCustomer: true, did: "95001"},
	} {
		t.Run(name, func(t *testing.T) {
			ledger := newFakeLedger()
			recorder := newStartedRecorder(uuid.Must(uuid.NewV7()), time.Now().Add(-10*time.Second), nil)
			recorder.markHangup()
			recorder.finish(ledger, facts, discard())
			if len(ledger.cdrs) != 1 {
				t.Fatalf("wrote %d cdrs, want 1", len(ledger.cdrs))
			}
			if facts.callType == callTypeInbound && !ledger.cdrs[0].IsContained {
				t.Error("a contained inbound call lost its containment")
			}
		})
	}
}

// The bot's row begins when the call did and bills from the carrier answer
// (#181). Per row: answeredAt >= startedAt, totalSec = endedAt - startedAt,
// billSec = endedAt - answeredAt, ringSec = answeredAt - startedAt, and botSec
// still counts from the moment the bot's leg came up.
func TestABotRowTakesItsTimelineFromTheCall(t *testing.T) {
	t.Parallel()
	const talk = 40 * time.Second
	sec := time.Second
	for _, tt := range []struct {
		name string
		// created and answered are offsets from the bot session start; zero
		// with has=false means the lookup knew nothing.
		createdBefore  time.Duration
		answeredBefore time.Duration
		hasCreated     bool
		hasAnswered    bool
		wantRing       time.Duration
	}{
		{"placed at the answer", 0, 0, true, true, 0},
		{"3 s of ringing", 3 * sec, 0, true, true, 3 * sec},
		{"45 s of ringing", 45 * sec, 0, true, true, 45 * sec},
		{"carrier answered before the bot leg came up", 5 * sec, 1 * sec, true, true, 4 * sec},
		{"start known, answer not yet known", 3 * sec, 0, true, false, 3 * sec},
		{"nothing known", 0, 0, false, false, 0},
		{"creation later than the session (skew)", -2 * sec, 0, true, true, 0},
		{"answer later than the session (skew)", 3 * sec, -2 * sec, true, true, 3 * sec},
		{"answer before the call began", 3 * sec, 9 * sec, true, true, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			session := time.Now().Add(-talk)
			r := newStartedRecorder(uuid.Must(uuid.NewV7()), session, nil)
			var created, answered time.Time
			if tt.hasCreated {
				created = session.Add(-tt.createdBefore)
			}
			if tt.hasAnswered {
				answered = session.Add(-tt.answeredBefore)
			}
			r.setTimeline(created, answered, time.Time{})

			ledger := newFakeLedger()
			r.finish(ledger, testFacts(), slog.New(slog.NewTextHandler(io.Discard, nil)))
			if len(ledger.cdrs) != 1 {
				t.Fatalf("rows = %d, want 1", len(ledger.cdrs))
			}
			c := ledger.cdrs[0]
			if c.AnsweredAt.Before(c.StartedAt) {
				t.Errorf("answeredAt %v precedes startedAt %v", c.AnsweredAt, c.StartedAt)
			}
			if want := int(c.EndedAt.Sub(c.StartedAt).Seconds()); c.TotalSec != want {
				t.Errorf("totalSec = %d, want %d", c.TotalSec, want)
			}
			if want := int(c.EndedAt.Sub(c.AnsweredAt).Seconds()); c.BillSec != want {
				t.Errorf("billSec = %d, want %d", c.BillSec, want)
			}
			if want := int(c.AnsweredAt.Sub(c.StartedAt).Seconds()); c.RingSec != want {
				t.Errorf("ringSec = %d, want %d", c.RingSec, want)
			}
			if c.RingSec != int(tt.wantRing.Seconds()) {
				t.Errorf("ringSec = %d, want %d", c.RingSec, int(tt.wantRing.Seconds()))
			}
			if want := int(c.EndedAt.Sub(session).Seconds()); c.BotSec != want {
				t.Errorf("botSec = %d, want %d (from the bot's own start)", c.BotSec, want)
			}
		})
	}
}

// newStartedRecorder is a recorder of a call whose session started, which is
// the only kind that writes a row (finish). Tests that exercise the row's
// content model such a call; the test that does not builds the recorder with
// newCallRecorder.
func newStartedRecorder(callID uuid.UUID, startedAt time.Time, actor *transcript.Actor) *callRecorder {
	r := newCallRecorder(callID, startedAt, actor)
	r.markStarted()
	return r
}

// On a call placed to a customer, the bot's row measures ringSec on the
// carrier-facing leg like the human path does: first 180 or 183 to the answer,
// 0 when it never rang (#576). Inbound calls keep start to answer.
func TestABotRowOfAPlacedCallRingsFromTheFirstProvisional(t *testing.T) {
	t.Parallel()
	const talk = 40 * time.Second
	sec := time.Second
	for _, tt := range []struct {
		name          string
		facts         *callFacts
		createdBefore time.Duration
		answeredAfter time.Duration // the carrier's answer, after the call began
		ringAfter     time.Duration // the first 180/183, after the call began; 0: none
		wantRing      int
		wantTechRing  bool
	}{
		{"180 at 3 s, answered at 9 s", placedFacts(), 20 * sec, 9 * sec, 3 * sec, 6, true},
		{"answered with no provisional response", placedFacts(), 20 * sec, 9 * sec, 0, 0, false},
		{"ring progress after the answer (skew)", placedFacts(), 20 * sec, 9 * sec, 12 * sec, 0, true},
		{"an inbound call is still start to answer", testFacts(), 20 * sec, 9 * sec, 3 * sec, 9, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			session := time.Now().Add(-talk)
			r := newStartedRecorder(uuid.Must(uuid.NewV7()), session, nil)
			created := session.Add(-tt.createdBefore)
			var ring time.Time
			if tt.ringAfter > 0 {
				ring = created.Add(tt.ringAfter)
			}
			r.setTimeline(created, created.Add(tt.answeredAfter), ring)

			ledger := newFakeLedger()
			r.finish(ledger, tt.facts, slog.New(slog.NewTextHandler(io.Discard, nil)))
			if len(ledger.cdrs) != 1 {
				t.Fatalf("rows = %d, want 1", len(ledger.cdrs))
			}
			c := ledger.cdrs[0]
			if c.RingSec != tt.wantRing {
				t.Errorf("ringSec = %d, want %d", c.RingSec, tt.wantRing)
			}
			got, ok := c.Tech[store.CDRTechRingStartedAt]
			if ok != tt.wantTechRing {
				t.Errorf("tech.ringStartedAt present = %v, want %v", ok, tt.wantTechRing)
			}
			if ok && got != store.FormatRingStartedAt(ring) {
				t.Errorf("tech.ringStartedAt = %v, want %s", got, store.FormatRingStartedAt(ring))
			}
			if _, ok := c.Tech[store.CDRTechSIPStatus]; ok {
				t.Error("the bot's row carries a sipStatus; its tech describes the bot dialog")
			}
			if c.Tech["sipCallId"] != tt.facts.tech["sipCallId"] {
				t.Errorf("the dialog's own tech keys were lost: %v", c.Tech)
			}
		})
	}
}

func placedFacts() *callFacts {
	f := testFacts()
	f.callType, f.isPlacedToCustomer = callTypeOutbound, true
	f.tech = map[string]any{"sipCallId": "dialog-1"}
	return f
}

// A turn the caller cut partway, and one it never heard, are marked on the
// transcript's stored bot lines (#579).
func TestABotLineCarriesWhatTheCallerHeard(t *testing.T) {
	callID := uuid.Must(uuid.NewV7())
	recorder, transcripts, flush := recorderWithTranscript(t, callID, time.Now().Add(-30*time.Second))

	recorder.sayBot(3, 1, "前半句还没有说完", false)
	recorder.markBotHeard(3, 1, 420*time.Millisecond, false)
	recorder.sayBot(4, 1, "the fragment a phase's line replaced", false)
	recorder.markBotHeard(4, 1, -1, false)
	recorder.sayBot(5, 1, "the line said whole", false)
	recorder.sayBot(5, 2, "a second final of the same turn", false)
	flush()

	lines := transcripts.get(callID)
	if len(lines) != 4 {
		t.Fatalf("transcript holds %d lines, want 4", len(lines))
	}
	if lines[0].Content["heard"] != "PARTIAL" || lines[0].Content["playedMs"] != int32(420) {
		t.Errorf("the cut line reads %v, want heard=PARTIAL playedMs=420", lines[0].Content)
	}
	if lines[1].Content["heard"] != "NONE" {
		t.Errorf("the unheard line reads %v, want heard=NONE", lines[1].Content)
	}
	if _, ok := lines[2].Content["heard"]; ok {
		t.Errorf("the untouched line reads %v, want no heard mark", lines[2].Content)
	}
	if lines[2].UtteranceID == lines[3].UtteranceID {
		t.Errorf("two lines of one turn share utterance id %q", lines[2].UtteranceID)
	}
	if lines[2].Content["turn"] != 5 || lines[3].Content["turn"] != 5 {
		t.Errorf("same-turn lines read turns %v and %v, want 5", lines[2].Content["turn"], lines[3].Content["turn"])
	}
}

// A caller sent back to the bot starts another recorder on the same call.
// Turn numbers start over there, but utterance ids are call-scoped: the
// second greeting does not collide with the first on
// uq_transcripts_call_id_utterance_id.
func TestASecondBotSessionOfOneCallGetsDistinctUtteranceIDs(t *testing.T) {
	callID := uuid.Must(uuid.NewV7())
	lines := newFakeTranscripts()
	reg := transcript.NewRegistry(lines, nil, discard())
	actor := reg.For(callID, "INBOUND", time.Now())
	defer reg.Close(callID)

	first := newStartedRecorder(callID, time.Now(), actor)
	second := newStartedRecorder(callID, time.Now(), actor)
	first.sayBot(1, 1, "the first session's greeting", false)
	second.sayBot(1, 1, "the second session's greeting", false)
	reg.Close(callID)

	got := lines.get(callID)
	if len(got) != 2 {
		t.Fatalf("transcript holds %d lines, want 2", len(got))
	}
	if got[0].UtteranceID == got[1].UtteranceID {
		t.Fatalf("two bot sessions share utterance id %q", got[0].UtteranceID)
	}
	if got[0].UtteranceID != "bot-1-1-1" || got[1].UtteranceID != "bot-2-1-1" {
		t.Errorf("utterance ids = %q and %q, want bot-1-1-1 and bot-2-1-1",
			got[0].UtteranceID, got[1].UtteranceID)
	}
}

func TestABotRowOfAPlacedCallRecordsWhichSideEndedIt(t *testing.T) {
	for _, tc := range []struct {
		name    string
		facts   func() *callFacts
		hangup  bool
		want    string
		present bool
	}{
		{"placed call, caller ended", placedFacts, false, "PEER", true},
		{"placed call, bot ended", placedFacts, true, "PLATFORM", true},
		{"inbound call, not recorded", testFacts, false, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ledger := newFakeLedger()
			r := newStartedRecorder(uuid.Must(uuid.NewV7()), time.Now().Add(-30*time.Second), nil)
			if tc.hangup {
				r.markHangup()
			}
			r.finish(ledger, tc.facts(), discard())
			if len(ledger.cdrs) != 1 {
				t.Fatalf("rows = %d, want 1", len(ledger.cdrs))
			}
			got, ok := ledger.cdrs[0].Tech[store.CDRTechEndedBy].(string)
			if ok != tc.present || (tc.present && got != tc.want) {
				t.Errorf("tech.endedBy = %q (present %v), want %q (present %v)", got, ok, tc.want, tc.present)
			}
		})
	}
}
