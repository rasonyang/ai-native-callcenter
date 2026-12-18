// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/egress"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

func discard() *slog.Logger { return slog.New(slog.DiscardHandler) }

// newWorker is New with a connection pool of its own. The worker's client
// otherwise uses http.DefaultTransport, which every parallel test in the
// package shares, and httptest.Server.Close calls
// http.DefaultTransport.CloseIdleConnections: one test closing its server
// breaks a connection another test is about to post on ("transport
// connection broken: http: CloseIdleConnections called"), and a POST on a
// reused connection is not retried. A pool of its own keeps a test's outcome
// a function of its own server only.
func newWorker(t *testing.T, st Store, m Metrics) *Worker {
	t.Helper()
	return newWorkerLogging(t, st, m, discard())
}

// newWorkerLogging is newWorker with a logger, for the tests that assert what
// an operator is told. Its transport is the worker's own, cloned and dialling
// through the worker's dialer, so a test that replaces the dialer's Resolver
// or Connect still has the policy applied.
func newWorkerLogging(t *testing.T, st Store, m Metrics, log *slog.Logger) *Worker {
	t.Helper()
	w := New(st, m, log)
	tr := w.client.Transport.(*http.Transport).Clone()
	tr.DialContext = w.dialer.DialContext
	t.Cleanup(tr.CloseIdleConnections)
	w.client.Transport = tr
	return w
}

// fakeStore is the outbox, in memory, recording how each delivery settled.
type fakeStore struct {
	mu    sync.Mutex
	due   []store.WebhookDelivery
	url   string
	token string
	// urls overrides url per subscription, for the tests that need two
	// customers with two endpoints.
	urls        map[uuid.UUID]string
	delivered   map[uuid.UUID]int
	failed      map[uuid.UUID]string
	rescheduled map[uuid.UUID]time.Time
	// reasons keeps why each delivery was rescheduled or failed, so an
	// assertion that a delivery was not marked delivered can say why.
	reasons map[uuid.UUID]string
	// codes keeps the status code each rescheduled or failed delivery was
	// settled with (last_status_code).
	codes map[uuid.UUID]int
	// deliveredCh announces each settled delivery, so a test can wait on
	// progress instead of sleeping and hoping.
	deliveredCh chan uuid.UUID
}

func newFakeStore(url, token string, due ...store.WebhookDelivery) *fakeStore {
	return &fakeStore{
		due: due, url: url, token: token,
		urls:        map[uuid.UUID]string{},
		delivered:   map[uuid.UUID]int{},
		failed:      map[uuid.UUID]string{},
		rescheduled: map[uuid.UUID]time.Time{},
		reasons:     map[uuid.UUID]string{},
		codes:       map[uuid.UUID]int{},
		deliveredCh: make(chan uuid.UUID, 256),
	}
}

func (f *fakeStore) ClaimDue(context.Context, int) ([]store.WebhookDelivery, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.due
	f.due = nil
	return out, nil
}

func (f *fakeStore) Endpoint(_ context.Context, subscriptionID uuid.UUID) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if url, ok := f.urls[subscriptionID]; ok {
		return url, f.token, nil
	}
	return f.url, f.token, nil
}

func (f *fakeStore) MarkDelivered(_ context.Context, id uuid.UUID, _ int, code int) error {
	f.mu.Lock()
	f.delivered[id] = code
	f.mu.Unlock()
	select {
	case f.deliveredCh <- id:
	default:
	}
	return nil
}

// whyNot is the recorded reason a delivery was rescheduled or failed instead
// of delivered, for a failure message.
func (f *fakeStore) whyNot(id uuid.UUID) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r, ok := f.reasons[id]; ok {
		return r
	}
	return "no settlement was recorded at all"
}

// deliveredCount is how many deliveries have been marked so far.
func (f *fakeStore) deliveredCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.delivered)
}

func (f *fakeStore) Reschedule(_ context.Context, id uuid.UUID, _ int, at time.Time, code int, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rescheduled[id] = at
	f.codes[id] = code
	f.reasons[id] = reason
	return nil
}

func (f *fakeStore) MarkFailed(_ context.Context, id uuid.UUID, _ int, code int, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.codes[id] = code
	f.failed[id] = reason
	f.reasons[id] = reason
	return nil
}

func pending(attempt int) store.WebhookDelivery {
	return pendingFor(uuid.Must(uuid.NewV7()), attempt)
}

// pendingFor is pending for a named subscription, for the tests about what one
// subscription is subjected to.
func pendingFor(subscriptionID uuid.UUID, attempt int) store.WebhookDelivery {
	return store.WebhookDelivery{
		DeliveryID:     uuid.Must(uuid.NewV7()),
		SubscriptionID: subscriptionID,
		CallID:         uuid.Must(uuid.NewV7()),
		Revision:       1,
		Payload:        json.RawMessage(`{"callId":"c-1","talkSec":40}`),
		Status:         store.DeliveryPending,
		AttemptCount:   attempt,
	}
}

