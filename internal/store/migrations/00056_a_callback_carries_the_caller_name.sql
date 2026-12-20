-- SPDX-License-Identifier: Apache-2.0
-- A callback remembers the name the caller gave the bot.
--
-- The name is what the caller said for themselves, as the bot heard it; NULL
-- when none was given or when the row was written before this column existed.
-- No default: a callback with no name has none, and nothing derives one from
-- the message.

-- +goose Up
ALTER TABLE callbacks ADD COLUMN caller_name text;

-- +goose Down
ALTER TABLE callbacks DROP COLUMN caller_name;
