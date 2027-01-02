// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/events"
)

// CallState is the lifecycle of the call aggregate.
type CallState string

// Call states.
const (
	CallCreated CallState = "CREATED"
	CallRunning CallState = "RUNNING"
	CallEnded   CallState = "ENDED"
	// No ENDING. A call ends when its last party releases, which is one
	// event, so there is never a moment to be in it (C4).
)

// PartyState is the lifecycle of one call leg.
type PartyState string

// Party states.
const (
	PartyDialing  PartyState = "DIALING"
	PartyRinging  PartyState = "RINGING"
	PartyTalking  PartyState = "TALKING"
	PartyHeld     PartyState = "HELD"
	PartyReleased PartyState = "RELEASED"
)

// PartyRole distinguishes the leg that started the call from the ones it
// reached. The first party of a call is always the originator.
type PartyRole string

// Party roles.
const (
	RoleOriginator PartyRole = "ORIGINATOR"
	RoleTarget     PartyRole = "TARGET"
)

// PartyTrigger is what moves a party between states.
type PartyTrigger string

// Party triggers.
const (
	TriggerAnswer   PartyTrigger = "ANSWER"
	TriggerHold     PartyTrigger = "HOLD"
	TriggerRetrieve PartyTrigger = "RETRIEVE"
	TriggerRelease  PartyTrigger = "RELEASE"
)

// partyTransitions is the complete party state machine. Anything absent is
// rejected: a transition table beats scattered conditionals when the switch
// delivers events out of order. It is the only thing that may move a party —
// assigning a state anywhere else skips this table and is a defect.
//
// The specification is the diagram in docs/design/01-telephony.md §2 (owner,
// 2026-08-24). This table implements it. What differs is shape, not behaviour:
// the diagram's IDLE is birth and death, and a party is a channel, so it is
// born DIALING or RINGING and ends in the terminal RELEASED. PartyState is on
// the wire, so do not add a state here without the contract.
//
// Deliberately absent: DIALING→RINGING and RINGING→DIALING. A leg does not
// change role mid-life — DIALING is the party that placed the call, RINGING
// is a party being offered one, and an edge between them would mean a leg
// became somebody else. The caller's ringback is the *other* party's RINGING.
// The owner ruled DIALING→RINGING forbidden (2026-08-24). Every edge out of
// RELEASED is absent too (terminal).
var partyTransitions = map[PartyState]map[PartyTrigger]PartyState{
	PartyDialing: {
		TriggerAnswer:  PartyTalking,
		TriggerRelease: PartyReleased,
	},
	PartyRinging: {
		TriggerAnswer:  PartyTalking,
		TriggerRelease: PartyReleased,
	},
	PartyTalking: {
		TriggerHold:    PartyHeld,
		TriggerRelease: PartyReleased,
		// A duplicate answer is a no-op rather than an error: FreeSWITCH can
		// report both CHANNEL_ANSWER and a bridge for the same leg.
		TriggerAnswer: PartyTalking,
	},
	PartyHeld: {
		TriggerRetrieve: PartyTalking,
		TriggerRelease:  PartyReleased,
	},
	PartyReleased: {},
}

// OpenBridge records that this leg has become bridged to another, if it is not
// already recorded as bridged. Idempotent: the switch can report the same
// bridge from both legs, and a leg retrieved from hold re-bridges to a stretch
// that was never closed. awaited is the leg whose answer the stretch waits for
// (BridgeSpan.AwaitedChannelID), empty for a bridge with an answered far end.
func (p *Party) OpenBridge(otherChannelID, awaited string, at time.Time) {
	if n := len(p.Bridges); n > 0 && p.Bridges[n-1].EndedAt.IsZero() {
		return
	}
	p.Bridges = append(p.Bridges, BridgeSpan{OtherChannelID: otherChannelID, StartedAt: at, AwaitedChannelID: awaited})
}

// AnswerBridge starts the stretch that waited for channelID's answer at that
// answer, and reports whether it is still up. One that had ended by then stays
// early media.
func (p *Party) AnswerBridge(channelID string, at time.Time) (isUp bool) {
	for i := range p.Bridges {
		b := &p.Bridges[i]
		if b.AwaitedChannelID != channelID || !b.EndedAt.IsZero() && !b.EndedAt.After(at) {
			continue
		}
		b.StartedAt, b.AwaitedChannelID = at, ""
		isUp = b.EndedAt.IsZero()
	}
	return isUp
}

// CloseBridge ends the open stretch, if there is one.
func (p *Party) CloseBridge(at time.Time) {
	if n := len(p.Bridges); n > 0 && p.Bridges[n-1].EndedAt.IsZero() {
		p.Bridges[n-1].EndedAt = at
	}
}

// BridgedSec is the total time these legs spent in two-way media, counting any
// stretch they shared only once. Overlap is real: during a consultation the
// caller is bridged to two agents at once, and an extension calling another
// extension puts the same conversation on two legs that both belong to agents.
//
// A stretch still open when the call ended is closed at endedAt.
func BridgedSec(parties []*PartySnapshot, endedAt time.Time) int {
	type span struct{ from, to time.Time }
	var spans []span
	for _, p := range parties {
		for _, b := range p.Bridges {
			to := b.EndedAt
			if to.IsZero() {
				to = endedAt
			}
			if to.After(b.StartedAt) {
				spans = append(spans, span{b.StartedAt, to})
			}
		}
	}
	if len(spans) == 0 {
		return 0
	}
	slices.SortFunc(spans, func(a, b span) int { return a.from.Compare(b.from) })

	var total time.Duration
	cur := spans[0]
	for _, s := range spans[1:] {
		if s.from.After(cur.to) {
			total += cur.to.Sub(cur.from)
			cur = s
			continue
		}
		if s.to.After(cur.to) {
			cur.to = s.to
		}
	}
	total += cur.to.Sub(cur.from)
	return int(total.Seconds())
}

