/* SPDX-License-Identifier: Apache-2.0
   SPDX-FileCopyrightText: 2026 The TierPlan Authors */

-- name: GetAPITokenForAuth :one
-- One read per bearer request (D-07): the token by the hash of the presented value, with the owner's
-- standing, so no second query is needed to refuse a disabled or deleted owner.
SELECT t.id, t.owner_id, t.hash, t.mode, t.env_scope, t.expires_at, t.revoked_at,
       u.username, u.disabled, u.deleted_at
FROM api_tokens t
JOIN users u ON u.id = t.owner_id
WHERE t.hash = ?;

-- name: GetAPITokenForRecheck :one
-- The same columns by the token's ID, for the write-free recheck of an open stream (D-10).
SELECT t.id, t.owner_id, t.hash, t.mode, t.env_scope, t.expires_at, t.revoked_at,
       u.username, u.disabled, u.deleted_at
FROM api_tokens t
JOIN users u ON u.id = t.owner_id
WHERE t.id = ?;

-- name: InsertAPIToken :exec
-- Only the hash and the hint are stored, never the token (TOK-02). last_used_ip takes its default.
INSERT INTO api_tokens (id, owner_id, name, hash, hint, mode, env_scope, created_at, created_by, expires_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?);
