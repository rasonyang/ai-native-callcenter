// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/esl"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
)

// What a supervisor is shown of the call they monitor (#1189, #912). The rig is
// monitor_test.go's: job results, hangups and the ends of the pauses are
// delivered by the test, on its own goroutine.

// told is the states the supervisor was sent, in order, one word each: the
// state with the mode, then what failed. NONE is the state going away.
func (m *monitorRig) told() []string {
	m.t.Helper()
	m.pub.mu.Lock()
	defer m.pub.mu.Unlock()
	out := []string{}
	for i, ev := range m.pub.events {
		if ev.Type != events.TypeAgentMonitoringChanged {
			continue
		}
		if ev.AgentID == nil || *ev.AgentID != m.supervisorID {
			m.t.Errorf("the event names agent %v, want the supervisor", ev.AgentID)
		}
		if sc := m.pub.scopes[i]; !sc.IsPrivate || !slices.Equal(sc.AgentIDs, []uuid.UUID{m.supervisorID}) ||
			sc.QueueID != nil || sc.IsBroadcast || !isNobody(sc.Involved) {
			m.t.Errorf("scope %+v, want the supervisor's alone", sc)
		}
		if ev.CallID != nil {
			m.t.Error("the envelope names the call, which makes it one of the call's events")
		}
		state, ok := ev.Payload["monitoring"].(Monitoring)
		if !ok {
			out = append(out, "NONE")
			continue
		}
		if state.CallID != m.callID || state.AgentID != m.agentID || state.AgentExtensionNumber != "1001" || state.EnteredAt.IsZero() {
			m.t.Errorf("state %+v does not name the call, the agent and the time", state)
		}
		out = append(out, wordOf(state))
	}
	return out
}

func isNobody(in events.Involved) bool {
	return len(in.AgentIDs) == 0 && len(in.QueueIDs) == 0 && !in.IsEverySupervisor
}

func wordOf(s Monitoring) string {
	word := string(s.State) + " " + s.Mode
	if s.IsModeChange && s.State == MonitoringStateConnecting {
		word = "CHANGING " + s.Mode
	}
	if s.IsInterrupted {
		word = "INTERRUPTED " + s.Mode
	}
	return strings.TrimSpace(word + " " + s.Cause)
}

func (m *monitorRig) wantTold(want ...string) {
	m.t.Helper()
	if got := m.told(); !slices.Equal(got, want) {
		m.t.Errorf("the supervisor was told\n  %q\nwant\n  %q", got, want)
	}
}

// wantShown is what a read answers now: the last word told.
func (m *monitorRig) wantShown(want string) {
	m.t.Helper()
	got := "NONE"
	if s, ok := m.c.Monitoring(m.supervisorID); ok {
		got = wordOf(s)
	}
	if got != want {
		m.t.Errorf("shown %q, want %q", got, want)
	}
}

func (m *monitorRig) up(mode string) (legID string) {
	m.t.Helper()
	m.monitor(mode)
	m.answer("+OK\n")
	return m.leg()
}

func (m *monitorRig) leg() string { return observerIDOf(m.t, m.lastOriginate()) }

func (m *monitorRig) legHangsUp(legID, cause string) {
	m.t.Helper()
	m.c.Handle(m.t.Context(), raw("CHANNEL_HANGUP_COMPLETE", legID, "outbound",
		map[string]string{"variable_aicc_observer": "X", "Hangup-Cause": cause}))
}

func (m *monitorRig) agentHangsUp() {
	m.t.Helper()
	m.c.Handle(m.t.Context(), raw("CHANNEL_HANGUP_COMPLETE", m.chans[1], "outbound", nil))
}

func (m *monitorRig) endPauses() {
	m.t.Helper()
	for len(m.pending) > 0 {
		m.endPause()
	}
}

func (m *monitorRig) leave() {
	m.t.Helper()
	if err := m.c.LeaveMonitoring(m.t.Context(), m.supervisorID); err != nil {
		m.t.Fatalf("leave: %v", err)
	}
}

// signOut signs the supervisor out, and lets the kill go that it leaves to a
// timer.
func (m *monitorRig) signOut() {
	m.t.Helper()
	n := len(m.pauses)
	m.c.EndMonitoring(m.t.Context(), m.supervisorID)
	if len(m.pauses) > n && m.pauses[len(m.pauses)-1] == 0 {
		last := len(m.pending) - 1
		kill := m.pending[last]
		m.pending = m.pending[:last]
		kill()
	}
}

func TestTheSupervisorIsShownConnectingThenUp(t *testing.T) {
	m := newMonitorRig(t)
	m.wantShown("NONE")
	m.monitor("LISTEN")
	m.wantShown("CONNECTING LISTEN")
	m.answer("+OK\n")
	m.wantShown("UP LISTEN")
	m.wantTold("CONNECTING LISTEN", "UP LISTEN")
	if len(m.pending) != 0 {
		t.Errorf("%d timers wait after a leg came up", len(m.pending))
	}
}

// The old leg's hangup comes after the new leg took its place at the phone, as
// measured on the switch, and is about neither.
func TestAModeChangeIsShownAsOneAndTheOldLegsHangupChangesNothing(t *testing.T) {
	m := newMonitorRig(t)
	old := m.up("LISTEN")
	m.monitor("BARGE")
	m.legHangsUp(old, "NORMAL_CLEARING")
	m.answer("+OK\n")
	m.legHangsUp(old, "NORMAL_CLEARING")
	m.endPauses()
	m.wantTold("CONNECTING LISTEN", "UP LISTEN", "CHANGING BARGE", "UP BARGE")
}

// A second press before the first leg was up changes nothing that was running.
func TestAModeChosenWhileConnectingIsNoChange(t *testing.T) {
	m := newMonitorRig(t)
	m.monitor("LISTEN")
	m.monitor("WHISPER")
	m.answer("+OK\n")
	m.monitor("BARGE")
	m.monitor("LISTEN")
	m.wantTold("CONNECTING LISTEN", "CONNECTING WHISPER", "UP WHISPER", "CHANGING BARGE", "CHANGING LISTEN")
}

func TestABusyPhoneThatThenAnswersIsOneChange(t *testing.T) {
	m := newMonitorRig(t)
	m.up("LISTEN")
	m.monitor("WHISPER")
	for range observerBusyRetries {
		m.legHangsUp(m.leg(), "USER_BUSY")
		m.answer("-ERR USER_BUSY\n")
		m.endPause()
	}
	m.answer("+OK\n")
	m.wantTold("CONNECTING LISTEN", "UP LISTEN", "CHANGING WHISPER", "UP WHISPER")
}

func TestABusyPhoneIsToldOnceWhenItsRetriesRunOut(t *testing.T) {
	m := newMonitorRig(t)
	m.up("LISTEN")
	m.monitor("WHISPER")
	for range observerBusyRetries {
		m.answer("-ERR USER_BUSY\n")
		m.endPause()
	}
	m.answer("-ERR USER_BUSY\n")
	m.endPauses()
	m.wantTold("CONNECTING LISTEN", "UP LISTEN", "CHANGING WHISPER", "FAILED WHISPER USER_BUSY")

	// It stays readable, until the supervisor starts again.
	m.wantShown("FAILED WHISPER USER_BUSY")
	m.monitor("LISTEN")
	m.wantShown("CONNECTING LISTEN")
}

// Each cause a phone can give is told, whichever of the leg's hangup and the
// job's result is read first; a phone that is gone gives no leg to hang up.
func TestALegThatDoesNotComeUpIsToldWithItsCause(t *testing.T) {
	for _, cause := range []string{"USER_BUSY", "CALL_REJECTED", "NO_ANSWER", "USER_NOT_REGISTERED"} {
		for _, order := range []string{"job only", "hangup first", "job first"} {
			t.Run(cause+", "+order, func(t *testing.T) {
				m := newMonitorRig(t)
				m.monitor("LISTEN")
				if order == "hangup first" {
					m.legHangsUp(m.leg(), cause)
					m.wantShown("CONNECTING LISTEN")
				}
				m.answer("-ERR " + cause + "\n")
				if order == "job first" {
					m.legHangsUp(m.leg(), cause)
				}
				m.endPauses()
				m.wantTold("CONNECTING LISTEN", "FAILED LISTEN "+cause)
			})
		}
	}
}

// The leg ends and the call goes on: told, once, after the time a hangup of the
// agent's leg would have had to arrive.
func TestALegThatEndsAloneIsTold(t *testing.T) {
	for name, end := range map[string]func(*monitorRig){
		"after it was up": func(m *monitorRig) { m.legHangsUp(m.up("BARGE"), "NORMAL_CLEARING") },
		"its hangup read before the job": func(m *monitorRig) {
			m.monitor("BARGE")
			m.legHangsUp(m.leg(), "NORMAL_CLEARING")
			m.answer("+OK\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMonitorRig(t)
			end(m)
			m.wantShown("UP BARGE")
			if !slices.Equal(m.pauses, []time.Duration{lateHangupWait}) {
				t.Fatalf("pauses %v, want one of %s", m.pauses, lateHangupWait)
			}
			m.endPauses()
			m.wantTold("CONNECTING BARGE", "UP BARGE", "INTERRUPTED BARGE NORMAL_CLEARING")
			m.agentHangsUp()
			m.wantShown("NONE")
		})
	}
}

