// SPDX-License-Identifier: Apache-2.0

// Package provider is the speech-to-speech client the rest of the application
// talks to. It speaks only in audio frames, transcripts, turn boundaries, tool
// calls, interruption and instructions — nothing about recognition, synthesis
// or any particular vendor's protocol.
//
// The client in this package speaks one wire protocol, OpenAI Realtime,
// parameterised by a Profile for each vendor's dialect. That protocol is the
// extension point: anything that speaks it — a vendor, a regional host, a
// gateway that composes recognition, a language model and synthesis behind the
// same events — is reached by pointing the endpoint at it (Override), and this
// package does not know or care what is on the other end. Cascaded pipelines
// are built as such a gateway, in their own service; no recognition or
// synthesis concept ever enters this one.
package provider

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/media"
)

// FrameInterval is the cadence caller audio is fed at. It matches the
// packetisation on the telephone leg, so audio moves at the rate it arrives
// rather than in bursts.
const FrameInterval = 20 * time.Millisecond

// VoiceSession is one conversation with one speech model.
//
// It is the seam between the call actor and the client: aicall drives a
// conversation through these methods and nothing else, and tests stand a fake
// model behind them. It is not a plug-in point for other kinds of engine —
// that job belongs to the wire protocol, see the package comment.
type VoiceSession interface {
	// Start connects and negotiates the session, then asks for the opening
	// turn. It returns once the model is ready to be spoken to.
	Start(ctx context.Context, cfg SessionConfig) error

	// SendAudio forwards caller audio already in the session's input format.
	SendAudio(audio []byte) error

	// SendUserText puts something the caller did, but did not say, into the
	// conversation and asks the model to respond to it. Keypresses are the
	// case that matters: the caller pressed 2, and the model has to know that
	// as surely as if they had said it.
	SendUserText(text string) error

	// SendToolResult answers a tool call. What the engine wants said or done
	// next is already part of output: the caller of this method merges it in
	// (MergeHint) so it reaches the model as part of what it just learned.
	//
	// toolCallID identifies the model's function call, not the telephone call.
	// It asks the model for the turn that answers the result; a client that
	// can send the result without that turn also implements QuietToolAnswerer.
	SendToolResult(toolCallID, output string) error

	// UpdateInstructions replaces the standing instructions mid-call, which is
	// how flow state and collected facts are re-pinned as a conversation moves
	// between phases.
	UpdateInstructions(text string) error

	// SpeakText makes the bot say something the application has decided on,
	// mid-call. Verbatim where the provider can manage it and as close as it
	// will come otherwise — this is a request for particular words, not a brief
	// to write from. A client may ask its engine for the line more than once
	// to get it said (the Realtime client asks once more when the line's turn
	// called a tool and said nothing); the caller hears it at most once.
	//
	// It PRE-EMPTS: whatever the model is in the middle of saying, this line
	// replaces it, and the caller stops hearing the old one. It does NOT
	// QUEUE: a second call before the first has been spoken replaces it too,
	// because both say what should come next and the older one is by then out
	// of date.
	//
	// It is for mid-call use. The line a call opens with is SessionConfig's,
	// because the opening turn is asked for as part of starting the session.
	//
	// isClosing says the line ends the call — the flow has reached a phase it
	// does not leave, and nothing will be asked of the model after it. A
	// client may steer such a line harder than one the conversation goes on
	// from, because whatever that leaves in the model's history has no later
	// turn to affect (the Realtime client does, on a profile with
	// NeedsDirectedLineInConversation). A client that speaks text outright,
	// or steers every line the same way, ignores it.
	SpeakText(text string, isClosing bool) error

	// Interrupt handles barge-in. playedMs is how much of the current response
	// the caller actually heard, which some providers need in order to keep
	// their own history honest about what was said. Zero is meaningful: the
	// response's audio was queued and none of it reached the caller, so the
	// whole response is to be treated as unheard. The caller invokes Interrupt
	// only when something was playing or queued; a negative value means "not
	// known" and truncates nothing.
	//
	// Truncation cannot be expressed without the played duration, and the
	// caller is the only party that knows it.
	Interrupt(reason InterruptReason, playedMs int) error

	// Events yields everything the model reports. The consumer must keep up;
	// this is a live conversation and there is nowhere to buffer it.
	Events() <-chan Event

	// Close ends the session. It is idempotent.
	Close(ctx context.Context) error
}

// QuietToolAnswerer is the optional second way to answer a tool call, for a
// session whose client can put a result into the conversation without asking
// for a turn. The call actor asks for it by type assertion; it is not part of
// VoiceSession, which stays narrow, and a client that does not implement it is
// simply never asked.
//
// It is for a tool called in a response that has already answered the caller,
// in a phase where the caller speaks next (flow.Node.IsCallerNext): the model
// has nothing left to say, and a turn asked for anyway is used to say
// something regardless. The output joins the conversation for whatever turn
// comes next, the caller's or one already owed. Nothing else changes: a turn
// already owed or requested still happens, and the output is not counted as a
// result the caller is waiting to hear.
//
// *Realtime implements it (openai, grok, qwen, gateway). doubao and gemini do
// not, so the rule is off there until it has been measured.
type QuietToolAnswerer interface {
	// SendToolResultQuietly is SendToolResult without the turn.
	SendToolResultQuietly(toolCallID, output string) error
}

