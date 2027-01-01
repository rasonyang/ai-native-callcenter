-- SPDX-License-Identifier: Apache-2.0

-- AI outbound campaigns and their contacts (docs/design/10-campaigns.md).
-- Every status change is one UPDATE conditional on the status it leaves: the
-- rows-affected count, not a prior read, says whether the move happened.

-- name: InsertCampaign :one
INSERT INTO campaigns (id, name, did_id, status, time_zone, calling_window,
                       default_country_code, max_concurrent, ring_timeout_sec,
                       retry_policy, follow_up_queue_id, callback_lead_intents)
VALUES ($1, $2, $3, 'DRAFT', $4, $5, $6, $7, $8, $9, $10,
        COALESCE(sqlc.narg('callback_lead_intents')::text[], '{HIGH}'))
RETURNING id;

-- Every column of the campaign a reader needs, without owner_instance_id: the
-- owner is the dialer's alone (#982).
-- name: GetCampaign :one
SELECT c.id, c.name, c.did_id, c.status, c.pause_reason, c.time_zone, c.calling_window,
       c.default_country_code, c.max_concurrent, c.ring_timeout_sec, c.retry_policy,
       c.follow_up_queue_id, c.callback_lead_intents, c.created_at, c.updated_at, c.started_at, c.finished_at,
       d.number AS did_number
FROM campaigns c
JOIN dids d ON d.id = c.did_id
WHERE c.id = $1;

-- The row lock a PATCH reads under: a start, pause or cancel that races it
-- waits, so the field locks it applies are those of the status it writes to.
-- name: GetCampaignForUpdate :one
SELECT sqlc.embed(c), d.number AS did_number
FROM campaigns c
JOIN dids d ON d.id = c.did_id
WHERE c.id = $1
FOR UPDATE OF c;

-- name: UpdateCampaign :execrows
UPDATE campaigns
SET name = $2, did_id = $3, time_zone = $4, calling_window = $5,
    default_country_code = $6, max_concurrent = $7, ring_timeout_sec = $8,
    retry_policy = $9, follow_up_queue_id = $10, callback_lead_intents = $11, updated_at = now()
WHERE id = $1;

-- name: ListCampaigns :many
SELECT sqlc.embed(c), d.number AS did_number
FROM campaigns c
JOIN dids d ON d.id = c.did_id
WHERE (sqlc.arg('status')::text = '' OR c.status = sqlc.arg('status'))
ORDER BY c.created_at DESC, c.id DESC
LIMIT sqlc.arg('page_limit') OFFSET sqlc.arg('page_offset');

-- name: CountCampaigns :one
SELECT count(*) FROM campaigns c
WHERE (sqlc.arg('status')::text = '' OR c.status = sqlc.arg('status'));

-- name: CampaignContactCounts :many
SELECT campaign_id, status, count(*)::bigint AS n
FROM campaign_contacts
WHERE campaign_id = ANY(sqlc.arg('campaign_ids')::uuid[])
GROUP BY campaign_id, status;

-- name: DeleteDraftCampaign :execrows
DELETE FROM campaigns WHERE id = $1 AND status = 'DRAFT';

-- name: StartCampaign :execrows
UPDATE campaigns
SET status = 'RUNNING', started_at = now(),
    owner_instance_id = sqlc.narg('owner_instance_id')::text, updated_at = now()
WHERE id = $1 AND status = 'DRAFT';

-- Contacts imported before the campaign started waited with no due time; from
-- the start on, an ACTIVE contact is due now.
-- name: ArmCampaignContacts :execrows
UPDATE campaign_contacts
SET next_attempt_at = now(), is_frequency_held = false, is_daily_cap_held = false, updated_at = now()
WHERE campaign_id = $1 AND status = 'ACTIVE' AND next_attempt_at IS NULL;

-- name: PauseCampaign :execrows
UPDATE campaigns
SET status = 'PAUSED', pause_reason = 'MANUAL', updated_at = now()
WHERE id = $1 AND status = 'RUNNING';

-- name: ResumeCampaign :execrows
UPDATE campaigns
SET status = 'RUNNING', pause_reason = NULL,
    owner_instance_id = sqlc.narg('owner_instance_id')::text, updated_at = now()
WHERE id = $1 AND status = 'PAUSED';

