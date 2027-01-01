// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/rasonyang/ai-native-callcenter/internal/campaign"
	"github.com/rasonyang/ai-native-callcenter/internal/store/queries"
)

// Delivery statuses. SCREAMING_SNAKE and byte-identical to the column's CHECK,
// to the contract's enum and to what the screen renders.
const (
	DeliveryPending   = "PENDING"
	DeliveryDelivered = "DELIVERED"
	DeliveryFailed    = "FAILED"
)

// WebhookFilter is which finished calls a subscription wants.
//
// A field left empty does not constrain; a field with values requires the
// CDR's own to be one of them; the fields are ANDed. The zero value therefore
// means "every call", which is what an operator who names no filter means.
//
// Deliberately a fixed set of fields rather than an expression language. The
// keys are checked when a subscription is written, so a filter that can never
// match is refused at creation instead of being discovered months later as a
// customer receiving silence (design 09 §5).
type WebhookFilter struct {
	CallType    []string    `json:"callType,omitempty"`
	DID         []string    `json:"did,omitempty"`
	QueueID     []uuid.UUID `json:"queueId,omitempty"`
	Status      []string    `json:"status,omitempty"`
	IsContained []bool      `json:"isContained,omitempty"`
	CampaignID  []uuid.UUID `json:"campaignId,omitempty"`
	// LeadIntent is matched against the lead the call ends up with, so it also
	// decides a first delivery held for a verdict (enqueueFor).
	LeadIntent []campaign.LeadIntent `json:"leadIntent,omitempty"`
}

// webhookFilterKeys is that closed list, spelled as it travels on the wire.
//
// It must match the properties of the WebhookFilter schema in
// docs/openapi.json, which declares `additionalProperties: false`; the
// contract states the closed list and this is what enforces it at runtime.
// TestTheFilterKeysAreTheOnesTheContractDeclares joins the two.
var webhookFilterKeys = []string{"callType", "did", "queueId", "status", "isContained", "campaignId", "leadIntent"}

func WebhookFilterKeys() []string { return slices.Clone(webhookFilterKeys) }

// UnknownWebhookFilterKeys returns those of keys that are not filter keys, in
// the order given. An empty result means every key named a real field.
//
// A caller that reports one key reports the first: the keys of a decoded JSON
// object have no order of their own, so sort them before asking if the answer
// has to be the same twice.
func UnknownWebhookFilterKeys(keys []string) []string {
	var unknown []string
	for _, key := range keys {
		if !slices.Contains(webhookFilterKeys, key) {
			unknown = append(unknown, key)
		}
	}
	return unknown
}

// Matches reports whether this call is one the subscription asked for.
func (f WebhookFilter) Matches(cdr CDR) bool {
	if len(f.CallType) > 0 && !slices.Contains(f.CallType, cdr.CallType) {
		return false
	}
	if len(f.DID) > 0 && !slices.Contains(f.DID, cdr.DID) {
		return false
	}
	if len(f.Status) > 0 && !slices.Contains(f.Status, cdr.Status) {
		return false
	}
	if len(f.IsContained) > 0 && !slices.Contains(f.IsContained, cdr.IsContained) {
		return false
	}
	// A call placed for no campaign matches no campaign filter, as with queues.
	if len(f.CampaignID) > 0 {
		if cdr.CampaignID == nil || !slices.Contains(f.CampaignID, *cdr.CampaignID) {
			return false
		}
	}
	if !f.matchesLead(cdr) {
		return false
	}
	if len(f.QueueID) > 0 {
		// A call that never reached a queue matches no queue filter. Said
		// explicitly rather than left to a nil dereference.
		if cdr.QueueID == nil || !slices.Contains(f.QueueID, *cdr.QueueID) {
			return false
		}
	}
	return true
}

// matchesLead reports whether the filter's leadIntent, if it names any, lists
// the call's lead. A call that holds no lead matches none, NONE included.
func (f WebhookFilter) matchesLead(cdr CDR) bool {
	return len(f.LeadIntent) == 0 || slices.Contains(f.LeadIntent, cdr.LeadIntent)
}

