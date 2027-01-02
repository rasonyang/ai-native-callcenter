// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/esl"
)

// Mute silences the agent and not the supervisor who has joined (#1197).

// bargeRig is monitor_test.go's supervisor, with a switch that keeps the media
// bugs of the agent's leg in the order it runs them. A bug is the function with
// the leg that eavesdrops, and is listed without it, as the switch does.
type bargeRig struct {
	*monitorRig
	bugs []string
	// fails answers commands instead of the switch, by their first word. One
	// that times out has run all the same.
	fails map[string]error
	// afterMute runs when the switch has muted the leg and before the
	// application has the reply.
	afterMute func()
}

const muteBugName = "audio"

func newBargeRig(t *testing.T) *bargeRig {
	m := &bargeRig{monitorRig: newListedRig(t), bugs: []string{"mod_audio_stream"}, fails: map[string]error{}}
	m.holds()
	return m
}

// holds makes the switch hold these legs beside the agent's call.
func (m *bargeRig) holds(dumps ...map[string]string) {
	m.switchHolds(dumps...)
	held := m.cmd.replyFor
	m.cmd.replyFor = func(cmd string) (string, error) {
		name, _, _ := strings.Cut(cmd, " ")
		err := m.fails[name]
		if err != nil && !errors.Is(err, esl.ErrTimeout) {
			return "", err
		}
		out, ran := m.run(cmd)
		if !ran {
			out, _ = held(cmd)
		}
		if err != nil {
			return "", err
		}
		return out, nil
	}
}

func (m *bargeRig) run(cmd string) (out string, ran bool) {
	words := strings.Fields(cmd)
	switch {
	case words[0] == "uuid_audio" && words[2] == "start":
		if !slices.Contains(m.bugs, muteBugName) { // a second one changes nothing
			m.bugs = append(m.bugs, muteBugName)
		}
		if f := m.afterMute; f != nil {
			m.afterMute = nil
			f()
		}
	case words[0] == "uuid_audio":
		m.bugs = slices.DeleteFunc(m.bugs, func(b string) bool { return b == muteBugName })
	case words[0] == "uuid_buglist":
		for _, b := range m.bugs {
			function, _, _ := strings.Cut(b, " ")
			out += " <media-bug>\n  <function>" + function + "</function>\n </media-bug>\n"
		}
		return "<media-bugs>\n" + out + "</media-bugs>\n", true
	case words[0] == "uuid_transfer":
		bug := "eavesdrop " + words[1]
		if !slices.Contains(m.bugs, bug) {
			return "-ERR No such channel!\n", true
		}
		if want := "eavesdrop:" + m.chans[1]; words[2] != want || words[3] != "inline" {
			m.t.Errorf("sent %q, want the same eavesdrop again", cmd)
		}
		m.detach(words[1])
		m.bugs = append(m.bugs, bug)
	case words[0] == "uuid_kill":
		m.detach(words[1])
		return "+OK", true
	default:
		return "", false
	}
	return "+OK", true
}

func (m *bargeRig) attach(legID string) { m.bugs = append(m.bugs, "eavesdrop "+legID) }
func (m *bargeRig) detach(legID string) {
	m.bugs = slices.DeleteFunc(m.bugs, func(b string) bool { return b == "eavesdrop "+legID })
}

// join has the supervisor's phone answer in a mode.
func (m *bargeRig) join(mode string) (legID string) {
	m.t.Helper()
	m.monitor(mode)
	legID = m.leg()
	m.attach(legID)
	m.answer("+OK\n")
	return legID
}

func (m *bargeRig) mute() {
	m.t.Helper()
	if err := m.c.Mute(m.t.Context(), m.callID, m.agentID); err != nil {
		m.t.Fatalf("the mute is reported as %v", err)
	}
}

func (m *bargeRig) unmute() {
	m.t.Helper()
	if err := m.c.Unmute(m.t.Context(), m.callID, m.agentID); err != nil {
		m.t.Fatal(err)
	}
}

// isHeard is whether the customer hears a supervisor in BARGE: no mute runs
// after their bug.
func (m *bargeRig) isHeard(legID string) bool {
	at := slices.Index(m.bugs, "eavesdrop "+legID)
	return at >= 0 && at > slices.Index(m.bugs, muteBugName)
}

func (m *bargeRig) restarts() int { return m.count(0, "uuid_transfer ") }

