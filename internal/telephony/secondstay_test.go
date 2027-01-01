// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
)

// secondQueue is a queue beside "support".
var secondQueue = QueueSummary{ID: uuid.Must(uuid.NewV7()), Name: "billing"}

type supportAndSecondQueue struct{ supportQueue }

func (q supportAndSecondQueue) QueueByName(ctx context.Context, name string) (QueueSummary, bool) {
	if name == secondQueue.Name {
		return secondQueue, true
	}
	return q.supportQueue.QueueByName(ctx, name)
}

// Queues are the queues ReconcileWaiting reads the members of.
func (q supportAndSecondQueue) Queues(ctx context.Context) ([]QueueSummary, error) {
	support, _ := q.QueueByName(ctx, "support")
	return []QueueSummary{support, secondQueue}, nil
}

// requeued is a call whose caller joins a queue more than once. Its member rows
// are what the switch lists, whatever the application has heard.
type requeued struct {
	*placedCall
	rows    []string
	listErr error
	journey *journeyLedger
}

// newRequeued is the caller answered at 0 s and in the queue from 10 s, as "s1".
func newRequeued(t *testing.T) *requeued {
	t.Helper()
	r := &requeued{placedCall: newPlacedCall(t, false)}
	r.leg(r.trunk, "trunk", map[string]string{"variable_aicc_call_id": r.callID.String(),
		"Caller-Caller-ID-Number": outsideNumber, "Caller-Context": "public"})
	r.leg(r.phone, "phone", agentLegOf(r.trunk, "support"))
	r.inbound[r.trunk] = true
	r.members = func(queue string) (string, error) {
		if r.listErr != nil {
			return "", r.listErr
		}
		out := []string{memberHeader}
		for _, row := range r.rows {
			if strings.HasPrefix(row, queue+"|") {
				out = append(out, row)
			}
		}
		return strings.Join(append(out, "+OK"), "\n"), nil
	}
	r.journey = r.keepJourney()
	r.c.AttachQueues(supportAndSecondQueue{})
	r.create(0, r.trunk, nil)
	r.answer(0, r.trunk)
	r.join(10, "s1", "support")
	return r
}

func agentLegOf(caller, queue string) map[string]string {
	return map[string]string{"variable_dialed_user": agentExtension, "variable_cc_member_session_uuid": caller,
		"variable_cc_queue": queue, "variable_cc_agent": "agent-a"}
}

func (r *requeued) queueEvent(sec int, ev SwitchEvent) {
	ev.OccurredAt, ev.ChannelID, ev.MemberChannelID = at(sec), r.trunk, r.trunk
	r.c.Handle(r.t.Context(), ev)
	r.note(sec)
}

func (r *requeued) join(sec int, stayID, queue string) {
	r.queueEvent(sec, SwitchEvent{Kind: KindQueueMemberJoined, Queue: queue, QueueStayID: stayID})
}

// resume is the caller getting their old place back, 49 ms into the second.
func (r *requeued) resume(sec int, stayID, queue string) {
	when := at(sec).Add(49 * time.Millisecond)
	r.c.Handle(r.t.Context(), SwitchEvent{Kind: KindQueueMemberJoined, Queue: queue, QueueStayID: stayID,
		IsResumed: true, JoinedAt: when, OccurredAt: when, ChannelID: r.trunk, MemberChannelID: r.trunk})
	r.note(sec)
}

func (r *requeued) bridged(sec, joined int, stayID, queue, agentLeg string) {
	r.queueEvent(sec, SwitchEvent{Kind: KindQueueBridgeStart, Queue: queue, QueueStayID: stayID,
		JoinedAt: at(joined), AgentChannelID: agentLeg})
}

func (r *requeued) left(sec, joined int, stayID, queue, cause, reason string) {
	r.queueEvent(sec, SwitchEvent{Kind: KindQueueMemberLeft, Queue: queue, QueueStayID: stayID,
		JoinedAt: at(joined), LeftAt: at(sec), Cause: cause, CancelReason: reason})
}

// timeOut is the first stay over at 40 s.
func (r *requeued) timeOut() { r.left(40, 10, "s1", "support", "Cancel", "TIMEOUT") }

// answeredFirst is the first stay answered at 20 s by another agent, whose leg
// goes at 58 s with the transfer.
func (r *requeued) answeredFirst() {
	first := uuid.NewString()
	r.leg(first, "first agent", agentLegOf(r.trunk, "support"))
	r.create(15, first, nil)
	r.answer(20, first)
	r.bridged(20, 10, "s1", "support", first)
	r.bridge(20, 20, r.trunk, first)
	r.unbridge(58, r.trunk, first)
	r.hangup(58, first, normal)
}

