// SPDX-License-Identifier: Apache-2.0

// Package transcript owns the order of a call's conversation.
//
// A whole-call transcript has two producers — the conversational engine's own
// transcript of the AI leg, and recognition of the human phase's streamed
// audio — and one invariant that both must respect: `seq` is dense and
// per-call, because it is the total order the client sorts on and the cursor
// the backfill resumes from. Two producers allocating from their own counters
// would collide on uq_transcripts_call_id_seq.
//
// So exactly one goroutine per call allocates seq, writes the row and
// publishes the event, and both producers post to its mailbox. That makes the
// ordering a structural fact rather than a runtime hope, and it is the same
// actor-per-call shape telephony.Registry already uses.
package transcript

import (
	"context"
	"log/slog"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// Publisher is the slice of events.Hub this package needs.
type Publisher interface {
	Publish(ctx context.Context, ev events.Event, scope events.Scope) events.Event
}

// Store is the slice of the ledger this package writes to.
type Store interface {
	InsertTranscriptLine(ctx context.Context, callID uuid.UUID, line store.TranscriptLine) error
}

// Line is one thing said or done, as a producer reports it. Seq, occurredAt
// and offsetMs are deliberately absent: they are the actor's to assign, and a
// producer that could set them could break the order.
type Line struct {
	Speaker     string
	Kind        string
	Text        string
	Content     map[string]any
	PartyID     *uuid.UUID
	AgentID     *uuid.UUID
	Language    string
	Source      string
	Provider    string
	UtteranceID string
	// IsFinal false means a guess that will be contradicted within a second:
	// it reaches the stream but never the ledger, and never takes a seq.
	IsFinal bool

	// SpokenAt is when the words were said, when the producer knows: a
	// caller's utterance is transcribed after it was spoken, and a line
	// stamped at arrival can land later than the bot's reaction to it (#587).
	// With it the line carries speechStartMs — the words' time beside
	// occurredAt and offsetMs, which stay the arrival time. seq stays in
	// receipt order, so a late-transcribed line is the one
	// content.isTranscribedLate marks.
	SpokenAt time.Time

	// ProductionStartedAt is when producing this line began, when the
	// producer knows: the response's start for the bot's words, and the tool
	// call's receipt for a tool line. Only those can answer caller speech;
	// the actor uses it to tell a late transcription from speech that merely
	// overlapped. Zero where the start is not known.
	ProductionStartedAt time.Time
}

func (l Line) content() map[string]any {
	if l.Content != nil {
		return l.Content
	}
	return map[string]any{"text": l.Text}
}

// mailbox depth. A transcript line is small and rare next to a media frame;
// this is generous enough that overflow means something upstream is broken,
// not that a caller talked quickly.
const mailboxDepth = 256

// Actor is one call's transcript. Use Registry.For to get one.
type Actor struct {
	callID     uuid.UUID
	callType   events.CallType
	answeredAt time.Time

	store Store
	pub   Publisher
	log   *slog.Logger

	in   chan Line
	done chan struct{}
	once sync.Once

	// audience is read by the actor goroutine and written by whoever learns
	// that an agent joined, so it is guarded rather than owned.
	mu       sync.RWMutex
	agentIDs []uuid.UUID

	// seq is owned by the actor goroutine alone. No lock, by construction.
	seq int

	// latestReactionStartedAt is the newest production start stored for
	// something that can answer caller speech: a tool call, or a bot turn.
	// Caller lines never enter it, and a bot turn the caller cut began before
	// their speech, so neither can make a following utterance read as answered
	// before it was said. Owned by the actor goroutine, like seq.
	latestReactionStartedAt time.Time

	// state is the last transcription state published for this call. Held here
	// because this is the only thing that publishes one, so a reader asking
	// anything else would be asking a second source — and two sources of a
	// health indicator disagree exactly when it matters.
	stateMu sync.RWMutex
	state   string
}

// TranscriptionState values, byte-identical with the contract enum.
const (
	StateIdle       = "IDLE"
	StateConnecting = "CONNECTING"
	StateLive       = "LIVE"
	StateDegraded   = "DEGRADED"
	StateError      = "ERROR"
	StateStopped    = "STOPPED"
	// StateEnded is never assigned here and that is not an oversight: ENDED is
	// the *snapshot's* answer for a call that is over, produced by the
	// transcript handler when the call is no longer live and no actor remains
	// to ask. It stays in this mirror so the mirror is complete — a reader
	// comparing it against the contract enum must not find a value missing and
	// conclude the contract has one nothing produces. (C4 filed it as dead; it
	// is not, and the compile lock said so.)
	StateEnded = "ENDED"
)

// CurrentState reports the last state published for this call, so a client
// fetching a snapshot is told the same thing the stream would have told it.
// IDLE until something says otherwise: a call nobody is transcribing is not
// connecting, and saying so would be an invention.
func (a *Actor) CurrentState() string {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	if a.state == "" {
		return StateIdle
	}
	return a.state
}

// SetAudience records who may see this call's transcript: the agents who are
// on it. During the bot phase there is nobody, which is exactly why an agent
// joining mid-call must backfill over REST rather than expect the stream to
// have carried the bot phase to them.
//
// It takes agents and not a queue. A queue-scoped transcript reaches every
// agent staffed on that queue, whether or not they are on the call — see
// events.Subscriber.wants, where a queue match is an alternative to an agent
// match, not an additional restriction. The same conversation served over REST
// is guarded by "you are on this call" (httpapi.mayReadTranscript), and two
// different answers to who may see a conversation is the defect this closes,
// not a feature to keep one side of.
func (a *Actor) SetAudience(agentIDs []uuid.UUID) {
	a.mu.Lock()
	a.agentIDs = append(a.agentIDs[:0], agentIDs...)
	a.mu.Unlock()
}

// scope addresses a transcript event to the agents on the call, and to nobody
// else.
//
// The only fact stored is which agents those are. During the bot phase there
// are none, and the empty scope that produces is not a second state needing a
// name: the hub is default-deny, so it reaches supervisors and administrators
// and no agent — the same answer httpapi.mayReadTranscript gives over REST.
//
// The customer is a speaker in this transcript and never a member of its
// audience. There is no customer subscriber; a caller is on the phone, not on
// the event stream.
func (a *Actor) scope() events.Scope {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if len(a.agentIDs) == 0 {
		return events.Scope{}
	}
	return events.Scope{AgentIDs: append([]uuid.UUID(nil), a.agentIDs...)}
}

// Post hands a line to the actor. It never blocks the caller: a producer is
// either a call actor or a media path, and neither may stall on a database.
func (a *Actor) Post(line Line) {
	select {
	case <-a.done:
	case a.in <- line:
	default:
		a.log.Error("transcript mailbox full, line dropped",
			"callId", a.callID, "speaker", line.Speaker)
	}
}

// State publishes how live transcription is faring, so the panel can say so
// rather than silently show nothing.
func (a *Actor) State(state, reason string, degraded []string) {
	a.stateMu.Lock()
	a.state = state
	a.stateMu.Unlock()

	payload := map[string]any{"state": state}
	if reason != "" {
		payload["reason"] = reason
	}
	if len(degraded) > 0 {
		payload["degradedSpeakers"] = degraded
	}
	a.publish(events.TypeCallTranscriptionState, payload)
}

// Close stops the actor once its mailbox has drained.
func (a *Actor) Close() {
	a.once.Do(func() { close(a.in) })
	<-a.done
}

func (a *Actor) run() {
	defer close(a.done)
	for line := range a.in {
		a.handle(line)
	}
}

func (a *Actor) handle(line Line) {
	now := time.Now().UTC()

	// A partial is a guess. It reaches the stream so the panel feels live, and
	// stops there: storing it would make the ledger the only record in the
	// system containing text nobody said.
	if !line.IsFinal {
		a.publish(events.TypeCallTranscript, a.payload(line, 0, now, false, false, nil))
		return
	}

	// An empty final is real — leading silence produces one — and it must not
	// consume a seq. seq is the ordering base and the backfill cursor, so one
	// burned on silence leaves a permanent hole between an agent's snapshot
	// and their live tail, and nothing errors on the way. Checked here because
	// the actor is the only allocator: a guard anywhere else can be bypassed.
	if line.Kind == store.TranscriptKindText && strings.TrimSpace(line.Text) == "" {
		return
	}

	a.seq++
	seq := a.seq

	// occurredAt is when the line arrived. A caller's transcript trails its
	// speech — and can trail the bot's reaction to it — so an offset computed
	// here is the arrival offset, not the speaking offset; the speaking time
	// rides beside it when the producer knows it (#587).
	offset := 0
	if !a.answeredAt.IsZero() && now.After(a.answeredAt) {
		offset = int(now.Sub(a.answeredAt).Milliseconds())
	}
	var speechStartMs *int32
	if !line.SpokenAt.IsZero() && line.SpokenAt.Before(now) && !a.answeredAt.IsZero() {
		ms := int32(line.SpokenAt.Sub(a.answeredAt).Milliseconds())
		if ms < 0 {
			ms = 0
		}
		speechStartMs = &ms
	}

	// A caller line whose speaking time precedes the start of a stored tool
	// call or bot response was transcribed after something that could be the
	// reaction to it. The reviewer is told, or the later reaction still reads
	// as an answer to nothing. Arrival order alone is not enough: one caller
	// utterance can overtake another's transcription, and the final words of
	// the turn a caller cut can arrive after their speech began; neither is a
	// reaction. seq is not reordered for a late line either way: seq is the
	// cursor the backfill resumes from, and a moved row is a missed line.
	content := line.content()
	isLate := !line.SpokenAt.IsZero() && line.SpokenAt.Before(a.latestReactionStartedAt)
	if isLate {
		content = maps.Clone(content)
		content["isTranscribedLate"] = true
	}
	isReaction := line.Kind == store.TranscriptKindToolCall ||
		(line.Speaker == store.SpeakerBot && line.Kind == store.TranscriptKindText)
	if isReaction && line.ProductionStartedAt.After(a.latestReactionStartedAt) {
		a.latestReactionStartedAt = line.ProductionStartedAt
	}

	source := line.Source
	if source == "" {
		source = store.TranscriptSourceModel
	}
	row := store.TranscriptLine{
		Seq:           seq,
		OccurredAt:    now,
		Speaker:       line.Speaker,
		Kind:          line.Kind,
		Content:       content,
		SpeechStartMs: speechStartMs,
		PartyID:       line.PartyID,
		AgentID:       line.AgentID,
		OffsetMs:      offset,
		Language:      line.Language,
		Source:        source,
		Provider:      line.Provider,
		UtteranceID:   line.UtteranceID,
	}
	if a.store != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := a.store.InsertTranscriptLine(ctx, a.callID, row); err != nil {
			// The line is still published: a transcript the agent can read
			// beats one that is durable and invisible.
			a.log.Error("could not write a transcript line",
				"callId", a.callID, "seq", seq, "error", err)
		}
		cancel()
	}
	a.publish(events.TypeCallTranscript, a.payload(line, seq, now, true, isLate, speechStartMs))
}

