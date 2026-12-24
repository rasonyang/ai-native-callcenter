// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/events"
)

// A leg ends once (#1017). A channel stays bound until its whole call is over,
// so a reconnect infers a hangup for legs that ended long ago, and a real
// hangup can arrive after one was inferred.

// keptCall is a caller who stays up while other legs of the call end.
type keptCall struct {
	t        *testing.T
	c        *Coordinator
	presence *presenceCalls
	pub      *capturingPublisher
	callID   uuid.UUID
	caller   string
	// listed are the channels the switch still has.
	listed []string
	// isListingCut cuts the listing off before its end.
	isListingCut bool
	waits        *heldWaits
	ledger       *memoryLedger
	sw           *fakeCommander
}

func newKeptCall(t *testing.T) *keptCall {
	t.Helper()
	k := &keptCall{t: t, presence: &presenceCalls{}, pub: &capturingPublisher{},
		callID: uuid.Must(uuid.NewV7()), caller: uuid.NewString()}
	registry := NewRegistry(k.pub)
	t.Cleanup(registry.Shutdown)
	cmd := &fakeCommander{up: true, replyFor: func(cmd string) (string, error) {
		if cmd != "show channels as json" {
			return "", nil
		}
		rows := make([]string, len(k.listed))
		for i, id := range k.listed {
			rows[i] = `{"uuid":"` + id + `","callstate":"ACTIVE"}`
		}
		listing := `{"rows":[` + strings.Join(rows, ",") + `]}`
		if k.isListingCut {
			listing = strings.TrimSuffix(listing, `]}`)
		}
		return listing, nil
	}}
	k.sw = cmd
	k.c = NewCoordinator(registry, NewAdapter(cmd, "aicc.test"), k.presence, k.pub)
	k.waits = holdWaits(t, k.c)
	k.ledger = &memoryLedger{}
	k.c.AttachCDR(NewCDRAssembler(k.ledger, staticQueues{}, nil, slog.New(slog.DiscardHandler)))
	k.listed = []string{k.caller}
	k.handle("CHANNEL_CREATE", k.caller, "inbound", nil)
	k.handle("CHANNEL_ANSWER", k.caller, "inbound", nil)
	return k
}

func (k *keptCall) handle(name, channel, direction string, extra map[string]string) {
	k.c.Handle(k.t.Context(), raw(name, channel, direction,
		merged(map[string]string{"variable_aicc_call_id": k.callID.String()}, extra)))
}

// offer is a delivery leg ringing the phone at an extension.
func (k *keptCall) offer(extension string) string {
	leg := uuid.NewString()
	k.handle("CHANNEL_CREATE", leg, "outbound", map[string]string{
		"variable_dialed_user": extension, "variable_cc_member_session_uuid": k.caller})
	return leg
}

func (k *keptCall) answer(leg string) {
	k.handle("CHANNEL_ANSWER", leg, "outbound", nil)
	k.handle("CHANNEL_BRIDGE", leg, "outbound", map[string]string{"Other-Leg-Unique-ID": k.caller})
}

// reconnect is the reading of the switch's channels a new ESL link makes, and
// the end of the wait it leaves for late hangups.
func (k *keptCall) reconnect() {
	k.t.Helper()
	k.readChannels()
	k.waits.end()
}

// readChannels is that reading alone: the wait goes on.
func (k *keptCall) readChannels() {
	k.t.Helper()
	// A channel bound after the reading began is left alone.
	time.Sleep(5 * time.Millisecond)
	if _, err := k.c.AdoptLiveChannels(k.t.Context()); err != nil {
		k.t.Fatal(err)
	}
}

func (k *keptCall) snapshot() Snapshot {
	k.t.Helper()
	snap, err := k.c.registry.Snapshot(k.callID)
	if err != nil {
		k.t.Fatalf("snapshot the call: %v", err)
	}
	return snap
}

func partyAt(t *testing.T, snap Snapshot, channel string) PartySnapshot {
	t.Helper()
	for _, p := range snap.Parties {
		if p.ChannelID == channel {
			return p
		}
	}
	t.Fatalf("no party on channel %s", channel)
	return PartySnapshot{}
}

// releasesOf counts the PARTY_RELEASED published for one leg.
func releasesOf(pub *capturingPublisher, partyID uuid.UUID) int {
	pub.mu.Lock()
	defer pub.mu.Unlock()
	n := 0
	for _, ev := range pub.events {
		if ev.Type == events.TypePartyReleased && ev.PartyID != nil && *ev.PartyID == partyID {
			n++
		}
	}
	return n
}

// A hangup the switch reports, with everything a leg's record takes from it.
var heardHangup = map[string]string{
	"Hangup-Cause": "NORMAL_CLEARING", "variable_billsec": "42",
	"variable_sip_term_status": "200", "variable_sip_hangup_disposition": "recv_bye",
	"Caller-Channel-Progress-Time": "1790000000000000",
}

func TestAReconnectLeavesALegThatHungUpAsItEnded(t *testing.T) {
	t.Parallel()
	k := newKeptCall(t)
	leg := k.offer(agentExtension)
	k.answer(leg)
	k.handle("CHANNEL_HANGUP_COMPLETE", leg, "outbound", heardHangup)
	ended := partyAt(t, k.snapshot(), leg)

	k.reconnect()

	got := partyAt(t, k.snapshot(), leg)
	if got.ReleaseCause != "NORMAL_CLEARING" || got.BilledSec != 42 || got.SIPStatus != 200 {
		t.Errorf("after the reconnect the leg reads cause %q, billed %d, SIP status %d; "+
			"want NORMAL_CLEARING, 42, 200", got.ReleaseCause, got.BilledSec, got.SIPStatus)
	}
	if !reflect.DeepEqual(got, ended) {
		t.Errorf("the leg's record changed:\n before %+v\n after  %+v", ended, got)
	}
	if n := len(k.presence.wrappedUp()); n != 1 {
		t.Errorf("after-call work started %d times, want 1", n)
	}
	if n := releasesOf(k.pub, got.PartyID); n != 1 {
		t.Errorf("%d PARTY_RELEASED for the leg, want 1", n)
	}
}

