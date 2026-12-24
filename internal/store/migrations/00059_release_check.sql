-- SPDX-License-Identifier: Apache-2.0
-- SPDX-FileCopyrightText: 2026 The TierPlan Authors
--
-- What the check for newer TierPlan releases found (Phase 50, REL-01, REL-03, REL-04).
--
-- release_check_state holds one row, id 1, which the first round that ends writes: when the last round ended
-- (last_check_at), when the last one that did not fail ended (last_ok_at), why the last one failed (last_error_code,
-- empty when it did not), the version on offer (offered_version, empty when there is none) and the highest newer
-- version that was looked at and not offered (blocked_version, blocked_reason). A failed round changes the first and
-- the third only, so the offer stays (D-16). What is offered is derived from offered_version against the running
-- version each time it is read.
--
-- release_versions holds one row for each release the check has judged: its status, the digests of its four image
-- indexes as they were when it was judged, when its signatures were last verified, and its release notes with whether
-- they were cut at the size cap and when they were read. Later phases read it: Phase 52 before it installs a release,
-- where it verifies again and does not rely on this row, and Phase 56 to find the newest patch of the running minor.
--
-- Versions have their v. Times are UTC unix nanoseconds, 0 for never.
--
-- Both tables are derived from the registry and left out of backups: a restored instance checks again, and must not
-- believe a signature check that another database claims (D-31).

-- +goose Up
CREATE TABLE release_check_state (
    id              INTEGER PRIMARY KEY CHECK (id = 1),
    last_check_at   INTEGER NOT NULL DEFAULT 0,
    last_ok_at      INTEGER NOT NULL DEFAULT 0,
    last_error_code TEXT    NOT NULL DEFAULT '' CHECK (last_error_code IN
        ('', 'registry_unreachable', 'registry_refused', 'rate_limited', 'unexpected_answer',
         'trust_root_unavailable', 'timed_out')),
    offered_version TEXT    NOT NULL DEFAULT '',
    blocked_version TEXT    NOT NULL DEFAULT '',
    blocked_reason  TEXT    NOT NULL DEFAULT '' CHECK (blocked_reason IN ('', 'incomplete', 'unverified'))
);

CREATE TABLE release_versions (
    version           TEXT    PRIMARY KEY,
    status            TEXT    NOT NULL CHECK (status IN ('seen', 'verified', 'incomplete', 'unverified')),
    server_digest     TEXT    NOT NULL DEFAULT '',
    agent_digest      TEXT    NOT NULL DEFAULT '',
    ingress_digest    TEXT    NOT NULL DEFAULT '',
    keepalived_digest TEXT    NOT NULL DEFAULT '',
    verified_at       INTEGER NOT NULL DEFAULT 0,
    notes             TEXT    NOT NULL DEFAULT '',
    notes_truncated   INTEGER NOT NULL DEFAULT 0,
    notes_fetched_at  INTEGER NOT NULL DEFAULT 0
);

-- +goose Down
-- The runner never runs a Down section (D-84: store.Migrate refuses a downgrade); this follows the convention.
DROP TABLE release_versions;
DROP TABLE release_check_state;
