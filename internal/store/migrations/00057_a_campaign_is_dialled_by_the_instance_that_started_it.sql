-- SPDX-License-Identifier: Apache-2.0
-- A campaign is dialled by the instance that started or last resumed it.
--
-- The id is AICC_INSTANCE_ID; NULL is a campaign with no owner, dialled only
-- by an instance that has no id. No default and no rewrite: every campaign
-- that exists when the column is added has no owner, in every status. Pause
-- and a breaker pause leave it as it is, and Resume moves it.

-- +goose Up
ALTER TABLE campaigns ADD COLUMN owner_instance_id text;

-- +goose Down
ALTER TABLE campaigns DROP COLUMN owner_instance_id;
