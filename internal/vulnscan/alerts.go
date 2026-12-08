// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/vulns"
)

// The ledger reconciler (Phase 33, D-16, D-16a). It gathers what counts against each scanning environment's notify
// threshold, what the ledger holds and what is known of the images that hold the findings, plans with PlanLedger and
// applies the plan. This is where "raise once per crossing" happens: the bell only reads what is written here.

// Reconciler keeps the findings ledger of the environments that scan in step with what they hold.
type Reconciler struct {
	// Viewer reads the held images, the rules and the findings.
	Viewer *Viewer
	// Store is the ledger, the baseline markers and the mutes.
	Store *AlertStore
	// Policy says which environments scan.
	Policy *PolicyCache
	// Clock is the time of crossings and of the coalescing timer. Nil is the wall clock.
	Clock stackops.Clock
	// Coalesce is how long kicks of one environment are gathered into one reconcile (DefaultAlertCoalesce).
	Coalesce time.Duration
	// Log receives a reconcile that failed. Nil means slog.Default().
	Log *slog.Logger
	// FirstPass, when set, asks for a pass of an environment. An environment whose baseline is open with no pass end in hand
	// (a restart lost it, or an upgrade marker's holder set is incomplete) asks for one, once per process.
	FirstPass func(envID string)
	// Reconciled, when set, is told the outcome of each reconcile the loop ran. A test waits on it instead of on a length of
	// time.
	Reconciled func(envID string, err error)

	mu         sync.Mutex
	firstAsked map[string]bool
	// sources is, for each environment, the distinct repository sets of the usable images that produced each counting
	// identity at its last successful reconcile (D-10). The bell's read-time rule matches ignores against these sets.
	sources map[string]map[Identity][][]string
	// pending are the environments waiting for a reconcile, true when a pass of the environment has ended; all is set when
	// every scanning environment is waiting.
	pending map[string]bool
	all     bool
	wake    chan struct{}
}

// DefaultAlertCoalesce is how long the kicks of one environment are gathered into one reconcile: within the one-minute
// bound of the bell, and long enough that a burst of scan results is one reconcile (T-33-27).
const DefaultAlertCoalesce = 30 * time.Second

func (r *Reconciler) clock() stackops.Clock {
	if r.Clock == nil {
		return stackops.RealClock()
	}
	return r.Clock
}

// identityRepos are the repositories an image's findings are written under: its own, or "" for an image with no name. The
// counting identities and the evidence share this one helper, so they can never disagree about an unnamed image.
func identityRepos(img HeldImage) []string {
	if len(img.Repositories) == 0 {
		return []string{""}
	}
	return img.Repositories
}