// wantHeard is the outcome of decisions 1 to 3: the customer hears the
// supervisor, the agent was never opened, and no phone was rung or hung up.
func (m *bargeRig) wantHeard(legID string) {
	m.t.Helper()
	m.endPauses()
	if !m.isHeard(legID) {
		m.t.Errorf("the customer does not hear the supervisor: %q", m.bugs)
	}
	if !slices.Contains(m.bugs, muteBugName) || !muteFlag(m.t, m.c, m.callID) {
		m.t.Errorf("the agent is open: %q", m.bugs)
	}
	if n := m.count(0, "uuid_kill "); n != 0 {
		m.t.Errorf("%d legs were hung up", n)
	}
}

func TestACustomerHearsASupervisorWhicheverCameFirst(t *testing.T) {
	t.Run("BARGE, mute", func(t *testing.T) {
		m := newBargeRig(t)
		leg := m.join("BARGE")
		before, _ := m.c.Monitoring(m.supervisorID)
		m.mute()
		m.wantHeard(leg)
		if after, _ := m.c.Monitoring(m.supervisorID); after != before {
			t.Errorf("the supervisor is shown %+v, and was shown %+v", after, before)
		}
		m.wantTold("CONNECTING BARGE", "UP BARGE")
		if sent := m.lastOriginate(); !strings.Contains(sent, "max_session_transfers=1000000") {
			t.Errorf("the switch ends this leg at its 71st restart: %q", sent)
		}
		if n := m.count(0, "originate "); n != 1 {
			t.Errorf("the phone was rung %d times", n)
		}
		if n := m.count(0, "uuid_audio "); n != 1 {
			t.Errorf("%d commands to the agent's microphone, want the mute alone", n)
		}
	})
	t.Run("BARGE, mute, unmute, mute", func(t *testing.T) {
		m := newBargeRig(t)
		leg := m.join("BARGE")
		m.mute()
		m.wantHeard(leg)
		if n := m.restarts(); n != 1 {
			t.Errorf("%d restarts after the first mute, want one", n)
		}
		mark := len(m.cmd.sent)
		m.unmute()
		m.endPauses()
		if want := []string{"uuid_audio " + m.chans[1] + " stop"}; !slices.Equal(m.cmd.sent[mark:], want) {
			t.Errorf("the unmute sent %q, want %q", m.cmd.sent[mark:], want)
		}
		m.mute()
		m.wantHeard(leg)
	})
	t.Run("mute, BARGE", func(t *testing.T) { // control
		m := newBargeRig(t)
		m.mute()
		leg := m.join("BARGE")
		mark := len(m.cmd.sent)
		m.wantHeard(leg)
		if sent := m.cmd.sent[mark:]; len(sent) != 0 {
			t.Errorf("sent %q for a supervisor who is heard", sent)
		}
	})
	t.Run("a second mute", func(t *testing.T) { // control
		m := newBargeRig(t)
		m.mute()
		leg := m.join("BARGE")
		m.mute()
		m.wantHeard(leg)
		if n := m.restarts(); n != 0 {
			t.Errorf("%d restarts of a supervisor who is heard", n)
		}
	})
	t.Run("LISTEN, mute, BARGE", func(t *testing.T) { // control
		m := newBargeRig(t)
		m.join("LISTEN")
		m.mute()
		leg := m.join("BARGE")
		m.endPauses()
		if !m.isHeard(leg) || m.restarts() != 0 {
			t.Errorf("%q after %d restarts", m.bugs, m.restarts())
		}
	})
	t.Run("two supervisors in BARGE", func(t *testing.T) {
		m := newBargeRig(t)
		first := m.join("BARGE")
		second := uuid.Must(uuid.NewV7())
		if err := m.c.Monitor(t.Context(), m.callID, m.agentID, second, "1098", "BARGE"); err != nil {
			t.Fatal(err)
		}
		other := m.leg()
		m.attach(other)
		m.answer("+OK\n")
		m.mute()
		m.wantHeard(first)
		m.wantHeard(other)
	})
}

// Controls: the supervisor's voice does not go that way, or there is none.
func TestAMuteLeavesEverybodyElseAlone(t *testing.T) {
	for _, mode := range []string{"", "LISTEN", "WHISPER"} {
		m := newBargeRig(t)
		if mode != "" {
			m.join(mode)
		}
		mark := len(m.cmd.sent)
		m.mute()
		m.endPauses()
		if want := []string{"uuid_audio " + m.chans[1] + " start read mute 1"}; !slices.Equal(m.cmd.sent[mark:], want) {
			t.Errorf("%q: sent %q, want %q", mode, m.cmd.sent[mark:], want)
		}
	}
}

