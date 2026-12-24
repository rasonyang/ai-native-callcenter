// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
	"github.com/rasonyang/ai-native-callcenter/internal/testdb"
	"github.com/rasonyang/ai-native-callcenter/internal/voice"
)

// What the first read of a CDR says about its recording, whichever path wrote
// the row (#538): the registry, the assembler and the bot's recorder, wired as
// the running application wires them, into one real LedgerStore.
//
// Set AICC_TEST_DATABASE_URL (see internal/testdb) and these run; without it
// they skip.

// firstReadLedger is the real ledger, reading each row back the moment it is
// written, before the writer does anything else.
type firstReadLedger struct {
	*store.LedgerStore
	wrote  chan store.CDR
	marked chan struct{}
	// ended receives one for each MarkCallEnded, dropped when nobody is
	// waiting for that many.
	ended chan struct{}
	// beforeInsert, when set, runs inside the next write, before the row
	// exists.
	beforeInsert func()
}

func (l *firstReadLedger) InsertCDR(ctx context.Context, cdr store.CDR) error {
	if before := l.beforeInsert; before != nil {
		l.beforeInsert = nil
		before()
	}
	if err := l.LedgerStore.InsertCDR(ctx, cdr); err != nil {
		return err
	}
	got, err := l.GetCDR(ctx, cdr.CallID)
	l.wrote <- got
	return err
}

func (l *firstReadLedger) MarkRecordingStarted(ctx context.Context, callID uuid.UUID) error {
	err := l.LedgerStore.MarkRecordingStarted(ctx, callID)
	l.marked <- struct{}{}
	return err
}

func (l *firstReadLedger) MarkCallEnded(ctx context.Context, callID uuid.UUID, endedAt time.Time) error {
	err := l.LedgerStore.MarkCallEnded(ctx, callID, endedAt)
	select {
	case l.ended <- struct{}{}:
	default:
	}
	return err
}

// unbookedStorage is recording storage that never has the file: a deployment
// that stores recordings, on which this call's is not booked yet.
type unbookedStorage struct{}

func (unbookedStorage) Backend() string                       { return "FS" }
func (unbookedStorage) Bucket() string                        { return "" }
func (unbookedStorage) Release(context.Context, string) error { return nil }
func (unbookedStorage) Ingest(context.Context, string) (int64, error) {
	return 0, errors.New("no file")
}
func (unbookedStorage) Pending(context.Context, time.Time) ([]string, error) { return nil, nil }

// switchMaximum is the rig's longest call once a bot has left it.
const switchMaximum = time.Hour

type recordingRig struct {
	t      *testing.T
	ledger *firstReadLedger
	reg    *telephony.Registry
	// storage is where the application stores recordings; nil is nowhere.
	storage telephony.RecordingStorage
	// ahead is how far the ledger's clock and the switch's events are moved on
	// from the real one, by hand.
	ahead atomic.Int64
}

// at moves the clock to the given time after now.
func (r *recordingRig) at(after time.Duration) { r.ahead.Store(int64(after)) }

func (r *recordingRig) now() time.Time { return time.Now().Add(time.Duration(r.ahead.Load())) }

func newRecordingRig(t *testing.T) *recordingRig {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.ScratchDSN(t, "botrecording"), 4)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(st.Close)
	if err := st.Migrate(ctx, nil, nil); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	ledger := &firstReadLedger{LedgerStore: st.Ledger(), wrote: make(chan store.CDR, 4),
		marked: make(chan struct{}, 4), ended: make(chan struct{}, 4)}
	r := &recordingRig{t: t, ledger: ledger, storage: unbookedStorage{}}
	ledger.SetClock(r.now)
	r.startApplication()
	return r
}

// startApplication is a process on the rig's ledger that has seen no call yet:
// a restart, when called again.
func (r *recordingRig) startApplication() {
	reg := telephony.NewRegistry(nil)
	r.t.Cleanup(reg.Shutdown)
	reg.MaxCallSpan = switchMaximum
	asm := telephony.NewCDRAssembler(r.ledger, queueNames{}, r.storage, discard())
	telephony.NewCoordinator(reg, nil, nil, nil).AttachCDR(asm)
	reg.OnRecordingStarted = asm.RecordingStarted
	r.reg = reg
}

