// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package stackops_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/stackops/stackopstest"
)

// The scan-before-switch gate of a swarm deploy (phase 35, GATE-01): a step between the image lookup and the first
// engine write asks the gate about the images whose digest changes.

func TestDeployItemsIncludeScan(t *testing.T) {
	t.Parallel()
	ids := stackops.DeployItems()
	at := slices.Index(ids, stackops.ItemScan)
	if at < 0 || ids[at-1] != stackops.ItemLookup || ids[at+1] != stackops.ItemNetworks {
		t.Fatalf("DeployItems = %v, want scan right after lookup and before networks", ids)
	}
	var specs []string
	for _, s := range stackops.DeployItemSpecs() {
		specs = append(specs, s.ID)
		if s.ID == stackops.ItemScan && (s.Label != "Check for vulnerabilities" || s.Kind != stackops.KindStep) {
			t.Errorf("scan spec = %+v, want the step labelled Check for vulnerabilities", s)
		}
	}
	if !slices.Equal(specs, ids) {
		t.Errorf("DeployItemSpecs order = %v, want the order of DeployItems %v", specs, ids)
	}
}

// swarmWrites are the writes that change the swarm: a network, secret, config or service created or updated.
func swarmWrites(writes []string) []string {
	var out []string
	for _, w := range writes {
		for _, p := range []string{"/networks/create", "/secrets/create", "/configs/create", "/services/create", "/services/svc-web/update"} {
			if strings.Contains(w, p) {
				out = append(out, w)
			}
		}
	}
	return out
}

func TestGateSwarmJudgesChangedPin(t *testing.T) {
	t.Parallel()
	rig := newSwarmRig(t, nil, siteWeb("nginx:1.27@"+digestOf("a")))
	rig.fake.SetDistributionDigest("docker.io/library/nginx:1.27", digestOf("b"))
	gate := stackopstest.NewFakeScanGate()
	var atJudge []string
	gate.OnJudge = func(stackops.GateRequest) { atJudge = rig.fake.Writes() }
	rig.deps.Scan = gate
	_, in := stackInput(t, "site", pinCompose("nginx:1.27"), nil)
	in.Update = map[string]bool{"web": true}

	res, job := rig.deploy(t, in)
	if !res.OK() || job.State != jobs.JobDone {
		t.Fatalf("deploy = %+v, job = %s %v", res, job.State, itemStates(job))
	}
	want := "nginx:1.27@" + digestOf("b")
	reqs := gate.Requests()
	if len(reqs) != 1 {
		t.Fatalf("the gate was asked %d times, want once", len(reqs))
	}
	req := reqs[0]
	if req.EnvID != rig.envID || req.SubjectKind != "stack" || req.Subject != "site" || len(req.Images) != 1 {
		t.Fatalf("request = %+v, want the environment, a stack named site and one image", req)
	}
	if img := req.Images[0]; img.Service != "site_web" || img.Ref != want {
		t.Errorf("image = %+v, want site_web at the pinned reference %s", img, want)
	}
	if got := swarmWrites(atJudge); len(got) != 0 {
		t.Errorf("writes before the gate was asked = %v, want no network, secret, config or service write", got)
	}
	scan := itemByID(t, job, stackops.ItemScan)
	if scan.State != jobs.ItemDone || scan.Result["outcome"] != stackops.GatePassed {
		t.Errorf("scan item = %s %v, want done with outcome passed", scan.State, scan.Result)
	}
	// The digest scanned is the digest deployed.
	ups := rig.fake.ServiceUpdates()
	if len(ups) != 1 || ups[0].Spec.TaskTemplate.ContainerSpec.Image != want {
		t.Fatalf("service updates = %+v, want one at exactly the reference the gate was given", ups)
	}
	if res.Wrote != true {
		t.Errorf("Wrote = false, want true after the service was updated")
	}
}
