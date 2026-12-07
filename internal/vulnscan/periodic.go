// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ianglennon/tierplan/internal/schedule"
	"github.com/ianglennon/tierplan/internal/stackops"
)

// The periodic scans (D-18, D-19). It is an in-house tick loop on a clock the caller gives, like the update
// checks' and the janitor's: it waits only on that clock, so a test moves time itself.

const (
	// DefaultPeriodicTick is how often the scheduler looks for environments whose pass is due. (The service's
	// own tick is DefaultTick.)
	DefaultPeriodicTick = 30 * time.Second
)

// Periodic runs each scanning-on environment's pass at the slot its schedule names and submits to the scan
// service the content the environment holds and uses that is not scanned yet, or is due a full scan (D-11).
// It never enqueues a rematch (D-10 owns that) and never an image no node holds.
//
// It does not catch up: its first look works out every environment's next slot from now, and a slot it was
// too busy to start is skipped, not made up.
type Periodic struct {
	// Service takes the items of a pass and reads the agents' facts and the mirror.
	Service *Service
	// Store is where the results, aliases and failures are read.
	Store *Store
	// Policy gives each environment's effective scan policy.
	Policy *PolicyCache
	// Holders lists the holders of an environment's images.
	Holders HolderLister
	// Envs lists the IDs of the environments that exist and are enabled.
	Envs func(ctx context.Context) ([]string, error)
	// Busy says whether a janitor run or an update check of the environment is going on now (D-18).
	Busy func(envID string) bool
	// Clock is the time the scheduler fires by and waits on. Nil means the wall clock.
	Clock stackops.Clock
	// Loc is the time zone the schedules are read in. Nil means time.Local.
	Loc *time.Location
	// Tick is how often the scheduler looks for a due pass. Zero means DefaultPeriodicTick.
	Tick time.Duration
	// Log receives what the scheduler could not do. Nil means slog.Default().
	Log *slog.Logger
	// Ended, when set, is told that a pass the scheduler started has ended, with the environment it
	// covered. It is the seam a test waits on instead of sleeping.
	Ended func(envIDs []string)

	mu    sync.Mutex
	slots map[string]slot
	// running holds the environments whose pass has not ended.
	running map[string]bool
	// wg waits for the goroutines that follow each started pass to its end.
	wg sync.WaitGroup
}

// slot is the next pass of an environment and the schedule it was worked out from.
type slot struct {
	spec string
	at   time.Time
}

func (p *Periodic) clock() stackops.Clock {
	if p.Clock != nil {
		return p.Clock
	}
	return stackops.RealClock()
}

func (p *Periodic) loc() *time.Location {
	if p.Loc != nil {
		return p.Loc
	}
	return time.Local
}

func (p *Periodic) tick() time.Duration {
	if p.Tick > 0 {
		return p.Tick
	}
	return DefaultPeriodicTick
}

func (p *Periodic) log() *slog.Logger {
	if p.Log != nil {
		return p.Log
	}
	return slog.Default()
}

// Run looks for due passes now and then every tick until ctx ends, and waits for the passes it started to end
// before it returns. The first look works out every environment's next slot from now, so nothing a stopped
// server missed is made up.
func (p *Periodic) Run(ctx context.Context) {
	defer p.wg.Wait()
	for {
		p.round(ctx)
		select {
		case <-ctx.Done():
			return
		case <-p.clock().After(p.tick()):
		}
	}
}

// Next is the time of the environment's next scheduled pass, and false when it has none: scanning is off for
// it, it has no valid schedule, or the scheduler has not looked at it yet.
func (p *Periodic) Next(envID string) (time.Time, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	sl, ok := p.slots[envID]
	if !ok {
		return time.Time{}, false
	}
	return sl.at, true
}

// round is one look at every environment: it works out the slot of one that has none or whose schedule
// changed, and starts the pass of those that are due.
func (p *Periodic) round(ctx context.Context) {
	ids, err := p.Envs(ctx)
	if err != nil {
		p.log().Error("the scan scheduler could not list the environments", "error", err)
		return
	}
	slices.Sort(ids)
	now := p.clock().Now()

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.slots == nil {
		p.slots, p.running = map[string]slot{}, map[string]bool{}
	}
	listed := make(map[string]bool, len(ids))
	for _, id := range ids {
		listed[id] = true
	}
	for id := range p.slots {
		if !listed[id] {
			delete(p.slots, id)
		}
	}
	var due []string
	for _, id := range ids {
		pol := p.Policy.Effective(id)
		if !pol.Enabled {
			delete(p.slots, id)
			continue
		}
		sl, known := p.slots[id]
		if !known || sl.spec != pol.Schedule {
			// First sight, or the schedule was changed: the next pass is the next slot from now.
			at, err := schedule.NextRun(pol.Schedule, id, now, p.loc(), MinInterval)
			if err != nil || at.IsZero() {
				p.log().Warn("an environment's scan schedule cannot be used, so it will not be scanned on schedule", "environment", id, "schedule", pol.Schedule, "error", err)
				delete(p.slots, id)
				continue
			}
			p.slots[id] = slot{spec: pol.Schedule, at: at}
			continue
		}
		if !now.Before(sl.at) {
			due = append(due, id)
		}
	}
	p.startDue(ctx, due, now)
}

