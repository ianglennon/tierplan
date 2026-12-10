/* SPDX-License-Identifier: AGPL-3.0-or-later
   SPDX-FileCopyrightText: 2026 The TierPlan Authors */

-- name: GetVulnScanDefaults :one
-- The instance defaults of the scan service: the one row the migration seeds.
SELECT enabled, schedule, schedule_preset, memory_bytes, nano_cpus, max_image_bytes, budget_seconds,
       env_cap, global_cap, rematch_concurrency, version, updated_by, updated_at, notify_min, block_min,
       block_enabled, override_allowed
FROM vuln_scan_defaults WHERE id = 1;

-- name: SetVulnScanDefaults :execrows
-- Saves the instance defaults only when the version is the one the caller read; zero rows means it was
-- not. The row is seeded by the migration, so there is always one.
UPDATE vuln_scan_defaults
SET enabled = ?, schedule = ?, schedule_preset = ?, memory_bytes = ?, nano_cpus = ?, max_image_bytes = ?,
    budget_seconds = ?, env_cap = ?, global_cap = ?, rematch_concurrency = ?, notify_min = ?, block_min = ?,
    block_enabled = ?, override_allowed = ?,
    version = version + 1, updated_by = ?, updated_at = ?
WHERE id = 1 AND version = ?;

-- name: GetVulnScanEnvPolicy :one
-- One environment's overrides; no row means it follows every default.
SELECT env_id, enabled, schedule, schedule_preset, share_results, memory_bytes, nano_cpus, max_image_bytes,
       budget_seconds, version, updated_by, updated_at, notify_min, block_min, block_enabled, override_allowed
FROM vuln_scan_env_policy WHERE env_id = ?;

-- name: ListVulnScanEnvPolicies :many
SELECT env_id, enabled, schedule, schedule_preset, share_results, memory_bytes, nano_cpus, max_image_bytes,
       budget_seconds, version, updated_by, updated_at, notify_min, block_min, block_enabled, override_allowed
FROM vuln_scan_env_policy ORDER BY env_id;

-- name: InsertVulnScanEnvPolicy :execrows
-- Saves an environment's first overrides (NULL for every field it follows) at version 1. An existing row
-- means the caller read a stale version 0, so nothing is written and zero rows is answered.
INSERT INTO vuln_scan_env_policy (env_id, enabled, schedule, schedule_preset, share_results, memory_bytes,
    nano_cpus, max_image_bytes, budget_seconds, notify_min, block_min, block_enabled, override_allowed, version, updated_by, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?)
ON CONFLICT (env_id) DO NOTHING;

-- name: UpdateVulnScanEnvPolicy :execrows
-- Saves an environment's overrides only when the stored version is the one the caller read; zero rows
-- means the save was made from a stale read.
UPDATE vuln_scan_env_policy
SET enabled = ?, schedule = ?, schedule_preset = ?, share_results = ?, memory_bytes = ?, nano_cpus = ?,
    max_image_bytes = ?, budget_seconds = ?, notify_min = ?, block_min = ?, block_enabled = ?, override_allowed = ?, version = version + 1, updated_by = ?, updated_at = ?
WHERE env_id = ? AND version = ?;

-- name: GetVulnResult :one
SELECT * FROM vuln_results WHERE digest = ? AND platform = ? AND scope = ?;

-- name: GetVulnResultByID :one
SELECT * FROM vuln_results WHERE id = ?;

-- name: UpsertVulnResult :one
-- Writes the latest full scan or re-match of a key in a scope. A row that exists keeps its id and
-- first_seen_at; everything else is replaced, and the backoff and the stale-DB mark are cleared because a
-- result was just produced. A full scan also clears the revoked mark and takes the new source. A re-match keeps
-- the source and the revoked mark: it re-matches the inventory the source produced, so it neither launders that
-- inventory's origin onto the rematching agent nor ends a revocation (D-03, D-11.3); only a full scan does.
-- last_rematch_at moves only for a re-match.
INSERT INTO vuln_results (digest, platform, scope, manifest_digest, status, via, source_env_id, source_agent_id,
    source_node_id, scanner_name, scanner_version, scanner_digest, db_schema, db_built_at, scanned_at,
    os_family, os_name, os_eosl, analysable, count_critical, count_high, count_medium, count_low,
    count_unknown, source_revoked, stale_db, last_attempt_at, last_error, attempts, next_attempt_at,
    backoff_scanner_version, backoff_limits, last_rematch_at, first_seen_at, last_seen_at)
VALUES (?, ?, ?, ?, 'scanned', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 0, ?, '', 0, 0,
    '', '', ?, ?, ?)
