// SPDX-License-Identifier: Apache-2.0

package gemini

import (
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/gorilla/websocket"

	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

// What the service says, and what the call is told.
//
// The call's vocabulary is one RESPONSE_STARTED and one ending (RESPONSE_DONE,
// or INTERRUPTED when the turn was cut) per turn. The service has no such
// brackets: a turn begins with its first output, ends twice (generationComplete,
// then turnComplete), is cut by interrupted, which arrives in either order with
// the caller's voiceActivity start, and, around a BLOCKING tool call, stays open
// on the wire until the result arrives. The rules that make one of the other:
//
//   - A turn opens with the first audio, words or tool call the service
//     produces, and RESPONSE_STARTED goes out ahead of it.
//   - It ends at the first of generationComplete, turnComplete, interrupted, a
//     tool call, or the watchdog giving it up, and at that moment only: one
//     ending per turn, whatever order the rest arrive in.
//   - A tool call ENDS the turn it was made in. The service holds its own turn
//     open until the result, but the call actor arms a hangup or a transfer in
//     the turn that made the call and runs it on the playback of a LATER turn
//     (callActions.onPlaybackDone ignores turn <= armedInTurn), so the words
//     that answer the result must be a turn of their own. They are: the first
//     output after the result opens a new one. Each frame carrying a call is
//     its own turn, which is what the service sends, one call to a frame.
//   - Audio that arrives after a turn finished, with nothing said to the
//     service since, is the tail of that turn (the downlink runs faster than
//     real time and turnComplete may precede its last frame). It is passed on
//     as audio without a turn, so the caller hears the end of the sentence and
//     no second turn is invented.

// readLoop is the only goroutine that reads the socket, and it owns the events
// channel. The watchdog (onTurnStalled) is the only other goroutine that emits;
// the read loop stops it before its last events (see emit). Everything a
// caller-side method decides is recorded under the mutex and reported from
// here: those methods run on the goroutine draining Events, and emitting from
// one would deadlock the call.
func (s *Session) readLoop() {
	// readDone closes before the channel does, so a Close called from the
	// consumer's own goroutine never waits on itself.
	defer close(s.events)
	defer close(s.readDone)

	seen := map[string]bool{}
	for {
		message, isDecoded, err := s.receive()
		if err != nil {
			// The socket is gone: no turn is open any more, and the watchdog
			// must not emit into the channel this goroutine is about to close.
			// Stop waits for a stall in progress.
			s.isTurnOpen.Store(false)
			s.isAnswerOwed.Store(false)
			s.dog.Stop()
			// The outcome is recorded before Start is released, because
			// finishStart hands control back to the caller: one that gets it
			// first can Close the session and stamp a clean outcome over the
			// failure that ended the socket, and the first outcome wins.
			s.reportLostConnection(err)
			s.finishStart(err)
			s.emit(provider.Event{Type: provider.EventTypeClosed})
			return
		}
		if !isDecoded {
			continue
		}
		s.handle(&message, seen)
	}
}

// receive reads and decodes the next frame. A frame that does not decode is
// logged and skipped: one bad frame is not a reason to end a call. (The service
// sends its JSON in binary frames, so the opcode means nothing.)
func (s *Session) receive() (message, bool, error) {
	_, data, err := s.conn.Receive()
	if err != nil {
		return message{}, false, err
	}
	decoded, err := decodeServerFrame(data)
	if err != nil {
		s.log.Warn("ignored a frame that did not decode", "bytes", len(data), "error", err)
		return message{}, false, nil
	}
	return decoded, true, nil
}

// reportLostConnection fails the call for a socket that ended by itself.
//
// There is no reconnect and no resumption (owner decision, #793): the service
// holds conversation state that cannot be rebuilt here, so a connection it ends
// ends the call, which is released through the ordinary fatal path. That holds
// for a polite close nobody asked for as much as for a refusal. Errors are not
// frames on this protocol: a close code and a sentence are the whole of it
// (1007 a field this client should not have sent, 1008 a model or a
// credential). A session that was already ending says nothing here.
func (s *Session) reportLostConnection(err error) {
	if s.hasStopBegun() || s.outcome() != "" || errors.Is(err, net.ErrClosed) {
		return
	}

	var closed *websocket.CloseError
	if errors.As(err, &closed) && isCloseFrameCode(closed.Code) {
		reason := truncateReason(closed.Text)
		if closed.Code == websocket.CloseNormalClosure || closed.Code == websocket.CloseGoingAway {
			s.setOutcome(outcomeClosedByServer)
			s.fail(err, "the provider ended the session")
			return
		}
		s.setOutcome(rejectedOutcome(closed.Code))
		// A refusal said in a close frame mid-call: a spent quota is told to the
		// meter as it would be at the start. Before the start, Start reports it.
		select {
		case <-s.ready:
			if s.failure() == nil {
				s.quota.RefusedMidCall(s.log, closeEvent{code: closed.Code, text: closed.Text})
			}
		default:
		}
		s.fail(err, fmt.Sprintf("the provider closed the session: %d %s", closed.Code, reason))
		return
	}

	s.setOutcome(outcomeConnectionLost)
	s.fail(err, "provider connection lost")
}

// fail reports the one error a session gets: the call cannot continue on this
// provider and has to be routed elsewhere.
func (s *Session) fail(err error, text string) {
	s.emit(provider.Event{Type: provider.EventTypeError, Err: err, IsFatal: true, Text: text})
}

// closeReasonLimit is how much of a close reason the protocol carries; longer
// reasons arrive already cut off, and the bound is repeated so a log line and
// an error text say the same thing.
const closeReasonLimit = 123

func truncateReason(reason string) string {
	if len(reason) <= closeReasonLimit {
		return reason
	}
	return reason[:closeReasonLimit]
}

// isCloseFrameCode says the service actually sent a close frame carrying this
// code. The three it excludes are the library's own words for a socket that
// ended without one, which is not a refusal.
func isCloseFrameCode(code int) bool {
	switch code {
	case websocket.CloseAbnormalClosure, websocket.CloseNoStatusReceived, websocket.CloseTLSHandshake:
		return false
	default:
		return true
	}
}

// handle is the whole mapping from this protocol to the call's vocabulary.
//
// A frame may carry several keys, whose order is lost in decoding, so they are
// taken in the order the call needs: the caller starting, then a cut, then what
// the caller said, then what the model produced (audio, words, calls), then the
// flags about what came before them, then the caller stopping. Usage is told to
// the quota whichever frame carries it.
func (s *Session) handle(m *message, seen map[string]bool) {
	s.loopMu.Lock()
	defer s.loopMu.Unlock()

	if m.IsEmpty() {
		return
	}
	for _, key := range m.Unknown {
		if !seen[key] {
			seen[key] = true
			s.log.Info("ignored a frame key this client does not know", "key", key)
		}
	}

	if m.IsSetupComplete {
		s.onSetupComplete()
	}
	if m.GoAway != nil {
		// Never seen in a 20 minute probe. The connection is going to end and the
		// call is released when it does, through reportLostConnection; nothing
		// is said to the call now.
		if !s.isGoAwayLogged {
			s.isGoAwayLogged = true
			s.log.Warn("the provider announced the end of the connection", "timeLeft", m.GoAway.TimeLeft)
		}
	}
	if len(m.CancelledCallIDs) > 0 {
		s.onCallsCancelled(m.CancelledCallIDs)
	}
	if m.VoiceActivity != nil && m.VoiceActivity.Kind == activityStart {
		s.onCallerStarted()
	}
	if m.Interrupted {
		s.onInterrupted()
	}
	if m.InputText != "" {
		s.onInputTranscript(m.InputText)
	}
	if len(m.Audio) > 0 {
		s.onAudio(m.Audio)
	}
	if m.OutputText != "" {
		s.onOutputText(m.OutputText)
	}
	for _, call := range m.ToolCalls {
		s.onToolCall(call)
	}
	if m.IsGenerationComplete {
		s.onTurnFinished("generationComplete")
	}
	if m.IsTurnComplete {
		s.onTurnFinished("turnComplete")
	}
	if m.Usage != nil {
		// Per response, never cumulative: the total is prompt plus response.
		s.quota.Spent(m.Usage.PromptTokenCount, m.Usage.ResponseTokenCount, m.Usage.TotalTokenCount)
		s.log.Info("turn usage", "totalTokens", m.Usage.TotalTokenCount,
			"promptTokens", m.Usage.PromptTokenCount, "responseTokens", m.Usage.ResponseTokenCount)
	}
	if m.VoiceActivity != nil && m.VoiceActivity.Kind == activityEnd {
		s.onCallerStopped()
	}
}

// onSetupComplete is the one gate: nothing may be sent before it arrives.
func (s *Session) onSetupComplete() {
	select {
	case <-s.ready:
		return
	default:
	}
	s.finishStart(nil)
	s.emit(provider.Event{Type: provider.EventTypeSessionReady})
}

//
// The caller.
//

// onCallerStarted is voiceActivity ACTIVITY_START. Something has been said to
// the service, so what it produces next is a turn of its own.
func (s *Session) onCallerStarted() {
	s.mu.Lock()
	s.noteStimulusLocked()
	s.mu.Unlock()
	s.emit(provider.Event{Type: provider.EventTypeSpeechStarted})
}

// onCallerStopped is ACTIVITY_END. The transcript of the utterance arrives with
// it, whole, in its own frame.
func (s *Session) onCallerStopped() {
	s.mu.Lock()
	s.noteStimulusLocked()
	s.mu.Unlock()
	s.emit(provider.Event{Type: provider.EventTypeSpeechStopped})
}

// onInputTranscript is what the caller said, one whole utterance: no partials
// and no marker of the last piece, so it is the final.
func (s *Session) onInputTranscript(text string) {
	s.mu.Lock()
	s.noteStimulusLocked()
	s.mu.Unlock()
	s.emit(provider.Event{Type: provider.EventTypeInputTranscript, Text: text, IsFinal: true})
}

//
// The model.
//

// outputAudioMime is the format of the audio that comes down (wire.go
// outputRateHz); a part declaring another is reported once.
const outputAudioMime = "audio/pcm;rate=24000"

// outputKind is what a piece of model output belongs to.
type outputKind int

const (
	// outputDropped is not for the caller: a turn fenced off, or what follows a
	// stall or a cut.
	outputDropped outputKind = iota
	// outputInTurn belongs to the turn that is open.
	outputInTurn
	// outputTail is the end of a turn that has finished.
	outputTail
)

// outputSource is what produced a piece of model output.
type outputSource int

const (
	sourceAudio outputSource = iota
	sourceWords
	sourceCall
)

// admitOutput decides what a piece of model output belongs to, opening a turn
// when it starts one. The source matters only to a tail: audio that is late is
// still the end of a sentence, words that are late are a transcript already
// announced, and a call is never a tail, it starts something. Called with
// loopMu held.
func (s *Session) admitOutput(source outputSource) outputKind {
	s.mu.Lock()
	switch {
	case s.isTurnOpen.Load():
		isFenced := s.isFenced
		s.mu.Unlock()
		if isFenced {
			return outputDropped
		}
		return outputInTurn
	case s.isDropping:
		s.mu.Unlock()
		return outputDropped
	case s.isTailPossible && source != sourceCall:
		s.mu.Unlock()
		if source == sourceAudio {
			return outputTail
		}
		return outputDropped
	}
	s.mu.Unlock()
	s.beginTurn()
	return outputInTurn
}

// beginTurn opens a turn. There is no frame that announces one on this
// protocol: the first thing the model produces IS the turn starting, whether
// that is a syllable or a function call.
func (s *Session) beginTurn() {
	s.mu.Lock()
	isLine := s.isLineOwed
	s.isLineOwed = false
	s.isFenced, s.isPreempted, s.preemptReason = false, false, ""
	s.isTailPossible = false
	s.oddByte, s.hasOddByte = 0, false
	s.isTurnOpen.Store(true)
	// Whatever the model owed, it has begun paying.
	s.isAnswerOwed.Store(false)
	s.mu.Unlock()

	s.dog.Signal(provider.WatchResponseStarted)
	s.emit(provider.Event{Type: provider.EventTypeResponseStarted, IsSpokenLine: isLine})
}

// onAudio is the model speaking. Every audio part of a frame is speech and a
// frame may carry several; they go on as one chunk.
func (s *Session) onAudio(parts []audioPart) {
	var pcm []byte
	for _, part := range parts {
		if part.MimeType != "" && part.MimeType != outputAudioMime && !s.isMimeWarned {
			s.isMimeWarned = true
			s.log.Warn("the provider sent audio in a format this client does not play",
				"mimeType", part.MimeType, "want", outputAudioMime)
		}
		var err error
		if pcm, err = part.AppendPCM(pcm); err != nil {
			s.emit(provider.Event{Type: provider.EventTypeError, Err: err, Text: err.Error()})
		}
	}
	if len(pcm) == 0 {
		return
	}
	switch s.admitOutput(sourceAudio) {
	case outputDropped:
		s.log.Debug("dropped audio that is not for the caller", "bytes", len(pcm))
		return
	case outputTail:
		s.log.Debug("audio arrived after its turn finished; passed on as its tail", "bytes", len(pcm))
	case outputInTurn:
		s.dog.Signal(provider.WatchAudioArrived)
	}
	if pcm = s.whole16(pcm); len(pcm) == 0 {
		return
	}
	s.emit(provider.Event{Type: provider.EventTypeAudioDelta, Audio: pcm})
}

// whole16 keeps what goes to the caller a whole number of 16-bit samples: a
// frame may end in half a sample (the service cuts its audio at any byte), and
// the converter below drops a trailing odd byte, which would shift every later
// sample by one byte for the rest of the turn. The odd byte waits for the
// first byte of the next audio. A new turn forgets it. Called with loopMu held.
func (s *Session) whole16(pcm []byte) []byte {
	if s.hasOddByte {
		pcm = append(pcm, 0)
		copy(pcm[1:], pcm)
		pcm[0] = s.oddByte
		s.hasOddByte = false
	}
	if len(pcm)%2 == 1 {
		s.oddByte, s.hasOddByte = pcm[len(pcm)-1], true
		pcm = pcm[:len(pcm)-1]
	}
	return pcm
}

// onOutputText is a fragment of the model's own words. Fragments go on as they
// come, each only its own text (the consumer joins them), and the whole line is
// announced once, when the turn ends: nothing marks the last fragment.
func (s *Session) onOutputText(fragment string) {
	if s.admitOutput(sourceWords) != outputInTurn {
		return
	}
	s.said.WriteString(fragment)
	s.emit(provider.Event{Type: provider.EventTypeOutputTranscript, Text: fragment})
}

// flushTranscript announces the model's finished line, once, before the turn's
// ending.
func (s *Session) flushTranscript() {
	said := s.said.String()
	s.said.Reset()
	if said == "" {
		return
	}
	s.emit(provider.Event{Type: provider.EventTypeOutputTranscript, Text: said, IsFinal: true})
}

// onToolCall is the model calling a function, which ENDS the turn it was made
// in (see the rules at the top of this file).
func (s *Session) onToolCall(call functionCall) {
	if s.admitOutput(sourceCall) != outputInTurn {
		// A call made in a turn the caller no longer hears, or one that was
		// stopped: running it now could do what the caller was just cut off
		// from, and the service cancels it at the next turn anyway.
		s.mu.Lock()
		s.settled[call.ID] = callWithdrawn
		s.mu.Unlock()
		s.log.Info("a tool call made in a turn that is no longer wanted is not run",
			"tool", call.Name, "toolCallId", call.ID)
		return
	}
	arguments := strings.TrimSpace(string(call.Args))
	if arguments == "" || arguments == "null" {
		arguments = "{}"
	}
	s.mu.Lock()
	s.calls[call.ID] = &pendingCall{name: call.Name}
	s.callOrder = append(s.callOrder, call.ID)
	s.mu.Unlock()

	s.emit(provider.Event{
		Type: provider.EventTypeToolCall, ToolCallID: call.ID, ToolName: call.Name, ToolArgs: arguments})
	s.endTurn(false)
}

// onCallsCancelled is the service withdrawing calls: the caller spoke over them,
// or a turn of ours did. An interrupted and a turnComplete follow, and the call
// is not made again.
func (s *Session) onCallsCancelled(ids []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		if _, ok := s.calls[id]; ok {
			delete(s.calls, id)
			s.settled[id] = callWithdrawn
		}
	}
	rest := s.callOrder[:0]
	for _, id := range s.callOrder {
		if _, ok := s.calls[id]; ok {
			rest = append(rest, id)
		}
	}
	s.callOrder = rest
	s.log.Debug("the provider withdrew tool calls", "count", len(ids))
}

