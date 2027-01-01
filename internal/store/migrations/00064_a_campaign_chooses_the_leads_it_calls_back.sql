-- SPDX-License-Identifier: Apache-2.0
-- campaigns.callback_lead_intents: the leads that file a callback, HIGH, MEDIUM
-- or both. callbacks.lead_intent: the lead a campaign's callback was filed for
-- (docs/design/10-campaigns.md section 11, #1179).
--
-- Until now only a HIGH lead filed one, so every campaign keeps HIGH, and every
-- callback of a campaign call was filed for HIGH whatever the lead reads today.
-- A campaign call has no take_message, so nothing else can have filed it. A
-- callback the bot took from a caller has no lead and stays NULL.
--
-- Down drops both columns: a campaign that chose MEDIUM files for HIGH alone
-- again, and the callbacks it filed stay.

-- +goose Up
ALTER TABLE campaigns ADD COLUMN callback_lead_intents text[] NOT NULL DEFAULT '{HIGH}'
    CONSTRAINT ck_campaigns_callback_lead_intents
    CHECK (cardinality(callback_lead_intents) > 0
           AND callback_lead_intents <@ ARRAY['HIGH', 'MEDIUM']::text[]);

ALTER TABLE callbacks ADD COLUMN lead_intent text
    CONSTRAINT ck_callbacks_lead_intent CHECK (lead_intent IN ('HIGH', 'MEDIUM'));

UPDATE callbacks cb SET lead_intent = 'HIGH'
FROM campaign_attempts a
WHERE a.call_id = cb.call_id;

-- +goose Down
ALTER TABLE callbacks DROP COLUMN lead_intent;
ALTER TABLE campaigns DROP COLUMN callback_lead_intents;
