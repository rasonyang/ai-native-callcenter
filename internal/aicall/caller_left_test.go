// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/dayrange"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
	"github.com/rasonyang/ai-native-callcenter/internal/provider/ratemeter"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
	"github.com/rasonyang/ai-native-callcenter/internal/testdb"
	"github.com/rasonyang/ai-native-callcenter/internal/voice"
)

// A caller who hangs up after the bot leg answered and before the bot's session
// started (#1181): a real UAS and orchestrator, the registry and the assembler,
// into one real LedgerStore. The switch reports the hangup to the human path
// and sends its BYE to the bot separately, and a test here chooses the order.
//
// Set AICC_TEST_DATABASE_URL (see internal/testdb) and these run; without it
// they skip.

// didFlows is the assembler's directory: it knows the flow of the number.
type didFlows struct {
	queueNames
	flowID uuid.UUID
}

func (d didFlows) FlowIDByDID(context.Context, string) (*uuid.UUID, error) { return &d.flowID, nil }

// startWindow is where the start of a call is when something ends it.
type startWindow struct {
	name string
	// kinds are the calls placed in it.
	kinds []callKind
	// hold makes every call of the deployment stay in the window until its
	// context ends, and returns what receives one for each call that got there.
	hold func(t *testing.T, cfg *OrchestratorConfig) (reached <-chan struct{})
	// opensSession: a provider session is made before the window.
	opensSession bool
}

// endingModel is a model whose Start waits for the call to end, and returns err
// then, or the context's error when err is nil.
type endingModel struct {
	*fakeModel
	reached chan struct{}
	err     error
}

func (m endingModel) Start(ctx context.Context, _ provider.SessionConfig) error {
	m.reached <- struct{}{}
	<-ctx.Done()
	if m.err != nil {
		return m.err
	}
	return ctx.Err()
}

// manyStarts is a session window with no room, for more than one call.
type manyStarts struct {
	startLog
	reached chan struct{}
}

func (s *manyStarts) AwaitStart(ctx context.Context, _ time.Duration) (start ratemeter.Start, err error) {
	s.reached <- struct{}{}
	<-ctx.Done()
	return start, ctx.Err()
}

// realClient puts the real Realtime client on handler in place of the fake.
func realClient(t *testing.T, cfg *OrchestratorConfig, handler http.HandlerFunc) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	cfg.Profile.Endpoint = "ws" + strings.TrimPrefix(server.URL, "http")
	cfg.Profile.DialTimeout = 3 * time.Second
	t.Setenv(cfg.Profile.APIKeyEnv, "test")
	cfg.Sessions = func(profile provider.Profile, log *slog.Logger) (provider.VoiceSession, error) {
		return provider.New(profile, log)
	}
}

func startWindows() []startWindow {
	return []startWindow{
		{name: "the lookup", kinds: []callKind{campaignCall, inboundCall, outboundCall}, hold: func(t *testing.T, cfg *OrchestratorConfig) <-chan struct{} {
			reached := make(chan struct{}, 16)
			server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				// Read, or the server does not notice that the client has gone.
				_, _ = io.Copy(io.Discard, r.Body)
				reached <- struct{}{}
				<-r.Context().Done()
			}))
			t.Cleanup(server.Close)
			spec, err := flow.Load([]byte(strings.Replace(onStartFlow(withOnStart), `"timeoutMs": 500`, `"timeoutMs": 10000`, 1)))
			if err != nil {
				t.Fatal(err)
			}
			cfg.Flows, cfg.Backend = claimsFlows{spec}, flow.NewBackend(server.URL)
			return reached
		}},
		{name: "the wait for the session window", kinds: []callKind{campaignCall},
			hold: func(_ *testing.T, cfg *OrchestratorConfig) <-chan struct{} {
				starts := &manyStarts{reached: make(chan struct{}, 16)}
				cfg.SessionStarts = starts
				return starts.reached
			}},
		{name: "the handshake", kinds: []callKind{campaignCall, inboundCall, outboundCall}, opensSession: true,
			hold: func(_ *testing.T, cfg *OrchestratorConfig) <-chan struct{} {
				reached := make(chan struct{}, 16)
				cfg.Sessions = func(provider.Profile, *slog.Logger) (provider.VoiceSession, error) {
					return endingModel{fakeModel: newFakeModel(), reached: reached}, nil
				}
				return reached
			}},
		{name: "the real client's handshake, not confirmed", kinds: []callKind{inboundCall}, opensSession: true,
			hold: func(t *testing.T, cfg *OrchestratorConfig) <-chan struct{} {
				reached := make(chan struct{}, 16)
				realClient(t, cfg, func(w http.ResponseWriter, r *http.Request) {
					conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
					if err != nil {
						return
					}
					defer conn.Close()
					_, _, _ = conn.ReadMessage() // session.update
					reached <- struct{}{}
					_, _, _ = conn.ReadMessage()
				})
				return reached
			}},
		// The library does not watch the context here: the dial ends at its
		// budget, after the caller has gone.
		{name: "the real client's handshake, the upgrade not answered", kinds: []callKind{inboundCall}, opensSession: true,
			hold: func(t *testing.T, cfg *OrchestratorConfig) <-chan struct{} {
				reached := make(chan struct{}, 16)
				realClient(t, cfg, func(_ http.ResponseWriter, r *http.Request) {
					reached <- struct{}{}
					<-r.Context().Done()
				})
				return reached
			}},
	}
}

