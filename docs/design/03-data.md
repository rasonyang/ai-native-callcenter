# Design 03 — Data Model, Migrations, Storage

Naming here follows [07-naming.md](07-naming.md) (mandatory): tables plural snake_case, columns singular snake_case, `xxx_at` timestamptz, `xxx_sec`/`xxx_ms` durations, `is_`/`has_` booleans, enum columns store SCREAMING_SNAKE strings byte-identical to JSON, jsonb keys lowerCamelCase, `idx_`/`uq_`/`fk_` constraint names.

## 1. Ownership & tooling

One PostgreSQL 18 instance. App database `aicc` with schemas: `public` (app tables, owned by Go migrations) and `luacc` (**views only** — the FreeSWITCH/Lua read contract). mod_callcenter's runtime tables live in a **dedicated database `aicc_fs`** in the same instance (M0 finding: the module creates unqualified `public` tables named `agents`/`tiers`/`members`, which would collide with ours in a shared database; created/managed by FS, never by us). Migrations: **goose** (embedded SQL, run automatically at startup, `goose up` CLI escape hatch). All DB access through sqlc-generated code (`internal/store/sql/*.sql` → `internal/store/queries/*.go`, one generated package, `sqlc.yaml`); no raw SQL in services.

## 2. Tables (condensed; authoritative DDL lives in migrations)

**Identity & agents**
```sql
users(id uuid pk, username citext unique, password_hash text, display_name text,
      role varchar check in ('AGENT','SUPERVISOR','ADMIN'),
      status varchar check in ('ACTIVE','SUSPENDED') default 'ACTIVE',
      created_at, last_login_at)
sessions(id uuid pk, user_id fk, token_hash bytea, ip inet, created_at, expires_at)   -- revocable cookie sessions
api_keys(id uuid pk, name varchar(128), key_hash bytea unique, key_prefix varchar(16),
         status varchar check in ('ENABLED','REVOKED') default 'ENABLED',
         scopes text[], created_at, created_by uuid, last_used_at, revoked_at)   -- 00029, 2026-08-31;
                                   -- name widened from 120 to the contract's 128 by 00046 (#370)
                                   -- the second credential (04 §2). What it replaces was one shared
                                   -- secret in AICC_API_KEY, sent as X-AICC-Api-Key, reaching two
                                   -- operations while standing in for a supervisor nobody could name.
                                   -- Only the SHA-256 is stored, so authentication is a lookup on
                                   -- key_hash and nothing here can produce the secret again: a lost
                                   -- key is revoked and reissued, never recovered. key_prefix is for
                                   -- display and is deliberately not indexed — a lookup by prefix is
                                   -- a lookup by something readable off a screenshot.
                                   -- Two states, and REVOKED is terminal: ck_api_keys_revoked_at
                                   -- keeps the two halves of that fact from disagreeing, and both the
                                   -- revoke and the edit carry `AND status = 'ENABLED'` in their own
                                   -- WHERE rather than in a caller's if. There is no hard delete —
                                   -- a key that ever authenticated is named in the audit trail, and a
                                   -- row that can vanish makes that trail unreadable.
agents(id uuid pk, user_id uuid unique fk,
       is_auto_answer bool default false, default_extension_id uuid null fk)   -- wrap_up_time_sec dropped in 00012: after-call work has no deadline
agent_states(agent_id pk fk, state varchar check in ('LOGGED_OUT','NOT_READY','READY'),
             reason varchar null,          -- 'LOGIN','BREAK','LUNCH','TRAINING','AFTER_CALL_WORK','SYSTEM','SUPERVISOR','DEVICE_LOST'
             extension_number text null, entered_at timestamptz,
             wrap_up_call_id uuid null,    -- the wrap-up under way
             last_wrap_up_call_id uuid null,   -- the last one begun, kept until sign-out so a late filing lands on its call (00058)
             on_call_instance_ids text[] default '{}')   -- every AICC_INSTANCE_ID carrying a call of the agent's, each refusing their
                                               -- sign-out elsewhere; an instance adds and removes only itself (with the leg, by its
                                               -- reconcile), and a sign-out empties it (00061)
                                           -- THE row, written in-request under its lock; entered_at is what the cockpit counts up from
extension_devices(extension_number text pk, is_registered bool, is_in_service bool,
                  updated_at timestamptz)  -- what a switch last said of a phone (00058); no row = nothing heard.
                                           -- No fk: a phone may register before it is bound. updated_at moves on
                                           -- every observation; the sweep at a switch connect skips newer rows
agent_state_logs(id bigserial, agent_id, state, reason, entered_at, exited_at)        -- occupancy/reports
```

