// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/esl"
)

// A supervisor listening in raises their own phone against the agent's leg —
// the agent's, because the whisper flags are named from the eavesdropped
// leg's point of view — and the command carries neither the call id nor
// anything else that would make the listener a party.
func TestMonitorRaisesTheSupervisorAgainstTheAgentLeg(t *testing.T) {
	t.Parallel()
	c, cmd, callID, agentID := onACallWithAnAgent(t)

	if err := c.Monitor(t.Context(), callID, agentID, testSupervisorID, "1099", "WHISPER"); err != nil {
		t.Fatalf("monitor: %v", err)
	}
	sent := cmd.sent[len(cmd.sent)-1]
	for _, want := range []string{
		"originate {", "user/1099@aicc.test", "&eavesdrop(agent-chan)",
		"eavesdrop_whisper_bleg=true", "aicc_observer=WHISPER",
		"sip_h_X-AICC-Call-Id=" + callID.String(),
	} {
		if !strings.Contains(sent, want) {
			t.Errorf("sent %q, want it to contain %q", sent, want)
		}
	}
	if strings.Contains(sent, "aicc_call_id") {
		t.Errorf("sent %q: the listener's leg must not carry the call id, or it is adopted as a party", sent)
	}
}

// A supervisor has one phone, so changing mode ends the leg already at it
// before raising the next: two eavesdrops at one handset would mean the second
// never answers, or answers over the first.
func TestChangingModeEndsThePreviousMonitoringLeg(t *testing.T) {
	t.Parallel()
	c, cmd, callID, agentID := onACallWithAnAgent(t)

	if err := c.Monitor(t.Context(), callID, agentID, testSupervisorID, "1099", "LISTEN"); err != nil {
		t.Fatalf("listen: %v", err)
	}
	first := observerIDOf(t, cmd.sent[len(cmd.sent)-1])
	before := len(cmd.sent)

	if err := c.Monitor(t.Context(), callID, agentID, testSupervisorID, "1099", "WHISPER"); err != nil {
		t.Fatalf("whisper: %v", err)
	}
	kill := "uuid_kill " + first + " NORMAL_CLEARING"
	if !slices.Contains(cmd.sent[before:], kill) {
		t.Errorf("sent %v, want %q — the listening leg is ended before the whisper is raised", cmd.sent[before:], kill)
	}
	if slices.Index(cmd.sent[before:], kill) > slices.IndexFunc(cmd.sent[before:], func(s string) bool {
		return strings.Contains(s, "&eavesdrop(")
	}) {
		t.Error("the new leg was raised before the old one was ended")
	}

	// A supervisor who hung up their own phone leaves nothing to end: the leg
	// is forgotten when the switch says it is gone, and the next mode is
	// raised without a kill nobody needs.
	second := observerIDOf(t, cmd.sent[len(cmd.sent)-1])
	c.Handle(t.Context(), raw("CHANNEL_HANGUP_COMPLETE", second, "outbound",
		map[string]string{"variable_aicc_observer": "WHISPER"}))
	before = len(cmd.sent)
	if err := c.Monitor(t.Context(), callID, agentID, testSupervisorID, "1099", "BARGE"); err != nil {
		t.Fatalf("barge: %v", err)
	}
	for _, sent := range cmd.sent[before:] {
		if strings.HasPrefix(sent, "uuid_kill ") {
			t.Errorf("sent %q for a leg the switch had already ended", sent)
		}
	}
}

// observerIDOf reads the leg id out of an originate command, which is the only
// place a supervisor's leg is named: it is on no call and in no registry.
func observerIDOf(t *testing.T, command string) string {
	t.Helper()
	_, rest, ok := strings.Cut(command, "origination_uuid=")
	if !ok {
		t.Fatalf("no origination_uuid in %q", command)
	}
	id, _, _ := strings.Cut(rest, ",")
	return id
}

