// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/esl"
	"github.com/rasonyang/ai-native-callcenter/internal/events"
)

// A caller who gets their old place back (#1198): mod_callcenter announces them
// with member-queue-resume and keeps their member uuid. The events here are
// synthetic, not a recording.

// resume plays the member-queue-resume of a stay, which has no joined time. An
// event Normalize refuses is dropped, as the event loop does.
func resume(t *testing.T, c *Coordinator, s queuedStay, when time.Time) {
	t.Helper()
	ev, ok := Normalize(esl.NewEvent(map[string]string{
		"Event-Name":             "CUSTOM",
		"Event-Subclass":         "callcenter::info",
		"Event-Date-Timestamp":   strconv.FormatInt(when.UnixMicro(), 10),
		"CC-Action":              "member-queue-resume",
		"CC-Queue":               s.queue,
		"CC-Member-UUID":         s.memberUUID,
		"CC-Member-Session-UUID": s.channel,
		"CC-Member-CID-Number":   "13800138000",
	}, ""))
	if ok {
		c.Handle(t.Context(), ev)
	}
}

// canceled is the end the caller's own thread raises: its joined time is when
// this passage began. The agent thread's events (bridged, ended with
// Terminated) have the member's joined_epoch, which stays at the first join.
func (s queuedStay) canceled(joined, when time.Time, reason string) SwitchEvent {
	s.joined = joined
	return s.ended(when, "Cancel", reason)
}

var (
	firstJoin = msAt(48, 569)
	timedOut  = at(78)
	resumedAt = msAt(108, 49)
)

func resumableStay(channel string) queuedStay {
	return queuedStay{queue: "support-zh", channel: channel, memberUUID: "member-1", joined: firstJoin}
}

// resumedInOneCall plays a caller who times out, overflows and comes back.
func resumedInOneCall(t *testing.T, c *Coordinator) (uuid.UUID, queuedStay) {
	t.Helper()
	callID := onACall(t, c, "caller-1")
	s := resumableStay("caller-1")
	c.Handle(t.Context(), s.start())
	c.Handle(t.Context(), s.canceled(firstJoin, timedOut, "TIMEOUT"))
	resume(t, c, s, resumedAt)
	return callID, s
}

func checkFirstStay(t *testing.T, s QueueFacts) {
	t.Helper()
	if !s.JoinedAt.Equal(firstJoin) || !s.LeftAt.Equal(timedOut) || !s.BridgedAt.IsZero() ||
		s.Cause != "Cancel" || s.CancelReason != "TIMEOUT" {
		t.Errorf("first stay = %+v, want its own times and Cancel/TIMEOUT", s)
	}
}

func checkLastCount(t *testing.T, pub *capturingPublisher, want int) {
	t.Helper()
	counts := ofType(pub, events.TypeQueueCount)
	if last := counts[len(counts)-1]; last.Payload["queueName"] != "support-zh" || last.Payload["waiting"] != want {
		t.Errorf("last QUEUE_COUNT = %+v, want %d in support-zh", last.Payload, want)
	}
}

func TestACallerWhoCallsBackAndResumesIsInTheLine(t *testing.T) {
	t.Parallel()
	for name, isEndLate := range map[string]bool{"end before the resume": false, "end after the resume": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, pub := waitingFixture(t)
			onACall(t, c, "caller-1")
			first := resumableStay("caller-1")
			c.Handle(t.Context(), first.start())
			c.Handle(t.Context(), raw("CHANNEL_HANGUP_COMPLETE", "caller-1", "inbound", stampedAt(78, nil)))
			end := first.canceled(firstJoin, timedOut, "BREAK_OUT")
			if !isEndLate {
				c.Handle(t.Context(), end)
			}

			callID := onACall(t, c, "caller-2")
			resume(t, c, resumableStay("caller-2"), resumedAt)
			if isEndLate {
				c.Handle(t.Context(), end)
			}

			line := c.AllWaitingCalls()
			if len(line) != 1 || line[0].CallID != callID || !line[0].JoinedAt.Equal(resumedAt) {
				t.Errorf("waiting line = %+v, want call %s since %s", line, callID, resumedAt)
			}
			joined := ofType(pub, events.TypeQueueJoined)
			if len(joined) != 2 || joined[1].CallID == nil || *joined[1].CallID != callID {
				t.Errorf("QUEUE_JOINED = %+v, want one for each call", joined)
			}
			if counts := ofType(pub, events.TypeQueueCount); len(counts) != 3 {
				t.Errorf("published %d QUEUE_COUNT, want 3: join, hangup, resume", len(counts))
			}
			checkLastCount(t, pub, 1)
			stays := snapshotOf(t, c.registry, callID).QueueStays
			if len(stays) != 1 || !stays[0].JoinedAt.Equal(resumedAt) || !stays[0].LeftAt.IsZero() {
				t.Errorf("stays of the new call = %+v, want one since %s", stays, resumedAt)
			}
		})
	}
}

