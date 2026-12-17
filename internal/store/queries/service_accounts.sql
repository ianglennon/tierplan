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
