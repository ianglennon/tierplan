// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/ianglennon/tierplan/internal/audit"
)

// What an admin does with a rollout (D-15, D-49). A halted one goes on only by a person: Try again and Skip and continue
// decide one failed part, End closes the whole. Each is one transaction with its audit entry, takes IDs only, never an
// image, a version or a host, and checks in that transaction that its moment has not passed (T-54-38).

// ErrMovedOn is the one answer to what comes too late: the run is not halted any more, the row is not a failed one of it,
// or the run is not one to dismiss. Nothing was written. The coordinator ends a pass with it too, when a row or the run is
// no longer as it was read, and the next pass looks again.
var ErrMovedOn = errors.New("rollout: the run has moved on")

// By is who takes an action, and from where. The address and the user agent are for the audit entry only.
type By struct {
	Actor         audit.Actor
	IP, UserAgent string
}

// Retry queues the failed rows of a part for a new attempt. rowID names any of them and stands for the whole part. Rows of
// the part that are done stay done. The run goes on once no failed part is left undecided, and stays halted until then.
func (s *Store) Retry(ctx context.Context, runID, rowID string, by By) error {
	return s.decidePart(ctx, runID, rowID, by, audit.ActionRolloutRetried, func(tx *sql.Tx, k PartKey, _ []Row) error {
		_, err := s.RequeuePart(ctx, tx, k)
		return err
	})
}

// Skip records the failed rows of a part as skipped after a failure, with what they have and were to get, and lets the run
// go on once no failed part is left undecided. The part keeps its version until the next rollout or an update by hand
// (D-16). What becomes of keepalived after skipped proxies is the machine's rule.
func (s *Store) Skip(ctx context.Context, runID, rowID string, by By) error {
	return s.decidePart(ctx, runID, rowID, by, audit.ActionRolloutSkipped, func(tx *sql.Tx, _ PartKey, failed []Row) error {
		now := s.clock.Now()
		for _, r := range failed {
			move := RowMove{To: StateSkipped, Reason: ReasonAfterFailure, At: now, ClaimedAt: r.SentAt}
			moved, err := s.MoveRow(ctx, tx, r.ID, StateFailed, move)
			if err != nil {
				return err
			}
			if !moved {
				return ErrMovedOn
			}
		}
		return nil
	})
}

// decidePart is what Retry and Skip share: the halted run, the failed row that names the part, what is done with the
// part's failed rows, where the run goes and the entry, all in one transaction. A part is an environment and a kind with
// all its rows (D-49); a standalone environment has one host, so that holds for its agent too.
func (s *Store) decidePart(ctx context.Context, runID, rowID string, by By, action string,
	decide func(tx *sql.Tx, k PartKey, failed []Row) error,
) error {
	return s.act(ctx, func(tx *sql.Tx) error {
		run, err := s.halted(ctx, tx, runID)
		if err != nil {
			return err
		}
		rows, err := s.Rows(ctx, tx, run.ID)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(rows, func(r Row) bool { return r.ID == rowID && r.State == StateFailed })
		if i < 0 {
			return ErrMovedOn
		}
		k := PartKey{RunID: run.ID, EnvID: rows[i].EnvID, Kind: rows[i].Kind}
		var failed []Row
		others := false // a failed part beside this one, which nobody has decided about
		for _, r := range rows {
			switch {
			case r.State != StateFailed:
			case r.EnvID == k.EnvID && r.Kind == k.Kind:
				failed = append(failed, r)
			default:
				others = true
			}
		}
		if err := decide(tx, k, failed); err != nil {
			return err
		}
		// The rows changed, whether or not the run goes on with them.
		if others {
			err = s.viewJob(ctx, tx, run.ID)
		} else {
			err = s.move(ctx, tx, run, RunMove{To: RunRunning, At: s.clock.Now()})
		}
		if err != nil {
			return err
		}
		return s.writeEntry(ctx, tx, actionEntry(run, by, action, map[string]string{
			"environment_id": k.EnvID, "kind": string(k.Kind), "to": run.ToVersion, "update_id": run.UpdateID,
		}))
	})
}

