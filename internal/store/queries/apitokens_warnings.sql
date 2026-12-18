/* SPDX-License-Identifier: Apache-2.0
   SPDX-FileCopyrightText: 2026 The TierPlan Authors */

-- name: ListExpiringAPITokens :many
-- The unrevoked tokens whose expiry lies after lower_bound and at or before upper_bound, both read from the
-- clock by the caller, whose owner is neither disabled nor deleted (D-17). It returns the caller's own tokens
-- and, when include_service is 1, those of every owner of kind service; another person's token is never
-- selected (D-18). The bounds are no tighter than the stage rule, which decides each row. Nothing is written
-- and nothing is remembered (D-13). The columns are named, never t.*, so no hash can reach the Go type.
SELECT t.id, t.name, t.created_at, t.expires_at, t.owner_id, o.username AS owner_name, o.kind AS owner_kind
FROM api_tokens t
JOIN users o ON o.id = t.owner_id
WHERE t.revoked_at IS NULL
  AND t.expires_at IS NOT NULL
  AND t.expires_at > sqlc.arg(lower_bound)
  AND t.expires_at <= sqlc.arg(upper_bound)
  AND o.disabled = 0
  AND o.deleted_at IS NULL
  AND (t.owner_id = sqlc.arg(caller_id)
       OR (CAST(sqlc.arg(include_service) AS INTEGER) = 1 AND o.kind = 'service'))
ORDER BY t.expires_at, t.id;
