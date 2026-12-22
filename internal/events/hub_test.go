// SPDX-License-Identifier: Apache-2.0

package events

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"
)

type fakeReserver struct {
	next int64
	err  error
	hits int
}

func (f *fakeReserver) ReserveSeqBlock(_ context.Context, _ string, size int64) (int64, error) {
	f.hits++
	if f.err != nil {
		return 0, f.err
	}
	f.next += size
	return f.next, nil
}

func newTestHub() (*Hub, *fakeReserver) {
	r := &fakeReserver{}
	return NewHub(NewSequence(r, "events")), r
}

func TestSequenceReservesBlocksAndIncreasesMonotonically(t *testing.T) {
	t.Parallel()
	r := &fakeReserver{}
	s := NewSequence(r, "events")
	ctx := context.Background()

	var prev int64
	for i := range 5 {
		id, durable := s.Next(ctx)
		if !durable {
			t.Fatalf("call %d: durable = false, want true", i)
		}
		if id <= prev {
			t.Fatalf("call %d: id = %d, want > %d", i, id, prev)
		}
		prev = id
	}
	if r.hits != 1 {
		t.Errorf("reserver hits = %d, want 1 (one block covers many ids)", r.hits)
	}
}

func TestSequenceDegradesWhenStorageFails(t *testing.T) {
	t.Parallel()
	r := &fakeReserver{err: errors.New("database down")}
	s := NewSequence(r, "events")

	id, durable := s.Next(context.Background())
	if durable {
		t.Error("durable = true, want false when the reserver fails")
	}
	if id == 0 {
		t.Error("id = 0, want a usable in-memory id: publication must not stall")
	}
}

func TestPublishStampsEnvelope(t *testing.T) {
	t.Parallel()
	h, _ := newTestHub()
	sub, _, _ := h.Subscribe(Subscriber{SeesEveryCall: true}, 0)
	defer sub.Close()

	out := h.Publish(context.Background(), Event{Type: TypePartyRinging}, Scope{})
	if out.Version != Version {
		t.Errorf("Version = %d, want %d", out.Version, Version)
	}
	if out.Seq == 0 {
		t.Error("Seq = 0, want a stamped sequence number")
	}
	if out.OccurredAt.IsZero() {
		t.Error("OccurredAt is zero, want a stamped timestamp")
	}

	got := <-sub.C
	if got.Seq != out.Seq || got.Type != TypePartyRinging {
		t.Errorf("received %+v, want seq %d type %s", got, out.Seq, TypePartyRinging)
	}
}