// What the customer's endpoint actually receives. The wrapper and the headers
// are the contract with somebody else's code, so they are asserted rather than
// assumed.
func TestWhatTheCustomersEndpointReceives(t *testing.T) {
	t.Parallel()
	var (
		gotAuth string
		gotID   string
		gotType string
		gotBody []byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotID = r.Header.Get("X-AICC-Webhook-Id")
		gotType = r.Header.Get("Content-Type")
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	d := pending(1)
	st := newFakeStore(srv.URL, "their-token", d)
	newWorker(t, st, nil).drain(t.Context())

	if code, ok := st.delivered[d.DeliveryID]; !ok || code != http.StatusOK {
		t.Fatalf("delivered = %d, ok = %v, want 200; settled instead as: %s",
			code, ok, st.whyNot(d.DeliveryID))
	}
	// Their credential, not ours. This deployment's own API keys point the
	// other way and must
	// never travel outward.
	if gotAuth != "Bearer their-token" {
		t.Errorf("Authorization = %q, want the subscription's own token", gotAuth)
	}
	if gotID != d.DeliveryID.String() {
		t.Errorf("X-AICC-Webhook-Id = %q, want the delivery id — it is the receiver's "+
			"deduplication key", gotID)
	}
	if gotType != "application/json" {
		t.Errorf("Content-Type = %q", gotType)
	}

	var body struct {
		DeliveryID uuid.UUID       `json:"deliveryId"`
		Revision   int             `json:"revision"`
		Attempt    int             `json:"attempt"`
		CDR        json.RawMessage `json:"cdr"`
	}
	if err := json.Unmarshal(gotBody, &body); err != nil {
		t.Fatalf("body: %v (%s)", err, gotBody)
	}
	if body.DeliveryID != d.DeliveryID || body.Revision != 1 {
		t.Errorf("body = %+v, want the delivery's own id and revision", body)
	}
	// The CDR is passed through as stored rather than re-encoded, so what the
	// customer receives is what the ledger holds.
	if string(body.CDR) != `{"callId":"c-1","talkSec":40}` {
		t.Errorf("cdr = %s, want the stored row verbatim", body.CDR)
	}
}

// A subscription with no token presents none, rather than sending an empty
// bearer that a receiver would have to special-case.
func TestNoTokenMeansNoAuthorizationHeader(t *testing.T) {
	t.Parallel()
	var had bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, had = r.Header["Authorization"]
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	d := pending(1)
	newWorker(t, newFakeStore(srv.URL, "", d), nil).drain(t.Context())
	if had {
		t.Error("an Authorization header was sent for a subscription with no token")
	}
}

// Anything but 2xx is retried on the schedule, and the wait is indexed by the
// attempt that just failed — so a first failure waits the first interval
// (10 s), not the second (#446).
func TestAFailedAttemptIsRescheduledOnTheSchedule(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	d := pending(1)
	st := newFakeStore(srv.URL, "t", d)
	w := newWorker(t, st, nil)
	base := time.Date(2026, 8, 26, 10, 0, 0, 0, time.UTC)
	w.now = func() time.Time { return base }
	w.drain(t.Context())

	at, ok := st.rescheduled[d.DeliveryID]
	if !ok {
		t.Fatal("a 500 was not retried at all")
	}
	if want := base.Add(Backoff[0]); !at.Equal(want) {
		t.Errorf("next attempt at %v, want %v — attempt %d indexes the wait before the next try",
			at, want, d.AttemptCount)
	}
	if _, failed := st.failed[d.DeliveryID]; failed {
		t.Error("one failure gave up on the delivery")
	}
}

// The schedule's length is the cap. Running off the end is what ends a
// delivery, and it is announced: a metric for the dashboard, a WARN for the
// operator with the customer on the phone.
func TestRunningOutOfAttemptsFailsTheDeliveryAndSaysSo(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()

	d := pending(MaxAttempts) // the last attempt allowed
	st := newFakeStore(srv.URL, "t", d)
	counted := &countingMetrics{}
	newWorker(t, st, counted).drain(t.Context())

	if _, ok := st.failed[d.DeliveryID]; !ok {
		t.Fatalf("the delivery was not failed after %d attempts", d.AttemptCount)
	}
	if _, ok := st.rescheduled[d.DeliveryID]; ok {
		t.Error("it was rescheduled past the end of the schedule")
	}
	if counted.failed != 1 {
		t.Errorf("failures counted = %d, want 1 — a dashboard is how anybody notices",
			counted.failed)
	}
}

// An endpoint that cannot be reached at all is a failure like any other. A
// transport error carries no status code, and the delivery must still settle
// rather than being claimed and forgotten.
func TestAnUnreachableEndpointIsRetriedLikeAnyOtherFailure(t *testing.T) {
	t.Parallel()
	d := pending(1)
	// A port nothing is listening on.
	st := newFakeStore("http://127.0.0.1:1/hook", "t", d)
	w := newWorker(t, st, nil)
	w.drain(t.Context())

	if _, ok := st.rescheduled[d.DeliveryID]; !ok {
		t.Error("a connection refused left the delivery neither retried nor failed")
	}
}

// A 2xx that is not 200 is still success. A receiver answering 204 has taken
// the delivery, and retrying it would post them a duplicate.
func TestEveryTwoHundredIsSuccess(t *testing.T) {
	t.Parallel()
	// No socket at all: the worker's client gets a transport that answers
	// with the status under test. Classifying a status is not about
	// networking, and a real server per code on the shared default transport
	// failed in CI when a parallel test's server Close broke the connection
	// mid-request (see newWorker), which read as "HTTP 201 was treated as a
	// failure". The wire path is covered by the tests above.
	for _, code := range []int{200, 201, 202, 204} {
		d := pending(1)
		st := newFakeStore("http://receiver.invalid/hook", "t", d)
		w := New(st, nil, discard())
		w.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: code,
				Body:       io.NopCloser(strings.NewReader("")),
				Header:     http.Header{},
			}, nil
		})
		w.drain(t.Context())

		st.mu.Lock()
		got, ok := st.delivered[d.DeliveryID]
		st.mu.Unlock()
		if !ok {
			t.Errorf("HTTP %d (attempt %d) was treated as a failure, want delivered; settled as: %s",
				code, d.AttemptCount, st.whyNot(d.DeliveryID))
		} else if got != code {
			t.Errorf("HTTP %d was recorded as %d", code, got)
		}
	}
}