// Somebody who is not on the call cannot be listened to on it: the supervisor
// gets a refusal, not an eavesdrop on whichever leg came first.
func TestMonitorRefusesAnAgentWhoIsNotOnTheCall(t *testing.T) {
	t.Parallel()
	c, cmd, callID, _ := onACallWithAnAgent(t)
	before := len(cmd.sent)

	err := c.Monitor(t.Context(), callID, uuid.Must(uuid.NewV7()), testSupervisorID, "1099", "LISTEN")
	if !errors.Is(err, ErrNoAgentLeg) {
		t.Fatalf("err = %v, want ErrNoAgentLeg", err)
	}
	if len(cmd.sent) != before {
		t.Errorf("the switch was sent %v for a refused request", cmd.sent[before:])
	}
	if err := c.Monitor(t.Context(), uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7()), testSupervisorID, "1099", "LISTEN"); !errors.Is(err, ErrCallNotFound) {
		t.Errorf("unknown call: err = %v, want ErrCallNotFound", err)
	}
}

// The supervisor's leg is scaffolding, not a party: its events create no call
// and join none, so it reaches neither the stream nor the ledger.
func TestAnObserverLegIsNeverAdopted(t *testing.T) {
	t.Parallel()
	registry := NewRegistry(nullPublisher{})
	c := NewCoordinator(registry, nil, noAgents{}, nullPublisher{})

	c.Handle(t.Context(), raw("CHANNEL_CREATE", "chan-sup", "outbound",
		map[string]string{"variable_aicc_observer": "LISTEN"}))
	if registry.Count() != 0 {
		t.Fatalf("a supervisor's listening leg became %d call(s)", registry.Count())
	}
	if registry.Owns("chan-sup") {
		t.Error("the observer channel was bound to a call")
	}
}

// testSupervisorID is the agent identity of the supervisor at extension 1099.
var testSupervisorID = uuid.MustParse("019ffa1d-0dc1-7b9e-b124-cffb41e90a99")

// monitorRig is a supervisor at extension 1099 monitoring an agent's call,
// with the coordinator's retry pauses held for the test to end and its log
// captured. Everything runs on the test's goroutine: the test delivers the
// switch's job results and ends each pause.
//
// A test using it is not parallel: it replaces the process's default logger.
type monitorRig struct {
	t            *testing.T
	c            *Coordinator
	cmd          *fakeCommander
	callID       uuid.UUID
	agentID      uuid.UUID
	supervisorID uuid.UUID
	pub          *capturingPublisher
	chans        [2]string // the caller's and the agent's
	log          *capture
	pauses       []time.Duration
	pending      []func()
}

func newMonitorRig(t *testing.T) *monitorRig {
	t.Helper()
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	out := &capture{}
	slog.SetDefault(slog.New(slog.NewTextHandler(out, nil)))

	c, cmd, callID, agentID := onACallWithAnAgent(t)
	m := &monitorRig{t: t, c: c, cmd: cmd, callID: callID, agentID: agentID,
		supervisorID: testSupervisorID, pub: &capturingPublisher{}, log: out,
		chans: [2]string{"caller-chan", "agent-chan"}}
	if err := c.registry.Do(callID, func(call *Call) {
		call.PartyByChannel("agent-chan").ExtensionNumber = "1001"
	}); err != nil {
		t.Fatal(err)
	}
	c.pub = m.pub
	c.after = func(d time.Duration, f func()) {
		m.pauses = append(m.pauses, d)
		m.pending = append(m.pending, f)
	}
	return m
}

// monitor asks for a mode from the supervisor's phone, as MonitorCall does.
func (m *monitorRig) monitor(mode string) {
	m.t.Helper()
	if err := m.c.Monitor(m.t.Context(), m.callID, m.agentID, m.supervisorID, "1099", mode); err != nil {
		m.t.Fatalf("%s: %v", mode, err)
	}
}

func (m *monitorRig) lastOriginate() string {
	m.t.Helper()
	for _, sent := range slices.Backward(m.cmd.sent) {
		if strings.HasPrefix(sent, "originate ") {
			return sent
		}
	}
	m.t.Fatal("no originate was sent")
	return ""
}

