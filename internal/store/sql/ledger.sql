-- SPDX-License-Identifier: Apache-2.0

-- name: InsertCDR :one
--
-- One row per call, written by whichever path saw the call end — and, where
-- both did, by the one that saw more of it.
--
-- Of two rows that say as much of the call, the later ending means more of it
-- is known, so that row wins.
--
-- The ending alone does not decide between the bot's row and the final one: the
-- bot stamps its row with the moment it writes it, which can be just after the
-- call ended (#1042). What a row says of the call goes first, so the final row
-- stands whichever is written first: 2 for hops beyond the bot or a call no bot
-- served, 1 for the bot alone, 0 for a call handed on that nobody has taken yet
-- (the bot alone, NO_ANSWER with no missed_reason, which only the bot's path
-- writes). A row that says more always replaces one that says less. One that
-- says less never replaces a row written once the call was over
-- (call_ends_by_at is null); a row written while it was up may be that of an
-- earlier bot session, and there the later ending wins.
--
-- :one rather than :exec, because the caller has to know whether the ledger
-- actually changed. A webhook delivery is queued off the back of this (design
-- 09 §2), and queueing one for a write that changed nothing would post the
-- customer a duplicate of a CDR they already hold. No row is the conflict
-- clause declining; one is a real insert or a real replacement, and it says
-- what the row now holds about its recording, which can be more than this
-- write knew.
INSERT INTO cdrs (
    call_id, started_at, answered_at, ended_at, call_type, language,
    from_number, to_number, did, flow_id, queue_id,
    agent_ids, primary_agent_id,
    ring_sec, bot_sec, queue_wait_sec, talk_sec, bill_sec, total_sec,
    status, hangup_cause, missed_reason, disposition,
    is_contained, has_recording, user_data, tech, legs, unbacked_claims, campaign_id,
    to_number_e164, is_recording_started, call_ends_by_at
) VALUES (
    $1, $2, $3, $4, $5, $6,
    $7, $8, $9, $10, $11,
    $12, $13,
    $14, $15, $16, $17, $18, $19,
    $20, $21, $22, $23,
    $24, $25, $26, $27, $28, $29,
    -- The campaign whose attempt carries this call, else NULL (migration 00039).
    (SELECT a.campaign_id FROM campaign_attempts a WHERE a.call_id = $1),
    -- The callee in canonical form, for OUTBOUND rows that canonicalise (migration 00049).
    sqlc.narg('to_number_e164')::text,
    sqlc.arg('is_recording_started')::boolean,
    sqlc.narg('call_ends_by_at')::timestamptz
) ON CONFLICT (call_id) DO UPDATE SET
    started_at = EXCLUDED.started_at,
    answered_at = EXCLUDED.answered_at,
    ended_at = EXCLUDED.ended_at,
    call_type = EXCLUDED.call_type,
    language = EXCLUDED.language,
    from_number = EXCLUDED.from_number,
    to_number = EXCLUDED.to_number,
    did = EXCLUDED.did,
    flow_id = EXCLUDED.flow_id,
    queue_id = EXCLUDED.queue_id,
    agent_ids = EXCLUDED.agent_ids,
    primary_agent_id = EXCLUDED.primary_agent_id,
    ring_sec = EXCLUDED.ring_sec,
    bot_sec = EXCLUDED.bot_sec,
    queue_wait_sec = EXCLUDED.queue_wait_sec,
    talk_sec = EXCLUDED.talk_sec,
    bill_sec = EXCLUDED.bill_sec,
    total_sec = EXCLUDED.total_sec,
    status = EXCLUDED.status,
    hangup_cause = EXCLUDED.hangup_cause,
    missed_reason = EXCLUDED.missed_reason,
    disposition = EXCLUDED.disposition,
    is_contained = EXCLUDED.is_contained,
    -- An object stored by MarkRecorded outlives a later rewrite of the row.
    has_recording = cdrs.has_recording OR EXCLUDED.has_recording,
    -- ...and so does the fact that a recording started.
    is_recording_started = cdrs.is_recording_started OR EXCLUDED.is_recording_started,
    -- Whether the call was still up is the new write's to say.
    call_ends_by_at = EXCLUDED.call_ends_by_at,
    user_data = EXCLUDED.user_data,
    tech = EXCLUDED.tech,
    legs = EXCLUDED.legs,
    unbacked_claims = EXCLUDED.unbacked_claims,
    campaign_id = EXCLUDED.campaign_id,
    to_number_e164 = EXCLUDED.to_number_e164
WHERE CASE
    -- A placement failure (an originate that never made a channel, tech
    -- isPlacementFailure) knows the least about a call. It never replaces a
    -- row, whatever its ended_at says.
    WHEN EXCLUDED.tech ->> 'isPlacementFailure' = 'true' THEN false
    -- ...and any other row replaces one, even though the real call ended
    -- before the job result that produced the placement failure arrived.
    WHEN cdrs.tech ->> 'isPlacementFailure' = 'true' THEN true
    ELSE (SELECT CASE
            WHEN incoming.says > stored.says THEN true
            WHEN incoming.says < stored.says AND cdrs.call_ends_by_at IS NULL THEN false
            ELSE EXCLUDED.ended_at > cdrs.ended_at
          END
          FROM (SELECT CASE
            WHEN jsonb_array_length(cdrs.legs) <> 1 OR cdrs.legs -> 0 ->> 'kind' <> 'BOT' THEN 2
            WHEN cdrs.status = 'NO_ANSWER' AND cdrs.missed_reason IS NULL THEN 0
            ELSE 1
          END AS says) AS stored, (SELECT CASE
            WHEN jsonb_array_length(EXCLUDED.legs) <> 1 OR EXCLUDED.legs -> 0 ->> 'kind' <> 'BOT' THEN 2
            WHEN EXCLUDED.status = 'NO_ANSWER' AND EXCLUDED.missed_reason IS NULL THEN 0
            ELSE 1
          END AS says) AS incoming)
END
-- A stored object counts whether or not the row was flagged: see
-- BookedRecordingCallIDs.
RETURNING (has_recording
           OR EXISTS (SELECT 1 FROM recordings r WHERE r.call_id = cdrs.call_id))::boolean AS has_recording,
    is_recording_started;

-- name: GetCDR :one
SELECT * FROM cdrs WHERE call_id = $1;

-- name: GetSupervisedCDR :one
-- One call, if the supervisor covers it, by ListCDRs' rule: no row for a call
-- they do not cover, as for one that does not exist.
SELECT * FROM cdrs
WHERE cdrs.call_id = sqlc.arg('call_id')
  AND (sqlc.narg('supervised_agent_ids')::uuid[] IS NULL
       OR primary_agent_id = ANY (sqlc.narg('supervised_agent_ids')::uuid[])
       OR agent_ids && sqlc.narg('supervised_agent_ids')::uuid[]
       OR queue_id = ANY (sqlc.narg('supervised_queue_ids')::uuid[])
       OR EXISTS (SELECT 1 FROM queue_events e
                  WHERE e.call_id = cdrs.call_id
                    AND e.queue_id = ANY (sqlc.narg('supervised_queue_ids')::uuid[]))
       OR (primary_agent_id IS NULL AND agent_ids = '{}' AND queue_id IS NULL
           AND (flow_id IS NOT NULL OR campaign_id IS NOT NULL OR bot_sec > 0)
           AND NOT EXISTS (SELECT 1 FROM queue_events e WHERE e.call_id = cdrs.call_id)));

-- name: ListCDRs :many
-- The lead-intent filter reads campaign_attempts.lead_intent by call_id: the
-- same effective lead attachLeads reads into CDR.LeadIntent and the CSV column
-- carries, so a filter and the column cannot disagree. A call with no attempt
-- or a NULL lead matches only when no lead_intents filter is given.
--
-- An open time bound is coalesced to ±infinity rather than OR-ed with IS NULL,
-- so it stays an Index Cond under a generic plan as well as a custom one.
-- CountCDRs and the two audit-log queries bound their time the same way.
--
-- The page and the export read the same rows through this one statement: the
-- page by offset, the export (LedgerStore.ExportCDRs) a batch at a time after
-- the last row it read, (before_started_at, before_call_id), newest first. The
-- call id breaks a tie of started_at, so the order is total and the two agree
-- row for row. CountCDRs carries the same filter, word for word up to the
-- cursor (TestTheCDRCountFiltersAsTheListDoes).
--
-- supervised_agent_ids and supervised_queue_ids are what a supervisor covers
-- (events.Supervised). NULL is a reader who sees every call; an empty array is
-- a supervisor who covers nobody. A call is theirs when any agent on it or any
-- queue it entered is: cdrs.queue_id is only the first queue, queue_events has
-- them all. An AI call with no agent and no queue is every supervisor's
-- (events.Involved). GetSupervisedCDR asks the same of one call.
SELECT * FROM cdrs
WHERE started_at >= coalesce(sqlc.narg('from_at')::timestamptz, '-infinity'::timestamptz)
  AND started_at <  coalesce(sqlc.narg('to_at')::timestamptz,   'infinity'::timestamptz)
  AND (sqlc.narg('queue_id')::uuid IS NULL OR queue_id = sqlc.narg('queue_id'))
  AND (sqlc.narg('campaign_id')::uuid IS NULL OR campaign_id = sqlc.narg('campaign_id'))
  AND (sqlc.narg('lead_intents')::text[] IS NULL
       OR EXISTS (SELECT 1 FROM campaign_attempts a
                  WHERE a.call_id = cdrs.call_id
                    AND a.lead_intent = ANY (sqlc.narg('lead_intents')::text[])))
  AND (sqlc.narg('agent_id')::uuid IS NULL OR primary_agent_id = sqlc.narg('agent_id')
       OR sqlc.narg('agent_id') = ANY (agent_ids))
  AND (sqlc.arg('status')::text = '' OR status = sqlc.arg('status'))
  AND (sqlc.arg('did')::text = '' OR did = sqlc.arg('did'))
  AND (sqlc.arg('from_number')::text = '' OR from_number LIKE '%' || sqlc.arg('from_number') || '%')
  AND (sqlc.arg('to_number')::text = '' OR to_number LIKE '%' || sqlc.arg('to_number') || '%')
  AND (sqlc.arg('number')::text = '' OR from_number LIKE '%' || sqlc.arg('number') || '%'
       OR to_number LIKE '%' || sqlc.arg('number') || '%')
  AND (sqlc.narg('bill_sec_min')::int IS NULL OR bill_sec >= sqlc.narg('bill_sec_min'))
  AND (sqlc.narg('bill_sec_max')::int IS NULL OR bill_sec <= sqlc.narg('bill_sec_max'))
  AND (sqlc.narg('supervised_agent_ids')::uuid[] IS NULL
       OR primary_agent_id = ANY (sqlc.narg('supervised_agent_ids')::uuid[])
       OR agent_ids && sqlc.narg('supervised_agent_ids')::uuid[]
       OR queue_id = ANY (sqlc.narg('supervised_queue_ids')::uuid[])
       OR EXISTS (SELECT 1 FROM queue_events e
                  WHERE e.call_id = cdrs.call_id
                    AND e.queue_id = ANY (sqlc.narg('supervised_queue_ids')::uuid[]))
       OR (primary_agent_id IS NULL AND agent_ids = '{}' AND queue_id IS NULL
           AND (flow_id IS NOT NULL OR campaign_id IS NOT NULL OR bot_sec > 0)
           AND NOT EXISTS (SELECT 1 FROM queue_events e WHERE e.call_id = cdrs.call_id)))
  AND (sqlc.narg('before_call_id')::uuid IS NULL
       OR (started_at, call_id) < (sqlc.narg('before_started_at')::timestamptz, sqlc.narg('before_call_id')))
ORDER BY started_at DESC, call_id DESC
LIMIT sqlc.arg('page_limit') OFFSET sqlc.arg('page_offset');

-- name: CountCDRs :one
-- How many calls the listing's filter selects and the seconds they were billed
-- for, over all of them rather than a page; and how many recordings that are
-- still stored (deleted_at IS NULL: never cdrs.has_recording, which retention
-- does not clear) those calls hold, and their bytes. The recordings of a call
-- are summed in a lateral subquery so a call with none or several stays one
-- row of the count.
SELECT count(*) AS total, coalesce(sum(bill_sec), 0)::bigint AS bill_sec_total,
       coalesce(sum(rec.n), 0)::bigint AS recording_count,
       coalesce(sum(rec.bytes), 0)::bigint AS recording_bytes_total
FROM cdrs
LEFT JOIN LATERAL (
    SELECT count(*) AS n, coalesce(sum(r.size_bytes), 0) AS bytes
    FROM recordings r
    WHERE r.call_id = cdrs.call_id AND r.deleted_at IS NULL
) rec ON true
WHERE started_at >= coalesce(sqlc.narg('from_at')::timestamptz, '-infinity'::timestamptz)
  AND started_at <  coalesce(sqlc.narg('to_at')::timestamptz,   'infinity'::timestamptz)
  AND (sqlc.narg('queue_id')::uuid IS NULL OR queue_id = sqlc.narg('queue_id'))
  AND (sqlc.narg('campaign_id')::uuid IS NULL OR campaign_id = sqlc.narg('campaign_id'))
  AND (sqlc.narg('lead_intents')::text[] IS NULL
       OR EXISTS (SELECT 1 FROM campaign_attempts a
                  WHERE a.call_id = cdrs.call_id
                    AND a.lead_intent = ANY (sqlc.narg('lead_intents')::text[])))
  AND (sqlc.narg('agent_id')::uuid IS NULL OR primary_agent_id = sqlc.narg('agent_id')
       OR sqlc.narg('agent_id') = ANY (agent_ids))
  AND (sqlc.arg('status')::text = '' OR status = sqlc.arg('status'))
  AND (sqlc.arg('did')::text = '' OR did = sqlc.arg('did'))
  AND (sqlc.arg('from_number')::text = '' OR from_number LIKE '%' || sqlc.arg('from_number') || '%')
  AND (sqlc.arg('to_number')::text = '' OR to_number LIKE '%' || sqlc.arg('to_number') || '%')
  AND (sqlc.arg('number')::text = '' OR from_number LIKE '%' || sqlc.arg('number') || '%'
       OR to_number LIKE '%' || sqlc.arg('number') || '%')
  AND (sqlc.narg('bill_sec_min')::int IS NULL OR bill_sec >= sqlc.narg('bill_sec_min'))
  AND (sqlc.narg('bill_sec_max')::int IS NULL OR bill_sec <= sqlc.narg('bill_sec_max'))
  AND (sqlc.narg('supervised_agent_ids')::uuid[] IS NULL
       OR primary_agent_id = ANY (sqlc.narg('supervised_agent_ids')::uuid[])
       OR agent_ids && sqlc.narg('supervised_agent_ids')::uuid[]
       OR queue_id = ANY (sqlc.narg('supervised_queue_ids')::uuid[])
       OR EXISTS (SELECT 1 FROM queue_events e
                  WHERE e.call_id = cdrs.call_id
                    AND e.queue_id = ANY (sqlc.narg('supervised_queue_ids')::uuid[]))
       OR (primary_agent_id IS NULL AND agent_ids = '{}' AND queue_id IS NULL
           AND (flow_id IS NOT NULL OR campaign_id IS NOT NULL OR bot_sec > 0)
           AND NOT EXISTS (SELECT 1 FROM queue_events e WHERE e.call_id = cdrs.call_id)));

-- InsertTranscriptLine writes one line as it is spoken. The conflict target is
-- the partial idempotency index, so a redelivered final is dropped rather than
-- duplicated; DO NOTHING is correct because a final is never revised.
-- name: InsertTranscriptLine :exec
INSERT INTO transcripts (call_id, seq, occurred_at, speaker, kind, content,
                         party_id, agent_id, offset_ms, language, source, provider, utterance_id,
                         speech_start_ms)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
ON CONFLICT DO NOTHING;

-- name: ListTranscripts :many
SELECT * FROM transcripts WHERE call_id = $1 ORDER BY seq;

-- ListTranscriptSince serves the backfill cursor. seq is dense per call, so
-- "everything after what I have" is a range scan on uq_transcripts_call_id_seq.
-- name: ListTranscriptSince :many
SELECT * FROM transcripts
WHERE call_id = $1 AND seq > $2
ORDER BY seq
LIMIT $3;

-- ListTranscriptBefore serves the newest page (max_seq NULL) and backward
-- paging (max_seq = beforeSeq - 1). Coalescing an open upper bound to INT4_MAX
-- keeps the predicate an index condition on uq_transcripts_call_id_seq under a
-- generic plan; the caller reverses the page to ascending seq order.
-- name: ListTranscriptBefore :many
SELECT * FROM transcripts
WHERE call_id = sqlc.arg('call_id')
  AND seq <= coalesce(sqlc.narg('max_seq')::int, 2147483647)
ORDER BY seq DESC
LIMIT sqlc.arg('page_limit');

-- name: InsertRecording :one
INSERT INTO recordings (id, call_id, backend, bucket, object_key, size_bytes, duration_sec, format)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
RETURNING *;

-- Which of these calls already have a recording row, deleted or not. The spool
-- sweep asks it once per pass: a call with any row is booked, and a second row
-- for it would double its audio on every screen (recordings has no unique key
-- on call_id).

-- name: BookedRecordingCallIDs :many
SELECT DISTINCT call_id FROM recordings WHERE call_id = ANY($1::uuid[]);

-- name: GetRecording :one
SELECT * FROM recordings WHERE id = $1 AND deleted_at IS NULL;

-- name: ListRecordingsByCall :many
SELECT * FROM recordings WHERE call_id = $1 AND deleted_at IS NULL ORDER BY created_at;

-- The stored recordings of a batch of calls, each call's in the order the
-- recording export numbers them (created_at, then id).
-- name: ListRecordingsByCalls :many
SELECT * FROM recordings
WHERE call_id = ANY(sqlc.arg('call_ids')::uuid[]) AND deleted_at IS NULL
ORDER BY call_id, created_at, id;

-- name: InsertCallback :one
INSERT INTO callbacks (id, call_id, queue_id, phone_number, message, caller_name)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING *;

-- name: LockCallbackToDo :one
-- The call's callback that is still to be done, held until the transaction
-- ends. An agent's claim or completion being written at the same moment is
-- waited for and then seen: a claim is in the row, and a completed callback
-- is not returned.
SELECT * FROM callbacks
WHERE call_id = sqlc.arg('call_id')::uuid AND status IN ('OPEN', 'CLAIMED')
FOR UPDATE;

-- name: UpdateCallbackDetail :one
-- What the caller said, and nothing an agent did. Run under LockCallbackToDo.
UPDATE callbacks c
SET phone_number = $2, message = $3, caller_name = $4
WHERE c.id = $1
RETURNING sqlc.embed(c),
    coalesce((SELECT u.display_name FROM users u WHERE u.id = c.handled_by), '')::text AS handled_by_name;

-- name: ListCallbacks :many
SELECT sqlc.embed(c), u.display_name AS handled_by_name
FROM callbacks c
LEFT JOIN users u ON u.id = c.handled_by
WHERE (sqlc.arg('status')::text = '' OR c.status = sqlc.arg('status'))
  AND (sqlc.narg('call_id')::uuid IS NULL OR c.call_id = sqlc.narg('call_id'))
ORDER BY c.created_at DESC, c.id DESC
LIMIT sqlc.arg('page_limit') OFFSET sqlc.arg('page_offset');

-- name: CountCallbacks :one
SELECT count(*) FROM callbacks
WHERE (sqlc.arg('status')::text = '' OR status = sqlc.arg('status'))
  AND (sqlc.narg('call_id')::uuid IS NULL OR call_id = sqlc.narg('call_id'));

-- name: HandleCallback :one
UPDATE callbacks
SET status = $2, handled_by = $3, handled_at = now()
WHERE id = $1
RETURNING *;

-- name: InsertQueueEvent :exec
INSERT INTO queue_events (occurred_at, call_id, queue_id, event, agent_id, wait_ms)
VALUES ($1, $2, $3, $4, $5, $6);

-- name: InsertAuditLog :exec
INSERT INTO audit_logs (actor_id, action, target_kind, target_id, detail, ip,
                        subject_kind, subject_id, subject_name, agent_id)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10);