// onInterrupted is a turn cut short, by the caller's voice or by a turn of ours.
//
// Who cut it has to be said: a turn this client replaced is not a barge-in, and
// logging it as one puts an interruption the caller never made into the record
// of the call. Everything this client did not do is the service hearing the
// caller. With no turn open (generation had already finished, or a call was the
// turn's end) there is nothing to close: the caller starting is reported by its
// own voiceActivity, which is what makes the call flush what it was about to
// play, and one turn gets one ending.
func (s *Session) onInterrupted() {
	s.mu.Lock()
	s.withdrawCallsLocked()
	s.isTailPossible = false
	s.isDropping = false
	// An answer the model owed is moot with the turn it belonged to.
	s.isAnswerOwed.Store(false)
	s.mu.Unlock()
	s.endTurn(true)
}

// onTurnFinished is the service saying the model stopped (generationComplete)
// or the turn is over on its side (turnComplete). Whichever comes first ends the
// turn; the other finds it ended.
//
// A model that answered a tool result with nothing at all (the turn ends, with
// no output ever opening one) is reported as the empty turn it was: the call
// actor is waiting for the reply to its result, and a silent turn is a
// conversation, not a fault.
func (s *Session) onTurnFinished(which string) {
	s.mu.Lock()
	wasOwed := s.isAnswerOwed.Load() && !s.isTurnOpen.Load()
	s.mu.Unlock()
	if wasOwed {
		s.log.Warn("the model answered a tool result with nothing", "frame", which)
		s.beginTurn()
	}
	s.mu.Lock()
	// A finished turn has a tail only if it was not cut, and the end of the turn
	// is not a stimulus.
	isOpen := s.isTurnOpen.Load()
	isFenced := s.isFenced
	s.isDropping = false
	s.mu.Unlock()
	if !isOpen {
		return
	}
	s.endTurn(false)
	if !isFenced {
		s.mu.Lock()
		s.isTailPossible = true
		s.mu.Unlock()
	}
}

