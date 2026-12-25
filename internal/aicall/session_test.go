// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/media"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

//
// Fakes.
//

// fakeLeg stands in for the telephone side.
type fakeLeg struct {
	law     media.Law
	frames  chan []byte
	digits  chan string
	stopped chan struct{}

	mu sync.Mutex
	// sent holds every frame handed to the wire.
	sent [][]byte
	// isSendRefused makes the queue report itself full.
	isSendRefused bool
	// pendingFrames is what the next flush will report as never played. The
	// fake drains instantly, so it is zero unless a test says otherwise.
	pendingFrames int
	clearedCalls  int
	// afterPending, when set, is called after each read of Pending, so a test
	// can have audio leave between two reads.
	afterPending func()
	// isManual makes the leg a real queue (manualQueue): Send queues, play
	// takes frames out as the wire would, ClearTx drops what is left.
	isManual    bool
	manualQueue int
	stopOnce    sync.Once

	// media closes when the first inbound audio has arrived; answeredAt is the
	// answer time. A fake leg's media has already started unless a test calls
	// holdMedia.
	media      chan struct{}
	mediaOnce  sync.Once
	answeredAt time.Time
	// firstMediaAt is when the fake's first packet "arrived".
	firstMediaAt time.Time
	// rxDropped is what the fake reports as discarded inbound frames.
	rxDropped atomic.Int64
}

func newFakeLeg(law media.Law) *fakeLeg {
	return &fakeLeg{
		law:     law,
		frames:  make(chan []byte, 64),
		digits:  make(chan string, 8),
		stopped: make(chan struct{}),

		media:        closedChan(),
		answeredAt:   time.Now(),
		firstMediaAt: time.Now(),
	}
}

func closedChan() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}

// holdMedia makes the leg's media not yet started, until startMedia.
func (l *fakeLeg) holdMedia() { l.media = make(chan struct{}) }

// startMedia is the first inbound packet arriving.
func (l *fakeLeg) startMedia() {
	l.mediaOnce.Do(func() { l.firstMediaAt = time.Now(); close(l.media) })
}

func (l *fakeLeg) FirstMediaAt() time.Time { return l.firstMediaAt }
func (l *fakeLeg) RxDropped() int64        { return l.rxDropped.Load() }

func (l *fakeLeg) MediaStarted() <-chan struct{} { return l.media }
func (l *fakeLeg) AnsweredAt() time.Time         { return l.answeredAt }

func (l *fakeLeg) ID() string               { return "call-test" }
func (l *fakeLeg) Law() media.Law           { return l.law }
func (l *fakeLeg) Frames() <-chan []byte    { return l.frames }
func (l *fakeLeg) Digits() <-chan string    { return l.digits }
func (l *fakeLeg) Stopped() <-chan struct{} { return l.stopped }

func (l *fakeLeg) Send(frame []byte) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.isSendRefused {
		return false
	}
	l.sent = append(l.sent, append([]byte(nil), frame...))
	if l.isManual {
		l.manualQueue++
	}
	return true
}

// ClearTx discards everything queued. The fake plays out instantly, so nothing
// is ever pending unless a test says so.
func (l *fakeLeg) ClearTx() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.clearedCalls++
	if l.isManual {
		n := l.manualQueue
		l.manualQueue = 0
		return n
	}
	return l.pendingFrames
}

func (l *fakeLeg) Pending() int {
	l.mu.Lock()
	n, after := l.pendingFrames, l.afterPending
	if l.isManual {
		n = l.manualQueue
	}
	l.mu.Unlock()
	if after != nil {
		after()
	}
	return n
}

// manual makes the leg a queue that only play drains, so a test decides how
// many of the frames queued have gone out by the moment of a cut.
func (l *fakeLeg) manual() {
	l.mu.Lock()
	l.isManual = true
	l.mu.Unlock()
}

// play sends n frames out of the queue, as the wire would.
func (l *fakeLeg) play(n int) {
	l.mu.Lock()
	l.manualQueue = max(l.manualQueue-n, 0)
	l.mu.Unlock()
}

// awaitQueued waits until n frames are queued on the manual leg.
func (l *fakeLeg) awaitQueued(t *testing.T, n int) {
	t.Helper()
	waitFor(t, "the frames to be queued", func() bool { return l.Pending() >= n })
}

// holdFrames makes the leg report audio still waiting to go out, so a test can
// separate "the model finished" from "the caller has heard it".
func (l *fakeLeg) holdFrames(n int) {
	l.mu.Lock()
	l.pendingFrames = n
	l.mu.Unlock()
}

func (l *fakeLeg) Stop() { l.stopOnce.Do(func() { close(l.stopped) }) }

func (l *fakeLeg) sentFrames() [][]byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([][]byte(nil), l.sent...)
}

func (l *fakeLeg) clears() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.clearedCalls
}

// fakeModel stands in for the speech provider.
type fakeModel struct {
	events chan provider.Event

	mu           sync.Mutex
	audioIn      [][]byte
	userText     []string
	toolResults  []toolResult
	instructions []string
	// spoken holds the lines the flow asked for word for word, in order.
	spoken []string
	// spokenClosing is each spoken line's isClosing.
	spokenClosing []bool
	interrupts    []interrupt
	sendErr       error
	// textErr, when set, fails SendUserText alone: an engine that takes no
	// text cue (doubao's ErrTextCueUnsupported).
	textErr   error
	isClosed  bool
	closeOnce sync.Once

	// startCfg is the configuration the session was started with, which is
	// where the call's opening line travels.
	startCfg provider.SessionConfig
	// onSpeak runs inside SpeakText. A real provider answers a line with a
	// turn of its own, and a test about turn ordering needs that to happen at
	// the moment the line is asked for rather than whenever an event pump gets
	// to it — otherwise the ordering it is checking is not exercised at all.
	onSpeak func(string)
	// onToolResult runs inside SendToolResult, for a test that needs to see
	// what was already true at the moment a tool was answered.
	onToolResult func()
	// onInterrupt runs inside Interrupt, for a test that needs the provider's
	// confirmation to be handled while that call is still in flight.
	onInterrupt func()
	// calls names the conversation-control methods in the order they were
	// called: SendToolResult, UpdateInstructions, SpeakText, SendUserText,
	// Interrupt.
	calls []string
}

type toolResult struct{ id, output string }
type interrupt struct {
	reason   provider.InterruptReason
	playedMs int
}

func newFakeModel() *fakeModel {
	return &fakeModel{events: make(chan provider.Event, 64)}
}

func (m *fakeModel) Start(_ context.Context, cfg provider.SessionConfig) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.startCfg = cfg
	return nil
}

func (m *fakeModel) Events() <-chan provider.Event { return m.events }

func (m *fakeModel) SendAudio(audio []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sendErr != nil {
		return m.sendErr
	}
	m.audioIn = append(m.audioIn, append([]byte(nil), audio...))
	return nil
}

func (m *fakeModel) SendUserText(text string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.textErr != nil {
		return m.textErr
	}
	m.userText = append(m.userText, text)
	m.calls = append(m.calls, "SendUserText")
	return nil
}

