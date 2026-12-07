// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"log/slog"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/ianglennon/tierplan/internal/stackops"
)

// The re-match after a DB promotion (FIND-04, D-10). A promoted DB makes every stored result matched against an
// older one due a re-evaluation of its stored inventory, with no export and no pull. The scheduler picks the due
// results, spreads their start over an hour across the environments that produced them, and submits each at the
// lowest priority in the scope its result is readable in. The queue's caps give the rest of the pacing (the
// global re-match concurrency and one re-match per agent), and the 24 hour gap per key is the query's.

const (
	// DefaultRematchWindow is how long after a promotion the re-matches are spread over (D-10).
	DefaultRematchWindow = time.Hour
	// rematchGap is how long after a key was re-matched it is due again (D-10): at most one a day.
	rematchGap = 24 * time.Hour
	// rematchBatch bounds how many due results one promotion schedules; the rest are due at the next one.
	rematchBatch = 10000
)

// Rematch schedules the re-matches that follow a DB promotion. Wire OnPromote after the mirror's other
// promotion hooks (it never replaces one) and run Run for the life of the server.
type Rematch struct {
	// Service takes the re-matches and gives the mirror's build.
	Service *Service
	// Store is where the due results and their inventories are read.
	Store *Store
	// Policy says which environments may produce a result (D-03).
	Policy *PolicyCache
	// Clock is the clock the spread is on. Nil means the wall clock.
	Clock stackops.Clock
	// Rand picks in [0, n) for the offset inside a slot. Nil means math/rand/v2. A test passes its own.
	Rand func(n int64) int64
	// Window is how long the spread lasts. Zero means DefaultRematchWindow.
	Window time.Duration
	// Log receives what the scheduler could not do. Nil means slog.Default().
	Log *slog.Logger
	// Ended, when set, is called whenever the scheduler goes idle after work: a promotion that left nothing to
	// do, or the end of the last item it had submitted (a fallback full scan included). It is the seam a test
	// waits on instead of sleeping.
	Ended func()

	once sync.Once
	sig  chan struct{}

	mu sync.Mutex
	// schemas are the DB schemas promoted since the loop last looked.
	schemas map[int]bool
	// pending are the re-matches that have not started, in start order.
	pending []rematchSlot
	// outstanding counts what has been taken off pending and has not ended: one token for each entry while
	// it is being submitted, then one for each request, and one for each fallback scan.
	outstanding int
}

// rematchSlot is one key waiting for its start time.
type rematchSlot struct {
	ref   ResultRef
	at    time.Time
	build time.Time
}

func (r *Rematch) init() {
	r.once.Do(func() { r.sig = make(chan struct{}, 1) })
}

func (r *Rematch) clock() stackops.Clock {
	if r.Clock != nil {
		return r.Clock
	}
	return stackops.RealClock()
}

func (r *Rematch) window() time.Duration {
	if r.Window > 0 {
		return r.Window
	}
	return DefaultRematchWindow
}

func (r *Rematch) log() *slog.Logger {
	if r.Log != nil {
		return r.Log
	}
	return slog.Default()
}

func (r *Rematch) rand(n int64) int64 {
	if n <= 0 {
		return 0
	}
	if r.Rand != nil {
		return r.Rand(n)
	}
	return rand.Int64N(n) //nolint:gosec // G404: an offset that spreads start times, not a secret
}

// OnPromote is the mirror's hook for a promoted DB of a schema. It records the schema, wakes the loop and
// returns at once: the mirror's goroutine does none of the work.
func (r *Rematch) OnPromote(schema int) {
	r.init()
	r.mu.Lock()
	if r.schemas == nil {
		r.schemas = map[int]bool{}
	}
	r.schemas[schema] = true
	r.mu.Unlock()
	select {
	case r.sig <- struct{}{}:
	default:
	}
}

// Run schedules and starts the re-matches until ctx ends. It waits on the promotion signal and on the clock
// only; the items it submits end on the scan service's goroutines.
func (r *Rematch) Run(ctx context.Context) {
	r.init()
	var timer <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.sig:
			r.plan(ctx)
		case <-timer:
		}
		r.startDue(ctx)
		// Whatever woke the loop, the one timer that matters is the next start; an earlier one is left to lapse
		// unread.
		timer = nil
		if next, ok := r.next(); ok {
			timer = r.clock().After(max(next.Sub(r.clock().Now()), 0))
		}
	}
}

