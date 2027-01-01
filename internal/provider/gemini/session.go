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
// Goroutines, and what ends them. The long-lived ones:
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
	// firstAudioTimeout bounds the wait between a turn being announced (or a
	// tool result being sent) and the first of it arriving; deltaStallTimeout
	// bounds a gap in the middle of one.
	//
	// The first is 4 s: on a direct route (2026-12-04) every ask this client
	// makes (the opening, a cue, a line, a tool result) was answered in 0.5 to
	// 1.3 s. The mid-turn gap was at most 3.0 s over 54 turns.
	firstAudioTimeout = 4 * time.Second
	deltaStallTimeout = 4 * time.Second

	// closeTimeout bounds the whole of Close: the uplink stopping, the socket
	// closing and the read loop ending, together. A caller may pass a context
	// with no deadline in it, so the bound has to be this client's own,
	// whatever a socket write is doing.
	closeTimeout = 2 * time.Second

	// turnEndHold is how long a turn whose generation has finished waits for the
	// service's own end of it (turnComplete) before ending anyway. The two usually
	// arrive together; the wait is for words that trail the audio, which must be
	// in the turn's final transcript (the consumer judges the turn on it when the
	// turn ends). Short, because the turn's end gates the call's armed endings.
	turnEndHold = 300 * time.Millisecond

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
	// vendor's support answers from. A live round (2026-12-03) found the
	// service sends none on this endpoint. An absent header is an empty id and
	// harmless, so a failed start is logged without one. Set-Cookie and
	// Server-Timing are deliberately not read.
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

// settledCall remembers a settled call: its name, for the one log line a result
// that arrives for a withdrawn call gets.
type settledCall struct {
	state    callState
	name     string
	isLogged bool
}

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

	// loopMu serialises everything that turns what the service said into
	// events: the read loop's dispatch of one frame, the watchdog's stall and
	// the hold's timer. It is held while emitting, so they never interleave
	// their events. The methods the call actor calls never take it (they run on
	// the goroutine that drains Events, and the emitter may be waiting for it
	// to drain).
	loopMu sync.Mutex

	// isTurnOpen is true between the first output of a turn and it ending,
	// however it ended. isAnswerOwed is true between a tool result or a request
	// for a turn (the opening, a cue, a line) going out and the model producing
	// anything in reply. Together they are what the watchdog asks about.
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
	// What is withheld while the opening line is being said (see Start): the
	// flow's tools and its instructions. releaseContext sends both, in one
	// contextUpdate, when the opening turn is over. hasWithheld is the state; a
	// flow with no line or no tools withholds nothing. An UpdateInstructions
	// meanwhile replaces withheldInstructions. ctxMu orders the two writers of
	// context frames (releaseContext, UpdateInstructions) so an older frame never
	// lands after a newer one.
	withheldTools        []provider.ToolSpec
	withheldInstructions string
	hasWithheld          bool
	ctxMu                sync.Mutex
	handshake            provider.Handshake
	terminal             string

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

	// callerStartedAt is when voice activity last reported the caller starting.
	// Gemini names no item to attach it to, and the service sends one whole
	// transcript when the utterance ends, so the latest start is the start of
	// the next transcript. Cleared when a transcript carries it (#587).
	//
	// One slot, not a queue. A start that gets no transcript (a cough, line
	// noise, an empty transcription) is replaced by the next start instead of
	// leaving every later line one utterance off, marked as transcribed after
	// a reaction that came before it was said. The limit: a second start that
	// arrives before the first utterance's transcript gives the first line the
	// second start and the second none. The service has not been seen sending
	// frames in that order, and a wrong start on one line is the smaller error.
	callerStartedAt time.Time

	// callerStoppedAt is when voice activity last reported the caller stopping.
	// It rides with the next final transcript as the end of the words, so a
	// response that began while the caller was still speaking is not read as a
	// reaction to them (#1060). Cleared when a transcript carries it, and by a
	// new start, whose end it cannot be. Zero when the transcript arrived
	// before ACTIVITY_END, and then the comparison falls back to the start.
	callerStoppedAt time.Time

	// isAfterCut and isAfterCall say the words that arrive now belong to a turn
	// that was cut (interrupted) or that ended in a tool call: they open nothing.
	// Both end at the next boundary, stimulus or turn.
	isAfterCut  bool
	isAfterCall bool
	// heldWords are words that arrived with no turn open and nothing to attach
	// them to: they wait for the audio or call that opens the turn they belong
	// to, and are dropped at the next stimulus.
	heldWords string

	// isHeld says the service finished generating the turn open (generationComplete)
	// and its own end (turnComplete) is awaited, a short bounded time, so that
	// words which trail the audio are in the turn's final transcript;
	// isHoldReleased says something was said to the service meanwhile, so the
	// turn ends now. holdTimer is the bound. endHold is its length.
	isHeld         bool
	isHoldReleased bool
	holdTimer      *time.Timer
	endHold        time.Duration
	// isTornDown (loopMu) is set by the read loop on its way out, after which
	// the hold's timer emits nothing.
	isTornDown bool

	// The service ends each of its turns with one turnComplete. owesComplete says
	// the newest turn has not sent its own yet, staleCompletes how many are still
	// to come for turns this client already ended, which are swallowed so they do
	// not end a later turn. A turn ended in a tool call owes none until the
	// reply to the result ends: the service holds it open meanwhile.
	owesComplete   bool
	staleCompletes int
	isOwedByClient bool
	isMimeWarned   bool
	said           strings.Builder
	oddByte        byte
	hasOddByte     bool
	isGoAwayLogged bool

	// The tool calls the service is waiting on, in the order it made them, and
	// what became of the ones that are settled. A call is answered with the
	// whole set the service knew of when the result arrived.
	calls     map[string]*pendingCall
	callOrder []string
	settled   map[string]*settledCall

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
	// contextWrite replaces the write of the update that follows the opening, so
	// a test can fail it.
	contextWrite func([]byte) error

	// clock, when set, replaces time.Now in tests.
	clock func() time.Time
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

		events:   make(chan provider.Event, provider.EventBuffer),
		ready:    make(chan struct{}),
		stopping: make(chan struct{}),
		readDone: make(chan struct{}),

		calls:   map[string]*pendingCall{},
		settled: map[string]*settledCall{},

		endHold:            turnEndHold,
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