func TestScopingByIdentity(t *testing.T) {
	t.Parallel()
	agentA := uuid.Must(uuid.NewV7())
	agentB := uuid.Must(uuid.NewV7())
	queue1 := uuid.Must(uuid.NewV7())
	queue2 := uuid.Must(uuid.NewV7())

	tests := []struct {
		name string
		who  Subscriber
		ev   Event
		sc   Scope
		want bool
	}{
		{
			name: "supervisor sees everything",
			who:  Subscriber{SeesEveryCall: true},
			sc:   Scope{AgentIDs: []uuid.UUID{agentA}},
			want: true,
		},
		{
			name: "agent sees own party event",
			who:  Subscriber{AgentID: &agentA},
			sc:   Scope{AgentIDs: []uuid.UUID{agentA}},
			want: true,
		},
		{
			name: "agent does not see another agent's event",
			who:  Subscriber{AgentID: &agentA},
			sc:   Scope{AgentIDs: []uuid.UUID{agentB}},
			want: false,
		},
		{
			name: "agent sees queue event for a staffed queue",
			who:  Subscriber{AgentID: &agentA, QueueIDs: []uuid.UUID{queue1}},
			sc:   Scope{QueueID: &queue1},
			want: true,
		},
		{
			name: "agent does not see other queues",
			who:  Subscriber{AgentID: &agentA, QueueIDs: []uuid.UUID{queue1}},
			sc:   Scope{QueueID: &queue2},
			want: false,
		},
		{
			// The defect this replaced: an empty scope fell through to every
			// subscriber, so an event whose audience nobody decided reached
			// everyone. Supervisors still see it; an agent has to be named.
			name: "agent does not see an event with no audience set",
			who:  Subscriber{AgentID: &agentA},
			sc:   Scope{},
			want: false,
		},
		{
			name: "supervisor sees an event with no audience set",
			who:  Subscriber{SeesEveryCall: true},
			sc:   Scope{},
			want: true,
		},
		{
			name: "a broadcast is stated, and then it reaches agents",
			who:  Subscriber{AgentID: &agentA},
			ev:   Event{Type: TypeSystemLink},
			sc:   Scope{IsBroadcast: true},
			want: true,
		},
		{
			name: "a user with no agent profile is not an agent audience",
			who:  Subscriber{},
			sc:   Scope{AgentIDs: []uuid.UUID{agentA}},
			want: false,
		},
		{
			name: "client type filter narrows further",
			who:  Subscriber{SeesEveryCall: true, Types: []Type{TypeAgentReady}},
			ev:   Event{Type: TypePartyRinging},
			want: false,
		},
		{
			name: "client type filter keeps requested types",
			who:  Subscriber{SeesEveryCall: true, Types: []Type{TypeAgentReady}},
			ev:   Event{Type: TypeAgentReady},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tt.who.wants(tt.ev, tt.sc); got != tt.want {
				t.Errorf("wants() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestResumeReplaysAfterLastEventID(t *testing.T) {
	t.Parallel()
	h, _ := newTestHub()
	ctx := context.Background()

	first := h.Publish(ctx, Event{Type: TypeAgentReady}, Scope{})
	second := h.Publish(ctx, Event{Type: TypeAgentNotReady}, Scope{})

	sub, replay, reset := h.Subscribe(Subscriber{SeesEveryCall: true}, first.Seq)
	defer sub.Close()

	if reset {
		t.Fatal("reset = true, want false: the resume point is still in the ring")
	}
	if len(replay) != 1 || replay[0].Seq != second.Seq {
		t.Fatalf("replay = %+v, want only seq %d", replay, second.Seq)
	}
}

func TestResumeBeyondRingRequestsReset(t *testing.T) {
	t.Parallel()
	h, _ := newTestHub()
	h.Publish(context.Background(), Event{Type: TypeAgentReady}, Scope{})

	// A resume point older than anything retained.
	sub, replay, reset := h.Subscribe(Subscriber{SeesEveryCall: true}, 0)
	defer sub.Close()
	if reset || replay != nil {
		t.Fatal("fresh subscribe should neither reset nor replay")
	}

	sub2, _, reset2 := h.Subscribe(Subscriber{SeesEveryCall: true}, -5)
	defer sub2.Close()
	if reset2 {
		t.Error("non-positive Last-Event-ID should start a fresh stream, not a reset")
	}

	h2, _ := newTestHub()
	sub3, _, reset3 := h2.Subscribe(Subscriber{SeesEveryCall: true}, 42)
	defer sub3.Close()
	if !reset3 {
		t.Error("reset = false, want true when the ring cannot serve the resume point")
	}
}

func TestSlowSubscriberIsDroppedNotBlocking(t *testing.T) {
	t.Parallel()
	h, _ := newTestHub()
	var droppedFor int
	h.OnDropped = func(Subscriber) { droppedFor++ }

	sub, _, _ := h.Subscribe(Subscriber{SeesEveryCall: true}, 0)
	ctx := context.Background()

	// Never read from sub.C: overflow the buffer.
	for range subscriberBuffer + 5 {
		h.Publish(ctx, Event{Type: TypeQueueCount}, Scope{})
	}

	if !sub.Dropped {
		t.Error("Dropped = false, want true for a subscriber that never reads")
	}
	if droppedFor == 0 {
		t.Error("OnDropped was not called")
	}
	if h.SubscriberCount() != 0 {
		t.Errorf("SubscriberCount = %d, want 0 after the drop", h.SubscriberCount())
	}
}

func TestCloseIsIdempotent(t *testing.T) {
	t.Parallel()
	h, _ := newTestHub()
	sub, _, _ := h.Subscribe(Subscriber{SeesEveryCall: true}, 0)
	sub.Close()
	sub.Close() // must not panic on a double close
	if h.SubscriberCount() != 0 {
		t.Errorf("SubscriberCount = %d, want 0", h.SubscriberCount())
	}
}

// G-09: replay must apply the scope the event was published under. Before this,
// Subscribe evaluated every ring entry against an empty Scope, so an agent who
// reconnected was replayed events addressed to other agents — a tidiness bug
// while the stream carried only call control, and a disclosure bug the moment
// it began carrying what people said to each other.
func TestReplayAppliesTheScopeTheEventWasPublishedUnder(t *testing.T) {
	t.Parallel()
	h, _ := newTestHub()
	ctx := context.Background()
	alice, bob := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())

	// Prime the sequence: seq 1 minus one is 0, which Subscribe reads as a
	// fresh stream rather than a resume point.
	h.Publish(ctx, Event{Type: TypeSystemLink}, Scope{})

	hers := h.Publish(ctx, Event{Type: TypeCallTranscript,
		Payload: map[string]any{"text": "my card number is"}}, Scope{AgentIDs: []uuid.UUID{alice}})
	his := h.Publish(ctx, Event{Type: TypeCallTranscript,
		Payload: map[string]any{"text": "his own call"}}, Scope{AgentIDs: []uuid.UUID{bob}})
	everyones := h.Publish(ctx, Event{Type: TypeSystemLink}, Scope{IsBroadcast: true})

	// Bob reconnects from before all three.
	sub, replay, reset := h.Subscribe(Subscriber{AgentID: &bob}, hers.Seq-1)
	defer sub.Close()
	if reset {
		t.Fatal("resume point should be inside the ring")
	}

	got := map[int64]bool{}
	for _, ev := range replay {
		got[ev.Seq] = true
	}
	if got[hers.Seq] {
		t.Error("replayed another agent's transcript line to bob")
	}
	if !got[his.Seq] {
		t.Error("bob did not get his own line back")
	}
	if !got[everyones.Seq] {
		t.Error("a broadcast was withheld on replay")
	}
}

// A supervisor still sees everything on replay, exactly as they do live.
func TestReplayStillGivesSupervisorsEverything(t *testing.T) {
	t.Parallel()
	h, _ := newTestHub()
	ctx := context.Background()
	agent := uuid.Must(uuid.NewV7())

	h.Publish(ctx, Event{Type: TypeSystemLink}, Scope{})

	first := h.Publish(ctx, Event{Type: TypeCallTranscript}, Scope{AgentIDs: []uuid.UUID{agent}})
	h.Publish(ctx, Event{Type: TypeCallTranscript}, Scope{AgentIDs: []uuid.UUID{uuid.Must(uuid.NewV7())}})

	sub, replay, _ := h.Subscribe(Subscriber{SeesEveryCall: true}, first.Seq-1)
	defer sub.Close()
	if len(replay) != 2 {
		t.Errorf("supervisor replay = %d events, want 2", len(replay))
	}
}

// A campaign's progress is supervision's: published under the zero Scope it
// reaches the subjects that see every call, live and on resume, and never an
// agent's stream, whatever queues that agent staffs.
func TestCampaignUpdatesReachSupervisionAndNoAgent(t *testing.T) {
	t.Parallel()
	h, _ := newTestHub()
	ctx := context.Background()
	agent, queue := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())

	h.Publish(ctx, Event{Type: TypeSystemLink}, Scope{})
	sup, _, _ := h.Subscribe(Subscriber{SeesEveryCall: true}, 0)
	defer sup.Close()
	ag, _, _ := h.Subscribe(Subscriber{AgentID: &agent, QueueIDs: []uuid.UUID{queue}}, 0)
	defer ag.Close()

	first := h.Publish(ctx, Event{Type: TypeCampaignUpdated,
		Payload: map[string]any{"campaignId": uuid.Must(uuid.NewV7())}}, Scope{})

	select {
	case ev := <-sup.C:
		if ev.Seq != first.Seq || ev.Type != TypeCampaignUpdated {
			t.Errorf("supervisor got %+v", ev)
		}
	default:
		t.Error("a supervisor's stream did not carry CAMPAIGN_UPDATED")
	}
	select {
	case ev := <-ag.C:
		t.Errorf("an agent's stream carried %+v", ev)
	default:
	}

	// Resume from before the event: the supervisor is replayed it, the agent not.
	supR, replay, _ := h.Subscribe(Subscriber{SeesEveryCall: true}, first.Seq-1)
	defer supR.Close()
	if len(replay) != 1 || replay[0].Seq != first.Seq {
		t.Errorf("supervisor replay = %+v, want the campaign event", replay)
	}
	agR, replay, _ := h.Subscribe(Subscriber{AgentID: &agent}, first.Seq-1)
	defer agR.Close()
	if len(replay) != 0 {
		t.Errorf("agent replay = %+v, want nothing", replay)
	}
}

// A resume point is an id this hub published and still holds. Ids come from one
// database counter in blocks per process, so a number that sorts inside the
// ring may be another process's, and only membership in the ring tells.
func TestResumeOnlyFromAnEventTheRingHolds(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, r := newTestHub()
	agent, colleague := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())

	// An id another process of the same database issued, from a block it
	// reserves at this point.
	issuedElsewhere := func() int64 {
		upper, err := r.ReserveSeqBlock(ctx, "events", blockSize)
		if err != nil {
			t.Fatalf("reserve: %v", err)
		}
		return upper - blockSize/2
	}
	var sent []int64
	publish := func(n int) {
		for range n {
			audience := agent
			if len(sent)%2 == 1 {
				audience = colleague
			}
			ev := h.Publish(ctx, Event{Type: TypePartyRinging}, Scope{AgentIDs: []uuid.UUID{audience}})
			sent = append(sent, ev.Seq)
		}
	}

	const perBlock, evicted = 100, 50
	below := issuedElsewhere()
	publish(perBlock)      // from this hub's first block
	h.seq.next = h.seq.end // the rest of that block is used up
	between := issuedElsewhere()
	// The ring is filled without publishing, leaving room for only part of the
	// second block: publishing its whole capacity costs a stress run minutes,
	// and only what the ring holds matters here.
	for len(h.ring) < ringCapacity-(perBlock-evicted) {
		h.appendRing(Event{}, Scope{})
	}
	publish(perBlock) // from its second block, pushing the oldest ones out
	above := issuedElsewhere()

	oldest, newest := evicted, len(sent)-1
	if h.OldestSeq() != sent[oldest] || !(below < sent[0] && sent[perBlock-1] < between &&
		between < sent[perBlock] && sent[newest] < above) {
		t.Fatalf("setup: the blocks are not interleaved as the rows name them")
	}

	for _, tc := range []struct {
		name string
		from int // index into sent of the resume point
	}{
		{"oldest in the ring", oldest},
		{"last of the first block", perBlock - 1},
		{"newest", newest},
	} {
		sub, replay, reset := h.Subscribe(Subscriber{AgentID: &agent}, sent[tc.from])
		sub.Close()
		if reset {
			t.Errorf("%s: reset = true, want false", tc.name)
		}
		var want, got []int64
		for i := tc.from + 1; i < len(sent); i++ {
			if i%2 == 0 {
				want = append(want, sent[i])
			}
		}
		for _, ev := range replay {
			got = append(got, ev.Seq)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: replayed %d events, want the agent's %d later ones", tc.name, len(got), len(want))
		}
	}

	for _, tc := range []struct {
		name string
		id   int64
	}{
		{"its own, just left the ring", sent[oldest-1]},
		{"its own, long gone", sent[0]},
		{"another process's, below its own", below},
		{"another process's, between its two blocks", between},
		{"another process's, above its newest", above},
		{"never issued", 1 << 40},
	} {
		sub, replay, reset := h.Subscribe(Subscriber{AgentID: &agent}, tc.id)
		sub.Close()
		if !reset || replay != nil {
			t.Errorf("%s: reset = %v with %d replayed, want a reset and nothing", tc.name, reset, len(replay))
		}
	}

	for _, id := range []int64{0, -1} {
		sub, replay, reset := h.Subscribe(Subscriber{AgentID: &agent}, id)
		sub.Close()
		if reset || replay != nil {
			t.Errorf("resume point %d: reset = %v with %d replayed, want a fresh stream", id, reset, len(replay))
		}
	}
}

// A reset changes where a stream starts, never what it may carry.
func TestAfterAResetAnAgentSeesOnlyTheirOwnParty(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, _ := newTestHub()
	agent, colleague := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	first := h.Publish(ctx, Event{Type: TypePartyRinging}, Scope{AgentIDs: []uuid.UUID{agent}})

	sub, replay, reset := h.Subscribe(Subscriber{AgentID: &agent}, first.Seq+blockSize)
	defer sub.Close()
	if !reset || replay != nil {
		t.Fatalf("reset = %v with %d replayed, want a reset and nothing", reset, len(replay))
	}

	h.Publish(ctx, Event{Type: TypePartyRinging}, Scope{AgentIDs: []uuid.UUID{colleague}})
	own := h.Publish(ctx, Event{Type: TypePartyEstablished}, Scope{AgentIDs: []uuid.UUID{agent}})

	if got := <-sub.C; got.Seq != own.Seq {
		t.Errorf("first event = %s seq %d, want the agent's own seq %d", got.Type, got.Seq, own.Seq)
	}
	select {
	case got := <-sub.C:
		t.Errorf("also received %s seq %d", got.Type, got.Seq)
	default:
	}
}