-- name: UpdateCDRHasRecording :exec
UPDATE cdrs SET has_recording = true WHERE call_id = $1;

-- A recording that started after the call's row was written, or while it was
-- being written: a queue that records, after the bot handed the caller on. No
-- row yet is no work: the row's writer carries the fact.
-- name: MarkRecordingStarted :exec
UPDATE cdrs SET is_recording_started = true WHERE call_id = $1;

-- The call of a row written while it was up has ended: the wait for its
-- recording counts from now on from the real end. A row that did not say the
-- call was up is left alone.
-- name: MarkCallEnded :exec
UPDATE cdrs SET call_ends_by_at = sqlc.arg('ended_at')::timestamptz
WHERE call_id = sqlc.arg('call_id') AND call_ends_by_at IS NOT NULL;

-- Which side ended the carrier-facing leg, on a row whose writer did not know:
-- the bot writes the row of a call it finishes before the switch has reported
-- how the leg ended. A row that says already is left alone.
-- name: MarkCallEndedBy :execrows
UPDATE cdrs SET tech = tech || jsonb_build_object('endedBy', sqlc.arg('ended_by')::text)
WHERE call_id = sqlc.arg('call_id') AND NOT tech ? 'endedBy';

-- name: InsertQualityReview :one
INSERT INTO quality_reviews (id, recording_id, call_id, reviewer_id, scores, total_score, notes)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING *;