// WebhookSubscription is a place finished calls are delivered to.
//
// AuthToken is the customer's own credential and travels outward; it is never
// served to a client, which is why the API type carries HasAuthToken instead.
type WebhookSubscription struct {
	SubscriptionID uuid.UUID     `json:"subscriptionId"`
	Name           string        `json:"name"`
	URL            string        `json:"url"`
	Filter         WebhookFilter `json:"filter"`
	AuthToken      string        `json:"-"`
	IsEnabled      bool          `json:"isEnabled"`
	CreatedAt      time.Time     `json:"createdAt"`
	UpdatedAt      time.Time     `json:"updatedAt"`
	// Delivery state is derived from the kept deliveries when read (design 09
	// §15), never stored on the subscription.
	LastDeliveredAt     *time.Time `json:"lastDeliveredAt"`
	FailedDeliveryCount int        `json:"failedDeliveryCount"`
	LastError           string     `json:"lastError"`
}

// WebhookDelivery is one attempt-set at telling one subscription about one
// revision of one call.
type WebhookDelivery struct {
	DeliveryID     uuid.UUID `json:"deliveryId"`
	SubscriptionID uuid.UUID `json:"subscriptionId"`
	CallID         uuid.UUID `json:"callId"`
	Revision       int       `json:"revision"`
	Payload        []byte    `json:"-"`
	Status         string    `json:"status"`
	AttemptCount   int       `json:"attemptCount"`
	NextAttemptAt  time.Time `json:"nextAttemptAt"`
	LastStatusCode *int      `json:"lastStatusCode,omitempty"`
	LastError      string    `json:"lastError,omitempty"`
	CreatedAt      time.Time `json:"createdAt"`
	DeliveredAt    time.Time `json:"deliveredAt,omitzero"`
}

// WebhookStore holds subscriptions and the outbox that serves them.
type WebhookStore struct {
	q    *queries.Queries
	pool *pgxpool.Pool
}

func (s *Store) Webhooks() *WebhookStore {
	return &WebhookStore{q: s.Queries, pool: s.Pool}
}

// WebhookSubscriptionWrite is what a create or update supplies.
//
// AuthToken is a pointer so that omitted and empty are different requests:
// nil leaves the stored token alone, a pointer to "" clears it. A plain string
// could not tell them apart, and a PUT that forgot the field would silently
// disarm the subscription's credential.
type WebhookSubscriptionWrite struct {
	Name      string
	URL       string
	Filter    WebhookFilter
	AuthToken *string
	IsEnabled bool
}

func (w *WebhookStore) Create(ctx context.Context, in WebhookSubscriptionWrite) (WebhookSubscription, error) {
	filter, err := json.Marshal(in.Filter)
	if err != nil {
		return WebhookSubscription{}, fmt.Errorf("encode filter: %w", err)
	}
	var token string
	if in.AuthToken != nil {
		token = *in.AuthToken
	}
	row, err := w.q.InsertWebhookSubscription(ctx, queries.InsertWebhookSubscriptionParams{
		SubscriptionID: uuid.Must(uuid.NewV7()),
		Name:           in.Name,
		URL:            in.URL,
		Filter:         filter,
		AuthToken:      token,
		IsEnabled:      in.IsEnabled,
	})
	if err != nil {
		return WebhookSubscription{}, err
	}
	return webhookSubscriptionFrom(row)
}

func (w *WebhookStore) Update(ctx context.Context, id uuid.UUID, in WebhookSubscriptionWrite) (WebhookSubscription, error) {
	filter, err := json.Marshal(in.Filter)
	if err != nil {
		return WebhookSubscription{}, fmt.Errorf("encode filter: %w", err)
	}
	if _, err := w.q.UpdateWebhookSubscription(ctx, queries.UpdateWebhookSubscriptionParams{
		SubscriptionID: id,
		Name:           in.Name,
		URL:            in.URL,
		Filter:         filter,
		IsEnabled:      in.IsEnabled,
		AuthToken:      in.AuthToken,
	}); err != nil {
		return WebhookSubscription{}, err
	}
	return w.Get(ctx, id)
}

