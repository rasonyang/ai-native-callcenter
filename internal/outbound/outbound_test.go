// SPDX-License-Identifier: Apache-2.0

package outbound

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/config"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
)

//
// Limiter.
//

// The bucket must pace above-rate bursts to the configured rate instead of
// letting them slam the switch's sessions-per-second cliff.
func TestLimiterPacesToTheConfiguredRate(t *testing.T) {
	t.Parallel()
	limiter := NewLimiter(100)

	// Virtual time: the limiter sleeps by advancing a fake clock, so the
	// test asserts pacing math without waiting real seconds.
	var mu sync.Mutex
	now := time.Unix(0, 0)
	limiter.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	limiter.sleep = func(_ context.Context, d time.Duration) error {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(d)
		return nil
	}
	limiter.lastFill = now
	limiter.tokens = limiter.burst

	for i := 0; i < 250; i++ {
		if err := limiter.Take(context.Background()); err != nil {
			t.Fatal(err)
		}
	}

	mu.Lock()
	elapsed := now.Sub(time.Unix(0, 0))
	mu.Unlock()
	// 250 takes at 100/s with 100 burst: the first 100 are free, the next
	// 150 cost 1.5 virtual seconds.
	if elapsed < 1400*time.Millisecond || elapsed > 1700*time.Millisecond {
		t.Errorf("250 originates took %v of virtual time, want ≈1.5s", elapsed)
	}
}

func TestLimiterDoesNotDelayUnderTheRate(t *testing.T) {
	t.Parallel()
	limiter := NewLimiter(100)
	slept := false
	limiter.sleep = func(context.Context, time.Duration) error {
		slept = true
		return nil
	}
	for i := 0; i < 100; i++ {
		if err := limiter.Take(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if slept {
		t.Error("a burst within the rate was delayed")
	}
}

func TestLimiterHonoursContextCancel(t *testing.T) {
	t.Parallel()
	limiter := NewLimiter(1)
	_ = limiter.Take(context.Background()) // drain the single token

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := limiter.Take(ctx); err == nil {
		t.Error("a cancelled context still took a token")
	}
}

//
// Service.
//

type originated struct {
	partyID  uuid.UUID
	endpoint string
	vars     map[string]string
}

type bridged struct {
	channelID string
	endpoint  string
	vars      map[string]string
	fallback  telephony.BotFallback
}

type transferred struct {
	channelID string
	extension string
	context   string
}

type fakeSwitch struct {
	mu         sync.Mutex
	originates []originated
	bridges    []bridged
	transfers  []transferred
	hangups    []hungUp
	vars       [][3]string
	// order is every recording start and bridge, in the order the switch
	// received them; recordings are the starts alone.
	order      []string
	recordings []recorded
	recordErr  error
	// channelUp overrides what ChannelExists answers for a channel, and
	// existsErr makes it fail; existsAsked is every channel it was asked
	// about.
	channelUp   map[string]bool
	existsErr   error
	existsAsked []string
	// bridgeErr is what a bridge answers, after it is recorded as sent.
	bridgeErr error
}

// ChannelExists answers as a switch would: a leg this fake hung up is gone,
// any other is up, unless the test said otherwise.
func (f *fakeSwitch) ChannelExists(channelID string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.existsAsked = append(f.existsAsked, channelID)
	if f.existsErr != nil {
		return false, f.existsErr
	}
	if up, ok := f.channelUp[channelID]; ok {
		return up, nil
	}
	for _, h := range f.hangups {
		if h.channelID == channelID {
			return false, nil
		}
	}
	return true, nil
}

func (f *fakeSwitch) AreBridged(string, string) (bool, error) { return false, nil }

type recorded struct{ channelID, key string }

func (f *fakeSwitch) StartCallRecording(channelID, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.order = append(f.order, "record")
	f.recordings = append(f.recordings, recorded{channelID, key})
	return f.recordErr
}

type hungUp struct{ channelID, cause string }

func (f *fakeSwitch) Hangup(channelID, cause string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hangups = append(f.hangups, hungUp{channelID, cause})
	return nil
}

func (f *fakeSwitch) hangupList() []hungUp {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]hungUp(nil), f.hangups...)
}

func (f *fakeSwitch) TransferToExtension(channelID, extension, context string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.transfers = append(f.transfers, transferred{channelID, extension, context})
	return nil
}

