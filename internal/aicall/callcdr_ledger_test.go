// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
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

// What a client gets that reads a call's row on CALL_CDR, when a bot was on the
// call (#1063): the registry, the assembler and a bot session run by the
// orchestrator on a real UAS, into one real LedgerStore.
//
// Set AICC_TEST_DATABASE_URL (see internal/testdb) and these run; without it
// they skip.

// gatedLedger is the real ledger with every write of a row held back until the
// test lets it go.
type gatedLedger struct {
	*store.LedgerStore
	entered chan struct{}
	release chan struct{}
	wrote   chan struct{}
	// err, when set, is what each write ends with, and no row is written.
	err error
}

func (l *gatedLedger) InsertCDR(ctx context.Context, cdr store.CDR) error {
	l.entered <- struct{}{}
	<-l.release
	defer func() { l.wrote <- struct{}{} }()
	if l.err != nil {
		return l.err
	}
	return l.LedgerStore.InsertCDR(ctx, cdr)
}

type rowRead struct {
	callID uuid.UUID
	row    store.CDR
	err    error
}

// rowReader follows the stream and reads the row on every CALL_CDR, before
// anything else can happen.
type rowReader struct {
	ledger *store.LedgerStore
	reads  chan rowRead
}

func (r *rowReader) Publish(ctx context.Context, ev events.Event, _ events.Scope) events.Event {
	if ev.Type == events.TypeCallCDR {
		row, err := r.ledger.GetCDR(ctx, *ev.CallID)
		r.reads <- rowRead{*ev.CallID, row, err}
	}
	return ev
}

type cdrRig struct {
	recordingRig // the switch's side of a call
	ledger       *gatedLedger
	reader       *rowReader
	logs         *syncBuffer
}

func newCDRRig(t *testing.T) *cdrRig {
	t.Helper()
	st, err := store.Open(t.Context(), testdb.ScratchDSN(t, "callcdr"), 4)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(st.Close)
	if err := st.Migrate(t.Context(), nil, nil); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	ledger := &gatedLedger{LedgerStore: st.Ledger(), entered: make(chan struct{}, 4),
		release: make(chan struct{}), wrote: make(chan struct{}, 4)}
	reader := &rowReader{ledger: st.Ledger(), reads: make(chan rowRead, 4)}
	logs := &syncBuffer{}
	reg := telephony.NewRegistry(reader)
	t.Cleanup(reg.Shutdown)
	reg.MaxCallSpan = switchMaximum
	telephony.NewCoordinator(reg, nil, nil, nil).AttachCDR(
		telephony.NewCDRAssembler(ledger, queueNames{}, nil, slog.New(newJSONHandler(logs))))
	return &cdrRig{recordingRig: recordingRig{t: t, reg: reg}, ledger: ledger, reader: reader, logs: logs}
}

// failingStart is a provider whose session cannot be opened.
type failingStart struct{ *fakeModel }

func (failingStart) Start(context.Context, provider.SessionConfig) error {
	return errors.New("the provider refused the handshake")
}

// session runs a bot session on c until end is called. until is the log line
// that says the session has got as far as the test wants.
func (r *cdrRig) session(c switchCall, model provider.VoiceSession, headers, until string) (end func()) {
	r.t.Helper()
	spec, err := flow.Load([]byte(claimsFlow))
	if err != nil {
		r.t.Fatal(err)
	}
	flowID := uuid.Must(uuid.NewV7())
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
		Sessions: func(provider.Profile, *slog.Logger) (provider.VoiceSession, error) { return model, nil },
		Logger:   slog.New(newJSONHandler(r.logs)),
	})
	if err != nil {
		r.t.Fatal(err)
	}
	if err := o.Start(); err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(o.Stop)
	sendInviteWith(r.t, o.uas.LocalPort(), "sip-"+c.id.String(),
		"X-Aicc-Did: 95001\r\nX-Aicc-Channel-Id: "+c.caller+"\r\nX-AICC-Call-ID: "+c.id.String()+"\r\n"+headers)
	awaitLogLine(r.t, r.logs, until)
	return o.Stop
}

func (r *cdrRig) await(ch chan struct{}, what string) {
	r.t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		r.t.Fatalf("%s never happened", what)
	}
}

// noEvent holds that CALL_CDR has not been sent. The wait can only miss one.
func (r *cdrRig) noEvent(while string) {
	r.t.Helper()
	select {
	case got := <-r.reader.reads:
		r.t.Errorf("CALL_CDR was sent %s; a client reading on it got status %q, error %v", while, got.row.Status, got.err)
	case <-time.After(100 * time.Millisecond):
	}
}

// event is the one CALL_CDR of the call, which must not have come from the wait
// for the bot's session running out. The deadline is past that bound, so an
// event that did come from it is told apart from none.
func (r *cdrRig) event(callID uuid.UUID) rowRead {
	r.t.Helper()
	var got rowRead
	select {
	case got = <-r.reader.reads:
	case <-time.After(20 * time.Second):
		r.t.Fatal("CALL_CDR was never sent")
	}
	if got.callID != callID {
		r.t.Errorf("CALL_CDR for %s, want %s", got.callID, callID)
	}
	if n := r.logs.count("CALL_CDR is sent without waiting"); n != 0 {
		r.t.Error("the event waited for its bound")
	}
	r.noEvent("a second time")
	return got
}

