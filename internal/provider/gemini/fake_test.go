// SPDX-License-Identifier: Apache-2.0

package gemini

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/rasonyang/ai-native-callcenter/internal/media"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
	"github.com/rasonyang/ai-native-callcenter/internal/provider/ratemeter"
)

// fakeLive is a scripted Live endpoint over a real local WebSocket. It records
// every frame the client sends, in arrival order and as bytes, and says back
// whatever the test tells it to.
//
// Nothing here waits for a fixed time. A test that must show something was NOT
// sent sends a barrier behind it (barrier) and reads what arrived before the
// barrier: one socket has one order, so a frame that was wrongly sent is ahead
// of it, and a frame wrongly held back is not.
type fakeLive struct {
	t      *testing.T
	server *httptest.Server

	mu      sync.Mutex
	conn    *websocket.Conn
	raw     [][]byte
	header  http.Header
	arrived chan struct{}

	// writeMu serialises sends: the test pushes frames from its own goroutine
	// while a reply is written from the server's.
	writeMu sync.Mutex

	// gate, when set, stops the server reading: frames pile up in the kernel's
	// buffers until the client's writes block, which is a real stalled socket.
	gate chan struct{}

	closeOnce sync.Once

	// handler is the server's goroutine for the connection. Closing the server does
	// not wait for it, because a WebSocket is a hijacked connection.
	handler sync.WaitGroup
}

// newFakeLive starts an endpoint. reply is called for each client frame on the
// server's own goroutine and may send frames back.
func newFakeLive(t *testing.T, reply func(f *fakeLive, frame map[string]json.RawMessage)) *fakeLive {
	t.Helper()
	f := &fakeLive{t: t, arrived: make(chan struct{}, 1024)}
	upgrader := websocket.Upgrader{}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		f.handler.Add(1)
		defer f.handler.Done()
		f.mu.Lock()
		f.header = req.Header.Clone()
		f.mu.Unlock()
		conn, err := upgrader.Upgrade(w, req, http.Header{"X-Goog-Request-Id": []string{"fake-request-1"}})
		if err != nil {
			return
		}
		f.mu.Lock()
		f.conn = conn
		f.mu.Unlock()
		for {
			f.mu.Lock()
			gate := f.gate
			f.mu.Unlock()
			if gate != nil {
				<-gate
			}
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			f.mu.Lock()
			f.raw = append(f.raw, append([]byte(nil), data...))
			f.mu.Unlock()
			select {
			case f.arrived <- struct{}{}:
			default:
			}
			if reply != nil {
				var frame map[string]json.RawMessage
				if json.Unmarshal(data, &frame) == nil {
					reply(f, frame)
				}
			}
		}
	}))
	t.Cleanup(func() {
		// The server first: it waits for a request that is not a WebSocket yet.
		f.closeOnce.Do(func() { f.server.Close() })
		f.hangUp()
		f.handler.Wait()
	})
	return f
}

// acceptSetup is the ordinary reply: the setup is accepted, with the noise the
// service sends right after it.
func acceptSetup(f *fakeLive, frame map[string]json.RawMessage) {
	if _, isSetup := frame["setup"]; isSetup {
		f.send(`{"setupComplete":{}}`)
		f.send(`{"sessionResumptionUpdate":{"newHandle":"h","resumable":true}}`)
		f.send(`{}`)
	}
}

// refuseSetup closes the socket on the setup with a code and a reason, which is
// how the service says no.
func refuseSetup(code int, reason string) func(*fakeLive, map[string]json.RawMessage) {
	return func(f *fakeLive, frame map[string]json.RawMessage) {
		if _, isSetup := frame["setup"]; isSetup {
			f.closeWith(code, reason)
		}
	}
}

func (f *fakeLive) endpoint() string { return "ws" + strings.TrimPrefix(f.server.URL, "http") }

