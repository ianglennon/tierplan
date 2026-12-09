// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"reflect"
	"slices"
	"testing"

	"github.com/ianglennon/tierplan/internal/vulns"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

var rollThresholds = vulns.Thresholds{NotifyMin: 70, BlockMin: 90}

// rollImage is a scanned image with a verdict of the given summary, used by the containers and stacks given.
func rollImage(s vulns.Summary, stacks []string, cs ...HolderContainer) ImageState {
	return ImageState{
		State: ImageScanned, HasResult: true, Stacks: stacks, Containers: cs,
		Verdict: &ImageVerdict{Thresholds: rollThresholds, Summary: s},
	}
}

func rollByName(rs []Rollup, name string) Rollup {
	for _, r := range rs {
		if r.Name == name {
			return r
		}
	}
	return Rollup{}
}

func TestRollUpCountsDistinctImages(t *testing.T) {
	s1 := vulns.Summary{Critical: 1, Notify: 1, Block: 1, NoFix: 1, WorstTenths: 98}
	s2 := vulns.Summary{High: 2, Notify: 2, Fixable: 2, WorstTenths: 75}
	// Three containers of the service web use one image, and the stack shop uses that image and another.
	one := rollImage(s1, []string{"shop"},
		HolderContainer{ID: "c1", Name: "web.1", Service: "web", NodeID: "n1"},
		HolderContainer{ID: "c2", Name: "web.2", Service: "web", NodeID: "n2"},
		HolderContainer{ID: "c3", Name: "web.3", Service: "web", NodeID: "n3"})
	two := rollImage(s2, []string{"shop"}, HolderContainer{ID: "c4", Name: "db", NodeID: "n1"})

	got := RollUp([]ImageState{one, two}, rollThresholds)
	if web := rollByName(got.Services, "web"); web.Summary != s1 || web.Images != 1 || web.Unscanned != 0 || web.Kind != RollupService {
		t.Errorf("service web = %+v, want the image's summary once", web)
	}
	shop := rollByName(got.Stacks, "shop")
	want := vulns.Summary{Critical: 1, High: 2, Notify: 3, Block: 1, Fixable: 2, NoFix: 1, WorstTenths: 98}
	if shop.Summary != want || shop.Images != 2 || shop.Kind != RollupStack {
		t.Errorf("stack shop = %+v, want the sum %+v of two images", shop, want)
	}
	if len(got.Containers) != 4 || rollByName(got.Containers, "db").Summary != s2 || rollByName(got.Containers, "web.2").NodeID != "n2" {
		t.Errorf("containers = %+v, want four, each with its image's summary", got.Containers)
	}
	if len(got.Services) != 1 {
		t.Errorf("services = %+v, want only web: the db container is standalone", got.Services)
	}
	if got.Thresholds != rollThresholds {
		t.Errorf("thresholds = %+v", got.Thresholds)
	}
}

func TestRollUpUnscanned(t *testing.T) {
	scanned := rollImage(vulns.Summary{High: 1, Notify: 1, WorstTenths: 75}, []string{"shop"}, HolderContainer{ID: "c1", Name: "web", NodeID: "n1"})
	bare := ImageState{State: ImageNotScanned, Stacks: []string{"shop"}, Containers: []HolderContainer{{ID: "c2", Name: "cache", NodeID: "n1"}}}
	revoked := rollImage(vulns.Summary{Critical: 5, Notify: 5, WorstTenths: 100}, nil, HolderContainer{ID: "c3", Name: "old", NodeID: "n1"})
	revoked.State = ImageSourceRevoked

	got := RollUp([]ImageState{scanned, bare, revoked}, rollThresholds)
	if c := rollByName(got.Containers, "cache"); c.Unscanned != 1 || c.Images != 1 || c.Summary != (vulns.Summary{}) {
		t.Errorf("container cache = %+v, want one unscanned image and no findings", c)
	}
	if c := rollByName(got.Containers, "old"); c.Unscanned != 1 || c.Summary != (vulns.Summary{}) {
		t.Errorf("container old = %+v, want a revoked result unscanned and uncounted", c)
	}
	if s := rollByName(got.Stacks, "shop"); s.Images != 2 || s.Unscanned != 1 || s.Summary.High != 1 || s.Summary.WorstTenths != 75 {
		t.Errorf("stack shop = %+v, want one scanned and one unscanned image", s)
	}
}