**Telephony config** (fields feeding Lua/callcenter marked ★)
```sql
extensions(id uuid pk, number text unique ★, kind varchar check in ('AGENT','BOT','PLAIN') ★,
           password text ★,               -- write-only via API; read by the Lua directory handler
           display_name text, is_enabled bool ★, created_at)
queues(id uuid pk, ext_number text unique ★,                 -- dialable 7xxx
       name text unique ★, display_name text,
       strategy varchar ★ default 'LONGEST_IDLE_AGENT'      -- our enum; Lua/Go map to callcenter tokens at the boundary
         check in ('LONGEST_IDLE_AGENT','ROUND_ROBIN','TOP_DOWN','AGENT_WITH_LEAST_TALK_TIME',
                   'AGENT_WITH_FEWEST_CALLS','RANDOM'),
       moh_sound text ★, max_wait_sec int ★, max_wait_no_agent_sec int ★,
       announce_sound text ★, announce_frequency_sec int ★,
       tier_rules jsonb ★,                                   -- {"isApplied":bool,"waitSec":int,"noAgentSkip":bool}
       discard_abandoned_after_sec int ★, is_abandoned_resume_allowed bool ★,
       sla_threshold_sec int default 20, is_recording_enabled bool default true ★,
       hours jsonb ★,                                        -- [{"weekday":1,"open":"09:00","close":"18:00"}]
       overflow jsonb ★,                                     -- {"type":"BOT_FLOW"|"ANNOUNCE_HANGUP"|"FORWARD", …camelCase…}
       is_enabled bool ★)
       -- rona_delay_sec was here and was removed (00025, 2026-08-25). mod_callcenter keeps
       -- the RONA delay on the *agent* (no_answer_delay_time), because an agent tiered into
       -- two queues can only have one; a per-queue column had nowhere to be delivered and
       -- nothing ever read it. The delay itself rides agent registration (W2).
queue_agents(queue_id fk, agent_id fk, level int default 1, position int default 1, pk(queue_id,agent_id))
dids(id uuid pk, number text unique ★, language varchar ★,   -- BCP 47 lowercase 'en'/'zh' (external standard, see 07 §7)
     flow_id uuid null → flows ON DELETE RESTRICT,            -- every external number answers with a bot flow; null only between `POST /dids` and `flowadd -did` (00003, 00008)
                                                              -- target: NOT NULL; blocked on a DID form that can pick a flow (there is a /flows read endpoint)
     fallback_queue_id uuid null ★,                           -- only for "the bot cannot run": provider outage, capacity
     is_recording_enabled bool ★, description text, is_enabled bool ★)
-- trunks(...) was here and is GONE (00021, 2026-08-25). Zero rows in every deployment:
-- nothing ever wrote to it and nothing could have read it into effect. A gateway is
-- defined in the switch's own sofia profile XML and read when that profile loads, so
-- turning a row here into a gateway would have needed a luacc.trunks view, an aicc_xml.lua
-- that served the sofia section, and a profile rescan per edit — switch work for a thing a
-- single-host deployment has one of and configures once. What replaced it is the half that
-- was real: the trunk's *live state*, read from the switch and shown in /system/health.
-- Reading that needs no table.
```

**Flows**
```sql
flows(id uuid pk, slug text unique, name text, draft_spec jsonb,
      published_revision_id uuid null, published_at, updated_at, updated_by)
flow_revisions(id uuid pk, flow_id fk, spec jsonb, note text, created_by, created_at)  -- publish = insert + point
```
Spec = **DSL v2** (v1 re-keyed to lowerCamelCase per 07 §7: `specVersion`, `initialNode`, `maxTurns`, …; enum-like values SCREAMING_SNAKE). A node carries `instruction` and, optionally, `announce` — a bilingual line the bot says as written on entering the phase (02 §6). Server-side validation mirrors the Designer's Validate (reachable nodes, defined targets, known tools, bilingual completeness). One further check runs on **publish** only, because it depends on the installation rather than the document: where the deployment's speech provider cannot be prompted to speak by text, a terminal node without an `announce` is refused (`TERMINAL_ANNOUNCE_REQUIRED`).

