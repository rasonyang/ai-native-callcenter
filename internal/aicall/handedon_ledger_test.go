// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/telephony"
	"github.com/rasonyang/ai-native-callcenter/internal/testdb"
)

// What the ledger, and a webhook receiver, are told of a call the bot handed on
// (#1042): while the caller waits nobody is said to have taken it, and the
// final row says how it ended. The bot's recorder and the human path's
// assembler write into one real LedgerStore, on times set by hand.
//
// Set AICC_TEST_DATABASE_URL (see internal/testdb) and this runs; without it it
// skips.
func TestACallHandedOnIsNotAnsweredBeforeSomeoneTakesIt(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.ScratchDSN(t, "handedon"), 4)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(st.Close)
	if err := st.Migrate(ctx, nil, nil); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	ledger, hooks := st.Ledger(), st.Webhooks()
	inserted := make(chan uuid.UUID, 1)
	queueID := uuid.Must(uuid.NewV7())
	asm := telephony.NewCDRAssembler(&signallingLedger{LedgerStore: ledger, inserted: inserted},
		queueNames{"support": queueID}, nil, discard())

	subscriptions := map[string]uuid.UUID{}
	filters := map[string][]string{"every call": nil,
		"ANSWERED": {store.CDRStatusAnswered}, "NO_ANSWER": {store.CDRStatusNoAnswer}}
	for name, status := range filters {
		sub, err := hooks.Create(ctx, store.WebhookSubscriptionWrite{Name: name,
			URL: "https://crm.example.com/cdr", IsEnabled: true, Filter: store.WebhookFilter{Status: status}})
		if err != nil {
			t.Fatalf("create subscription: %v", err)
		}
		subscriptions[name] = sub.SubscriptionID
	}
	// deliverAll has every receiver acknowledge every delivery queued. A delivery
	// is due by the database's clock, which can step back (a VM's does), so it
	// goes on until none is left and does not trust one claim.
	deliverAll := func(t *testing.T) {
		t.Helper()
		isPending := func() bool {
			for _, id := range subscriptions {
				deliveries, err := hooks.Deliveries(ctx, id, 100)
				if err != nil {
					t.Fatalf("deliveries: %v", err)
				}
				if slices.ContainsFunc(deliveries, func(d store.WebhookDelivery) bool {
					return d.Status == store.DeliveryPending
				}) {
					return true
				}
			}
			return false
		}
		for deadline := time.Now().Add(10 * time.Second); isPending(); {
			if time.Now().After(deadline) {
				t.Fatal("a delivery never came due")
			}
			due, err := hooks.ClaimDue(ctx, 100)
			if err != nil {
				t.Fatalf("claim: %v", err)
			}
			for _, d := range due {
				if err := hooks.MarkDelivered(ctx, d.DeliveryID, d.AttemptCount, 200); err != nil {
					t.Fatalf("settle: %v", err)
				}
			}
			if len(due) == 0 {
				time.Sleep(10 * time.Millisecond)
			}
		}
	}

	type row struct{ status, missedReason string }
	answered := row{status: store.CDRStatusAnswered}
	handOn := func(r *callRecorder) {
		r.markTransferred("wants a person", "BILLING")
		r.markHandedOver(queueID)
	}
	fail := func(r *callRecorder) { r.markFailed(hangupCauseMediaOrProvider) }

	for _, tc := range []struct {
		name string
		mark func(*callRecorder)
		// hasQueue: the bot's row names the queue the caller was sent to.
		hasQueue bool
		waiting  row
		// hasAgent: the caller joins the queue and an agent takes the call.
		// Without one the caller joins it and leaves.
		hasAgent bool
		// isKept: the caller never joined a queue.
		isKept bool
		// final is the row of the human path; nil when it writes none.
		final *row
	}{
		{name: "handed to a queue, an agent takes it", mark: handOn, hasQueue: true,
			waiting: row{status: store.CDRStatusNoAnswer}, hasAgent: true, final: &answered},
		{name: "handed to a queue, abandoned", mark: handOn, hasQueue: true,
			waiting: row{status: store.CDRStatusNoAnswer},
			final:   &row{store.CDRStatusNoAnswer, "ABANDONED_WAITING"}},
		{name: "handed to a queue the caller never joins", mark: handOn, hasQueue: true, isKept: true,
			waiting: row{status: store.CDRStatusNoAnswer}, final: &answered},
		{name: "fallback queue after a failed conversation, an agent takes it", mark: fail,
			waiting: row{status: store.CDRStatusFailed}, hasAgent: true, final: &answered},
		{name: "fallback queue after a failed conversation, abandoned", mark: fail,
			waiting: row{status: store.CDRStatusFailed},
			final:   &row{store.CDRStatusNoAnswer, "ABANDONED_WAITING"}},
		{name: "marked and never made", isKept: true, waiting: answered,
			mark: func(r *callRecorder) { r.markTransferred("wants a person", "BILLING") }},
		{name: "sent and never run", isKept: true, waiting: answered, final: &answered,
			mark: func(r *callRecorder) { handOn(r); r.markHandoverFailed() }},
	} {
		for _, language := range []string{"en", "zh"} {
			for _, order := range []string{"bot first", "human first", "no final row",
				"over, bot first", "over, human first", "over and not heard of, bot first"} {
				if tc.final == nil && order != "bot first" && order != "no final row" {
					continue
				}
				t.Run(tc.name+"/"+language+"/"+order, func(t *testing.T) {
					callID := uuid.Must(uuid.NewV7())
					base := time.Now().Add(-2 * time.Minute).Truncate(time.Millisecond)
					// The caller's leg outlives the bot's session, which ends now.
					end := time.Now().Add(90 * time.Second).Truncate(time.Millisecond)
					isOver := strings.HasPrefix(order, "over")
					if isOver {
						// Or the call ended just before the bot writes its row.
						end = time.Now().Add(-50 * time.Millisecond).Truncate(time.Millisecond)
					}
					snap := sessionLimitSnapshot(callID, base, end, "NORMAL_CLEARING", "wants a person",
						tc.hasAgent, true)
					snap.Language, snap.Bot.Reason = language, "BILLING"
					if tc.isKept {
						snap.Queue, snap.Bot.Queue = telephony.QueueFacts{}, ""
					}
					recorder := newStartedRecorder(callID, base, nil)
					if !isOver || order == "over and not heard of, bot first" {
						recorder.callEndsBy = func(now time.Time) time.Time { return now.Add(time.Hour) }
					}
					tc.mark(recorder)
					facts := testFacts()
					facts.language = language

					read := func(want row) store.CDR {
						t.Helper()
						got, err := ledger.GetCDR(ctx, callID)
						if err != nil {
							t.Fatalf("GetCDR: %v", err)
						}
						if (row{got.Status, got.MissedReason}) != want {
							t.Errorf("status, missedReason = %q, %q, want %q, %q",
								got.Status, got.MissedReason, want.status, want.missedReason)
						}
						if got.Language != language || got.IsContained {
							t.Errorf("language %q contained %v, want %q and not contained",
								got.Language, got.IsContained, language)
						}
						return got
					}

					// Both rows say the same of a call the bot kept, so there the
					// later ending decides, and over a call that has ended that is
					// the bot's.
					isLaterBot := isOver && *tc.final == tc.waiting
					var told []string // the status of each row the ledger took
					writeBot := func() { recorder.finish(ledger, facts, discard()) }
					writeHuman := func() {
						asm.CallFinished(snap)
						waitForHumanWrite(t, inserted, callID)
						read(*tc.final)
						if !isLaterBot || len(told) == 0 {
							told = append(told, tc.final.status)
						}
						deliverAll(t)
					}
					if strings.HasSuffix(order, "human first") {
						writeHuman()
						writeBot() // declined when it says less of the call
						read(*tc.final)
						if isLaterBot {
							told = append(told, tc.waiting.status)
						}
					} else {
						writeBot()
						waiting := read(tc.waiting)
						if (waiting.QueueID != nil) != tc.hasQueue {
							t.Errorf("queueId = %v, want one: %v", waiting.QueueID, tc.hasQueue)
						}
						told = append(told, tc.waiting.status)
						deliverAll(t)
						if strings.HasSuffix(order, "bot first") && tc.final != nil {
							writeHuman()
						}
					}
					deliverAll(t)

					// A subscription hears of the call from the first row its
					// filter matches, and then every row after that one.
					for name, id := range subscriptions {
						want := told
						for len(want) > 0 && filters[name] != nil && !slices.Contains(filters[name], want[0]) {
							want = want[1:]
						}
						deliveries, err := hooks.Deliveries(ctx, id, 100)
						if err != nil {
							t.Fatalf("deliveries: %v", err)
						}
						var got []string
						for _, d := range slices.Backward(deliveries) {
							var payload store.CDR
							if err := json.Unmarshal(d.Payload, &payload); err != nil {
								t.Fatalf("payload: %v", err)
							}
							if d.CallID == callID {
								got = append(got, payload.Status)
							}
						}
						if !slices.Equal(got, want) {
							t.Errorf("subscription on %s was sent %v, want %v", name, got, want)
						}
					}
				})
			}
		}
	}
}
