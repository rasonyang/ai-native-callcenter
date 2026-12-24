// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

const emptyListing = `{"row_count":0,"rows":[]}`

// heldWaits holds what is to happen when the wait for late hangups ends, until
// the test ends it.
type heldWaits struct{ pending []func() }

func holdWaits(t *testing.T, c *Coordinator) *heldWaits {
	t.Helper()
	w := &heldWaits{}
	c.after = func(d time.Duration, f func()) {
		if d != lateHangupWait {
			t.Errorf("the pass waits %v, want %v", d, lateHangupWait)
		}
		w.pending = append(w.pending, f)
	}
	return w
}

// end ends every wait begun so far.
func (w *heldWaits) end() {
	pending := w.pending
	w.pending = nil
	for _, f := range pending {
		f()
	}
}

func closeFixture(t *testing.T, listing func() string) (*Coordinator, *Registry, *capturingPublisher, *heldWaits) {
	t.Helper()
	pub := &capturingPublisher{}
	registry := NewRegistry(pub)
	t.Cleanup(registry.Shutdown)
	cmd := &fakeCommander{up: true, replyFor: func(cmd string) (string, error) {
		if cmd == "show channels as json" {
			return listing(), nil
		}
		return "", nil
	}}
	c := NewCoordinator(registry, NewAdapter(cmd, "aicc.test"), noAgents{}, pub)
	return c, registry, pub, holdWaits(t, c)
}

func releasedWith(pub *capturingPublisher, cause string) bool {
	pub.mu.Lock()
	defer pub.mu.Unlock()
	for _, ev := range pub.events {
		if ev.Type == events.TypePartyReleased && ev.Payload["cause"] == cause {
			return true
		}
	}
	return false
}

// A hangup lost during an outage leaves the call open for ever. The listing
// proves the channel is gone, and the ending goes through the ordinary path.
func TestAChannelThatVanishedDuringAnOutageIsClosedThroughTheHangupPath(t *testing.T) {
	t.Parallel()
	c, registry, pub, waits := closeFixture(t, func() string { return emptyListing })
	callID := uuid.Must(uuid.NewV7())
	vars := map[string]string{"variable_aicc_call_id": callID.String()}
	c.Handle(t.Context(), raw("CHANNEL_CREATE", "lost-chan", "inbound", vars))
	waitFor(t, func() bool { return registry.Owns("lost-chan") })
	time.Sleep(5 * time.Millisecond)

	if _, err := c.AdoptLiveChannels(t.Context()); err != nil {
		t.Fatal(err)
	}
	waits.end()

	waitFor(t, func() bool { return !registry.Owns("lost-chan") })
	if !releasedWith(pub, VanishedCause) {
		t.Errorf("no PARTY_RELEASED carried %s", VanishedCause)
	}
}

// The same on a reconnect, which is where it matters: the registry is warm.
func TestAChannelStillListedIsNotClosed(t *testing.T) {
	t.Parallel()
	id := uuid.Must(uuid.NewV7()).String()
	c, registry, _, waits := closeFixture(t, func() string {
		return `{"row_count":1,"rows":[{"uuid":"` + id + `","callstate":"ACTIVE"}]}`
	})
	vars := map[string]string{"variable_aicc_call_id": uuid.NewString()}
	c.Handle(t.Context(), raw("CHANNEL_CREATE", id, "inbound", vars))
	time.Sleep(5 * time.Millisecond)

	if _, err := c.AdoptLiveChannels(t.Context()); err != nil {
		t.Fatal(err)
	}
	waits.end()
	time.Sleep(20 * time.Millisecond)
	if !registry.Owns(id) {
		t.Error("a channel the switch still lists was closed")
	}
}