// send pushes one frame to the client as a binary message, the way the service
// does.
func (f *fakeLive) send(frame string) {
	f.t.Helper()
	f.mu.Lock()
	conn := f.conn
	f.mu.Unlock()
	if conn == nil {
		f.t.Fatal("the fake service was asked to send before the client connected")
	}
	f.writeMu.Lock()
	defer f.writeMu.Unlock()
	if err := conn.WriteMessage(websocket.BinaryMessage, []byte(frame)); err != nil {
		f.t.Logf("fake service write failed: %v", err)
	}
}

// stopReading makes the server stop reading what the client sends, after the
// frame it may be in the middle of, until resumeReading.
func (f *fakeLive) stopReading() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.gate == nil {
		f.gate = make(chan struct{})
		gate := f.gate
		f.t.Cleanup(func() { f.resumeReading(gate) })
	}
}

// resumeReading lets the server read again. A gate passed is released only if
// it is still the current one; none releases whichever is.
func (f *fakeLive) resumeReading(only ...chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.gate == nil || (len(only) > 0 && only[0] != f.gate) {
		return
	}
	close(f.gate)
	f.gate = nil
}

// closeWith ends the connection with a close frame, as a refusal does.
func (f *fakeLive) closeWith(code int, reason string) {
	f.mu.Lock()
	conn := f.conn
	f.mu.Unlock()
	if conn == nil {
		return
	}
	f.writeMu.Lock()
	defer f.writeMu.Unlock()
	_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason),
		time.Now().Add(time.Second))
	_ = conn.Close()
}

// hangUp drops the connection without a close frame.
func (f *fakeLive) hangUp() {
	f.mu.Lock()
	conn := f.conn
	f.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
}

// frames is everything the client has sent so far.
func (f *fakeLive) frames() [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]byte(nil), f.raw...)
}

// kinds is the arrival order, by each frame's top-level key.
func (f *fakeLive) kinds() []string {
	var out []string
	for _, data := range f.frames() {
		out = append(out, kindOf(data))
	}
	return out
}

func kindOf(data []byte) string {
	var keys map[string]json.RawMessage
	if json.Unmarshal(data, &keys) != nil {
		return "?"
	}
	for key := range keys {
		return key
	}
	return ""
}

// awaitFrames waits until n frames have reached the service.
func (f *fakeLive) awaitFrames(n int) [][]byte {
	f.t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		if got := f.frames(); len(got) >= n {
			return got
		}
		select {
		case <-f.arrived:
		case <-deadline:
			f.t.Fatalf("only %d frames arrived, want %d: %v", len(f.frames()), n, f.kinds())
		}
	}
}

// requestHeader is the upgrade request's headers.
func (f *fakeLive) requestHeader() http.Header {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.header
}

// barrier sends a recognisable frame through the session and returns every
// frame that arrived before it, the barrier itself excluded. The frame is a
// contextUpdate, which changes nothing the tests assert about.
func (f *fakeLive) barrier(t *testing.T, session *Session) [][]byte {
	t.Helper()
	marker := fmt.Sprintf("barrier-%d", time.Now().UnixNano())
	want, err := buildInstructionUpdate(marker)
	if err != nil {
		t.Fatal(err)
	}
	// Written straight to the socket: UpdateInstructions holds its text back while
	// an opening line is being said.
	if err := session.sendFrame(want); err != nil {
		t.Fatalf("barrier: %v", err)
	}
	deadline := time.After(5 * time.Second)
	for {
		got := f.frames()
		for i, frame := range got {
			if bytes.Equal(frame, want) {
				return got[:i]
			}
		}
		select {
		case <-f.arrived:
		case <-deadline:
			t.Fatalf("the barrier never arrived; the frames are %v", f.kinds())
		}
	}
}

//
// The client under test.
//

// testProfile is a Gemini-shaped profile pointed at the fake. Registration is
// not this package's business, so the test states the values itself.
func testProfile(endpoint string) provider.Profile {
	profile := provider.GeminiProfile()
	profile.Endpoint = endpoint
	// The dial and the wait for the setup share this budget. A loaded machine
	// (make test-stress) must not fail a loopback dial, so the budget is long;
	// a test about a timeout sets its own (setupWait, below).
	profile.DialTimeout = 30 * time.Second
	return profile
}

