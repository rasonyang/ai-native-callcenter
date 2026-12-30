// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/media"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/transcript"
)

// The flow's lookup at the start of a call (global.onStart, #84), on a real UAS
// and the real orchestrator, with a backend the test controls and a fake model.

// onStartFlow is the flow; global is added to its global section.
func onStartFlow(global string) string {
	return `{
	"id": "on-start-test", "specVersion": "v2", "initialNode": "welcome",
	"global": {"persona": "You answer the phone."` + global + `},
	"tools": {"account_get": {"description": "Look the caller up.",
		"http": {"path": "/account", "timeoutMs": 500, "body": {"phone": "{slots.caller}"},
			"successWhen": {"path": "code", "equals": "0"},
			"result": {"name": "data.name", "state": "data.state"}}}},
	"nodes": {
		"welcome": {"announce": "Welcome{slots.account_get.name}.",
			"instruction": "Lookup {slots.account_get.ok}, name{slots.account_get.name}.", "tools": [],
			"transitions": [
				{"on": "TOOL_RESULT", "tool": "account_get", "condition": {"slot": "result.state", "op": "EQ", "value": "known"}, "target": "known"},
				{"on": "TOOL_RESULT", "tool": "account_get", "condition": {"slot": "result.state", "op": "EQ", "value": "closed"}, "target": "closed"},
				{"on": "TOOL_RESULT", "tool": "account_get", "condition": {"slot": "result.state", "op": "EQ", "value": "silent"}, "target": "silent"}]},
		"known": {"announce": "Good to hear from you{slots.account_get.name}.", "instruction": "Known caller.", "tools": []},
		"closed": {"announce": "This number is closed, goodbye.", "instruction": "Say goodbye.", "isTerminal": true, "tools": []},
		"silent": {"instruction": "Say nothing.", "isTerminal": true, "tools": []}
	}}`
}

const withOnStart = `, "onStart": "account_get"`

// onStartCall is one call to the flow.
type onStartCall struct {
	*startRig
	*invitePeer
	model       *fakeModel
	transcripts *fakeTranscripts
	callID      uuid.UUID

	mu       sync.Mutex
	sessions int
	bodies   []string
}

func (c *onStartCall) sessionsOpened() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sessions
}

func (c *onStartCall) requests() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.bodies)
}

func (c *onStartCall) startConfig() provider.SessionConfig {
	c.model.mu.Lock()
	defer c.model.mu.Unlock()
	return c.model.startCfg
}

// answers is a backend handler that answers body with status.
func answers(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// placeOnStartCall places a call to the number that has a fallback queue. A
// nil handler leaves the deployment without a backend.
func placeOnStartCall(t *testing.T, global, headers string, handler http.HandlerFunc) *onStartCall {
	t.Helper()
	return placeOnStartCallWith(t, global, headers, handler, nil, nil)
}

// placeOnStartCallWith is placeOnStartCall on a backend of the test's own, with
// a model of the test's own around the fake one; nil is the fake itself.
func placeOnStartCallWith(t *testing.T, global, headers string, handler http.HandlerFunc, backend *flow.Backend,
	wrap func(*fakeModel) provider.VoiceSession) *onStartCall {
	t.Helper()
	spec, err := flow.Load([]byte(onStartFlow(global)))
	if err != nil {
		t.Fatal(err)
	}
	c := &onStartCall{model: newFakeModel(), transcripts: newFakeTranscripts(), callID: uuid.Must(uuid.NewV7())}
	c.startRig = newStartRig(t, startExit{
		sessions: func(provider.Profile, *slog.Logger) (provider.VoiceSession, error) {
			c.mu.Lock()
			c.sessions++
			c.mu.Unlock()
			if wrap != nil {
				return wrap(c.model), nil
			}
			return c.model, nil
		}}, spec)
	c.o.cfg.Transcripts = transcript.NewRegistry(c.transcripts, nil, discard())
	c.o.cfg.Backend = backend
	if handler != nil {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			c.mu.Lock()
			c.bodies = append(c.bodies, string(body))
			c.mu.Unlock()
			handler(w, r)
		}))
		t.Cleanup(server.Close)
		c.o.cfg.Backend = flow.NewBackend(server.URL)
	}
	if err := c.o.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.o.Stop)
	c.invitePeer = sendInviteWith(t, c.o.uas.LocalPort(), "sip-"+c.callID.String(),
		"X-Aicc-Did: "+didWithQueue+"\r\nX-Aicc-Channel-Id: "+startFailCallerChannel+
			"\r\nX-AICC-Call-ID: "+c.callID.String()+"\r\n"+headers)
	return c
}

