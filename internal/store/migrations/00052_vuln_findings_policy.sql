-- SPDX-License-Identifier: AGPL-3.0-or-later
-- SPDX-FileCopyrightText: 2026 The TierPlan Authors
--
-- The findings policy of the scan service (Phase 33): the score thresholds that notify and that block, the
-- ignores a person records against a finding, the record of which findings the bell has raised, the
-- per-environment state of that bell, and the mutes of it.
--
-- Every instant is INTEGER unix nanoseconds, 0 meaning "not set", except vuln_ignores.expires_at, where
-- NULL means "never expires" (D-14). A score threshold is INTEGER tenths of a CVSS point, 1 to 100 (7.0 is
-- 70), validated in Go; the added columns carry no CHECK, as migrations 00039 to 00045 did not.
--
-- All four new tables travel in a backup (D-14, D-16c). The notification ledger in particular must: a
-- restore rebuilds scan results, and without the ledger it would raise every finding on them again.
--
-- vuln_scan_defaults and vuln_scan_env_policy gain two columns each (D-07):
--   notify_min           the lowest effective score that raises a bell entry. The defaults row holds 70;
--                        an environment's NULL follows the defaults row.
--   block_min            the lowest effective score that blocks a deploy or an update. The defaults row
--                        holds 90; an environment's NULL follows the defaults row.
-- A database upgraded from 00051 keeps its defaults row and reads 70 and 90 (D-06).
--
-- vuln_ignores: one ignore of a finding (D-14). There is no unique index: refusing an identical active
-- ignore is done in the write transaction, because an expired row is not active and an index cannot say so.
--   id                   the ignore's own ID.
--   vuln_id              the advisory ID (CVE-..., GHSA-...).
--   pkg                  the package the ignore is for; '' means any package.
--   repository           the image repository the ignore is for; '' means every image.
--   env_id               the environment it is for; NULL means every environment. An environment-scoped
--                        ignore goes with its environment.
--   category             not_affected, accepted_risk or mitigated.
--   reason               the person's own text.
--   expires_at           when the ignore ends; NULL means never.
--   created_by, created_at, updated_by, updated_at
--                        who made and last changed it, and when.
--   expiry_audited_at    when the audit entry for the ignore's expiry was written; 0 while it has not been.
--
-- vuln_notified: the ledger of findings the bell has raised (D-16), keyed by environment, repository,
-- advisory and package.
--   first_crossed_at     when the finding first crossed the notify threshold in this environment and image.
--   last_crossed_at      when a pass last saw it at or above the threshold.
--   baseline             1 when it was part of the quiet first baseline of the environment (D-16a), so it
--                        raised no entry of its own.
--   active               1 while the finding is still present and counts; 0 once it has gone.
--   score_tenths         its effective score when last seen, in tenths.
--   fixable              1 when a fixed version was known when last seen.
--
-- vuln_alert_env: one row per environment for the bell's baseline (D-16a). While baselined_at is 0 the
-- environment is still being baselined and raises no per-finding entry.
--   env_id               the environment, and the row goes with it.
--   created_at           when the row was made; 0 on an upgrade marker, which has no clock in SQL.
--   baselined_at         when the baseline closed; 0 while baselining.
--   scanning_off_since   when scanning was turned off for the environment; 0 while it is on.
--   upgrade              1 for a marker this migration wrote (see the INSERT below).
--   baseline_critical, baseline_high, baseline_medium, baseline_low, baseline_images
--                        the counts of the baseline summary entry.
--
-- vuln_alert_mutes: a repository whose findings a person has muted in one environment (D-16b); modelled on
-- restart_loop_mutes. It raises no bell entry, and goes with its environment.
--   env_id, repository  the primary key.
--   muted_by            the user's ID; muted_at when.
--
-- The closing INSERT is the upgrade marker (D-16a): an environment whose effective scan setting is on (its
-- own enabled, or the default's when that is NULL) and that has a scanned result of its own has had its
-- first passes under Phase 32; Phase 32 D-19 gives it no first pass at start. Its baseline is therefore
-- what counts when the reconciler first sees the whole environment, not the next scheduled pass. An
-- environment with scanning off, or on with no result of its own, gets no marker and is baselined by its
-- first pass as before. created_at stays 0, because there is no clock in SQL.

-- +goose Up
ALTER TABLE vuln_scan_defaults ADD COLUMN notify_min INTEGER NOT NULL DEFAULT 70;
ALTER TABLE vuln_scan_defaults ADD COLUMN block_min INTEGER NOT NULL DEFAULT 90;
ALTER TABLE vuln_scan_env_policy ADD COLUMN notify_min INTEGER;
ALTER TABLE vuln_scan_env_policy ADD COLUMN block_min INTEGER;

CREATE TABLE vuln_ignores (
    id                TEXT    PRIMARY KEY,
    vuln_id           TEXT    NOT NULL,
    pkg               TEXT    NOT NULL DEFAULT '',
    repository        TEXT    NOT NULL DEFAULT '',
    env_id            TEXT    REFERENCES environments (id) ON DELETE CASCADE,
    category          TEXT    NOT NULL CHECK (category IN ('not_affected', 'accepted_risk', 'mitigated')),
    reason            TEXT    NOT NULL DEFAULT '',
    expires_at        INTEGER,
    created_by        TEXT    NOT NULL DEFAULT '',
    created_at        INTEGER NOT NULL DEFAULT 0,
    updated_by        TEXT    NOT NULL DEFAULT '',
    updated_at        INTEGER NOT NULL DEFAULT 0,
    expiry_audited_at INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX vuln_ignores_env ON vuln_ignores (env_id);
CREATE INDEX vuln_ignores_vuln ON vuln_ignores (vuln_id);

CREATE TABLE vuln_notified (
    env_id           TEXT    NOT NULL REFERENCES environments (id) ON DELETE CASCADE,
    repository       TEXT    NOT NULL,
    vuln_id          TEXT    NOT NULL,
    pkg              TEXT    NOT NULL,
    first_crossed_at INTEGER NOT NULL DEFAULT 0,
    last_crossed_at  INTEGER NOT NULL DEFAULT 0,
    baseline         INTEGER NOT NULL DEFAULT 0,
    active           INTEGER NOT NULL DEFAULT 1,
    score_tenths     INTEGER NOT NULL DEFAULT 0,
    fixable          INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (env_id, repository, vuln_id, pkg)
);

CREATE INDEX vuln_notified_recent ON vuln_notified (last_crossed_at);

CREATE TABLE vuln_alert_env (
    env_id             TEXT    PRIMARY KEY REFERENCES environments (id) ON DELETE CASCADE,
    created_at         INTEGER NOT NULL DEFAULT 0,
    baselined_at       INTEGER NOT NULL DEFAULT 0,
    scanning_off_since INTEGER NOT NULL DEFAULT 0,
    upgrade            INTEGER NOT NULL DEFAULT 0,
    baseline_critical  INTEGER NOT NULL DEFAULT 0,
    baseline_high      INTEGER NOT NULL DEFAULT 0,
    baseline_medium    INTEGER NOT NULL DEFAULT 0,
    baseline_low       INTEGER NOT NULL DEFAULT 0,
    baseline_images    INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE vuln_alert_mutes (
    env_id     TEXT    NOT NULL REFERENCES environments (id) ON DELETE CASCADE,
    repository TEXT    NOT NULL,
    muted_by   TEXT    NOT NULL DEFAULT '',
    muted_at   INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (env_id, repository)
);

INSERT INTO vuln_alert_env (env_id, upgrade)
SELECT e.id, 1
FROM environments e
LEFT JOIN vuln_scan_env_policy p ON p.env_id = e.id
JOIN vuln_scan_defaults d ON d.id = 1
WHERE COALESCE(p.enabled, d.enabled) = 1
  AND EXISTS (SELECT 1 FROM vuln_results r WHERE r.source_env_id = e.id AND r.status = 'scanned');

-- +goose Down
DROP TABLE vuln_alert_mutes;
DROP TABLE vuln_alert_env;
DROP TABLE vuln_notified;
DROP TABLE vuln_ignores;
ALTER TABLE vuln_scan_env_policy DROP COLUMN block_min;
ALTER TABLE vuln_scan_env_policy DROP COLUMN notify_min;
ALTER TABLE vuln_scan_defaults DROP COLUMN block_min;
ALTER TABLE vuln_scan_defaults DROP COLUMN notify_min;
