// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/vulnscan"
)

// buildVulnScanPolicy builds the scan policy store and its in-memory cache (D-24) and loads the cache once. The
// tunnel hub reads an environment's scan setting from the cache, and the mirror's scheduler and the bell read
// whether any environment scans from it, so it is loaded before the hub reconciles any agent: a hub that asked an
// empty cache would answer "off" for an environment whose policy is on. A failed first load fails Build.
//
// The cache lists every environment, enabled or not, because a disabled environment's policy still decides whether
// its agents carry a scanner.
func buildVulnScanPolicy(ctx context.Context, st *store.Store, log *slog.Logger) (*vulnscan.PolicyStore, *vulnscan.PolicyCache, error) {
	policy := &vulnscan.PolicyStore{Q: st.Q, W: st.Write}
	cache := &vulnscan.PolicyCache{
		Store: policy,
		Envs:  func(ctx context.Context) ([]string, error) { return environmentIDs(ctx, st, false) },
		Log:   log,
	}
	if err := cache.Load(ctx); err != nil {
		return nil, nil, fmt.Errorf("load the scan policy: %w", err)
	}
	return policy, cache, nil
}

// environmentIDs lists the IDs of the environments, only the enabled ones when enabledOnly is set.
func environmentIDs(ctx context.Context, st *store.Store, enabledOnly bool) ([]string, error) {
	rows, err := st.RQ.ListEnvironments(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		if enabledOnly && row.Enabled == 0 {
			continue
		}
		ids = append(ids, row.ID)
	}
	return ids, nil
}
