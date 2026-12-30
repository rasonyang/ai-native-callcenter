// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/esl"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
)

// mutingSwitch is a switch that holds one agent's leg, bridged to a caller, and
// keeps the leg's mute the way uuid_audio does.
type mutingSwitch struct {
	mu      sync.Mutex
	isMuted bool
	dumps   map[string]string // a channel's dump, by id
	// lost is how many more replies never reach the application. The switch runs
	// those commands all the same.
	lost int
	// afterList runs once, when the leg's bugs have been listed and before the
	// application has the list.
	afterList func()
	sent      []string
}

func (s *mutingSwitch) IsUp() bool                   { return true }
func (s *mutingSwitch) BgAPI(string) (string, error) { return "job-1", nil }

func (s *mutingSwitch) API(cmd string) (string, error) {
	s.mu.Lock()
	reply, after := s.run(cmd)
	s.sent = append(s.sent, cmd)
	isLost := s.lost > 0
	if isLost {
		s.lost--
	}
	s.mu.Unlock()
	if after != nil {
		after()
	}
	if isLost {
		return "", esl.ErrTimeout
	}
	return reply, nil
}

func (s *mutingSwitch) run(cmd string) (reply string, after func()) {
	words := strings.Fields(cmd)
	switch words[0] {
	case "uuid_audio":
		s.isMuted = words[2] == "start"
		return "+OK Success\n", nil
	case "uuid_buglist":
		bugs := " <media-bug>\n  <function>mod_audio_stream</function>\n </media-bug>\n"
		if s.isMuted {
			bugs += " <media-bug>\n  <function>audio</function>\n  <target></target>\n </media-bug>\n"
		}
		after, s.afterList = s.afterList, nil
		return "<media-bugs>\n" + bugs + "</media-bugs>\n", after
	case "uuid_exists":
		return "true", nil
	case "uuid_dump":
		return s.dumps[words[1]], nil
	case "show":
		var rows []string
		for id := range s.dumps {
			rows = append(rows, `{"uuid":"`+id+`","callstate":"ACTIVE"}`)
		}
		return `{"rows":[` + strings.Join(rows, ",") + `]}`, nil
	}
	return "+OK", nil
}

func (s *mutingSwitch) countSent(prefix string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, cmd := range s.sent {
		if strings.HasPrefix(cmd, prefix) {
			n++
		}
	}
	return n
}

// mutedCall is an agent talking to a caller on that switch.
func mutedCall(t *testing.T) (*Coordinator, *mutingSwitch, *capturingPublisher, uuid.UUID) {
	t.Helper()
	c, _, callID, _ := onACallWithAnAgent(t)
	if err := c.registry.Do(callID, func(call *Call) {
		*call.PartyByChannel("agent-chan").AgentID = testAgentID
	}); err != nil {
		t.Fatal(err)
	}
	sw, pub := &mutingSwitch{}, &capturingPublisher{}
	c.adapter, c.pub = NewAdapter(sw, "aicc.test"), pub
	return c, sw, pub, callID
}

// muteNews is the isMuted of every PARTY_CHANGED so far.
func muteNews(pub *capturingPublisher) []bool {
	pub.mu.Lock()
	defer pub.mu.Unlock()
	var news []bool
	for _, ev := range pub.events {
		if isMuted, ok := ev.Payload["isMuted"].(bool); ok && ev.Type == events.TypePartyChanged {
			news = append(news, isMuted)
		}
	}
	return news
}