// FirstBridgeAt is when these legs first carried a conversation, or the zero
// time if none ever did.
func FirstBridgeAt(parties []*PartySnapshot) time.Time {
	var first time.Time
	for _, p := range parties {
		for _, b := range p.Bridges {
			if first.IsZero() || b.StartedAt.Before(first) {
				first = b.StartedAt
			}
		}
	}
	return first
}

// ErrIllegalTransition reports a state change the machine forbids.
type ErrIllegalTransition struct {
	From    PartyState
	Trigger PartyTrigger
}

func (e ErrIllegalTransition) Error() string {
	return fmt.Sprintf("illegal party transition: %s on %s", e.Trigger, e.From)
}

// BridgeSpan is one stretch of two-way media between this leg and another.
// EndedAt is zero while the bridge is still up.
//
// Answering is not the same as being heard: an auto-answer phone picks up in
// front of nobody, and a leg whose codec cannot meet the caller's returns a
// clean 200 with no media at all. The bridge is what says a conversation
// happened.
type BridgeSpan struct {
	OtherChannelID string    `json:"otherChannelId,omitempty"`
	StartedAt      time.Time `json:"startedAt"`
	EndedAt        time.Time `json:"endedAt,omitzero"`
	// AwaitedChannelID is the leg whose answer this stretch waits for: the
	// switch bridges two legs on the far end's early media, which is ringing or
	// an announcement and no conversation (#1055). Empty once that leg has
	// answered. A snapshot leaves a stretch that still waits out.
	AwaitedChannelID string `json:"-"`
}

type Party struct {
	PartyID   uuid.UUID
	ChannelID string
	Role      PartyRole
	State     PartyState

	// Number is this leg's own address: the caller's number for an inbound
	// originator, the dialed extension for a target.
	Number      string
	OtherNumber string
	AgentID     *uuid.UUID
	// ExtensionNumber is the extension this leg is at, when it is at a phone
	// this platform manages. Set from what the leg itself says — our own
	// originate stamps aicc_extension, the directory stamps it on a phone's
	// own INVITE, and a leg the switch delivers to one of our directory users
	// carries dialed_user (managedExtensionOf) — so it is a fact about the
	// phone and holds whether or not anybody is signed in there.
	//
	// AgentID answers a different question: *whose* phone it is, which only
	// presence can say.
	ExtensionNumber string

	// PlacingExtension is the extension of the phone that placed this call,
	// stamped on the trunk leg by aicc_outbound.lua (#1217). Unlike
	// ExtensionNumber it does not mark this leg as being at one of our phones.
	PlacingExtension string

	CreatedAt    time.Time
	AnsweredAt   time.Time
	ReleasedAt   time.Time
	ReleaseCause string
	// IsBotLeg marks the leg the switch dialed towards the AI gateway.
	IsBotLeg bool
	// SIPCallID is the SIP Call-ID of this leg's dialog, by which a bot leg
	// finds its session (Call.BotSessions).
	SIPCallID string
	// Bridges are the stretches during which this leg had two-way media with
	// another. A leg can have several: the caller is bridged to the bot, then
	// to the agent who takes the call over, then to whoever that agent
	// transfers it to. Whose leg a stretch sits on is what tells a
	// conversation with a person from one with the bot — an agent's leg is
	// never bridged to the bot's.
	Bridges []BridgeSpan
	// BilledSec is the switch's own count of this leg's answered seconds, kept
	// beside ours so the two can be compared rather than merely trusted.
	BilledSec int
	// SIPStatus is the final SIP status the far end ended this leg with (see
	// SwitchEvent.SIPStatus); zero when none was reported.
	SIPStatus int
	// EndedBy is which side ended this leg (see SwitchEvent.EndedBy); empty
	// when the switch did not say.
	EndedBy EndedBy
	// RingStartedAt is when the far end first signalled ringing on this leg
	// (see SwitchEvent.RingStartedAt); zero when it never did.
	RingStartedAt time.Time
	// HasAfterCallWork records that the end of this leg has left its agent
	// after-call work, which it does once.
	HasAfterCallWork bool
	// IsMuted tracks the switch-side mute on this leg. The switch reports no
	// event for it, so it is recorded here rather than in a browser's memory: a
	// reload, a second tab or a supervisor's view would each answer differently.
	// Coordinator.checkMute reads it back from the switch.
	IsMuted bool
	// muteSteps counts the starts and ends of mute and unmute commands on this
	// leg, so that a reading of the switch can tell whether one overlapped it.
	muteSteps int
}

// apply moves the party, reporting an error for forbidden transitions.
func (p *Party) apply(trigger PartyTrigger, at time.Time) error {
	next, ok := partyTransitions[p.State][trigger]
	if !ok {
		return ErrIllegalTransition{From: p.State, Trigger: trigger}
	}
	if next == PartyTalking && p.AnsweredAt.IsZero() {
		p.AnsweredAt = at
	}
	if next == PartyReleased {
		p.ReleasedAt = at
	}
	p.State = next
	return nil
}

// IsActive reports whether this leg still exists on the switch.
func (p *Party) IsActive() bool { return p.State != PartyReleased }