func TestAResumeInTheSameCallOpensAStayOfItsOwn(t *testing.T) {
	t.Parallel()
	c, _ := waitingFixture(t)
	callID, s := resumedInOneCall(t, c)

	line := c.AllWaitingCalls()
	if len(line) != 1 || line[0].CallID != callID || !line[0].JoinedAt.Equal(resumedAt) {
		t.Errorf("waiting line = %+v, want one caller since %s", line, resumedAt)
	}
	c.Handle(t.Context(), s.bridged(at(120)))
	c.Handle(t.Context(), s.ended(at(150), "Terminated", ""))

	stays := snapshotOf(t, c.registry, callID).QueueStays
	if len(stays) != 2 {
		t.Fatalf("stays = %+v, want two", stays)
	}
	checkFirstStay(t, stays[0])
	if s := stays[1]; !s.JoinedAt.Equal(resumedAt) || !s.BridgedAt.Equal(at(120)) || !s.LeftAt.Equal(at(150)) ||
		s.Cause != "Terminated" || s.CancelReason != "" || s.QueueID == nil || *s.QueueID != supportZH.ID {
		t.Errorf("second stay = %+v, want joined at the resume, bridged and ended", s)
	}
}

func TestAResumedCallerLeavesTheLineOnce(t *testing.T) {
	t.Parallel()
	hangup := raw("CHANNEL_HANGUP_COMPLETE", "caller-1", "inbound", stampedAt(138, nil))
	for name, evs := range map[string]func(queuedStay) []SwitchEvent{
		"hangup": func(s queuedStay) []SwitchEvent {
			return []SwitchEvent{hangup, s.canceled(resumedAt, at(138), "BREAK_OUT")}
		},
		"timeout": func(s queuedStay) []SwitchEvent {
			return []SwitchEvent{s.canceled(resumedAt, at(138), "TIMEOUT"), hangup}
		},
		"answered": func(s queuedStay) []SwitchEvent {
			return []SwitchEvent{s.bridged(at(138)), s.ended(at(150), "Terminated", "")}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, pub := waitingFixture(t)
			_, s := resumedInOneCall(t, c)
			for _, ev := range evs(s) {
				c.Handle(t.Context(), ev)
			}

			if line := c.AllWaitingCalls(); len(line) != 0 {
				t.Errorf("still in the line: %+v", line)
			}
			left := ofType(pub, events.TypeQueueLeft)
			if len(left) != 2 || left[1].Payload["waitSec"] != 29 {
				t.Errorf("QUEUE_LEFT = %+v, want two, the second after 29 s", left)
			}
			checkLastCount(t, pub, 0)
		})
	}
}

func TestACallerWhoResumesTwiceHasThreeStays(t *testing.T) {
	t.Parallel()
	c, pub := waitingFixture(t)
	callID, s := resumedInOneCall(t, c)
	c.Handle(t.Context(), s.canceled(resumedAt, at(138), "TIMEOUT"))
	resume(t, c, s, at(200))
	c.Handle(t.Context(), s.bridged(at(210)))

	stays := snapshotOf(t, c.registry, callID).QueueStays
	if len(stays) != 3 {
		t.Fatalf("stays = %+v, want three", stays)
	}
	checkFirstStay(t, stays[0])
	if s := stays[1]; !s.JoinedAt.Equal(resumedAt) || !s.LeftAt.Equal(at(138)) || s.CancelReason != "TIMEOUT" || !s.BridgedAt.IsZero() {
		t.Errorf("second stay = %+v, want the first resume's, timed out", s)
	}
	if s := stays[2]; !s.JoinedAt.Equal(at(200)) || !s.BridgedAt.Equal(at(210)) || !s.LeftAt.IsZero() {
		t.Errorf("third stay = %+v, want the second resume's, bridged", s)
	}
	if joined, left := ofType(pub, events.TypeQueueJoined), ofType(pub, events.TypeQueueLeft); len(joined) != 3 || len(left) != 3 {
		t.Errorf("%d QUEUE_JOINED and %d QUEUE_LEFT, want 3 of each", len(joined), len(left))
	}
}

