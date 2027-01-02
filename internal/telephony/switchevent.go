// SPDX-License-Identifier: Apache-2.0

// Package telephony is the call-control layer: it normalizes FreeSWITCH
// events, drives the call and agent state machines, and issues switch
// commands. Raw FreeSWITCH header names exist only inside this package.
package telephony

import (
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/esl"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// SwitchEventKind is the normalized event vocabulary. FreeSWITCH names never
// leave this package; everything above speaks these.
type SwitchEventKind string

// Channel lifecycle.
const (
	KindChannelCreate   SwitchEventKind = "CHANNEL_CREATE"
	KindChannelAnswer   SwitchEventKind = "CHANNEL_ANSWER"
	KindChannelPark     SwitchEventKind = "CHANNEL_PARK"
	KindChannelBridge   SwitchEventKind = "CHANNEL_BRIDGE"
	KindChannelUnbridge SwitchEventKind = "CHANNEL_UNBRIDGE"
	KindChannelHold     SwitchEventKind = "CHANNEL_HOLD"
	KindChannelUnhold   SwitchEventKind = "CHANNEL_UNHOLD"
	KindChannelHangup   SwitchEventKind = "CHANNEL_HANGUP"
	KindDTMF            SwitchEventKind = "DTMF"
	KindRecordStart     SwitchEventKind = "RECORD_START"
	KindRecordStop      SwitchEventKind = "RECORD_STOP"
)

// The switch's account of a background command, which is how an originate that
// never made a channel is heard about at all.
const (
	KindBackgroundJob SwitchEventKind = "BACKGROUND_JOB"
)

// The switch's own account of a fault it raises no event for. It arrives as a
// CRIT-level log line (esl log frame) and is recognised by its exact text.
const (
	// KindSwitchRTPPortsExhausted: a leg could not be given an RTP port because
	// the switch's range is used up. ChannelID is the leg that failed and Media
	// is audio, video or text.
	KindSwitchRTPPortsExhausted SwitchEventKind = "SWITCH_RTP_PORTS_EXHAUSTED"
)

// Endpoint registration, observed from sofia.
const (
	KindDeviceRegistered   SwitchEventKind = "DEVICE_REGISTERED"
	KindDeviceUnregistered SwitchEventKind = "DEVICE_UNREGISTERED"
	KindDeviceState        SwitchEventKind = "DEVICE_STATE"
)

// The media tap's own account of itself, from mod_audio_stream.
const (
	KindAudioStreamConnected    SwitchEventKind = "AUDIO_STREAM_CONNECTED"
	KindAudioStreamDisconnected SwitchEventKind = "AUDIO_STREAM_DISCONNECTED"
	KindAudioStreamError        SwitchEventKind = "AUDIO_STREAM_ERROR"
)

// Queue activity, observed from mod_callcenter.
const (
	KindQueueMemberJoined SwitchEventKind = "QUEUE_MEMBER_JOINED"
	KindQueueMemberLeft   SwitchEventKind = "QUEUE_MEMBER_LEFT"
	KindQueueAgentOffered SwitchEventKind = "QUEUE_AGENT_OFFERED"
	KindQueueBridgeStart  SwitchEventKind = "QUEUE_BRIDGE_START"
	KindQueueBridgeEnd    SwitchEventKind = "QUEUE_BRIDGE_END"
	KindQueueBridgeFailed SwitchEventKind = "QUEUE_BRIDGE_FAILED"
	KindQueueAgentState   SwitchEventKind = "QUEUE_AGENT_STATE"
	KindQueueAgentStatus  SwitchEventKind = "QUEUE_AGENT_STATUS"
	KindQueueMembersCount SwitchEventKind = "QUEUE_MEMBERS_COUNT"
	// KindCallcenterLoaded: the switch has loaded mod_callcenter, at its start
	// or on a reload. What the module was told before is to be told again.
	KindCallcenterLoaded SwitchEventKind = "CALLCENTER_LOADED"
)

// BotShare is what the AI leg stamped onto the caller's channel: its part of
// the eventual CDR. The channel variable names stop at this boundary.
type BotShare struct {
	Sec int
	// FlowID is the conversation this call was for: the DID's flow, stamped on
	// the customer leg when an AI outbound call is placed, and by the bot on
	// the caller's channel when it starts the conversation. A flow being known
	// is not a bot having been there — the journey asks whether the bot joined
	// (botStays), and who writes the row asks IsSessionStarted and
	// HandedOver.
	FlowID *uuid.UUID
	// FlowSlug names the flow for a reader; the ledger's BOT leg is labelled
	// with it, as the bot's own row labels it when it writes the row itself.
	FlowSlug string
	DID      string
	Queue    string
	Summary  string
	Reason   string
	// UnbackedClaims is each kind of claim the bot made with no tool call
	// behind it, stamped as soon as the claim is recorded and again at the
	// handover: a session cut mid-call falls back to a queue without a
	// handover, and the human path's row carries them there too.
	UnbackedClaims []string
	// IsStamped records that the bot wrote its duration (aicc_bot_sec) onto
	// the caller's channel, which it does when it hands the call to a person,
	// and as it ends a call an agent placed (HandedOver). It is not the same
	// as any field being set: the dialplan exports the DID and the language to
	// the leg it dials towards the bot, so every bot call carries those
	// whether or not a person was ever asked for — and a transfer decided
	// inside the first second stamps a duration of 0.
	IsStamped bool
	// IsSessionStarted records that the bot's conversation started
	// (aicc_bot_started, stamped on the caller's channel once the session is
	// up). A bot that has started owns the row of a call it keeps: its
	// session holds the transcript and the containment. A bot leg that
	// answered but never started has no session to write anything, so the
	// human path writes the row; so does a started session that was cut when
	// the caller joined a queue after the bot leg answered.
	IsSessionStarted bool
}

// HandedOver reports whether the bot passed this call to a person (IsStamped).
// It is one of the reasons the human path writes the row, not the only one:
// the others are a bot that never started its session (IsSessionStarted), a
// started session that was cut and whose caller joined a queue after the bot
// leg answered, and a call an agent's phone placed to a bot number, which is
// written here whoever ended it (isAgentPlaced, which reads the originating
// leg's own extension and never its caller id). The bot stamps aicc_bot_sec on
// an agent-placed call too, as the tally the row needs, and that stamp changes
// nothing about who owns the row.
func (b BotShare) HandedOver() bool { return b.IsStamped }

// IsZero reports whether the call knows nothing about a bot: no time with one,
// no flow it was placed for, and no DID or queue it was handed to.
func (b BotShare) IsZero() bool {
	return b.Sec == 0 && b.FlowID == nil && b.DID == "" && b.Queue == ""
}

// Merge fills in what this share does not know yet from another leg's copy.
//
// The legs of one call know different parts. The dialplan exports the DID to
// the leg it dials towards the bot, so that leg can answer for the DID and
// nothing else — and on a transfer it hangs up first, the moment the caller
// moves on. The bot's own tally, how long it spoke and which flow it ran and
// what it learned, is stamped on the caller's channel and only arrives a
// conversation later, when that leg finally hangs up.
//
// Taking the first non-empty share whole would let the bot leg's DID shut the
// caller's leg out.
func (b *BotShare) Merge(other BotShare) {
	if b.Sec == 0 {
		b.Sec = other.Sec
	}
	if b.FlowID == nil {
		b.FlowID = other.FlowID
	}
	if b.FlowSlug == "" {
		b.FlowSlug = other.FlowSlug
	}
	if b.DID == "" {
		b.DID = other.DID
	}
	if b.Queue == "" {
		b.Queue = other.Queue
	}
	if b.Summary == "" {
		b.Summary = other.Summary
	}
	if b.Reason == "" {
		b.Reason = other.Reason
	}
	if len(b.UnbackedClaims) == 0 {
		b.UnbackedClaims = other.UnbackedClaims
	}
	if !b.IsStamped {
		b.IsStamped = other.IsStamped
	}
	if !b.IsSessionStarted {
		b.IsSessionStarted = other.IsSessionStarted
	}
}

func botShare(ev *esl.Event) BotShare {
	return botShareFrom(ev.Variable)
}

// botShareFrom reads the bot's share from wherever the channel's variables can
// be got at: an event carries them, and a channel can be asked for them one at
// a time long afterwards.
//
// Both are needed because a restart separates the two. The bot's stamps live
// on the caller's channel, which belongs to the switch and outlives this
// process, so a caller adopted from a queue after a restart still has them —
// but no event will ever carry them again, and read only from events the bot's
// whole phase vanishes from that call's ledger row (C58).
//
// IsStamped follows aicc_bot_sec alone, and IsSessionStarted aicc_bot_started.
func botShareFrom(get func(string) string) BotShare {
	var out BotShare
	if raw := get("aicc_bot_sec"); raw != "" {
		if sec, err := strconv.Atoi(raw); err == nil {
			out.Sec = sec
			out.IsStamped = true
		}
	}
	if raw := get("aicc_flow_id"); raw != "" {
		if parsed, err := uuid.Parse(raw); err == nil {
			out.FlowID = &parsed
		}
	}
	out.IsSessionStarted = get(botStartedVar) != ""
	out.FlowSlug = get("aicc_flow_slug")
	out.DID = get("aicc_did")
	out.Queue = get("aicc_queue")
	out.Summary = get("aicc_bot_summary")
	out.Reason = get("aicc_bot_reason")
	out.UnbackedClaims = unbackedClaimsFrom(get("aicc_bot_unbacked_claims"))
	return out
}

// unbackedClaimsFrom reads the bot's comma-joined claims, keeping only the
// kinds the ledger knows. The column's CHECK refuses any other, and refuses
// the whole row with it: one stray word would lose the call from the ledger.
func unbackedClaimsFrom(raw string) []string {
	var out []string
	for _, kind := range strings.Split(raw, ",") {
		kind = strings.TrimSpace(kind)
		if slices.Contains(store.UnbackedClaims, kind) && !slices.Contains(out, kind) {
			out = append(out, kind)
		}
	}
	return out
}

// isObservedTrunkLeg recognizes the trunk leg of a call a person dialled out:
// an outbound channel carrying an aicc_did that is neither the leg dialled at
// the bot (its destination is the DID) nor the customer leg of an AI outbound
// call (aicc_placed_by DIAL_AI, whose DID the ledger reads as the number the
// call went out from). aicc_outbound.lua stamps the caller-id number on such a
// leg so it can be counted per DID; that number is not the DID of a bot phase,
// and read as one it would turn a human call's ledger row into a DID call.
func isObservedTrunkLeg(ev SwitchEvent) bool {
	return ev.Direction == DirectionOutbound && ev.LegDID != "" &&
		ev.DestinationNumber != ev.LegDID &&
		ev.Raw.Variable(VarPlacedBy) != PlacedByDialAI
}

// CallDirection is the switch's view of which side started the channel.
type CallDirection string

// Channel directions as reported by FreeSWITCH.
const (
	DirectionInbound  CallDirection = "INBOUND"
	DirectionOutbound CallDirection = "OUTBOUND"
)

// EndedBy is which side ended a SIP leg: the peer the leg faces, or this
// platform. How it was ended needs no value of its own, because it follows
// from the side, the leg's direction and whether it was answered: an answered
// leg ends with a BYE from either side; before the answer, the peer of a leg
// this platform dialled refuses the INVITE with a final response (its status
// is SwitchEvent.SIPStatus) and this platform cancels it, while the peer of a
// leg that called in cancels its INVITE and this platform refuses it.
type EndedBy string

const (
	// EndedByPeer: the far end of the leg ended it.
	EndedByPeer EndedBy = "PEER"
	// EndedByPlatform: this platform ended it, the switch acting on its own
	// timer (a ring timeout) or on a command.
	EndedByPlatform EndedBy = "PLATFORM"
)

// endedBy reads mod_sofia's sip_hangup_disposition: recv_* is what the peer
// sent, send_* what the switch sent. Any other value, and its absence (a leg
// that is not SIP), say nothing.
func endedBy(disposition string) EndedBy {
	switch disposition {
	case "recv_bye", "recv_refuse", "recv_cancel":
		return EndedByPeer
	case "send_bye", "send_refuse", "send_cancel":
		return EndedByPlatform
	}
	return ""
}

// LineAuthFailedCause is the hangupCause of a leg the far end kept challenging:
// it answered 401 or 407 again to the gateway's credentials. The switch has no
// cause for it and does not say which of the two it was.
const LineAuthFailedCause = "LINE_AUTH_FAILED"

// statusNoMatchingChallenge is sofia-sip's own "No matching challenge" in
// sip_term_status: a challenge came back and there are no other credentials to
// offer. mod_sofia gives such a leg the cause NORMAL_UNSPECIFIED.
const statusNoMatchingChallenge = 904

// SwitchEvent is a normalized FreeSWITCH event.
//
// Only fields relevant to a given Kind are populated; the raw event stays
// attached for diagnostics and for the few places that need an unmapped
// channel variable.
type SwitchEvent struct {
	Kind       SwitchEventKind
	OccurredAt time.Time

	// Channel identity.
	ChannelID      string
	OtherChannelID string
	ChannelName    string
	Direction      CallDirection

	// Caller profile.
	ANI               string // calling number
	DestinationNumber string // dialed number
	Context           string
	// UserData is business data the call arrived carrying — an order or ticket
	// this conversation is about, put on the INVITE by an upstream or on the
	// channel by our own dialplan. Read on creation only, because that is when
	// it arrives. Empty on every other kind of event.
	UserData map[string]any
	// CallTypeHint is the type stamped by whoever placed the call, for the
	// cases the switch's own view cannot decide: every leg we originate is
	// "outbound" to the switch, whether it reaches an extension down the hall
	// or a carrier. Empty leaves the classification to the channel.
	CallTypeHint string
	// LegDID is the aicc_did stamped on this channel, whatever kind of leg it
	// is. On a trunk leg a person dialled (click-to-dial or the keypad) it is
	// the number the far end sees as the caller id, stamped by
	// aicc_outbound.lua and inherited through export_vars; the per-DID outbound
	// line count observes outbound legs through it. It says nothing about the
	// call's type or direction, and on such a leg it is deliberately kept out
	// of Bot.DID (see isObservedTrunkLeg). Empty when the channel carries none.
	LegDID string
	// PlacedBy is the aicc_placed_by stamped on this channel by the operation
	// that originated it (PlacedByDialAI, PlacedByDial), set from the
	// originate's own variables, so it is there from CHANNEL_CREATE. Empty on a
	// channel this application did not originate.
	PlacedBy string
	// PlacedCallID is the aicc_call_id the originating operation minted; the
	// zero value when the channel has none or it is not a uuid.
	PlacedCallID uuid.UUID

	// Hangup detail.
	HangupCause string
	// MaxCallDurationSide is set when the switch ended this leg because the
	// call reached the deployment's maximum duration (HangupCause is then
	// MaxCallDurationCause): which part of the call it was, BOT or AGENT
	// (MaxCallDurationSide*). Empty on every other hangup, a late answer's
	// ALLOTTED_TIMEOUT included.
	MaxCallDurationSide string
	// BilledSec is the switch's own count of the seconds this leg was
	// answered, read from its billsec at hangup. It is not what the ledger
	// records — that is derived from the leg's own timestamps — but a second,
	// independent account of the same fact, which is what makes it worth
	// carrying: a billing figure with nothing to check it against is a figure
	// nobody can dispute or defend.
	BilledSec int
	// SIPCallID is the SIP Call-ID of this leg's own dialog. The leg the switch
	// dials has none yet when it is created.
	SIPCallID string
	// SIPStatus is the final SIP status the far end ended this leg with, read
	// from the switch's sip_term_status at hangup (408 for a carrier that gave
	// up on an unanswered call): 100 to 699. Zero when the switch reported none:
	// a leg this platform cancelled itself carries no status, and neither does
	// one that ended LineAuthFailedCause.
	SIPStatus int
	// EndedBy is which side ended this leg, read from the switch's
	// sip_hangup_disposition at hangup; empty when it did not say. A far end
	// that ends a ringing INVITE with a 487 of its own is reported with the
	// cause ORIGINATOR_CANCEL, the same word as a cancel of ours: this is
	// what tells the two apart.
	EndedBy EndedBy
	// RingStartedAt is when the far end first signalled ringing on this leg:
	// the earlier of its first 180 or 183 without media (Progress-Time) and its
	// first 183 with early media (Progress-Media-Time). Zero when it never did.
	// Read on CHANNEL_ANSWER and CHANNEL_HANGUP_COMPLETE, so no
	// CHANNEL_PROGRESS subscription is needed. The switch's clock, like
	// OccurredAt.
	RingStartedAt time.Time
	// AnsweredAt is when this leg was answered, read on
	// CHANNEL_HANGUP_COMPLETE: the last word on an answer whose own event was
	// lost. Zero when it never was.
	AnsweredAt time.Time
	// IsEarlyMedia is set on a CHANNEL_BRIDGE whose far leg has not answered:
	// the switch made it for the leg's early media (Coordinator.isEarlyMedia).
	IsEarlyMedia bool
	// Bot carries the AI leg's share of the story, read from channel
	// variables when the caller's leg hangs up. Zero when the call never
	// met a bot.
	Bot BotShare
	// DTMF.
	Digit      string
	DurationMs int

	// Background job result (KindBackgroundJob only). JobID is the Job-UUID
	// bgapi returned. A job that succeeded has IsJobOK; one that failed has
	// JobCause, the bare cause name ("USER_BUSY", "GATEWAY_DOWN"). A body that
	// says neither leaves both zero.
	JobID    string
	IsJobOK  bool
	JobCause string
	// JobChannelID is the channel an originate job was asked to create (its
	// origination_uuid), read off the job's own command line. It lets a
	// placement whose bgapi reply never arrived, so whose Job-UUID is unknown,
	// still be matched to its result. Empty for any other job.
	JobChannelID string

	// Media is the kind of media a SWITCH_RTP_PORTS_EXHAUSTED leg wanted:
	// audio, video or text.
	Media string

	// Recording.
	RecordingPath string

	// Device registration.
	Extension  string
	Registered bool

	// Queue activity (mod_callcenter).
	Queue     string
	AgentName string
	// MemberChannelID is the waiting caller's channel: on a queue event the
	// member the event is about, on a channel event the caller the leg was
	// dialled to serve. Empty on a leg that is nobody's delivery.
	MemberChannelID string
	// QueueStayID is the switch's id of one passage through a queue, on every
	// event of that passage: a caller who joins again, even the same queue,
	// has a new one, unless the queue gives them their old place back.
	QueueStayID string
	// IsResumed says the passage began with the caller getting their old place
	// back. Its id is then an earlier passage's too, and JoinedAt, the time of
	// the resume, tells the two apart (WaitingLine.placeResumed).
	IsResumed bool
	// ParentChannelID names the channel whose dialplan raised this leg. It is
	// the same idea as MemberChannelID for a case mod_callcenter knows nothing
	// about: one extension calling another.
	ParentChannelID string
	// AgentChannelID is the agent's own leg on the start and end of a queue
	// bridge, where ChannelID is the caller's.
	AgentChannelID string
	Cause          string
	CancelReason   string
	JoinedAt       time.Time
	LeftAt         time.Time

	// Raw is the underlying event, for logging and rare lookups.
	Raw *esl.Event
}

// Subscriptions is the exact event set the application asks FreeSWITCH for.
var Subscriptions = []string{
	"CHANNEL_CREATE", "CHANNEL_ANSWER", "CHANNEL_PARK", "CHANNEL_BRIDGE",
	"CHANNEL_UNBRIDGE", "CHANNEL_HOLD", "CHANNEL_UNHOLD",
	"CHANNEL_HANGUP_COMPLETE", "BACKGROUND_JOB", "DTMF", "RECORD_START", "RECORD_STOP",
	"MODULE_LOAD",
	"CUSTOM", "sofia::register", "sofia::unregister", "sofia::expire",
	"sofia::sip_user_state",
	"callcenter::info",
	// mod_audio_stream reports on the media tap it runs for us. Without these
	// the module is a thing we command and never hear from: a stream that
	// never connected, one the far end dropped, and one that errored all look
	// identical from here, which is how a whole call's audio can go nowhere
	// with nothing anywhere reporting a fault.
	"mod_audio_stream::connect", "mod_audio_stream::disconnect",
	"mod_audio_stream::error", "mod_audio_stream::json",
	"mod_audio_stream::play",
}

// The two prefixes business data may arrive under on a call the switch is
// bringing in, and the only two.
//
//   - inboundHeaderPrefix is what an upstream put on the INVITE. FreeSWITCH
//     parses every X-header it receives into sip_h_<name>, so
//     "X-AICC-UD-orderId" arrives here as "sip_h_X-AICC-UD-orderId" and needs
//     no dialplan work at all — measured on a real SIP round trip into this
//     switch, on the receiving leg, which is a different channel from the one
//     that sent it.
//   - inboundVarPrefix is what our own dialplan put there, after looking the
//     caller up.
//
// Case survives both, so the key is the name with the prefix taken off and
// nothing else: aicc_ud_orderId is orderId, not orderid.
const (
	inboundHeaderPrefix = "variable_sip_h_X-AICC-UD-"
	inboundVarPrefix    = "variable_aicc_ud_"
)

// inboundUserData reads the business data a call brought with it.
//
// Our own dialplan wins a collision. An upstream's header is a claim made by
// whoever placed the call; a variable this deployment's dialplan set is the
// answer this deployment worked out, and it is set later and knows more.
func inboundUserData(ev *esl.Event) map[string]any {
	var out map[string]any
	take := func(name, prefix string) (string, bool) {
		if len(name) <= len(prefix) || !strings.EqualFold(name[:len(prefix)], prefix) {
			return "", false
		}
		return name[len(prefix):], true
	}
	for _, prefix := range []string{inboundHeaderPrefix, inboundVarPrefix} {
		for name, value := range ev.Headers() {
			key, ok := take(name, prefix)
			if !ok || value == "" {
				continue
			}
			if out == nil {
				out = map[string]any{}
			}
			out[key] = value
		}
	}
	return out
}

// Normalize converts a raw event, reporting false for events this application
// does not consume.
func Normalize(ev *esl.Event) (SwitchEvent, bool) {
	if ev == nil {
		return SwitchEvent{}, false
	}

	if ev.IsLog() {
		return normalizeLog(ev)
	}

	out := SwitchEvent{
		OccurredAt:  ev.Timestamp(),
		ChannelID:   ev.UniqueID(),
		ChannelName: ev.Get("Channel-Name"),
		Raw:         ev,
	}
	if out.OccurredAt.IsZero() {
		out.OccurredAt = time.Now().UTC()
	}

	if ev.Name() == "CUSTOM" {
		return normalizeCustom(ev, out)
	}
	if ev.Name() == "BACKGROUND_JOB" {
		return normalizeBackgroundJob(ev, out)
	}
	if ev.Name() == "MODULE_LOAD" {
		// The switch fires one of these for each interface a module registers.
		// The one for callcenter_config comes once per load. The command may
		// be there a moment later (NotReadyError).
		if ev.Get("type") != "api" || ev.Get("name") != "callcenter_config" {
			return SwitchEvent{}, false
		}
		out.Kind = KindCallcenterLoaded
		return out, true
	}
	return normalizeChannel(ev, out)
}

func normalizeChannel(ev *esl.Event, out SwitchEvent) (SwitchEvent, bool) {
	// The caller profile is present on every channel event; ANI falls back to
	// the caller id number, as verified against live events.
	out.ANI = ev.GetFirst("Caller-ANI", "Caller-Caller-ID-Number")
	out.DestinationNumber = ev.Get("Caller-Destination-Number")
	out.Context = ev.Get("Caller-Context")
	out.OtherChannelID = ev.Get("Other-Leg-Unique-ID")
	out.CallTypeHint = ev.Get("variable_aicc_call_type")
	out.LegDID = ev.Variable("aicc_did")
	out.SIPCallID = ev.Variable("sip_call_id")
	out.PlacedBy = ev.Variable(VarPlacedBy)
	out.PlacedCallID, _ = uuid.Parse(ev.Variable("aicc_call_id"))

	// mod_callcenter dials the agent on a waiting caller's behalf and stamps
	// that caller's channel onto the leg it creates, which is the only thing
	// tying the two together before they bridge. cc_side names which half of a
	// delivery a leg is; the member's own leg carries its own id here, so the
	// comparison identifies the agent's half even where cc_side is absent.
	if member := ev.Get("variable_cc_member_session_uuid"); member != "" && member != out.ChannelID {
		out.MemberChannelID = member
	}

	// A leg our own dialplan raised names the channel it was raised for. The
	// caller's CHANNEL_CREATE happens before the dialplan runs, so the caller
	// can never carry its own call id in time; what the second leg can carry
	// is a pointer back to the first. export puts the value on both legs, so
	// the same comparison the member id uses tells them apart.
	if parent := ev.Get("variable_aicc_parent_channel"); parent != "" && parent != out.ChannelID {
		out.ParentChannelID = parent
	}

	switch strings.ToUpper(ev.Get("Call-Direction")) {
	case "INBOUND":
		out.Direction = DirectionInbound
	case "OUTBOUND":
		out.Direction = DirectionOutbound
	}

	switch ev.Name() {
	case "CHANNEL_CREATE":
		out.Kind = KindChannelCreate
		// Only here. The data arrives with the call and does not change while
		// it runs, so reading it once is enough — and this is the one scan of
		// a whole event's headers in the hot path.
		out.UserData = inboundUserData(ev)
	case "CHANNEL_ANSWER":
		out.Kind = KindChannelAnswer
		out.RingStartedAt = ringStartedAt(ev)
	case "CHANNEL_PARK":
		out.Kind = KindChannelPark
	case "CHANNEL_BRIDGE":
		out.Kind = KindChannelBridge
		// Bridge events name both legs explicitly.
		if a, b := ev.Get("Bridge-A-Unique-ID"), ev.Get("Bridge-B-Unique-ID"); a != "" && b != "" {
			out.ChannelID, out.OtherChannelID = a, b
		}
	case "CHANNEL_UNBRIDGE":
		out.Kind = KindChannelUnbridge
	case "CHANNEL_HOLD":
		out.Kind = KindChannelHold
	case "CHANNEL_UNHOLD":
		out.Kind = KindChannelUnhold
	case "CHANNEL_HANGUP_COMPLETE":
		out.Kind = KindChannelHangup
		out.HangupCause = ev.GetFirst("Hangup-Cause", "variable_hangup_cause")
		// A cause of this platform's own (OVERFLOW) cannot ride uuid_kill, which
		// speaks the switch's vocabulary only, so the originator stamps it on
		// the leg first and it replaces the switch's word here.
		if own := ev.Variable(VarHangupCause); own != "" {
			out.HangupCause = own
		}
		// The switch's own maximum stamps the side beside the cause (#637).
		if out.HangupCause == MaxCallDurationCause {
			out.MaxCallDurationSide = maxCallDurationSide(ev.Variable(varMaxCallDurationSide))
		}
		out.Bot = botShare(ev)
		if isObservedTrunkLeg(out) {
			out.Bot.DID = ""
		}
		if sec, ok := ev.GetInt("variable_billsec"); ok {
			out.BilledSec = int(sec)
		}
		out.RingStartedAt = ringStartedAt(ev)
		if usec, ok := ev.GetInt("Caller-Channel-Answered-Time"); ok && usec > 0 {
			out.AnsweredAt = time.UnixMicro(usec).UTC()
		}
		// A number outside this range is the SIP stack's own, no SIP status.
		if status, _ := ev.GetInt("variable_sip_term_status"); status >= 100 && status <= 699 {
			out.SIPStatus = int(status)
		} else if status == statusNoMatchingChallenge && out.HangupCause == "NORMAL_UNSPECIFIED" {
			out.HangupCause = LineAuthFailedCause
		}
		// Only here: on the earlier CHANNEL_HANGUP it can still be empty.
		out.EndedBy = endedBy(ev.Variable("sip_hangup_disposition"))
	case "DTMF":
		out.Kind = KindDTMF
		out.Digit = ev.Get("DTMF-Digit")
		// FreeSWITCH reports duration in 8 kHz RTP ticks.
		if ticks, ok := ev.GetInt("DTMF-Duration"); ok {
			out.DurationMs = int(ticks / 8)
		}
	case "RECORD_START":
		out.Kind = KindRecordStart
		out.RecordingPath = ev.Get("Record-File-Path")
	case "RECORD_STOP":
		out.Kind = KindRecordStop
		out.RecordingPath = ev.Get("Record-File-Path")
	default:
		return SwitchEvent{}, false
	}
	return out, true
}

// ringStartedAt is the first ring progress the switch recorded on a leg: the
// earlier non-zero of Caller-Channel-Progress-Time (a 180, or a 183 without
// SDP) and Caller-Channel-Progress-Media-Time (a 183 with SDP, which sets only
// this one). Unset times are written as 0, never left out. The zero time when
// the leg never rang.
func ringStartedAt(ev *esl.Event) time.Time {
	var first int64
	for _, name := range []string{"Caller-Channel-Progress-Time", "Caller-Channel-Progress-Media-Time"} {
		if usec, ok := ev.GetInt(name); ok && usec > 0 && (first == 0 || usec < first) {
			first = usec
		}
	}
	if first == 0 {
		return time.Time{}
	}
	return time.UnixMicro(first).UTC()
}

func normalizeCustom(ev *esl.Event, out SwitchEvent) (SwitchEvent, bool) {
	switch ev.Subclass() {
	// expire is the same outcome as unregister and the more common one: a
	// phone says goodbye by sending REGISTER with Expires: 0, and a browser
	// tab that is killed says nothing at all — its registration simply lapses.
	case "sofia::register", "sofia::unregister", "sofia::expire":
		out.Kind = KindDeviceRegistered
		out.Registered = true
		if ev.Subclass() != "sofia::register" {
			out.Kind = KindDeviceUnregistered
			out.Registered = false
		}
		out.Extension = ev.GetFirst("username", "from-user")
		out.ChannelID = ""
		return out, true

	case "sofia::sip_user_state":
		out.Kind = KindDeviceState
		out.Extension = ev.GetFirst("user", "username", "from-user")
		// FreeSWITCH reports reachability from its OPTIONS ping.
		out.Registered = !strings.EqualFold(ev.Get("ping-status"), "DOWN")
		out.ChannelID = ""
		return out, true

	case "mod_audio_stream::connect":
		out.Kind = KindAudioStreamConnected
		return out, true

	case "mod_audio_stream::disconnect":
		out.Kind = KindAudioStreamDisconnected
		return out, true

	case "mod_audio_stream::error":
		out.Kind = KindAudioStreamError
		// The module puts its complaint in the body; the header carries only
		// which channel it was about (found live 2026-08-26). Headers first
		// because a future subclass may grow one, body as what the module
		// actually sends today.
		out.Cause = ev.GetFirst("Error", "error", "Reply-Text")
		if out.Cause == "" {
			out.Cause = strings.TrimSpace(ev.Body)
		}
		return out, true

	case "callcenter::info":
		return normalizeCallcenter(ev, out)
	}
	return SwitchEvent{}, false
}

// normalizeCallcenter maps mod_callcenter's CC-* headers. Its own vocabulary
// ("Available", "member-queue-start") stops here.
func normalizeCallcenter(ev *esl.Event, out SwitchEvent) (SwitchEvent, bool) {
	// A queue name carries no domain. The cut is for events and rows left from
	// before 2026-08-22, when we were the ones appending the switch domain —
	// mod_callcenter appends nothing of its own, it reports literally what it
	// was told. Reading a legacy name as the queue it always was is what lets
	// it be matched at all.
	out.Queue, _, _ = strings.Cut(ev.Get("CC-Queue"), "@")
	out.AgentName = ev.Get("CC-Agent")
	out.MemberChannelID = ev.Get("CC-Member-Session-UUID")
	out.QueueStayID = ev.Get("CC-Member-UUID")
	// The queue's own copy of who is waiting. It is the only account of the
	// caller a queue event carries: the channel-event caller profile is
	// absent here, and a member who has not been adopted as a call has no
	// other source of a number at all.
	out.ANI = ev.Get("CC-Member-CID-Number")
	if out.ChannelID == "" {
		out.ChannelID = out.MemberChannelID
	}
	out.JoinedAt = epochSeconds(ev.Get("CC-Member-Joined-Time"))

	switch ev.Get("CC-Action") {
	case "member-queue-start":
		out.Kind = KindQueueMemberJoined
	case "member-queue-resume":
		out.Kind = KindQueueMemberJoined
		out.IsResumed = true
		out.JoinedAt = out.OccurredAt
	case "member-queue-end":
		out.Kind = KindQueueMemberLeft
		out.Cause = ev.Get("CC-Cause")
		out.CancelReason = ev.Get("CC-Cancel-Reason")
		out.LeftAt = epochSeconds(ev.Get("CC-Member-Leaving-Time"))
	case "agent-offering":
		out.Kind = KindQueueAgentOffered
	case "bridge-agent-start":
		out.Kind = KindQueueBridgeStart
		out.AgentChannelID = ev.Get("CC-Agent-UUID")
	case "bridge-agent-end":
		out.Kind = KindQueueBridgeEnd
		out.AgentChannelID = ev.Get("CC-Agent-UUID")
	case "bridge-agent-fail":
		out.Kind = KindQueueBridgeFailed
		out.HangupCause = ev.Get("CC-Hangup-Cause")
	case "agent-state-change":
		out.Kind = KindQueueAgentState
	case "agent-status-change":
		out.Kind = KindQueueAgentStatus
	case "members-count":
		out.Kind = KindQueueMembersCount
	default:
		// agent-add, tier-update and similar administrative echoes of our own
		// commands carry no state we do not already know.
		return SwitchEvent{}, false
	}

	// A queue event about a waiting caller belongs to that caller's call, and
	// mod_callcenter does not always raise it on their channel: the bridge is
	// announced on the leg it dialled to reach the agent. Routing by whichever
	// channel the switch happened to use put the bridge time on the agent's
	// leg, where the caller's ledger never saw it, and queue_wait_sec fell
	// back to the moment the caller left the queue — counting the whole
	// conversation as time spent waiting.
	switch out.Kind {
	case KindQueueMemberJoined, KindQueueMemberLeft, KindQueueAgentOffered,
		KindQueueBridgeStart, KindQueueBridgeEnd, KindQueueBridgeFailed:
		if out.MemberChannelID != "" {
			out.ChannelID = out.MemberChannelID
		}
	}
	return out, true
}

func epochSeconds(v string) time.Time {
	if v == "" {
		return time.Time{}
	}
	sec, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.Unix(sec, 0).UTC()
}

// normalizeLog is the only place a forwarded switch log line becomes a domain
// event. It recognises exactly one line, the CRIT "No <media> RTP ports
// available!" of switch_core_media.c, which is all the switch says when a leg
// finds its range used up (no event is fired for it). Everything else maps to
// nothing.
func normalizeLog(ev *esl.Event) (SwitchEvent, bool) {
	const crit = 2
	if level, ok := ev.GetInt("Log-Level"); !ok || level > crit {
		return SwitchEvent{}, false
	}
	if path.Base(ev.Get("Log-File")) != "switch_core_media.c" {
		return SwitchEvent{}, false
	}
	// The body is the whole formatted line, not just the message (switch_log.c):
	// "2026-11-01 01:03:16.790420 97.83% [CRIT] switch_core_media.c:8191 No audio
	// RTP ports available!\n". The message is what the line ends with.
	rest, ok := strings.CutSuffix(strings.TrimSpace(ev.Body), " RTP ports available!")
	if !ok {
		return SwitchEvent{}, false
	}
	i := strings.LastIndex(rest, "No ")
	if i < 0 || (i > 0 && rest[i-1] != ' ') {
		return SwitchEvent{}, false
	}
	media := rest[i+len("No "):]
	if media != "audio" && media != "video" && media != "text" {
		return SwitchEvent{}, false
	}
	return SwitchEvent{
		Kind:       KindSwitchRTPPortsExhausted,
		OccurredAt: time.Now().UTC(),
		ChannelID:  ev.Get("User-Data"),
		Media:      media,
		Raw:        ev,
	}, true
}
