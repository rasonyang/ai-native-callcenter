# Event stream guide

`GET /api/v1/events` (operationId `streamEvents`) is a single ordered
server-sent-events (SSE) stream of everything that happens on the floor: call
legs, calls, queues, agents, phones, callbacks and campaigns. This guide is the
reference for connecting to it, reading it, resuming it and recovering from a
gap. The machine-readable shapes are in [`openapi.json`](openapi.json):
`SseEvent` (the envelope), `SseEventType` (the names) and the `Sse*Payload`
components.

Nothing here is a polling replacement for REST. The stream tells you that
something changed; the REST resources (`/calls/mine`, `/calls`, `/agent/presence`,
`/campaigns/{campaignId}`, ...) are what you read to learn the state from
scratch.

## Connecting

The stream is a long-lived `GET` that never times out on its own and ends when
the client goes away, when the server drops a slow client (see
[Slow consumers](#slow-consumers)), when the credential it was opened with
stops being valid (sign-out, a password reset, suspension, API-key revocation,
or the session's expiry; API keys have no expiry today), or when that
credential loses access it was opened with: a role change that removes
`calls:read:all` or `calls:read:queue` from a session, or an API-key update
that removes `calls:read:own`, `calls:read:queue` or `calls:read:all`. A
supervised stream (`calls:read:queue`, see below) also ends when the staffing
it was scoped by changes, whether that takes something away or adds something.
Ending rather than re-scoping in place means the client reconnects and is
scoped again; any other change that takes nothing away leaves the stream open.
The stream rechecks its credential, the scopes it was opened with and who it
supervises right after subscribing and on every 15-second heartbeat, so an
ending or narrowing performed outside the server process (such as
`aicc passwd`, or a role, key or staffing change applied directly in the database)
closes the stream within one heartbeat. The lookup has its own short deadline
and fails open (logs and retries on the next heartbeat), so a slow database
does not hold up event delivery. The server closes the response cleanly; a
browser's `EventSource` reconnects once: after an ending it is answered `401`
or `403` and stops, while after a narrowing it is accepted under the new scope
and continues streaming. An API key that lost `calls:read:own` can no longer
open the stream at all: its next connection is answered
`403 INSUFFICIENT_SCOPE`, whatever other scopes it keeps. The SPA rechecks
`/auth/me` when the stream reaches `CLOSED`, sends a refused session to the
sign-in screen, and otherwise opens a new stream.

### With an API key

```sh
curl -N -H 'Authorization: Bearer <api-key>' \
  'https://aicc.example.com/api/v1/events'
```

`-N` turns off curl's output buffering so events appear as they arrive.

The operation requires the scope `calls:read:own`. A session cookie and a key
are equal credentials: both are accepted, and both are checked against the same
scopes. A missing or invalid credential answers `401`; a key without the scope
answers `403` (`INSUFFICIENT_SCOPE`).

What the key then receives depends on its scopes and on whom it acts for:

| Credential | Receives |
| --- | --- |
| Holds `calls:read:all` | Every event (everything below), exactly as an administrator login does. |
| `calls:read:own`, `calls:read:queue` and `X-AICC-Agent-ID: <agentId>` | The stream of that agent as a supervisor, exactly as a supervisor login does: see [What a supervisor receives](#what-a-supervisor-receives). |
| `calls:read:own` and `calls:read:queue`, no agent header | The broadcast events, and what belongs to every supervisor: AI calls no queue and no agent has had, and `CAMPAIGN_UPDATED`. |
| `calls:read:own` and `X-AICC-Agent-ID: <agentId>` | The stream of that agent, as if the agent had opened it themselves: their own leg events, the `CALL_*` events of calls they are on, the queues they staff, and the broadcast events. |
| `calls:read:own` alone, no agent header | Only the broadcast events: `SYSTEM_LINK`, `CALLBACK_CREATED` and `CALLBACK_UPDATED`. A key with no agent has no leg for an event to be about. |

To act for an agent, add the header:

```sh
curl -N \
  -H 'Authorization: Bearer <api-key>' \
  -H 'X-AICC-Agent-ID: 019a1f00-4c2d-7e55-a1b3-6d9f20c8e714' \
  'https://aicc.example.com/api/v1/events'
```

The header is refused on a session request (`AGENT_IMPERSONATION_NOT_ALLOWED`);
a signed-in account acts as itself.

### In a browser

`EventSource` sends the session cookie but cannot set request headers, so a
page uses the cookie session, never an API key:

```js
const es = new EventSource('/api/v1/events');

es.addEventListener('PARTY_ESTABLISHED', (e) => {
  const ev = JSON.parse(e.data); // an SseEvent envelope
  console.log(ev.seq, ev.callId, ev.payload);
});

es.addEventListener('SYSTEM_RESET', () => {
  // Refetch state over REST, see "SYSTEM_RESET" below.
});
```

The server sends no CORS headers, so the page must be served from the
deployment's own origin; a page elsewhere goes through its own backend with an
API key. Every event is
delivered under its own name (the `event:` line), so register one listener per
type; the default `onmessage` handler never fires.

The browser reconnects on its own after a drop and echoes the last `id:` it saw
in the `Last-Event-ID` request header, which is exactly what the resume
mechanism below expects.

It does not retry a request that was **refused**. Any answer but 200 (a `503
STORAGE_DOWN`, a reverse proxy's 502 while the application restarts) closes the
`EventSource` for good: its `readyState` is 2 (`CLOSED`) in the `error` handler,
where a drop leaves it at 0. Unless the session is over (`GET /auth/me` answers
`401`, or `403 USER_SUSPENDED`), open a new `EventSource`, after a delay that
grows with each refusal and has some jitter. A new one sends no `Last-Event-ID`,
so nothing is replayed: refetch state over REST once it opens.

A client that cannot set the header (a non-browser SSE library, for instance)
passes the same value as the `lastEventId` query parameter.

## Wire framing

The response is `Content-Type: text/event-stream`, with `Cache-Control:
no-cache, no-transform` and `X-Accel-Buffering: no` so that a reverse proxy
does not buffer it. Each event is written as three lines and a blank line, in
this order:

```
id: 48213907
event: PARTY_ESTABLISHED
data: {"version":1,"seq":48213907,"type":"PARTY_ESTABLISHED", ... }

```

- `id:` is the envelope's `seq`, a global, strictly increasing number. It is
  what the client echoes back to resume. It is omitted on `SYSTEM_RESET`
  (whose `seq` is `0`), so a reset never moves the browser's remembered id.
- `event:` is the envelope's `type`.
- `data:` is one `SseEvent` JSON envelope on a single line.
- Gaps in `seq` are normal and carry no meaning; never treat a missing number
  as a lost event. A given identity sees only the numbers it is allowed to see.
- A comment line `: hb` followed by a blank line is sent every 15 seconds so
  that proxies keep the connection open and a client can notice a dead one.
  SSE parsers ignore it. No `retry:` field is sent, so a browser uses its own
  reconnect delay.

### The envelope

| Field | Type | Always present | Meaning |
| --- | --- | --- | --- |
| `version` | integer | yes | Envelope version, currently `1`. Changes only on a breaking change; new event types and new fields are additive, so ignore what you do not know. |
| `seq` | integer | yes | Global order. Echo the last seen value to resume. |
| `type` | `SseEventType` | yes | The event name. |
| `occurredAt` | date-time | yes | When it happened, UTC. |
| `callId` | UUID | call events | The call. A UUIDv7. |
| `callType` | `INBOUND` / `OUTBOUND` / `CONSULT` / `INTERNAL` | call events | Stamped when the call is created; never changes, even across transfers. |
| `partyId` | UUID | `PARTY_*` | The leg. Two `PARTY_ESTABLISHED` on one call are two parties; compare `partyId`. |
| `agentId` | UUID | when the event is about an agent | The agent. |
| `queueId` | UUID | queue events, call and leg events from call control once the call has joined a queue | The queue of the call's latest stay (`CallSnapshot.queueId`): present from the join and kept after the bridge and after leaving; replaced when the caller joins another queue or the same one again. `CALL_TRANSCRIPT`, `CALL_TRANSCRIPTION_STATE` and `AGENT_WRAP_UP_DRAFTED` do not carry it. |
| `payload` | object | usually | Type-specific body, see the table below. |
| `userData` | object | call events | The call's business data as it now stands, repeated on call events so a screen pop needs no further request. |

Absent optional fields are omitted, not sent as `null`.

## Who receives what

Scope comes from the authenticated identity and nothing in the request can
widen it; `?types=` can only narrow it.

- **A leg event goes only to the agent whose leg it is.** An agent's stream
  carries their own party's `PARTY_*` events and nobody else's: not a
  colleague's, not the customer's. A party with no agent (a customer leg, for
  instance) reaches no agent's stream; it is in the CDR and in the
  supervisor view. A customer hanging up ends the agent's leg too, so the agent
  is told by their own `PARTY_RELEASED`.
- **`CALL_*` events reach every agent on the call.** They are facts about the
  call, not about a leg. While the caller is waiting in a queue — the latest
  stay has been joined and has not yet been bridged or left — the agents
  staffing that queue receive the call-scoped events as well; after the bridge
  or after they leave they reach only the agents on the call.
  `CALL_TRANSCRIPT` and `CALL_TRANSCRIPTION_STATE` go only to agents on the
  call.
- **Queue events** (`QUEUE_JOINED`, `QUEUE_LEFT`, `QUEUE_COUNT`) reach agents
  staffing that queue. `QUEUE_AGENT_OFFERED` and the `AGENT_*` and `DEVICE_*`
  events reach only the agent they are about.
- **Broadcast events** reach everyone who may open the stream: `SYSTEM_LINK`,
  `CALLBACK_CREATED`, `CALLBACK_UPDATED`.
- **Supervision only:** `BOT_SESSION_STARTED` and `CAMPAIGN_UPDATED` are
  delivered only to identities holding `calls:read:all` or `calls:read:queue`.
- **What a supervisor monitors is theirs alone.** `AGENT_MONITORING_CHANGED`
  reaches the supervisor its `agentId` names and `calls:read:all`: never the
  agent being monitored, and never another supervisor of the same queue.
- **`calls:read:all`** (granted to administrator logins, and available on a key)
  receives every event of every call, queue, agent and campaign.

### What a supervisor receives

`calls:read:queue` (granted to supervisor logins, and available on a key acting
for an agent) covers the queues that identity staffs, every agent staffing one
of them, and that identity itself. Its stream carries:

- the `AGENT_*`, `DEVICE_*` and `QUEUE_AGENT_OFFERED` events of those agents
  (but `AGENT_MONITORING_CHANGED` only of that identity itself), and `QUEUE_JOINED`, `QUEUE_LEFT` and `QUEUE_COUNT` of those queues;
- every `PARTY_*` and `CALL_*` event of a call from the moment one of those
  queues or agents is involved in it, the customer's leg included, until the
  call ends: also after it has moved on to another team. The events of the call
  from before that moment are not sent; `GET /calls` has the whole call. **Queue
  events do not follow the call:** when it moves on to another team's queue,
  that queue's `QUEUE_JOINED` and `QUEUE_LEFT` go only to the supervisors of
  that queue, and `QUEUE_AGENT_OFFERED` only to the supervisors of the agent it
  was offered to;
- every event of an AI call that has entered no queue and has had no agent on
  it, `BOT_SESSION_STARTED` included, and `CAMPAIGN_UPDATED`. These belong to
  every supervisor. The very first `PARTY_DIALING` of an inbound one can be
  missing: the switch announces the leg before it knows that a bot will answer;
- the broadcast events.

When such an AI call is handed over to a queue, it becomes that queue's: the
other supervisors receive nothing more about it, and **no event tells them so**.
`GET /calls` no longer lists it for them. A client that keeps a list of live
calls from the stream should therefore refresh it from `GET /calls` now and
then, and must not wait for a `PARTY_RELEASED` to drop a call.

A supervisor who staffs no queue receives their own events and the last two
items. Staffing them on a queue ends the stream; the reconnect has the queue.

Resuming applies the same rules to the replayed events as to live ones:
reconnecting never reveals anything the identity could not have seen live.

## Filtering with `?types=`

`?types=PARTY_ESTABLISHED,PARTY_RELEASED,CALL_CDR` delivers only the listed
types.

- Comma-separated, matched exactly (case-sensitive) against `SseEventType`.
  Whitespace around a name and empty items are ignored.
- An absent or empty value means no filter.
- An unknown name is not an error; it simply matches nothing. A list made only
  of unknown names yields a stream that carries nothing but heartbeats.
- The filter is applied on top of the identity's scope (logical AND). Naming a
  type you may not see does not deliver it.
- `SYSTEM_RESET` is a control frame and is sent regardless of the filter.

## Resuming

Every reconnect should carry the last `seq` the client processed, in the
`Last-Event-ID` header (a browser does this itself) or the `lastEventId` query
parameter. The header wins if both are present.

- The server keeps the most recent events in memory (the ring holds 65,536 of
  them) and, on connect, replays every event after the given id that the
  identity may see, then continues with the live tail. There is no gap and no
  duplicate between the replay and the live events.
- With no resume point, the stream starts fresh at "now": nothing is replayed.
- A resume point is good only while this server holds the event with exactly
  that id. One that is too old, or that another process issued (another
  instance on the same database, or this server before a restart), is answered
  with `SYSTEM_RESET`.
- A resume point that cannot be read (not an integer, empty, zero or negative)
  is not an error. It degrades to a fresh stream, so a mangled header can never
  turn into an endless reconnect loop. Such a client has no replay and no
  `SYSTEM_RESET`, so if it knows it missed events it must resync itself.
- The newest event's id replays nothing and tails.

### `SYSTEM_RESET`

When the server does not hold the resume point, because it is too old or
because another process issued it, the server cannot replay the gap. It sends

```
event: SYSTEM_RESET
data: {"version":1,"seq":0,"type":"SYSTEM_RESET","occurredAt":"2026-11-02T08:14:03.512Z","payload":{"oldestSeq":48170112}}

```

(no `id:` line; `seq` is `0`) and then tails live events. `oldestSeq` is `0`
while the replay memory is empty, as it is just after a server restart.
`SseSystemResetPayload` is `{ "oldestSeq": <int64> }`.

On `SYSTEM_RESET` a client must treat everything it holds as possibly stale and
refetch over REST before relying on further events. Typical refetches:

| Screen / state | Endpoint |
| --- | --- |
| The agent's own calls | `GET /calls/mine` |
| Callers waiting in queues | `GET /calls/waiting` |
| Every live call the identity sees (`calls:read:queue` or `calls:read:all`) | `GET /calls` |
| The agent's presence and phone | `GET /agent/presence` |
| After-call record | `GET /agent/wrap-up` |
| What a supervisor monitors (`calls:monitor`) | `GET /agent/monitoring` |
| Agent roster (`agent:manage`) | `GET /agents` |
| Callbacks | `GET /callbacks` |
| A campaign | `GET /campaigns/{campaignId}` (`campaigns:read`) |

Then keep the stream open; events after the reset are live.

### Slow consumers

Each connection has a small buffer (currently 64 events). The publisher never
waits for a client: if a client falls so far behind that its buffer is full, the
server closes that response. There is no final event; the connection simply
ends. A browser reconnects by itself with its last `id:`; any other client
should reconnect immediately with `Last-Event-ID` set to the last `seq` it
processed. If the gap has meanwhile left the replay memory, the reconnect is
answered with `SYSTEM_RESET`, as above. Read the stream promptly and do slow
work off the reading loop.

## Event types

Every value of `SseEventType`. "Unstable" means the contract declares no
`Sse*Payload` for it; the payload keys shown are what the server currently
sends, may gain keys, and should be read defensively.

| Type | Payload schema | Meaning |
| --- | --- | --- |
| `PARTY_DIALING` | unstable | A leg is being dialled out (`role`, `state`, `fromNumber`, and `toNumber` when the destination is a number). |
| `PARTY_RINGING` | unstable | A leg is ringing (`fromNumber`, `toNumber`, `extensionNumber`). |
| `PARTY_ESTABLISHED` | unstable | A leg is connected to an answered far end and talking (`role`, `state` `TALKING`). Not sent for early media: ringing or an announcement the carrier plays before the called party answers. |
| `PARTY_HELD` | unstable | A leg was put on hold. |
| `PARTY_RETRIEVED` | unstable | A leg came off hold. |
| `PARTY_RELEASED` | unstable | A leg ended; `cause` is the hangup cause. |
| `PARTY_CHANGED` | unstable | A leg's attributes changed (`isMuted`, or `reason` `CALL_MERGED` when two calls became one). |
| `PARTY_DTMF` | unstable | A digit was pressed on a leg (`digit`, `durationMs`). |
| `CALL_USER_DATA` | `SseCallUserDataPayload` | The call's business data changed; names the keys that moved. The data itself is on the envelope's `userData`. |
| `CALL_RECORDING_STARTED` | unstable | The call is now being recorded (no payload). List the recordings with `GET /calls/{callId}/recordings`. |
| `CALL_RECORDING_STOPPED` | unstable | Recording stopped (no payload). |
| `CALL_CDR` | unstable | The call is over and its CDR has been written (`answeredAt`, `endedAt`); read it with `GET /cdrs/{callId}`. Sent once per call. `answeredAt` is the CDR's `answeredAt` and is absent when the CDR has none. |
| `CALL_TRANSCRIPT` | `SseTranscriptPayload` | One line of the live transcript; partials have `isFinal` false and no `seq`. |
| `CALL_TRANSCRIPTION_STATE` | `SseTranscriptionStatePayload` | Whether live transcription is complete or degraded, and which speaker is missing. |
| `QUEUE_JOINED` | `SseQueueJoinedPayload` | A caller entered the queue named by `queueId`. |
| `QUEUE_LEFT` | `SseQueueLeftPayload` | A caller left the queue: answered, abandoned or timed out. |
| `QUEUE_COUNT` | `SseQueueCountPayload` | How many callers wait in the queue now; sent whenever the number moves. |
| `QUEUE_AGENT_OFFERED` | unstable | A queued call was offered to this agent, before their phone rings (`queue`, `fromNumber`). |
| `AGENT_LOGGED_IN` | `SseAgentPresencePayload` | The agent signed in; payload is their presence. |
| `AGENT_LOGGED_OUT` | `SseAgentPresencePayload` | The agent signed out. |
| `AGENT_READY` | `SseAgentPresencePayload` | The agent became ready for calls. |
| `AGENT_NOT_READY` | `SseAgentPresencePayload` | The agent became not ready; `reason` says why. |
| `AGENT_AVAILABILITY` | `SseAgentPresencePayload` | The agent's availability changed without a sign-in or ready change. |
| `AGENT_WRAP_UP_DRAFTED` | `SseWrapUpDraftPayload` | The AI drafted the agent's after-call record; sent once, only to that agent. |
| `AGENT_MONITORING_CHANGED` | `SseMonitoringPayload` | What the supervisor named by `agentId` monitors now: the call, the monitored agent, the mode, and whether their phone is connecting, up or failed. The event has no payload when they monitor nothing any more. |
| `DEVICE_REGISTERED` | `SseAgentPresencePayload` | The agent's phone registered with the switch. |
| `DEVICE_UNREGISTERED` | `SseAgentPresencePayload` | The agent's phone no longer holds a registration. |
| `DEVICE_REACHABLE` | `SseAgentPresencePayload` | The registered phone answers the switch's keepalive. |
| `DEVICE_UNREACHABLE` | `SseAgentPresencePayload` | The phone is registered but no longer answers; calls to it will ring out. |
| `BOT_SESSION_STARTED` | `SseBotSessionStartedPayload` | The AI conversation is actually running (the bot leg answering is `PARTY_ESTABLISHED`; the model session opens afterwards and can fail). Supervision only. |
| `CALLBACK_CREATED` | `SseCallbackEventPayload` | A callback was created, by the bot or for the lead of a campaign call. Broadcast. |
| `CALLBACK_UPDATED` | `SseCallbackEventPayload` | A callback moved (claimed, completed, attempted, ...), or the caller added to it later in the same call: `message`, `callerName` or `phoneNumber` changed and `status` did not. Broadcast. |
| `CAMPAIGN_UPDATED` | `SseCampaignUpdatedPayload` | An outbound campaign's progress; at most once a second per campaign. Supervision only. |
| `SYSTEM_LINK` | unstable | Whether the switch connection is up (`isUp`). Broadcast. |
| `SYSTEM_RESET` | `SseSystemResetPayload` | The resume point is gone; refetch state, see above. |

A state event means a state changed. The server does not publish an event to
make a client refresh; a duplicate or illegal transition is dropped rather than
announced. If a screen of yours is stale, that is a missing event worth
reporting.

## Example: a queued call, answered and finished

The raw text below is an abridged copy of what an agent's stream (or any stream holding
`calls:read:all`, which would additionally carry the customer's own leg events)
carries while an inbound call waits in a queue, is offered to the agent,
answered, recorded and ended. The agent is `019a1f00-4c2d-7e55-a1b3-6d9f20c8e714`, the
queue `019a1f00-8a31-7b62-9c07-d41e5a63f2b8`. Each `data:` value is one line on
the wire; it is wrapped here only for reading.

```
id: 48213901
event: QUEUE_JOINED
data: {"version":1,"seq":48213901,"type":"QUEUE_JOINED","occurredAt":"2026-11-02T08:15:41.204Z","callId":"019a3c2e-7b10-7c4e-9a52-3f1d8e6b2a07","callType":"INBOUND","queueId":"019a1f00-8a31-7b62-9c07-d41e5a63f2b8","payload":{"queueName":"Support","fromNumber":"4155550142","joinedAt":"2026-11-02T08:15:41.190Z"}}

id: 48213902
event: QUEUE_COUNT
data: {"version":1,"seq":48213902,"type":"QUEUE_COUNT","occurredAt":"2026-11-02T08:15:41.205Z","queueId":"019a1f00-8a31-7b62-9c07-d41e5a63f2b8","payload":{"queueName":"Support","waiting":1,"longestWaitAt":"2026-11-02T08:15:41.190Z"}}

id: 48213903
event: QUEUE_AGENT_OFFERED
data: {"version":1,"seq":48213903,"type":"QUEUE_AGENT_OFFERED","occurredAt":"2026-11-02T08:15:46.870Z","callId":"019a3c2e-7b10-7c4e-9a52-3f1d8e6b2a07","callType":"INBOUND","queueId":"019a1f00-8a31-7b62-9c07-d41e5a63f2b8","agentId":"019a1f00-4c2d-7e55-a1b3-6d9f20c8e714","payload":{"queue":"Support","fromNumber":"4155550142"}}

id: 48213904
event: PARTY_RINGING
data: {"version":1,"seq":48213904,"type":"PARTY_RINGING","occurredAt":"2026-11-02T08:15:47.102Z","callId":"019a3c2e-7b10-7c4e-9a52-3f1d8e6b2a07","callType":"INBOUND","queueId":"019a1f00-8a31-7b62-9c07-d41e5a63f2b8","partyId":"019a3c2e-9d02-7f13-b6a4-0e7c58d2f391","agentId":"019a1f00-4c2d-7e55-a1b3-6d9f20c8e714","payload":{"fromNumber":"4155550142","toNumber":"1002","extensionNumber":"1002"}}

id: 48213905
event: QUEUE_LEFT
data: {"version":1,"seq":48213905,"type":"QUEUE_LEFT","occurredAt":"2026-11-02T08:15:51.644Z","callId":"019a3c2e-7b10-7c4e-9a52-3f1d8e6b2a07","callType":"INBOUND","queueId":"019a1f00-8a31-7b62-9c07-d41e5a63f2b8","payload":{"queueName":"Support","fromNumber":"4155550142","waitSec":10}}

id: 48213906
event: PARTY_ESTABLISHED
data: {"version":1,"seq":48213906,"type":"PARTY_ESTABLISHED","occurredAt":"2026-11-02T08:15:51.650Z","callId":"019a3c2e-7b10-7c4e-9a52-3f1d8e6b2a07","callType":"INBOUND","queueId":"019a1f00-8a31-7b62-9c07-d41e5a63f2b8","partyId":"019a3c2e-9d02-7f13-b6a4-0e7c58d2f391","agentId":"019a1f00-4c2d-7e55-a1b3-6d9f20c8e714","payload":{"role":"TARGET","state":"TALKING"}}

id: 48213907
event: CALL_RECORDING_STARTED
data: {"version":1,"seq":48213907,"type":"CALL_RECORDING_STARTED","occurredAt":"2026-11-02T08:15:51.702Z","callId":"019a3c2e-7b10-7c4e-9a52-3f1d8e6b2a07","callType":"INBOUND","queueId":"019a1f00-8a31-7b62-9c07-d41e5a63f2b8"}

id: 48213911
event: CALL_USER_DATA
data: {"version":1,"seq":48213911,"type":"CALL_USER_DATA","occurredAt":"2026-11-02T08:16:12.331Z","callId":"019a3c2e-7b10-7c4e-9a52-3f1d8e6b2a07","callType":"INBOUND","queueId":"019a1f00-8a31-7b62-9c07-d41e5a63f2b8","payload":{"changedKeys":["orderId"],"deletedKeys":[]},"userData":{"orderId":"A-10442"}}

id: 48213915
event: PARTY_RELEASED
data: {"version":1,"seq":48213915,"type":"PARTY_RELEASED","occurredAt":"2026-11-02T08:19:30.018Z","callId":"019a3c2e-7b10-7c4e-9a52-3f1d8e6b2a07","callType":"INBOUND","queueId":"019a1f00-8a31-7b62-9c07-d41e5a63f2b8","partyId":"019a3c2e-9d02-7f13-b6a4-0e7c58d2f391","agentId":"019a1f00-4c2d-7e55-a1b3-6d9f20c8e714","payload":{"role":"TARGET","state":"RELEASED","cause":"NORMAL_CLEARING"},"userData":{"orderId":"A-10442"}}

id: 48213916
event: CALL_RECORDING_STOPPED
data: {"version":1,"seq":48213916,"type":"CALL_RECORDING_STOPPED","occurredAt":"2026-11-02T08:19:30.020Z","callId":"019a3c2e-7b10-7c4e-9a52-3f1d8e6b2a07","callType":"INBOUND","queueId":"019a1f00-8a31-7b62-9c07-d41e5a63f2b8","userData":{"orderId":"A-10442"}}

id: 48213917
event: CALL_CDR
data: {"version":1,"seq":48213917,"type":"CALL_CDR","occurredAt":"2026-11-02T08:19:30.031Z","callId":"019a3c2e-7b10-7c4e-9a52-3f1d8e6b2a07","callType":"INBOUND","queueId":"019a1f00-8a31-7b62-9c07-d41e5a63f2b8","payload":{"answeredAt":"2026-11-02T08:15:51.644Z","endedAt":"2026-11-02T08:19:30.018Z"},"userData":{"orderId":"A-10442"}}

: hb

```

The ids jump (`48213907` to `48213911`, ...) because other events on the floor
were not addressed to this identity; that is expected. After `CALL_CDR`, read the
CDR with `GET /cdrs/{callId}`: the event is sent once the finished call's row has
been written, so no delay or retry is needed for it. It is also sent when that
write failed, because it is what says that the call is over; the read then finds
no CDR, or the one from before the call ended. The recording, the transcription
and the agent's after-call record are added to the CDR later, with no second
`CALL_CDR`. The payload's `answeredAt` is the CDR's `answeredAt`; when the CDR
has none, as on a call an agent placed that nobody answered, the payload carries
`endedAt` alone.

The one-off `: hb` line is the 15-second heartbeat.
