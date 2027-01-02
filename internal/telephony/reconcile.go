// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/esl"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
)

// Channels that predate this process.
//
// Calls do not end when the application restarts, and an ESL link that drops
// and comes back has missed whatever happened in between. Live events say
// nothing about either, so on every connect the switch is asked what it holds
// and the registry adopts it (docs/design/01-telephony.md section 6).
//
// `show channels as json` lists channels but carries no channel variables, and
// the variables are the point: aicc_call_id says whose channel it is, and the
// rest say what it was for. So each listed channel is read once with
// `uuid_dump <uuid> json`, which returns the same headers and variable_*
// entries a channel event carries, and the dump is fed through the ordinary
// normalizer. One path from the switch's words to domain events, not two.

// The channel variables the originator stamps on a leg it parks, so that a
// process that did not place it can still tell what the leg is for.
const (
	// VarPlacedBy says which operation originated the leg.
	VarPlacedBy = "aicc_placed_by"
	// VarPlacedTo carries the number an AI outbound leg dialled, exactly as
	// the request gave it. The destination number the switch reports back may
	// have been rewritten by the dial string; this is what the bot is told.
	VarPlacedTo = "aicc_placed_to"
	// VarCampaignID and VarAttemptID mark the customer leg of a campaign
	// attempt, so a recovery that re-arms the bridge to the bot can stamp the
	// campaign on it again.
	VarCampaignID = "aicc_campaign_id"
	VarAttemptID  = "aicc_attempt_id"
	// VarHangupCause carries a hangup cause of this platform's own, which the
	// switch's uuid_kill cannot (OVERFLOW). When set it replaces the switch's
	// cause on the leg's hangup, and so in the CDR's hangupCause.
	VarHangupCause = "aicc_hangup_cause"

	// PlacedByDialAI marks the customer leg of an AI outbound call.
	PlacedByDialAI = "DIAL_AI"
	// PlacedByDial marks the agent leg of a click-to-dial.
	PlacedByDial = "DIAL"

	// VarCallTypeBefore keeps the type a call had before aicc_internal
	// exports INTERNAL on the channel it routes. A leg raised towards a phone
	// carries no aicc_extension, so a leg moved on to another extension has
	// no other witness of its call's type (#1217).
	VarCallTypeBefore = "aicc_call_type_before"
)

// LiveChannel is what the switch holds for one channel of ours, in domain
// words. The channel variable names stop at this boundary.
type LiveChannel struct {
	ChannelID string
	// IsUnread marks a listed channel the switch did not give a usable dump
	// of: it is up, and nothing but its ChannelID is known, not even whether
	// it is ours. A channel that was gone when it was read is not one of these.
	IsUnread bool
	// UnreadPeerID is the leg this one points to when that leg is unread, so
	// that whether the two are bridged, and to what, is not known yet.
	UnreadPeerID string
	// ReadAge is how long before the pass returned the channel was read, on
	// this process's clock: what it did since then is not in these fields.
	ReadAge time.Duration
	// CallID is the identity the dialplan or the originator minted; never
	// Nil in what AdoptLiveChannels returns, except on an unread channel.
	CallID uuid.UUID
	// IsInbound is the switch's direction: the leg arrived rather than being
	// created by an originate.
	IsInbound  bool
	IsAnswered bool
	// IsParked reports a channel sitting in park, which is where an
	// originated leg waits for a decision from this application.
	IsParked bool
	// PeerChannelID is the leg this one is bridged to, empty when unbridged.
	PeerChannelID string
	// IsBotLeg marks the leg the switch dialled towards the bot gateway.
	IsBotLeg bool
	// PeerIsBotLeg reports that the leg this one is bridged to is the bot
	// gateway's.
	PeerIsBotLeg bool
	// IsBotSessionStarted reports that the bot stamped aicc_bot_started on
	// this channel, meaning a bot session had already started on it.
	IsBotSessionStarted bool
	// Age is how long the channel has existed, and BridgeAge how long it has
	// been bridged (or, failing the bridge time, how long its peer has been
	// answered). Both are measured on the switch's clock: the dump's own
	// timestamp minus the channel's own, never this machine's now. The Is...
	// flags say whether the switch gave enough to compute them; when it did
	// not, nothing may be decided from the figure.
	Age              time.Duration
	IsAgeKnown       bool
	BridgeAge        time.Duration
	IsBridgeAgeKnown bool

	Language string
	DID      string
	// PlacedBy is PlacedByDialAI or PlacedByDial for a leg this application
	// originated and stamped; empty for everything else, including legs
	// originated by a build that did not stamp them.
	PlacedBy string
	// PlacedTo is the number an AI outbound leg dialled; Destination the
	// number a click-to-dial agent leg is to be sent on to.
	PlacedTo    string
	Destination string
	// CampaignID and AttemptID are set on the customer leg of a campaign
	// attempt (VarCampaignID, VarAttemptID); empty otherwise.
	CampaignID string
	AttemptID  string
	// OutboundLineDID is the DID of a leg that takes a carrier line on it
	// (OutboundLineLeg); empty for any other leg. DialedNumber is the number the
	// leg was dialled at.
	OutboundLineDID string
	DialedNumber    string
}

// ErrChannelGone reports that the switch no longer has the channel asked about.
var ErrChannelGone = errors.New("telephony: no such channel")

// DumpChannel returns one channel's headers and variables as JSON.
func (a *Adapter) DumpChannel(channelID string) (string, error) {
	out, err := a.api("uuid_dump %s json", channelID)
	if err != nil {
		return "", fmt.Errorf("uuid_dump %s: %w", channelID, err)
	}
	if reply := strings.TrimSpace(out); strings.HasPrefix(reply, "-ERR") {
		if strings.Contains(reply, "No such channel") {
			return "", ErrChannelGone
		}
		return "", fmt.Errorf("uuid_dump %s: %s", channelID, reply)
	}
	return out, nil
}

