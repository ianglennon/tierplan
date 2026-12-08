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

// hidden reports whether an active ignore of the environment matches the identity. With no recorded sources the identity's
// own repository stands in, and none for the unnamed image's "".
func (r *Reconciler) hidden(envID string, rules Rules, id envs.VulnFindingIdentity) bool {
	var own []string
	if id.Repository != "" {
		own = []string{id.Repository}
	}
	return rules.set.Match(id.VulnID, id.Pkg, own) != nil
}

