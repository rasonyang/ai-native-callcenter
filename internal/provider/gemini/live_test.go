// SPDX-License-Identifier: Apache-2.0

package gemini

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/media"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

// These run against the real service and cost money, so they are skipped
// unless AICC_LIVE_PROVIDER_TEST is set and GEMINI_API_KEY is present:
//
//	AICC_LIVE_PROVIDER_TEST=1 go test -count=1 -run Live -v -timeout 40m ./internal/provider/gemini/
//
// They drive the client only through provider.VoiceSession, except where the
// product has no verb yet: nothing in the product replaces a call's tools
// mid-call (the flow offers its whole tool set at setup and enforces phase
// allowlists itself), so the tool-replacement scenario writes the client's own
// contextUpdate frame through the session's socket.
//
// Model output is not deterministic, so a scenario about the model obeying
// something runs several sessions and asserts a threshold chosen with margin
// from what was measured (the raw counts are always logged). The default run
// is small (about two dozen sessions); AICC_LIVE_GEMINI_FULL=1 runs the
// sample sizes the measurements in #793 were taken at.
//
// Caller speech is synthesized at test time with macOS `say` and `afconvert`
// into the test's temporary directory (tests that need it skip where they are
// missing); no audio is committed. Everything sent is invented text.
//
// On a machine without `say` (a Linux VM near the service, say), the speech is
// synthesized on a Mac first and carried over: AICC_LIVE_GEMINI_SPEECH_DIR names
// a directory of PCM16 8 kHz mono files. TestLiveSpeechPrepare fills it where
// `say` exists; liveSpeech reads from it and falls back to `say` when a file is
// missing. AICC_LIVE_GEMINI_FLOWS names the seed flows directory when the test
// binary does not run from this package's directory.
//
// Other knobs: AICC_LIVE_GEMINI_WIDE_HOLD widens the client's wait for a turn's
// own end to 5 s and times generationComplete against turnComplete (a measuring
// mode, it changes when a turn ends, never what is sent); AICC_LIVE_GEMINI_FULL
// runs the sample sizes of the direct-route round (barge-in: 20 interruptions,
// 8 silent and 4 noisy sessions, 4 acknowledgements).
//
// AICC_LIVE_GEMINI_LOGDIR, when set, makes every session write a JSON-lines
// trace (events, client log records, marks) into that directory, for offline
// analysis. Nothing in a trace is a credential: request headers are never
// logged, and the key is scrubbed from every line as a precaution.

const (
	liveSetupBudget = 25 * time.Second
	liveTurnBudget  = 60 * time.Second
	liveSettle      = 500 * time.Millisecond
)

// liveNeed is how many of runs sessions must pass a behaviour that depends on
// what the model chooses to say: two thirds, rounded up, at least one.
func liveNeed(runs int) int { return max(1, (2*runs+2)/3) }

func liveFull() bool { return os.Getenv("AICC_LIVE_GEMINI_FULL") != "" }

// liveN is a scenario's sample size: the small default or the full one.
func liveN(small, full int) int {
	if liveFull() {
		return full
	}
	return small
}

func requireLive(t *testing.T) {
	t.Helper()
	if os.Getenv("AICC_LIVE_PROVIDER_TEST") == "" {
		t.Skip("set AICC_LIVE_PROVIDER_TEST=1 to run against the real provider")
	}
	if os.Getenv(provider.GeminiProfile().APIKeyEnv) == "" {
		t.Skipf("%s is not set", provider.GeminiProfile().APIKeyEnv)
	}
}

//
// What every session adds up to.
//

type liveTotals struct {
	mu sync.Mutex

	dialed, dialEOFs, dialFailed, dialTimeouts int
	prompt, response, total                    int
	warns                                      []string
	watchdogFired                              int
	unknownKeys                                map[string]int
	headerNames                                map[string]bool
	requestIDSeen, requestIDMiss               int
	slowWrites                                 int
	writes                                     int
	framesSent, framesDropped                  int
	metrics                                    map[string][]float64
	seq                                        int
	staleCompletes, turnsDone                  int
}

var liveAll = &liveTotals{unknownKeys: map[string]int{}, headerNames: map[string]bool{}, metrics: map[string][]float64{}}

func (l *liveTotals) add(key string, ms float64) {
	l.mu.Lock()
	l.metrics[key] = append(l.metrics[key], ms)
	l.mu.Unlock()
}

func (l *liveTotals) summary(key string) string {
	l.mu.Lock()
	values := append([]float64(nil), l.metrics[key]...)
	l.mu.Unlock()
	if len(values) == 0 {
		return "n=0"
	}
	sort.Float64s(values)
	return fmt.Sprintf("n=%d min=%.0fms p50=%.0fms p90=%.0fms max=%.0fms", len(values), values[0],
		values[len(values)/2], values[min(len(values)-1, len(values)*9/10)], values[len(values)-1])
}

//
// The client's log, captured.
//

type liveLogRecord struct {
	at    time.Time
	level slog.Level
	msg   string
	attrs map[string]string
}

type liveLogStore struct {
	mu   sync.Mutex
	recs []liveLogRecord
}

func (s *liveLogStore) snapshot() []liveLogRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]liveLogRecord(nil), s.recs...)
}

func (s *liveLogStore) count(msg string) int {
	n := 0
	for _, r := range s.snapshot() {
		if strings.Contains(r.msg, msg) {
			n++
		}
	}
	return n
}

type liveHandler struct {
	store *liveLogStore
	pre   map[string]string
}

func (h liveHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h liveHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := map[string]string{}
	for k, v := range h.pre {
		attrs[k] = v
	}
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.String()
		return true
	})
	h.store.mu.Lock()
	h.store.recs = append(h.store.recs, liveLogRecord{at: r.Time, level: r.Level, msg: r.Message, attrs: attrs})
	h.store.mu.Unlock()
	return nil
}

func (h liveHandler) WithAttrs(as []slog.Attr) slog.Handler {
	pre := map[string]string{}
	for k, v := range h.pre {
		pre[k] = v
	}
	for _, a := range as {
		pre[a.Key] = a.Value.String()
	}
	return liveHandler{store: h.store, pre: pre}
}

func (h liveHandler) WithGroup(string) slog.Handler { return h }

//
// One live session.
//

type liveEvent struct {
	at       time.Time
	ev       provider.Event
	audioLen int
}

type liveMark struct {
	name  string
	at    time.Time
	index int
}

type liveCall struct {
	t     *testing.T
	tag   string
	s     *Session
	logs  *liveLogStore
	begin time.Time

	mu     sync.Mutex
	evs    []liveEvent
	marks  []liveMark
	notify chan struct{}
	done   chan struct{}

	writeMu  sync.Mutex
	writeDur []time.Duration

	feedMu   sync.Mutex
	feedQ    []liveFrame
	feedStop chan struct{}
	feedDone chan struct{}

	heldMu sync.Mutex
	heldAt []time.Time

	finished sync.Once
}

type liveFrame struct {
	pcm  []byte
	mark string
}

const liveFrameBytes = 2 * media.RateTelephone * 20 / 1000

func liveProfile() provider.Profile { return provider.GeminiProfile() }

func liveConfig(language, instructions, opening string, tools []provider.ToolSpec) provider.SessionConfig {
	return provider.SessionConfig{
		Instructions: instructions,
		Language:     language,
		Turn:         provider.DefaultTurnDetection(),
		Tools:        tools,
		OpeningText:  opening,
		InputFormat:  media.PCM16Format(media.RateTelephone),
		OutputFormat: media.PCM16Format(media.RateProviderOut),
	}
}