-- name: ListQualityReviewsByCall :many
SELECT * FROM quality_reviews WHERE call_id = $1 ORDER BY created_at DESC;

-- name: ClaimCallback :one
UPDATE callbacks
SET status = 'CLAIMED', handled_by = $2
WHERE id = $1 AND status = 'OPEN'
RETURNING *;

-- name: ReleaseCallback :one
UPDATE callbacks
SET status = 'OPEN', handled_by = NULL
WHERE id = $1 AND status = 'CLAIMED' AND handled_by = $2
RETURNING *;

-- name: IsCallbackHeldBy :one
-- The claim check of a dial made to keep a callback, asked before anything is
-- sent. MarkCallbackAttempt carries the same condition, because the claim can
-- be lost while the call is being placed.
SELECT EXISTS (
    SELECT 1 FROM callbacks
    WHERE id = sqlc.arg('id') AND status = 'CLAIMED' AND handled_by = sqlc.arg('user_id')::uuid
);

-- name: MarkCallbackAttempt :one
UPDATE callbacks
SET last_attempt_call_id = $2, last_attempt_at = now(), last_attempt_status = NULL
WHERE id = $1 AND status = 'CLAIMED' AND handled_by = $3
RETURNING *;

-- name: LockCallAttempt :exec
-- Serialises the two writers of a callback attempt's outcome for one call:
-- the mark (MarkCallbackAttempt, then SettleCallbackAttempt) and the call's
-- CDR (InsertCDR, then SettleCallbackAttempt). A statement of its own, taken
-- before the statements it guards, so that each of those runs on a snapshot
-- that sees whatever the other writer committed. Two 32-bit keys: that
-- keyspace never meets the single 64-bit keys of the instance and extension
-- pool locks. Transaction-scoped, released by commit or rollback.
SELECT pg_advisory_xact_lock(sqlc.arg(lock_class)::int, sqlc.arg(lock_key)::int);

