-- SPDX-License-Identifier: Apache-2.0
-- A call knows that a recording started.
--
-- has_recording says an object was stored. A row without it could be waiting
-- for its recording or never have one; this is the fact that tells them apart,
-- set when the switch announced RECORD_START. Whether the wait is still on is
-- derived when the row is read, from this, has_recording, ended_at and the
-- clock, so nothing has to write that a recording failed.
--
-- Rows written before this column know nothing of it and read STORED or NONE.

-- +goose Up
ALTER TABLE cdrs ADD COLUMN is_recording_started boolean NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE cdrs DROP COLUMN is_recording_started;
