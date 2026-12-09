// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/vulns"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

func TestDetailVerdictsOrder(t *testing.T) {
	r := newRig(t, "env-a")
	ctx := testsupport.Context(t)
	k := storeKey(1)
	// Stored out of order: low, critical, high; the critical finding is ignored.
	r.holdScanned("env-a", k, []string{"web:1"},
		scoredFinding("CVE-2026-0003", "LOW", 3.1, ""),
		scoredFinding("CVE-2026-0001", "CRITICAL", 9.8, "3.0.2"),
		scoredFinding("CVE-2026-0002", "HIGH", 7.5, ""),
	)
	r.createIgnore(IgnoreInput{VulnID: "CVE-2026-0001"})
	v := r.viewer()

	st, fs, verdicts, ok, err := v.DetailVerdicts(ctx, "env-a", k)
	if err != nil || !ok {
		t.Fatalf("DetailVerdicts = %v, %v", ok, err)
	}
	ids := []string{fs[0].ID, fs[1].ID, fs[2].ID}
	if want := []string{"CVE-2026-0001", "CVE-2026-0002", "CVE-2026-0003"}; !slices.Equal(ids, want) || len(fs) != 3 {
		t.Fatalf("findings = %v, want severity order %v", ids, want)
	}
	if len(verdicts) != 3 || verdicts[0].Ignore == nil || verdicts[0].Notify || verdicts[1].Ignore != nil || !verdicts[1].Notify || verdicts[2].Notify {
		t.Errorf("verdicts = %+v, want them aligned with the findings", verdicts)
	}
	if verdicts[1].Score.Tenths != 75 || verdicts[2].Score.Tenths != 31 {
		t.Errorf("scores = %d and %d, want 75 and 31", verdicts[1].Score.Tenths, verdicts[2].Score.Tenths)
	}
	if st.Verdict == nil || st.Verdict.Summary.Ignored != 1 || st.Verdict.Summary.Notify != 1 {
		t.Errorf("image verdict = %+v", st.Verdict)
	}

	_, plain, ok, err := v.Detail(ctx, "env-a", k)
	if err != nil || !ok || !slices.EqualFunc(plain, fs, func(a, b scanwire.Finding) bool { return a.ID == b.ID && a.Pkg == b.Pkg }) {
		t.Errorf("Detail = %v findings, %v, %v, want the same findings", len(plain), ok, err)
	}
	if _, _, _, ok, err := v.DetailVerdicts(ctx, "env-a", storeKey(9)); ok || err != nil {
		t.Errorf("DetailVerdicts of a key not held = %v, %v", ok, err)
	}
}

func TestFindingsCacheReuses(t *testing.T) {
	r := newRig(t, "env-a")
	k := storeKey(1)
	r.holdScanned("env-a", k, []string{"web:1"}, verdictFindings()...)
	v := r.viewer()
	for range 3 {
		viewOf(t, v, "env-a", k)
	}
	if n := v.cache().reads.Load(); n != 1 {
		t.Errorf("findings were read from the store %d times by three Views, want once", n)
	}
}

func TestFindingsCacheInvalidates(t *testing.T) {
	r := newRig(t, "env-a")
	ctx := testsupport.Context(t)
	k := storeKey(1)
	r.holdScanned("env-a", k, []string{"web:1"}, verdictFindings()...)
	v := r.viewer()
	if s := viewOf(t, v, "env-a", k).Verdict.Summary; s.Notify != 2 {
		t.Fatalf("before the re-match: %+v", s)
	}

	// A re-match against a newer DB finds one more critical finding.
	in := saveInput(k, ScopeShared, storeT0.Add(time.Hour), append(verdictFindings(), scoredFinding("CVE-2026-0004", "CRITICAL", 9.1, "1"))...)
	in.Via, in.KeepInventory = ViaRematch, true
	in.DBBuiltAt = storeT0
	in.Source.AgentID = "agent-env-a-0001"
	if err := r.store.Save(ctx, in); err != nil {
		t.Fatal(err)
	}
	if s := viewOf(t, v, "env-a", k).Verdict.Summary; s.Notify != 3 || s.Critical != 2 {
		t.Errorf("after the re-match: %+v, want the new findings", s)
	}
	if n := v.cache().reads.Load(); n != 2 {
		t.Errorf("reads = %d, want 2 (one per version of the result)", n)
	}
}

