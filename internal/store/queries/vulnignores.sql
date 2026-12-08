/* SPDX-License-Identifier: AGPL-3.0-or-later
   SPDX-FileCopyrightText: 2026 The TierPlan Authors */

-- name: InsertVulnIgnore :exec
-- One ignore (D-14). env_id NULL is every environment, expires_at NULL is never, and times are UTC unix
-- nanoseconds. There is no unique index: the store refuses an identical active ignore in its transaction.
INSERT INTO vuln_ignores (id, vuln_id, pkg, repository, env_id, category, reason, expires_at,
                          created_by, created_at, updated_by, updated_at, expiry_audited_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0);

-- name: GetVulnIgnore :one
SELECT id, vuln_id, pkg, repository, env_id, category, reason, expires_at,
       created_by, created_at, updated_by, updated_at, expiry_audited_at
FROM vuln_ignores WHERE id = ?;

-- name: FindActiveVulnIgnore :one
-- An active ignore with exactly this scope (NULL equals NULL for the environment), if there is one.
SELECT id, vuln_id, pkg, repository, env_id, category, reason, expires_at,
       created_by, created_at, updated_by, updated_at, expiry_audited_at
FROM vuln_ignores
WHERE vuln_id = ? AND pkg = ? AND repository = ? AND env_id IS ?
  AND (expires_at IS NULL OR expires_at > ?)
LIMIT 1;

-- name: ListActiveVulnIgnoresForEnv :many
-- The ignores that apply to one environment and are active at the given instant: its own and the
-- all-environment ones.
SELECT id, vuln_id, pkg, repository, env_id, category, reason, expires_at,
       created_by, created_at, updated_by, updated_at, expiry_audited_at
FROM vuln_ignores
WHERE (env_id = ? OR env_id IS NULL) AND (expires_at IS NULL OR expires_at > ?)
ORDER BY vuln_id, pkg, repository, env_id IS NULL, created_at, id;

-- name: ListVulnIgnoresForEnv :many
-- An environment's own ignores and the all-environment ones, active and expired.
SELECT id, vuln_id, pkg, repository, env_id, category, reason, expires_at,
       created_by, created_at, updated_by, updated_at, expiry_audited_at
FROM vuln_ignores
WHERE env_id = ? OR env_id IS NULL
ORDER BY vuln_id, pkg, repository, env_id IS NULL, created_at, id;

-- name: ListVulnIgnoresAllEnvironments :many
SELECT id, vuln_id, pkg, repository, env_id, category, reason, expires_at,
       created_by, created_at, updated_by, updated_at, expiry_audited_at
FROM vuln_ignores
WHERE env_id IS NULL
ORDER BY vuln_id, pkg, repository, created_at, id;

-- name: UpdateVulnIgnore :execrows
-- Changes the reason, category and expiry only (D-15); the scope never changes. The caller passes the
-- audit mark it wants kept: 0 when the expiry changed.
UPDATE vuln_ignores
SET reason = ?, category = ?, expires_at = ?, updated_by = ?, updated_at = ?, expiry_audited_at = ?
WHERE id = ?;

-- name: DeleteVulnIgnore :execrows
DELETE FROM vuln_ignores WHERE id = ?;

-- name: ListExpiredUnauditedVulnIgnores :many
SELECT id, vuln_id, pkg, repository, env_id, category, reason, expires_at,
       created_by, created_at, updated_by, updated_at, expiry_audited_at
FROM vuln_ignores
WHERE expires_at IS NOT NULL AND expires_at <= ? AND expiry_audited_at = 0
ORDER BY expires_at, id;

-- name: MarkVulnIgnoreExpiryAudited :execrows
UPDATE vuln_ignores SET expiry_audited_at = ? WHERE id = ?;

-- name: PruneExpiredVulnIgnores :execrows
DELETE FROM vuln_ignores WHERE expires_at IS NOT NULL AND expires_at <= ?;
