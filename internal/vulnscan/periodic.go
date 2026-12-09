// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"log/slog"
	"slices"
	"strings"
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
	// MaxConcurrentPasses is how many environments have a pass in progress at once, so that the schedules of
	// many environments do not all load the agents together (T-32-30). A pass lasts until every item it
	// submitted has ended.
	MaxConcurrentPasses = 2
	// versionRescanGap is how old a result must be before a changed scanner version asks for a full scan of
	// its key (D-11): an agent on another version than the one that wrote the result does not make the key a
	// scan on every pass.
	versionRescanGap = 24 * time.Hour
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
	// Started, when set, is told of each pass the scheduler starts, from inside the round that starts it. A
	// test that has seen a round end and nothing started knows no pass was.
	Started func(envID string)
	// Submitted, when set, is told of each request a pass put in the queue and the waiter ID it got. It is
	// the seam a test waits on instead of sleeping.
	Submitted func(req Request, waiterID uint64)
	// PassDone, when set, is told when a pass of an environment ends, before Ended, with whether it was complete: the
	// holders were listed and every item it queued reached an end (D-16a). A node that did not answer does not make a
	// pass incomplete, since Holders still lists the others. A pass cut by ctx is not reported. It must not block: the
	// ledger reconciler's PassDone only records the pass.
	PassDone func(envID string, complete bool)

	mu     sync.Mutex
	states map[string]*envState
	// running holds the environments whose pass has not ended.
	running map[string]bool
	// wg waits for the goroutines that follow each started pass to its end.
	wg sync.WaitGroup
}

// envState is what the scheduler knows about one scanning-on environment.
type envState struct {
	// spec is the schedule at is worked out from, and at is the next scheduled pass: zero until worked out.
	spec string
	at   time.Time
	// first, when not zero, is when the environment's first pass is due (D-19): a pass of its own, apart from
	// the slots.
	first time.Time
	// held is true while a due pass is held back because the environment was busy (D-18); ready is when it
	// may start, once the environment stopped being busy: that moment plus the environment's jitter. It is
	// zero while the environment is busy.
	held  bool
	ready time.Time
}

func (p *Periodic) init() {
	if p.states == nil {
		p.states, p.running = map[string]*envState{}, map[string]bool{}
	}
}

func (p *Periodic) clock() stackops.Clock {
	if p.Clock != nil {
		return p.Clock
	}
	return stackops.RealClock()
}

// Location is the time zone the schedules are read in, which the API names beside a schedule it previews.
func (p *Periodic) Location() *time.Location { return p.loc() }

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
	st, ok := p.states[envID]
	if !ok || st.at.IsZero() {
		return time.Time{}, false
	}
	return st.at, true
}

// Enabled tells the scheduler that scanning has just turned on for the environment: its first pass is due
// within the jitter window instead of at the next slot (D-19). The wiring calls it when the effective setting
// changes to on. It does nothing for an environment that scanning is not on for.
func (p *Periodic) Enabled(envID string) {
	pol := p.Policy.Effective(envID)
	if !pol.Enabled {
		return
	}
	now := p.clock().Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.init()
	st := p.states[envID]
	if st == nil {
		st = &envState{}
		p.states[envID] = st
	}
	st.first = now.Add(p.jitter(envID, pol.Schedule, now))
}

// jitter is how long after now the environment's first pass is: the schedule's own jitter for the
// environment, read in the scheduler's time zone. A schedule that cannot be read gives the default's.
func (p *Periodic) jitter(envID, spec string, now time.Time) time.Duration {
	s, err := schedule.ParseSchedule(spec, MinInterval)
	if err != nil {
		if s, err = schedule.ParseSchedule(DefaultSchedule, MinInterval); err != nil {
			return 0
		}
	}
	return schedule.Jitter(envID, s, now.In(p.loc()))
}