// AreBridged reports whether two channels currently exist on the switch and
// point to each other as bridge peers, using the same mutual-peer rule as
// adoption. Either channel being gone (ErrChannelGone) returns (false, nil);
// any other read failure returns an error so the caller does not act on
// missing data.
func (a *Adapter) AreBridged(channelID, peerChannelID string) (bool, error) {
	aDump, err := a.dumpHeaders(channelID)
	if errors.Is(err, ErrChannelGone) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if aDump.peer() != peerChannelID {
		return false, nil
	}
	bDump, err := a.dumpHeaders(peerChannelID)
	if errors.Is(err, ErrChannelGone) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return bDump.peer() == channelID, nil
}

func (a *Adapter) dumpHeaders(channelID string) (dumped, error) {
	out, err := a.DumpChannel(channelID)
	if err != nil {
		return dumped{}, err
	}
	var headers map[string]string
	if err := decodeStringMap(out, &headers); err != nil {
		return dumped{}, fmt.Errorf("uuid_dump %s: %w", channelID, err)
	}
	if got := headers["Unique-ID"]; got != "" && got != channelID {
		return dumped{}, fmt.Errorf("uuid_dump %s: unexpected channel %s", channelID, got)
	}
	headers["Unique-ID"] = channelID
	return dumped{headers: headers}, nil
}

// replayBridge replays the bridge the switch has two legs in, and the queue's own
// announcement of it, each only if both legs are up and the call does not have
// it: one it has may have ended since, and must not come back. members is the
// listing of the queue missedQueueBridge named, nil when it named none or the
// listing could not be read. The caller holds handleMu, so that looking and
// replaying are one step against every other event.
func (c *Coordinator) replayBridge(ctx context.Context, near, far dumped, members []QueueMember) {
	near, far = byCreation(near, far)
	nearID, farID := near.get("Unique-ID"), far.get("Unique-ID")
	if !c.isUp(nearID) || !c.isUp(farID) {
		return
	}
	since := near.bridgedAt()
	// A leg bridged on early media talks from its answer.
	at := since
	if far.isAnswered() && far.answeredAt().After(at) {
		at = far.answeredAt()
	}
	queue, stay := far.variable("cc_queue"), QueueFacts{}
	member, isListed := c.bridgedMember(members, nearID, since)
	if far.variable("cc_member_session_uuid") == nearID && c.isTrueOf(nearID, func(call *Call) (isMissed bool) {
		if isListed {
			stay, isMissed = call.stayOfMember(queue, member)
			// The queue lists this stay as answered, so an end heard of it came
			// after the bridge, though its whole second may be before it.
			if stay.StayID == member.QueueStayID {
				stay.LeftAt = time.Time{}
			}
		} else {
			stay = call.CurrentQueue()
			isMissed = stay.Name == queue
		}
		return isMissed && stay.isWaitingAt(since)
	}) {
		// The caller is talking, so they wait in no stay. The waiting line may hold
		// an earlier one, its end missed, which the bridge's own stay id would leave.
		c.queueLeft(ctx, nearID, SwitchEvent{OccurredAt: since})
		c.handle(ctx, SwitchEvent{Kind: KindQueueBridgeStart, OccurredAt: since, JoinedAt: stay.JoinedAt,
			QueueStayID: stay.StayID, IsResumed: stay.IsResumed, ChannelID: nearID, MemberChannelID: nearID,
			AgentChannelID: farID, AgentName: far.variable("cc_agent"), Queue: queue})
	}
	if !c.lacksBridge(nearID, farID, since) || !c.lacksBridge(farID, nearID, since) {
		return
	}
	if ev, ok := Normalize(near.event("CHANNEL_BRIDGE", at, map[string]string{
		"Bridge-A-Unique-ID": nearID, "Bridge-B-Unique-ID": farID,
	})); ok {
		c.handle(ctx, ev)
	}
}

// byCreation orders the two legs of a bridge: the far end is the one created
// later.
func byCreation(a, b dumped) (near, far dumped) {
	if b.createdAt().Before(a.createdAt()) {
		return b, a
	}
	return a, b
}

// missedQueueBridge names the queue that made the bridge of two legs, when the
// call has been in a queue and does not have that bridge on a stay. The legs do
// not say which stay it ended, and the last one the call knows may be an earlier
// one (#1229): the queue's member listing says. It is read before handleMu is
// taken, since the switch may take its time to answer. Empty when there is
// nothing to ask.
func (c *Coordinator) missedQueueBridge(a, b dumped) string {
	near, far := byCreation(a, b)
	nearID, queue := near.get("Unique-ID"), far.variable("cc_queue")
	if far.variable("cc_member_session_uuid") != nearID {
		return ""
	}
	// The queue announces a bridge just before the switch makes it. An
	// announcement further off than this costs a listing and nothing else.
	announced := near.bridgedAt().Add(-joinSlackSec * time.Second)
	if !c.isTrueOf(nearID, func(call *Call) bool {
		return len(call.QueueStays) > 0 && !slices.ContainsFunc(call.QueueStays, func(s QueueFacts) bool {
			return s.Name == queue && !s.BridgedAt.Before(announced)
		})
	}) {
		return ""
	}
	return queue
}

// queueMembers is a queue's member listing for replayBridge: nil for no queue
// and for a listing that cannot be read.
func (c *Coordinator) queueMembers(ctx context.Context, queue string) []QueueMember {
	if queue == "" {
		return nil
	}
	members, err := c.adapter.QueueMembers(queue)
	if err != nil {
		slog.WarnContext(ctx, "could not read which queue stay a bridge belongs to", "queue", queue, "error", err)
		return nil
	}
	return members
}

