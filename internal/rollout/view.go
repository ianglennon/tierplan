// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"context"
	"fmt"
)

// View is the rollout a page shows: the run, its rows in their order and the counts of them. Every value is as it is
// stored, also a word of another version that this one does not know (D-47).
type View struct {
	Run  Run
	Rows []Row
	// Total is how many rows there are, Done how many of them are done, and FailedParts how many parts hold a failed row.
	Total, Done, FailedParts int
}

// Current is what there is to show: the open run, else the one of any state that was closed last (D-48), as one moment
// of the database. It is nil, without an error, when no rollout is on record.
func (s *Store) Current(ctx context.Context) (*View, error) {
	tx, err := s.db.Read.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("rollout: begin a read: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // nothing was written
	run, found, err := s.Newest(ctx, tx)
	if err != nil || !found {
		return nil, err
	}
	rows, err := s.Rows(ctx, tx, run.ID)
	if err != nil {
		return nil, err
	}
	v := &View{Run: run, Rows: rows, Total: len(rows)}
	// An environment has one standalone host at most, so the environment and the kind name a part here too (D-49).
	type part struct {
		envID string
		kind  Kind
	}
	failed := map[part]bool{}
	for _, r := range rows {
		switch r.State {
		case StateDone:
			v.Done++
		case StateFailed:
			failed[part{r.EnvID, r.Kind}] = true
		}
	}
	v.FailedParts = len(failed)
	return v, nil
}
