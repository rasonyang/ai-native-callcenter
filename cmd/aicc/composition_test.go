// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/agents"
	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/config"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/httpapi"
	"github.com/rasonyang/ai-native-callcenter/internal/outbound"
	"github.com/rasonyang/ai-native-callcenter/internal/phonenum"
	"github.com/rasonyang/ai-native-callcenter/internal/postcall"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
	"github.com/rasonyang/ai-native-callcenter/internal/provider/ratemeter"
	"github.com/rasonyang/ai-native-callcenter/internal/sipsession"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
	"github.com/rasonyang/ai-native-callcenter/internal/transcript"
	"github.com/rasonyang/ai-native-callcenter/internal/voice"
)

// Fakes that record what they were handed. None of them re-implements the
// composition: they observe it. A fake that reproduced the wiring would agree
// with a broken run() as readily as a correct one.

type fakeCoordinator struct {
	taps        telephony.Tapper
	audiences   telephony.Audiences
	transcripts telephony.TranscriptStarter
	queues      telephony.QueueCatalog
	cdr         *telephony.CDRAssembler
	// hookWhenCDRAttached is what the registry's finish hook did at the moment
	// AttachCDR was called. The real coordinator *sets* that hook, so a
	// composition that wrapped it first would have its wrapper thrown away —
	// and the wrapper is the transcript's retirement.
	hookWhenCDRAttached func()
	reg                 *telephony.Registry
	// waitingReconciled counts the rebuilds of the waiting line, which only a
	// connect should trigger.
	waitingReconciled int
}

func (f *fakeCoordinator) AttachTaps(t telephony.Tapper) { f.taps = t }

func (f *fakeCoordinator) AttachAudiences(a telephony.Audiences) { f.audiences = a }

func (f *fakeCoordinator) AttachTranscripts(s telephony.TranscriptStarter) { f.transcripts = s }

func (f *fakeCoordinator) AttachQueues(q telephony.QueueCatalog) { f.queues = q }

func (f *fakeCoordinator) ReconcileWaiting(context.Context) { f.waitingReconciled++ }

func (f *fakeCoordinator) AttachCDR(a *telephony.CDRAssembler) {
	f.cdr = a
	if f.reg != nil && f.reg.OnCallFinished != nil {
		hook := f.reg.OnCallFinished
		f.hookWhenCDRAttached = func() { hook(telephony.Snapshot{}) }
	}
}

type fakeAgents struct {
	staffing agents.Staffing
	wrapUps  agents.WrapUpLedger
	drafter  agents.WrapUpDrafter
	synced   int
	// released counts the device-based sign-offs — the half of a reconnect
	// that is only truthful when the registrations were actually read.
	released int
	observed []telephony.Registration
	noted    []string
	// steps is what happened in the order it happened, which is the whole
	// point of one of these tests.
	steps []string
}

func (f *fakeAgents) AttachStaffing(s agents.Staffing)     { f.staffing = s }
func (f *fakeAgents) AttachWrapUps(l agents.WrapUpLedger)  { f.wrapUps = l }
func (f *fakeAgents) AttachDrafter(d agents.WrapUpDrafter) { f.drafter = d }
func (f *fakeAgents) SyncSwitch(context.Context) {
	f.synced++
	// What the switch would be told, in the order it would be told it: the
	// point of the fix is that presence is never mirrored before the phones
	// are known.
	f.steps = append(f.steps, "sync")
}

func (f *fakeAgents) ReleaseAgentsWithoutPhones(context.Context) {
	f.released++
	f.steps = append(f.steps, "release")
}

func (f *fakeAgents) NoteDevice(_ context.Context, ext string, _, _ bool) error {
	f.noted = append(f.noted, ext)
	f.steps = append(f.steps, "note:"+ext)
	return nil
}

// The sweep is tested with the real service, in phone_sweep_test.go.
func (f *fakeAgents) BeginPhoneSweep(context.Context) (time.Time, error) { return time.Time{}, nil }
func (f *fakeAgents) NoteMissingPhones(context.Context, time.Time, []string) ([]string, error) {
	return nil, nil
}
func (f *fakeAgents) AnnounceMissingPhone(context.Context, string) {}
func (f *fakeAgents) ObserveDevice(_ context.Context, ext string, signal agents.DeviceSignal) {
	f.steps = append(f.steps, "observe:"+ext)
	if signal == agents.SignalUnregistered {
		return
	}
	f.observed = append(f.observed, telephony.Registration{
		Extension: ext, IsReachable: signal != agents.SignalUnreachable,
	})
}

type fakeCatalog struct {
	tiersSynced int
	reconciled  []uuid.UUID
}

func (f *fakeCatalog) SyncTiers(context.Context) { f.tiersSynced++ }
func (f *fakeCatalog) ReconcileAgentTiers(_ context.Context, agentID uuid.UUID) {
	f.reconciled = append(f.reconciled, agentID)
}

type fakeAudiences struct {
	set map[uuid.UUID][]uuid.UUID
}