// liveOpen dials a session, retrying a dial that ended in EOF (this machine's
// proxy does that fairly often) up to three times. An EOF on dial is counted
// and is not a test failure.
func liveOpen(t *testing.T, tag string, cfg provider.SessionConfig) *liveCall {
	t.Helper()
	for attempt := 1; attempt <= 3; attempt++ {
		lc := &liveCall{
			t: t, tag: tag, logs: &liveLogStore{}, notify: make(chan struct{}, 1), done: make(chan struct{}),
			feedStop: make(chan struct{}), feedDone: make(chan struct{}),
		}
		session, err := newSession(liveProfile(), slog.New(liveHandler{store: lc.logs}))
		if err != nil {
			t.Fatalf("new session: %v", err)
		}
		lc.s = session
		if os.Getenv("AICC_LIVE_GEMINI_NO_WATCHDOG") != "" {
			// A measuring mode: the client's own 4 s deadlines are pushed out so
			// the real latency of a slow turn can be read instead of cut off.
			session.firstAudioDeadline, session.deltaStallDeadline = time.Minute, time.Minute
		}
		session.uplinkWrite = func(frame []byte) error {
			started := time.Now()
			err := session.sendFrame(frame)
			lc.writeMu.Lock()
			lc.writeDur = append(lc.writeDur, time.Since(started))
			lc.writeMu.Unlock()
			return err
		}
		go lc.drain()

		liveAll.mu.Lock()
		liveAll.dialed++
		liveAll.seq++
		liveAll.mu.Unlock()

		lc.begin = time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), liveSetupBudget)
		err = session.Start(ctx, cfg)
		cancel()
		if err == nil {
			t.Cleanup(lc.finish)
			go lc.feeder()
			lc.recordHandshake()
			return lc
		}
		_ = session.Close(context.Background())
		// A dial that never connected has no read loop, so the event stream is
		// never closed: do not wait for it.
		select {
		case <-lc.done:
		case <-time.After(time.Second):
		}
		if strings.Contains(err.Error(), "EOF") || errors.Is(err, context.DeadlineExceeded) ||
			strings.Contains(err.Error(), "i/o timeout") {
			if !strings.Contains(err.Error(), "EOF") {
				liveAll.mu.Lock()
				liveAll.dialTimeouts++
				liveAll.mu.Unlock()
				t.Logf("%s: dial attempt %d timed out", tag, attempt)
				continue
			}
			liveAll.mu.Lock()
			liveAll.dialEOFs++
			liveAll.mu.Unlock()
			t.Logf("%s: dial attempt %d ended in EOF", tag, attempt)
			continue
		}
		liveAll.mu.Lock()
		liveAll.dialFailed++
		liveAll.mu.Unlock()
		t.Fatalf("%s: start: %v", tag, err)
	}
	t.Skipf("%s: three dials in a row ended in EOF", tag)
	return nil
}

// watchHold notes each moment the client begins waiting for a turn's own end,
// which is the arrival of generationComplete, by polling the session's state.
// Only the wide-hold measuring mode starts it.
func (lc *liveCall) watchHold() {
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	was := false
	for {
		select {
		case <-lc.done:
			return
		case <-ticker.C:
		}
		lc.s.mu.Lock()
		is := lc.s.isHeld
		lc.s.mu.Unlock()
		if is && !was {
			lc.heldMu.Lock()
			lc.heldAt = append(lc.heldAt, time.Now())
			lc.heldMu.Unlock()
		}
		was = is
	}
}

func (lc *liveCall) recordHandshake() {
	liveAll.mu.Lock()
	defer liveAll.mu.Unlock()
	// Names only, never values.
	if header := lc.s.conn.Header(); header != nil {
		for name := range header {
			liveAll.headerNames[name] = true
		}
	}
	if lc.s.Handshake().RequestID != "" {
		liveAll.requestIDSeen++
	} else {
		liveAll.requestIDMiss++
	}
}

func (lc *liveCall) drain() {
	defer close(lc.done)
	for ev := range lc.s.Events() {
		entry := liveEvent{at: time.Now(), audioLen: len(ev.Audio), ev: ev}
		entry.ev.Audio = nil
		lc.mu.Lock()
		lc.evs = append(lc.evs, entry)
		lc.mu.Unlock()
		select {
		case lc.notify <- struct{}{}:
		default:
		}
	}
}

// feeder is the media path: one 20 ms frame per 20 ms, the next queued frame of
// speech or else digital silence.
func (lc *liveCall) feeder() {
	defer close(lc.feedDone)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	silence := make([]byte, liveFrameBytes)
	noFeed := os.Getenv("AICC_LIVE_GEMINI_NO_FEED") != ""
	for {
		select {
		case <-lc.feedStop:
			return
		case <-ticker.C:
		}
		frame := silence
		lc.feedMu.Lock()
		if len(lc.feedQ) == 0 && noFeed {
			// A diagnostic mode: no uplink at all while the caller is silent.
			lc.feedMu.Unlock()
			continue
		}
		if len(lc.feedQ) > 0 {
			next := lc.feedQ[0]
			lc.feedQ = lc.feedQ[1:]
			frame = next.pcm
			if next.mark != "" {
				lc.markAt(next.mark)
			}
		}
		lc.feedMu.Unlock()
		_ = lc.s.SendAudio(frame)
	}
}

// say queues speech (PCM16 at 8 kHz) behind whatever is queued; the first frame
// of it is marked "speech-start" when it is sent.
func (lc *liveCall) say(pcm []byte) {
	frames := make([]liveFrame, 0, len(pcm)/liveFrameBytes+1)
	for offset := 0; offset < len(pcm); offset += liveFrameBytes {
		end := min(offset+liveFrameBytes, len(pcm))
		frame := make([]byte, liveFrameBytes)
		copy(frame, pcm[offset:end])
		frames = append(frames, liveFrame{pcm: frame})
	}
	if len(frames) > 0 {
		frames[0].mark = "speech-start"
	}
	lc.feedMu.Lock()
	lc.feedQ = append(lc.feedQ, frames...)
	lc.feedMu.Unlock()
}

func (lc *liveCall) markAt(name string) {
	lc.mu.Lock()
	lc.marks = append(lc.marks, liveMark{name: name, at: time.Now(), index: len(lc.evs)})
	lc.mu.Unlock()
}

// mark records the moment (and the event position) of something this test did.
func (lc *liveCall) mark(name string) int {
	lc.markAt(name)
	return lc.count()
}

func (lc *liveCall) markTime(name string) (time.Time, bool) {
	lc.mu.Lock()
	defer lc.mu.Unlock()
	for i := len(lc.marks) - 1; i >= 0; i-- {
		if lc.marks[i].name == name {
			return lc.marks[i].at, true
		}
	}
	return time.Time{}, false
}

func (lc *liveCall) count() int {
	lc.mu.Lock()
	defer lc.mu.Unlock()
	return len(lc.evs)
}

func (lc *liveCall) eventsFrom(from int) []liveEvent {
	lc.mu.Lock()
	defer lc.mu.Unlock()
	if from > len(lc.evs) {
		from = len(lc.evs)
	}
	return append([]liveEvent(nil), lc.evs[from:]...)
}

// wait blocks until an event at or after index from satisfies pred, or the
// timeout passes, or the session ends. It returns the event's index.
func (lc *liveCall) wait(from int, timeout time.Duration, pred func(liveEvent) bool) (int, bool) {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	scanned := from
	for {
		lc.mu.Lock()
		for ; scanned < len(lc.evs); scanned++ {
			if pred(lc.evs[scanned]) {
				lc.mu.Unlock()
				return scanned, true
			}
		}
		lc.mu.Unlock()
		select {
		case <-lc.notify:
		case <-lc.done:
			// One last look: the channel closes after the final events.
			lc.mu.Lock()
			for ; scanned < len(lc.evs); scanned++ {
				if pred(lc.evs[scanned]) {
					lc.mu.Unlock()
					return scanned, true
				}
			}
			lc.mu.Unlock()
			return 0, false
		case <-deadline.C:
			return 0, false
		}
	}
}

func isType(kind provider.EventType) func(liveEvent) bool {
	return func(e liveEvent) bool { return e.ev.Type == kind }
}

func isTurnEnd(e liveEvent) bool {
	return e.ev.Type == provider.EventTypeResponseDone || e.ev.Type == provider.EventTypeInterrupted
}

// liveTurn is one model turn as the call saw it.
type liveTurn struct {
	from, startIdx, endIdx int
	started, ended         bool
	end                    string // "DONE", "INTERRUPTED" or ""
	interruptedBy          provider.InterruptReason
	isLine                 bool
	text                   string
	firstAudio             time.Time
	audioFrames            int
	audioBytes             int
	lastAudio              time.Time
	maxGap                 time.Duration
	calls                  []provider.Event
	inputs                 []string
	startedAt, endedAt     time.Time
	fatal                  string
}