// A restart forgets the flag and the switch keeps the mute. The agent would see
// an open microphone while the caller hears nothing.
func TestALegAdoptedWhileMutedIsShownMuted(t *testing.T) {
	t.Parallel()
	for _, isMuted := range []bool{true, false} {
		caller, agent, callID := uuid.NewString(), uuid.NewString(), uuid.Must(uuid.NewV7())
		facts := func(id, peer, direction, extension string) string {
			return jsonOf(t, map[string]string{
				"Unique-ID": id, "Other-Leg-Unique-ID": peer, "Call-Direction": direction,
				"Answer-State": "answered", "variable_aicc_call_id": callID.String(),
				"variable_dialed_user":         extension,
				"Caller-Channel-Created-Time":  "1760000000000000",
				"Caller-Channel-Answered-Time": "1760000001000000",
				"Caller-Channel-Bridged-Time":  "1760000002000000",
			})
		}
		sw := &mutingSwitch{isMuted: isMuted, dumps: map[string]string{
			caller: facts(caller, agent, "inbound", ""),
			agent:  facts(agent, caller, "outbound", agentExtension),
		}}
		pub := &capturingPublisher{}
		registry := NewRegistry(pub)
		t.Cleanup(registry.Shutdown)
		c := NewCoordinator(registry, NewAdapter(sw, "aicc.test"), &presenceCalls{}, pub)

		if _, err := c.AdoptLiveChannels(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := muteFlag(t, c, callID); got != isMuted {
			t.Errorf("isMuted = %v after the adoption, and on the switch it is %v", got, isMuted)
		}
		if got := len(muteNews(pub)); (got == 1) != isMuted || got > 1 {
			t.Errorf("%d PARTY_CHANGED for a leg whose mute is %v", got, isMuted)
		}
		if sw.countSent("uuid_audio") != 0 {
			t.Error("the adoption touched the agent's microphone")
		}
	}
}

// The switch runs a command it does not answer in time. The flag follows it,
// though the switch leaves the first reading unanswered as well.
func TestTheFlagFollowsAMuteTheSwitchDidNotConfirm(t *testing.T) {
	t.Parallel()
	for _, muted := range []bool{true, false} {
		c, sw, pub, callID := mutedCall(t)
		act := c.Mute
		if !muted {
			if err := c.Mute(t.Context(), callID, testAgentID); err != nil {
				t.Fatal(err)
			}
			act = c.Unmute
		}
		sw.mu.Lock()
		sw.lost = 2
		sw.mu.Unlock()

		if err := act(t.Context(), callID, testAgentID); !errors.Is(err, esl.ErrTimeout) {
			t.Fatalf("err = %v, want the timeout", err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for muteFlag(t, c, callID) != muted && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if muteFlag(t, c, callID) != muted {
			t.Fatalf("isMuted is still %v, and on the switch it is %v", !muted, muted)
		}
		// The announcement follows the flag.
		want := 1
		if !muted {
			want = 2
		}
		for len(muteNews(pub)) < want && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if news := muteNews(pub); len(news) != want || news[want-1] != muted {
			t.Errorf("PARTY_CHANGED said %v, want %d ending with %v", news, want, muted)
		}
	}
}

// The check a read of the agent's calls starts repairs the flag either way, and
// says nothing when it is right.
func TestTheLegCheckReadsTheMuteBack(t *testing.T) {
	t.Parallel()
	c, sw, pub, callID := mutedCall(t)
	for _, isMuted := range []bool{true, false} {
		sw.isMuted = isMuted
		c.checkLegs(t.Context(), testAgentID)
		c.checkLegs(t.Context(), testAgentID)
		if got := muteFlag(t, c, callID); got != isMuted {
			t.Errorf("isMuted = %v, and on the switch it is %v", got, isMuted)
		}
	}
	if news := muteNews(pub); len(news) != 2 {
		t.Errorf("PARTY_CHANGED said %v, want one for each change", news)
	}
}

// A list the switch did not finish, or has not got, is no answer.
func TestAMuteThatCannotBeReadStays(t *testing.T) {
	t.Parallel()
	for _, reply := range []string{"-ERR no reply\n", "<media-bugs>\n", "-USAGE: <uuid>\n"} {
		c, cmd, callID, agentID := onACallWithAnAgent(t)
		if err := c.Mute(t.Context(), callID, agentID); err != nil {
			t.Fatal(err)
		}
		cmd.reply = reply
		c.checkLegs(t.Context(), agentID)
		if !muteFlag(t, c, callID) {
			t.Errorf("%q was taken for an open microphone", reply)
		}
	}
}

// The switch lists the bugs, the agent mutes, and only then is the list acted
// on. It is older than the mute.
func TestAMuteDuringTheReadingWins(t *testing.T) {
	t.Parallel()
	c, sw, pub, callID := mutedCall(t)
	// The flag is on and the switch's mute is off, so the list calls for a change.
	if err := c.Mute(t.Context(), callID, testAgentID); err != nil {
		t.Fatal(err)
	}
	sw.isMuted = false
	sw.afterList = func() {
		if err := c.Mute(t.Context(), callID, testAgentID); err != nil {
			t.Error(err)
		}
	}
	c.checkLegs(t.Context(), testAgentID)
	if !muteFlag(t, c, callID) {
		t.Error("an old list undid the mute")
	}
	for _, isMuted := range muteNews(pub) {
		if !isMuted {
			t.Error("an old list was announced")
		}
	}
}

// Muting puts an unanswered leg into early media at the switch, which ended the
// call of a phone that was still ringing.
func TestOnlyAnAnsweredLegCanBeMuted(t *testing.T) {
	t.Parallel()
	for state, want := range map[PartyState]error{
		PartyDialing: ErrLegNotAnswered, PartyRinging: ErrLegNotAnswered,
		PartyTalking: nil, PartyHeld: nil,
	} {
		c, sw, _, callID := mutedCall(t)
		if err := c.registry.Do(callID, func(call *Call) {
			call.PartyByChannel("agent-chan").State = state
		}); err != nil {
			t.Fatal(err)
		}
		if err := c.Mute(t.Context(), callID, testAgentID); !errors.Is(err, want) {
			t.Errorf("mute of a %s leg returned %v, want %v", state, err, want)
		}
		if got := sw.countSent("uuid_audio"); (got == 0) != (want != nil) {
			t.Errorf("mute of a %s leg sent %d commands", state, got)
		}
	}
}