// roundTripFunc is an http.RoundTripper that never touches the network.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A backlog here must not arrive at one customer as a burst. Ten deliveries
// for one subscription are worked concurrently — the point of the fan-out —
// but never more than PerSubscriptionConcurrency of them are in flight at the
// endpoint at once.
func TestOneSubscriptionIsNeverHitByMoreThanTheCap(t *testing.T) {
	t.Parallel()
	var (
		mu       sync.Mutex
		inFlight int
		peak     int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		inFlight++
		if inFlight > peak {
			peak = inFlight
		}
		mu.Unlock()
		// Wide enough that overlapping requests really do overlap; without it
		// a fast handler could serialise by luck and prove nothing.
		time.Sleep(50 * time.Millisecond)
		mu.Lock()
		inFlight--
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	sub := uuid.Must(uuid.NewV7())
	const count = 10
	due := make([]store.WebhookDelivery, 0, count)
	for range count {
		due = append(due, pendingFor(sub, 1))
	}
	st := newFakeStore(srv.URL, "t", due...)
	newWorker(t, st, nil).drain(t.Context())

	mu.Lock()
	got := peak
	mu.Unlock()
	if got > PerSubscriptionConcurrency {
		t.Errorf("peak in flight = %d, want at most %d — a backlog here is not the "+
			"customer's problem to absorb", got, PerSubscriptionConcurrency)
	}
	if got < 2 {
		t.Errorf("peak in flight = %d, want more than one — the cap bounds the fan-out, "+
			"it does not serialise it", got)
	}
	if n := st.deliveredCount(); n != count {
		t.Errorf("delivered = %d, want %d", n, count)
	}
}

// The cap is per subscription, so one wedged receiver holds up only its own
// deliveries. B's endpoint is answered in full while A's is still hanging.
func TestASlowSubscriberDoesNotHoldUpAnotherOne(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer slow.Close()
	quick := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer quick.Close()

	// One more than the cap each, so both subscriptions have a delivery that
	// has to wait for a slot.
	const each = PerSubscriptionConcurrency + 1
	subA, subB := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	var due []store.WebhookDelivery
	quickIDs := map[uuid.UUID]bool{}
	for range each {
		due = append(due, pendingFor(subA, 1))
		d := pendingFor(subB, 1)
		quickIDs[d.DeliveryID] = true
		due = append(due, d)
	}
	st := newFakeStore(slow.URL, "t", due...)
	st.urls[subB] = quick.URL

	drained := make(chan struct{})
	go func() {
		defer close(drained)
		newWorker(t, st, nil).drain(t.Context())
	}()

	// Every one of B's deliveries settles while A is still hanging.
	for i := range each {
		select {
		case id := <-st.deliveredCh:
			if !quickIDs[id] {
				t.Errorf("delivery %v settled, but the blocked subscription's deliveries "+
					"cannot have", id)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("only %d of %d deliveries to the responsive subscription got through "+
				"while the other one was blocked", i, each)
		}
	}

	close(release)
	select {
	case <-drained:
	case <-time.After(10 * time.Second):
		t.Fatal("drain did not finish after the slow subscriber answered")
	}
	if n := st.deliveredCount(); n != 2*each {
		t.Errorf("delivered = %d, want %d", n, 2*each)
	}
}

// lockedBuffer is a log sink the worker's goroutines and the test can share.
type lockedBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// redirectingServer answers /old with the given redirect to /new, and /new
// with 200, counting how often /new was reached.
func redirectingServer(t *testing.T, code int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/old":
			http.Redirect(w, r, "/new", code)
		case "/new":
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// A redirect is a failed attempt, not a delivery. Go's client would turn the
// redirected POST into a body-less GET, and the page it lands on answering
// 2xx would mark a delivery the subscriber never received as DELIVERED.
func TestARedirectIsAFailedAttemptAndIsNotFollowed(t *testing.T) {
	t.Parallel()
	for _, code := range []int{301, 302, 303, 307, 308} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			t.Parallel()
			srv, hits := redirectingServer(t, code)

			// The control: the target accepts a delivery posted straight to it.
			ctl := pending(1)
			ctlStore := newFakeStore(srv.URL+"/new", "t", ctl)
			newWorker(t, ctlStore, nil).drain(t.Context())
			if _, ok := ctlStore.delivered[ctl.DeliveryID]; !ok {
				t.Fatalf("the control delivery to /new was not delivered: %s", ctlStore.whyNot(ctl.DeliveryID))
			}
			hits.Store(0)

			d := pending(1)
			st := newFakeStore(srv.URL+"/old", "t", d)
			w := newWorker(t, st, nil)
			base := time.Date(2026, 8, 26, 10, 0, 0, 0, time.UTC)
			w.now = func() time.Time { return base }
			w.drain(t.Context())

			if _, ok := st.delivered[d.DeliveryID]; ok {
				t.Fatalf("a %d was recorded as delivered", code)
			}
			at, ok := st.rescheduled[d.DeliveryID]
			if !ok {
				t.Fatalf("a %d was not rescheduled: %s", code, st.whyNot(d.DeliveryID))
			}
			if want := base.Add(Backoff[0]); !at.Equal(want) {
				t.Errorf("next attempt at %v, want %v", at, want)
			}
			if got := st.codes[d.DeliveryID]; got != code {
				t.Errorf("recorded status code = %d, want %d", got, code)
			}
			if r := st.reasons[d.DeliveryID]; !strings.Contains(r, "redirect") {
				t.Errorf("reason %q does not say it was a redirect", r)
			}
			if _, failed := st.failed[d.DeliveryID]; failed {
				t.Error("one redirect gave up on the delivery")
			}
			if n := hits.Load(); n != 0 {
				t.Errorf("the redirect target was reached %d times, want 0", n)
			}
		})
	}
}