**Calls & artifacts**
```sql
live_calls(call_id uuid pk, snapshot jsonb, updated_at)          -- DESIGNED, NEVER MIGRATED (see below)
                                   -- Amended 2026-08-31: this table does not exist, and `rg live_calls .`
                                   -- matches only this note.
                                   -- The registry's snapshot
                                   -- is in memory only, so a restart mid-call loses the in-flight
                                   -- tail — accepted, and the same thing that happens to the bot
                                   -- transcript. Left written down rather than deleted: it is a
                                   -- design that was never built, not a table somebody dropped.
cdrs(call_id uuid pk, started_at, answered_at, ended_at,
     -- answered_at: when the call became billable. Between two extensions it is the callee's
     -- answer; on an agent's call to a bot number, the bot's answer; absent when nobody beyond
     -- the placing phone answered (a phone auto-answering the call it is placing is not an
     -- answer; bill_sec stays 0) (#330).
     call_type varchar check in ('INBOUND','OUTBOUND','CONSULT','INTERNAL'),  -- Genesys-style, caller-perspective; immutable across transfers
     language varchar,                                            -- 'en'/'zh'
     from_number text, to_number text, did text, flow_id uuid, queue_id uuid,
     agent_ids uuid[], primary_agent_id uuid,
     ring_sec int, bot_sec int, queue_wait_sec int, talk_sec int, total_sec int,
     status varchar check in ('ANSWERED','NO_ANSWER','BUSY','FAILED'),
     hangup_cause text,                                           -- FS Q.850 token (already SCREAMING_SNAKE upstream); platform tokens sit beside them: OVERFLOW, BOT_BRIDGE_UNCONFIRMED, SESSION_LIMIT, SILENCE_LIMIT, BOT_START_FAILED, MAX_CALL_DURATION (the switch ended the call at the deployment's maximum, #637)
     missed_reason varchar null check in ('SHORT_ABANDONED','ABANDONED_RINGING','ABANDONED_WAITING',
                                          'AGENTS_DID_NOT_ANSWER','NO_AVAILABLE_AGENT'),
                                       -- amended 2026-08-25 (00023): OUT_OF_HOURS left the vocabulary.
                                       -- Nothing decides it — there is no schedule on a queue for it to
                                       -- read — and the contract now names this list as an enum, where an
                                       -- undecidable value is a promise to clients and two translations
                                       -- owed for a call that never comes. It returns with the feature.
     disposition text, is_contained bool, has_recording bool,
     is_recording_started bool,  -- added 2026-12-24 (00060, #538): the switch announced RECORD_START for the
                                 -- call, where there is recording storage. Never cleared by a later write.
                                 -- §3 recordingState is derived from it.
     call_ends_by_at timestamptz,  -- added with it: set on a row written while its call was still up, to the latest
                                 -- the call can end by the switch's maximum, and then to when it did end.
                                 -- NULL: ended_at is the call's end.
     user_data jsonb,      -- business context (ticketId, slots); merge-patched during the call
     tech jsonb,           -- CDR technical tab: sipCallId, codec, IPs; on a call placed to an outside number also sipStatus, ringStartedAt and endedBy (PEER or PLATFORM) of the carrier-facing leg (release cause is the hangup_cause column)
     legs jsonb,
     unbacked_claims text[] check <@ ('TRANSFER','LOOKUP','MESSAGE','FAREWELL'))
                                       -- added 2026-10-01 (00034, #44): each kind of claim the bot made in a
                                       -- turn with no tool call behind it ("I'm transferring you" with no
                                       -- transfer_to_agent). Detected from the bot's transcript. The column
                                       -- changes nothing, not is_contained either; the call acts on a lookup,
                                       -- transfer or message claim once, with a cue (#438). Reaches the human path's row
                                       -- through the aicc_bot_unbacked_claims channel variable.
     -- legs: [{"kind":"TRUNK"|"DIALING"|"BOT"|"QUEUE"|"AGENT","label":…,"durationSec":…,"note":…}]
     -- One hop per stretch of the call, in the order joined: TRUNK a leg to the carrier (the
     -- customer's own, or the one a person dialled out on), BOT the AI flow that served it, QUEUE
     -- one per queue stay, AGENT one of our phones. DIALING is what is left when nobody answered:
     -- the number the call was ringing when it ended (to_number: an agent's own extension is the
     -- placer, from_number, never the label), with no duration of its own. An answered
     -- call is never DIALING, even when nothing joined it afterwards — its journey is the leg it
     -- was answered on, from answered to ended, which is bill_sec's window (#313). A bot that was
     -- meant to take the call and never joined is not a BOT hop, because BOT means the journey
     -- reached it (its leg answered, its time, or its hand-over; a bot leg dialled and never
     -- answered is none of them): flow_id names what the call was placed for, and hangup_cause
     -- how it ended. The hop of a leg follows one rule (journeyHop): an agent's or one of our
     -- extensions' leg is AGENT, a leg facing a carrier TRUNK, and nothing on an INTERNAL call
     -- faces a carrier. Whether a call was answered is its status, never its originator's own
     -- answer: an agent's phone auto-answers on every call it places, so a click-to-dial whose
     -- trunk leg never came up is NO_ANSWER and DIALING.
     -- flow_id: the DID's flow. The bot stamps it on the caller's channel (aicc_flow_id) when it
     -- starts the conversation, on every call, and writes it on the rows it writes itself; the AI
     -- outbound originate stamps it on the customer leg from its first moment (#313). So a row the
     -- human path writes names the flow after a hand-over, on an agent's call to a bot number,
     -- and on a call whose bot session died with the process (Call.IsBotAbandoned) or whose
     -- bridge to the bot never ran. Null where no flow was resolved: a call that reached no bot
     -- number, a number with no flow, a person's call to a bot number the bot never answered, rows
     -- from before. A bot leg that answered and never started its session (#334) stamped nothing, so
     -- the human path takes the DID's flow when it writes that row, enabled or not (null if the DID
     -- has none or the lookup fails); a stamped flow always wins.
     -- queue_id / queue_wait_sec: the first queue the caller joined and that stay's wait (join →
     -- bridge, or → leave if never bridged); owner decision on #283. A call that passed through
     -- several queues is one row counted once, under its first queue, and the reports read these
     -- columns; legs carries one QUEUE leg per stay, each with its own wait and cancel reason.
     -- missed_reason on such a call is read from its last stay: how the call ended. A call the
     -- bot handed to a queue the caller never joined (gone before the queue took them in) is
     -- counted under that queue (BotShare.Queue), with queue_wait_sec 0.
     -- queue_id on a row the bot writes is the queue the caller was handed to, set when the transfer
     -- executes, not when transfer_to_agent accepts it (#44): an accepted transfer the caller never
     -- reached was otherwise counted as a queue call answered inside the SLA.
  -- idx_cdrs_started_at (desc), idx_cdrs_queue_id_started_at, idx_cdrs_primary_agent_id_started_at, idx_cdrs_status
transcripts(id bigserial pk, call_id, seq int, occurred_at timestamptz,
            role varchar check in ('BOT','CALLER'),
            kind varchar check in ('TEXT','TOOL_CALL','TOOL_RESULT'), content jsonb)   -- uq_transcripts_call_id_seq
recordings(id uuid pk, call_id fk, backend varchar check in ('FS','S3'), bucket text,
           object_key text, size_bytes bigint, duration_sec int,
           format varchar default 'WAV', created_at, deleted_at)
quality_reviews(id uuid pk, recording_id fk, call_id, reviewer_id fk,
                scores jsonb, total_score smallint, notes text, created_at)
                                   -- reviewer_id is NOT NULL and means a person who can be asked
                                   -- about the score. That is why POST /recordings/{id}/reviews is
                                   -- one of the two operations with no Bearer alternative (04 §2) —
                                   -- not a UI privilege: a supervisor's session cookie reaches it
                                   -- from curl just as well, and reading the scores back
                                   -- (GET /calls/{callId}/reviews) has a Bearer alternative like
                                   -- everything else.
                                   -- DECIDED 2026-08-20 (D1): the review UI is deferred to the
                                   -- next phase. The API is complete and keeps its contract
                                   -- (POST /recordings/{recordingId}/reviews, GET /calls/{callId}/reviews
                                   -- → ListQualityReviewsByCall), and the frontend does not
                                   -- reference it, so the scores are written and readable but
                                   -- nobody looks at them yet — deliberately and with a date on it
                                   -- rather than as an oversight somebody rediscovers. The read
                                   -- path exists; the missing piece is the screen.
callbacks(id uuid pk, call_id, queue_id, phone_number text, message text,
          status varchar check in ('OPEN','CLAIMED','DONE','DISMISSED'),   -- CLAIMED added 00006
          created_at, handled_by, handled_at,
          last_attempt_call_id uuid, last_attempt_at, last_attempt_status varchar,   -- 00027
          caller_name text)                                                       -- 00056
                                   -- ringing the customer is not the same as keeping the promise, so
                                   -- a dial does not close the callback — it is noted on it. The
                                   -- claim is checked before the dial and the call's id written once
                                   -- the call is placed (or unconfirmed), never before: a dial refused
                                   -- before anything is sent leaves the last attempt as it was (#478).
                                   -- Its CDR status is copied back when the CDR lands, or taken from
                                   -- the CDR by the mark if it landed first; both run one statement
                                   -- under a per-call advisory lock, so neither misses the other. The
                                   -- row reads "tried at 10:42, no answer" and stays
                                   -- in the pool. handled_by follows the *agent's* user id (never a
                                   -- key id): the column has always meant a person, and "it was a key
                                   -- that asked" is the audit row's job, not this column's.
queue_events(id bigserial, occurred_at, call_id, queue_id,
             event varchar check in ('JOINED','LEFT','OFFERED','BRIDGED','ABANDONED'),
             agent_id uuid, wait_ms int)                          -- the per-event trail of one call
                                   -- through the queues, served by GET /calls/{callId}/queue-events.
                                   -- The queue reports (service level, abandonment, waits) read
                                   -- cdrs, not this table.
audit_logs(id bigserial, occurred_at, actor_id, action varchar,   -- 'QUEUE_UPDATED','FLOW_PUBLISHED','AGENT_FORCE_LOGOUT',…
           target_kind text, target_id text, detail jsonb, ip inet,
           subject_kind varchar check in ('USER','API_KEY'), subject_id uuid,
           subject_name text, agent_id uuid)                      -- 00030, 2026-08-31
                                   -- actor_id still means what it always meant, the user account
                                   -- behind a request, and was deliberately not repurposed: changing
                                   -- what a shipped field means while keeping its name and type is a
                                   -- break no diff tool can see. The four new columns say the two
                                   -- things a key made possible — what authenticated, and the agent
                                   -- identity it acted as. A row that once read "actor null, and the
                                   -- word api-key buried in detail jsonb" now reads "the CRM put wei
                                   -- ready". subject_name is a snapshot on purpose: a revoked key
                                   -- must still be nameable, and joining to a table for a name is how
                                   -- a trail turns into blanks.
                                   -- Backfill: every pre-existing row was a person's (nothing else
                                   -- could act); rows with a null actor keep a null subject, which is
                                   -- the honest answer rather than an invented one.
-- Agent workspace (00010–00012, 2026-08-19)
disposition_categories(code varchar pk, label text, position int)   -- RESOLVED / FOLLOW_UP / OTHER, seeded
dispositions(code varchar pk, category_code fk, label text, position int, is_enabled bool)
                                   -- seeded by the migration with the four the directive names
                                   -- (RESOLVED, FOLLOW_UP_REQUIRED, NO_ANSWER, OTHER): an
                                   -- installation with no vocabulary cannot complete a wrap-up at
                                   -- all, and the disposition is required. One flat list — with a
                                   -- handful of words there is nothing to group.
                                   -- DECIDED 2026-08-20 (D4): the vocabulary is fixed and there is
                                   -- no CRUD for it. Four words a whole call centre agrees on are
                                   -- worth more than four hundred nobody can report across, and a
                                   -- list operators can extend becomes one every report has to
                                   -- guess at. Because it is a product decision rather than an
                                   -- implementation detail, "exactly these four" is a
                                   -- contract-level assertion (VC-S4-03) and adding a fifth is a
                                   -- decision to reopen, not a configuration change.
wrap_ups(call_id, agent_id, disposition_code text, disposition_label text,
         note text, is_confirmed bool, created_at, pk(call_id, agent_id))
                                   -- opened by the platform when after-call work begins (default
                                   -- disposition, empty note, is_confirmed false) and confirmed by
                                   -- the agent, so a finished call that owes after-call work (01 §2:
                                   -- answered, and not INTERNAL) always has one and "nobody
                                   -- looked at this" is a row rather than an absence. created_at is
                                   -- when the work began, not when it was last touched: the day's
                                   -- numbers group by it.
                                   -- its own table, not columns on cdrs: an agent finishes their part
                                   -- of a call before the call ends (a transfer hands the caller on),
                                   -- so the filing regularly precedes the ledger row. The label is
                                   -- captured at filing time — history does not change meaning when
                                   -- somebody renames a word.
                                   -- draft_disposition_code, draft_note, draft_generated_at (00044):
                                   -- the AI wrap-up draft, kept apart from what the agent files and
                                   -- kept after confirmation; draft_generated_at NULL means no draft.
contacts(id uuid pk, phone_number text unique, name text, company text, email text,
         tags text[], notes text, created_at, updated_at, updated_by)
                                   -- updated_by follows the *agent's* user id, and is NULL when the
                                   -- subject has no agent identity. A key id never goes here: this
                                   -- column has one meaning and it is a person. Which credential
                                   -- asked is the audit row's to say (subject_kind/subject_name).
                                   -- uq_contacts_phone_number: the number is how a caller is
                                   -- identified, so two records for one number would make the
                                   -- cockpit's lookup a coin toss. last_call_at is read from cdrs
                                   -- (either side), never stored.
agent_states.wrap_up_call_id uuid  -- which call the after-call work is for, so what an agent files
                                   -- lands on that call and not on whichever one they take next
-- settings(key, value, updated_at) was here and is GONE (00022, 2026-08-25). Also never
-- written to. Configuration has one home in this product and it is not the database: every
-- setting is an AICC_* environment variable with .env.example as the registry. The one
-- entry with a designed reader, retentionDays, shipped in that same change as
-- AICC_RECORDING_RETENTION_DAYS. recordings.deleted_at is untouched and stays load-bearing.
seq_blocks(name text pk, value bigint)                            -- SSE hi/lo blocks (100k)
webhook_subscriptions(…) / webhook_deliveries(…)                  -- 00026; DDL and rationale in 09 §4
-- Added after this inventory was written; each is documented where it is designed rather than
-- restated here (internal/store/migrations is the authoritative list):
--   sip_sessions (00031)                    one active SIP credential per agent (01 §3, G4)
--   call_transcriptions / call_transcription_segments (00035)
--                                           post-call ASR of a recording, two channels
--   dnc_numbers (00036)                     the global do-not-call list (10 §3.4, §12)
--   campaigns / campaign_contacts (00037), campaign_attempts (00038)
--                                           AI outbound campaigns (10 §3)
--   test_numbers (00048), campaign_attempts.is_test_number,
--   campaign_contacts.is_frequency_held     numbers exempt from the campaign frequency window (10 §3.4a, §5.2)
--   campaign_contacts.is_daily_cap_held,    the daily dial cap's mark (at most one of the two marks) and the
--   cdrs.to_number_e164 (00049)             canonical callee of an OUTBOUND call, which the cap counts ad-hoc
--                                          calls by; not backfilled (10 §3.2, §3.5, §5.2)
--   cdrs.campaign_id (00039), dids.max_outbound_channels (00040)   (10 §3.5, §6.6)
--   campaign_contacts.last_attempt_id / last_call_id (00042)        (10 §3.2, §14)
--   campaign_contacts.retry_at (00050)      the retry policy's time, kept apart from the window's move, so a
--                                           widened window is applied without shortening an interval (10 §3.2, §8.1)
```

