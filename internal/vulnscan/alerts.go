// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"log/slog"
	"time"

	"github.com/ianglennon/tierplan/internal/stackops"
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
	// FirstPass, when set, asks for a pass of an environment. An upgrade marker whose baseline cannot close because the holder
	// set is incomplete asks for one, once per process.
	FirstPass func(envID string)
	// Reconciled, when set, is told the outcome of each reconcile the loop ran. A test waits on it instead of on a length of
	// time.
	Reconciled func(envID string, err error)
}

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
		return nil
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
	for _, img := range held.Images {
		repos := identityRepos(img)
		for _, k := range repos {
			ev.Held[k] = true
			if !img.Usable {
				unevidenced[k] = true
			}
		}
		if !img.Usable {
			continue
		}
		eval, fs, err := r.Viewer.Evaluate(ctx, img, rules)
		if err != nil {
			return err
		}
		for i, f := range fs {
			v := eval.Verdicts[i]
			if !v.Notify {
				continue
			}
			for _, k := range repos {
				counting = append(counting, Counting{
					Identity: Identity{Repository: k, VulnID: f.ID, Pkg: f.Pkg}, Tenths: v.Score.Tenths, Fixable: v.Fixable,
				})
			}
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
	return r.Store.Apply(ctx, envID, PlanLedger(counting, ledger, ev, baselining, now))
}
