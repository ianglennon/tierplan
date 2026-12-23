-- SPDX-License-Identifier: Apache-2.0
-- SPDX-FileCopyrightText: 2026 The TierPlan Authors
--
-- The record of jobs, and the idempotency keys of the starts that made them (Phase 49, JOB-01, JOB-03).
--
-- jobs holds one row for each job of the shared hub: written when the job starts and updated once, when it ends
-- (D-01). It holds what GET /api/jobs/{jobId} may show, plus the owner and the token that started the job, which
-- decide who may read it. A job's free-form data and its output lines are never written (D-02). items is JSON.
-- env_id is null for a job of no environment, token_id is empty for a job no token started, idem_scope and
-- idem_key are null for a start that sent no key, and finished_at is null while the job runs.
--
-- idempotency_keys holds, for each key a start was made with, who sent it (scope), the keyed hash of the key, the
-- fingerprint of the request and the first answer, which is null until there is one. Neither a key nor a request
-- is stored as it was sent.
--
-- Both tables are left out of backups: they describe what this instance was doing and hold nothing a restored one
-- needs. Times are UTC unix nanoseconds.

-- +goose Up
CREATE TABLE jobs (
    id          TEXT PRIMARY KEY,
    kind        TEXT NOT NULL,
    env_id      TEXT REFERENCES environments (id) ON DELETE CASCADE,
    owner       TEXT NOT NULL,
    token_id    TEXT NOT NULL,
    idem_scope  TEXT,
    idem_key    TEXT,
    state       TEXT NOT NULL,
    created_at  INTEGER NOT NULL,
    finished_at INTEGER,
    shortened   INTEGER NOT NULL DEFAULT 0,
    items       TEXT NOT NULL
);
CREATE INDEX jobs_finished ON jobs (finished_at);
CREATE INDEX jobs_idem ON jobs (idem_scope, idem_key);

CREATE TABLE idempotency_keys (
    scope       TEXT NOT NULL,
    key_hash    TEXT NOT NULL,
    fingerprint TEXT NOT NULL,
    answer      TEXT,
    created_at  INTEGER NOT NULL,
    PRIMARY KEY (scope, key_hash)
);

-- +goose Down
-- The runner never runs a Down section (D-84: store.Migrate refuses a downgrade); this follows the convention.
DROP TABLE idempotency_keys;
DROP TABLE jobs;