func TestTwoReconnectsLeaveEveryEndedLegOfAQueueCallItsCause(t *testing.T) {
	t.Parallel()
	k := newKeptCall(t)
	unanswered := k.offer(agentExtension)
	k.handle("CHANNEL_HANGUP_COMPLETE", unanswered, "outbound",
		map[string]string{"Hangup-Cause": "NO_ANSWER"})
	busy := k.offer(otherExtension)
	k.handle("CHANNEL_HANGUP_COMPLETE", busy, "outbound",
		map[string]string{"Hangup-Cause": "USER_BUSY"})
	taken := k.offer(agentExtension)
	k.answer(taken)
	k.listed = []string{k.caller, taken}
	before := k.snapshot()
	steps, _ := k.presence.taken()

	k.reconnect()
	k.reconnect()

	after := k.snapshot()
	for leg, want := range map[string]string{unanswered: "NO_ANSWER", busy: "USER_BUSY", taken: ""} {
		if got := partyAt(t, after, leg).ReleaseCause; got != want {
			t.Errorf("release cause = %q, want %q", got, want)
		}
	}
	if !reflect.DeepEqual(after.Parties, before.Parties) {
		t.Errorf("the legs changed:\n before %+v\n after  %+v", before.Parties, after.Parties)
	}
	if got, _ := k.presence.taken(); !reflect.DeepEqual(got, steps) {
		t.Errorf("the agent service was told %v by the reconnects", got[len(steps):])
	}
}

// The first ending stands, and it may be the one this platform inferred.
func TestARealHangupAfterTheCheckEndedTheLegChangesNothing(t *testing.T) {
	t.Parallel()
	c, presence, pub, timers := answeredQueueCall(t)
	callID, ok := c.registry.CallForChannel("agent-chan")
	if !ok {
		t.Fatal("the agent's leg is on no call")
	}
	checked(t, c, timers)()
	before, err := c.registry.Snapshot(callID)
	if err != nil {
		t.Fatal(err)
	}
	ended := partyAt(t, before, "agent-chan")

	c.Handle(t.Context(), raw("CHANNEL_HANGUP_COMPLETE", "agent-chan", "outbound", heardHangup))

	after, err := c.registry.Snapshot(callID)
	if err != nil {
		t.Fatal(err)
	}
	got := partyAt(t, after, "agent-chan")
	if got.ReleaseCause != VanishedCause || got.BilledSec != 0 || got.SIPStatus != 0 {
		t.Errorf("after the real hangup the leg reads cause %q, billed %d, SIP status %d; "+
			"want %s, 0, 0", got.ReleaseCause, got.BilledSec, got.SIPStatus, VanishedCause)
	}
	if !reflect.DeepEqual(got, ended) {
		t.Errorf("the leg's record changed:\n before %+v\n after  %+v", ended, got)
	}
	if n := len(presence.wrappedUp()); n != 1 {
		t.Errorf("after-call work started %d times, want 1", n)
	}
	if n := releasesOf(pub, got.PartyID); n != 1 {
		t.Errorf("%d PARTY_RELEASED for the leg, want 1", n)
	}
}

// The bot's share belongs to the call, and only the real hangup carries it.
func TestARealHangupOfAVanishedBotLegStillBringsTheBotsShare(t *testing.T) {
	t.Parallel()
	k := newKeptCall(t)
	bot := uuid.NewString()
	botVars := map[string]string{"variable_aicc_did": "95012"}
	k.handle("CHANNEL_CREATE", bot, "outbound", botVars)
	k.handle("CHANNEL_ANSWER", bot, "outbound", botVars)
	k.reconnect()

	k.handle("CHANNEL_HANGUP_COMPLETE", bot, "outbound", merged(botVars, map[string]string{
		"variable_aicc_bot_summary": "asked about a bill", "variable_aicc_flow_slug": "support",
	}))

	snap := k.snapshot()
	if snap.Bot.Summary != "asked about a bill" || snap.Bot.FlowSlug != "support" {
		t.Errorf("the call's bot share = summary %q, flow %q; want the late hangup's",
			snap.Bot.Summary, snap.Bot.FlowSlug)
	}
	if got := partyAt(t, snap, bot).ReleaseCause; got != VanishedCause {
		t.Errorf("the bot leg's release cause = %q, want %s", got, VanishedCause)
	}
}

// A control: a hangup that really was lost is still made up for.
func TestALegWhoseHangupWasLostIsClosedOnReconnect(t *testing.T) {
	t.Parallel()
	k := newKeptCall(t)
	leg := k.offer(agentExtension)
	k.answer(leg)

	k.reconnect()

	got := partyAt(t, k.snapshot(), leg)
	if got.State != PartyReleased || got.ReleaseCause != VanishedCause {
		t.Errorf("the lost leg = %s %q, want RELEASED %s", got.State, got.ReleaseCause, VanishedCause)
	}
	if n := len(k.presence.wrappedUp()); n != 1 {
		t.Errorf("after-call work started %d times, want 1", n)
	}
}