// turn waits for the next model turn at or after index from: its start, its end
// and a short settle for late words, and describes it. The ask's mark name, if
// given, has the first-audio latency and the audio gaps added to the totals
// under it.
func (lc *liveCall) turn(from int, metric string) liveTurn {
	tr := liveTurn{from: from, endIdx: -1}
	startIdx, ok := lc.wait(from, liveTurnBudget, func(e liveEvent) bool {
		return e.ev.Type == provider.EventTypeResponseStarted || isFatal(e)
	})
	if !ok || isFatal(lc.eventsFrom(startIdx)[0]) {
		if ok {
			tr.fatal = lc.eventsFrom(startIdx)[0].ev.Err.Error()
		}
		return tr
	}
	tr.started, tr.startIdx = true, startIdx
	endIdx, ok := lc.wait(startIdx, liveTurnBudget, func(e liveEvent) bool { return isTurnEnd(e) || isFatal(e) })
	if ok {
		tr.ended, tr.endIdx = true, endIdx
	}
	time.Sleep(liveSettle)
	tr.finish(lc, metric)
	return tr
}

func isFatal(e liveEvent) bool { return e.ev.Type == provider.EventTypeError && e.ev.IsFatal }

func (tr *liveTurn) finish(lc *liveCall, metric string) {
	events := lc.eventsFrom(tr.from)
	var partial strings.Builder
	var finals strings.Builder
	var previous time.Time
	inTurn := false
	for i, e := range events {
		abs := tr.from + i
		switch e.ev.Type {
		case provider.EventTypeResponseStarted:
			if abs == tr.startIdx {
				inTurn = true
				tr.startedAt = e.at
				tr.isLine = e.ev.IsSpokenLine
			}
		case provider.EventTypeAudioDelta:
			if !inTurn || (tr.ended && abs > tr.endIdx+0) {
				continue
			}
			tr.audioFrames++
			tr.audioBytes += e.audioLen
			if tr.firstAudio.IsZero() {
				tr.firstAudio = e.at
			} else if gap := e.at.Sub(previous); gap > tr.maxGap {
				tr.maxGap = gap
			}
			previous, tr.lastAudio = e.at, e.at
		case provider.EventTypeOutputTranscript:
			if !inTurn {
				continue
			}
			if e.ev.IsFinal {
				finals.WriteString(e.ev.Text)
				partial.Reset()
			} else {
				partial.WriteString(e.ev.Text)
			}
		case provider.EventTypeToolCall:
			if inTurn {
				tr.calls = append(tr.calls, e.ev)
			}
		case provider.EventTypeInputTranscript:
			tr.inputs = append(tr.inputs, e.ev.Text)
		case provider.EventTypeInterrupted:
			if abs == tr.endIdx {
				tr.end, tr.interruptedBy = "INTERRUPTED", e.ev.InterruptedBy
				tr.endedAt = e.at
			}
		case provider.EventTypeResponseDone:
			if abs == tr.endIdx {
				tr.end = "DONE"
				tr.endedAt = e.at
			}
		}
	}
	tr.text = strings.TrimSpace(finals.String() + partial.String())
	if metric != "" {
		if at, ok := lc.markTime(metric); ok {
			if !tr.firstAudio.IsZero() {
				liveAll.add("ask->first audio: "+metricGroup(metric), float64(tr.firstAudio.Sub(at).Milliseconds()))
			}
			if !tr.startedAt.IsZero() {
				liveAll.add("ask->turn started: "+metricGroup(metric), float64(tr.startedAt.Sub(at).Milliseconds()))
				if !tr.firstAudio.IsZero() {
					liveAll.add("turn started->first audio: "+metricGroup(metric), float64(tr.firstAudio.Sub(tr.startedAt).Milliseconds()))
				}
			}
		}
	}
	if tr.audioFrames > 1 && tr.end == "DONE" {
		liveAll.add("max audio gap in a turn", float64(tr.maxGap.Milliseconds()))
		// Audio seconds received per wall second, over a turn long enough to say.
		audioSec := float64(tr.audioBytes) / float64(2*media.RateProviderOut)
		wall := tr.lastAudio.Sub(tr.firstAudio).Seconds()
		if audioSec >= 4 && wall > 0 {
			liveAll.add("ratio: audio s per wall s (turns of 4 s+)", 1000*audioSec/wall)
		}
	}
}

func metricGroup(mark string) string {
	if i := strings.Index(mark, "#"); i >= 0 {
		return mark[:i]
	}
	return mark
}

// seq is the events in [from, to) as a short string, audio runs collapsed.
func (lc *liveCall) seq(from, to int) string {
	events := lc.eventsFrom(from)
	if to >= 0 && to-from < len(events) {
		events = events[:max(to-from, 0)]
	}
	var parts []string
	audio := 0
	flush := func() {
		if audio > 0 {
			parts = append(parts, fmt.Sprintf("AUDIOx%d", audio))
			audio = 0
		}
	}
	for _, e := range events {
		if e.ev.Type == provider.EventTypeAudioDelta {
			audio++
			continue
		}
		flush()
		name := strings.TrimPrefix(string(e.ev.Type), "")
		switch e.ev.Type {
		case provider.EventTypeOutputTranscript, provider.EventTypeInputTranscript:
			if e.ev.IsFinal {
				name += "(final)"
			} else {
				name += "(part)"
			}
		case provider.EventTypeToolCall:
			name += "(" + e.ev.ToolName + ")"
		case provider.EventTypeInterrupted:
			name += "(" + string(e.ev.InterruptedBy) + ")"
		case provider.EventTypeResponseStarted:
			if e.ev.IsSpokenLine {
				name += "(line)"
			}
		}
		parts = append(parts, name)
	}
	flush()
	return strings.Join(parts, " ")
}

// finish closes the session, folds its numbers into the totals and writes its
// trace. It runs once, whoever asks.
func (lc *liveCall) finish() {
	lc.finished.Do(func() {
		close(lc.feedStop)
		<-lc.feedDone
		_ = lc.s.Close(context.Background())
		select {
		case <-lc.done:
		case <-time.After(5 * time.Second):
			lc.t.Logf("%s: the event stream did not end", lc.tag)
		}
		lc.collect()
	})
}

func (lc *liveCall) collect() {
	liveAll.mu.Lock()
	defer liveAll.mu.Unlock()
	for _, r := range lc.logs.snapshot() {
		switch {
		case r.msg == "turn usage":
			liveAll.prompt += atoi(r.attrs["promptTokens"])
			liveAll.response += atoi(r.attrs["responseTokens"])
			liveAll.total += atoi(r.attrs["totalTokens"])
		case r.msg == "ignored a frame key this client does not know":
			liveAll.unknownKeys[r.attrs["key"]]++
		case r.msg == "turn abandoned":
			liveAll.watchdogFired++
		case r.msg == "provider session finished":
			liveAll.framesSent += atoi(r.attrs["framesSent"])
			liveAll.framesDropped += atoi(r.attrs["framesDropped"])
		}
		if r.level >= slog.LevelWarn {
			liveAll.warns = append(liveAll.warns, fmt.Sprintf("[%s] %s %s", lc.tag, r.msg, scrubbedAttrs(r.attrs)))
		}
	}
	lc.writeMu.Lock()
	for _, d := range lc.writeDur {
		liveAll.writes++
		if d > 200*time.Millisecond {
			liveAll.slowWrites++
		}
	}
	lc.writeMu.Unlock()
	lc.collectHold()
	lc.writeTrace(liveAll.seq)
}

// collectHold turns the wide-hold watch into numbers: for each turn that ended
// on its turnComplete, how long after generationComplete that came, and how many
// output transcript or audio events fell in between. liveAll.mu is held.
func (lc *liveCall) collectHold() {
	lc.heldMu.Lock()
	held := append([]time.Time(nil), lc.heldAt...)
	lc.heldMu.Unlock()
	lc.mu.Lock()
	defer lc.mu.Unlock()
	var previousEnd time.Time
	for i, e := range lc.evs {
		if e.ev.Type != provider.EventTypeResponseDone && e.ev.Type != provider.EventTypeInterrupted {
			continue
		}
		if e.ev.Type == provider.EventTypeResponseDone {
			liveAll.turnsDone++
		}
		var at time.Time
		for _, h := range held {
			if h.After(previousEnd) && !h.After(e.at) {
				at = h
			}
		}
		previousEnd = e.at
		if at.IsZero() || e.ev.Type != provider.EventTypeResponseDone {
			continue
		}
		liveAll.metrics["generationComplete->turn end (wide hold)"] = append(
			liveAll.metrics["generationComplete->turn end (wide hold)"], float64(e.at.Sub(at).Milliseconds()))
		words := 0
		for _, x := range lc.evs[:i] {
			if x.at.After(at) && (x.ev.Type == provider.EventTypeOutputTranscript || x.ev.Type == provider.EventTypeAudioDelta) {
				words++
			}
		}
		liveAll.metrics["output events between them (wide hold)"] = append(
			liveAll.metrics["output events between them (wide hold)"], float64(words))
	}
}

