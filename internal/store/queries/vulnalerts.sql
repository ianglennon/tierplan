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