// A redirect on the last attempt ends the delivery like any other failure:
// FAILED with the 3xx, counted, and announced to the operator.
func TestARedirectOnTheLastAttemptFailsTheDeliveryAndSaysSo(t *testing.T) {
	t.Parallel()
	srv, _ := redirectingServer(t, http.StatusMovedPermanently)

	d := pending(MaxAttempts)
	st := newFakeStore(srv.URL+"/old", "t", d)
	counted := &countingMetrics{}
	logs := &lockedBuffer{}
	log := slog.New(slog.NewTextHandler(logs, nil))
	newWorkerLogging(t, st, counted, log).drain(t.Context())

	if _, ok := st.failed[d.DeliveryID]; !ok {
		t.Fatalf("the delivery was not failed: %s", st.whyNot(d.DeliveryID))
	}
	if _, ok := st.rescheduled[d.DeliveryID]; ok {
		t.Error("it was rescheduled past the end of the schedule")
	}
	if got := st.codes[d.DeliveryID]; got != http.StatusMovedPermanently {
		t.Errorf("recorded status code = %d, want 301", got)
	}
	counted.mu.Lock()
	failed := counted.failed
	counted.mu.Unlock()
	if failed != 1 {
		t.Errorf("failures counted = %d, want 1", failed)
	}
	out := logs.String()
	if !strings.Contains(out, "level=WARN") || !strings.Contains(out, "giving up on a webhook delivery") ||
		!strings.Contains(out, "lastStatus=301") {
		t.Errorf("no WARN with lastStatus=301 was logged:\n%s", out)
	}
}

type countingMetrics struct {
	mu        sync.Mutex
	succeeded int
	failed    int
}

func (c *countingMetrics) DeliverySucceeded(uuid.UUID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.succeeded++
}

func (c *countingMetrics) DeliveryFailed(uuid.UUID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.failed++
}

// attemptLoop plays the store's part for one delivery: each round it hands the
// worker the delivery with attempt_count incremented, as the claim does, with
// the fake clock at the previous round's next_attempt_at. It returns the waits
// the worker chose, one per rescheduled attempt, and stops when the delivery
// settles as delivered or failed.
func attemptLoop(t *testing.T, st *fakeStore, w *Worker, d store.WebhookDelivery, clock *time.Time) []time.Duration {
	t.Helper()
	var waits []time.Duration
	for attempt := 1; attempt <= MaxAttempts+3; attempt++ {
		d.AttemptCount = attempt
		st.mu.Lock()
		st.due = []store.WebhookDelivery{d}
		delete(st.rescheduled, d.DeliveryID)
		st.mu.Unlock()
		w.drain(t.Context())

		st.mu.Lock()
		at, rescheduled := st.rescheduled[d.DeliveryID]
		_, delivered := st.delivered[d.DeliveryID]
		_, failed := st.failed[d.DeliveryID]
		st.mu.Unlock()
		switch {
		case delivered || failed:
			return waits
		case !rescheduled:
			t.Fatalf("attempt %d was neither rescheduled nor settled", attempt)
		}
		waits = append(waits, at.Sub(*clock))
		*clock = at
	}
	t.Fatal("the delivery never settled")
	return nil
}

// The whole life of a delivery whose receiver never answers well: seven
// attempts, the waits written out here rather than read from Backoff so the
// test pins the design, FAILED on the seventh, and nothing sent after it (#446).
func TestADeliveryThatNeverSucceedsIsAttemptedSevenTimesOnTheSchedule(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	d := pending(0)
	st := newFakeStore(srv.URL, "t")
	w := newWorker(t, st, nil)
	clock := time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC)
	w.now = func() time.Time { return clock }

	got := attemptLoop(t, st, w, d, &clock)

	want := []time.Duration{
		10 * time.Second, time.Minute, 5 * time.Minute,
		30 * time.Minute, 2 * time.Hour, 6 * time.Hour,
	}
	if len(got) != len(want) {
		t.Fatalf("waits = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("wait after attempt %d = %v, want %v", i+1, got[i], want[i])
		}
	}
	if _, ok := st.failed[d.DeliveryID]; !ok {
		t.Fatalf("not FAILED after the seventh attempt: %s", st.whyNot(d.DeliveryID))
	}
	if n := hits.Load(); n != 7 {
		t.Errorf("the receiver was hit %d times, want 7", n)
	}

	// Well past the last wait, nothing is due and nothing is sent.
	clock = clock.Add(24 * time.Hour)
	w.drain(t.Context())
	if n := hits.Load(); n != 7 {
		t.Errorf("the receiver was hit %d times after the delivery failed, want 7", n)
	}
}