func (f *fakeAudiences) SetAudience(callID uuid.UUID, agentIDs []uuid.UUID, _ events.Involved) {
	if f.set == nil {
		f.set = map[uuid.UUID][]uuid.UUID{}
	}
	f.set[callID] = agentIDs
}

type fakeLink struct {
	onConnect []func(context.Context)
	onLost    []func()
}

func (f *fakeLink) OnConnect(fn func(context.Context)) { f.onConnect = append(f.onConnect, fn) }
func (f *fakeLink) OnLost(fn func())                   { f.onLost = append(f.onLost, fn) }

func (f *fakeLink) connected(ctx context.Context) {
	for _, fn := range f.onConnect {
		fn(ctx)
	}
}

func (f *fakeLink) lost() {
	for _, fn := range f.onLost {
		fn()
	}
}

// systemEvents records what was announced about the system itself.
type systemEvents struct {
	events []events.Event
}

func (s *systemEvents) Publish(_ context.Context, ev events.Event, scope events.Scope) events.Event {
	if scope.IsBroadcast {
		s.events = append(s.events, ev)
	}
	return ev
}

type fakeDrafter struct{}

func (fakeDrafter) DraftWrapUp(uuid.UUID, uuid.UUID, uuid.UUID) {}

// fakeWrapUps stands in for the ledger the beginning of after-call work opens
// a record in.
type fakeWrapUps struct{}

func (fakeWrapUps) OpenWrapUp(context.Context, uuid.UUID, uuid.UUID) error { return nil }

// fakeQueues stands in for the queue configuration the waiting line reads.
type fakeQueues struct{}

func (fakeQueues) QueueByName(context.Context, string) (telephony.QueueSummary, bool) {
	return telephony.QueueSummary{}, false
}

func (fakeQueues) Queues(context.Context) ([]telephony.QueueSummary, error) { return nil, nil }

type fakeTapper struct {
	detachedCalls []uuid.UUID
}

func (f *fakeTapper) Attach(uuid.UUID, *uuid.UUID, *uuid.UUID, string, string) {}
func (f *fakeTapper) Detach(string)                                            {}
func (f *fakeTapper) DetachCall(id uuid.UUID)                                  { f.detachedCalls = append(f.detachedCalls, id) }
func (f *fakeTapper) Pause(string) error                                       { return nil }
func (f *fakeTapper) Resume(string) error                                      { return nil }

type wiringFixture struct {
	comp        composition
	registry    *telephony.Registry
	coordinator *fakeCoordinator
	agents      *fakeAgents
	catalog     *fakeCatalog
	link        *fakeLink
	system      *systemEvents
	taps        *fakeTapper
	audiences   *fakeAudiences
	queues      fakeQueues
	wrapUps     fakeWrapUps
	transcripts *retirer
	cdr         *telephony.CDRAssembler
	regs        []telephony.Registration
	regsErr     error
	regsCalls   int
	// priorFinished and priorRetired stand in for whatever was already
	// listening, so "composes on top" is distinguishable from "replaces".
	priorFinished int
	priorRetired  int
}