var _ QuietToolAnswerer = (*Realtime)(nil)

// CallerTurnController is the optional pair of verbs of a session whose
// provider no longer answers the caller by itself (Profile.ControlsInterruption).
// The call asks for it by type assertion, as it does QuietToolAnswerer;
// VoiceSession stays narrow.
//
// The caller's utterance is named by the id the speech events carry
// (Event.ItemID). An empty id means the latest utterance.
type CallerTurnController interface {
	// AnswerCallerTurn asks for the turn that answers the utterance, once the
	// provider has committed its audio.
	AnswerCallerTurn(itemID string) error
	// DeclineCallerTurn takes the utterance out of the conversation
	// (conversation.item.delete) and cancels an answer still waiting for its
	// commit: an acknowledgement the model is not to read or answer.
	DeclineCallerTurn(itemID string) error
}

var _ CallerTurnController = (*Realtime)(nil)

// SessionConfig is everything the model needs before it hears anything.
//
// Some providers freeze parts of this after the first audio frame, so it is
// assembled completely before the session starts rather than adjusted later.
type SessionConfig struct {
	Instructions string
	Voice        string
	// Temperature is the sampling temperature the flow asked for. Nil leaves
	// the provider's own default. A profile that cannot take one
	// (Profile.AcceptsTemperature) ignores it.
	Temperature *float64
	// Language sets the prompt language and the default greeting cue. It never
	// selects the provider, which a deployment chooses once at startup (A1),
	// nor the voice, which the flow owns (A7).
	Language string
	Turn     TurnDetection
	Tools    []ToolSpec
	// OpeningText is what the bot says at the start of the call: not a brief
	// for a greeting but the greeting, in the words the flow chose. Empty
	// leaves the opening to the model.
	//
	// How close to verbatim it lands is the provider's to decide. The client
	// here can only direct a model to repeat a sentence, which is best effort;
	// an engine that speaks text outright will say it as written.
	OpeningText string
	// OpeningGate holds back the request for the opening turn. The session
	// still dials and finishes its handshake at call start; only the ask for
	// the first turn waits until the gate is closed. Nil asks immediately.
	//
	// The contract every client honours: after the handshake is ready and
	// before it asks for the first turn, wait for the gate, for ctx to end or
	// for the session to close (AwaitOpeningGate does exactly that). Start
	// blocks for the wait, so the caller starts its audio pumps only after the
	// opening turn is requested and no caller audio reaches the provider
	// ahead of it. The wait is not part of any handshake deadline. A gate the
	// caller never closes is the caller's bug: it must close it on every path
	// that ends the call.
	OpeningGate <-chan struct{}
	// InputFormat and OutputFormat are what this session's audio will be in.
	// The caller converts to and from them.
	InputFormat  media.AudioFormat
	OutputFormat media.AudioFormat
}

// AwaitOpeningGate blocks until the opening gate is closed, ctx ends or closed
// (the session's own end signal, nil for none) fires. A nil gate returns at
// once. It returns nil only when the gate opened.
func AwaitOpeningGate(ctx context.Context, gate <-chan struct{}, closed <-chan struct{}) error {
	if gate == nil {
		return nil
	}
	select {
	case <-gate:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-closed:
		return errors.New("session closed while waiting to greet")
	}
}

// TurnDetection configures turn taking. Every call ends a caller's turn after a
// fixed silence (server-side VAD): it is the only mode that meets the latency
// budget.
type TurnDetection struct {
	// SilenceMs is how long a pause ends a turn. It is the single biggest
	// knob in the response-latency budget.
	SilenceMs int
}

// DefaultTurnDetection is what every call gets.
func DefaultTurnDetection() TurnDetection {
	return TurnDetection{SilenceMs: 500}
}

// ToolSpec is a function the model may call.
type ToolSpec struct {
	Name        string
	Description string
	// Parameters is a JSON Schema object.
	Parameters json.RawMessage
}

// InterruptReason is why a response was cut short.
type InterruptReason string

const (
	// InterruptReasonSpeech is the caller talking over the model.
	InterruptReasonSpeech InterruptReason = "SPEECH"
	// InterruptReasonDTMF is a keypress, which always interrupts immediately.
	InterruptReasonDTMF InterruptReason = "DTMF"
	// InterruptReasonSystem is the application cutting the model off, for a
	// transfer or a hangup.
	InterruptReasonSystem InterruptReason = "SYSTEM"
)

// EventType is the closed set of things a session reports.
type EventType string