// leftRig is one deployment on a scratch database.
type leftRig struct {
	*cdrRig
	o        *Orchestrator
	sw       *orderedSwitch
	flowID   uuid.UUID
	sessions chan struct{} // one for each provider session made
}

func openLeftStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(t.Context(), testdb.ScratchDSN(t, "callerleft"), 4)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(st.Close)
	if err := st.Migrate(t.Context(), nil, nil); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return st
}

func newLeftRig(t *testing.T, st *store.Store, set func(*OrchestratorConfig)) *leftRig {
	t.Helper()
	spec, err := flow.Load([]byte(claimsFlow))
	if err != nil {
		t.Fatal(err)
	}
	ledger := &gatedLedger{LedgerStore: st.Ledger(), entered: make(chan struct{}, 32),
		release: make(chan struct{}), wrote: make(chan struct{}, 32)}
	close(ledger.release)
	reader := &rowReader{ledger: st.Ledger(), reads: make(chan rowRead, 32)}
	logs := &syncBuffer{}
	reg := telephony.NewRegistry(reader)
	t.Cleanup(reg.Shutdown)
	r := &leftRig{sw: &orderedSwitch{}, flowID: uuid.Must(uuid.NewV7()), sessions: make(chan struct{}, 32),
		cdrRig: &cdrRig{recordingRig: recordingRig{t: t, reg: reg}, ledger: ledger, reader: reader, logs: logs}}
	telephony.NewCoordinator(reg, nil, nil, nil).AttachCDR(
		telephony.NewCDRAssembler(ledger, didFlows{flowID: r.flowID}, nil, slog.New(newJSONHandler(logs))))

	cfg := OrchestratorConfig{
		Catalog: &fakeCatalog{dids: []catalog.DID{
			{ID: uuid.Must(uuid.NewV7()), Number: "95001", Language: "en", FlowID: &r.flowID, IsEnabled: true},
			{ID: uuid.Must(uuid.NewV7()), Number: didNoFlowNoQueue, Language: "en", IsEnabled: true}}},
		Flows:    claimsFlows{spec},
		Switch:   r.sw,
		Profile:  provider.OpenAIProfile(),
		UAS:      voice.DefaultConfig(),
		Ledger:   ledger,
		Timeline: reg,
		Sessions: func(provider.Profile, *slog.Logger) (provider.VoiceSession, error) { return newFakeModel(), nil },
		Logger:   slog.New(newJSONHandler(logs)),
	}
	cfg.UAS.SIPHost, cfg.UAS.SIPPort = "127.0.0.1", 0
	set(&cfg)
	made := cfg.Sessions
	cfg.Sessions = func(p provider.Profile, log *slog.Logger) (provider.VoiceSession, error) {
		r.sessions <- struct{}{}
		return made(p, log)
	}
	if r.o, err = NewOrchestrator(cfg); err != nil {
		t.Fatal(err)
	}
	if err := r.o.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.o.Stop)
	return r
}

const (
	placedHeaders   = "X-Aicc-Placed-To-Customer: true\r\nX-Aicc-Call-Type: OUTBOUND\r\n"
	campaignHeaders = placedHeaders + "X-Aicc-Campaign-Id: c-1\r\nX-Aicc-Attempt-Id: a-1\r\n"
)

// callKind is who placed the call.
type callKind struct {
	name, headers string
	callType      events.CallType
}

