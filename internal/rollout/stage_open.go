// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"cmp"
	"context"
	"database/sql"
	"slices"
	"time"
)

// When a stage opens, its list is made again from fresh facts, by the rules the list before the start was made with
// (D-10, D-29): what came back is updated, what is new is added and what is gone is skipped as removed. It is done once
// for each stage in a process, before the first of the stage's parts is opened, and not again once one has been.
//
// Rows keep their ordinals and new ones are added behind the last. The order of work goes by the environments' names and
// not by the ordinals (partsOf), so a new node or environment is worked on at its place.

// The stages that have rows: the proxies and keepalived, and then the agents (stageOf).
const firstStage, lastStage = 2, 3

// stageStarted says that a part of stage, or of a later one, has been opened.
func stageStarted(rows []Row, stage int) bool {
	return slices.ContainsFunc(rows, func(r Row) bool {
		worked := r.State == StateUpdating || r.State == StateVerifying || r.State == StateDone || r.State == StateFailed
		return stageOf(r.Kind) >= stage && (worked || !r.StartedAt.IsZero())
	})
}

// stageDue is the stage whose list has to be made now, before its first part is opened, and 0 for none. opened is the
// last one this process has made it for.
func stageDue(run Run, rows []Row, opened int) int {
	if run.State != RunRunning || slices.ContainsFunc(rows, func(r Row) bool { return r.State == StateFailed }) {
		return 0
	}
	for stage := max(firstStage, opened+1); stage <= lastStage; stage++ {
		if stageStarted(rows, stage) {
			continue
		}
		earlier := slices.ContainsFunc(rows, func(r Row) bool {
			s := stageOf(r.Kind)
			return s != 0 && s < stage && (r.State == StateQueued || r.State == StateUpdating || r.State == StateVerifying)
		})
		if earlier {
			return 0
		}
		return stage
	}
	return 0
}

// openStages makes the list for every stage that is about to be opened, and returns the rows as they are then. wait says
// that it is too early to open the next one, and more that a stage is still to be opened, so that the run is not done.
func (c *Coordinator) openStages(ctx context.Context, run Run, rows []Row) (_ []Row, more, wait bool, _ error) {
	if c.planner == nil {
		return rows, false, false, nil
	}
	if c.openedRun != run.ID {
		c.openedRun, c.openedStage = run.ID, 0
	}
	for stage := stageDue(run, rows, c.openedStage); stage != 0; stage = stageDue(run, rows, c.openedStage) {
		wait, err := c.openStage(ctx, run, rows, stage)
		if err != nil || wait {
			return rows, false, wait, err
		}
		c.openedStage = stage
		if rows, err = c.store.Rows(ctx, nil, run.ID); err != nil {
			return nil, false, false, err
		}
	}
	return rows, c.openedStage < lastStage && !stageStarted(rows, lastStage), false, nil
}

// openStage makes the list again for one stage and writes what changed, in one transaction. It reports true, and writes
// nothing, when it is too early to tell: the process started less than SettleAfterStart ago and something that was there
// before is not back, or someone would be called away (D-29).
func (c *Coordinator) openStage(ctx context.Context, run Run, rows []Row, stage int) (bool, error) {
	reads, err := c.planner.read(ctx, run.ToVersion, 0)
	if err != nil {
		return false, err
	}
	now := c.clock.Now()
	list := listAgain(rows, reads, stage)
	if list.awaits && now.Sub(c.born) < SettleAfterStart {
		return true, nil
	}
	return false, c.writeList(ctx, run, list, now)
}

// relisted is what the list made again changes of a stage.
type relisted struct {
	// placed are the rows that stood for no node in particular and name one now.
	placed, added []Row
	changed       []rowChange
	// awaits says that a host that was connected is not, or that one would be skipped as away.
	awaits bool
}

// partName names the rows of one kind in one environment.
type partName struct {
	envID string
	kind  Kind
}

