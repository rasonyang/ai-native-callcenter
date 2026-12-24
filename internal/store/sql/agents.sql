-- SPDX-License-Identifier: Apache-2.0

-- name: CreateAgent :one
INSERT INTO agents (id, user_id, callcenter_name, is_auto_answer, default_extension_id)
VALUES ($1, $2, $3, $4, $5)
RETURNING *;

-- name: GetAgent :one
SELECT * FROM agents WHERE id = $1;

-- name: GetAgentByUserID :one
SELECT * FROM agents WHERE user_id = $1;

-- name: GetAgentByExtensionNumber :one
-- The agent whose bound phone this is. uq_agents_default_extension makes the
-- answer unique, so at most one row matches.
SELECT a.id
FROM agents a
JOIN extensions e ON e.id = a.default_extension_id
WHERE e.number = $1;

-- name: UpdateAgent :one
UPDATE agents
SET callcenter_name = $2, is_auto_answer = $3, default_extension_id = $4
WHERE id = $1
RETURNING *;

-- name: DeleteAgent :execrows
DELETE FROM agents WHERE id = $1;

-- The roster: one row per agent with everything a wallboard needs, so the
-- derived availability can be computed without a second query.
-- name: ListAgentRoster :many
SELECT a.id AS agent_id,
       a.callcenter_name,
       a.is_auto_answer,
       a.default_extension_id,
       e.number AS default_extension_number,
       u.id AS user_id,
       u.username,
       u.display_name,
       u.status AS user_status,
       COALESCE(s.state, 'LOGGED_OUT') AS state,
       s.reason,
       s.extension_number,
       COALESCE(s.entered_at, a.created_at) AS entered_at,
       s.wrap_up_call_id,
       COALESCE(d.is_registered, false) AS is_registered,
       COALESCE(d.is_in_service, false) AS is_in_service
FROM agents a
JOIN users u ON u.id = a.user_id
LEFT JOIN agent_states s ON s.agent_id = a.id
LEFT JOIN extensions e ON e.id = a.default_extension_id
LEFT JOIN extension_devices d ON d.extension_number = COALESCE(s.extension_number, e.number)
ORDER BY u.display_name;

-- One agent's presence with their phone: the one they are signed in at, or the
-- bound one when they are signed out.
-- name: GetAgentPresence :one
SELECT s.state, s.reason, s.extension_number, s.entered_at,
       s.wrap_up_call_id, s.last_wrap_up_call_id, s.on_call_instance_ids,
       e.number AS bound_extension_number,
       COALESCE(d.is_registered, false) AS is_registered,
       COALESCE(d.is_in_service, false) AS is_in_service
FROM agents a
LEFT JOIN agent_states s ON s.agent_id = a.id
LEFT JOIN extensions e ON e.id = a.default_extension_id
LEFT JOIN extension_devices d ON d.extension_number = COALESCE(s.extension_number, e.number)
WHERE a.id = $1;

-- Locks the agent before their state, the order a delete takes them in: the
-- history row a change writes refers to the agent.
-- name: EnsureAgentState :exec
INSERT INTO agent_states (agent_id)
SELECT a.id FROM agents a WHERE a.id = $1 FOR KEY SHARE
ON CONFLICT (agent_id) DO NOTHING;

-- The row a presence change is decided against: whoever else changes this
-- agent waits until the change is written.
-- name: LockAgentState :exec
SELECT 1 FROM agent_states WHERE agent_id = $1 FOR UPDATE;

-- Sign-ins at one extension wait for each other, whoever signs in.
-- name: LockExtension :exec
SELECT 1 FROM extensions WHERE number = $1 FOR NO KEY UPDATE;

-- A sign-out forgets the calls with the session, whoever carries them. No other
-- change touches them.
-- name: UpdateAgentState :one
UPDATE agent_states
SET state = $2, reason = $3, extension_number = $4, entered_at = $5,
    wrap_up_call_id = $6, last_wrap_up_call_id = $7,
    on_call_instance_ids = CASE WHEN $2::varchar = 'LOGGED_OUT' THEN '{}' ELSE on_call_instance_ids END