// endTurn closes the turn that is open, if one is, and says how it ended: the
// words first, then RESPONSE_DONE, or INTERRUPTED when the turn was cut.
//
// isInterrupt says the service reported a cut (the frame is the ending). A turn
// this client fenced off ends as a cut as well, whichever frame ended it, with
// the reason it was fenced for.
func (s *Session) endTurn(isInterrupt bool) {
	s.mu.Lock()
	wasOpen := s.isTurnOpen.Swap(false)
	isCut := isInterrupt || s.isFenced
	reason := provider.InterruptReasonSpeech
	if s.isPreempted {
		reason = s.preemptReason
		if reason == "" {
			reason = provider.InterruptReasonSystem
		}
	}
	s.isFenced, s.isPreempted, s.preemptReason = false, false, ""
	s.mu.Unlock()

	s.dog.Signal(provider.WatchResponseEnded)
	if !wasOpen {
		return
	}
	s.flushTranscript()
	if isCut {
		s.emit(provider.Event{Type: provider.EventTypeInterrupted, InterruptedBy: reason})
		return
	}
	s.emit(provider.Event{Type: provider.EventTypeResponseDone})
}

// onTurnStalled closes out a turn the provider walked away from, or an answer
// to a tool result that never came. The watchdog calls it on its own goroutine,
// having already decided the model owes the caller one of the two.
//
// The tool case has no turn to close (the call's own turn ended when it was
// made), so the turn the model owed is reported started and stalled in one
// breath: the consumer always sees one RESPONSE_STARTED and one ending. What
// the service goes on to send for the turn it was told is over is not wanted
// until it marks a boundary or something is said to it again.
func (s *Session) onTurnStalled(hasAudioArrived bool) {
	s.loopMu.Lock()
	defer s.loopMu.Unlock()

	s.mu.Lock()
	wasOwed := s.isAnswerOwed.Swap(false)
	wasOpen := s.isTurnOpen.Swap(false)
	if !wasOpen && !wasOwed {
		s.mu.Unlock()
		// The turn ended between the watchdog deciding and this running.
		return
	}
	s.isFenced, s.isPreempted, s.preemptReason = false, false, ""
	s.isDropping = true
	s.isTailPossible = false
	s.mu.Unlock()

	reason := "the provider never started speaking"
	switch {
	case hasAudioArrived:
		reason = "the provider stopped partway through speaking"
	case !wasOpen:
		reason = "the provider never answered a tool result"
	}
	s.log.Warn("turn abandoned", "reason", reason, "hasAudioArrived", hasAudioArrived)
	if !wasOpen {
		s.emit(provider.Event{Type: provider.EventTypeResponseStarted})
	}
	s.flushTranscript()
	// Not fatal: the session is still usable and the caller heard whatever did
	// arrive. The flow decides what to say next.
	s.emit(provider.Event{Type: provider.EventTypeError, Text: reason, Err: errors.New(reason)})
	s.emit(provider.Event{Type: provider.EventTypeResponseDone, IsAbandoned: true})
}

// emit delivers an event, dropping it only once the session is finished and
// there is nowhere left to put it.
//
// The read loop owns the channel and closes it when it ends. The watchdog is the
// only other goroutine that emits, and the read loop stops it and waits for it
// (dog.Stop) before its last events, so nothing follows CLOSED and nothing
// sends on a closed channel.
//
// The room in the channel is tried first, on its own. The last events of a
// session (the failure that ended it, and the CLOSED that follows) are produced
// after the socket is gone, so a single select between the channel and the
// connection being over would choose between two ready cases at random and lose
// about half of them. The consumer is still there and the channel still has
// room; what the connection says is only that nobody is obliged to read any
// more.
func (s *Session) emit(event provider.Event) {
	select {
	case s.events <- event:
		return
	default:
	}
	select {
	case s.events <- event:
	case <-s.conn.Done():
		// The session is over and the consumer has stopped keeping up.
	}
}
