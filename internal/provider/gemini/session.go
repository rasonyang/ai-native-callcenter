// SPDX-License-Identifier: Apache-2.0

package gemini

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/media"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
	uplink "github.com/rasonyang/ai-native-callcenter/internal/provider/pacer"
	"github.com/rasonyang/ai-native-callcenter/internal/provider/wsconn"
)

// This file is the session's lifecycle and everything the call actor may ask of
// it; events.go is what the service says back and how that becomes the call's
// vocabulary.
//
// Goroutines, and what ends them. There are four, and nothing else:
//
//	goroutine    | owner        | started by         | stops on                 | in-flight work on stop
//	-------------|--------------|--------------------|--------------------------|------------------------
//	read loop    | Session      | Start, after dial  | socket read error/close  | sole closer of Events(); stops the watchdog first, emits CLOSED last
//	pacer        | Session      | Start, once up     | stopping closed          | queued frames discarded, never flushed
//	watchdog     | Session      | Start, after dial  | conn.Done(), or Stop     | waits for a stall in progress; emits nothing once Stop returns
//	keepalive    | wsconn.Conn  | wsconn.Dial        | conn.Done() / write fail | none
//
// No timer outlives a call: Start's own wait for the setup is stopped on every
// path out of it.

const (
	// eventBuffer is how far the consumer may fall behind. The consumer is a
	// per-call actor, so it should never come close, but this service delivers
	// a whole sentence of audio in a handful of frames and the room is cheap.
	eventBuffer = 256

	// firstAudioTimeout bounds the wait between a turn being announced (or a
	// tool result being sent) and the first of it arriving; deltaStallTimeout
	// bounds a gap in the middle of one. Both are the removed client's values,
	// kept because nothing measured since says they are wrong: the downlink
	// runs faster than real time, so a gap of seconds is a stall rather than the
	// model thinking, while a reply to a tool result can take a moment to start.
	firstAudioTimeout = 4 * time.Second
	deltaStallTimeout = 4 * time.Second

	// closeTimeout bounds the wait for the read loop to end after the socket is
	// closed. Every caller passes a context with no deadline in it, so the bound
	// has to be this client's own.
	closeTimeout = 2 * time.Second

	// queueDepth is how many 20 ms frames of caller audio may wait for a stalled
	// socket: two seconds. Uplink writes were once measured blocking for seconds
	// (never reproduced on gemini-4-live, whose 20 minute probe saw no write over
	// 21 ms); what the queue is for is that rare stall. Deeper would deliver the
	// caller's words long after the conversation has moved on, and the frames
	// past it are dropped, oldest first, rather than ever blocking the media
	// path.
	queueDepth = 100
	// framesPerTick is below one, which the shared pacer reads as "the whole
	// queue": this service takes audio as fast as it is given (a burst and a
	// paced stream were measured transcribing identically), so a tick after a
	// stall writes everything that waited instead of catching up one frame at a
	// time.
	framesPerTick = 0

	// requestIDHeader is where an upgrade answer may carry the request id the
	// vendor's support answers from. It has not been recorded for this
	// endpoint; an absent header is an empty id and harmless.
	requestIDHeader = "X-Goog-Request-Id"
)

// How a session ended, for the one line logged when it does.
const (
	outcomeCleanClose     = "CLOSED_CLEAN"
	outcomeClosedByServer = "CLOSED_BY_SERVER"
	outcomeConnectionLost = "CONN_LOST"
)

// rejectedOutcome names the close code: 1007 is a field this client should not
// have sent, 1008 a model or a credential.
func rejectedOutcome(code int) string { return fmt.Sprintf("REJECTED(%d)", code) }

// errClosedDuringStart is what Start returns when Close ended the session
// before it was up.
var errClosedDuringStart = errors.New("gemini: the session was closed while it was starting")

// ErrLineOverToolCall is what SpeakText answers while a tool call is waiting
// for its result and the line does not end the call. On this service any turn
// from this side over a pending call cancels it, and the result is then
// dropped: a line said meanwhile (the wait line of a slow tool) would cost the
// conversation the answer it was covering for.
var ErrLineOverToolCall = errors.New(
	"gemini: a line cannot be said while a tool call waits for its result; it would cancel the call")

// callState is what became of a tool call this client settled without a
// conversation turn: its result was sent, or it was withdrawn.
type callState uint8

