-- SPDX-License-Identifier: Apache-2.0
-- A call the platform marked as answered by a machine is an answered outcome
-- of its own, MACHINE_ANSWERED (docs/design/10-campaigns.md section 7.2).
--
-- The bot marks a call it placed to a customer when the callee's words are a
-- voicemail prompt's, a call assistant's or a carrier announcement's, and the
-- mark travels in the CDR as userData.botMachineKind. Such an attempt is
-- reached, as ANSWERED is (it spends maxAttempts, is touched and counts
-- towards the daily dial cap), and it is the one answered outcome a campaign
-- may redial, by listing it in its retry policy's retryOutcomes.
--
-- Going up nothing is rewritten: both outcome CHECKs only widen, and no
-- stored retry policy is given the new value, so an upgrade places no call
-- that the release before it would not have placed. A campaign asks for the
-- redial itself.

-- +goose Up
ALTER TABLE campaign_attempts DROP CONSTRAINT ck_campaign_attempts_outcome;
ALTER TABLE campaign_attempts ADD CONSTRAINT ck_campaign_attempts_outcome CHECK (outcome IS NULL OR outcome IN
    ('ANSWERED', 'BOT_FAILED', 'OVERFLOW', 'NO_ANSWER', 'BUSY', 'REJECTED', 'UNKNOWN',
     'TRANSIENT', 'LINE_REJECTED', 'ORIGINATE_FAILED', 'INVALID_NUMBER', 'DNC_SKIPPED', 'MACHINE_ANSWERED'));

ALTER TABLE campaign_contacts DROP CONSTRAINT ck_campaign_contacts_last_outcome;
ALTER TABLE campaign_contacts ADD CONSTRAINT ck_campaign_contacts_last_outcome CHECK (last_outcome IS NULL OR last_outcome IN
    ('ANSWERED', 'BOT_FAILED', 'OVERFLOW', 'NO_ANSWER', 'BUSY', 'REJECTED', 'UNKNOWN',
     'TRANSIENT', 'LINE_REJECTED', 'ORIGINATE_FAILED', 'INVALID_NUMBER', 'DNC_SKIPPED', 'MACHINE_ANSWERED'));

-- +goose Down
-- Narrowing: a row holding the new outcome is rewritten to ANSWERED, the old
-- outcome with the same budget (attempts) and the same touch, so the
-- contact's counters and the attempt's is_touched still agree with it, before
-- the constraints return. A contact a redial keeps ACTIVE stays so: its
-- campaign asked for that call. A retry policy loses the value it cannot
-- name, in retryOutcomes and in intervalSec, or the previous release's
-- validation would refuse the policy the next time it is written.
UPDATE campaigns
SET retry_policy = jsonb_set(retry_policy, '{retryOutcomes}', (retry_policy -> 'retryOutcomes') - 'MACHINE_ANSWERED')
WHERE jsonb_typeof(retry_policy -> 'retryOutcomes') = 'array'
  AND retry_policy -> 'retryOutcomes' @> '["MACHINE_ANSWERED"]'::jsonb;

UPDATE campaigns
SET retry_policy = retry_policy #- '{intervalSec,MACHINE_ANSWERED}'
WHERE retry_policy -> 'intervalSec' -> 'MACHINE_ANSWERED' IS NOT NULL;

ALTER TABLE campaign_contacts DROP CONSTRAINT ck_campaign_contacts_last_outcome;
UPDATE campaign_contacts SET last_outcome = 'ANSWERED' WHERE last_outcome = 'MACHINE_ANSWERED';
ALTER TABLE campaign_contacts ADD CONSTRAINT ck_campaign_contacts_last_outcome CHECK (last_outcome IS NULL OR last_outcome IN
    ('ANSWERED', 'BOT_FAILED', 'OVERFLOW', 'NO_ANSWER', 'BUSY', 'REJECTED', 'UNKNOWN',
     'TRANSIENT', 'LINE_REJECTED', 'ORIGINATE_FAILED', 'INVALID_NUMBER', 'DNC_SKIPPED'));

ALTER TABLE campaign_attempts DROP CONSTRAINT ck_campaign_attempts_outcome;
UPDATE campaign_attempts SET outcome = 'ANSWERED' WHERE outcome = 'MACHINE_ANSWERED';
ALTER TABLE campaign_attempts ADD CONSTRAINT ck_campaign_attempts_outcome CHECK (outcome IS NULL OR outcome IN
    ('ANSWERED', 'BOT_FAILED', 'OVERFLOW', 'NO_ANSWER', 'BUSY', 'REJECTED', 'UNKNOWN',
     'TRANSIENT', 'LINE_REJECTED', 'ORIGINATE_FAILED', 'INVALID_NUMBER', 'DNC_SKIPPED'));
