# CDR Webhooks — Design

Package `internal/webhook`, tables in migration `00026`.

> ## Scope, settled by the owner on 2026-08-26
>
> **CDRs only.** One complete CDR per call, delivered once. There is **no generic event
> subscription**: `PARTY_*`, `QUEUE_*`, `AGENT_*` and the rest stay on the SSE stream where
> they already are. **Nothing here subscribes to `events.Hub` and no `Hub` subscriber is
> added.**
>
> "One per call" therefore means *one per call as recorded*. A call whose stored row is later
> replaced produces a second delivery carrying the corrected row, and the payload says which
> revision it is so the customer can order them.

---

## 1. The source is the ledger write, not the event stream

**The hub disconnects slow consumers.** `Publish` drops subscribers whose buffer is full —
right for a stalled browser tab, fatal for an HTTP delivery to somebody else's server, which is
slow by definition and would be dropped exactly when load is highest.

**The event stream is not durable.** Events live only in the in-memory ring that serves
`Last-Event-ID`; there is no events table. Anything undelivered at a restart is gone. The
ledger, by contrast, *is* the durable record — so taking the CDR from where it is stored
rather than from a notification about it closes the window instead of documenting it.

**`CALL_CDR` is not a CDR.** Its payload is a notification that a call finished, correct for a
browser that will refetch, useless to a customer who wanted the record.

---

## 2. Enqueue is part of the ledger write

**Owner decision (Q5): the outbox row goes to the database, in the same transaction as the
CDR.** Either both land or neither does. A CDR that exists with no delivery queued is a call
the customer never hears about, with nothing anywhere recording the omission — the failure
mode this decision exists to prevent.

### 2.1 When a fuller CDR replaces one already sent

`InsertCDR`'s contract is **"writes the row, or replaces one that saw less of the call"**:
a bot leg killed by a restart can write the call off as ended, and the four minutes the caller
then spent with an agent arrive in a later, fuller row. Two writes, one call.

**Owner decision (A), 2026-08-26: send the correction.** The customer's ledger being right
outranks the tidiness of exactly one HTTP post per call.

Four cases, and only the first is not a second delivery:

| the stored row is replaced and the delivery is… | what happens |
|---|---|
| `PENDING`, never attempted (`attempt_count = 0`) | its payload is replaced in place. One delivery, and it carries the right story. |
| `PENDING` but attempted (in flight, or waiting to retry) | a fresh revision is enqueued under a new `delivery_id`. The earlier delivery keeps its own retry schedule. |
| `FAILED` | a fresh revision is enqueued under a new `delivery_id`. |
| already `DELIVERED` | **a new delivery row** is enqueued carrying the corrected CDR. |

Only a row nobody has claimed is replaced, so one `deliveryId` always carries one body (#445;
how the claim and the replacement exclude each other is at `ReplacePendingWebhookDelivery` in
`internal/store/sql/webhooks.sql`).

The superseded, attempted row is **not retired**. An in-flight row cannot be told from one in
backoff by its columns, retiring it would race its own settle, and retiring needs a new status
value across the database and the contract. It keeps retrying; a receiver that follows
last-revision-wins discards the lower revision whatever order the two arrive in.

