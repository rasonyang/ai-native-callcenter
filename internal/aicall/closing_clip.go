// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/media"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
	"github.com/rasonyang/ai-native-callcenter/internal/provider/ratemeter"
)

// Closing lines played from a clip (#382).
//
// A tool that moves a call into a terminal phase is answered with the phase's
// line, and the model then takes a second turn to voice text the platform
// already holds. On a profile with PlaysClosingLineFromClip the platform plays
// the line itself: the deployment's own provider has said it once before, in
// the flow's voice, in a session that does nothing else (clipStore), and the
// call plays that recording as a turn of its own (Session.PlayClip). The
// tool's answer then asks the model for no turn and tells it that the line is
// being said (lineBeingSaid).
//
// Only a line with no {slots.…} has a clip, and a call never waits for one:
// without it the call goes the way described at answerToolCall.

// lineClip is one line as the provider said it: its text, and the audio in the
// chunks and the output format the provider sent.
type lineClip struct {
	text  string
	audio [][]byte
}

// clipKey is everything that decides how a line sounds.
type clipKey struct {
	text, lang, voice, model string
}

// clipRenderTimeout bounds one session that makes clips, all its lines
// included, so that a provider that goes quiet cannot hold the slot for ever.
const clipRenderTimeout = 2 * time.Minute

// maxClipPlayout is the longest clip that is kept. A clip is queued on the leg
// in one go, and the leg's queue holds 30 s: a longer one would lose its end.
const maxClipPlayout = 25 * time.Second

// clipStore makes the clips and keeps them, in memory, for the process's life.
type clipStore struct {
	profile  provider.Profile
	sessions SessionFactory
	starts   SessionStarts
	log      *slog.Logger

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu sync.Mutex
	// clips holds the lines that are settled: nil for one the provider did not
	// say as written, which stays without a clip.
	clips map[clipKey]*lineClip
	// making are the lines a session is making now.
	making map[clipKey]bool
}

func newClipStore(cfg OrchestratorConfig) *clipStore {
	c := &clipStore{profile: cfg.Profile, sessions: cfg.Sessions, starts: cfg.SessionStarts, log: cfg.Logger,
		clips: map[clipKey]*lineClip{}, making: map[clipKey]bool{}}
	c.ctx, c.cancel = context.WithCancel(context.Background())
	return c
}

// stop ends a session that is making clips and waits for it to be gone.
func (c *clipStore) stop() {
	c.mu.Lock()
	c.cancel()
	c.mu.Unlock()
	c.wg.Wait()
}

func (c *clipStore) key(spec *flow.Spec, lang, text string) clipKey {
	return clipKey{text: text, lang: lang, voice: spec.Global.Voice, model: c.profile.Model}
}

// keys are the lines of the flow that can have a clip: each terminal phase's
// own, where it is the same on every call.
func (c *clipStore) keys(spec *flow.Spec, lang string) []clipKey {
	if !c.profile.PlaysClosingLineFromClip {
		return nil
	}
	var keys []clipKey
	for _, node := range spec.Nodes {
		text := strings.TrimSpace(node.Announce.For(lang))
		if node.IsTerminal && text != "" && !strings.Contains(text, "{slots.") {
			keys = append(keys, c.key(spec, lang, text))
		}
	}
	return keys
}

// prepare starts one session for the flow's lines that have no clip and are
// not being made, if there are any, and returns at once.
func (c *clipStore) prepare(spec *flow.Spec, lang string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx.Err() != nil {
		return
	}
	var missing []clipKey
	for _, key := range c.keys(spec, lang) {
		if _, isSettled := c.clips[key]; !isSettled && !c.making[key] {
			c.making[key] = true
			missing = append(missing, key)
		}
	}
	if len(missing) == 0 {
		return
	}
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		err := c.make(missing)
		c.mu.Lock()
		for _, key := range missing {
			delete(c.making, key)
		}
		c.mu.Unlock()
		switch {
		case err == nil || c.ctx.Err() != nil:
		case errors.Is(err, errNoRoom):
			c.log.Info("the calls have the provider's session window; "+
				"the clips of the flow's closing lines are left to a later call", "flowId", spec.ID)
		default:
			c.log.Warn("the clips of a flow's closing lines were not all made; a later call tries again",
				"flowId", spec.ID, "isQuota", errors.Is(err, provider.ErrQuotaExceeded), "error", err)
		}
	}()
}

// of is the clip of a line, nil when there is none.
func (c *clipStore) of(spec *flow.Spec, lang, text string) *lineClip {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.clips[c.key(spec, lang, text)]
}

// hasAny reports whether any line of the flow has a clip.
func (c *clipStore) hasAny(spec *flow.Spec, lang string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, key := range c.keys(spec, lang) {
		if c.clips[key] != nil {
			return true
		}
	}
	return false
}

// errNoRoom is a session not started because the calls have taken the
// provider's session window.
var errNoRoom = errors.New("aicall: no room in the provider's session window to make clips")

