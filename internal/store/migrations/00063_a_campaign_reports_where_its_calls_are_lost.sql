-- SPDX-License-Identifier: Apache-2.0
-- An attempt keeps which side hung up and what became of the bot's opening
-- line, so a campaign's report counts them without reading its call records
-- (docs/design/10-campaigns.md section 14). NULL is not known, in both.
--
-- ended_by is filled in from the call records that have it (tech.endedBy). A
-- call the bot finished has none before this release, so it stays not known.
-- bot_opening is not filled in: no record says it, and it is not guessed.

-- +goose Up
ALTER TABLE campaign_attempts
    ADD COLUMN ended_by varchar(16),
    ADD COLUMN bot_opening varchar(16),
    ADD CONSTRAINT ck_campaign_attempts_ended_by CHECK (ended_by IS NULL OR ended_by IN ('PEER', 'PLATFORM')),
    ADD CONSTRAINT ck_campaign_attempts_bot_opening CHECK (bot_opening IS NULL OR bot_opening IN
        ('HEARD', 'LEFT_DURING', 'SPOKEN_OVER', 'NO_OPENING'));

UPDATE campaign_attempts a
SET ended_by = c.tech ->> 'endedBy'
FROM cdrs c
WHERE c.call_id = a.call_id AND a.state = 'FINISHED' AND c.tech ->> 'endedBy' IN ('PEER', 'PLATFORM');

-- +goose Down
ALTER TABLE campaign_attempts
    DROP COLUMN bot_opening,
    DROP COLUMN ended_by;