func (w *WebhookStore) Delete(ctx context.Context, id uuid.UUID) (bool, error) {
	n, err := w.q.DeleteWebhookSubscription(ctx, id)
	return n > 0, err
}

func (w *WebhookStore) Get(ctx context.Context, id uuid.UUID) (WebhookSubscription, error) {
	row, err := w.q.GetWebhookSubscription(ctx, id)
	if err != nil {
		return WebhookSubscription{}, err
	}
	return webhookSubscriptionWithState(queries.WebhookSubscription{
		SubscriptionID: row.SubscriptionID,
		Name:           row.Name,
		URL:            row.URL,
		Filter:         row.Filter,
		AuthToken:      row.AuthToken,
		IsEnabled:      row.IsEnabled,
		CreatedAt:      row.CreatedAt,
		UpdatedAt:      row.UpdatedAt,
	}, row.LastDeliveredAt, row.FailedDeliveryCount, row.LastError)
}

func (w *WebhookStore) List(ctx context.Context) ([]WebhookSubscription, error) {
	rows, err := w.q.ListWebhookSubscriptions(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]WebhookSubscription, 0, len(rows))
	for _, row := range rows {
		sub, err := webhookSubscriptionWithState(queries.WebhookSubscription{
			SubscriptionID: row.SubscriptionID,
			Name:           row.Name,
			URL:            row.URL,
			Filter:         row.Filter,
			AuthToken:      row.AuthToken,
			IsEnabled:      row.IsEnabled,
			CreatedAt:      row.CreatedAt,
			UpdatedAt:      row.UpdatedAt,
		}, row.LastDeliveredAt, row.FailedDeliveryCount, row.LastError)
		if err != nil {
			return nil, err
		}
		out = append(out, sub)
	}
	return out, nil
}

// Deliveries lists a subscription's recent attempts, newest first.
func (w *WebhookStore) Deliveries(ctx context.Context, id uuid.UUID, limit int) ([]WebhookDelivery, error) {
	rows, err := w.q.ListWebhookDeliveries(ctx, queries.ListWebhookDeliveriesParams{
		SubscriptionID: id,
		Limit:          int32(limit),
	})
	if err != nil {
		return nil, err
	}
	out := make([]WebhookDelivery, 0, len(rows))
	for _, row := range rows {
		out = append(out, webhookDeliveryFrom(row))
	}
	return out, nil
}

// Endpoint answers where a delivery goes and what credential it carries. Read
// at delivery time rather than frozen with the payload, because an operator
// correcting a mistyped URL must not have to wait out the retries of every
// delivery already queued against the old one.
func (w *WebhookStore) Endpoint(ctx context.Context, id uuid.UUID) (url, token string, err error) {
	row, err := w.q.WebhookSubscriptionURLAndToken(ctx, id)
	if err != nil {
		return "", "", err
	}
	return row.URL, row.AuthToken, nil
}

// ClaimDue takes up to n deliveries that are due, marking them attempted so no
// other claim can take them.
func (w *WebhookStore) ClaimDue(ctx context.Context, n int) ([]WebhookDelivery, error) {
	rows, err := w.q.ClaimDueWebhookDeliveries(ctx, int32(n))
	if err != nil {
		return nil, err
	}
	out := make([]WebhookDelivery, 0, len(rows))
	for _, row := range rows {
		out = append(out, webhookDeliveryFrom(row))
	}
	return out, nil
}

// ErrWebhookAttemptSuperseded is returned when a settle matched no row: the
// delivery is no longer PENDING at the attempt the caller claimed. Nothing was
// changed.
var ErrWebhookAttemptSuperseded = errors.New("webhook delivery attempt superseded")

// MarkDelivered settles the claimed attempt as delivered. attempt is the
// AttemptCount the claim returned.
func (w *WebhookStore) MarkDelivered(ctx context.Context, id uuid.UUID, attempt, statusCode int) error {
	code := int32(statusCode)
	n, err := w.q.MarkWebhookDelivered(ctx, queries.MarkWebhookDeliveredParams{
		DeliveryID: id, AttemptCount: int32(attempt), LastStatusCode: &code,
	})
	return settled(n, err)
}

