/* SPDX-License-Identifier: Apache-2.0
   SPDX-FileCopyrightText: 2026 The TierPlan Authors */

-- name: InsertJob :exec
-- A job as it starts.
INSERT INTO jobs (id, kind, env_id, owner, token_id, state, created_at, finished_at, items, shortened)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: FinishJob :execrows
-- The end of a job. It is an update and never an insert: removing an environment takes its rows, and a job that
-- ends afterwards writes nothing. A row that has ended is not changed.
UPDATE jobs SET state = ?, finished_at = ?, items = ?, shortened = ?
WHERE id = ? AND finished_at IS NULL;

-- name: GetJob :one
SELECT id, kind, env_id, owner, token_id, state, created_at, finished_at, items, shortened
FROM jobs
WHERE id = ?;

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

-- name: DeleteExpiredIdempotencyKeys :execrows
DELETE FROM idempotency_keys
WHERE created_at < sqlc.arg(cutoff);