// End closes a halted run under the name of the person. Its rows stay as they are, so that the page can say what was not
// updated, and the gate is open for every part from then on, also for one that was skipped after a failure (D-50).
func (s *Store) End(ctx context.Context, runID string, by By) error {
	return s.act(ctx, func(tx *sql.Tx) error {
		run, err := s.halted(ctx, tx, runID)
		if err != nil {
			return err
		}
		if err := s.move(ctx, tx, run, RunMove{To: RunEnded, At: s.clock.Now(), EndedBy: by.Actor.Name}); err != nil {
			return err
		}
		return s.writeEntry(ctx, tx, actionEntry(run, by, audit.ActionRolloutEnded, map[string]string{
			"from": run.FromVersion, "to": run.ToVersion, "update_id": run.UpdateID,
		}))
	})
}

// Dismiss takes the notice of a finished or ended run away, for every admin, and writes e with it: both or neither. runID
// must be the run that a page shows, so that an older page never takes a newer notice away. A halted run cannot be
// dismissed. Dismissing the same run again is no error.
func (s *Store) Dismiss(ctx context.Context, runID string, e audit.Entry) error {
	return s.InTx(ctx, func(tx *sql.Tx) error {
		run, found, err := s.Newest(ctx, tx)
		if err != nil {
			return err
		}
		if !found || run.ID != runID || (run.State != RunDone && run.State != RunEnded) {
			return ErrMovedOn
		}
		if _, err := s.DismissRun(ctx, tx, run.ID, s.clock.Now()); err != nil {
			return err
		}
		return s.writeEntry(ctx, tx, e)
	})
}

// act runs an action in a transaction and, once it is written, wakes the coordinator.
func (s *Store) act(ctx context.Context, f func(*sql.Tx) error) error {
	if err := s.InTx(ctx, f); err != nil {
		return err
	}
	if s.wake != nil {
		s.wake()
	}
	return nil
}

// halted is the run with this ID while it waits for a decision.
func (s *Store) halted(ctx context.Context, tx *sql.Tx, id string) (Run, error) {
	run, found, err := s.RunByID(ctx, tx, id)
	switch {
	case err != nil:
		return Run{}, err
	case !found || run.State != RunHalted:
		return Run{}, ErrMovedOn
	}
	return run, nil
}

// move moves a run from the state it was read in, inside the transaction that read it.
func (s *Store) move(ctx context.Context, tx *sql.Tx, run Run, m RunMove) error {
	moved, err := s.MoveRun(ctx, tx, run.ID, run.State, m)
	if err != nil {
		return err
	}
	if !moved {
		return ErrMovedOn
	}
	return s.viewJob(ctx, tx, run.ID)
}

// writeEntry writes an audit entry of a rollout in the transaction of what it tells of (D-34). Without a log there is no
// entry, and so no change either.
func (s *Store) writeEntry(ctx context.Context, tx *sql.Tx, e audit.Entry) error {
	return writeEntry(ctx, s.audit, tx, e)
}

func writeEntry(ctx context.Context, w *audit.Writer, tx *sql.Tx, e audit.Entry) error {
	if w == nil {
		return errors.New("rollout: there is no audit log to record in")
	}
	if err := w.RecordTx(ctx, tx, e); err != nil {
		return fmt.Errorf("rollout: record %s: %w", e.Action, err)
	}
	return nil
}

// entryOf is the audit entry of a change of run. The target is the version the update is to. The details are codes,
// versions and IDs.
func entryOf(run Run, who audit.Actor, action string, result audit.Result, details map[string]string) audit.Entry {
	return audit.Entry{
		Actor: who, Action: action, TargetType: audit.TargetTypeTierPlan, TargetID: run.ToVersion, Result: result,
		Details: details,
	}
}

// actionEntry is the entry of an admin's action on run.
func actionEntry(run Run, by By, action string, details map[string]string) audit.Entry {
	e := entryOf(run, by.Actor, action, audit.ResultSuccess, details)
	e.IP, e.UserAgent = by.IP, by.UserAgent
	return e
}

// starter is who started the update that run belongs to, or system:update when that is not known.
func starter(run Run) audit.Actor {
	if run.ActorID == "" {
		return audit.SystemUpdate
	}
	return audit.Actor{Type: audit.ActorUser, ID: run.ActorID, Name: run.ActorName}
}
