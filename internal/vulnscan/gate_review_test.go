// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/stackops"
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

func TestGateReviewStates(t *testing.T) {
	t.Run("no holder has the image", func(t *testing.T) {
		f := newGateFix(t, "env-a")
		f.addNamed("env-a", "agent-x", storeKey(9), "ghcr.io/acme/other:1")
		got := f.gate.Review(testsupport.Context(t), "env-a", []ReviewImage{{Service: "web", Ref: reviewRef(1)}})
		web := got.Images["web"]
		if web.State != ReviewNotScanned || web.Badge.State != BadgeNotScanned || web.HasVerdict || len(web.Keys) != 0 {
			t.Fatalf("web = %+v, want not_scanned with a not_scanned badge and no key", web)
		}
	})
	t.Run("a local-socket environment", func(t *testing.T) {
		f := newGateFix(t, "env-a")
		f.setKind("env-a", envs.KindLocal)
		got := f.gate.Review(testsupport.Context(t), "env-a", []ReviewImage{{Service: "web", Ref: reviewRef(1)}, {Service: "db", Ref: reviewRef(2)}})
		if got.Gated || got.Skip != stackops.SkipAgentNeeded {
			t.Fatalf("answer = %+v, want not gated, skip agent_needed", got)
		}
		for _, svc := range []string{"web", "db"} {
			if st := got.Images[svc]; st.State != ReviewAgentNeeded || st.Badge.State != BadgeAgentNeeded {
				t.Errorf("%s = %+v, want agent_needed", svc, st)
			}
		}
	})
	t.Run("scanning off", func(t *testing.T) {
		f := newGateFix(t, "env-a")
		f.setPolicy("env-a", Overrides{Enabled: ptr(false)})
		got := f.gate.Review(testsupport.Context(t), "env-a", []ReviewImage{{Service: "web", Ref: reviewRef(1)}})
		if got.Gated || got.Skip != stackops.SkipScanningOff || len(got.Images) != 0 {
			t.Fatalf("answer = %+v, want not gated, skip scanning_off and no image", got)
		}
	})
	t.Run("a failed scan", func(t *testing.T) {
		f := newGateFix(t, "env-a")
		k := storeKey(1)
		f.addNamed("env-a", "agent-a", k, reviewNames(1)...)
		err := f.store.RecordAttempt(testsupport.Context(t), Attempt{Key: k, Scope: ScopeShared, EnvID: "env-a", Code: "too_large", At: storeT0, Next: storeT0.Add(1), Attempts: 1})
		if err != nil {
			t.Fatal(err)
		}
		web := f.gate.Review(testsupport.Context(t), "env-a", []ReviewImage{{Service: "web", Ref: reviewRef(1)}}).Images["web"]
		if web.State != ReviewFailed || web.Badge.State != BadgeFailed {
			t.Fatalf("web = %+v, want failed with a failed badge", web)
		}
	})
	t.Run("an unscannable image", func(t *testing.T) {
		f := newGateFix(t, "env-a")
		k := storeKey(1)
		f.addNamed("env-a", "agent-a", k, reviewNames(1)...)
		err := f.store.RecordAttempt(testsupport.Context(t), Attempt{Key: k, Scope: ScopeShared, EnvID: "env-a", Code: "no_os", At: storeT0, Attempts: 1, Unscannable: true})
		if err != nil {
			t.Fatal(err)
		}
		web := f.gate.Review(testsupport.Context(t), "env-a", []ReviewImage{{Service: "web", Ref: reviewRef(1)}}).Images["web"]
		if web.State != ReviewUnscannable || web.Badge.State != BadgeUnscannable || web.Badge.Reason != "no_os" {
			t.Fatalf("web = %+v, want unscannable with the reason no_os", web)
		}
	})
	t.Run("the stored state cannot be read", func(t *testing.T) {
		f := newGateFix(t, "env-a")
		f.holdScanned("env-a", storeKey(1), reviewNames(1), verdictFindings()...)
		f.holders.mu.Lock()
		f.holders.errs["env-a"] = errors.New("holders unreachable")
		f.holders.mu.Unlock()
		got := f.gate.Review(testsupport.Context(t), "env-a", []ReviewImage{{Service: "web", Ref: reviewRef(1)}, {Service: "db", Ref: reviewRef(2)}})
		if !got.Gated {
			t.Fatalf("answer = %+v, want the rest of the answer made", got)
		}
		for _, svc := range []string{"web", "db"} {
			if st := got.Images[svc]; st.State != ReviewUnavailable || st.HasVerdict {
				t.Errorf("%s = %+v, want unavailable", svc, st)
			}
		}
	})
	t.Run("two platforms of one reference", func(t *testing.T) {
		f := newGateFix(t, "env-a")
		amd, arm, bare := storeKey(1), Key{Digest: storeKey(1).Digest, Platform: "linux/arm64"}, storeKey(3)
		// The amd64 platform has a verdict with one blocking finding, the arm64 one has none stored yet and a third image of
		// another reference is unrelated.
		f.holdScanned("env-a", amd, reviewNames(0xb), verdictFindings()...)
		f.addNamed("env-a", "agent-arm", arm, reviewNames(0xb)...)
		f.addNamed("env-a", "agent-bare", bare, "ghcr.io/acme/other:1")
		web := f.gate.Review(testsupport.Context(t), "env-a", []ReviewImage{{Service: "web", Ref: reviewRef(0xb)}}).Images["web"]
		if web.State != ReviewNotScanned {
			t.Errorf("state = %q, want not_scanned, the worse of verdict and not_scanned", web.State)
		}
		if !web.HasVerdict || web.Summary.Block != 1 {
			t.Errorf("verdict = %+v, want the amd64 key's block count 1", web.Summary)
		}
		want := []string{amd.Token(), arm.Token()}
		slices.Sort(want)
		if !slices.Equal(web.Keys, want) {
			t.Errorf("keys = %v, want both %v", web.Keys, want)
		}
	})
	t.Run("two scanned platforms show the highest block count", func(t *testing.T) {
		f := newGateFix(t, "env-a")
		amd, arm := storeKey(1), Key{Digest: storeKey(1).Digest, Platform: "linux/arm64"}
		f.holdScanned("env-a", amd, reviewNames(0xb), verdictFindings()...)
		f.holdScanned("env-a", arm, reviewNames(0xb), append(verdictFindings(), score("CVE-X", "libx", 9.9))...)
		web := f.gate.Review(testsupport.Context(t), "env-a", []ReviewImage{{Service: "web", Ref: reviewRef(0xb)}}).Images["web"]
		if web.State != ReviewVerdict || web.Summary.Block != 2 || len(web.Keys) != 2 {
			t.Fatalf("web = %+v, want verdict, block 2 of the arm64 key and two keys", web)
		}
	})
}