// lists puts a member on the switch's listing.
func (r *requeued) lists(stayID, queue string, joined, bridged int, state string) {
	r.listsResumed(stayID, queue, joined, 0, bridged, state)
}

// listsResumed is lists for a member who got their old place back at resumed:
// joined stays the first join. A time of 0 is one the switch has not set.
func (r *requeued) listsResumed(stayID, queue string, joined, resumed, bridged int, state string) {
	epoch := func(sec int) int64 {
		if sec == 0 {
			return 0
		}
		return at(sec).Unix()
	}
	r.rows = append(r.rows, fmt.Sprintf("%s|single_box|%s|%s|%s|n|%d|%d|%d|%d|0|0|0|agent-a|single_box|%s|50",
		queue, stayID, r.trunk, outsideNumber, at(0).Unix(), at(joined).Unix(), epoch(resumed), epoch(bridged), state))
}

// answeredUnheard is the caller bridged to the phone at 70 s, known to the switch
// alone.
func (r *requeued) answeredUnheard() {
	r.created[r.phone], r.answered[r.phone] = 65, 70
	r.bridgeUnheard(70, r.trunk, r.phone)
}

// secondMissed is the second stay, joined at 60 s and bridged at 70 s, missed.
func (r *requeued) secondMissed(queue string) {
	r.leg(r.phone, "phone", agentLegOf(r.trunk, queue))
	r.lists("s2", queue, 60, 70, "Answered")
	r.answeredUnheard()
}

func (r *requeued) reconnect(sec int) { r.adopt(sec, r.trunk, r.phone) }

// over is the call's end at 250 s, that of the last stay first.
func (r *requeued) over(joined int, stayID, queue string) {
	r.left(250, joined, stayID, queue, "Terminated", "")
	r.end(250, r.trunk, normal, normal)
}

// wantNobodyWaiting checks the waiting line every screen reads.
func (r *requeued) wantNobodyWaiting(when string) {
	r.t.Helper()
	for _, w := range r.c.AllWaitingCalls() {
		r.t.Errorf("%s the caller is waiting in %s since %d s, stay %q", when, w.QueueName,
			int(w.JoinedAt.Sub(base).Seconds()), w.stayID)
	}
}

// wantJoinedRows checks how many JOINED rows the journey has.
func (r *requeued) wantJoinedRows(want int) {
	r.t.Helper()
	rows := r.journey.written()
	got := 0
	for _, row := range rows {
		if strings.HasPrefix(row, "JOINED") {
			got++
		}
	}
	if got != want {
		r.t.Errorf("%d JOINED rows, want %d: %q", got, want, rows)
	}
}

// stays is every stay of the finished call.
func (r *requeued) stays() []string {
	r.t.Helper()
	waitFor(r.t, func() bool { return len(r.finished.all()) == 1 })
	sec := func(at time.Time) string {
		if at.IsZero() {
			return "-"
		}
		return fmt.Sprint(int(at.Sub(base).Seconds()))
	}
	var out []string
	for _, s := range r.finished.all()[0].QueueStays {
		out = append(out, fmt.Sprintf("%s join %s bridge %s left %s cause %s/%s wait %d", s.Name, sec(s.JoinedAt),
			sec(s.BridgedAt), sec(s.LeftAt), s.Cause, s.CancelReason, stayWaitSec(s)))
	}
	return out
}