var (
	campaignCall = callKind{"campaign", campaignHeaders, events.CallTypeOutbound}
	inboundCall  = callKind{"inbound", "", events.CallTypeInbound}
	outboundCall = callKind{"outbound", placedHeaders, events.CallTypeOutbound}
)

// place puts a call of an id on the switch and sends its bot leg.
func (r *leftRig) place(id uuid.UUID, kind callKind, did string) (switchCall, *invitePeer) {
	r.t.Helper()
	c := r.track(id, kind.callType, "")
	r.answer(c)
	return c, sendInviteWith(r.t, r.o.uas.LocalPort(), "sip-"+c.id.String(),
		"X-Aicc-Did: "+did+"\r\nX-Aicc-Channel-Id: "+c.caller+"\r\nX-AICC-Call-ID: "+c.id.String()+"\r\n"+kind.headers)
}

func (r *leftRig) awaitReached(reached <-chan struct{}) {
	r.t.Helper()
	select {
	case <-reached:
	case <-time.After(5 * time.Second):
		r.t.Fatalf("the start never got there; log:\n%s", r.logs)
	}
}

// oneRow is the call's row as read on its one CALL_CDR, and holds that it was
// written once.
func (r *leftRig) oneRow(c switchCall) store.CDR {
	r.t.Helper()
	got := r.event(c.id)
	if got.err != nil {
		r.t.Fatalf("reading the row on the event: %v", got.err)
	}
	if n := len(r.ledger.wrote); n != 1 {
		r.t.Errorf("%d rows were written, want one", n)
	}
	return got.row
}

func (r *leftRig) checkRow(row store.CDR, cause string, flowID *uuid.UUID) {
	r.t.Helper()
	if row.Status != store.CDRStatusAnswered || row.HangupCause != cause || row.MissedReason != "" {
		r.t.Errorf("row = %s, hangupCause %s, missedReason %q; want ANSWERED, %s and none",
			row.Status, row.HangupCause, row.MissedReason, cause)
	}
	if len(row.Legs) != 1 || row.Legs[0].Kind != "BOT" {
		r.t.Errorf("legs = %+v, want the BOT hop", row.Legs)
	}
	if flowID != nil && (row.FlowID == nil || *row.FlowID != *flowID) {
		r.t.Errorf("flowId = %v, want the number's %s", row.FlowID, flowID)
	}
	if reason, isThere := row.UserData["botReason"]; isThere {
		r.t.Errorf("userData.botReason = %v, want none", reason)
	}
}

func (r *leftRig) moved() []string {
	return slices.DeleteFunc(r.sw.recorded(), func(op string) bool { return strings.HasPrefix(op, "set ") })
}

// The caller leaves in each window. Whether the switch's hangup or the bot's BYE
// is taken in first, there is one row, with the cause of the caller's leg, and
// nobody is rescued.
func TestACallerWhoLeavesBeforeTheBotsSessionStarts(t *testing.T) {
	st := openLeftStore(t)
	for _, w := range startWindows() {
		for _, kind := range w.kinds {
			for _, isBotFirst := range []bool{true, false} {
				order := "the human path hears of it first"
				if isBotFirst {
					order = "the bot hears of it first"
				}
				t.Run(w.name+"/"+kind.name+"/"+order, func(t *testing.T) {
					var reached <-chan struct{}
					r := newLeftRig(t, st, func(cfg *OrchestratorConfig) { reached = w.hold(t, cfg) })
					c, peer := r.place(uuid.Must(uuid.NewV7()), kind, "95001")
					r.awaitReached(reached)

					share := telephony.BotShare{DID: "95001"}
					if isBotFirst {
						peer.bye()
						awaitLogLine(t, r.logs, "the conversation never started; the human path writes this call's row")
						r.hangUp(c, share)
					} else {
						r.hangUp(c, share)
						r.noEvent("before the bot had heard of the hangup")
						if len(r.ledger.entered) != 0 {
							t.Error("the row was written before the bot had heard of the hangup")
						}
						peer.bye()
					}

					r.checkRow(r.oneRow(c), "NORMAL_CLEARING", &r.flowID)
					if ops := r.moved(); len(ops) != 0 {
						t.Errorf("a caller who had gone was rescued: %v", ops)
					}
					if r.logs.count("ai call could not run") != 0 {
						t.Error("the hangup was reported as a call that could not run")
					}
					if n := len(r.sessions); (n != 0) != w.opensSession {
						t.Errorf("%d provider sessions were made", n)
					}
				})
			}
		}
	}
}