func (a *Actor) payload(line Line, seq int, at time.Time, isFinal, isLate bool, speechStartMs *int32) map[string]any {
	source := line.Source
	if source == "" {
		source = store.TranscriptSourceModel
	}
	payload := map[string]any{
		"utteranceId": line.UtteranceID,
		"speaker":     line.Speaker,
		"kind":        line.Kind,
		"isFinal":     isFinal,
		"text":        line.Text,
		"source":      source,
	}
	if isFinal {
		payload["seq"] = seq
		if !a.answeredAt.IsZero() && at.After(a.answeredAt) {
			payload["offsetMs"] = int(at.Sub(a.answeredAt).Milliseconds())
		}
		if isLate {
			payload["isTranscribedLate"] = true
		}
		if speechStartMs != nil {
			payload["speechStartMs"] = int(*speechStartMs)
		}
	}
	if line.AgentID != nil {
		payload["agentId"] = *line.AgentID
	}
	if line.PartyID != nil {
		payload["partyId"] = *line.PartyID
	}
	if line.Language != "" {
		payload["language"] = line.Language
	}
	return payload
}

func (a *Actor) publish(t events.Type, payload map[string]any) {
	if a.pub == nil {
		return
	}
	callID := a.callID
	a.pub.Publish(context.Background(), events.Event{
		Type:     t,
		CallID:   &callID,
		CallType: a.callType,
		Payload:  payload,
	}, a.scope())
}