// bridgedMember is the member a bridge of the caller's channel at since belongs
// to: the answered one that joined last before it. An earlier stay of the same
// caller can still be listed.
func (c *Coordinator) bridgedMember(members []QueueMember, channelID string, since time.Time) (found QueueMember, ok bool) {
	for _, m := range members {
		if m.ChannelID != channelID || m.QueueStayID == "" || !m.IsAnswered() || m.JoinedAt.After(since) ||
			c.InstanceID != "" && m.InstanceID != c.InstanceID {
			continue
		}
		if !ok || m.JoinedAt.After(found.JoinedAt) {
			found, ok = m, true
		}
	}
	return found, ok
}

// isUp reports whether a leg is on a call and has not ended.
func (c *Coordinator) isUp(channelID string) bool {
	return c.isTrueOf(channelID, func(call *Call) bool {
		p := call.PartyByChannel(channelID)
		return p != nil && p.IsActive()
	})
}

// lacksBridge reports whether the call of a leg that is up has no stretch of it
// with peerID that is open or ended after since.
func (c *Coordinator) lacksBridge(channelID, peerID string, since time.Time) bool {
	return c.isTrueOf(channelID, func(call *Call) bool {
		return !slices.ContainsFunc(call.PartyByChannel(channelID).Bridges, func(b BridgeSpan) bool {
			return b.OtherChannelID == peerID && (b.EndedAt.IsZero() || b.EndedAt.After(since))
		})
	})
}

// isTrueOf asks the call of a channel a question. One that is over, or ending,
// answers no.
func (c *Coordinator) isTrueOf(channelID string, question func(*Call) bool) bool {
	callID, ok := c.registry.CallForChannel(channelID)
	if !ok {
		return false
	}
	answer := false
	err := c.registry.Do(callID, func(call *Call) { answer = question(call) })
	// An error is a call that is ending: its actor may still run the question.
	return err == nil && answer
}

// listedChannel is one row of `show channels as json` that survived
// validation.
type listedChannel struct {
	id           uuid.UUID
	callState    string
	application  string
	createdEpoch int64
}

// knownCallStates are the states `show channels` reports in its callstate
// column. A row naming any other is a row this code does not understand, and
// acting on a channel it does not understand is worse than leaving it alone.
var knownCallStates = []string{
	"DOWN", "DIALING", "RINGING", "EARLY", "ACTIVE", "HELD", "UNHELD", "RING_WAIT", "HANGUP",
}

// parseChannelList reads the listing, tolerating damage. A row that cannot be
// used is skipped with a warning; a payload cut off mid-way yields the rows
// before the cut. Nothing here aborts the pass.
//
// listed holds the uuid of every row the switch showed, usable or not, and
// isComplete says the whole payload was read: only a complete listing can
// prove that a channel is gone.
func parseChannelList(payload string, log *slog.Logger) (rows []listedChannel, listed map[string]bool, isComplete bool) {
	dec := json.NewDecoder(strings.NewReader(payload))
	listed = map[string]bool{}

	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		log.Warn("channel listing is not a JSON object; nothing adopted", "error", err)
		return nil, listed, false
	}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			log.Warn("channel listing is cut off", "error", err)
			return rows, listed, false
		}
		key, _ := keyTok.(string)
		if key != "rows" {
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				log.Warn("channel listing is cut off", "error", err)
				return rows, listed, false
			}
			continue
		}
		if tok, err := dec.Token(); err != nil || tok != json.Delim('[') {
			log.Warn("channel listing has no row array", "error", err)
			return rows, listed, false
		}
		for dec.More() {
			var raw json.RawMessage
			if err := dec.Decode(&raw); err != nil {
				log.Warn("channel listing is cut off", "error", err, "rowsRead", len(rows))
				return rows, listed, false
			}
			var named struct {
				UUID string `json:"uuid"`
			}
			if json.Unmarshal(raw, &named) == nil {
				if id, err := uuid.Parse(named.UUID); err == nil {
					listed[id.String()] = true
				}
			}
			if row, ok := parseChannelRow(raw, log); ok {
				rows = append(rows, row)
			}
		}
		if _, err := dec.Token(); err != nil { // the closing bracket
			log.Warn("channel listing is cut off", "error", err)
			return rows, listed, false
		}
	}
	if _, err := dec.Token(); err != nil { // the closing brace
		log.Warn("channel listing is cut off", "error", err)
		return rows, listed, false
	}
	return rows, listed, true
}

func parseChannelRow(raw json.RawMessage, log *slog.Logger) (listedChannel, bool) {
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		log.Warn("skipping a channel row that is not an object", "error", err)
		return listedChannel{}, false
	}
	text := func(name string) string {
		switch v := fields[name].(type) {
		case string:
			return v
		case float64:
			return strconv.FormatInt(int64(v), 10)
		}
		return ""
	}
	id, err := uuid.Parse(text("uuid"))
	if err != nil {
		log.Warn("skipping a channel row with no usable uuid", "uuid", text("uuid"))
		return listedChannel{}, false
	}
	state := strings.ToUpper(text("callstate"))
	if !slices.Contains(knownCallStates, state) {
		log.Warn("skipping a channel row in a state this code does not know",
			"channelId", id, "callstate", text("callstate"))
		return listedChannel{}, false
	}
	epoch, _ := strconv.ParseInt(text("created_epoch"), 10, 64)
	return listedChannel{
		id: id, callState: state, application: text("application"), createdEpoch: epoch,
	}, true
}

// dumped is a channel read in full.
type dumped struct {
	row     listedChannel
	readAt  time.Time
	headers map[string]string
}