func TestGateReviewNeverScans(t *testing.T) {
	f := newGateFix(t, "env-a")
	// One image no holder has, one a holder has with no result: both would be scanned by a deploy.
	f.addNamed("env-a", "agent-a", storeKey(1), reviewNames(1)...)
	got := f.gate.Review(testsupport.Context(t), "env-a", []ReviewImage{
		{Service: "web", Ref: reviewRef(1)}, {Service: "db", Ref: reviewRef(2)},
	})
	for _, svc := range []string{"web", "db"} {
		if st := got.Images[svc].State; st != ReviewNotScanned {
			t.Errorf("%s state = %q, want not_scanned", svc, st)
		}
	}
	if live := f.svc.Live("env-a"); len(live) != 0 {
		t.Fatalf("queue = %+v, want nothing submitted by a review", live)
	}
	if n := len(f.hub.requests()); n != 0 {
		t.Fatalf("%d scans were asked for, want none", n)
	}
}

func TestGateReviewWouldBlock(t *testing.T) {
	f := newGateFix(t, "env-a")
	blocked, fine := storeKey(1), storeKey(2)
	f.holdScanned("env-a", blocked, reviewNames(0xb), verdictFindings()...)
	// A finding below the block threshold: it counts for notify and not for block.
	f.holdScanned("env-a", fine, reviewNames(0xc), score("CVE-LOW", "liby", 7.5))
	images := []ReviewImage{{Service: "web", Ref: reviewRef(0xb)}, {Service: "db", Ref: reviewRef(0xc)}}
	ctx := testsupport.Context(t)

	// Plan 11 makes Policy answer Blocking; the review follows it with no further change.
	got := f.gate.review(ctx, "env-a", images, stackops.GatePolicy{Gated: true, Blocking: true, OverrideAllowed: true, BlockMin: 9.0})
	if !got.Blocking || !got.OverrideAllowed {
		t.Fatalf("answer = %+v, want the policy's blocking and override settings", got)
	}
	if st := got.Images["web"]; !st.WouldBlock || st.Summary.Block != 1 {
		t.Errorf("web = %+v, want would block with one blocking finding", st)
	}
	if st := got.Images["db"]; st.WouldBlock || st.Summary.Block != 0 || !st.HasVerdict {
		t.Errorf("db = %+v, want a verdict with no blocking finding that would not block", st)
	}

	// The same stored verdicts do not block while the environment's policy is not blocking.
	got = f.gate.Review(ctx, "env-a", images)
	if st := got.Images["web"]; st.WouldBlock || st.Summary.Block != 1 {
		t.Errorf("web = %+v, want not blocked with blocking off", st)
	}
}
