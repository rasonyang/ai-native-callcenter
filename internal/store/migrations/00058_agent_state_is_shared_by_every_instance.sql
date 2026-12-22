-- SPDX-License-Identifier: Apache-2.0
-- Several instances answer about one agent from these rows, so the two facts
-- about an agent that only one process remembered are stored.
--
-- last_wrap_up_call_id is the call the agent last began after-call work for.
-- wrap_up_call_id cannot serve: it is cleared when the wrap-up ends, and a
-- filing made late still has to land on its call. It is set when a wrap-up
-- starts and cleared at sign-out. A wrap-up under way keeps its call.
--
-- extension_devices is what a switch last said about a phone. No row means
-- nothing has been heard of it. There is no foreign key: a switch reports
-- whatever registers with it, bound to an agent or not.

-- +goose Up
ALTER TABLE agent_states ADD COLUMN last_wrap_up_call_id uuid;
UPDATE agent_states SET last_wrap_up_call_id = wrap_up_call_id;

CREATE TABLE extension_devices (
    extension_number text PRIMARY KEY,
    is_registered    bool NOT NULL,
    is_in_service    bool NOT NULL,
    -- Every observation moves this, one that changes nothing included: the
    -- sweep at a switch connect leaves alone what was observed since it began.
    updated_at       timestamptz NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE extension_devices;
ALTER TABLE agent_states DROP COLUMN last_wrap_up_call_id;