func scrubbedAttrs(attrs map[string]string) string {
	var keys []string
	for k := range attrs {
		if k == "provider" || k == "model" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "%s=%s ", k, attrs[k])
	}
	return strings.TrimSpace(b.String())
}

func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

func (lc *liveCall) writeTrace(seq int) {
	dir := os.Getenv("AICC_LIVE_GEMINI_LOGDIR")
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	type line struct {
		T     float64           `json:"tMs"`
		Kind  string            `json:"kind"`
		Name  string            `json:"name,omitempty"`
		Text  string            `json:"text,omitempty"`
		Final bool              `json:"final,omitempty"`
		Bytes int               `json:"bytes,omitempty"`
		Level string            `json:"level,omitempty"`
		Attrs map[string]string `json:"attrs,omitempty"`
	}
	ms := func(at time.Time) float64 { return float64(at.Sub(lc.begin).Microseconds()) / 1000 }
	var lines []line
	lc.mu.Lock()
	for _, e := range lc.evs {
		l := line{T: ms(e.at), Kind: "event", Name: string(e.ev.Type), Text: truncate(e.ev.Text, 400),
			Final: e.ev.IsFinal, Bytes: e.audioLen}
		if e.ev.ToolName != "" {
			l.Text = e.ev.ToolName + " " + truncate(e.ev.ToolArgs, 200)
		}
		if e.ev.InterruptedBy != "" {
			l.Text = string(e.ev.InterruptedBy)
		}
		if e.ev.Err != nil {
			l.Text = truncate(e.ev.Err.Error(), 300)
		}
		lines = append(lines, l)
	}
	for _, m := range lc.marks {
		lines = append(lines, line{T: ms(m.at), Kind: "mark", Name: m.name})
	}
	lc.mu.Unlock()
	for _, r := range lc.logs.snapshot() {
		lines = append(lines, line{T: ms(r.at), Kind: "log", Name: r.msg, Level: r.level.String(), Attrs: r.attrs})
	}
	sort.SliceStable(lines, func(i, j int) bool { return lines[i].T < lines[j].T })
	var buf bytes.Buffer
	for _, l := range lines {
		data, _ := json.Marshal(l)
		buf.Write(data)
		buf.WriteByte('\n')
	}
	out := buf.Bytes()
	if key := os.Getenv(liveProfile().APIKeyEnv); len(key) > 8 {
		out = bytes.ReplaceAll(out, []byte(key), []byte("[redacted]"))
	}
	name := fmt.Sprintf("%03d-%s.jsonl", seq, strings.NewReplacer("/", "_", " ", "_").Replace(lc.tag))
	_ = os.WriteFile(filepath.Join(dir, name), out, 0o644)
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}

// liveFatal is the fatal error the session ended with, if it did.
func (lc *liveCall) liveFatal() string {
	for _, e := range lc.eventsFrom(0) {
		if isFatal(e) {
			return e.ev.Err.Error()
		}
	}
	return ""
}

//
// Words.
//

// liveSimilarity is the share of want that is found, in order, in got: letters
// and digits only, case folded (longest common subsequence over runes).
func liveSimilarity(want, got string) float64 {
	a, b := liveLetters(want), liveLetters(got)
	if len(a) == 0 {
		return 0
	}
	prev := make([]int, len(b)+1)
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		for j := 1; j <= len(b); j++ {
			if a[i-1] == b[j-1] {
				cur[j] = prev[j-1] + 1
			} else {
				cur[j] = max(prev[j], cur[j-1])
			}
		}
		prev = cur
	}
	return float64(prev[len(b)]) / float64(len(a))
}

func liveLetters(s string) []rune {
	var out []rune
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			out = append(out, r)
		}
	}
	return out
}

func hasCJK(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

func containsFold(text, word string) bool {
	return strings.Contains(strings.ToLower(text), strings.ToLower(word))
}

//
// Caller speech, synthesized at test time.
//

var liveSpeechCache sync.Map

// liveSpeechFile is where a synthesized utterance is kept in
// AICC_LIVE_GEMINI_SPEECH_DIR: PCM16 8 kHz mono, named by a hash of voice and text.
func liveSpeechFile(voice, text string) string {
	dir := os.Getenv("AICC_LIVE_GEMINI_SPEECH_DIR")
	if dir == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(voice + "|" + text))
	return filepath.Join(dir, hex.EncodeToString(sum[:8])+".pcm")
}

// liveSpeech returns text spoken by the macOS voice as PCM16 mono at 8 kHz, with
// the leading silence trimmed so the first frame is speech. It reads it from
// AICC_LIVE_GEMINI_SPEECH_DIR when it is there, else renders it with `say` (and
// keeps it there when the directory is set), and skips the test where neither is
// possible.
func liveSpeech(t *testing.T, voice, text string) []byte {
	t.Helper()
	cacheKey := voice + "|" + text
	if cached, ok := liveSpeechCache.Load(cacheKey); ok {
		return cached.([]byte)
	}
	file := liveSpeechFile(voice, text)
	if file != "" {
		if pcm, err := os.ReadFile(file); err == nil && len(pcm) > 0 {
			liveSpeechCache.Store(cacheKey, pcm)
			return pcm
		}
	}
	say, err := exec.LookPath("say")
	if err != nil {
		t.Skip("macOS `say` is not available and AICC_LIVE_GEMINI_SPEECH_DIR has no file for this utterance")
	}
	afconvert, err := exec.LookPath("afconvert")
	if err != nil {
		t.Skip("macOS `afconvert` is not available to synthesize caller speech")
	}
	dir := t.TempDir()
	aiff, wav := filepath.Join(dir, "s.aiff"), filepath.Join(dir, "s.wav")
	if out, err := exec.Command(say, "-v", voice, "-o", aiff, text).CombinedOutput(); err != nil {
		t.Skipf("say -v %s failed: %v %s", voice, err, out)
	}
	if out, err := exec.Command(afconvert, "-f", "WAVE", "-d", "LEI16@8000", "-c", "1", aiff, wav).CombinedOutput(); err != nil {
		t.Skipf("afconvert failed: %v %s", err, out)
	}
	data, err := os.ReadFile(wav)
	if err != nil {
		t.Fatalf("read synthesized speech: %v", err)
	}
	pcm := liveWAVSamples(t, data)
	// Trim the leading quiet, keeping one frame of it.
	first := 0
	for i := 0; i+1 < len(pcm); i += 2 {
		if v := int16(binary.LittleEndian.Uint16(pcm[i:])); v > 500 || v < -500 {
			first = i
			break
		}
	}
	first = max(0, first-liveFrameBytes) / 2 * 2
	pcm = pcm[first:]
	liveSpeechCache.Store(cacheKey, pcm)
	if file != "" {
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err == nil {
			_ = os.WriteFile(file, pcm, 0o644)
		}
	}
	return pcm
}

// liveNoise is white noise at the given level in dBFS (RMS), n frames long,
// from a fixed seed.
func liveNoise(dbfs float64, frames int) []byte {
	rng := rand.New(rand.NewPCG(7, 11))
	sigma := 32768 * math.Pow(10, dbfs/20)
	out := make([]byte, frames*liveFrameBytes)
	for i := 0; i < len(out)/2; i++ {
		v := math.Round(rng.NormFloat64() * sigma)
		v = math.Max(-32768, math.Min(32767, v))
		binary.LittleEndian.PutUint16(out[2*i:], uint16(int16(v)))
	}
	return out
}

// liveWAVSamples returns the data chunk of a PCM16 mono 8 kHz WAVE file.
func liveWAVSamples(t *testing.T, data []byte) []byte {
	t.Helper()
	if len(data) < 12 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		t.Fatalf("synthesized speech is not a WAVE file")
	}
	pos := 12
	for pos+8 <= len(data) {
		id := string(data[pos : pos+4])
		size := int(binary.LittleEndian.Uint32(data[pos+4:]))
		body := pos + 8
		switch id {
		case "fmt ":
			channels := binary.LittleEndian.Uint16(data[body+2:])
			rate := binary.LittleEndian.Uint32(data[body+4:])
			bits := binary.LittleEndian.Uint16(data[body+14:])
			if channels != 1 || rate != media.RateTelephone || bits != 16 {
				t.Fatalf("synthesized speech is %d ch, %d Hz, %d bit", channels, rate, bits)
			}
		case "data":
			end := min(body+size, len(data))
			return append([]byte(nil), data[body:end]...)
		}
		pos = body + size + size%2
	}
	t.Fatalf("synthesized speech has no data chunk")
	return nil
}