// HangupCause is the reason to end this leg with, in the switch's vocabulary.
//
// One rule, three answers, and the switch acts on the difference — this is not
// decoration (owner directive 2026-08-25):
//
//   - The conversation is up: an ordinary goodbye, NORMAL_CLEARING.
//   - Not up yet and this leg started the call: the caller changed their mind,
//     ORIGINATOR_CANCEL.
//   - Not up yet and this leg was the one being called: they were rung and
//     said no, CALL_REJECTED.
//
// What it costs to get wrong, measured against this switch: mod_callcenter
// counts a leg that ends in any cause it does not recognise as one that failed
// to answer, so an agent declining a ringing call under NORMAL_CLEARING has
// no_answer_count incremented, and with max_no_answer at 2 is benched after
// two declines as though they had been ignoring the phone. Under CALL_REJECTED
// the count stays at 0 and only reject_delay_time applies; under
// ORIGINATOR_CANCEL neither does.
//
// TALKING rather than answeredAt is the test for "up", and the difference is
// the auto-answer phone: it picks up in front of nobody, and a leg that
// answered is not a conversation. A party reaches TALKING on the bridge, or at
// the far end's answer when that comes after it.
func (p *Party) HangupCause() string {
	switch {
	case p.State == PartyTalking || p.State == PartyHeld:
		return "NORMAL_CLEARING"
	case p.Role == RoleOriginator:
		return "ORIGINATOR_CANCEL"
	default:
		return "CALL_REJECTED"
	}
}

// Call is the aggregate: one conversation, one or more parties, one identity
// that survives every transfer.
type Call struct {
	CallID   uuid.UUID
	CallType events.CallType
	State    CallState
	// IsMintedID marks an identity minted by the dialplan before any leg
	// existed. When two provisional calls turn out to be one conversation,
	// the minted identity is the one every other record refers to.
	IsMintedID bool

	// Language is the routing decision taken at call setup.
	Language string

	Parties []*Party

	// UserData is business context (ticketId, collected slots). It survives
	// transfers and lands in the CDR. Switch facts never live here. The map is
	// replaced, never written to: events share it (MergeUserData).
	UserData map[string]any

	// QueueStays is every passage through a queue, in the order the caller
	// joined them, recorded as the callcenter events arrive (#283). A caller
	// answered in one queue and transferred to another, or put back into the
	// same one, has two stays: each starts empty, so the second never carries
	// the first one's bridge, cause or agent. The last stay is the caller's
	// current one (CurrentQueue), which is what a live snapshot shows.
	QueueStays []QueueFacts
	// Bot is the AI leg's share of the story, captured from the caller's
	// channel when that leg hangs up.
	Bot BotShare
	// BotSessions are the sessions the bot said it opened on this call, by the
	// SIP Call-ID of their legs. Bot has one flow and one duration for the whole
	// call, which are not enough when the caller met two bots (#1185).
	BotSessions map[string]BotSession
	// EarlierBot is the share of a bot that handed the caller on before this
	// process adopted the call: it never saw that bot's leg, and a bot the
	// caller meets later stamps the same variables.
	EarlierBot BotShare
	// IsAI marks a call the bot serves or is about to (isAILeg). It stays when
	// the bot has left: it says what the call is, not who is on it now.
	IsAI bool
	// IsBotAbandoned records that the bot session that owned this call's row
	// is gone for good: the process that ran it died, and recovery is ending
	// the call. The row then falls to this path.
	IsBotAbandoned bool
	// IsRecordingStarted records that the switch announced RECORD_START for
	// this call, which it does once the file is open, so a file exists and
	// the ledger is owed a recording. Never cleared by RECORD_STOP. A call
	// adopted after a restart mid-call does not have it; the spool sweep is
	// what books such a recording.
	IsRecordingStarted bool

	CreatedAt time.Time
	EndedAt   time.Time

	// transfers are the legs of this call with a transfer on its way, by
	// channel (transfer.go). Never on the wire: a client learns the outcome
	// from the events the transfer causes.
	transfers map[string]transferClaim
}

// BotSession is what one bot session says of itself.
type BotSession struct {
	FlowID   *uuid.UUID
	FlowSlug string
	// IsStarted records that the conversation began; a session that failed
	// before it stays false.
	IsStarted bool
}

// QueueFacts is one passage through a queue: from joining it to leaving it.
type QueueFacts struct {
	Name string `json:"name,omitempty"`
	// QueueID is the queue's identity, resolved from its name when the stay
	// opens. It lives on the stay, not on the call, so a stay's facts travel
	// with it through a merge and the current stay is its only source.
	QueueID *uuid.UUID `json:"-"`
	// StayID is the switch's own id of this passage (SwitchEvent.QueueStayID).
	StayID string `json:"-"`
	// IsResumed is SwitchEvent.IsResumed: StayID may be an earlier stay's too.
	IsResumed bool `json:"-"`
	// isFromBridge says the stay was opened by its bridge and nothing else has
	// been heard of it.
	isFromBridge bool
	JoinedAt     time.Time  `json:"joinedAt,omitzero"`
	BridgedAt    time.Time  `json:"bridgedAt,omitzero"`
	LeftAt       time.Time  `json:"leftAt,omitzero"`
	Cause        string     `json:"cause,omitempty"`
	CancelReason string     `json:"cancelReason,omitempty"`
	AgentID      *uuid.UUID `json:"agentId,omitempty"`
}

// CurrentQueue is the caller's latest queue stay: the one they are in, or the
// last one they left. A call that never joined a queue has the zero value.
func (c *Call) CurrentQueue() QueueFacts {
	if len(c.QueueStays) == 0 {
		return QueueFacts{}
	}
	return c.QueueStays[len(c.QueueStays)-1]
}

// isWaitingAt reports whether, as far as is known, the caller was waiting in this
// stay at that time: a bridge made then can only have ended such a wait.
func (s QueueFacts) isWaitingAt(at time.Time) bool {
	return s.BridgedAt.IsZero() && !s.JoinedAt.After(at) && (s.LeftAt.IsZero() || s.LeftAt.After(at))
}