const fromAda = "X-Aicc-Ani: 1001\r\n"

// awaitRow waits for the call's one row.
func (c *onStartCall) awaitRow(t *testing.T) store.CDR {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if rows := c.ledger.rows(); len(rows) > 0 {
			return rows[0]
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no row; log:\n%s", c.logs.String())
	return store.CDR{}
}

// isQueued reports whether the caller was sent to the fallback queue.
func (c *onStartCall) isQueued() bool {
	return slices.ContainsFunc(c.nonVariableOps(), func(op string) bool { return strings.HasPrefix(op, "transfer ") })
}

func (c *onStartCall) hasLogLine(t *testing.T, msg string) bool {
	t.Helper()
	return slices.ContainsFunc(parseLogLines(t, c.logs), func(l logLine) bool { return l.msg() == msg })
}

// What the lookup learned is in the opening line and in the instructions the
// provider is started with, and a rule on its result chooses the opening.
func TestTheLookupAtTheStartIsInTheOpening(t *testing.T) {
	for _, tc := range []struct {
		name, body                    string
		wantOpening, wantInstructions string
	}{
		{"in the entry phase", `{"code":"0","data":{"name":" Ada"}}`, "Welcome Ada.", "Lookup 1, name Ada."},
		{"in the phase a rule moved it to", `{"code":"0","data":{"name":" Ada","state":"known"}}`,
			"Good to hear from you Ada.", "Known caller."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := placeOnStartCall(t, withOnStart, fromAda, answers(http.StatusOK, tc.body))
			awaitLogLine(t, c.logs, "ai conversation started")
			cfg := c.startConfig()
			if cfg.OpeningText != tc.wantOpening {
				t.Errorf("opening = %q, want %q", cfg.OpeningText, tc.wantOpening)
			}
			if !strings.Contains(cfg.Instructions, tc.wantInstructions) {
				t.Errorf("instructions = %q, want them to hold %q", cfg.Instructions, tc.wantInstructions)
			}
			if slices.ContainsFunc(cfg.Tools, func(tool provider.ToolSpec) bool { return tool.Name == "account_get" }) {
				t.Error("the model is offered a tool only onStart names")
			}
			if got, want := c.requests(), []string{`{"phone":"1001"}`}; !slices.Equal(got, want) {
				t.Errorf("requests = %v, want %v", got, want)
			}

			// The transcript has the call and its result ahead of the opening.
			c.model.events <- started()
			c.model.events <- oneFrame()
			c.model.events <- botWords(tc.wantOpening)
			c.model.events <- ended()
			var got []string
			deadline := time.Now().Add(5 * time.Second)
			for len(got) < 3 && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
				got = nil
				for _, line := range c.transcripts.get(c.callID) {
					got = append(got, line.Kind)
				}
			}
			if want := []string{store.TranscriptKindToolCall, store.TranscriptKindToolResult, store.TranscriptKindText}; !slices.Equal(got, want) {
				t.Errorf("transcript kinds = %v, want %v", got, want)
			}
		})
	}
}

// Every failure of the lookup is logged and leaves an ordinary call: the entry
// phase's opening, and no fallback queue.
func TestAFailedLookupAtTheStartIsNotAnErrorOfTheCall(t *testing.T) {
	refused := httptest.NewServer(http.NotFoundHandler())
	refused.Close()
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		backend *flow.Backend
		wantOK  string
		wantLog string
	}{
		{name: "a timeout", wantOK: "0", wantLog: "http tool timed out", handler: func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}},
		{name: "a 500", wantOK: "0", wantLog: "http tool answered with an error status",
			handler: answers(http.StatusInternalServerError, `{}`)},
		{name: "successWhen is false", wantOK: "0", wantLog: "tool ran",
			handler: answers(http.StatusOK, `{"code":"7","data":{"name":" Ada","state":"known"}}`)},
		{name: "an empty mapping", wantOK: "1", wantLog: "tool ran", handler: answers(http.StatusOK, `{"code":"0"}`)},
		{name: "a refused connection", wantOK: "0", wantLog: "http tool call failed", backend: flow.NewBackend(refused.URL)},
		{name: "no backend", wantOK: "0", wantLog: "tool failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := placeOnStartCallWith(t, withOnStart, fromAda, tc.handler, tc.backend, nil)
			awaitLogLine(t, c.logs, "ai conversation started")
			cfg := c.startConfig()
			if cfg.OpeningText != "Welcome." {
				t.Errorf("opening = %q, want the entry phase's with nothing in it", cfg.OpeningText)
			}
			if want := "Lookup " + tc.wantOK + ", name."; !strings.Contains(cfg.Instructions, want) {
				t.Errorf("instructions = %q, want them to hold %q", cfg.Instructions, want)
			}
			if !c.hasLogLine(t, tc.wantLog) {
				t.Errorf("no %q line; log:\n%s", tc.wantLog, c.logs.String())
			}
			c.bye()
			if row := c.awaitRow(t); row.Status != store.CDRStatusAnswered {
				t.Errorf("the row's status = %q, want %q", row.Status, store.CDRStatusAnswered)
			}
			if c.isQueued() {
				t.Errorf("the caller was sent to the queue: %v", c.nonVariableOps())
			}
		})
	}
}

