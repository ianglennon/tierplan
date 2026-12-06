/* SPDX-License-Identifier: AGPL-3.0-or-later
   SPDX-FileCopyrightText: 2026 The TierPlan Authors */

-- name: GetVulnDBState :one
SELECT * FROM vuln_db_state WHERE schema = ?;

-- name: ListVulnDBStates :many
SELECT * FROM vuln_db_state ORDER BY schema;

-- name: EnsureVulnDBState :exec
-- A schema in use gets an unfilled row. An existing row is left exactly as it is.
INSERT INTO vuln_db_state (schema, updated_at) VALUES (?, ?) ON CONFLICT (schema) DO NOTHING;

-- name: RecordVulnDBCheck :execrows
-- An upstream check that found nothing new: when it ran, where it looked and the manifest digest it saw.
-- It is a good check, so it clears the last error and the failure count: they describe the checks since the
-- last good one. Never writes the promoted columns. Matches 0 rows for a schema with no row.
UPDATE vuln_db_state SET last_check_at = ?, upstream_ref = ?, manifest_digest = ?,
    last_error_code = '', last_error_detail = '', consecutive_failures = 0, updated_at = ?
WHERE schema = ?;

-- name: RecordVulnDBFailure :execrows
-- A failed check or promotion: the code, its detail and one more consecutive failure. Never writes digest,
-- size, sha256, unpacked_size, built_at or fetched_at, so the DB in use stays what it was.
UPDATE vuln_db_state SET last_check_at = ?, last_error_code = ?, last_error_detail = ?,
    consecutive_failures = consecutive_failures + 1, upstream_ref = ?, updated_at = ?
WHERE schema = ?;

-- name: RecordVulnDBPromotion :execrows
-- A blob passed every check and is now the one in use. The digest it replaces moves to prev_digest first
-- (SQLite reads the old value on the right-hand side), the error and the failure count are cleared and the
-- refusals recorded against the old digest are forgotten. Never writes last_reported_at.
UPDATE vuln_db_state SET prev_digest = digest, digest = ?, size = ?, sha256 = ?, unpacked_size = ?,
    built_at = ?, fetched_at = ?, last_check_at = ?, upstream_ref = ?, manifest_digest = ?,
    last_error_code = '', last_error_detail = '', consecutive_failures = 0,
    refusal_code = '', refusal_count = 0, updated_at = ?
WHERE schema = ?;

-- name: RecordVulnDBRefusal :exec
-- An agent refused the blob with this digest. Counted only while that digest is still the promoted one, so
-- a late refusal of an older blob changes nothing. Never writes the promoted columns.
UPDATE vuln_db_state SET refusal_code = ?, refusal_count = refusal_count + 1, updated_at = ?
WHERE schema = ? AND digest = ?;

-- name: NoteVulnDBSchemaReported :exec
-- A scanner pin or an agent hello named this schema. Creates the row when it is missing. Never writes
-- anything but last_reported_at and updated_at.
INSERT INTO vuln_db_state (schema, last_reported_at, updated_at) VALUES (?, ?, ?)
ON CONFLICT (schema) DO UPDATE SET last_reported_at = excluded.last_reported_at, updated_at = excluded.updated_at;

-- name: DeleteVulnDBState :exec
DELETE FROM vuln_db_state WHERE schema = ?;
