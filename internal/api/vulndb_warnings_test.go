// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/vulndb"
)

// The vuln_db_stale item of GET /api/warnings (Phase 31, D-19, D-20, VDB-03).

// builtAgo is a promoted state row of schema whose build is age old at the fixture's clock.
func (f *ingressFix) builtAgo(schema int, age time.Duration) vulndb.State {
	built := f.clk.now().Add(-age)
	return vulndb.State{
		Schema: schema, Digest: "sha256:" + strings.Repeat("ab", 32), BuiltAt: built, FetchedAt: f.clk.now().Add(-time.Hour),
	}
}

// staleWarnings are the vuln_db_stale items among items.
func staleWarnings(items []api.WarningBody) []api.WarningBody {
	var out []api.WarningBody
	for _, it := range items {
		if it.ID == "vuln_db_stale" {
			out = append(out, it)
		}
	}
	return out
}

// D-20 tracer: a mirror build 100 hours old reaches the instance admin's bell as one warning with its schema and
// age.
func TestVulnDBStaleReachesTheAdminBell(t *testing.T) {
	t.Parallel()
	f := newIngressFix(t)
	f.vulnDBStates = func(context.Context) ([]vulndb.State, error) {
		return []vulndb.State{f.builtAgo(2, 100*time.Hour)}, nil
	}

	got := staleWarnings(f.warningItems(t, f.admin))
	if len(got) != 1 || got[0].VulnDB == nil {
		t.Fatalf("got %+v, want exactly one vuln_db_stale item with a body", got)
	}
	in := got[0].VulnDB
	if in.Level != "warning" || in.Schema != 2 || in.NeverFilled {
		t.Errorf("the item is %+v, want a warning for schema 2 that is not neverFilled", in)
	}
	if in.AgeSeconds == nil || *in.AgeSeconds != 360000 {
		t.Errorf("ageSeconds is %v, want 360000 (100 h)", in.AgeSeconds)
	}
	if in.BuiltAt == nil || !in.BuiltAt.Equal(f.clk.now().Add(-100*time.Hour)) {
		t.Errorf("builtAt is %v, want the build time and not the fetch time", in.BuiltAt)
	}
}
