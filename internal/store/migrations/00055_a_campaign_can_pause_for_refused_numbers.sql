-- SPDX-License-Identifier: Apache-2.0
-- A campaign can be paused because the carrier refused a run of numbers.
--
-- The dialer pauses a RUNNING campaign with CARRIER_REFUSED_NUMBERS when a run
-- of attempts ends INVALID_NUMBER with a carrier cause (a SIP 404, 484 or 410),
-- which is what a wrong dial form or a wrong destination-prefix looks like from
-- here (#804). The CHECK installed by 00045 only widens, so no existing row
-- needs rewriting going up.

-- +goose Up
ALTER TABLE campaigns DROP CONSTRAINT ck_campaigns_pause_reason;
ALTER TABLE campaigns ADD CONSTRAINT ck_campaigns_pause_reason CHECK (
    pause_reason IS NULL
    OR (status = 'PAUSED' AND pause_reason IN
        ('MANUAL', 'TRUNK_FAILURE', 'PROVIDER_FAILURE', 'OUTBOUND_NOT_CONFIGURED', 'CARRIER_REFUSED_NUMBERS')));

-- +goose Down
-- Narrowing: a row holding the new reason is rewritten to the nearest old one
-- (the carrier is refusing the calls) before the constraint returns.
ALTER TABLE campaigns DROP CONSTRAINT ck_campaigns_pause_reason;
UPDATE campaigns SET pause_reason = 'TRUNK_FAILURE' WHERE pause_reason = 'CARRIER_REFUSED_NUMBERS';
ALTER TABLE campaigns ADD CONSTRAINT ck_campaigns_pause_reason CHECK (
    pause_reason IS NULL
    OR (status = 'PAUSED' AND pause_reason IN
        ('MANUAL', 'TRUNK_FAILURE', 'PROVIDER_FAILURE', 'OUTBOUND_NOT_CONFIGURED')));