// The link to the switch was down as a caller joined a queue again, as an agent
// answered, or both. The bridge belongs to the stay whose wait it ended, and a
// stay that was over before it keeps what it had (#1229).
func TestABridgeFoundOnAReconnectIsOnTheStayItEnded(t *testing.T) {
	t.Parallel()
	const (
		timedOut  = "support join 10 bridge - left 40 cause Cancel/TIMEOUT wait 30"
		answered  = "support join 10 bridge 20 left 59 cause Terminated/ wait 10"
		second    = "support join 60 bridge 70 left 250 cause Terminated/ wait 10"
		noBridge  = "support join 60 bridge - left 250 cause Terminated/ wait 190"
		bridged10 = "BRIDGED 10000"
	)
	for _, tc := range []struct {
		name  string
		call  func(r *requeued)
		stays []string
		// The BRIDGED rows of the journey.
		rows []string
	}{
		{"back from the overflow", func(r *requeued) {
			r.timeOut()
			r.secondMissed("support")
			r.reconnect(80)
			r.over(60, "s2", "support")
		}, []string{timedOut, second}, []string{bridged10}},
		{"transferred back", func(r *requeued) {
			r.answeredFirst()
			r.left(59, 10, "s1", "support", "Terminated", "")
			r.secondMissed("support")
			r.reconnect(80)
			r.over(60, "s2", "support")
		}, []string{answered, second}, []string{bridged10, bridged10}},
		{"transferred back, the first stay's end missed and the stay still listed", func(r *requeued) {
			r.answeredFirst()
			r.secondMissed("support")
			r.lists("s1", "support", 10, 20, "Answered")
			r.reconnect(80)
			r.over(60, "s2", "support")
		}, []string{"support join 10 bridge 20 left - cause / wait 10", second}, []string{bridged10, bridged10}},
		{"the first stay's end missed as well", func(r *requeued) {
			r.secondMissed("support")
			r.reconnect(80)
			r.wantNobodyWaiting("after the reconnect")
			r.over(60, "s2", "support")
		}, []string{"support join 10 bridge - left - cause / wait 0", second}, []string{bridged10}},
		{"two reconnects, and the announcement after them", func(r *requeued) {
			r.timeOut()
			r.secondMissed("support")
			r.reconnect(80)
			r.wantSilence("the second reconnect", func() { r.reconnect(90) })
			r.wantSilence("the announcement", func() { r.bridged(70, 60, "s2", "support", r.phone) })
			r.over(60, "s2", "support")
		}, []string{timedOut, second}, []string{bridged10}},
		{"the join and the announcement after the reconnect", func(r *requeued) {
			r.answeredFirst()
			r.left(59, 10, "s1", "support", "Terminated", "")
			r.secondMissed("support")
			r.reconnect(80)
			r.join(60, "s2", "support")
			r.wantNobodyWaiting("after the late join")
			r.bridged(70, 60, "s2", "support", r.phone)
			r.wantNobodyWaiting("after the late announcement")
			r.over(60, "s2", "support")
			r.wantJoinedRows(2) // the late join's as well
		}, []string{answered, second}, []string{bridged10, bridged10}},
		{"the second join heard", func(r *requeued) {
			r.timeOut()
			r.join(60, "s2", "support")
			r.secondMissed("support")
			r.reconnect(80)
			r.over(60, "s2", "support")
		}, []string{timedOut, second}, []string{bridged10}},
		{"the second join heard, the listing unreadable", func(r *requeued) {
			r.timeOut()
			r.join(60, "s2", "support")
			r.secondMissed("support")
			r.listErr = errors.New("no reply")
			r.reconnect(80)
			r.over(60, "s2", "support")
		}, []string{timedOut, second}, []string{bridged10}},
		// The bridge itself names the stay and its join.
		{"the bridge heard after the reconnect", func(r *requeued) {
			r.timeOut()
			r.lists("s2", "support", 60, 0, "Trying")
			r.adopt(65, r.trunk)
			r.create(65, r.phone, nil)
			r.answer(70, r.phone)
			r.bridged(70, 60, "s2", "support", r.phone)
			r.bridge(70, 70, r.trunk, r.phone)
			r.over(60, "s2", "support")
		}, []string{timedOut, second}, []string{bridged10}},
		{"the second join in another queue", func(r *requeued) {
			r.timeOut()
			r.secondMissed("billing")
			r.reconnect(80)
			r.over(60, "s2", "billing")
		}, []string{timedOut, strings.Replace(second, "support", "billing", 1)}, []string{bridged10}},
		// The stay in the middle was over before the reconnect and nothing says it
		// happened, until its own end is delivered.
		{"three stays, the last two missed", func(r *requeued) {
			r.timeOut()
			r.lists("s3", "support", 60, 70, "Answered")
			r.answeredUnheard()
			r.reconnect(80)
			r.over(60, "s3", "support")
		}, []string{timedOut, second}, []string{bridged10}},
		{"three stays, the one in the middle still listed and its end late", func(r *requeued) {
			r.timeOut()
			r.lists("s2", "support", 45, 50, "Answered")
			r.lists("s3", "support", 60, 70, "Answered")
			r.answeredUnheard()
			r.reconnect(80)
			r.left(81, 45, "s2", "support", "Terminated", "")
			r.over(60, "s3", "support")
		}, []string{timedOut, "support join 45 bridge - left 81 cause Terminated/ wait 36", second}, []string{bridged10}},
		{"the listing unreadable", func(r *requeued) {
			r.timeOut()
			r.secondMissed("support")
			r.listErr = errors.New("no reply")
			r.reconnect(80)
			r.over(60, "s2", "support")
		}, []string{timedOut, noBridge}, nil},
		{"the member no longer listed", func(r *requeued) {
			r.timeOut()
			r.secondMissed("support")
			r.rows = nil
			r.reconnect(80)
			r.over(60, "s2", "support")
		}, []string{timedOut, noBridge}, nil},
		{"the call over as the switch is read", func(r *requeued) {
			r.timeOut()
			r.secondMissed("support")
			r.whileAdopting = func() { r.hangup(75, r.trunk, normal) }
			r.reconnect(80)
		}, []string{timedOut}, nil},
		{"the call and its stay over as the switch is read", func(r *requeued) {
			r.timeOut()
			r.secondMissed("support")
			r.whileAdopting = func() {
				r.left(75, 60, "s2", "support", "Terminated", "")
				r.hangup(75, r.trunk, normal)
			}
			r.reconnect(80)
		}, []string{timedOut, "support join 60 bridge - left 75 cause Terminated/ wait 15"}, nil},
		{"the call over before the reconnect", func(r *requeued) {
			r.timeOut()
			time.Sleep(time.Second) // a leg learned of as the listing is made is left alone
			r.adopt(300)
			r.waits.end()
		}, []string{timedOut}, nil},
		{"one stay", func(r *requeued) {
			r.lists("s1", "support", 10, 70, "Answered")
			r.answeredUnheard()
			r.reconnect(80)
			r.reconnect(90)
			r.over(10, "s1", "support")
		}, []string{"support join 10 bridge 70 left 250 cause Terminated/ wait 60"}, []string{"BRIDGED 60000"}},
		// The switch resumes an abandoned wait under the same member id.
		{"one stay, abandoned and resumed", func(r *requeued) {
			r.timeOut()
			r.listsResumed("s1", "support", 10, 60, 70, "Answered")
			r.answeredUnheard()
			r.reconnect(80)
			r.over(10, "s1", "support")
		}, []string{timedOut, second}, []string{bridged10}},
		{"abandoned and resumed, the resume heard", func(r *requeued) {
			r.timeOut()
			r.resume(60, "s1", "support")
			r.listsResumed("s1", "support", 10, 60, 70, "Answered")
			r.answeredUnheard()
			r.reconnect(80)
			r.over(10, "s1", "support")
		}, []string{timedOut, strings.Replace(second, "wait 10", "wait 9", 1)}, []string{"BRIDGED 9951"}},
		{"abandoned and resumed, the resume and the announcement after the reconnect", func(r *requeued) {
			r.timeOut()
			r.listsResumed("s1", "support", 10, 60, 70, "Answered")
			r.answeredUnheard()
			r.reconnect(80)
			r.resume(60, "s1", "support")
			r.wantNobodyWaiting("after the late resume")
			r.bridged(70, 10, "s1", "support", r.phone)
			r.over(10, "s1", "support")
			r.wantJoinedRows(2) // the late resume's as well
		}, []string{timedOut, second}, []string{bridged10}},
		{"the link up, the first stay's end missed as well", func(r *requeued) {
			r.create(65, r.phone, nil)
			r.secondMissed("support")
			r.checkAgent(80, testAgentID, nil, r.trunk, r.phone)
			r.wantNobodyWaiting("after the check")
			r.over(60, "s2", "support")
		}, []string{"support join 10 bridge - left - cause / wait 0", second}, []string{bridged10}},
		{"the link up, and the check of the agent's legs", func(r *requeued) {
			r.timeOut()
			r.create(65, r.phone, nil)
			r.secondMissed("support")
			r.checkAgent(80, testAgentID, nil, r.trunk, r.phone)
			r.checkAgent(81, testAgentID, nil, r.trunk, r.phone)
			r.over(60, "s2", "support")
		}, []string{timedOut, second}, []string{bridged10}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				r := newRequeued(t)
				tc.call(r)
				if got := r.stays(); !slices.Equal(got, tc.stays) {
					t.Errorf("stays\n got %s\nwant %s", strings.Join(got, "\n     "), strings.Join(tc.stays, "\n     "))
				}
				rows := slices.DeleteFunc(r.journey.written(), func(row string) bool { return !strings.HasPrefix(row, "BRIDGED") })
				if !slices.Equal(rows, tc.rows) {
					t.Errorf("rows %q, want %q", rows, tc.rows)
				}
			})
		})
	}
}