func newWiringFixture(t *testing.T) *wiringFixture {
	t.Helper()
	f := &wiringFixture{
		registry:    telephony.NewRegistry(nullPub{}),
		agents:      &fakeAgents{},
		catalog:     &fakeCatalog{},
		link:        &fakeLink{},
		system:      &systemEvents{},
		taps:        &fakeTapper{},
		audiences:   &fakeAudiences{},
		transcripts: &retirer{},
		cdr:         &telephony.CDRAssembler{},
		regs: []telephony.Registration{
			{Extension: "1001", IsReachable: true},
			{Extension: "1002", IsReachable: false},
		},
	}
	t.Cleanup(f.registry.Shutdown)
	f.coordinator = &fakeCoordinator{reg: f.registry}
	f.registry.OnCallFinished = func(telephony.Snapshot) { f.priorFinished++ }
	f.registry.OnCallRetired = func(uuid.UUID) { f.priorRetired++ }

	f.comp = composition{
		Registry:      f.registry,
		Coordinator:   f.coordinator,
		Agents:        f.agents,
		Catalog:       f.catalog,
		Link:          f.link,
		CDR:           f.cdr,
		Queues:        f.queues,
		WrapUps:       f.wrapUps,
		Transcripts:   f.transcripts,
		Audiences:     f.audiences,
		Taps:          f.taps,
		Registrations: func() ([]telephony.Registration, error) { f.regsCalls++; return f.regs, f.regsErr },
		Events:        f.system,
		Log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	return f
}

type nullPub struct{}

func (nullPub) Publish(context.Context, events.Event, events.Scope) events.Event {
	return events.Event{}
}

// Every connection, asserted by identity rather than by "something happened".
//
// This is the test that would have caught three shipped defects, all of the
// same shape: a line in run() that nothing named, so deleting it left the
// build green, the suite green and the system quietly missing a behaviour.
func TestConnectMakesEveryConnection(t *testing.T) {
	t.Parallel()
	f := newWiringFixture(t)
	f.comp.connect()

	t.Run("presence reconciles staffing through the catalog", func(t *testing.T) {
		if f.agents.staffing != agents.Staffing(f.catalog) {
			t.Fatalf("staffing = %#v, want the catalog service", f.agents.staffing)
		}
	})

	t.Run("the switch link has a reconnect handler", func(t *testing.T) {
		if len(f.link.onConnect) == 0 {
			t.Fatal("nothing is registered on the link's reconnect")
		}
	})

	t.Run("the coordinator has the cdr assembler", func(t *testing.T) {
		if f.coordinator.cdr != f.cdr {
			t.Fatalf("cdr = %p, want %p", f.coordinator.cdr, f.cdr)
		}
	})

	t.Run("after-call work opens a record in the ledger", func(t *testing.T) {
		if f.agents.wrapUps != agents.WrapUpLedger(f.wrapUps) {
			t.Fatalf("wrapUps = %#v, want the ledger — without it a finished call "+
				"has a record only when somebody remembered to file one, and "+
				"\"nobody filed\" is indistinguishable from \"still typing\"",
				f.agents.wrapUps)
		}
	})

	t.Run("the wrap-up draft job is attached when there is one", func(t *testing.T) {
		if f.agents.drafter != nil {
			t.Fatalf("a drafter %#v was attached though none was composed", f.agents.drafter)
		}
		with := newWiringFixture(t)
		d := fakeDrafter{}
		with.comp.Drafter = d
		with.comp.connect()
		if with.agents.drafter != agents.WrapUpDrafter(d) {
			t.Fatalf("drafter = %#v, want the composed one — without it no wrap-up is ever drafted", with.agents.drafter)
		}
	})

	t.Run("the coordinator can name a queue", func(t *testing.T) {
		if f.coordinator.queues != telephony.QueueCatalog(f.queues) {
			t.Fatalf("queues = %#v, want the queue configuration — without it "+
				"no caller is ever recorded as waiting and the agent's queue "+
				"panel is empty on a busy queue", f.coordinator.queues)
		}
	})

	t.Run("the coordinator addresses transcripts", func(t *testing.T) {
		if f.coordinator.audiences != telephony.Audiences(f.audiences) {
			t.Fatalf("audiences = %#v, want the transcript registry — without it "+
				"every transcript event is an unscoped system notice",
				f.coordinator.audiences)
		}
	})

	t.Run("the coordinator has the tap", func(t *testing.T) {
		if f.coordinator.taps != telephony.Tapper(f.taps) {
			t.Fatalf("taps = %#v, want the media tap", f.coordinator.taps)
		}
	})

	t.Run("the coordinator opens the transcript actor", func(t *testing.T) {
		want := telephony.TranscriptStarter(transcriptStarter{reg: f.transcripts})
		if f.coordinator.transcripts != want {
			t.Fatalf("transcripts = %#v, want the transcript registry — without it "+
				"a call with no bot phase attaches a tap that the ingest then "+
				"refuses for want of an actor, and the human phase is never "+
				"transcribed", f.coordinator.transcripts)
		}
	})

	t.Run("a finished call retires its transcript without displacing the cdr", func(t *testing.T) {
		f.registry.OnCallFinished(telephony.Snapshot{CallID: uuid.Must(uuid.NewV7())})
		if f.priorFinished != 1 {
			t.Errorf("the existing finish hook ran %d times, want 1 — a CDR is not "+
				"something to lose in order to free a goroutine", f.priorFinished)
		}
		if len(f.transcripts.closed) != 1 {
			t.Errorf("retired %v transcripts, want 1", f.transcripts.closed)
		}
	})

	t.Run("a retired call detaches its taps without displacing what listened", func(t *testing.T) {
		callID := uuid.Must(uuid.NewV7())
		f.registry.OnCallRetired(callID)
		if f.priorRetired != 1 {
			t.Errorf("the existing retire hook ran %d times, want 1", f.priorRetired)
		}
		if len(f.taps.detachedCalls) != 1 || f.taps.detachedCalls[0] != callID {
			t.Errorf("detached %v, want the retired call", f.taps.detachedCalls)
		}
	})
}

// The CDR assembler is attached by way of setting the registry's finish hook,
// so composing the transcript retirement on top of it has to happen after. The
// other order compiles, runs, and silently throws the retirement away.
func TestTheCDRIsAttachedBeforeTheFinishHookIsComposed(t *testing.T) {
	t.Parallel()
	f := newWiringFixture(t)
	f.comp.connect()

	if f.coordinator.hookWhenCDRAttached == nil {
		t.Fatal("AttachCDR was never called with a finish hook in place")
	}
	f.coordinator.hookWhenCDRAttached()
	if len(f.transcripts.closed) != 0 {
		t.Error("the transcript retirement was already composed when AttachCDR ran, " +
			"so the real coordinator would have replaced it")
	}
}

// Transcription off must leave the rest of the composition intact and add
// nothing of its own.
func TestNoTapMeansNoTapConnections(t *testing.T) {
	t.Parallel()
	f := newWiringFixture(t)
	f.comp.Taps = nil
	f.comp.connect()

	if f.coordinator.taps != nil {
		t.Errorf("a tap was attached with transcription off: %#v", f.coordinator.taps)
	}
	f.registry.OnCallRetired(uuid.Must(uuid.NewV7()))
	if f.priorRetired != 1 {
		t.Errorf("the existing retire hook ran %d times, want 1", f.priorRetired)
	}
	if len(f.taps.detachedCalls) != 0 {
		t.Errorf("detached %v with no tap configured", f.taps.detachedCalls)
	}
	// The unconditional half is still wired.
	if f.agents.staffing == nil || len(f.link.onConnect) == 0 ||
		f.coordinator.cdr == nil || f.coordinator.audiences == nil {
		t.Error("turning transcription off dropped a connection that is not its own")
	}
}

// A reconnect rebuilds both directions: what the switch forgot about us, and
// what we never observed about it.
func TestReconnectRebuildsPresenceStaffingAndDevices(t *testing.T) {
	t.Parallel()
	f := newWiringFixture(t)
	f.comp.connect()

	f.link.connected(t.Context())

	if f.agents.synced != 1 {
		t.Errorf("presence synced %d times, want 1", f.agents.synced)
	}
	if f.catalog.tiersSynced != 1 {
		t.Errorf("tiers synced %d times, want 1 — an agent the switch has no tier "+
			"for is offered nothing and the caller abandons", f.catalog.tiersSynced)
	}
	if f.regsCalls != 1 {
		t.Errorf("registrations read %d times, want 1", f.regsCalls)
	}
	// The third fact a reconnect has to rebuild. A queue join is announced
	// once, so a caller handed to a queue while this process was down was
	// announced to nobody — and the fallback that rescues a caller from a
	// dying bot leg fires at exactly that moment.
	if f.coordinator.waitingReconciled != 1 {
		t.Errorf("waiting line rebuilt %d times, want 1 — a caller queued during "+
			"the gap waits where no screen can see them", f.coordinator.waitingReconciled)
	}
	want := []telephony.Registration{
		{Extension: "1001", IsReachable: true},
		{Extension: "1002", IsReachable: false},
	}
	if len(f.agents.observed) != len(want) {
		t.Fatalf("observed %v, want %v", f.agents.observed, want)
	}
	for i, reg := range want {
		if f.agents.observed[i] != reg {
			t.Errorf("observed[%d] = %+v, want %+v", i, f.agents.observed[i], reg)
		}
	}
}

// The half of the reconnect that a failed read must *not* cost us either way.
//
// "This agent's phone is not registered" is a fact only when the switch
// answered. A read that errored hands back nothing, and treating nothing as
// "no phones" signs off every READY agent in the room — mid-call deliveries
// included — because one ESL command failed. An empty list from a switch that
// did answer is the opposite: it means exactly what it says.
func TestDeviceReleaseOnlyRunsWhenTheRegistrationsWereRead(t *testing.T) {
	t.Parallel()
	t.Run("the read failed: nobody is released", func(t *testing.T) {
		f := newWiringFixture(t)
		f.regsErr = errors.New("-ERR not connected")
		f.comp.connect()

		f.link.connected(t.Context())

		if f.agents.released != 0 {
			t.Errorf("released %d times on a failed read, want 0 — a READY agent "+
				"was signed off on the strength of an error", f.agents.released)
		}
		if f.agents.synced != 1 || f.catalog.tiersSynced != 1 || len(f.agents.observed) != 0 {
			t.Errorf("synced presence %d and tiers %d, observed %v — the mirror pass "+
				"is safe either way", f.agents.synced, f.catalog.tiersSynced, f.agents.observed)
		}
	})

	t.Run("the read succeeded and is empty: the release runs", func(t *testing.T) {
		f := newWiringFixture(t)
		f.regs = nil
		f.comp.connect()

		f.link.connected(t.Context())

		if f.agents.released != 1 {
			t.Errorf("released %d times, want 1 — a switch that answered with no "+
				"registrations has told us every phone is gone", f.agents.released)
		}
		// And before the mirror, so each agent is mirrored with the presence
		// the reconciliation already corrected rather than On Break a moment
		// later.
		if got := f.agents.steps; !slices.Equal(got, []string{"release", "sync"}) {
			t.Errorf("steps = %v, want [release sync]", got)
		}
	})
}

// --- the two struct literals -------------------------------------------------

type fakeStreamer struct{}

func (fakeStreamer) Open(context.Context, string) (io.ReadSeekCloser, int64, error) {
	return nil, 0, errors.New("not used")
}

// zeroFields names the fields of v that are still the zero value.
//
// Reflection rather than a written-out list of names because the list is what
// goes stale: a field added to httpapi.Deps or aicall.OrchestratorConfig and
// never plumbed is precisely the failure this is for, and a hand-maintained
// list would be updated by the same commit that forgot to plumb it.
func zeroFields(v any, allowed ...string) []string {
	rv := reflect.ValueOf(v)
	rt := rv.Type()
	var missing []string
	for i := range rt.NumField() {
		if slices.Contains(allowed, rt.Field(i).Name) {
			continue
		}
		if rv.Field(i).IsZero() {
			missing = append(missing, rt.Field(i).Name)
		}
	}
	return missing
}

// Every dependency the HTTP server has is populated.
//
// The literal this replaced could drop any of its twelve lines and still
// compile: Deps.Transcripts is how the transcript snapshot learns what state
// transcription is in, and losing it degrades the panel rather than failing
// anything. Parameters cannot be dropped — that is a compile error — and this
// covers the other direction, a field added to Deps and never plumbed.
func TestEveryHTTPDependencyIsPlumbed(t *testing.T) {
	t.Parallel()
	deps := apiDeps(
		&auth.Service{},
		&events.Hub{},
		&agents.Service{},
		agentDirectory{},
		&telephony.Coordinator{},
		&transcript.Registry{},
		&catalog.Service{},
		&store.ContactStore{},
		&store.DNCStore{},
		&store.TestNumberStore{},
		&campaign.Service{},
		&store.LedgerStore{},
		&store.FlowStore{},
		&store.AccountStore{},
		&telephony.Adapter{},
		fakeStreamer{},
		&store.LedgerStore{},
		&outbound.Service{},
		&store.WebhookStore{},
		httpapi.APIKeys{APIKeyStore: &store.APIKeyStore{}},
		&sipsession.Service{},
		&postcall.Service{},
		http.NewServeMux(),
	)

	if missing := zeroFields(deps); len(missing) > 0 {
		t.Errorf("httpapi.Deps fields left unset: %v — each one silently disables "+
			"the feature it serves", missing)
	}
}

// Same for the AI voice leg. Logger is the orchestrator's own default and is
// named here so that the exemption is a decision on the record rather than a
// gap. Sessions was exempt for the same reason until there was a second client
// to choose between, which only this file can do.
func TestEveryBotDependencyIsPlumbed(t *testing.T) {
	t.Parallel()
	cfg := botConfig(
		botUAS(config.Config{BotSIPHost: "127.0.0.1", BotSIPPort: 6060,
			BotRTPPortLow: 26000, BotRTPPortHigh: 29999,
			BotMaxCalls: 10, BotAllowedPeers: "127.0.0.1",
			BotRTPDeadTimeout: 5 * time.Second, BotFirstMediaTimeout: 30 * time.Second},
			&voice.BotSlots{}),
		&catalog.Service{},
		&store.FlowStore{},
		&telephony.Adapter{},
		&store.LedgerStore{},
		&transcript.Registry{},
		flow.NewBackend("http://127.0.0.1:8080"),
		provider.Profile{Name: "openai"},
		func(store.Callback) {},
		func(uuid.UUID, uuid.UUID) {},
		outbound.NewCallData(),
		&telephony.Registry{},
		&store.AttemptStore{},
		true,
		3*time.Second,
		8*time.Second,
		300*time.Second,
		30*time.Second,
		"/var/tmp/aicc-echo",
		true,
		"86",
		phonenum.FormNational,
		ratemeter.New(nil, ratemeter.Config{}),
		func(uuid.UUID) {},
		time.UTC,
	)

	// The greeting gate is exempt only when unset, which is a real setting
	// (today's behaviour); here it is set, so it has to arrive.
	if missing := zeroFields(cfg, "Logger"); len(missing) > 0 {
		t.Errorf("aicall.OrchestratorConfig fields left unset: %v", missing)
	}
	if missing := zeroFields(cfg.UAS, "Logger"); len(missing) > 0 {
		t.Errorf("voice.Config fields left unset: %v — RTPDeadTimeout at zero "+
			"disables the dead-media check and RTCPInterval at zero disables "+
			"reporting, both without a word", missing)
	}
}

// The two media timeouts must come from configuration: a field dropped in
// botUAS becomes zero, which turns that check off without a word.
func TestBotUASCarriesTheConfiguredMediaTimeouts(t *testing.T) {
	got := botUAS(config.Config{BotRTPDeadTimeout: 8 * time.Second, BotFirstMediaTimeout: 90 * time.Second}, nil)
	if got.RTPDeadTimeout != 8*time.Second || got.FirstMediaTimeout != 90*time.Second {
		t.Errorf("voice.Config timeouts = %s, %s, want the configured 8s and 90s",
			got.RTPDeadTimeout, got.FirstMediaTimeout)
	}

	t.Setenv("AICC_ENV", "dev")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("load defaults: %v", err)
	}
	got = botUAS(cfg, nil)
	if def := voice.DefaultConfig(); got.RTPDeadTimeout != def.RTPDeadTimeout ||
		got.FirstMediaTimeout != def.FirstMediaTimeout {
		t.Errorf("default timeouts diverge: configured %s, %s vs voice defaults %s, %s",
			got.RTPDeadTimeout, got.FirstMediaTimeout, def.RTPDeadTimeout, def.FirstMediaTimeout)
	}
}