// dueEnv is an environment whose pass is due, and the instant it fell due: earlier ones start first.
type dueEnv struct {
	id string
	at time.Time
	// slot and first say which of the two reasons are due: the scheduled slot, the first pass.
	slot, first bool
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

	// An environment seen for the first time with scanning on and no result of its own is an install, an
	// upgrade or a restore (D-19): its first pass does not wait for the slot. Counting is I/O, so it is done
	// before the lock is taken.
	p.mu.Lock()
	p.init()
	var fresh []string
	for _, id := range ids {
		if p.states[id] == nil && p.Policy.Effective(id).Enabled {
			fresh = append(fresh, id)
		}
	}
	p.mu.Unlock()
	empty := make(map[string]bool, len(fresh))
	for _, id := range fresh {
		n, err := p.Store.CountFromEnv(ctx, id)
		if err != nil {
			if ctx.Err() == nil {
				p.log().Warn("the scan scheduler could not count the results of an environment", "environment", id, "error", err)
			}
			continue
		}
		empty[id] = n == 0
	}

	// Busy reads other subsystems, so it is asked before the lock is taken.
	busy := make(map[string]bool, len(ids))
	if p.Busy != nil {
		for _, id := range ids {
			if p.Policy.Effective(id).Enabled {
				busy[id] = p.Busy(id)
			}
		}
	}

	var started []string
	func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		started = p.look(ctx, ids, busy, empty, now)
	}()
	if p.Started != nil {
		for _, id := range started {
			p.Started(id)
		}
	}
}

// look works out the slot of each environment that has none or whose schedule changed and starts the pass of
// those that are due and not held back, with the mutex held. It returns the environments whose pass it started.
func (p *Periodic) look(ctx context.Context, ids []string, busy, empty map[string]bool, now time.Time) []string {
	listed := make(map[string]bool, len(ids))
	for _, id := range ids {
		listed[id] = true
	}
	for id := range p.states {
		if !listed[id] {
			delete(p.states, id)
		}
	}
	var due []dueEnv
	for _, id := range ids {
		pol := p.Policy.Effective(id)
		if !pol.Enabled {
			delete(p.states, id)
			continue
		}
		st := p.states[id]
		if st == nil {
			st = &envState{}
			p.states[id] = st
			if empty[id] {
				st.first = now.Add(p.jitter(id, pol.Schedule, now))
			}
		}
		slotDue := false
		if st.spec != pol.Schedule || st.at.IsZero() {
			// First sight, or the schedule was changed: the next pass is the next slot from now.
			at, err := schedule.NextRun(pol.Schedule, id, now, p.loc(), MinInterval)
			if err != nil || at.IsZero() {
				p.log().Warn("an environment's scan schedule cannot be used, so it will not be scanned on schedule", "environment", id, "schedule", pol.Schedule, "error", err)
				st.spec, st.at = pol.Schedule, time.Time{}
			} else {
				st.spec, st.at = pol.Schedule, at
			}
		} else {
			slotDue = !now.Before(st.at)
		}
		firstDue := !st.first.IsZero() && !now.Before(st.first)
		if slotDue || firstDue {
			// A pass does not start on top of a janitor run or an update check of its environment. It is held
			// until that ends, and then starts after its own jitter, not at once (D-18).
			switch {
			case busy[id]:
				st.held, st.ready = true, time.Time{}
				continue
			case st.held:
				if st.ready.IsZero() {
					st.ready = now.Add(p.jitter(id, pol.Schedule, now))
				}
				if now.Before(st.ready) {
					continue
				}
			}
		}
		switch {
		case slotDue && firstDue:
			at := st.at
			if st.first.Before(at) {
				at = st.first
			}
			due = append(due, dueEnv{id: id, at: at, slot: true, first: true})
		case slotDue:
			due = append(due, dueEnv{id: id, at: st.at, slot: true})
		case firstDue:
			due = append(due, dueEnv{id: id, at: st.first, first: true})
		}
	}
	return p.startDue(ctx, due, now)
}

// advance moves the slot of an environment to the next one after now, with the mutex held. It is from now,
// never from the slot: a pass that was late is not followed at once by a catch-up.
func (p *Periodic) advance(id string, now time.Time) {
	st := p.states[id]
	if at, err := schedule.NextRun(st.spec, id, now, p.loc(), MinInterval); err == nil && !at.IsZero() {
		st.at = at
	} else {
		st.at = time.Time{}
	}
}