// The eavesdrop is attached before its originate's result is read, so the mute
// lands behind it while the supervisor is still shown as connecting. The leg is
// not transferred before that result.
func TestAMuteWhileTheSupervisorIsConnecting(t *testing.T) {
	t.Run("the result after the mute's reply", func(t *testing.T) {
		m := newBargeRig(t)
		m.monitor("BARGE")
		leg := m.leg()
		m.attach(leg)
		m.mute()
		m.endPauses()
		if n := m.restarts(); n != 0 {
			t.Errorf("%d transfers of a leg whose originate has not reported", n)
		}
		m.answer("+OK\n")
		m.wantHeard(leg)
		m.wantTold("CONNECTING BARGE", "UP BARGE")
	})
	t.Run("the result before the mute's reply", func(t *testing.T) {
		m := newBargeRig(t)
		m.monitor("BARGE")
		leg := m.leg()
		m.attach(leg)
		m.afterMute = func() { m.answer("+OK\n") }
		m.mute()
		m.wantHeard(leg)
		m.wantTold("CONNECTING BARGE", "UP BARGE")
	})
}

// The mute stands and is reported as done, whatever becomes of the step. What
// the switch does not confirm is looked at again until it answers.
func TestARestartTheSwitchDoesNotTake(t *testing.T) {
	// The refusal of a transfer is a bare -ERR, and the switch has hung the leg
	// up by then.
	for _, isHangupLost := range []bool{false, true} {
		t.Run(fmt.Sprintf("refused, hangup lost %v", isHangupLost), func(t *testing.T) {
			m := newBargeRig(t)
			leg := m.join("BARGE")
			m.fails["uuid_transfer"] = errors.New("-ERR")
			m.during("uuid_transfer", func() {
				m.detach(leg)
				if !isHangupLost {
					m.legHangsUp(leg, "EXCHANGE_ROUTING_ERROR")
				}
			})
			m.mute()
			m.endPauses()
			cause := "EXCHANGE_ROUTING_ERROR"
			if isHangupLost {
				cause = VanishedCause
			}
			m.wantTold("CONNECTING BARGE", "UP BARGE", "INTERRUPTED BARGE "+cause)
			if !muteFlag(t, m.c, m.callID) || !slices.Contains(m.bugs, muteBugName) {
				t.Error("the mute did not stand")
			}
		})
	}
	for _, tc := range []struct {
		name, command string
		err           error
	}{
		{"the restart was not confirmed", "uuid_transfer", esl.ErrTimeout},
		{"the restart got no turn on the link", "uuid_transfer", esl.ErrDown},
		{"the list was not answered", "uuid_buglist", esl.ErrTimeout},
		{"the restart was refused and the leg is up", "uuid_transfer", errors.New("-ERR")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newBargeRig(t)
			leg := m.join("BARGE")
			m.holds(observerDump(m.monitorRig, leg, nil))
			m.fails[tc.command] = fmt.Errorf("%w: %s", tc.err, tc.command)
			m.mute()
			m.endPause()
			if want := []time.Duration{0, voiceRetryPause}; !slices.Equal(m.pauses, want) {
				t.Fatalf("pauses %v, want %v", m.pauses, want)
			}
			clear(m.fails)
			m.wantHeard(leg)
			m.wantTold("CONNECTING BARGE", "UP BARGE")
		})
	}
	t.Run("the link is down", func(t *testing.T) {
		m := newBargeRig(t)
		leg := m.join("BARGE")
		m.cmd.up = false
		m.fails["uuid_transfer"] = esl.ErrDown
		m.mute()
		m.endPauses()
		if m.isHeard(leg) {
			t.Fatal("the rig restarted it")
		}
		m.cmd.up = true
		clear(m.fails)
		m.holds(observerDump(m.monitorRig, leg, nil))
		m.reconnect()
		m.wantHeard(leg)
		m.wantTold("CONNECTING BARGE", "UP BARGE")
	})
	// The supervisor hung up, and that was lost.
	t.Run("the leg is gone", func(t *testing.T) {
		m := newBargeRig(t)
		m.join("BARGE")
		m.during("uuid_buglist", func() { m.bugs = []string{"mod_audio_stream", muteBugName} })
		m.mute()
		m.endPauses()
		m.wantTold("CONNECTING BARGE", "UP BARGE", "INTERRUPTED BARGE "+VanishedCause)
	})
}

