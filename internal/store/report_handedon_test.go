// SPDX-License-Identifier: Apache-2.0

package store

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

// A call the bot handed to a queue is in no queue figure while it may still be
// up, and counts as any other once it is over (#1042).
//
// Set AICC_TEST_DATABASE_URL (see internal/testdb) and this runs; without it it
// skips.
func TestTheQueueReportsLeaveOutACallThatMayStillBeUp(t *testing.T) {
	st, ctx := liveStore(t)
	ledger := st.Ledger()
	// The figures are read five minutes after the last bot left.
	now := time.Date(2026, time.December, 21, 9, 30, 0, 0, time.UTC)
	const maxCall = 4 * time.Hour

	botLegs := []Leg{{Kind: "BOT", DurationSec: 40}}
	agentLegs := []Leg{{Kind: "BOT", DurationSec: 40}, {Kind: "QUEUE"}, {Kind: "AGENT"}}
	// waiting is the bot's row of a call handed on. An agent who takes the
	// call leaves it as it is, so it stands for a caller who is talking too.
	waiting := func(cdr *CDR) {
		cdr.Status, cdr.TalkSec, cdr.BotSec, cdr.Legs = CDRStatusNoAnswer, 0, 40, botLegs
		cdr.CallEndsByAt = cdr.EndedAt.Add(maxCall)
	}
	answered := func(waitSec int) func(*CDR) {
		return func(cdr *CDR) {
			cdr.EndedAt = cdr.EndedAt.Add(4 * time.Minute)
			cdr.QueueWaitSec, cdr.TalkSec, cdr.BotSec, cdr.Legs = waitSec, 180, 40, agentLegs
		}
	}
	abandoned := func(cdr *CDR) {
		cdr.EndedAt = cdr.EndedAt.Add(4 * time.Minute)
		cdr.Status, cdr.MissedReason = CDRStatusNoAnswer, "ABANDONED_WAITING"
		cdr.QueueWaitSec, cdr.TalkSec, cdr.BotSec, cdr.Legs = 50, 0, 40, agentLegs
	}
	contained := func(cdr *CDR) {
		cdr.QueueID, cdr.IsContained, cdr.TalkSec, cdr.BotSec, cdr.Legs = nil, true, 0, 40, botLegs
	}
	type call []func(*CDR) // the rows written for it, in order
	repeat := func(n int, c call) []call {
		calls := make([]call, n)
		for i := range calls {
			calls[i] = c
		}
		return calls
	}

	for i, tc := range []struct {
		name  string
		calls []call
		// later is how long after now the reports are read.
		later time.Duration
		// isEnded: the switch said the call ended, and no final row followed.
		isEnded bool
		// queue is the queue's row; TotalCalls 0 is no row.
		queue QueueReport
		// total and answered are the overview's own.
		total, answered int
	}{
		{name: "waiting, or an agent talking", calls: repeat(1, call{waiting}), total: 1},
		{name: "answered, then over", calls: repeat(1, call{waiting, answered(5)}), total: 1, answered: 1,
			queue: QueueReport{TotalCalls: 1, AnsweredCalls: 1, AnsweredWithinSLA: 1,
				AvgWaitSec: 5, MaxWaitSec: 5, AvgTalkSec: 180}},
		{name: "abandoned, then over", calls: repeat(1, call{waiting, abandoned}), total: 1,
			queue: QueueReport{TotalCalls: 1, AbandonedCalls: 1, AvgWaitSec: 50, MaxWaitSec: 50}},
		{name: "ten answered in 5 s, five of them still talking", total: 10, answered: 5,
			calls: append(repeat(5, call{waiting, answered(5)}), repeat(5, call{waiting})...),
			queue: QueueReport{TotalCalls: 5, AnsweredCalls: 5, AnsweredWithinSLA: 5,
				AvgWaitSec: 5, MaxWaitSec: 5, AvgTalkSec: 180}},
		{name: "no final row, the call may still be up", calls: repeat(1, call{waiting}),
			later: maxCall - 10*time.Minute, total: 1},
		{name: "no final row, the call cannot be up", calls: repeat(1, call{waiting}),
			later: maxCall, total: 1, queue: QueueReport{TotalCalls: 1}},
		{name: "no final row, seen to end", calls: repeat(1, call{waiting}), isEnded: true,
			total: 1, queue: QueueReport{TotalCalls: 1}},
		{name: "kept by the bot", calls: repeat(3, call{contained}), total: 3, answered: 3},
		{name: "no bot", total: 2, answered: 1,
			calls: []call{{func(cdr *CDR) {
				cdr.QueueWaitSec, cdr.TalkSec, cdr.Legs = 30, 120, []Leg{{Kind: "QUEUE"}, {Kind: "AGENT"}}
			}}, {func(cdr *CDR) {
				cdr.Status, cdr.MissedReason, cdr.QueueWaitSec, cdr.TalkSec, cdr.Legs =
					CDRStatusNoAnswer, "ABANDONED_WAITING", 10, 0, []Leg{{Kind: "QUEUE"}}
			}}},
			queue: QueueReport{TotalCalls: 2, AnsweredCalls: 1, AbandonedCalls: 1,
				AvgWaitSec: 20, MaxWaitSec: 30, AvgTalkSec: 120}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A day of its own keeps each case out of the others' windows.
			day := now.AddDate(0, 0, i)
			ledger.SetClock(func() time.Time { return day.Add(tc.later) })
			queueID := uuid.Must(uuid.NewV7())
			for n, rows := range tc.calls {
				callID := uuid.Must(uuid.NewV7())
				botLeft := day.Add(-5*time.Minute - time.Duration(n)*time.Second)
				for _, shape := range rows {
					cdr := aCDR(callID, botLeft, 40)
					cdr.QueueID = &queueID
					shape(&cdr)
					if err := ledger.InsertCDR(ctx, cdr); err != nil {
						t.Fatalf("InsertCDR: %v", err)
					}
				}
				if tc.isEnded {
					if err := ledger.MarkCallEnded(ctx, callID, day.Add(-time.Minute)); err != nil {
						t.Fatalf("MarkCallEnded: %v", err)
					}
				}
			}
			from, to := day.Add(-time.Hour), day.Add(time.Hour)

			byQueue, err := ledger.ReportByQueue(ctx, from, to)
			if err != nil {
				t.Fatalf("ReportByQueue: %v", err)
			}
			var got QueueReport
			if len(byQueue) > 0 {
				got = byQueue[0]
				if *got.QueueID != queueID || len(byQueue) > 1 {
					t.Fatalf("ReportByQueue = %+v, want queue %s alone", byQueue, queueID)
				}
				got.QueueID = nil
			}
			if got != tc.queue || (len(byQueue) > 0) != (tc.queue.TotalCalls > 0) {
				t.Errorf("queue report = %+v, want %+v", got, tc.queue)
			}

			overview, err := ledger.ReportOverview(ctx, from, to, nil)
			if err != nil {
				t.Fatalf("ReportOverview: %v", err)
			}
			if overview.QueueCalls != tc.queue.TotalCalls ||
				overview.AnsweredWithinSLA != tc.queue.AnsweredWithinSLA ||
				overview.AvgWaitSec != tc.queue.AvgWaitSec {
				t.Errorf("overview = %+v, want the queue figures of %+v", overview, tc.queue)
			}
			if overview.TotalCalls != tc.total || overview.AnsweredCalls != tc.answered ||
				overview.AbandonedCalls != tc.queue.AbandonedCalls {
				t.Errorf("overview = %+v, want %d calls, %d answered, %d abandoned",
					overview, tc.total, tc.answered, tc.queue.AbandonedCalls)
			}
		})
	}
}