// startDue starts the pass of the due environments, earliest first, with the mutex held. With
// MaxConcurrentPasses passes going the others stay due and start on a later tick. An environment whose last
// pass is still going misses this one instead of being scanned twice at once.
func (p *Periodic) startDue(ctx context.Context, due []dueEnv, now time.Time) (started []string) {
	slices.SortFunc(due, func(a, b dueEnv) int {
		if c := a.at.Compare(b.at); c != 0 {
			return c
		}
		return strings.Compare(a.id, b.id)
	})
	for _, d := range due {
		st := p.states[d.id]
		if p.running[d.id] {
			p.log().Warn("an environment's scan pass is still working, so this scheduled pass is skipped", "environment", d.id)
			p.consume(d, st, now)
			continue
		}
		if len(p.running) >= MaxConcurrentPasses {
			continue
		}
		p.consume(d, st, now)
		id := d.id
		started = append(started, id)
		p.running[id] = true
		p.wg.Go(func() {
			complete := false
			defer func() {
				p.mu.Lock()
				delete(p.running, id)
				p.mu.Unlock()
				if p.PassDone != nil && ctx.Err() == nil {
					p.PassDone(id, complete)
				}
				if p.Ended != nil {
					p.Ended([]string{id})
				}
			}()
			complete = p.pass(ctx, id)
		})
	}
	return started
}

