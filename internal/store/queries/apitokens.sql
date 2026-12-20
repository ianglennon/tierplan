/* SPDX-License-Identifier: Apache-2.0
   SPDX-FileCopyrightText: 2026 The TierPlan Authors */

-- name: GetAPITokenForAuth :one
-- One read per bearer request (D-07): the token by the hash of the presented value, which may be its current
-- secret or the previous secret of a rotation (D-09, both hashes are unique, so at most one row), with the
-- owner's standing, so no second query is needed to refuse a disabled or deleted owner. The caller compares
-- the presented hash against both columns in constant time to learn which one matched.
SELECT t.id, t.owner_id, t.hash, t.mode, t.env_scope, t.expires_at, t.revoked_at, t.prev_hash, t.prev_expires_at,
       u.username, u.disabled, u.deleted_at, u.kind
FROM api_tokens t
JOIN users u ON u.id = t.owner_id
WHERE t.hash = sqlc.arg(hash) OR t.prev_hash = sqlc.arg(hash);

-- name: GetAPITokenForRecheck :one
-- The same columns by the token's ID, for the write-free recheck of an open stream (D-10). The recheck finds
-- the row by ID and compares the hash the stream was opened with against hash and prev_hash, so a stream
-- opened with a retired secret ends (WR-01).
SELECT t.id, t.owner_id, t.hash, t.mode, t.env_scope, t.expires_at, t.revoked_at, t.prev_hash, t.prev_expires_at,
       u.username, u.disabled, u.deleted_at, u.kind
FROM api_tokens t
JOIN users u ON u.id = t.owner_id
WHERE t.id = ?;

-- name: InsertAPIToken :exec
-- Only the hash and the hint are stored, never the token (TOK-02). last_used_ip takes its default.
INSERT INTO api_tokens (id, owner_id, name, hash, hint, mode, env_scope, created_at, created_by, expires_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: ListAPITokenEnvIDs :many
-- The environments of a listed token (D-05), read in the same request that authenticates it, so a
-- deleted environment drops out at once. A listed token with no rows holds nothing (Phase 39 D-10).
SELECT env_id FROM api_token_envs WHERE token_id = ? ORDER BY env_id;

-- name: InsertAPITokenEnv :exec
-- One environment of a listed token; the primary key makes a repeated pair a constraint error.
INSERT INTO api_token_envs (token_id, env_id) VALUES (?, ?);
