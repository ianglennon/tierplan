// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/vulns"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

var rollThresholds = vulns.Thresholds{NotifyMin: 70, BlockMin: 90}

var rollAt = badgeAt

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

	got := RollUp([]ImageState{one, two}, rollThresholds, false, rollAt)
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

	got := RollUp([]ImageState{scanned, bare}, rollThresholds, false, rollAt)
	if c := rollByName(got.Containers, "cache"); c.Unscanned != 1 || c.Images != 1 || c.Summary != (vulns.Summary{}) || c.State != BadgeNotScanned || c.Coverage.NotScanned != 1 {
		t.Errorf("container cache = %+v, want one unscanned image, no findings and not_scanned", c)
	}
	if s := rollByName(got.Stacks, "shop"); s.Images != 2 || s.Unscanned != 1 || s.Summary.High != 1 || s.Summary.WorstTenths != 75 || s.State != BadgeVulnerable {
		t.Errorf("stack shop = %+v, want one scanned and one unscanned image, vulnerable", s)
	}
}

// groupImage is an image in the given state, with a verdict of s (nil for none) built against a DB of the given age, used by one
// container of the stack "shop".
func groupImage(id, state string, s *vulns.Summary, dbAge time.Duration) ImageState {
	img := badgeImage(state, s, dbAge)
	img.Stacks = []string{"shop"}
	img.Containers = []HolderContainer{{ID: id, Name: "c-" + id, NodeID: "n1"}}
	return img
}

func TestRollUpStatePrecedence(t *testing.T) {
	vuln := &vulns.Summary{High: 1, Notify: 1, WorstTenths: 75}
	clean := &vulns.Summary{}
	unscored := &vulns.Summary{Unscored: 3}

	agentNeeded := groupImage("a", ImageUnscannable, nil, 0)
	agentNeeded.Reason = ReasonLocalSocketOnly
	unscannable := groupImage("u", ImageUnscannable, nil, 0)
	unscannable.Reason = ReasonAgentNeedsUpdate
	failed := groupImage("f", ImageFailed, nil, 0)
	failed.Code, failed.NextRetry = "export_failed", badgeAt.Add(time.Hour)

	for _, tc := range []struct {
		name   string
		images []ImageState
		state  string
		reason string
		cov    Coverage
		notify int
	}{
		{"agent_needed beats vulnerable", []ImageState{agentNeeded, groupImage("v", ImageScanned, vuln, time.Hour)}, BadgeAgentNeeded, ReasonLocalSocketOnly, Coverage{AgentNeeded: 1}, 1},
		{"unscannable beats vulnerable", []ImageState{unscannable, groupImage("v", ImageScanned, vuln, time.Hour)}, BadgeUnscannable, ReasonAgentNeedsUpdate, Coverage{Unscannable: 1}, 1},
		{"agent_needed beats unscannable", []ImageState{unscannable, agentNeeded}, BadgeAgentNeeded, ReasonLocalSocketOnly, Coverage{AgentNeeded: 1, Unscannable: 1}, 0},
		{"vulnerable and failed", []ImageState{groupImage("v", ImageScanned, vuln, time.Hour), failed}, BadgeVulnerable, "", Coverage{Failed: 1}, 1},
		{"clean and failed", []ImageState{groupImage("c", ImageScanned, clean, time.Hour), failed}, BadgeFailed, "", Coverage{Failed: 1}, 0},
		{"clean and scanning", []ImageState{groupImage("c", ImageScanned, clean, time.Hour), groupImage("s", ImageScanning, nil, 0)}, BadgeScanning, "", Coverage{Scanning: 1}, 0},
		{"clean and queued", []ImageState{groupImage("c", ImageScanned, clean, time.Hour), groupImage("q", ImageQueued, nil, 0)}, BadgeQueued, "", Coverage{Queued: 1}, 0},
		{"scanning beats queued", []ImageState{groupImage("q", ImageQueued, nil, 0), groupImage("s", ImageScanning, nil, 0)}, BadgeScanning, "", Coverage{Scanning: 1, Queued: 1}, 0},
		{"clean and an 80 hour old DB", []ImageState{groupImage("c", ImageScanned, clean, time.Hour), groupImage("d", ImageScanned, clean, 80*time.Hour)}, BadgeStaleDB, "", Coverage{Stale: 1}, 0},
		{"clean and not scanned", []ImageState{groupImage("c", ImageScanned, clean, time.Hour), groupImage("n", ImageNotScanned, nil, 0)}, BadgeNotScanned, "", Coverage{NotScanned: 1}, 0},
		{"clean and clean", []ImageState{groupImage("c", ImageScanned, clean, time.Hour), groupImage("d", ImageScanned, clean, 2*time.Hour)}, BadgeClean, "", Coverage{}, 0},
		{"unscored only and clean", []ImageState{groupImage("c", ImageScanned, clean, time.Hour), groupImage("u", ImageScanned, unscored, time.Hour)}, BadgeClean, "", Coverage{}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := rollByName(RollUp(tc.images, rollThresholds, false, rollAt).Stacks, "shop")
			if got.State != tc.state || got.Reason != tc.reason || got.Coverage != tc.cov || got.Summary.Notify != tc.notify || got.Images != len(tc.images) {
				t.Errorf("stack = state %q reason %q coverage %+v notify %d images %d, want %q %q %+v %d %d",
					got.State, got.Reason, got.Coverage, got.Summary.Notify, got.Images, tc.state, tc.reason, tc.cov, tc.notify, len(tc.images))
			}
		})
	}

	t.Run("the details of the gaps", func(t *testing.T) {
		got := rollByName(RollUp([]ImageState{groupImage("v", ImageScanned, vuln, time.Hour), failed}, rollThresholds, false, rollAt).Stacks, "shop")
		if got.FailCode != "export_failed" || !got.NextRetry.Equal(badgeAt.Add(time.Hour)) {
			t.Errorf("stack = %+v, want the fail code and the next retry", got)
		}
		stale := rollByName(RollUp([]ImageState{
			groupImage("c", ImageScanned, clean, time.Hour), groupImage("d", ImageScanned, clean, 80*time.Hour), groupImage("e", ImageScanned, clean, 9*24*time.Hour),
		}, rollThresholds, false, rollAt).Stacks, "shop")
		if stale.DBLevel != envs.VulnDBLevelEscalated || stale.DBAgeDays != 9 || stale.Coverage.Stale != 2 {
			t.Errorf("stack = %+v, want the worst level, the largest age and two stale images", stale)
		}
	})

	t.Run("the scan time is the oldest of the images with a verdict", func(t *testing.T) {
		old, recent := groupImage("o", ImageScanned, clean, time.Hour), groupImage("r", ImageScanned, clean, time.Hour)
		old.ScannedAt, recent.ScannedAt = badgeAt.Add(-48*time.Hour), badgeAt.Add(-time.Hour)
		got := rollByName(RollUp([]ImageState{recent, old, groupImage("n", ImageNotScanned, nil, 0)}, rollThresholds, false, rollAt).Stacks, "shop")
		if !got.ScannedAt.Equal(badgeAt.Add(-48 * time.Hour)) {
			t.Errorf("scannedAt = %v, want the oldest", got.ScannedAt)
		}
	})

	t.Run("unscored findings stay out of notify", func(t *testing.T) {
		got := rollByName(RollUp([]ImageState{groupImage("u", ImageScanned, unscored, time.Hour)}, rollThresholds, false, rollAt).Stacks, "shop")
		if got.State != BadgeClean || got.Summary.Unscored != 3 {
			t.Errorf("stack = %+v, want clean with 3 unscored", got)
		}
	})
}

