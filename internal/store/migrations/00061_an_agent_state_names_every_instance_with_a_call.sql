-- SPDX-License-Identifier: Apache-2.0
-- An agent can have a leg on each of several instances, so their row names every
-- instance that carries one, where it named the last to begin.
--
-- on_call_instance_ids is a set of AICC_INSTANCE_IDs. An instance adds itself
-- and removes only itself; a sign-out that takes effect empties it. A stored id
-- is carried over.
--
-- Down keeps one id of a row that has several. Which one does not matter: every
-- instance stores its calls again as it starts.

-- +goose Up
ALTER TABLE agent_states ADD COLUMN on_call_instance_ids text[] NOT NULL DEFAULT '{}';
UPDATE agent_states SET on_call_instance_ids = ARRAY[on_call_instance_id] WHERE on_call_instance_id IS NOT NULL;
ALTER TABLE agent_states DROP COLUMN on_call_instance_id;

-- +goose Down
ALTER TABLE agent_states ADD COLUMN on_call_instance_id text;
UPDATE agent_states SET on_call_instance_id = on_call_instance_ids[1];
ALTER TABLE agent_states DROP COLUMN on_call_instance_ids;
