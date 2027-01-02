// SPDX-License-Identifier: Apache-2.0

package transcript

import (
	"context"
	"io"
	"log/slog"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/events"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

type fakeStore struct {
	mu      sync.Mutex
	lines   []store.TranscriptLine
	byCall  map[uuid.UUID][]store.TranscriptLine
	err     error
	lastErr error
}

func (f *fakeStore) InsertTranscriptLine(_ context.Context, callID uuid.UUID, line store.TranscriptLine) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	// Mirror PostgreSQL's ON CONFLICT (call_id, seq) DO NOTHING so colliding
	// post-restart seq numbers are dropped silently here as they are in the DB.
	for _, existing := range f.byCall[callID] {
		if existing.Seq == line.Seq {
			return nil
		}
	}
	if f.byCall == nil {
		f.byCall = map[uuid.UUID][]store.TranscriptLine{}
	}
	f.byCall[callID] = append(f.byCall[callID], line)
	f.lines = append(f.lines, line)
	return nil
}

func (f *fakeStore) LastTranscriptSeq(_ context.Context, callID uuid.UUID) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lastErr != nil {
		return 0, f.lastErr
	}
	if f.err != nil {
		return 0, f.err
	}
	maxSeq := 0
	for _, l := range f.byCall[callID] {
		if l.Seq > maxSeq {
			maxSeq = l.Seq
		}
	}
	return maxSeq, nil
}

func (f *fakeStore) MarkTranscriptHeard(_ context.Context, _ uuid.UUID, seq int, heard string, playedMs *int32) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.lines {
		if f.lines[i].Seq == seq {
			f.lines[i].Content["heard"] = heard
			delete(f.lines[i].Content, "playedMs")
			if playedMs != nil {
				f.lines[i].Content["playedMs"] = *playedMs
			}
		}
	}
	return nil
}

func (f *fakeStore) all() []store.TranscriptLine {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]store.TranscriptLine(nil), f.lines...)
}

type fakePub struct {
	mu     sync.Mutex
	events []events.Event
	scopes []events.Scope
}

func (f *fakePub) Publish(_ context.Context, ev events.Event, scope events.Scope) events.Event {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, ev)
	f.scopes = append(f.scopes, scope)
	return ev
}

func (f *fakePub) all() []events.Event {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]events.Event(nil), f.events...)
}

func newFixture(t *testing.T) (*Actor, *fakeStore, *fakePub, func()) {
	t.Helper()
	st, pub := &fakeStore{}, &fakePub{}
	reg := NewRegistry(st, pub, discard())
	callID := uuid.Must(uuid.NewV7())
	actor := reg.For(callID, "INBOUND", time.Now().UTC().Add(-10*time.Second))
	var once sync.Once
	flush := func() { once.Do(func() { reg.Close(callID) }) }
	t.Cleanup(flush)
	return actor, st, pub, flush
}