func (s *Session) now() time.Time {
	if s.clock != nil {
		return s.clock()
	}
	return time.Now()
}

// Start connects, configures the session and waits for the service to accept
// it, then asks for the opening turn.
//
// The service says nothing unprompted, and the bot answers the telephone, so
// something is always asked for: a flow with a line of its own asks for that
// line as words to repeat, a flow without one asks with a short cue (never an
// empty turn, which the service ignores on a short instruction), which the
// model answers by greeting from its instructions.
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
	// A flow whose first turn is a line of its own is opened WITHOUT its tools and
	// WITHOUT its instructions. Measured 2026-12-04 on gemini-4-live: offered a
	// tool its entry phase says to call first, the model's first act was that
	// call in 18 of 18 sessions and the line was never said; with the tools
	// removed alone it said the line as written in only part of the sessions (the
	// flow's instructions made it greet in its own words instead), and with both
	// removed it said it as written in every one. So the setup carries a neutral
	// one-line instruction, and the flow's instructions and tools follow in one
	// contextUpdate when the opening turn is over (releaseContext). A flow with
	// no line, or with no tools, is set up with both.
	setupTools, setupInstructions := cfg.Tools, cfg.Instructions
	s.mu.Lock()
	s.cfg = cfg
	if cfg.OpeningText != "" && len(cfg.Tools) > 0 {
		setupTools, setupInstructions = nil, openingInstructions(cfg.Language)
		s.withheldTools, s.withheldInstructions, s.hasWithheld = cfg.Tools, cfg.Instructions, true
	}
	s.mu.Unlock()

	setup, err := buildSetup(setupParams{
		Instructions:      setupInstructions,
		Voice:             voice,
		Tools:             setupTools,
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
	dialStart := s.now()
	conn, err := wsconn.Dial(ctx, endpoint, headers, s.profile.DialBudget(), s.log)
	if err != nil {
		return s.quota.Refused(ctx, s.log, nil, err)
	}
	dialDuration := s.now().Sub(dialStart)
	handshake := s.quota.Upgraded(conn.Header())
	handshake.DialDuration = dialDuration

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

	confirmStart := s.now()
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
	confirmDuration := s.now().Sub(confirmStart)
	s.mu.Lock()
	s.handshake.ConfirmDuration = confirmDuration
	s.mu.Unlock()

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
		frame, err = buildOpeningTurn(cfg.Language)
	} else {
		frame, err = buildTextTurn(provider.SayExactly(cfg.OpeningText, cfg.Language))
	}
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.noteStimulusLocked()
	s.expectTurnLocked()
	s.mu.Unlock()
	return s.sendAsked(frame, "open the call")
}