const (
	EventTypeSessionReady     EventType = "SESSION_READY"
	EventTypeAudioDelta       EventType = "AUDIO_DELTA"
	EventTypeInputTranscript  EventType = "INPUT_TRANSCRIPT"
	EventTypeOutputTranscript EventType = "OUTPUT_TRANSCRIPT"
	EventTypeSpeechStarted    EventType = "SPEECH_STARTED"
	EventTypeSpeechStopped    EventType = "SPEECH_STOPPED"
	EventTypeResponseStarted  EventType = "RESPONSE_STARTED"
	EventTypeInterrupted      EventType = "INTERRUPTED"
	EventTypeToolCall         EventType = "TOOL_CALL"
	EventTypeResponseDone     EventType = "RESPONSE_DONE"
	EventTypeError            EventType = "ERROR"
	EventTypeClosed           EventType = "CLOSED"
)

// Event is one thing the model reported. Which fields carry meaning depends on
// Type; the rest are zero.
//
// Transcript events are unordered relative to audio: a provider may report
// what it heard before or after it starts answering, and consumers must not
// depend on either.
type Event struct {
	Type EventType

	// Audio carries model speech in the session's output format
	// (EventTypeAudioDelta).
	Audio []byte

	// ItemID names the caller's utterance on the events the wire attributes to
	// one: EventTypeSpeechStarted, EventTypeSpeechStopped and
	// EventTypeInputTranscript (Realtime; empty where the dialect sends none).
	// A partial transcript carries the utterance's id too, so a consumer can
	// join its pieces. On EventTypeAudioDelta and EventTypeOutputTranscript it
	// names the model's spoken output item instead, so one turn's several
	// final lines can be told apart; empty where the protocol has none.
	ItemID string

	// Text is transcript text (EventTypeInputTranscript,
	// EventTypeOutputTranscript) or a message (EventTypeError).
	Text string
	// IsFinal distinguishes a completed transcript from a partial one.
	IsFinal bool

	// StartedAt is when the caller's speech began, on a final
	// EventTypeInputTranscript: the time the matching SPEECH_STARTED was
	// seen. A completed transcript arrives well after the words — after the
	// model may already have reacted to them — and a line stamped at arrival
	// can land later than the reaction it caused. Zero where the provider
	// reports no speech start.
	//
	// On EventTypeResponseStarted it is when the response was created, as the
	// client saw it, rather than when the consumer gets round to the event:
	// the gap between the two is what makes a response that began while the
	// caller was speaking look like one made after they finished (#1060).
	StartedAt time.Time

	// EndedAt is when the caller's speech ended, on a final
	// EventTypeInputTranscript: the time the matching SPEECH_STOPPED was seen.
	// A response that began before this time cannot be a reaction to the
	// words, however late their transcript arrives (#1060). Zero where the
	// provider reports no speech end, or when the transcript arrived before
	// it, and then the comparison falls back to StartedAt.
	EndedAt time.Time

	// ToolCallID, ToolName and ToolArgs describe a function call
	// (EventTypeToolCall). ToolArgs is a JSON object.
	ToolCallID string
	ToolName   string
	ToolArgs   string

	// InterruptedBy says what cut a response short (EventTypeInterrupted).
	InterruptedBy InterruptReason

	// IsSpokenLine says, on EventTypeResponseStarted, that the turn is a line
	// SpeakText asked for rather than one the model writes on its own: the
	// response this client requested for the line (Realtime, gemini), or the
	// engine speaking the committed text (doubao). It is this client's belief,
	// as sure as its knowledge of which request a response answers.
	IsSpokenLine bool
	// IsLineAskedAgain says, with IsSpokenLine, that the turn is the line of
	// the spoken-line turn just before it, asked for once more because that
	// turn called a tool instead of saying it and said nothing (Realtime). It
	// is the same line: whatever marked the first turn (an aside) marks this
	// one too.
	//
	// On EventTypeResponseDone it says the opposite end of the same thing: the
	// turn that ends here was a line's, called a tool and said nothing, and the
	// client has already asked for the line again. The next turn's
	// EventTypeResponseStarted carries IsSpokenLine and IsLineAskedAgain. The
	// consumer must not ask for the line itself meanwhile.
	IsLineAskedAgain bool
	// IsAbandoned says, on EventTypeResponseDone, that the watchdog gave the
	// response up (Realtime, gemini): the provider stopped producing it, or
	// never started. The turn is over for the consumer now; whatever the
	// provider sends for it later is not reported again. The consumer knows
	// from its own frame count whether any of it was heard.
	IsAbandoned bool
	// IsIncomplete says, on EventTypeResponseDone, that the provider did not
	// report the response as completed (Realtime: it failed, or stopped at a
	// limit). The turn is over like any other, but its audio may lack its end,
	// whatever its transcript says.
	IsIncomplete bool

	// Err is set on EventTypeError. IsFatal means the session cannot continue:
	// provider state is unrecoverable, so the call must be routed elsewhere
	// rather than retried.
	Err     error
	IsFatal bool
	// IsResponseNotMade says, on a non-fatal EventTypeError, that a response
	// this client asked for will not come: the provider refused the request,
	// or never created it nor its retry (Realtime, #798). The turn played
	// nothing, and no ResponseStarted or ResponseDone follows for it, so a
	// consumer that waits for one to know the caller was answered is told here.
	IsResponseNotMade bool
}