// listAgain compares the rows of stage with what was read. Rows that were updated are left as they are, and so is every
// row of a part that was skipped after a failure, which gets no new ones either (D-16).
func listAgain(rows []Row, reads []reading, stage int) relisted {
	envs := map[string]reading{}
	fresh := map[hostKey]Row{}
	var found []Row
	for _, r := range reads {
		envs[r.env.ID] = r
		for _, row := range r.rows {
			fresh[keyOf(row)] = row
			found = append(found, row)
		}
	}
	found = inOrder(found)

	listed, closed := map[partName]bool{}, map[partName]bool{}
	taken := map[hostKey]bool{}
	var last int64
	for _, r := range rows {
		p := partName{r.EnvID, r.Kind}
		listed[p] = true
		closed[p] = closed[p] || r.Reason == ReasonAfterFailure
		taken[keyOf(r)] = true
		last = max(last, r.Ordinal)
	}

	var out relisted
	for _, was := range rows {
		open := was.State == StateQueued || was.State == StateSkipped || was.State == StateManual
		if stageOf(was.Kind) != stage || !open || closed[partName{was.EnvID, was.Kind}] {
			continue
		}
		is := was
		host, ok := fresh[keyOf(was)]
		if !ok && was.NodeID == "" {
			// It stood for the whole environment. Now that the hosts answer, it names the first that has no row.
			i := slices.IndexFunc(found, func(f Row) bool {
				return f.EnvID == was.EnvID && f.Kind == was.Kind && !taken[keyOf(f)]
			})
			if i >= 0 {
				host, ok = found[i], true
				is.NodeID, taken[keyOf(host)] = host.NodeID, true
				out.placed = append(out.placed, is)
			}
		}
		whole, unread := fresh[hostKey{was.EnvID, was.Kind, ""}]
		switch {
		case ok:
			is.State, is.Reason = host.State, host.Reason
			learn(&is, host)
		case unread && was.NodeID != "":
			is.State, is.Reason = whole.State, whole.Reason
		case envs[was.EnvID].away[was.NodeID]:
			is.State, is.Reason = StateSkipped, ReasonOffline
		default:
			is.State, is.Reason = StateSkipped, ReasonRemoved
		}
		moved := is.State != was.State || is.Reason != was.Reason
		if moved {
			is.Note = ""
		}
		out.awaits = out.awaits || (was.ConnectedBefore && !host.ConnectedBefore) || (moved && calledAway(is))
		same := is
		same.State, same.Reason, same.Note = was.State, was.Reason, was.Note
		if recorded := same != was; moved || recorded {
			out.changed = append(out.changed, rowChange{from: was.State, row: is, moved: moved, recorded: recorded})
		}
	}

	for _, f := range found {
		p := partName{f.EnvID, f.Kind}
		switch {
		case stageOf(f.Kind) != stage || closed[p] || taken[keyOf(f)]:
		case listed[p] && f.NodeID == "": // the rows of the part were judged by it above
		case !listed[p] && len(envs[f.EnvID].behind) == 0: // an environment with nothing to update has no rows
		default:
			last++
			f.Ordinal = last
			out.awaits = out.awaits || calledAway(f)
			out.added = append(out.added, f)
		}
	}
	return out
}

// calledAway says that a row is skipped because its host is not there.
func calledAway(r Row) bool {
	return r.State == StateSkipped && (r.Reason == ReasonOffline || r.Reason == ReasonUnreachable)
}

// learn puts onto a row what is known of its host now. What it ran before the update stays as it was first recorded.
func learn(row *Row, host Row) {
	row.NodeName = cmp.Or(host.NodeName, row.NodeName)
	row.ServiceName = cmp.Or(host.ServiceName, row.ServiceName)
	row.ConnectedBefore = row.ConnectedBefore || host.ConnectedBefore
	row.ServesTierPlan = host.ServesTierPlan
	row.FromVersion = cmp.Or(row.FromVersion, host.FromVersion)
	row.ToImage = cmp.Or(host.ToImage, row.ToImage)
}

// writeList writes what the list made again changed, in one transaction.
func (c *Coordinator) writeList(ctx context.Context, run Run, list relisted, now time.Time) error {
	return c.store.InTx(ctx, func(tx *sql.Tx) error {
		if err := c.unmoved(ctx, tx, run); err != nil {
			return err
		}
		for _, r := range list.placed {
			placed, err := c.store.PlaceRow(ctx, tx, r.ID, r.NodeID)
			if err != nil {
				return err
			}
			if !placed {
				return ErrMovedOn
			}
		}
		for _, ch := range list.changed {
			if err := c.writeRow(ctx, tx, ch, now); err != nil {
				return err
			}
		}
		for _, r := range list.added {
			id, err := newID()
			if err != nil {
				return err
			}
			r.ID, r.RunID = id, run.ID
			if r.State != StateQueued {
				r.EndedAt = now
			}
			if err := c.store.InsertRow(ctx, tx, r); err != nil {
				return err
			}
		}
		return c.store.viewJob(ctx, tx, run.ID)
	})
}