// stayOfMember is the stay in queue name that a listed member is in: the one the
// call has, or, its join having been missed, a new one with the switch's id and
// join time, which is not on the call yet (#1229). A resumed member has the id of
// the stay they resumed as well, so theirs is the one that began with the resume
// (#1198). A call with no stay at all was adopted after its wait, and gets none.
func (c *Call) stayOfMember(name string, m QueueMember) (stay QueueFacts, ok bool) {
	i := slices.IndexFunc(c.QueueStays, func(s QueueFacts) bool {
		return s.StayID == m.QueueStayID && s.IsResumed == m.IsResumed &&
			(!m.IsResumed || sameJoin(s.JoinedAt, m.JoinedAt))
	})
	if i < 0 {
		i = slices.IndexFunc(c.QueueStays, func(s QueueFacts) bool {
			return s.StayID == "" && s.Name == name && sameJoin(s.JoinedAt, m.JoinedAt)
		})
	}
	if i >= 0 {
		return c.QueueStays[i], true
	}
	return QueueFacts{Name: name, StayID: m.QueueStayID, IsResumed: m.IsResumed, JoinedAt: m.JoinedAt},
		len(c.QueueStays) > 0
}

// isJoinOfBridged reports whether ev is a join that arrives after its stay's
// bridge, which a reconnect found first (replayBridge): the caller no longer
// waits, and the join does not put them back on the waiting line (#1229). A resume
// later than the bridge is not that join but a new wait under the same id (#1198).
func (c *Call) isJoinOfBridged(ev SwitchEvent) bool {
	return ev.Kind == KindQueueMemberJoined && ev.QueueStayID != "" &&
		slices.ContainsFunc(c.QueueStays, func(s QueueFacts) bool {
			return s.StayID == ev.QueueStayID && !s.BridgedAt.IsZero() &&
				(!ev.IsResumed || !ev.JoinedAt.After(s.BridgedAt))
		})
}

// joinQueue records a member-queue-start or -resume. The switch gives each start
// an id of its own, so a join is the stay that has its id and otherwise a new one
// (#1183); a resume has the id of the stay it resumes and is a new one (#1198).
func (c *Call) joinQueue(ev SwitchEvent) {
	if ev.QueueStayID == "" {
		c.JoinQueue(ev.Queue, ev.JoinedAt, ev.OccurredAt)
		return
	}
	if ev.JoinedAt.IsZero() {
		ev.JoinedAt = ev.OccurredAt
	}
	c.queueStayOf(ev).isFromBridge = false
}

// moveBridgeToResume moves the bridge of a resumed stay off the earlier stay with
// its id, where it went when the resume was not known (#1235). The earlier stay
// keeps what else was heard of it. When that is nothing it is dropped: the bridge
// alone opened it, with the time of a first join that may be another call's.
func (c *Call) moveBridgeToResume(resume SwitchEvent) {
	i := slices.IndexFunc(c.QueueStays, func(s QueueFacts) bool {
		return s.StayID == resume.QueueStayID && s.JoinedAt.Before(resume.JoinedAt) &&
			!s.BridgedAt.Before(resume.JoinedAt)
	})
	if i < 0 {
		return
	}
	earlier := c.QueueStays[i]
	if earlier.isFromBridge && earlier.LeftAt.IsZero() {
		c.QueueStays = slices.Delete(c.QueueStays, i, i+1)
	} else {
		c.QueueStays[i].BridgedAt, c.QueueStays[i].AgentID = time.Time{}, nil
	}
	stay := c.queueStayOf(resume)
	if stay.BridgedAt.IsZero() {
		stay.BridgedAt, stay.AgentID = earlier.BridgedAt, earlier.AgentID
	}
	if stay.QueueID == nil {
		stay.QueueID = earlier.QueueID
	}
}

// queueStayOf is the stay a queue event belongs to: the one with the event's id,
// as in the waiting line (WaitingLine.leave), opened from the event when its join
// was missed. Of several stays with that id an event of a resumed passage means the
// one with its joined time. Any other event means the latest that had begun when it
// happened: the time of a resume is forgotten with the end of its passage
// (WaitingLine.placeResumed), and an end from before a resume may come after it
// (#1235). Only an event that names no stay, which is a bridge read off the switch's
// channels (replayBridge), is placed by its joined time (QueueStay).
func (c *Call) queueStayOf(ev SwitchEvent) *QueueFacts {
	if ev.QueueStayID == "" {
		return c.QueueStay(ev.Queue, ev.JoinedAt)
	}
	find := func() *QueueFacts {
		for i := len(c.QueueStays) - 1; i >= 0; i-- {
			s := &c.QueueStays[i]
			if s.StayID != ev.QueueStayID {
				continue
			}
			if (ev.IsResumed && s.IsResumed && s.JoinedAt.Equal(ev.JoinedAt)) ||
				(!ev.IsResumed && (!s.IsResumed || ev.isAfterStart(s.JoinedAt))) {
				return s
			}
		}
		return nil
	}
	if stay := find(); stay != nil {
		return stay
	}
	c.QueueStays = append(c.QueueStays, QueueFacts{Name: ev.Queue, StayID: ev.QueueStayID,
		IsResumed: ev.IsResumed, JoinedAt: ev.JoinedAt, isFromBridge: ev.Kind == KindQueueBridgeStart})
	sortQueueStays(c.QueueStays)
	return find()
}