// next is the start time of the first pending re-match.
func (r *Rematch) next() (time.Time, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.pending) == 0 {
		return time.Time{}, false
	}
	return r.pending[0].at, true
}

// plan lists the results a promotion made due and gives each its start time. It replaces what was pending: a
// result that is still due is listed again, and one a later promotion made stale is not scheduled twice.
func (r *Rematch) plan(ctx context.Context) {
	r.mu.Lock()
	schemas := slices.Sorted(func(yield func(int) bool) {
		for s := range r.schemas {
			if !yield(s) {
				return
			}
		}
	})
	clear(r.schemas)
	r.mu.Unlock()

	var build time.Time
	if r.Service.Mirror != nil {
		for _, s := range schemas {
			if b, ok := r.Service.Mirror(s); ok && b.After(build) {
				build = b
			}
		}
	}
	var slots []rematchSlot
	if !build.IsZero() {
		now := r.clock().Now()
		due, err := r.Store.DueRematch(ctx, build, now.Add(-rematchGap), rematchBatch)
		if err != nil {
			if ctx.Err() == nil {
				r.log().Warn("could not list the results due a re-match", "err", err)
			}
		} else {
			slots = r.schedule(ctx, now, build, due)
		}
	}
	r.mu.Lock()
	r.pending = slots
	r.mu.Unlock()
	r.endedIfIdle()
}

// schedule keeps the due results that have an inventory (a result without one is the periodic pass's, D-11) and
// gives them start times: taken round-robin across the environments that produced them, evenly spaced over the
// window, each with a random offset inside its own slot, so no environment gets a burst and the starts strictly
// increase.
func (r *Rematch) schedule(ctx context.Context, now, build time.Time, due []Result) []rematchSlot {
	byEnv := map[string][]Result{}
	for _, res := range due {
		has, err := r.Store.HasInventory(ctx, res.ID)
		if err != nil {
			if ctx.Err() == nil {
				r.log().Warn("could not check a result's inventory", "err", err)
			}
			continue
		}
		if has {
			byEnv[res.Source.EnvID] = append(byEnv[res.Source.EnvID], res)
		}
	}
	envs := make([]string, 0, len(byEnv))
	for env := range byEnv {
		envs = append(envs, env)
	}
	slices.Sort(envs)
	var order []Result
	for took := true; took; {
		took = false
		for _, env := range envs {
			if q := byEnv[env]; len(q) > 0 {
				order, byEnv[env], took = append(order, q[0]), q[1:], true
			}
		}
	}
	n := len(order)
	if n == 0 {
		return nil
	}
	w := r.window()
	width := w / time.Duration(n)
	out := make([]rematchSlot, 0, n)
	for i, res := range order {
		at := now.Add(time.Duration(int64(w) * int64(i) / int64(n)))
		at = at.Add(time.Duration(r.rand(int64(width))))
		out = append(out, rematchSlot{ref: ResultRef{Key: res.Key, Scope: res.Scope}, at: at, build: build})
	}
	return out
}

// startDue submits every pending re-match whose start time has come.
func (r *Rematch) startDue(ctx context.Context) {
	now := r.clock().Now()
	r.mu.Lock()
	i := 0
	for i < len(r.pending) && !r.pending[i].at.After(now) {
		i++
	}
	due := slices.Clone(r.pending[:i])
	r.pending = slices.Delete(r.pending, 0, i)
	r.outstanding += len(due)
	r.mu.Unlock()
	for _, s := range due {
		r.start(ctx, s, now)
		r.finish()
	}
}