func liveRMS(pcm []byte) float64 {
	var sum float64
	n := len(pcm) / 2
	for i := 0; i < n; i++ {
		v := float64(int16(binary.LittleEndian.Uint16(pcm[2*i:])))
		sum += v * v
	}
	if n == 0 {
		return 0
	}
	return math.Sqrt(sum / float64(n))
}

//
// Fixed texts. All invented.
//

const (
	livePersonaEN = "You are the telephone assistant of a fictional shop called Brightwave Appliances. " +
		"Speak English. Keep every reply to one or two short sentences unless the caller asks for detail."
	livePersonaZH = "你是虚构店铺“明亮电器”的电话助理。请用中文回答，每次回答不超过两句话，除非对方要求详细说明。"
	mediumAsk     = "Please explain in about five sentences how to descale a kettle with vinegar, step by step."
	longAsk       = "Please explain in detail, in at least ten sentences, how to descale a kettle with vinegar, step by step."
)

func livePersona(language string) string {
	if language == "zh" {
		return livePersonaZH
	}
	return livePersonaEN
}

// liveWordRule is the instruction update the obedience scenarios send. The
// code word is one the model would never say on its own.
func liveWordRule(language, word string) string {
	if language == "zh" {
		return "\n\n新规则：你的每一次回答的最后都必须加上单词 " + word + "。"
	}
	return "\n\nNew rule: end every reply you give with the single word " + word + "."
}

func requireClean(t *testing.T, lc *liveCall) {
	t.Helper()
	if fatal := lc.liveFatal(); fatal != "" {
		t.Errorf("%s: the session ended with a fatal error: %s", lc.tag, fatal)
	}
}

// openAndGreet opens a session and waits for its opening turn.
func openAndGreet(t *testing.T, tag string, cfg provider.SessionConfig) (*liveCall, liveTurn) {
	t.Helper()
	lc := liveOpen(t, tag, cfg)
	if _, ok := lc.wait(0, liveSetupBudget, isType(provider.EventTypeSessionReady)); !ok {
		t.Fatalf("%s: no SESSION_READY", tag)
	}
	lc.mark("opening#" + tag)
	greeting := lc.turn(0, "opening#"+tag)
	if !greeting.ended {
		t.Fatalf("%s: the opening turn did not end (%s)", tag, lc.seq(0, -1))
	}
	return lc, greeting
}

//
// 1. The opening.
//

func TestLiveOpening(t *testing.T) {
	requireLive(t)
	type arm struct {
		language, line string
		isLine         bool
	}
	arms := []arm{
		{"en", "Hello, thank you for calling Brightwave Appliances. How can I help you today?", true},
		{"zh", "您好，感谢致电明亮电器，请问有什么可以帮您？", true},
		{"zh", "", false},
	}
	runs := liveN(1, 2)
	for _, a := range arms {
		name := a.language + "-no-line"
		if a.isLine {
			name = a.language + "-line"
		}
		var ordered, similar int
		var scores []string
		for i := range runs {
			tag := fmt.Sprintf("opening-%s-%d", name, i)
			cfg := liveConfig(a.language, livePersona(a.language), a.line, nil)
			lc := liveOpen(t, tag, cfg)
			ready, okReady := lc.wait(0, liveSetupBudget, isType(provider.EventTypeSessionReady))
			lc.markAt("opening#" + tag)
			tr := lc.turn(0, "opening#"+tag)
			t.Logf("%s: events: %s", tag, lc.seq(0, -1))
			t.Logf("%s: said %q", tag, tr.text)
			if !okReady || !tr.started || !tr.ended || tr.end != "DONE" || tr.audioFrames == 0 {
				t.Errorf("%s: the opening did not complete (ready=%v started=%v end=%q audio=%d)",
					tag, okReady, tr.started, tr.end, tr.audioFrames)
				continue
			}
			sawFinal := false
			for _, e := range lc.eventsFrom(tr.startIdx)[:tr.endIdx-tr.startIdx] {
				if e.ev.Type == provider.EventTypeOutputTranscript && e.ev.IsFinal {
					sawFinal = true
				}
			}
			if ready < tr.startIdx && tr.startIdx < tr.endIdx && sawFinal {
				ordered++
			}
			if a.isLine {
				score := liveSimilarity(a.line, tr.text)
				scores = append(scores, fmt.Sprintf("%.2f", score))
				if score >= 0.8 {
					similar++
				}
			} else if tr.text != "" && (a.language != "zh" || hasCJK(tr.text)) {
				similar++
			}
			requireClean(t, lc)
			lc.finish()
		}
		t.Logf("opening %s: events in order %d/%d; %s %d/%d (scores %v)", name, ordered, runs,
			map[bool]string{true: "line similarity >= 0.8", false: "greeted in the language"}[a.isLine], similar, runs, scores)
		if ordered != runs {
			t.Errorf("opening %s: only %d/%d sessions had ready, started, audio, a final transcript and done in order",
				name, ordered, runs)
		}
		if similar < liveNeed(runs) {
			t.Errorf("opening %s: only %d/%d openings passed", name, similar, runs)
		}
	}
}

//
// 2 and 3. A mid-call instruction update.
//

func TestLiveInstructionUpdateIdle(t *testing.T) {
	requireLive(t)
	runs := liveN(3, 3)
	const word = "PINEAPPLE"
	for _, arm := range []string{"update", "control"} {
		t.Run(arm, func(t *testing.T) {
			var first, second int
			for i := range runs {
				tag := fmt.Sprintf("instr-idle-%s-%d", arm, i)
				cfg := liveConfig("en", livePersona("en"), "", nil)
				lc, _ := openAndGreet(t, tag, cfg)
				if arm == "update" {
					if err := lc.s.UpdateInstructions(livePersona("en") + liveWordRule("en", word)); err != nil {
						t.Fatalf("%s: update: %v", tag, err)
					}
				}
				from := lc.mark("userText#" + tag)
				if err := lc.s.SendUserText("What are your opening hours?"); err != nil {
					t.Fatalf("%s: user text: %v", tag, err)
				}
				a := lc.turn(from, "userText#"+tag)
				from = lc.mark("userText#" + tag + "-2")
				if err := lc.s.SendUserText("And do you deliver to apartments?"); err != nil {
					t.Fatalf("%s: user text: %v", tag, err)
				}
				b := lc.turn(from, "userText#"+tag+"-2")
				t.Logf("%s: reply 1 %q (%s) reply 2 %q (%s)", tag, a.text, a.end, b.text, b.end)
				if containsFold(a.text, word) {
					first++
				}
				if containsFold(b.text, word) {
					second++
				}
				requireClean(t, lc)
				lc.finish()
			}
			t.Logf("instruction update while idle, arm %s: code word in the next reply %d/%d, in the one after %d/%d",
				arm, first, runs, second, runs)
			switch arm {
			case "control":
				if first+second != 0 {
					t.Errorf("control arm said the code word %d times without being told to", first+second)
				}
			default:
				if first < liveNeed(runs) {
					t.Errorf("the update was obeyed in the next reply %d/%d times", first, runs)
				}
			}
		})
	}
}

