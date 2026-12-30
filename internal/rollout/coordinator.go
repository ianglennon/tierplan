// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"
)

// CoordinatorPoll is how long, on the injected clock, the loop waits before it looks again without being woken.
const CoordinatorPoll = 5 * time.Second

// Options are what a coordinator is made of.
type Options struct {
	Store   *Store
	Ingress IngressPort
	// Clock dates the transitions; nil is the time as it is.
	Clock  Clock
	Limits Limits
	Log    *slog.Logger
	// drivers takes the place of those made from the ports; only a test of this package sets it.
	drivers map[Kind]driver
}

// Coordinator carries the open rollout out. It opens one part after the other for the loops, which do the updating
// (D-02), watches what they did and records it. Everything it goes by is in the database or comes from a port, so a
// restart changes nothing (D-29).
type Coordinator struct {
	store   *Store
	ingress IngressPort
	clock   Clock
	log     *slog.Logger
	drivers map[Kind]driver
	// wake asks Run for a pass soon; it holds at most one.
	wake chan struct{}
}

// NewCoordinator builds a coordinator.
func NewCoordinator(o Options) *Coordinator {
	if o.Clock == nil {
		o.Clock = wallClock{}
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	return &Coordinator{store: o.Store, ingress: o.Ingress, clock: o.Clock, log: o.Log, drivers: o.drivers, wake: make(chan struct{}, 1)}
}

// Wake asks Run for a pass soon. It never blocks, and a wake that is already waiting absorbs another.
func (c *Coordinator) Wake() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// Run takes a pass now, then one every CoordinatorPoll of the clock and one for a Wake, until ctx ends. Each cycle arms
// one timer; a wake takes its pass on the timer already armed. A pass that fails changes nothing that the next one does
// not look at again, so it is logged, once for as long as the error stays the same, and the loop goes on.
func (c *Coordinator) Run(ctx context.Context) {
	said := ""
	pass := func() {
		err := c.Step(ctx)
		switch {
		case ctx.Err() != nil: // a pass cut short by the end says nothing
		case err == nil:
			said = ""
		case err.Error() != said:
			said = err.Error()
			c.log.Warn("the rollout could not go on and is looked at again", "error", err)
		}
	}
	for ctx.Err() == nil {
		pass()
		timer := c.clock.After(CoordinatorPoll)
	wait:
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer:
				break wait
			case <-c.wake:
				pass()
			}
		}
	}
}

// errMoved ends a transaction of which a row or the run was no longer as it was read. Nothing of it is written, and the
// next pass looks again.
var errMoved = errors.New("rollout: the run has moved on")

// Step is one pass: it reads the open run, its rows and the facts of the parts it waits on, decides, commits every
// transition in one transaction and only then asks the ports for anything.
func (c *Coordinator) Step(ctx context.Context) error {
	run, found, err := c.store.OpenRun(ctx, nil)
	if err != nil || !found || run.State != RunRunning || c.drivers != nil {
		return err
	}
	rows, err := c.store.Rows(ctx, nil, run.ID)
	if err != nil {
		return err
	}
	facts := map[string]ServiceFacts{}
	for _, envID := range waitingOn(rows) {
		f, err := c.ingress.Facts(ctx, envID, KindProxy)
		if err != nil {
			return fmt.Errorf("rollout: read the proxy of environment %s: %w", envID, err)
		}
		facts[envID] = f
	}
	d := decideStep(run, rows, facts)
	if len(d.moves) == 0 && !d.done {
		return nil
	}
	if err := c.commit(ctx, run, d); err != nil {
		if errors.Is(err, errMoved) {
			return nil
		}
		return err
	}
	for _, envID := range d.wake {
		c.ingress.Wake(envID)
	}
	return nil
}

// commit writes what was decided, in one transaction.
func (c *Coordinator) commit(ctx context.Context, run Run, d pathDecision) error {
	now := c.clock.Now()
	return c.store.InTx(ctx, func(tx *sql.Tx) error {
		cur, open, err := c.store.OpenRun(ctx, tx)
		if err != nil {
			return err
		}
		if !open || cur.ID != run.ID || cur.State != run.State {
			return errMoved
		}
		for _, m := range d.moves {
			moved, err := c.store.MoveRow(ctx, tx, m.row.ID, m.row.State, RowMove{To: m.to, At: now})
			if err != nil {
				return err
			}
			if !moved {
				return errMoved
			}
		}
		if !d.done {
			return nil
		}
		moved, err := c.store.MoveRun(ctx, tx, run.ID, run.State, RunMove{To: RunDone, At: now})
		if err == nil && !moved {
			return errMoved
		}
		return err
	})
}