const (
	callAnswered callState = iota + 1
	callWithdrawn
)

// pendingCall is a tool call the service is waiting on.
type pendingCall struct {
	name       string
	isAnswered bool
	output     string
}

// Session is one conversation with the service.
type Session struct {
	profile provider.Profile
	apiKey  string
	log     *slog.Logger

	events chan provider.Event
	// quota is this session's side of the provider's quota (provider/quota.go).
	quota provider.Quota

	// ready closes when the service has accepted the setup, which is the one
	// thing that must happen before anything else may be sent.
	ready     chan struct{}
	readyOnce sync.Once

	// stopping closes when the session has begun ending, whoever decided it.
	// Every send is gated on it, so nothing can be written once the socket has
	// been told the session is over.
	stopping  chan struct{}
	stopOnce  sync.Once
	closeOnce sync.Once
	// readDone closes when the read loop has ended. It is closed BEFORE the
	// event channel is, so a Close called from the goroutine draining events
	// never waits on itself.
	readDone chan struct{}

	// sendMu orders the transition to stopping against every write: a frame is
	// only written by a holder that has just seen the session still running.
	sendMu sync.Mutex

	// loopMu serialises everything that turns what the service said into
	// events: the read loop's dispatch of one frame, and the watchdog's stall.
	// It is held while emitting, so the two never interleave their events. The
	// methods the call actor calls never take it (they run on the goroutine
	// that drains Events, and the emitter may be waiting for it to drain).
	loopMu sync.Mutex

	// isTurnOpen is true between the first output of a turn and it ending,
	// however it ended. isAnswerOwed is true between a tool result going out and
	// the model producing anything in reply. Together they are what the
	// watchdog asks about.
	isTurnOpen   atomic.Bool
	isAnswerOwed atomic.Bool

	// conn is set once, by Start, before any goroutine that reads it runs.
	conn *wsconn.Conn
	dog  *provider.Watchdog

	mu         sync.Mutex
	cfg        provider.SessionConfig
	isStarted  bool
	pacer      *uplink.Pacer
	startError error
	handshake  provider.Handshake
	terminal   string

	// The turn in progress (events.go). isFenced says the rest of the turn is
	// not for the caller any more and is dropped; isPreempted says this client
	// is the one ending it, for preemptReason. isLineOwed says the next turn is
	// the line SpeakText asked for. isTailPossible says the service finished a
	// turn and nothing has been said to it since, so audio that still arrives is
	// the end of that turn, not the start of another. isDropping says output is
	// not wanted until the service marks a boundary or something is said to it.
	isFenced       bool
	isPreempted    bool
	preemptReason  provider.InterruptReason
	isLineOwed     bool
	isTailPossible bool
	isDropping     bool

	// said is the model's words of the turn open, and isMimeWarned that a
	// foreign audio format was already reported. Both belong to loopMu.
	said         strings.Builder
	isMimeWarned bool
	// oddByte is the first half of a sample that ended an audio frame, kept
	// when hasOddByte (whole16); it belongs to loopMu.
	oddByte        byte
	hasOddByte     bool
	isGoAwayLogged bool

	// The tool calls the service is waiting on, in the order it made them, and
	// what became of the ones that are settled. A call is answered with the
	// whole set the service knew of when the result arrived.
	calls     map[string]*pendingCall
	callOrder []string
	settled   map[string]callState

	// Deadlines and the wait for setup, held as fields so a test need not wait
	// seconds for behaviour that is measured in seconds on a real call.
	firstAudioDeadline time.Duration
	deltaStallDeadline time.Duration
	setupWait          time.Duration

	// ticks is the pacer's cadence. Production fills it with a ticker in Start;
	// a test sets it beforehand and drives the pacer a tick at a time. paced
	// reports each tick dealt with. uplinkWrite replaces the socket write a
	// test makes stall. All are nil on a call.
	ticks       <-chan time.Time
	paced       chan struct{}
	stopTicker  func()
	uplinkWrite func([]byte) error
}

// New builds a session for a profile. The credential is read from the
// environment named by the profile, so a missing key fails here rather than
// mid-call.
func New(profile provider.Profile, log *slog.Logger, opts ...provider.Option) (provider.VoiceSession, error) {
	session, err := newSession(profile, log, opts...)
	if err != nil {
		return nil, err
	}
	return session, nil
}

