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
// changes nothing (D-29); only how long a part has been told to wait is in memory, and begins again after a restart.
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
}

// NewCoordinator builds a coordinator.
func NewCoordinator(o Options) *Coordinator {
	if o.Clock == nil {
		o.Clock = wallClock{}
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.drivers == nil {
		o.drivers = map[Kind]driver{}
		if o.Ingress != nil {
			o.drivers[KindProxy] = proxyDriver{o.Ingress}
		}
	}
	return &Coordinator{
		store: o.Store, audit: o.Audit, clock: o.Clock, limits: o.Limits.orDefaults(), log: o.Log, drivers: o.drivers,
		backs: map[PartKey]*wayBack{}, wake: make(chan struct{}, 1),
	}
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

// Step is one pass: it reads the open run and its rows, looks at the parts under way and asks about those that may be
// opened, decides, commits every change in one transaction and only then asks the drivers to act. A failure is so on
// record, and the gate shut, before anything is put back (D-14). A part that cannot be read is left as it is and reported,
// and the others go on. It is not for concurrent use.
func (c *Coordinator) Step(ctx context.Context) error {
	run, found, err := c.store.OpenRun(ctx, nil)
	if err != nil || !found || (run.State != RunRunning && run.State != RunHalted) {
		return err
	}
	rows, err := c.store.Rows(ctx, nil, run.ID)
	if err != nil {
		return err
	}
	now := c.clock.Now()
	perHost, err := c.perHost(ctx, rows)
	if err != nil {
		// Parts that cannot be told apart are not worked on: two hosts must not be taken for one.
		return err
	}
	seen, errs := c.observe(ctx, run, rows, perHost, now)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	d := decide(run, rows, seen, now, c.limits)
	if d.writes() {
		if err := c.commit(ctx, run, d, now); err != nil {
			if errors.Is(err, errMoved) {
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

// observe reads what a decision goes by beside the rows, and returns what could not be read.
func (c *Coordinator) observe(ctx context.Context, run Run, rows []Row, perHost map[string]bool, now time.Time) (observations, []error) {
	seen := observations{
		perHost: perHost, ready: map[PartKey]readiness{}, looks: map[PartKey][]observation{},
		waiting: map[PartKey]time.Time{},
	}
	parts := partsOf(run, rows, perHost)
	var errs []error
	for _, p := range parts {
		drv, ok := c.drivers[p.Key.Kind]
		if !ok || !p.underWay() {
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

// commit writes what was decided, in one transaction.
func (c *Coordinator) commit(ctx context.Context, run Run, d decision, now time.Time) error {
	return c.store.InTx(ctx, func(tx *sql.Tx) error {
		cur, open, err := c.store.OpenRun(ctx, tx)
		if err != nil {
			return err
		}
		if !open || cur.ID != run.ID || cur.State != run.State {
			return errMoved
		}
		for _, ch := range d.rows {
			if ch.moved {
				moved, err := c.store.MoveRow(ctx, tx, ch.row.ID, ch.from, RowMove{
					To: ch.row.State, Reason: ch.row.Reason, Note: ch.row.Note, Rollback: ch.row.Rollback, At: now,
				})
				if err != nil {
					return err
				}
				if !moved {
					return errMoved
				}
			}
			if ch.recorded {
				if _, err := c.store.RecordRow(ctx, tx, ch.row); err != nil {
					return err
				}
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
			return nil
		}
		moved, err := c.store.MoveRun(ctx, tx, run.ID, run.State, RunMove{To: d.run, At: now})
		if err != nil {
			return err
		}
		if !moved {
			return errMoved
		}
		if d.run != RunDone {
			return nil
		}
		return c.record(ctx, tx, run, audit.ActionRolloutCompleted, audit.ResultSuccess, map[string]string{
			"from": run.FromVersion, "to": run.ToVersion, "update_id": run.UpdateID,
		})
	})
}

// record writes the audit entry of a rollout in the transaction of what it tells of (D-34): by the person who started the
// update, or by system:update when that is not known. The target is the version the update is to. The details are codes,
// versions and IDs.
func (c *Coordinator) record(ctx context.Context, tx *sql.Tx, run Run, action string, result audit.Result, details map[string]string) error {
	if c.audit == nil {
		return errors.New("rollout: there is no audit log to record in")
	}
	who := audit.SystemUpdate
	if run.ActorID != "" {
		who = audit.Actor{Type: audit.ActorUser, ID: run.ActorID, Name: run.ActorName}
	}
	return c.audit.RecordTx(ctx, tx, audit.Entry{
		Actor: who, Action: action, TargetType: audit.TargetTypeTierPlan, TargetID: run.ToVersion, Result: result,
		Details: details,
	})
}