WHERE agent_id = $1
RETURNING *;

-- Adds an instance to those that carry a call of the agent's, for the others to
-- refuse the agent's sign-out by. One that is named already is named once.
-- name: AddAgentCallInstance :exec
UPDATE agent_states
SET on_call_instance_ids = array_append(array_remove(on_call_instance_ids, sqlc.arg(instance_id)::text), sqlc.arg(instance_id)::text)
WHERE agent_id = sqlc.arg(agent_id);

-- The agent's last leg on an instance ended. The other instances stay named.
-- name: RemoveAgentCallInstance :exec
UPDATE agent_states SET on_call_instance_ids = array_remove(on_call_instance_ids, sqlc.arg(instance_id)::text)
WHERE agent_id = sqlc.arg(agent_id);

-- The calls an instance stored and no longer carries.
-- name: ClearAgentCallsExcept :exec
UPDATE agent_states SET on_call_instance_ids = array_remove(on_call_instance_ids, sqlc.arg(instance_id)::text)
WHERE sqlc.arg(instance_id)::text = ANY (on_call_instance_ids)
  AND agent_id <> ALL (sqlc.arg(on_call)::uuid[]);

-- Who is signed in at an extension.
-- name: GetAgentSignedInAt :one
SELECT agent_id FROM agent_states
WHERE extension_number = $1 AND state <> 'LOGGED_OUT';

-- name: ListSignedInAgents :many
SELECT agent_id FROM agent_states WHERE state <> 'LOGGED_OUT';

-- name: GetAgentByCallcenterName :one
SELECT id FROM agents WHERE callcenter_name = $1;

-- name: GetExtensionDevice :one
SELECT * FROM extension_devices WHERE extension_number = $1;

-- What a switch just said about a phone. updated_at moves even when nothing
-- else does.
-- name: UpsertExtensionDevice :exec
INSERT INTO extension_devices (extension_number, is_registered, is_in_service)
VALUES ($1, $2, $3)
ON CONFLICT (extension_number) DO UPDATE
SET is_registered = excluded.is_registered,
    is_in_service = excluded.is_in_service,
    updated_at    = now();

-- name: GetDatabaseTime :one
SELECT now()::timestamptz AS now;

-- The phones a switch did not list. One observed since the listing was asked
-- for is left alone: another switch may have taken its REGISTER meanwhile.
-- name: MarkUnlistedDevices :many
UPDATE extension_devices
SET is_registered = false, is_in_service = false, updated_at = now()
WHERE is_registered
  AND updated_at < sqlc.arg(since)
  AND extension_number <> ALL (sqlc.arg(listed)::text[])
RETURNING extension_number;

-- name: OpenAgentStateLog :one
INSERT INTO agent_state_logs (agent_id, state, reason, entered_at)
VALUES ($1, $2, $3, $4)
RETURNING *;

-- name: CloseAgentStateLog :exec
UPDATE agent_state_logs
SET exited_at = $2
WHERE agent_id = $1 AND exited_at IS NULL;

-- The identity a phone is about to be given, locked: whoever binds or rebinds
-- it meanwhile waits rather than having their binding overwritten.
-- name: GetAgentByUserIDForUpdate :one
SELECT * FROM agents WHERE user_id = $1 FOR UPDATE;

-- Gives a phoneless identity its phone. Only a phoneless one: a binding that
-- appeared since the identity was read is not replaced.
-- name: GiveAgentPhone :execrows
UPDATE agents SET default_extension_id = $2
WHERE id = $1 AND default_extension_id IS NULL;

-- Every call-taking identity without a phone, the repair's work list. An
-- administrator's leftover identity is not one: they take no calls.
-- name: ListPhonelessCallTakers :many
SELECT u.id
FROM agents a
JOIN users u ON u.id = a.user_id
WHERE u.role IN ('AGENT', 'SUPERVISOR') AND a.default_extension_id IS NULL
ORDER BY u.username;