// switchCall is the switch's side of one call: the originating leg and the one
// dialled towards the bot.
type switchCall struct {
	id     uuid.UUID
	caller string
	bot    string
}

// call opens a call. callerExtension is set for one an agent's phone placed.
func (r *recordingRig) call(callType events.CallType, callerExtension string) switchCall {
	r.t.Helper()
	return r.track(uuid.Must(uuid.NewV7()), callType, callerExtension)
}

// track puts the call of an id on this process's registry.
func (r *recordingRig) track(id uuid.UUID, callType events.CallType, callerExtension string) switchCall {
	r.t.Helper()
	c := switchCall{id: id}
	c.caller, c.bot = "caller-"+c.id.String(), "bot-"+c.id.String()
	now := time.Now()
	if _, err := r.reg.CreateCall(context.Background(), c.id, callType, "en", true, now); err != nil {
		r.t.Fatal(err)
	}
	for _, channel := range []string{c.caller, c.bot} {
		if err := r.reg.BindChannel(channel, c.id); err != nil {
			r.t.Fatal(err)
		}
	}
	if err := r.reg.Do(c.id, func(call *telephony.Call) {
		call.AddParty(c.caller, "+15550100", now).ExtensionNumber = callerExtension
		call.AddParty(c.bot, "95001", now).IsBotLeg = true
	}); err != nil {
		r.t.Fatal(err)
	}
	return c
}

func (r *recordingRig) dispatch(kind telephony.SwitchEventKind, channel string, bot telephony.BotShare) {
	r.reg.Dispatch(telephony.SwitchEvent{Kind: kind, ChannelID: channel, OccurredAt: r.now(),
		HangupCause: "NORMAL_CLEARING", Bot: bot})
}

func (r *recordingRig) answer(c switchCall) {
	r.dispatch(telephony.KindChannelAnswer, c.caller, telephony.BotShare{})
	r.dispatch(telephony.KindChannelAnswer, c.bot, telephony.BotShare{})
}

// record announces RECORD_START and returns once the call has taken it.
func (r *recordingRig) record(c switchCall) {
	r.t.Helper()
	r.dispatch(telephony.KindRecordStart, c.caller, telephony.BotShare{})
	if _, err := r.reg.Snapshot(c.id); err != nil {
		r.t.Fatal(err)
	}
}

