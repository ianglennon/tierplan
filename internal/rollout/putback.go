// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// wayBack is what this process knows of a part's claimed way back.
type wayBack struct {
	// again says that a call before this one, of this process or of an earlier one, sent or may have sent.
	again bool
}

// putBack makes the one way back of a failed part (D-29). It claims it in a transaction of its own, after the one that
// recorded the failure, asks the driver and records the answer. The claim is given back when nothing was sent, and only
// then; every doubt keeps it. An answer of "" is none yet: the driver is asked again in the next pass, which tells it
// that it was asked before.
func (c *Coordinator) putBack(ctx context.Context, p part) error {
	drv, ok := c.drivers[p.Key.Kind]
	if !ok {
		return nil
	}
	back := c.backs[p.Key]
	switch {
	case !p.claimed():
		claimed := false
		err := c.store.InTx(ctx, func(tx *sql.Tx) (err error) {
			claimed, err = c.store.ClaimPutBack(ctx, tx, p.Key, c.clock.Now())
			return err
		})
		if err != nil || !claimed {
			return err
		}
		back = &wayBack{}
	case back == nil: // claimed by an earlier process, which may have sent
		back = &wayBack{again: true}
	}
	c.backs[p.Key] = back

	answer, err := drv.PutBack(ctx, p, back.again)
	if ctx.Err() != nil {
		return ctx.Err() // a call cut short says nothing: the claim stays for the next process
	}
	what := fmt.Sprintf("rollout: the way back of the %s of environment %s", p.Key.Kind, p.Key.EnvID)
	switch {
	case errors.Is(err, ErrNotSent):
		if !back.again {
			released := c.store.InTx(ctx, func(tx *sql.Tx) error {
				_, err := c.store.ReleasePutBack(ctx, tx, p.Key)
				return err
			})
			if released != nil {
				return released
			}
			delete(c.backs, p.Key)
		}
		if !errors.Is(err, ErrRefused) && c.clock.Now().Sub(c.reach.counted(p.failedAt())) < c.limits.PutBackRetry {
			return fmt.Errorf("%s could not be sent: %w", what, err)
		}
		return c.answer(ctx, p, RolledBackNotDone)
	case err != nil:
		back.again = true
		return errors.Join(fmt.Errorf("%s failed: %w", what, err), c.answer(ctx, p, RolledBackNotDone))
	}
	back.again = true
	if answer == "" {
		return nil
	}
	return c.answer(ctx, p, answer)
}

// answer records what came of the way back, and takes the note of one under way from the rows. The first answer stands.
func (c *Coordinator) answer(ctx context.Context, p part, answer Rollback) error {
	err := c.store.InTx(ctx, func(tx *sql.Tx) error {
		first, err := c.store.AnswerPutBack(ctx, tx, p.Key, answer)
		if err != nil || !first {
			return err
		}
		// The rows as they are now: what was sent under a claim that its writer has given back since is no longer claimed.
		rows, err := c.store.partRows(ctx, tx, p.Key.RunID, p.Key.EnvID, p.Key.Kind, p.Key.NodeID)
		if err != nil {
			return err
		}
		for _, r := range rows {
			if r.State != StateFailed || r.Note != NoteRollingBack {
				continue
			}
			// The row stays as it is but for the note, so it keeps the time it failed at.
			if _, err := c.store.MoveRow(ctx, tx, r.ID, StateFailed, RowMove{
				To: StateFailed, Reason: r.Reason, At: r.EndedAt, ClaimedAt: r.SentAt,
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		delete(c.backs, p.Key)
	}
	return err
}