// Without the switch's id a stay is identified by its queue and the second the
// caller joined it, which can only be compared loosely (#283). mod_callcenter's
// member-queue-start carries no CC-Member-Joined-Time, so a stay opened from
// it is stamped with the event's own microsecond clock. Every later event —
// bridge-agent-start/-end/-fail, member-queue-end — carries the joined time in
// whole seconds, and not always the same reading: member-queue-end raised by
// the member's own thread reports the second the callcenter application
// started (before it answered the caller), the agent thread's events report
// the members row's joined_epoch (written just after member-queue-start).
// Those readings fall within a second either side of the event's own clock,
// so two joins are the same join when their seconds differ by at most one
// (sameJoin). Two stays in one queue can be that close, when an agent transfers
// the caller back at once, which is why the id comes first (#1183).
const joinSlackSec = 1

// sameJoin reports whether two joined times name the same join, at the
// switch's one-second granularity with a second's slack either way.
func sameJoin(a, b time.Time) bool {
	d := a.Unix() - b.Unix()
	return -joinSlackSec <= d && d <= joinSlackSec
}

// JoinQueue records a member-queue-start: the caller joined queue name.
// switchJoined is the switch's own joined second when the event carries one
// (member-queue-start does not; a resumed or replayed join may), announcedAt
// is the event's clock and stamps a new stay when switchJoined is zero.
//
// A join is the stay it repeats, not a new one, when
//   - it names the same join as a stay in that queue (sameJoin), or
//   - the caller's latest stay in that queue is still waiting: neither
//     bridged nor left. A caller still waiting in a queue cannot join it
//     again, so that is the switch announcing the same join twice
//     (TestAReannouncedMemberIsNotASecondCaller).
//
// Anything else is a new stay, starting empty, even in a queue the caller has
// been in before: a caller put back into the queue that answered them waits
// again, and that wait is not the first one's. Their first stay is bridged by
// then, and its member-queue-end commonly arrives after the second join, so
// "not left" alone cannot tell a repeat from a return.
func (c *Call) JoinQueue(name string, switchJoined, announcedAt time.Time) {
	if !switchJoined.IsZero() && c.stayIndex(name, switchJoined) >= 0 {
		return
	}
	if i := c.latestStayIndex(name); i >= 0 {
		if s := c.QueueStays[i]; s.BridgedAt.IsZero() && s.LeftAt.IsZero() {
			return
		}
	}
	joined := switchJoined
	if joined.IsZero() {
		joined = announcedAt
	}
	c.QueueStays = append(c.QueueStays, QueueFacts{Name: name, JoinedAt: joined})
	sortQueueStays(c.QueueStays)
}

// QueueStay is the stay an event about queue name belongs to, given the
// joined second the event carries.
//
//   - The stay that joined in that second (sameJoin) is the one, so a late
//     member-queue-end for the first of two stays in one queue lands on the
//     first even after the second has opened.
//   - With no such stay, the stay in that queue whose join is nearest: a
//     reading further out than the slack (the switch answering the caller
//     slowly before stamping) still belongs to the one stay it can mean.
//   - An event with no joined time belongs to the latest stay in that queue;
//     an event naming no queue, to the latest stay of all.
//   - An event about a queue the call has no stay in means its join was
//     missed (the call was adopted mid-queue), and it opens the stay from
//     what the event says.
func (c *Call) QueueStay(name string, joinedAt time.Time) *QueueFacts {
	if !joinedAt.IsZero() {
		if i := c.stayIndex(name, joinedAt); i >= 0 {
			return &c.QueueStays[i]
		}
		if i := c.nearestStayIndex(name, joinedAt); i >= 0 {
			return &c.QueueStays[i]
		}
	} else if i := c.latestStayIndex(name); i >= 0 {
		return &c.QueueStays[i]
	}
	c.QueueStays = append(c.QueueStays, QueueFacts{Name: name, JoinedAt: joinedAt})
	sortQueueStays(c.QueueStays)
	for i := range c.QueueStays {
		if s := &c.QueueStays[i]; s.Name == name && s.JoinedAt.Equal(joinedAt) {
			return s
		}
	}
	return nil // unreachable: the stay was just added
}

// inQueue reports whether stay s is one of queue name's; an empty name is
// every queue.
func inQueue(s QueueFacts, name string) bool {
	return name == "" || s.Name == name
}

// stayIndex is the stay in queue name that joined at joinedAt (sameJoin), the
// latest if more than one would do; -1 when there is none.
func (c *Call) stayIndex(name string, joinedAt time.Time) int {
	for i := len(c.QueueStays) - 1; i >= 0; i-- {
		if s := c.QueueStays[i]; inQueue(s, name) && sameJoin(s.JoinedAt, joinedAt) {
			return i
		}
	}
	return -1
}

// nearestStayIndex is the stay in queue name whose join is closest to
// joinedAt, the later on a tie; -1 when the queue has no stay.
func (c *Call) nearestStayIndex(name string, joinedAt time.Time) int {
	best, bestGap := -1, time.Duration(0)
	for i, s := range c.QueueStays {
		if !inQueue(s, name) {
			continue
		}
		gap := s.JoinedAt.Sub(joinedAt).Abs()
		if best < 0 || gap <= bestGap {
			best, bestGap = i, gap
		}
	}
	return best
}

// latestStayIndex is the last stay in queue name; -1 when there is none.
func (c *Call) latestStayIndex(name string) int {
	for i := len(c.QueueStays) - 1; i >= 0; i-- {
		if inQueue(c.QueueStays[i], name) {
			return i
		}
	}
	return -1
}