// hangUp releases both legs and returns once the registry has let go of the
// call. share is what the caller's channel carried of the bot.
func (r *recordingRig) hangUp(c switchCall, share telephony.BotShare) {
	r.t.Helper()
	r.dispatch(telephony.KindChannelHangup, c.bot, telephony.BotShare{})
	r.dispatch(telephony.KindChannelHangup, c.caller, share)
	deadline := time.Now().Add(10 * time.Second)
	for r.reg.IsLive(c.id) {
		if time.Now().After(deadline) {
			r.t.Fatal("the registry never let go of the call")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (r *recordingRig) firstRead() store.CDR {
	r.t.Helper()
	select {
	case got := <-r.ledger.wrote:
		return got
	case <-time.After(10 * time.Second):
		r.t.Fatal("no row was written")
		return store.CDR{}
	}
}

func (r *recordingRig) awaitMark() {
	r.t.Helper()
	select {
	case <-r.ledger.marked:
	case <-time.After(10 * time.Second):
		r.t.Fatal("the start of the recording was never noted on the ledger")
	}
}

func (r *recordingRig) read(callID uuid.UUID) string {
	r.t.Helper()
	got, err := r.ledger.GetCDR(context.Background(), callID)
	if err != nil {
		r.t.Fatal(err)
	}
	return got.RecordingState
}

// botSession is a bot session on c, run by the orchestrator on a real UAS; the
// returned func ends it, which is when the bot writes its row.
func (r *recordingRig) botSession(c switchCall) (end func()) {
	r.t.Helper()
	spec, err := flow.Load([]byte(claimsFlow))
	if err != nil {
		r.t.Fatal(err)
	}
	flowID := uuid.Must(uuid.NewV7())
	logs := &syncBuffer{}
	uasCfg := voice.DefaultConfig()
	uasCfg.SIPHost, uasCfg.SIPPort = "127.0.0.1", 0
	o, err := NewOrchestrator(OrchestratorConfig{
		Catalog: &fakeCatalog{dids: []catalog.DID{{ID: uuid.Must(uuid.NewV7()), Number: "95001",
			Language: "en", FlowID: &flowID, IsEnabled: true}}},
		Flows:    claimsFlows{spec},
		Switch:   &fakeSwitch{},
		Profile:  provider.OpenAIProfile(),
		UAS:      uasCfg,
		Ledger:   r.ledger,
		Timeline: r.reg,
		Sessions: func(provider.Profile, *slog.Logger) (provider.VoiceSession, error) {
			return newFakeModel(), nil
		},
		Logger: slog.New(newJSONHandler(logs)),
	})
	if err != nil {
		r.t.Fatal(err)
	}
	if err := o.Start(); err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(o.Stop)
	sendInviteWith(r.t, o.uas.LocalPort(), "sip-"+c.id.String(),
		"X-Aicc-Did: 95001\r\nX-Aicc-Channel-Id: "+c.caller+"\r\nX-AICC-Call-ID: "+c.id.String()+"\r\n")
	awaitLogLine(r.t, logs, "ai conversation started")
	return o.Stop
}

// keptShare is what the caller's channel says of a call the bot kept.
func keptShare() telephony.BotShare {
	return telephony.BotShare{DID: "95001", IsSessionStarted: true}
}

func wantState(isRecorded bool) string {
	if isRecorded {
		return "PENDING"
	}
	return "NONE"
}

// The bot's row and the switch's account of the call end at the same moment, in
// either order.
func TestTheFirstReadOfACallTheBotKept(t *testing.T) {
	for _, isRecorded := range []bool{true, false} {
		for _, isCallGoneFirst := range []bool{true, false} {
			name := "recorded"
			if !isRecorded {
				name = "not recorded"
			}
			if isCallGoneFirst {
				name += "/written after the registry let go"
			} else {
				name += "/written before the registry let go"
			}
			t.Run(name, func(t *testing.T) {
				r := newRecordingRig(t)
				c := r.call(events.CallTypeInbound, "")
				r.answer(c)
				if isRecorded {
					r.record(c)
					r.awaitMark()
				}
				end := r.botSession(c)
				if isCallGoneFirst {
					r.hangUp(c, keptShare())
					end()
				} else {
					end()
				}
				if got := r.firstRead(); got.RecordingState != wantState(isRecorded) || got.QueueID != nil ||
					len(got.Legs) != 1 || got.Legs[0].Kind != "BOT" {
					t.Errorf("first read = %s (legs %+v), want the bot's row saying %s",
						got.RecordingState, got.Legs, wantState(isRecorded))
				}
				if !isCallGoneFirst {
					r.hangUp(c, keptShare())
				}
			})
		}
	}
}

// A call handed to an agent has two writers: the bot's provisional row at the
// hand-over and the human path's at the end. Either one's first read is right.
func TestTheFirstReadOfACallHandedToAnAgent(t *testing.T) {
	for _, isRecorded := range []bool{true, false} {
		for _, isBotFirst := range []bool{true, false} {
			name := "recorded"
			if !isRecorded {
				name = "not recorded"
			}
			if isBotFirst {
				name += "/the bot's row first"
			} else {
				name += "/the human path's row alone"
			}
			t.Run(name, func(t *testing.T) {
				r := newRecordingRig(t)
				c := r.call(events.CallTypeInbound, "")
				r.answer(c)
				if isRecorded {
					r.record(c)
					r.awaitMark()
				}
				if isBotFirst {
					recorder := newStartedRecorder(c.id, time.Now(), nil)
					recorder.isRecordingStarted, recorder.callEndsBy = r.reg.RecordingFactsOf(c.id)
					recorder.markTransferred("wants a person", "")
					recorder.finish(r.ledger, testFacts(), discard())
					if got := r.firstRead(); got.RecordingState != wantState(isRecorded) {
						t.Errorf("bot's row = %s, want %s", got.RecordingState, wantState(isRecorded))
					}
				}
				agent, agentID := "agent-"+c.id.String(), uuid.Must(uuid.NewV7())
				if err := r.reg.BindChannel(agent, c.id); err != nil {
					t.Fatal(err)
				}
				if err := r.reg.Do(c.id, func(call *telephony.Call) {
					p := call.AddParty(agent, "1008", time.Now())
					p.AgentID, p.ExtensionNumber = &agentID, "1008"
				}); err != nil {
					t.Fatal(err)
				}
				r.dispatch(telephony.KindChannelAnswer, agent, telephony.BotShare{})
				r.dispatch(telephony.KindChannelHangup, agent, telephony.BotShare{})
				share := keptShare()
				share.Sec, share.IsStamped = 1, true
				r.hangUp(c, share)
				got := r.firstRead()
				if got.RecordingState != wantState(isRecorded) || len(got.AgentIDs) != 1 {
					t.Errorf("human path's row = %s (agents %v), want %s", got.RecordingState,
						got.AgentIDs, wantState(isRecorded))
				}
			})
		}
	}
}

// An agent's call to a bot number is the human path's row alone; so is a call
// nobody answered, which was never recorded.
func TestTheFirstReadOfACallOnlyTheHumanPathWrites(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		callType               events.CallType
		extension              string
		isAnswered, isRecorded bool
	}{
		{"an agent's call to a bot number, recorded", events.CallTypeOutbound, "1008", true, true},
		{"an agent's call to a bot number, not recorded", events.CallTypeOutbound, "1008", true, false},
		{"nobody answered", events.CallTypeInbound, "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRecordingRig(t)
			c := r.call(tc.callType, tc.extension)
			if tc.isAnswered {
				r.answer(c)
			}
			if tc.isRecorded {
				r.record(c)
				r.awaitMark()
			}
			share := telephony.BotShare{}
			if tc.isAnswered {
				share = keptShare()
			}
			r.hangUp(c, share)
			if got := r.firstRead(); got.RecordingState != wantState(tc.isRecorded) {
				t.Errorf("first read = %s, want %s", got.RecordingState, wantState(tc.isRecorded))
			}
		})
	}
}

// A queue may be what records: its RECORD_START comes after the bot's row was
// written, and the row says so without waiting for the call to end.
func TestARecordingStartedAfterTheBotsRowIsNotedOnIt(t *testing.T) {
	r := newRecordingRig(t)
	c := r.call(events.CallTypeInbound, "")
	r.answer(c)
	recorder := newStartedRecorder(c.id, time.Now(), nil)
	recorder.isRecordingStarted, recorder.callEndsBy = r.reg.RecordingFactsOf(c.id)
	recorder.markTransferred("wants a person", "")
	recorder.finish(r.ledger, testFacts(), discard())
	if got := r.firstRead(); got.RecordingState != "NONE" {
		t.Fatalf("before the recording starts = %s, want NONE", got.RecordingState)
	}
	r.record(c)
	r.awaitMark()
	if got := r.read(c.id); got != "PENDING" {
		t.Errorf("after the recording started = %s, want PENDING", got)
	}
}

// A RECORD_START processed while the bot's row is being written finds no row to
// mark, so the bot notes it once the row is there.
func TestARecordingStartedWhileTheBotsRowIsBeingWrittenIsNotLost(t *testing.T) {
	r := newRecordingRig(t)
	c := r.call(events.CallTypeInbound, "")
	r.answer(c)
	recorder := newStartedRecorder(c.id, time.Now(), nil)
	recorder.isRecordingStarted, recorder.callEndsBy = r.reg.RecordingFactsOf(c.id)
	recorder.markHangup()
	r.ledger.beforeInsert = func() {
		r.record(c)
		r.awaitMark() // on a row that does not exist yet
	}
	recorder.finish(r.ledger, testFacts(), discard())
	r.firstRead()
	if got := r.read(c.id); got != "PENDING" {
		t.Errorf("after the write = %s, want PENDING", got)
	}
}

// recorder is a bot's recorder on c, with the registry's readers as a session
// takes them at its start.
func (r *recordingRig) recorder(c switchCall) *callRecorder {
	recorder := newStartedRecorder(c.id, time.Now(), nil)
	recorder.isRecordingStarted, recorder.callEndsBy = r.reg.RecordingFactsOf(c.id)
	return recorder
}

func (r *recordingRig) awaitEnd() {
	r.t.Helper()
	select {
	case <-r.ledger.ended:
	case <-time.After(10 * time.Second):
		r.t.Fatal("the end of the call was never noted on the ledger")
	}
}

type readAt struct {
	after time.Duration
	want  string
}

// reads checks what the row says at each time after now.
func (r *recordingRig) reads(callID uuid.UUID, at ...readAt) {
	r.t.Helper()
	for _, read := range at {
		r.at(read.after)
		if got := r.read(callID); got != read.want {
			r.t.Errorf("%s in = %s, want %s", read.after, got, read.want)
		}
	}
}

// A call handed to a queue or an agent reads PENDING for as long as it is up,
// however long that is, and the ten minutes count from its real end, however
// the caller was handed on.
func TestACallHandedOnReadsPendingForAsLongAsItIsUp(t *testing.T) {
	handedOver := keptShare()
	handedOver.Sec, handedOver.IsStamped = 1, true
	for _, tc := range []struct {
		name  string
		mark  func(*callRecorder)
		share telephony.BotShare
	}{
		{"by the bot's transfer", func(r *callRecorder) {
			r.markTransferred("wants a person", "")
			r.markHandedOver(uuid.Must(uuid.NewV7()))
		}, handedOver},
		// The fallback queue: the bot's row is the only one until the call
		// ends, and no handover was marked.
		{"by the dialplan after the bot failed", func(r *callRecorder) {
			r.markFailed(hangupCauseMediaOrProvider)
		}, keptShare()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRecordingRig(t)
			c := r.call(events.CallTypeInbound, "")
			r.answer(c)
			r.record(c)
			r.awaitMark()
			recorder := r.recorder(c)
			tc.mark(recorder)
			recorder.finish(r.ledger, testFacts(), discard())
			r.firstRead()
			r.reads(c.id, readAt{0, "PENDING"}, readAt{11 * time.Minute, "PENDING"},
				readAt{49 * time.Minute, "PENDING"})

			r.at(50 * time.Minute)
			r.hangUp(c, tc.share)
			r.awaitEnd()
			r.reads(c.id, readAt{59 * time.Minute, "PENDING"}, readAt{61 * time.Minute, "FAILED"})

			if _, err := r.ledger.InsertRecording(context.Background(), store.Recording{CallID: c.id,
				Backend: "FS", ObjectKey: c.id.String() + ".wav", SizeBytes: 16044, DurationSec: 1}); err != nil {
				t.Fatal(err)
			}
			r.reads(c.id, readAt{61 * time.Minute, "STORED"})
		})
	}
}