// newSession is New without the interface, for this package and its tests.
func newSession(profile provider.Profile, log *slog.Logger, opts ...provider.Option) (*Session, error) {
	apiKey := os.Getenv(profile.APIKeyEnv)
	if apiKey == "" {
		return nil, fmt.Errorf("provider %s: %s is not set", profile.Name, profile.APIKeyEnv)
	}
	if log == nil {
		log = slog.Default()
	}
	options := provider.ApplyOptions(opts)
	return &Session{
		profile: profile,
		apiKey:  apiKey,
		log:     log.With("provider", profile.Name, "model", model),
		quota:   provider.NewQuota(profile.Name, requestIDHeader, options.Meter, profile.DialBudget()),

		events:   make(chan provider.Event, eventBuffer),
		ready:    make(chan struct{}),
		stopping: make(chan struct{}),
		readDone: make(chan struct{}),

		calls:   map[string]*pendingCall{},
		settled: map[string]callState{},

		firstAudioDeadline: firstAudioTimeout,
		deltaStallDeadline: deltaStallTimeout,
		setupWait:          profile.DialBudget(),
	}, nil
}

// Session satisfies the one interface above this package, and says what its
// upgrade was answered with to aicc doctor. It implements neither
// provider.QuietToolAnswerer nor provider.CallerTurnController: the first is
// absent until a quiet tool result has been probed on this service, the second
// belongs to a profile that controls interruption itself.
var (
	_ provider.VoiceSession      = (*Session)(nil)
	_ provider.HandshakeReporter = (*Session)(nil)
)

func (s *Session) Events() <-chan provider.Event { return s.events }

// Handshake is what the service answered this session's upgrade with; empty
// before Start has connected.
func (s *Session) Handshake() provider.Handshake {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.handshake
}

