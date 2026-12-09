-- SPDX-License-Identifier: AGPL-3.0-or-later
-- SPDX-FileCopyrightText: 2026 The TierPlan Authors
--
-- The two switches of the scan-before-switch gate (Phase 35): whether an environment blocks a deploy or an update
-- that has a finding at the block threshold, and whether a person with the permission may deploy it anyway with a
-- reason.
--
-- vuln_scan_defaults and vuln_scan_env_policy gain two columns each (D-01):
--   block_enabled        1 when a finding at or above block_min refuses the deploy or update. The defaults row
--                        holds 0, so no environment blocks until a person turns blocking on (D-26); an
--                        environment's NULL follows the defaults row. An environment whose scanning is off
--                        never blocks, whatever this says, and the stored value is kept (D-02).
--   override_allowed     1 when a person may deploy a refused image anyway with a reason. The defaults row
--                        holds 1; an environment's NULL follows the defaults row.
-- A database upgraded from 00052 keeps its rows and reads blocking off and overrides allowed on every
-- environment: the defaults row takes the column defaults and every environment row reads NULL.
--
-- Both tables are already included in a backup, so the new columns travel in one and come back on a restore.
-- Like the thresholds, the added columns carry no CHECK.

-- +goose Up
ALTER TABLE vuln_scan_defaults ADD COLUMN block_enabled INTEGER NOT NULL DEFAULT 0;
ALTER TABLE vuln_scan_defaults ADD COLUMN override_allowed INTEGER NOT NULL DEFAULT 1;
ALTER TABLE vuln_scan_env_policy ADD COLUMN block_enabled INTEGER;
ALTER TABLE vuln_scan_env_policy ADD COLUMN override_allowed INTEGER;

-- +goose Down
ALTER TABLE vuln_scan_env_policy DROP COLUMN override_allowed;
ALTER TABLE vuln_scan_env_policy DROP COLUMN block_enabled;
ALTER TABLE vuln_scan_defaults DROP COLUMN override_allowed;
ALTER TABLE vuln_scan_defaults DROP COLUMN block_enabled;