func (f *fakeSwitch) transferCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.transfers)
}

func (f *fakeSwitch) lastTransfer() transferred {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.transfers[len(f.transfers)-1]
}

func (f *fakeSwitch) Originate(partyID uuid.UUID, endpoint string, vars map[string]string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.originates = append(f.originates, originated{partyID, endpoint, vars})
	return "job-1", nil
}

func (f *fakeSwitch) BridgeToBot(channelID string, _ uuid.UUID, endpoint string, vars map[string]string, fallback telephony.BotFallback) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bridges = append(f.bridges, bridged{channelID, endpoint, vars, fallback})
	f.order = append(f.order, "bridge")
	return f.bridgeErr
}

func (f *fakeSwitch) SetVariable(channelID, name, value string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.vars = append(f.vars, [3]string{channelID, name, value})
	return nil
}

func (f *fakeSwitch) Endpoint(ext string) string { return "user/" + ext + "@test" }

func (f *fakeSwitch) lastOriginate() originated {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.originates[len(f.originates)-1]
}

func (f *fakeSwitch) bridgeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.bridges)
}

func (f *fakeSwitch) lastBridge() bridged {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bridges[len(f.bridges)-1]
}

// fakeNumbers is the switch's own numbers: provisioned extensions and queue
// extension numbers. err simulates a store failure.
type fakeNumbers struct {
	internal map[string]bool
	err      error
}

func (f fakeNumbers) IsInternalNumber(_ context.Context, n string) (bool, error) {
	return f.internal[n], f.err
}

func provisioned(numbers ...string) fakeNumbers {
	m := map[string]bool{}
	for _, n := range numbers {
		m[n] = true
	}
	return fakeNumbers{internal: m}
}

type fakeDIDs []catalog.DID

func (f fakeDIDs) DIDs(context.Context) ([]catalog.DID, error) { return f, nil }

func testService(t *testing.T, sw *fakeSwitch, history map[uuid.UUID]bool) *Service {
	t.Helper()
	return testServiceWithEndpoint(t, sw, history, "sofia/gateway/pstn_gateway/%s")
}