// The application down when the call ended: no final row comes, and the wait
// ends with the switch's maximum.
func TestARowWrittenWhileTheCallWasUpStopsWaitingAtTheSwitchsMaximum(t *testing.T) {
	r := newRecordingRig(t)
	c := r.call(events.CallTypeInbound, "")
	r.answer(c)
	r.record(c)
	r.awaitMark()
	recorder := r.recorder(c)
	recorder.markTransferred("wants a person", "")
	recorder.markHandedOver(uuid.Must(uuid.NewV7()))
	recorder.finish(r.ledger, testFacts(), discard())
	r.firstRead()
	r.reads(c.id, readAt{switchMaximum + 9*time.Minute, "PENDING"},
		readAt{switchMaximum + 11*time.Minute, "FAILED"})
}

// A process that did not see the recording start, and adopts the call after a
// restart, still says when it ended.
func TestTheEndSeenAfterARestartStartsTheTenMinutes(t *testing.T) {
	r := newRecordingRig(t)
	c := r.call(events.CallTypeInbound, "")
	r.answer(c)
	r.record(c)
	r.awaitMark()
	recorder := r.recorder(c)
	recorder.markFailed(hangupCauseMediaOrProvider)
	recorder.finish(r.ledger, testFacts(), discard())
	r.firstRead()

	r.startApplication()
	adopted := r.track(c.id, events.CallTypeInbound, "")
	r.answer(adopted)
	r.at(20 * time.Minute)
	r.hangUp(adopted, keptShare())
	r.awaitEnd()
	r.reads(c.id, readAt{29 * time.Minute, "PENDING"}, readAt{31 * time.Minute, "FAILED"})
}

