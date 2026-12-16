/* SPDX-License-Identifier: Apache-2.0
   SPDX-FileCopyrightText: 2026 The TierPlan Authors */

-- name: CountLiveOwnerAPITokens :one
-- A live token is unrevoked and unexpired (AM-02): an expired token frees its slot.
SELECT COUNT(*) FROM api_tokens
WHERE owner_id = sqlc.arg(owner_id) AND revoked_at IS NULL
  AND (expires_at IS NULL OR expires_at > sqlc.arg(now));

-- name: LiveOwnerAPITokenNameTaken :one
-- The name compares exactly (case-sensitive), against the owner's live tokens only (D-16, AM-02).
SELECT EXISTS (
    SELECT 1 FROM api_tokens
    WHERE owner_id = sqlc.arg(owner_id) AND name = sqlc.arg(name) AND revoked_at IS NULL
      AND (expires_at IS NULL OR expires_at > sqlc.arg(now))
) AS taken;

-- name: ListOwnerAPITokens :many
-- The owner's unrevoked tokens, newest first; expired ones stay listed (TOK-03).
SELECT id, name, hint, mode, env_scope, created_at, expires_at, last_used_at, last_used_ip, prev_expires_at
FROM api_tokens
WHERE owner_id = ? AND revoked_at IS NULL
ORDER BY created_at DESC, id DESC;

-- name: GetOwnerAPIToken :one
-- One unrevoked token of one owner: another owner's token looks like an unknown one.
SELECT id, name FROM api_tokens
WHERE id = ? AND owner_id = ? AND revoked_at IS NULL;

-- name: RevokeAPIToken :execrows
UPDATE api_tokens SET revoked_at = ?, revoked_by = ?
WHERE id = ? AND revoked_at IS NULL;

-- name: ListUnrevokedAPITokensByOwner :many
SELECT id, name FROM api_tokens
WHERE owner_id = ? AND revoked_at IS NULL
ORDER BY created_at, id;

-- name: ListOwnerAPITokenEnvs :many
-- The environments of the owner's unrevoked listed tokens, with the name from the server (the owner
-- may no longer see the environment). A deleted environment's row is gone through the foreign key.
SELECT e.token_id, e.env_id, environments.name
FROM api_token_envs e
JOIN environments ON environments.id = e.env_id
JOIN api_tokens t ON t.id = e.token_id
WHERE t.owner_id = ? AND t.revoked_at IS NULL
ORDER BY e.token_id, environments.name, e.env_id;
