// SPDX-License-Identifier: Apache-2.0

package store

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
)

// The delivery state a subscription reports is derived from the deliveries
// still kept (design 09 §15): a failing endpoint has to be visible on the
// subscription itself, without opening its deliveries list.
func TestAWebhookSubscriptionReportsItsDeliveryState(t *testing.T) {
	st, ctx := liveStore(t)
	hooks := st.Webhooks()
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	newSub := func(t *testing.T, name string) WebhookSubscription {
		t.Helper()
		sub, err := hooks.Create(ctx, WebhookSubscriptionWrite{
			Name: name, URL: "https://hooks.example.com/cdr", IsEnabled: true,
		})
		if err != nil {
			t.Fatalf("create subscription: %v", err)
		}
		return sub
	}
	addDelivery := func(t *testing.T, subID uuid.UUID, status string, attempts int,
		lastError string, createdAt time.Time, deliveredAt *time.Time) {
		t.Helper()
		var delivered any
		if deliveredAt != nil {
			delivered = *deliveredAt
		}
		_, err := st.Pool.Exec(ctx, `
			INSERT INTO webhook_deliveries
				(delivery_id, subscription_id, call_id, revision, payload, status,
				 attempt_count, last_error, created_at, delivered_at)
			VALUES ($1, $2, $3, 1, '{}'::jsonb, $4, $5, $6, $7, $8)`,
			uuid.Must(uuid.NewV7()), subID, uuid.Must(uuid.NewV7()), status,
			attempts, lastError, createdAt, delivered)
		if err != nil {
			t.Fatalf("insert delivery: %v", err)
		}
	}
	timePtr := func(at time.Time) *time.Time { return &at }
	wantTime := func(t *testing.T, got *time.Time, want time.Time) {
		t.Helper()
		if got == nil || !got.Equal(want) {
			t.Errorf("lastDeliveredAt = %v, want %v", got, want)
		}
	}

	t.Run("never attempted", func(t *testing.T) {
		sub := newSub(t, "never-attempted")
		addDelivery(t, sub.SubscriptionID, DeliveryPending, 0, "stale", base, nil)

		got, err := hooks.Get(ctx, sub.SubscriptionID)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if got.LastDeliveredAt != nil || got.FailedDeliveryCount != 0 || got.LastError != "" {
			t.Errorf("state = %+v, want no delivered time, zero failures and empty last error", got)
		}
	})

	t.Run("ten delivered", func(t *testing.T) {
		sub := newSub(t, "ten-delivered")
		lastDelivered := base.Add(10 * time.Minute)
		for i := 1; i <= 10; i++ {
			at := base.Add(time.Duration(i) * time.Minute)
			addDelivery(t, sub.SubscriptionID, DeliveryDelivered, 1, "old error", at, timePtr(at))
		}

		got, err := hooks.Get(ctx, sub.SubscriptionID)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		wantTime(t, got.LastDeliveredAt, lastDelivered)
		if got.FailedDeliveryCount != 0 || got.LastError != "" {
			t.Errorf("state = %+v, want zero failures and empty last error when the newest delivery was delivered", got)
		}
	})

	t.Run("ten failed and none delivered", func(t *testing.T) {
		sub := newSub(t, "ten-failed")
		for i := 1; i <= 10; i++ {
			addDelivery(t, sub.SubscriptionID, DeliveryFailed, 7,
				fmt.Sprintf("failure %d", i), base.Add(time.Duration(i)*time.Minute), nil)
		}

		got, err := hooks.Get(ctx, sub.SubscriptionID)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if got.LastDeliveredAt != nil {
			t.Errorf("lastDeliveredAt = %v, want nil", got.LastDeliveredAt)
		}
		if got.FailedDeliveryCount != 10 {
			t.Errorf("failedDeliveryCount = %d, want 10", got.FailedDeliveryCount)
		}
		if got.LastError != "failure 10" {
			t.Errorf("lastError = %q, want the newest failed delivery's error", got.LastError)
		}
	})

	t.Run("failed then delivered then failed restarts the count", func(t *testing.T) {
		sub := newSub(t, "restarts")
		addDelivery(t, sub.SubscriptionID, DeliveryFailed, 7, "before", base, nil)
		deliveredAt := base.Add(2 * time.Minute)
		addDelivery(t, sub.SubscriptionID, DeliveryDelivered, 1, "", base.Add(time.Minute), timePtr(deliveredAt))
		addDelivery(t, sub.SubscriptionID, DeliveryFailed, 7, "after", base.Add(3*time.Minute), nil)

		got, err := hooks.Get(ctx, sub.SubscriptionID)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		wantTime(t, got.LastDeliveredAt, deliveredAt)
		if got.FailedDeliveryCount != 1 {
			t.Errorf("failedDeliveryCount = %d, want 1 after the delivered delivery", got.FailedDeliveryCount)
		}
		if got.LastError != "after" {
			t.Errorf("lastError = %q, want the newest failed delivery's error", got.LastError)
		}
	})

	t.Run("pending with attempts is not a failure", func(t *testing.T) {
		sub := newSub(t, "pending-with-attempts")
		deliveredAt := base
		addDelivery(t, sub.SubscriptionID, DeliveryDelivered, 1, "", base, timePtr(deliveredAt))
		addDelivery(t, sub.SubscriptionID, DeliveryPending, 3, "HTTP 503", base.Add(time.Minute), nil)
		addDelivery(t, sub.SubscriptionID, DeliveryPending, 2, "HTTP 502", base.Add(2*time.Minute), nil)
		addDelivery(t, sub.SubscriptionID, DeliveryPending, 0, "not attempted", base.Add(3*time.Minute), nil)

		got, err := hooks.Get(ctx, sub.SubscriptionID)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if got.FailedDeliveryCount != 0 {
			t.Errorf("failedDeliveryCount = %d, want 0 because PENDING deliveries are not failures yet", got.FailedDeliveryCount)
		}
		if got.LastError != "HTTP 502" {
			t.Errorf("lastError = %q, want the newest attempted delivery's error", got.LastError)
		}
		wantTime(t, got.LastDeliveredAt, deliveredAt)
	})

	t.Run("two subscriptions do not mix", func(t *testing.T) {
		failing := newSub(t, "failing")
		healthy := newSub(t, "healthy")
		addDelivery(t, failing.SubscriptionID, DeliveryFailed, 7, "failing one", base, nil)
		addDelivery(t, failing.SubscriptionID, DeliveryFailed, 7, "failing two", base.Add(time.Minute), nil)
		healthyDelivered := base.Add(5 * time.Minute)
		addDelivery(t, healthy.SubscriptionID, DeliveryDelivered, 1, "", base.Add(4*time.Minute), timePtr(healthyDelivered))

		for _, tc := range []struct {
			name string
			id   uuid.UUID
		}{{"failing", failing.SubscriptionID}, {"healthy", healthy.SubscriptionID}} {
			got, err := hooks.Get(ctx, tc.id)
			if err != nil {
				t.Fatalf("get %s: %v", tc.name, err)
			}
			switch tc.name {
			case "failing":
				if got.LastDeliveredAt != nil || got.FailedDeliveryCount != 2 || got.LastError != "failing two" {
					t.Errorf("failing subscription state = %+v, want nil lastDeliveredAt, 2 failures and its newest error", got)
				}
			case "healthy":
				wantTime(t, got.LastDeliveredAt, healthyDelivered)
				if got.FailedDeliveryCount != 0 || got.LastError != "" {
					t.Errorf("healthy subscription state = %+v, want zero failures and empty last error", got)
				}
			}
		}

		listed, err := hooks.List(ctx)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		byID := make(map[uuid.UUID]WebhookSubscription, len(listed))
		for _, sub := range listed {
			byID[sub.SubscriptionID] = sub
		}
		if got := byID[failing.SubscriptionID]; got.LastDeliveredAt != nil ||
			got.FailedDeliveryCount != 2 || got.LastError != "failing two" {
			t.Errorf("listed failing subscription state = %+v, want its own failures", got)
		}
		if got := byID[healthy.SubscriptionID]; got.LastDeliveredAt == nil ||
			!got.LastDeliveredAt.Equal(healthyDelivered) || got.FailedDeliveryCount != 0 || got.LastError != "" {
			t.Errorf("listed healthy subscription state = %+v, want its own delivered time only", got)
		}
	})

	t.Run("update answers the derived state", func(t *testing.T) {
		sub := newSub(t, "update-state")
		deliveredAt := base.Add(2 * time.Minute)
		addDelivery(t, sub.SubscriptionID, DeliveryDelivered, 1, "", base, timePtr(deliveredAt))
		addDelivery(t, sub.SubscriptionID, DeliveryFailed, 7, "newest error", base.Add(time.Minute), nil)

		got, err := hooks.Update(ctx, sub.SubscriptionID, WebhookSubscriptionWrite{
			Name: "renamed", URL: "https://hooks.example.com/cdr", IsEnabled: true,
		})
		if err != nil {
			t.Fatalf("update: %v", err)
		}
		wantTime(t, got.LastDeliveredAt, deliveredAt)
		if got.FailedDeliveryCount != 1 || got.LastError != "newest error" {
			t.Errorf("updated state = %+v, want the subscription's derived state", got)
		}
	})
}