func (d dumped) get(name string) string {
	if v, ok := d.headers[name]; ok {
		return v
	}
	return ""
}

func (d dumped) variable(name string) string { return d.get("variable_" + name) }

func (d dumped) micros(name string) time.Time {
	us, err := strconv.ParseInt(d.get(name), 10, 64)
	if err != nil || us <= 0 {
		return time.Time{}
	}
	return time.UnixMicro(us).UTC()
}

func (d dumped) createdAt() time.Time {
	if t := d.micros("Caller-Channel-Created-Time"); !t.IsZero() {
		return t
	}
	if d.row.createdEpoch > 0 {
		return time.Unix(d.row.createdEpoch, 0).UTC()
	}
	return time.Time{}
}

// answeredAt is when an answered channel was answered, or, failing that, when it
// was created.
func (d dumped) answeredAt() time.Time {
	if t := d.micros("Caller-Channel-Answered-Time"); !t.IsZero() {
		return t
	}
	return d.createdAt()
}

// switchNow is the switch's clock when the dump was made.
func (d dumped) switchNow() time.Time { return d.micros("Event-Date-Timestamp") }

// bridgedTo is the leg this one is really bridged to. A pointer to a peer is
// believed only when that peer is listed and points back: a stale pointer on a
// leg whose bridge has since ended must not read as a bridge.
func (d dumped) bridgedTo(byID map[string]dumped) string {
	id := d.peer()
	if id == "" {
		return ""
	}
	other, ok := byID[id]
	if !ok || other.peer() != d.get("Unique-ID") {
		return ""
	}
	return id
}

// isBridgedWith reports whether the switch has the two legs in a bridge now. The
// pointers alone do not say so: a transfer leaves them on both legs and takes the
// bridge's time from the leg that moved.
func (d dumped) isBridgedWith(other dumped) bool {
	return d.peer() == other.get("Unique-ID") && other.peer() == d.get("Unique-ID") &&
		!d.bridgedAt().IsZero() && !other.bridgedAt().IsZero()
}

func (d dumped) bridgedAt() time.Time { return d.micros("Caller-Channel-Bridged-Time") }

func (d dumped) peer() string {
	for _, v := range []string{
		d.get("Other-Leg-Unique-ID"), d.variable("signal_bond"), d.variable("bridge_uuid"),
	} {
		if v != "" && v != d.get("Unique-ID") {
			return v
		}
	}
	return ""
}

func (d dumped) isAnswered() bool {
	if state := d.get("Answer-State"); state != "" {
		return strings.EqualFold(state, "answered")
	}
	switch d.row.callState {
	case "ACTIVE", "HELD", "UNHELD":
		return true
	}
	return false
}

func (d dumped) isBotLeg() bool {
	ev, ok := Normalize(d.event("CHANNEL_CREATE", time.Time{}, nil))
	return ok && isBotLeg(ev)
}

func (d dumped) isParked() bool {
	return d.row.application == "park" || d.variable("current_application") == "park"
}

// event builds the channel event a live switch would have sent at this moment
// in the channel's life.
func (d dumped) event(name string, at time.Time, extra map[string]string) *esl.Event {
	h := make(map[string]string, len(d.headers)+len(extra)+2)
	for k, v := range d.headers {
		h[k] = v
	}
	h["Event-Name"] = name
	if !at.IsZero() {
		h["Event-Date-Timestamp"] = strconv.FormatInt(at.UnixMicro(), 10)
	}
	for k, v := range extra {
		h[k] = v
	}
	return esl.NewEvent(h, "")
}

// isCallingLegDump reports whether a channel read back from a dump is the leg
// that placed its call rather than one raised towards somebody.
func isCallingLegDump(d dumped) bool {
	switch d.variable(VarPlacedBy) {
	case PlacedByDialAI, PlacedByDial:
		return true
	}
	if strings.EqualFold(d.get("Call-Direction"), "inbound") {
		return true
	}
	return d.variable("aicc_parent_channel") == d.get("Unique-ID")
}

// adoptedCreateExtra rebuilds the CHANNEL_CREATE the live path saw from what
// the placement stamped on the leg.
func adoptedCreateExtra(d dumped) map[string]string {
	extra := map[string]string{}
	if d.variable(VarPlacedBy) == PlacedByDialAI {
		// The AI outbound leg carries no call-type stamp (the dialplan
		// forwards that to the bot as an agent's own call), and after its
		// transfer to a queue the switch's destination names the queue
		// extension. Rebuild the create the platform saw: outbound, typed
		// OUTBOUND, with the number DialAI dialled.
		extra["Call-Direction"] = "outbound"
		extra["variable_aicc_call_type"] = string(events.CallTypeOutbound)
		if to := d.variable(VarPlacedTo); to != "" {
			extra["Caller-Destination-Number"] = to
		}
	}
	return extra
}

// adoptedCallType is the type an adopted call had when the live path read its
// creating leg. A called leg does not decide it; the leg that placed the call
// does.
func adoptedCallType(d dumped) (events.CallType, bool) {
	if d.variable(VarPlacedBy) == PlacedByDialAI {
		return events.CallTypeOutbound, true
	}
	if !isCallingLegDump(d) {
		return "", false
	}
	ev, ok := Normalize(d.event("CHANNEL_CREATE", d.createdAt(), adoptedCreateExtra(d)))
	if !ok {
		return "", false
	}
	return adoptedCallTypeOf(ev), true
}

