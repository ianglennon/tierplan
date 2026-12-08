/* SPDX-License-Identifier: AGPL-3.0-or-later
   SPDX-FileCopyrightText: 2026 The TierPlan Authors */

-- name: ListVulnNotified :many
-- The whole ledger of one environment (D-16), active and inactive.
SELECT env_id, repository, vuln_id, pkg, first_crossed_at, last_crossed_at, baseline, active, score_tenths, fixable
FROM vuln_notified
WHERE env_id = ?
ORDER BY repository, vuln_id, pkg;

-- name: ListRecentVulnNotified :many
-- The identities the bell may raise, across environments: active, not part of a quiet baseline, and crossed at or after
-- the given instant (UTC unix nanoseconds).
SELECT env_id, repository, vuln_id, pkg, first_crossed_at, last_crossed_at, baseline, active, score_tenths, fixable
FROM vuln_notified
WHERE active = 1 AND baseline = 0 AND last_crossed_at >= ?
ORDER BY env_id, repository, vuln_id, pkg;

-- name: ListVulnAlertMarkers :many
SELECT env_id, created_at, baselined_at, scanning_off_since, upgrade,
       baseline_critical, baseline_high, baseline_medium, baseline_low, baseline_images
FROM vuln_alert_env
ORDER BY env_id;

-- name: ListVulnAlertMutes :many
-- Every muted repository of every environment.
SELECT env_id, repository FROM vuln_alert_mutes ORDER BY env_id, repository;

-- name: ReactivateVulnNotified :exec
-- An identity that counts again: the crossing is new, so last_crossed_at moves, and first_crossed_at stays.
UPDATE vuln_notified
SET active = 1, last_crossed_at = ?, baseline = ?, score_tenths = ?, fixable = ?
WHERE env_id = ? AND repository = ? AND vuln_id = ? AND pkg = ?;

-- name: RefreshVulnNotified :exec
-- An identity that stays active: only its score and fixability follow the latest result, never its crossing time.
UPDATE vuln_notified
SET score_tenths = ?, fixable = ?
WHERE env_id = ? AND repository = ? AND vuln_id = ? AND pkg = ?;

-- name: DeactivateVulnNotified :exec
UPDATE vuln_notified
SET active = 0
WHERE env_id = ? AND repository = ? AND vuln_id = ? AND pkg = ?;

-- name: InsertVulnAlertMarker :exec
-- The marker of an environment whose scanning has just been seen on (D-16a). A second call keeps the first, and the
-- upgrade column is never written here: only migration 00052 sets it.
INSERT INTO vuln_alert_env (env_id, created_at)
VALUES (?, ?)
ON CONFLICT (env_id) DO NOTHING;

-- name: GetVulnAlertMarker :one
SELECT env_id, created_at, baselined_at, scanning_off_since, upgrade,
       baseline_critical, baseline_high, baseline_medium, baseline_low, baseline_images
FROM vuln_alert_env WHERE env_id = ?;

-- name: ClearVulnAlertScanningOff :exec
UPDATE vuln_alert_env SET scanning_off_since = 0 WHERE env_id = ?;

-- name: SetVulnAlertScanningOff :exec
-- Only when it is not set yet, so the time is when scanning was first seen off.
UPDATE vuln_alert_env SET scanning_off_since = ? WHERE env_id = ? AND scanning_off_since = 0;

-- name: CloseVulnAlertBaseline :execrows
-- The baseline closes once: a second call matches nothing.
UPDATE vuln_alert_env
SET baselined_at = ?, baseline_critical = ?, baseline_high = ?, baseline_medium = ?, baseline_low = ?, baseline_images = ?
WHERE env_id = ? AND baselined_at = 0;

-- name: DeleteVulnNotifiedForEnv :exec
DELETE FROM vuln_notified WHERE env_id = ?;

-- name: DeleteVulnAlertMarker :exec
DELETE FROM vuln_alert_env WHERE env_id = ?;

-- name: InsertVulnAlertMute :execrows
-- A second mute of the same repository keeps the first (who muted it and when), and reports 0 rows.
INSERT INTO vuln_alert_mutes (env_id, repository, muted_by, muted_at)
VALUES (?, ?, ?, ?)
ON CONFLICT (env_id, repository) DO NOTHING;

-- name: DeleteVulnAlertMute :execrows
DELETE FROM vuln_alert_mutes WHERE env_id = ? AND repository = ?;

-- name: ListVulnAlertMutesForEnv :many
SELECT env_id, repository, muted_by, muted_at FROM vuln_alert_mutes WHERE env_id = ? ORDER BY repository;