-- name: CancelCampaign :execrows
UPDATE campaigns
SET status = 'CANCELLED', pause_reason = NULL, finished_at = now(), updated_at = now()
WHERE id = $1 AND status IN ('DRAFT', 'RUNNING', 'PAUSED');

-- name: GetDIDByID :one
SELECT * FROM dids WHERE id = $1;

-- Non-terminal campaigns that dial from a DID, or from any DID answered by a
-- flow. A flow that gains a way to a person, or a DID rebound to one, must not
-- reach a campaign that is not finished.
-- name: CountLiveCampaignsOnDID :one
SELECT count(*) FROM campaigns
WHERE did_id = $1 AND status IN ('DRAFT', 'RUNNING', 'PAUSED');

-- name: CountLiveCampaignsOnFlow :one
SELECT count(*) FROM campaigns c
JOIN dids d ON d.id = c.did_id
WHERE d.flow_id = $1 AND c.status IN ('DRAFT', 'RUNNING', 'PAUSED');

-- Held shared for the length of an import, so that a cancel (an UPDATE of the
-- same row) cannot slip between the status check and the inserts.
-- name: LockCampaignStatus :one
SELECT status FROM campaigns WHERE id = $1 FOR SHARE;

-- rows is a JSON array of {id, number, raw, timeZone, slots}: one parameter
-- rather than five parallel arrays, so that the columns of a row cannot drift
-- apart.
-- name: InsertCampaignContacts :many
INSERT INTO campaign_contacts (id, campaign_id, number_e164, number_raw, time_zone, slots, next_attempt_at)
SELECT (e.v->>'id')::uuid, sqlc.arg('campaign_id')::uuid, e.v->>'number', e.v->>'raw',
       nullif(e.v->>'timeZone', ''), e.v->'slots',
       CASE WHEN sqlc.arg('is_armed')::bool THEN now() END
FROM jsonb_array_elements(sqlc.arg('rows')::jsonb) WITH ORDINALITY AS e(v, n)
ORDER BY e.n
ON CONFLICT (campaign_id, number_e164) DO NOTHING
RETURNING id, number_e164;

-- name: ExistingCampaignContacts :many
SELECT id, number_e164 FROM campaign_contacts
WHERE campaign_id = $1 AND number_e164 = ANY(sqlc.arg('numbers')::text[]);

-- last_touch is the latest touch of another campaign within the frequency
-- window on an ACTIVE contact's number, the time its hold ends minus the
-- window; null when nothing holds the contact, and always null for a number on
-- the list of test numbers. The caller says the hold binds only when the
-- contact carries is_frequency_held or is not due after the hold ends. Judged at read time from the same facts the dialer
-- uses (DueCampaignContacts), so it is never stored.
-- name: ListCampaignContacts :many
SELECT sqlc.embed(c), h.last_touch::timestamptz AS last_touch
FROM campaign_contacts c
LEFT JOIN LATERAL (
    SELECT max(a.started_at) AS last_touch
    FROM campaign_attempts a
    WHERE c.status = 'ACTIVE'
      AND a.number_e164 = c.number_e164
      AND a.campaign_id <> c.campaign_id
      AND a.is_touched
      AND a.started_at > sqlc.arg('now')::timestamptz
          - make_interval(secs => sqlc.arg('frequency_sec')::float8)
      AND NOT EXISTS (SELECT 1 FROM test_numbers t WHERE t.number_e164 = c.number_e164)
) h ON true
LEFT JOIN campaign_attempts la ON la.id = c.last_attempt_id
WHERE c.campaign_id = sqlc.arg('campaign_id')
  AND (sqlc.narg('is_test_number')::boolean IS NULL
       OR COALESCE(la.is_test_number, false) = sqlc.narg('is_test_number')::boolean)
  AND (sqlc.arg('status')::text = '' OR c.status = sqlc.arg('status'))
  AND (sqlc.arg('lead_intent')::text = '' OR c.lead_intent = sqlc.arg('lead_intent'))
  AND (sqlc.arg('last_outcome')::text = '' OR c.last_outcome = sqlc.arg('last_outcome'))
  AND (sqlc.arg('number_e164')::text = '' OR c.number_e164 = sqlc.arg('number_e164'))
ORDER BY c.created_at, c.id
LIMIT sqlc.arg('page_limit') OFFSET sqlc.arg('page_offset');