-- name: SettleCallbackAttempt :many
-- A callback whose last attempt is this call takes the attempt's outcome from
-- the call's CDR: its status, and the time the call ended. Run by both
-- writers under LockCallAttempt: the CDR's transaction right after writing
-- the row, the mark's right after writing the mark, so whichever comes second
-- settles it. Nothing is written while the call has no CDR. callback_id, when
-- given, keeps it to that one callback.
UPDATE callbacks c
SET last_attempt_status = d.status, last_attempt_at = d.ended_at
FROM cdrs d
WHERE d.call_id = sqlc.arg('call_id')
  AND c.last_attempt_call_id = d.call_id
  AND (sqlc.narg('callback_id')::uuid IS NULL OR c.id = sqlc.narg('callback_id'))
RETURNING c.*;

-- name: ReportOverview :one
--
-- A call that may still be up is in no queue figure, here and in
-- ReportByQueue: the bot's row names the queue the caller was handed to and
-- stands until the call ends, also while an agent talks (#1042), and counting
-- it unanswered lowers the share answered in time. call_ends_by_at is null on
-- a row written once the call was over. A row nobody finished, the application
-- being down, counts once the call cannot be up any more.
SELECT
    count(*)                                                          AS total_calls,
    count(*) FILTER (WHERE status = 'ANSWERED')                       AS answered_calls,
    count(*) FILTER (WHERE missed_reason IN
        ('SHORT_ABANDONED', 'ABANDONED_RINGING', 'ABANDONED_WAITING')) AS abandoned_calls,
    count(*) FILTER (WHERE is_contained)                              AS contained_calls,
    count(*) FILTER (WHERE queue_wait_sec <= 20 AND status = 'ANSWERED'
                     AND is_queue_call)                               AS answered_within_sla,
    count(*) FILTER (WHERE is_queue_call)                             AS queue_calls,
    coalesce(avg(queue_wait_sec) FILTER (WHERE is_queue_call), 0)::float8 AS avg_wait_sec,
    coalesce(avg(talk_sec) FILTER (WHERE talk_sec > 0), 0)::float8    AS avg_talk_sec,
    coalesce(avg(bot_sec)  FILTER (WHERE bot_sec  > 0), 0)::float8    AS avg_bot_sec
FROM cdrs
CROSS JOIN LATERAL (SELECT queue_id IS NOT NULL
    AND (call_ends_by_at IS NULL OR call_ends_by_at <= sqlc.arg('now')::timestamptz) AS is_queue_call) AS q
WHERE started_at >= $1 AND started_at < $2
  AND (sqlc.narg('queue_id')::uuid IS NULL OR queue_id = sqlc.narg('queue_id'));

-- name: ReportByQueue :many
SELECT
    queue_id,
    count(*)                                                           AS total_calls,
    count(*) FILTER (WHERE status = 'ANSWERED')                        AS answered_calls,
    count(*) FILTER (WHERE missed_reason IN
        ('SHORT_ABANDONED', 'ABANDONED_RINGING', 'ABANDONED_WAITING')) AS abandoned_calls,
    count(*) FILTER (WHERE queue_wait_sec <= 20 AND status = 'ANSWERED') AS answered_within_sla,
    coalesce(avg(queue_wait_sec), 0)::float8                           AS avg_wait_sec,
    coalesce(max(queue_wait_sec), 0)::int                              AS max_wait_sec,
    coalesce(avg(talk_sec) FILTER (WHERE talk_sec > 0), 0)::float8     AS avg_talk_sec
FROM cdrs
WHERE started_at >= $1 AND started_at < $2 AND queue_id IS NOT NULL
  AND (call_ends_by_at IS NULL OR call_ends_by_at <= sqlc.arg('now')::timestamptz)
GROUP BY queue_id
ORDER BY total_calls DESC;

-- When the first and the last call of a window started, NULL for both when it has
-- none. The days of the daily report are cut between the two and not over the
-- window, which has no limit.
-- name: ReportDailySpan :one
SELECT min(started_at)::timestamptz AS first_at, max(started_at)::timestamptz AS last_at
FROM cdrs
WHERE started_at >= sqlc.arg('started_from')::timestamptz AND started_at < sqlc.arg('started_to')::timestamptz;

-- The daily report (GET /reports/daily). day is the place of the call's start
-- among the first instants of the days (campaign.ReportFilter.DayStarts), from 1.
-- No zone is named here: the session's is not the deployment's, and the server's
-- own zone database may not know the deployment's.
-- name: ReportDaily :many
SELECT
    width_bucket(started_at, sqlc.arg('day_starts')::timestamptz[])::int AS day,
    count(*)                                                          AS total_calls,
    count(*) FILTER (WHERE status = 'ANSWERED')                       AS answered_calls,
    count(*) FILTER (WHERE is_contained)                              AS contained_calls,
    count(*) FILTER (WHERE missed_reason IN
        ('SHORT_ABANDONED', 'ABANDONED_RINGING', 'ABANDONED_WAITING')) AS abandoned_calls
FROM cdrs
WHERE started_at >= sqlc.arg('first_at')::timestamptz AND started_at <= sqlc.arg('last_at')::timestamptz
GROUP BY 1
ORDER BY 1;

--
-- After-call work: the vocabulary, and what agents file against calls.
--

-- name: ListEnabledDispositions :many
SELECT * FROM dispositions WHERE is_enabled ORDER BY position, code;

-- name: GetDisposition :one
SELECT code, label FROM dispositions WHERE code = $1 AND is_enabled;

-- OpenWrapUp starts the record the agent will confirm, with the defaults the
-- platform would file on their behalf. Doing it twice for one call is not a
-- second record: the first one may already carry what the agent typed.
-- name: OpenWrapUp :exec
INSERT INTO wrap_ups (call_id, agent_id, disposition_code, disposition_label, note, is_confirmed)
VALUES ($1, $2, $3, $4, '', false)
ON CONFLICT (call_id, agent_id) DO NOTHING;

-- UpsertWrapUp writes the record whole. created_at is left as it was on an
-- existing row: it is when after-call work began, not when it was last
-- touched, and the day's numbers are grouped by it.
-- name: UpsertWrapUp :one
INSERT INTO wrap_ups (call_id, agent_id, disposition_code, disposition_label, note, is_confirmed)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (call_id, agent_id) DO UPDATE
SET disposition_code  = excluded.disposition_code,
    disposition_label = excluded.disposition_label,
    note              = excluded.note,
    is_confirmed      = excluded.is_confirmed
RETURNING *;

-- SaveWrapUpDraft writes the AI draft onto the agent's record, once, and only
-- while the agent has not confirmed it. The condition is the whole of the
-- idempotency and the confirm-first rule: a draft that arrives after
-- confirmation, or a second job for the same record, matches no row.
--
-- The suggested code is checked against the vocabulary in the same statement
-- (a code disabled since the prompt was built becomes NULL), so there is no
-- window between the check and the write.
-- name: SaveWrapUpDraft :one
UPDATE wrap_ups
SET draft_disposition_code = (
        SELECT d.code FROM dispositions d
        WHERE d.code = sqlc.narg('disposition_code')::text AND d.is_enabled),
    draft_note         = sqlc.arg('note'),
    draft_generated_at = now()
WHERE call_id = sqlc.arg('call_id') AND agent_id = sqlc.arg('agent_id')
  AND NOT is_confirmed AND draft_generated_at IS NULL
RETURNING *;

-- name: GetWrapUp :one
SELECT * FROM wrap_ups WHERE call_id = $1 AND agent_id = $2;

-- ListWrapUpsForCalls reads every wrap-up filed against a page of calls, so a
-- ledger listing can attach them without a join whose nullability sqlc would
-- have to guess at.
-- name: ListWrapUpsForCalls :many
SELECT * FROM wrap_ups
WHERE call_id = ANY(sqlc.arg('call_ids')::uuid[])
ORDER BY created_at DESC;

-- ReportAgentToday is one agent's own day.
--
-- The ledger says what the agent handled and for how long they talked, and the
-- presence history says how long they were signed in and how much of it went on
-- after-call work.
-- Intervals are clipped to the window, and an interval still open — the shift
-- they are in, the wrap-up they are typing — counts up to its end.
-- name: ReportAgentToday :one
WITH bounds AS (
    SELECT sqlc.arg('from_at')::timestamptz AS from_at, sqlc.arg('to_at')::timestamptz AS to_at
),
handled AS (
    SELECT count(*)::bigint AS calls_handled,
           COALESCE(sum(talk_sec), 0)::bigint AS talk_sec
    FROM cdrs, bounds
    WHERE primary_agent_id = sqlc.arg('agent_id')
      AND started_at >= bounds.from_at AND started_at < bounds.to_at
),
intervals AS (
    SELECT l.state, l.reason,
           GREATEST(l.entered_at, bounds.from_at) AS started_at,
           LEAST(COALESCE(l.exited_at, bounds.to_at), bounds.to_at) AS ended_at
    FROM agent_state_logs l, bounds
    WHERE l.agent_id = sqlc.arg('agent_id')
      AND l.entered_at < bounds.to_at
      AND COALESCE(l.exited_at, bounds.to_at) > bounds.from_at
),
filings AS (
    -- The day's after-call records, counted where they were opened: one per
    -- call the agent finished, and how many of them somebody confirmed.
    SELECT count(*)::bigint AS wrap_ups_opened,
           count(*) FILTER (WHERE is_confirmed)::bigint AS wrap_ups_confirmed
    FROM wrap_ups, bounds
    WHERE agent_id = sqlc.arg('agent_id')
      AND created_at >= bounds.from_at AND created_at < bounds.to_at
),
presence AS (
    SELECT
        COALESCE(sum(EXTRACT(EPOCH FROM (ended_at - started_at)))
                 FILTER (WHERE reason = 'AFTER_CALL_WORK'), 0)::bigint AS wrap_up_sec,
        count(*) FILTER (WHERE reason = 'AFTER_CALL_WORK')::bigint AS wrap_ups,
        COALESCE(sum(EXTRACT(EPOCH FROM (ended_at - started_at)))
                 FILTER (WHERE state <> 'LOGGED_OUT'), 0)::bigint AS signed_in_sec
    FROM intervals
)
SELECT handled.calls_handled, handled.talk_sec,
       presence.wrap_up_sec, presence.wrap_ups, presence.signed_in_sec,
       filings.wrap_ups_opened, filings.wrap_ups_confirmed
FROM handled, presence, filings;

-- name: QueueEventsByCall :many
-- One call's journey through the queues, oldest first. (occurred_at, id)
-- because two movements of one call can share a millisecond and a journey that
-- reorders between two reads is not a journey.
SELECT occurred_at, queue_id, event, agent_id, wait_ms
FROM queue_events
WHERE call_id = $1
ORDER BY occurred_at, id;

-- name: ListAuditLogs :many
-- Newest first, with the actor's name resolved at read time. LEFT JOIN because
-- an account can be deleted while its actions stay recorded — the row keeps the
-- id either way, so a cleaned-up roster does not erase what its accounts did.
-- COALESCE, not a bare cast: the join's NULL is the ordinary case for a deleted
-- account, and empty is what the reader turns back into "no name to show".
-- subject_name is read straight off the row rather than joined: it was
-- snapshotted at write time so a revoked key, or a deleted account, still has
-- a name here. actor_username keeps its join, because that is the field the
-- shipped response already carries and its behaviour must not change.
SELECT a.id, a.occurred_at, a.actor_id, COALESCE(u.username, '')::text AS actor_username,
       a.action, a.target_kind, a.target_id, a.detail, a.ip,
       COALESCE(a.subject_kind, '')::text AS subject_kind, a.subject_id,
       a.subject_name, a.agent_id
FROM audit_logs a
LEFT JOIN users u ON u.id = a.actor_id
WHERE (sqlc.narg('actor_id')::uuid IS NULL OR a.actor_id = sqlc.narg('actor_id')::uuid)
  AND (sqlc.narg('action_prefix')::text IS NULL
       OR a.action LIKE sqlc.narg('action_prefix')::text || '%')
  AND a.occurred_at >= coalesce(sqlc.narg('from_at')::timestamptz, '-infinity'::timestamptz)
  AND a.occurred_at <  coalesce(sqlc.narg('to_at')::timestamptz,   'infinity'::timestamptz)
ORDER BY a.occurred_at DESC, a.id DESC
LIMIT $1 OFFSET $2;

-- name: CountAuditLogs :one
SELECT count(*) FROM audit_logs a
WHERE (sqlc.narg('actor_id')::uuid IS NULL OR a.actor_id = sqlc.narg('actor_id')::uuid)
  AND (sqlc.narg('action_prefix')::text IS NULL
       OR a.action LIKE sqlc.narg('action_prefix')::text || '%')
  AND a.occurred_at >= coalesce(sqlc.narg('from_at')::timestamptz, '-infinity'::timestamptz)
  AND a.occurred_at <  coalesce(sqlc.narg('to_at')::timestamptz,   'infinity'::timestamptz);

-- Recordings past their retention period, oldest first.
--
-- Age is measured from created_at, when the stored recording was booked, not
-- from the call's start.
--
-- Already-swept rows are excluded, so a sweep that fails halfway resumes
-- rather than reconsidering what it has already deleted.

-- name: ExpiredRecordings :many
SELECT * FROM recordings
WHERE deleted_at IS NULL
  AND created_at < now() - make_interval(days => sqlc.arg(retention_days)::int)
ORDER BY created_at
LIMIT sqlc.arg(max_rows)::int;

-- name: MarkRecordingDeleted :exec
UPDATE recordings SET deleted_at = now() WHERE id = $1 AND deleted_at IS NULL;

-- name: UpdateTranscriptLineContent :exec
UPDATE transcripts SET content = (content - 'playedMs') || CAST(sqlc.arg(patch) AS jsonb)
WHERE call_id = $1 AND seq = $2;