func (m *fakeModel) SendToolResult(id, output string) error {
	m.mu.Lock()
	onToolResult := m.onToolResult
	m.mu.Unlock()
	if onToolResult != nil {
		onToolResult()
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.toolResults = append(m.toolResults, toolResult{id, output})
	m.calls = append(m.calls, "SendToolResult")
	return nil
}

func (m *fakeModel) UpdateInstructions(text string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.instructions = append(m.instructions, text)
	m.calls = append(m.calls, "UpdateInstructions")
	return nil
}

func (m *fakeModel) SpeakText(text string, isClosing bool) error {
	m.mu.Lock()
	m.spoken = append(m.spoken, text)
	m.spokenClosing = append(m.spokenClosing, isClosing)
	m.calls = append(m.calls, "SpeakText")
	onSpeak := m.onSpeak
	m.mu.Unlock()

	if onSpeak != nil {
		onSpeak(text)
	}
	return nil
}

// answerLinesWithATurn makes the fake behave as a provider does: a line asked
// for becomes a turn of its own.
func (m *fakeModel) answerLinesWithATurn(session *Session) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onSpeak = func(string) { session.beginTurn(true, false) }
}

func (m *fakeModel) Interrupt(reason provider.InterruptReason, playedMs int) error {
	m.mu.Lock()
	onInterrupt := m.onInterrupt
	m.mu.Unlock()
	if onInterrupt != nil {
		onInterrupt()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.interrupts = append(m.interrupts, interrupt{reason, playedMs})
	m.calls = append(m.calls, "Interrupt")
	return nil
}

func (m *fakeModel) Close(context.Context) error {
	m.closeOnce.Do(func() {
		m.mu.Lock()
		m.isClosed = true
		m.mu.Unlock()
		close(m.events)
	})
	return nil
}

func (m *fakeModel) receivedAudio() [][]byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([][]byte(nil), m.audioIn...)
}

func (m *fakeModel) recordedInterrupts() []interrupt {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]interrupt(nil), m.interrupts...)
}

func (m *fakeModel) recordedUserText() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.userText...)
}

// spokenLines are the lines the flow handed over to be said as written.
func (m *fakeModel) spokenLines() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.spoken...)
}

// spokenLinesClosing says, line for line with spokenLines, which were asked
// for as lines that end the call.
func (m *fakeModel) spokenLinesClosing() []bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]bool(nil), m.spokenClosing...)
}

// recordedCalls are the conversation-control calls, in order.
func (m *fakeModel) recordedCalls() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.calls...)
}

// recordedToolResults are the tool answers, in order.
func (m *fakeModel) recordedToolResults() []toolResult {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]toolResult(nil), m.toolResults...)
}

func (m *fakeModel) failSends(err error) {
	m.mu.Lock()
	m.sendErr = err
	m.mu.Unlock()
}

//
// Harness.
//

// startBridge builds a bridge with the timing guards switched off, so a test
// exercises one behaviour at a time. The guards have tests of their own.
func startBridge(t *testing.T, profile provider.Profile) (*Session, *fakeLeg, *fakeModel) {
	t.Helper()
	return startBridgeWith(t, profile, Config{BargeGuard: -1, NoInput: -1})
}

func startBridgeWith(t *testing.T, profile provider.Profile, cfg Config) (*Session, *fakeLeg, *fakeModel) {
	t.Helper()
	return startBridgeModel(t, profile, cfg, nil)
}

// startBridgeModel is startBridgeWith with the model the session talks to
// wrapped: wrap receives the fake and returns what the session is given, which
// is how a test makes a model that answers tool calls quietly
// (quietModel). The fake is returned all the same, for its recordings.
func startBridgeModel(t *testing.T, profile provider.Profile, cfg Config,
	wrap func(*fakeModel) provider.VoiceSession) (*Session, *fakeLeg, *fakeModel) {
	t.Helper()

	leg := newFakeLeg(media.LawMu)
	model := newFakeModel()
	var voice provider.VoiceSession = model
	if wrap != nil {
		voice = wrap(model)
	}

	cfg.Session = provider.SessionConfig{
		Instructions: "answer the phone",
		Turn:         provider.DefaultTurnDetection(),
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	session, err := New(leg, voice, withoutToolTalkHold(profile), cfg)
	if err != nil {
		t.Fatalf("new session: %v", err)
	}
	if err := session.Start(t.Context()); err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { session.Close(context.Background()) })

	return session, leg, model
}

func awaitBridgeEvent(t *testing.T, session *Session, want EventType) Event {
	t.Helper()
	deadline := time.After(2 * time.Second)
	var seen []EventType
	for {
		select {
		case event, ok := <-session.Events():
			if !ok {
				t.Fatalf("the stream closed while waiting for %s (saw %v)", want, seen)
			}
			if event.Type == want {
				return event
			}
			seen = append(seen, event.Type)
		case <-deadline:
			t.Fatalf("no %s event arrived (saw %v)", want, seen)
		}
	}
}

// callerFrame builds one frame of caller audio in the leg's law.
func callerFrame(law media.Law, marker byte) []byte {
	frame := media.GetBytes(media.FrameSamples)
	for range media.FrameSamples {
		frame = append(frame, marker)
	}
	return frame
}

//
// Audio path.
//

