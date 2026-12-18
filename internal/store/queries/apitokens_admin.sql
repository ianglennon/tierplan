/* SPDX-License-Identifier: Apache-2.0
   SPDX-FileCopyrightText: 2026 The TierPlan Authors */

-- name: GetAPITokenForAdminRevoke :one
-- One unrevoked token by ID, whoever owns it, with the kind of its owner (D-09). The owner's state is not
-- checked: an admin revokes the token of a disabled account too.
SELECT t.id, t.name, t.owner_id, u.kind AS owner_kind
FROM api_tokens t
JOIN users u ON u.id = t.owner_id
WHERE t.id = ? AND t.revoked_at IS NULL;

-- name: ListAdminAPITokens :many
-- Every token on the server, whoever owns it, newest first and by ID descending among tokens made at the same
-- instant (D-06, D-08). The columns are named, never t.*, so no hash or previous hint can reach the Go type (D-07).
-- The owner's username, kind, disabled flag and whether it is deleted come from users; the revoker's username
-- from a second join on revoked_by (empty when no user matches).
-- status: empty means every token not revoked; active, expired, revoked and all are the others, all against the
-- one now value. A token is expired once its expiry is at or before now; a revoked one is never active or expired.
-- kind: empty means both kinds of owner. q is the search text, trimmed and lower-cased (ASCII) by the caller, and
-- empty means off; it is found inside the token name or the owner's username by instr, a plain substring test
-- with no wildcard characters. has_cursor, cur_created and cur_id are the position after the last row of the
-- previous page, in the expanded form because the order is created_at then id, both descending. Every value is
-- a bound parameter.
SELECT t.id, t.name, t.hint, t.mode, t.env_scope, t.created_at, t.expires_at, t.last_used_at, t.last_used_ip,
       t.revoked_at, t.owner_id, o.username AS owner_name, o.kind AS owner_kind,
       CAST(o.disabled AS INTEGER) AS owner_disabled,
       CAST(o.deleted_at IS NOT NULL AS INTEGER) AS owner_deleted,
       CAST(COALESCE(r.username, '') AS TEXT) AS revoked_by_name
FROM api_tokens t
JOIN users o ON o.id = t.owner_id
LEFT JOIN users r ON r.id = t.revoked_by
WHERE (CASE CAST(sqlc.arg(status) AS TEXT)
         WHEN 'all' THEN 1
         WHEN 'revoked' THEN t.revoked_at IS NOT NULL
         WHEN 'active' THEN t.revoked_at IS NULL AND (t.expires_at IS NULL OR t.expires_at > sqlc.arg(now))
         WHEN 'expired' THEN t.revoked_at IS NULL AND t.expires_at IS NOT NULL AND t.expires_at <= sqlc.arg(now)
         ELSE t.revoked_at IS NULL
       END)
  AND (CAST(sqlc.arg(kind) AS TEXT) = '' OR o.kind = sqlc.arg(kind))
  AND (CAST(sqlc.arg(q) AS TEXT) = ''
       OR instr(lower(t.name), sqlc.arg(q)) > 0
       OR instr(lower(o.username), sqlc.arg(q)) > 0)
  AND (CAST(sqlc.arg(has_cursor) AS INTEGER) = 0
       OR t.created_at < sqlc.arg(cur_created)
       OR (t.created_at = sqlc.arg(cur_created) AND t.id < sqlc.arg(cur_id)))
ORDER BY t.created_at DESC, t.id DESC
LIMIT sqlc.arg(lim);

-- name: ListAPITokenEnvsOf :many
-- The environments of the listed tokens among token_ids, a JSON array of token IDs read through json_each (the
-- form ListAuditPage uses for its arrays), with the name from the server.
SELECT e.token_id, e.env_id, environments.name
FROM api_token_envs e
JOIN environments ON environments.id = e.env_id
WHERE e.token_id IN (SELECT value FROM json_each(CAST(sqlc.arg(token_ids) AS TEXT)))
ORDER BY e.token_id, environments.name, e.env_id;

-- name: PurgeDeadAPITokens :execrows
-- Removes every token that has been dead since cutoff or longer (D-11, AM-07): revoked at or before it, or
-- expired at or before it, whichever came first, whether or not anyone revoked it. The environments of the token
-- go with it through the cascade. The two arms are joined by OR and each tests its own column for NULL, so a NULL in
-- one never hides the other, and a token that is neither revoked nor expired, or that never expires, matches neither.
DELETE FROM api_tokens
WHERE (revoked_at IS NOT NULL AND revoked_at <= CAST(sqlc.arg(cutoff) AS INTEGER))
   OR (expires_at IS NOT NULL AND expires_at <= CAST(sqlc.arg(cutoff) AS INTEGER));
