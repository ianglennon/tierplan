// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/proto/testsupport"
)

// reviewRef is the pin of the repository ghcr.io/acme/web at the manifest digest n, as a review asks about it.
func reviewRef(n int) string {
	return "ghcr.io/acme/web:1@sha256:" + strings.Repeat(fmt.Sprintf("%x", n), 64)[:64]
}

// reviewNames are the names an engine lists for an image pinned at the digest n.
func reviewNames(n int) []string {
	return []string{"ghcr.io/acme/web:1", "ghcr.io/acme/web@sha256:" + strings.Repeat(fmt.Sprintf("%x", n), 64)[:64]}
}

func TestGateReviewStoredVerdict(t *testing.T) {
	f := newGateFix(t, "env-a")
	k, other := storeKey(1), storeKey(2)
	f.holdScanned("env-a", k, reviewNames(0xb), verdictFindings()...)
	f.addNamed("env-a", "agent-other", other, "ghcr.io/acme/other:1")
	ctx := testsupport.Context(t)

	got := f.gate.Review(ctx, "env-a", []ReviewImage{{Service: "web", Ref: reviewRef(0xb)}})

	if !got.Gated || got.Skip != "" || got.Blocking || got.BlockMin != 9.0 {
		t.Fatalf("answer = %+v, want gated, not blocking, block threshold 9.0", got)
	}
	web, ok := got.Images["web"]
	if !ok || web.State != ReviewVerdict {
		t.Fatalf("web = %+v, want state verdict", web)
	}
	// The page's own state of the image is what the review must show.
	page := viewOf(t, f.view, "env-a", k)
	if want := ImageBadge(page, false, f.clk.Now()); web.Badge != want {
		t.Errorf("badge = %+v, want the page's %+v", web.Badge, want)
	}
	if !web.HasVerdict || web.Summary != page.Verdict.Summary || web.Thresholds != page.Verdict.Thresholds || web.Summary.Block != 1 {
		t.Errorf("verdict = %+v %+v, want the page's %+v with one blocking finding", web.Thresholds, web.Summary, page.Verdict)
	}
	if !web.ScannedAt.Equal(page.ScannedAt) || web.ScannedAt.IsZero() {
		t.Errorf("scannedAt = %v, want %v", web.ScannedAt, page.ScannedAt)
	}
	if web.WouldBlock {
		t.Error("wouldBlock is true, want false while the environment does not block")
	}
	if !slices.Equal(web.Keys, []string{k.Token()}) {
		t.Errorf("keys = %v, want [%s]", web.Keys, k.Token())
	}
}