// The mute itself was not confirmed, and ran. The flag is read back first, on
// a goroutine of its own, and the supervisor is looked at after that.
func TestAMuteTheSwitchDidNotConfirmIsFollowedUp(t *testing.T) {
	m := newBargeRig(t)
	leg := m.join("BARGE")
	m.fails["uuid_audio"] = esl.ErrTimeout
	looks := make(chan func(), 1)
	m.c.after = func(_ time.Duration, f func()) { looks <- f }
	if err := m.c.Mute(t.Context(), m.callID, m.agentID); !errors.Is(err, esl.ErrTimeout) {
		t.Fatalf("err = %v, want the timeout", err)
	}
	select {
	case look := <-looks:
		look()
	case <-time.After(5 * time.Second):
		t.Fatal("nobody looked at the supervisor")
	}
	m.wantHeard(leg)
}

// A leave between the mute and the look leaves nothing to look at.
func TestALeaveBeforeTheLookSendsNothingMore(t *testing.T) {
	m := newBargeRig(t)
	m.join("BARGE")
	m.mute()
	m.leave()
	mark := len(m.cmd.sent)
	m.endPauses()
	if sent := m.cmd.sent[mark:]; len(sent) != 0 {
		t.Errorf("sent %q for a supervisor who has left", sent)
	}
}

// The leg is ended or replaced between the look and the restart. Nothing brings
// it back, and its refusal is no failure of what came after it.
func TestASupervisorWhoGoesDuringTheRestartStaysGone(t *testing.T) {
	for name, tc := range map[string]struct {
		act  func(*bargeRig)
		want []string
	}{
		"leaves":       {func(m *bargeRig) { m.leave() }, []string{"CONNECTING BARGE", "UP BARGE", "NONE"}},
		"signs out":    {func(m *bargeRig) { m.signOut() }, []string{"CONNECTING BARGE", "UP BARGE", "NONE"}},
		"changes mode": {func(m *bargeRig) { m.join("WHISPER") }, []string{"CONNECTING BARGE", "UP BARGE", "CHANGING WHISPER", "UP WHISPER"}},
	} {
		for _, command := range []string{"uuid_audio", "uuid_buglist", "uuid_transfer"} {
			t.Run(name+" during "+command, func(t *testing.T) {
				m := newBargeRig(t)
				leg := m.join("BARGE")
				m.during(command, func() { tc.act(m) })
				m.mute()
				if len(m.pending) > 0 {
					m.endPause() // the look, and the restart
				}
				// Only the leg that is up now is on the switch.
				if name == "changes mode" {
					m.holds(observerDump(m.monitorRig, m.leg(), nil))
				}
				m.endPauses()
				if slices.Contains(m.bugs, "eavesdrop "+leg) {
					t.Errorf("the ended leg is back: %q", m.bugs)
				}
				m.wantTold(tc.want...)
			})
		}
	}
}

// The application restarted between the mute and the step: both are on the
// switch, in the wrong order.
func TestAConnectThatFindsASilencedSupervisor(t *testing.T) {
	for _, isMuteFirst := range []bool{false, true} {
		m := newBargeRig(t)
		leg := uuid.NewString()
		m.bugs = []string{"eavesdrop " + leg, muteBugName}
		if isMuteFirst { // control
			slices.Reverse(m.bugs)
		}
		m.holds(observerDump(m.monitorRig, leg, nil))
		m.reconnect()
		m.wantHeard(leg)
		m.wantTold("UP BARGE")
		if got := m.restarts(); (got == 0) != isMuteFirst {
			t.Errorf("%d restarts with the bugs in the order %q", got, m.bugs)
		}
	}
}

// The leg was read while its phone rang. It answered, and the agent muted,
// before it was taken up, so the mute found nobody to follow.
func TestAConnectThatReadTheLegBeforeTheMute(t *testing.T) {
	m := newBargeRig(t)
	leg := uuid.NewString()
	m.holds(observerDump(m.monitorRig, leg, map[string]string{"Answer-State": "ringing", "Caller-Channel-Answered-Time": "0"}))
	m.during("uuid_dump "+leg, func() {
		m.attach(leg)
		m.mute()
	})
	m.reconnect()
	m.wantShown("CONNECTING BARGE")

	m.holds(observerDump(m.monitorRig, leg, nil))
	m.c.checkMonitoring(t.Context(), m.supervisorID)
	m.wantHeard(leg)
	m.wantTold("CONNECTING BARGE", "UP BARGE")
}