// The list is in the order of joinedAt, so the resumed caller is behind one who
// joined before the resume, though the switch may serve them first.
func TestAResumedCallerIsListedByTheTimeOfTheResume(t *testing.T) {
	t.Parallel()
	c, pub := waitingFixture(t)
	onACall(t, c, "caller-1")
	onACall(t, c, "caller-2")
	s := resumableStay("caller-1")
	c.Handle(t.Context(), s.start())
	c.Handle(t.Context(), s.canceled(firstJoin, timedOut, "TIMEOUT"))
	c.Handle(t.Context(), queuedStay{queue: "support-zh", channel: "caller-2", memberUUID: "member-2", joined: at(90)}.start())
	resume(t, c, s, resumedAt)

	line := c.WaitingCalls([]uuid.UUID{supportZH.ID})
	if len(line) != 2 || line[0].channelID != "caller-2" || line[1].channelID != "caller-1" {
		t.Errorf("waiting line = %+v, want caller-2 and then caller-1", line)
	}
	checkLastCount(t, pub, 2)
}

// The bridge and the end after it have the first joined time, and the end can
// come after the call is over.
func TestTheLedgerCountsAResumedWaitFromTheResume(t *testing.T) {
	t.Parallel()
	for name, isCallOver := range map[string]bool{"call live at the end": false, "call over at the end": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				c, _ := waitingFixture(t)
				ledger := &queueLedger{}
				c.AttachCDR(NewCDRAssembler(ledger, nil, nil, quietLog()))
				_, s := resumedInOneCall(t, c)
				c.Handle(t.Context(), s.bridged(msAt(120, 49)))
				if isCallOver {
					c.Handle(t.Context(), raw("CHANNEL_HANGUP_COMPLETE", "caller-1", "inbound", stampedAt(150, nil)))
				}
				c.Handle(t.Context(), s.ended(at(150), "Terminated", ""))

				// The rows are written in the background, in no order.
				time.Sleep(time.Minute)
				synctest.Wait()
				slices.Sort(ledger.rows)
				want := []string{"support-zh ABANDONED 30000", "support-zh BRIDGED 12000",
					"support-zh JOINED 0", "support-zh JOINED 0", "support-zh LEFT 41951"}
				if !slices.Equal(ledger.rows, want) {
					t.Errorf("queue_events = %q, want %q", ledger.rows, want)
				}
			})
		})
	}
}

// The switch gives the leaving time in whole seconds, so an end in the second of
// the resume has one before the resume. The wait is then 0, not negative, and the
// call is a short abandon.
func TestAResumedCallerWhoLeavesInTheSameSecondHasNoNegativeWait(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		left   time.Time
		waitMs int
		reason string
	}{
		"same second": {msAt(108, 990), 0, MissedShortAbandoned},
		"next second": {msAt(109, 10), 100, MissedShortAbandoned},
		"a long wait": {msAt(138, 10), 29100, MissedAbandonedWaiting},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				c, _ := waitingFixture(t)
				ledger := &queueLedger{}
				c.AttachCDR(NewCDRAssembler(ledger, nil, nil, quietLog()))
				onACall(t, c, "caller-1")
				s := resumableStay("caller-1")
				back := msAt(108, 900)
				c.Handle(t.Context(), s.start())
				c.Handle(t.Context(), s.canceled(firstJoin, timedOut, "TIMEOUT"))
				resume(t, c, s, back)
				c.Handle(t.Context(), s.canceled(back, tc.left, "BREAK_OUT"))
				c.Handle(t.Context(), raw("CHANNEL_HANGUP_COMPLETE", "caller-1", "inbound", map[string]string{
					"Event-Date-Timestamp": strconv.FormatInt(tc.left.UnixMicro(), 10)}))

				// The rows are written in the background, in no order.
				time.Sleep(time.Minute)
				synctest.Wait()
				slices.Sort(ledger.rows)
				want := []string{"support-zh ABANDONED 30000", "support-zh ABANDONED " + strconv.Itoa(tc.waitMs),
					"support-zh JOINED 0", "support-zh JOINED 0"}
				slices.Sort(want)
				if !slices.Equal(ledger.rows, want) {
					t.Errorf("queue_events = %q, want %q", ledger.rows, want)
				}
				if len(ledger.cdrs) != 1 || ledger.cdrs[0].MissedReason != tc.reason {
					t.Errorf("cdrs = %+v, want one with missedReason %s", ledger.cdrs, tc.reason)
				}
			})
		})
	}
}

