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