// T-34-09: a revoked source keeps its findings in the roll-ups, as the image list shows them, and is never clean.
func TestRollUpRevokedSourceCounts(t *testing.T) {
	withFinding := groupImage("r", ImageSourceRevoked, &vulns.Summary{Critical: 5, Notify: 5, WorstTenths: 100}, time.Hour)
	noFinding := groupImage("r", ImageSourceRevoked, &vulns.Summary{}, time.Hour)

	got := rollByName(RollUp([]ImageState{withFinding}, rollThresholds, false, rollAt).Stacks, "shop")
	if got.Summary.Critical != 5 || got.Summary.Notify != 5 || got.Coverage.Revoked != 1 || got.Unscanned != 0 || got.State != BadgeVulnerable {
		t.Errorf("stack with a notify finding = %+v, want its findings summed, one revoked, none unscanned, vulnerable", got)
	}
	got = rollByName(RollUp([]ImageState{noFinding}, rollThresholds, false, rollAt).Stacks, "shop")
	if got.Coverage.Revoked != 1 || got.Coverage.NotScanned != 0 || got.Unscanned != 0 || got.State != BadgeNotScanned {
		t.Errorf("stack with no notify finding = %+v, want one revoked and not_scanned, never clean", got)
	}
	// A clean image beside a revoked one does not make the group clean.
	got = rollByName(RollUp([]ImageState{noFinding, groupImage("c", ImageScanned, &vulns.Summary{}, time.Hour)}, rollThresholds, false, rollAt).Stacks, "shop")
	if got.State != BadgeNotScanned {
		t.Errorf("stack = %+v, want not_scanned while one image is revoked", got)
	}
}