// A caller who hangs up during the closing line, with the transfer marked and
// never made, gets a final state in the ordinary time, whether or not the
// registry had let go of the call when the bot wrote its row.
func TestATransferMarkedAndNeverMadeWaitsTheOrdinaryTime(t *testing.T) {
	for _, isCallGoneFirst := range []bool{true, false} {
		name := "written before the registry let go"
		if isCallGoneFirst {
			name = "written after the registry let go"
		}
		t.Run(name, func(t *testing.T) {
			r := newRecordingRig(t)
			c := r.call(events.CallTypeInbound, "")
			r.answer(c)
			r.record(c)
			r.awaitMark()
			recorder := r.recorder(c)
			recorder.markTransferred("wants a person", "")
			if isCallGoneFirst {
				r.hangUp(c, keptShare())
				r.awaitEnd()
				recorder.finish(r.ledger, testFacts(), discard())
			} else {
				recorder.finish(r.ledger, testFacts(), discard())
				r.hangUp(c, keptShare())
				r.awaitEnd()
			}
			r.firstRead()
			r.reads(c.id, readAt{9 * time.Minute, "PENDING"}, readAt{11 * time.Minute, "FAILED"})
		})
	}
}

// A call that ends while the bot's row is being written finds no row to mark,
// so the bot notes it once the row is there.
func TestACallThatEndsWhileTheBotsRowIsBeingWrittenIsNotLeftWaiting(t *testing.T) {
	r := newRecordingRig(t)
	c := r.call(events.CallTypeInbound, "")
	r.answer(c)
	r.record(c)
	r.awaitMark()
	recorder := r.recorder(c)
	recorder.markHangup()
	r.ledger.beforeInsert = func() {
		r.hangUp(c, keptShare())
		r.awaitEnd() // on a row that does not exist yet
	}
	recorder.finish(r.ledger, testFacts(), discard())
	r.firstRead()
	r.reads(c.id, readAt{9 * time.Minute, "PENDING"}, readAt{11 * time.Minute, "FAILED"})
}

