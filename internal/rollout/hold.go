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
	// Released says that an admin ended the rollout: what was tried under it stands in the way of no new try (D-50).
	Released bool

	// The part and the attempt, which a claim is made for.
	runID, envID, nodeID string
	kind                 Kind
	attempt              int64
	// claimedAt is the swarm's version index the one write was claimed at, 0 while it was not or where there is none.
	claimedAt uint64
}

// Unmade reports whether the claimed write was never made: the service still has the version index the claim named (D-29).
// Writing at that index once more is safe, as the swarm takes at most one write at an index, so a write that is still on
// its way and this one cannot both be taken. A standalone host has no index, so nothing is told of its claim.
func (v Verdict) Unmade(liveVersion uint64) bool {
	return v.claimedAt != 0 && v.claimedAt == liveVersion
}

// HeldFor reports whether the part is held, once the caller knows whether the live image is the server's own. A held part
// keeps its live image and template; what is missing is made at the server's version, except while it is GoingBack.
func (v Verdict) HeldFor(liveIsCurrent bool) bool {
	return v.Held && (!v.UntilCurrent || !liveIsCurrent)
}

// Holds is the gate. It answers every question from the database (D-06), so a restart changes no answer.
type Holds struct {
	db      *store.Store
	store   *Store
	version string
	log     *slog.Logger
	clock   Clock
}

// NewHolds returns the gate over db for the server that runs version, with its v as the rows hold it.
func NewHolds(db *store.Store, version string, log *slog.Logger) *Holds {
	return &Holds{db: db, store: NewStore(db), version: version, log: log, clock: wallClock{}}
}

// WithClock sets the clock that dates a claim, and returns the gate.
func (h *Holds) WithClock(c Clock) *Holds {
	h.clock = c
	return h
}

// Held says whether the part of kind in the environment may have its image changed. nodeID only matters for the agents of
// standalone hosts, each of which is a part of its own; for every other question of a swarm it is empty. An error always
// comes with Held true: what cannot be read is held (D-44).
func (h *Holds) Held(ctx context.Context, envID string, kind Kind, nodeID string) (Verdict, error) {
	if kind != KindAgent {
		nodeID = ""
	}
	run, rows, found, err := h.read(ctx, func(tx *sql.Tx, runID string) ([]Row, error) {
		return h.store.partRows(ctx, tx, runID, envID, kind, nodeID)
	})
	if err != nil {
		if ctx.Err() == nil {
			h.log.Warn("could not read the rollout, so the part is held", "environment_id", envID, "kind", kind, "error", err)
		}
		return Verdict{Held: true}, err
	}
	if !found {
		return Verdict{}, nil
	}
	v := gateRule(run, rows, h.version)
	v.runID, v.envID, v.kind, v.nodeID = run.ID, envID, kind, nodeID
	return v, nil
}