// ReconcileEnv brings the ledger of one environment up to date with what it holds now. passComplete is true when the
// environment's first pass has ended. A snapshot, evaluation or store error returns before anything is written.
func (r *Reconciler) ReconcileEnv(ctx context.Context, envID string, passComplete bool) error {
	if !r.Policy.Effective(envID).Enabled {
		// An environment that has a marker records when scanning went off; nothing else is written, and the ledger is kept
		// for when it comes back.
		return r.Store.MarkScanningOff(ctx, envID, r.clock().Now())
	}
	held, err := r.Viewer.Held(ctx, envID)
	if err != nil {
		return err
	}
	rules, err := r.Viewer.Rules(ctx, envID)
	if err != nil {
		return err
	}

	ev := Evidence{Complete: held.Complete, Held: map[string]bool{}, Evidenced: map[string]bool{}}
	unevidenced := map[string]bool{}
	var counting []Counting
	sources := map[Identity][][]string{}
	imagesCounting := 0
	for _, img := range held.Images {
		repos := identityRepos(img)
		for _, k := range repos {
			ev.Held[k] = true
			// An unused image counts toward nothing, so its findings are known not to count whether or not it has a
			// result: only a used image with no usable result leaves its repositories unevidenced.
			if img.Used && !img.Usable {
				unevidenced[k] = true
			}
		}
		// Only an image a container uses counts (D-24). The periodic pass scans used images only (32 D-18), so the
		// baseline covers only those; an image that just sits on a node would otherwise raise its old findings as new
		// the first time an on-demand scan reaches it. It raises when a container starts using it.
		if !img.Used || !img.Usable {
			continue
		}
		eval, fs, err := r.Viewer.Evaluate(ctx, img, rules)
		if err != nil {
			return err
		}
		counts := false
		for i, f := range fs {
			v := eval.Verdicts[i]
			if !v.Notify {
				continue
			}
			counts = true
			for _, k := range repos {
				id := Identity{Repository: k, VulnID: f.ID, Pkg: f.Pkg}
				counting = append(counting, Counting{Identity: id, Tenths: v.Score.Tenths, Fixable: v.Fixable})
				if !slices.ContainsFunc(sources[id], func(set []string) bool { return slices.Equal(set, img.Repositories) }) {
					sources[id] = append(sources[id], img.Repositories)
				}
			}
		}
		if counts {
			imagesCounting++
		}
	}
	for k := range ev.Held {
		ev.Evidenced[k] = !unevidenced[k]
	}

	now := r.clock().Now()
	marker, err := r.Store.EnsureMarker(ctx, envID, now)
	if err != nil {
		return err
	}
	ledger, err := r.Store.Ledger(ctx, envID)
	if err != nil {
		return err
	}
	baselining := marker.BaselinedAt.IsZero()
	if err := r.Store.Apply(ctx, envID, PlanLedger(counting, ledger, ev, baselining, now)); err != nil {
		return err
	}
	r.recordSources(envID, sources)
	if !baselining {
		return nil
	}

	// The baseline (D-16a) ends with the environment's first ended pass. Held.Complete is never required for that: a node
	// that stays unreachable must not keep the environment baselining, or every later crossing would be written baseline
	// and never reach the bell (T-33-40). An upgrade marker has no first pass coming (32 D-19 starts none at boot), so it
	// ends at the first reconcile that sees the whole environment.
	if passComplete || (marker.Upgrade && held.Complete) {
		_, err := r.Store.CloseBaseline(ctx, envID, now, baselineOf(counting, imagesCounting))
		return err
	}
	// A baseline that is still open here has no pass-ended signal in hand. The signal lives in memory, so a restart in the
	// middle of the first pass loses it for good; ask for one pass of the environment, once per process, so that a pass
	// that ends complete follows. A marker the reconciler created with the first pass still running, and an upgrade marker
	// whose holder set is incomplete, both come here. Periodic only schedules the pass within its jitter, so asking again
	// for one that is already coming does no harm.
	if (!marker.Upgrade || !held.Complete) && r.FirstPass != nil && r.askedFirstPass(envID) {
		r.FirstPass(envID)
	}
	return nil
}

// recordSources replaces the sources index of the environment whole.
func (r *Reconciler) recordSources(envID string, sources map[Identity][][]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sources == nil {
		r.sources = map[string]map[Identity][][]string{}
	}
	r.sources[envID] = sources
}

// sourcesOf are the recorded repository sets of one identity, nil when none were recorded.
func (r *Reconciler) sourcesOf(envID string, id Identity) [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sources[envID][id]
}

// askedFirstPass records that the environment's first pass is being asked for and reports whether this is the first time in
// this process.
func (r *Reconciler) askedFirstPass(envID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.firstAsked[envID] {
		return false
	}
	if r.firstAsked == nil {
		r.firstAsked = map[string]bool{}
	}
	r.firstAsked[envID] = true
	return true
}