**The filter does not apply to a revision (#1042, owner decision 2026-12-24).** A subscription that
has a delivery for a call gets that call's later rows whether or not they match its filter (§5):
all four cases above hold for it, the replacement of a never-attempted payload included. A
receiver that was told one thing and is not told that it changed holds a wrong ledger, which is
what the correction exists to prevent. The ordinary case is a call the bot handed on: its first
row says `NO_ANSWER` with no `missedReason` (03 §3), and a subscription on `["NO_ANSWER"]` has to
hear that a person took it.

**`revision` is what makes the correction usable.** A second delivery for one `callId` is
useless if the receiver cannot tell it from the first, or tell which is newer. Each delivery
carries `revision` (1, 2, …) and the customer's rule is **last revision wins per `callId`**.
Ordering is not assumed: deliveries are concurrent (§6), so revision 2 can arrive before
revision 1 and the number, not the arrival time, decides.

This is what makes the unique key a *revision* key rather than a call key — see §4.2.

## 3. One call, one delivery per matching subscription

A deployment holds **several subscriptions** and they are independent of each other: a
customer's CRM, their reporting system, a staging endpoint they are still testing against.

```
call ends ──▶ one CDR ──┬──▶ subscription A  →  https://crm.customer.com/aicc/cdr
                        ├──▶ subscription B  →  https://bi.customer.com/hooks/cdr
                        └──▶ subscription C  →  filtered out, nothing enqueued
```

One CDR therefore produces **N delivery rows, one per subscription whose filter matches or that
was already told of the call** (§2.1), and each then lives its own life: A succeeds on the first
attempt, B is four retries into a backoff because its endpoint is down, C was never enqueued.
Nothing about B's outage touches A, and a correction (§2.1) fans out the same way.

This is why `subscription_id` is in the unique key alongside `call_id` and `revision`: the
constraint prevents enqueueing the same revision of the same call **for one subscriber** twice,
while the same CDR reaching three subscribers is three rows and always was.

It is also why the resource has full CRUD rather than being a pair of environment
variables: subscriptions are added, disabled and removed at different times by different
operators, and `is_enabled` exists so one failing endpoint can be silenced without disturbing
the others.

---

## 4. Data model

### 4.1 `webhook_subscriptions`

| column | type | note |
|---|---|---|
| `subscription_id` | `uuid` PK | |
| `name` | `text NOT NULL` | operator-facing label; a list of URLs is unreadable |
| `url` | `text NOT NULL` | http or https with a host, at most 2048 characters; the handler refuses anything else |
| `filter` | `jsonb NOT NULL DEFAULT '{}'` | see §5 |
| `auth_token` | `text NOT NULL DEFAULT ''` | the customer's own credential — see §8 |
| `is_enabled` | `boolean NOT NULL DEFAULT true` | |
| `created_at` / `updated_at` | `timestamptz NOT NULL` | |

`http` is accepted alongside `https` because a receiver is usually integrated against before it
has a certificate — a staging endpoint, or one on the same host as the deployment. Every other
scheme, any address with no host, and one longer than the contract's 2048 characters are refused
with 422 when the subscription is written (`decodeSubscription`,
`internal/httpapi/webhook_handlers.go`), on the same rule the filter follows: an endpoint that can
never be reached is a write to refuse, not a silence to diagnose.

Loopback, private and public destinations are allowed; a receiver is often a CRM on the same LAN,
a service on the same host or a public endpoint, and no allowlist setting is needed. A delivery is
never sent to a link-local address (`169.254.0.0/16`, `fe80::/10`, including cloud metadata at
`169.254.169.254` directly, IPv4-mapped or through NAT64), cloud metadata at `fd00:ec2::/32`, an
unspecified address (`0.0.0.0/8`, `::`), a multicast or broadcast address, or a host written as a
non-canonical IP (`2130706433`, `0x7f.1`). The check happens when the delivery connects, on the
resolved address (issue #947), so a name that resolves to a refused address — including one that
changes what it resolves to between attempts — is refused too.

No `event_types` column. There is one event and it is the CDR; a column offering a choice that
does not exist would be a promise the platform cannot keep.

`is_enabled` is a column rather than a delete because disabling is what an operator does when
a customer's endpoint is down: configuration and history stay, deliveries stop, and turning it
back on is one flag.

### 4.2 `webhook_deliveries` — the outbox

| column | type | note |
|---|---|---|
| `delivery_id` | `uuid` PK | travels to the customer as their deduplication key |
| `subscription_id` | `uuid NOT NULL REFERENCES webhook_subscriptions ON DELETE CASCADE` | |
| `call_id` | `uuid NOT NULL` | |
| `revision` | `int NOT NULL DEFAULT 1` | **`UNIQUE (subscription_id, call_id, revision)`** — §2.1 |
| `payload` | `jsonb NOT NULL` | the CDR as it will be sent, frozen at enqueue |
| `status` | `text NOT NULL` | `PENDING` \| `DELIVERED` \| `FAILED` |
| `attempt_count` | `int NOT NULL DEFAULT 0` | |
| `next_attempt_at` | `timestamptz NOT NULL` | the worker's claim key |
| `last_status_code` | `int` | nullable: no attempt has been made yet |
| `last_error` | `text NOT NULL DEFAULT ''` | |
| `created_at` `timestamptz NOT NULL` / `delivered_at` `timestamptz` | | |

Three indexes, one per reader. `idx_webhook_deliveries_due` is a **partial** index on
`(next_attempt_at) WHERE status = 'PENDING'` — the worker only ever claims pending work, so the
status belongs in the predicate rather than the key, and settled rows stay out of the index
entirely. `idx_webhook_deliveries_call` on `(subscription_id, call_id)` serves the enqueue's own
lookup and an operator asking what a subscriber was told about one call.
`idx_webhook_deliveries_recent` on `(subscription_id, created_at DESC)` serves the deliveries
listing, which is newest-first within one subscription.

The unique key includes `revision`, so a correction is a **new row** rather than a mutated one.
Keeping the superseded row is the point: the `deliveries` endpoint (§10) has to be able to answer
"what did we send them, and when" for both, and an in-place update would erase the very history
somebody is asking about. The only in-place update is of a row that has never been attempted
(§2.1), which nobody has been told about yet.

`call_id` is deliberately **not** a foreign key to `cdrs`: the delivery records what was sent and
must survive the CDR being swept.

**The payload is frozen at enqueue, not rendered at delivery.** A retry two hours later must
send the call as it was recorded, not re-read a row a sweeper may have removed.

---

## 5. Filters

The fields are the CDR's own.

```json
{ "callType": ["OUTBOUND"], "did": ["95001"], "status": ["ANSWERED"] }
```

A key present means the CDR's field must be in the list; keys are ANDed; an absent key does
not constrain. Filterable: `callType`, `did`, `queueId`, `status`, `isContained` and `campaignId`
(a call placed for none matches no campaign filter).

**No expression language** — no JSONPath, no CEL, no `"talkSec > 30"`. The repository's stated
taste is that everything checkable is validated at load rather than mid-flight; an expression
language moves validation to delivery time, where a bad filter is discovered as a customer
receiving silence. The allowed keys are a closed list checked when the subscription is written;
an unknown key is 422 at creation, not a surprise at 3am.

That list lives in `internal/store/webhookstore.go`, reached through `WebhookFilterKeys` and
`UnknownWebhookFilterKeys`; the handler reads the filter's keys from the raw body — a key the Go
type has no field for would otherwise decode to nothing and be stored as "every call" — and the
422 names the first unknown key. `TestTheFilterKeysAreTheOnesTheContractDeclares` pins the list
to the `WebhookFilter` schema in `docs/openapi.json`, which declares
`additionalProperties: false`, so the two cannot drift apart.

The filter chooses the calls a subscription is told of, not the revisions of a call (§2.1). A
disabled subscription gets nothing either way.

A filter that matches nothing enqueues nothing. **No row is written for a non-match** — the
outbox is a work queue, not an audit of calls that did not qualify.

---

## 6. Delivery

**Ordering is not a constraint here.** Each CDR is a complete, independent record of a finished
call; a customer who receives yesterday's before this morning's can still file both. The worker
delivers concurrently, capped at `PerSubscriptionConcurrency = 4` (`internal/webhook/webhook.go`)
so that other subscriptions are not held up behind one customer's batch.

**Retry (Q2; schedule clarified by #446):** seven attempts, which is the first try and six
retries. The waits after failed attempts 1 to 6 are 10s, 1m, 5m, 30m, 2h and 6h (about 8.6 hours
in all); the seventh failure marks the delivery `FAILED` and nothing is sent after it.
Per-request timeout 10s. A 2xx is success; everything else, timeouts included, retries. 4xx
other than 408/429 is arguably permanent, but telling "your payload is malformed" from "our WAF
hiccuped" by status code is guesswork, so all failures are treated alike and the attempt cap
ends it. Redirects are not followed (`CheckRedirect` returns `http.ErrUseLastResponse`): Go's
client turns a redirected POST into a body-less GET, and the redirected page's 2xx would read as
delivered. A 3xx is a failed attempt like any other, so the subscription URL must be the final
one (#412).

**Deliveries go through the outbound host policy (§4.1).** The worker's HTTP client is a clone
of `http.DefaultTransport` with `Proxy = nil` and a `DialContext` from an `egress.Dialer` using
`egress.NewOpenPolicy()` (`internal/webhook/webhook.go`), so the decision is made at connect time
on the resolved address. A proxy from the environment (`HTTP_PROXY` / `HTTPS_PROXY`) is not used:
a proxy would be the address dialled, and the policy would judge the proxy rather than the
receiver. A policy refusal is a failed attempt like any other and is retried on the same schedule;
nothing checks the address when the subscription is written.

**`last_error` holds the server's own sentence, never the receiver's.** A failed transport attempt
is recorded as one of these sentences chosen by error type: a policy refusal's own `Error()` text,
a timeout, an unresolvable host name, a refused connection, a failed TLS handshake or certificate
check, or one fixed sentence for anything else. A non-2xx response records only `HTTP <status>`,
with the redirect note for 3xx. Neither bytes the receiver sent — a malformed-HTTP banner, a 4 KB
line, a certificate name — nor the subscription URL, whose query string may carry a token, can
enter `last_error` or the give-up log line.

**Failure is announced (Q3):** a counter in `internal/obs/callmetrics.go` — the one place every
instrument name lives — **and** a WARN naming the subscription, the call and the last status.
Both, because a metric is what a dashboard watches and a log line is what an operator greps at
2am with a customer on the phone.

---

## 7. Retention

**Owner decision (B): `FAILED` rows are kept 30 days, `DELIVERED` rows 7.** Two windows rather
than one, because the two kinds of row are read for different reasons and at different ages: a
delivered row is checked within hours of a customer asking "did you send it", while a failed one
is what gets looked up weeks later when somebody reconciles a month of records and finds a gap.

```
AICC_WEBHOOK_RETENTION_DELIVERED_DAYS=7
AICC_WEBHOOK_RETENTION_FAILED_DAYS=30
```

`0` disables either sweep for a deployment that wants to keep everything.

The sweeps are **on by default**, unlike recording retention. Recordings are irreplaceable
customer audio, so deleting any unasked would be wrong; delivery rows are operational exhaust
that grows with every call forever.

`PENDING` rows are never swept. A delivery still owed is work, not history; the retry schedule
(§6) is what ends it, by reaching `DELIVERED` or `FAILED`.

---

## 8. Authenticating to the customer: their key, not ours

**Owner decision, 2026-08-26: no HMAC.** The subscription carries a token the customer
supplies, and every delivery presents it. Their endpoint authenticates us with a header
comparison and needs no signature library.

```
POST <subscription url>
Authorization: Bearer <the token they gave us>
X-AICC-Webhook-Id: <deliveryId>
Content-Type: application/json
```

### The two keys point in opposite directions and must never hold the same value

| | direction | who holds it | who checks it |
|---|---|---|---|
| an API key (`Authorization: Bearer`) | **inbound** — their system calls us | the customer | us |
| `webhook_subscriptions.auth_token` | **outbound** — we call their system | us, per subscription | the customer |

Sending our inbound key outward would hand a working credential to a third party and leave it in
their access logs. The column is theirs, they choose the value, and nothing in the platform ever
populates it from a key of ours.

### What is given up, said plainly

A static bearer token proves **who is sending**, not **what was sent**. An HMAC over
`timestamp.body` proves the payload itself came from us unaltered and is worthless once the
request is over; a token rides in a header on every delivery, so anything capturing one request
— a proxy, a TLS terminator, the customer's own access log — can replay it or forge a body to
that endpoint. Over HTTPS to one endpoint the customer controls, that risk is much smaller than
it sounds, which is why most webhook platforms offer the pattern. `deliveryId` gives their side
a deduplication key that blunts naive replay.

**One mechanism, not two.** Supporting bearer *and* HMAC would give the platform two ways to
say one thing, which this repository treats as a defect in itself. If a customer later requires
payload signatures, an additional header is purely additive — no existing subscription changes,
no contract version breaks.

### Storage

Stored recoverably, because it must be presented verbatim on every delivery. Worth stating
because "secrets are hashed here" is otherwise a fair assumption: passwords use argon2id
(`internal/auth`) precisely because verification only needs a comparison, and this is the
opposite case.

The audit trail redacts `authToken` (`isSecretField`, `internal/httpapi/audit.go`).

**Write-only.** The customer supplied the token and already has it, so there is nothing to hand
back: `POST`/`PUT` accept it, `GET` never returns it, replacing it is another `PUT`. That
removes any need for a rotate operation.

---

## 9. Payload

The stored CDR, as `GET /cdrs/{callId}` already serves it, wrapped in a delivery header:

```json
{
  "deliveryId": "…uuid…",
  "subscriptionId": "…uuid…",
  "revision": 1,
  "attempt": 1,
  "cdr": { "callId": "…", "callType": "OUTBOUND", "status": "ANSWERED",
           "startedAt": "…", "talkSec": 40, "billSec": 40, "legs": [], "userData": {} }
}
```

`revision` is the field a receiver keys on: **last revision wins per `callId`** (§2.1), and it
is in the body rather than only in a header so that a payload logged on its own still says which
version of the call it is.

A campaign call carries its lead (`leadIntent`, and on a judged lead `declaredLeadIntent`,
`leadVerdict`, `leadVerdictReason`), read from the attempt in the CDR's transaction like
`campaignId`. A call whose lead a text model is judging is queued held, with `NOT_JUDGED` in the
payload, until the verdict replaces and releases it or the hold ends (design 10 §11.1).

`cdr`, not `event` — the two are different things, and naming the field for what it carries
keeps a future generic-event webhook from having to reuse a field that means something else.
The shape is `store.CDR`, a wire type guarded by `TestLedgerTypesMarshalPerTheNamingSpec`, so it
needs no second definition.

---

## 10. API surface

The operations are `docs/openapi.json`'s.

**Scope: `config:read` to look, `config:write` to change, either credential.** That is the split
[`04-api-sse.md`](04-api-sse.md) states for the whole configuration group. `config:read` is
deliberately coarse, so a supervisor who reads queues for the wallboard reads these subscriptions
too — there is no credential in what they see (§8: `authToken` is never served). A key issued for
dialling holds `calls:create` and cannot reach these operations at all; under **UI is optional,
API is the product**, choosing where a deployment sends its own finished calls is exactly the
kind of thing an integration configures. The risk is in the grant: a leaked key that holds
`config:write` can send every finished call to an endpoint of somebody else's choosing.

---

## 11. Frontend: a window, not a workbench

**Owner decision, 2026-08-26: the screen lives under the System group, and it is read-only.**

`/admin/webhooks`, ADMIN. It belongs there rather than under Manage for the same reason the
audit trail does: Manage is where an operator changes how calls are handled — queues, numbers,
extensions, bots — and a webhook subscription changes nothing about a call. It is an account of
what the platform is doing and whether it is working.

What it shows:

- the subscriptions, with `isEnabled`, the URL, and the filter as configured;
- per subscription, its delivery health — `failedDeliveryCount` and `lastDeliveredAt` show in the
  list when the count is above zero, so a failing endpoint is visible without opening deliveries;
- per subscription, its recent deliveries — status, attempt count, last status code, last error;
- `authToken` **never**, on any screen. It is write-only at the contract (§8) and the UI cannot
  display what it is not served.

What it does not do: create, edit, enable, disable or delete. Those go through the API.

---

## 15. As built — where the code went beyond this document

- **`hasAuthToken` on `WebhookSubscription`** (`apiWebhookSubscription`,
  `internal/httpapi/webhook_handlers.go`). §8 makes the token write-only, which left the
  read-only screen unable to say whether a subscription would reach its endpoint with any
  credential at all. A boolean answers that without serving the secret; the API type has no
  field for the token itself, so it cannot leak by accident.
- **Delivery state on `WebhookSubscription`.** `lastDeliveredAt`,
  `failedDeliveryCount` and `lastError` are read-only fields derived on every read from the
  kept deliveries (no column and no migration; #705 chose showing the state only, and nothing
  disables a subscription). `lastDeliveredAt` is the newest `delivered_at`;
  `failedDeliveryCount` counts `FAILED` deliveries created after the newest `DELIVERED` one,
  or all `FAILED` deliveries when none was delivered, so a delivery after failures restarts the
  count; `lastError` is the `last_error` of the newest attempted delivery, empty when that one
  was delivered. A `PENDING` row with attempts is not a failure yet and does not count.
  Because delivered and failed rows are swept after different retention windows, the fields
  cover only the deliveries still kept, and a null `lastDeliveredAt` can mean either never
  delivered or older than the retention window. Get and List derive them in one query each,
  never one query per subscription; Update re-reads the row, and Create has no deliveries yet.
  `WebhookSubscriptionWrite` does not carry the three fields.
- **`api.WebhookDelivery` omits `subscriptionId`.** The only way to a delivery is through its
  subscription's own listing, so the field would repeat the path parameter on every item. The
  store type (`store.WebhookDelivery`) still carries it, because the worker delivers from it.
- **The claim leases the row for an hour.** `ClaimDueWebhookDeliveries` pushes `next_attempt_at`
  to `now() + interval '1 hour'` as it claims. A worker killed mid-attempt would otherwise leave
  its rows `PENDING` and never due again; instead they come back on their own, and the hour is
  long enough that a slow batch cannot have a row claimed twice (the arithmetic is on `drain`,
  `internal/webhook/webhook.go`).
- **The URL and the token are read fresh at delivery time**, while only the payload is frozen
  (`Endpoint`, `internal/store/webhookstore.go`). The two are frozen for opposite reasons: a
  retry must send the call as it was recorded, but an operator correcting a mistyped URL must
  not have to wait out the retries of every delivery already queued against the old one.
- **`authToken` is tri-state on `PUT`**: absent leaves the stored token alone, an empty string
  clears it. `sqlc.narg(auth_token)` with `coalesce` in `internal/store/sql/webhooks.sql`, and a
  `*string` through `WebhookSubscriptionWrite`. A plain string could not tell the two apart, and
  a `PUT` that simply forgot the field would silently disarm the subscription's credential.
- **Retention is measured from `created_at`, not from `delivered_at`.** A `FAILED` row has no
  delivery timestamp to measure from, so one column dates both windows and the two sweeps read
  the same way (`SweepWebhookDeliveries`).
- **Config refuses a negative retention window.** `AICC_WEBHOOK_RETENTION_DELIVERED_DAYS` and
  `AICC_WEBHOOK_RETENTION_FAILED_DAYS` must be 0 or more or the server does not start
  (`internal/config/config.go`); `0` still means "keep for good", per §7.
- **No seed contains a subscription.** `AICC_SEED=demo` fills a deployment with accounts, queues,
  a flow and a week of history, and deliberately not with a delivery target: a demo that posts
  a stranger's finished calls to an endpoint nobody chose would be a defect, not a convenience.