// The greeting gate must come from configuration: unset has to stay unset
// (no gate, today's behaviour) and 0 has to stay distinct from it.
func TestBotConfigCarriesTheGreetingMediaWait(t *testing.T) {
	cases := []struct {
		name      string
		value     *string
		wantGated bool
		wantWait  time.Duration
	}{
		{"unset greets immediately", nil, false, 0},
		{"empty is unset", ptr(""), false, 0},
		{"zero waits for media", ptr("0"), true, 0},
		{"a grace waits for media or the grace", ptr("3s"), true, 3 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AICC_ENV", "dev")
			if tc.value == nil {
				t.Setenv("AICC_BOT_GREETING_MEDIA_WAIT", "")
				os.Unsetenv("AICC_BOT_GREETING_MEDIA_WAIT")
			} else {
				t.Setenv("AICC_BOT_GREETING_MEDIA_WAIT", *tc.value)
			}
			cfg, err := config.Load()
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			got := botConfig(botUAS(cfg, nil), nil, nil, nil, nil, nil, nil, provider.Profile{},
				nil, nil, nil, nil, nil, cfg.IsBotGreetingGated, cfg.BotGreetingMediaWait, cfg.BotNoInputTimeout,
				cfg.BotMaxCallDuration, cfg.BotSilenceLimit, cfg.BotEchoDumpDir, cfg.IsBotEchoSuppressionEnabled, cfg.DefaultCountryCode, cfg.OutboundDialForm, nil, nil, cfg.Location())
			if got.IsGreetingGated != tc.wantGated || got.GreetingMediaWait != tc.wantWait {
				t.Errorf("orchestrator gate = %v, %s, want %v, %s",
					got.IsGreetingGated, got.GreetingMediaWait, tc.wantGated, tc.wantWait)
			}
		})
	}
}