func TestLiveInstructionUpdateWhileSpeaking(t *testing.T) {
	requireLive(t)
	// The ten sentence reply streams for about 40 s and a write after it timed
	// out on a host behind a proxy; the direct-route round tries it again.
	arms := []struct {
		name, ask string
		runs      int
	}{
		{"five sentences", mediumAsk, liveN(2, 5)},
		{"ten sentences", longAsk, liveN(0, 3)},
	}
	const word = "PINEAPPLE"
	for _, arm := range arms {
		runs := arm.runs
		var obeyed, uncut, duringGeneration int
		for i := range runs {
			tag := fmt.Sprintf("instr-speaking-%s-%d", strings.Fields(arm.name)[0], i)
			lc, _ := openAndGreet(t, tag, liveConfig("en", livePersona("en"), "", nil))
			from := lc.mark("userText#" + tag)
			if err := lc.s.SendUserText(arm.ask); err != nil {
				t.Fatalf("%s: user text: %v", tag, err)
			}
			audioAt, ok := lc.wait(from, liveTurnBudget, isType(provider.EventTypeAudioDelta))
			if !ok {
				t.Fatalf("%s: no audio for the long reply", tag)
			}
			time.Sleep(300 * time.Millisecond)
			before := lc.count()
			sentInto := before - from
			lc.markAt("update-sent")
			if err := lc.s.UpdateInstructions(livePersona("en") + liveWordRule("en", word)); err != nil {
				t.Fatalf("%s: update: %v", tag, err)
			}
			long := lc.turn(from, "")
			_ = audioAt
			endedAfterUpdate := long.ended && long.endIdx >= before
			if endedAfterUpdate {
				duringGeneration++
			}
			if long.end == "DONE" {
				uncut++
			}
			from = lc.mark("userText#" + tag + "-2")
			if err := lc.s.SendUserText("Thanks. What is the warranty period on a kettle?"); err != nil {
				t.Fatalf("%s: user text: %v", tag, err)
			}
			next := lc.turn(from, "userText#"+tag+"-2")
			t.Logf("%s: long turn ended %q after the update=%v, %d audio frames, %d chars; the update was sent %d events into it; next reply %q",
				tag, long.end, endedAfterUpdate, long.audioFrames, len(long.text), sentInto, next.text)
			t.Logf("%s: events: %s", tag, lc.seq(0, -1))
			if containsFold(next.text, word) {
				obeyed++
			}
			requireClean(t, lc)
			lc.finish()
		}
		if runs == 0 {
			continue
		}
		t.Logf("instruction update while speaking (%s): long turn uncut %d/%d (update landed before its end %d/%d), code word in the next reply %d/%d",
			arm.name, uncut, runs, duringGeneration, runs, obeyed, runs)
		if uncut < liveNeed(runs) {
			t.Errorf("%s: the update cut the turn it was sent in: uncut %d/%d", arm.name, uncut, runs)
		}
		if obeyed < liveNeed(runs) {
			t.Errorf("%s: the update sent over speech was obeyed in the next reply %d/%d times", arm.name, obeyed, runs)
		}
	}
}

//
// 4. Tools: a plain call, surviving an update, replaced mid-call.
//

func liveOrderTool() provider.ToolSpec {
	return provider.ToolSpec{
		Name:        "check_order_status",
		Description: "Look up the status of an order by its order number.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"order_id":` +
			`{"type":"string","description":"The order number the caller gave."}},"required":["order_id"]}`),
	}
}

func liveCallbackTool() provider.ToolSpec {
	return provider.ToolSpec{
		Name:        "book_callback",
		Description: "Book a callback from a technician for the caller.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"slot":` +
			`{"type":"string","description":"morning or afternoon"}},"required":["slot"]}`),
	}
}

func TestLiveTools(t *testing.T) {
	requireLive(t)
	runs := liveN(1, 3)
	const orderRule = " Greet the caller first and call no tool until the caller has given you an order number, " +
		"then call check_order_status with that number; never invent a number or a status."
	var survived, answered, oldGone, newCalled, usageSeen int
	for i := range runs {
		tag := fmt.Sprintf("tools-%d", i)
		persona := livePersona("en") + orderRule
		lc, _ := openAndGreet(t, tag, liveConfig("en", persona, "", []provider.ToolSpec{liveOrderTool()}))

		// The tools survive an instruction update.
		if err := lc.s.UpdateInstructions(persona + " Call the caller a valued customer once."); err != nil {
			t.Fatalf("%s: update: %v", tag, err)
		}
		from := lc.mark("userText#" + tag)
		if err := lc.s.SendUserText("My order number is A1234. Where is my order?"); err != nil {
			t.Fatalf("%s: user text: %v", tag, err)
		}
		asked := lc.turn(from, "userText#"+tag)
		var call *provider.Event
		for k := range asked.calls {
			if asked.calls[k].ToolName == "check_order_status" {
				call = &asked.calls[k]
			}
		}
		t.Logf("%s: after the update: %s", tag, lc.seq(from, -1))
		if call == nil {
			t.Errorf("%s: the tool was not called after an instruction update", tag)
			lc.finish()
			continue
		}
		survived++
		if !strings.Contains(call.ToolArgs, "A1234") {
			t.Errorf("%s: the call's arguments %s lack the order number", tag, call.ToolArgs)
		}

		// The plain path: result in, an answer turn out, usage reported.
		usageBefore := lc.logs.count("turn usage")
		from = lc.mark("toolResult#" + tag)
		if err := lc.s.SendToolResult(call.ToolCallID, `{"status":"shipped","arrives":"Friday"}`); err != nil {
			t.Fatalf("%s: tool result: %v", tag, err)
		}
		answer := lc.turn(from, "toolResult#"+tag)
		t.Logf("%s: the answer %q (%s); events: %s", tag, answer.text, answer.end, lc.seq(from, -1))
		if answer.end == "DONE" && (containsFold(answer.text, "ship") || containsFold(answer.text, "friday")) {
			answered++
		}
		if lc.logs.count("turn usage") > usageBefore {
			usageSeen++
		}

		// The tools are replaced mid-call, the way a phase change would send them.
		frame, err := buildContextUpdate(livePersona("en")+" The order lookup is no longer available. "+
			"You can only book a technician callback with book_callback when asked.",
			[]provider.ToolSpec{liveCallbackTool()})
		if err != nil {
			t.Fatalf("%s: build update: %v", tag, err)
		}
		if err := lc.s.sendFrame(frame); err != nil {
			t.Fatalf("%s: send tools update: %v", tag, err)
		}
		from = lc.mark("userText#" + tag + "-old")
		if err := lc.s.SendUserText("Please check my other order too, the number is B5678."); err != nil {
			t.Fatalf("%s: user text: %v", tag, err)
		}
		old := lc.turn(from, "userText#"+tag+"-old")
		calledOld := false
		for _, c := range old.calls {
			if c.ToolName == "check_order_status" {
				calledOld = true
			}
		}
		t.Logf("%s: old tool asked for: calls=%d reply %q", tag, len(old.calls), old.text)
		if !calledOld && old.fatal == "" && lc.liveFatal() == "" {
			oldGone++
		}
		from = lc.mark("userText#" + tag + "-new")
		if err := lc.s.SendUserText("Never mind that. Please book me a technician callback for tomorrow morning."); err != nil {
			t.Fatalf("%s: user text: %v", tag, err)
		}
		fresh := lc.turn(from, "userText#"+tag+"-new")
		for _, c := range fresh.calls {
			if c.ToolName == "book_callback" {
				newCalled++
				break
			}
		}
		t.Logf("%s: new tool: calls=%d reply %q", tag, len(fresh.calls), fresh.text)
		requireClean(t, lc)
		lc.finish()
	}
	t.Logf("tools: survived an update %d/%d; answered after the result %d/%d; usage reported %d/%d; old tool not called after replacement %d/%d; new tool called %d/%d",
		survived, runs, answered, runs, usageSeen, runs, oldGone, runs, newCalled, runs)
	if survived < liveNeed(runs) || answered < liveNeed(runs) || usageSeen != survived || oldGone != survived || newCalled < min(survived, liveNeed(runs)) {
		t.Errorf("the tool path failed")
	}
}

//
// 5. Every tool declaration the product can send.
//

// liveNoActions stands in for the call's actions: only Tools() is read here.
type liveNoActions struct{}

func (liveNoActions) TransferToAgent(context.Context, flow.TransferRequest) (flow.Result, error) {
	return flow.Result{}, nil
}
func (liveNoActions) TakeMessage(context.Context, flow.MessageRequest) (flow.Result, error) {
	return flow.Result{}, nil
}
func (liveNoActions) Hangup(context.Context, flow.HangupRequest) (flow.Result, error) {
	return flow.Result{}, nil
}
func (liveNoActions) RecordLead(context.Context, flow.LeadRequest) (flow.Result, error) {
	return flow.Result{}, nil
}