// expectTurnLocked records that this client has asked the model for a turn (the
// opening, a cue, a line) and that the model owes one. Called with mu held;
// the watchdog is told by sendAsked, once the lock is gone.
func (s *Session) expectTurnLocked() {
	s.isOwedByClient = true
	s.isAnswerOwed.Store(true)
}

// sendAsked writes a frame that asks for a turn and puts the watchdog on the
// answer, as provider.Realtime does for a response it requested: without it a
// service that takes the request and goes silent leaves the call in dead air
// with nothing to say why. Only a turn this side asked for is watched. A caller
// who does not speak, a held opening gate and a tool that runs for minutes are
// none of them an owed answer, and nothing arms the watchdog for them. The
// signal precedes the write, never follows it: the reply can be read before the
// write returns.
func (s *Session) sendAsked(frame []byte, what string) error {
	s.dog.Signal(provider.WatchResponseStarted)
	if err := s.sendFrame(frame); err != nil {
		s.mu.Lock()
		if s.isOwedByClient {
			s.isOwedByClient = false
			s.isAnswerOwed.Store(false)
		}
		s.mu.Unlock()
		if what == "" {
			return err
		}
		return fmt.Errorf("%s: %w", what, err)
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
	// A cue is not a line: a line asked for earlier that has not begun is not
	// this turn's, and a turn that begins now is not that line.
	s.isLineOwed = false
	s.noteStimulusLocked()
	s.expectTurnLocked()
	s.mu.Unlock()
	return s.sendAsked(frame, "")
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
	s.expectTurnLocked()
	s.mu.Unlock()
	return s.sendAsked(frame, "")
}

// SendToolResult answers one function call.
//
// The service waits on every call it made, and a result may answer several in
// one frame, which is the shape that was recorded working. So the results of
// the calls known when this one arrives go out together once each has an
// answer; a call that arrives after that is answered by itself.
//
// A result for a call that was cancelled (the caller spoke over it, or a turn
// of ours did) is dropped and never sent, and nil is returned: the service gives
// a cancelled id no reaction, and the call's own turn is already over. The
// consequence is the caller's to know: the flow RAN the tool (its side effects
// happened), and the model never saw the result. One line per such call is
// logged, with the tool's name. The answer asks for the turn that speaks it by
// existing; no separate request is made.
func (s *Session) SendToolResult(toolCallID, output string) error {
	s.mu.Lock()
	call, isPending := s.calls[toolCallID]
	if !isPending {
		settled := s.settled[toolCallID]
		var state callState
		var name string
		isFirst := false
		if settled != nil {
			state, name = settled.state, settled.name
			isFirst = !settled.isLogged
			settled.isLogged = true
		}
		s.mu.Unlock()
		switch state {
		case callWithdrawn:
			if isFirst {
				s.log.Info("a tool result arrived for a call that was cancelled; it is not sent, "+
					"the tool ran and the model never saw its result",
					"toolCallId", toolCallID, "tool", name)
			}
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
	results := s.takeReadyResultsLocked()
	s.mu.Unlock()
	return s.sendResults(results)
}

// takeReadyResultsLocked settles and returns the results of every call the
// service is waiting on, but only once each of them has an answer: the service
// takes them as one set. It returns nil while one is still out. Called with mu
// held.
func (s *Session) takeReadyResultsLocked() []toolResult {
	if len(s.callOrder) == 0 {
		return nil
	}
	results := make([]toolResult, 0, len(s.callOrder))
	for _, id := range s.callOrder {
		pending := s.calls[id]
		if !pending.isAnswered {
			return nil
		}
		results = append(results, toolResult{ID: id, Name: pending.name, Output: pending.output})
	}
	for _, result := range results {
		delete(s.calls, result.ID)
		s.settled[result.ID] = &settledCall{state: callAnswered, name: result.Name}
	}
	s.callOrder = nil
	s.noteStimulusLocked()
	// What is owed now is the reply to a result, not to a turn this side asked
	// for: speech or another call. Marked under the lock the results are taken
	// under, so a turn that ends from here on knows of it.
	s.isOwedByClient = false
	s.isAnswerOwed.Store(true)
	return results
}

// sendResults writes the results taken by takeReadyResultsLocked, if there are
// any, and puts the watchdog on the model's answer.
func (s *Session) sendResults(results []toolResult) error {
	if len(results) == 0 {
		return nil
	}
	frame, err := buildToolResponse(results)
	if err == nil {
		// Until the model produces its answer there is no turn for the watchdog to
		// watch. Said before the frame is written, never after: the reply can be
		// read, and its first output clear the debt, before the write even returns.
		s.dog.Signal(provider.WatchResponseStarted)
		err = s.sendFrame(frame)
	}
	if err != nil {
		s.isAnswerOwed.Store(false)
	}
	return err
}

// openingInstructions is what the session is set up with while the opening line
// is said: a persona with nothing to do, so the model has only the line to say.
func openingInstructions(language string) string {
	if strings.HasPrefix(strings.ToLower(language), "zh") {
		return "你是电话语音助手。"
	}
	return "You are a telephone voice assistant."
}

// releaseContext sends what was withheld during the opening, once, in one
// contextUpdate: the flow's instructions (the newest, if UpdateInstructions
// replaced them meanwhile) and its tools. It is called with loopMu held (the
// read loop, the watchdog, the hold's timer) at the first of: the opening turn
// ending on any path (endTurn: completed, held and elapsed, cut, fenced,
// replaced; and onTurnStalled: abandoned), the caller starting to speak or
// being transcribed (the opening may never have produced anything, and the
// reply to the caller's words needs its tools). It goes out BEFORE the event
// that reports the end, so the call never reacts to an ended opening ahead of
// the tools. It is a no-op for a session that withheld nothing and after the
// first release.
//
// A failed write fails the call loudly, as a lost connection does: a call never
// goes on with its tools silently missing. A session that is ending says
// nothing. The tools are the flow's list from Start, the only one there is (no
// verb changes the tools mid-call).
func (s *Session) releaseContext(why string) {
	s.ctxMu.Lock()
	defer s.ctxMu.Unlock()
	s.mu.Lock()
	if !s.hasWithheld {
		s.mu.Unlock()
		return
	}
	instructions, tools := s.withheldInstructions, s.withheldTools
	s.withheldInstructions, s.withheldTools, s.hasWithheld = "", nil, false
	s.mu.Unlock()

	frame, err := buildContextUpdate(instructions, tools)
	if err == nil {
		write := s.sendFrame
		if s.contextWrite != nil {
			write = s.contextWrite
		}
		err = write(frame)
	}
	if err != nil {
		if s.hasStopBegun() {
			return
		}
		s.log.Error("the instructions and tools could not be sent after the opening", "error", err, "when", why)
		s.fail(fmt.Errorf("send the instructions and tools after the opening: %w", err),
			"the provider session could not be given its tools")
		return
	}
	s.log.Debug("the instructions and tools were sent after the opening", "when", why, "tools", len(tools))
}

// UpdateInstructions replaces the standing instructions with one contextUpdate
// frame: no acknowledgement, no model turn, applied from the next reply, also
// when a toolResponse follows it at once (all measured on gemini-4-live). The
// frames go out in the order they are asked for. It carries no tools, so tools
// already in place stay in place. While the opening line is being said the
// flow's instructions and tools are withheld (Start): the text then REPLACES the
// withheld instructions and nothing is sent, so the flow's newest instructions
// are what follow the opening, never a stale set and never ahead of the line.
func (s *Session) UpdateInstructions(text string) error {
	frame, err := buildInstructionUpdate(text)
	if err != nil {
		return err
	}
	s.ctxMu.Lock()
	defer s.ctxMu.Unlock()
	s.mu.Lock()
	if s.hasWithheld {
		s.withheldInstructions = text
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()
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
	// A turn whose generation has finished (held for its own end) has nothing
	// left to fence: what is queued is the call's to flush.
	if !s.isTurnOpen.Load() || s.isFenced || s.isHeld {
		return nil
	}
	s.isFenced = true
	s.isPreempted, s.preemptReason = true, reason
	s.oddByte, s.hasOddByte = 0, false
	s.log.Debug("stopping the turn", "reason", reason, "playedMs", playedMs)
	return nil
}

// Close ends the session, once, however many things decide it at the same
// moment, and from any state: before Start, during it, or after.
//
// The order is the whole of it: stopping closes first, so the pacer exits and
// every other send starts refusing, and only then is the socket closed, which
// sends the close frame; on this protocol the WebSocket close IS the goodbye.
//
// Close returns within closeTimeout whatever a write is doing. A write that is
// blocked on a stalled socket holds the connection's write lock, which the
// connection's own Close needs before it can close the socket, so the close
// runs on a goroutine Close waits for only up to the bound; it ends by itself
// when the write does (at the latest its write timeout) and writes nothing
// after the session's end, because the connection refuses a send once closed.
func (s *Session) Close(ctx context.Context) error {
	s.closeOnce.Do(func() {
		s.beginStop()
		s.mu.Lock()
		conn, pacer, isStarted := s.conn, s.pacer, s.isStarted
		s.stopHoldLocked()
		s.mu.Unlock()
		if conn == nil {
			s.setOutcome(outcomeCleanClose)
			return
		}
		bound, cancel := context.WithTimeout(context.Background(), closeTimeout)
		defer cancel()
		if pacer != nil {
			select {
			case <-pacer.Stopped():
			case <-bound.Done():
				s.log.Warn("the uplink did not stop promptly")
			}
		}
		if s.isSocketGone() {
			s.setOutcome(outcomeConnectionLost)
		} else {
			s.setOutcome(outcomeCleanClose)
		}
		// One close frame, from here and nowhere else.
		closed := make(chan struct{})
		go func() {
			conn.Close()
			close(closed)
		}()
		select {
		case <-closed:
		case <-bound.Done():
			s.log.Warn("the socket did not close promptly; a write is still blocked")
		}
		if isStarted {
			s.awaitReadLoop(ctx, bound)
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

// beginStop is the one transition, owned by one Once: after it every send
// refuses. It takes no lock a write could hold, so a write blocked on a stalled
// socket cannot hold it up. A write that had already passed the check when it
// closed may still finish; none can follow the connection's own Close, which
// refuses a send once it has begun.
func (s *Session) beginStop() {
	s.stopOnce.Do(func() { close(s.stopping) })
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
func (s *Session) awaitReadLoop(ctx, bound context.Context) {
	select {
	case <-s.readDone:
	case <-ctx.Done():
	case <-bound.Done():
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
// ending. "Nothing after the close" is the connection's: it refuses a send once
// its Close has begun, under the lock its writes hold. A lock of this client's
// own around the write would make Close wait for a stalled socket.
//
// A write blocks until the frame is on the socket or the connection's write
// timeout has passed, for every caller: the actor-side verbs (a tool result, a
// cue, a line, an instruction) as much as the pacer. That is what the other
// clients here do (provider.Realtime, doubao) and it is kept: a socket that
// cannot take a frame in that time is not coming back, and the read loop ends
// the call when it is gone. Close does not wait for it.
func (s *Session) sendFrame(data []byte) error {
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
	if !s.isTurnOpen.Load() || s.isPreempted || s.isHeld {
		return
	}
	s.isFenced = true
	s.isPreempted, s.preemptReason = true, reason
	// Half a sample of the turn this replaces is not the first half of one of the
	// next turn.
	s.oddByte, s.hasOddByte = 0, false
}

// noteStimulusLocked records that something has been said to the service, so
// whatever it produces next is a turn of its own and not the tail of the last.
func (s *Session) noteStimulusLocked() {
	s.isTailPossible = false
	s.isDropping = false
	s.isAfterCut = false
	s.isAfterCall = false
	s.heldWords = ""
	if s.isHeld && !s.isHoldReleased {
		// A turn whose generation has finished ends now, not when its own end
		// arrives: what the service says next is an answer to this. The read loop
		// ends it (from here, on the actor's goroutine, nothing may be emitted),
		// at once, through the hold's timer.
		s.isHoldReleased = true
		if s.holdTimer != nil {
			s.holdTimer.Reset(0)
		}
	}
}

// stopHoldLocked stops the hold's timer for good. Called with mu held.
func (s *Session) stopHoldLocked() {
	if s.holdTimer != nil {
		s.holdTimer.Stop()
	}
}

func (s *Session) hasUnsentCallsLocked() bool { return len(s.calls) > 0 }

// withdrawCallsLocked settles every call whose result has not gone out as
// cancelled: the turn they belong to is gone, and the service gives their ids
// no reaction.
func (s *Session) withdrawCallsLocked() {
	for id, call := range s.calls {
		s.settled[id] = &settledCall{state: callWithdrawn, name: call.name}
		delete(s.calls, id)
	}
	s.callOrder = nil
}

// isResponseDue is what the watchdog asks: whether the model owes the caller
// anything, a turn it is in the middle of or an answer it has not begun.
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
