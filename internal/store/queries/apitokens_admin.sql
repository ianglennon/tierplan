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
SELECT t.id, t.name, t.hint, t.mode, t.env_scope, t.created_at, t.expires_at, t.last_used_at, t.last_used_ip,
       t.revoked_at, t.owner_id, o.username AS owner_name, o.kind AS owner_kind,
       CAST(o.disabled AS INTEGER) AS owner_disabled,
       CAST(o.deleted_at IS NOT NULL AS INTEGER) AS owner_deleted,
       CAST(COALESCE(r.username, '') AS TEXT) AS revoked_by_name
FROM api_tokens t
JOIN users o ON o.id = t.owner_id
LEFT JOIN users r ON r.id = t.revoked_by
ORDER BY t.created_at DESC, t.id DESC
LIMIT sqlc.arg(lim);

-- name: ListAPITokenEnvsOf :many
-- The environments of the listed tokens among token_ids, a JSON array of token IDs (not sqlc.slice: see
-- ListAuditPage), with the name from the server.
SELECT e.token_id, e.env_id, environments.name
FROM api_token_envs e
JOIN environments ON environments.id = e.env_id
WHERE e.token_id IN (SELECT value FROM json_each(CAST(sqlc.arg(token_ids) AS TEXT)))
ORDER BY e.token_id, environments.name, e.env_id;