ON CONFLICT (digest, platform, scope) DO UPDATE SET
    manifest_digest = excluded.manifest_digest, status = 'scanned', via = excluded.via,
    source_env_id = CASE WHEN excluded.via = 'rematch' THEN vuln_results.source_env_id
                         ELSE excluded.source_env_id END,
    source_agent_id = CASE WHEN excluded.via = 'rematch' THEN vuln_results.source_agent_id
                           ELSE excluded.source_agent_id END,
    source_node_id = CASE WHEN excluded.via = 'rematch' THEN vuln_results.source_node_id
                          ELSE excluded.source_node_id END,
    scanner_name = excluded.scanner_name,
    scanner_version = excluded.scanner_version, scanner_digest = excluded.scanner_digest,
    db_schema = excluded.db_schema, db_built_at = excluded.db_built_at, scanned_at = excluded.scanned_at,
    os_family = excluded.os_family, os_name = excluded.os_name, os_eosl = excluded.os_eosl,
    analysable = excluded.analysable, count_critical = excluded.count_critical,
    count_high = excluded.count_high, count_medium = excluded.count_medium, count_low = excluded.count_low,
    count_unknown = excluded.count_unknown,
    source_revoked = CASE WHEN excluded.via = 'rematch' THEN vuln_results.source_revoked ELSE 0 END,
    stale_db = 0,
    last_attempt_at = excluded.last_attempt_at, last_error = '', attempts = 0, next_attempt_at = 0,
    backoff_scanner_version = '', backoff_limits = '',
    last_rematch_at = CASE WHEN excluded.via = 'rematch' THEN excluded.last_rematch_at
                           ELSE vuln_results.last_rematch_at END,
    last_seen_at = excluded.last_seen_at
RETURNING id;