// The agent's call is over: the state goes without a message, whichever leg's
// hangup is read first and however far the phone had come.
func TestTheEndOfTheAgentsCallIsNoFailure(t *testing.T) {
	for name, tc := range map[string]struct {
		run  func(*monitorRig)
		want []string
	}{
		"the agent's leg first": {func(m *monitorRig) {
			leg := m.up("LISTEN")
			m.agentHangsUp()
			m.legHangsUp(leg, "NORMAL_CLEARING")
		}, []string{"CONNECTING LISTEN", "UP LISTEN", "NONE"}},
		"the supervisor's leg first": {func(m *monitorRig) {
			m.legHangsUp(m.up("LISTEN"), "NORMAL_CLEARING")
			m.agentHangsUp()
		}, []string{"CONNECTING LISTEN", "UP LISTEN", "NONE"}},
		"the originate in flight, then refused": {func(m *monitorRig) {
			m.monitor("LISTEN")
			m.agentHangsUp()
			m.answer("-ERR NO_ANSWER\n")
		}, []string{"CONNECTING LISTEN", "NONE"}},
		"the originate in flight, then answered": {func(m *monitorRig) {
			m.monitor("LISTEN")
			m.agentHangsUp()
			m.answer("+OK\n")
			m.legHangsUp(m.leg(), "NORMAL_CLEARING")
		}, []string{"CONNECTING LISTEN", "NONE"}},
		"a retry's pause": {func(m *monitorRig) {
			m.up("LISTEN")
			m.monitor("WHISPER")
			m.answer("-ERR USER_BUSY\n")
			mark := len(m.cmd.sent)
			m.agentHangsUp()
			m.endPauses()
			if n := m.count(mark, "originate "); n != 0 {
				m.t.Errorf("the phone was asked %d more times about a call that is over", n)
			}
		}, []string{"CONNECTING LISTEN", "UP LISTEN", "CHANGING WHISPER", "NONE"}},
		"after a failure": {func(m *monitorRig) {
			m.monitor("LISTEN")
			m.answer("-ERR NO_ANSWER\n")
			m.agentHangsUp()
		}, []string{"CONNECTING LISTEN", "FAILED LISTEN NO_ANSWER", "NONE"}},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMonitorRig(t)
			tc.run(m)
			m.endPauses()
			m.wantTold(tc.want...)
			m.wantShown("NONE")
		})
	}
}

// A send the switch did not confirm may have run: it is told as not sent, and
// the leg that then comes up is shown, because the supervisor may be heard.
func TestAnUnconfirmedSendIsToldAndALegThatComesUpAnywayIsShown(t *testing.T) {
	m := newMonitorRig(t)
	m.cmd.err = fmt.Errorf("%w: bgapi originate", esl.ErrTimeout)
	if err := m.c.Monitor(t.Context(), m.callID, m.agentID, m.supervisorID, "1099", "BARGE"); !errors.Is(err, esl.ErrTimeout) {
		t.Fatalf("err = %v, want the timeout", err)
	}
	m.cmd.err = nil
	m.wantShown("FAILED BARGE NOT_SENT")
	m.answer("+OK\n")
	m.wantTold("CONNECTING BARGE", "FAILED BARGE NOT_SENT", "UP BARGE")
}

// A request that is refused says so itself. One the switch did not take leaves
// nothing shown; one for an agent who is not on the call changes nothing.
func TestARefusedRequestShowsNothingNew(t *testing.T) {
	m := newMonitorRig(t)
	m.cmd.err = esl.ErrDown
	if err := m.c.Monitor(t.Context(), m.callID, m.agentID, m.supervisorID, "1099", "LISTEN"); !errors.Is(err, esl.ErrDown) {
		t.Fatalf("err = %v, want the link down", err)
	}
	m.cmd.err = nil
	m.wantShown("NONE")

	m.up("LISTEN")
	mark := len(m.cmd.sent)
	if err := m.c.Monitor(t.Context(), m.callID, uuid.New(), m.supervisorID, "1099", "LISTEN"); !errors.Is(err, ErrNoAgentLeg) {
		t.Fatalf("err = %v, want ErrNoAgentLeg", err)
	}
	m.wantShown("UP LISTEN")
	if sent := m.cmd.sent[mark:]; len(sent) != 0 {
		t.Errorf("sent %q for a refused request", sent)
	}
}

// ---------------------------------------------------------------------------
// Two things at once: the second comes while the switch is answering the first.
// ---------------------------------------------------------------------------

// during runs f once, while the switch is answering the first command with a
// prefix.
func (m *monitorRig) during(prefix string, f func()) {
	held, isDone := m.cmd.replyFor, false
	m.cmd.replyFor = func(cmd string) (out string, err error) {
		if held != nil {
			out, err = held(cmd)
		}
		if !isDone && strings.HasPrefix(cmd, prefix) {
			isDone = true
			f()
		}
		return out, err
	}
}

// job delivers the result of one leg's originate, whichever was sent last.
func (m *monitorRig) job(legID, body string) {
	m.t.Helper()
	ev, _ := Normalize(esl.NewEvent(map[string]string{
		"Event-Name": "BACKGROUND_JOB", "Job-UUID": uuid.NewString(), "Job-Command": "originate",
		"Job-Command-Arg": "{origination_uuid=" + legID + ",x=y}user/1099"}, body))
	m.c.HandleJob(m.t.Context(), ev)
}

func (m *monitorRig) wantKilled(mark int, legID string) {
	m.t.Helper()
	if kill := "uuid_kill " + legID + " NORMAL_CLEARING"; !slices.Contains(m.cmd.sent[mark:], kill) {
		m.t.Errorf("sent %q, want %q: the leg stays in the call unseen", m.cmd.sent[mark:], kill)
	}
}

// Another tab, or an API key. The later request holds, is the only one that
// rings the phone, and its leg is the one shown and left. The phone is still
// letting go of the first leg, so its busy is asked again.
func TestOfTwoRequestsAtOnceTheLaterHolds(t *testing.T) {
	m := newMonitorRig(t)
	m.up("LISTEN")
	mark := len(m.cmd.sent)
	m.during("uuid_kill", func() { m.monitor("BARGE") })
	m.monitor("WHISPER")
	if n := m.count(mark, "originate "); n != 1 || !strings.Contains(m.lastOriginate(), "aicc_observer=BARGE") {
		t.Errorf("%d originates, the last %q, want the later request's alone", n, m.lastOriginate())
	}
	m.answer("-ERR USER_BUSY\n")
	m.endPauses()
	m.answer("+OK\n")
	m.wantShown("UP BARGE")
	mark = len(m.cmd.sent)
	m.leave()
	m.wantKilled(mark, m.leg())
	m.wantTold("CONNECTING LISTEN", "UP LISTEN", "CHANGING WHISPER", "CHANGING BARGE", "UP BARGE", "NONE")
}

func TestLeavingDuringAModeChangeStopsIt(t *testing.T) {
	m := newMonitorRig(t)
	m.up("LISTEN")
	mark := len(m.cmd.sent)
	m.during("uuid_kill", m.leave)
	m.monitor("WHISPER")
	if n := m.count(mark, "originate "); n != 0 {
		t.Errorf("the phone was asked %d times after its supervisor left", n)
	}
	m.wantTold("CONNECTING LISTEN", "UP LISTEN", "CHANGING WHISPER", "NONE")
}

// The other way round: what was started during the leave is not let go with it.
func TestARequestDuringALeaveHolds(t *testing.T) {
	m := newMonitorRig(t)
	m.up("BARGE")
	m.during("uuid_kill", func() { m.monitor("LISTEN") })
	m.leave()
	m.answer("+OK\n")
	m.wantShown("UP LISTEN")
	mark := len(m.cmd.sent)
	m.leave()
	m.wantKilled(mark, m.leg())
}

// A request waits for the kill of the leg before it, as long as a command may
// take. It has no leg that could be missing.
func TestARequestStillWaitingForAKillIsNotTakenForLost(t *testing.T) {
	for name, look := range map[string]func(*monitorRig){
		"a read":      func(m *monitorRig) { m.c.checkMonitoring(m.t.Context(), m.supervisorID) },
		"a reconnect": func(m *monitorRig) { _, _ = m.c.AdoptLiveChannels(m.t.Context()) },
	} {
		t.Run(name, func(t *testing.T) {
			m := newListedRig(t)
			m.up("LISTEN")
			m.switchHolds()
			m.during("uuid_kill", func() { look(m); m.endPauses() })
			m.monitor("WHISPER")
			m.answer("+OK\n")
			m.wantTold("CONNECTING LISTEN", "UP LISTEN", "CHANGING WHISPER", "UP WHISPER")
		})
	}
}

// The switch did not confirm the originate, and the kill came before it had
// made the channel.
func TestAnUnconfirmedLegThatIsReplacedOrLeftIsEndedWhenItComesUp(t *testing.T) {
	for name, tc := range map[string]struct {
		then func(*monitorRig)
		want string
	}{
		"another mode": {func(m *monitorRig) { m.monitor("LISTEN") }, "CONNECTING LISTEN"},
		"a leave":      {func(m *monitorRig) { m.leave() }, "FAILED BARGE NOT_SENT"},
		"a sign-out":   {func(m *monitorRig) { m.signOut() }, "NONE"},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMonitorRig(t)
			m.cmd.err = esl.ErrTimeout
			_ = m.c.Monitor(t.Context(), m.callID, m.agentID, m.supervisorID, "1099", "BARGE")
			m.cmd.err = nil
			late := m.leg()
			m.cmd.replyFor = func(cmd string) (string, error) {
				if strings.HasPrefix(cmd, "uuid_kill "+late) {
					return "-ERR No such channel!", nil
				}
				return "", nil
			}
			tc.then(m)
			mark := len(m.cmd.sent)
			m.job(late, "+OK\n")
			m.endPauses()
			m.wantKilled(mark, late)
			m.wantShown(tc.want)
		})
	}
}

