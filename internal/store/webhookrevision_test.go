// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

// revisionRow is a CDR of one call as a subscription's filter sees it.
func revisionRow(callID uuid.UUID, endedAt time.Time, status string, queueID uuid.UUID, isContained bool) CDR {
	cdr := aCDR(callID, endedAt, 30)
	cdr.Status, cdr.QueueID, cdr.IsContained = status, &queueID, isContained
	return cdr
}

func payloadOf(t *testing.T, d WebhookDelivery) CDR {
	t.Helper()
	var cdr CDR
	if err := json.Unmarshal(d.Payload, &cdr); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	return cdr
}

// claimQueued claims what is queued once it is due. That is by the database's
// clock, which can step back (a VM's does), so one empty claim is not the end.
func claimQueued(ctx context.Context, w *WebhookStore) ([]WebhookDelivery, error) {
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		due, err := w.ClaimDue(ctx, 100)
		if err != nil || len(due) > 0 {
			return due, err
		}
		if time.Now().After(deadline) {
			return nil, errors.New("no delivery came due")
		}
	}
}

// firstDeliveryStates are the states a call's first delivery can be in when the
// call's row is replaced; each settles whatever is due.
var firstDeliveryStates = []struct {
	name   string
	settle func(ctx context.Context, w *WebhookStore) error
	// isReplaced: nobody has been told, so the payload is replaced in place.
	isReplaced bool
}{
	{name: "never attempted", settle: func(context.Context, *WebhookStore) error { return nil }, isReplaced: true},
	{name: "in flight", settle: func(ctx context.Context, w *WebhookStore) error {
		_, err := claimQueued(ctx, w)
		return err
	}},
	{name: "delivered", settle: func(ctx context.Context, w *WebhookStore) error {
		due, err := claimQueued(ctx, w)
		for _, d := range due {
			if err := w.MarkDelivered(ctx, d.DeliveryID, d.AttemptCount, 200); err != nil {
				return err
			}
		}
		return err
	}},
	{name: "failed", settle: func(ctx context.Context, w *WebhookStore) error {
		due, err := claimQueued(ctx, w)
		for _, d := range due {
			if err := w.MarkFailed(ctx, d.DeliveryID, d.AttemptCount, 503, "HTTP 503"); err != nil {
				return err
			}
		}
		return err
	}},
}

// A subscription that has a delivery for a call is told how the call ended,
// whatever its filter says of the later row (#1042).
func TestASubscriptionToldOfACallIsToldItsLaterRevisions(t *testing.T) {
	support, sales := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	type facts struct {
		status      string
		queueID     uuid.UUID
		isContained bool
	}
	waiting := facts{CDRStatusNoAnswer, support, false}
	taken := facts{CDRStatusAnswered, support, false}
	for _, tc := range []struct {
		name         string
		filter       WebhookFilter
		first, final facts
	}{
		{"no filter", WebhookFilter{}, waiting, taken},
		{"NO_ANSWER, then answered", WebhookFilter{Status: []string{CDRStatusNoAnswer}}, waiting, taken},
		{"ANSWERED, then not", WebhookFilter{Status: []string{CDRStatusAnswered}}, taken, waiting},
		{"a queue, then another", WebhookFilter{QueueID: []uuid.UUID{support}},
			waiting, facts{CDRStatusAnswered, sales, false}},
		{"contained, then not", WebhookFilter{IsContained: []bool{true}},
			facts{CDRStatusAnswered, support, true}, taken},
		{"not contained, then contained", WebhookFilter{IsContained: []bool{false}},
			taken, facts{CDRStatusAnswered, support, true}},
	} {
		for _, state := range firstDeliveryStates {
			t.Run(tc.name+"/"+state.name, func(t *testing.T) {
				st, ctx := liveStore(t)
				hooks := st.Webhooks()
				sub, err := hooks.Create(ctx, WebhookSubscriptionWrite{Name: "crm",
					URL: "https://crm.example.com/cdr", IsEnabled: true, Filter: tc.filter})
				if err != nil {
					t.Fatalf("create: %v", err)
				}
				// Microseconds: what the row read back keeps.
				callID, ended := uuid.Must(uuid.NewV7()), time.Now().UTC().Add(-4*time.Minute).Truncate(time.Microsecond)
				write := func(at time.Time, f facts) {
					t.Helper()
					if err := st.Ledger().InsertCDR(ctx,
						revisionRow(callID, at, f.status, f.queueID, f.isContained)); err != nil {
						t.Fatalf("InsertCDR: %v", err)
					}
				}
				write(ended, tc.first)
				if err := state.settle(ctx, hooks); err != nil {
					t.Fatalf("settle the first delivery: %v", err)
				}
				write(ended.Add(4*time.Minute), tc.final)

				got, err := hooks.Deliveries(ctx, sub.SubscriptionID, 10)
				if err != nil {
					t.Fatalf("deliveries: %v", err)
				}
				wantCount := 2
				if state.isReplaced {
					wantCount = 1
				}
				if len(got) != wantCount {
					t.Fatalf("deliveries = %d, want %d", len(got), wantCount)
				}
				row, err := st.Ledger().GetCDR(ctx, callID)
				if err != nil {
					t.Fatalf("GetCDR: %v", err)
				}
				last := payloadOf(t, got[0])
				if got[0].Revision != wantCount || got[0].Status != DeliveryPending ||
					!last.EndedAt.Equal(row.EndedAt) || last.Status != tc.final.status ||
					*last.QueueID != tc.final.queueID || last.IsContained != tc.final.isContained {
					t.Errorf("last delivery = revision %d %s, %s, want revision %d with the final row",
						got[0].Revision, got[0].Status, got[0].Payload, wantCount)
				}
				if !state.isReplaced && payloadOf(t, got[1]).Status != tc.first.status {
					t.Errorf("the first delivery's body changed: %s", got[1].Payload)
				}
			})
		}
	}
}