func TestFindingsCacheBound(t *testing.T) {
	c := newFindingsCache()
	c.max = 10
	four := func() []scanwire.Finding { return make([]scanwire.Finding, 4) }
	c.put(1, findingsVersion{resultID: 1}, four())
	c.put(2, findingsVersion{resultID: 2}, four())
	c.put(3, findingsVersion{resultID: 3}, four())
	if _, ok := c.entries[1]; ok || c.entries[2].findings == nil || c.entries[3].findings == nil {
		t.Errorf("entries = %v, want results 2 and 3 only", slices.Collect(func(yield func(int64) bool) {
			for id := range c.entries {
				if !yield(id) {
					return
				}
			}
		}))
	}
	if c.total != 8 || !slices.Equal(c.order, []int64{2, 3}) {
		t.Errorf("total %d order %v, want 8 and [2 3]", c.total, c.order)
	}
	// A new version of a result replaces its old one without counting twice.
	c.put(2, findingsVersion{resultID: 2, rematch: 1}, four())
	if c.total != 8 || !slices.Equal(c.order, []int64{3, 2}) {
		t.Errorf("after a replace: total %d order %v, want 8 and [3 2]", c.total, c.order)
	}
	// A result over the bound is not kept, and drops nothing.
	c.put(4, findingsVersion{resultID: 4}, make([]scanwire.Finding, 11))
	if _, ok := c.entries[4]; ok || c.total != 8 {
		t.Errorf("an oversize result was kept: total %d", c.total)
	}
}

func TestFindingsCacheLargeResult(t *testing.T) {
	r := newRig(t, "env-a")
	// A fresh bounded context per step: the 50,000-finding setup and the two
	// Views can spend a single Deadline on a loaded machine before DetailVerdicts runs.
	step := testsupport.Steps(t)
	k := storeKey(1)
	fs := make([]scanwire.Finding, scanwire.MaxFindings)
	for i := range fs {
		id := fmt.Sprintf("CVE-2026-%05d", i)
		if i%2 == 0 {
			fs[i] = scoredFinding(id, "CRITICAL", 9.8, "2.0")
		} else {
			fs[i] = scoredFinding(id, "MEDIUM", 5.0, "")
		}
		fs[i].Pkg = "p"
	}
	r.holdScanned("env-a", k, []string{"big:1"}, fs...)
	v := r.viewer()

	want := vulns.Summary{Critical: 25000, Medium: 25000, Notify: 25000, NotifyCritical: 25000, Block: 25000, Fixable: 25000, NoFix: 25000, WorstTenths: 98}
	for range 2 {
		got := viewOf(t, v, "env-a", k)
		if got.Verdict == nil || got.Verdict.Summary != want {
			t.Fatalf("summary = %+v, want %+v", got.Verdict, want)
		}
	}
	if n := v.cache().reads.Load(); n != 1 {
		t.Errorf("a 50,000-finding result was read %d times by two Views, want once", n)
	}

	_, got, verdicts, ok, err := v.DetailVerdicts(step(), "env-a", k)
	if err != nil || !ok || len(got) != scanwire.MaxFindings || len(verdicts) != scanwire.MaxFindings {
		t.Fatalf("DetailVerdicts = %d findings, %d verdicts, %v, %v", len(got), len(verdicts), ok, err)
	}
	for i, f := range got {
		if verdicts[i].Score != vulns.EffectiveScore(f) {
			t.Fatalf("verdict %d scores %+v, want the score of %s", i, verdicts[i].Score, f.ID)
		}
	}
	if n := v.cache().reads.Load(); n != 1 {
		t.Errorf("reads = %d after DetailVerdicts, want still 1", n)
	}
}
