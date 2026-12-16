/* SPDX-License-Identifier: Apache-2.0
   SPDX-FileCopyrightText: 2026 The TierPlan Authors */

-- name: GetOwnerAPITokenForRotate :one
-- One unrevoked token of one owner with what a rotation reads: another owner's token looks like an unknown one.
SELECT id, name, hash, hint, mode, env_scope, expires_at FROM api_tokens
WHERE id = sqlc.arg(id) AND owner_id = sqlc.arg(owner_id) AND revoked_at IS NULL;

-- name: RotateAPIToken :execrows
-- Replaces the secret in place (D-09). It never touches name, mode, env_scope or api_token_envs (T-41-33).
UPDATE api_tokens
SET hash = sqlc.arg(hash), hint = sqlc.arg(hint),
    prev_hash = sqlc.arg(prev_hash), prev_hint = sqlc.arg(prev_hint), prev_expires_at = sqlc.arg(prev_expires_at),
    expires_at = sqlc.arg(expires_at)
WHERE id = sqlc.arg(id) AND owner_id = sqlc.arg(owner_id) AND revoked_at IS NULL;

-- name: LiveOwnerAPITokenNameTakenExcept :one
-- LiveOwnerAPITokenNameTaken without one token: an expired token being revived must not collide with itself (Pitfall 5).
SELECT EXISTS (
    SELECT 1 FROM api_tokens
    WHERE owner_id = sqlc.arg(owner_id) AND name = sqlc.arg(name) AND revoked_at IS NULL
      AND (expires_at IS NULL OR expires_at > sqlc.arg(now))
      AND id <> sqlc.arg(except_id)
) AS taken;