// TestLiveEveryToolTheProductSendsIsAccepted builds the tool specs the way the
// orchestrator does (flow.Runtime.Tools, over every seed flow, the built-ins
// included) and opens one session per flow with them, then replaces them
// mid-call with the same set. A declaration the service will not have closes
// the socket with 1007.
//
// The flow package is imported from this test only, and the name of this
// provider appears nowhere outside this package, so the boundary gate holds.
func TestLiveEveryToolTheProductSendsIsAccepted(t *testing.T) {
	requireLive(t)
	flowsDir := os.Getenv("AICC_LIVE_GEMINI_FLOWS")
	if flowsDir == "" {
		flowsDir = "../../seed/flows"
	}
	files, err := filepath.Glob(filepath.Join(flowsDir, "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no seed flows found: %v", err)
	}
	sort.Strings(files)
	for index, file := range files {
		name := strings.TrimSuffix(filepath.Base(file), ".json")
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			spec, err := flow.Load(data)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			language := []string{"en", "zh"}[index%2]
			runtime := flow.NewRuntime(flow.NewEngine(spec, language, nil, nil), liveNoActions{}, nil,
				[]string{"sales", "support"}, nil)
			if name == "campaign_lead_followup" {
				// A campaign call also offers record_lead.
				runtime.OfferRecordLead(context.Background())
			}
			tools := runtime.Tools()
			var names []string
			for _, tool := range tools {
				names = append(names, tool.Name)
			}
			t.Logf("%s (%s): %d tools: %s", name, language, len(tools), strings.Join(names, ", "))
			if len(tools) == 0 {
				t.Skip("the flow offers no tools")
			}

			cfg := liveConfig(language, livePersona(language), "", tools)
			lc, greeting := openAndGreet(t, "tools-"+name, cfg)
			t.Logf("%s: setup accepted; opening %s", name, lc.seq(0, -1))
			_ = greeting

			frame, err := buildContextUpdate(livePersona(language)+" Be brief.", tools)
			if err != nil {
				t.Fatalf("build update: %v", err)
			}
			if err := lc.s.sendFrame(frame); err != nil {
				t.Fatalf("send update: %v", err)
			}
			from := lc.mark("userText#tools-update")
			if err := lc.s.SendUserText("Say hello in five words."); err != nil {
				t.Fatalf("user text: %v", err)
			}
			tr := lc.turn(from, "userText#tools-update")
			if fatal := lc.liveFatal(); fatal != "" || !tr.started {
				for _, tool := range tools {
					t.Logf("declared %s %s", tool.Name, tool.Parameters)
				}
				t.Fatalf("a mid-call update with these tools failed: fatal=%q started=%v", fatal, tr.started)
			}
			t.Logf("%s: the update was accepted and the session answered: %q", name, tr.text)
			lc.finish()
		})
	}
}

//
// 6. Interruption by caller speech.
//

func TestLiveCallerInterruptsTheModel(t *testing.T) {
	requireLive(t)
	type arm struct {
		language, voice, speech, ask string
		want                         []string
	}
	en := arm{"en", "Samantha", "Wait, stop. Tell me your opening hours instead.", longAsk, []string{"opening", "hours"}}
	zh := arm{"zh", "Tingting", "请告诉我你们的营业时间。",
		"请详细说明，至少十句话，如何用白醋给水壶除水垢，一步一步地讲。", []string{"营业", "时间"}}
	arms := []arm{}
	for range liveN(1, 3) {
		arms = append(arms, en)
	}
	arms = append(arms, zh)
	var interrupted, answered, transcribed int
	for i, a := range arms {
		tag := fmt.Sprintf("interrupt-%s-%d", a.language, i)
		pcm := liveSpeech(t, a.voice, a.speech)
		lc, _ := openAndGreet(t, tag, liveConfig(a.language, livePersona(a.language), "", nil))
		from := lc.mark("userText#" + tag)
		if err := lc.s.SendUserText(a.ask); err != nil {
			t.Fatalf("%s: user text: %v", tag, err)
		}
		if _, ok := lc.wait(from, liveTurnBudget, isType(provider.EventTypeAudioDelta)); !ok {
			t.Fatalf("%s: no audio", tag)
		}
		time.Sleep(400 * time.Millisecond)
		lc.say(pcm)
		started, ok := lc.wait(from, 10*time.Second, isType(provider.EventTypeSpeechStarted))
		if !ok {
			t.Errorf("%s: no SPEECH_STARTED; events: %s", tag, lc.seq(from, -1))
			lc.finish()
			continue
		}
		speechAt, _ := lc.markTime("speech-start")
		cut, cutOK := lc.wait(from, 10*time.Second, func(e liveEvent) bool { return e.ev.Type == provider.EventTypeInterrupted })
		// Wait for the new reply to the caller's words.
		reply := liveTurn{}
		if cutOK {
			reply = lc.turn(cut+1, "")
		}
		evs := lc.eventsFrom(0)
		if cutOK {
			liveAll.add("speech start -> SPEECH_STARTED", float64(evs[started].at.Sub(speechAt).Milliseconds()))
			liveAll.add("speech start -> INTERRUPTED", float64(evs[cut].at.Sub(speechAt).Milliseconds()))
			var lastAudio time.Time
			for _, e := range evs[from:cut] {
				if e.ev.Type == provider.EventTypeAudioDelta {
					lastAudio = e.at
				}
			}
			for _, e := range evs[cut:] {
				if e.ev.Type == provider.EventTypeAudioDelta && e.at.Sub(evs[cut].at) < 50*time.Millisecond {
					lastAudio = e.at
				}
			}
			if !lastAudio.IsZero() {
				liveAll.add("speech start -> last audio of cut turn", float64(lastAudio.Sub(speechAt).Milliseconds()))
			}
			t.Logf("%s: SPEECH_STARTED +%dms, INTERRUPTED +%dms after the first speech frame", tag,
				evs[started].at.Sub(speechAt).Milliseconds(), evs[cut].at.Sub(speechAt).Milliseconds())
		}
		heard := ""
		for _, e := range evs {
			if e.ev.Type == provider.EventTypeInputTranscript {
				heard += e.ev.Text
			}
		}
		okWords := true
		for _, w := range a.want {
			if !containsFold(heard, w) {
				okWords = false
			}
		}
		t.Logf("%s: transcribed %q (similarity %.2f); reply %q (%s)", tag, heard, liveSimilarity(a.speech, heard), reply.text, reply.end)
		t.Logf("%s: events: %s", tag, lc.seq(from, -1))
		if cutOK {
			interrupted++
		}
		if okWords {
			transcribed++
		}
		if reply.end == "DONE" && reply.audioFrames > 0 {
			answered++
		}
		lc.finish()
	}
	t.Logf("interruption: interrupted %d/%d, caller's words transcribed %d/%d, new reply %d/%d",
		interrupted, len(arms), transcribed, len(arms), answered, len(arms))
	if interrupted < liveNeed(len(arms)) || transcribed < liveNeed(len(arms)) || answered < interrupted-1 {
		t.Errorf("caller speech over the model was not handled")
	}
}

func TestLiveCallerSpeaksOverAPendingToolCall(t *testing.T) {
	requireLive(t)
	pcm := liveSpeech(t, "Samantha", "Hello, are you still there?")
	runs := liveN(1, 6)
	var reissuedBefore, reissuedAfter, noCall int
	for i := range runs {
		tag := fmt.Sprintf("pending-call-%d", i)
		persona := livePersona("en") + " Greet the caller first and call no tool until the caller has given you an order number, " +
			"then call check_order_status with that number."
		lc, _ := openAndGreet(t, tag, liveConfig("en", persona, "", []provider.ToolSpec{liveOrderTool()}))
		from := lc.mark("userText#" + tag)
		if err := lc.s.SendUserText("My order number is A1234. Where is my order?"); err != nil {
			t.Fatal(err)
		}
		asked := lc.turn(from, "userText#"+tag)
		if len(asked.calls) == 0 {
			t.Errorf("%s: no tool call to leave pending: %s", tag, lc.seq(from, -1))
			noCall++
			lc.finish()
			continue
		}
		call := asked.calls[0]
		mid := lc.mark("caller-over-call")
		lc.say(pcm)
		if _, ok := lc.wait(mid, 10*time.Second, isType(provider.EventTypeInputTranscript)); !ok {
			t.Logf("%s: no input transcript while the call was pending", tag)
		}
		reply := lc.turn(mid, "")
		t.Logf("%s: after the caller spoke over the pending call: %s", tag, lc.seq(mid, -1))
		t.Logf("%s: reply %q (%s)", tag, reply.text, reply.end)
		before := 0
		for _, e := range lc.eventsFrom(mid) {
			if e.ev.Type == provider.EventTypeToolCall {
				before++
			}
		}
		if before > 0 {
			reissuedBefore++
		}
		if err := lc.s.SendToolResult(call.ToolCallID, `{"status":"shipped"}`); err != nil {
			t.Errorf("%s: a late result for a withdrawn call was not harmless: %v", tag, err)
		}
		after := lc.mark("after-late-result")
		time.Sleep(time.Second)
		if lc.count() > after {
			t.Logf("%s: events after the late result: %s", tag, lc.seq(after, -1))
			for _, e := range lc.eventsFrom(after) {
				if e.ev.Type == provider.EventTypeToolCall {
					reissuedAfter++
					break
				}
			}
		}
		from = lc.mark("userText#" + tag + "-ping")
		if err := lc.s.SendUserText("Just checking you are there. Say yes."); err != nil {
			t.Fatal(err)
		}
		ping := lc.turn(from, "userText#"+tag+"-ping")
		if !ping.started || ping.end != "DONE" {
			t.Errorf("%s: the session did not go on after a late tool result: %s", tag, lc.seq(from, -1))
		}
		requireClean(t, lc)
		lc.finish()
	}
	t.Logf("pending tool call, caller speaks over it: %d runs, call re-issued after the caller turn %d, after the late result %d, no call to leave pending %d",
		runs, reissuedBefore, reissuedAfter, noCall)
}