// The stay the reconnect opens is in its queue, as one whose join was heard, and
// the caller is not shown waiting there.
func TestAStayOpenedByItsBridgeKnowsItsQueue(t *testing.T) {
	t.Parallel()
	r := newRequeued(t)
	r.timeOut()
	r.secondMissed("billing")
	r.reconnect(80)
	snap := snapshotOf(t, r.registry, r.callID)
	if snap.QueueID == nil || *snap.QueueID != secondQueue.ID {
		t.Errorf("queueId = %v, want %s", snap.QueueID, secondQueue.ID)
	}
	if !slices.Contains(snap.Involved.QueueIDs, secondQueue.ID) {
		t.Error("the queue's supervisors are not involved")
	}
	if waiting := r.c.AllWaitingCalls(); len(waiting) != 0 {
		t.Errorf("waiting: %+v", waiting)
	}
}

// A bridge the queue announced can still fail, and the switch then lists the
// caller as waiting again under the same member id. The listing puts them back on
// the waiting line, although their stay has a bridge (#1229).
func TestACallerWhoseBridgeFailedIsBackOnTheWaitingLine(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"Waiting", "Trying"} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				r := newRequeued(t)
				r.create(12, r.phone, nil)
				r.bridged(15, 10, "s1", "support", r.phone)
				r.hangup(16, r.phone, normal)
				r.wantNobodyWaiting("after the announcement")
				r.lists("s1", "support", 10, 0, state)
				r.adopt(80, r.trunk)
				r.c.ReconcileWaiting(t.Context())
				waiting := r.c.AllWaitingCalls()
				if len(waiting) != 1 || waiting[0].stayID != "s1" || waiting[0].QueueName != "support" {
					t.Errorf("waiting: %+v, want the caller in support, stay s1", waiting)
				}
			})
		})
	}
}