// read is the latest run and those of its rows that rowsOf takes, as one moment of the database.
func (h *Holds) read(ctx context.Context, rowsOf func(*sql.Tx, string) ([]Row, error)) (Run, []Row, bool, error) {
	tx, err := h.db.Read.BeginTx(ctx, nil)
	if err != nil {
		return Run{}, nil, false, fmt.Errorf("rollout: begin a read: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // nothing was written
	run, found, err := h.store.Latest(ctx, tx)
	if err != nil || !found {
		return Run{}, nil, false, err
	}
	rows, err := rowsOf(tx, run.ID)
	if err != nil {
		return Run{}, nil, false, err
	}
	return run, rows, true, nil
}

// partState is what the rows of one part say together.
type partState struct {
	goingBack    bool // a failed row's way back is claimed and has no answer
	failed       bool
	afterFailure bool // a row was skipped after a failure
	underWay     bool // a row is updating or verifying
	queued       bool
	done         bool
	// attempt is the attempt under way, claimed says that its one write was claimed, and claimedAt at which version index.
	attempt   int64
	claimed   bool
	claimedAt uint64
}

func stateOf(rows []Row) partState {
	var p partState
	for _, r := range rows {
		switch r.State {
		case StateFailed:
			p.failed = true
			p.goingBack = p.goingBack || (!r.RollbackSentAt.IsZero() && r.Rollback == "")
		case StateSkipped:
			p.afterFailure = p.afterFailure || r.Reason == ReasonAfterFailure
		case StateUpdating, StateVerifying:
			p.underWay = true
			p.attempt = max(p.attempt, r.Attempt)
		case StateQueued:
			p.queued = true
		case StateDone:
			p.done = true
		}
	}
	// A row of the attempt under way that is done already holds its claim too; one of an earlier attempt does not count.
	for _, r := range rows {
		if p.underWay && r.Attempt == p.attempt && !r.SentAt.IsZero() {
			p.claimed, p.claimedAt = true, r.ServiceVersion
		}
	}
	return p
}

// gateRule is the gate's rule, a plain function of the latest run that did not fail at the server stage, the rows of the
// part in it and the version that runs.
func gateRule(run Run, rows []Row, running string) Verdict {
	held := Verdict{Held: true}
	p := stateOf(rows)
	switch run.State {
	case RunEnded:
		// An admin who ends a rollout releases everything, parts skipped after a failure too (D-50).
		return Verdict{Released: true}
	case RunSuperseded:
		return Verdict{}
	case RunDone:
		// What was skipped after a failure stays held until a person updates it or the server moves on (D-16, D-17).
		if p.afterFailure && running == run.ToVersion {
			return Verdict{Held: true, UntilCurrent: true}
		}
		return Verdict{}
	case RunServer, RunRunning, RunHalted:
	default:
		return held // a state of a newer version: what cannot be read is held (D-44)
	}

	switch {
	case p.goingBack:
		return Verdict{Held: true, GoingBack: true}
	case running != run.ToVersion, run.State == RunServer, p.failed, p.afterFailure:
		return held
	case p.underWay:
		// Also in a halted run: what is in flight is followed (D-13).
		v := Verdict{Once: true, attempt: p.attempt}
		if p.claimed {
			v.Held, v.UntilCurrent, v.claimedAt = true, true, p.claimedAt
		}
		return v
	case p.queued:
		return held
	case p.done:
		return Verdict{}
	}
	return held // no rows, or all of them skipped or manual
}

// HeldByHand says whether an update of an agent by hand is refused (D-07): while a rollout is open, until its proxies and
// keepalived are through, and after that while the agent's part waits for its turn or has a failure that nobody has decided
// about. A closed rollout refuses nothing. nodeID is empty for the agents of a swarm, which are one part, and the agent's
// ID for a standalone host. An error always comes with true: what cannot be read is refused (D-44).
func (h *Holds) HeldByHand(ctx context.Context, envID, nodeID string) (bool, error) {
	run, rows, found, err := h.read(ctx, func(tx *sql.Tx, runID string) ([]Row, error) {
		return h.store.Rows(ctx, tx, runID)
	})
	if err != nil {
		if ctx.Err() == nil {
			h.log.Warn("could not read the rollout, so an update by hand is refused", "environment_id", envID, "error", err)
		}
		return true, err
	}
	return found && handRule(run, rows, envID, nodeID, h.version), nil
}

// handRule is the gate's rule for an update by hand, a plain function of the latest run that did not fail at the server
// stage, all its rows and the version that runs.
func handRule(run Run, rows []Row, envID, nodeID, running string) bool {
	switch run.State {
	case RunDone, RunEnded, RunSuperseded:
		return false
	case RunRunning, RunHalted:
		if running != run.ToVersion {
			return true
		}
	default:
		return true // the server's own update, or a state of a newer version
	}

	var agents []Row
	for _, r := range rows {
		switch {
		case stageOf(r.Kind) == 2 && (r.State == StateQueued || r.State == StateUpdating || r.State == StateVerifying || r.State == StateFailed):
			return true // the proxies and keepalived of every environment come first
		case r.Kind == KindAgent && r.EnvID == envID && (nodeID == "" || r.NodeID == nodeID):
			agents = append(agents, r)
		}
	}
	p := stateOf(agents)
	return p.failed || (p.queued && !p.underWay)
}

// Claim takes the one write of the attempt a verdict with Once was given for, and records the swarm's version index the
// write is made at, 0 where there is none or where the row has it already. It reports false when the write was taken
// before, when the part has moved on or when the verdict is not one to claim: then the image is not written. The caller
// claims only when the image it writes is another than the live one. A claim whose write was never made (Unmade) is given
// again, to be made under, while it still stands.
func (h *Holds) Claim(ctx context.Context, v Verdict, serviceVersion uint64) (bool, error) {
	if !v.Once {
		return false, nil
	}
	if v.Unmade(serviceVersion) {
		n, err := h.db.Q.ConfirmRolloutWrite(ctx, sqlc.ConfirmRolloutWriteParams{
			RunID: v.runID, EnvID: v.envID, Kind: string(v.kind), NodeID: v.nodeID, Attempt: v.attempt,
			ServiceVersion: int64(serviceVersion), //nolint:gosec // G115: swarm's version index
		})
		if err != nil {
			return false, fmt.Errorf("rollout: confirm the claim: %w", err)
		}
		return n > 0, nil
	}
	n, err := h.db.Q.ClaimRolloutWrite(ctx, sqlc.ClaimRolloutWriteParams{
		SentAt: nanos(h.clock.Now()), ServiceVersion: int64(serviceVersion), //nolint:gosec // G115: swarm's version index
		RunID: v.runID, EnvID: v.envID, Kind: string(v.kind), NodeID: v.nodeID, Attempt: v.attempt,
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