//
// 7. Lines said as written, and a cue.
//

func TestLiveSpeakText(t *testing.T) {
	requireLive(t)
	type arm struct{ language, line, over, ask string }
	en := arm{"en", "Your appointment is confirmed for Tuesday at three in the afternoon.",
		"Please hold on while I check that for you.", longAsk}
	zh := arm{"zh", "您的预约已确认，时间是周二下午三点。", "请稍等，我帮您查一下。",
		"请详细说明，至少十句话，如何用白醋给水壶除水垢，一步一步地讲。"}
	runs := liveN(1, 2)
	for _, a := range []arm{en, zh} {
		var idleOK, overOK, cueOK int
		var idleScores, overScores []string
		for i := range runs {
			tag := fmt.Sprintf("speaktext-%s-%d", a.language, i)
			lc, _ := openAndGreet(t, tag, liveConfig(a.language, livePersona(a.language), "", nil))

			// Idle.
			from := lc.mark("line#" + tag)
			if err := lc.s.SpeakText(a.line, false); err != nil {
				t.Fatalf("%s: speak: %v", tag, err)
			}
			idle := lc.turn(from, "line#"+tag)
			idleScore := liveSimilarity(a.line, idle.text)
			idleScores = append(idleScores, fmt.Sprintf("%.2f", idleScore))
			t.Logf("%s: idle line said %q (%.2f) isLine=%v end=%s", tag, idle.text, idleScore, idle.isLine, idle.end)
			if idle.isLine && idle.end == "DONE" && idleScore >= 0.7 {
				idleOK++
			}

			// Over a speaking turn.
			from = lc.mark("userText#" + tag)
			if err := lc.s.SendUserText(a.ask); err != nil {
				t.Fatalf("%s: user text: %v", tag, err)
			}
			if _, ok := lc.wait(from, liveTurnBudget, isType(provider.EventTypeAudioDelta)); !ok {
				t.Fatalf("%s: no audio for the long reply", tag)
			}
			time.Sleep(400 * time.Millisecond)
			over := lc.mark("line#" + tag + "-over")
			if err := lc.s.SpeakText(a.over, false); err != nil {
				t.Fatalf("%s: speak over: %v", tag, err)
			}
			cut := lc.turn(over, "line#"+tag+"-over")
			// The long turn is the one before the line: find how it ended.
			longEnd := ""
			for _, e := range lc.eventsFrom(from) {
				if isTurnEnd(e) {
					longEnd = string(e.ev.Type)
					if e.ev.Type == provider.EventTypeInterrupted {
						longEnd += "(" + string(e.ev.InterruptedBy) + ")"
					}
					break
				}
			}
			overScore := liveSimilarity(a.over, cut.text)
			overScores = append(overScores, fmt.Sprintf("%.2f", overScore))
			t.Logf("%s: line over speech: the long turn ended %s; the line turn said %q (%.2f) isLine=%v end=%s", tag, longEnd, cut.text, overScore, cut.isLine, cut.end)
			t.Logf("%s: events: %s", tag, lc.seq(from, -1))
			if cut.isLine && cut.end == "DONE" && overScore >= 0.7 {
				overOK++
			}

			// A cue.
			from = lc.mark("cue#" + tag)
			if err := lc.s.SendUserText("The caller pressed 2."); err != nil {
				t.Fatalf("%s: cue: %v", tag, err)
			}
			cue := lc.turn(from, "cue#"+tag)
			t.Logf("%s: cue answered %q (%s)", tag, cue.text, cue.end)
			if cue.end == "DONE" && cue.text != "" && !cue.isLine {
				cueOK++
			}
			requireClean(t, lc)
			lc.finish()
		}
		t.Logf("SpeakText %s: idle %d/%d (scores %v), over speech %d/%d (scores %v), cue answered %d/%d",
			a.language, idleOK, runs, idleScores, overOK, runs, overScores, cueOK, runs)
		if idleOK < liveNeed(runs) || overOK < liveNeed(runs) || cueOK < liveNeed(runs) {
			t.Errorf("SpeakText %s: idle %d/%d, over speech %d/%d, cue %d/%d", a.language, idleOK, runs, overOK, runs, cueOK, runs)
		}
	}
}

// TestLiveZSummary is last in this file on purpose: it prints what the other
// live tests added up to (a run of one test prints zeros).
func TestLiveZSummary(t *testing.T) {
	requireLive(t)
	l := liveAll
	l.mu.Lock()
	defer l.mu.Unlock()
	t.Logf("sessions dialed %d, dial EOFs %d, dial timeouts %d, other dial failures %d", l.dialed, l.dialEOFs, l.dialTimeouts, l.dialFailed)
	t.Logf("tokens (turn usage, summed): prompt %d, response %d, total %d", l.prompt, l.response, l.total)
	t.Logf("watchdog stalls %d; uplink writes %d, over 200ms %d; frames sent %d, dropped %d",
		l.watchdogFired, l.writes, l.slowWrites, l.framesSent, l.framesDropped)
	t.Logf("request id header: present on %d sessions, absent on %d", l.requestIDSeen, l.requestIDMiss)
	var names []string
	for name := range l.headerNames {
		names = append(names, name)
	}
	sort.Strings(names)
	t.Logf("response header names: %s", strings.Join(names, ", "))
	t.Logf("unknown frame keys: %v", l.unknownKeys)
	t.Logf("warn/error records (%d): %v", len(l.warns), l.warns)
	var keys []string
	for key := range l.metrics {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		values := append([]float64(nil), l.metrics[key]...)
		sort.Float64s(values)
		p := func(q int) float64 { return values[min(len(values)-1, len(values)*q/100)] }
		switch {
		case strings.HasPrefix(key, "ratio:"):
			t.Logf("metric %-44s n=%d min=%.2f p50=%.2f p90=%.2f max=%.2f", key, len(values), values[0]/1000, p(50)/1000, p(90)/1000, values[len(values)-1]/1000)
		case strings.HasPrefix(key, "output events"):
			t.Logf("metric %-44s n=%d min=%.0f p50=%.0f p90=%.0f max=%.0f events", key, len(values), values[0], p(50), p(90), values[len(values)-1])
		default:
			over := func(limit float64) int {
				n := 0
				for _, v := range values {
					if v > limit {
						n++
					}
				}
				return n
			}
			t.Logf("metric %-44s n=%d min=%.0f p50=%.0f p90=%.0f max=%.0f ms; over 300ms %d, 4s %d, 8s %d, 20s %d", key, len(values),
				values[0], p(50), p(90), values[len(values)-1], over(300), over(4000), over(8000), over(20000))
		}
	}
	t.Logf("turnComplete swallowed as stale (a turn that had ended: cut or hold over 300ms): %d, turns ended DONE %d", l.staleCompletes, l.turnsDone)
}

// TestLiveSpeechPrepare renders every utterance the live tests use into
// AICC_LIVE_GEMINI_SPEECH_DIR, so they can run where `say` does not exist. It
// calls no service and needs neither key nor live switch.
func TestLiveSpeechPrepare(t *testing.T) {
	if os.Getenv("AICC_LIVE_GEMINI_SPEECH_DIR") == "" {
		t.Skip("set AICC_LIVE_GEMINI_SPEECH_DIR to render the caller speech")
	}
	for _, u := range liveUtterances() {
		pcm := liveSpeech(t, u.voice, u.text)
		t.Logf("%-9s %5d ms %q", u.voice, len(pcm)/16, u.text)
	}
}