// Reschedule moves the claimed attempt's next try to at. attempt is the
// AttemptCount the claim returned.
func (w *WebhookStore) Reschedule(ctx context.Context, id uuid.UUID, attempt int, at time.Time, statusCode int, reason string) error {
	var code *int32
	if statusCode > 0 {
		c := int32(statusCode)
		code = &c
	}
	n, err := w.q.RescheduleWebhookDelivery(ctx, queries.RescheduleWebhookDeliveryParams{
		DeliveryID: id, AttemptCount: int32(attempt), NextAttemptAt: stamp(at), LastStatusCode: code, LastError: reason,
	})
	return settled(n, err)
}

// MarkFailed gives up on the claimed attempt's delivery. attempt is the
// AttemptCount the claim returned.
func (w *WebhookStore) MarkFailed(ctx context.Context, id uuid.UUID, attempt, statusCode int, reason string) error {
	var code *int32
	if statusCode > 0 {
		c := int32(statusCode)
		code = &c
	}
	n, err := w.q.MarkWebhookFailed(ctx, queries.MarkWebhookFailedParams{
		DeliveryID: id, AttemptCount: int32(attempt), LastStatusCode: code, LastError: reason,
	})
	return settled(n, err)
}

func settled(rows int64, err error) error {
	if err != nil {
		return err
	}
	if rows == 0 {
		return ErrWebhookAttemptSuperseded
	}
	return nil
}

// Sweep removes settled deliveries past their own window. PENDING is never
// swept: a delivery still owed is work, not history.
func (w *WebhookStore) Sweep(ctx context.Context, deliveredBefore, failedBefore time.Time) (int64, error) {
	return w.q.SweepWebhookDeliveries(ctx, queries.SweepWebhookDeliveriesParams{
		CreatedAt:   stamp(deliveredBefore),
		CreatedAt_2: stamp(failedBefore),
	})
}

// enqueueFor queues this call for every enabled subscription that wants it,
// inside the caller's transaction. The filter chooses the calls a subscription
// is told of, not the revisions: one that has a delivery for this call gets
// every later row, matching or not, or it would keep a row that is no longer
// true (#1042). The exception is a first delivery nobody was sent: it is
// dropped when the filter names leadIntent and the call's lead is not listed.
//
// Otherwise two outcomes per subscription (design 09 §2.1). A delivery that has never
// been attempted is PENDING with attempt_count 0 and has its payload replaced,
// so the customer only ever hears the corrected story. Anything else enqueues
// the next revision under a new delivery_id: no row yet, one already DELIVERED
// or FAILED, or one PENDING but attempted (ReplacePendingWebhookDelivery says
// why, #445). That earlier delivery is not retired: it keeps its own retry
// schedule, and a receiver that follows last-revision-wins discards the lower
// revision whatever order they arrive.
//
// hold, when set, is when what is written is first due: a call whose lead a
// text model is still judging waits for the verdict, at most until then
// (design 10 section 11.1). Nil is now, which is also how a verdict releases
// a held delivery.
func enqueueFor(ctx context.Context, q *queries.Queries, cdr CDR, hold *time.Time) error {
	subs, err := q.EnabledWebhookSubscriptions(ctx, cdr.CallID)
	if err != nil {
		return fmt.Errorf("read subscriptions: %w", err)
	}
	if len(subs) == 0 {
		return nil
	}
	payload, err := json.Marshal(cdr)
	if err != nil {
		return fmt.Errorf("encode cdr: %w", err)
	}
	var due pgtype.Timestamptz
	if hold != nil {
		due = stamp(*hold)
	}

	for _, sub := range subs {
		var filter WebhookFilter
		if len(sub.Filter) > 0 {
			if err := json.Unmarshal(sub.Filter, &filter); err != nil {
				// A filter that cannot be read is not a reason to lose the
				// call: it is refused at write time, so this can only be a
				// row edited outside the application.
				return fmt.Errorf("decode filter of %s: %w", sub.SubscriptionID, err)
			}
		}
		if !sub.HasDelivery && !filter.Matches(cdr) {
			continue
		}
		// A first delivery nobody has been sent is decided by the lead the call
		// holds now: a declared HIGH whose verdict made it NONE is not sent to
		// a subscription on ["HIGH"]. Once one was attempted, none is dropped
		// and the subscription hears of the change (#1042).
		if sub.HasDelivery && !filter.matchesLead(cdr) {
			dropped, err := q.DropUnsentWebhookDelivery(ctx, queries.DropUnsentWebhookDeliveryParams{
				SubscriptionID: sub.SubscriptionID,
				CallID:         cdr.CallID,
			})
			if err != nil {
				return fmt.Errorf("drop unsent delivery: %w", err)
			}
			if dropped > 0 {
				continue
			}
		}
		replaced, err := q.ReplacePendingWebhookDelivery(ctx, queries.ReplacePendingWebhookDeliveryParams{
			SubscriptionID: sub.SubscriptionID,
			CallID:         cdr.CallID,
			Payload:        payload,
			NextAttemptAt:  due,
		})
		if err == nil {
			_ = replaced
			continue
		}
		if err != pgx.ErrNoRows {
			return fmt.Errorf("replace pending delivery: %w", err)
		}
		if _, err := q.EnqueueWebhookDelivery(ctx, queries.EnqueueWebhookDeliveryParams{
			DeliveryID:     uuid.Must(uuid.NewV7()),
			SubscriptionID: sub.SubscriptionID,
			CallID:         cdr.CallID,
			Payload:        payload,
			NextAttemptAt:  due,
		}); err != nil && err != pgx.ErrNoRows {
			// ErrNoRows is ON CONFLICT DO NOTHING: another writer got there
			// first with this revision, which is the race the constraint
			// exists to settle. Nothing is lost and nothing is duplicated.
			return fmt.Errorf("enqueue delivery: %w", err)
		}
	}
	return nil
}