// move is one row's transition.
type move struct {
	row Row
	to  RowState
}

// pathDecision is what one pass changes, and whom it wakes once that is written.
type pathDecision struct {
	moves []move
	// done says that no row is left to do, so the run is finished.
	done bool
	// wake are the environments whose part was opened.
	wake []string
}

// waitingOn are the environments whose proxy a pass has to read: those with a proxy part under way, and else the one
// that is next, unless a row has failed, after which nothing new starts (D-13). One environment at a time is opened
// (D-11). The rows are in their order.
func waitingOn(rows []Row) []string {
	var under []string
	next, failed := "", false
	for _, r := range rows {
		failed = failed || r.State == StateFailed
		if r.Kind != KindProxy {
			continue
		}
		switch r.State {
		case StateUpdating, StateVerifying:
			if !slices.Contains(under, r.EnvID) {
				under = append(under, r.EnvID)
			}
		case StateQueued:
			if next == "" {
				next = r.EnvID
			}
		}
	}
	if len(under) == 0 && next != "" && !failed {
		return []string{next}
	}
	return under
}

// decideStep is what one pass changes, a plain function of the run, its rows and the facts of the parts that are waited on.
// It knows the proxies of a swarm on their good path; every other row stays as it is.
func decideStep(run Run, rows []Row, facts map[string]ServiceFacts) pathDecision {
	var d pathDecision
	failed := slices.ContainsFunc(rows, func(r Row) bool { return r.State == StateFailed })
	open := waitingOn(rows)
	left := 0
	for _, r := range rows {
		to := r.State
		if r.Kind == KindProxy && slices.Contains(open, r.EnvID) {
			to = proxyNext(run, r, facts[r.EnvID], failed)
		}
		if to != r.State {
			d.moves = append(d.moves, move{row: r, to: to})
			if to == StateUpdating && !slices.Contains(d.wake, r.EnvID) {
				d.wake = append(d.wake, r.EnvID)
			}
		}
		if to == StateQueued || to == StateUpdating || to == StateVerifying {
			left++
		}
	}
	d.done = left == 0 && !failed
	return d
}

// proxyNext is the state the facts put the row of a swarm's proxy in.
func proxyNext(run Run, r Row, f ServiceFacts, failed bool) RowState {
	switch r.State {
	case StateQueued:
		if !failed {
			return StateUpdating
		}
	case StateUpdating:
		if rolledOut(f, r.ToImage) && runsOn(f, r.NodeID) {
			return StateVerifying
		}
	case StateVerifying:
		if rolledOut(f, r.ToImage) && runsOn(f, r.NodeID) && isBack(f, r.NodeID, run.ToVersion) {
			return StateDone
		}
	}
	return r.State
}

// rolledOut reports whether the service names image, the swarm is done with its update and every task that should run
// does, on that image. The swarm's word alone is not enough: right after a write it can be missing or the one before.
func rolledOut(f ServiceFacts, image string) bool {
	if !SameImage(f.Image, image) || (f.Update != UpdateNone && f.Update != UpdateCompleted) {
		return false
	}
	for _, t := range f.Tasks {
		if t.WantedRunning && (!t.Running || !SameImage(t.Image, image)) {
			return false
		}
	}
	return true
}

// runsOn reports whether the node has a task that should run. After rolledOut it does, on the new image.
func runsOn(f ServiceFacts, swarmNodeID string) bool {
	return slices.ContainsFunc(f.Tasks, func(t TaskFact) bool { return t.NodeID == swarmNodeID && t.WantedRunning })
}

// isBack reports whether TierPlan sees the node again, on version and ready.
func isBack(f ServiceFacts, swarmNodeID, version string) bool {
	return slices.ContainsFunc(f.Nodes, func(n NodeFact) bool {
		return n.SwarmNodeID == swarmNodeID && n.Connected && n.Version == version && n.Ready
	})
}
