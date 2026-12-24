/* SPDX-License-Identifier: Apache-2.0
   SPDX-FileCopyrightText: 2026 The TierPlan Authors */

-- name: GetReleaseCheckState :one
-- What the rounds so far have found. There is no row until a round has ended.
SELECT last_check_at, last_ok_at, last_error_code, offered_version, blocked_version, blocked_reason
FROM release_check_state
WHERE id = 1;

-- name: SaveReleaseCheck :exec
-- A round that did not fail: it replaces what was known.
INSERT INTO release_check_state (id, last_check_at, last_ok_at, last_error_code, offered_version, blocked_version, blocked_reason)
VALUES (1, sqlc.arg(checked_at), sqlc.arg(checked_at), '', sqlc.arg(offered_version), sqlc.arg(blocked_version), sqlc.arg(blocked_reason))
ON CONFLICT (id) DO UPDATE SET
  last_check_at = excluded.last_check_at, last_ok_at = excluded.last_ok_at, last_error_code = '',
  offered_version = excluded.offered_version, blocked_version = excluded.blocked_version, blocked_reason = excluded.blocked_reason;

-- name: SaveReleaseCheckFailure :exec
-- A round that failed: its time and why. The offer and the last success stay as they were (D-16).
INSERT INTO release_check_state (id, last_check_at, last_error_code)
VALUES (1, sqlc.arg(checked_at), sqlc.arg(code))
ON CONFLICT (id) DO UPDATE SET last_check_at = excluded.last_check_at, last_error_code = excluded.last_error_code;

-- name: SaveReleaseVersion :exec
-- What a round says of one version, with the digests it judged. The notes of the version are left as they are.
INSERT INTO release_versions (version, status, server_digest, agent_digest, ingress_digest, keepalived_digest, verified_at)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (version) DO UPDATE SET
  status = excluded.status, server_digest = excluded.server_digest, agent_digest = excluded.agent_digest,
  ingress_digest = excluded.ingress_digest, keepalived_digest = excluded.keepalived_digest, verified_at = excluded.verified_at;

-- name: RecordReleaseSeen :exec
-- A release that exists and that no round has judged. A row that is there keeps what it says.
INSERT INTO release_versions (version, status) VALUES (?, 'seen') ON CONFLICT (version) DO NOTHING;

-- name: SaveReleaseNotes :exec
-- The notes of a version there is a row of. What is said of the version and its digests are left as they are.
UPDATE release_versions SET notes = sqlc.arg(notes), notes_truncated = sqlc.arg(notes_truncated), notes_fetched_at = sqlc.arg(notes_fetched_at)
WHERE version = sqlc.arg(version);

-- name: ListReleaseVersions :many
-- Every version there is a row of, with its status. SQLite cannot order versions, so which of them are above a given one
-- is for the caller to say.
SELECT version, status FROM release_versions ORDER BY version;

-- name: GetReleaseVersion :one
SELECT version, status, server_digest, agent_digest, ingress_digest, keepalived_digest, verified_at,
  notes, notes_truncated, notes_fetched_at
FROM release_versions
WHERE version = ?;