// resumedRow is the switch's row of a resumed member: joined_epoch is the first
// join and rejoined_epoch the resume.
func resumedRow(state string) string {
	row := memberRow("support-zh", "caller-1", "13800138000", firstJoin, state)
	row = strings.Replace(row, "member-uuid", "member-1", 1)
	joined := strconv.FormatInt(firstJoin.Unix(), 10)
	return strings.Replace(row, joined+"|0|", joined+"|"+strconv.FormatInt(resumedAt.Unix(), 10)+"|", 1)
}

func TestAResumedMemberIsReadWithTheTimeOfTheResume(t *testing.T) {
	t.Parallel()
	members := parseQueueMembers(resumedRow("Waiting"))
	if len(members) != 1 || !members[0].JoinedAt.Equal(at(108)) {
		t.Errorf("members = %+v, want one joined at %s", members, at(108))
	}
}

func TestAReconnectKeepsTheTimeOfTheResume(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		before   func(*testing.T, *Coordinator, queuedStay)
		joinedAt time.Time
		stays    int
		joined   int
	}{
		"the resume was heard": {func(t *testing.T, c *Coordinator, s queuedStay) {
			c.Handle(t.Context(), s.start())
			c.Handle(t.Context(), s.canceled(firstJoin, timedOut, "TIMEOUT"))
			resume(t, c, s, resumedAt)
		}, resumedAt, 2, 2},
		"the resume was missed": {func(t *testing.T, c *Coordinator, s queuedStay) {
			c.Handle(t.Context(), s.start())
			c.Handle(t.Context(), s.canceled(firstJoin, timedOut, "TIMEOUT"))
		}, at(108), 2, 2},
		"the end and the resume were missed": {func(t *testing.T, c *Coordinator, s queuedStay) {
			c.Handle(t.Context(), s.start())
		}, at(108), 2, 2},
		"the application restarted": {func(*testing.T, *Coordinator, queuedStay) {}, at(108), 1, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, pub := reconcileFixture(t, switchHolding(map[string][]string{"support-zh": {resumedRow("Waiting")}}, nil))
			callID := onACall(t, c, "caller-1")
			s := resumableStay("caller-1")
			tc.before(t, c, s)
			c.ReconcileWaiting(t.Context())
			c.ReconcileWaiting(t.Context())

			line := c.AllWaitingCalls()
			if len(line) != 1 || !line[0].JoinedAt.Equal(tc.joinedAt) {
				t.Errorf("waiting line = %+v, want one caller since %s", line, tc.joinedAt)
			}
			if joined := ofType(pub, events.TypeQueueJoined); len(joined) != tc.joined {
				t.Errorf("published %d QUEUE_JOINED, want %d", len(joined), tc.joined)
			}
			c.Handle(t.Context(), s.bridged(at(120)))
			stays := snapshotOf(t, c.registry, callID).QueueStays
			if len(stays) != tc.stays {
				t.Fatalf("stays = %+v, want %d", stays, tc.stays)
			}
			if last := stays[len(stays)-1]; !last.JoinedAt.Equal(tc.joinedAt) || !last.BridgedAt.Equal(at(120)) {
				t.Errorf("last stay = %+v, want joined at %s and bridged", last, tc.joinedAt)
			}
		})
	}
}

// The application restarts while the resumed caller talks to an agent.
func TestARestartDuringTheConversationKeepsTheTimeOfTheResume(t *testing.T) {
	t.Parallel()
	c, _ := reconcileFixture(t, switchHolding(map[string][]string{"support-zh": {resumedRow("Answered")}}, nil))
	callID := onACall(t, c, "caller-1")
	c.ReconcileWaiting(t.Context())
	c.Handle(t.Context(), resumableStay("caller-1").ended(at(150), "Terminated", ""))

	if q := snapshotOf(t, c.registry, callID).Queue; !q.JoinedAt.Equal(at(108)) {
		t.Errorf("the call's queue = %+v, want joined at %s", q, at(108))
	}
}