// The kill of a leave comes before the switch has made the channel, and the leg
// is up by the time that kill is answered.
func TestALegThatComesUpWhileItIsBeingLeftIsEnded(t *testing.T) {
	for name, tc := range map[string]struct {
		isConfirmed bool
		want        string
	}{"asked for": {true, "NONE"}, "not confirmed": {false, "FAILED BARGE NOT_SENT"}} {
		t.Run(name, func(t *testing.T) {
			m := newMonitorRig(t)
			if !tc.isConfirmed {
				m.cmd.err = esl.ErrTimeout
			}
			_ = m.c.Monitor(t.Context(), m.callID, m.agentID, m.supervisorID, "1099", "BARGE")
			m.cmd.err = nil
			m.cmd.replyFor = func(string) (string, error) { return "-ERR No such channel!", nil }
			m.during("uuid_kill", func() { m.answer("+OK\n") })
			m.leave()
			mark := len(m.cmd.sent)
			m.endPauses()
			m.wantKilled(mark, m.leg())
			m.wantShown(tc.want)
			for _, word := range m.told() {
				if word == "UP BARGE" {
					t.Error("told that the leg is up after leaving it")
				}
			}
		})
	}
}

// An unconfirmed leg has ended before its result is read.
func TestTheLateResultOfALegThatHasEndedShowsNothing(t *testing.T) {
	m := newMonitorRig(t)
	m.cmd.err = esl.ErrTimeout
	_ = m.c.Monitor(t.Context(), m.callID, m.agentID, m.supervisorID, "1099", "BARGE")
	m.cmd.err = nil
	m.legHangsUp(m.leg(), "NORMAL_CLEARING")
	m.answer("+OK\n")
	m.wantShown("FAILED BARGE NOT_SENT")
}

// lateReply answers a bgapi after what became of the command has been read, or
// something else has been asked for meanwhile, and says that it timed out.
type lateReply struct {
	*fakeCommander
	first func()
}

func (l *lateReply) BgAPI(cmd string) (string, error) {
	out, err := l.fakeCommander.BgAPI(cmd)
	if first := l.first; first != nil {
		l.first = nil
		first()
		return "", esl.ErrTimeout
	}
	return out, err
}

func TestATimeoutAfterTheResultIsNoFailure(t *testing.T) {
	m := newMonitorRig(t)
	m.c.adapter = NewAdapter(&lateReply{m.cmd, func() { m.answer("+OK\n") }}, "aicc.test")
	m.monitor("BARGE")
	m.wantTold("CONNECTING BARGE", "UP BARGE")
}

// A look at a leg that takes its time says nothing about the next request's.
func TestALateLookAtAReplacedLegLeavesTheNewOne(t *testing.T) {
	m := newListedRig(t)
	m.monitor("LISTEN")
	m.switchHolds()
	m.c.checkMonitoring(t.Context(), m.supervisorID)
	m.monitor("BARGE")
	m.answer("+OK\n")
	m.endPauses()
	mark := len(m.cmd.sent)
	m.leave()
	m.wantKilled(mark, m.leg())
	m.wantTold("CONNECTING LISTEN", "CONNECTING BARGE", "UP BARGE", "NONE")
}

// The supervisor was given another phone, or took a seat, while they monitored.
func TestTheLegAtTheSupervisorsFormerPhoneIsEnded(t *testing.T) {
	m := newMonitorRig(t)
	old := m.up("BARGE")
	mark := len(m.cmd.sent)
	if err := m.c.Monitor(t.Context(), m.callID, m.agentID, m.supervisorID, "1098", "LISTEN"); err != nil {
		t.Fatal(err)
	}
	m.wantKilled(mark, old)
	m.answer("+OK\n")
	mark = len(m.cmd.sent)
	m.leave()
	m.wantKilled(mark, m.leg())
	m.wantTold("CONNECTING BARGE", "UP BARGE", "CHANGING LISTEN", "UP LISTEN", "NONE")
}

// One phone holds one leg: whoever was monitoring from it no longer is.
func TestAPhoneTakenByAnotherSupervisorEndsTheStateOfTheFirst(t *testing.T) {
	m := newMonitorRig(t)
	old := m.up("LISTEN")
	mark := len(m.cmd.sent)
	other := uuid.New()
	if err := m.c.Monitor(t.Context(), m.callID, m.agentID, other, "1099", "BARGE"); err != nil {
		t.Fatal(err)
	}
	m.answer("+OK\n")
	m.wantKilled(mark, old)
	m.wantShown("NONE")
	if s, ok := m.c.Monitoring(other); !ok || wordOf(s) != "UP BARGE" {
		t.Errorf("the second supervisor is shown %+v (%v), want in the call", s, ok)
	}
}

// A dump is older than what was done since it was read.
func TestALegThatEndedDuringAReconnectIsNotTakenUp(t *testing.T) {
	t.Run("left", func(t *testing.T) {
		m := newListedRig(t)
		leg := m.up("BARGE")
		m.switchHolds(observerDump(m, leg, nil))
		m.during("uuid_dump", m.leave)
		m.reconnect()
		m.legHangsUp(leg, "NORMAL_CLEARING")
		m.endPauses()
		m.wantTold("CONNECTING BARGE", "UP BARGE", "NONE")
	})
	t.Run("hung up, after a restart", func(t *testing.T) {
		m := newListedRig(t)
		leg := uuid.NewString()
		m.switchHolds(observerDump(m, leg, nil))
		m.during("uuid_dump "+m.chans[0], func() { m.legHangsUp(leg, "NORMAL_CLEARING") })
		m.reconnect()
		m.wantTold()
	})
}