func TestRollUpWorstIsMax(t *testing.T) {
	a := rollImage(vulns.Summary{Critical: 1, WorstTenths: 98}, nil, HolderContainer{ID: "c1", Name: "a", Service: "web", NodeID: "n1"})
	b := rollImage(vulns.Summary{High: 1, WorstTenths: 75}, nil, HolderContainer{ID: "c2", Name: "b", Service: "web", NodeID: "n1"})
	for _, imgs := range [][]ImageState{{a, b}, {b, a}} {
		if web := rollByName(RollUp(imgs, rollThresholds).Services, "web"); web.Summary.WorstTenths != 98 || web.Images != 2 {
			t.Errorf("service web = %+v, want worst 98 of two images", web)
		}
	}
}

func TestRollUpOrder(t *testing.T) {
	empty := RollUp(nil, rollThresholds)
	if empty.Stacks == nil || empty.Services == nil || empty.Containers == nil || len(empty.Stacks)+len(empty.Services)+len(empty.Containers) != 0 {
		t.Errorf("empty environment = %#v, want three empty, non-nil lists", empty)
	}

	img := rollImage(vulns.Summary{}, []string{"zeta", "alpha"},
		HolderContainer{ID: "c9", Name: "b", Service: "svc-b", NodeID: "n1"},
		HolderContainer{ID: "c2", Name: "b", NodeID: "n1"},
		HolderContainer{ID: "c1", Name: "a", Service: "svc-a", NodeID: "n1"})
	got := RollUp([]ImageState{img}, rollThresholds)
	names := func(rs []Rollup) []string {
		var out []string
		for _, r := range rs {
			out = append(out, r.Name+"/"+r.ID)
		}
		return out
	}
	if want := []string{"alpha/", "zeta/"}; !slices.Equal(names(got.Stacks), want) {
		t.Errorf("stacks = %v, want %v", names(got.Stacks), want)
	}
	if want := []string{"svc-a/", "svc-b/"}; !slices.Equal(names(got.Services), want) {
		t.Errorf("services = %v, want %v", names(got.Services), want)
	}
	if want := []string{"a/c1", "b/c2", "b/c9"}; !slices.Equal(names(got.Containers), want) {
		t.Errorf("containers = %v, want name then ID: %v", names(got.Containers), want)
	}
}

func TestViewerRollups(t *testing.T) {
	r := newRig(t, "env-a", "env-b")
	k, bare := storeKey(1), storeKey(2)
	h := r.addNamed("env-a", "agent-1", k, "web:1")
	h.Stacks = []string{"shop"}
	h.Containers = []HolderContainer{{ID: "c1", Name: "web.1", Service: "web", NodeID: "agent-1"}}
	r.holders.set("env-a", h)
	r.holdScanned("env-a", k, []string{"web:1"}, verdictFindings()...)
	r.addNamed("env-a", "agent-none", bare, "other:1")

	v := r.viewer()
	ctx := testsupport.Context(t)
	got, err := v.Rollups(ctx, "env-a")
	if err != nil {
		t.Fatal(err)
	}
	web := rollByName(got.Services, "web")
	want := vulns.Summary{Critical: 1, High: 1, Low: 1, Notify: 2, NotifyCritical: 1, NotifyHigh: 1, Block: 1, Fixable: 1, NoFix: 2, WorstTenths: 98}
	if web.Summary != want || got.Thresholds != rollThresholds {
		t.Errorf("rollups = %+v, want service web with %+v", got, want)
	}

	// Another environment holds nothing: it reads none of env-a's rollups.
	other, err := v.Rollups(testsupport.Context(t), "env-b")
	if err != nil || !reflect.DeepEqual(other, RollUp(nil, rollThresholds)) {
		t.Errorf("env-b rollups = %+v, %v, want empty", other, err)
	}
}