// Start connects, configures the session and waits for the service to accept
// it, then asks for the opening turn.
//
// The service says nothing unprompted, and the bot answers the telephone, so
// something is always asked for: a flow with a line of its own asks for that
// line as words to repeat, a flow without one asks for a turn with nothing in
// it, which the model answers by greeting from its instructions.
func (s *Session) Start(ctx context.Context, cfg provider.SessionConfig) error {
	// The client passes audio through: whatever the call converts to is what
	// goes up and what is played, so a format this service does not take is a
	// wiring mistake, said before anything is dialled. An unset format (a
	// zero rate) is left to the profile's.
	if err := checkFormats(cfg); err != nil {
		return err
	}
	voice := cfg.Voice
	if voice == "" {
		voice = s.profile.Voice
	}
	s.mu.Lock()
	s.cfg = cfg
	s.mu.Unlock()

	setup, err := buildSetup(setupParams{
		Instructions:      cfg.Instructions,
		Voice:             voice,
		Tools:             cfg.Tools,
		LanguageCodes:     transcriptionLanguageCodes(cfg.Language),
		Temperature:       cfg.Temperature,
		SilenceDurationMs: cfg.Turn.SilenceMs,
	})
	if err != nil {
		return err
	}

	headers := http.Header{}
	headers.Set(apiKeyHeader, s.apiKey)
	endpoint := s.profile.Endpoint
	if endpoint == "" {
		endpoint = defaultEndpoint
	}
	conn, err := wsconn.Dial(ctx, endpoint, headers, s.profile.DialBudget(), s.log)
	if err != nil {
		return s.quota.Refused(ctx, s.log, nil, err)
	}
	handshake := s.quota.Upgraded(conn.Header())

	// The connection is published and the goroutines started in one step that
	// Close cannot fall in the middle of: either Close has begun and the
	// connection is dropped here, or it will find it all in place.
	s.mu.Lock()
	if s.hasStopBegun() {
		s.mu.Unlock()
		conn.Close()
		return errClosedDuringStart
	}
	s.conn = conn
	s.handshake = handshake
	s.isStarted = true
	if id := handshake.RequestID; id != "" {
		s.log = s.log.With("requestId", id)
	}
	s.dog = provider.NewWatchdog(provider.WatchdogConfig{
		FirstAudioDeadline: s.firstAudioDeadline,
		DeltaStallDeadline: s.deltaStallDeadline,
		Done:               conn.Done(),
		IsResponseOpen:     s.isResponseDue,
		OnStall:            s.onTurnStalled,
	})
	s.mu.Unlock()
	s.log.Info("provider session opening",
		append([]any{"endpoint", endpoint}, handshake.LogAttrs()...)...)
	go s.readLoop()
	go s.dog.Run()

	if err := s.sendFrame(setup); err != nil {
		conn.Close()
		return s.quota.Refused(ctx, s.log, conn.Header(), fmt.Errorf("configure the session: %w", err))
	}

	// Nothing may be sent until the setup has been answered. A frame ahead of
	// setupComplete is not read, and a setup the service will not have is
	// answered by closing the socket with a code, not by saying so.
	timer := time.NewTimer(s.setupWait)
	defer timer.Stop()
	select {
	case <-s.ready:
	case <-ctx.Done():
		conn.Close()
		return ctx.Err()
	case <-s.stopping:
		conn.Close()
		return errClosedDuringStart
	case <-timer.C:
		// What the service said is read before the socket is closed: the read
		// loop reports the close itself as a failure, and a session that simply
		// did not open in time must read as a TIMEOUT.
		err := s.failure()
		conn.Close()
		if err != nil {
			return s.quota.Refused(ctx, s.log, conn.Header(), fmt.Errorf("session refused: %w", err))
		}
		return s.quota.Refused(ctx, s.log, conn.Header(),
			provider.StartTimedOut("the provider did not answer the setup"))
	}
	if err := s.failure(); err != nil {
		conn.Close()
		return s.quota.Refused(ctx, s.log, conn.Header(), fmt.Errorf("session refused: %w", err))
	}

	// SessionConfig.OpeningGate: the first turn is asked for only once the
	// caller's media path is up. The setup is done, so this wait is not part of
	// the setup deadline; the uplink starts after it, as without a gate.
	if err := provider.AwaitOpeningGate(ctx, cfg.OpeningGate, conn.Done()); err != nil {
		conn.Close()
		return fmt.Errorf("wait to greet: %w", err)
	}
	if err := s.openTheCall(cfg); err != nil {
		conn.Close()
		return err
	}

	// A ticker rather than a sleeping loop: its period is absolute, so a tick
	// the pacer was late for is a tick missed rather than a frame queued behind
	// one.
	ticks := s.ticks
	stopTicker := s.stopTicker
	if ticks == nil {
		ticker := time.NewTicker(provider.FrameInterval)
		ticks = ticker.C
		stopTicker = ticker.Stop
	}
	var scratch []byte
	pacer := uplink.New(uplink.Config{
		Ticks:    ticks,
		Stopping: s.stopping,
		Write:    s.uplinkWriter(),
		// Run is the only caller of Encode and a write is done with the bytes
		// when it returns, so one buffer serves every frame of the call.
		Encode: func(pcm []byte) []byte {
			scratch = appendAudioFrame(scratch[:0], pcm)
			return scratch
		},
		Depth:      queueDepth,
		MaxPerTick: framesPerTick,
		StopTicker: stopTicker,
		Ticked:     s.paced,
	})
	s.mu.Lock()
	if s.hasStopBegun() {
		s.mu.Unlock()
		if stopTicker != nil {
			stopTicker()
		}
		conn.Close()
		return errClosedDuringStart
	}
	s.pacer = pacer
	s.mu.Unlock()
	go pacer.Run()
	return nil
}

// checkFormats refuses audio formats other than the ones this service speaks:
// 16-bit linear at 8 kHz up and at 24 kHz down.
func checkFormats(cfg provider.SessionConfig) error {
	if f := cfg.InputFormat; f.RateHz != 0 && (f.Encoding != media.EncodingPCM16 || f.RateHz != inputRateHz) {
		return fmt.Errorf("gemini: caller audio must be PCM16 at %d Hz, not %s", inputRateHz, f)
	}
	if f := cfg.OutputFormat; f.RateHz != 0 && (f.Encoding != media.EncodingPCM16 || f.RateHz != outputRateHz) {
		return fmt.Errorf("gemini: model audio is PCM16 at %d Hz, not %s", outputRateHz, f)
	}
	return nil
}