// The dead-air timeout must come from configuration, default 8 s.
func TestBotConfigCarriesTheNoInputTimeout(t *testing.T) {
	cases := []struct {
		name  string
		value *string
		want  time.Duration
	}{
		{"unset is the default", nil, 8 * time.Second},
		{"a deployment's value", ptr("15s"), 15 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AICC_ENV", "dev")
			if tc.value == nil {
				t.Setenv("AICC_BOT_NO_INPUT_TIMEOUT", "")
				os.Unsetenv("AICC_BOT_NO_INPUT_TIMEOUT")
			} else {
				t.Setenv("AICC_BOT_NO_INPUT_TIMEOUT", *tc.value)
			}
			cfg, err := config.Load()
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			got := botConfig(botUAS(cfg, nil), nil, nil, nil, nil, nil, nil, provider.Profile{},
				nil, nil, nil, nil, nil, cfg.IsBotGreetingGated, cfg.BotGreetingMediaWait, cfg.BotNoInputTimeout,
				cfg.BotMaxCallDuration, cfg.BotSilenceLimit, cfg.BotEchoDumpDir, cfg.IsBotEchoSuppressionEnabled, cfg.DefaultCountryCode, cfg.OutboundDialForm, nil, nil, cfg.Location())
			if got.NoInput != tc.want {
				t.Errorf("orchestrator NoInput = %s, want %s", got.NoInput, tc.want)
			}
		})
	}
}