// noMark checks that nothing notes a start on the ledger. The wait can only
// miss a write, never invent one.
func (r *recordingRig) noMark() {
	r.t.Helper()
	select {
	case <-r.ledger.marked:
		r.t.Error("a start of recording was noted on the ledger")
	case <-time.After(200 * time.Millisecond):
	}
}

// With no recording storage there will be no recording, whatever the switch
// records, so a recorded call reads NONE from the first read, whichever path
// writes its row.
func TestWithoutRecordingStorageARecordedCallReadsNone(t *testing.T) {
	for _, tc := range []struct {
		name            string
		isRecordedFirst bool
	}{{"recording before the bot's row", true}, {"recording after the bot's row", false}} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRecordingRig(t)
			r.storage = nil
			r.startApplication()
			c := r.call(events.CallTypeInbound, "")
			r.answer(c)
			if tc.isRecordedFirst {
				r.record(c)
			}
			recorder := r.recorder(c)
			recorder.markTransferred("wants a person", "")
			recorder.finish(r.ledger, testFacts(), discard())
			if got := r.firstRead(); got.RecordingState != "NONE" {
				t.Errorf("bot's row = %s, want NONE", got.RecordingState)
			}
			if !tc.isRecordedFirst {
				r.record(c)
				r.noMark()
				if got := r.read(c.id); got != "NONE" {
					t.Errorf("after the recording started = %s, want NONE", got)
				}
			}
			share := keptShare()
			share.Sec, share.IsStamped = 1, true
			r.hangUp(c, share)
			if got := r.firstRead(); got.RecordingState != "NONE" {
				t.Errorf("human path's row = %s, want NONE", got.RecordingState)
			}
			r.reads(c.id, readAt{time.Hour, "NONE"})
		})
	}
}