// adoptedCallTypeOf reads a calling leg's type from a dump taken after the
// dialplan has run. aicc_internal exports INTERNAL on every calling channel it
// routes to an extension, including an outside caller sent straight to a phone
// and a customer sent on to one after being dialled. Live, the type is read at
// CHANNEL_CREATE before that stamp; here the leg's own managed-phone mark
// (aicc_extension), direction, and the dialled number's marks (aicc_did,
// aicc_destination) tell the internal call from the other two.
func adoptedCallTypeOf(ev SwitchEvent) events.CallType {
	switch events.CallType(ev.Raw.Variable(VarCallTypeBefore)) {
	case events.CallTypeInbound, events.CallTypeOutbound, events.CallTypeInternal:
		return events.CallType(ev.Raw.Variable(VarCallTypeBefore))
	}
	switch events.CallType(ev.CallTypeHint) {
	case events.CallTypeInbound, events.CallTypeOutbound:
		return events.CallType(ev.CallTypeHint)
	}
	// The leg's own managed-phone mark, not the context it sits in. A caller
	// transferred to a queue's extension is in that extension's context by the
	// time the dump is read, and the context is the one thing a transfer
	// changes (#1267). One of our phones placing a call keeps its mark.
	if ev.Raw.Variable("aicc_extension") != "" {
		return events.CallTypeInternal
	}
	if ev.Direction == DirectionInbound {
		return events.CallTypeInbound
	}
	if ev.Raw.Variable("aicc_did") != "" || ev.Raw.Variable("aicc_destination") != "" {
		return events.CallTypeOutbound
	}
	if events.CallType(ev.CallTypeHint) == events.CallTypeInternal {
		return events.CallTypeInternal
	}
	return callTypeOf(ev)
}