// MergeQueueStays folds another call's stays into this one's (#283): both
// halves of a merged call keep their passages. A stay present on both is one
// stay — the same identity the events use: the switch's id, with the joined time
// when the stay is a resumed one, or without an id the same queue, joined within
// the slack (sameJoin) — and what either half learnt about it is kept; its joined
// stamp is the kept half's.
func (c *Call) MergeQueueStays(stays []QueueFacts) {
	for _, in := range stays {
		i := slices.IndexFunc(c.QueueStays, func(s QueueFacts) bool {
			if s.StayID != "" && in.StayID != "" {
				return s.StayID == in.StayID && s.IsResumed == in.IsResumed &&
					(!s.IsResumed || s.JoinedAt.Equal(in.JoinedAt))
			}
			return s.Name == in.Name && sameJoin(s.JoinedAt, in.JoinedAt)
		})
		if i < 0 {
			c.QueueStays = append(c.QueueStays, in)
			continue
		}
		s := &c.QueueStays[i]
		if s.BridgedAt.IsZero() {
			s.BridgedAt = in.BridgedAt
		}
		if s.LeftAt.IsZero() {
			s.LeftAt = in.LeftAt
		}
		if s.Cause == "" {
			s.Cause = in.Cause
		}
		if s.CancelReason == "" {
			s.CancelReason = in.CancelReason
		}
		if s.QueueID == nil {
			s.QueueID = in.QueueID
		}
		if s.AgentID == nil {
			s.AgentID = in.AgentID
		}
	}
	sortQueueStays(c.QueueStays)
}

// sortQueueStays keeps stays in the order the caller joined them; stable, so
// two stays stamped the same second keep the order they were recorded in.
func sortQueueStays(stays []QueueFacts) {
	slices.SortStableFunc(stays, func(a, b QueueFacts) int { return a.JoinedAt.Compare(b.JoinedAt) })
}

// NewCall creates a call in CREATED with its immutable type stamped.
func NewCall(callID uuid.UUID, callType events.CallType, at time.Time) *Call {
	return &Call{
		CallID:    callID,
		CallType:  callType,
		State:     CallCreated,
		UserData:  map[string]any{},
		CreatedAt: at,
	}
}

// AddParty appends a leg. The first party is the originator and starts in
// DIALING; every later party starts in RINGING.
func (c *Call) AddParty(channelID string, number string, at time.Time) *Party {
	role, state := RoleTarget, PartyRinging
	if len(c.Parties) == 0 {
		role, state = RoleOriginator, PartyDialing
	}
	p := &Party{
		PartyID:   uuid.Must(uuid.NewV7()),
		ChannelID: channelID,
		Role:      role,
		State:     state,
		Number:    number,
		CreatedAt: at,
	}
	c.Parties = append(c.Parties, p)
	if c.State == CallCreated {
		c.State = CallRunning
	}
	return p
}

// PartyByChannel finds a leg by its FreeSWITCH channel UUID.
func (c *Call) PartyByChannel(channelID string) *Party {
	for _, p := range c.Parties {
		if p.ChannelID == channelID {
			return p
		}
	}
	return nil
}

// Originator returns the leg that started the call.
func (c *Call) Originator() *Party {
	for _, p := range c.Parties {
		if p.Role == RoleOriginator {
			return p
		}
	}
	return nil
}

// ActiveParties returns the legs still up on the switch.
func (c *Call) ActiveParties() []*Party {
	var out []*Party
	for _, p := range c.Parties {
		if p.IsActive() {
			out = append(out, p)
		}
	}
	return out
}

// AgentIDs is every agent with a party on this call, which is the audience for
// an event about the call. One about a leg goes to that leg's agent only
// (actor.compose).
//
// Released parties still count. An agent who was on the call is entitled to
// see it end.
func (c *Call) AgentIDs() []uuid.UUID {
	var out []uuid.UUID
	for _, p := range c.Parties {
		if p.AgentID != nil && !slices.Contains(out, *p.AgentID) {
			out = append(out, *p.AgentID)
		}
	}
	return out
}

// Involved is everybody the call has touched, for the supervisors of any of
// them: every agent who was ever on it and every queue it ever entered. A call
// that crossed from one team to another is whole to both.
//
// An AI call that touched neither belongs to every supervisor. A stay whose
// queue the catalogue does not know still ends that: the call is on its way to
// people, and it is not known whose. A call with no agent, no queue and no AI,
// from a phone nobody is signed in at, is nobody's to supervise.
func (c *Call) Involved() events.Involved {
	in := events.Involved{AgentIDs: c.AgentIDs()}
	for _, stay := range c.QueueStays {
		if stay.QueueID != nil && !slices.Contains(in.QueueIDs, *stay.QueueID) {
			in.QueueIDs = append(in.QueueIDs, *stay.QueueID)
		}
	}
	in.IsEverySupervisor = c.IsAI && len(in.AgentIDs) == 0 && len(c.QueueStays) == 0
	return in
}

// AnsweredAt reports when any leg of the call first answered, the originator
// and the bot included; the zero time when none did. It is the anchor a live
// transcript measures its offsets from, the instant the recording starts,
// except on a call an agent placed to an outside number (tapAgentLeg).
//
// It is not the CDR's answeredAt. On a call an agent placed it is their own
// phone's auto-answer, which the CDR does not count: the CDR and the CALL_CDR
// event both take theirs from cdrAnsweredAt.
func (c *Call) AnsweredAt() time.Time {
	var first time.Time
	for _, p := range c.Parties {
		if p.AnsweredAt.IsZero() {
			continue
		}
		if first.IsZero() || p.AnsweredAt.Before(first) {
			first = p.AnsweredAt
		}
	}
	return first
}