// The announced bridge failed, the wait timed out and the caller got their old
// place back. The stay with the bridge has the same member id, but the resume is
// not its late join: it begins a new wait (#1198).
func TestACallerWhoResumesAfterAFailedBridgeIsOnTheWaitingLine(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r := newRequeued(t)
		r.create(15, r.phone, nil)
		r.bridged(20, 10, "s1", "support", r.phone)
		r.hangup(21, r.phone, normal)
		r.timeOut()
		r.wantNobodyWaiting("after the timeout")
		r.resume(60, "s1", "support")
		waiting := r.c.AllWaitingCalls()
		if len(waiting) != 1 || waiting[0].stayID != "s1" || waiting[0].QueueName != "support" ||
			waiting[0].JoinedAt.Unix() != at(60).Unix() {
			t.Errorf("waiting: %+v, want the caller in support since the resume, stay s1", waiting)
		}
		r.wantJoinedRows(2)
	})
}

// The resume and the bridge after it were both missed. The listing has the first
// join and the resume of the one member id, and the bridge ended the wait that
// began with the resume: the stay that timed out keeps its own times (#1198).
func TestABridgeMissedWithItsResumeIsOnTheResumedStay(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r := newRequeued(t)
		r.timeOut()
		r.listsResumed("s1", "support", 10, 60, 70, "Answered")
		r.answeredUnheard()
		r.reconnect(80)
		r.c.ReconcileWaiting(t.Context())
		r.wantNobodyWaiting("after the reconnect")
		r.over(10, "s1", "support")
		want := []string{
			"support join 10 bridge - left 40 cause Cancel/TIMEOUT wait 30",
			"support join 60 bridge 70 left 250 cause Terminated/ wait 10",
		}
		if got := r.stays(); !slices.Equal(got, want) {
			t.Errorf("stays\n got %s\nwant %s", strings.Join(got, "\n     "), strings.Join(want, "\n     "))
		}
	})
}