// takeStart counts the session's start if there is room for it now and no call
// is waiting for one. It never waits: a place in the meter's queue is a call's.
func (c *clipStore) takeStart() error {
	if c.starts == nil {
		return nil
	}
	// A context that has ended takes the start back unless it was made at once.
	now, cancel := context.WithCancel(c.ctx)
	cancel()
	if _, err := c.starts.AwaitStart(now, ratemeter.StartWaitBound); err != nil {
		return errNoRoom
	}
	return nil
}

// make has one session say the lines, each once more when its words were not
// the line's. An error ends it with the lines after that still to be made.
func (c *clipStore) make(keys []clipKey) error {
	ctx, cancel := context.WithTimeout(c.ctx, clipRenderTimeout)
	defer cancel()
	if err := c.takeStart(); err != nil {
		return err
	}
	session, err := c.sessions(c.profile, c.log)
	if err != nil {
		return err
	}
	defer func() {
		closing, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = session.Close(closing)
	}()
	input, output := c.profile.FormatsFor(media.LawMu)
	if err := session.Start(ctx, provider.SessionConfig{
		Instructions: clipInstructions(keys[0].lang), OpeningText: keys[0].text,
		Language: keys[0].lang, Voice: keys[0].voice, Turn: provider.DefaultTurnDetection(),
		InputFormat: input, OutputFormat: output,
	}); err != nil {
		return err
	}
	for i, key := range keys {
		var clip *lineClip
		var said string
		for attempt := 1; attempt <= 2 && clip == nil; attempt++ {
			if i > 0 || attempt > 1 {
				if err := session.SpeakText(key.text, false); err != nil {
					return err
				}
			}
			var audio [][]byte
			if said, audio, err = nextTurn(ctx, session); err != nil {
				return err
			}
			if isSameWords(key.text, said) && len(audio) > 0 && playoutOf(audio, output) <= maxClipPlayout {
				clip = &lineClip{text: key.text, audio: audio}
			}
		}
		c.mu.Lock()
		c.clips[key] = clip
		c.mu.Unlock()
		if clip == nil {
			c.log.Warn("the provider did not say a closing line as written, twice; "+
				"the line stays with the model", "line", key.text, "said", said, "lang", key.lang)
		} else {
			c.log.Info("made the clip of a closing line", "line", key.text, "lang", key.lang,
				"playoutMs", playoutOf(clip.audio, output).Milliseconds())
		}
	}
	return nil
}

// nextTurn reads one whole turn. One that did not complete (cut short, given up,
// failed) has no audio: its words can be all there without the sound of them.
func nextTurn(ctx context.Context, session provider.VoiceSession) (said string, audio [][]byte, err error) {
	for {
		select {
		case <-ctx.Done():
			return "", nil, ctx.Err()
		case event, ok := <-session.Events():
			switch {
			case !ok:
				return "", nil, errors.New("aicall: the session that makes clips ended")
			case event.Type == provider.EventTypeError:
				return "", nil, fmt.Errorf("aicall: make a clip: %s: %w", event.Text, event.Err)
			case event.Type == provider.EventTypeAudioDelta:
				audio = append(audio, event.Audio)
			case event.Type == provider.EventTypeOutputTranscript && event.IsFinal:
				said += event.Text
			case event.Type == provider.EventTypeInterrupted,
				event.Type == provider.EventTypeResponseDone && (event.IsAbandoned || event.IsIncomplete):
				return said, nil, nil
			case event.Type == provider.EventTypeResponseDone:
				return said, audio, nil
			}
		}
	}
}

// isSameWords compares letters and digits only: a transcript punctuates as it
// likes.
func isSameWords(line, said string) bool {
	return bytes.Equal(appendToolTalkNorm(nil, line), appendToolTalkNorm(nil, said))
}

func playoutOf(audio [][]byte, format media.AudioFormat) time.Duration {
	samples := 0
	for _, chunk := range audio {
		samples += len(chunk)
	}
	if format.Encoding == media.EncodingPCM16 {
		samples /= 2
	}
	return time.Duration(samples) * time.Second / time.Duration(format.RateHz)
}

func clipInstructions(lang string) string {
	if strings.HasPrefix(lang, "zh") {
		return "你是电话语音助手。每一轮你只做一件事：把给你的那句话一字不差地说出来，" +
			"语气自然亲切，和打电话时一样。不要回答，不要添加任何内容。"
	}
	return "You are a voice assistant on the phone. In every turn you do one thing: say the line you are " +
		"given, word for word, in the natural, friendly tone of a phone call. Do not answer it and add nothing."
}

// lineBeingSaid tells the model, in the answer of the tool that ended the
// conversation, that the phase's line is playing.
func lineBeingSaid(line, lang string) string {
	if strings.HasPrefix(lang, "zh") {
		return "系统正在用你的声音对来电者说这句话：“" + line + "”你不用再说，也不要重复。" +
			"来电者如果接着说话或提问，就用一句话正常回答他。"
	}
	return "The system is saying this line to the caller now, in your voice: \"" + line + "\" " +
		"Do not say it and do not repeat it. If the caller goes on to speak or asks something, " +
		"answer them normally in one sentence."
}

