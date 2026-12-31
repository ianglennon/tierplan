// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
)

// CoordinatorPoll is how long, on the injected clock, the loop waits before it looks again without being woken.
const CoordinatorPoll = 5 * time.Second

// Options are what a coordinator is made of.
type Options struct {
	Store *Store
	// Ingress is what the proxies' driver asks. The drivers are made from the ports that are handed in here.
	Ingress IngressPort
	// Agents is what the agents' driver asks.
	Agents AgentPort
	// Planner makes the list again when a stage opens. Without one a stage opens on the rows as they are.
	Planner *Planner
	// Audit records what failed and what finished.
	Audit *audit.Writer
	// Clock dates the transitions; nil is the time as it is.
	Clock  Clock
	Limits Limits
	Log    *slog.Logger
	// drivers takes the place of those made from the ports; only a test of this package sets it.
	drivers map[Kind]driver
}

// Coordinator carries the open rollout out. It opens the parts in their order for the loops, which do the updating
// (D-02), watches what they did and records it, and halts at the first failure after having it put back. What it goes by is in the database or comes from a port, so a restart
// changes nothing (D-29, see resume.go); only how long a part has been told to wait is in memory, and begins again after a
// restart.
type Coordinator struct {
	store   *Store
	clock   Clock
	limits  Limits
	log     *slog.Logger
	drivers map[Kind]driver
	audit   *audit.Writer
	// waiting is since when a queued part has been told to wait, and backs what is known of the claimed ways back. Step,
	// which is not for concurrent use, keeps both.
	waiting map[PartKey]time.Time
	backs   map[PartKey]*wayBack
	// wake asks Run for a pass soon; it holds at most one.
	wake chan struct{}
	// planner makes the list again when a stage opens. born is when this process started, which tells the claims of an
	// earlier one apart, reach since when hosts may connect to it, and openedRun and openedStage say for which stage of
	// which run it has made the list last.
	planner     *Planner
	born        time.Time
	reach       *reach
	openedRun   string
	openedStage int
	// viewed says that the first pass has written the run's job over, which the start of the server marked interrupted.
	viewed bool
	// woken says that the first pass has woken the writers, and resumed of which parts a claim of an earlier process has
	// been looked into.
	woken   bool
	resumed map[PartKey]bool
	// released is the rollout that is over and that the writers have been told of (releaseClosed).
	released string
}

