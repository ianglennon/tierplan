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
-- The owner's unrevoked tokens, newest first; expired ones stay listed (TOK-03). With revoked_by_others
-- set to 1 it also returns the tokens somebody other than the owner revoked (D-10, AM-01): a row whose
-- revoked_by is set and differs from owner_id, with the revoker's username (empty when no user matches).
-- Those follow the unrevoked ones, latest revocation first; a token the owner revoked, or a revoked row
-- with no revoked_by, is never returned. With 0 it returns the unrevoked rows only.
SELECT t.id, t.name, t.hint, t.mode, t.env_scope, t.created_at, t.expires_at, t.last_used_at, t.last_used_ip, t.prev_expires_at,
       t.revoked_at, CAST(COALESCE(u.username, '') AS TEXT) AS revoked_by_name
FROM api_tokens t
LEFT JOIN users u ON u.id = t.revoked_by
WHERE t.owner_id = sqlc.arg(owner_id)
  AND (t.revoked_at IS NULL
       OR (CAST(sqlc.arg(revoked_by_others) AS INTEGER) = 1 AND t.revoked_by IS NOT NULL AND t.revoked_by <> t.owner_id))
ORDER BY t.revoked_at IS NOT NULL, COALESCE(t.revoked_at, t.created_at) DESC, t.id DESC;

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
-- The environments of the owner's listed tokens, with the name from the server (the owner may no longer
-- see the environment). A deleted environment's row is gone through the foreign key. The rows are the
-- tokens ListOwnerAPITokens returns for the same revoked_by_others: unrevoked ones, and with 1 the ones
-- somebody other than the owner revoked.
SELECT e.token_id, e.env_id, environments.name
FROM api_token_envs e
JOIN environments ON environments.id = e.env_id
JOIN api_tokens t ON t.id = e.token_id
WHERE t.owner_id = sqlc.arg(owner_id)
  AND (t.revoked_at IS NULL
       OR (CAST(sqlc.arg(revoked_by_others) AS INTEGER) = 1 AND t.revoked_by IS NOT NULL AND t.revoked_by <> t.owner_id))
ORDER BY e.token_id, environments.name, e.env_id;