// A channel the registry first saw after the snapshot began may simply be too
// new for the listing.
func TestAChannelBornDuringTheSnapshotIsNotClosed(t *testing.T) {
	t.Parallel()
	var c *Coordinator
	var once sync.Once
	var registry *Registry
	var waits *heldWaits
	c, registry, _, waits = closeFixture(t, func() string {
		once.Do(func() {
			time.Sleep(2 * time.Millisecond)
			vars := map[string]string{"variable_aicc_call_id": uuid.NewString()}
			c.Handle(t.Context(), raw("CHANNEL_CREATE", "newborn", "inbound", vars))
		})
		return emptyListing
	})
	if _, err := c.AdoptLiveChannels(t.Context()); err != nil {
		t.Fatal(err)
	}
	waits.end()
	time.Sleep(20 * time.Millisecond)
	if !registry.Owns("newborn") {
		t.Error("a call that started during the reconcile was closed")
	}
}

// A listing that is cut off proves nothing about what is missing from it.
func TestATruncatedListingClosesNothing(t *testing.T) {
	t.Parallel()
	c, registry, _, waits := closeFixture(t, func() string { return `{"row_count":3,"rows":[{"uuid":"` })
	vars := map[string]string{"variable_aicc_call_id": uuid.NewString()}
	c.Handle(t.Context(), raw("CHANNEL_CREATE", "kept", "inbound", vars))
	time.Sleep(5 * time.Millisecond)

	if _, err := c.AdoptLiveChannels(t.Context()); err != nil {
		t.Fatal(err)
	}
	waits.end()
	time.Sleep(20 * time.Millisecond)
	if !registry.Owns("kept") {
		t.Error("an incomplete listing closed a call")
	}
}

// A bridge heard twice (replayed, then announced by the switch) attaches the
// tap and addresses the transcript once.
func TestTheSameBridgeTwiceAttachesTheTapOnce(t *testing.T) {
	t.Parallel()
	registry := NewRegistry(nullPublisher{})
	c := NewCoordinator(registry, nil, oneAgent{}, nullPublisher{})
	taps := newRecordingTapper()
	c.AttachTaps(taps)
	audiences := newRecordingAudiences()
	c.AttachAudiences(audiences)

	ctx := t.Context()
	minted := uuid.Must(uuid.NewV7()).String()
	callerChan, agentChan := "caller-chan", "agent-chan"
	vars := map[string]string{"variable_aicc_call_id": minted, "variable_aicc_language": "en"}
	c.Handle(ctx, raw("CHANNEL_CREATE", callerChan, "inbound", vars))
	c.Handle(ctx, raw("CHANNEL_ANSWER", callerChan, "inbound", vars))
	c.Handle(ctx, raw("CHANNEL_CREATE", agentChan, "outbound", map[string]string{
		"variable_dialed_user":            agentExtension,
		"variable_cc_member_session_uuid": callerChan,
	}))
	bridge := raw("CHANNEL_BRIDGE", agentChan, "outbound",
		merged(vars, map[string]string{"Other-Leg-Unique-ID": callerChan}))
	c.Handle(ctx, bridge)
	c.Handle(ctx, bridge)

	waitFor(t, func() bool {
		attached, _, _, _ := taps.snapshot()
		return len(attached) > 0
	})
	time.Sleep(20 * time.Millisecond)
	if attached, _, _, _ := taps.snapshot(); len(attached) != 1 {
		t.Errorf("tap attached %d times for one bridge: %v", len(attached), attached)
	}

	// And a real re-bridge after the bridge ended is new.
	c.Handle(ctx, raw("CHANNEL_UNBRIDGE", agentChan, "outbound", vars))
	c.Handle(ctx, bridge)
	waitFor(t, func() bool {
		attached, _, _, _ := taps.snapshot()
		return len(attached) == 2
	})
}

// slowDetach counts how many Handle calls are inside the tap at once.
type slowTapper struct {
	*recordingTapper
	inFlight, peak atomic.Int32
}

func (s *slowTapper) Detach(c string) {
	n := s.inFlight.Add(1)
	for {
		p := s.peak.Load()
		if n <= p || s.peak.CompareAndSwap(p, n) {
			break
		}
	}
	time.Sleep(time.Millisecond)
	s.inFlight.Add(-1)
}