// AdoptLiveChannels asks the switch what it holds and brings the registry up
// to date with it, returning the channels of ours it found.
//
// A channel the registry already owns is told of its answer, which it may have
// given while the link was down and which changes nothing when it is known, and
// of its bridge when the call does not have it (replayBridge). It is otherwise
// left exactly as it is: the live process holds it, and replaying its history
// would publish states that did not change. A channel it does not
// own is adopted with the facts the switch reports (creation, answer and
// bridge times included), so a call that outlived a restart keeps its true
// timings, and is announced for the first time rather than again. Channels that
// carry no aicc_call_id and no pointer to a call of ours belong to somebody else
// and are not touched; neither is scripted-test scaffolding. A supervisor's
// monitoring leg joins no call; the supervisor is shown it again
// (adoptObserver).
//
// An error means the listing could not be had at all. Individual channels
// that cannot be read are logged and returned as IsUnread.
func (c *Coordinator) AdoptLiveChannels(ctx context.Context) ([]LiveChannel, error) {
	// Anything the registry learned of after this instant may be a channel the
	// listing could not have shown.
	snapshotStart := time.Now()
	c.talking.beginRebuild()
	payload, err := c.adapter.ShowChannels()
	if err != nil {
		return nil, fmt.Errorf("list channels: %w", err)
	}
	if reply := strings.TrimSpace(payload); strings.HasPrefix(reply, "-ERR") {
		return nil, fmt.Errorf("list channels: %s", reply)
	}
	log := slog.Default()
	rows, listed, isComplete := parseChannelList(payload, log)

	var all []dumped
	unread := map[string]bool{}
	for _, row := range rows {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// DOWN is not dead: an originated leg sits in DOWN from creation
		// until the far end first answers with progress, and that is the
		// state a leg placed a moment before a reconnect is listed in
		// (live 2026-10-12: a ringing AI customer leg was skipped, unlogged).
		// Only a channel already hanging up is left out.
		if row.callState == "HANGUP" {
			continue
		}
		readAt := time.Now()
		out, err := c.adapter.DumpChannel(row.id.String())
		if errors.Is(err, ErrChannelGone) {
			log.Info("skipping a listed channel that is gone by the time it is read",
				"channelId", row.id, "callstate", row.callState)
			continue
		}
		if err != nil {
			log.Warn("skipping a channel that cannot be read", "channelId", row.id, "error", err)
			unread[row.id.String()] = true
			continue
		}
		var headers map[string]string
		if err := decodeStringMap(out, &headers); err != nil {
			log.Warn("skipping a channel whose dump is unreadable", "channelId", row.id, "error", err)
			unread[row.id.String()] = true
			continue
		}
		if got := headers["Unique-ID"]; got != "" && got != row.id.String() {
			log.Warn("skipping a channel whose dump is of another channel",
				"channelId", row.id, "dumpedId", got)
			unread[row.id.String()] = true
			continue
		}
		headers["Unique-ID"] = row.id.String()
		all = append(all, dumped{row: row, readAt: readAt, headers: headers})
	}

	byID := make(map[string]dumped, len(all))
	for _, d := range all {
		byID[d.get("Unique-ID")] = d
	}

	var (
		found          []LiveChannel
		owned, adopted []dumped
	)
	for id := range unread {
		found = append(found, LiveChannel{ChannelID: id, IsUnread: true})
	}
	for _, d := range all {
		id := d.get("Unique-ID")
		isOwned := c.registry.Owns(id)
		if isOwned {
			owned = append(owned, d) // whatever it carries: it is on a call already
		}
		raw := d.variable("aicc_call_id")
		callID, parseErr := uuid.Parse(raw)
		hasPointer := d.variable("cc_member_session_uuid") != "" || d.variable("aicc_parent_channel") != ""
		switch {
		case d.variable(ObserverVar) != "":
			continue
		case d.variable("aicc_harness") == "true":
			continue
		case raw != "" && parseErr != nil:
			log.Warn("skipping a channel whose call id is not a uuid", "channelId", id, "aiccCallId", raw)
			continue
		case raw == "" && !hasPointer:
			continue
		}
		peerID := d.peer()
		// The bot's leg waits for its customer's: adopted alone it would open the
		// call, and give it the bot leg's type and numbers. A call that is open
		// already has its own.
		isWaiting := unread[peerID] && !c.registry.Owns(peerID) && d.isBotLeg()
		if !isOwned && !isWaiting {
			adopted = append(adopted, d)
		}
		if raw == "" {
			continue // adopted by its pointer, but nothing to decide about it
		}
		ch := liveChannelOf(d, callID, byID)
		if unread[peerID] {
			ch.UnreadPeerID = peerID
		}
		found = append(found, ch)
	}

	// The originator is the leg the switch created first, not whichever leg
	// the listing happened to name first; when the switch gave both the same
	// creation time, the calling leg is the caller.
	slices.SortStableFunc(adopted, func(a, b dumped) int {
		if c := a.createdAt().Compare(b.createdAt()); c != 0 {
			return c
		}
		if a.variable("aicc_call_id") != b.variable("aicc_call_id") {
			return 0
		}
		aCalling, bCalling := isCallingLegDump(a), isCallingLegDump(b)
		switch {
		case aCalling == bCalling:
			return 0
		case aCalling:
			return -1
		default:
			return 1
		}
	})
	// A call's type is decided by the leg that placed it, not by whichever of
	// its legs is read or listed first: aicc_internal stamps INTERNAL on the
	// calling leg of every call it routes to an extension (#1217).
	callTypes := map[uuid.UUID]events.CallType{}
	for _, d := range adopted {
		raw := d.variable("aicc_call_id")
		if raw == "" {
			continue
		}
		callID, err := uuid.Parse(raw)
		if err != nil {
			continue
		}
		if _, seen := callTypes[callID]; seen {
			continue
		}
		if callType, ok := adoptedCallType(d); ok {
			callTypes[callID] = callType
		}
	}

	replayAnswer := func(d dumped) {
		if d.isAnswered() {
			c.replay(ctx, d.event("CHANNEL_ANSWER", d.answeredAt(), nil))
		}
	}
	for _, d := range owned {
		replayAnswer(d)
	}
	// Creation, then answer, for every channel; a bridge needs both of its
	// legs on the books, so those come last.
	for _, d := range adopted {
		extra := adoptedCreateExtra(d)
		if callID, err := uuid.Parse(d.variable("aicc_call_id")); err == nil {
			if callType, ok := callTypes[callID]; ok {
				extra["variable_aicc_call_type"] = string(callType)
			}
		}
		c.replayCreate(ctx, d.event("CHANNEL_CREATE", d.createdAt(), extra))
		replayAnswer(d)
		// Not of a bot the caller is with now: that one's leg is adopted too. A
		// leg that could not be read may be that bot's.
		if !unread[d.peer()] && !byID[d.bridgedTo(byID)].isBotLeg() {
			if callID, ok := c.registry.CallForChannel(d.get("Unique-ID")); ok {
				_ = c.registry.Do(callID, func(call *Call) { call.EarlierBot.Merge(botShareFrom(d.variable)) })
			}
		}
	}
	members := map[string][]QueueMember{} // each queue is read once
	for _, d := range slices.Concat(owned, adopted) {
		if peer, ok := byID[d.peer()]; ok && d.isBridgedWith(peer) {
			queue := c.missedQueueBridge(d, peer)
			if _, isRead := members[queue]; !isRead {
				members[queue] = c.queueMembers(ctx, queue)
			}
			c.handleMu.Lock()
			c.replayBridge(ctx, d, peer, members[queue])
			c.handleMu.Unlock()
		}
	}
	// A mute outlives a restart, and one sent as the link dropped may have run.
	for _, d := range slices.Concat(owned, adopted) {
		_ = c.checkMute(ctx, d.get("Unique-ID")) // logged there
	}

	for _, d := range all {
		if d.variable(ObserverVar) != "" {
			c.adoptObserver(ctx, d)
		}
	}
	if isComplete {
		c.closeVanished(ctx, listed, snapshotStart)
		c.closeVanishedObservers(ctx, listed, snapshotStart)
	} else {
		log.Warn("channel listing was incomplete; no vanished channel is closed on its evidence")
	}
	// Every agent leg, owned or not: a bridge or its end may have been lost.
	// A leg still listed stays unless it says its bridge is over: the module
	// marks a leg bridged only some seconds after the bridge's start.
	c.talking.rebuild(c.queueCallsOf(all), isComplete, func(channelID string) bool {
		d, isRead := byID[channelID]
		return listed[channelID] && (!isRead || d.variable("cc_agent_bridged") != "false")
	})

	for i, ch := range found {
		if !ch.IsUnread {
			found[i].ReadAge = time.Since(byID[ch.ChannelID].readAt)
		}
	}
	log.Info("live channels adopted",
		"listed", len(rows), "read", len(all), "ours", len(found)-len(unread), "adopted", len(adopted))
	return found, nil
}

// VanishedCause is the release cause recorded on a leg whose hangup this
// process never saw: the switch no longer has the channel, and nothing says how
// it ended. A word of our own rather than a Q.850 name, because no switch said
// it, and the ledger should show that the ending is an inference.
const VanishedCause = "CHANNEL_VANISHED"

// closeVanished ends, through the ordinary hangup path, every channel the
// registry holds that a complete listing does not show. A hangup lost while
// the link was down otherwise leaves the call open for ever: its agent
// stays on a call and no CDR is written.
//
// The hangup may also be on its way: the channel ended as the switch listed the
// others. It carries the switch's own cause, so it gets lateHangupWait to
// arrive. The wait is a timer, because on a connect the link delivers no event
// until the pass has returned.
//
// A channel the registry learned of after the snapshot began is exempt: it
// may have been created too late for the listing to show it.
func (c *Coordinator) closeVanished(ctx context.Context, listed map[string]bool, snapshotStart time.Time) {
	var gone []string
	for id, boundAt := range c.registry.BoundChannels() {
		if !listed[id] && boundAt.Before(snapshotStart) {
			gone = append(gone, id)
		}
	}
	c.afterFunc(lateHangupWait, func() {
		for _, id := range gone {
			c.endIfStillActive(ctx, id)
		}
	})
}

