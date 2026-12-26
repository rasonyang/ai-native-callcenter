-- SPDX-License-Identifier: Apache-2.0

-- name: CreateUser :one
INSERT INTO users (id, username, password_hash, display_name, role, status, locale)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING *;

-- name: GetUserByID :one
SELECT * FROM users WHERE id = $1;

-- name: GetUserByUsername :one
SELECT * FROM users WHERE username = $1;

-- name: ListUsers :many
SELECT * FROM users ORDER BY username;

-- name: UpdateUserPassword :exec
UPDATE users SET password_hash = $2, updated_at = now() WHERE id = $1;

-- name: TouchUserLogin :exec
UPDATE users SET last_login_at = now() WHERE id = $1;

-- Everything the accounts screen shows in one read: the account, and the ACD
-- identity and phone it has when it has them. An account that never had a
-- call-taking role matches neither join: a user is not always an agent.

-- name: ListAccounts :many
SELECT u.*, a.id AS agent_id, a.callcenter_name, e.number AS extension_number
FROM users u
LEFT JOIN agents a ON a.user_id = u.id
LEFT JOIN extensions e ON e.id = a.default_extension_id
ORDER BY u.username;

-- name: GetAccount :one
SELECT u.*, a.id AS agent_id, a.callcenter_name, e.number AS extension_number
FROM users u
LEFT JOIN agents a ON a.user_id = u.id
LEFT JOIN extensions e ON e.id = a.default_extension_id
WHERE u.id = $1;

-- name: UpdateUser :one
UPDATE users
SET username = $2, display_name = $3, role = $4, status = $5, locale = $6,
    updated_at = now()
WHERE id = $1
RETURNING *;

-- Serialises the changes that take an active administrator away. Without it two
-- administrators who suspend each other each count the other one, and both
-- succeed. Transaction-scoped, so commit or rollback releases it.

-- name: LockAdminRemoval :exec
SELECT pg_advisory_xact_lock(sqlc.arg(lock_key)::bigint);

-- Guards the last way in. Read after LockAdminRemoval, in a statement of its
-- own: it then sees what the change that held the lock before has committed.

-- name: CountOtherActiveAdmins :one
SELECT count(*) FROM users
WHERE role = 'ADMIN' AND status = 'ACTIVE' AND id <> $1;

-- An account about to be edited or given a phone, locked for the transaction:
-- two edits of one account at once give it one phone, not two, and its role
-- and status are read as they stand rather than as they stood a moment ago.

-- name: LockUser :one
SELECT role, status FROM users WHERE id = $1 FOR UPDATE;