// timingOutOnce is a transport whose nth request fails the way http.Client
// reports an expired Client.Timeout (a net.Error with Timeout() true) without
// reaching the server. Waiting for a real timeout would cost the 10 s
// RequestTimeout, or a short one that flakes when the machine is loaded, and
// the worker treats the error alike either way.
type timingOutOnce struct {
	next http.RoundTripper
	n    atomic.Int32
	at   int32
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "context deadline exceeded (Client.Timeout exceeded)" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func (t *timingOutOnce) RoundTrip(r *http.Request) (*http.Response, error) {
	if t.n.Add(1) == t.at {
		return nil, timeoutErr{}
	}
	return t.next.RoundTrip(r)
}

// A receiver that fails three different ways and then recovers: 500, 503, a
// timeout, then 204. The wait after the timeout is the third step, 5 minutes,
// and the delivery ends DELIVERED on attempt 4 with that number in the body
// the receiver read (#446).
func TestADeliveryThatRecoversOnTheFourthAttemptIsDelivered(t *testing.T) {
	t.Parallel()
	var (
		mu       sync.Mutex
		hits     int
		lastBody []byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		n := hits
		mu.Unlock()
		switch n {
		case 1:
			rw.WriteHeader(http.StatusInternalServerError)
		case 2:
			rw.WriteHeader(http.StatusServiceUnavailable)
		default:
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			lastBody = b
			mu.Unlock()
			rw.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()

	d := pending(0)
	st := newFakeStore(srv.URL, "t")
	w := newWorker(t, st, nil)
	// The third attempt times out before it reaches the server.
	w.client.Transport = &timingOutOnce{next: w.client.Transport, at: 3}
	clock := time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC)
	w.now = func() time.Time { return clock }

	got := attemptLoop(t, st, w, d, &clock)

	want := []time.Duration{10 * time.Second, time.Minute, 5 * time.Minute}
	if len(got) != len(want) {
		t.Fatalf("waits = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("wait after attempt %d = %v, want %v", i+1, got[i], want[i])
		}
	}
	if _, ok := st.delivered[d.DeliveryID]; !ok {
		t.Fatalf("not delivered: %s", st.whyNot(d.DeliveryID))
	}
	mu.Lock()
	body := lastBody
	mu.Unlock()
	var sent struct {
		Attempt int `json:"attempt"`
	}
	if err := json.Unmarshal(body, &sent); err != nil {
		t.Fatalf("body: %v (%s)", err, body)
	}
	if sent.Attempt != 4 {
		t.Errorf("attempt in the delivered body = %d, want 4", sent.Attempt)
	}
}

// The cap and the schedule are one decision: a wait after every failure but the
// last.
func TestTheScheduleHasOneWaitFewerThanTheAttempts(t *testing.T) {
	t.Parallel()
	if len(Backoff) != MaxAttempts-1 {
		t.Errorf("len(Backoff) = %d, want MaxAttempts-1 = %d", len(Backoff), MaxAttempts-1)
	}
}

// fakeWebhookNet is a resolver and connector with no DNS or remote network
// behind them: names resolve to scripted addresses and every connection is
// routed to one local receiver listener.
type fakeWebhookNet struct {
	mu       sync.Mutex
	answers  map[string][][]netip.Addr
	lookups  map[string]int
	connects atomic.Int32
	receiver string
}

func newFakeWebhookNet(receiver string) *fakeWebhookNet {
	return &fakeWebhookNet{
		answers:  map[string][][]netip.Addr{},
		lookups:  map[string]int{},
		receiver: receiver,
	}
}

func (f *fakeWebhookNet) answer(host string, addrs ...string) {
	var parsed []netip.Addr
	for _, a := range addrs {
		parsed = append(parsed, netip.MustParseAddr(a))
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers[host] = append(f.answers[host], parsed)
}

func (f *fakeWebhookNet) resolve(_ context.Context, host string) ([]netip.Addr, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	answers := f.answers[host]
	if len(answers) == 0 {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	i := min(f.lookups[host], len(answers)-1)
	f.lookups[host]++
	return answers[i], nil
}

func (f *fakeWebhookNet) connect(ctx context.Context, network, _ string) (net.Conn, error) {
	f.connects.Add(1)
	var d net.Dialer
	return d.DialContext(ctx, network, f.receiver)
}

func (f *fakeWebhookNet) attach(w *Worker) {
	w.dialer.Resolver = f.resolve
	w.dialer.Connect = f.connect
}

// A delivery never connects to an address the outbound host policy always
// refuses, including a name that resolves to one and a non-canonical IP
// literal. No connection is opened, and the stored reason is the policy's own
// sentence.
func TestWebhookDeliveryRefusesForbiddenDestinationsWithoutConnecting(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer receiver.Close()

	for _, tc := range []struct {
		name, url, host, addr string
		rule                  egress.Rule
	}{
		{"IPv4 link-local", "http://169.254.169.254/hook", "169.254.169.254", "169.254.169.254", egress.RuleLinkLocal},
		{"IPv6 link-local", "http://[fe80::1]/hook", "fe80::1", "fe80::1", egress.RuleLinkLocal},
		{"cloud metadata", "http://[fd00:ec2::254]/hook", "fd00:ec2::254", "fd00:ec2::254", egress.RuleCloudMetadata},
		{"unspecified", "http://0.0.0.0/hook", "0.0.0.0", "0.0.0.0", egress.RuleUnspecified},
		{"multicast", "http://224.0.0.1/hook", "224.0.0.1", "224.0.0.1", egress.RuleMulticast},
		{"broadcast", "http://255.255.255.255/hook", "255.255.255.255", "255.255.255.255", egress.RuleMulticast},
		{"IPv4-mapped metadata", "http://[::ffff:169.254.169.254]/hook", "::ffff:169.254.169.254", "::ffff:169.254.169.254", egress.RuleLinkLocal},
		{"decimal IPv4", "http://2130706433/hook", "2130706433", "", egress.RuleNonCanonical},
		{"hex IPv4", "http://0x7f.1/hook", "0x7f.1", "", egress.RuleNonCanonical},
		{"name resolving to link-local", "http://metadata.internal/hook", "metadata.internal", "169.254.169.254", egress.RuleLinkLocal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeWebhookNet(receiver.Listener.Addr().String())
			if tc.addr != "" && tc.host != tc.addr {
				f.answer(tc.host, tc.addr)
			}
			d := pending(1)
			st := newFakeStore(tc.url, "t", d)
			w := newWorker(t, st, nil)
			f.attach(w)
			w.drain(t.Context())

			if got := f.connects.Load(); got != 0 {
				t.Errorf("connections opened = %d, want 0", got)
			}
			if got := hits.Load(); got != 0 {
				t.Errorf("receiver hit %d times, want 0", got)
			}
			wantRefusal := &egress.Refusal{Host: tc.host, Rule: tc.rule}
			if tc.addr != "" {
				wantRefusal.Address = netip.AddrPortFrom(netip.MustParseAddr(tc.addr), 80).String()
			}
			if got := st.whyNot(d.DeliveryID); got != wantRefusal.Error() {
				t.Errorf("stored reason = %q, want %q", got, wantRefusal.Error())
			}
			if _, ok := st.rescheduled[d.DeliveryID]; !ok {
				t.Error("a refused delivery was not retried like any other failure")
			}
		})
	}
}

// A name that resolves to an allowed address first and to a link-local address
// on the next lookup is refused on the attempt that gets the link-local answer,
// before any connection is opened.
func TestWebhookDeliveryRefusesARebindingNameOnItsNextLookup(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer receiver.Close()

	f := newFakeWebhookNet(receiver.Listener.Addr().String())
	f.answer("rebind.internal", "203.0.113.10")
	f.answer("rebind.internal", "169.254.169.254")
	d1 := pending(1)
	st := newFakeStore("http://rebind.internal/hook", "t", d1)
	w := newWorker(t, st, nil)
	f.attach(w)
	w.drain(t.Context())
	if _, ok := st.delivered[d1.DeliveryID]; !ok {
		t.Fatalf("the first delivery through the public answer was not delivered: %s", st.whyNot(d1.DeliveryID))
	}
	if got := f.connects.Load(); got != 1 {
		t.Fatalf("connections after the first delivery = %d, want 1", got)
	}

	// Do not let the first delivery's idle connection reuse the pool: the
	// second attempt must look the name up again.
	w.client.CloseIdleConnections()
	d2 := pending(1)
	st.mu.Lock()
	st.due = []store.WebhookDelivery{d2}
	st.mu.Unlock()
	w.drain(t.Context())

	if _, ok := st.delivered[d2.DeliveryID]; ok {
		t.Fatal("the rebinding delivery was marked delivered")
	}
	if got := f.connects.Load(); got != 1 {
		t.Errorf("connections after the refusal = %d, want still 1", got)
	}
	if got := hits.Load(); got != 1 {
		t.Errorf("receiver hit %d times, want 1", got)
	}
	want := (&egress.Refusal{Host: "rebind.internal", Address: "169.254.169.254:80", Rule: egress.RuleLinkLocal}).Error()
	if got := st.whyNot(d2.DeliveryID); got != want {
		t.Errorf("stored reason = %q, want %q", got, want)
	}
}

// Loopback, private and public receivers are still delivered to through the
// policy.
func TestWebhookDeliveryDeliversToLoopbackPrivateAndPublicDestinations(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer receiver.Close()

	f := newFakeWebhookNet(receiver.Listener.Addr().String())
	f.answer("loopback.internal", "127.0.0.1")
	f.answer("private.internal", "192.168.31.55")
	f.answer("public.example.com", "203.0.113.10")

	for _, tc := range []struct {
		name, url string
	}{
		{"loopback literal", "http://127.0.0.1/hook"},
		{"loopback name", "http://loopback.internal/hook"},
		{"private literal", "http://10.1.2.3/hook"},
		{"private name", "http://private.internal/hook"},
		{"public literal", "http://203.0.113.10/hook"},
		{"public name", "http://public.example.com/hook"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := pending(1)
			st := newFakeStore(tc.url, "t", d)
			w := newWorker(t, st, nil)
			f.attach(w)
			w.drain(t.Context())
			if _, ok := st.delivered[d.DeliveryID]; !ok {
				t.Fatalf("not delivered: %s", st.whyNot(d.DeliveryID))
			}
		})
	}
	if got := hits.Load(); got != 6 {
		t.Errorf("receiver hit %d times, want 6", got)
	}
}

// When a name resolves to several addresses, a silent first address gets only
// its share of the request budget so the next address is still tried.
func TestWebhookDeliveryTriesTheNextAddressAfterTheFirstBlocks(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer receiver.Close()

	f := newFakeWebhookNet(receiver.Listener.Addr().String())
	f.answer("multi.internal", "2001:db8::7", "203.0.113.10")
	d := pending(1)
	st := newFakeStore("http://multi.internal/hook", "t", d)
	w := newWorker(t, st, nil)
	w.dialer.Timeout = 2 * time.Second
	w.dialer.Resolver = f.resolve
	var attempts atomic.Int32
	w.dialer.Connect = func(ctx context.Context, network, _ string) (net.Conn, error) {
		if attempts.Add(1) == 1 {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		var dialer net.Dialer
		return dialer.DialContext(ctx, network, receiver.Listener.Addr().String())
	}

	budget, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	started := time.Now()
	w.drain(budget)
	elapsed := time.Since(started)

	if _, ok := st.delivered[d.DeliveryID]; !ok {
		t.Fatalf("not delivered to the second address: %s", st.whyNot(d.DeliveryID))
	}
	if elapsed >= RequestTimeout {
		t.Errorf("delivery took %v, want less than RequestTimeout %v", elapsed, RequestTimeout)
	}
	if got := attempts.Load(); got != 2 {
		t.Errorf("connection attempts = %d, want 2: the first blocked, the second delivered", got)
	}
	if got := hits.Load(); got != 1 {
		t.Errorf("receiver hit %d times, want 1", got)
	}
}

// A proxy from the environment is not used: a proxy would be the address
// dialled, so the policy would judge the proxy rather than the receiver.
func TestWebhookDeliveryIgnoresHTTPProxyFromTheEnvironment(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")
	var hits atomic.Int32
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer receiver.Close()

	f := newFakeWebhookNet(receiver.Listener.Addr().String())
	f.answer("receiver.example.com", "203.0.113.10")
	d := pending(1)
	st := newFakeStore("http://receiver.example.com/hook", "t", d)
	// New directly rather than the test helper: the helper's transport is
	// already the worker's, and this test is about what New picks.
	w := New(st, nil, discard())
	t.Cleanup(w.client.CloseIdleConnections)
	tr, ok := w.client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("client transport is %T, want *http.Transport", w.client.Transport)
	}
	if tr.Proxy != nil {
		t.Error("client transport has a Proxy; webhook deliveries must dial the receiver directly")
	}
	w.dialer.Resolver = f.resolve
	w.dialer.Connect = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != "203.0.113.10:80" {
			return nil, fmt.Errorf("dialled %s instead of the receiver", address)
		}
		var dialer net.Dialer
		return dialer.DialContext(ctx, network, receiver.Listener.Addr().String())
	}
	w.drain(t.Context())

	if _, ok := st.delivered[d.DeliveryID]; !ok {
		t.Fatalf("not delivered through a set HTTP_PROXY: %s", st.whyNot(d.DeliveryID))
	}
	if got := hits.Load(); got != 1 {
		t.Errorf("receiver hit %d times, want 1", got)
	}
}

// runGivingUpDelivery runs one delivery on its last attempt and returns the
// stored failure reason and the worker's log.
func runGivingUpDelivery(t *testing.T, url string, setup func(*Worker)) (reason, logs string) {
	t.Helper()
	d := pending(MaxAttempts)
	st := newFakeStore(url, "t", d)
	buf := &lockedBuffer{}
	log := slog.New(slog.NewTextHandler(buf, nil))
	w := newWorkerLogging(t, st, nil, log)
	if setup != nil {
		setup(w)
	}
	w.drain(t.Context())
	reason, ok := st.failed[d.DeliveryID]
	if !ok {
		t.Fatalf("the delivery was not failed: %s", st.whyNot(d.DeliveryID))
	}
	return reason, buf.String()
}

// rawPeer listens on loopback and answers each connection with payload.
func rawPeer(t *testing.T, payload string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				br := bufio.NewReader(conn)
				for {
					line, err := br.ReadString('\n')
					if err != nil || line == "\r\n" || line == "\n" {
						break
					}
				}
				_, _ = io.WriteString(conn, payload)
			}(conn)
		}
	}()
	return "http://" + ln.Addr().String() + "/hook"
}

