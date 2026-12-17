/* SPDX-License-Identifier: Apache-2.0
   SPDX-FileCopyrightText: 2026 The TierPlan Authors

   Queries of the service accounts of the access service (internal/access): a users row of kind 'service'
   (Phase 42, D-01 to D-03, AM-02). */

-- name: InsertServiceAccount :exec
-- A service account is a users row that cannot sign in: the empty hash never verifies, it is never an instance
-- admin, and the 00056 CHECK refuses both otherwise. created_by is the ID of the admin who made it (AM-02).
-- password_changed_at is the creation time, as for any user.
INSERT INTO users (id, username, password_hash, kind, description, created_by, created_at, updated_at, password_changed_at)
VALUES (?, ?, '', 'service', ?, ?, ?, ?, ?);

-- name: ListServiceAccounts :many
-- Every live service account for the admin's list (D-21), with how many teams it belongs to, how many live tokens
-- it holds (unrevoked and unexpired at sqlc.arg(now), the rule of CountLiveOwnerAPITokens) and who created it. The
-- creator is a LEFT JOIN: created_by has no foreign key, so a creator that is gone reads as NULL. The status is
-- worked out in Go so the precedence lives in one place.
SELECT u.id, u.username, u.description, u.disabled, u.created_at, u.created_by,
       (SELECT COUNT(*) FROM team_members m WHERE m.user_id = u.id) AS team_count,
       (SELECT COUNT(*) FROM api_tokens t
         WHERE t.owner_id = u.id AND t.revoked_at IS NULL
           AND (t.expires_at IS NULL OR t.expires_at > sqlc.arg(now))) AS live_tokens,
       c.username AS creator_username, c.deleted_at AS creator_deleted_at
FROM users u
LEFT JOIN users c ON c.id = u.created_by
WHERE u.kind = 'service' AND u.deleted_at IS NULL
ORDER BY u.username;

-- name: GetServiceAccountDetail :one
-- One service account for its page, with the same columns as the list and its version (updated_at). A tombstone is
-- returned too; the caller answers not found for it. A human's ID matches nothing.
SELECT u.id, u.username, u.description, u.disabled, u.created_at, u.updated_at, u.deleted_at, u.created_by,
       (SELECT COUNT(*) FROM team_members m WHERE m.user_id = u.id) AS team_count,
       (SELECT COUNT(*) FROM api_tokens t
         WHERE t.owner_id = u.id AND t.revoked_at IS NULL
           AND (t.expires_at IS NULL OR t.expires_at > sqlc.arg(now))) AS live_tokens,
       c.username AS creator_username, c.deleted_at AS creator_deleted_at
FROM users u
LEFT JOIN users c ON c.id = u.created_by
WHERE u.id = sqlc.arg(id) AND u.kind = 'service';

-- name: UpdateServiceAccountDescription :execrows
-- Saves the description only if the account is still at the version the caller read (updated_at), so two admins
-- never silently overwrite each other. Zero rows means the version moved or the account is gone.
UPDATE users SET description = ?, updated_at = ?
WHERE id = ? AND kind = 'service' AND updated_at = ? AND deleted_at IS NULL;