// openTheCall asks for the first turn. The words of a flow's own line are NOT
// reported from here: the model transcribes its own speech, so the greeting is
// announced when it is said, by the read loop, in the words actually spoken.
func (s *Session) openTheCall(cfg provider.SessionConfig) error {
	var frame []byte
	var err error
	if cfg.OpeningText == "" {
		frame, err = buildOpeningTurn()
	} else {
		frame, err = buildTextTurn(provider.SayExactly(cfg.OpeningText, cfg.Language))
	}
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.noteStimulusLocked()
	s.mu.Unlock()
	if err := s.sendFrame(frame); err != nil {
		return fmt.Errorf("open the call: %w", err)
	}
	return nil
}

// uplinkWriter is what the pacer writes with: the socket, or a test's stand-in.
func (s *Session) uplinkWriter() func([]byte) error {
	if s.uplinkWrite != nil {
		return s.uplinkWrite
	}
	return s.sendFrame
}

// SendAudio hands one frame of caller audio (PCM16 at 8 kHz) to the pacer and
// returns.
//
// It never blocks on the socket. What feeds it is the media path, and a stalled
// write there is audio lost in both directions. The frame is copied because it
// is not ours: the call's converter writes the next one into the same buffer.
func (s *Session) SendAudio(audio []byte) error {
	select {
	case <-s.stopping:
		return wsconn.ErrSessionClosed
	default:
	}
	s.mu.Lock()
	pacer := s.pacer
	s.mu.Unlock()
	if pacer == nil {
		return wsconn.ErrSessionClosed
	}
	if err := pacer.WriteError(); err != nil {
		return err
	}
	pacer.Push(append([]byte(nil), audio...))
	return nil
}

// SendUserText puts something the caller did, but did not say, into the
// conversation as a user turn and asks the model to answer it. A turn from this
// side pre-empts whatever the model is saying and cancels a tool call that is
// waiting for its result, so those are settled here, not left for the service
// to report.
func (s *Session) SendUserText(text string) error {
	if text == "" {
		return nil
	}
	frame, err := buildTextTurn(text)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.preemptLocked(provider.InterruptReasonSystem)
	s.withdrawCallsLocked()
	s.noteStimulusLocked()
	s.mu.Unlock()
	return s.sendFrame(frame)
}

// SpeakText says a line the flow chose.
//
// The service takes words to repeat, not words to speak, so this is best effort
// by construction: the same demand (provider.SayExactly) that every other
// engine here is given when it can only be directed. It PRE-EMPTS, measured: a
// user turn with turnComplete stops whatever is being said. It does NOT queue:
// a second line replaces the first, because both say what should come next.
//
// A line that does not end the call is refused while a tool call waits for its
// result (ErrLineOverToolCall): the turn would cancel the call. A closing line
// is said regardless; the conversation is over and the call's result with it.
//
// Nothing is emitted here: this is normally called from the goroutine draining
// Events, and emitting would deadlock the call.
func (s *Session) SpeakText(text string, isClosing bool) error {
	if text == "" {
		return nil
	}
	s.mu.Lock()
	language := s.cfg.Language
	if s.hasUnsentCallsLocked() && !isClosing {
		s.mu.Unlock()
		return ErrLineOverToolCall
	}
	s.mu.Unlock()

	frame, err := buildTextTurn(provider.SayExactly(text, language))
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.preemptLocked(provider.InterruptReasonSystem)
	s.withdrawCallsLocked()
	s.isLineOwed = true
	s.noteStimulusLocked()
	s.mu.Unlock()
	return s.sendFrame(frame)
}