// answer delivers the switch's BACKGROUND_JOB for the last originate it was
// sent, through Normalize, so the leg is matched by what the switch echoes of
// the command (Job-Command-Arg) and not by a field the test sets.
func (m *monitorRig) answer(body string) {
	m.t.Helper()
	ev, ok := Normalize(esl.NewEvent(map[string]string{
		"Event-Name": "BACKGROUND_JOB", "Job-UUID": uuid.NewString(),
		"Job-Command": "originate", "Job-Command-Arg": strings.TrimPrefix(m.lastOriginate(), "originate "),
	}, body))
	if !ok {
		m.t.Fatal("the job result was not normalised")
	}
	m.c.HandleJob(m.t.Context(), ev)
}

// endPause ends the oldest retry pause still running.
func (m *monitorRig) endPause() {
	m.t.Helper()
	if len(m.pending) == 0 {
		m.t.Fatal("no retry pause is running")
	}
	f := m.pending[0]
	m.pending = m.pending[1:]
	f()
}

// count is how many commands starting with prefix were sent from mark on.
func (m *monitorRig) count(mark int, prefix string) int {
	n := 0
	for _, sent := range m.cmd.sent[mark:] {
		if strings.HasPrefix(sent, prefix) {
			n++
		}
	}
	return n
}

// warnings are the WARN lines naming this call.
func (m *monitorRig) warnings() []string {
	var out []string
	for _, line := range strings.Split(m.log.String(), "\n") {
		if strings.Contains(line, "level=WARN") && strings.Contains(line, "callId="+m.callID.String()) {
			out = append(out, line)
		}
	}
	return out
}

func (m *monitorRig) wantOneWarning(wants ...string) {
	m.t.Helper()
	warnings := m.warnings()
	if len(warnings) != 1 {
		m.t.Fatalf("warnings %q, want exactly one", warnings)
	}
	for _, want := range append([]string{"supervisorExtension=1099"}, wants...) {
		if !strings.Contains(warnings[0], want) {
			m.t.Errorf("warning %q lacks %q", warnings[0], want)
		}
	}
}

// Changing mode ends the leg at the supervisor's phone and raises the next at
// once, and a one-line browser phone that has not finished ending the first
// answers the second busy (measured live, #203). That busy is asked again
// after a pause, under a new leg id, and the leg that then comes up is the
// phone's: the next mode change ends it.
func TestMonitorAsksAgainWhenAModeChangeFindsThePhoneBusy(t *testing.T) {
	m := newMonitorRig(t)
	m.monitor("WHISPER")
	m.answer("+OK\n")
	mark := len(m.cmd.sent)

	m.monitor("BARGE")
	refused := observerIDOf(t, m.lastOriginate())
	m.answer("-ERR USER_BUSY\n")
	if len(m.pauses) != 1 || m.pauses[0] != observerBusyRetryPause {
		t.Fatalf("pauses %v, want one of %s", m.pauses, observerBusyRetryPause)
	}
	if got := m.count(mark, "originate "); got != 1 {
		t.Fatalf("%d originates before the pause ended, want 1", got)
	}
	m.endPause()
	retried := m.lastOriginate()
	m.answer("+OK\n")

	if got := m.count(mark, "uuid_kill "); got != 1 {
		t.Errorf("%d kills, want the one of the whisper leg", got)
	}
	if got := m.count(mark, "originate "); got != 2 {
		t.Errorf("%d originates, want 2", got)
	}
	up := observerIDOf(t, retried)
	if !strings.Contains(retried, "aicc_observer=BARGE") || up == refused {
		t.Errorf("retried with %q, want BARGE again under a new leg id (refused: %s)", retried, refused)
	}
	if len(m.pending) != 0 {
		t.Errorf("%d retries pending after the leg came up", len(m.pending))
	}
	if w := m.warnings(); len(w) != 0 {
		t.Errorf("warned %q for a leg that came up", w)
	}

	mark = len(m.cmd.sent)
	m.monitor("LISTEN")
	if kill := "uuid_kill " + up + " NORMAL_CLEARING"; !slices.Contains(m.cmd.sent[mark:], kill) {
		t.Errorf("sent %v, want %q: the retried leg is the one up at the phone", m.cmd.sent[mark:], kill)
	}
}