// A caller who hangs up during the lookup opens no provider session and is not
// rescued, and the human path writes the call's row.
func TestACallerWhoHangsUpDuringTheLookup(t *testing.T) {
	arrived := make(chan struct{}, 1)
	c := placeOnStartCall(t, `, "onStart": "account_get"`, fromAda, func(_ http.ResponseWriter, r *http.Request) {
		arrived <- struct{}{}
		<-r.Context().Done()
	})
	<-arrived
	c.bye()
	awaitLogLine(t, c.logs, "the call ended while the flow's lookup at its start ran")
	awaitLogLine(t, c.logs, "the conversation never started; the human path writes this call's row")
	if n := c.sessionsOpened(); n != 0 {
		t.Errorf("%d provider sessions were opened for a call that was over", n)
	}
	if ops := c.nonVariableOps(); len(ops) != 0 {
		t.Errorf("the caller was rescued: %v", ops)
	}
	if c.hasLogLine(t, "ai call could not run") {
		t.Error("the hangup was reported as a call that could not run")
	}
	if rows := c.ledger.rows(); len(rows) != 0 {
		t.Errorf("rows = %+v, want none from the bot", rows)
	}
	if c.markerIndex() >= 0 {
		t.Error("aicc_bot_started was stamped")
	}
}

// speak sends one packet of the caller's audio, all of it the payload byte, so
// that the test can tell which reached the provider.
func (p *invitePeer) speak(t *testing.T, seq int, payload byte) {
	t.Helper()
	packet := make([]byte, 12+media.FrameSamples)
	packet[0] = 0x80
	binary.BigEndian.PutUint16(packet[2:], uint16(seq))
	binary.BigEndian.PutUint32(packet[4:], uint32(seq*media.FrameSamples))
	binary.BigEndian.PutUint32(packet[8:], 84)
	for i := range packet[12:] {
		packet[12+i] = payload
	}
	if _, err := p.rtp.WriteToUDP(packet, p.media); err != nil {
		t.Error(err)
	}
}

// What the caller said while the lookup ran does not reach the provider as a
// burst once the session runs; what they say afterwards does.
func TestAudioStoredDuringTheLookupIsNotSentAfterwards(t *testing.T) {
	const (
		during byte = 0x20 // mu-law, loud
		after  byte = 0x70 // quiet: the listener takes it for no greeting
	)
	for _, tc := range []struct{ name, global, headers string }{
		{"inbound", withOnStart, fromAda},
		{"listening first, outbound", withOnStart + `, "isCallerFirst": true, "callerFirstWaitMs": 500`,
			"X-Aicc-Placed-To-Customer: true\r\nX-Aicc-Call-Type: OUTBOUND\r\n" + fromAda},
	} {
		t.Run(tc.name, func(t *testing.T) {
			arrived, release := make(chan struct{}, 1), make(chan struct{})
			c := placeOnStartCall(t, tc.global, tc.headers, func(w http.ResponseWriter, r *http.Request) {
				arrived <- struct{}{}
				select {
				case <-release:
				case <-r.Context().Done():
				}
				answers(http.StatusOK, `{"code":"0"}`)(w, r)
			})
			<-arrived
			// The leg's queue holds a second: fill it at once, which is what a
			// second of speech leaves there.
			const stored = 50
			for seq := range stored {
				c.speak(t, seq, during)
				time.Sleep(time.Millisecond)
			}
			close(release)
			awaitLogLine(t, c.logs, "ai call bridged")
			tick := time.NewTicker(20 * time.Millisecond)
			defer tick.Stop()
			for i := range 100 {
				<-tick.C
				c.speak(t, stored+i, after)
			}
			c.bye()
			c.awaitRow(t)

			var stale, fresh int
			c.model.mu.Lock()
			for _, chunk := range c.model.audioIn {
				stale += strings.Count(string(chunk), string([]byte{during}))
				fresh += strings.Count(string(chunk), string([]byte{after}))
			}
			c.model.mu.Unlock()
			// uplinkClock keeps at most five frames of what waited.
			if limit := 5 * media.FrameSamples; stale > limit {
				t.Errorf("%d stored samples reached the provider, want at most %d", stale, limit)
			}
			if fresh < 10*media.FrameSamples {
				t.Errorf("only %d samples said after the lookup reached the provider", fresh)
			}
		})
	}
}