// lastError holds only the server's own sentence for a transport failure, never
// bytes the receiver sent and never the subscription URL.
func TestWebhookLastErrorNeverHoldsReceiverBytesOrTheSubscriptionURL(t *testing.T) {
	t.Parallel()
	const banner = "SSH-2.0-banner"
	const line4KStart = "LANE947-4K-START"
	const line4KEnd = "LANE947-4K-END"
	line4K := line4KStart + strings.Repeat("x", 4096-len(line4KStart)-len(line4KEnd)) + line4KEnd

	for _, tc := range []struct {
		name, url string
		want      string
		forbidden []string
		setup     func(*Worker)
	}{
		{
			name:      "banner",
			url:       func() string { return rawPeer(t, banner+"\r\n") }(),
			want:      reasonOther,
			forbidden: []string{banner},
		},
		{
			name:      "4 KB line",
			url:       func() string { return rawPeer(t, line4K+"\r\n") }(),
			want:      reasonOther,
			forbidden: []string{line4KStart, line4KEnd},
		},
		{
			name:      "refused connection",
			url:       "http://127.0.0.1:1/hook",
			want:      reasonConnectionRefused,
			forbidden: []string{"127.0.0.1:1", "dial tcp"},
		},
		{
			name:      "timeout",
			url:       "http://127.0.0.1:1/hook",
			want:      reasonTimeout,
			forbidden: []string{"Client.Timeout", "context deadline"},
			setup: func(w *Worker) {
				w.client.Transport = &timingOutOnce{next: w.client.Transport, at: 1}
			},
		},
		{
			name:      "unknown host name",
			url:       "http://typo.invalid/hook",
			want:      reasonDNS,
			forbidden: []string{"typo.invalid", "no such host"},
			setup: func(w *Worker) {
				w.dialer.Resolver = func(context.Context, string) ([]netip.Addr, error) {
					return nil, &net.DNSError{Err: "no such host", Name: "typo.invalid", IsNotFound: true}
				}
			},
		},
		{
			name:      "refused address does not mask allowed address failure",
			url:       "http://mixed.internal/hook",
			want:      reasonConnectionRefused,
			forbidden: []string{"169.254.169.254", "outbound host policy"},
			setup: func(w *Worker) {
				w.dialer.Resolver = func(context.Context, string) ([]netip.Addr, error) {
					return []netip.Addr{
						netip.MustParseAddr("169.254.169.254"),
						netip.MustParseAddr("203.0.113.10"),
					}, nil
				}
				w.dialer.Connect = func(context.Context, string, string) (net.Conn, error) {
					return nil, syscall.ECONNREFUSED
				}
			},
		},
		{
			name:      "subscription URL with token",
			url:       "http://127.0.0.1:1/hook?token=secret-value",
			want:      reasonConnectionRefused,
			forbidden: []string{"secret-value", "127.0.0.1:1"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reason, logs := runGivingUpDelivery(t, tc.url, tc.setup)
			if reason != tc.want {
				t.Errorf("stored reason = %q, want %q", reason, tc.want)
			}
			if !strings.Contains(logs, tc.want) {
				t.Errorf("the give-up log does not contain %q:\n%s", tc.want, logs)
			}
			for _, secret := range tc.forbidden {
				if strings.Contains(reason, secret) {
					t.Errorf("stored reason %q contains receiver bytes %q", reason, secret)
				}
				if strings.Contains(logs, secret) {
					t.Errorf("log contains receiver bytes %q:\n%s", secret, logs)
				}
			}
		})
	}
}