func webhookSubscriptionFrom(row queries.WebhookSubscription) (WebhookSubscription, error) {
	return webhookSubscriptionWithState(row, pgtype.Timestamptz{}, 0, "")
}

func webhookSubscriptionWithState(row queries.WebhookSubscription, lastDeliveredAt pgtype.Timestamptz, failedDeliveryCount int64, lastError string) (WebhookSubscription, error) {
	var filter WebhookFilter
	if len(row.Filter) > 0 {
		if err := json.Unmarshal(row.Filter, &filter); err != nil {
			return WebhookSubscription{}, fmt.Errorf("decode filter: %w", err)
		}
	}
	sub := WebhookSubscription{
		SubscriptionID:      row.SubscriptionID,
		Name:                row.Name,
		URL:                 row.URL,
		Filter:              filter,
		AuthToken:           row.AuthToken,
		IsEnabled:           row.IsEnabled,
		CreatedAt:           row.CreatedAt.Time,
		UpdatedAt:           row.UpdatedAt.Time,
		FailedDeliveryCount: int(failedDeliveryCount),
		LastError:           lastError,
	}
	if lastDeliveredAt.Valid {
		at := lastDeliveredAt.Time
		sub.LastDeliveredAt = &at
	}
	return sub, nil
}

func webhookDeliveryFrom(row queries.WebhookDelivery) WebhookDelivery {
	d := WebhookDelivery{
		DeliveryID:     row.DeliveryID,
		SubscriptionID: row.SubscriptionID,
		CallID:         row.CallID,
		Revision:       int(row.Revision),
		Payload:        row.Payload,
		Status:         row.Status,
		AttemptCount:   int(row.AttemptCount),
		NextAttemptAt:  row.NextAttemptAt.Time,
		LastError:      row.LastError,
		CreatedAt:      row.CreatedAt.Time,
		DeliveredAt:    row.DeliveredAt.Time,
	}
	if row.LastStatusCode != nil {
		code := int(*row.LastStatusCode)
		d.LastStatusCode = &code
	}
	return d
}

// txFor runs fn inside one transaction, rolling back on any error.
func txFor(ctx context.Context, pool *pgxpool.Pool, fn func(*queries.Queries) error) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := fn(queries.New(tx)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