// Sent just before the listing, whose answer was older than the channel.
func TestALegWhoseChannelIsMadeAfterTheListingIsKept(t *testing.T) {
	m := newListedRig(t)
	m.monitor("BARGE")
	m.switchHolds()
	if _, err := m.c.AdoptLiveChannels(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.switchHolds(observerDump(m, m.leg(), nil))
	m.endPauses()
	m.answer("+OK\n")
	m.wantTold("CONNECTING BARGE", "UP BARGE")
}

// The leave was too early for the channel, and the reconnect finds the leg up.
func TestALegThatIsBeingLeftIsEndedAtTheReconnect(t *testing.T) {
	m := newListedRig(t)
	m.monitor("BARGE")
	m.cmd.err = esl.ErrTimeout
	_ = m.c.LeaveMonitoring(t.Context(), m.supervisorID)
	m.cmd.err = nil
	m.switchHolds(observerDump(m, m.leg(), nil))
	mark := len(m.cmd.sent)
	m.reconnect()
	m.wantKilled(mark, m.leg())
	m.legHangsUp(m.leg(), "NORMAL_CLEARING")
	m.answer("+OK\n")
	for _, word := range m.told() {
		if word == "UP BARGE" {
			t.Error("told that the leg is up after leaving it")
		}
	}
}

// The kill of the old leg did not reach the switch, and the new one came up.
func TestAReplacedLegTheSwitchStillHasIsEndedAtTheReconnect(t *testing.T) {
	m := newListedRig(t)
	old := m.up("BARGE")
	m.cmd.replyFor = func(cmd string) (string, error) {
		if strings.HasPrefix(cmd, "uuid_kill ") {
			return "", esl.ErrDown
		}
		return "", nil
	}
	m.up("LISTEN")
	m.switchHolds(observerDump(m, old, nil), observerDump(m, m.leg(), nil))
	mark := len(m.cmd.sent)
	m.reconnect()
	m.wantKilled(mark, old)
	if n := m.count(mark, "uuid_kill "); n != 1 {
		t.Errorf("%d kills, want the replaced leg's alone", n)
	}
	m.wantShown("UP LISTEN")
}

func TestLeavingEndsTheLegFromEachMode(t *testing.T) {
	for _, mode := range []string{"LISTEN", "WHISPER", "BARGE"} {
		t.Run(mode, func(t *testing.T) {
			m := newMonitorRig(t)
			leg := m.up(mode)
			mark := len(m.cmd.sent)
			m.leave()
			if want := []string{"uuid_kill " + leg + " NORMAL_CLEARING"}; !slices.Equal(m.cmd.sent[mark:], want) {
				t.Errorf("sent %q, want %q: the supervisor's own leg and nothing else", m.cmd.sent[mark:], want)
			}
			m.legHangsUp(leg, "NORMAL_CLEARING")
			mark = len(m.cmd.sent)
			m.leave() // twice
			m.agentHangsUp()
			m.leave() // after the call ended
			m.endPauses()
			if sent := m.cmd.sent[mark:]; len(sent) != 0 {
				t.Errorf("sent %q with nothing to end", sent)
			}
			m.wantTold("CONNECTING "+mode, "UP "+mode, "NONE")
		})
	}
}

func TestLeavingWhileThePhoneIsAsked(t *testing.T) {
	t.Run("ringing", func(t *testing.T) {
		m := newMonitorRig(t)
		m.monitor("LISTEN")
		m.leave()
		m.legHangsUp(m.leg(), "NORMAL_CLEARING")
		m.answer("-ERR ORIGINATOR_CANCEL\n")
		m.endPauses()
		m.wantTold("CONNECTING LISTEN", "NONE")
	})
	t.Run("a retry's pause", func(t *testing.T) {
		m := newMonitorRig(t)
		m.up("LISTEN")
		m.monitor("WHISPER")
		m.legHangsUp(m.leg(), "USER_BUSY")
		m.answer("-ERR USER_BUSY\n")
		mark := len(m.cmd.sent)
		m.leave()
		m.endPauses()
		if sent := m.cmd.sent[mark:]; len(sent) != 0 {
			t.Errorf("sent %q after leaving: the retry still rang the phone", sent)
		}
		m.wantTold("CONNECTING LISTEN", "UP LISTEN", "CHANGING WHISPER", "NONE")
	})
	// The refused leg is still held when the leave is sent and not confirmed.
	t.Run("a retry's pause, not confirmed", func(t *testing.T) {
		m := newMonitorRig(t)
		m.up("LISTEN")
		m.monitor("WHISPER")
		m.answer("-ERR USER_BUSY\n")
		m.cmd.err = esl.ErrTimeout
		_ = m.c.LeaveMonitoring(t.Context(), m.supervisorID)
		m.cmd.err = nil
		mark := len(m.cmd.sent)
		m.endPauses()
		if n := m.count(mark, "originate "); n != 0 {
			t.Errorf("the phone was asked %d times after its supervisor left", n)
		}
		m.wantTold("CONNECTING LISTEN", "UP LISTEN", "CHANGING WHISPER", "NONE")
	})
	// The kill reached the switch before the originate had made the channel. The
	// leg comes up with nobody shown it, so it is ended when it reports.
	t.Run("before the channel exists", func(t *testing.T) {
		m := newMonitorRig(t)
		m.monitor("BARGE")
		m.cmd.reply = "-ERR No such channel!"
		m.leave()
		m.cmd.reply = ""
		mark := len(m.cmd.sent)
		m.answer("+OK\n")
		m.endPauses()
		if kill := "uuid_kill " + m.leg() + " NORMAL_CLEARING"; !slices.Contains(m.cmd.sent[mark:], kill) {
			t.Errorf("sent %q, want %q: the supervisor would be in the call unseen", m.cmd.sent[mark:], kill)
		}
		m.wantTold("CONNECTING BARGE", "NONE")
	})
}

// A kill the switch did not take leaves the leg up, so it stays shown; one it
// did not confirm may run, and then the hangup is the answer and no failure.
func TestLeavingThatTheSwitchDoesNotTakeKeepsTheState(t *testing.T) {
	t.Run("the link is down", func(t *testing.T) {
		m := newMonitorRig(t)
		leg := m.up("BARGE")
		m.cmd.err = esl.ErrDown
		if err := m.c.LeaveMonitoring(t.Context(), m.supervisorID); !errors.Is(err, esl.ErrDown) {
			t.Fatalf("err = %v, want the link down", err)
		}
		m.cmd.err = nil
		m.wantShown("UP BARGE")
		m.legHangsUp(leg, "NORMAL_CLEARING")
		m.endPauses()
		m.wantShown("INTERRUPTED BARGE NORMAL_CLEARING")
	})
	t.Run("not confirmed, up", func(t *testing.T) {
		m := newMonitorRig(t)
		leg := m.up("BARGE")
		m.cmd.err = esl.ErrTimeout
		if err := m.c.LeaveMonitoring(t.Context(), m.supervisorID); !errors.Is(err, esl.ErrTimeout) {
			t.Fatalf("err = %v, want the timeout", err)
		}
		m.wantShown("UP BARGE")
		m.legHangsUp(leg, "NORMAL_CLEARING")
		m.endPauses()
		m.wantTold("CONNECTING BARGE", "UP BARGE", "NONE")
	})
	t.Run("not confirmed, ringing", func(t *testing.T) {
		m := newMonitorRig(t)
		m.up("LISTEN")
		m.monitor("BARGE")
		m.cmd.err = esl.ErrTimeout
		_ = m.c.LeaveMonitoring(t.Context(), m.supervisorID)
		m.cmd.err = nil
		m.answer("-ERR USER_BUSY\n")
		if len(m.pending) != 0 {
			t.Error("the phone is to be asked again after its supervisor left")
		}
		m.wantTold("CONNECTING LISTEN", "UP LISTEN", "CHANGING BARGE", "NONE")
	})
}

// A failure is not something to leave: it stays readable.
func TestLeavingAFailureChangesNothing(t *testing.T) {
	m := newMonitorRig(t)
	m.monitor("LISTEN")
	m.legHangsUp(m.leg(), "NO_ANSWER")
	m.answer("-ERR NO_ANSWER\n")
	mark := len(m.cmd.sent)
	m.leave()
	m.wantShown("FAILED LISTEN NO_ANSWER")
	if sent := m.cmd.sent[mark:]; len(sent) != 0 {
		t.Errorf("sent %q for a leg that never came up", sent)
	}
}

func TestLeavingDoesNotTouchAnotherSupervisor(t *testing.T) {
	m := newMonitorRig(t)
	other := uuid.New()
	if err := m.c.Monitor(t.Context(), m.callID, m.agentID, other, "1098", "LISTEN"); err != nil {
		t.Fatal(err)
	}
	m.answer("+OK\n")
	m.pub.events, m.pub.scopes = nil, nil // told() is about the rig's supervisor
	m.up("BARGE")
	m.leave()
	if s, ok := m.c.Monitoring(other); !ok || wordOf(s) != "UP LISTEN" {
		t.Errorf("the other supervisor is shown %+v (%v), want still listening", s, ok)
	}
	m.wantTold("CONNECTING BARGE", "UP BARGE", "NONE")
}

// Signing out, a suspension and a password reset end the leg by its person
// (#203, #1207), and the state goes with it: a leg that is up, one still asked
// for and a failure.
func TestEndMonitoringEndsTheState(t *testing.T) {
	for name, before := range map[string]func(*monitorRig){
		"up":         func(m *monitorRig) { m.up("LISTEN") },
		"connecting": func(m *monitorRig) { m.monitor("LISTEN") },
		"failed":     func(m *monitorRig) { m.monitor("LISTEN"); m.answer("-ERR NO_ANSWER\n") },
	} {
		t.Run(name, func(t *testing.T) {
			m := newMonitorRig(t)
			before(m)
			m.c.EndMonitoring(t.Context(), m.agentID) // somebody else
			if s, ok := m.c.Monitoring(m.supervisorID); !ok {
				t.Fatalf("another person's sign-out took the state: %+v", s)
			}
			m.signOut()
			m.endPauses()
			m.wantShown("NONE")
		})
	}
}

// Nothing of it is on the call: what GET /calls and the CDR read is the same as
// before, and every event is the supervisor's own (a control).
func TestMonitoringLeavesTheCallAsItWas(t *testing.T) {
	m := newMonitorRig(t)
	before, err := m.c.registry.Snapshot(m.callID)
	if err != nil {
		t.Fatal(err)
	}
	m.up("LISTEN")
	m.up("BARGE")
	after, err := m.c.registry.Snapshot(m.callID)
	if err != nil {
		t.Fatal(err)
	}
	if a, b := fmt.Sprintf("%+v", before), fmt.Sprintf("%+v", after); len(before.Parties) != len(after.Parties) || len(a) != len(b) {
		t.Errorf("the call changed\n%s\n%s", a, b)
	}
	for _, ev := range m.pub.events {
		if ev.Type != events.TypeAgentMonitoringChanged {
			t.Errorf("monitoring published %s", ev.Type)
		}
	}
}

// ---------------------------------------------------------------------------
// The switch is asked: a restart, a link that was down, a lost event.
// ---------------------------------------------------------------------------

// newListedRig is a rig whose call has channel ids a listing can carry: the
// switch's are UUIDs, and a row with anything else is not read.
func newListedRig(t *testing.T) *monitorRig {
	t.Helper()
	m := newMonitorRig(t)
	for i, old := range m.chans {
		m.chans[i] = uuid.NewString()
		if err := m.c.registry.BindChannel(m.chans[i], m.callID); err != nil {
			t.Fatal(err)
		}
		if err := m.c.registry.Do(m.callID, func(call *Call) {
			call.PartyByChannel(old).ChannelID = m.chans[i]
		}); err != nil {
			t.Fatal(err)
		}
	}
	return m
}

// observerDump is what the switch holds of a monitoring leg, with the headers
// uuid_dump gave on 1.11.5 (2026-12-30, #1189). A ringing leg runs no
// application, so nothing here relies on its data.
func observerDump(m *monitorRig, legID string, extra map[string]string) map[string]string {
	d := map[string]string{
		"Unique-ID": legID, "Call-Direction": "outbound", "Answer-State": "answered",
		"Caller-Destination-Number": "1099", "Caller-Channel-Created-Time": "1798640914452906",
		"Caller-Channel-Answered-Time": "1798640914462884", "variable_dialed_user": "1099",
		"variable_aicc_observer": "BARGE", "variable_origination_caller_id_number": "1001",
		"variable_sip_h_X-AICC-Call-Id":     m.callID.String(),
		"variable_aicc_observer_agent_id":   m.supervisorID.String(),
		"variable_aicc_observed_agent_id":   m.agentID.String(),
		"variable_aicc_observed_channel_id": m.chans[1],
	}
	maps.Copy(d, extra)
	return d
}

// switchHolds makes the switch list the agent's call and these legs.
func (m *monitorRig) switchHolds(dumps ...map[string]string) {
	m.t.Helper()
	rows, byID := []string{}, map[string]string{}
	for _, d := range append(dumps,
		map[string]string{"Unique-ID": m.chans[0]}, map[string]string{"Unique-ID": m.chans[1]}) {
		rows = append(rows, `{"uuid":"`+d["Unique-ID"]+`","callstate":"ACTIVE","created_epoch":"1760000000"}`)
		byID[d["Unique-ID"]] = jsonOf(m.t, d)
	}
	m.cmd.replyFor = func(cmd string) (string, error) {
		name, id, _ := strings.Cut(cmd, " ")
		id, _, _ = strings.Cut(id, " ")
		_, isUp := byID[id]
		switch {
		case cmd == "show channels as json":
			return `{"rows":[` + strings.Join(rows, ",") + `]}`, nil
		case name == "uuid_dump" && isUp:
			return byID[id], nil
		case name == "uuid_exists":
			return fmt.Sprint(isUp), nil
		case name == "uuid_dump", name == "uuid_kill" && !isUp:
			return "-ERR No such channel!", nil
		}
		return "", nil
	}
}

func (m *monitorRig) reconnect() {
	m.t.Helper()
	if _, err := m.c.AdoptLiveChannels(m.t.Context()); err != nil {
		m.t.Fatal(err)
	}
	m.endPauses()
}

// The result can be handled as soon as the send has given up waiting for it.
func TestAResultRightAfterTheTimeoutIsNotLost(t *testing.T) {
	m := newMonitorRig(t)
	o := &observerOriginate{callID: m.callID, agentID: m.agentID, supervisorID: m.supervisorID, mode: "BARGE", extension: "1099"}
	if _, err := m.c.beginMonitoring(t.Context(), o); err != nil {
		t.Fatal(err)
	}
	m.cmd.err = esl.ErrTimeout
	_ = m.c.originateObserver(t.Context(), o)
	m.answer("+OK\n")
	m.wantTold("CONNECTING BARGE", "FAILED BARGE NOT_SENT", "UP BARGE")
}

// Nobody waits for a retry's answer, so what the switch refuses is told.
func TestARetryTheSwitchRefusesIsTold(t *testing.T) {
	m := newMonitorRig(t)
	m.up("LISTEN")
	m.monitor("WHISPER")
	m.answer("-ERR USER_BUSY\n")
	m.cmd.err = errors.New("link down")
	m.endPauses()
	m.wantTold("CONNECTING LISTEN", "UP LISTEN", "CHANGING WHISPER", "FAILED WHISPER NOT_SENT")
}

// A leg that is given up before its originate has reported is ended whenever it
// comes up, and by whichever way it is noticed. How it was given up is one half
// of the cases, how it is noticed the other.
func TestALegGivenUpBeforeItsResultIsEndedWhenItComesUp(t *testing.T) {
	// endNew ends the waits begun since there were n, and none that those begin.
	endNew := func(m *monitorRig, n int) {
		began := m.pending[n:]
		m.pending = m.pending[:n:n]
		for _, f := range began {
			f()
		}
	}
	reconnect := func(m *monitorRig) {
		n := len(m.pending)
		if _, err := m.c.AdoptLiveChannels(m.t.Context()); err != nil {
			m.t.Fatal(err)
		}
		endNew(m, n)
	}
	givenUp := map[string]func(m *monitorRig){
		"left":       func(m *monitorRig) { m.leave() },
		"signed out": func(m *monitorRig) { m.signOut() },
		"missed by a read": func(m *monitorRig) {
			m.c.checkMonitoring(m.t.Context(), m.supervisorID)
			endNew(m, 0)
			m.wantShown("FAILED BARGE " + VanishedCause)
		},
		"missed by a reconnect": func(m *monitorRig) {
			reconnect(m)
			m.wantShown("NONE")
		},
	}
	noticed := map[string]func(m *monitorRig){
		"the late result": func(m *monitorRig) { m.answer("+OK\n"); m.endPauses() },
		"a reconnect":     reconnect,
		"the next look":   func(m *monitorRig) { endNew(m, 0) },
		"the last look": func(m *monitorRig) {
			held := m.cmd.replyFor
			m.switchHolds()
			for range releasedLegLooks - 1 {
				endNew(m, 0)
			}
			m.cmd.replyFor = held
			m.endPauses()
		},
	}
	for how, giveUp := range givenUp {
		for by, notice := range noticed {
			t.Run(how+", "+by, func(t *testing.T) {
				m := newListedRig(t)
				m.monitor("BARGE")
				leg := m.leg()
				m.switchHolds() // the channel is not made yet
				giveUp(m)
				m.switchHolds(observerDump(m, leg, nil))
				mark, told := len(m.cmd.sent), m.told()
				notice(m)
				m.wantKilled(mark, leg)
				m.wantTold(told...)
			})
		}
	}
}

// Once the originate has reported there is nothing to look for.
func TestALegGivenUpIsLookedForOnlyUntilItsResult(t *testing.T) {
	looks := func(m *monitorRig) int {
		mark := len(m.cmd.sent)
		m.endPauses()
		return m.count(mark, "uuid_exists ")
	}
	t.Run("no result", func(t *testing.T) {
		m := newListedRig(t)
		m.monitor("BARGE")
		m.switchHolds()
		m.leave()
		if n := looks(m); n != releasedLegLooks {
			t.Errorf("looked %d times, want %d", n, releasedLegLooks)
		}
	})
	t.Run("a result after the leave", func(t *testing.T) {
		m := newListedRig(t)
		m.monitor("BARGE")
		m.switchHolds()
		m.leave()
		m.answer("-ERR NO_ANSWER\n")
		if n := looks(m); n != 0 {
			t.Errorf("looked %d times", n)
		}
	})
	t.Run("busy, then left during the pause", func(t *testing.T) {
		m := newListedRig(t)
		m.up("LISTEN")
		m.monitor("WHISPER")
		m.answer("-ERR USER_BUSY\n")
		m.switchHolds()
		m.leave()
		if n := looks(m); n != 0 {
			t.Errorf("looked %d times", n)
		}
	})
}

// The switch said that there is no channel, and before that was acted on the
// phone answered.
func TestALookThatIsOvertakenByTheResultTakesNothingDown(t *testing.T) {
	for name, look := range map[string]func(m *monitorRig){
		"a read": func(m *monitorRig) { m.c.checkMonitoring(m.t.Context(), m.supervisorID) },
		"a reconnect": func(m *monitorRig) {
			if _, err := m.c.AdoptLiveChannels(m.t.Context()); err != nil {
				m.t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := newListedRig(t)
			m.monitor("BARGE")
			m.switchHolds()
			look(m)
			m.during("uuid_exists", func() { m.answer("+OK\n") })
			m.endPauses()
			m.wantTold("CONNECTING BARGE", "UP BARGE")
		})
	}
	t.Run("a reconnect, by another request", func(t *testing.T) {
		m := newListedRig(t)
		m.up("LISTEN")
		m.switchHolds()
		if _, err := m.c.AdoptLiveChannels(t.Context()); err != nil {
			t.Fatal(err)
		}
		m.monitor("BARGE")
		m.endPauses()
		m.answer("+OK\n")
		leg, mark := m.leg(), len(m.cmd.sent)
		m.leave()
		m.wantKilled(mark, leg)
		m.wantTold("CONNECTING LISTEN", "UP LISTEN", "CHANGING BARGE", "UP BARGE", "NONE")
	})
	t.Run("a read, by a failure", func(t *testing.T) {
		m := newListedRig(t)
		m.monitor("BARGE")
		m.switchHolds()
		m.c.checkMonitoring(t.Context(), m.supervisorID)
		m.answer("-ERR NO_ANSWER\n")
		m.endPauses()
		m.wantTold("CONNECTING BARGE", "FAILED BARGE NO_ANSWER")
	})
	t.Run("a read, by the hangup", func(t *testing.T) {
		m := newListedRig(t)
		leg := m.up("BARGE")
		m.switchHolds()
		m.c.checkMonitoring(t.Context(), m.supervisorID)
		m.legHangsUp(leg, "NORMAL_CLEARING")
		m.endPauses()
		m.wantTold("CONNECTING BARGE", "UP BARGE", "INTERRUPTED BARGE NORMAL_CLEARING")
	})
	t.Run("a read of what was not confirmed", func(t *testing.T) {
		m := newListedRig(t)
		m.cmd.err = esl.ErrTimeout
		_ = m.c.Monitor(t.Context(), m.callID, m.agentID, m.supervisorID, "1099", "BARGE")
		m.cmd.err = nil
		m.switchHolds()
		m.c.checkMonitoring(t.Context(), m.supervisorID)
		m.endPauses()
		m.wantTold("CONNECTING BARGE", "FAILED BARGE NOT_SENT")
	})
}

// A process that has just started finds the leg on the switch: it is shown, as
// what it is and since when it is, and can be left. Its own ending is told, and
// a leg still ringing is settled by its job.
func TestAfterARestartTheLegIsShownAndCanBeLeft(t *testing.T) {
	t.Run("up", func(t *testing.T) {
		m := newListedRig(t)
		leg := uuid.NewString()
		m.switchHolds(observerDump(m, leg, nil))
		m.reconnect()
		m.wantTold("UP BARGE")
		if s, _ := m.c.Monitoring(m.supervisorID); !s.EnteredAt.Equal(time.UnixMicro(1798640914462884)) {
			t.Errorf("up since %s, want since the phone answered", s.EnteredAt)
		}
		m.reconnect() // a second pass says nothing new
		mark := len(m.cmd.sent)
		m.leave()
		if want := "uuid_kill " + leg + " NORMAL_CLEARING"; !slices.Contains(m.cmd.sent[mark:], want) {
			t.Errorf("sent %q, want %q", m.cmd.sent[mark:], want)
		}
		m.wantTold("UP BARGE", "NONE")
	})
	t.Run("ringing", func(t *testing.T) {
		m := newListedRig(t)
		leg := uuid.NewString()
		m.switchHolds(observerDump(m, leg, map[string]string{"Answer-State": "ringing"}))
		m.reconnect()
		m.cmd.sent = append(m.cmd.sent, "originate {origination_uuid="+leg+",x=y}user/1099") // the last process's
		m.answer("+OK\n")
		m.wantTold("CONNECTING BARGE", "UP BARGE")
	})
	// The agent rang an AI number, whose conversation ended with the last
	// process: the call is in a queue, where the agent's leg is a caller's.
	t.Run("the agent's leg has become a caller", func(t *testing.T) {
		m := newListedRig(t)
		if err := m.c.registry.Do(m.callID, func(call *Call) {
			call.PartyByChannel(m.chans[1]).ExtensionNumber = ""
		}); err != nil {
			t.Fatal(err)
		}
		m.switchHolds(observerDump(m, uuid.NewString(), nil))
		m.reconnect()
		m.wantTold("UP BARGE")
		m.leave()
		m.wantTold("UP BARGE", "NONE")
	})
	t.Run("the agent's call is over", func(t *testing.T) {
		m := newListedRig(t)
		m.agentHangsUp()
		m.switchHolds(observerDump(m, uuid.NewString(), nil))
		m.reconnect()
		m.wantTold()
	})
	t.Run("stamped by an earlier build", func(t *testing.T) {
		m := newListedRig(t)
		d := observerDump(m, uuid.NewString(), nil)
		delete(d, "variable_aicc_observer_agent_id")
		m.switchHolds(d)
		m.reconnect()
		m.wantTold()
	})
}

func TestAfterALinkLossTheStateIsWhatTheSwitchHas(t *testing.T) {
	t.Run("still up", func(t *testing.T) {
		m := newListedRig(t)
		m.switchHolds(observerDump(m, m.up("BARGE"), nil))
		m.reconnect()
		m.wantTold("CONNECTING BARGE", "UP BARGE")
	})
	t.Run("came up meanwhile", func(t *testing.T) {
		m := newListedRig(t)
		m.monitor("BARGE")
		m.switchHolds(observerDump(m, m.leg(), nil))
		m.reconnect()
		m.wantTold("CONNECTING BARGE", "UP BARGE")
	})
	t.Run("ended meanwhile", func(t *testing.T) {
		m := newListedRig(t)
		m.up("BARGE")
		m.switchHolds()
		m.reconnect()
		m.wantTold("CONNECTING BARGE", "UP BARGE", "NONE")
		m.monitor("LISTEN")
		if n := m.count(0, "uuid_kill "); n != 0 {
			t.Errorf("%d kills of a leg the switch no longer has", n)
		}
	})
	t.Run("a leg sent after the listing began", func(t *testing.T) {
		m := newListedRig(t)
		m.switchHolds()
		held := m.cmd.replyFor
		m.cmd.replyFor = func(cmd string) (string, error) {
			out, err := held(cmd)
			if cmd == "show channels as json" {
				m.monitor("BARGE")
			}
			return out, err
		}
		m.reconnect()
		m.wantTold("CONNECTING BARGE")
	})
}

// A hangup or a job result that was lost with the link up: reading the state
// asks the switch, and what is gone is told.
func TestALostEventIsRepairedByAsking(t *testing.T) {
	check := func(m *monitorRig) {
		m.c.checkMonitoring(m.t.Context(), m.supervisorID)
		m.endPauses()
	}
	t.Run("the hangup", func(t *testing.T) {
		m := newListedRig(t)
		leg := m.up("LISTEN")
		m.switchHolds(observerDump(m, leg, nil))
		check(m)
		m.wantShown("UP LISTEN")
		if n := m.count(0, "uuid_dump "); n != 0 {
			t.Errorf("a leg known to be up was read %d times", n)
		}
		m.switchHolds()
		check(m)
		check(m)
		m.wantTold("CONNECTING LISTEN", "UP LISTEN", "INTERRUPTED LISTEN "+VanishedCause)
	})
	t.Run("the job result", func(t *testing.T) {
		m := newListedRig(t)
		m.monitor("LISTEN")
		m.legHangsUp(m.leg(), "NO_ANSWER")
		m.switchHolds()
		check(m)
		m.wantTold("CONNECTING LISTEN", "FAILED LISTEN NO_ANSWER")
	})
	t.Run("the channel is not made yet", func(t *testing.T) {
		m := newListedRig(t)
		m.monitor("LISTEN")
		m.switchHolds()
		m.c.checkMonitoring(t.Context(), m.supervisorID)
		m.switchHolds(observerDump(m, m.leg(), nil))
		m.endPauses()
		m.wantTold("CONNECTING LISTEN")
	})
	t.Run("the retry's pause", func(t *testing.T) {
		m := newListedRig(t)
		m.up("LISTEN")
		m.monitor("WHISPER")
		m.switchHolds()
		m.c.checkMonitoring(t.Context(), m.supervisorID)
		m.answer("-ERR USER_BUSY\n")
		mark := len(m.cmd.sent)
		m.endPauses() // the look's, then the retry's
		if n := m.count(mark, "originate "); n != 1 {
			t.Errorf("the phone was asked %d times, want once more", n)
		}
		m.answer("+OK\n")
		m.wantTold("CONNECTING LISTEN", "UP LISTEN", "CHANGING WHISPER", "UP WHISPER")
	})
	t.Run("the result of a retry", func(t *testing.T) {
		m := newListedRig(t)
		m.up("LISTEN")
		m.monitor("WHISPER")
		m.switchHolds()
		m.answer("-ERR USER_BUSY\n")
		m.endPauses()
		check(m)
		m.wantShown("FAILED WHISPER " + VanishedCause)
	})
	t.Run("the retry's pause, at a reconnect", func(t *testing.T) {
		m := newListedRig(t)
		m.up("LISTEN")
		m.monitor("WHISPER")
		m.switchHolds()
		if _, err := m.c.AdoptLiveChannels(t.Context()); err != nil {
			t.Fatal(err)
		}
		m.answer("-ERR USER_BUSY\n")
		m.endPauses()
		m.answer("+OK\n")
		m.wantTold("CONNECTING LISTEN", "UP LISTEN", "CHANGING WHISPER", "UP WHISPER")
	})
	t.Run("the phone's answer", func(t *testing.T) {
		m := newListedRig(t)
		m.monitor("BARGE")
		m.switchHolds(observerDump(m, m.leg(), map[string]string{"Answer-State": "ringing"}))
		check(m)
		m.wantShown("CONNECTING BARGE")
		m.switchHolds(observerDump(m, m.leg(), nil))
		check(m)
		m.wantShown("UP BARGE")
		m.answer("+OK\n") // late, or not lost after all
		check(m)
		m.wantTold("CONNECTING BARGE", "UP BARGE")
		leg := m.leg()
		m.leave()
		if n := m.count(0, "uuid_kill "+leg); n != 1 {
			t.Errorf("the leg was ended %d times", n)
		}
	})
	t.Run("the answer to a request that was not confirmed", func(t *testing.T) {
		m := newListedRig(t)
		m.cmd.err = esl.ErrTimeout
		_ = m.c.Monitor(t.Context(), m.callID, m.agentID, m.supervisorID, "1099", "BARGE")
		m.cmd.err = nil
		m.switchHolds(observerDump(m, m.leg(), nil))
		check(m)
		m.wantTold("CONNECTING BARGE", "FAILED BARGE NOT_SENT", "UP BARGE")
	})
	// What happens while the switch answers holds, not the older dump.
	for name, act := range map[string]func(m *monitorRig){
		"left":     func(m *monitorRig) { m.leave() },
		"hangs up": func(m *monitorRig) { m.legHangsUp(m.leg(), "NORMAL_CLEARING") },
		"replaced": func(m *monitorRig) { m.monitor("LISTEN") },
		"reported": func(m *monitorRig) { m.answer("+OK\n") },
	} {
		t.Run("the phone's answer, then "+name, func(t *testing.T) {
			m := newListedRig(t)
			m.monitor("BARGE")
			m.switchHolds(observerDump(m, m.leg(), nil))
			m.during("uuid_dump", func() { act(m) })
			m.c.checkMonitoring(t.Context(), m.supervisorID)
			m.wantTold(map[string][]string{
				"left":     {"CONNECTING BARGE", "NONE"},
				"hangs up": {"CONNECTING BARGE"},
				"replaced": {"CONNECTING BARGE", "CONNECTING LISTEN"},
				"reported": {"CONNECTING BARGE", "UP BARGE"},
			}[name]...)
		})
	}
	t.Run("a retry took its place", func(t *testing.T) {
		m := newListedRig(t)
		m.up("LISTEN")
		m.monitor("WHISPER")
		m.switchHolds()
		m.answer("-ERR USER_BUSY\n")
		m.c.checkMonitoring(t.Context(), m.supervisorID)
		m.endPauses()
		m.wantTold("CONNECTING LISTEN", "UP LISTEN", "CHANGING WHISPER")
	})
}

// ---------------------------------------------------------------------------
// Signing out (#1207): the leg is the person's, and it is ended also when the
// switch could not be told at once.
// ---------------------------------------------------------------------------

// playedSwitch is a switch that has monitoring legs until it runs their kill,
// behind a link that can be down.
type playedSwitch struct {
	m       *monitorRig
	legs    map[string]map[string]string // the dumps, by leg
	killed  []string                     // the kills it ran
	isCut   bool                         // its listing ends before the legs
	unheard string                       // the start of a command it does not answer
}

func (m *monitorRig) play() *playedSwitch {
	sw := &playedSwitch{m: m, legs: map[string]map[string]string{}}
	sw.linkUp()
	return sw
}

// has puts a leg on the switch, at a phone.
func (sw *playedSwitch) has(legID, extension string, extra map[string]string) {
	d := observerDump(sw.m, legID, extra)
	d["variable_dialed_user"], d["Caller-Destination-Number"] = extension, extension
	sw.legs[legID] = d
}

func (sw *playedSwitch) linkDown() {
	sw.m.cmd.up, sw.m.cmd.err = false, esl.ErrDown
	sw.m.cmd.replyFor = nil
}

func (sw *playedSwitch) linkUp() {
	sw.m.cmd.up, sw.m.cmd.err = true, nil
	sw.m.cmd.replyFor = func(cmd string) (string, error) {
		if sw.unheard != "" && strings.HasPrefix(cmd, sw.unheard) {
			return "", esl.ErrTimeout
		}
		if rest, isKill := strings.CutPrefix(cmd, "uuid_kill "); isKill {
			id, _, _ := strings.Cut(rest, " ")
			if sw.legs[id] == nil {
				return "-ERR No such channel!", nil
			}
			delete(sw.legs, id)
			sw.killed = append(sw.killed, id)
			return "+OK", nil
		}
		if sw.isCut && cmd == "show channels as json" {
			return `{"rows":[{"uuid":"` + sw.m.chans[0] + `","callstate":"ACTIVE"}`, nil
		}
		// switchHolds answers the rest for the legs there are now.
		held := sw.m.cmd.replyFor
		defer func() { sw.m.cmd.replyFor = held }()
		sw.m.switchHolds(slices.Collect(maps.Values(sw.legs))...)
		return sw.m.cmd.replyFor(cmd)
	}
}

func (sw *playedSwitch) wantKilled(want ...string) {
	sw.m.t.Helper()
	if !slices.Equal(sw.killed, want) {
		sw.m.t.Errorf("the switch ended the legs %q, want %q", sw.killed, want)
	}
}

func (m *monitorRig) wantRemembered(want int) {
	m.t.Helper()
	if n := len(m.c.releasedLegs); n != want {
		m.t.Errorf("%d legs are remembered, want %d", n, want)
	}
}

// upAt is a mode that is up at a phone, on the switch too.
func (sw *playedSwitch) upAt(extension, mode string) (legID string) {
	m := sw.m
	m.t.Helper()
	if err := m.c.Monitor(m.t.Context(), m.callID, m.agentID, m.supervisorID, extension, mode); err != nil {
		m.t.Fatal(err)
	}
	sw.has(m.leg(), extension, map[string]string{"variable_aicc_observer": mode})
	m.answer("+OK\n")
	return m.leg()
}

func TestSigningOutDoesNotWaitForTheSwitch(t *testing.T) {
	m := newListedRig(t)
	sw := m.play()
	leg := sw.upAt("1099", "BARGE")
	mark := len(m.cmd.sent)
	m.c.EndMonitoring(t.Context(), m.supervisorID)
	m.wantShown("NONE")
	if sent := m.cmd.sent[mark:]; len(sent) != 0 {
		t.Errorf("sent %q before the sign-out returned", sent)
	}
	m.endPauses()
	sw.wantKilled(leg)
}

// The link is down at the sign-out.
func TestALegTheSwitchWasNotToldToEndIsEndedAtTheReconnect(t *testing.T) {
	for _, mode := range []string{"LISTEN", "WHISPER", "BARGE"} {
		t.Run(mode, func(t *testing.T) {
			m := newListedRig(t)
			sw := m.play()
			leg := sw.upAt("1099", mode)
			sw.linkDown()
			m.signOut()
			sw.linkUp()
			m.reconnect()
			m.reconnect()
			sw.wantKilled(leg)
			m.wantTold("CONNECTING "+mode, "UP "+mode, "NONE")
			m.wantRemembered(0)
		})
	}
	for name, tc := range map[string]struct {
		run    func(m *monitorRig, sw *playedSwitch, leg string)
		isGone bool
	}{
		"the leg ended meanwhile": {func(m *monitorRig, sw *playedSwitch, leg string) {
			delete(sw.legs, leg)
			sw.linkUp()
			m.reconnect()
		}, true},
		"an incomplete listing proves nothing": {func(m *monitorRig, sw *playedSwitch, leg string) {
			sw.isCut = true
			sw.linkUp()
			m.reconnect()
			m.wantRemembered(1)
			sw.isCut = false
			m.reconnect()
		}, false},
		"the link is lost again before the kill": {func(m *monitorRig, sw *playedSwitch, leg string) {
			sw.linkUp()
			if _, err := m.c.AdoptLiveChannels(m.t.Context()); err != nil {
				m.t.Fatal(err)
			}
			sw.linkDown()
			m.endPauses()
			sw.linkUp()
			m.reconnect()
		}, false},
		// The kill runs after the second pass has read the leg.
		"a second pass during the kill": {func(m *monitorRig, sw *playedSwitch, leg string) {
			sw.linkUp()
			if _, err := m.c.AdoptLiveChannels(m.t.Context()); err != nil {
				m.t.Fatal(err)
			}
			m.during("uuid_dump "+m.chans[1], func() {
				if m.legIsRead(leg) {
					m.endPauses()
				}
			})
			m.reconnect()
		}, false},
		// Each has left a kill to a timer.
		"two passes before the kill": {func(m *monitorRig, sw *playedSwitch, leg string) {
			sw.linkUp()
			for range 2 {
				if _, err := m.c.AdoptLiveChannels(m.t.Context()); err != nil {
					m.t.Fatal(err)
				}
			}
			mark := len(m.cmd.sent)
			m.endPauses()
			if n := m.count(mark, "uuid_kill "); n != 1 {
				m.t.Errorf("%d kills were sent, want one", n)
			}
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			m := newListedRig(t)
			sw := m.play()
			leg := sw.upAt("1099", "BARGE")
			sw.linkDown()
			m.signOut()
			tc.run(m, sw, leg)
			if tc.isGone {
				sw.wantKilled()
			} else {
				sw.wantKilled(leg)
			}
			m.wantTold("CONNECTING BARGE", "UP BARGE", "NONE")
			m.wantRemembered(0)
		})
	}
}

// The leg comes up after the listing was taken, so that it is not in it proves
// nothing, and then the link drops again.
func TestALegThatCameUpAfterTheListingIsNotForgotten(t *testing.T) {
	m := newListedRig(t)
	sw := m.play()
	leg := ""
	m.during("show channels", func() {
		leg = sw.upAt("1099", "BARGE")
		sw.linkDown()
		m.signOut()
	})
	m.reconnect()
	sw.linkUp()
	m.reconnect()
	sw.wantKilled(leg)
	m.wantTold("CONNECTING BARGE", "UP BARGE", "NONE")
	m.wantRemembered(0)
}

// legIsRead reports whether the last pass has read a leg.
func (m *monitorRig) legIsRead(legID string) bool {
	for _, sent := range slices.Backward(m.cmd.sent) {
		if sent == "show channels as json" {
			return false
		}
		if sent == "uuid_dump "+legID+" json" {
			return true
		}
	}
	return false
}

// A leg whose phone still rings, and a link that is down for longer than such a
// leg is looked for.
func TestALegStillRingingAtTheSignOutIsEndedAtTheReconnect(t *testing.T) {
	m := newListedRig(t)
	sw := m.play()
	m.monitor("BARGE")
	sw.linkDown()
	m.signOut()
	m.endPauses()
	sw.has(m.leg(), "1099", nil)
	sw.linkUp()
	m.reconnect()
	sw.wantKilled(m.leg())
	m.wantTold("CONNECTING BARGE", "NONE")
	m.wantRemembered(0)
}

// The originate can still make the channel after a listing that lacks it, and
// after that nothing but its result tells of the leg.
func TestALegWhoseChannelIsStillToBeMadeOutlivesAListing(t *testing.T) {
	m := newListedRig(t)
	sw := m.play()
	m.monitor("BARGE")
	m.signOut() // the switch has no channel to end yet
	if _, err := m.c.AdoptLiveChannels(t.Context()); err != nil {
		t.Fatal(err)
	}
	for range len(m.pending) { // the first look and what the pass left
		m.endPause()
	}
	sw.has(m.leg(), "1099", nil)
	m.answer("+OK\n")
	m.endPauses()
	sw.wantKilled(m.leg())
	m.wantShown("NONE")

	// One whose result never comes is forgotten once it is no longer looked for.
	m.monitor("LISTEN")
	m.signOut()
	m.endPauses()
	m.wantRemembered(1)
	m.reconnect()
	m.wantRemembered(0)
}

// The kill was sent and not confirmed, and then the link drops.
func TestAKillThatWasNotConfirmedBeforeTheLinkDropped(t *testing.T) {
	for name, isRunLate := range map[string]bool{"it never ran": false, "it ran late": true} {
		t.Run(name, func(t *testing.T) {
			m := newListedRig(t)
			sw := m.play()
			leg := sw.upAt("1099", "BARGE")
			sw.unheard = "uuid_kill "
			m.signOut()
			sw.unheard = ""
			sw.linkDown()
			if isRunLate {
				delete(sw.legs, leg)
			}
			sw.linkUp()
			mark := len(m.cmd.sent)
			m.reconnect()
			want := []string{leg}
			if isRunLate {
				want = nil
			}
			sw.wantKilled(want...)
			if n := m.count(mark, "uuid_kill "); n != len(want) {
				t.Errorf("%d kills were sent after the reconnect, want %d", n, len(want))
			}
			m.wantTold("CONNECTING BARGE", "UP BARGE", "NONE")
			m.wantRemembered(0)
		})
	}
	// The link is down also when EndLeg asks what became of it.
	t.Run("it never ran, and the check finds no link", func(t *testing.T) {
		m := newListedRig(t)
		sw := m.play()
		leg := sw.upAt("1099", "BARGE")
		sw.unheard = "uuid_kill "
		m.signOut()
		sw.unheard = ""
		sw.linkDown()
		m.endPauses()
		sw.linkUp()
		m.reconnect()
		sw.wantKilled(leg)
		m.wantShown("NONE")
	})
}

// What is remembered is the leg, not the person.
func TestSignedInAgainOnlyTheOldLegIsEnded(t *testing.T) {
	for _, extension := range []string{"1099", "1100"} {
		t.Run("at "+extension, func(t *testing.T) {
			m := newListedRig(t)
			sw := m.play()
			old := sw.upAt("1099", "BARGE")
			sw.linkDown()
			m.signOut()
			sw.linkUp()
			if _, err := m.c.AdoptLiveChannels(t.Context()); err != nil {
				t.Fatal(err)
			}
			sw.upAt(extension, "LISTEN") // before the old leg is gone
			m.endPauses()
			sw.wantKilled(old)
			m.reconnect()
			sw.wantKilled(old)
			m.wantShown("UP LISTEN")
			m.wantTold("CONNECTING BARGE", "UP BARGE", "NONE", "CONNECTING LISTEN", "UP LISTEN")
		})
	}
}

func TestSigningOutTouchesNobodyElse(t *testing.T) {
	// upFor is another supervisor's leg, up at a phone.
	other := uuid.New()
	upFor := func(m *monitorRig, sw *playedSwitch, extension string) {
		if err := m.c.Monitor(m.t.Context(), m.callID, m.agentID, other, extension, "LISTEN"); err != nil {
			m.t.Fatal(err)
		}
		sw.has(m.leg(), extension, map[string]string{"variable_aicc_observer_agent_id": other.String()})
		m.answer("+OK\n")
		m.pub.events, m.pub.scopes = nil, nil // told() is about the rig's supervisor
	}
	for name, extension := range map[string]string{
		"another supervisor of the call": "1098", // a control
		"the phone this person has now":  "1100",
	} {
		t.Run(name, func(t *testing.T) {
			m := newListedRig(t)
			sw := m.play()
			upFor(m, sw, extension)
			leg := sw.upAt("1099", "BARGE")
			m.signOut()
			m.endPauses()
			sw.wantKilled(leg)
			if s, ok := m.c.Monitoring(other); !ok || wordOf(s) != "UP LISTEN" {
				t.Errorf("the other supervisor is shown %+v (%v)", s, ok)
			}
		})
	}
	// Left by a process that could not end the first leg before it raised the
	// second: one phone, two legs.
	mine, theirs := "00000000-0000-7000-8000-000000000001", "00000000-0000-7000-8000-000000000002"
	for name, theirLegEnds := range map[string]bool{
		"a leg that took the phone before a restart": false,
		"and that has ended since":                   true,
	} {
		t.Run(name, func(t *testing.T) {
			m := newListedRig(t)
			sw := m.play()
			sw.has(mine, "1099", nil)
			m.reconnect()
			sw.has(theirs, "1099", map[string]string{"variable_aicc_observer_agent_id": other.String()})
			m.reconnect()
			if theirLegEnds {
				delete(sw.legs, theirs)
				m.legHangsUp(theirs, "NORMAL_CLEARING")
			}
			sw.linkDown()
			m.signOut()
			sw.linkUp()
			m.reconnect()
			sw.wantKilled(mine)
			m.wantShown("NONE")
			m.wantRemembered(0)
			if s, ok := m.c.Monitoring(other); !theirLegEnds && (!ok || wordOf(s) != "UP BARGE") {
				t.Errorf("the other supervisor is shown %+v (%v)", s, ok)
			}
		})
	}
}

// A mode change has ended the old leg and not asked the phone yet, and a
// reconcile finds another supervisor's leg there.
func TestSigningOutBeforeThePhoneIsAskedEndsNoOtherLeg(t *testing.T) {
	m := newListedRig(t)
	sw := m.play()
	first := sw.upAt("1099", "LISTEN")
	mark := len(m.cmd.sent)
	m.during("uuid_kill", func() {
		sw.has("00000000-0000-7000-8000-000000000002", "1099",
			map[string]string{"variable_aicc_observer_agent_id": uuid.NewString()})
		if _, err := m.c.AdoptLiveChannels(t.Context()); err != nil {
			t.Error(err)
		}
		m.signOut()
	})
	m.monitor("BARGE")
	m.endPauses()
	sw.wantKilled(first)
	if n := m.count(mark, "uuid_kill "); n != 1 {
		t.Errorf("%d kills were sent, want one", n)
	}
	m.wantRemembered(0)
}

// A process that went away left one supervisor two legs. The first is taken up,
// and the link drops before the second is ended.
func TestASurplusLegIsRememberedUntilItHasEnded(t *testing.T) {
	m := newListedRig(t)
	sw := m.play()
	first, second := "00000000-0000-7000-8000-000000000001", "00000000-0000-7000-8000-000000000002"
	sw.has(first, "1099", nil)
	m.reconnect()
	sw.has(second, "1100", nil)
	if _, err := m.c.AdoptLiveChannels(t.Context()); err != nil {
		t.Fatal(err)
	}
	sw.linkDown()
	m.endPauses()
	m.signOut()
	sw.linkUp()
	m.reconnect()
	slices.Sort(sw.killed)
	sw.wantKilled(first, second)
	m.wantTold("UP BARGE", "NONE")
	m.wantRemembered(0)
}

// Nothing is up, so there is nothing to tell the switch.
func TestSigningOutWithNoLegUpSendsNothing(t *testing.T) {
	for name, cause := range map[string]string{"it failed": "NO_ANSWER", "it is asked again": "USER_BUSY"} {
		t.Run(name, func(t *testing.T) {
			m := newListedRig(t)
			sw := m.play()
			sw.upAt("1099", "LISTEN")
			m.monitor("BARGE")
			m.legHangsUp(m.leg(), cause)
			m.answer("-ERR " + cause + "\n")
			mark := len(m.cmd.sent)
			m.signOut()
			m.endPauses()
			if n := m.count(mark, "uuid_kill "); n != 0 {
				t.Errorf("%d kills were sent, want none", n)
			}
			m.wantRemembered(0)
		})
	}
}

// The switch has never made a channel for it, and says so to the kill.
func TestALegTheSwitchDoesNotHaveIsForgotten(t *testing.T) {
	m := newListedRig(t)
	m.play()
	m.monitor("BARGE")
	m.answer("-ERR USER_NOT_REGISTERED\n")
	m.signOut()
	m.wantRemembered(0)
}

func TestSigningOutWhileSomethingIsUnderWay(t *testing.T) {
	t.Run("the phone rings", func(t *testing.T) { // a control
		m := newListedRig(t)
		sw := m.play()
		m.monitor("BARGE")
		sw.has(m.leg(), "1099", map[string]string{"Answer-State": "ringing"})
		m.signOut()
		m.answer("-ERR ORIGINATOR_CANCEL\n")
		m.endPauses()
		sw.wantKilled(m.leg())
		m.wantTold("CONNECTING BARGE", "NONE")
		m.wantRemembered(0)
	})
	t.Run("a retry's pause", func(t *testing.T) {
		m := newListedRig(t)
		sw := m.play()
		first := sw.upAt("1099", "LISTEN")
		m.monitor("BARGE")
		m.legHangsUp(m.leg(), "USER_BUSY")
		m.answer("-ERR USER_BUSY\n")
		mark := len(m.cmd.sent)
		m.signOut()
		m.endPauses()
		if n := m.count(mark, "originate "); n != 0 {
			t.Errorf("the phone was asked %d times after the sign-out", n)
		}
		sw.wantKilled(first)
		m.wantShown("NONE")
		m.wantRemembered(0)
	})
	t.Run("a mode change", func(t *testing.T) {
		m := newListedRig(t)
		sw := m.play()
		first := sw.upAt("1099", "LISTEN")
		mark := len(m.cmd.sent)
		m.during("uuid_kill", m.signOut)
		m.monitor("BARGE")
		m.endPauses()
		if n := m.count(mark, "originate "); n != 0 {
			t.Errorf("the phone was asked %d times after the sign-out", n)
		}
		sw.wantKilled(first)
		m.wantShown("NONE")
	})
	// The change could not be told to the switch either, so the leg before it is
	// what is still up.
	t.Run("a mode change with the link down", func(t *testing.T) {
		m := newListedRig(t)
		sw := m.play()
		first := sw.upAt("1099", "BARGE")
		sw.linkDown()
		if err := m.c.Monitor(t.Context(), m.callID, m.agentID, m.supervisorID, "1099", "LISTEN"); !errors.Is(err, esl.ErrDown) {
			t.Fatalf("err = %v, want the link down", err)
		}
		m.signOut()
		sw.linkUp()
		m.reconnect()
		sw.wantKilled(first)
		m.wantTold("CONNECTING BARGE", "UP BARGE", "CHANGING LISTEN", "NONE")
	})
}
