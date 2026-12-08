// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/vulns"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// bellNew is the identities env's bell would list now, with the rules of the moment applied and over the bell's 7 days.
func (f *reconFix) bellNew(env string) []envs.VulnFindingIdentity {
	f.t.Helper()
	facts, err := f.rec.BellFacts(testsupport.Context(f.t), f.clk.Now().Add(-7*24*time.Hour))
	if err != nil {
		f.t.Fatal(err)
	}
	return facts[env].New
}

func TestBellFactsIgnoreAppliesAtOnce(t *testing.T) {
	f := newReconFix(t, "e1")
	f.closeBaseline("e1")
	f.hold("e1", storeKey(1), "nginx:1.27", findCrit98)
	f.reconcile("e1", false)
	if got := f.bellNew("e1"); len(got) != 1 || got[0].VulnID != crit98 {
		t.Fatalf("before the ignore the bell lists %+v, want the identity", got)
	}

	expiry := f.clk.Now().Add(time.Hour)
	f.createIgnore(IgnoreInput{VulnID: crit98, Repository: "docker.io/library/nginx", EnvID: "e1", ExpiresAt: expiry})
	if got := f.bellNew("e1"); len(got) != 0 {
		t.Fatalf("after the ignore, with no reconcile, the bell lists %+v, want nothing", got)
	}
	if row := f.onlyRow("e1"); !row.Active {
		t.Fatalf("ledger row = %+v, want it still active", row)
	}

	f.clk.Advance(time.Hour)
	if got := f.bellNew("e1"); len(got) != 1 {
		t.Fatalf("at the ignore's expiry the bell lists %+v, want the identity again", got)
	}
}

// bellRepos are the repositories of the identities env's bell lists, sorted.
func (f *reconFix) bellRepos(env string) []string {
	f.t.Helper()
	var out []string
	for _, id := range f.bellNew(env) {
		out = append(out, id.Repository)
	}
	slices.Sort(out)
	return out
}

