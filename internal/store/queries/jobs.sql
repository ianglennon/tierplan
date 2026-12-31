/* SPDX-License-Identifier: Apache-2.0
   SPDX-FileCopyrightText: 2026 The TierPlan Authors */

-- name: InsertJob :exec
-- A job as it starts. idem_scope and idem_key name the key of its start, null for a start without one.
INSERT INTO jobs (id, kind, env_id, owner, token_id, idem_scope, idem_key, state, created_at, finished_at, items, shortened)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: FinishJob :execrows
-- The end of a job. It is an update and never an insert: removing an environment takes its rows, and a job that
-- ends afterwards writes nothing. A row that has ended is not changed.
UPDATE jobs SET state = ?, finished_at = ?, items = ?, shortened = ?
WHERE id = ? AND finished_at IS NULL;

-- name: GetJob :one
SELECT id, kind, env_id, owner, token_id, state, created_at, finished_at, items, shortened
FROM jobs
WHERE id = ?;

-- name: LatestJobOfKind :one
-- The job of that kind that started last. The kinds asked for are started rarely, so a scan of the record is enough.
SELECT id, kind, env_id, owner, token_id, state, created_at, finished_at, items, shortened
FROM jobs
WHERE kind = ?
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- name: ListRunningJobs :many
-- The rows of the jobs that have not ended.
SELECT id, items, shortened
FROM jobs
WHERE finished_at IS NULL;

-- name: InsertRestoreDone :exec
-- The job of a restore after a good start on the restored database, which holds no row of it: a restore leaves the jobs
-- out. A row that is there means the database is the one from before, so it is left as it is (D-30). The job is nobody's.
INSERT INTO jobs (id, kind, env_id, owner, token_id, state, created_at, finished_at, items, shortened)
VALUES (?, ?, NULL, '', '', ?, ?, ?, ?, 0)
ON CONFLICT (id) DO NOTHING;

-- name: UpsertRestoreRolledBack :exec
-- The job of a restore that was rolled back. The database is the one from before, whose row reads running or interrupted:
-- it is overwritten, an ended row or not (D-30).
INSERT INTO jobs (id, kind, env_id, owner, token_id, state, created_at, finished_at, items, shortened)
VALUES (?, ?, NULL, '', '', ?, ?, ?, ?, 0)
ON CONFLICT (id) DO UPDATE SET
  state = excluded.state, finished_at = excluded.finished_at, items = excluded.items, shortened = excluded.shortened;

-- name: UpsertWrittenJob :exec
-- A job that is written into the record directly, never started in a hub. The end of the job of an update of TierPlan goes
-- into whichever database is live afterwards, where its row reads running or interrupted, or is not there (Phase 52, D-39);
-- an ended row is written over too, since the helper can have a second word. The job of a rollout is written over at each
-- change of the rollout, running again after interrupted (Phase 54). A row of another kind with the ID is left as it is.
INSERT INTO jobs (id, kind, env_id, owner, token_id, state, created_at, finished_at, items, shortened)
VALUES (?, ?, NULL, ?, '', ?, ?, ?, ?, 0)
ON CONFLICT (id) DO UPDATE SET
  state = excluded.state, finished_at = excluded.finished_at, items = excluded.items, shortened = excluded.shortened
WHERE jobs.kind = excluded.kind;

-- name: DeleteOldJobs :execrows
-- The jobs that ended before the cutoff. A running job is never removed.
DELETE FROM jobs
WHERE state <> 'running' AND finished_at < sqlc.arg(cutoff);

-- name: DeleteJobsOverCount :execrows
-- The ended jobs that are not among the newest keep of them, of those that ended before the cutoff: a younger one is
-- counted and never removed. Of two that ended at the same moment the one with the higher ID counts as the newer.
DELETE FROM jobs
WHERE jobs.state <> 'running' AND jobs.finished_at < sqlc.arg(cutoff)
  AND jobs.id NOT IN (
    SELECT newest.id FROM jobs AS newest
    WHERE newest.state <> 'running'
    ORDER BY newest.finished_at DESC, newest.id DESC
    LIMIT sqlc.arg(keep)
  );

-- name: DeleteExpiredIdempotencyKey :exec
-- One key whose lifetime is over, ahead of the purge, so that a new start may use it.
DELETE FROM idempotency_keys
WHERE scope = ? AND key_hash = ? AND created_at <= sqlc.arg(cutoff);

-- name: InsertIdempotencyKey :execrows
-- A key at its first use. No row is written when the key is there.
INSERT INTO idempotency_keys (scope, key_hash, fingerprint, created_at)
VALUES (?, ?, ?, ?)
ON CONFLICT (scope, key_hash) DO NOTHING;

-- name: GetIdempotencyKey :one
SELECT fingerprint, answer, created_at
FROM idempotency_keys
WHERE scope = ? AND key_hash = ?;

-- name: ForgetKeyOfOldJobs :exec
-- The jobs of an earlier use of a key, which a new use does not answer for.
UPDATE jobs SET idem_scope = NULL, idem_key = NULL
WHERE idem_scope = ? AND idem_key = ?;

-- name: ListJobsOfKey :many
-- The jobs started for a key, oldest first.
SELECT id, kind, env_id, owner, token_id, state, created_at, finished_at, items, shortened
FROM jobs
WHERE idem_scope = ? AND idem_key = ?
ORDER BY created_at, id;

-- name: SaveIdempotencyAnswer :exec
-- The first answer. One that is there is left as it is.
UPDATE idempotency_keys SET answer = ?
WHERE scope = ? AND key_hash = ? AND answer IS NULL;

-- name: DeleteExpiredIdempotencyKeys :execrows
DELETE FROM idempotency_keys
WHERE created_at < sqlc.arg(cutoff);