// The bounds on a call's business data, as the contract states them
// (`UserData` in docs/openapi.json: maxProperties 32, and each value at most
// 1024 bytes of UTF-8, said in its description because JSON Schema's
// maxLength counts characters and cannot say it).
//
// They live here rather than in the HTTP layer because they are a fact about
// what a call may carry, not about how one request happened to arrive. Another
// way in — a channel variable on an inbound call — reaches this method and not
// the HTTP handler, and a limit only the HTTP handler knew would be a limit
// that path silently walked past.
const (
	UserDataMaxKeys       = 32
	UserDataMaxValueBytes = 1024
)

// UserDataChange reports what a merge actually did, in sorted order.
//
// Changed and Deleted name real movement: a key set to the value it already
// holds is in neither, and so is a delete of a key that was not there. What is
// announced to a screen has to be something that moved, or a merge that
// carries identical data across would report a change nobody made.
//
// Dropped names what the bounds refused. It is separate from the other two
// because it is the caller's to act on: a request can answer 400, a phone call
// cannot, so the paths that cannot refuse log it instead.
type UserDataChange struct {
	Changed []string
	Deleted []string
	Dropped []string
}

// IsEmpty reports that the merge moved nothing at all.
func (u UserDataChange) IsEmpty() bool {
	return len(u.Changed) == 0 && len(u.Deleted) == 0
}

// MergeUserData applies an RFC 7386 style merge patch — null removes a key,
// any other value replaces it — within the bounds above.
//
// The order is deletions, then replacements, then additions, and it is the
// order that makes the result predictable rather than an accident of map
// iteration:
//
//   - Deletions are always free. Removing a key cannot breach a bound, so a
//     patch that deletes two and adds two nets zero and always fits.
//   - A key the call already carries is never evicted to make room for a new
//     one. Business data a call has been carrying since it started is not
//     something a later patch gets to displace.
//   - Additions go in **sorted** order until the key bound is reached, and the
//     rest are dropped. Which ones survive has to be the same on every run:
//     unsorted, the same patch against the same call would keep a different
//     pair each time, and nobody could tell from the outside why.
//
// A value over the byte bound is dropped whole, never truncated — half a
// customer's order number on a screen, with no sign the other half was ever
// sent, is worse than a gap. A replacement that is dropped leaves the old
// value standing.
//
// The result is a new map in place of the old one, which is never written to
// again. Every event of the call carries the map as it was when the event was
// put together, and streams render it on their own goroutines, at once or much
// later on a resume (#1092).
func (c *Call) MergeUserData(patch map[string]any) UserDataChange {
	plan := c.planUserDataMerge(patch)
	merged := make(map[string]any, len(c.UserData)+len(plan.Changed))
	maps.Copy(merged, c.UserData)
	for _, k := range plan.Deleted {
		delete(merged, k)
	}
	for _, k := range plan.Changed {
		merged[k] = patch[k]
	}
	c.UserData = merged
	return plan
}

// planUserDataMerge works out what a patch would do without doing it.
//
// Split out so that a caller who must refuse rather than partly apply — a
// request with somebody waiting on the answer — can ask first and leave the
// call untouched. Deciding and doing in one pass would leave that caller with
// only two options, both wrong: apply and then report the loss, or unpick a
// map it has already changed.
func (c *Call) planUserDataMerge(patch map[string]any) UserDataChange {
	var plan UserDataChange
	room := UserDataMaxKeys - len(c.UserData)

	var additions []string
	for k, v := range patch {
		if v == nil {
			if _, ok := c.UserData[k]; ok {
				plan.Deleted = append(plan.Deleted, k)
				room++
			}
			continue
		}
		if size, ok := userDataValueSize(v); !ok || size > UserDataMaxValueBytes {
			plan.Dropped = append(plan.Dropped, k)
			continue
		}
		old, exists := c.UserData[k]
		if !exists {
			additions = append(additions, k)
			continue
		}
		// A replacement keeps its place in the map, so it needs no room; it
		// only needs to be saying something new.
		if !sameUserDataValue(old, v) {
			plan.Changed = append(plan.Changed, k)
		}
	}

	slices.Sort(additions)
	for _, k := range additions {
		if room <= 0 {
			plan.Dropped = append(plan.Dropped, k)
			continue
		}
		plan.Changed = append(plan.Changed, k)
		room--
	}

	slices.Sort(plan.Changed)
	slices.Sort(plan.Deleted)
	slices.Sort(plan.Dropped)
	return plan
}

// userDataValueSize measures a value the way the bound is written: in bytes,
// because a Chinese character is three where an English one is one, and the
// bound is about what is stored and shipped.
//
// Values are strings by contract, which is the only case that costs nothing to
// measure. Anything else is sized by what it would become on the wire and in
// the ledger's jsonb — and something that cannot be encoded at all cannot
// reach either, so it is refused rather than stored.
func userDataValueSize(v any) (int, bool) {
	if s, ok := v.(string); ok {
		return len(s), true
	}
	encoded, err := json.Marshal(v)
	if err != nil {
		return 0, false
	}
	return len(encoded), true
}

// sameUserDataValue answers whether a replacement is really a replacement.
// Strings are the contract's values and compare directly; anything else is
// read as different, which errs towards announcing a change that did not
// happen rather than swallowing one that did.
func sameUserDataValue(old, new any) bool {
	oldStr, oldOK := old.(string)
	newStr, newOK := new.(string)
	return oldOK && newOK && oldStr == newStr
}

// Finish moves the call towards its terminal state once no leg remains.
func (c *Call) Finish(at time.Time) bool {
	if len(c.ActiveParties()) > 0 || c.State == CallEnded {
		return false
	}
	c.State = CallEnded
	c.EndedAt = at
	return true
}