// A certificate error is made from the receiver's certificate, so its text
// counts as bytes the receiver sent and must not be stored or logged.
func TestWebhookLastErrorHidesCertificateNames(t *testing.T) {
	t.Parallel()
	receiver := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer receiver.Close()

	reason, logs := runGivingUpDelivery(t, receiver.URL+"/hook", nil)
	if reason != reasonTLS {
		t.Errorf("stored reason = %q, want %q", reason, reasonTLS)
	}
	if !strings.Contains(logs, reasonTLS) {
		t.Errorf("the give-up log does not contain %q:\n%s", reasonTLS, logs)
	}
	cert := receiver.Certificate()
	names := append([]string{cert.Subject.CommonName}, cert.DNSNames...)
	for _, ip := range cert.IPAddresses {
		names = append(names, ip.String())
	}
	for _, name := range names {
		if name == "" {
			continue
		}
		if strings.Contains(reason, name) {
			t.Errorf("stored reason %q contains certificate name %q", reason, name)
		}
		if strings.Contains(logs, name) {
			t.Errorf("log contains certificate name %q:\n%s", name, logs)
		}
	}
}

// rawTLSPeer listens on loopback, reads the client's first bytes and answers
// them with payload, for a TLS client that sends a ClientHello rather than an
// HTTP request.
func rawTLSPeer(t *testing.T, payload string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
				_, _ = conn.Read(make([]byte, 4096))
				_, _ = io.WriteString(conn, payload)
			}(conn)
		}
	}()
	return "https://" + ln.Addr().String() + "/hook"
}