// vanishedHangup is the hangup of a channel as this process infers it.
func vanishedHangup(channelID string, at time.Time) *esl.Event {
	return esl.NewEvent(map[string]string{
		"Event-Name": "CHANNEL_HANGUP_COMPLETE", "Unique-ID": channelID, "Hangup-Cause": VanishedCause,
		"Event-Date-Timestamp": strconv.FormatInt(at.UnixMicro(), 10),
	}, "")
}

// lateHangupWait is how long closeVanished and CheckLegs give the hangup of a
// leg the switch no longer has to arrive before they end the leg themselves.
const lateHangupWait = 2 * time.Second

// CheckLegs asks the switch, in the background, about every active leg of the
// agent's live calls, and ends those it no longer has. A hangup event dropped
// while the link stayed up is otherwise repaired only by the next connect
// (closeVanished), and until then the agent is on a call that is over. The same
// goes for the answer a call bridged on early media waits for, and for the
// bridge of a leg of theirs that is in no conversation yet: until it is known,
// the agent is dialling, or being rung by, somebody they are talking to. A leg of
// theirs is also read while the call has its caller waiting in a queue: the
// queue's own announcement of the bridge can be lost alone. Whether a leg of
// theirs is muted is read as well: no event tells it.
//
// Only what the switch says is believed: a command that is not answered, or a
// link that is down, changes nothing.
func (c *Coordinator) CheckLegs(ctx context.Context, agentID uuid.UUID) {
	go c.checkLegs(context.WithoutCancel(ctx), agentID)
}

func (c *Coordinator) checkLegs(ctx context.Context, agentID uuid.UUID) {
	var gone []string
	for _, snap := range c.CallsForAgent(agentID) {
		isWaiting := !snap.Queue.JoinedAt.IsZero() && snap.Queue.BridgedAt.IsZero()
		for _, p := range snap.Parties {
			if !p.IsActive() {
				continue
			}
			if isUp, err := c.adapter.ChannelExists(p.ChannelID); err == nil && !isUp {
				gone = append(gone, p.ChannelID)
			}
			if p.AgentID != nil && *p.AgentID == agentID {
				_ = c.checkMute(ctx, p.ChannelID) // logged there
			}
			if p.AgentID != nil && *p.AgentID == agentID &&
				(p.State == PartyDialing || p.State == PartyRinging || isWaiting) {
				c.checkBridge(ctx, p.ChannelID)
			}
		}
		for far, near := range c.awaitedLegs(snap.CallID) {
			if d, err := c.adapter.dumpHeaders(far); err == nil && d.isAnswered() {
				c.answerAwaited(ctx, snap.CallID, near, d)
			}
		}
	}
	if len(gone) == 0 {
		return
	}
	c.afterFunc(lateHangupWait, func() {
		for _, channelID := range gone {
			c.endIfStillActive(ctx, channelID)
		}
	})
}

// legReading is a reading of legs that runs beside the event stream: ended are
// the channels whose bridge or life was heard to end since it began. What it read
// of those is old.
type legReading struct{ ended []string }

// checkBridge replays the bridge the switch has a leg in, unless it ends while it
// is read. A peer the registry does not hold, its creation having been lost as
// well, is put on the call first.
func (c *Coordinator) checkBridge(ctx context.Context, channelID string) {
	reading := &legReading{}
	c.handleMu.Lock()
	c.readings[reading] = true
	c.handleMu.Unlock()
	leg, err := c.adapter.dumpHeaders(channelID)
	var peer dumped
	if err == nil && leg.peer() != "" {
		peer, err = c.adapter.dumpHeaders(leg.peer())
	}
	var members []QueueMember
	if err == nil && leg.isBridgedWith(peer) {
		members = c.queueMembers(ctx, c.missedQueueBridge(leg, peer))
	}

	c.handleMu.Lock()
	defer c.handleMu.Unlock()
	delete(c.readings, reading)
	if err != nil || !leg.isBridgedWith(peer) ||
		slices.Contains(reading.ended, channelID) || slices.Contains(reading.ended, leg.peer()) {
		return
	}
	if !c.registry.Owns(leg.peer()) {
		events := []*esl.Event{peer.event("CHANNEL_CREATE", peer.createdAt(), nil)}
		if peer.isAnswered() {
			events = append(events, peer.event("CHANNEL_ANSWER", peer.answeredAt(), nil))
		}
		for _, raw := range events {
			if ev, ok := Normalize(raw); ok {
				c.handle(ctx, ev)
			}
		}
	}
	c.replayBridge(ctx, leg, peer, members)
}

// awaitedLegs are the legs whose answer a bridge of the call waits for, each
// with the leg it is bridged to.
func (c *Coordinator) awaitedLegs(callID uuid.UUID) map[string]string {
	near := map[string]string{}
	_ = c.registry.Do(callID, func(call *Call) {
		for _, p := range call.Parties {
			for _, b := range p.Bridges {
				if b.AwaitedChannelID != "" && b.AwaitedChannelID != p.ChannelID && b.EndedAt.IsZero() {
					near[b.AwaitedChannelID] = p.ChannelID
				}
			}
		}
	})
	return near
}