// testServiceWithEndpoint builds a service that reaches carriers the way the
// given format says. A deployment must state one; there is no default worth
// guessing (C47).
func testServiceWithEndpoint(t *testing.T, sw *fakeSwitch,
	history map[uuid.UUID]bool, endpointFormat string) *Service {
	t.Helper()
	flowID := uuid.Must(uuid.NewV7())
	// One number that answers and one the deployment dials out from: a
	// click-to-dial is refused without the second, by design (D9).
	dids := fakeDIDs{
		{Number: "95012", Language: "zh", FlowID: &flowID, IsEnabled: true, AllowInbound: true, AllowOutbound: true},
		{Number: "95011", Language: "en", IsEnabled: true,
			AllowOutbound: true, IsDefaultOutbound: true},
	}
	return New(Config{EndpointFormat: endpointFormat}, sw, dids, provisioned("1007", "1002", "1008", "7001"),
		func(_ context.Context, id uuid.UUID) (bool, error) { return history[id], nil },
		func(uuid.UUID) bool { return false },
		slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// answerOnly is the leg's CHANNEL_ANSWER and nothing else: the originate has
// not reported yet, so the continuation must not run (#333).
func answerOnly(s *Service, channelID string) {
	s.HandleSwitchEvent(telephony.SwitchEvent{
		Kind: telephony.KindChannelAnswer, ChannelID: channelID,
	})
}

// released is the originate's +OK for a leg, carrying only the leg it named
// (JobChannelID), as the switch reports it to every listener.
func released(s *Service, channelID string) {
	s.HandleSwitchEvent(telephony.SwitchEvent{
		Kind: telephony.KindBackgroundJob, JobChannelID: channelID, IsJobOK: true,
	})
}

// answer is a leg that answered and whose originate then finished: the moment
// its continuation runs.
func answer(s *Service, channelID string) {
	answerOnly(s, channelID)
	released(s, channelID)
}

// waitBound is the backstop every poll-wait in this package shares (#584).
// Each wait below polls for an event that arrives as soon as the service has
// done the work, so the bound only decides a genuinely missing event — under
// stress load on a few busy CPUs the event can take far longer than an idle
// machine suggests.
const waitBound = 90 * time.Second

func waitTransfers(t *testing.T, sw *fakeSwitch, want int) {
	t.Helper()
	deadline := time.Now().Add(waitBound)
	for time.Now().Before(deadline) {
		if sw.transferCount() >= want {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("transfer count never reached %d", want)
}

func waitBridges(t *testing.T, sw *fakeSwitch, want int) {
	t.Helper()
	deadline := time.Now().Add(waitBound)
	for time.Now().Before(deadline) {
		if sw.bridgeCount() >= want {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("bridge count never reached %d", want)
}

// Click-to-dial rings the agent first and bridges out only on their answer,
// with the minted call id riding every leg.
// A call the agent placed themselves has to be visible to mod_callcenter, or
// its queues go on offering them calls while they are already talking.
//
// The module only tracks what it dispatched: agents.state stays Waiting for
// anything else, and the phone is left to say no — 486, which costs a busy
// delay, or 480 on the slot race, which the module counts as a call the agent
// failed to answer. external_calls_count is the field it keeps for this and
// skip-agents-with-external-calls reads it by default; nothing was writing it.
//
// The name is asserted, not just that something was tracked: callcenter_track
// logs a warning and does nothing for an agent it cannot find, so a wrong name
// fails silently and leaves exactly the behaviour this removes.
func TestAnAgentsOwnCallIsTrackedSoQueuesLeaveThemAlone(t *testing.T) {
	t.Parallel()
	sw := &fakeSwitch{}
	s := testService(t, sw, nil)

	if _, err := s.Dial(context.Background(), AgentDialRequest{AgentExtension: "1008", To: "13912345678", CallcenterName: "agent-wei"}); err != nil {
		t.Fatal(err)
	}
	got := sw.lastOriginate().vars["execute_on_ring"]
	if got != "callcenter_track agent-wei" {
		t.Errorf("execute_on_ring = %q, want callcenter_track naming the agent", got)
	}
}

// An agent the switch has no name for still gets their call. Decorating a
// command is not a reason to refuse one.
func TestADialGoesOutEvenWhenTheSwitchHasNoNameForTheAgent(t *testing.T) {
	t.Parallel()
	sw := &fakeSwitch{}
	s := testService(t, sw, nil)

	if _, err := s.Dial(context.Background(), AgentDialRequest{AgentExtension: "1008", To: "13912345678", CallcenterName: ""}); err != nil {
		t.Fatalf("the dial was refused because the agent had no callcenter name: %v", err)
	}
	if got, tracked := sw.lastOriginate().vars["execute_on_ring"]; tracked {
		t.Errorf("execute_on_ring = %q, want nothing to track", got)
	}
	answer(s, sw.lastOriginate().partyID.String())
	waitTransfers(t, sw, 1)
}

func TestDialIsAgentFirst(t *testing.T) {
	t.Parallel()
	sw := &fakeSwitch{}
	s := testService(t, sw, nil)

	callID, err := s.Dial(context.Background(), AgentDialRequest{AgentExtension: "1001", To: "13912345678", CallcenterName: "agent-1001"})
	if err != nil {
		t.Fatal(err)
	}

	first := sw.lastOriginate()
	if first.endpoint != "user/1001@test" {
		t.Errorf("first leg went to %q, want the agent", first.endpoint)
	}
	if first.vars["export_vars"] != "aicc_call_id" {
		t.Errorf("export_vars = %q, want aicc_call_id — the trunk leg inherits the call id at the bridge, or a failed dial writes two rows", first.vars["export_vars"])
	}
	if first.vars["aicc_call_id"] != callID.String() {
		t.Error("the agent leg does not carry the minted call id")
	}
	if first.vars["sip_auto_answer"] != "true" {
		t.Error("the agent clicked; their leg should auto-answer")
	}
	// Only theirs: the header it becomes is copied onto every leg dialled
	// from this one, and a transfer target answered with no ring (#266).
	if got := first.vars["execute_on_answer"]; got != "unset sip_h_Call-Info" {
		t.Errorf("execute_on_answer = %q, want the auto-answer header cleared before the call goes anywhere", got)
	}
	// The next leg inherits this one's codec, and a G.711-only phone rejects
	// an inherited opus offer outright (found live).
	if pin := first.vars["absolute_codec_string"]; pin != "PCMU" {
		t.Errorf("agent leg codec pin = %q, want PCMU", pin)
	}
	if sw.transferCount() != 0 {
		t.Fatal("the customer was dialed before the agent answered")
	}

	answer(s, first.partyID.String())
	waitTransfers(t, sw, 1)
	move := sw.lastTransfer()
	if move.channelID != first.partyID.String() {
		t.Error("the transfer did not ride the agent's channel")
	}
	if move.extension != "13912345678" {
		t.Errorf("transferred to %q, want the destination itself", move.extension)
	}
	// The dialplan owns routing: an extension stays internal, a carrier
	// number leaves through its gateway. Naming an endpoint here would be a
	// second copy of that decision. The dialplan in question is aicc's own —
	// the stock one defines none of these extensions (design 01 §7 D6a).
	if move.context != "aicc" {
		t.Errorf("context = %q, want aicc's own dialplan", move.context)
	}
	if sw.bridgeCount() != 0 {
		t.Error("click-to-dial built a bridge instead of using the dialplan")
	}
}

// A declined agent leg must not dial the customer at all.
func TestDialDoesNothingWhenTheAgentDeclines(t *testing.T) {
	t.Parallel()
	sw := &fakeSwitch{}
	s := testService(t, sw, nil)

	if _, err := s.Dial(context.Background(), AgentDialRequest{AgentExtension: "1001", To: "13912345678", CallcenterName: "agent-1001"}); err != nil {
		t.Fatal(err)
	}
	leg := sw.lastOriginate().partyID.String()
	s.HandleSwitchEvent(telephony.SwitchEvent{
		Kind: telephony.KindChannelHangup, ChannelID: leg,
	})
	answer(s, leg) // a late answer event for the same channel
	time.Sleep(20 * time.Millisecond)

	if sw.transferCount() != 0 {
		t.Error("a declined dial still rang the customer")
	}
	if s.PendingCount() != 0 {
		t.Error("the declined leg leaked a pending entry")
	}
}

// AI outbound: originate to the customer; on answer, bridge into the bot
// gateway with the same correlation headers an inbound call carries — plus
// the direction, which the recorder must not guess.
func TestDialAIBridgesTheAnsweredCustomerToTheBot(t *testing.T) {
	t.Parallel()
	sw := &fakeSwitch{}
	s := testService(t, sw, nil)

	callID, err := s.DialAI(context.Background(), AIDialRequest{To: "13912345678", DIDNumber: "95012"})
	if err != nil {
		t.Fatal(err)
	}

	first := sw.lastOriginate()
	if !strings.Contains(first.endpoint, "13912345678") {
		t.Errorf("originate went to %q, want the customer", first.endpoint)
	}
	if first.vars["origination_caller_id_number"] != "95012" {
		t.Error("the customer should see the DID calling")
	}

	answer(s, first.partyID.String())
	waitBridges(t, sw, 1)
	bridge := sw.lastBridge()
	if !strings.Contains(bridge.endpoint, "aicc_bot/95012") {
		t.Errorf("bridge endpoint %q is not the bot gateway entry", bridge.endpoint)
	}
	for header, want := range map[string]string{
		"sip_h_X-AICC-Call-ID":    callID.String(),
		"sip_h_X-AICC-DID":        "95012",
		"sip_h_X-AICC-Language":   "zh",
		"sip_h_X-AICC-Channel-ID": first.partyID.String(),
		"sip_h_X-AICC-Call-Type":  "OUTBOUND",
		"aicc_did":                "95012",
	} {
		if bridge.vars[header] != want {
			t.Errorf("%s = %q, want %q", header, bridge.vars[header], want)
		}
	}
}

// A retry with the same call id never redials a finished or running call.
func TestDialAIIsIdempotentAgainstTheLedger(t *testing.T) {
	t.Parallel()
	callID := uuid.Must(uuid.NewV7())
	sw := &fakeSwitch{}
	s := testService(t, sw, map[uuid.UUID]bool{callID: true})

	if _, err := s.DialAI(context.Background(), AIDialRequest{
		CallID: callID, To: "13912345678", DIDNumber: "95012",
	}); err != ErrAlreadyPlaced {
		t.Fatalf("err = %v, want ErrAlreadyPlaced", err)
	}
	if len(sw.originates) != 0 {
		t.Error("a finished call was redialed")
	}
}

// The same guard on the click-to-dial path, where it protects something more
// visible than a duplicate ledger row: a system that timed out and retried
// would otherwise raise the agent's phone a second time while they are still
// talking on the first call.
func TestAClickToDialIsIdempotentAgainstTheLedger(t *testing.T) {
	t.Parallel()
	callID := uuid.Must(uuid.NewV7())
	sw := &fakeSwitch{}
	s := testService(t, sw, map[uuid.UUID]bool{callID: true})

	got, err := s.Dial(context.Background(), AgentDialRequest{
		CallID: callID, AgentExtension: "1009", To: "13912345678",
	})
	if err != ErrAlreadyPlaced {
		t.Fatalf("err = %v, want ErrAlreadyPlaced", err)
	}
	if got != callID {
		t.Errorf("callID = %v, want the retry to be pointed at the call it named", got)
	}
	if len(sw.originates) != 0 {
		t.Error("the agent's phone was rung a second time for a call already placed")
	}
}

// Without a client-minted id there is nothing to be idempotent against, and
// the call still has to go out: a browser that clicks dial mints no id.
func TestAClickToDialWithoutAnIDStillGoesOut(t *testing.T) {
	t.Parallel()
	sw := &fakeSwitch{}
	s := testService(t, sw, nil)

	callID, err := s.Dial(context.Background(), AgentDialRequest{
		AgentExtension: "1009", To: "13912345678",
	})
	if err != nil {
		t.Fatal(err)
	}
	if callID == uuid.Nil {
		t.Error("the call was placed without an identity")
	}
	if len(sw.originates) != 1 {
		t.Errorf("originates = %d, want the agent's phone rung once", len(sw.originates))
	}
}

// A pinned loopback dies with DESTINATION_OUT_OF_ORDER before routing (found
// live): the G.711 pin may only ride legs that leave through sofia.
func TestCodecPinNeverRidesLoopbackLegs(t *testing.T) {
	t.Parallel()
	sw := &fakeSwitch{}
	// Named rather than defaulted: there is no loopback default any more, and
	// no deployment should choose one (C47). The rule under test is about the
	// pin, which may only ride a leg that leaves through sofia whatever the
	// endpoint happens to be.
	s := testServiceWithEndpoint(t, sw, nil, "loopback/%s/aicc/XML")

	_, err := s.DialAI(context.Background(), AIDialRequest{To: "13912345678", DIDNumber: "95012"})
	if err != nil {
		t.Fatal(err)
	}
	first := sw.lastOriginate()
	if _, pinned := first.vars["absolute_codec_string"]; pinned {
		t.Error("a loopback customer leg was codec-pinned")
	}

	answer(s, first.partyID.String())
	waitBridges(t, sw, 1)
	pin := sw.lastBridge().vars["absolute_codec_string"]
	if pin == "" {
		t.Error("the sofia bot leg lost its codec pin")
	}
	if strings.Contains(pin, ",") {
		t.Errorf("pin %q contains a comma — a list separator inside a var block cancels the originate", pin)
	}
}

func TestDialAIRejectsUnknownAndFlowlessNumbers(t *testing.T) {
	t.Parallel()
	sw := &fakeSwitch{}
	s := testService(t, sw, nil)

	if _, err := s.DialAI(context.Background(), AIDialRequest{To: "13912345678", DIDNumber: "99999"}); err != ErrUnknownDID {
		t.Errorf("unknown DID: err = %v", err)
	}
	if _, err := s.DialAI(context.Background(), AIDialRequest{To: "not-a-number", DIDNumber: "95012"}); err != ErrBadNumber {
		t.Errorf("bad number: err = %v", err)
	}
}

// The callee decides the type: a provisioned extension or a queue's extension
// number is INTERNAL; a platform DID, an external number, or a four-digit
// number nobody provisioned is OUTBOUND (found live: an extension-to-extension
// dial recorded as OUTBOUND, and the old length rule typed unprovisioned
// four-digit numbers INTERNAL).
func TestDialStampsInternalVersusOutbound(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ destination, want string }{
		{"1007", "INTERNAL"},        // provisioned extension
		{"7001", "INTERNAL"},        // queue extension number
		{"95012", "OUTBOUND"},       // platform DID
		{"18688886669", "OUTBOUND"}, // external
		{"1999", "OUTBOUND"},        // four digits, not provisioned
	} {
		sw := &fakeSwitch{}
		s := testService(t, sw, nil)
		if _, err := s.Dial(context.Background(), AgentDialRequest{AgentExtension: "1008", To: tc.destination, CallcenterName: "agent-1008"}); err != nil {
			t.Fatal(err)
		}
		if got := sw.lastOriginate().vars["aicc_call_type"]; got != tc.want {
			t.Errorf("dialling %s stamped %q, want %q", tc.destination, got, tc.want)
		}
	}
}

// A failed lookup refuses the dial rather than stamping a guess on a ledger
// row whose type never changes, and nothing is originated.
func TestDialIsRefusedWhenTheNumberPlanCannotBeRead(t *testing.T) {
	t.Parallel()
	sw := &fakeSwitch{}
	s := testService(t, sw, nil)
	boom := errors.New("db down")
	s.numbers = fakeNumbers{err: boom}
	_, err := s.Dial(context.Background(), AgentDialRequest{AgentExtension: "1008", To: "1007", CallcenterName: "agent-1008"})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the lookup error", err)
	}
	if len(sw.originates) != 0 {
		t.Errorf("originated %d legs after a failed lookup", len(sw.originates))
	}
}

// The agent's leg is raised at user/<ext>@domain, and the directory resolves
// that to whatever contact their browser registered under — so the created
// channel's destination is a registration token, and PARTY_DIALING, right to
// refuse a token as a number, announced an agent dialling nobody. The
// destination was never in doubt on this path: it is this call's own
// argument, so it rides the leg rather than being read back off it (C61).
func TestDialPutsTheNumberItDialledOnTheLeg(t *testing.T) {
	t.Parallel()
	sw := &fakeSwitch{}
	s := testService(t, sw, nil)
	if _, err := s.Dial(context.Background(), AgentDialRequest{AgentExtension: "1008", To: "1002", CallcenterName: "agent-1008"}); err != nil {
		t.Fatal(err)
	}
	if got := sw.lastOriginate().vars["aicc_destination"]; got != "1002" {
		t.Errorf("aicc_destination = %q, want 1002 — the switch cannot be asked, it "+
			"only knows the contact token the browser registered under", got)
	}
}

// A call nobody answers never reaches the bridge to the bot, and the DID was
// only stamped there. So an AI outbound that rang out was written down with
// neither the number dialled nor the number it was dialled from, and an
// outbound campaign ringing out looked exactly like one that never ran (C53).
func TestDialAIStampsTheDIDOnTheLegThatMayNeverBeAnswered(t *testing.T) {
	t.Parallel()
	sw := &fakeSwitch{}
	s := testService(t, sw, nil)

	if _, err := s.DialAI(context.Background(),
		AIDialRequest{To: "13912345678", DIDNumber: "95012"}); err != nil {
		t.Fatal(err)
	}

	first := sw.lastOriginate()
	if got := first.vars["aicc_did"]; got != "95012" {
		t.Errorf("aicc_did on the originate = %q, want 95012 — the row has nothing "+
			"else to learn it from when nobody picks up", got)
	}
	// It must not make the customer's leg look like the bot's: that asks
	// whether the leg was dialled *at* the DID, and this one is dialled at
	// the customer.
	if strings.Contains(first.endpoint, "/95012") {
		t.Errorf("the originate went to the DID instead of the customer: %q", first.endpoint)
	}
}

// With no number to call from, the call does not go out.
//
// The alternative is what happened before: effective_caller_id_number left
// unset, and the trunk presenting whatever the gateway is configured with — a
// number the operator never chose, on every call, discoverable only by asking
// somebody who was rung what they saw. A refusal says so; a fallback does not.
func TestAClickToDialWithNoDefaultNumberIsRefusedRatherThanGuessed(t *testing.T) {
	t.Parallel()
	sw := &fakeSwitch{}
	flowID := uuid.Must(uuid.NewV7())
	svc := New(Config{EndpointFormat: "sofia/gateway/pstn_gateway/%s"}, sw,
		fakeDIDs{{Number: "95012", Language: "zh", FlowID: &flowID,
			IsEnabled: true, AllowInbound: true, AllowOutbound: true}},
		nil, nil, nil, slog.New(slog.DiscardHandler))

	_, err := svc.Dial(context.Background(), AgentDialRequest{AgentExtension: "1001", To: "18688886669", CallcenterName: "agent-1001"})
	if !errors.Is(err, ErrNoDefaultOutbound) {
		t.Fatalf("error = %v, want ErrNoDefaultOutbound", err)
	}
	if len(sw.originates) != 0 {
		t.Errorf("the agent's phone was rung for a call that could not go out: %v",
			sw.originates)
	}
}

// The deployment's headers ride the AI outbound customer leg, in the shape
// the originate block takes them, and nowhere else.
func TestDialAIStampsTheConfiguredSIPHeadersOnTheCustomerLegOnly(t *testing.T) {
	t.Parallel()
	sw := &fakeSwitch{}
	s := testService(t, sw, nil)
	s.cfg.SIPHeaders = []config.SIPHeader{{Name: "X-FSBC-Out", Value: "1"}, {Name: "X-Site", Value: "bj"}}

	if _, err := s.DialAI(context.Background(), AIDialRequest{To: "13912345678", DIDNumber: "95012"}); err != nil {
		t.Fatal(err)
	}
	first := sw.lastOriginate()
	if first.vars["sip_h_X-FSBC-Out"] != "1" || first.vars["sip_h_X-Site"] != "bj" {
		t.Errorf("customer leg vars = %v, want both headers", first.vars)
	}
	// The switch would otherwise copy them onto every leg bridged from this one.
	if first.vars["sip_copy_custom_headers"] != "false" {
		t.Errorf("customer leg vars = %v, want sip_copy_custom_headers=false", first.vars)
	}

	answer(s, first.partyID.String())
	waitBridges(t, sw, 1)
	bridge := sw.lastBridge()
	for k := range bridge.vars {
		if k == "sip_h_X-FSBC-Out" || k == "sip_h_X-Site" {
			t.Errorf("bot bridge carries %s", k)
		}
	}
	want := map[string]string{
		"aicc_call_id":                    bridge.vars["aicc_call_id"],
		"aicc_did":                        "95012",
		"aicc_language":                   "zh",
		"sip_h_X-AICC-Call-ID":            bridge.vars["aicc_call_id"],
		"sip_h_X-AICC-Channel-ID":         first.partyID.String(),
		"sip_h_X-AICC-DID":                "95012",
		"sip_h_X-AICC-Language":           "zh",
		"sip_h_X-AICC-ANI":                "13912345678",
		"sip_h_X-AICC-Call-Type":          "OUTBOUND",
		"sip_h_X-AICC-Placed-To-Customer": "true",
		"absolute_codec_string":           "PCMU",
	}
	if !reflect.DeepEqual(bridge.vars, want) {
		t.Errorf("bridge vars = %v, want %v", bridge.vars, want)
	}
}

func TestDialAIAddsNoHeadersWhenNoneAreConfigured(t *testing.T) {
	t.Parallel()
	sw := &fakeSwitch{}
	s := testService(t, sw, nil)
	if _, err := s.DialAI(context.Background(), AIDialRequest{To: "13912345678", DIDNumber: "95012"}); err != nil {
		t.Fatal(err)
	}
	for k := range sw.lastOriginate().vars {
		if strings.HasPrefix(k, "sip_h_") || k == "sip_copy_custom_headers" {
			t.Errorf("customer leg carries %s with nothing configured", k)
		}
	}
}

func TestClickToDialCarriesNoConfiguredHeaders(t *testing.T) {
	t.Parallel()
	sw := &fakeSwitch{}
	s := testService(t, sw, nil)
	s.cfg.SIPHeaders = []config.SIPHeader{{Name: "X-FSBC-Out", Value: "1"}}
	if _, err := s.Dial(context.Background(), AgentDialRequest{AgentExtension: "1001", To: "13912345678", CallcenterName: "agent-1001"}); err != nil {
		t.Fatal(err)
	}
	sw.mu.Lock()
	defer sw.mu.Unlock()
	for _, o := range sw.originates {
		for k := range o.vars {
			if strings.HasPrefix(k, "sip_h_") {
				t.Errorf("click-to-dial originate carries %s", k)
			}
		}
	}
}