// T-34-07: a local environment's groups are all agent_needed, whatever the shared results say.
func TestRollUpLocalForcesAgentNeeded(t *testing.T) {
	clean := groupImage("c", ImageScanned, &vulns.Summary{}, time.Hour)
	clean.Containers[0].Service = "web"
	vuln := groupImage("v", ImageScanned, &vulns.Summary{High: 1, Notify: 1, WorstTenths: 75}, time.Hour)
	scanning := groupImage("s", ImageScanning, nil, 0)

	got := RollUp([]ImageState{clean, vuln, scanning}, rollThresholds, true, rollAt)
	all := slices.Concat(got.Stacks, got.Services, got.Containers, []Rollup{got.Environment})
	if len(all) != 1+1+3+1 {
		t.Fatalf("groups = %d, want one stack, one service, three containers and the environment", len(all))
	}
	for _, r := range all {
		if r.State != BadgeAgentNeeded || r.Reason != ReasonLocalSocketOnly || r.DBLevel != envs.VulnDBLevelNone {
			t.Errorf("%s %q = state %q reason %q db %q, want agent_needed for a local environment", r.Kind, r.Name, r.State, r.Reason, r.DBLevel)
		}
	}
	if empty := RollUp(nil, rollThresholds, true, rollAt); empty.Environment.State != BadgeAgentNeeded {
		t.Errorf("empty local environment = %q, want agent_needed", empty.Environment.State)
	}
}

func TestRollUpEnvironmentUsesContainerImagesOnly(t *testing.T) {
	shared := groupImage("a", ImageScanned, &vulns.Summary{High: 1, Notify: 1, WorstTenths: 75}, time.Hour)
	shared.Containers = append(shared.Containers, HolderContainer{ID: "a2", Name: "c-a2", NodeID: "n2"})
	other := groupImage("b", ImageScanned, &vulns.Summary{Critical: 2, Notify: 2, WorstTenths: 98}, time.Hour)
	unused := ImageState{State: ImageScanned, HasResult: true, Verdict: &ImageVerdict{Summary: vulns.Summary{Critical: 9, Notify: 9, WorstTenths: 100}}, ScannedAt: badgeAt}

	got := RollUp([]ImageState{shared, other, unused}, rollThresholds, false, rollAt)
	env := got.Environment
	if env.Kind != RollupEnvironment || env.Images != 2 || env.Summary.Notify != 3 || env.Summary.Critical != 2 || env.Summary.High != 1 || env.State != BadgeVulnerable {
		t.Errorf("environment = %+v, want the two images containers use, each summed once", env)
	}
	if got.LastScanAt.IsZero() {
		t.Errorf("lastScanAt = %v, want the newest scan of any image held", got.LastScanAt)
	}

	// An environment no container uses an image of has nothing scanned.
	none := RollUp([]ImageState{unused}, rollThresholds, false, rollAt)
	if none.Environment.Images != 0 || none.Environment.State != BadgeNotScanned {
		t.Errorf("environment with no container images = %+v, want 0 images and not_scanned", none.Environment)
	}
}

func TestRollUpWorstIsMax(t *testing.T) {
	a := rollImage(vulns.Summary{Critical: 1, WorstTenths: 98}, nil, HolderContainer{ID: "c1", Name: "a", Service: "web", NodeID: "n1"})
	b := rollImage(vulns.Summary{High: 1, WorstTenths: 75}, nil, HolderContainer{ID: "c2", Name: "b", Service: "web", NodeID: "n1"})
	for _, imgs := range [][]ImageState{{a, b}, {b, a}} {
		if web := rollByName(RollUp(imgs, rollThresholds, false, rollAt).Services, "web"); web.Summary.WorstTenths != 98 || web.Images != 2 {
			t.Errorf("service web = %+v, want worst 98 of two images", web)
		}
	}
}

func TestRollUpOrder(t *testing.T) {
	empty := RollUp(nil, rollThresholds, false, rollAt)
	if empty.Stacks == nil || empty.Services == nil || empty.Containers == nil || len(empty.Stacks)+len(empty.Services)+len(empty.Containers) != 0 {
		t.Errorf("empty environment = %#v, want three empty, non-nil lists", empty)
	}

	img := rollImage(vulns.Summary{}, []string{"zeta", "alpha"},
		HolderContainer{ID: "c9", Name: "b", Service: "svc-b", NodeID: "n1"},
		HolderContainer{ID: "c2", Name: "b", NodeID: "n1"},
		HolderContainer{ID: "c1", Name: "a", Service: "svc-a", NodeID: "n1"})
	got := RollUp([]ImageState{img}, rollThresholds, false, rollAt)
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
	got, err := v.Rollups(ctx, "env-a", false)
	if err != nil {
		t.Fatal(err)
	}
	web := rollByName(got.Services, "web")
	want := vulns.Summary{Critical: 1, High: 1, Low: 1, Notify: 2, NotifyCritical: 1, NotifyHigh: 1, Block: 1, Fixable: 1, NoFix: 2, WorstTenths: 98}
	if web.Summary != want || got.Thresholds != rollThresholds {
		t.Errorf("rollups = %+v, want service web with %+v", got, want)
	}

	// Another environment holds nothing: it reads none of env-a's rollups.
	other, err := v.Rollups(testsupport.Context(t), "env-b", false)
	if err != nil || !reflect.DeepEqual(other, RollUp(nil, rollThresholds, false, rollAt)) {
		t.Errorf("env-b rollups = %+v, %v, want empty", other, err)
	}
}