-- name: RecordVulnResultAttempt :exec
-- An attempt that produced no result (D-15). A key with no row gets a failed or unscannable header; a key
-- that has one keeps its findings, its source and its status when that is scanned, and only the backoff
-- columns change.
INSERT INTO vuln_results (digest, platform, scope, status, source_env_id, last_attempt_at, last_error, attempts,
    next_attempt_at, backoff_scanner_version, backoff_limits, first_seen_at, last_seen_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (digest, platform, scope) DO UPDATE SET
    status = CASE WHEN vuln_results.status = 'scanned' THEN 'scanned' ELSE excluded.status END,
    last_attempt_at = excluded.last_attempt_at, last_error = excluded.last_error, attempts = excluded.attempts,
    next_attempt_at = excluded.next_attempt_at, backoff_scanner_version = excluded.backoff_scanner_version,
    backoff_limits = excluded.backoff_limits;

-- name: DeleteVulnFindings :exec
DELETE FROM vuln_findings WHERE result_id = ?;

-- name: ListVulnFindings :many
-- In the order they were stored, which is the order of the report.
SELECT vuln_id, pkg, pkg_type, installed, fixed, status, severity, cvss, data_source
FROM vuln_findings WHERE result_id = ? ORDER BY rowid;

-- name: UpsertVulnInventory :exec
INSERT INTO vuln_inventories (result_id, gz, size, sha256, created_at) VALUES (?, ?, ?, ?, ?)
ON CONFLICT (result_id) DO UPDATE SET gz = excluded.gz, size = excluded.size, sha256 = excluded.sha256,
    created_at = excluded.created_at;

-- name: DeleteVulnInventory :exec
DELETE FROM vuln_inventories WHERE result_id = ?;

-- name: GetVulnInventory :one
SELECT result_id, gz, size, sha256, created_at FROM vuln_inventories WHERE result_id = ?;

-- name: HasVulnInventory :one
-- Whether a result has a stored inventory, without reading the blob (the re-match scheduler asks for each due result).
SELECT EXISTS(SELECT 1 FROM vuln_inventories WHERE result_id = ?);

-- name: UpsertVulnAlias :exec
-- What a holder's engine calls an image, resolved by one ingested report. learned_at is kept by a later write.
INSERT INTO vuln_aliases (scope, inspect_id, platform, store_kind, digest, learned_at, last_seen_at)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (scope, inspect_id, platform) DO UPDATE SET store_kind = excluded.store_kind,
    digest = excluded.digest, last_seen_at = excluded.last_seen_at;

-- name: GetVulnAlias :one
SELECT scope, inspect_id, platform, store_kind, digest, learned_at, last_seen_at
FROM vuln_aliases WHERE scope = ? AND inspect_id = ? AND platform = ?;

-- name: DeleteVulnAliasForDigest :exec
-- Forgets one alias, but only while it still names the digest the caller found wrong: a report that contradicted
-- it, so the holder is planned from its hint again and the next export teaches the right key.
DELETE FROM vuln_aliases WHERE scope = ? AND inspect_id = ? AND platform = ? AND digest = ?;

-- name: UpsertVulnFailure :exec
-- The backoff of a holder whose key is not known yet, keyed by what its engine names the image.
INSERT INTO vuln_failures (scope, inspect_id, platform, env_id, last_attempt_at, last_error, attempts,
    next_attempt_at, scanner_version, limits, last_seen_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (scope, inspect_id, platform) DO UPDATE SET env_id = excluded.env_id,
    last_attempt_at = excluded.last_attempt_at, last_error = excluded.last_error,
    attempts = excluded.attempts, next_attempt_at = excluded.next_attempt_at,
    scanner_version = excluded.scanner_version, limits = excluded.limits,
    last_seen_at = excluded.last_seen_at;

-- name: GetVulnFailure :one
SELECT scope, inspect_id, platform, env_id, last_attempt_at, last_error, attempts, next_attempt_at,
       scanner_version, limits, last_seen_at
FROM vuln_failures WHERE scope = ? AND inspect_id = ? AND platform = ?;

-- name: DeleteVulnFailure :exec
DELETE FROM vuln_failures WHERE scope = ? AND inspect_id = ? AND platform = ?;

-- name: MarkVulnResultsSourceRevoked :many
-- Every result one agent produced is marked (D-03) and named, so the caller can queue those keys again on
-- another holder. A header with no source agent (a failed attempt) is never matched.
UPDATE vuln_results SET source_revoked = 1
WHERE source_agent_id = ? AND source_agent_id <> ''
RETURNING digest, platform, scope;

-- name: MarkVulnResultsOfRevokedAgents :many
-- The backstop of the revoke hook (D-03): marks every result whose source agent is revoked and is not marked yet,
-- and names it, so a revoke whose marking failed or was cut short by a restart is made good later. A result that
-- is marked already is not returned, so running it again queues and audits nothing twice.
UPDATE vuln_results SET source_revoked = 1
WHERE source_revoked = 0 AND source_agent_id <> ''
  AND source_agent_id IN (SELECT id FROM agents WHERE status = 'revoked')
RETURNING digest, platform, scope, source_agent_id, source_env_id;

-- name: TouchVulnResultSeen :exec
UPDATE vuln_results SET last_seen_at = ? WHERE digest = ? AND platform = ? AND scope = ?;

-- name: TouchVulnAliasSeen :exec
UPDATE vuln_aliases SET last_seen_at = ? WHERE scope = ? AND inspect_id = ? AND platform = ?;

-- name: TouchVulnFailureSeen :exec
UPDATE vuln_failures SET last_seen_at = ? WHERE scope = ? AND inspect_id = ? AND platform = ?;

-- name: ListVulnResultsDueRematch :many
-- Scanned results matched against a DB built before the given build and not re-matched since the given
-- instant, ordered by source environment then digest so the caller can spread them by environment (D-10). A
-- result whose source was revoked is not listed: it is due a full scan, never a re-match (D-11.3).
SELECT * FROM vuln_results
WHERE db_built_at < ? AND last_rematch_at < ? AND status = 'scanned' AND source_revoked = 0
ORDER BY source_env_id, digest, platform, scope
LIMIT ?;

-- name: SetVulnResultStaleDB :exec
UPDATE vuln_results SET stale_db = ? WHERE digest = ? AND platform = ? AND scope = ?;

-- name: SetVulnResultRematched :exec
-- A re-match was evaluated for this result without producing a newer one: only the pacing clock moves.
UPDATE vuln_results SET last_rematch_at = ? WHERE digest = ? AND platform = ? AND scope = ?;

-- name: CountVulnResultsFromEnv :one
-- Scanned results whose source is the environment, in any scope.
SELECT COUNT(*) FROM vuln_results WHERE source_env_id = ? AND status = 'scanned';

-- name: CountVulnFindingsUnseenBefore :one
SELECT COUNT(*) FROM vuln_findings
WHERE result_id IN (SELECT id FROM vuln_results WHERE last_seen_at < ?);

-- name: CountVulnInventoriesUnseenBefore :one
SELECT COUNT(*) FROM vuln_inventories
WHERE result_id IN (SELECT id FROM vuln_results WHERE last_seen_at < ?);

-- name: DeleteVulnResultsUnseenBefore :execrows
-- Deletes the findings and the inventory of each with it (ON DELETE CASCADE).
DELETE FROM vuln_results WHERE last_seen_at < ?;

-- name: DeleteVulnAliasesUnseenBefore :execrows
DELETE FROM vuln_aliases WHERE last_seen_at < ?;

-- name: DeleteVulnFailuresUnseenBefore :execrows
DELETE FROM vuln_failures WHERE last_seen_at < ?;