// A receiver that answers a TLS client with something other than TLS is a
// failed handshake, still without storing what it sent.
func TestWebhookLastErrorClassifiesANonTLSHandshakeAsTLS(t *testing.T) {
	t.Parallel()
	const banner = "SSH-2.0-tls-banner"
	reason, logs := runGivingUpDelivery(t, rawTLSPeer(t, banner+"\r\n"), nil)
	if reason != reasonTLS {
		t.Errorf("stored reason = %q, want %q", reason, reasonTLS)
	}
	if strings.Contains(reason, banner) || strings.Contains(logs, banner) {
		t.Errorf("the receiver's banner reached the stored reason or log: %q\n%s", reason, logs)
	}
}

// A TLS alert from the receiver is a failed handshake too, not the generic
// sentence.
func TestWebhookLastErrorClassifiesATLSHandshakeAlertAsTLS(t *testing.T) {
	t.Parallel()
	receiver := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	receiver.TLS = &tls.Config{MinVersion: tls.VersionTLS10, MaxVersion: tls.VersionTLS11}
	receiver.StartTLS()
	defer receiver.Close()

	reason, logs := runGivingUpDelivery(t, receiver.URL+"/hook", nil)
	if reason != reasonTLS {
		t.Errorf("stored reason = %q, want %q", reason, reasonTLS)
	}
	if !strings.Contains(logs, reasonTLS) {
		t.Errorf("the give-up log does not contain %q:\n%s", reasonTLS, logs)
	}
}