// SendToolResult answers one function call.
//
// The service waits on every call it made, and a result may answer several in
// one frame, which is the shape that was recorded working. So the results of
// the calls known when this one arrives go out together once each has an
// answer; a call that arrives after that is answered by itself.
//
// A result for a call that was cancelled (the caller spoke over it, or a turn
// of ours did) is dropped and logged and never sent: the service gives a
// cancelled id no reaction, and the call's own turn is already over. The
// answer asks for the turn that speaks it by existing; no separate request is
// made.
func (s *Session) SendToolResult(toolCallID, output string) error {
	s.mu.Lock()
	call, isPending := s.calls[toolCallID]
	if !isPending {
		state := s.settled[toolCallID]
		s.mu.Unlock()
		switch state {
		case callWithdrawn:
			s.log.Info("a tool result arrived for a call that was cancelled; it is not sent",
				"toolCallId", toolCallID)
			return nil
		case callAnswered:
			return fmt.Errorf("gemini: tool call %q has already been answered", toolCallID)
		default:
			s.log.Warn("a tool result arrived for a call the service never made; it is not sent",
				"toolCallId", toolCallID)
			return fmt.Errorf("gemini: no tool call %q is waiting for a result", toolCallID)
		}
	}
	if call.isAnswered {
		s.mu.Unlock()
		return fmt.Errorf("gemini: tool call %q has already been answered", toolCallID)
	}
	call.isAnswered, call.output = true, output

	results := make([]toolResult, 0, len(s.callOrder))
	for _, id := range s.callOrder {
		pending := s.calls[id]
		if !pending.isAnswered {
			s.mu.Unlock()
			return nil
		}
		results = append(results, toolResult{ID: id, Name: pending.name, Output: pending.output})
	}
	for _, result := range results {
		delete(s.calls, result.ID)
		s.settled[result.ID] = callAnswered
	}
	s.callOrder = nil
	s.noteStimulusLocked()
	s.mu.Unlock()

	frame, err := buildToolResponse(results)
	if err != nil {
		return err
	}
	// The model now owes the conversation something, speech or another call,
	// and until it produces one there is no turn for the watchdog to watch.
	// Said before the frame is written, never after: the reply can be read, and
	// its first output clear the debt, before the write even returns.
	s.isAnswerOwed.Store(true)
	s.dog.Signal(provider.WatchResponseStarted)
	if err := s.sendFrame(frame); err != nil {
		s.isAnswerOwed.Store(false)
		return err
	}
	return nil
}

// UpdateInstructions replaces the standing instructions with one contextUpdate
// frame: no acknowledgement, no model turn, applied from the next reply, also
// when a toolResponse follows it at once (all measured on gemini-4-live). The
// frames go out in the order they are asked for.
func (s *Session) UpdateInstructions(text string) error {
	frame, err := buildInstructionUpdate(text)
	if err != nil {
		return err
	}
	return s.sendFrame(frame)
}

// Interrupt handles barge-in.
//
// The caller's own speech needs nothing sent and nothing remembered: the
// service hears them, stops on its own and says so (interrupted), and that
// frame is where the interruption is reported from.
//
// A keypress or an application decision has nowhere to go. There is no cancel
// primitive on this protocol; the only way to stop a turn is to start another,
// and doing that from here would put words into the conversation nobody asked
// for. So the turn is fenced instead: the rest of its audio is dropped
// rather than played, and when the service ends it, it is reported as the
// interruption it was (with this reason), not as a response that ran to
// completion. A cue that follows (SendUserText, as for a keypress) pre-empts
// the turn for real. With no turn open there is nothing to fence: a finished
// turn's tail is the call's own queue to flush.
//
// playedMs is logged and nothing more: no frame says how much the caller heard.
func (s *Session) Interrupt(reason provider.InterruptReason, playedMs int) error {
	if reason == provider.InterruptReasonSpeech {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.isTurnOpen.Load() || s.isFenced {
		return nil
	}
	s.isFenced = true
	s.isPreempted, s.preemptReason = true, reason
	s.log.Debug("stopping the turn", "reason", reason, "playedMs", playedMs)
	return nil
}

// Close ends the session, once, however many things decide it at the same
// moment, and from any state: before Start, during it, or after.
//
// The order is the whole of it: stopping closes first, so the pacer exits and
// every other send starts refusing, and only then is the socket closed, which
// sends the close frame; on this protocol the WebSocket close IS the goodbye.
func (s *Session) Close(ctx context.Context) error {
	s.closeOnce.Do(func() {
		s.beginStop()
		s.mu.Lock()
		conn, pacer, isStarted := s.conn, s.pacer, s.isStarted
		s.mu.Unlock()
		if conn == nil {
			s.setOutcome(outcomeCleanClose)
			return
		}
		if pacer != nil {
			select {
			case <-pacer.Stopped():
			case <-time.After(time.Second):
				s.log.Warn("the uplink did not stop promptly")
			}
		}
		if s.isSocketGone() {
			s.setOutcome(outcomeConnectionLost)
		} else {
			s.setOutcome(outcomeCleanClose)
		}
		// One close frame, from here and nowhere else.
		conn.Close()
		if isStarted {
			s.awaitReadLoop(ctx)
		}

		var stats uplink.Stats
		if pacer != nil {
			stats = pacer.Stats()
		}
		s.log.Info("provider session finished", "outcome", s.outcome(),
			"framesSent", stats.FramesSent, "framesDropped", stats.FramesDropped)
	})
	return nil
}

//
// Stopping.
//

// beginStop is the one transition, owned by one Once: after it no frame can be
// written at all.
func (s *Session) beginStop() {
	s.stopOnce.Do(func() {
		s.sendMu.Lock()
		close(s.stopping)
		s.sendMu.Unlock()
	})
}

func (s *Session) hasStopBegun() bool {
	select {
	case <-s.stopping:
		return true
	default:
		return false
	}
}

// isSocketGone reports whether the read loop has already ended, which is the
// only way there is nothing left to close.
func (s *Session) isSocketGone() bool {
	select {
	case <-s.readDone:
		return true
	default:
		return false
	}
}

// awaitReadLoop waits for the session to finish ending, on this client's own
// bound: nothing that goes wrong here may hold a phone call open.
func (s *Session) awaitReadLoop(ctx context.Context) {
	timer := time.NewTimer(closeTimeout)
	defer timer.Stop()
	select {
	case <-s.readDone:
	case <-ctx.Done():
	case <-timer.C:
		s.log.Warn("the provider session did not finish ending promptly")
	}
}

// setOutcome records how the session ended. The first answer stands: whatever
// decided it first is what happened, and everything after that is a
// consequence of it.
func (s *Session) setOutcome(outcome string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.terminal == "" {
		s.terminal = outcome
	}
}

func (s *Session) outcome() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.terminal
}