// Handle is never entered by two goroutines: the dispatch loop and a reconcile
// replay take turns.
func TestHandleIsNeverRunConcurrently(t *testing.T) {
	t.Parallel()
	registry := NewRegistry(nullPublisher{})
	t.Cleanup(registry.Shutdown)
	c := NewCoordinator(registry, nil, noAgents{}, nullPublisher{})
	taps := &slowTapper{recordingTapper: newRecordingTapper()}
	c.AttachTaps(taps)

	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := strings.Repeat("x", i+1)
			for range 5 {
				c.Handle(t.Context(), raw("CHANNEL_UNBRIDGE", id, "inbound", nil))
			}
		}()
	}
	wg.Wait()
	if peak := taps.peak.Load(); peak != 1 {
		t.Errorf("%d goroutines were inside Handle at once", peak)
	}
}

// A leg can hang up as the switch lists its channels: the listing lacks it, and
// its hangup is handled only after the pass, always so on a connect. The cause
// the switch gave is the one that is kept (#1048).

// queued is a caller waiting in a queue.
func (k *keptCall) queued() {
	k.t.Helper()
	k.c.Handle(k.t.Context(), queueEvent("member-queue-start", "support-en", k.caller, nil))
}

// requireCDR wants one row for the call, with this cause.
func (k *keptCall) requireCDR(cause string) {
	k.t.Helper()
	rows := func() []store.CDR {
		k.ledger.mu.Lock()
		defer k.ledger.mu.Unlock()
		return slices.Clone(k.ledger.cdrs)
	}
	waitFor(k.t, func() bool { return len(rows()) > 0 })
	settle(k.t)
	got := rows()
	if len(got) != 1 {
		k.t.Fatalf("%d CDRs, want 1", len(got))
	}
	if got[0].HangupCause != cause {
		k.t.Errorf("the CDR's hangupCause = %q, want %q", got[0].HangupCause, cause)
	}
}

func TestACallerWhoHangsUpAsTheChannelsAreListedKeepsTheSwitchsCause(t *testing.T) {
	t.Parallel()
	k := newKeptCall(t)
	k.queued()

	k.listed = nil
	k.readChannels()
	k.handle("CHANNEL_HANGUP_COMPLETE", k.caller, "inbound", heardHangup)
	k.waits.end()

	k.requireCDR("NORMAL_CLEARING")
}

func TestAnAgentsLegThatHangsUpAsTheChannelsAreListedKeepsTheSwitchsCause(t *testing.T) {
	t.Parallel()
	k := newKeptCall(t)
	leg := k.offer(agentExtension)
	k.answer(leg)

	k.readChannels() // the switch has only the caller
	k.handle("CHANNEL_HANGUP_COMPLETE", leg, "outbound", heardHangup)
	k.waits.end()

	got := partyAt(t, k.snapshot(), leg)
	if got.ReleaseCause != "NORMAL_CLEARING" || got.BilledSec != 42 {
		t.Errorf("the leg reads cause %q, billed %d; want NORMAL_CLEARING, 42", got.ReleaseCause, got.BilledSec)
	}
	if n := len(k.presence.wrappedUp()); n != 1 {
		t.Errorf("after-call work started %d times, want 1", n)
	}
	if n := releasesOf(k.pub, got.PartyID); n != 1 {
		t.Errorf("%d PARTY_RELEASED for the leg, want 1", n)
	}
}