## 3. CDR semantics (from cti-server, extended)

`missed_reason` derived from recorded facts, precedence caller-phase-first — never parsed from cause strings. `bot_sec` / `queue_wait_sec` / `talk_sec` come from party-established and callcenter event timestamps (first-class AI/human split); early media before the far end's answer is no part of `talk_sec` (#1055). `is_contained` = answered ∧ ended in bot leg ∧ no transfer ∧ no `SESSION_LIMIT` reason and not hung up as `SILENCE_LIMIT` (the platform ended a call that neither side could be heard on, #798). `CALL_CDR` (SSE) emitted exactly once, when the write of the call's last row has ended (04 §4, #1063); the `cdrs` row is the ledger that also backs outbound idempotency.

**A call the bot handed on (#1042).** The bot's row, written as it leaves, says `NO_ANSWER` with no `missed_reason`: nobody has taken the call, and it is not missed yet. It stands until the call ends, also while an agent who took the call is talking; the human path's row then replaces it and says which it became. Handed on means the switch was told to move the caller (`callRecorder.markHandedOver`), not that the bot called the tool: a transfer marked and never made (the caller hangs up in the closing line) and one the switch refused or never ran (`markHandoverFailed`) stay `ANSWERED`. The final row stands whichever path writes first: the bot stamps its row with the moment it writes it, which can be just after the call ended, so `InsertCDR` looks at what a row says before it compares `ended_at`. A row with hops beyond the bot (or with no bot) goes before one with the bot alone, and that before the row of a call handed on; a row that says less replaces one that says more only when it ends later and the stored row was written while the call was up (`call_ends_by_at` set), which is a caller who came back to the bot. Between rows that say the same the later ending wins. A conversation that failed is `FAILED`, also while its caller waits in the fallback queue. The reports count `status = 'ANSWERED'`, so a call handed on is in no answered and no missed figure until it ends. Nor is it in a queue figure (owner decision 2026-12-24): `ReportByQueue`, and `queueCalls`, `answeredWithinSla` and `avgWaitSec` of `ReportOverview`, leave a row out while its call may still be up (`call_ends_by_at` in the future), so a call that is still talking does not lower the share answered in time; `totalCalls` of the overview counts it from the start. If the application is down when the call ends, no final row is written and the row stays `NO_ANSWER` with no reason, also when an agent took the call; that is accepted (owner decision 2026-12-24). The queue figures count such a row once `call_ends_by_at`, the latest the call can have ended, has passed.

**`recordingState` (#538).** The row keeps one fact about a recording that is not stored, `is_recording_started`; the state is derived when the row is read (`internal/store/ledgerstore.go`), so a crash, a lost write or a sweep that has given up cannot leave a call waiting: `STORED` when `hasRecording`, else `NONE` without the fact, else `PENDING` until 10 minutes after the call's end and `FAILED` from then on. Nothing writes `FAILED`, and it can still become `STORED` (§5, the sweep). The bound is twice the sweep's 5-minute minimum age, so an ordinary retry finishes inside it. A webhook delivery carries the state at the moment its payload was written; storing the object sends no second delivery.

`hasRecording` is read as `has_recording` or the existence of the call's row in `recordings`, deleted or not. The column is written once after the booking and matches no row when the object is booked first, so on its own it could miss a stored object for good.

**The call's end.** A call that is still up never reads `FAILED`. The bot writes its row as it leaves, and the caller may go on to a queue: by the bot's transfer, or by the fallback after a failed conversation. So a row the bot writes while the registry has not seen the call finish carries `call_ends_by_at`, the latest the switch can keep it up: now plus the larger of its two maximums (`AICC_AGENT_MAX_CALL_DURATION`, and `AICC_BOT_MAX_CALL_DURATION` plus the grace; 01-telephony). When the registry sees the call finish, the assembler moves it to the real end (`CDRAssembler.noteCallEnded`), whether or not it writes the call's last row, and a final row written over the bot's clears it. The bot does the same itself when the call finished while its row was being written. The instant is in the database, so any instance answers alike and a restart changes nothing: a process that adopts the call notes its end, and a call that ends with no application up keeps the switch's bound.

Both writers of a row carry the fact that a recording started. The assembler reads it off the call's final snapshot; two calls that turn out to be one keep it from either half. The bot takes a reader of it from the registry as its session starts (`Registry.RecordingFactsOf`), which still answers after the registry has let go of the call, so the two ending at the same moment loses nothing. A recording can also start after the bot's row is written (a queue that records, when the number does not): each `RECORD_START` marks an existing row (`CDRAssembler.RecordingStarted`), and the bot marks it itself when the announcement arrived while its row was being written. A call adopted after a restart mid-call, or whose `RECORD_START` was lost with the switch link down, reads `NONE` until the sweep books the file.

**No recording storage** (neither `AICC_RECORDING_DIR` nor S3). The switch may still record, but nothing is ever stored, so neither writer keeps the fact and such a call reads `NONE`: the assembler checks its storage, and `AttachCDR` tells the registry, which is where the bot reads the fact from.

A CDR is also the body of the `cdrDelivery` webhook, so `recordingState` is not `readOnly`: a receiver that validates a delivery as a request would refuse it.

## 4. The Lua contract (`luacc` views)

```sql
luacc.directory  (number, password, display_name, is_enabled, is_auto_answer,
                  callcenter_agent_name, a1_hash)
                 -- from extensions ⋈ agents ⋈ the agent's unexpired sip_sessions row.
                 -- Two credentials offered, one chosen by the handler: a1_hash is the
                 -- live session's and wins, password is the static fallback (01 §3).
luacc.dids       (number, language, is_recording_enabled, fallback_queue_ext_number, is_enabled)
                 -- the dialplan needs only: is this number ours, record it?, and where to
                 -- send the caller if the bot cannot take the call. Which flow runs is
                 -- resolved by the application, so the flow catalogue never enters the
                 -- switch contract.
luacc.queues     (name, ext_number, strategy, moh_sound, max_wait_sec, max_wait_no_agent_sec,
                  announce_sound, announce_frequency_sec, is_tier_rules_applied, tier_rule_wait_sec,
                  discard_abandoned_after_sec, is_abandoned_resume_allowed,
                  is_recording_enabled, overflow_type, overflow_target, overflow_sound, is_enabled)
                 -- the jsonb inputs are flattened here on purpose: mod_lua ships no JSON
                 -- parser, so the switch-side scripts must never decode a document
                 -- (tier_rules → is_tier_rules_applied + tier_rule_wait_sec;
                 --  overflow → overflow_type + overflow_target + overflow_sound)
```
Rules: Lua role `aicc_lua` has SELECT on `luacc.*` only; **any migration touching the base tables must re-assert these view shapes and is reviewed as a schema+Lua pair** (the shared-contract mandate). Views are versioned in the same migration files. Upstream token mapping (e.g. `LONGEST_IDLE_AGENT` → `longest-idle-agent`) happens **inside the Lua scripts/Go adapter**, never in views or app code (07 §5).

## 5. Recording storage

Key rule (both backends): `recordings/YYYY/MM/DD/<call_id>.wav` (UTC date of call start; stereo WAV: caller left / bot+agent right via `RECORD_STEREO=true`). Dev backend `FS`: `AICC_RECORDING_DIR` root; FreeSWITCH writes directly there (`record_session` path templated by Lua) — same-host assumption documented. Prod backend `S3`: FS records to a local spool; the hangup path (2 s after the last leg ends) uploads the file (minio-go `Core.PutObject`: one PUT signed with the file's SHA-256, never `FPutObject`, whose default is aws-chunked streaming over HTTP and multipart above 16 MiB; the client's 10 retries apply, the body being seekable), inserts the `recordings` row, flags the CDR and only then deletes the spool copy (`Storage.Ingest` makes the object durable, `Storage.Release` removes the copy). The switch creates the dated spool directories 0750 (`SWITCH_DEFAULT_DIR_PERMS`, not configurable; a umask can only remove bits and an ACL is masked by the mode), so the application, which mounts the volume read-only as a member of the switch's group, cannot unlink there. `Release` tries `os.Remove` first (a same-user native install needs nothing more) and on any other refusal asks the switch to remove its own file: `Adapter.ReleaseSpoolFile` sends `lua aicc_spool.lua release <key>` on the blocking `api` path (reply `+OK` or `-ERR <CAUSE> <detail>`), and the script, running as the switch's user, validates the key against the recording-key shape, removes the file and its empty dated parents, never the root. On the `FS` backend `Delete` uses the same local-first, ask-the-switch fallback for retention (#536). A probe pair (`probe-write` / `probe-remove`, a `.aicc-spool-probe-<token>` file at the root, which is not a recording key and so never swept) backs a connect-time self-check and `aicc doctor` (`recording_spool`: `RECORDING_SPOOL_NOT_CLEARABLE`, `RECORDING_SPOOL_NOT_SHARED`), on S3 with a spool and on FS when retention is on. A call that saw `RECORD_START` and cannot be ingested is logged at ERROR and counted (`aicc_recording_ingest_failures_total{reason}`); one that never recorded is an INFO line. A file that no row covers is retried by a spool sweep in `internal/telephony` (every minute, files older than 5 min, one batched ledger query per pass for which calls already have a row, backoff 1 min doubling to 1 h, 10 attempts per key per process); `aicc_recording_spool_unbooked` shows what is still stuck. The sweep and the hangup share one booking path and an in-flight key set, check the ledger for the call before booking, and skip live calls, since `recordings` has no unique key on `call_id`. Playback: `GET /api/v1/recordings/{recordingId}/audio` streams (filesystem read; on S3 the object is downloaded to an unlinked temporary file and served from it, so range requests seek). With a spool, start-up and `aicc doctor` (`recording_storage`) run a PUT/GET/DELETE probe under `_aicc/selfcheck/` through the same upload path. The docker-compose demo runs on the filesystem backend — no object store ships with it. Retention: an hourly sweeper, run once at startup, deletes storage objects and stamps `deleted_at` for rows older than `AICC_RECORDING_RETENTION_DAYS` (0 = keep forever, the default); transcripts and CDRs are retained independently.

## 6. Seed data (docker-compose demo)

**M4.4 implementation notes (amended in-commit):** ingestion is centralised in the telephony CDR assembler's `CallFinished` — it runs for every finished call (bot-only, human, or both in turn), stats/uploads `recordings/YYYY/MM/DD/<call_id>.wav` two seconds after retirement, books the `recordings` row and flips `cdrs.has_recording`. `has_recording` means an object was stored: the bot ledger writes false and the CDR upsert never clears a true (#196). The AI outbound path has no Lua, so `outbound.Service` starts the recording itself on the answered customer leg, before the bridge to the bot (`Adapter.StartCallRecording`: `uuid_setvar_multi` with the same stereo/follow-transfer/`aicc_recording_started` variables, then `uuid_record` to `aicc_recordings_dir` or `recordings_dir`), keyed by the registry's call start so ingest finds it. Absence of a file is normal (recording is per number/queue) but the skip reason is logged at Info — a silent Debug skip cost a live debugging session. The S3 backend was verified against SeaweedFS (`weed mini`, signed V4 with identities config); an S3-compatible store that refuses `aws-chunked` streaming (#520) needed the single-PUT upload; backend switch is config-only (`AICC_RECORDING_BACKEND=FS|S3`). ⚠ **`export_vars` contract**: `aicc_inbound.lua` must export `aicc_call_id,aicc_did,aicc_language` — `setVariable` alone does not cross a bridge, so without the export the bot leg opens a second provisional call and the minted identity never exists in the registry (found live in M4.4; the M4.3 merge preference only works when some leg actually carries the minted id).

**M4.5 amendments — one CDR per conversation (live-verified with raw ESL captures):**

- **Reidentify.** The caller's `CHANNEL_CREATE` fires *before* the dialplan runs, so the caller is always adopted under a provisional id; the minted `variable_aicc_call_id` only rides events from `CHANNEL_ANSWER` on. The coordinator therefore *reidentifies*: the first event that reveals a minted id on a provisionally-bound channel merges the provisional call into the minted one (creating it if this is the first sighting). Relying on the bridge event alone was a coin toss — chi's `CHANNEL_BRIDGE` names an arbitrary side first, and the loser produced one phantom CDR per AI call (8 rows for 3 real calls, found live in M4.5).
- **CDR ownership rule.** The bot writes the CDR of a call it kept; the switch-side assembler writes every other one. The bot stamps `aicc_bot_started=true` on the caller's channel (the `X-AICC-Channel-ID` one; the customer leg on an AI outbound call) once `session.Start` returns (`BotShare.IsSessionStarted`), and its own `finish` writes nothing for a session that never started. `CallFinished` writes when that marker is absent, when the bot handed the call over (the bot-share stamp `aicc_bot_sec`, `BotShare.IsStamped`), when the session had started and was cut and the caller joined a queue after the bot leg answered (a stay in `queueStays` whose `JoinedAt` is after the bot leg's `AnsweredAt`; compare with the answer, not the release, so a caller queued before the bot answered and then kept by it is still the bot's row), when one of our phones placed the call (`isAgentPlaced`), or when the bot session died with the process (`Call.IsBotAbandoned`, set by recovery; this closed the gap first noted here, a row lost when the bot process died mid-call). The bot's unbacked claims are stamped on the caller's channel as each claim is recorded and again at a handover, so the human path's later row carries them; both rows are written for this case as for a normal transfer, and `InsertCDR` keeps the final one (#1042 below). Recording ingestion still runs either way. If the marker's stamp is lost on a call the bot kept, both sides write and `InsertCDR`'s rule (the row that saw the call end later wins) picks one.
  - A bot leg that was dialled and never answered never started, so it is the assembler's row: the bot's row comes from a session, which starts on the ACK of its 200 OK, so a customer who hung up before the bot answered, a late bridge refused 480 after its reservation was withdrawn, or an inbound call the bot refused (486 at capacity, a peer it drops) is written here; asking only whether a bot leg existed left those calls with no row at all (#313).
  - A bot leg that answered and never started its session (#334, `isBotStartFailed`) is written here too. Until #334 the test was whether the bot joined (`botJoined`: its leg answered, or it stamped a share), which left such a call to a bot that wrote no row, or a 0–3 s BOT-only stub that hid the caller's queue stay and agent. The row has a BOT hop and the DID's flow. If nobody was sought it is `ANSWERED` (the carrier billed the answer) with `hangup_cause=BOT_START_FAILED`; if the caller went on to a queue or an agent, status, legs, waits, `talk_sec` and `missed_reason` follow the usual rules, `hangup_cause` is the final leg's, and `userData.botReason` is the stamped reason (`BOT_LEG_FAILED` on a rescued AI outbound call) or else `BOT_START_FAILED`: the `SESSION_LIMIT` rule. Rows of this shape written before #334 are left as they are.
- **Containment.** Reaching a terminal flow phase marks the call contained exactly like the `hangup` tool does (`markHangup` in `afterMove`); before this every farewell-concluded call reported uncontained.
- **Harness marker.** Scripted verification/seed calls originate `{aicc_harness=true}loopback/<did>/public`. Loopback copies the variable to both halves, so the coordinator ignores only the `-a` half (pure scaffolding); the `-b` half plays the caller and is tracked normally. Seed calls that should survive to the flow's farewell need real media on the caller side — `&playback(local_stream://moh)`, not `&park()` (a silent caller trips the UAS's RTP-dead watchdog in ~5s).

`deploy/seed/`: users `admin/supervisor/agent1000` (documented demo passwords, forced-change flag), extensions 1000–1009 (agents) + queue exts 7001/7002, queues `support-en`/`support-zh`, DIDs `95001→flow-en, 95002→flow-zh, 95011→queue direct`, two published demo flows (DSL v2, en+zh), and a deterministic synthetic history generator (seeded PRNG, last 7 days of `cdrs`+`queue_events`+`agent_state_logs`, no audio files) so wallboard/CDR/reports render alive. `AICC_SEED=fresh|demo` selects empty vs seeded.

**M4.8 implementation notes (amended in-commit):** `internal/seed` runs at startup when `AICC_SEED=demo`, after migrations. **Existing data always wins**: entities (3 demo agents with extensions, 2 queues) insert with on-conflict-do-nothing on their natural keys, and the 7-day history is generated only into an *empty* `cdrs` — a second boot logs "history untouched" and changes nothing. Generation is a pure function of one pinned PRNG seed plus the day grid (deterministic ids via the seeded stream; `Date.now` only picks which 7 days), separated from insertion so determinism and arithmetic coherence are unit-tested. The mix: ~55% bot-contained, ~20% bot→queue→agent with matching `queue_events`, ~10% abandoned-in-queue, ~5% hung up on the bot within seconds, ~10% AI outbound; weekday shifts land in `agent_state_logs`. Two schema facts the first cut tripped on, now encoded: `cdrs.status` has no `MISSED` value — a caller the bot answered who gave up in the queue is `NO_ANSWER` with its `missed_reason`, `answered_at` and `bot_sec` still set, as the assembler writes it, and a caller who hung up on the bot is `ANSWERED` with none (amended for #809: the first cut wrote both as ANSWERED with a reason, rows the live code never produces); demo DIDs are named as text on the CDRs without touching the `dids` table (flows arrive via `flowadd`, so a seeded number would have none). Seeded rows carry `tech.isSeeded=true`. Verified live against a scratch database: 344 CDRs / 200 queue events / 60 state logs; `/reports/*` over the full window matches independent SQL exactly; re-boot leaves counts identical.

**M5.1 amendments — the seed completes the demo (live-verified in the compose stack):**

- **The flow ships inside the binary.** `internal/seed/flows/novanet_support.json` (moved from `deploy/seed/`, so `go:embed` can reach it) is published by the seeder and pointed at by **95001 (`en`) and 95002 (`zh`)**, each falling back to the queue of its language. This replaces the M4.8 note that seeded numbers stay out of the `dids` table: `dids.flow_id` is NOT NULL, so a number can only exist once a flow does — and a demo that cannot take a call is not a demo. The same file is still the one `aicc flowadd -file` reads. `95011→queue direct` from the original plan is not representable and is dropped.
- **The cast grew by two.** Administration and supervision need accounts that hold those roles, so a demo seeded with agents only hid most of the product: `admin` (ADMIN) and `sam` (SUPERVISOR) join `amy`/`ben`/`cara`. Extensions carry the documented password as their SIP password rather than a random one — an unregisterable softphone is not a demo either. There is no forced-change flag: the schema has no such column, and the demo dataset is opt-in.

**Amendment — the seed is a way back in (owner directive 2026-08-19).** The cast is now `admin` / `supervisor` / `wei` / `amy` / `ben`, the usernames are the roles, and one password opens all of them and their extensions: `aicc@12345`. Two changes of substance behind it:

- **Accounts are reset, not skipped.** The password and the role are re-applied on every seed — the single place this seeder overrules existing data. A demo account whose password drifted was an account nobody could open and no way to fix it but SQL; "run the seed" is that way now. The display name is left alone: it is the operator's.
- **A seeded agent can now actually take a call.** Twice the dataset produced agents who could not: no `agents.default_extension_id` (sign-in is refused outright — "no extension is bound to this agent") and no `queue_agents` row (Available, in no queue, offered nothing while the caller waits out the timeout). Both are seeded now, both fill gaps only — an agent who already has a phone or a queue keeps them — and both are asserted against a real server in `internal/seed/demo_test.go`, because neither is visible from reading the seeder.
- **`AICC_SEED=fresh` implemented** (phase1-decisions O3's reset flag, previously inert). It removes exactly the seeder's own footprint — history identified by `tech.isSeeded`, then numbers, flow, queues, accounts, extensions, in foreign-key order — and nothing else, so real calls placed against the demo survive. Each step is best-effort: a foreign key that refuses (real work grown onto a demo entity) is logged and skipped rather than failing the boot. Re-seeding afterwards restores the entities but not the seven days, because history is only ever generated into an empty ledger.

**Amendment — less to configure, less to type (owner directive 2026-09-12).** The one password became `aicc@123` (it was `aicc@12345` from 2026-08-19 until this date); it still opens every seeded account and every seeded extension, and eight characters is exactly the minimum `internal/auth` enforces. Each demo flow also gained a third number: besides 950N1 in English and 950N2 in Chinese, the Nth flow answers on `8005550N01` in English — the fictional 555-01XX block, falling back to the same `support-en` queue as its English number. `AICC_SEED=fresh` removes it with the rest, because it deletes whatever `demoNumbers()` lists. **Renumbered the same day (owner directive 2026-09-12, for compliance):** the toll-free numbers are the assigned block `8005550190` … `8005550199` rather than `8005550N01`, and `8005550199` — `novanet_support` — is the deployment's main line, the only seeded number that also carries `allow_outbound` and `is_default_outbound`, because an agent's outbound call has to present a caller id and the database allows exactly one number to be it (`uq_dids_default_outbound`).

**Amendment — the deployment names the password; existing accounts win (owner decision D, 2026-09-28, one-line installer).** `AICC_SEED_PASSWORD` (default `aicc@123`, at least eight characters when `AICC_SEED=demo`) is the password the seed gives the accounts and the static extensions it creates. The reset rule of 2026-08-19 is withdrawn: an account that already exists keeps its password and its role (`ON CONFLICT (username) DO NOTHING`), like every other seeded row, so a password an operator changed survives the next boot.