// start submits one key in the scope of its result: for a shared result one request for each environment that
// scans and shares its results (they join into one item), for an environment's own result one for that
// environment. A key no environment can re-match in is marked as waiting for a current DB (D-10a).
func (r *Rematch) start(ctx context.Context, s rematchSlot, now time.Time) {
	res, ok, err := r.Store.ResultFor(ctx, s.ref.Key, s.ref.Scope)
	if err != nil {
		if ctx.Err() == nil {
			r.log().Warn("could not read a result to re-match", "err", err)
		}
		return
	}
	// A scan or a re-match since the plan made it current: nothing to do. A result whose source was revoked since
	// the plan is due a full scan (D-11.3), never a re-match of the inventory the revoked agent produced.
	if !ok || res.Status != StatusScanned || res.SourceRevoked || !res.DBBuiltAt.Before(s.build) || res.LastRematchAt.After(now.Add(-rematchGap)) {
		return
	}
	envs := r.readers(s.ref)
	if len(envs) == 0 {
		if err := r.Store.SetStaleDB(ctx, s.ref, true); err != nil && ctx.Err() == nil {
			r.log().Warn("could not mark a result as waiting for a current DB", "err", err)
		}
		return
	}
	for _, env := range envs {
		k := s.ref.Key
		r.add(1)
		r.Service.Submit(Request{
			Target: Target{Key: &k}, Scope: s.ref.Scope, EnvID: env, Priority: PriorityRematch, Mode: ModeRematch,
			Waiter: Waiter{EnvID: env, Notify: r.rematchNotify(ctx, s.ref, env)},
		})
	}
}

// readers are the environments a re-match of the result may be submitted for (D-03, T-32-32): for a shared
// result those that scan and share their results, for an environment's own result that environment if it scans.
// An inventory never goes to an environment that may not read the result.
func (r *Rematch) readers(ref ResultRef) []string {
	if r.Policy == nil {
		return nil
	}
	if ref.Scope != ScopeShared {
		env := string(ref.Scope)
		if r.Policy.Effective(env).Enabled {
			return []string{env}
		}
		return nil
	}
	var out []string
	for _, env := range r.Policy.EnabledEnvs() {
		if r.Policy.Effective(env).ShareResults {
			out = append(out, env)
		}
	}
	return out
}

// rematchNotify is the waiter of a re-match request. A re-match no holder can do (rematch_unsupported: the
// agents predate it, or the inventory is gone) becomes a full scan at periodic priority in the same scope,
// inside the same paced stream (D-08). A re-match that was tried and failed, or that ended against an older DB
// than the result's, uses up the key's one re-match of the day like a successful one (D-10).
func (r *Rematch) rematchNotify(ctx context.Context, ref ResultRef, env string) func(Event) {
	return func(e Event) {
		if e.Kind != EventOutcome {
			return
		}
		if e.Outcome.State == StateFailed || e.Outcome.State == StateSkipped && e.Outcome.Code == CodeStaleDB {
			if err := r.Store.SetRematched(ctx, ref, r.clock().Now()); err != nil && ctx.Err() == nil {
				r.log().Warn("could not pace a re-match that produced no result", "err", err)
			}
		}
		if e.Outcome.Code == ReasonRematchUnsupported {
			k := ref.Key
			r.add(1)
			r.Service.Submit(Request{
				Target: Target{Key: &k}, Scope: ref.Scope, EnvID: env, Priority: PriorityPeriodic, Mode: ModeScan,
				Waiter: Waiter{EnvID: env, Notify: r.scanNotify},
			})
		}
		r.finish()
	}
}

// scanNotify is the waiter of a fallback full scan.
func (r *Rematch) scanNotify(e Event) {
	if e.Kind == EventOutcome {
		r.finish()
	}
}

func (r *Rematch) add(n int) {
	r.mu.Lock()
	r.outstanding += n
	r.mu.Unlock()
}

// finish ends one outstanding unit and, when it was the last, tells Ended.
func (r *Rematch) finish() {
	r.mu.Lock()
	r.outstanding--
	idle := r.outstanding == 0 && len(r.pending) == 0
	r.mu.Unlock()
	if idle && r.Ended != nil {
		r.Ended()
	}
}

// endedIfIdle tells Ended when there is nothing pending and nothing outstanding.
func (r *Rematch) endedIfIdle() {
	r.mu.Lock()
	idle := r.outstanding == 0 && len(r.pending) == 0
	r.mu.Unlock()
	if idle && r.Ended != nil {
		r.Ended()
	}
}