// A hangup that never arrives. Whatever else happens during the wait, the leg is
// closed when it ends, and once.
func TestALegWhoseHangupNeverArrivesIsClosedOnceWhenTheWaitEnds(t *testing.T) {
	t.Parallel()
	for name, meanwhile := range map[string]func(k *keptCall){
		"nothing else happens":       func(*keptCall) {},
		"a second pass runs":         func(k *keptCall) { k.readChannels() },
		"the link drops":             func(k *keptCall) { k.sw.up = false },
		"the second pass is cut off": func(k *keptCall) { k.isListingCut = true; k.readChannels() },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			k := newKeptCall(t)
			leg := k.offer(agentExtension)
			k.answer(leg)
			k.listed = nil
			k.readChannels()
			if n := len(k.waits.pending); n != 1 {
				t.Errorf("%d waits for the two legs of one pass, want 1", n)
			}
			party := partyAt(t, k.snapshot(), leg)
			if !party.IsActive() || k.presence.tookOffCall(testAgentID) {
				t.Errorf("during the wait the leg is %s and the agent off the call = %v; want it active, false",
					party.State, k.presence.tookOffCall(testAgentID))
			}

			meanwhile(k)
			k.waits.end()

			k.requireCDR(VanishedCause)
			if n := releasesOf(k.pub, party.PartyID); n != 1 {
				t.Errorf("%d PARTY_RELEASED for the agent's leg, want 1", n)
			}
			if !k.presence.tookOffCall(testAgentID) {
				t.Error("the agent is still on the call")
			}
			if n := len(k.presence.wrappedUp()); n != 1 {
				t.Errorf("after-call work started %d times, want 1", n)
			}
		})
	}
}

// The wait can end while the leg's own hangup is being handled. That hangup is
// the leg's ending, and nothing of an ending is done a second time.
func TestAHangupBeingHandledWhenThePassesWaitEndsIsTheOnlyEnding(t *testing.T) {
	t.Parallel()
	k := newKeptCall(t)
	leg := k.offer(agentExtension)
	k.answer(leg)
	taps := &heldDetach{recordingTapper: newRecordingTapper(), channel: leg,
		entered: make(chan struct{}, 2), released: make(chan struct{})}
	k.readChannels()
	k.c.AttachTaps(taps)

	handled := make(chan struct{})
	go func() {
		defer close(handled)
		k.handle("CHANNEL_HANGUP_COMPLETE", leg, "outbound", heardHangup)
	}()
	<-taps.entered
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		k.waits.end()
	}()
	// Long enough for a wait's end that does not take its turn to look at the leg.
	time.Sleep(100 * time.Millisecond)
	close(taps.released)
	<-handled
	<-ended

	got := partyAt(t, k.snapshot(), leg)
	if got.ReleaseCause != "NORMAL_CLEARING" {
		t.Errorf("release cause = %q, want NORMAL_CLEARING", got.ReleaseCause)
	}
	if n := len(taps.entered); n != 0 {
		t.Error("the leg's tap was detached a second time")
	}
	if n := len(k.presence.wrappedUp()); n != 1 {
		t.Errorf("after-call work started %d times, want 1", n)
	}
	if n := releasesOf(k.pub, got.PartyID); n != 1 {
		t.Errorf("%d PARTY_RELEASED for the leg, want 1", n)
	}
}

// A control: a hangup handled after the wait has ended the leg changes nothing
// (#1017).
func TestAHangupAfterThePassesWaitHasEndedTheLegChangesNothing(t *testing.T) {
	t.Parallel()
	k := newKeptCall(t)
	leg := k.offer(agentExtension)
	k.answer(leg)
	k.reconnect()
	ended := partyAt(t, k.snapshot(), leg)

	k.handle("CHANNEL_HANGUP_COMPLETE", leg, "outbound", heardHangup)

	got := partyAt(t, k.snapshot(), leg)
	if got.ReleaseCause != VanishedCause || !reflect.DeepEqual(got, ended) {
		t.Errorf("the leg's record changed:\n before %+v\n after  %+v", ended, got)
	}
	if n := len(k.presence.wrappedUp()); n != 1 {
		t.Errorf("after-call work started %d times, want 1", n)
	}
	if n := releasesOf(k.pub, got.PartyID); n != 1 {
		t.Errorf("%d PARTY_RELEASED for the leg, want 1", n)
	}
}