func waitForEvents(t *testing.T, pub *fakePub, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(pub.all()) >= n {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("only %d events published, want %d", len(pub.all()), n)
}

func final(speaker, text string) Line {
	return Line{Speaker: speaker, Kind: store.TranscriptKindText, Text: text, IsFinal: true}
}

// Both producers post to one actor, and the order they are accepted in is the
// order the transcript has. seq is dense from 1 because it is a cursor.
func TestSeqIsDenseAndPerCallAcrossBothProducers(t *testing.T) {
	t.Parallel()
	actor, st, _, flush := newFixture(t)

	actor.Post(final(store.SpeakerBot, "thanks for calling"))
	actor.Post(final(store.SpeakerCustomer, "I need help"))
	actor.Post(Line{Speaker: store.SpeakerHumanAgent, Kind: store.TranscriptKindText,
		Text: "I can see the order", Source: store.TranscriptSourceASR, IsFinal: true})
	flush()

	lines := st.all()
	if len(lines) != 3 {
		t.Fatalf("stored %d lines, want 3", len(lines))
	}
	for i, l := range lines {
		if l.Seq != i+1 {
			t.Errorf("line %d has seq %d, want %d", i, l.Seq, i+1)
		}
	}
	if lines[0].Source != store.TranscriptSourceModel {
		t.Errorf("the bot's line defaulted to source %q, want MODEL", lines[0].Source)
	}
	if lines[2].Source != store.TranscriptSourceASR {
		t.Errorf("the agent's line has source %q, want ASR", lines[2].Source)
	}
}

// An empty final is real: leading silence produces one. It must not consume a
// seq, because seq is both the ordering base and the backfill cursor — one
// burned on silence leaves a permanent hole between snapshot and tail that
// surfaces no error anywhere. Asserting on the row count alone would pass
// while that defect shipped, so this asserts the counter did not move.
func TestAnEmptyFinalTakesNoSeq(t *testing.T) {
	t.Parallel()
	actor, st, pub, flush := newFixture(t)

	actor.Post(final(store.SpeakerCustomer, "hello"))
	actor.Post(final(store.SpeakerCustomer, ""))
	actor.Post(final(store.SpeakerCustomer, "   \t\n "))
	actor.Post(final(store.SpeakerCustomer, "are you there"))
	flush()

	lines := st.all()
	if len(lines) != 2 {
		t.Fatalf("stored %d lines, want 2", len(lines))
	}
	// The decisive assertion: the surviving lines are 1 and 2, not 1 and 4.
	if lines[0].Seq != 1 || lines[1].Seq != 2 {
		t.Fatalf("seq went %d,%d — an empty final consumed a number",
			lines[0].Seq, lines[1].Seq)
	}
	for _, ev := range pub.all() {
		if ev.Type == events.TypeCallTranscript && ev.Payload["text"] == "" {
			t.Error("an empty final was published")
		}
	}
}

// A partial reaches the stream so the panel feels live, and stops there: the
// ledger never holds text nobody said, and a guess takes no place in the order.
func TestAPartialIsPublishedButNeverStoredAndTakesNoSeq(t *testing.T) {
	t.Parallel()
	actor, st, pub, flush := newFixture(t)

	actor.Post(Line{Speaker: store.SpeakerCustomer, Kind: store.TranscriptKindText,
		Text: "I need", Source: store.TranscriptSourceASR})
	actor.Post(Line{Speaker: store.SpeakerCustomer, Kind: store.TranscriptKindText,
		Text: "I need help", Source: store.TranscriptSourceASR, IsFinal: true})
	flush()

	lines := st.all()
	if len(lines) != 1 || lines[0].Seq != 1 {
		t.Fatalf("stored %+v, want one line at seq 1", lines)
	}
	published := pub.all()
	if len(published) != 2 {
		t.Fatalf("published %d events, want 2", len(published))
	}
	if published[0].Payload["isFinal"] != false {
		t.Error("the first event was not marked as a partial")
	}
	if _, ok := published[0].Payload["seq"]; ok {
		t.Error("a partial carried a transcript seq")
	}
	if published[1].Payload["seq"] != 1 {
		t.Errorf("the final carried seq %v, want 1", published[1].Payload["seq"])
	}
}

// During the bot phase there is no agent party, so the events reach
// supervisors and administrators only — which is exactly why an agent joining
// later must backfill.
func TestAudienceIsEmptyUntilAnAgentJoins(t *testing.T) {
	t.Parallel()
	actor, _, pub, flush := newFixture(t)

	// Whose supervisors may follow it is said apart from the agents.
	withTheBot := events.Involved{IsEverySupervisor: true}
	actor.SetAudience(nil, withTheBot)
	actor.Post(final(store.SpeakerBot, "thanks for calling"))
	// The actor evaluates the audience when it publishes, not when the line was
	// posted, so the bot line has to be through before the agent joins for this
	// to assert anything. That ordering is the test's problem, not a rule the
	// actor owes: an audience only ever grows, and a late-joining agent is
	// entitled to the whole transcript anyway — which is what the backfill is.
	waitForEvents(t, pub, 1)

	agentID := uuid.Must(uuid.NewV7())
	withAnAgent := events.Involved{AgentIDs: []uuid.UUID{agentID}, QueueIDs: []uuid.UUID{uuid.Must(uuid.NewV7())}}
	actor.SetAudience([]uuid.UUID{agentID}, withAnAgent)
	actor.Post(final(store.SpeakerHumanAgent, "how can I help"))
	flush()

	pub.mu.Lock()
	defer pub.mu.Unlock()
	if len(pub.scopes) != 2 {
		t.Fatalf("published %d events, want 2", len(pub.scopes))
	}
	// The only fact stored is which agents are on the call. During the bot
	// phase there are none, and the hub is default-deny, so that empty scope
	// reaches supervisors and no agent — the same answer REST gives.
	if len(pub.scopes[0].AgentIDs) != 0 {
		t.Errorf("the bot phase was scoped to %v", pub.scopes[0].AgentIDs)
	}
	if pub.scopes[0].IsBroadcast {
		t.Error("the bot phase was published as a broadcast")
	}
	if len(pub.scopes[1].AgentIDs) != 1 || pub.scopes[1].AgentIDs[0] != agentID {
		t.Errorf("the human phase was scoped to %v", pub.scopes[1].AgentIDs)
	}
	if pub.scopes[1].IsBroadcast {
		t.Error("the human phase was published as a broadcast")
	}
	for i, want := range []events.Involved{withTheBot, withAnAgent} {
		if got := pub.scopes[i].Involved; !reflect.DeepEqual(got, want) {
			t.Errorf("line %d involves %+v, want %+v", i+1, got, want)
		}
	}
}

// A line the database refuses is still published: a transcript the agent can
// read beats one that is durable and invisible.
func TestAStoreFailureStillReachesTheStream(t *testing.T) {
	t.Parallel()
	st, pub := &fakeStore{err: context.DeadlineExceeded}, &fakePub{}
	reg := NewRegistry(st, pub, discard())
	callID := uuid.Must(uuid.NewV7())
	actor := reg.For(callID, "INBOUND", time.Now().UTC())
	actor.Post(final(store.SpeakerBot, "still spoken"))
	reg.Close(callID)

	if got := len(pub.all()); got != 1 {
		t.Fatalf("published %d events, want 1", got)
	}
}

// offsetMs is measured from the answer, so it lines up with the recording.
func TestOffsetIsMeasuredFromAnswer(t *testing.T) {
	t.Parallel()
	actor, st, _, flush := newFixture(t) // answered 10s ago
	actor.Post(final(store.SpeakerBot, "hello"))
	flush()

	lines := st.all()
	if len(lines) != 1 {
		t.Fatalf("stored %d lines", len(lines))
	}
	if lines[0].OffsetMs < 9_000 || lines[0].OffsetMs > 60_000 {
		t.Errorf("offsetMs = %d, want ~10000", lines[0].OffsetMs)
	}
}

// The registry hands the same actor to both producers, which is the whole
// point: two allocators would collide on uq_transcripts_call_id_seq.
func TestTheRegistryReturnsOneActorPerCall(t *testing.T) {
	t.Parallel()
	reg := NewRegistry(&fakeStore{}, &fakePub{}, discard())
	callID := uuid.Must(uuid.NewV7())
	t.Cleanup(func() { reg.Close(callID) })

	first := reg.For(callID, "INBOUND", time.Now())
	second := reg.For(callID, "INBOUND", time.Now())
	if first != second {
		t.Error("the registry minted a second actor for one call")
	}
	if _, ok := reg.Lookup(callID); !ok {
		t.Error("the actor was not findable by call id")
	}
	if _, ok := reg.Lookup(uuid.Must(uuid.NewV7())); ok {
		t.Error("an unknown call produced an actor")
	}
}

// A snapshot must be told the same thing the stream would have told it, so the
// state lives where it is published. IDLE until something says otherwise: a
// call nobody is transcribing is not connecting.
func TestCurrentStateIsIdleUntilSomethingSaysOtherwise(t *testing.T) {
	t.Parallel()
	actor, _, _, flush := newFixture(t)
	if got := actor.CurrentState(); got != StateIdle {
		t.Errorf("CurrentState = %q before anything was published, want IDLE", got)
	}

	actor.State(StateConnecting, "", nil)
	if got := actor.CurrentState(); got != StateConnecting {
		t.Errorf("CurrentState = %q, want CONNECTING", got)
	}

	actor.State(StateDegraded, "ASR_SESSION_FAILED", []string{"CUSTOMER"})
	if got := actor.CurrentState(); got != StateDegraded {
		t.Errorf("CurrentState = %q, want DEGRADED", got)
	}
	flush()
}

// A caller's transcript arrives after the words were said — after the bot may
// already have reacted to them. offsetMs stays the arrival offset (that is
// what it is), the speaking time rides beside it as speechStartMs, and the
// line transcribed after its reaction is marked, so the reviewer reads the
// tool call as a reaction to those words rather than an answer to nothing.
func TestALateTranscribedCallerLineIsMarked(t *testing.T) {
	t.Parallel()
	actor, st, pub, flush := newFixture(t)

	actor.Post(final(store.SpeakerBot, "a one-sentence pitch"))
	// The words the tool call answered, spoken before the pitch ended but
	// transcribed 600 ms after the call landed.
	spoken := time.Now().UTC().Add(-3600 * time.Millisecond)
	actor.Post(Line{Speaker: store.SpeakerBot, Kind: store.TranscriptKindToolCall,
		Text: "record_lead", Content: map[string]any{"name": "record_lead"}, IsFinal: true,
		ProductionStartedAt: spoken.Add(2500 * time.Millisecond)})
	actor.Post(Line{Speaker: store.SpeakerCustomer, Kind: store.TranscriptKindText,
		Text: "an objection", IsFinal: true, SpokenAt: spoken})
	actor.Post(final(store.SpeakerCustomer, "said plainly now"))
	flush()

	lines := st.all()
	if len(lines) != 4 {
		t.Fatalf("stored %d lines, want 4", len(lines))
	}
	for i, l := range lines {
		if l.Seq != i+1 {
			t.Errorf("line %d has seq %d, want %d — seq stays in receipt order", i, l.Seq, i+1)
		}
	}
	late := lines[2]
	if !late.OccurredAt.After(spoken) {
		t.Errorf("occurredAt = %v stays the arrival time (after the speaking time %v)",
			late.OccurredAt, spoken)
	}
	if late.SpeechStartMs == nil || *late.SpeechStartMs <= 0 {
		t.Errorf("speechStartMs = %v, want the offset from the answer (answeredAt is 10 s ago)",
			late.SpeechStartMs)
	}
	if late.Content["isTranscribedLate"] != true {
		t.Errorf("a caller line transcribed after the tool call it caused is not marked; content = %v",
			late.Content)
	}
	for _, i := range []int{0, 1, 3} {
		if lines[i].Content["isTranscribedLate"] != nil {
			t.Errorf("line %d is marked isTranscribedLate though it was not late", i)
		}
	}
	if lines[3].SpeechStartMs != nil {
		t.Error("a caller line whose speaking time nobody reported carries none")
	}
	// Both the mark and the speaking offset reach the live stream.
	var sawLate, sawStart bool
	for _, ev := range pub.all() {
		if ev.Payload["isTranscribedLate"] == true {
			sawLate = true
		}
		if _, ok := ev.Payload["speechStartMs"]; ok {
			sawStart = true
		}
	}
	if !sawLate || !sawStart {
		t.Errorf("the stream carried isTranscribedLate=%v speechStartMs=%v, want both", sawLate, sawStart)
	}
}

// A bot response can be the reaction only if it began after the caller's
// speech did. The final words of the turn the caller cut often land after
// speech_started; that timing alone does not make them a reaction.
func TestACutBotTurnDoesNotMarkTheCallerLineLate(t *testing.T) {
	t.Parallel()
	actor, st, _, flush := newFixture(t)

	spoken := time.Now().UTC().Add(-1200 * time.Millisecond)
	actor.Post(Line{Speaker: store.SpeakerBot, Kind: store.TranscriptKindText,
		Text: "the answer already underway", IsFinal: true,
		ProductionStartedAt: spoken.Add(-800 * time.Millisecond)})
	actor.Post(Line{Speaker: store.SpeakerCustomer, Kind: store.TranscriptKindText,
		Text: "the caller cutting in", IsFinal: true, SpokenAt: spoken})
	flush()

	lines := st.all()
	if len(lines) != 2 {
		t.Fatalf("stored %d lines, want 2", len(lines))
	}
	if lines[1].Content["isTranscribedLate"] != nil {
		t.Errorf("the cut turn counted as a reaction; content = %v", lines[1].Content)
	}
}

// The caller starting their next sentence before the first one's transcript
// lands is ordinary overlapping speech. An earlier caller line cannot be a
// reaction to the later one, so it never marks anything late.
func TestAnEarlierCallerLineDoesNotMarkTheNextOneLate(t *testing.T) {
	t.Parallel()
	actor, st, _, flush := newFixture(t)

	firstSpoken := time.Now().UTC().Add(-1500 * time.Millisecond)
	secondSpoken := firstSpoken.Add(400 * time.Millisecond)
	actor.Post(Line{Speaker: store.SpeakerCustomer, Kind: store.TranscriptKindText,
		Text: "the first sentence", IsFinal: true, SpokenAt: firstSpoken})
	actor.Post(Line{Speaker: store.SpeakerCustomer, Kind: store.TranscriptKindText,
		Text: "the second sentence", IsFinal: true, SpokenAt: secondSpoken})
	flush()

	lines := st.all()
	if len(lines) != 2 {
		t.Fatalf("stored %d lines, want 2", len(lines))
	}
	for i, line := range lines {
		if line.Content["isTranscribedLate"] != nil {
			t.Errorf("line %d is marked late though only caller lines came first; content = %v",
				i, line.Content)
		}
	}
}

// A bot turn that began after speech started is something the late transcript
// can have caused, just as a tool call is.
func TestABotTurnStartedAfterSpeechMarksTheCallerLineLate(t *testing.T) {
	t.Parallel()
	actor, st, _, flush := newFixture(t)

	spoken := time.Now().UTC().Add(-1500 * time.Millisecond)
	actor.Post(Line{Speaker: store.SpeakerBot, Kind: store.TranscriptKindText,
		Text: "the reaction", IsFinal: true,
		ProductionStartedAt: spoken.Add(500 * time.Millisecond)})
	actor.Post(Line{Speaker: store.SpeakerCustomer, Kind: store.TranscriptKindText,
		Text: "what it answered", IsFinal: true, SpokenAt: spoken})
	flush()

	lines := st.all()
	if len(lines) != 2 {
		t.Fatalf("stored %d lines, want 2", len(lines))
	}
	if lines[1].Content["isTranscribedLate"] != true {
		t.Errorf("a bot turn started after the speech did not mark its late transcript; content = %v",
			lines[1].Content)
	}
}

// A speaking time from the future is clock skew on the producer's side; the
// line carries no speechStartMs rather than a time it could not have happened
// at.
func TestAFutureSpeakingTimeCarriesNoOffset(t *testing.T) {
	t.Parallel()
	actor, st, _, flush := newFixture(t)

	actor.Post(Line{Speaker: store.SpeakerCustomer, Kind: store.TranscriptKindText,
		Text: "words", IsFinal: true, SpokenAt: time.Now().UTC().Add(time.Hour)})
	flush()

	lines := st.all()
	if len(lines) != 1 {
		t.Fatalf("stored %d lines, want 1", len(lines))
	}
	if lines[0].SpeechStartMs != nil {
		t.Errorf("a future speaking time produced speechStartMs %v, want none",
			*lines[0].SpeechStartMs)
	}
}

// A turn cut partway through is marked on its stored line with how much the
// caller heard; a mark for a different turn is not the last bot line's to
// take (#579).
func TestACutTurnIsMarkedWithWhatTheCallerHeard(t *testing.T) {
	t.Parallel()
	actor, st, _, flush := newFixture(t)

	actor.Post(Line{Speaker: store.SpeakerBot, Kind: store.TranscriptKindText,
		Text: "the line the model wrote", IsFinal: true, UtteranceID: "bot-7-1", Turn: 7})
	actor.PostMark(Mark{Turn: 7, PlayedMs: 420})
	actor.PostMark(Mark{Turn: 99, PlayedMs: -1})
	actor.Post(Line{Speaker: store.SpeakerBot, Kind: store.TranscriptKindText,
		Text: "a fragment nobody heard", IsFinal: true, UtteranceID: "bot-8-1", Turn: 8})
	actor.PostMark(Mark{Turn: 8, PlayedMs: -1})
	flush()

	lines := st.all()
	if len(lines) != 2 {
		t.Fatalf("stored %d lines, want 2", len(lines))
	}
	if lines[0].Content["heard"] != "PARTIAL" || lines[0].Content["playedMs"] != int32(420) {
		t.Errorf("cut turn stored content %v, want heard=PARTIAL playedMs=420", lines[0].Content)
	}
	if lines[1].Content["heard"] != "NONE" {
		t.Errorf("unheard turn stored content %v, want heard=NONE", lines[1].Content)
	}
}

// A cut can be reported before the turn's final transcript. The mark waits for
// that turn's line instead of dropping, and a later contradictory mark for the
// same turn does not replace it.
func TestAMarkWaitsForItsTurnsLine(t *testing.T) {
	t.Parallel()
	actor, st, _, flush := newFixture(t)

	actor.PostMark(Mark{Turn: 7, PlayedMs: 210})
	actor.Post(Line{Speaker: store.SpeakerBot, Kind: store.TranscriptKindText,
		Text: "the final that landed after its cut", IsFinal: true, UtteranceID: "bot-7-1", Turn: 7})
	actor.PostMark(Mark{Turn: 7, PlayedMs: -1})
	flush()

	lines := st.all()
	if len(lines) != 1 {
		t.Fatalf("stored %d lines, want 1", len(lines))
	}
	if lines[0].Content["heard"] != "PARTIAL" || lines[0].Content["playedMs"] != int32(210) {
		t.Errorf("late line stored content %v, want heard=PARTIAL playedMs=210", lines[0].Content)
	}
}

// A final already judged unheard by the session carries NONE into the row,
// without waiting for a cut event that a stale cancellation never raises.
func TestAnUnheardFinalIsStoredWithItsMark(t *testing.T) {
	t.Parallel()
	actor, st, _, flush := newFixture(t)

	actor.Post(Line{Speaker: store.SpeakerBot, Kind: store.TranscriptKindText,
		Text: "nobody heard this", IsFinal: true, UtteranceID: "bot-7-1", Turn: 7,
		Content: map[string]any{"text": "nobody heard this", "heard": "NONE"}})
	flush()

	lines := st.all()
	if len(lines) != 1 {
		t.Fatalf("stored %d lines, want 1", len(lines))
	}
	if lines[0].Content["heard"] != "NONE" || lines[0].Content["turn"] != 7 {
		t.Errorf("unheard final stored content %v, want heard=NONE turn=7", lines[0].Content)
	}
	if _, ok := lines[0].Content["playedMs"]; ok {
		t.Errorf("unheard final stored content %v, want no playedMs", lines[0].Content)
	}
}

// A call can hold two bot sessions whose turn numbers start over. Their rows
// and heard marks are scoped by the session number, so the second session's
// mark lands on its own row and never on the first's.
func TestBotSessionsOfOneCallKeepTheirHeardMarksApart(t *testing.T) {
	t.Parallel()
	actor, st, _, flush := newFixture(t)
	first := actor.NewBotSession()
	second := actor.NewBotSession()

	actor.Post(Line{Speaker: store.SpeakerBot, Kind: store.TranscriptKindText,
		Text: "the first session's greeting", IsFinal: true, UtteranceID: "bot-1-1-1",
		BotSession: first, Turn: 1, LineInTurn: 1})
	actor.Post(Line{Speaker: store.SpeakerBot, Kind: store.TranscriptKindText,
		Text: "the second session's greeting", IsFinal: true, UtteranceID: "bot-2-1-1",
		BotSession: second, Turn: 1, LineInTurn: 1})
	actor.PostMark(Mark{BotSession: second, Turn: 1, LineInTurn: 1, PlayedMs: 120})
	flush()

	lines := st.all()
	if len(lines) != 2 {
		t.Fatalf("stored %d lines, want 2", len(lines))
	}
	if _, ok := lines[0].Content["heard"]; ok {
		t.Errorf("the first session's row reads %v, want no mark", lines[0].Content)
	}
	if lines[1].Content["heard"] != "PARTIAL" || lines[1].Content["playedMs"] != int32(120) {
		t.Errorf("the second session's row reads %v, want PARTIAL 120", lines[1].Content)
	}
}

// Two finals of one turn are keyed apart too: the cut of the first does not
// become the mark of the second.
func TestLinesOfOneTurnKeepTheirHeardMarksApart(t *testing.T) {
	t.Parallel()
	actor, st, _, flush := newFixture(t)

	actor.Post(Line{Speaker: store.SpeakerBot, Kind: store.TranscriptKindText,
		Text: "the first final", IsFinal: true, UtteranceID: "bot-1-7-1", Turn: 7, LineInTurn: 1})
	actor.Post(Line{Speaker: store.SpeakerBot, Kind: store.TranscriptKindText,
		Text: "the second final", IsFinal: true, UtteranceID: "bot-1-7-2", Turn: 7, LineInTurn: 2})
	actor.PostMark(Mark{Turn: 7, LineInTurn: 1, PlayedMs: 200})
	actor.PostMark(Mark{Turn: 7, LineInTurn: 2, PlayedMs: -1})
	flush()

	lines := st.all()
	if len(lines) != 2 {
		t.Fatalf("stored %d lines, want 2", len(lines))
	}
	if lines[0].Content["heard"] != "PARTIAL" || lines[0].Content["playedMs"] != int32(200) {
		t.Errorf("the first final reads %v, want PARTIAL 200", lines[0].Content)
	}
	if lines[1].Content["heard"] != "NONE" {
		t.Errorf("the second final reads %v, want NONE", lines[1].Content)
	}
}

// A transcript actor created after a restart for a call that already has stored
// lines must continue numbering from the last stored seq rather than starting
// at 1 and losing lines to ON CONFLICT DO NOTHING (#1267).
func TestActorContinuesSeqFromStoredLines(t *testing.T) {
	t.Parallel()
	st := &fakeStore{}
	callID := uuid.Must(uuid.NewV7())
	answeredAt := time.Now().UTC().Add(-time.Minute)

	// Process 1 writes 8 lines before a restart.
	firstReg := NewRegistry(st, &fakePub{}, discard())
	first := firstReg.For(callID, events.CallTypeInbound, answeredAt)
	for i := 1; i <= 8; i++ {
		first.Post(final(store.SpeakerCustomer, "before restart"))
	}
	firstReg.Close(callID)
	if got := len(st.all()); got != 8 {
		t.Fatalf("stored %d lines before restart, want 8", got)
	}

	// Process 2 starts a fresh registry and actor for the same call.
	pub := &fakePub{}
	secondReg := NewRegistry(st, pub, discard())
	second := secondReg.For(callID, events.CallTypeInbound, answeredAt)
	second.Post(Line{Speaker: store.SpeakerCustomer, Kind: store.TranscriptKindText,
		Text: "still speaking", Source: store.TranscriptSourceASR})
	second.Post(final(store.SpeakerCustomer, "   "))
	second.Post(Line{Speaker: store.SpeakerCustomer, Kind: store.TranscriptKindText,
		Text: "first after restart", Source: store.TranscriptSourceASR, IsFinal: true})
	second.Post(Line{Speaker: store.SpeakerHumanAgent, Kind: store.TranscriptKindText,
		Text: "second after restart", Source: store.TranscriptSourceASR, IsFinal: true})
	secondReg.Close(callID)

	lines := st.all()
	if len(lines) != 10 {
		t.Fatalf("stored %d lines total, want 10 (none dropped on conflict)", len(lines))
	}
	for i, l := range lines {
		if l.Seq != i+1 {
			t.Errorf("line %d has seq %d, want %d", i, l.Seq, i+1)
		}
	}
	if lines[8].Content["text"] != "first after restart" || lines[9].Content["text"] != "second after restart" {
		t.Errorf("post-restart texts = %q, %q", lines[8].Content["text"], lines[9].Content["text"])
	}

	var publishedSeqs []int
	for _, ev := range pub.all() {
		if ev.Type == events.TypeCallTranscript && ev.Payload["isFinal"] == true {
			seq, _ := ev.Payload["seq"].(int)
			publishedSeqs = append(publishedSeqs, seq)
		}
	}
	if !reflect.DeepEqual(publishedSeqs, []int{9, 10}) {
		t.Errorf("published post-restart seqs = %v, want [9 10]", publishedSeqs)
	}
}

// A transient error reading LastTranscriptSeq does not stall or drop the live
// stream, and a later recovery still advances past stored lines (#1267).
func TestActorRecoversSeqAfterTransientLastSeqError(t *testing.T) {
	t.Parallel()
	st := &fakeStore{}
	callID := uuid.Must(uuid.NewV7())
	answeredAt := time.Now().UTC().Add(-time.Minute)

	firstReg := NewRegistry(st, &fakePub{}, discard())
	first := firstReg.For(callID, events.CallTypeInbound, answeredAt)
	for i := 1; i <= 5; i++ {
		first.Post(final(store.SpeakerCustomer, "before"))
	}
	firstReg.Close(callID)

	st.mu.Lock()
	st.lastErr = context.DeadlineExceeded
	st.mu.Unlock()

	pub := &fakePub{}
	secondReg := NewRegistry(st, pub, discard())
	second := secondReg.For(callID, events.CallTypeInbound, answeredAt)
	second.Post(final(store.SpeakerCustomer, "while db read fails"))
	waitForEvents(t, pub, 1)

	st.mu.Lock()
	st.lastErr = nil
	st.mu.Unlock()

	second.Post(final(store.SpeakerCustomer, "after db recovers"))
	secondReg.Close(callID)

	lines := st.all()
	if len(lines) != 6 || lines[5].Seq != 6 || lines[5].Content["text"] != "after db recovers" {
		t.Fatalf("stored lines = %+v, want 6 lines ending with seq 6 'after db recovers'", lines)
	}
}