// A phone still busy after every retry is taken at its word: the attempts
// are bounded and the failure is logged once.
func TestMonitorGivesUpOnAPhoneStillBusyAfterItsRetries(t *testing.T) {
	m := newMonitorRig(t)
	m.monitor("WHISPER")
	m.answer("+OK\n")
	mark := len(m.cmd.sent)

	m.monitor("BARGE")
	for range observerBusyRetries {
		m.answer("-ERR USER_BUSY\n")
		m.endPause()
	}
	m.answer("-ERR USER_BUSY\n")

	if got, want := m.count(mark, "originate "), 1+observerBusyRetries; got != want {
		t.Errorf("%d originates, want %d", got, want)
	}
	if got := m.count(mark, "uuid_kill "); got != 1 {
		t.Errorf("%d kills, want the one of the whisper leg", got)
	}
	if len(m.pending) != 0 {
		t.Errorf("%d retries pending after the last attempt", len(m.pending))
	}
	m.wantOneWarning("mode=BARGE", "cause=USER_BUSY", fmt.Sprintf("attempts=%d", 1+observerBusyRetries))
}

// A first monitor ended nothing at the phone, so busy is the supervisor on
// another call, not the phone letting go: it is not asked again.
func TestMonitorDoesNotRetryAFirstLegRefusedBusy(t *testing.T) {
	m := newMonitorRig(t)
	m.monitor("LISTEN")
	m.answer("-ERR USER_BUSY\n")

	if got := m.count(0, "originate "); got != 1 {
		t.Errorf("%d originates, want 1", got)
	}
	if len(m.pauses) != 0 {
		t.Errorf("a first leg refused busy is to be asked again after %v", m.pauses)
	}
	m.wantOneWarning("mode=LISTEN", "cause=USER_BUSY", "attempts=1")
}

// Only busy is the phone letting go. Another answer to a mode change, the
// phone declining here, is the phone's answer, logged once.
func TestMonitorDoesNotRetryAModeChangeRefusedForAnotherCause(t *testing.T) {
	m := newMonitorRig(t)
	m.monitor("WHISPER")
	m.answer("+OK\n")
	mark := len(m.cmd.sent)

	m.monitor("BARGE")
	m.answer("-ERR CALL_REJECTED\n")

	if got := m.count(mark, "uuid_kill "); got != 1 {
		t.Errorf("%d kills, want the one of the whisper leg", got)
	}
	if got := m.count(mark, "originate "); got != 1 {
		t.Errorf("%d originates, want 1", got)
	}
	if len(m.pauses) != 0 {
		t.Errorf("a leg refused CALL_REJECTED is to be asked again after %v", m.pauses)
	}
	m.wantOneWarning("mode=BARGE", "cause=CALL_REJECTED", "attempts=1")
}

// A newer mode supersedes a retry still waiting out its pause: the stale one
// sends nothing when its pause ends. The newer request ended no leg, since
// the refused one is gone, but the phone is still letting go of the one ended
// before it, so its own busy is asked again.
func TestMonitorDropsARetryANewerModeSuperseded(t *testing.T) {
	m := newMonitorRig(t)
	m.monitor("WHISPER")
	m.answer("+OK\n")
	m.monitor("BARGE")
	refused := observerIDOf(t, m.lastOriginate())
	m.answer("-ERR USER_BUSY\n")
	m.c.Handle(t.Context(), raw("CHANNEL_HANGUP_COMPLETE", refused, "outbound",
		map[string]string{"variable_aicc_observer": "BARGE"}))
	mark := len(m.cmd.sent)

	m.monitor("LISTEN")
	if got := m.count(mark, "uuid_kill "); got != 0 {
		t.Errorf("%d kills, want none: no leg was up", got)
	}
	m.answer("-ERR USER_BUSY\n")
	if len(m.pending) != 2 {
		t.Fatalf("%d pauses running, want the stale barge's and the listen's", len(m.pending))
	}
	m.endPause()
	if got := m.count(mark, "originate "); got != 1 {
		t.Fatalf("%d originates once the superseded pause ended, want only the listen's", got)
	}
	m.endPause()
	if last := m.lastOriginate(); !strings.Contains(last, "aicc_observer=LISTEN") {
		t.Errorf("retried %q, want LISTEN", last)
	}
	m.answer("+OK\n")
	if got := m.count(mark, "originate "); got != 2 {
		t.Errorf("%d originates, want 2", got)
	}
	if w := m.warnings(); len(w) != 0 {
		t.Errorf("warned %q for a leg that came up", w)
	}
}

