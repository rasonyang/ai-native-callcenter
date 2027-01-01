// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// QueueMember is one caller mod_callcenter is holding for a queue right now.
//
// Runtime state, like Tier: the switch owns who is queued and reports it, and
// there is no way to learn it from events alone once an event has been missed.
type QueueMember struct {
	Queue string
	// InstanceID is the cc-instance-id of the switch holding this member. A
	// call-centre database shared by several switches lists all of them.
	InstanceID string
	// QueueStayID is the one the queue events carry (SwitchEvent.QueueStayID).
	QueueStayID string
	// ChannelID is the caller's own channel — the switch's session_uuid, which
	// is what every leg raised on their behalf points back to and the only
	// identifier that survives the delivery.
	ChannelID string
	Number    string
	JoinedAt  time.Time
	// IsResumed says JoinedAt is when the caller got an old place back
	// (SwitchEvent.IsResumed).
	IsResumed bool
	// StartedAt is when the call itself began, which the switch reports
	// alongside the join. A call adopted after a restart needs its real start:
	// stamping it with the moment we noticed would make every recovered call's
	// duration begin at the recovery.
	StartedAt time.Time
	// State is the switch's word for what is happening to this member:
	// Waiting, Trying, Answered and so on. Kept verbatim; the decision about
	// which states count as waiting belongs to the reader.
	State string
}

// IsWaiting reports whether this member still counts as queued.
//
// Waiting and Trying both do: a caller an agent is being rung for has not
// reached anybody yet, and dropping them at the first offer would empty the
// list every time the queue tried somebody. Answered and the rest do not — the
// switch's own count agrees, and so does the live path, which drops a member
// on queue-bridge-start.
func (m QueueMember) IsWaiting() bool {
	switch strings.ToLower(m.State) {
	case "waiting", "trying":
		return true
	}
	return false
}

// IsAnswered reports whether the queue has handed this member to an agent. The
// switch lists them until that conversation is over.
func (m QueueMember) IsAnswered() bool { return strings.EqualFold(m.State, "answered") }

// ChannelVariable reads one variable off a live channel.
//
// Needed to adopt a call this process never saw start: the identity the
// dialplan minted for it lives on the channel and nowhere else, and recovering
// that identity rather than minting a new one is what keeps the recording, the
// transcript and the CDR talking about the same call.
//
// An unset variable is not an error — the switch answers with its own word for
// nothing, and so does this: the empty string. Anything unrecognised reads as
// empty too, so a misread degrades to "we could not adopt this call" rather
// than to a call adopted with a wrong identity.
func (a *Adapter) ChannelVariable(channelID, name string) (string, error) {
	out, err := a.api("uuid_getvar %s %s", channelID, name)
	if err != nil {
		return "", fmt.Errorf("read %s of %s: %w", name, channelID, err)
	}
	return parseChannelVariable(out), nil
}

// parseChannelVariable reads what uuid_getvar answers. The switch says _undef_
// for a variable that is not set and -ERR for a channel that is gone; neither
// is a value.
func parseChannelVariable(out string) string {
	out = strings.TrimSpace(out)
	if out == "" || out == "_undef_" || strings.HasPrefix(out, "-ERR") {
		return ""
	}
	return out
}

// QueueMembers asks the switch who is queued for one queue.
func (a *Adapter) QueueMembers(queue string) ([]QueueMember, error) {
	out, err := a.ListQueueMembers(queue)
	if err != nil {
		return nil, fmt.Errorf("list members of %s: %w", queue, err)
	}
	return parseQueueMembers(out), nil
}

// Column positions in mod_callcenter's member listing. Named rather than
// inlined because nine of the seventeen are read and the header is the only
// thing that says which.
const (
	memberColQueue       = 0
	memberColInstanceID  = 1
	memberColUUID        = 2
	memberColSessionUUID = 3
	memberColCIDNumber   = 4
	memberColSystemEpoch = 6
	memberColJoinedEpoch = 7
	memberColRejoined    = 8
	memberColState       = 15
	memberColCount       = 17
)

// parseQueueMembers reads mod_callcenter's pipe-separated listing, in the same
// spirit as parseTiers: the header line and the trailing +OK are not members,
// and a row that does not carry the full column count is skipped rather than
// guessed at. The caller's display name is printed as it is and may hold the
// separator, so the columns after it are counted from the end of the row.
//
// joined_epoch is the switch's own answer to "since when", and it is the whole
// point of reading this: restoring a caller with time.Now() would reset their
// wait to zero, so a call that had been queued for two minutes would report as
// new and the queue's service level would improve for having lost track of
// them. A member with no usable join time is dropped, because a waiting time
// invented here is worse. A resume leaves joined_epoch at the first join and
// sets rejoined_epoch, which is 0 until then.
func parseQueueMembers(out string) []QueueMember {
	members, _ := readQueueMembers(out)
	return members
}

// readQueueMembers is parseQueueMembers with the number of rows it skipped that
// may be somebody waiting, for a reader to whom that is not the same as nobody:
// a row too short to hold a state, and a waiting one that makes no member.
func readQueueMembers(out string) (members []QueueMember, unread int) {
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		// The whole start of the header: a queue may be called "queue".
		if line == "" || strings.HasPrefix(line, "+OK") || strings.HasPrefix(line, "queue|instance_id|") {
			continue
		}
		parts := strings.Split(line, "|")
		if len(parts) < memberColCount {
			unread++
			continue
		}
		// Indexed like parts, and right for every column after the name.
		fromEnd := parts[len(parts)-memberColCount:]
		state := strings.TrimSpace(fromEnd[memberColState])
		joined, err := strconv.ParseInt(fromEnd[memberColJoinedEpoch], 10, 64)
		channelID := strings.TrimSpace(parts[memberColSessionUUID])
		if err != nil || joined <= 0 || channelID == "" {
			// The switch empties the channel of a caller who gave up, so
			// only a row that says it is waiting counts.
			if (QueueMember{State: state}).IsWaiting() {
				unread++
			}
			continue
		}
		member := QueueMember{
			Queue:       parts[memberColQueue],
			InstanceID:  strings.TrimSpace(parts[memberColInstanceID]),
			QueueStayID: strings.TrimSpace(parts[memberColUUID]),
			ChannelID:   channelID,
			Number:      strings.TrimSpace(parts[memberColCIDNumber]),
			JoinedAt:    time.Unix(joined, 0).UTC(),
			State:       state,
		}
		if rejoined, err := strconv.ParseInt(fromEnd[memberColRejoined], 10, 64); err == nil && rejoined > 0 {
			member.JoinedAt, member.IsResumed = time.Unix(rejoined, 0).UTC(), true
		}
		// The call's own start, where the switch reports one. Unlike the join
		// time this is not worth dropping a member over: a caller in a queue
		// is worth knowing about even if their call has to be dated from the
		// moment they joined it.
		if started, err := strconv.ParseInt(fromEnd[memberColSystemEpoch], 10, 64); err == nil && started > 0 {
			member.StartedAt = time.Unix(started, 0).UTC()
		}
		members = append(members, member)
	}
	return members, unread
}