// isFinal holds that what the client read on the event is what the ledger still
// says once everything about the call is over, and that the call has ended.
func (r *cdrRig) isFinal(got rowRead, status, legKind string) {
	r.t.Helper()
	if got.err != nil {
		r.t.Fatalf("reading the row on the event: %v", got.err)
	}
	if got.row.Status != status || len(got.row.Legs) == 0 || got.row.Legs[len(got.row.Legs)-1].Kind != legKind {
		r.t.Errorf("read on the event: %s, legs %+v; want %s ending in %s", got.row.Status, got.row.Legs, status, legKind)
	}
	if got.row.CallEndsByAt.After(time.Now()) {
		r.t.Errorf("the row read as that of a call still up, until %s", got.row.CallEndsByAt)
	}
	later, err := r.ledger.GetCDR(context.Background(), got.callID)
	if err != nil {
		r.t.Fatal(err)
	}
	if !reflect.DeepEqual(got.row, later) {
		r.t.Errorf("read on the event:\n%+v\nread afterwards:\n%+v", got.row, later)
	}
}

// A call the bot kept has the row its session writes, which can be before the
// switch reports the last hangup or after it. Whichever it is, a client that
// reads on CALL_CDR gets that row.
func TestTheCDREventOfACallTheBotKeptComesAfterTheBotsRow(t *testing.T) {
	const started = "ai conversation started"

	t.Run("ended by the bot, its row written before the last hangup", func(t *testing.T) {
		r := newCDRRig(t)
		close(r.ledger.release)
		c := r.call(events.CallTypeInbound, "")
		r.answer(c)
		r.session(c, newFakeModel(), "", started)()
		r.await(r.ledger.wrote, "the bot's row")
		r.noEvent("before the call had ended")
		r.hangUp(c, keptShare())
		r.isFinal(r.event(c.id), store.CDRStatusAnswered, "BOT")
	})

	t.Run("ended by the bot, its row still being written at the last hangup", func(t *testing.T) {
		r := newCDRRig(t)
		c := r.call(events.CallTypeInbound, "")
		r.answer(c)
		r.session(c, newFakeModel(), "", started)()
		r.await(r.ledger.entered, "the write of the bot's row")
		r.hangUp(c, keptShare())
		r.noEvent("while the bot's row was being written")
		close(r.ledger.release)
		r.isFinal(r.event(c.id), store.CDRStatusAnswered, "BOT")
	})

	t.Run("ended by the caller, the bot's session ending after the last hangup", func(t *testing.T) {
		r := newCDRRig(t)
		c := r.call(events.CallTypeInbound, "")
		r.answer(c)
		end := r.session(c, newFakeModel(), "", started)
		r.hangUp(c, keptShare())
		r.noEvent("while the bot's session was still running")
		end()
		r.await(r.ledger.entered, "the write of the bot's row")
		r.noEvent("while the bot's row was being written")
		close(r.ledger.release)
		r.isFinal(r.event(c.id), store.CDRStatusAnswered, "BOT")
	})

	t.Run("the bot's write fails", func(t *testing.T) {
		r := newCDRRig(t)
		r.ledger.err = errors.New("the database is away")
		c := r.call(events.CallTypeInbound, "")
		r.answer(c)
		end := r.session(c, newFakeModel(), "", started)
		r.hangUp(c, keptShare())
		end()
		r.await(r.ledger.entered, "the write of the bot's row")
		r.noEvent("before the write had failed")
		close(r.ledger.release)
		if got := r.event(c.id); got.err == nil {
			t.Errorf("a row was there (%s), and the write had failed", got.row.Status)
		}
	})
}

// Where the bot's session writes no row, the event comes with the assembler's:
// it does not run into the bound on the wait for the session.
func TestTheCDREventOfACallTheBotWritesNoRowOf(t *testing.T) {
	for _, tc := range []struct {
		name      string
		callType  events.CallType
		extension string
		model     provider.VoiceSession
		headers   string
		until     string
		share     telephony.BotShare
	}{
		{"a session that never started", events.CallTypeInbound, "", failingStart{newFakeModel()}, "",
			"ai call could not run", telephony.BotShare{DID: "95001"}},
		{"a call an agent placed to a bot", events.CallTypeOutbound, "1008", newFakeModel(),
			"X-Aicc-Call-Type: OUTBOUND\r\n", "ai conversation started", keptShare()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newCDRRig(t)
			c := r.call(tc.callType, tc.extension)
			r.answer(c)
			end := r.session(c, tc.model, tc.headers, tc.until)
			r.hangUp(c, tc.share)
			end()
			r.await(r.ledger.entered, "the write of the assembler's row")
			r.noEvent("while the assembler's row was being written")
			close(r.ledger.release)
			r.isFinal(r.event(c.id), store.CDRStatusAnswered, "BOT")
			if n := len(r.ledger.entered); n != 0 {
				t.Errorf("%d more rows were written, want the assembler's alone", n)
			}
		})
	}
}