// Registry hands out one actor per call and closes them when the call is over.
type Registry struct {
	store Store
	pub   Publisher
	log   *slog.Logger

	mu     sync.Mutex
	actors map[uuid.UUID]*Actor
}

func NewRegistry(st Store, pub Publisher, log *slog.Logger) *Registry {
	if log == nil {
		log = slog.Default()
	}
	return &Registry{store: st, pub: pub, log: log, actors: map[uuid.UUID]*Actor{}}
}

// For returns the call's actor, starting one on first use. answeredAt anchors
// offsetMs at the first answer by anybody, which is also when record_session
// begins — so the offsets line up with the recording's timeline.
func (r *Registry) For(callID uuid.UUID, callType events.CallType, answeredAt time.Time) *Actor {
	r.mu.Lock()
	defer r.mu.Unlock()
	if a, ok := r.actors[callID]; ok {
		return a
	}
	a := &Actor{
		callID:     callID,
		callType:   callType,
		answeredAt: answeredAt,
		store:      r.store,
		pub:        r.pub,
		log:        r.log,
		in:         make(chan Line, mailboxDepth),
		done:       make(chan struct{}),
	}
	go a.run()
	r.actors[callID] = a
	return a
}

// Lookup returns the call's actor if one exists, without starting one.
func (r *Registry) Lookup(callID uuid.UUID) (*Actor, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.actors[callID]
	return a, ok
}

// SetAudience records who may see a call's transcript, if the call has an
// actor. A call with none is not an error: an actor is opened either by a bot
// phase or, once the call reaches an agent, by the same place that attaches the
// tap — and a call with neither is one nothing transcribes.
func (r *Registry) SetAudience(callID uuid.UUID, agentIDs []uuid.UUID) {
	r.mu.Lock()
	a, ok := r.actors[callID]
	r.mu.Unlock()
	if ok {
		a.SetAudience(agentIDs)
	}
}

// Close drains and retires the call's actor.
func (r *Registry) Close(callID uuid.UUID) {
	r.mu.Lock()
	a, ok := r.actors[callID]
	delete(r.actors, callID)
	r.mu.Unlock()
	if ok {
		a.Close()
	}
}