// Snapshot is an immutable view of a call for API responses and recovery.
type Snapshot struct {
	CallID   uuid.UUID       `json:"callId"`
	CallType events.CallType `json:"callType"`
	State    CallState       `json:"state"`
	Language string          `json:"language,omitempty"`
	QueueID  *uuid.UUID      `json:"queueId,omitempty"`
	Parties  []PartySnapshot `json:"parties"`
	UserData map[string]any  `json:"userData,omitempty"`
	// Queue is the current (latest) queue stay, the one the contract's
	// CallSnapshot.queue describes. QueueStays is every stay, oldest first;
	// it is the CDR's, not the contract's (#283).
	Queue      QueueFacts   `json:"queue,omitzero"`
	QueueStays []QueueFacts `json:"-"`
	Bot        BotShare     `json:"-"`
	// EarlierBot: see Call.EarlierBot.
	EarlierBot BotShare `json:"-"`
	// Involved: see Call.Involved.
	Involved events.Involved `json:"-"`
	// IsBotAbandoned: see Call.IsBotAbandoned.
	IsBotAbandoned bool `json:"-"`
	// IsRecordingStarted: see Call.IsRecordingStarted.
	IsRecordingStarted bool       `json:"-"`
	CreatedAt          time.Time  `json:"createdAt"`
	EndedAt            *time.Time `json:"endedAt,omitempty"`
}

// PartySnapshot is an immutable view of one leg.
type PartySnapshot struct {
	PartyID     uuid.UUID  `json:"partyId"`
	ChannelID   string     `json:"channelId"`
	Role        PartyRole  `json:"role"`
	State       PartyState `json:"state"`
	Number      string     `json:"number,omitempty"`
	OtherNumber string     `json:"otherNumber,omitempty"`
	AgentID     *uuid.UUID `json:"agentId,omitempty"`
	// ExtensionNumber is the phone this leg is at, when it is one of ours; see
	// Party.ExtensionNumber for why it is not the same question as AgentID, and
	// why a caller id that merely resembles an extension never sets it.
	ExtensionNumber string `json:"extensionNumber,omitempty"`
	// PlacingExtension is the extension of the phone that placed this call,
	// stamped on the trunk leg by aicc_outbound.lua (#1217).
	PlacingExtension string     `json:"-"`
	CreatedAt        time.Time  `json:"createdAt"`
	AnsweredAt       *time.Time `json:"answeredAt,omitempty"`
	ReleasedAt       *time.Time `json:"releasedAt,omitempty"`
	IsBotLeg         bool       `json:"isBotLeg,omitempty"`
	// BotSession is the session of a bot leg; zero when none was opened on it.
	BotSession BotSession `json:"-"`
	IsMuted    bool       `json:"isMuted,omitempty"`
	// ReleaseCause, Bridges, BilledSec, SIPStatus, EndedBy and RingStartedAt
	// feed the CDR (hangupCause, talkSec, ringSec, tech) and never go on the
	// wire: the contract does not declare them on PartySnapshot, and the HTTP
	// layer maps onto api.PartySnapshot.
	ReleaseCause  string       `json:"-"`
	Bridges       []BridgeSpan `json:"-"`
	BilledSec     int          `json:"-"`
	SIPStatus     int          `json:"-"`
	EndedBy       EndedBy      `json:"-"`
	RingStartedAt *time.Time   `json:"-"`
}

// IsActive reports whether this leg is still on the call.
func (p PartySnapshot) IsActive() bool {
	return p.State != PartyReleased
}

// Snapshot copies the call into a value safe to hand outside the actor.
func (c *Call) Snapshot() Snapshot {
	s := Snapshot{
		CallID:             c.CallID,
		CallType:           c.CallType,
		State:              c.State,
		Language:           c.Language,
		QueueID:            c.CurrentQueue().QueueID,
		UserData:           maps.Clone(c.UserData),
		Queue:              c.CurrentQueue(),
		QueueStays:         slices.Clone(c.QueueStays),
		Bot:                c.Bot,
		EarlierBot:         c.EarlierBot,
		Involved:           c.Involved(),
		CreatedAt:          c.CreatedAt,
		IsBotAbandoned:     c.IsBotAbandoned,
		IsRecordingStarted: c.IsRecordingStarted,
		Parties:            make([]PartySnapshot, 0, len(c.Parties)),
	}
	if !c.EndedAt.IsZero() {
		ended := c.EndedAt
		s.EndedAt = &ended
	}
	for _, p := range c.Parties {
		ps := PartySnapshot{
			PartyID:          p.PartyID,
			ChannelID:        p.ChannelID,
			Role:             p.Role,
			State:            p.State,
			Number:           p.Number,
			OtherNumber:      p.OtherNumber,
			AgentID:          p.AgentID,
			ExtensionNumber:  p.ExtensionNumber,
			PlacingExtension: p.PlacingExtension,
			CreatedAt:        p.CreatedAt,
			ReleaseCause:     p.ReleaseCause,
			IsBotLeg:         p.IsBotLeg,
			BotSession:       c.BotSessions[p.SIPCallID],
			IsMuted:          p.IsMuted,
			Bridges: slices.DeleteFunc(slices.Clone(p.Bridges),
				func(b BridgeSpan) bool { return b.AwaitedChannelID != "" }),
			BilledSec: p.BilledSec,
			SIPStatus: p.SIPStatus,
			EndedBy:   p.EndedBy,
		}
		if !p.RingStartedAt.IsZero() {
			rang := p.RingStartedAt
			ps.RingStartedAt = &rang
		}
		if !p.AnsweredAt.IsZero() {
			answered := p.AnsweredAt
			ps.AnsweredAt = &answered
		}
		if !p.ReleasedAt.IsZero() {
			released := p.ReleasedAt
			ps.ReleasedAt = &released
		}
		s.Parties = append(s.Parties, ps)
	}
	return s
}
