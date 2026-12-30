// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"

	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
)

// Verdict is the gate's answer for one part. The zero value is an open gate.
type Verdict struct {
	// Held says that the part keeps the image it has.
	Held bool
	// Once says that the image may be written once for this attempt: the writer claims the write before it makes it.
	Once bool
	// UntilCurrent says that Held stands only as long as the live image is not the server's own.
	UntilCurrent bool
	// GoingBack says that the way back of a failure is under way: the part is left alone altogether, and what is missing
	// is not made either.
	GoingBack bool

	// The part and the attempt, which a claim is made for.
	runID, envID, nodeID string
	kind                 Kind
	attempt              int64
}

// Holds is the gate. It answers every question from the database (D-06), so a restart changes no answer.
type Holds struct {
	db      *store.Store
	store   *Store
	version string
	log     *slog.Logger
	clock   Clock
}

// NewHolds returns the gate over db for the server that runs version.
func NewHolds(db *store.Store, version string, log *slog.Logger) *Holds {
	return &Holds{db: db, store: NewStore(db), version: version, log: log, clock: wallClock{}}
}

// Held says whether the part of kind in the environment may have its image changed. nodeID only matters for the agents of
// standalone hosts, each of which is a part of its own; for every other question of a swarm it is empty. An error always
// comes with Held true: what cannot be read is held (D-44).
func (h *Holds) Held(ctx context.Context, envID string, kind Kind, nodeID string) (Verdict, error) {
	if kind != KindAgent {
		nodeID = ""
	}
	run, rows, found, err := h.read(ctx, envID, kind, nodeID)
	if err != nil {
		if ctx.Err() == nil {
			h.log.Warn("could not read the rollout, so the part is held", "environment_id", envID, "kind", kind, "error", err)
		}
		return Verdict{Held: true}, err
	}
	if !found {
		return Verdict{}, nil
	}
	v := decide(run, rows)
	v.runID, v.envID, v.kind, v.nodeID = run.ID, envID, kind, nodeID
	return v, nil
}

// read is the latest run and the part's rows of it, as one moment of the database.
func (h *Holds) read(ctx context.Context, envID string, kind Kind, nodeID string) (Run, []Row, bool, error) {
	tx, err := h.db.Read.BeginTx(ctx, nil)
	if err != nil {
		return Run{}, nil, false, fmt.Errorf("rollout: begin a read: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // nothing was written
	run, found, err := oneRun(h.db.RQ.WithTx(tx).RolloutLatest(ctx))
	if err != nil || !found {
		return Run{}, nil, false, err
	}
	rows, err := h.db.RQ.WithTx(tx).RolloutPartComponents(ctx, sqlc.RolloutPartComponentsParams{
		RunID: run.ID, EnvID: envID, Kind: string(kind), NodeID: nodeID,
	})
	if err != nil {
		return Run{}, nil, false, fmt.Errorf("rollout: read the rows of a part: %w", err)
	}
	return run, toRows(rows), true, nil
}

// decide is the gate's rule, a plain function of the run and the rows of the part.
func decide(run Run, rows []Row) Verdict {
	switch {
	case run.State == RunDone:
		return Verdict{}
	case run.State == RunRunning && len(rows) > 0 && rows[0].State == StateUpdating:
		return Verdict{Once: true, attempt: rows[0].Attempt}
	}
	return Verdict{Held: true}
}

// Claim takes the one write of the attempt a verdict with Once was given for, and records the swarm's version index the
// write is made at, 0 where there is none. It reports false when the write was taken before, when the part has moved on or
// when the verdict is not one to claim: then the image is not written.
func (h *Holds) Claim(ctx context.Context, v Verdict, serviceVersion uint64) (bool, error) {
	if !v.Once {
		return false, nil
	}
	var n int64
	err := h.store.InTx(ctx, func(tx *sql.Tx) (err error) {
		n, err = h.db.Q.WithTx(tx).ClaimRolloutWrite(ctx, sqlc.ClaimRolloutWriteParams{
			SentAt: nanos(h.clock.Now()), ServiceVersion: int64(serviceVersion), //nolint:gosec // G115: swarm's version index
			RunID: v.runID, EnvID: v.envID, Kind: string(v.kind), NodeID: v.nodeID, Attempt: v.attempt,
		})
		return err
	})
	if err != nil {
		return false, fmt.Errorf("rollout: claim the write: %w", err)
	}
	return n > 0, nil
}

// Release gives a claim back, when the engine refused the write or it never happened.
func (h *Holds) Release(ctx context.Context, v Verdict) error {
	_, err := h.db.Q.ReleaseRolloutWrite(ctx, sqlc.ReleaseRolloutWriteParams{
		RunID: v.runID, EnvID: v.envID, Kind: string(v.kind), NodeID: v.nodeID, Attempt: v.attempt,
	})
	if err != nil {
		return fmt.Errorf("rollout: give the claim back: %w", err)
	}
	return nil
}

// HeldFor is not written yet.
func (v Verdict) HeldFor(bool) bool { return v.Held }
