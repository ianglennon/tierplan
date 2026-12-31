/* SPDX-License-Identifier: Apache-2.0
   SPDX-FileCopyrightText: 2026 The TierPlan Authors */

-- name: InsertRolloutRun :exec
INSERT INTO rollout_runs (id, update_id, job_id, actor_id, actor_name, from_version, to_version, state, open, superseded_by, created_at, started_at, halted_at, updated_at, ended_at, ended_by, dismissed_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: InsertRolloutComponent :exec
INSERT INTO rollout_components (id, run_id, ordinal, env_id, env_name, kind, node_id, node_name, state, reason, note, rollback, attempt, sent_at, rollback_sent_at, service_name, service_version, connected_before, serves_tierplan, from_version, from_image, from_digest, to_version, to_image, to_digest, scanner, started_at, ended_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: RolloutLatest :one
-- The run the gate answers by: the latest one that did not fail at the server stage (D-48). An open run is the latest by
-- construction, so it wins also when the clock stepped back between two updates.
SELECT * FROM rollout_runs WHERE state <> 'failed' ORDER BY open DESC, created_at DESC, id DESC LIMIT 1;

-- name: RolloutNewest :one
-- The run a page shows: the open one, else the one of any state that was closed last. That is not always the one that was
-- created last: a run that was opened again after a later one failed at the server stage (D-48) ends after that one.
SELECT * FROM rollout_runs ORDER BY open DESC, ended_at DESC, created_at DESC, id DESC LIMIT 1;

-- name: RolloutOpen :one
SELECT * FROM rollout_runs WHERE open = 1;

-- name: RolloutRun :one
SELECT * FROM rollout_runs WHERE id = ?;

-- name: RolloutByUpdate :one
SELECT * FROM rollout_runs WHERE update_id = ?;

-- name: RolloutSupersededBy :one
-- The run that the start of the run with this ID closed, so that a failure at the server stage can halt it again (D-48).
-- A start closes one run at most.
SELECT * FROM rollout_runs WHERE superseded_by = ? AND state = 'superseded';

-- name: RolloutComponents :many
SELECT * FROM rollout_components WHERE run_id = ? ORDER BY ordinal;

-- name: RolloutPartComponents :many
-- The rows of one part. An empty node_id takes every node.
SELECT * FROM rollout_components
WHERE run_id = sqlc.arg(run_id) AND env_id = sqlc.arg(env_id) AND kind = sqlc.arg(kind)
  AND (CAST(sqlc.arg(node_id) AS TEXT) = '' OR node_id = CAST(sqlc.arg(node_id) AS TEXT))
ORDER BY ordinal;

-- name: MoveRolloutRun :execrows
-- Moves a run from one state to another. It changes nothing when the run is not in from_state any more. A halt that
-- reopens a superseded run keeps the time of the first halt.
UPDATE rollout_runs SET
    state = sqlc.arg(state),
    open = CAST(sqlc.arg(open) AS INTEGER),
    updated_at = CAST(sqlc.arg(at) AS INTEGER),
    started_at = CASE WHEN CAST(sqlc.arg(state) AS TEXT) = 'running' AND started_at = 0 THEN CAST(sqlc.arg(at) AS INTEGER) ELSE started_at END,
    halted_at = CASE WHEN CAST(sqlc.arg(state) AS TEXT) = 'halted' AND (halted_at = 0 OR state = 'running') THEN CAST(sqlc.arg(at) AS INTEGER) ELSE halted_at END,
    ended_at = CASE WHEN CAST(sqlc.arg(open) AS INTEGER) = 0 THEN CAST(sqlc.arg(at) AS INTEGER) ELSE 0 END,
    ended_by = sqlc.arg(ended_by),
    superseded_by = sqlc.arg(superseded_by)
WHERE id = sqlc.arg(id) AND state = sqlc.arg(from_state);

-- name: DismissRolloutRun :execrows
-- Only a run that finished or was ended can be dismissed, and only once.
UPDATE rollout_runs SET dismissed_at = sqlc.arg(dismissed_at)
WHERE id = sqlc.arg(id) AND state IN ('done', 'ended') AND dismissed_at = 0;

-- name: MoveRolloutComponent :execrows
-- Moves a row from one state to another, or changes its note or reason in the same state. It changes nothing when the row
-- is not in from_state any more, or when its write was claimed or given back since it was read (claimed_at): what was
-- decided of a row that was not written does not hold for one that is. The claims are not written here: only the claims'
-- own statements write them. An empty rollback keeps the one the row has, and the first start stays. The attempt only
-- goes up.
UPDATE rollout_components SET
    state = sqlc.arg(state),
    reason = sqlc.arg(reason),
    note = sqlc.arg(note),
    rollback = CASE WHEN CAST(sqlc.arg(rollback) AS TEXT) = '' THEN rollback ELSE CAST(sqlc.arg(rollback) AS TEXT) END,
    attempt = CASE WHEN CAST(sqlc.arg(attempt) AS INTEGER) > attempt THEN CAST(sqlc.arg(attempt) AS INTEGER) ELSE attempt END,
    started_at = CASE WHEN started_at = 0 THEN CAST(sqlc.arg(started_at) AS INTEGER) ELSE started_at END,
    ended_at = sqlc.arg(ended_at)
WHERE id = sqlc.arg(id) AND state = sqlc.arg(from_state) AND sent_at = CAST(sqlc.arg(claimed_at) AS INTEGER);

-- name: RecordRolloutComponent :execrows
-- What is known of the host of a row: what it had, what it gets and what reported. The version index is kept once the
-- write is claimed, so that reading the host again cannot lose the index the write was made at.
UPDATE rollout_components SET
    node_name = sqlc.arg(node_name),
    service_name = sqlc.arg(service_name),
    service_version = CASE WHEN sent_at = 0 THEN CAST(sqlc.arg(service_version) AS INTEGER) ELSE service_version END,
    connected_before = sqlc.arg(connected_before),
    serves_tierplan = sqlc.arg(serves_tierplan),
    from_version = sqlc.arg(from_version),
    from_image = sqlc.arg(from_image),
    from_digest = sqlc.arg(from_digest),
    to_version = sqlc.arg(to_version),
    to_image = sqlc.arg(to_image),
    to_digest = sqlc.arg(to_digest),
    scanner = sqlc.arg(scanner)
WHERE id = sqlc.arg(id);

-- name: PlaceRolloutComponent :execrows
-- Names the node of a row that stood for its environment as a whole. It changes nothing once the row names one.
UPDATE rollout_components SET node_id = sqlc.arg(node_id) WHERE id = sqlc.arg(id) AND node_id = '';

-- name: RequeueRolloutPart :execrows
-- Try again: the failed rows of a part are queued for a new attempt, without claim, reason, way back and end.
UPDATE rollout_components SET
    state = 'queued', attempt = attempt + 1, reason = '', note = '', rollback = '',
    sent_at = 0, rollback_sent_at = 0, started_at = 0, ended_at = 0
WHERE run_id = sqlc.arg(run_id) AND env_id = sqlc.arg(env_id) AND kind = sqlc.arg(kind)
  AND (CAST(sqlc.arg(node_id) AS TEXT) = '' OR node_id = CAST(sqlc.arg(node_id) AS TEXT))
  AND state = 'failed';

-- name: ClaimRolloutWrite :execrows
-- The one write of an attempt (D-29): sent_at is set only where it is empty, and only while no row of the part has it for
-- this attempt, no row of the part has failed and the run still lets the part go on. A version index of 0 keeps the one
-- the row has.
UPDATE rollout_components SET
    sent_at = CAST(sqlc.arg(sent_at) AS INTEGER),
    service_version = CASE WHEN CAST(sqlc.arg(service_version) AS INTEGER) = 0 THEN service_version ELSE CAST(sqlc.arg(service_version) AS INTEGER) END
WHERE rollout_components.run_id = sqlc.arg(run_id) AND rollout_components.env_id = sqlc.arg(env_id) AND rollout_components.kind = sqlc.arg(kind)
  AND (CAST(sqlc.arg(node_id) AS TEXT) = '' OR rollout_components.node_id = CAST(sqlc.arg(node_id) AS TEXT))
  AND rollout_components.attempt = CAST(sqlc.arg(attempt) AS INTEGER) AND rollout_components.state IN ('updating', 'verifying') AND rollout_components.sent_at = 0
  AND NOT EXISTS (
    SELECT 1 FROM rollout_components AS o
    WHERE o.run_id = sqlc.arg(run_id) AND o.env_id = sqlc.arg(env_id) AND o.kind = sqlc.arg(kind)
      AND (CAST(sqlc.arg(node_id) AS TEXT) = '' OR o.node_id = CAST(sqlc.arg(node_id) AS TEXT))
      AND (o.state = 'failed' OR (o.attempt = CAST(sqlc.arg(attempt) AS INTEGER) AND o.sent_at <> 0)))
  AND EXISTS (SELECT 1 FROM rollout_runs AS r WHERE r.id = sqlc.arg(run_id) AND r.state IN ('running', 'halted'));

-- name: ConfirmRolloutWrite :execrows
-- Confirms the claim of a write that was not made, which is told by the version index it was claimed at, before it is made
-- under that claim: only while a row of the attempt is under way, none of the part has failed and the run lets the part go
-- on. sent_at moves on by a nanosecond, which is nothing to a time limit, so that a pass that read the row before does not
-- move it.
UPDATE rollout_components SET sent_at = sent_at + 1
WHERE rollout_components.run_id = sqlc.arg(run_id) AND rollout_components.env_id = sqlc.arg(env_id) AND rollout_components.kind = sqlc.arg(kind)
  AND (CAST(sqlc.arg(node_id) AS TEXT) = '' OR rollout_components.node_id = CAST(sqlc.arg(node_id) AS TEXT))
  AND rollout_components.attempt = CAST(sqlc.arg(attempt) AS INTEGER) AND rollout_components.state IN ('updating', 'verifying')
  AND rollout_components.sent_at <> 0 AND rollout_components.service_version = CAST(sqlc.arg(service_version) AS INTEGER)
  AND NOT EXISTS (
    SELECT 1 FROM rollout_components AS o
    WHERE o.run_id = sqlc.arg(run_id) AND o.env_id = sqlc.arg(env_id) AND o.kind = sqlc.arg(kind)
      AND (CAST(sqlc.arg(node_id) AS TEXT) = '' OR o.node_id = CAST(sqlc.arg(node_id) AS TEXT)) AND o.state = 'failed')
  AND EXISTS (SELECT 1 FROM rollout_runs AS r WHERE r.id = sqlc.arg(run_id) AND r.state IN ('running', 'halted'));

-- name: ReleaseRolloutWrite :execrows
-- Gives the claim of an attempt back, because the engine refused the write or it never happened.
UPDATE rollout_components SET sent_at = 0
WHERE run_id = sqlc.arg(run_id) AND env_id = sqlc.arg(env_id) AND kind = sqlc.arg(kind)
  AND (CAST(sqlc.arg(node_id) AS TEXT) = '' OR node_id = CAST(sqlc.arg(node_id) AS TEXT))
  AND attempt = CAST(sqlc.arg(attempt) AS INTEGER) AND sent_at <> 0;

-- name: ClaimRolloutPutBack :execrows
-- The one way back of a failure (D-29): rollback_sent_at is set only where it is empty, on the failed rows of a part that
-- have no answer yet, while the run is open past the server stage.
UPDATE rollout_components SET rollback_sent_at = CAST(sqlc.arg(rollback_sent_at) AS INTEGER)
WHERE rollout_components.run_id = sqlc.arg(run_id) AND rollout_components.env_id = sqlc.arg(env_id) AND rollout_components.kind = sqlc.arg(kind)
  AND (CAST(sqlc.arg(node_id) AS TEXT) = '' OR rollout_components.node_id = CAST(sqlc.arg(node_id) AS TEXT))
  AND rollout_components.state = 'failed' AND rollout_components.rollback = '' AND rollout_components.rollback_sent_at = 0
  AND NOT EXISTS (
    SELECT 1 FROM rollout_components AS o
    WHERE o.run_id = sqlc.arg(run_id) AND o.env_id = sqlc.arg(env_id) AND o.kind = sqlc.arg(kind)
      AND (CAST(sqlc.arg(node_id) AS TEXT) = '' OR o.node_id = CAST(sqlc.arg(node_id) AS TEXT))
      AND o.state = 'failed' AND o.rollback_sent_at <> 0)
  AND EXISTS (SELECT 1 FROM rollout_runs AS r WHERE r.id = sqlc.arg(run_id) AND r.state IN ('running', 'halted'));

-- name: ReleaseRolloutPutBack :execrows
-- Gives the claim of a way back back, because nothing was sent. An answered one stays.
UPDATE rollout_components SET rollback_sent_at = 0
WHERE run_id = sqlc.arg(run_id) AND env_id = sqlc.arg(env_id) AND kind = sqlc.arg(kind)
  AND (CAST(sqlc.arg(node_id) AS TEXT) = '' OR node_id = CAST(sqlc.arg(node_id) AS TEXT))
  AND state = 'failed' AND rollback = '' AND rollback_sent_at <> 0;

-- name: AnswerRolloutPutBack :execrows
-- What came of the way back of a part's failed rows. The first answer stands.
UPDATE rollout_components SET rollback = sqlc.arg(rollback)
WHERE run_id = sqlc.arg(run_id) AND env_id = sqlc.arg(env_id) AND kind = sqlc.arg(kind)
  AND (CAST(sqlc.arg(node_id) AS TEXT) = '' OR node_id = CAST(sqlc.arg(node_id) AS TEXT))
  AND state = 'failed' AND rollback = '';
