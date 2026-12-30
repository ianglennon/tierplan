-- SPDX-License-Identifier: Apache-2.0
-- SPDX-FileCopyrightText: 2026 The TierPlan Authors
--
-- A rollout: one update of everything TierPlan runs (Phase 54, FLEET-01, FLEET-02; D-26, D-47).
--
-- rollout_runs holds one row per rollout. update_id and job_id are the server update's and the job's. state is one of
-- server, running, halted (the three that are open), done, ended (by an admin), failed (at the server stage) and
-- superseded; open is 1 for the first three and 0 else, and at most one row has open = 1. superseded_by is the run whose
-- start closed this one, or empty.
--
-- rollout_components holds one row for each node of each kind in each environment, shown and worked in the order of
-- ordinal. env_id has no foreign key, so that a removed environment stays readable. node_id is the swarm's node ID for a
-- proxy or keepalived, and the agent's ID for an agent and for the proxy of a standalone host. sent_at is when the write
-- of this attempt was claimed and rollback_sent_at when its way back was, 0 for not claimed (D-29). service_version is
-- the swarm's version index the write was made at. attempt counts how often the row was tried again.
--
-- The columns are codes, names, versions, image references and times, and never a spec, an environment value, a secret,
-- a token or text from a log or an engine (D-33). The words of state, kind, reason, note and rollback are a contract
-- between neighbouring versions (D-47): the older server writes them and the newer one reads them.
--
-- Times are UTC unix nanoseconds, 0 for never.
--
-- Both tables are left out of backups, and a restore clears them (D-30).

-- +goose Up
CREATE TABLE rollout_runs (
    id            TEXT    PRIMARY KEY,
    update_id     TEXT    NOT NULL UNIQUE,
    job_id        TEXT    NOT NULL DEFAULT '',
    actor_id      TEXT    NOT NULL DEFAULT '',
    actor_name    TEXT    NOT NULL DEFAULT '',
    from_version  TEXT    NOT NULL,
    to_version    TEXT    NOT NULL,
    state         TEXT    NOT NULL CHECK (state IN ('server', 'running', 'halted', 'done', 'ended', 'failed', 'superseded')),
    open          INTEGER NOT NULL CHECK (open = (state IN ('server', 'running', 'halted'))),
    superseded_by TEXT    NOT NULL DEFAULT '',
    created_at    INTEGER NOT NULL,
    started_at    INTEGER NOT NULL DEFAULT 0,
    halted_at     INTEGER NOT NULL DEFAULT 0,
    updated_at    INTEGER NOT NULL,
    ended_at      INTEGER NOT NULL DEFAULT 0,
    ended_by      TEXT    NOT NULL DEFAULT '',
    dismissed_at  INTEGER NOT NULL DEFAULT 0
);

-- One rollout can be open per install (D-26).
CREATE UNIQUE INDEX rollout_runs_open ON rollout_runs (open) WHERE open = 1;

CREATE TABLE rollout_components (
    id               TEXT    PRIMARY KEY,
    run_id           TEXT    NOT NULL REFERENCES rollout_runs (id) ON DELETE CASCADE,
    ordinal          INTEGER NOT NULL,
    env_id           TEXT    NOT NULL,
    env_name         TEXT    NOT NULL DEFAULT '',
    kind             TEXT    NOT NULL CHECK (kind IN ('proxy', 'keepalived', 'agent')),
    node_id          TEXT    NOT NULL DEFAULT '',
    node_name        TEXT    NOT NULL DEFAULT '',
    state            TEXT    NOT NULL CHECK (state IN ('queued', 'updating', 'verifying', 'done', 'failed', 'skipped', 'manual')),
    reason           TEXT    NOT NULL DEFAULT '',
    note             TEXT    NOT NULL DEFAULT '',
    rollback         TEXT    NOT NULL DEFAULT '',
    attempt          INTEGER NOT NULL DEFAULT 0,
    sent_at          INTEGER NOT NULL DEFAULT 0,
    rollback_sent_at INTEGER NOT NULL DEFAULT 0,
    service_name     TEXT    NOT NULL DEFAULT '',
    service_version  INTEGER NOT NULL DEFAULT 0,
    connected_before INTEGER NOT NULL DEFAULT 0,
    serves_tierplan  INTEGER NOT NULL DEFAULT 0,
    from_version     TEXT    NOT NULL DEFAULT '',
    from_image       TEXT    NOT NULL DEFAULT '',
    from_digest      TEXT    NOT NULL DEFAULT '',
    to_version       TEXT    NOT NULL DEFAULT '',
    to_image         TEXT    NOT NULL DEFAULT '',
    to_digest        TEXT    NOT NULL DEFAULT '',
    scanner          TEXT    NOT NULL DEFAULT '',
    started_at       INTEGER NOT NULL DEFAULT 0,
    ended_at         INTEGER NOT NULL DEFAULT 0,
    UNIQUE (run_id, ordinal)
);

-- The gate reads the rows of one part: an environment and a kind.
CREATE INDEX rollout_components_part ON rollout_components (run_id, env_id, kind);

-- +goose Down
-- The runner never runs a Down section (D-84: store.Migrate refuses a downgrade); this follows the convention.
DROP TABLE rollout_components;
DROP TABLE rollout_runs;