-- The test-number flag of a contact is its latest finished attempt's
-- (last_attempt_id); a contact no attempt has finished for is not flagged.
-- name: CountCampaignContacts :one
SELECT count(*) FROM campaign_contacts c
LEFT JOIN campaign_attempts la ON la.id = c.last_attempt_id
WHERE c.campaign_id = sqlc.arg('campaign_id')
  AND (sqlc.narg('is_test_number')::boolean IS NULL
       OR COALESCE(la.is_test_number, false) = sqlc.narg('is_test_number')::boolean)
  AND (sqlc.arg('status')::text = '' OR c.status = sqlc.arg('status'))
  AND (sqlc.arg('lead_intent')::text = '' OR c.lead_intent = sqlc.arg('lead_intent'))
  AND (sqlc.arg('last_outcome')::text = '' OR c.last_outcome = sqlc.arg('last_outcome'))
  AND (sqlc.arg('number_e164')::text = '' OR c.number_e164 = sqlc.arg('number_e164'));

-- The outcome summary (GET /campaigns/{campaignId}/outcome-summary). Nothing
-- is kept as a running total: every count is read here, grouped by the
-- columns the listings filter on, so a count is the total of a listing with
-- the same filter. The contacts by status, last_outcome and lead_intent
-- (CountCampaignContacts); the attempts by outcome (CountCampaignAttempts).
-- name: CampaignContactGroups :many
SELECT c.status, c.last_outcome, c.lead_intent, count(*)::bigint AS n
FROM campaign_contacts c
LEFT JOIN campaign_attempts la ON la.id = c.last_attempt_id
WHERE c.campaign_id = sqlc.arg('campaign_id')
  AND (sqlc.narg('is_test_number')::boolean IS NULL
       OR COALESCE(la.is_test_number, false) = sqlc.narg('is_test_number')::boolean)
GROUP BY c.status, c.last_outcome, c.lead_intent;

-- Only a FINISHED attempt has an outcome (ck_campaign_attempts_finished).
-- name: CampaignAttemptOutcomes :many
SELECT outcome, count(*)::bigint AS n
FROM campaign_attempts
WHERE campaign_id = sqlc.arg('campaign_id') AND state = 'FINISHED'
  AND (sqlc.narg('is_test_number')::boolean IS NULL OR is_test_number = sqlc.narg('is_test_number')::boolean)
GROUP BY outcome;

-- The report (GET /campaigns/{campaignId}/report): the finished attempts that
-- began in the window, one row per combination of everything it counts by, so
-- every breakdown adds up from one read. day is the place of the attempt's start
-- among the first instants of the window's days (campaign.ReportFilter.DayStarts),
-- and talk_band that of its talk time among the bands' lower ends
-- (campaign.TalkBands), both from 1. No zone is named here: the server's own zone
-- database may not know the deployment's.
-- name: CampaignReportGroups :many
SELECT width_bucket(started_at, sqlc.arg('day_starts')::timestamptz[])::int AS day,
       outcome, lead_intent, hangup_cause, sip_status, ended_by, bot_opening,
       width_bucket(COALESCE(talk_sec, 0), sqlc.arg('band_starts')::int[])::int AS talk_band,
       count(*)::bigint AS n
FROM campaign_attempts
WHERE campaign_id = sqlc.arg('campaign_id') AND state = 'FINISHED'
  AND started_at >= sqlc.arg('started_from')::timestamptz AND started_at < sqlc.arg('started_to')::timestamptz
  AND (sqlc.narg('is_test_number')::boolean IS NULL OR is_test_number = sqlc.narg('is_test_number')::boolean)
GROUP BY day, outcome, lead_intent, hangup_cause, sip_status, ended_by, bot_opening, talk_band;

-- The callbacks the campaign's calls filed, by status. A campaign call files
-- at most one, for its lead (InsertCallbackForCall), under its own call id,
-- so they are found through the attempts' call ids and never by phone number.
-- name: CampaignCallbackStatuses :many
SELECT cb.status, count(*)::bigint AS n
FROM callbacks cb
JOIN campaign_attempts a ON a.call_id = cb.call_id
WHERE a.campaign_id = sqlc.arg('campaign_id')
  AND (sqlc.narg('is_test_number')::boolean IS NULL OR a.is_test_number = sqlc.narg('is_test_number')::boolean)
GROUP BY cb.status;