// A lookup that moves the call into a terminal phase ends it as such a phase
// does: its line is said and the bot hangs up, or it hangs up in silence.
func TestALookupThatEndsTheCall(t *testing.T) {
	t.Run("with a line", func(t *testing.T) {
		c := placeOnStartCall(t, withOnStart, fromAda, answers(http.StatusOK, `{"code":"0","data":{"state":"closed"}}`))
		awaitLogLine(t, c.logs, "ai conversation started")
		if got, want := c.startConfig().OpeningText, "This number is closed, goodbye."; got != want {
			t.Fatalf("opening = %q, want %q", got, want)
		}
		time.Sleep(100 * time.Millisecond)
		if c.hasLogLine(t, "sip bye sent") {
			t.Fatal("the bot hung up before its line was said")
		}
		c.model.events <- started()
		for range 5 {
			c.model.events <- oneFrame()
		}
		c.model.events <- botWords("This number is closed, goodbye.")
		c.model.events <- ended()
		row := c.awaitRow(t)
		awaitLogLine(t, c.logs, "sip bye sent")
		if !row.IsContained {
			t.Errorf("the row does not say the bot ended the call: %+v", row)
		}
		if c.isQueued() {
			t.Error("the caller was sent to the queue")
		}
	})
	t.Run("without one", func(t *testing.T) {
		c := placeOnStartCall(t, withOnStart, fromAda, answers(http.StatusOK, `{"code":"0","data":{"state":"silent"}}`))
		row := c.awaitRow(t)
		awaitLogLine(t, c.logs, "sip bye sent")
		if got := c.startConfig().OpeningText; got != "" {
			t.Errorf("opening = %q, want none", got)
		}
		if !row.IsContained {
			t.Errorf("the row does not say the bot ended the call: %+v", row)
		}
		for _, line := range c.transcripts.get(c.callID) {
			if line.Kind == store.TranscriptKindText {
				t.Errorf("the bot said %v", line.Content)
			}
		}
		if c.isQueued() {
			t.Error("the caller was sent to the queue")
		}
	})
}

// An opening that played nothing is said again (#733) in the phase the lookup
// moved the call to, which is the one that opens it.
func TestTheOpeningTheLookupChoseIsSaidAgainWhenItPlayedNothing(t *testing.T) {
	c := placeOnStartCall(t, withOnStart, fromAda, answers(http.StatusOK, `{"code":"0","data":{"state":"known"}}`))
	awaitLogLine(t, c.logs, "ai conversation started")
	c.model.events <- started()
	c.model.events <- ended()
	deadline := time.Now().Add(5 * time.Second)
	var spoken []string
	for len(spoken) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
		c.model.mu.Lock()
		spoken = slices.Clone(c.model.spoken)
		c.model.mu.Unlock()
	}
	if want := []string{"Good to hear from you."}; !slices.Equal(spoken, want) {
		t.Errorf("said again = %q, want %q", spoken, want)
	}
}

// delayedStartModel is a model whose Start takes delay and then ends in err.
type delayedStartModel struct {
	*fakeModel
	delay time.Duration
	err   error
}

func (m delayedStartModel) Start(ctx context.Context, cfg provider.SessionConfig) error {
	select {
	case <-time.After(m.delay):
	case <-ctx.Done():
		return ctx.Err()
	}
	if m.err != nil {
		return m.err
	}
	return m.fakeModel.Start(ctx, cfg)
}