// The filter decides for a subscription that has no delivery for the call, and
// a disabled one gets nothing.
func TestTheFilterDecidesForASubscriptionNotToldOfTheCall(t *testing.T) {
	st, ctx := liveStore(t)
	hooks := st.Webhooks()
	create := func(name string, filter WebhookFilter) uuid.UUID {
		t.Helper()
		sub, err := hooks.Create(ctx, WebhookSubscriptionWrite{Name: name,
			URL: "https://crm.example.com/cdr", IsEnabled: true, Filter: filter})
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		return sub.SubscriptionID
	}
	update := func(id uuid.UUID, isEnabled bool, filter WebhookFilter) {
		t.Helper()
		if _, err := hooks.Update(ctx, id, WebhookSubscriptionWrite{Name: "updated",
			URL: "https://crm.example.com/cdr", IsEnabled: isEnabled, Filter: filter}); err != nil {
			t.Fatalf("update: %v", err)
		}
	}
	noAnswer := WebhookFilter{Status: []string{CDRStatusNoAnswer}}
	answered := WebhookFilter{Status: []string{CDRStatusAnswered}}
	busy := WebhookFilter{Status: []string{CDRStatusBusy}}

	never := create("never matched", busy)
	fromFinal := create("matches the final row only", answered)
	disabled := create("switched off after the first delivery", noAnswer)
	narrowed := create("filter changed after the first delivery", WebhookFilter{})
	widened := create("filter changed to match, no delivery yet", busy)

	callID, queueID, ended := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7()), time.Now().UTC().Add(-4*time.Minute)
	if err := st.Ledger().InsertCDR(ctx,
		revisionRow(callID, ended, CDRStatusNoAnswer, queueID, false)); err != nil {
		t.Fatalf("InsertCDR: %v", err)
	}
	if _, err := claimQueued(ctx, hooks); err != nil {
		t.Fatalf("claim: %v", err)
	}
	update(disabled, false, noAnswer)
	update(narrowed, true, WebhookFilter{CampaignID: []uuid.UUID{uuid.Must(uuid.NewV7())}})
	update(widened, true, answered)
	lateMatch := create("made late, matches", answered)
	lateMiss := create("made late, does not match", noAnswer)
	if err := st.Ledger().InsertCDR(ctx,
		revisionRow(callID, ended.Add(4*time.Minute), CDRStatusAnswered, queueID, false)); err != nil {
		t.Fatalf("InsertCDR: %v", err)
	}

	for _, tc := range []struct {
		name string
		id   uuid.UUID
		want []string // newest first
	}{
		{"never matched", never, nil},
		{"matches the final row only", fromFinal, []string{CDRStatusAnswered}},
		{"switched off after the first delivery", disabled, []string{CDRStatusNoAnswer}},
		{"filter changed after the first delivery", narrowed, []string{CDRStatusAnswered, CDRStatusNoAnswer}},
		{"filter changed to match, no delivery yet", widened, []string{CDRStatusAnswered}},
		{"made late, matches", lateMatch, []string{CDRStatusAnswered}},
		{"made late, does not match", lateMiss, nil},
	} {
		got, err := hooks.Deliveries(ctx, tc.id, 10)
		if err != nil {
			t.Fatalf("deliveries: %v", err)
		}
		var statuses []string
		for i, d := range got {
			statuses = append(statuses, payloadOf(t, d).Status)
			if d.CallID != callID || d.Revision != len(got)-i {
				t.Errorf("%s: delivery %d = call %s revision %d", tc.name, i, d.CallID, d.Revision)
			}
		}
		if len(statuses) != len(tc.want) {
			t.Errorf("%s: was sent %v, want %v", tc.name, statuses, tc.want)
			continue
		}
		for i := range statuses {
			if statuses[i] != tc.want[i] {
				t.Errorf("%s: was sent %v, want %v", tc.name, statuses, tc.want)
			}
		}
	}
}
