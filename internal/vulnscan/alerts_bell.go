// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"time"

	"github.com/ianglennon/tierplan/internal/envs"
)

// BellFacts is AlertStore.BellFacts with the rules of the moment applied to each environment's new identities (SC4, D-12).
// The ledger records what was raised and is reconciled on a 30-second coalesce, while an ignore, or a raised notify
// threshold, must stop counting toward the bell at once, with no rescan and no reconcile; so an identity is left out of New
// when its score is below the environment's effective NotifyMin, or when an active ignore of that environment matches it
// (see hidden). The ledger itself is untouched: the identity stays active there, and comes back at the read where the
// ignore expires or the threshold is lowered again. Mutes already come from the store at each call (D-16b), and Muted,
// BaselinedAt and Baseline pass through unchanged.
//
// Rules are read once for each environment that has new identities, and only for that environment (D-17). A rules read that
// fails is logged and empties that environment's New only. A bell read never lists holders and never reads findings.
func (r *Reconciler) BellFacts(ctx context.Context, since time.Time) (map[string]envs.VulnFindingFacts, error) {
	facts, err := r.Store.BellFacts(ctx, since)
	if err != nil {
		return nil, err
	}
	for envID, f := range facts {
		if len(f.New) == 0 {
			continue
		}
		rules, err := r.Viewer.Rules(ctx, envID)
		if err != nil {
			r.log().Error("the rules of an environment could not be read for the bell", "env", envID, "error", err)
			f.New = nil
			facts[envID] = f
			continue
		}
		kept := make([]envs.VulnFindingIdentity, 0, len(f.New))
		for _, id := range f.New {
			if id.Tenths < rules.Thresholds.NotifyMin || r.hidden(envID, rules, id) {
				continue
			}
			kept = append(kept, id)
		}
		f.New = kept
		facts[envID] = f
	}
	return facts, nil
}

// hidden reports whether the identity is hidden by an active ignore of the environment. An image held under two names
// produces the identity of each name, and an ignore of one name must hide both (D-10, "matched by either"), so an identity
// is hidden only when every recorded set of repositories of the images that produced it is matched by the ignores; one
// unmatched image that also produces it keeps it. With no recorded sources (before the environment's first reconcile in this
// process, or an identity the ledger keeps active by the Pitfall 2 guard) the identity's own repository stands in, and none
// for the unnamed image's "".
func (r *Reconciler) hidden(envID string, rules Rules, id envs.VulnFindingIdentity) bool {
	sets := r.sourcesOf(envID, Identity{Repository: id.Repository, VulnID: id.VulnID, Pkg: id.Pkg})
	if len(sets) == 0 {
		var own []string
		if id.Repository != "" {
			own = []string{id.Repository}
		}
		sets = [][]string{own}
	}
	for _, set := range sets {
		if rules.set.Match(id.VulnID, id.Pkg, set) == nil {
			return false
		}
	}
	return true
}