// answeredSeq is the number of the caller utterance the event's response
// answers, 0 for none.
func answeredSeq(event Event) int {
	if event.answered == nil {
		return 0
	}
	return event.answered.seq
}

// closingClip is the clip that answers the tool call which has just moved the
// call into a terminal phase with a line, nil when the model is to say it. The
// model also says it when it has been asked for a turn that would follow the
// clip (an earlier answer of the batch, a wait line), and when the caller has
// spoken since the words this response answers: the clip would play over them.
func (o *Orchestrator) closingClip(event Event, batch *toolBatch, session *Session, runtime *flow.Runtime) *lineClip {
	if !session.CanAnswerQuietly() || (batch.isTurnAsked && !batch.isDeferred) || batch.isWaitLineSaid ||
		session.hasWordsAfter(answeredSeq(event)) {
		return nil
	}
	return o.clips.of(runtime.Engine().Spec(), runtime.Engine().Lang(), runtime.Announce())
}

// isAnswerDeferred reports whether an answer that asks for a turn waits for the
// end of its response: a later call of the batch may move the call into a
// phase whose line is played from a clip, and then no turn is wanted. The
// provider makes no turn before that end anyway.
func (o *Orchestrator) isAnswerDeferred(batch *toolBatch, runtime *flow.Runtime) bool {
	if batch.clip != nil || batch.isDeferred {
		return true
	}
	return !batch.isTurnAsked && o.clips.hasAny(runtime.Engine().Spec(), runtime.Engine().Lang())
}

// useClip records that the armed ending's line is said from a clip: the model
// is not told that it owes the line (refuseHangupWhileLineOwed), and the line is
// played again where it would be asked for again (askForLineAgain).
func (a *callActions) useClip(clip *lineClip) {
	a.mu.Lock()
	a.clip = clip
	a.mu.Unlock()
}

// dropClip gives the line back to the model: the caller spoke before its clip
// could start (sayClip). The model answers them, and owes the line as on a call
// without a clip.
func (a *callActions) dropClip() {
	a.mu.Lock()
	a.clip = nil
	a.mu.Unlock()
}

// startClip answers the calls held so far without a turn and has the batch's
// clip played, once: at the end of the response, or before a slow tool that
// follows, which the caller must not wait for.
func (o *Orchestrator) startClip(batch *toolBatch, isAnswerCut bool, session *Session, runtime *flow.Runtime,
	actions *callActions, recorder *callRecorder, log *slog.Logger) {

	o.answerHeldQuietly(batch.held, isAnswerCut, session, runtime, recorder, log)
	batch.held = nil
	if !batch.isClipStarted {
		batch.isClipStarted = true
		actions.playClip(batch.clip, batch.clipAnswers)
	}
}

// playClip plays the clip of the armed ending's line after a response that
// answered the caller's utterance numbered answered.
func (a *callActions) playClip(clip *lineClip, answered int) {
	a.session.PlayClip(clipCue{lineClip: clip, answered: answered, onCallerFirst: func() {
		a.dropClip()
		a.log.Info("the caller spoke before the closing line's clip could start; " +
			"they are answered first, and the line is the model's to say")
	}})
}

// clipCue is a clip to play. answered is the caller utterance (callerTurn.seq)
// that the response before it answered. onCallerFirst is called, on the model
// pump, in place of playing it over anything they have said since.
type clipCue struct {
	*lineClip
	answered      int
	onCallerFirst func()
}

// PlayClip has the clip played as a turn of the bot's, once no response of the
// model's is open, unless the caller speaks first.
func (s *Session) PlayClip(cue clipCue) {
	select {
	case s.clipDue <- cue:
	case <-s.done:
	}
}

// clipsDue is the channel the model pump takes a clip from, nil while a
// response is open: what it still sends would be taken for the clip's turn.
func (s *Session) clipsDue() <-chan clipCue {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.openTurns > 0 {
		return nil
	}
	return s.clipDue
}

// sayClip plays a clip as the turn a model that said the line would have made.
// It runs on the model pump, so no event of the model's falls inside it, nor
// between the look at the caller and the turn.
func (s *Session) sayClip(clip clipCue) {
	if s.hasWordsAfter(clip.answered) {
		clip.onCallerFirst()
		return
	}
	s.handleModelEvent(provider.Event{Type: provider.EventTypeResponseStarted})
	s.mu.Lock()
	s.clipTurn = s.turnSeq
	s.mu.Unlock()
	s.handleModelEvent(provider.Event{Type: provider.EventTypeOutputTranscript, Text: clip.text, IsFinal: true})
	for _, audio := range clip.audio {
		s.handleModelEvent(provider.Event{Type: provider.EventTypeAudioDelta, Audio: audio})
	}
	s.handleModelEvent(provider.Event{Type: provider.EventTypeResponseDone})
}

func (s *Session) isClipTurn(turn int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return turn != 0 && turn == s.clipTurn
}