// baselineOf counts the identities that count, merged as PlanLedger merges them, by the band of their score.
func baselineOf(counting []Counting, images int) envs.VulnBaselineCounts {
	merged := map[Identity]int{}
	for _, c := range counting {
		merged[c.Identity] = max(merged[c.Identity], c.Tenths)
	}
	out := envs.VulnBaselineCounts{Images: images}
	for _, tenths := range merged {
		switch vulns.BandOf(tenths) {
		case vulns.BandCritical:
			out.Critical++
		case vulns.BandHigh:
			out.High++
		case vulns.BandMedium:
			out.Medium++
		case vulns.BandLow:
			out.Low++
		}
	}
	return out
}

// wakeCh is the channel Kick signals, created on first use.
func (r *Reconciler) wakeCh() chan struct{} {
	if r.wake == nil {
		r.wake = make(chan struct{}, 1)
	}
	return r.wake
}

// record notes a pending reconcile and wakes the loop. It never blocks: a signal already waiting is enough.
func (r *Reconciler) record(envID string, all, passComplete bool) {
	r.mu.Lock()
	if all {
		r.all = true
	} else {
		if r.pending == nil {
			r.pending = map[string]bool{}
		}
		r.pending[envID] = r.pending[envID] || passComplete
	}
	wake := r.wakeCh()
	r.mu.Unlock()
	select {
	case wake <- struct{}{}:
	default:
	}
}

// Kick asks for a reconcile of the environment. It never blocks.
func (r *Reconciler) Kick(envID string) { r.record(envID, false, false) }

// KickAll asks for a reconcile of every environment that scans. It never blocks.
func (r *Reconciler) KickAll() { r.record("", true, false) }

// PassDone tells the reconciler that a pass of the environment ended, and whether it was a complete one (PassDone(envID,
// true) is what closes a baseline). It never blocks.
func (r *Reconciler) PassDone(envID string, complete bool) { r.record(envID, false, complete) }

// take empties the pending set. An all-environments entry is expanded here, with the environments that scan at this
// moment; the result is by environment ID.
func (r *Reconciler) take() map[string]bool {
	r.mu.Lock()
	pending, all := r.pending, r.all
	r.pending, r.all = nil, false
	r.mu.Unlock()
	if all {
		if pending == nil {
			pending = map[string]bool{}
		}
		for _, id := range r.Policy.EnabledEnvs() {
			if _, ok := pending[id]; !ok {
				pending[id] = false
			}
		}
	}
	return pending
}

func (r *Reconciler) hasPending() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.all || len(r.pending) > 0
}

// Run reconciles until ctx ends. It starts with a KickAll, so that every scanning environment, an upgraded one first of
// all, is reconciled one coalesce after start. Then each kick starts a window of Coalesce, and the environments kicked in
// it are reconciled one at a time, in environment-ID order (T-33-27).
func (r *Reconciler) Run(ctx context.Context) {
	r.KickAll()
	r.mu.Lock()
	wake := r.wakeCh()
	r.mu.Unlock()
	coalesce := r.Coalesce
	if coalesce <= 0 {
		coalesce = DefaultAlertCoalesce
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-wake:
		}
		if !r.hasPending() { // a signal left over from kicks an earlier round took
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-r.clock().After(coalesce):
		}
		pending := r.take()
		ids := make([]string, 0, len(pending))
		for id := range pending {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		for _, id := range ids {
			if ctx.Err() != nil {
				return
			}
			err := r.ReconcileEnv(ctx, id, pending[id])
			if err != nil && ctx.Err() == nil {
				r.log().Error("the findings ledger could not be reconciled", "env", id, "error", err)
				// A failed reconcile must never drop "the first pass ended": that flag lives only in the pending map, which
				// take emptied. Queue the environment again, keeping the flag, and wake the loop for the next round.
				r.record(id, false, pending[id])
			}
			if r.Reconciled != nil {
				r.Reconciled(id, err)
			}
		}
	}
}

func (r *Reconciler) log() *slog.Logger {
	if r.Log == nil {
		return slog.Default()
	}
	return r.Log
}