// Controls: a start that failed is a failed start, however soon after it the
// caller hangs up.
func TestAStartThatFailedBeforeTheCallerLeft(t *testing.T) {
	st := openLeftStore(t)
	refusal := &provider.StartFailure{Provider: "openai", Err: errors.New("the provider refused the session")}
	for _, tc := range []struct {
		name string
		did  string
		set  func(t *testing.T, cfg *OrchestratorConfig) (reached <-chan struct{})
	}{
		{"the caller hangs up on the prompt", "95001", func(_ *testing.T, cfg *OrchestratorConfig) <-chan struct{} {
			cfg.Sessions = func(provider.Profile, *slog.Logger) (provider.VoiceSession, error) {
				return failingStart{newFakeModel()}, nil
			}
			return nil
		}},
		{"the real client is refused for quota", "95001", func(t *testing.T, cfg *OrchestratorConfig) <-chan struct{} {
			realClient(t, cfg, func(w http.ResponseWriter, r *http.Request) {
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				_ = conn.WriteControl(websocket.CloseMessage,
					websocket.FormatCloseMessage(1007, "Allocated quota exceeded"), time.Now().Add(time.Second))
				_, _, _ = conn.ReadMessage()
			})
			return nil
		}},
		{"the number has no flow", didNoFlowNoQueue, func(*testing.T, *OrchestratorConfig) <-chan struct{} { return nil }},
		// The provider refused while the caller was there; the hangup comes
		// before the start has returned.
		{"the caller hangs up while the failed start is returning", "95001",
			func(_ *testing.T, cfg *OrchestratorConfig) <-chan struct{} {
				reached := make(chan struct{}, 1)
				cfg.Sessions = func(provider.Profile, *slog.Logger) (provider.VoiceSession, error) {
					return endingModel{fakeModel: newFakeModel(), reached: reached, err: refusal}, nil
				}
				return reached
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reached <-chan struct{}
			r := newLeftRig(t, st, func(cfg *OrchestratorConfig) { reached = tc.set(t, cfg) })
			c, peer := r.place(uuid.Must(uuid.NewV7()), inboundCall, tc.did)
			if reached != nil {
				r.awaitReached(reached)
			} else {
				awaitLogLine(t, r.logs, "ai call could not run")
			}
			peer.bye()
			r.hangUp(c, telephony.BotShare{DID: tc.did})
			r.checkRow(r.oneRow(c), telephony.BotStartFailed, &r.flowID)
			if r.logs.count("ai call could not run") != 1 {
				t.Error("the failure was not reported")
			}
		})
	}
}

// Controls: what ends the bot leg in a window is not always the caller. A
// process that shuts down and media that went dead leave the row as it is for
// any bot that did not start.
func TestABotLegTheCallerDidNotEnd(t *testing.T) {
	st := openLeftStore(t)
	// Not the last window, which waits for the dial's budget each time.
	for _, w := range startWindows()[:4] {
		for _, isShutdown := range []bool{true, false} {
			name := "the media watchdog"
			if isShutdown {
				name = "the process shuts down"
			}
			t.Run(w.name+"/"+name, func(t *testing.T) {
				var reached <-chan struct{}
				r := newLeftRig(t, st, func(cfg *OrchestratorConfig) {
					reached = w.hold(t, cfg)
					if !isShutdown {
						cfg.UAS.RTPDeadTimeout = 200 * time.Millisecond
					}
				})
				c, peer := r.place(uuid.Must(uuid.NewV7()), campaignCall, "95001")
				r.awaitReached(reached)
				if isShutdown {
					r.o.Stop()
				} else {
					peer.speak(t, 0, 0x20) // one packet, and no more
					awaitLogLine(t, r.logs, "media went dead")
				}
				awaitLogLine(t, r.logs, "the conversation never started; the human path writes this call's row")
				peer.bye() // the switch's, crossing ours
				r.hangUp(c, telephony.BotShare{DID: "95001"})
				r.checkRow(r.oneRow(c), telephony.BotStartFailed, &r.flowID)
				// A handshake cut short this way is rescued, as it always was:
				// the customer may still be there.
				if n := len(r.moved()); (n != 0) != w.opensSession {
					t.Errorf("switch commands = %v", r.moved())
				}
			})
		}
	}
}