// consume takes what made an environment due: the slot moves on, the first pass is done and nothing is held.
func (p *Periodic) consume(d dueEnv, st *envState, now time.Time) {
	st.held, st.ready = false, time.Time{}
	if d.slot {
		p.advance(d.id, now)
	}
	if d.first {
		st.first = time.Time{}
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

// content is what one or more holders of an environment hold that has one identity: a known key, or the hint
// of content whose key is not known yet (D-04). A held image is a holder's inspect ID, and two holders may
// hold the same content.
type content struct {
	target  Target
	holders []Holder
	// used is true when a container that is not dead uses the content on any of its holders.
	used bool
}

// pass is one environment's pass (D-18): it submits the content that is held, used and due, stamps what it
// saw, and waits until every item it submitted has ended. It reports whether the pass was complete: the holders were
// listed and every item it queued reached an end before ctx did (D-16a).
func (p *Periodic) pass(ctx context.Context, envID string) bool {
	pol := p.Policy.Effective(envID)
	if !pol.Enabled {
		return false
	}
	holders, err := p.Holders.Holders(ctx, envID)
	if err != nil {
		if ctx.Err() == nil {
			p.log().Warn("the scan pass could not list the holders of an environment", "environment", envID, "error", err)
		}
		return false
	}
	now := p.clock().Now()
	scope := ScopeShared
	if !pol.ShareResults {
		scope = Scope(envID)
	}

	// Group what is held by content. A holder reached only through the local socket has no agent to scan from:
	// its state is computed live by the read API (SCAN-06).
	var groups []*content
	byContent := map[string]*content{}
	var aliases []AliasRef
	for _, h := range holders {
		if h.Local {
			continue
		}
		k, known, err := p.Service.ResolveHolder(ctx, envID, h)
		if err != nil {
			if ctx.Err() == nil {
				p.log().Warn("the scan pass could not resolve what a node holds", "environment", envID, "error", err)
			}
			continue
		}
		var t Target
		switch {
		case known:
			t = Target{Key: &k}
		case h.Hint != "":
			t = Target{Hint: h.Hint}
		}
		if h.InspectID != "" && h.Platform != "" {
			for _, sc := range readScopes(envID) {
				aliases = append(aliases, AliasRef{Scope: sc, InspectID: h.InspectID, Platform: h.Platform})
			}
		}
		id := t.Content()
		if id == "" {
			continue
		}
		g := byContent[id]
		if g == nil {
			g = &content{target: t}
			byContent[id] = g
			groups = append(groups, g)
		}
		g.holders = append(g.holders, h)
		g.used = g.used || h.Used
	}

	var results []ResultRef
	var failures []FailureRef
	var reqs []Request
	for _, g := range groups {
		for _, h := range g.holders {
			if g.target.Key == nil && h.InspectID != "" && h.Platform != "" {
				failures = append(failures, FailureRef{Scope: scope, InspectID: h.InspectID, Platform: h.Platform})
			}
		}
		if g.target.Key != nil {
			for _, sc := range readScopes(envID) {
				results = append(results, ResultRef{Key: *g.target.Key, Scope: sc})
			}
		}
		if !g.used {
			continue
		}
		due, err := p.due(ctx, envID, scope, pol, g, now)
		if err != nil {
			if ctx.Err() == nil {
				p.log().Warn("the scan pass could not read what an environment has scanned", "environment", envID, "error", err)
			}
			continue
		}
		if due {
			reqs = append(reqs, Request{Target: g.target, Scope: scope, EnvID: envID, Priority: PriorityPeriodic, Mode: ModeScan})
		}
	}

	// The pass saw every key the environment holds, used or not, which keeps what is stored for it from the
	// 30 day GC (D-25).
	if err := p.Store.TouchSeen(ctx, results, aliases, failures, now); err != nil && ctx.Err() == nil {
		p.log().Warn("the scan pass could not stamp what it saw", "environment", envID, "error", err)
	}

	items := newPassItems()
	var subs []submitted
	for _, req := range reqs {
		req.Waiter = Waiter{EnvID: envID, Notify: func(e Event) {
			if e.Kind == EventOutcome {
				items.release()
			}
		}}
		items.add()
		id := p.Service.Submit(req)
		if id != 0 {
			subs = append(subs, submitted{id: ItemIDOf(req), waiterID: id})
		}
		if p.Submitted != nil {
			p.Submitted(req, id)
		}
	}
	items.release()

	select {
	case <-items.done:
		return true
	case <-ctx.Done():
		for _, s := range subs {
			p.Service.Cancel(s.id, s.waiterID)
		}
		return false
	}
}

// agentFacts are the facts of the first holder whose agent has reported any.
func (p *Periodic) agentFacts(hs []Holder) (AgentFacts, bool) {
	for _, h := range hs {
		if h.AgentID == "" {
			continue
		}
		if f, ok := p.Service.factsOf(h.AgentID); ok {
			return f, true
		}
	}
	return AgentFacts{}, false
}

// due reports whether the content is due a full scan now (D-18, D-11, D-15), by one of: no result yet in what
// the environment may read; a failed attempt that is out of its backoff; a stored result whose scanner version
// differs from the holder agent's current one (at most once per key a day, measured from its last scan), whose inventory is missing while
// its DB build is older than the mirror's (a re-match needs the inventory), or whose source was revoked. A
// result that a re-match would bring up to date is not due: D-10 owns re-matches.
func (p *Periodic) due(ctx context.Context, envID string, scope Scope, pol Policy, g *content, now time.Time) (bool, error) {
	facts, haveFacts := p.agentFacts(g.holders)
	current, agentSchema, wantSchema := "", 0, 0
	if haveFacts {
		current, agentSchema, wantSchema = facts.Facts.ScannerVersion, facts.DBSchema, facts.Facts.DBSyncSchema
	}
	limits := LimitsString(pol.Limits)

	if g.target.Key == nil {
		// Content whose key is not known: it is due when any of its holders has no backoff row or is out of it.
		for _, h := range g.holders {
			if h.InspectID == "" || h.Platform == "" {
				continue
			}
			f, ok, err := p.Store.FailureFor(ctx, scope, h.InspectID, h.Platform)
			if err != nil {
				return false, err
			}
			if !ok || Due(DueInput{
				Code: f.Code, Attempts: f.Attempts, NextAttempt: f.Next, ScannerVersion: f.ScannerVersion, Limits: f.Limits,
				CurrentScannerVersion: current, CurrentLimits: limits, AgentSchema: agentSchema, WantSchema: wantSchema, Now: now,
			}) {
				return true, nil
			}
		}
		return false, nil
	}

	k := *g.target.Key
	res, found, err := p.Store.ReadResult(ctx, k, envID)
	if err != nil {
		return false, err
	}
	if !found {
		return true, nil
	}
	outOfBackoff := res.LastError == "" || Due(DueInput{
		Code: res.LastError, Attempts: res.Attempts, NextAttempt: res.NextAttemptAt,
		ScannerVersion: res.BackoffScannerVersion, Limits: res.BackoffLimits,
		CurrentScannerVersion: current, CurrentLimits: limits, AgentSchema: agentSchema, WantSchema: wantSchema, Now: now,
	})
	if res.Status != StatusScanned {
		return outOfBackoff, nil
	}

	versionChanged := current != "" && res.Source.ScannerVersion != current
	noInventory := false
	if p.Service.Mirror != nil {
		if built, ok := p.Service.Mirror(res.DBSchema); ok && BuildTime(res.DBBuiltAt).Before(BuildTime(built)) {
			_, _, has, err := p.Store.Inventory(ctx, res.ID)
			if err != nil {
				return false, err
			}
			noInventory = !has
		}
	}
	switch {
	case !outOfBackoff:
		return false, nil
	case res.SourceRevoked || noInventory:
		return true, nil
	case versionChanged:
		// At most once per key a day: the last scan of the key is what says when it was last done.
		return now.Sub(res.ScannedAt) >= versionRescanGap, nil
	}
	return false, nil
}
