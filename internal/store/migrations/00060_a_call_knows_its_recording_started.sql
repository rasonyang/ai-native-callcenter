-- SPDX-License-Identifier: Apache-2.0
-- A call knows that a recording started.
--
-- has_recording says an object was stored. A row without it could be waiting
-- for its recording or never have one; this is the fact that tells them apart,
-- set when the switch announced RECORD_START. Whether the wait is still on is
-- derived when the row is read, from this, has_recording, ended_at and the
-- clock, so nothing has to write that a recording failed.
--
-- The wait counts from the call's end, and a row can be written while its call
-- is still up: the bot writes one as it hands the caller on. Such a row says in
-- call_ends_by_at when the call ends at the latest, by the maximum the switch
-- holds for every call, and then when it did end, once that is seen. NULL is a
-- row whose ended_at is the call's end.
--
-- Rows written before these columns know nothing of them and read STORED or
-- NONE.

-- +goose Up
ALTER TABLE cdrs ADD COLUMN is_recording_started boolean NOT NULL DEFAULT false;
ALTER TABLE cdrs ADD COLUMN call_ends_by_at timestamptz;

-- +goose Down
ALTER TABLE cdrs DROP COLUMN call_ends_by_at;
ALTER TABLE cdrs DROP COLUMN is_recording_started;