func testConfig() provider.SessionConfig {
	return provider.SessionConfig{
		Instructions: "You answer the phone for NovaNet.",
		Language:     "en",
		Turn:         provider.DefaultTurnDetection(),
		Tools: []provider.ToolSpec{{
			Name:        "lookup_order",
			Description: "Read an order.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"order_id":{"type":"string"}}}`),
		}},
		InputFormat:  media.PCM16Format(media.RateTelephone),
		OutputFormat: media.PCM16Format(media.RateProviderOut),
	}
}

// logBuffer is a log sink a test can read.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// fakeMeter records what a session tells the quota meter.
type fakeMeter struct {
	mu       sync.Mutex
	tokens   []int
	refusals []ratemeter.Limit
}

func (m *fakeMeter) TokensUsed(n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tokens = append(m.tokens, n)
}

func (m *fakeMeter) QuotaRefused(limit ratemeter.Limit) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refusals = append(m.refusals, limit)
}

func (m *fakeMeter) spent() []int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]int(nil), m.tokens...)
}

func (m *fakeMeter) refused() []ratemeter.Limit {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]ratemeter.Limit(nil), m.refusals...)
}

// testSession builds a client pointed at a fake service. Nothing is started.
func testSession(t *testing.T, f *fakeLive, opts ...provider.Option) (*Session, *logBuffer) {
	t.Helper()
	t.Setenv("GEMINI_API_KEY", "test-key")
	logs := &logBuffer{}
	session, err := newSession(testProfile(f.endpoint()),
		slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})), opts...)
	if err != nil {
		t.Fatalf("new session: %v", err)
	}
	t.Cleanup(func() { _ = session.Close(context.Background()) })
	return session, logs
}

// startedSession is the ordinary opening: the session exists, the opening was
// asked for, and the call has been told it is up. Both frames the client sent
// (the setup and the opening turn) are on the wire when it returns.
func startedSession(t *testing.T, f *fakeLive, opts ...provider.Option) *Session {
	t.Helper()
	session, _ := testSession(t, f, opts...)
	start(t, session, testConfig())
	f.awaitFrames(2)
	return session
}

// start opens the session and consumes the one event that says it is up.
func start(t *testing.T, session *Session, cfg provider.SessionConfig) {
	t.Helper()
	if err := session.Start(t.Context(), cfg); err != nil {
		t.Fatalf("start: %v", err)
	}
	expectEvents(t, session, provider.EventTypeSessionReady)
}

//
// Events.
//

func nextEvent(t *testing.T, session *Session) provider.Event {
	t.Helper()
	select {
	case event, ok := <-session.Events():
		if !ok {
			t.Fatal("the event stream closed while a further event was expected")
		}
		return event
	case <-time.After(5 * time.Second):
		t.Fatal("no event arrived")
	}
	return provider.Event{}
}

// expectEvents asserts the next events are exactly these, in this order.
func expectEvents(t *testing.T, session *Session, want ...provider.EventType) []provider.Event {
	t.Helper()
	got := make([]provider.Event, 0, len(want))
	for i, wanted := range want {
		event := nextEvent(t, session)
		if event.Type != wanted {
			t.Fatalf("event %d is %s, want %s (the sequence so far was %v)", i, event.Type, wanted, typesOf(got))
		}
		got = append(got, event)
	}
	return got
}

// untilBarrier is the cardinality half of every sequence assertion: it sends a
// caller transcript behind everything the test pushed and returns every event
// that came before it. One read loop has one order, so an event wrongly
// produced is ahead of the barrier and one wrongly held back is not.
//
// The barrier is a stimulus (it tells the service the caller spoke), so a test
// that goes on to check what happens after a finished turn does not use it
// in the middle.
func untilBarrier(t *testing.T, f *fakeLive, session *Session) []provider.Event {
	t.Helper()
	const marker = "~barrier~"
	f.send(callerWordsFrame(marker))
	var out []provider.Event
	for {
		event := nextEvent(t, session)
		if event.Type == provider.EventTypeInputTranscript && event.Text == marker {
			return out
		}
		out = append(out, event)
	}
}