// answerAwaited replays the answer of a leg the call still waits for. A leg the
// registry does not hold, its creation having been lost as well, is put on the
// call first and bridged after. Looking and replaying are one step against every
// other event, so a call that has ended meanwhile does not come back.
func (c *Coordinator) answerAwaited(ctx context.Context, callID uuid.UUID, near string, far dumped) {
	c.handleMu.Lock()
	defer c.handleMu.Unlock()
	id := far.get("Unique-ID")
	if c.awaitedLegs(callID)[id] != near {
		return
	}
	events := []*esl.Event{far.event("CHANNEL_ANSWER", far.answeredAt(), nil)}
	if !c.registry.Owns(id) {
		events = []*esl.Event{far.event("CHANNEL_CREATE", far.createdAt(), nil), events[0],
			dumped{headers: map[string]string{"Unique-ID": near, "Other-Leg-Unique-ID": id}}.
				event("CHANNEL_BRIDGE", far.answeredAt(), nil)}
	}
	for _, raw := range events {
		if ev, ok := Normalize(raw); ok {
			c.handle(ctx, ev)
		}
	}
}

// endIfStillActive ends a leg the switch no longer has through the ordinary
// hangup path, unless it has ended meanwhile. Looking and ending are one step
// against every other event, so a leg is not ended twice.
func (c *Coordinator) endIfStillActive(ctx context.Context, channelID string) {
	c.handleMu.Lock()
	defer c.handleMu.Unlock()
	callID, ok := c.registry.CallForChannel(channelID)
	if !ok {
		return
	}
	if !c.isUp(channelID) {
		return
	}
	slog.WarnContext(ctx, "closing a channel the switch no longer has",
		"channelId", channelID, "callId", callID, "cause", VanishedCause)
	if ev, ok := Normalize(vanishedHangup(channelID, c.clock())); ok {
		c.handle(ctx, ev)
	}
}

// AbandonBot says that the bot session behind a call will never write its
// row, because the process that ran it is gone and recovery is ending the
// call. From here the call's CDR is written by the ordinary retirement path,
// which would otherwise leave a bot call to its session. It is a no-op for a
// call the registry does not hold.
func (c *Coordinator) AbandonBot(callID uuid.UUID) {
	_ = c.registry.Do(callID, func(call *Call) { call.IsBotAbandoned = true })
}

// replayCreate adopts a listed channel, unless its hangup was handled after the
// pass began to read the switch: a pass can run beside the event stream, and a
// call that is over must not come back. Looking and adopting are one step
// against every other event.
func (c *Coordinator) replayCreate(ctx context.Context, raw *esl.Event) {
	ev, ok := Normalize(raw)
	if !ok {
		return
	}
	c.handleMu.Lock()
	defer c.handleMu.Unlock()
	if !c.talking.hasHungUp(ev.ChannelID) {
		c.handle(ctx, ev)
	}
}

func (c *Coordinator) replay(ctx context.Context, raw *esl.Event) {
	if ev, ok := Normalize(raw); ok {
		c.Handle(ctx, ev)
	}
}

func liveChannelOf(d dumped, callID uuid.UUID, byID map[string]dumped) LiveChannel {
	ch := LiveChannel{
		ChannelID:           d.get("Unique-ID"),
		CallID:              callID,
		IsInbound:           strings.EqualFold(d.get("Call-Direction"), "inbound"),
		IsAnswered:          d.isAnswered(),
		IsParked:            d.isParked(),
		PeerChannelID:       d.bridgedTo(byID),
		IsBotSessionStarted: d.variable(botStartedVar) != "",
		Language:            d.variable("aicc_language"),
		DID:                 d.variable("aicc_did"),
		PlacedBy:            d.variable(VarPlacedBy),
		PlacedTo:            d.variable(VarPlacedTo),
		Destination:         d.variable("aicc_destination"),
		CampaignID:          d.variable(VarCampaignID),
		AttemptID:           d.variable(VarAttemptID),
	}
	now := d.switchNow()
	if created := d.createdAt(); !now.IsZero() && !created.IsZero() && !now.Before(created) {
		ch.Age, ch.IsAgeKnown = now.Sub(created), true
	}
	if ev, ok := Normalize(d.event("CHANNEL_CREATE", time.Time{}, nil)); ok {
		ch.IsBotLeg = isBotLeg(ev)
		ch.OutboundLineDID, _ = OutboundLineLeg(ev)
		ch.DialedNumber = ev.DestinationNumber
	}
	if ch.PeerChannelID == "" {
		return ch
	}
	peer := byID[ch.PeerChannelID]
	ch.PeerIsBotLeg = peer.isBotLeg()
	// When the bridge began: its own stamp on either leg, else when the peer
	// answered, which is the earliest the bridge could have been made.
	since := d.micros("Caller-Channel-Bridged-Time")
	if since.IsZero() {
		since = peer.micros("Caller-Channel-Bridged-Time")
	}
	if since.IsZero() {
		since = peer.micros("Caller-Channel-Answered-Time")
	}
	if !now.IsZero() && !since.IsZero() && !now.Before(since) {
		ch.BridgeAge, ch.IsBridgeAgeKnown = now.Sub(since), true
	}
	return ch
}

// decodeStringMap reads a flat JSON object into strings, tolerating numbers.
func decodeStringMap(payload string, out *map[string]string) error {
	dec := json.NewDecoder(bytes.NewReader([]byte(payload)))
	var generic map[string]any
	if err := dec.Decode(&generic); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if len(generic) == 0 {
		return errors.New("empty dump")
	}
	m := make(map[string]string, len(generic))
	for k, v := range generic {
		switch t := v.(type) {
		case string:
			m[k] = t
		case float64:
			m[k] = strconv.FormatInt(int64(t), 10)
		case bool:
			m[k] = strconv.FormatBool(t)
		}
	}
	*out = m
	return nil
}