// The caller hung up, called back and resumed, and only the bridge of the new call
// was heard. It has the time of the first join, which was in the other call, so
// the new call has one stay, that of the resume (#1235).
func TestABridgeOfACallerWhoResumedInANewCallIsOnTheResumedStay(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		row := strings.Replace(resumedRow("Answered"), "caller-1", "caller-2", 1)
		c, _ := reconcileFixture(t, switchHolding(map[string][]string{"support-zh": {row}}, nil))
		ledger := &queueLedger{}
		c.AttachCDR(NewCDRAssembler(ledger, nil, nil, quietLog()))
		firstCall := onACall(t, c, "caller-1")
		first := resumableStay("caller-1")
		c.Handle(t.Context(), first.start())
		c.Handle(t.Context(), first.canceled(firstJoin, timedOut, "TIMEOUT"))
		secondCall := uuid.Must(uuid.NewV7())
		c.Handle(t.Context(), raw("CHANNEL_CREATE", "caller-2", "inbound",
			stampedAt(100, map[string]string{"variable_aicc_call_id": secondCall.String()})))
		second := resumableStay("caller-2")
		c.Handle(t.Context(), second.bridged(at(120)))
		c.ReconcileWaiting(t.Context())
		c.Handle(t.Context(), second.ended(at(150), "Terminated", ""))

		stays := snapshotOf(t, c.registry, firstCall).QueueStays
		if len(stays) != 1 {
			t.Fatalf("stays of the first call = %+v, want one", stays)
		}
		checkFirstStay(t, stays[0])
		stays = snapshotOf(t, c.registry, secondCall).QueueStays
		if len(stays) != 1 {
			t.Fatalf("stays of the new call = %+v, want one", stays)
		}
		if s := stays[0]; !s.JoinedAt.Equal(at(108)) || !s.BridgedAt.Equal(at(120)) || !s.LeftAt.Equal(at(150)) ||
			s.Cause != "Terminated" || s.QueueID == nil || *s.QueueID != supportZH.ID || stayWaitSec(s) != 12 {
			t.Errorf("stay of the new call = %+v, want joined at the resume, bridged and ended", s)
		}
		if line := c.AllWaitingCalls(); len(line) != 0 {
			t.Errorf("waiting line = %+v, want nobody", line)
		}

		// The rows are written in the background, in no order. That of the bridge was
		// written before the resume was known, with the wait from the first join.
		time.Sleep(time.Minute)
		synctest.Wait()
		slices.Sort(ledger.rows)
		want := []string{"support-zh ABANDONED 30000", "support-zh BRIDGED 72000", "support-zh JOINED 0", "support-zh LEFT 42000"}
		if !slices.Equal(ledger.rows, want) {
			t.Errorf("queue_events = %q, want %q", ledger.rows, want)
		}
	})
}

func TestStaysWithOneMemberIDSurviveAMerge(t *testing.T) {
	t.Parallel()
	c, _ := waitingFixture(t)
	c.Handle(t.Context(), raw("CHANNEL_CREATE", "caller-1", "inbound", stampedAt(0, nil)))
	s := resumableStay("caller-1")
	c.Handle(t.Context(), s.start())
	c.Handle(t.Context(), s.canceled(firstJoin, timedOut, "TIMEOUT"))
	resume(t, c, s, resumedAt)

	minted := uuid.Must(uuid.NewV7())
	c.Handle(t.Context(), raw("CHANNEL_ANSWER", "caller-1", "inbound",
		stampedAt(110, map[string]string{"variable_aicc_call_id": minted.String()})))
	c.Handle(t.Context(), s.bridged(at(120)))

	stays := snapshotOf(t, c.registry, minted).QueueStays
	if len(stays) != 2 {
		t.Fatalf("stays = %+v, want two", stays)
	}
	checkFirstStay(t, stays[0])
	if !stays[1].JoinedAt.Equal(resumedAt) || !stays[1].BridgedAt.Equal(at(120)) {
		t.Errorf("second stay = %+v, want joined at the resume and bridged", stays[1])
	}
}

// The control: with the option off the caller joins again under a new member id.
func TestACallerWhoDoesNotResumeJoinsAsBefore(t *testing.T) {
	t.Parallel()
	c, pub := waitingFixture(t)
	callID := onACall(t, c, "caller-1")
	first := resumableStay("caller-1")
	second := queuedStay{queue: "support-zh", channel: "caller-1", memberUUID: "member-2", joined: resumedAt}
	c.Handle(t.Context(), first.start())
	c.Handle(t.Context(), first.canceled(firstJoin, timedOut, "TIMEOUT"))
	c.Handle(t.Context(), second.start())
	isWaitingInTheSecondStay(t, c, pub, callID, second)

	c.Handle(t.Context(), second.bridged(at(120)))
	stays := snapshotOf(t, c.registry, callID).QueueStays
	if len(stays) != 2 || !stays[1].JoinedAt.Equal(resumedAt) || !stays[1].BridgedAt.Equal(at(120)) {
		t.Fatalf("stays = %+v, want two, the second bridged", stays)
	}
	checkFirstStay(t, stays[0])
}