// The cap on every call's time limit must come from configuration, default
// 300 s (#637).
func TestBotConfigCarriesTheMaxCallDuration(t *testing.T) {
	cases := []struct {
		name  string
		value *string
		want  time.Duration
	}{
		{"unset is the default", nil, 300 * time.Second},
		{"a deployment's value", ptr("20m"), 20 * time.Minute},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AICC_ENV", "dev")
			if tc.value == nil {
				t.Setenv("AICC_BOT_MAX_CALL_DURATION", "")
				os.Unsetenv("AICC_BOT_MAX_CALL_DURATION")
			} else {
				t.Setenv("AICC_BOT_MAX_CALL_DURATION", *tc.value)
			}
			cfg, err := config.Load()
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			got := botConfig(botUAS(cfg, nil), nil, nil, nil, nil, nil, nil, provider.Profile{},
				nil, nil, nil, nil, nil, cfg.IsBotGreetingGated, cfg.BotGreetingMediaWait, cfg.BotNoInputTimeout,
				cfg.BotMaxCallDuration, cfg.BotSilenceLimit, cfg.BotEchoDumpDir, cfg.IsBotEchoSuppressionEnabled, cfg.DefaultCountryCode,
				cfg.OutboundDialForm, nil, nil, cfg.Location())
			if got.MaxCallDuration != tc.want {
				t.Errorf("orchestrator MaxCallDuration = %s, want %s", got.MaxCallDuration, tc.want)
			}
		})
	}
}

func ptr[T any](v T) *T { return &v }

type recordingPublisher struct {
	events []events.Event
	scopes []events.Scope
}

