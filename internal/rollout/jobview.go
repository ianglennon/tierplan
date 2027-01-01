// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"context"
	"database/sql"
	"strings"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/jobstore"
)

// The job of a rollout is a view of the run's two tables, which are the truth (D-26). It is written over in the transaction
// of each change of the run or of its rows, and nothing reads it to decide anything. A run without a job's ID has none.

// viewJob writes the job that shows the run, as the run and its rows stand in tx.
func (s *Store) viewJob(ctx context.Context, tx *sql.Tx, runID string) error {
	run, found, err := s.RunByID(ctx, tx, runID)
	if err != nil || !found || run.JobID == "" {
		return err
	}
	rows, err := s.Rows(ctx, tx, run.ID)
	if err != nil {
		return err
	}
	return s.jobs.WriteRollout(ctx, tx, jobOf(run, rows))
}

// jobOf is the job of a run: running while the run is open, also while it is halted and waits for a person, and else how it
// closed. It has one item for each part, in the order of the work.
func jobOf(run Run, rows []Row) jobstore.RolloutJob {
	job := jobstore.RolloutJob{ID: run.JobID, StartedAt: run.CreatedAt, State: jobs.JobRunning}
	if run.ActorID != "" {
		job.Owner = "user:" + run.ActorID // as the job of the server's update names its owner
	}
	switch run.State {
	case RunDone:
		job.State = jobs.JobDone
	case RunEnded, RunSuperseded:
		job.State = jobs.JobCancelled
	case RunFailed:
		job.State = jobs.JobFailed
	}
	if !run.State.Open() {
		job.FinishedAt = run.EndedAt
		if job.FinishedAt.IsZero() {
			job.FinishedAt = run.UpdatedAt
		}
	}
	for _, p := range partsOf(run, rows, nil) {
		job.Items = append(job.Items, itemOf(run, p))
	}
	return job
}

// kindLabels are what a part is called in the label of its item.
var kindLabels = map[Kind]string{KindProxy: "Proxy", KindKeepalived: "Keepalived", KindAgent: "Agent"}

// itemOf is the item of a part: the worst of what its rows say. A part that a closed run did not finish is cancelled, or
// skipped where the server's own update failed and nothing was started.
func itemOf(run Run, p part) jobstore.RolloutItem {
	label := kindLabels[p.Key.Kind]
	if label == "" {
		label = string(p.Key.Kind) // a kind of a newer version
	}
	it := jobstore.RolloutItem{
		ID:    strings.TrimSuffix(strings.Join([]string{p.Key.EnvID, string(p.Key.Kind), p.Key.NodeID}, "/"), "/"),
		Label: label + ": " + p.Rows[0].EnvName, State: jobs.ItemDone,
	}
	open := run.State.Open()
	switch {
	case p.failed():
		it.State, it.Code = jobs.ItemFailed, string(p.failure())
	case p.underWay() && open:
		it.State = jobs.ItemRunning
	case p.has(StateQueued) && open:
		it.State = jobs.ItemWaiting
	case p.underWay() || p.has(StateQueued):
		it.State = jobs.ItemCancelled
		if run.State == RunFailed {
			it.State = jobs.ItemSkipped
		}
	case p.has(StateSkipped) || p.has(StateManual):
		it.State = jobs.ItemSkipped
		for _, r := range p.Rows {
			if r.State == StateSkipped || r.State == StateManual {
				it.Code = string(r.Reason)
				break
			}
		}
	}
	return it
}