// A retry the switch did not take ends the request's attempts and is logged
// once: a late result for it, from a switch that ran it after all, is not
// acted on again.
func TestMonitorLogsARetryTheSwitchDidNotTakeOnce(t *testing.T) {
	m := newMonitorRig(t)
	m.monitor("WHISPER")
	m.answer("+OK\n")
	mark := len(m.cmd.sent)

	m.monitor("BARGE")
	m.answer("-ERR USER_BUSY\n")
	m.cmd.err = fmt.Errorf("%w: bgapi originate …", esl.ErrTimeout)
	m.endPause()
	m.cmd.err = nil
	m.wantOneWarning("mode=BARGE", esl.ErrTimeout.Error(), "attempts=2")

	m.answer("-ERR USER_BUSY\n")
	if len(m.pending) != 0 {
		t.Errorf("a result for the untaken retry scheduled %d more", len(m.pending))
	}
	if got := m.count(mark, "originate "); got != 2 {
		t.Errorf("%d originates, want 2", got)
	}
	m.wantOneWarning()
}

// Signing out ends the monitoring leg at the supervisor's phone (#203): the
// leg remembered there is killed and forgotten. A phone with no leg up gets
// nothing and nothing is logged above INFO, which is every agent signing out;
// and the agent's own leg on the call is not a monitoring leg, so ending
// monitoring at their phone leaves their call alone.
func TestEndMonitoringEndsTheLegAtThePhone(t *testing.T) {
	m := newMonitorRig(t)
	m.c.EndMonitoring(t.Context(), "1099")
	if len(m.cmd.sent) != 0 {
		t.Fatalf("sent %v with no leg up at the phone", m.cmd.sent)
	}

	m.monitor("LISTEN")
	m.answer("+OK\n")
	leg := observerIDOf(t, m.lastOriginate())
	mark := len(m.cmd.sent)
	m.c.EndMonitoring(t.Context(), "1099")
	if want := []string{"uuid_kill " + leg + " NORMAL_CLEARING"}; !slices.Equal(m.cmd.sent[mark:], want) {
		t.Fatalf("sent %v, want %v", m.cmd.sent[mark:], want)
	}

	mark = len(m.cmd.sent)
	m.c.EndMonitoring(t.Context(), "1099")
	m.c.EndMonitoring(t.Context(), "1001")
	if sent := m.cmd.sent[mark:]; len(sent) != 0 {
		t.Errorf("sent %v: the leg was ended once, and the agent's own call is not the phone's monitoring leg", sent)
	}
	for _, line := range strings.Split(m.log.String(), "\n") {
		if strings.Contains(line, "level=WARN") || strings.Contains(line, "level=ERROR") {
			t.Errorf("logged %q", line)
		}
	}
}

// A retry still waiting to raise a leg at the phone is dropped by the sign-out:
// when its pause ends, nothing rings the signed-out phone.
func TestEndMonitoringDropsARetryWaitingForThePhone(t *testing.T) {
	m := newMonitorRig(t)
	m.monitor("WHISPER")
	m.answer("+OK\n")
	m.monitor("BARGE")
	refused := observerIDOf(t, m.lastOriginate())
	m.answer("-ERR USER_BUSY\n")
	m.c.Handle(t.Context(), raw("CHANNEL_HANGUP_COMPLETE", refused, "outbound",
		map[string]string{"variable_aicc_observer": "BARGE"}))
	mark := len(m.cmd.sent)

	m.c.EndMonitoring(t.Context(), "1099")
	m.endPause()
	if sent := m.cmd.sent[mark:]; len(sent) != 0 {
		t.Errorf("sent %v after the sign-out: the retry still rang the phone", sent)
	}
	if w := m.warnings(); len(w) != 0 {
		t.Errorf("warned %q for a retry the sign-out dropped", w)
	}
}