// firstRealFrame waits for the first frame the model was sent that is not a
// fill: the uplink clock sends silence for every slot before the caller's
// frame is queued, so the caller's audio is not necessarily the first thing
// the model receives.
func firstRealFrame(t *testing.T, model *fakeModel, isFill func([]byte) bool) []byte {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, frame := range model.receivedAudio() {
			if !isFill(frame) {
				return frame
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("caller audio never reached the model")
	return nil
}

// Where the provider takes G.711, the caller's bytes must reach it untouched —
// that is the entire point of negotiating passthrough.
func TestCallerAudioReachesTheModelUntouchedOnThePassthroughPath(t *testing.T) {
	session, leg, model := startBridge(t, provider.OpenAIProfile())
	awaitBridgeEvent(t, session, EventTypeReady)

	leg.frames <- callerFrame(media.LawMu, 0x42)

	frame := firstRealFrame(t, model, func(f []byte) bool {
		return isAllSilence(f, media.SilenceFrame(media.LawMu))
	})
	if len(frame) != media.FrameSamples {
		t.Fatalf("model got %d bytes, want an untouched %d-byte frame", len(frame), media.FrameSamples)
	}
	if !bytes.Equal(frame, callerFrame(media.LawMu, 0x42)) {
		t.Errorf("the frame was altered: first byte %#x", frame[0])
	}
}

// Where it does not, the same audio must arrive converted to the rate the
// provider actually speaks.
func TestCallerAudioIsConvertedForAProviderThatNeedsLinearAudio(t *testing.T) {
	session, leg, model := startBridge(t, provider.QwenProfile())
	awaitBridgeEvent(t, session, EventTypeReady)

	leg.frames <- callerFrame(media.LawMu, 0x42)

	// Linear silence is zeros; the caller's frame is not.
	frame := firstRealFrame(t, model, func(f []byte) bool { return !slices.ContainsFunc(f, func(b byte) bool { return b != 0 }) })
	// 160 companded samples at 8 kHz become 320 linear samples at 16 kHz, two
	// bytes each.
	if want := media.FrameSamples * 2 * 2; len(frame) != want {
		t.Fatalf("model got %d bytes, want %d", len(frame), want)
	}
}

// The tail of a sentence is a fraction of a frame. Dropping it clips the last
// word; padding it is inaudible.
func TestTheTailOfATurnIsPaddedAndSent(t *testing.T) {
	session, leg, model := startBridge(t, provider.OpenAIProfile())
	awaitBridgeEvent(t, session, EventTypeReady)

	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{Type: provider.EventTypeAudioDelta, Audio: make([]byte, 40)}
	model.events <- provider.Event{Type: provider.EventTypeResponseDone}

	awaitBridgeEvent(t, session, EventTypeTurnDone)

	frames := leg.sentFrames()
	if len(frames) != 1 {
		t.Fatalf("sent %d frames, want the tail padded into one", len(frames))
	}
	if len(frames[0]) != media.FrameSamples {
		t.Errorf("padded frame is %d bytes", len(frames[0]))
	}
	if frames[0][100] != media.LawMu.Silence() {
		t.Errorf("padding is %#x, want the law's silence byte", frames[0][100])
	}
}

//
// Barge-in.
//

// The caller speaking over the bot must silence it, and the model must be told
// how much was actually heard so its history is not a fiction.
func TestBargeInFlushesLocallyAndReportsWhatWasHeard(t *testing.T) {
	session, leg, model := startBridge(t, provider.OpenAIProfile())
	awaitBridgeEvent(t, session, EventTypeReady)

	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{
		Type:  provider.EventTypeAudioDelta,
		Audio: make([]byte, media.FrameSamples*5),
	}

	// Wait for the audio to be queued before interrupting.
	deadline := time.Now().Add(2 * time.Second)
	for len(leg.sentFrames()) < 5 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	model.events <- provider.Event{Type: provider.EventTypeSpeechStarted}
	awaitBridgeEvent(t, session, EventTypeBargeIn)

	// Flushing is the part the caller notices, and it must always happen.
	if leg.clears() == 0 {
		t.Error("queued speech was not flushed")
	}

	interrupts := model.recordedInterrupts()
	if len(interrupts) != 1 {
		t.Fatalf("recorded %d interrupts, want 1", len(interrupts))
	}
	if interrupts[0].reason != provider.InterruptReasonSpeech {
		t.Errorf("reason = %q", interrupts[0].reason)
	}
	// Five frames went out and nothing was left queued, so the caller heard
	// all hundred milliseconds.
	if interrupts[0].playedMs != 5*frameDurationMs {
		t.Errorf("reported %dms as heard, want %dms",
			interrupts[0].playedMs, 5*frameDurationMs)
	}
}

// With nothing playing there is nothing to interrupt, and telling the model
// otherwise would truncate a turn that never happened.
func TestSpeechWithNothingPlayingIsNotAnInterruption(t *testing.T) {
	session, _, model := startBridge(t, provider.OpenAIProfile())
	awaitBridgeEvent(t, session, EventTypeReady)

	model.events <- provider.Event{Type: provider.EventTypeSpeechStarted}
	time.Sleep(200 * time.Millisecond)

	if got := model.recordedInterrupts(); len(got) != 0 {
		t.Errorf("recorded %d interrupts while the bot was silent", len(got))
	}
}

// The provider may cancel a turn on its own. The caller must not go on hearing
// an answer the model has already abandoned.
func TestAProviderInitiatedCancelStopsPlayback(t *testing.T) {
	session, leg, model := startBridge(t, provider.OpenAIProfile())
	awaitBridgeEvent(t, session, EventTypeReady)

	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{
		Type:  provider.EventTypeAudioDelta,
		Audio: make([]byte, media.FrameSamples*3),
	}
	model.events <- provider.Event{
		Type: provider.EventTypeInterrupted,
	}

	event := awaitBridgeEvent(t, session, EventTypeTurnDone)
	if !event.IsInterrupted {
		t.Error("want the turn reported as cut short")
	}
	if leg.clears() == 0 {
		t.Error("playback continued after the provider abandoned the turn")
	}
}

// Generation ending is not the caller's experience ending. Text-to-speech
// produces far faster than real time, so the send queue holds seconds of audio
// after the provider has said it is finished — and on a composed provider that
// gap is the whole utterance rather than a frame of it. A caller who talks
// over that tail heard only part of it, and the provider's history has to say
// so, or the next turn is built on the model believing it said something
// nobody received.
func TestSpeechOverTheTailOfAFinishedTurnStillTrimsTheHistory(t *testing.T) {
	session, leg, model := startBridgeWith(t, provider.OpenAIProfile(),
		Config{BargeGuard: -1, NoInput: -1})
	awaitBridgeEvent(t, session, EventTypeReady)

	// Eight frames go out and three are still queued when the caller cuts in,
	// so five of them — a hundred milliseconds — were genuinely heard.
	leg.holdFrames(3)
	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{
		Type:  provider.EventTypeAudioDelta,
		Audio: make([]byte, media.FrameSamples*8),
	}
	model.events <- provider.Event{Type: provider.EventTypeResponseDone}
	awaitBridgeEvent(t, session, EventTypeTurnDone)

	model.events <- provider.Event{Type: provider.EventTypeSpeechStarted}
	awaitBridgeEvent(t, session, EventTypeBargeIn)

	interrupts := model.recordedInterrupts()
	if len(interrupts) != 1 {
		t.Fatalf("recorded %d interrupts over the tail of a finished turn, want 1 — "+
			"the caller stopped hearing an answer the model still believes was "+
			"delivered in full", len(interrupts))
	}
	if interrupts[0].playedMs <= 0 {
		t.Errorf("playedMs = %d, want what the caller actually heard",
			interrupts[0].playedMs)
	}
}

// A provider that stops on its own knows it stopped. It still has no idea how
// much of what it produced ever reached the caller — only this side counts
// frames — so the trim is ours to send either way.
func TestAProviderInitiatedCancelStillReportsWhatWasHeard(t *testing.T) {
	session, leg, model := startBridgeWith(t, provider.OpenAIProfile(),
		Config{BargeGuard: -1, NoInput: -1})
	awaitBridgeEvent(t, session, EventTypeReady)

	leg.holdFrames(3)
	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{
		Type:  provider.EventTypeAudioDelta,
		Audio: make([]byte, media.FrameSamples*8),
	}
	model.events <- provider.Event{
		Type: provider.EventTypeInterrupted,
	}
	awaitBridgeEvent(t, session, EventTypeTurnDone)

	interrupts := model.recordedInterrupts()
	if len(interrupts) != 1 {
		t.Fatalf("recorded %d interrupts, want the provider told how much of the "+
			"turn it cancelled had been heard", len(interrupts))
	}
	if interrupts[0].playedMs <= 0 {
		t.Errorf("playedMs = %d, want what the caller actually heard",
			interrupts[0].playedMs)
	}
}

// The post-tool answer queued behind a filler line's unplayed tail is flushed
// whole when the caller answers the filler. Zero milliseconds heard is still a
// report: without it the model keeps believing the caller received the answer.
func TestABargeInOverAQueuedButUnheardTurnReportsZeroHeard(t *testing.T) {
	session, leg, model := startBridgeWith(t, provider.OpenAIProfile(),
		Config{BargeGuard: -1, NoInput: -1})
	awaitBridgeEvent(t, session, EventTypeReady)

	// Ten frames of the previous turn are still queued; the current turn adds
	// eight behind them, so a flush discards all eighteen and none of the
	// current turn was heard.
	leg.holdFrames(18)
	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{
		Type:  provider.EventTypeAudioDelta,
		Audio: make([]byte, media.FrameSamples*8),
	}
	model.events <- provider.Event{Type: provider.EventTypeResponseDone}
	awaitBridgeEvent(t, session, EventTypeTurnDone)

	model.events <- provider.Event{Type: provider.EventTypeSpeechStarted}
	awaitBridgeEvent(t, session, EventTypeBargeIn)

	interrupts := model.recordedInterrupts()
	if len(interrupts) != 1 || interrupts[0].playedMs != 0 {
		t.Fatalf("interrupts = %+v, want one reporting 0 ms heard", interrupts)
	}
}

// The provider-initiated cancel reports a turn that played nothing the same
// way.
func TestAProviderCancelOverAnUnheardTurnReportsZeroHeard(t *testing.T) {
	session, leg, model := startBridgeWith(t, provider.OpenAIProfile(),
		Config{BargeGuard: -1, NoInput: -1})
	awaitBridgeEvent(t, session, EventTypeReady)

	leg.holdFrames(18)
	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{
		Type:  provider.EventTypeAudioDelta,
		Audio: make([]byte, media.FrameSamples*8),
	}
	model.events <- provider.Event{
		Type: provider.EventTypeInterrupted,
	}
	awaitBridgeEvent(t, session, EventTypeTurnDone)

	interrupts := model.recordedInterrupts()
	if len(interrupts) != 1 || interrupts[0].playedMs != 0 {
		t.Fatalf("interrupts = %+v, want one reporting 0 ms heard", interrupts)
	}
}

// A cancelled turn that never queued a frame has nothing to trim: reporting 0
// would name an item the caller was never sent audio for.
func TestAProviderCancelOfATurnWithNoQueuedAudioSaysNothing(t *testing.T) {
	session, _, model := startBridgeWith(t, provider.OpenAIProfile(),
		Config{BargeGuard: -1, NoInput: -1})
	awaitBridgeEvent(t, session, EventTypeReady)

	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{
		Type: provider.EventTypeInterrupted,
	}
	awaitBridgeEvent(t, session, EventTypeTurnDone)

	if got := model.recordedInterrupts(); len(got) != 0 {
		t.Errorf("recorded %d interrupts for a turn with no audio: %+v", len(got), got)
	}
}

// Once the queue is flushed there is nothing left to report, and a second
// trim would name a length nobody heard. The provider's own cancellation
// arriving after our barge-in must stay silent.
func TestTheProvidersOwnCancelAfterABargeInSaysNothingTwice(t *testing.T) {
	session, leg, model := startBridgeWith(t, provider.OpenAIProfile(),
		Config{BargeGuard: -1, NoInput: -1})
	awaitBridgeEvent(t, session, EventTypeReady)

	leg.holdFrames(3)
	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{
		Type:  provider.EventTypeAudioDelta,
		Audio: make([]byte, media.FrameSamples*8),
	}
	model.events <- provider.Event{Type: provider.EventTypeSpeechStarted}
	awaitBridgeEvent(t, session, EventTypeBargeIn)

	model.events <- provider.Event{
		Type: provider.EventTypeInterrupted,
	}
	awaitBridgeEvent(t, session, EventTypeTurnDone)

	if got := model.recordedInterrupts(); len(got) != 1 {
		t.Errorf("recorded %d interrupts for one interruption: %+v", len(got), got)
	}
}

//
// The barge-in guard.
//

// On a real line the bot's own voice comes back through the caller's handset,
// the detector calls it speech, and the bot interrupts itself mid-greeting.
// The first moments of a turn are therefore not trusted.
func TestSpeechDetectedImmediatelyAfterSpeakingIsIgnored(t *testing.T) {
	session, _, model := startBridgeWith(t, provider.OpenAIProfile(),
		Config{BargeGuard: 500 * time.Millisecond, NoInput: -1})
	awaitBridgeEvent(t, session, EventTypeReady)

	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{
		Type:  provider.EventTypeAudioDelta,
		Audio: make([]byte, media.FrameSamples*4),
	}
	// Detected the instant the greeting starts, which is what echo looks like.
	model.events <- provider.Event{Type: provider.EventTypeSpeechStarted}

	time.Sleep(200 * time.Millisecond)
	if got := model.recordedInterrupts(); len(got) != 0 {
		t.Errorf("the bot interrupted itself inside the guard window: %+v", got)
	}
}

// Past the window, the caller genuinely is talking over the bot.
func TestSpeechDetectedAfterTheGuardInterrupts(t *testing.T) {
	session, _, model := startBridgeWith(t, provider.OpenAIProfile(),
		Config{BargeGuard: 100 * time.Millisecond, NoInput: -1})
	awaitBridgeEvent(t, session, EventTypeReady)

	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{
		Type:  provider.EventTypeAudioDelta,
		Audio: make([]byte, media.FrameSamples*4),
	}
	time.Sleep(200 * time.Millisecond)
	model.events <- provider.Event{Type: provider.EventTypeSpeechStarted}

	awaitBridgeEvent(t, session, EventTypeBargeIn)
	if got := model.recordedInterrupts(); len(got) != 1 {
		t.Errorf("recorded %d interrupts, want 1", len(got))
	}
}

// speakForAWhile plays one chunk of model speech and waits for the session to
// have queued all of it.
func speakForAWhile(t *testing.T, leg *fakeLeg, model *fakeModel, frames int) {
	t.Helper()
	before := len(leg.sentFrames())
	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{
		Type:  provider.EventTypeAudioDelta,
		Audio: make([]byte, media.FrameSamples*2*frames),
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(leg.sentFrames()) < before+frames && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := len(leg.sentFrames()); got < before+frames {
		t.Fatalf("only %d of %d frames were queued", got-before, frames)
	}
}

// The guard covers the caller starting to hear the bot, not each turn's first
// chunk. A second turn queued behind the first, with the queue never empty
// between them, is the same stretch of speech: the caller has heard the bot
// for well over the guard when the second one starts, so speech over it is a
// real interruption.
func TestTheGuardIsNotRestartedByATurnQueuedBehindAnother(t *testing.T) {
	session, leg, model := startBridgeWith(t, provider.OpenAIProfile(),
		Config{BargeGuard: 300 * time.Millisecond, NoInput: -1})
	awaitBridgeEvent(t, session, EventTypeReady)

	speakForAWhile(t, leg, model, 4)
	// Everything from here on is queued behind audio still playing.
	leg.holdFrames(100)
	time.Sleep(400 * time.Millisecond)
	model.events <- provider.Event{Type: provider.EventTypeResponseDone}
	speakForAWhile(t, leg, model, 4)

	model.events <- provider.Event{Type: provider.EventTypeSpeechStarted}
	awaitBridgeEvent(t, session, EventTypeBargeIn)
	if got := model.recordedInterrupts(); len(got) != 1 {
		t.Errorf("recorded %d interrupts, want 1", len(got))
	}
}

// Once the queue has drained the caller hears silence, and the next audio is a
// new start: speech inside the guard of it is still taken for echo, however
// long ago the previous turn began.
func TestTheGuardRestartsWhenTheBotBecomesAudibleAfterSilence(t *testing.T) {
	session, leg, model := startBridgeWith(t, provider.OpenAIProfile(),
		Config{BargeGuard: 300 * time.Millisecond, NoInput: -1})
	awaitBridgeEvent(t, session, EventTypeReady)

	speakForAWhile(t, leg, model, 4)
	// The fake leg drains instantly, so the queue is empty; wait past the
	// guard, and past the audio's own length, so the next turn is a new start.
	time.Sleep(400 * time.Millisecond)
	model.events <- provider.Event{Type: provider.EventTypeResponseDone}
	speakForAWhile(t, leg, model, 4)

	model.events <- provider.Event{Type: provider.EventTypeSpeechStarted}
	time.Sleep(100 * time.Millisecond)
	if got := model.recordedInterrupts(); len(got) != 0 {
		t.Errorf("the bot interrupted itself inside the guard of new audio: %+v", got)
	}
}

// A keypress cannot be an echo of anything, so the guard does not apply to it.
func TestAKeypressInterruptsEvenInsideTheGuard(t *testing.T) {
	session, leg, model := startBridgeWith(t, provider.OpenAIProfile(),
		Config{BargeGuard: 10 * time.Second, NoInput: -1})
	awaitBridgeEvent(t, session, EventTypeReady)

	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{
		Type:  provider.EventTypeAudioDelta,
		Audio: make([]byte, media.FrameSamples*4),
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(leg.sentFrames()) < 4 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	leg.digits <- "0"
	awaitBridgeEvent(t, session, EventTypeBargeIn)

	interrupts := model.recordedInterrupts()
	if len(interrupts) != 1 || interrupts[0].reason != provider.InterruptReasonDTMF {
		t.Errorf("interrupts = %+v, want the keypress to have cut in", interrupts)
	}
}

// A turn that is being made and has not spoken yet has nothing queued, but it
// is still the bot's floor: left running it answers what came before the key,
// and the cue's own request for a reply collides with it. The keypress cancels
// it first.
func TestAKeypressTakesTheFloorFromATurnThatHasNotSpokenYet(t *testing.T) {
	session, _, model := startBridgeWith(t, provider.OpenAIProfile(),
		Config{BargeGuard: 10 * time.Second, NoInput: -1})
	awaitBridgeEvent(t, session, EventTypeReady)
	startATurnWithNoAudio(t, session, model)

	model.mu.Lock()
	model.calls = nil // only what the keypress causes
	model.mu.Unlock()
	session.leg.(*fakeLeg).digits <- "0"
	awaitBridgeEvent(t, session, EventTypeBargeIn)

	deadline := time.Now().Add(2 * time.Second)
	for len(model.recordedUserText()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	model.mu.Lock()
	calls := append([]string(nil), model.calls...)
	model.mu.Unlock()
	if len(calls) != 2 || calls[0] != "Interrupt" || calls[1] != "SendUserText" {
		t.Fatalf("calls = %v, want the cancel before the cue", calls)
	}
	interrupts := model.recordedInterrupts()
	if interrupts[0].reason != provider.InterruptReasonDTMF {
		t.Errorf("reason = %q, want the keypress", interrupts[0].reason)
	}
	// Nothing was ever queued, so there is nothing to trim from the history.
	if interrupts[0].playedMs >= 0 {
		t.Errorf("playedMs = %d, want a negative (unknown) value so nothing is truncated",
			interrupts[0].playedMs)
	}
}

// Detected speech over a turn that has not spoken is the provider's to handle:
// it cancels its own response, and there is no audio here to echo or to flush.
func TestSpeechOverATurnThatHasNotSpokenYetDoesNothing(t *testing.T) {
	session, _, model := startBridgeWith(t, provider.OpenAIProfile(),
		Config{BargeGuard: -1, NoInput: -1})
	awaitBridgeEvent(t, session, EventTypeReady)
	startATurnWithNoAudio(t, session, model)

	model.events <- provider.Event{Type: provider.EventTypeSpeechStarted}
	time.Sleep(100 * time.Millisecond)
	if got := model.recordedInterrupts(); len(got) != 0 {
		t.Errorf("interrupts = %+v, want none", got)
	}
}

// startATurnWithNoAudio opens a model turn that has produced nothing yet and
// waits until the session has seen it.
func startATurnWithNoAudio(t *testing.T, session *Session, model *fakeModel) {
	t.Helper()
	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	deadline := time.Now().Add(2 * time.Second)
	for !session.isHoldingTheFloor() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !session.isHoldingTheFloor() {
		t.Fatal("the session never saw the turn start")
	}
}

//
// Playback completion.
//

// The model finishing a sentence and the caller having heard it are separated
// by everything still queued. A transfer or a goodbye that fires on the first
// cuts the bot off mid-word.
func TestPlaybackCompletionIsReportedSeparatelyFromGeneration(t *testing.T) {
	session, leg, model := startBridgeWith(t, provider.OpenAIProfile(),
		Config{BargeGuard: -1, NoInput: -1})
	awaitBridgeEvent(t, session, EventTypeReady)

	// Audio is still on its way to the caller when the model finishes.
	leg.holdFrames(5)

	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{
		Type:  provider.EventTypeAudioDelta,
		Audio: make([]byte, media.FrameSamples*5),
	}
	model.events <- provider.Event{Type: provider.EventTypeResponseDone}

	awaitBridgeEvent(t, session, EventTypeTurnDone)

	// Nothing should claim the caller has heard it while frames are queued.
	select {
	case event := <-session.Events():
		if event.Type == EventTypePlaybackDone {
			t.Fatal("playback was reported finished while audio was still queued")
		}
	case <-time.After(150 * time.Millisecond):
	}

	leg.holdFrames(0)
	awaitBridgeEvent(t, session, EventTypePlaybackDone)
}

// An interrupted turn never finishes playing, so nothing should claim it did.
func TestAnInterruptedTurnReportsNoPlaybackCompletion(t *testing.T) {
	session, leg, model := startBridgeWith(t, provider.OpenAIProfile(),
		Config{BargeGuard: -1, NoInput: -1})
	awaitBridgeEvent(t, session, EventTypeReady)

	leg.holdFrames(5)
	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{
		Type:  provider.EventTypeAudioDelta,
		Audio: make([]byte, media.FrameSamples*5),
	}
	model.events <- provider.Event{Type: provider.EventTypeResponseDone}
	awaitBridgeEvent(t, session, EventTypeTurnDone)

	// The caller cuts in before the queue drains. Speech over the tail is an
	// interruption even though generation has finished: the boundary is the
	// last frame heard, not the last frame made.
	model.events <- provider.Event{Type: provider.EventTypeSpeechStarted}
	awaitBridgeEvent(t, session, EventTypeBargeIn)
	if leg.clears() == 0 {
		t.Error("the tail of the interrupted turn was not flushed")
	}
	leg.holdFrames(0)

	deadline := time.After(500 * time.Millisecond)
	for {
		select {
		case event := <-session.Events():
			if event.Type == EventTypePlaybackDone {
				t.Fatal("a turn the caller talked over was reported as fully heard")
			}
		case <-deadline:
			return
		}
	}
}

//
// Dead air.
//

func TestDeadAirIsReportedWhenTheCallerSaysNothing(t *testing.T) {
	session, _, model := startBridgeWith(t, provider.OpenAIProfile(),
		Config{BargeGuard: -1, NoInput: 150 * time.Millisecond})
	awaitBridgeEvent(t, session, EventTypeReady)

	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{
		Type:  provider.EventTypeAudioDelta,
		Audio: make([]byte, media.FrameSamples),
	}
	model.events <- provider.Event{Type: provider.EventTypeResponseDone}

	awaitBridgeEvent(t, session, EventTypePlaybackDone)
	awaitBridgeEvent(t, session, EventTypeNoInput)
}

// A caller who answers has not gone quiet, and reporting dead air over them
// would have the bot prompt someone mid-sentence.
func TestACallerWhoSpeaksCancelsTheDeadAirWatch(t *testing.T) {
	session, _, model := startBridgeWith(t, provider.OpenAIProfile(),
		Config{BargeGuard: -1, NoInput: 300 * time.Millisecond})
	awaitBridgeEvent(t, session, EventTypeReady)

	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{
		Type:  provider.EventTypeAudioDelta,
		Audio: make([]byte, media.FrameSamples),
	}
	model.events <- provider.Event{Type: provider.EventTypeResponseDone}
	awaitBridgeEvent(t, session, EventTypePlaybackDone)

	model.events <- provider.Event{Type: provider.EventTypeSpeechStarted}

	deadline := time.After(700 * time.Millisecond)
	for {
		select {
		case event := <-session.Events():
			if event.Type == EventTypeNoInput {
				t.Fatal("dead air was reported over a caller who was speaking")
			}
		case <-deadline:
			return
		}
	}
}

// Speech handled in the instant after PLAYBACK_DONE is published, before the
// dead-air watch has started, still cancels that watch. The watch used to read
// the idle generation only then, so it took the value the speech had already
// moved and reported dead air over the caller; CI caught it as a flake of the
// test above. The hook puts the speech in that instant every time.
func TestSpeechAsPlaybackEndsCancelsTheDeadAirWatch(t *testing.T) {
	const noInput = 150 * time.Millisecond

	session, _, model := startBridgeWith(t, provider.OpenAIProfile(),
		Config{BargeGuard: -1, NoInput: noInput})
	awaitBridgeEvent(t, session, EventTypeReady)

	idleGeneration := func() uint64 {
		session.mu.Lock()
		defer session.mu.Unlock()
		return session.idleGeneration
	}
	session.afterPlaybackDone = func() {
		before := idleGeneration()
		model.events <- provider.Event{Type: provider.EventTypeSpeechStarted}
		deadline := time.Now().Add(2 * time.Second)
		for idleGeneration() == before {
			if time.Now().After(deadline) {
				t.Error("the caller's speech was never handled")
				return
			}
			time.Sleep(time.Millisecond)
		}
	}

	speakTurn(model, 1)
	awaitBridgeEvent(t, session, EventTypePlaybackDone)

	deadline := time.After(2 * noInput)
	for {
		select {
		case event := <-session.Events():
			if event.Type == EventTypeNoInput {
				t.Fatal("dead air was reported over a caller who spoke as playback ended")
			}
		case <-deadline:
			return
		}
	}
}

// The other direction: speech that was over before the turn started says
// nothing about whether the caller answered it, so a silence after the turn is
// still reported, once.
func TestSpeechBeforeTheTurnDoesNotSuppressItsDeadAir(t *testing.T) {
	const noInput = 150 * time.Millisecond

	session, _, model := startBridgeWith(t, provider.OpenAIProfile(),
		Config{BargeGuard: -1, NoInput: noInput})
	awaitBridgeEvent(t, session, EventTypeReady)

	model.events <- provider.Event{Type: provider.EventTypeSpeechStarted}
	model.events <- provider.Event{Type: provider.EventTypeSpeechStopped}
	speakTurn(model, 1)
	awaitBridgeEvent(t, session, EventTypePlaybackDone)

	reports := 0
	deadline := time.After(3 * noInput)
	for {
		select {
		case event := <-session.Events():
			if event.Type == EventTypeNoInput {
				reports++
			}
		case <-deadline:
			if reports != 1 {
				t.Fatalf("dead air was reported %d times, want once", reports)
			}
			return
		}
	}
}

// speakTurn plays one complete model turn of n frames.
func speakTurn(model *fakeModel, frames int) {
	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{
		Type:  provider.EventTypeAudioDelta,
		Audio: make([]byte, media.FrameSamples*frames),
	}
	model.events <- provider.Event{Type: provider.EventTypeResponseDone}
}

// awaitFramesSent waits until the leg has been handed n frames in all.
func awaitFramesSent(t *testing.T, leg *fakeLeg, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for len(leg.sentFrames()) < n {
		if time.Now().After(deadline) {
			t.Fatalf("only %d of %d frames reached the leg", len(leg.sentFrames()), n)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// A turn's audio draining and the caller going quiet are two different waits,
// and the second must never detain the first. The bot speaking again answers
// the dead-air question by itself, and the new turn's PLAYBACK_DONE — which is
// what an armed transfer or hangup is gated on — belongs to the moment that
// turn's audio ended, not to the moment a timer nobody cancelled expired.
// Live calls heard seconds of silence before a transfer because of this.
func TestASecondTurnsPlaybackIsNotHeldByTheDeadAirWatch(t *testing.T) {
	const noInput = 2 * time.Second

	session, leg, model := startBridgeWith(t, provider.OpenAIProfile(),
		Config{BargeGuard: -1, NoInput: noInput})
	awaitBridgeEvent(t, session, EventTypeReady)

	speakTurn(model, 1)
	if event := awaitBridgeEvent(t, session, EventTypePlaybackDone); event.Turn != 1 {
		t.Fatalf("the first completion was for turn %d, want turn 1", event.Turn)
	}

	// The dead-air watch for turn one is running when turn two arrives.
	speakTurn(model, 3)
	awaitFramesSent(t, leg, 4)
	drained := time.Now()

	deadline := time.After(noInput - 500*time.Millisecond)
collect:
	for {
		select {
		case event, ok := <-session.Events():
			if !ok {
				t.Fatal("the stream closed before the second turn was heard")
			}
			switch event.Type {
			case EventTypeNoInput:
				t.Fatal("dead air was reported although the bot had spoken again")
			case EventTypePlaybackDone:
				if event.Turn != 2 {
					t.Fatalf("playback completion for turn %d, want turn 2", event.Turn)
				}
				if waited := time.Since(drained); waited > 500*time.Millisecond {
					t.Fatalf("the second turn was reported heard %v after its audio drained", waited)
				}
				break collect
			}
		case <-deadline:
			t.Fatal("the second turn's playback completion was held behind the dead-air wait")
		}
	}

	// One completion per turn, and the caller has not yet had the chance to be
	// silent for a whole timeout.
	tail := time.After(300 * time.Millisecond)
	for {
		select {
		case event := <-session.Events():
			switch event.Type {
			case EventTypePlaybackDone:
				t.Fatalf("a second completion for turn %d", event.Turn)
			case EventTypeNoInput:
				t.Fatal("dead air was reported before the timeout")
			}
		case <-tail:
			return
		}
	}
}

// A turn that interrupts the dead-air watch re-arms it rather than disarming
// it: the caller who says nothing after the last thing the bot said is still
// in dead air, and is told so once.
func TestDeadAirIsReportedOnceAfterTheLastTurn(t *testing.T) {
	const noInput = 400 * time.Millisecond

	session, leg, model := startBridgeWith(t, provider.OpenAIProfile(),
		Config{BargeGuard: -1, NoInput: noInput})
	awaitBridgeEvent(t, session, EventTypeReady)

	speakTurn(model, 1)
	awaitBridgeEvent(t, session, EventTypePlaybackDone)
	speakTurn(model, 1)
	awaitFramesSent(t, leg, 2)
	if event := awaitBridgeEvent(t, session, EventTypePlaybackDone); event.Turn != 2 {
		t.Fatalf("the second completion was for turn %d, want turn 2", event.Turn)
	}
	heard := time.Now()

	// The timer starts just after the event is emitted, so measuring from the
	// moment the test read it allows a little slack for the scheduler.
	const slack = 50 * time.Millisecond

	reports := 0
	deadline := time.After(3 * noInput)
	for {
		select {
		case event := <-session.Events():
			switch event.Type {
			case EventTypeNoInput:
				if waited := time.Since(heard); waited < noInput-slack {
					t.Fatalf("dead air was reported after %v, before the %v timeout", waited, noInput)
				}
				reports++
			case EventTypePlaybackDone:
				t.Fatalf("a second completion for turn %d", event.Turn)
			}
		case <-deadline:
			if reports != 1 {
				t.Fatalf("dead air was reported %d times, want once", reports)
			}
			return
		}
	}
}

//
// Keypresses.
//

// Someone pressing a key while the bot talks has decided they are done
// listening, and the model has no other way to learn what was pressed.
func TestAKeypressInterruptsAndReachesTheModel(t *testing.T) {
	session, leg, model := startBridge(t, provider.OpenAIProfile())
	awaitBridgeEvent(t, session, EventTypeReady)

	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{
		Type:  provider.EventTypeAudioDelta,
		Audio: make([]byte, media.FrameSamples*4),
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(leg.sentFrames()) < 4 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	leg.digits <- "2"

	event := awaitBridgeEvent(t, session, EventTypeDigit)
	if event.Text != "2" {
		t.Errorf("digit = %q", event.Text)
	}

	interrupts := model.recordedInterrupts()
	if len(interrupts) != 1 || interrupts[0].reason != provider.InterruptReasonDTMF {
		t.Errorf("interrupts = %+v, want one caused by the keypress", interrupts)
	}

	for time.Now().Before(deadline) {
		if text := model.recordedUserText(); len(text) > 0 {
			// Phrased as something the caller did, not something they said, so
			// the model does not answer as if they had spoken a number.
			if !strings.Contains(text[0], "pressed 2") {
				t.Errorf("the model was told %q", text[0])
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the keypress never reached the model")
}

//
// Turn latency.
//

// The latency budget is measured per turn: caller stops → first reply frame on
// the wire. Turns without caller speech — the greeting, dead-air prompts — are
// not measurements of anything and must not pollute the histogram.
func TestTurnLatencyIsMeasuredFromSpeechStoppedToFirstFrame(t *testing.T) {
	session, leg, model := startBridge(t, provider.OpenAIProfile())
	awaitBridgeEvent(t, session, EventTypeReady)

	// The greeting arrives with no speech before it: no measurement.
	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{
		Type: provider.EventTypeAudioDelta, Audio: make([]byte, media.FrameSamples),
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(leg.sentFrames()) < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	session.mu.Lock()
	if !session.timer.speechStoppedAt.IsZero() {
		t.Error("a measurement was in flight before any caller speech")
	}
	session.mu.Unlock()

	// A real turn: the caller speaks, stops, and the reply reaches the wire.
	model.events <- provider.Event{Type: provider.EventTypeResponseDone}
	model.events <- provider.Event{Type: provider.EventTypeSpeechStarted}
	model.events <- provider.Event{Type: provider.EventTypeSpeechStopped}
	time.Sleep(30 * time.Millisecond) // measurable latency
	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{
		Type: provider.EventTypeAudioDelta, Audio: make([]byte, media.FrameSamples),
	}

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		session.mu.Lock()
		isClosed := session.timer.speechStoppedAt.IsZero()
		session.mu.Unlock()
		if isClosed && len(leg.sentFrames()) >= 2 {
			return // the measurement opened on speech and closed on the frame
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the turn measurement never closed")
}

// A caller who resumes talking before any reply abandons the measurement:
// there is no answer latency to measure for a turn that never got an answer.
// Asserted on the timer itself: the session's field starts at zero, so polling
// it through a bridge passed before either event had been handled.
func TestResumedSpeechAbandonsTheMeasurement(t *testing.T) {
	t.Parallel()
	var timer turnTimer

	timer.onSpeechStopped()
	timer.onSpeechStarted()
	if _, _, ok := timer.onFirstFrame(); ok {
		t.Error("the reply's first frame closed a measurement the caller had abandoned")
	}

	// The next pause starts a fresh one.
	timer.onSpeechStopped()
	if _, _, ok := timer.onFirstFrame(); !ok {
		t.Error("speech stopping after an abandoned turn started no measurement")
	}
}

//
// Transcripts and tools.
//

func TestTranscriptsAndToolCallsAreReported(t *testing.T) {
	session, _, model := startBridge(t, provider.OpenAIProfile())
	awaitBridgeEvent(t, session, EventTypeReady)

	model.events <- provider.Event{
		Type: provider.EventTypeInputTranscript, Text: "check my bill", IsFinal: true,
	}
	caller := awaitBridgeEvent(t, session, EventTypeCustomerSaid)
	if caller.Text != "check my bill" || !caller.IsFinal {
		t.Errorf("caller transcript = %q final=%v", caller.Text, caller.IsFinal)
	}

	model.events <- provider.Event{
		Type: provider.EventTypeOutputTranscript, Text: "Of course.", IsFinal: true,
	}
	bot := awaitBridgeEvent(t, session, EventTypeBotSaid)
	if bot.Text != "Of course." {
		t.Errorf("bot transcript = %q", bot.Text)
	}

	model.events <- provider.Event{
		Type: provider.EventTypeToolCall, ToolCallID: "fc_1",
		ToolName: "transfer_to_agent", ToolArgs: `{"queue":"billing"}`,
	}
	tool := awaitBridgeEvent(t, session, EventTypeToolCall)
	if tool.ToolCallID != "fc_1" || tool.ToolName != "transfer_to_agent" {
		t.Errorf("tool call = %s/%s", tool.ToolCallID, tool.ToolName)
	}
	if tool.ToolArgs != `{"queue":"billing"}` {
		t.Errorf("tool args = %s", tool.ToolArgs)
	}
}

// The transcript lag judgement depends on when the response began, not on
// when its final words landed. A final BOT_SAID carries that start with it.
func TestABotFinalCarriesWhenItsTurnStarted(t *testing.T) {
	session, _, model := startBridge(t, provider.OpenAIProfile())
	awaitBridgeEvent(t, session, EventTypeReady)

	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	waitFor(t, "the response to start", func() bool { return session.currentTurn() == 1 })
	afterStart := time.Now().UTC()
	model.events <- provider.Event{Type: provider.EventTypeOutputTranscript, Text: "Of course.", IsFinal: true}
	model.events <- provider.Event{Type: provider.EventTypeResponseDone}

	bot := awaitBridgeEvent(t, session, EventTypeBotSaid)
	if bot.TurnStartedAt.IsZero() {
		t.Fatal("the final carried no turn start")
	}
	if !bot.TurnStartedAt.Before(afterStart) {
		t.Errorf("TurnStartedAt = %v, want before %v", bot.TurnStartedAt, afterStart)
	}
}

//
// Lifecycle.
//

// The caller hanging up must end the model session too, or the provider is
// billed for a conversation with nobody on the line.
func TestTheCallerHangingUpEndsTheModelSession(t *testing.T) {
	session, leg, model := startBridge(t, provider.OpenAIProfile())
	awaitBridgeEvent(t, session, EventTypeReady)

	leg.Stop()

	awaitBridgeEvent(t, session, EventTypeEnded)

	model.mu.Lock()
	isClosed := model.isClosed
	model.mu.Unlock()
	if !isClosed {
		t.Error("the model session outlived the call")
	}
}

// A model that cannot be fed is a call that cannot continue; leaving it up
// would leave the caller listening to silence.
func TestAModelThatStopsAcceptingAudioEndsTheCall(t *testing.T) {
	session, leg, model := startBridge(t, provider.OpenAIProfile())
	awaitBridgeEvent(t, session, EventTypeReady)

	model.failSends(errors.New("connection reset"))
	leg.frames <- callerFrame(media.LawMu, 0x01)

	event := awaitBridgeEvent(t, session, EventTypeFailed)
	if event.Err == nil {
		t.Error("the failure carried no cause")
	}
	awaitBridgeEvent(t, session, EventTypeEnded)

	select {
	case <-leg.stopped:
	case <-time.After(time.Second):
		t.Error("the telephone leg was left up after the model failed")
	}
}

// The stream must be safe to range over: several goroutines publish to it, and
// closing it while any of them is still running would panic.
func TestTheEventStreamClosesExactlyOnce(t *testing.T) {
	session, leg, _ := startBridge(t, provider.OpenAIProfile())

	drained := make(chan []EventType, 1)
	go func() {
		var seen []EventType
		for event := range session.Events() {
			seen = append(seen, event.Type)
		}
		drained <- seen
	}()

	leg.digits <- "5"
	leg.frames <- callerFrame(media.LawMu, 0x01)
	leg.Stop()

	select {
	case seen := <-drained:
		if len(seen) == 0 || seen[len(seen)-1] != EventTypeEnded {
			t.Errorf("stream ended with %v, want ENDED last", seen)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the event stream never closed")
	}
}

func TestCloseIsIdempotent(t *testing.T) {
	session, _, _ := startBridge(t, provider.OpenAIProfile())

	session.Close(context.Background())
	session.Close(context.Background())

	awaitBridgeEvent(t, session, EventTypeEnded)
}

func TestNewRejectsAnIncompleteSession(t *testing.T) {
	if _, err := New(nil, newFakeModel(), provider.OpenAIProfile(), Config{}); err == nil {
		t.Error("a session was built with no leg")
	}
	if _, err := New(newFakeLeg(media.LawMu), nil, provider.OpenAIProfile(), Config{}); err == nil {
		t.Error("a session was built with no model")
	}
}

// A provider that cancels a response and starts another can report the
// cancellation after the new turn has begun. That interruption is about the
// older turn and must not end the one now being generated.
func TestAStaleInterruptDoesNotEndTheCurrentTurn(t *testing.T) {
	session, _, model := startBridge(t, provider.OpenAIProfile())
	awaitBridgeEvent(t, session, EventTypeReady)
	responding := func() bool {
		session.mu.Lock()
		defer session.mu.Unlock()
		return session.isResponding
	}

	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{Type: provider.EventTypeInterrupted}
	awaitBridgeEvent(t, session, EventTypeTurnDone)
	if !responding() {
		t.Fatal("a stale interruption ended the turn now being generated")
	}

	model.events <- provider.Event{Type: provider.EventTypeResponseDone}
	awaitBridgeEvent(t, session, EventTypeTurnDone)
	if responding() {
		t.Error("the current turn's own end did not clear it")
	}
}

// The ordinary case is unchanged: an interruption of the only open turn ends it.
func TestAnInterruptOfTheOnlyOpenTurnEndsIt(t *testing.T) {
	session, _, model := startBridge(t, provider.OpenAIProfile())
	awaitBridgeEvent(t, session, EventTypeReady)

	model.events <- provider.Event{Type: provider.EventTypeResponseStarted}
	model.events <- provider.Event{Type: provider.EventTypeInterrupted}
	awaitBridgeEvent(t, session, EventTypeTurnDone)
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.isResponding {
		t.Error("the interrupted turn is still counted as responding")
	}
}

//
// Logging.
//

// lockedBuffer collects log output written from the session's goroutines.
type lockedBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// The orchestrator hands the session a logger that already names the call.
// Binding callId again wrote the key twice on every session line, and a leg
// whose ID is the SIP Call-ID would put two values under one key.
func TestTheSessionLogsTheCallIdOnce(t *testing.T) {
	var out lockedBuffer
	callID := uuid.MustParse("01a19507-5177-7dc9-bef3-91e32915b768")
	log := slog.New(slog.NewJSONHandler(&out, nil)).With("callId", callID)

	leg := newFakeLeg(media.LawMu)
	model := newFakeModel()
	session, err := New(leg, model, provider.OpenAIProfile(), Config{
		Session:    provider.SessionConfig{Turn: provider.DefaultTurnDetection()},
		BargeGuard: -1,
		NoInput:    -1,
		Logger:     log,
	})
	if err != nil {
		t.Fatalf("new session: %v", err)
	}
	if err := session.Start(t.Context()); err != nil {
		t.Fatalf("start: %v", err)
	}
	session.Close(context.Background())

	var bridged string
	for line := range strings.SplitSeq(out.String(), "\n") {
		if strings.Contains(line, `"msg":"ai call bridged"`) {
			bridged = line
		}
	}
	if bridged == "" {
		t.Fatalf("no bridged line in %q", out.String())
	}
	if n := strings.Count(bridged, `"callId":`); n != 1 {
		t.Errorf("callId appears %d times: %s", n, bridged)
	}
	if !strings.Contains(bridged, `"callId":"`+callID.String()+`"`) {
		t.Errorf("the line does not carry the call's own id: %s", bridged)
	}
}

// A keypress once the ending is armed is still reported to whoever records the
// call, and logged; it just does nothing to the line or the model.
func TestAKeypressAfterTheEndingIsArmedIsStillReported(t *testing.T) {
	session, leg, model := startBridgeWith(t, provider.OpenAIProfile(), Config{
		BargeGuard: -1, NoInput: -1, IsEndingArmed: func() bool { return true },
	})
	awaitBridgeEvent(t, session, EventTypeReady)
	speakForAWhile(t, leg, model, 4)
	leg.holdFrames(50)

	leg.digits <- "7"
	if event := awaitBridgeEvent(t, session, EventTypeDigit); event.Text != "7" {
		t.Errorf("digit = %q", event.Text)
	}
	time.Sleep(50 * time.Millisecond)
	if got := model.recordedInterrupts(); len(got) != 0 {
		t.Errorf("interrupts = %+v, want none", got)
	}
	if got := model.recordedUserText(); len(got) != 0 {
		t.Errorf("user text = %v, want none", got)
	}
}

//
// Audio of a response that was cut off.
//

// The provider goes on streaming a cancelled response for a moment, and those
// chunks arrive after the flush. Queued, they played as the tail of the answer
// the caller had just interrupted (a live call heard 40-80 ms of it each time).
func TestAudioOfAResponseThatWasCutOffIsNotPlayed(t *testing.T) {
	session, leg, model := startBridgeWith(t, provider.OpenAIProfile(),
		Config{BargeGuard: 10 * time.Second, NoInput: -1})
	awaitBridgeEvent(t, session, EventTypeReady)
	speakForAWhile(t, leg, model, 4)

	leg.digits <- "0"
	awaitBridgeEvent(t, session, EventTypeBargeIn)
	before := len(leg.sentFrames())

	// The cancelled response's deltas still in flight.
	model.events <- provider.Event{
		Type: provider.EventTypeAudioDelta, Audio: make([]byte, media.FrameSamples*2*3),
	}
	model.events <- provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: provider.InterruptReasonDTMF}
	awaitBridgeEvent(t, session, EventTypeTurnDone)
	model.events <- provider.Event{
		Type: provider.EventTypeAudioDelta, Audio: make([]byte, media.FrameSamples*2*3),
	}
	time.Sleep(50 * time.Millisecond)
	if got := len(leg.sentFrames()); got != before {
		t.Fatalf("%d frames of a cut-off response reached the caller", got-before)
	}

	// The next turn is a new response and is heard.
	speakForAWhile(t, leg, model, 4)
}

// Speech over the tail of a turn that has finished generating leaves nothing
// to cut off: no response is open, so nothing more is coming, and the fence
// must not wait on a turn to clear it.
func TestABargeInOverAFinishedTurnsTailDoesNotFenceTheNextTurn(t *testing.T) {
	session, leg, model := startBridgeWith(t, provider.OpenAIProfile(),
		Config{BargeGuard: -1, NoInput: -1})
	awaitBridgeEvent(t, session, EventTypeReady)
	speakForAWhile(t, leg, model, 4)
	model.events <- provider.Event{Type: provider.EventTypeResponseDone}
	awaitBridgeEvent(t, session, EventTypeTurnDone)
	leg.holdFrames(20)

	leg.digits <- "0"
	awaitBridgeEvent(t, session, EventTypeBargeIn)
	leg.holdFrames(0)

	// Audio straight after, even before a ResponseStarted, is not dropped.
	before := len(leg.sentFrames())
	model.events <- provider.Event{
		Type: provider.EventTypeAudioDelta, Audio: make([]byte, media.FrameSamples*2*2),
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(leg.sentFrames()) < before+2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := len(leg.sentFrames()); got < before+2 {
		t.Fatalf("only %d of 2 frames reached the caller", got-before)
	}
}