// The member list is read on a reconnect before the events the switch had queued
// are handled, or after a bridge whose resume was missed. An event from before
// the resume is then of the passage it happened in, and the bridge after it is of
// the resumed one (#1235).
func TestEventsAroundAResumeAreOnTheStayTheyHappenedIn(t *testing.T) {
	t.Parallel()
	const (
		timedOut = "support join 10 bridge - left 40 cause Cancel/TIMEOUT wait 30"
		resumed  = "support join 60 bridge 70 left 250 cause Terminated/ wait 10"
	)
	// read is the member list read with the caller waiting since resumed.
	read := func(r *requeued, resumed int) {
		r.listsResumed("s1", "support", 10, resumed, 0, "Waiting")
		r.adopt(resumed+5, r.trunk)
		r.c.ReconcileWaiting(r.t.Context())
		r.wantWaitingSince("after the member list", resumed)
	}
	// answered is the bridge at sec, heard, and the end at 250 s. Both have the
	// time of the first join.
	answered := func(r *requeued, sec int) {
		r.bridged(sec, 10, "s1", "support", r.phone)
		r.wantNobodyWaiting("after the bridge")
		r.over(10, "s1", "support")
	}
	for _, tc := range []struct {
		name  string
		call  func(r *requeued)
		stays []string
		// The rows of the journey but for the joins, sorted.
		rows []string
	}{
		{"the timeout and the resume after the member list", func(r *requeued) {
			read(r, 60)
			r.timeOut()
			r.wantWaitingSince("after the late timeout", 60)
			r.resume(60, "s1", "support")
			r.wantWaitingSince("after the late resume", 60)
			answered(r, 70)
			r.wantJoinedRows(2)
		}, []string{timedOut, resumed}, []string{"ABANDONED 30000", "BRIDGED 10000", "LEFT 190000"}},
		{"the resume alone after the member list", func(r *requeued) {
			r.timeOut()
			read(r, 60)
			r.resume(60, "s1", "support")
			r.wantWaitingSince("after the late resume", 60)
			answered(r, 70)
		}, []string{timedOut, resumed}, []string{"ABANDONED 30000", "BRIDGED 10000", "LEFT 190000"}},
		{"the timeout in the second of the resume", func(r *requeued) {
			read(r, 60)
			r.left(60, 10, "s1", "support", "Cancel", "TIMEOUT")
			r.wantWaitingSince("after the late timeout", 60)
			r.resume(60, "s1", "support")
			answered(r, 70)
		}, []string{"support join 10 bridge - left 60 cause Cancel/TIMEOUT wait 50", resumed},
			[]string{"ABANDONED 50000", "BRIDGED 10000", "LEFT 190000"}},
		{"the resumed stay over in the second of the resume", func(r *requeued) {
			read(r, 60)
			r.timeOut()
			r.resume(60, "s1", "support")
			r.left(60, 60, "s1", "support", "Cancel", "BREAK_OUT")
			r.wantNobodyWaiting("after the end")
			r.end(61, r.trunk, normal, normal)
		}, []string{timedOut, "support join 60 bridge - left 60 cause Cancel/BREAK_OUT wait 0"},
			[]string{"ABANDONED 0", "ABANDONED 30000"}},
		{"the first wait given up within a second of its join", func(r *requeued) {
			read(r, 11)
			r.left(10, 10, "s1", "support", "Cancel", "TIMEOUT")
			r.wantWaitingSince("after the late timeout", 11)
			r.resume(11, "s1", "support")
			answered(r, 70)
		}, []string{"support join 10 bridge - left 10 cause Cancel/TIMEOUT wait 0",
			"support join 11 bridge 70 left 250 cause Terminated/ wait 59"},
			[]string{"ABANDONED 0", "BRIDGED 59000", "LEFT 239000"}},
		{"the resumed stay over in the second of the resume, joined at 57", func(r *requeued) {
			r.timeOut()
			r.resume(60, "s1", "support")
			r.left(60, 57, "s1", "support", "Cancel", "BREAK_OUT")
			r.wantNobodyWaiting("after the end")
			r.end(90, r.trunk, normal, normal)
		}, []string{timedOut, "support join 60 bridge - left 60 cause Cancel/BREAK_OUT wait 0"},
			[]string{"ABANDONED 0", "ABANDONED 30000"}},
		{"the resumed stay over in the second of the resume, joined at 58", func(r *requeued) {
			r.timeOut()
			r.resume(60, "s1", "support")
			r.left(60, 58, "s1", "support", "Cancel", "BREAK_OUT")
			r.wantNobodyWaiting("after the end")
			r.end(90, r.trunk, normal, normal)
		}, []string{timedOut, "support join 60 bridge - left 60 cause Cancel/BREAK_OUT wait 0"},
			[]string{"ABANDONED 0", "ABANDONED 30000"}},
		{"the resumed stay over in the second of the resume, joined at 59", func(r *requeued) {
			r.timeOut()
			r.resume(60, "s1", "support")
			r.left(60, 59, "s1", "support", "Cancel", "BREAK_OUT")
			r.wantNobodyWaiting("after the end")
			r.end(90, r.trunk, normal, normal)
		}, []string{timedOut, "support join 60 bridge - left 60 cause Cancel/BREAK_OUT wait 0"},
			[]string{"ABANDONED 0", "ABANDONED 30000"}},
		{"the resumed stay over in the second of the resume, joined at 60", func(r *requeued) {
			r.timeOut()
			r.resume(60, "s1", "support")
			r.left(60, 60, "s1", "support", "Cancel", "BREAK_OUT")
			r.wantNobodyWaiting("after the end")
			r.end(90, r.trunk, normal, normal)
		}, []string{timedOut, "support join 60 bridge - left 60 cause Cancel/BREAK_OUT wait 0"},
			[]string{"ABANDONED 0", "ABANDONED 30000"}},
		{"the first end never heard, the resumed stay over in the second of the resume", func(r *requeued) {
			r.resume(60, "s1", "support")
			r.left(60, 60, "s1", "support", "Cancel", "BREAK_OUT")
			r.wantNobodyWaiting("after the end")
			r.end(90, r.trunk, normal, normal)
		}, []string{"support join 10 bridge - left - cause / wait 0",
			"support join 60 bridge - left 60 cause Cancel/BREAK_OUT wait 0"},
			[]string{"ABANDONED 0"}},
		{"resumed twice, the end of the second passage late", func(r *requeued) {
			r.timeOut()
			r.resume(60, "s1", "support")
			read(r, 120)
			r.left(90, 60, "s1", "support", "Cancel", "TIMEOUT")
			r.wantWaitingSince("after the late timeout", 120)
			r.resume(120, "s1", "support")
			answered(r, 130)
		}, []string{timedOut, "support join 60 bridge - left 90 cause Cancel/TIMEOUT wait 29",
			"support join 120 bridge 130 left 250 cause Terminated/ wait 10"},
			[]string{"ABANDONED 29951", "ABANDONED 30000", "BRIDGED 10000", "LEFT 130000"}},
		{"resumed twice, everything after the first join late", func(r *requeued) {
			read(r, 120)
			r.timeOut()
			r.resume(60, "s1", "support")
			r.wantWaitingSince("after the late first resume", 120)
			r.left(90, 60, "s1", "support", "Cancel", "TIMEOUT")
			r.resume(120, "s1", "support")
			r.wantWaitingSince("after the late second resume", 120)
			answered(r, 130)
			r.wantJoinedRows(3)
		}, []string{timedOut, "support join 60 bridge - left 90 cause Cancel/TIMEOUT wait 29",
			"support join 120 bridge 130 left 250 cause Terminated/ wait 10"},
			[]string{"ABANDONED 29951", "ABANDONED 30000", "BRIDGED 10000", "LEFT 130000"}},
		// The row of the bridge is written at once, with the wait the bridge carried:
		// that from the first join. The member list moves the stay's bridge alone.
		{"the bridge heard, its resume missed", func(r *requeued) {
			r.timeOut()
			r.bridged(70, 10, "s1", "support", r.phone)
			if rows := r.journey.written(); !slices.Contains(rows, "BRIDGED 60000") {
				r.t.Errorf("rows during the conversation %q, want the bridge's", rows)
			}
			r.listsResumed("s1", "support", 10, 60, 70, "Answered")
			r.adopt(80, r.trunk)
			r.c.ReconcileWaiting(r.t.Context())
			r.c.ReconcileWaiting(r.t.Context())
			r.wantNobodyWaiting("after the member list")
			r.over(10, "s1", "support")
		}, []string{timedOut, resumed}, []string{"ABANDONED 30000", "BRIDGED 60000", "LEFT 190000"}},
		// Nothing tells the time of the resume.
		{"the bridge heard, its resume missed and never listed", func(r *requeued) {
			r.timeOut()
			r.bridged(70, 10, "s1", "support", r.phone)
			r.over(10, "s1", "support")
		}, []string{"support join 10 bridge 70 left 250 cause Terminated/ wait 60"},
			[]string{"ABANDONED 30000", "BRIDGED 60000", "LEFT 240000"}},
		{"resumed twice, the bridge heard and the second resume missed", func(r *requeued) {
			r.timeOut()
			r.resume(60, "s1", "support")
			r.left(90, 60, "s1", "support", "Cancel", "TIMEOUT")
			r.bridged(130, 10, "s1", "support", r.phone)
			r.listsResumed("s1", "support", 10, 120, 130, "Answered")
			r.adopt(140, r.trunk)
			r.c.ReconcileWaiting(r.t.Context())
			r.over(10, "s1", "support")
		}, []string{timedOut, "support join 60 bridge - left 90 cause Cancel/TIMEOUT wait 29",
			"support join 120 bridge 130 left 250 cause Terminated/ wait 10"},
			[]string{"ABANDONED 29951", "ABANDONED 30000", "BRIDGED 120000", "LEFT 130000"}},
		{"resumed twice, the second passage ends in the second of the second resume", func(r *requeued) {
			r.timeOut()
			r.resume(60, "s1", "support")
			read(r, 120)
			r.left(120, 60, "s1", "support", "Cancel", "TIMEOUT")
			r.wantWaitingSince("after the late timeout", 120)
			r.resume(120, "s1", "support")
			answered(r, 130)
		}, []string{timedOut, "support join 60 bridge - left 120 cause Cancel/TIMEOUT wait 59",
			"support join 120 bridge 130 left 250 cause Terminated/ wait 10"},
			[]string{"ABANDONED 30000", "ABANDONED 59951", "BRIDGED 10000", "LEFT 130000"}},
		{"the first join one second before the resume, its end in the second of the resume", func(r *requeued) {
			read(r, 11)
			r.left(11, 10, "s1", "support", "Cancel", "TIMEOUT")
			r.wantWaitingSince("after the late timeout", 11)
			r.resume(11, "s1", "support")
			answered(r, 70)
		}, []string{"support join 10 bridge - left 11 cause Cancel/TIMEOUT wait 1",
			"support join 11 bridge 70 left 250 cause Terminated/ wait 59"},
			[]string{"ABANDONED 1000", "BRIDGED 59000", "LEFT 239000"}},
		// The end of the second passage has taken the time of its resume with it, and
		// no member list tells of another.
		{"resumed and timed out again, the bridge after it", func(r *requeued) {
			r.timeOut()
			r.resume(60, "s1", "support")
			r.left(90, 60, "s1", "support", "Cancel", "TIMEOUT")
			r.bridged(130, 10, "s1", "support", r.phone)
			r.over(10, "s1", "support")
		}, []string{timedOut, "support join 60 bridge 130 left 250 cause Terminated/ wait 69"},
			[]string{"ABANDONED 29951", "ABANDONED 30000", "BRIDGED 120000", "LEFT 240000"}},
		// The controls: nothing changes.
		{"joined again under a new member id", func(r *requeued) {
			r.timeOut()
			r.join(60, "s2", "support")
			r.lists("s2", "support", 60, 0, "Waiting")
			r.adopt(65, r.trunk)
			r.c.ReconcileWaiting(r.t.Context())
			r.wantWaitingSince("after the member list", 60)
			r.bridged(70, 60, "s2", "support", r.phone)
			r.over(60, "s2", "support")
		}, []string{timedOut, resumed}, []string{"ABANDONED 30000", "BRIDGED 10000", "LEFT 190000"}},
		{"everything heard in order", func(r *requeued) {
			r.timeOut()
			r.resume(60, "s1", "support")
			read(r, 60)
			answered(r, 70)
		}, []string{timedOut, strings.Replace(resumed, "wait 10", "wait 9", 1)},
			[]string{"ABANDONED 30000", "BRIDGED 9951", "LEFT 189951"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				r := newRequeued(t)
				tc.call(r)
				if got := r.stays(); !slices.Equal(got, tc.stays) {
					t.Errorf("stays\n got %s\nwant %s", strings.Join(got, "\n     "), strings.Join(tc.stays, "\n     "))
				}
				rows := slices.DeleteFunc(r.journey.written(), func(row string) bool { return strings.HasPrefix(row, "JOINED") })
				slices.Sort(rows)
				if !slices.Equal(rows, tc.rows) {
					t.Errorf("rows %q, want %q", rows, tc.rows)
				}
			})
		})
	}
}