func (r *recordingPublisher) Publish(_ context.Context, ev events.Event, sc events.Scope) events.Event {
	r.events = append(r.events, ev)
	r.scopes = append(r.scopes, sc)
	return ev
}

// The bot's callback announcement is a broadcast, said rather than inferred.
//
// Under the old hub an empty scope reached everyone, so this worked by
// accident and would have stopped working silently the moment the hub became
// default-deny. It is stated now, and this is what holds it stated.
func TestABotCallbackIsAnnouncedToEveryone(t *testing.T) {
	t.Parallel()
	pub := &recordingPublisher{}
	callID := uuid.Must(uuid.NewV7())

	announceCallback(t.Context(), pub)(store.Callback{CallID: &callID})

	if len(pub.events) != 1 {
		t.Fatalf("published %d events, want 1", len(pub.events))
	}
	if pub.events[0].Type != events.TypeCallbackCreated {
		t.Errorf("published %s, want CALLBACK_CREATED", pub.events[0].Type)
	}
	if !pub.scopes[0].IsBroadcast {
		t.Errorf("scope = %+v, want a broadcast — a default-deny hub delivers "+
			"an unaddressed callback to nobody but supervisors", pub.scopes[0])
	}
}

// Both bot callback events encode the stored callback as the event payload:
// the caller's name is in the JSON exactly when one was given (#135). The
// payload carries store.Callback directly, so this pins its callerName tag
// for announceCallback and settledCallback.
func TestABotCallbackEventCarriesTheCallersNameOnlyWhenOneWasGiven(t *testing.T) {
	t.Parallel()
	callID := uuid.Must(uuid.NewV7())
	eventSources := []struct {
		name      string
		eventType events.Type
		publish   func(context.Context, callbackPublisher) func(store.Callback)
	}{
		{"CALLBACK_CREATED", events.TypeCallbackCreated, announceCallback},
		{"CALLBACK_UPDATED", events.TypeCallbackUpdated, settledCallback},
	}
	cases := []struct {
		name, callerName string
	}{
		{"with a name", "张伟"},
		{"without a name", ""},
	}
	for _, source := range eventSources {
		for _, tc := range cases {
			t.Run(source.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				pub := &recordingPublisher{}
				source.publish(t.Context(), pub)(store.Callback{CallID: &callID, CallerName: tc.callerName})
				if len(pub.events) != 1 {
					t.Fatalf("published %d events, want 1", len(pub.events))
				}
				published := pub.events[0]
				if published.Type != source.eventType {
					t.Fatalf("published %s, want %s", published.Type, source.eventType)
				}
				encoded, err := json.Marshal(published.Payload)
				if err != nil {
					t.Fatalf("marshal %s payload: %v", source.eventType, err)
				}
				var payload struct {
					Callback map[string]json.RawMessage `json:"callback"`
				}
				if err := json.Unmarshal(encoded, &payload); err != nil {
					t.Fatalf("unmarshal %s payload: %v", source.eventType, err)
				}
				raw, ok := payload.Callback["callerName"]
				if tc.callerName == "" {
					if ok {
						t.Errorf("%s payload carries callerName %s for a callback with none, want no key",
							source.eventType, raw)
					}
					return
				}
				if !ok {
					t.Fatalf("%s payload has no callerName key for %q", source.eventType, tc.callerName)
				}
				var got string
				if err := json.Unmarshal(raw, &got); err != nil {
					t.Fatalf("%s payload callerName is not a string: %s", source.eventType, raw)
				}
				if got != tc.callerName {
					t.Errorf("%s payload callerName = %q, want %q", source.eventType, got, tc.callerName)
				}
			})
		}
	}
}

// The start of a conversation is the call's, and nobody on the call is an
// agent — so it goes to whoever sees everything, which is the whole audience
// there is at that moment.
//
// Not a broadcast, unlike a callback: a callback appears on every screen that
// can act on one, and this is a fact about one call that supervision watches.
func TestTheStartOfAConversationIsAnnouncedToSupervision(t *testing.T) {
	t.Parallel()
	pub := &recordingPublisher{}
	callID, flowID := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())

	involved := events.Involved{IsEverySupervisor: true}
	var announced []uuid.UUID
	announceBotSession(t.Context(), pub, func(asked uuid.UUID) events.Involved {
		if asked != callID {
			t.Errorf("asked who call %s involves, want %s", asked, callID)
		}
		return involved
	}, func(told uuid.UUID) {
		// Its actor may have opened after the bridge that last said who the
		// call is for, and its first line comes after this.
		announced = append(announced, told)
	})(callID, flowID)
	if !slices.Equal(announced, []uuid.UUID{callID}) {
		t.Errorf("the transcript was told who follows %v, want call %s", announced, callID)
	}

	if len(pub.events) != 1 {
		t.Fatalf("published %d events, want 1", len(pub.events))
	}
	ev := pub.events[0]
	if ev.Type != events.TypeBotSessionStarted {
		t.Errorf("published %s, want BOT_SESSION_STARTED", ev.Type)
	}
	if ev.CallID == nil || *ev.CallID != callID {
		t.Errorf("callId = %v, want %s", ev.CallID, callID)
	}
	// The flow's database identity, which is what the ledger row will carry
	// and what the flows screen is keyed by — a slug would lead nowhere.
	if ev.Payload["flowId"] != flowID {
		t.Errorf("flowId = %v, want %s", ev.Payload["flowId"], flowID)
	}
	if sc := pub.scopes[0]; sc.IsBroadcast || len(sc.AgentIDs) != 0 || sc.QueueID != nil {
		t.Errorf("scope = %+v, want the zero value — this call has no agent on it, "+
			"and a broadcast would put every bot call on every agent's screen", sc)
	}
	if !reflect.DeepEqual(pub.scopes[0].Involved, involved) {
		t.Errorf("involved = %+v, want the call's own %+v", pub.scopes[0].Involved, involved)
	}
}

