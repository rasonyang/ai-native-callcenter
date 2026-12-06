-- SPDX-License-Identifier: Apache-2.0
-- A campaign call the bot handled alone is judged when it lasted long enough,
-- whatever lead the flow recorded, including none (docs/design/10-campaigns.md
-- section 11.1, #791).
--
-- declared_lead_intent used to be the HIGH or MEDIUM the flow recorded. It is
-- now whatever the flow recorded: a call with no lead is stored as NONE, so a
-- MEDIUM lead the judge creates (a CONFIRMED verdict on a call that declared no
-- HIGH or MEDIUM) can be told from one the flow recorded. Only the CHECK
-- widens; no row is rewritten going up.
--
-- lead_verdict_cause says why a verdict is NOT_JUDGED. It is NULL on every
-- other verdict and on every NOT_JUDGED row written before this migration.

-- +goose Up
ALTER TABLE campaign_attempts DROP CONSTRAINT ck_campaign_attempts_declared_lead_intent;
ALTER TABLE campaign_attempts ADD CONSTRAINT ck_campaign_attempts_declared_lead_intent
    CHECK (declared_lead_intent IS NULL
        OR declared_lead_intent IN ('HIGH', 'MEDIUM', 'LOW', 'NONE', 'DO_NOT_CALL'));
ALTER TABLE campaign_attempts ADD COLUMN lead_verdict_cause varchar(16);
ALTER TABLE campaign_attempts ADD CONSTRAINT ck_campaign_attempts_lead_verdict_cause
    CHECK (lead_verdict_cause IS NULL
        OR (lead_verdict = 'NOT_JUDGED'
            AND lead_verdict_cause IN ('RATE_LIMITED', 'TIMED_OUT', 'MODEL_ERROR', 'DEADLINE_PASSED')));

-- +goose Down
-- Narrowing: a judgement of a call that declared anything but HIGH or MEDIUM
-- did not exist before. Such a row is put back as it was before the judge read
-- it: the lead the flow recorded (none, for NONE), no verdict, no deadline. A
-- contact whose latest attempt is that row and whose lead the judge raised to
-- MEDIUM gets the attempt's lead back, so no contact keeps a lead its attempt
-- no longer holds. The constraints return after the rows no longer break them.
UPDATE campaign_contacts c
SET lead_intent = CASE a.declared_lead_intent WHEN 'NONE' THEN NULL ELSE a.declared_lead_intent END
FROM campaign_attempts a
WHERE c.last_attempt_id = a.id
  AND a.declared_lead_intent IS NOT NULL
  AND a.declared_lead_intent NOT IN ('HIGH', 'MEDIUM')
  AND a.lead_intent = 'MEDIUM'
  AND c.lead_intent = 'MEDIUM';
UPDATE campaign_attempts
SET lead_intent = CASE declared_lead_intent WHEN 'NONE' THEN NULL ELSE declared_lead_intent END,
    declared_lead_intent = NULL, lead_verdict = NULL, lead_verdict_reason = NULL,
    lead_judge_deadline_at = NULL, lead_verdict_cause = NULL
WHERE declared_lead_intent IS NOT NULL AND declared_lead_intent NOT IN ('HIGH', 'MEDIUM');
ALTER TABLE campaign_attempts DROP CONSTRAINT ck_campaign_attempts_lead_verdict_cause;
ALTER TABLE campaign_attempts DROP COLUMN lead_verdict_cause;
ALTER TABLE campaign_attempts DROP CONSTRAINT ck_campaign_attempts_declared_lead_intent;
ALTER TABLE campaign_attempts ADD CONSTRAINT ck_campaign_attempts_declared_lead_intent
    CHECK (declared_lead_intent IS NULL OR declared_lead_intent IN ('HIGH', 'MEDIUM'));