// advance moves the slot of an environment to the next one after now, with the mutex held. It is from now,
// never from the slot: a pass that was late is not followed at once by a catch-up.
func (p *Periodic) advance(id string, now time.Time) {
	sl := p.slots[id]
	if at, err := schedule.NextRun(sl.spec, id, now, p.loc(), MinInterval); err == nil && !at.IsZero() {
		p.slots[id] = slot{spec: sl.spec, at: at}
	} else {
		delete(p.slots, id)
	}
}

// startDue starts the pass of each environment whose slot has come, with the mutex held.
func (p *Periodic) startDue(ctx context.Context, due []string, now time.Time) {
	for _, id := range due {
		p.advance(id, now)
		if p.running[id] {
			p.log().Warn("an environment's scan pass is still working, so this scheduled pass is skipped", "environment", id)
			continue
		}
		p.running[id] = true
		p.wg.Go(func() {
			defer func() {
				p.mu.Lock()
				delete(p.running, id)
				p.mu.Unlock()
				if p.Ended != nil {
					p.Ended([]string{id})
				}
			}()
			p.pass(ctx, id)
		})
	}
}

// passItems counts down the items a pass submitted: every one ends with an outcome for its waiter, and the
// pass lasts until the last has.
type passItems struct {
	left atomic.Int64
	done chan struct{}
}

func newPassItems() *passItems {
	pi := &passItems{done: make(chan struct{})}
	pi.left.Store(1) // held by the pass until it has submitted everything
	return pi
}

func (pi *passItems) add() { pi.left.Add(1) }

func (pi *passItems) release() {
	if pi.left.Add(-1) == 0 {
		close(pi.done)
	}
}

// submitted is an item a pass put in the queue, for Cancel when the pass is cut short.
type submitted struct {
	id       ItemID
	waiterID uint64
}

// pass is one environment's pass: it submits what is due and waits until every item it submitted has ended.
func (p *Periodic) pass(ctx context.Context, envID string) {
	pol := p.Policy.Effective(envID)
	if !pol.Enabled {
		return
	}
	holders, err := p.Holders.Holders(ctx, envID)
	if err != nil {
		if ctx.Err() == nil {
			p.log().Warn("the scan pass could not list the holders of an environment", "environment", envID, "error", err)
		}
		return
	}
	scope := ScopeShared
	if !pol.ShareResults {
		scope = Scope(envID)
	}

	items := newPassItems()
	var subs []submitted
	seen := map[string]bool{}
	for _, h := range holders {
		if h.Local || !h.Used {
			continue
		}
		target, ok, err := p.target(ctx, envID, h)
		if err != nil {
			if ctx.Err() == nil {
				p.log().Warn("the scan pass could not read what an environment holds", "environment", envID, "error", err)
			}
			continue
		}
		if !ok || seen[target.Content()] {
			continue
		}
		seen[target.Content()] = true
		req := Request{
			Target: target, Scope: scope, EnvID: envID, Priority: PriorityPeriodic, Mode: ModeScan,
			Waiter: Waiter{EnvID: envID, Notify: func(e Event) {
				if e.Kind == EventOutcome {
					items.release()
				}
			}},
		}
		items.add()
		if id := p.Service.Submit(req); id != 0 {
			subs = append(subs, submitted{id: ItemIDOf(req), waiterID: id})
		}
	}
	items.release()

	select {
	case <-items.done:
	case <-ctx.Done():
		for _, s := range subs {
			p.Service.Cancel(s.id, s.waiterID)
		}
	}
}

// target decides whether the holder's content is due a scan: its target, and false when nothing is to be
// submitted for it.
func (p *Periodic) target(ctx context.Context, envID string, h Holder) (Target, bool, error) {
	k, known, err := p.Service.ResolveHolder(ctx, envID, h)
	if err != nil {
		return Target{}, false, err
	}
	if known {
		_, found, err := p.Store.ReadResult(ctx, k, envID)
		if err != nil {
			return Target{}, false, err
		}
		if found {
			return Target{}, false, nil
		}
		return Target{Key: &k}, true, nil
	}
	if h.Hint == "" {
		return Target{}, false, nil
	}
	return Target{Hint: h.Hint}, true, nil
}
