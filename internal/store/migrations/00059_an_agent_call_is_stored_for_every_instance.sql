-- SPDX-License-Identifier: Apache-2.0
-- An agent cannot sign out during a call, whichever instance serves the
-- request, so the instance that carries the call stores that it does.
--
-- on_call_instance_id is the AICC_INSTANCE_ID of that instance, from the start
-- of the agent's leg to its end. A sign-out that takes effect clears it, and an
-- instance clears its own after reading what its switch holds. No row has a
-- call to start with: a running instance writes the next leg's.

-- +goose Up
ALTER TABLE agent_states ADD COLUMN on_call_instance_id text;

-- +goose Down
ALTER TABLE agent_states DROP COLUMN on_call_instance_id;