func (f *reconFix) setNotifyMin(tenths int) {
	f.t.Helper()
	ctx := testsupport.Context(f.t)
	d, ver, err := f.ps.Defaults(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	d.Thresholds.NotifyMin = tenths
	if _, err := f.ps.SetDefaults(ctx, f.ps.Q, d, ver, "tester", f.clk.Now()); err != nil {
		f.t.Fatal(err)
	}
	if err := f.cache.Load(testsupport.Context(f.t)); err != nil {
		f.t.Fatal(err)
	}
}

func TestBellFactsThresholdAppliesAtOnce(t *testing.T) {
	f := newReconFix(t, "e1")
	f.closeBaseline("e1")
	f.hold("e1", storeKey(1), "nginx:1.27", findCrit98)
	f.reconcile("e1", false)
	if got := f.bellNew("e1"); len(got) != 1 {
		t.Fatalf("before the change the bell lists %+v, want the identity", got)
	}

	f.setNotifyMin(99)
	if got := f.bellNew("e1"); len(got) != 0 {
		t.Fatalf("with NotifyMin 9.9 and no reconcile the bell lists %+v, want nothing", got)
	}
	f.setNotifyMin(70)
	if got := f.bellNew("e1"); len(got) != 1 {
		t.Fatalf("with NotifyMin back at 7.0 the bell lists %+v, want the identity again", got)
	}
}

func TestBellFactsIgnoreOfOtherNameHidesBoth(t *testing.T) {
	f := newReconFix(t, "e1")
	f.closeBaseline("e1")
	f.holdScanned("e1", storeKey(1), []string{"web:1", "ghcr.io/acme/web:1"}, findCrit98)
	f.reconcile("e1", false)
	both := []string{"docker.io/library/web", "ghcr.io/acme/web"}
	if got := f.bellRepos("e1"); !slices.Equal(got, both) {
		t.Fatalf("the bell lists %v, want both names", got)
	}

	f.createIgnore(IgnoreInput{VulnID: crit98, Repository: "ghcr.io/acme/web", EnvID: "e1"})
	if got := f.bellRepos("e1"); len(got) != 0 {
		t.Fatalf("after an ignore of one name the bell lists %v, want neither", got)
	}

	// A second image held only as web:2 carries the same finding: its identity is not covered by the ignore.
	f.hold("e1", storeKey(2), "web:2", findCrit98)
	f.reconcile("e1", false)
	if got := f.bellRepos("e1"); !slices.Equal(got, []string{"docker.io/library/web"}) {
		t.Fatalf("with a second image the bell lists %v, want docker.io/library/web only", got)
	}
}

func TestBellFactsUnnamedImage(t *testing.T) {
	f := newReconFix(t, "e1")
	f.closeBaseline("e1")
	f.holdScanned("e1", storeKey(1), nil, findCrit98)
	f.reconcile("e1", false)
	if got := f.bellRepos("e1"); !slices.Equal(got, []string{""}) {
		t.Fatalf("the bell lists %q, want the unnamed identity", got)
	}

	f.createIgnore(IgnoreInput{VulnID: crit98, Repository: "docker.io/library/nginx", EnvID: "e1"})
	if got := f.bellRepos("e1"); len(got) != 1 {
		t.Fatalf("an ignore of nginx hides the unnamed identity: bell lists %q", got)
	}
	f.createIgnore(IgnoreInput{VulnID: crit98, EnvID: "e1"})
	if got := f.bellRepos("e1"); len(got) != 0 {
		t.Fatalf("an all-images ignore leaves the bell listing %q, want nothing", got)
	}
}

func TestBellFactsPackageNarrowedIgnore(t *testing.T) {
	f := newReconFix(t, "e1")
	f.closeBaseline("e1")
	f.hold("e1", storeKey(1), "nginx:1.27", findCrit98)
	f.reconcile("e1", false)

	f.createIgnore(IgnoreInput{VulnID: crit98, Pkg: "libssl3", EnvID: "e1"})
	if got := f.bellNew("e1"); len(got) != 1 {
		t.Fatalf("an ignore narrowed to libssl3 leaves the bell listing %+v, want the openssl identity", got)
	}
	f.createIgnore(IgnoreInput{VulnID: crit98, Pkg: "openssl", EnvID: "e1"})
	if got := f.bellNew("e1"); len(got) != 0 {
		t.Fatalf("an ignore narrowed to openssl leaves the bell listing %+v, want nothing", got)
	}
}

func TestBellFactsUsesEachEnvironmentsRules(t *testing.T) {
	f := newReconFix(t, "e1", "e2")
	for _, env := range []string{"e1", "e2"} {
		f.closeBaseline(env)
		f.hold(env, storeKey(1), "nginx:1.27", findCrit98)
		f.reconcile(env, false)
	}

	f.createIgnore(IgnoreInput{VulnID: crit98, EnvID: "e2"})
	f.setPolicy("e2", Overrides{Enabled: ptr(true), NotifyMin: ptr(99)})
	if got := f.bellNew("e1"); len(got) != 1 {
		t.Fatalf("e2's rules changed e1's bell to %+v", got)
	}
	if got := f.bellNew("e2"); len(got) != 0 {
		t.Fatalf("e2's bell lists %+v, want nothing under its own rules", got)
	}
}

func TestBellFactsFallsBackToOwnRepository(t *testing.T) {
	for _, tc := range []struct {
		ignored string
		want    []string
	}{
		{"docker.io/library/web", []string{"ghcr.io/acme/web"}},
		{"ghcr.io/acme/web", []string{"docker.io/library/web"}},
	} {
		t.Run(tc.ignored, func(t *testing.T) {
			f := newReconFix(t, "e1")
			f.closeBaseline("e1")
			f.holdScanned("e1", storeKey(1), []string{"web:1", "ghcr.io/acme/web:1"}, findCrit98)
			f.reconcile("e1", false)
			f.createIgnore(IgnoreInput{VulnID: crit98, Repository: tc.ignored, EnvID: "e1"})

			// A reconciler of this process that has not reconciled yet has no sources to go by.
			f.rec = &Reconciler{Viewer: f.rec.Viewer, Store: f.rec.Store, Policy: f.cache, Clock: f.clk}
			if got := f.bellRepos("e1"); !slices.Equal(got, tc.want) {
				t.Fatalf("with an ignore of %s the bell lists %v, want %v", tc.ignored, got, tc.want)
			}
		})
	}
}

// failingIgnores fails to read the ignores of one environment.
type failingIgnores struct {
	IgnoreReader
	envID string
}

func (f failingIgnores) ActiveForEnv(ctx context.Context, envID string, now time.Time) ([]vulns.Ignore, error) {
	if envID == f.envID {
		return nil, errors.New("ignores unreadable")
	}
	return f.IgnoreReader.ActiveForEnv(ctx, envID, now)
}

func TestBellFactsRulesErrorIsLocal(t *testing.T) {
	f := newReconFix(t, "e1", "e2")
	for _, env := range []string{"e1", "e2"} {
		f.closeBaseline(env)
		f.hold(env, storeKey(1), "nginx:1.27", findCrit98)
		f.reconcile(env, false)
	}
	if _, err := f.as.Mute(testsupport.Context(t), f.ps.Q, "e1", "docker.io/library/other", "tester", f.clk.Now()); err != nil {
		t.Fatal(err)
	}
	f.rec.Viewer.Ignores = failingIgnores{IgnoreReader: f.rec.Viewer.Ignores, envID: "e1"}

	facts, err := f.rec.BellFacts(testsupport.Context(t), f.clk.Now().Add(-7*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	e1 := facts["e1"]
	if len(e1.New) != 0 || e1.BaselinedAt.IsZero() || !e1.Muted["docker.io/library/other"] {
		t.Fatalf("e1 facts = %+v, want no new identities with its baseline and mute kept", e1)
	}
	if len(facts["e2"].New) != 1 {
		t.Fatalf("e2 facts = %+v, want its identity listed", facts["e2"])
	}

	ctx, cancel := context.WithCancel(testsupport.Context(t))
	cancel()
	if _, err := f.rec.BellFacts(ctx, f.clk.Now().Add(-7*24*time.Hour)); err == nil {
		t.Fatal("BellFacts on a store that fails returned no error")
	}
}

func TestBellFactsMuteStillApplies(t *testing.T) {
	f := newReconFix(t, "e1")
	f.closeBaseline("e1")
	f.hold("e1", storeKey(1), "nginx:1.27", findCrit98)
	f.reconcile("e1", false)

	if _, err := f.as.Mute(testsupport.Context(t), f.ps.Q, "e1", "docker.io/library/nginx", "tester", f.clk.Now()); err != nil {
		t.Fatal(err)
	}
	facts, err := f.rec.BellFacts(testsupport.Context(t), f.clk.Now().Add(-7*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	e1 := facts["e1"]
	if !e1.Muted["docker.io/library/nginx"] {
		t.Fatalf("facts = %+v, want the repository muted", e1)
	}
	if items := envs.VulnFindingsWarnings("e1", "env one", e1, f.clk.Now()); len(items) != 0 {
		t.Fatalf("items = %+v, want none for a muted repository", items)
	}
}