// NewCoordinator builds a coordinator. It opens and judges nothing before HostsMayConnect.
func NewCoordinator(o Options) *Coordinator {
	if o.Clock == nil {
		o.Clock = wallClock{}
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	may := &reach{}
	if o.drivers == nil {
		o.drivers = map[Kind]driver{}
		if o.Ingress != nil {
			stage := ingressStage{ingress: o.Ingress, clock: o.Clock, reach: may, standalone: o.Limits.ProxyStandalone}
			o.drivers[KindProxy], o.drivers[KindKeepalived] = stage, stage
		}
		if o.Agents != nil {
			o.drivers[KindAgent] = agentStage{agents: o.Agents, clock: o.Clock, reach: may}
		}
	}
	return &Coordinator{
		store: o.Store, audit: o.Audit, clock: o.Clock, limits: o.Limits.orDefaults(), log: o.Log, drivers: o.drivers,
		backs: map[PartKey]*wayBack{}, resumed: map[PartKey]bool{}, wake: make(chan struct{}, 1), planner: o.Planner, born: o.Clock.Now(),
		reach: may,
	}
}

// Limits are the limits the coordinator goes by, each default filled in.
func (c *Coordinator) Limits() Limits { return c.limits }

// HostsMayConnect says that the server takes the connections of agents and proxies from now on. The time they have to come
// back, and every limit of what was under way, counts from here (SettleAfterStart). A server that has held them off once
// more says it again when it lets them in. A nil coordinator does nothing.
func (c *Coordinator) HostsMayConnect() {
	if c == nil {
		return
	}
	c.reach.set(c.clock.Now())
	c.Wake()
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
	select {
	case <-c.wake: // the first pass answers a wake from before
	default:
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

// Step is one pass: it reads the open run and its rows, makes the list of a stage that is about to open again, looks at the parts under way and asks about those that may be
// opened, decides, commits every change in one transaction and only then asks the drivers to act. A failure is so on
// record, and the gate shut, before anything is put back (D-14). While the hosts cannot connect yet it does nothing. A part that cannot be read is left as it is and reported,
// and the others go on. Without an open run it only tells of one that is over (releaseClosed). It is not for concurrent use.
func (c *Coordinator) Step(ctx context.Context) error {
	if c.reach.since().IsZero() {
		return nil
	}
	// The run the gate answers by (D-48): the open one when there is one, so that one read serves both.
	run, found, err := c.store.Latest(ctx, nil)
	if err != nil || !found {
		return err
	}
	switch run.State {
	case RunRunning, RunHalted:
	case RunEnded, RunDone:
		return c.releaseClosed(ctx, run)
	default:
		return nil
	}
	rows, err := c.store.Rows(ctx, nil, run.ID)
	if err != nil {
		return err
	}
	if err := c.viewFirst(ctx, run); err != nil {
		return err
	}
	rows, more, wait, err := c.openStages(ctx, run, rows)
	if err != nil || wait {
		if errors.Is(err, ErrMovedOn) {
			err = nil
		}
		return err
	}
	now := c.clock.Now()
	perHost, err := c.perHost(ctx, rows)
	if err != nil {
		// Parts that cannot be told apart are not worked on: two hosts must not be taken for one.
		return err
	}
	parts := partsOf(run, rows, perHost)
	errs := c.wakeFirst(ctx, parts)
	aside, released, resumeErrs := c.resume(ctx, run, parts)
	errs = append(errs, resumeErrs...)
	if released {
		if rows, err = c.store.Rows(ctx, nil, run.ID); err != nil {
			return err
		}
	}
	seen, lookErrs := c.observe(ctx, run, rows, perHost, aside, now)
	errs = append(errs, lookErrs...)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	seen.more = more
	d := decide(run, rows, seen, now, c.limits)
	if d.writes() {
		if err := c.commit(ctx, run, d, now); err != nil {
			if errors.Is(err, ErrMovedOn) {
				err = nil
			}
			return errors.Join(append(errs, err)...)
		}
	}
	for _, p := range d.opened {
		if drv, ok := c.drivers[p.Key.Kind]; ok {
			errs = append(errs, drv.Open(ctx, p))
		}
	}
	for _, p := range d.back {
		errs = append(errs, c.putBack(ctx, p))
	}
	return errors.Join(errs...)
}

// viewFirst writes the run's job over in the first pass of the process: a start marks every running job as interrupted,
// and the rollout goes on (D-29).
func (c *Coordinator) viewFirst(ctx context.Context, run Run) error {
	if c.viewed || run.JobID == "" {
		return nil
	}
	if err := c.store.InTx(ctx, func(tx *sql.Tx) error { return c.store.viewJob(ctx, tx, run.ID) }); err != nil {
		return err
	}
	c.viewed = true
	return nil
}

// perHost asks which environments have one part of agents for each host.
func (c *Coordinator) perHost(ctx context.Context, rows []Row) (map[string]bool, error) {
	out := map[string]bool{}
	agents, ok := c.drivers[KindAgent]
	if !ok {
		return out, nil
	}
	for _, r := range rows {
		if _, asked := out[r.EnvID]; asked || r.Kind != KindAgent {
			continue
		}
		per, err := agents.PerHost(ctx, r.EnvID)
		if err != nil {
			return nil, fmt.Errorf("rollout: read the hosts of environment %s: %w", r.EnvID, err)
		}
		out[r.EnvID] = per
	}
	return out, nil
}

// observe reads what a decision goes by beside the rows, and returns what could not be read. The parts in aside are not
// looked at in this pass (resume).
func (c *Coordinator) observe(ctx context.Context, run Run, rows []Row, perHost map[string]bool, aside map[PartKey]bool, now time.Time) (observations, []error) {
	seen := observations{
		perHost: perHost, ready: map[PartKey]readiness{}, looks: map[PartKey][]observation{},
		waiting: map[PartKey]time.Time{},
	}
	parts := partsOf(run, rows, perHost)
	var errs []error
	for _, p := range parts {
		drv, ok := c.drivers[p.Key.Kind]
		if !ok || !p.underWay() || aside[p.Key] {
			continue
		}
		looked, err := drv.Look(ctx, p)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		seen.looks[p.Key] = looked
	}
	for _, p := range openable(run, parts) {
		drv, ok := c.drivers[p.Key.Kind]
		if !ok {
			continue
		}
		since, waited := c.waiting[p.Key]
		p.Since = since
		answer, err := drv.Before(ctx, p)
		if err != nil {
			errs = append(errs, err)
		} else {
			seen.ready[p.Key] = answer
		}
		switch {
		case err != nil && waited:
			seen.waiting[p.Key] = since
		case err == nil && answer.say == sayWait:
			if !waited {
				since = now
			}
			seen.waiting[p.Key] = since
		}
	}
	c.waiting = seen.waiting
	return seen, errs
}

// unmoved is ErrMovedOn when the open run is not run any more, in the state that run was read in.
func (c *Coordinator) unmoved(ctx context.Context, tx *sql.Tx, run Run) error {
	cur, open, err := c.store.OpenRun(ctx, tx)
	if err != nil {
		return err
	}
	if !open || cur.ID != run.ID || cur.State != run.State {
		return ErrMovedOn
	}
	return nil
}

// writeRow writes what changed of one row.
func (c *Coordinator) writeRow(ctx context.Context, tx *sql.Tx, ch rowChange, now time.Time) error {
	if ch.moved {
		moved, err := c.store.MoveRow(ctx, tx, ch.row.ID, ch.from, RowMove{
			To: ch.row.State, Reason: ch.row.Reason, Note: ch.row.Note, Rollback: ch.row.Rollback, Attempt: ch.row.Attempt, At: now,
			ClaimedAt: ch.row.SentAt,
		})
		if err != nil {
			return err
		}
		if !moved {
			return ErrMovedOn
		}
	}
	if ch.recorded {
		if _, err := c.store.RecordRow(ctx, tx, ch.row); err != nil {
			return err
		}
	}
	return nil
}

// commit writes what was decided, in one transaction.
func (c *Coordinator) commit(ctx context.Context, run Run, d decision, now time.Time) error {
	return c.store.InTx(ctx, func(tx *sql.Tx) error {
		if err := c.unmoved(ctx, tx, run); err != nil {
			return err
		}
		for _, ch := range d.rows {
			if err := c.writeRow(ctx, tx, ch, now); err != nil {
				return err
			}
		}
		for _, p := range d.failed {
			if err := c.record(ctx, tx, run, audit.ActionRolloutPartFailed, audit.ResultFailure, map[string]string{
				"environment_id": p.Key.EnvID, "kind": string(p.Key.Kind), "reason": string(p.failure()),
				"to": run.ToVersion, "update_id": run.UpdateID,
			}); err != nil {
				return err
			}
		}
		if d.run == "" {
			return c.store.viewJob(ctx, tx, run.ID)
		}
		moved, err := c.store.MoveRun(ctx, tx, run.ID, run.State, RunMove{To: d.run, At: now})
		if err != nil {
			return err
		}
		if !moved {
			return ErrMovedOn
		}
		if err := c.store.viewJob(ctx, tx, run.ID); err != nil {
			return err
		}
		if d.run != RunDone {
			return nil
		}
		return c.record(ctx, tx, run, audit.ActionRolloutCompleted, audit.ResultSuccess, map[string]string{
			"from": run.FromVersion, "to": run.ToVersion, "update_id": run.UpdateID,
		})
	})
}

// record writes an entry of the run in the transaction of what it tells of (D-34): by the person who started the update,
// or by system:update when that is not known.
func (c *Coordinator) record(ctx context.Context, tx *sql.Tx, run Run, action string, result audit.Result, details map[string]string) error {
	return writeEntry(ctx, c.audit, tx, entryOf(run, starter(run), action, result, details))
}
