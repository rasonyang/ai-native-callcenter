# Design 01 — Telephony Core (ESL, State Machines, mod_callcenter, FreeSWITCH Diffs, Lua)

## 1. ESL integration

**The human path**: `esl.Link` (one ESL inbound connection, auto-reconnecting) → `telephony.Normalize` (the only place raw ESL events become domain `SwitchEvent`s; raw FreeSWITCH events are read only inside `internal/telephony`) → `telephony.Coordinator` + `Registry` (an actor per call: one goroutine mutates it, snapshots go through its mailbox), `agents.Service` (presence FSM, mirrored into mod_callcenter) and `outbound.Service`.

One ESL **inbound-mode** connection (default `127.0.0.1:18021`, password from env). In-repo client (`internal/esl`, adapted from cti-server's): auth handshake, `event plain` subscription, synchronous `api`/`bgapi` with FIFO reply matching, path-unescape preserving `+` in E.164.

**Subscriptions**: `CHANNEL_CREATE, CHANNEL_ANSWER, CHANNEL_PARK, CHANNEL_BRIDGE, CHANNEL_UNBRIDGE, CHANNEL_HOLD, CHANNEL_UNHOLD, CHANNEL_HANGUP_COMPLETE, BACKGROUND_JOB, DTMF, RECORD_START, RECORD_STOP`, `CUSTOM` for `sofia::register`, `sofia::unregister`, `sofia::expire`, `sofia::sip_user_state`, `callcenter::info`, plus the five `mod_audio_stream::*` events (`connect`, `disconnect`, `error`, `json`, `play`) that report on the media tap. The exact set is `Subscriptions` in `internal/telephony/switchevent.go`.

**Command vocabulary** (`internal/telephony/adapter.go`): `originate {origination_uuid=…}…`, `uuid_transfer <uuid> 'm:^:bridge:{…}<ep>' inline` (route-to-endpoint AND blind transfer — **never** `originate`+`uuid_bridge`, per cti-server's production lesson), `uuid_transfer <uuid> <ext> XML <ctx>` (send a live channel through dialplan, used for queue entry), `uuid_phone_event <uuid> talk|hold` (answer, hold and retrieve — never `uuid_answer` / `uuid_hold`, which report success while a browser phone does nothing), `originate {…}<ep> &eavesdrop(<uuid>)` (monitoring), `uuid_audio <uuid> start read mute|stop`, `uuid_send_dtmf`, `uuid_record start|stop`, `uuid_audio_stream start|stop|pause|resume` (transcription tap), `uuid_kill <cause>`, `uuid_setvar`, `uuid_setvar_multi` (one call, ordered variables), `uuid_getvar`, `uuid_exists`, `uuid_dump <uuid> json` (the reconcile reads a channel's variables), `callcenter_config agent|tier|queue <…>` (including `tier list` and `queue list members`), `sofia status`, `sofia status profile <p> reg`, `sofia profile <p> flush_inbound_reg`, `show channels as json`, `create_uuid` (api, at every connect: the dialplan mints the *call* id of every inbound DID call on the switch and the database accepts only a v7, but FreeSWITCH 1.10 ignores `uuid-version=7` and mints v4, so the app asks the switch what it mints; `/readyz` and `aicc doctor` report a violation). Party UUIDs are generated in Go and passed as `origination_uuid`; the app never uses a UUID that `create_uuid` returned.

**`api` or `bgapi`**: every api/bgapi command to the switch is a `*telephony.Adapter` method. Prefer `bgapi`, with the result taken from its `BACKGROUND_JOB`: a blocking `api` runs on the switch's ESL listener thread and holds the one connection the events share, and a `BACKGROUND_JOB` fires only after the command has finished (an originate's `+OK` means the originate has let go of the leg, #333). `bgapi` gives no ordering, because each job runs on its own thread: commands that must apply in order (`uuid_setvar_multi` before `uuid_record`, `callcenter_config agent add` before its `set`s) await each job's result before the next is sent, or stay on `api`. A read whose caller needs the reply inline (`uuid_getvar`, `show channels`) stays on `api`. Which writes still block the link: #407.

**Link management**: reconnect 500ms→30s exponential backoff; state observed everywhere; call-affecting endpoints return `503 switch_down` while down; agent-profile and read endpoints keep working. On (re)connect: recovery reconcile (§6).

**Normalization boundary**: raw FS events are mapped in one place to internal events; header hypotheses (from cti-server, never live-verified) are validated by the M0 spike before hardening. Switch-level facts needed by events (release cause, SIP status, codec) surface as normalized payload fields; business context lives in `userData`. `switchData` (the Genesys-Extensions analog; **designed, not implemented** — no contract field, Go, TS or Lua code carries it) was to be strictly request-side — it exists only on `POST /calls` and in the Lua leg-creation scripts, applied to originate strings / channel variables at this boundary (04 §4).

## 2. State machines (table-driven tests mandatory)

**Call FSM** (aggregate): `CREATED → RUNNING → ENDED`. There is no `ENDING`: a call ends when its last party releases, which is one event, so there was never a moment to be in it — the state was declared, never assigned and never read, and removed 2026-08-24 (**C4**).

**CallType** (Genesys lineage; Go `CallType`, values `INBOUND | OUTBOUND | CONSULT | INTERNAL`): stamped at call creation, **immutable across transfers** — the caller-perspective in/out distinction survives every handoff (an AI outbound callback transferred to an agent still reads OUTBOUND on the agent's screen). Assignment: `INBOUND` — call arrives from a trunk/DID (public context); `OUTBOUND` — we originate to an external number (F4 AI outbound, F5 click-to-dial); `INTERNAL` — both parties are our extensions (e.g. `Local_Extension` dialing); `CONSULT` — a secondary leg created on behalf of an active call (reserved in the contract for the consult-transfer roadmap; MVP emits only the first three). Present on every call event envelope (04 §4).

**Party FSM** (per leg; `party_id` = channel UUID). **This diagram is the specification** (owner, 2026-08-24) — the transition table in `internal/telephony/call.go` implements it, and the table is the only thing that may move a party. Every party event (`PARTY_DIALING/RINGING/ESTABLISHED/HELD/RETRIEVED/RELEASED`) is an edge here and nowhere else:

```mermaid
stateDiagram-v2
    [*] --> Idle

    Idle --> Dialing: EventDialing
    Idle --> Ringing: EventRinging

    Dialing --> Talk: EventEstablished
    Dialing --> Idle: EventReleased

    Ringing --> Talk: EventEstablished
    Ringing --> Idle: EventReleased

    Talk --> Held: EventHeld
    Held --> Talk: EventRetrieved

    Talk --> Idle: EventReleased
    Held --> Idle: EventReleased
```

`EventEstablished` is the edge into `Talk` (Genesys `EventEstablished` naming) and it is **fired by the switch's `CHANNEL_BRIDGE`, not by `CHANNEL_ANSWER`** (owner's rule 2026-08-24, superseding the original answer-driven edge): a leg answering is that leg's own fact and the ledger keeps it as one (`bill_sec`), while being on a call is a fact about two legs. An auto-answer phone picks up in front of nobody; a caller the switch answers to play queue music is talking to nobody.

The first party is the sole originator (enters `Dialing`); later parties enter `Ringing`. Illegal edges are rejected and logged.

**There is no `EventAbandoned`** (owner's ruling 2026-08-24). Abandoning is a hangup like any other, so it is `EventReleased` carrying the cause — which the ledger already reads: `cdrs.missed_reason` separates `ABANDONED_WAITING`, `ABANDONED_RINGING` and `SHORT_ABANDONED` from that cause today. A trigger of its own would buy no information and add an edge that this table and this diagram would both have to keep in step.

**`Queued` is not a party state** (owner, 2026-08-24, on reviewing this section). A party is a channel, and a caller waiting in a queue is a channel that is up with the switch playing them music — nothing about the leg has changed. Where the call *is* is a fact about the call, and this system already holds it there: `call.QueueStays`, one record per passage through a queue (name, `joinedAt`, `bridgedAt`, `leftAt`, cause; a second queue, or the same one again, is a new stay that starts empty, #283), whose latest stay is the live snapshot's `queue`; the `queue_events` table; and the CDR's `queue_id` / `queue_wait_sec` with one `QUEUE` leg per stay in its journey. A second copy on the party could only disagree with them.

It also has no producer and no clean owner here. Queueing is mod_callcenter's, observed through `callcenter::info member-queue-start/-end`; no `CHANNEL_*` event ever says "queued". And neither leg fits the shape the state implies: `Queued → Ringing` would need one leg that waits and then rings, whereas a queued caller and the agent's delivery leg are two different channels — the delivery leg is *created* ringing and never existed while the call waited.

What is lost is only wording: a caller on hold music reads `Dialing`, which is an odd thing to call them. That is a naming question about an existing state, not an argument for a new one — if it ever needs answering, the answer is to rename, not to add. `EventQueued` and `EventDestinationBusy` leave with it; a busy destination is a release carrying that cause, which is how every other ending is already reported.

**`Dialing → Ringing` is forbidden** (owner's ruling 2026-08-24, on reading the first draft of this diagram, which carried the edge). A leg does not change role mid-life: `Dialing` is the party that placed the call and `Ringing` is a party being offered one, so an edge between them would mean a leg became somebody else. Ringback heard by the caller belongs to the *other* party's `Ringing`, not to a second state for the originator. `RINGING → DIALING` is absent for the same reason.

**Where the implementation stands against this diagram** (recorded 2026-08-24, **C56 closed the same day** — every row ruled; the only difference left is shape, not behaviour):

| Spec | Implemented | |
|---|---|---|
| `Idle` as birth and death | no `Idle`; a party is a channel, so it is born already `DIALING`/`RINGING` and ends in `RELEASED`, which is terminal | naming/shape difference, not behaviour: `RELEASED` is the diagram's terminal `Idle` |
| ~~`Queued`~~ — **removed from the diagram** | absent | **resolved 2026-08-24**: not a party state at all, for the reasons above. The implementation was right; a caller waiting in a queue stays `DIALING` and reaches `TALKING` at the bridge. No code change. |
| ~~`Dialing → Ringing`~~ — **removed from the diagram** | forbidden | **resolved 2026-08-24**: the first draft of the diagram carried this edge; owner ruled it must be forbidden. The implementation was right and the diagram is amended. No code change. |
| ~~`EventAbandoned`~~ — **removed from the diagram** | absent | **resolved 2026-08-24**: abandoning is a hangup, so `EventReleased` with the cause is the whole of it. The implementation was right. `EventQueued` and `EventDestinationBusy` left with `Queued`. |

`PartyState` is on the wire (`api.*`, `web/src/generated/api.ts`), so any new state would be a contract change. Nothing here needs one: the diagram and the transition table now say the same thing, and the table is the implementation of this diagram rather than an approximation of it.

**Agent FSM**:

| From | Event | To |
|---|---|---|
| LOGGED_OUT | login (agent enabled ∧ extension is an enabled `AGENT` extension ∧ both free) | NOT_READY(LOGIN) |
| NOT_READY(r) | ready request | READY |
| READY | not-ready request (reason) | NOT_READY(r) |
| READY/NOT_READY | the agent's own sign-out (`/agent/logout`, `/auth/logout`), refused while they are on a call | LOGGED_OUT |
| READY/NOT_READY | force-logout, account suspension, password reset — on a call or not | LOGGED_OUT |
| (an answered agent leg of any call except INTERNAL ends) | after-call work starts | NOT_READY(AFTER_CALL_WORK) until the agent files it — **no timer** (owner directive 2026-08-19; see below) |
| READY | RONA (mod_callcenter marks agent On Break after max-no-answer) | NOT_READY(SYSTEM) |

**Amendment — who owes after-call work (2026-10-20, #272).** The trigger is the agent's own leg hanging up (`CHANNEL_HANGUP_COMPLETE`), read in `Coordinator.Handle`; the call type is the call's stamped `CallType`. An answered leg of an INBOUND or OUTBOUND call (a queue delivery, a click-to-dial) opens a wrap-up; a leg that rang and was never answered does not, and neither does any leg of an INTERNAL call: one colleague calling another is not a customer's call, and it used to cost both of them a disposition and hold both out of the queue. An INTERNAL call that is later transferred out to a customer number still owes nobody a wrap-up, because `CallType` is stamped at creation and never changes: the type says what the call was. Every agent whose leg ends is still taken off the call, whatever the type. Known gap, inherited from the typing (#77): a call a SIP phone dials out by itself is typed INTERNAL at creation whatever it dials, so it opens no wrap-up either until that is fixed; phase 1's browser phone has no direct dial, so every agent call out is click-to-dial, which is typed by its callee.

Reasons: `LOGIN, BREAK, LUNCH, TRAINING, AFTER_CALL_WORK, SYSTEM, SUPERVISOR, DEVICE_LOST`. Agent state rows are written **synchronously in-request** (fail `503 storage_down` rather than acknowledge unrecorded state); the row is locked, the transition is decided against it and written with its history row in one transaction, and only after the commit is it mirrored to the switch and published. Derived `availability` (snapshot-only, wallboard vocabulary): `logged_out → on_call → wrap_up → not_ready → device_unreachable → ready`.

**Device observation**: `sofia::register/unregister/expire` + `all-reg-options-ping` (`sofia::sip_user_state`) + call-setup failure → the presence payload's `isDeviceRegistered` / `deviceAccount`, and the `DEVICE_REGISTERED` / `DEVICE_UNREGISTERED` / `DEVICE_REACHABLE` / `DEVICE_UNREACHABLE` events. This is the "dead browser tab" detector: losing the registration while READY moves the agent to `NOT_READY(DEVICE_LOST)`, and the platform withdraws that reason when the phone registers again.

**Agent state ↔ mod_callcenter sync** (Go is the state owner; callcenter mirrors):

| aicc state | callcenter agent status |
|---|---|
| READY | `Available` |
| NOT_READY(any reason, incl. ACW) | `On Break` |
| LOGGED_OUT | `Logged Out` |

Sync direction Go→FS via `callcenter_config agent set status '<agent_uuid>' '<status>'`; FS→Go only for RONA (observe `agent-state-change` → mirror as NOT_READY(SYSTEM)). ACW is owned by aicc (richer reasons/UI), so callcenter agents are configured `wrap-up-time=0`.

Signing in is what takes calls, not what makes a phone usable: a supervisor monitors from a registered phone without ever leaving LOGGED_OUT (§3 F6, amendment of 2026-12-14).

**Amendment — after-call work is opened for the agent and confirmed by them (owner directive 2026-08-19, second pass).** The record is no longer something the agent creates: the moment after-call work begins the platform writes a `wrap_ups` row with the default disposition (`RESOLVED`), an empty note and `is_confirmed = false`. Done applies whatever they changed and sets it true. Three consequences worth stating: a finished call *always* has a record, so "nobody wrote this up" is a fact a report can read rather than an absence; nothing is required of the agent, because the ordinary call is one press; and `is_confirmed` is the difference between a record somebody looked at and one standing on its defaults, which is what the day's completion rate (`GET /reports/me`) counts. The cockpit still holds an agent out of *going ready* and *dialling out* while a record is unconfirmed — guidance, not a lock, and read from the server so a page reload is not a way past it.

**Amendment — after-call work ends when the agent files it (owner directive 2026-08-19).** The original design gave ACW a per-agent countdown (`agents.wrap_up_time_sec`) that returned the agent to READY by itself. The directive is: enter ACW automatically when the call ends, show the *elapsed* time, require a disposition, offer a note, and end it with Done. A deadline contradicts a required disposition — an agent who waits it out files nothing — so the countdown, its column and `agent_states.wrap_up_ends_at` are gone (migration 00012). What keeps the queue safe is unchanged and is the switch's job: NOT_READY mirrors as `On Break`, so no call is delivered for as long as the agent is writing up the last one. An agent may still leave ACW by choosing another state, or be signed out by a supervisor; the call they were writing up stays theirs to file against until the next one is wrapped.

## 3. Call flows

**F1 Inbound AI call** (the only inbound path — every external number answers with a bot): trunk dials DID → dialplan `aicc_inbound.lua` → `luacc.dids` lookup → sets recording vars, `absolute_codec_string=PCMU,PCMA`, exports `sip_h_X-AICC-*` (call id minted by Lua via `create_uuid`, plus the DID and language) → `bridge sofia/gateway/aicc_bot/<did>` → in-app UAS answers, `aicall` session starts (02). `hangup_after_bridge` stays **false** on the general path: with it on, a bot leg that dies takes the caller down and the fallback below never runs — the failures the fallback exists for are exactly the ones that kill the bridge. The fallback path sets it to true just before its transfer. The DID names only the number, not the flow: the application resolves DID → flow, so flow configuration never becomes part of the switch contract. If the bridge to the bot fails (provider outage, bot at capacity, gateway down), Lua falls back to the DID's `fallback_queue_ext_number` so the caller still reaches a human; a DID without a fallback gets the out-of-service announcement.

**F2 transfer_to_agent** (bot function call): `aicall` → telephony: (a) push rich handoff into the call's `userData` (SSE `CALL_USER_DATA`); (b) `uuid_transfer <caller_uuid> <queue_ext> XML aicc` → caller runs `aicc_queue.lua` → `callcenter(<queue>)`: MOH/announcements, member queued; (c) bot leg receives BYE → provider session closes. `callcenter::info member-queue-start` drives wallboard.

**Agent phone registration path** (verified live 2026-08-13): the web-sip-phone extension registers to `wss://ws.aicc.test/`; the operator-managed Caddy instance terminates TLS with a locally trusted certificate and forwards to FreeSWITCH's `wss-binding` on :7443 (TLS→TLS with `tls_insecure_skip_verify`, because sofia drops REGISTERs whose `Via` transport disagrees with the socket transport). A WebSocket upgrade carrying the `sip` subprotocol answers 200 through that path. Consequence for §5: the digest realm the phone presents is `ws.aicc.test` while the registration is stored under the profile domain, so the Lua directory handler keys on the user id alone. TLS lives entirely in that external proxy — this repo's dev loop stays HTTP-only.

**Amendment — the phone is issued its credentials, not configured with them (2026-09-12).** An agent never types a server, an account or a password into the extension. On login the SPA calls `POST /agent/sip-session`; the platform generates a password for that agent's extension, stores `a1_hash = md5(account:sipDomain:password)`, discards the plaintext and answers with `{sipDomain, wssUrl, account, a1Hash, expiresAt}`, which the SPA hands to the extension over same-origin `postMessage` ([../web-sip-phone-protocol.md](../web-sip-phone-protocol.md)). `expiresAt` is the web session's expiry, so the phone is signed in for as long as the person is. One active session per agent: issuing a new one replaces the previous and flushes the registration it was holding (`sofia profile <profile> flush_inbound_reg <account>@<domain>`), which is also what `DELETE /agent/sip-session` and signing out do. Four consequences:

- **The realm is now a value we choose, not one we discover.** `AICC_SIP_DOMAIN` (defaulting to `AICC_SWITCH_DOMAIN`) is both the digest realm and the domain of the address of record, and it works because the internal profile challenges with `challenge-realm=auto_from`: the realm the phone is asked for is exactly the domain it put in its `From` header, which is the domain it was issued. `AICC_SIP_WSS_URL` (defaulting to `ws://<AICC_SIP_DOMAIN>:5066/`) is the profile's `ws-binding` published to the phone. The paragraph above still describes the realm *observed* in the Caddy dev topology; the lookup rule it produced — key on the user id, never on domain equality — is unchanged and is what lets the two coexist.
- **The static extension password becomes the fallback credential** (*amended 2026-09-16*; as first written it no longer authenticated a registration at all). The directory handler serves one credential per user and the session's comes first: `<param name="a1-hash">` from the agent's active SIP session, and `<param name="password">` from `extensions.password` when there is no live session. Never both — FreeSWITCH verifies a single credential, and which one it used should not be the switch's choice. The refusal survives, narrowed: a `sip_auth` lookup that produced no credential at all still returns nothing. What this buys is the phone the platform did not provision — a handset configured by hand registers again, which is also the static-credential path phase 2's hardware phones need, so it no longer has to be re-opened later.
- **`allow-empty-password=false` is emitted on every directory user, always.** `sofia_reg.c` authenticates a user that carries neither `password` nor `a1-hash` unless that parameter says otherwise — so a handler that answered a lookup with no credential in it would be handing out registrations, not refusing them.
- **Device readiness is derived from the switch, not from the browser.** `sofia::register` / `sofia::unregister` / `sofia::expire` (already subscribed) set `isDeviceRegistered` and `deviceAccount`, and every ESL connect reconciles them from `sofia status profile <profile> reg`, because a registration that arrived while the link was down is otherwise invisible. `POST /agent/ready` answers 409 `DEVICE_NOT_REGISTERED` without one, and losing the registration while READY moves the agent to NOT_READY with reason `DEVICE_LOST` — which the platform withdraws again when the phone re-registers, returning that agent to READY, because `DEVICE_LOST` is the only reason the platform set on its own. The fields ride `GET /agent/presence`, `GET /auth/me` and the `AGENT_*` SSE payload.

**Amendment (2026-10-08, #106): the phone is read at the bound extension, everywhere.** An agent signs in only at the extension bound to them, so `isDeviceRegistered` and `deviceAccount` mean one thing on every surface (`/auth/me`, `GET /agent/presence`, the `GET /agents` roster row, the SSE payload): the device table's entry for the bound extension, signed in or not, `deviceAccount` being that extension exactly when it is registered. The payload takes it from the same read as the presence. A `DEVICE_*` event also reaches the agent bound to the extension while they are signed out (publish only: no switch mirror, no release or restore, no presence change), and is published only when the phone's state differs from what the last `DEVICE_*` event for that extension told the stream; the reconnect sweep's quiet writes do not count as telling. A presence restored at startup at an extension other than the bound one is written LOGGED_OUT.

**Amendment (2026-12-22, #983): several instances answer about one agent.** The database is where an agent's state is decided and read. `agent_states` holds the state, reason, extension, `enteredAt`, the wrap-up under way and the call of the last one; `extension_devices` holds what a switch last said about each phone (no row: nothing heard yet). Every change is one transaction against the locked row, so two instances that change an agent at once end where one would. What stays in a process:

- **The call an agent is on.** `isOnCall` and `currentCallId` belong to the call, and a call belongs to the instance whose switch carries it. Only that instance reports them, so `availability` reads `ON_CALL` only there; `state`, `reason`, the extension, `enteredAt`, the wrap-up call and the phone are the same everywhere. What the others are told is only enough to refuse the agent's sign-out (amendment of 2026-12-23).
- **What this instance's streams were last told of a phone**, which decides whether a `DEVICE_*` event is news to them.
- **The marker that keeps a sign-in apart from a rename or delete of the same agent.** It covers one process. Two instances that mirror one agent at the same moment can also reach the shared call-centre database in either order.
- **The last answers to "who is at this extension" and "who is this callcenter agent".** Both are asked on the one goroutine that consumes switch events, with a short deadline, and the last answer is used only when the query fails, so a leg still finds its agent while the database is away. Everything else a switch event does to an agent (recording a phone, releasing or restoring its agent, benching them for a missed call) has the same deadline, and starting after-call work a longer one, because a call ends once and nothing reports it again: an agent's row can be held by another instance, and one that hangs must not stop the calls of the others. What was given up is logged; the next event or the next switch connect acts again, except on after-call work, which that call then goes without.

Every observation of a phone (register, refresh, unregister, expiry, options ping) writes `extension_devices`, on whichever instance sees it. Stored observations outlive the process, so each ESL connect also corrects them: a successful read of the registrations marks every phone the switch did not list as not registered, except one observed since the read began (by the database's clock), which another switch may have registered meanwhile. A failed read marks nothing. **This requires what several instances require anyway: one registration table shared by every switch (`FS_SOFIA_INTERNAL_DSN`).** Without it, one switch's connect would mark the phones of another as gone and take their agents out of routing.

**Amendment (2026-12-23, #1006): an agent cannot sign out during a call.** `POST /agent/logout` and `POST /auth/logout` answer `409 AGENT_ON_CALL` and change nothing while the agent is on a call: from the moment a leg of theirs rings or dials until their last leg ends, a supervisor's monitoring leg not being one. A busy phone is still rung: that second leg is counted beside the first and leaves it standing. A supervisor's force sign-out, a suspension and a password reset still sign them out, so that a stuck agent can be released. An agent already signed out is answered as such, with a leg still up or not.

The refusal holds whichever instance serves the request. `agent_states.on_call_instance_id` is the `AICC_INSTANCE_ID` of the instance that carries the call, written when the agent's first leg begins and cleared, where it still holds that id, when their last one ends; with no `AICC_INSTANCE_ID` nothing is written. A sign-out is refused if this instance's memory has the agent on a call, or if the row, read under the sign-out's own lock, names another instance. A stored call does not outlive its use: every sign-out that takes effect clears it, and after reading its switch's channels an instance clears its own id from every agent it holds no call for, which is how one that died and came back corrects itself.

A hangup event can be dropped while the link stays up (the event queues hold a bounded number and drop the oldest), and a leg whose end is never heard would keep its agent on a call. So a `GET /calls/mine` that returns calls, which the agent's page makes as it loads and when a call of theirs changes, also starts a check that the answer does not wait for: the switch is asked (`uuid_exists`) about every active leg of those calls, and a leg it says it does not have is given two seconds for its own hangup to arrive and, still active then, is ended through the ordinary hangup path with `CHANNEL_VANISHED`. Only that plain answer counts: a command that times out or fails, or a link that is down, changes nothing.

Accepted: between a restart and the first reading of the switch's channels an instance does not yet know its calls, and a write that fails when a leg begins leaves the other instances without the refusal for that call. After a lost hangup the agent shows as on a call until a page of theirs is reloaded or their next call rings. With several instances only a read that reaches the instance that carried the call repairs it; the stored call of a clear that failed, or of an instance that died, still refuses a sign-out elsewhere until a later call of the agent's ends or a supervisor signs them out. A leg ends once (#1017): a hangup for a leg that has already ended, inferred or heard, writes nothing on the leg and starts no after-call work, so a hangup that arrives more than two seconds after the switch has dropped the channel finds the leg already ended as `CHANNEL_VANISHED` and leaves it so; only the call's bot share is still merged from it. A leg ended this way ends when the check runs, not when the switch dropped it, so the CDR's end time and billed seconds run up to that moment.

**Answering takes about five seconds, by design of the phone** (measured 2026-08-13 on the wire): a remote-control `NOTIFY Event: talk` is answered by the extension in ~6 ms, but the `200 OK` for the INVITE follows ~5.1 s later. The delay is SIP.js's default `iceGatheringTimeout` of 5000 ms elapsing before it can produce answer SDP, not media acquisition, so it is a near-fixed ceiling rather than a variable cost — this environment offers candidate sources (a `198.18.0.1` pseudo-interface, an IPv6 ULA) that never settle, so gathering always runs to the cap. Consequences: the agent UI must show an explicit answering state rather than appearing unresponsive, and queue-delivered calls avoid the wait entirely because they answer from `sip_auto_answer` on the INVITE. If the extension ever lowers that timeout the ceiling drops accordingly; the number is theirs, not ours.

**F3 Agent delivery**: mod_callcenter originates the agent leg to contact `user/<ext>@<domain>` → extension rings; SPA shows popup (SSE `QUEUE_AGENT_OFFERED` derived from `agent-offering` + CHANNEL events with screen-pop payload from `userData`); agent clicks Answer → REST → `uuid_phone_event <agent_leg> talk` → extension auto-answers (BroadSoft NOTIFY) → callcenter bridges caller↔agent (`bridge-agent-start`). Auto-answer queues instead set `{sip_auto_answer=true}` on the agent contact. Wrap-up starts when the agent's own leg hangs up, not at `bridge-agent-end` (§2, Agent FSM): on a transfer the caller talks on without them, and that is where their part of the call ends.

**F4 Outbound AI**: `POST /api/v1/calls {callId?, kind:"AI_OUTBOUND", to, did, language?, userData?}` (the DID names the flow, the language default, the caller id and the trunk) → `originate {origination_uuid=<b>,ignore_early_media=true,origination_caller_id_number=<clid>}sofia/gateway/<trunk>/<number> &park()` → once the leg has answered **and** the originate's job has reported `+OK` (BACKGROUND_JOB; either may come first) → `uuid_transfer <b> 'bridge:{…X-AICC-*}sofia/gateway/aicc_bot/<entry>' inline`. The `+OK` is the point the originate has let go of the leg: a transfer sent at CHANNEL_ANSWER can be overwritten by the originate's own `&park()` and leave the customer on a silent leg (#333). Dialing/retry/timeout stay in FS/ESL; AI resources engage only after answer. Idempotency: client-minted `callId` + CDR ledger (a late retry never redials). An originate whose ESL reply times out is not a failure but an unconfirmed placement, answered `202` and reconciled from what the switch does (10-campaigns §5.6, #221).

**F5 Agent click-to-dial**: REST → originate agent leg (`{origination_uuid,sip_auto_answer=true}user/<ext>` → `&park()`), once it has answered and the originate has reported `+OK` (as F4, #333), transfer-inline-bridge to `sofia/gateway/<trunk>/<number>`. Agent-first, per cti-server.

**F6 Monitor/whisper/barge**: originate supervisor leg `{sip_auto_answer=true}user/<sup_ext> &eavesdrop(<agent_party_uuid>)`; whisper/barge via `eavesdrop_enable_dtmf`-style control or re-originate with `queue_dtmf 1|2|3` (listen/whisper A/barge modes). mod_conference not required (absent from this build).

**Amendment — a supervisor's phone needs a registration, not a sign-in (owner decision 2026-12-14, #203).** `MonitorCall` rings the extension the supervisor is signed in at, else the one bound to their agent identity, and checks only that that phone is registered and in service; it reads no presence state. A registration alone changes nothing in presence or in mod_callcenter: with nobody signed in at the extension it only publishes `DEVICE_*` to the bound identity (amendment of 2026-10-08 above). A queue offers a call only to an agent who is `Available` (READY, at a registered, in-service phone) and holds a tier, so a supervisor who never signs in is offered nothing, whatever their phone does. Their identity is mirrored to mod_callcenter as `Logged Out` at provisioning, as before (one the demo seed writes reaches mod_callcenter only when it is edited or signs in, and an agent the switch does not know is offered nothing either). The supervisor's page therefore registers the phone and never signs in; a supervisor who means to take calls can still `POST /agent/login`. The monitoring leg is an established dialog that neither the presence sign-out nor the revoked phone credential ends, so signing out (`POST /auth/logout`) hangs it up at that same phone (`Coordinator.EndMonitoring`), after presence has agreed to the sign-out (#1006) and before the credential is revoked; a session that merely expires has no server-side moment to do so, and its leg lasts until the call ends or the supervisor hangs up.

**Amendment — a mode change asks a busy phone again (#203).** Changing mode ends the leg at the supervisor's phone and originates the next at once, and a one-line browser phone that has not finished ending the first answers the second 486 (measured live: the originate's BACKGROUND_JOB said `USER_BUSY` after the request had answered `202`, and the supervisor was connected to nothing). So when the request ended a leg at that phone, or superseded an originate to it that had not settled, the coordinator reads the originate's job result and asks again on `USER_BUSY` after a short pause, a bounded number of times (`internal/telephony/monitor.go`); a first monitor refused busy, any other cause and the last busy are logged once at WARN, and the `202` stands.

**F7 Overflow**: `callcenter()` returns with `cc_cause` (`timeout`/`no_agent`/abandoned) → `aicc_queue.lua` reads the queue's overflow action from PG: `bot_flow` (re-bridge to aicc_bot with the message-taking flow; creates a callback record via the flow's tool) / `announce_hangup` / `forward` (transfer to queue/number). After-hours check happens in `aicc_inbound.lua` before queue entry (queue `hours` config).

## 4. mod_callcenter contract

**Queue definitions** — rendered from PG by the Lua `configuration` xml-handler on demand; Go triggers `callcenter_config queue reload <name>` after a write that leaves the queue enabled. After a delete, or an update that leaves it disabled, it sends `queue unload <name>` instead, and only if no caller is waiting in the queue; one kept for its callers is unloaded by a later `POST /queues/reload`. Parameter mapping (PG → callcenter.conf):

| PG `queues` column | callcenter param |
|---|---|
| strategy (`LONGEST_IDLE_AGENT` default, `ROUND_ROBIN`, `TOP_DOWN`, `AGENT_WITH_LEAST_TALK_TIME`, `AGENT_WITH_FEWEST_CALLS`, `RANDOM` — our enum; mapped to callcenter tokens like `longest-idle-agent` only inside Lua/adapter, per 07 §5) | `strategy` |
| moh_sound (stream ref, default `$${hold_music}`) | `moh-sound` |
| max_wait_sec | `max-wait-time` |
| max_wait_no_agent_sec | `max-wait-time-with-no-agent` |
| announce_sound / announce_frequency_sec | `announce-sound` / `announce-frequency` |
| tier_rules (jsonb: `isApplied`, `waitSec`) | `tier-rules-apply` / `tier-rule-wait-second` |
| discard_abandoned_after_sec / is_abandoned_resume_allowed | `discard-abandoned-after` / `abandoned-resume-allowed` |

Live check 2026-08-13 confirmed this build's queue behavior fields, including `agent_no_answer_status` defaulting to **On Break** — matching the RONA mirroring in §2 — plus optional params we may map later (`ring_progressively_delay`, `skip_agents_with_external_calls`). The stock static `support@default` queue currently loaded is exactly what D4 replaces.

**Agents/tiers** — managed at runtime by Go over ESL: `callcenter_config agent add <uuid> callback` + `agent set contact` (`user/<ext>@<domain>` or `{sip_auto_answer=true}user/…`), `agent set status`, `tier add/set/del <queue> <agent> <level> <position>`; mirrors `queue_agents` (levels/positions from the staffing UI). Agent params: `max-no-answer=1`, `no-answer-delay-time=<per-queue RONA delay>`, `wrap-up-time=0` (aicc owns ACW), `reject-delay-time=3`.

**`odbc-dsn`** → `pgsql://` DSN so callcenter's runtime tables (`agents/tiers/members`) live in PG — **M0-verified on 1.11.1**, in a **dedicated `aicc_fs` database** (the module creates unqualified public-schema tables; a shared database would collide with our `agents`). Go reads live state from events and uses these tables only as a reconcile source.

**Events consumed** (`CUSTOM callcenter::info` → normalized): `member-queue-start/-end` (+cause), `agent-offering`, `bridge-agent-start/-end`, `agent-state-change`, `members-count`. These drive: wallboard waiting counts, `queue.*` SSE, per-call queue timings in CDR, RONA mirroring. Reconcile: periodic (30s) `callcenter_config queue list members|agents` diff against the registry (protects against missed events).

**Amendment (2026-12-23, #980): a shared call-centre database and the reset at module load.** A switch that loads mod_callcenter (its start, or `reload mod_callcenter`) sets every agent row of the database to `Waiting` and every tier to `Ready`, whichever switch the agent is talking on, so the next waiting caller could be offered to a talking agent. The module is not changed; each instance repairs the calls of its own switch:

- It keeps its live queue calls in memory: agent leg channel → callcenter name and call id. A leg enters at `bridge-agent-start` and leaves at the first of `bridge-agent-end` and the leg's hangup. Each reconcile rebuilds the set from the legs that carry `cc_agent` and `cc_agent_bridged` and are not the member's own. A complete listing drops the legs that are gone or say `cc_agent_bridged=false`; a listed leg without the variable stays, because the module sets it only some seconds after `bridge-agent-start`.
- While the set is not empty and the link is up, a pass every 2 s reads one `callcenter_config agent list`, and sends `agent set state_if_waiting <agent> 'In a queue call'` only for an agent of the set that the list shows `Waiting`. Reading first keeps the cost of a pass from growing with the number of calls on the one blocking command at a time of the event socket. A pass also runs at the end of each successful live-channel reconcile.
- After a write that took effect, or one whose reply never came, the leg must still be in the set and up (`uuid_exists`). If it is not, the call ended around the write: `agent set state <agent> Waiting` is sent if the row still says `In a queue call`, on this leg or on none, and the agent has no other live leg here. A check or a write that fails is made again on a later pass. A pass ends at the first command that gets no answer.
- A reload on the agent's own switch needs nothing: unloading the module takes the `callcenter` application away, which hangs up the calls in its queues (v1.11.5).
- The pass runs with or without `AICC_INSTANCE_ID`. Tiers are not written: `state` alone keeps the dispatcher off the agent.

What stays open: the agent can be offered between the reset and the next pass; an offer ringing at the reset is not held; `external_calls_count` is not restored; the agents of a switch that died during a queue call are released by hand (`freeswitch/README.md`).

## 5. Lua deliverables (`freeswitch/scripts/`, versioned in repo)

| Script | Binding / entry | Function |
|---|---|---|
| `aicc_xml.lua` | `xml-handler-bindings="directory\|configuration"` | `directory`: serve users from `luacc.directory` view (REGISTER auth + caller-id vars, per-agent `sip_auto_answer`) — lookups key on the user id, never realm equality (M0: WSS clients present realm `ws.aicc.test` while registrations store under the IP domain). `configuration`: serve **only** `callcenter.conf` from `luacc.queues`; return nothing for every other section/key → FS falls back to static files. |
| `aicc_inbound.lua` | dialplan `public` catch-all | DID lookup → hours check → recording vars → route to bot gateway (X-headers) or queue extension; unknown DID → reject. |
| `aicc_queue.lua` | dialplan queue extensions | `answer` → `record_session` (if enabled) → `callcenter(<queue>)` → overflow handling per `cc_cause` (F7). |

**DB access**: `freeswitch.Dbh("pgsql://…")` (mod_pgsql is loaded; no ODBC needed), read-only role `aicc_lua` with GRANT on `luacc.*` views only. **Caching strategy: none (per-lookup query), justified**: lookups are REGISTER auth (~50 agents / registration interval), inbound call setup (≤5/s at target load), and queue-conf render (only on reload) → worst case < 20 qps of single-row indexed SELECTs. Dbh handles are pooled by FS core. If measurements ever disagree, an in-Lua TTL memo (5s) is the documented escalation — correctness-first default is no cache.

**Amended 2026-09-12, again 2026-09-16**: the `directory` binding serves exactly one credential per user, with `allow-empty-password=false` beside it always. It is the a1-hash of the agent's *active* SIP session where there is one, and `extensions.password` where there is not, so a phone the platform provisioned and a phone somebody configured by hand can both register. It refuses a `sip_auth` lookup only when neither exists — see §3's amendment for why `allow-empty-password` is not optional.

**Contract rule**: Lua reads only `luacc.*` views; Go migrations may reshape base tables freely but every migration touching them must keep the views' shapes (reviewed as a pair — the "shared contract" from the mandate, see 03 §4). Upstream mod_callcenter tokens (`longest-idle-agent`, agent statuses `Available`/`On Break`) are produced only inside these scripts and the Go adapter from our SCREAMING_SNAKE enums — they never appear in views, domain code, or the API (07 §5).

## 6. Recovery & degradation

On start and every ESL reconnect: load live-call snapshots from PG, `show channels as json`, then adopt / adopt-as-new (grace window) / orphan-hangup / close-with-`system_recovery`; established media is never touched; HTTP binds only after recovery. mod_callcenter members survive an aicc restart untouched (queueing is FS-side — a benefit of T1). Degradation matrix: ESL down → 503 on call ops only, SSE keeps flowing; PG down → 503 on state-changing ops, events continue from memory; PG required at startup. Single-instance guard: PG advisory lock.

**As implemented (#157).** On the first connect and every reconnect the app runs `show channels as json`, reads each live channel once with `uuid_dump <uuid> json` (the listing carries no channel variables), and feeds what it finds through the ordinary normalizer: channels the registry does not own are adopted with the switch's own creation, answer and bridge times; channels it already owns are not replayed. The dump carries the ring-progress headers `Caller-Channel-Progress-Time` and `Caller-Channel-Progress-Media-Time`, though not the `variable_progress*_uepoch` variables (measured on 1.11.5, #591), so an answered leg replayed from it keeps its ring start even if its hangup is lost later. Then, for legs this application originated or bridged: a ringing AI-outbound or click-to-dial leg is re-armed for what is left of `AnswerWindow` counted from the channel's creation (hung up with `ALLOTTED_TIMEOUT` if none is left, or with `RECOVERY_ON_TIMER_EXPIRE` if the bridge target cannot be rebuilt); an answered leg still parked is hung up with `RECOVERY_ON_TIMER_EXPIRE`, unless the process still holds its continuation and the window is open (an answer lost in an ESL blip), in which case the continuation runs; on a cold start only, a leg bridged to the bot gateway with no in-process session is abandoned and hung up the same way (customer leg first, then bot leg) once its bridge is past `botSessionGrace`; a bridge younger than that grace, or of unknown age, gets a second look once the grace has passed (counted from the cold pass when the age is unknown), ending the call only if it still has no session and its caller is still bridged to that bot leg, retrying on a timer and on the next reconnect if the switch check or kill could not be completed (#1029). If the customer leg already carries `aicc_bot_started` at the cold pass with no session, its CDR is handed over immediately so a hangup before the second look still writes its row; otherwise a session that opens during the grace keeps its own row. Elapsed times are the switch's own clock. A registry channel absent from a complete listing is closed through the normal hangup path with the cause `CHANNEL_VANISHED`; a leg that had already ended, still bound because its call goes on, keeps its own ending (#1017). Channels without `aicc_call_id`, supervisors' monitoring legs and harness legs are left alone. Outbound admission (`Dial`, `DialAI`) waits for the first reconcile; a reconnect does not gate. Not implemented from the list above: loading snapshots from PostgreSQL, the adopt-as-new grace window.

## 7. FreeSWITCH configuration diffs (for approval — the complete set)

**D1 `autoload_configs/modules.conf.xml`**: `<load module="mod_callcenter"/>` (shipped in `freeswitch/conf`); the stale custom-TTS module `<load>` line deleted. *Status: landed — the repo's image loads it, and `deploy/` starts from a clean file.*

**D2 `vars.xml`**: `global_codec_prefs=OPUS,G722,PCMU,PCMA8` → `…,PCMA` (typo fix; restores A-law).

**D3 `autoload_configs/lua.conf.xml`**:
```xml
<param name="xml-handler-script" value="aicc_xml.lua"/>
<param name="xml-handler-bindings" value="directory|configuration"/>
```
Static directory users 1000–1019 remain as fallback during migration; removed in a later cleanup diff once DB directory is verified.

**D4 `autoload_configs/callcenter.conf.xml`**: replace stock content with `odbc-dsn` param (pgsql DSN) and no static queues (queues come from the xml-handler). *Status: the handler landed, but the stock `support@default` queue sat in this file until 2026-09-16 — it is the fallback FreeSWITCH loads when the handler declines on an unreachable database, so it could still install a domain-named queue. The `<queues>` block is now empty.*

**D5 `sip_profiles/external/local6060.xml`** → replaced by `aicc_bot.xml`:
```xml
<gateway name="aicc_bot">
  <param name="proxy" value="$${aicc_bot_host}:$${aicc_bot_port}"/>
  <param name="register" value="false"/>
  <param name="ping" value="30"/>
</gateway>
```
(No `sip:` scheme in the value; `aicc_bot_host` / `aicc_bot_port` are injected per deployment and must not be loopback (`freeswitch/conf/sip_profiles/external/aicc_bot.xml`). `ping` gives real OPTIONS keepalive; the old `expire-seconds` was inert. Our UAS answers OPTIONS 200.)

**D6 dialplan** — ~~as originally written~~ **SUPERSEDED 2026-08-22 by D6a**. Original: remove custom extensions `outbound_test` (default.xml + public.xml), `bridge-to-local-9999`, `bridge-to-ai-6060` (public.xml), and delete the legacy bot dialplan file under `dialplan/public/` (the file defining the 95013/95015 routes; old bot retired per T6). Add `public/05_aicc.xml` (catch-all → `lua aicc_inbound.lua`) and `default/05_aicc.xml` (`^(7\d{3})$` queue extensions → `lua aicc_queue.lua $1`; **internal extension dialing stays on the stock `Local_Extension`**).

**D6a dialplan — aicc owns a context of its own (owner directive, 2026-08-22)**: every SIP account `aicc_xml.lua` serves is placed in the **`aicc`** context (`user_context`), and **all aicc routing lives there**. Shipped as one standalone file, `freeswitch/conf/dialplan/aicc.xml`; the stock dialplan is not edited, and the include D6 put into `dialplan/default/` is withdrawn. Inbound keeps its doorway at `public/05_aicc.xml`, because that is the context a carrier gateway hands calls to and forcing a custom one on every trunk would be the larger intrusion; everything it delegates to runs in `aicc`. The four places that named `default` — `adapter.go` `TransferToExtension`, `outbound.go` click-to-dial, `aicc_queue.lua`, `aicc_inbound.lua` — now name `aicc`.

> **Why D6 was wrong.** Leaving extension-to-extension dialling on the stock `Local_Extension` works as telephony and fails as a call centre. Those legs carry no `aicc_*` variables, so the application sees an unattributed pair of channels, mints a call around them, and gets both direction and roles wrong — the agent *being rung* was shown "Calling out", their caller's leg, and an OUTBOUND badge on an internal call (owner-reported 2026-08-22, live). The same rule falls through to voicemail on no-answer, and each successor leg becomes its own CDR row with a voicemail greeting booked as a handled agent call (**C24**). Both are consequences of routing aicc calls through rules that were never about aicc, and both disappear by not doing that. **Agent-to-agent internal calls go through the aicc routing chain like everything else.**
>
> **`user_context` alone does not get a phone into this context — the profile does.** Setting
> it on the directory user is necessary but inert here, and three live attempts on 2026-08-22
> established why, in this order:
>
> 1. `user_context=aicc` alone changed nothing. A phone's INVITE takes the **profile's**
>    context, `public`, and `public.xml`'s stock `public_extensions` rule transfers `10xx` to
>    `XML default` before anything of ours is reached. **A FreeSWITCH restart made no
>    difference**, which ruled caching out — the path is structural.
> 2. Ordering cannot win it. Our include sits at `public.xml:61`, *below* the stock rule at
>    `:46`, and an include's position is fixed in the file rather than by filename.
> 3. `internal_auth_calls=true` did not fix it either. `apply-inbound-acl="domains"` admits LAN
>    devices without a challenge regardless, so the directory is still never consulted.
>    (It was turned on anyway, on the owner's instruction: unauthenticated INVITEs from anything
>    on the LAN is not a posture a call centre should ship. It is hardening, **not** the fix.)
>
> What works is **`sip_profiles/internal.xml` → `<param name="context" value="aicc"/>`**: calls
> start in aicc and never pass through `public` at all. `user_context=aicc` stays set so both
> mechanisms agree wherever the directory *is* consulted. Inbound from a carrier keeps its
> doorway in `public`, because that profile is a different one and untrusted inbound belongs
> there.

> Nothing from the stock context is inherited. Feature codes an agent phone never uses — call pickup, park, redial, the voicemail keys — are absent by choice; anything an agent genuinely needs is added to `aicc.xml` explicitly. Deployment-specific trunk rules (this laptop's `pstn_gateway`, a real carrier elsewhere) are added to the same context by the deployment, not to `default`.

**D7 `autoload_configs/switch.conf.xml`**: `sessions-per-second` 30 → 100 (outbound AI ramp headroom), `max-sessions 1000`, `uuid-version 7`. The switch's RTP range is 20000–25999 (an odd end keeps the last RTCP port inside the range), 3,000 legs, below the bot's 26000–29999 and Linux's ephemeral ports at one RTP/RTCP pair per leg; a call holds two legs. The image once shipped 16384–16584, 101 legs. `FS_RTP_START_PORT`/`FS_RTP_END_PORT` move it at boot, and the compose files that publish ports narrow it (macOS installer 20000–20199, 100 legs; manual quick start 20000–20099, 50 legs) and publish the same range.

**D8 deploy step (documented, not a diff)**: copy `freeswitch/scripts/*.lua` → `/usr/local/freeswitch/scripts/`, create `aicc_lua` PG role, `reloadxml`, then **restart FreeSWITCH once**: binding an xml-handler requires mod_lua to load with the new config, and mod_lua is not unloadable, so `reload mod_lua` answers "Module is not unloadable" and leaves the binding inactive (verified on 1.11.1 — a database-only extension stays invisible to `user_exists` until the restart). Afterwards `reload mod_callcenter` picks up the database-rendered queues, and later script edits need no reload at all. ESL stays `127.0.0.1:18021` (documented; configurable in aicc).

No changes to: sofia profile ports/WS bindings (already correct), ACLs, event_socket, directory XML (fallback until cleanup).