// Presence must never be mirrored to the switch before the phones are known.
//
// Presence comes back from the database with them unknown, unknown reads as
// unreachable, and an agent who is perfectly fine therefore computes as On
// Break. Sending that is not a flicker: measured live on 2026-08-23, the queue
// had already begun offering a caller to that agent, the mirror set them On
// Break mid-delivery, and the caller then waited out the queue's no-answer
// delay — eighty seconds — before anybody was tried again.
func TestThePhonesAreKnownBeforePresenceIsMirrored(t *testing.T) {
	t.Parallel()
	f := newWiringFixture(t)
	f.comp.connect()

	f.link.connected(t.Context())

	if len(f.agents.noted) == 0 {
		t.Fatal("no phone was recorded before the mirror")
	}
	firstSync := -1
	for i, step := range f.agents.steps {
		if step == "sync" {
			firstSync = i
			break
		}
	}
	if firstSync < 0 {
		t.Fatal("presence was never mirrored")
	}
	for _, step := range f.agents.steps[:firstSync] {
		if len(step) > 5 && step[:5] == "note:" {
			return // a phone was learned before the mirror: what this is for
		}
	}
	t.Errorf("presence was mirrored before any phone was known: %v", f.agents.steps)
}

// Losing the switch is the one failure an agent can neither see nor work
// around: nothing rings, nothing they press does anything, and until now the
// only sign of it was that nothing happened any more. SYSTEM_LINK has been in
// the contract with nothing producing it, and the hook to hang it on was
// written and never called.
func TestTheScreensAreToldWhenTheSwitchGoesAndComesBack(t *testing.T) {
	t.Parallel()
	f := newWiringFixture(t)
	f.comp.connect()

	f.link.lost()
	f.link.connected(t.Context())

	if len(f.system.events) != 2 {
		t.Fatalf("announced %d system events, want one each way: %+v",
			len(f.system.events), f.system.events)
	}
	lost, back := f.system.events[0], f.system.events[1]
	if lost.Type != events.TypeSystemLink || back.Type != events.TypeSystemLink {
		t.Fatalf("types = %s, %s", lost.Type, back.Type)
	}
	if lost.Payload["isUp"] != false {
		t.Errorf("losing the switch announced isUp=%v", lost.Payload["isUp"])
	}
	if back.Payload["isUp"] != true {
		t.Errorf("getting it back announced isUp=%v", back.Payload["isUp"])
	}
}

// A campaign's progress goes to supervision only: the zero Scope, which the
// hub reads as "subjects that see every call". Not a broadcast, so an agent's
// stream never carries it.
func TestACampaignUpdateIsAnnouncedToSupervisionOnly(t *testing.T) {
	t.Parallel()
	pub := &recordingPublisher{}
	next := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	snap := campaign.Snapshot{CampaignID: uuid.Must(uuid.NewV7()), Status: campaign.StatusRunning,
		Activity: campaign.ActivityWaitingRetry, NextDialAt: &next, InFlight: 2,
		Contacts: campaign.ContactCounts{Total: 10, Active: 7, Done: 3}}

	announceCampaign(t.Context(), pub)(snap)

	if len(pub.events) != 1 || pub.events[0].Type != events.TypeCampaignUpdated {
		t.Fatalf("published %+v", pub.events)
	}
	if pub.scopes[0].IsBroadcast || len(pub.scopes[0].AgentIDs) != 0 || pub.scopes[0].QueueID != nil {
		t.Errorf("scope = %+v, want the zero scope", pub.scopes[0])
	}
	if !pub.scopes[0].Involved.IsEverySupervisor {
		t.Error("a campaign belongs to no team, so it is every supervisor's")
	}
	p := pub.events[0].Payload
	if p["campaignId"] != snap.CampaignID || p["status"] != campaign.StatusRunning || p["inFlight"] != 2 ||
		p["activity"] != campaign.ActivityWaitingRetry || p["nextDialAt"] == nil {
		t.Errorf("payload = %+v", p)
	}
	if _, has := p["pauseReason"]; has {
		t.Error("an empty pauseReason must be absent")
	}
}