// expectSequence reads up to a barrier and asserts it is exactly this.
func expectSequence(t *testing.T, f *fakeLive, session *Session, want ...provider.EventType) []provider.Event {
	t.Helper()
	got := untilBarrier(t, f, session)
	if len(got) != len(want) {
		t.Fatalf("the events were %v, want %v", typesOf(got), want)
	}
	for i := range want {
		if got[i].Type != want[i] {
			t.Fatalf("the events were %v, want %v", typesOf(got), want)
		}
	}
	return got
}

// drainEvents reads until the stream closes and returns everything it carried.
func drainEvents(t *testing.T, session *Session) []provider.Event {
	t.Helper()
	var out []provider.Event
	deadline := time.After(5 * time.Second)
	for {
		select {
		case event, ok := <-session.Events():
			if !ok {
				return out
			}
			out = append(out, event)
		case <-deadline:
			t.Fatalf("the event stream never closed; it carried %v", typesOf(out))
		}
	}
}

func awaitEvent(t *testing.T, session *Session, want provider.EventType) provider.Event {
	t.Helper()
	var seen []provider.EventType
	for {
		event := nextEvent(t, session)
		if event.Type == want {
			return event
		}
		seen = append(seen, event.Type)
		if len(seen) > 50 {
			t.Fatalf("no %s event arrived (saw %v)", want, seen)
		}
	}
}

func typesOf(events []provider.Event) []provider.EventType {
	out := make([]provider.EventType, 0, len(events))
	for _, event := range events {
		out = append(out, event.Type)
	}
	return out
}

func countOf(events []provider.Event, want provider.EventType) int {
	n := 0
	for _, event := range events {
		if event.Type == want {
			n++
		}
	}
	return n
}

//
// Downstream frames, in the shapes the service was recorded sending.
//

// pcm is n bytes of audio, marked so a test can tell which chunk it is.
func pcm(marker byte, n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = marker
	}
	return out
}

// audioFrame is a model turn carrying audio and, when words is not empty, its
// transcription.
func audioFrame(audio []byte, words string) string {
	frame := `{"serverContent":{"modelTurn":{"parts":[{"inlineData":{"mimeType":"audio/pcm;rate=24000","data":"` +
		base64.StdEncoding.EncodeToString(audio) + `"}}]}`
	if words != "" {
		quoted, _ := json.Marshal(words)
		frame += `,"outputTranscription":{"text":` + string(quoted) + `}`
	}
	return frame + `}}`
}

// wordsFrame is words with no audio.
func wordsFrame(words string) string {
	quoted, _ := json.Marshal(words)
	return `{"serverContent":{"outputTranscription":{"text":` + string(quoted) + `}}}`
}

func callerWordsFrame(text string) string {
	quoted, _ := json.Marshal(text)
	return `{"serverContent":{"inputTranscription":{"text":` + string(quoted) + `}}}`
}

const (
	generationCompleteFrame = `{"serverContent":{"generationComplete":true}}`
	interruptedFrame        = `{"serverContent":{"interrupted":true}}`
	activityStartFrame      = `{"voiceActivity":{"type":"ACTIVITY_START","audioOffset":"1.160s"}}`
	activityEndFrame        = `{"voiceActivity":{"type":"ACTIVITY_END","audioOffset":"2.400s"}}`
	turnUsage               = `{"promptTokenCount":116,"responseTokenCount":124,"totalTokenCount":240,"thoughtsTokenCount":63}`
	turnCompleteFrame       = `{"serverContent":{"turnComplete":true},"usageMetadata":` + turnUsage + `}`
)

// toolCallFrame is one call in one frame, as the service sends them.
func toolCallFrame(id, name, args string) string {
	return fmt.Sprintf(`{"toolCall":{"functionCalls":[{"name":%q,"args":%s,"id":%q}]}}`, name, args, id)
}

func toolCancellationFrame(ids ...string) string {
	quoted, _ := json.Marshal(ids)
	return `{"toolCallCancellation":{"ids":` + string(quoted) + `}}`
}