// A session that takes longer to start than the ending's cap neither ends the
// call before its line nor marks as finished a caller who is then rescued: the
// cap counts from the start of the session.
func TestALookupThatEndsTheCallOnASlowProvider(t *testing.T) {
	t.Parallel()
	const slow = actionGraceCap + 500*time.Millisecond
	finished := "set " + startFailCallerChannel + " aicc_bot_finished"
	closed := answers(http.StatusOK, `{"code":"0","data":{"state":"closed"}}`)

	t.Run("that starts", func(t *testing.T) {
		t.Parallel()
		c := placeOnStartCallWith(t, withOnStart, fromAda, closed, nil,
			func(m *fakeModel) provider.VoiceSession { return delayedStartModel{m, slow, nil} })
		time.Sleep(slow - 200*time.Millisecond)
		if i := c.sw.indexOf(finished); i >= 0 || c.hasLogLine(t, "sip bye sent") {
			t.Fatalf("the call was ended before the session had started: %v", c.sw.recorded())
		}
		awaitLogLine(t, c.logs, "ai conversation started")
		c.model.events <- started()
		c.model.events <- oneFrame()
		c.model.events <- botWords("This number is closed, goodbye.")
		c.model.events <- ended()
		if row := c.awaitRow(t); !row.IsContained {
			t.Errorf("the row does not say the bot ended the call: %+v", row)
		}
		awaitLogLine(t, c.logs, "sip bye sent")
		if c.hasLogLine(t, "running an armed action at the cap; no closing line was generated after the action was armed") {
			t.Error("the call ended at the cap and not on its line")
		}
	})
	t.Run("that refuses", func(t *testing.T) {
		t.Parallel()
		c := placeOnStartCallWith(t, withOnStart, fromAda, closed, nil,
			func(m *fakeModel) provider.VoiceSession {
				return delayedStartModel{m, slow, errors.New("handshake refused")}
			})
		time.Sleep(slow)
		awaitLogLine(t, c.logs, "ai call could not run")
		awaitLogLine(t, c.logs, "sip bye sent")
		if want := []string{"handOn chan-1", "transfer chan-1→7001"}; !slices.Equal(c.nonVariableOps(), want) {
			t.Errorf("ops = %v, want %v", c.nonVariableOps(), want)
		}
		if i := c.sw.indexOf(finished); i >= 0 {
			t.Errorf("the rescued caller's channel was marked finished: %v", c.sw.recorded())
		}
		if rows := c.ledger.rows(); len(rows) != 0 {
			t.Errorf("rows = %+v, want none from the bot", rows)
		}
	})
}

// The opening's turn may begin before the ending is armed. It is still the
// ending's own turn, so the call ends on it and not at the cap.
func TestTheEndingCountsAnOpeningThatHasAlreadyBegun(t *testing.T) {
	h := newClaimsHarness(t)
	h.model.events <- started()
	waitFor(t, "the opening's turn", func() bool { return h.session.currentTurn() == 1 })
	h.actions.arm(context.Background(), func() {})
	if h.actions.isClosingLine(1) {
		t.Fatal("control: armed in the opening's turn, the ending waits for a later one")
	}
	h.actions.countFromTheOpening()
	if !h.actions.isClosingLine(1) {
		t.Error("the ending does not count the opening's turn")
	}
}

// A withheld number is sent as the empty text it is, and the call goes on.
func TestTheLookupOfAWithheldNumber(t *testing.T) {
	c := placeOnStartCall(t, withOnStart, "", answers(http.StatusOK, `{"code":"0"}`))
	awaitLogLine(t, c.logs, "ai conversation started")
	if got, want := c.requests(), []string{`{"phone":""}`}; !slices.Equal(got, want) {
		t.Errorf("requests = %v, want %v", got, want)
	}
	if got := c.startConfig().OpeningText; got != "Welcome." {
		t.Errorf("opening = %q", got)
	}
}

// Control: a flow without the field calls nothing and opens as it did.
func TestAFlowWithoutALookupAtTheStart(t *testing.T) {
	c := placeOnStartCall(t, "", fromAda, answers(http.StatusOK, `{"code":"0","data":{"name":" Ada","state":"known"}}`))
	awaitLogLine(t, c.logs, "ai conversation started")
	if got := c.requests(); len(got) != 0 {
		t.Errorf("requests = %v, want none", got)
	}
	if got := c.startConfig().OpeningText; got != "Welcome." {
		t.Errorf("opening = %q", got)
	}
	c.bye()
	c.awaitRow(t)
	if lines := c.transcripts.get(c.callID); len(lines) != 0 {
		t.Errorf("transcript = %+v, want nothing", lines)
	}
}