// bridgeBeingHandled is the queues of a caller whose bridge is being handled: it
// calls during once, after the bridge is placed and before the call has it.
type bridgeBeingHandled struct {
	supportAndSecondQueue
	during func()
}

func (q *bridgeBeingHandled) QueueByName(ctx context.Context, name string) (QueueSummary, bool) {
	if during := q.during; during != nil {
		q.during = nil
		during()
	}
	return q.supportAndSecondQueue.QueueByName(ctx, name)
}

// The member list is handled while the bridge whose resume was missed is. The
// bridge is on its stay before the list looks for it, so it is moved (#1235).
func TestABridgeHandledAlongWithTheMemberListIsOnTheResumedStay(t *testing.T) {
	t.Parallel()
	r := newRequeued(t)
	r.timeOut()
	r.adopt(65, r.trunk)
	r.listsResumed("s1", "support", 10, 60, 70, "Answered")
	reconciled := make(chan struct{})
	r.c.AttachQueues(&bridgeBeingHandled{during: func() {
		go func() {
			defer close(reconciled)
			r.c.ReconcileWaiting(context.Background())
		}()
		// It has to wait for the bridge. The time only lets it finish when it does not.
		select {
		case <-reconciled:
			t.Error("the member list was handled in the middle of the bridge")
		case <-time.After(100 * time.Millisecond):
		}
	}})
	r.bridged(70, 10, "s1", "support", r.phone)
	<-reconciled
	r.over(10, "s1", "support")
	want := []string{
		"support join 10 bridge - left 40 cause Cancel/TIMEOUT wait 30",
		"support join 60 bridge 70 left 250 cause Terminated/ wait 10",
	}
	if got := r.stays(); !slices.Equal(got, want) {
		t.Errorf("stays\n got %s\nwant %s", strings.Join(got, "\n     "), strings.Join(want, "\n     "))
	}
}

// wantWaitingSince checks that the caller is on the waiting line once, since sec.
func (r *requeued) wantWaitingSince(when string, sec int) {
	r.t.Helper()
	waiting := r.c.AllWaitingCalls()
	if len(waiting) != 1 || waiting[0].JoinedAt.Unix() != at(sec).Unix() {
		r.t.Errorf("%s waiting: %+v, want the caller once, since %d s", when, waiting, sec)
	}
}
