// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/events"
)

// answeredQueueCall is a caller talking to an agent. The switch no longer has
// the agent's leg, and the timers of the checks land on the returned channel.
func answeredQueueCall(t *testing.T) (*Coordinator, *presenceCalls, *capturingPublisher, chan func()) {
	t.Helper()
	pub := &capturingPublisher{}
	registry := NewRegistry(pub)
	t.Cleanup(registry.Shutdown)
	cmd := &fakeCommander{up: true, replyFor: func(cmd string) (string, error) {
		if cmd == "uuid_exists agent-chan" {
			return "false", nil
		}
		return "true", nil
	}}
	presence := &presenceCalls{}
	c := NewCoordinator(registry, NewAdapter(cmd, "aicc.test"), presence, pub)
	timers := make(chan func(), 2)
	c.after = func(_ time.Duration, f func()) { timers <- f }

	vars := map[string]string{"variable_aicc_call_id": uuid.Must(uuid.NewV7()).String()}
	c.Handle(t.Context(), raw("CHANNEL_CREATE", "caller-chan", "inbound", vars))
	c.Handle(t.Context(), raw("CHANNEL_ANSWER", "caller-chan", "inbound", vars))
	c.Handle(t.Context(), raw("CHANNEL_CREATE", "agent-chan", "outbound", map[string]string{
		"variable_dialed_user": agentExtension, "variable_cc_member_session_uuid": "caller-chan"}))
	c.Handle(t.Context(), raw("CHANNEL_ANSWER", "agent-chan", "outbound", vars))
	return c, presence, pub, timers
}

// checked runs one check and hands back what it would do when the wait ends.
func checked(t *testing.T, c *Coordinator, timers chan func()) func() {
	t.Helper()
	c.CheckLegs(t.Context(), testAgentID)
	select {
	case f := <-timers:
		return f
	case <-time.After(5 * time.Second):
		t.Fatal("the check found nothing gone")
		return nil
	}
}

func releasedCount(pub *capturingPublisher, cause string) int {
	pub.mu.Lock()
	defer pub.mu.Unlock()
	n := 0
	for _, ev := range pub.events {
		if ev.Type == events.TypePartyReleased && ev.Payload["cause"] == cause {
			n++
		}
	}
	return n
}

// Several reads at once start several checks, and each finds the same leg gone.
// The leg ends once: a second ending would start after-call work again for an
// agent who may have finished it (#1006).
func TestALegFoundGoneByTwoChecksEndsOnce(t *testing.T) {
	t.Parallel()
	c, presence, pub, timers := answeredQueueCall(t)

	// One after the other: the fake commander is not safe for two at once.
	first, second := checked(t, c, timers), checked(t, c, timers)
	first()
	second()

	if got := presence.wrappedUp(); len(got) != 1 {
		t.Errorf("after-call work started %d times, want 1", len(got))
	}
	if n := releasedCount(pub, VanishedCause); n != 1 {
		t.Errorf("%d PARTY_RELEASED with %s, want 1", n, VanishedCause)
	}
}

// heldDetach keeps one channel's ending inside Handle until released.
type heldDetach struct {
	*recordingTapper
	channel           string
	entered, released chan struct{}
}

func (h *heldDetach) Detach(channelID string) {
	if channelID == h.channel {
		h.entered <- struct{}{}
		<-h.released
	}
}

// The wait can end while the leg's own hangup is being handled and has not yet
// reached the call. That hangup is the leg's ending, and the only one.
func TestAHangupBeingHandledWhenTheWaitEndsEndsTheLegOnce(t *testing.T) {
	t.Parallel()
	c, presence, pub, timers := answeredQueueCall(t)
	taps := &heldDetach{recordingTapper: newRecordingTapper(), channel: "agent-chan",
		entered: make(chan struct{}, 2), released: make(chan struct{})}
	c.AttachTaps(taps)
	waitEnded := checked(t, c, timers)

	handled := make(chan struct{})
	go func() {
		defer close(handled)
		c.Handle(t.Context(), raw("CHANNEL_HANGUP_COMPLETE", "agent-chan", "outbound",
			map[string]string{"Hangup-Cause": "NORMAL_CLEARING"}))
	}()
	<-taps.entered
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		waitEnded()
	}()
	// Long enough for a check that does not wait its turn to look at the leg.
	time.Sleep(100 * time.Millisecond)
	close(taps.released)
	<-handled
	<-ended

	if got := presence.wrappedUp(); len(got) != 1 {
		t.Errorf("after-call work started %d times, want 1", len(got))
	}
	if n := releasedCount(pub, "NORMAL_CLEARING"); n != 1 {
		t.Errorf("%d PARTY_RELEASED with NORMAL_CLEARING, want 1", n)
	}
}