// A run of customers who hang up while the bot is starting, as long as the
// provider breaker's threshold, is no evidence against the provider; a run of
// failed starts is (control).
func TestCustomersWhoLeaveDoNotTripTheProviderBreaker(t *testing.T) {
	const threshold = 5
	for _, w := range startWindows()[:3] {
		t.Run(w.name, func(t *testing.T) {
			if outcomes := runCampaign(t, threshold, w.hold, true); campaign.ProviderBreakerTrips(outcomes, threshold) ||
				!slices.Equal(outcomes, slices.Repeat([]campaign.Outcome{campaign.OutcomeAnswered}, threshold)) {
				t.Errorf("outcomes = %v: want every one ANSWERED and no trip", outcomes)
			}
		})
	}
	t.Run("control: failed starts", func(t *testing.T) {
		failing := func(_ *testing.T, cfg *OrchestratorConfig) <-chan struct{} {
			cfg.Sessions = func(provider.Profile, *slog.Logger) (provider.VoiceSession, error) {
				return failingStart{newFakeModel()}, nil
			}
			return nil
		}
		if outcomes := runCampaign(t, threshold, failing, false); !campaign.ProviderBreakerTrips(outcomes, threshold) {
			t.Errorf("outcomes = %v: a run of failed starts did not trip the breaker", outcomes)
		}
	})
}

// runCampaign places n campaign calls, each an attempt of a real campaign, ends
// each in the window set holds, and returns the outcomes the breaker reads.
func runCampaign(t *testing.T, n int, set func(*testing.T, *OrchestratorConfig) <-chan struct{}, isHeld bool) []campaign.Outcome {
	t.Helper()
	ctx := t.Context()
	st := openLeftStore(t)
	st.OutboundHours = dayrange.Range{Start: 0, End: 24 * 60}
	var reached <-chan struct{}
	r := newLeftRig(t, st, func(cfg *OrchestratorConfig) { reached = set(t, cfg) })

	flowID, err := st.Flows().Create(ctx, "claims-test", "Claims", []byte(claimsFlow))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Flows().Publish(ctx, flowID, "test"); err != nil {
		t.Fatal(err)
	}
	did, err := st.Catalog().CreateDID(ctx, catalog.DID{ID: uuid.Must(uuid.NewV7()), Number: "95001",
		Language: "en", FlowID: &flowID, IsEnabled: true, AllowOutbound: true})
	if err != nil {
		t.Fatal(err)
	}
	c, err := st.Campaigns().Create(ctx, campaign.Campaign{
		ID: uuid.Must(uuid.NewV7()), Name: "left", DIDID: did.ID, TimeZone: "UTC",
		CallingWindow: campaign.CallingWindow{Days: []string{"MON", "TUE", "WED", "THU", "FRI", "SAT", "SUN"},
			Ranges: []campaign.TimeRange{{Start: "09:00", End: "17:00"}}},
		MaxConcurrent: n, RingTimeoutSec: 30, RetryPolicy: campaign.DefaultRetryPolicy()})
	if err != nil {
		t.Fatal(err)
	}
	contacts := make([]campaign.NewContact, n)
	for i := range contacts {
		number := "+1555010" + string(rune('0'+i)) + "000"
		contacts[i] = campaign.NewContact{ID: uuid.Must(uuid.NewV7()), Number: number, NumberRaw: number}
	}
	if _, err := st.Campaigns().ImportContacts(ctx, c.ID, contacts); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Campaigns().Start(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	began := time.Now().Add(-time.Minute)
	for i, contact := range contacts {
		attempt, err := st.Attempts().Begin(ctx, contact.ID, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		call, peer := r.place(attempt.CallID, campaignCall, "95001")
		if isHeld {
			r.awaitReached(reached)
			// Both orders in one run.
			if i%2 == 0 {
				peer.bye()
				r.hangUp(call, telephony.BotShare{DID: "95001"})
			} else {
				r.hangUp(call, telephony.BotShare{DID: "95001"})
				peer.bye()
			}
		} else {
			awaitCount(t, r.logs, "ai call could not run", i+1)
			peer.bye()
			r.hangUp(call, telephony.BotShare{DID: "95001"})
		}
		if got := r.event(call.id); got.err != nil {
			t.Fatal(got.err)
		}
	}
	outcomes, err := st.Dialer().RecentOutcomesSince(ctx, c.ID, began, 100)
	if err != nil {
		t.Fatal(err)
	}
	return outcomes
}

func awaitCount(t *testing.T, logs *syncBuffer, needle string, n int) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); logs.count(needle) < n; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d lines with %q, want %d", logs.count(needle), needle, n)
		}
	}
}