//
// Writing.
//

// sendFrame writes one already-encoded frame, unless the session has begun
// ending. The check and the write are under one lock, which is what makes
// "nothing after the close" true rather than likely.
func (s *Session) sendFrame(data []byte) error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()

	select {
	case <-s.stopping:
		return wsconn.ErrSessionClosed
	default:
	}
	s.mu.Lock()
	conn := s.conn
	s.mu.Unlock()
	if conn == nil {
		return wsconn.ErrSessionClosed
	}
	return conn.Send(data)
}

// failure is why the session could not be started, if it could not.
func (s *Session) failure() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.startError
}

// finishStart releases Start, recording the first failure if there was one.
func (s *Session) finishStart(err error) {
	s.readyOnce.Do(func() {
		if err != nil {
			s.mu.Lock()
			s.startError = err
			s.mu.Unlock()
		}
		close(s.ready)
	})
}

//
// What the call actor's verbs leave behind for the read loop. Every one of
// these is called with mu held.
//

// preemptLocked records that this client is ending the turn now open, for
// reason, and fences off the rest of it. With no turn open there is nothing to
// replace, and an earlier reason stands: a keypress that is then spoken to the
// model is still the keypress.
func (s *Session) preemptLocked(reason provider.InterruptReason) {
	if !s.isTurnOpen.Load() || s.isPreempted {
		return
	}
	s.isFenced = true
	s.isPreempted, s.preemptReason = true, reason
}

// noteStimulusLocked records that something has been said to the service, so
// whatever it produces next is a turn of its own and not the tail of the last.
func (s *Session) noteStimulusLocked() {
	s.isTailPossible = false
	s.isDropping = false
}

func (s *Session) hasUnsentCallsLocked() bool { return len(s.calls) > 0 }

// withdrawCallsLocked settles every call whose result has not gone out as
// cancelled: the turn they belong to is gone, and the service gives their ids
// no reaction.
func (s *Session) withdrawCallsLocked() {
	for id := range s.calls {
		s.settled[id] = callWithdrawn
		delete(s.calls, id)
	}
	s.callOrder = nil
}

// isResponseDue is what the watchdog asks: whether the model owes the caller
// anything, a turn it is in the middle of or the answer to a tool result it has
// not begun.
func (s *Session) isResponseDue() bool {
	return s.isTurnOpen.Load() || s.isAnswerOwed.Load()
}

// closeEvent is a close frame as an error event, so a refusal said in one is
// classified like any other (provider.Quota.RefusedMidCall).
type closeEvent struct {
	code int
	text string
}

func (e closeEvent) Error() string        { return fmt.Sprintf("close %d %s", e.code, e.text) }
func (e closeEvent) EventCode() string    { return fmt.Sprint(e.code) }
func (e closeEvent) EventMessage() string { return strings.TrimSpace(e.text) }
