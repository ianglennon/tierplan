// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package stackops_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/stackops/stackopstest"
	"github.com/ianglennon/tierplan/internal/stacks"
	"github.com/ianglennon/tierplan/proto/testsupport"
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

// siteSvc is a service of the stack named site as a swarm holds it after a deploy: it runs image, which the compose file
// wrote as written.
func siteSvc(short, image, written string) dockertest.FakeService {
	owned := map[string]string{"com.docker.stack.namespace": "site", "tierplan.stack.id": "stack-site", stacks.LabelSwarmImage: written}
	return dockertest.FakeService{ID: "svc-" + short, Name: "site_" + short, Mode: "replicated", Image: image, Version: 3, Labels: owned, Desired: 1, Running: 1}
}

// gateImagesOf are the services the gate was asked about, by swarm service name.
func gateImagesOf(g *stackopstest.FakeScanGate) map[string]stackops.GateImage {
	out := map[string]stackops.GateImage{}
	for _, req := range g.Requests() {
		for _, img := range req.Images {
			out[img.Service] = img
		}
	}
	return out
}

// TestGateSwarmIncomingSet (D-20, D-11): only the images whose digest changes reach the gate. One stack holds a service of
// each kind.
func TestGateSwarmIncomingSet(t *testing.T) {
	t.Parallel()
	const compose = `services:
  keep:
    image: nginx:1.25
  same:
    image: nginx:1.26
  moved:
    image: nginx:1.27
  written:
    image: nginx:1.24@sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee
  writtensame:
    image: nginx:1.23@sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee
  local:
    image: myapp:1
  fresh:
    image: nginx:1.28
    deploy:
      placement:
        constraints: [node.role == worker]
`
	rig := newSwarmRig(t, func(c *dockertest.FakeConfig) {
		c.Images = []dockertest.FakeImage{{ID: localImageID, RepoTags: []string{localImageRef}}}
	},
		siteSvc("keep", "nginx:1.25@"+digestOf("a"), "nginx:1.25"),
		siteSvc("same", "nginx:1.26@"+digestOf("c"), "nginx:1.26"),
		siteSvc("moved", "nginx:1.27@"+digestOf("a"), "nginx:1.27"),
		siteSvc("written", "nginx:1.24@"+digestOf("f"), "nginx:1.24@"+digestOf("f")),
		siteSvc("writtensame", "nginx:1.23@"+digestOf("e"), "nginx:1.23@"+digestOf("e")),
	)
	rig.fake.SetDistributionDigest("docker.io/library/nginx:1.26", digestOf("c"))
	rig.fake.SetDistributionDigest("docker.io/library/nginx:1.27", digestOf("b"))
	rig.fake.SetDistributionDigest("docker.io/library/nginx:1.28", digestOf("d"))
	rig.fake.SetDistributionFailure("docker.io/library/myapp:1", 404, "pull access denied for myapp")
	gate := stackopstest.NewFakeScanGate()
	rig.deps.Scan = gate
	_, in := stackInput(t, "site", compose, nil)
	in.Update = map[string]bool{"same": true, "moved": true}

	res, job := rig.deploy(t, in)
	if !res.OK() || job.State != jobs.JobDone {
		t.Fatalf("deploy = %+v, job = %s %v", res, job.State, itemStates(job))
	}
	got := gateImagesOf(gate)
	names := make([]string, 0, len(got))
	for n := range got {
		names = append(names, n)
	}
	slices.Sort(names)
	if want := []string{"site_fresh", "site_local", "site_moved", "site_written"}; !slices.Equal(names, want) {
		t.Fatalf("the gate was asked about %v, want %v: a kept digest, one that resolves to the digest it runs and a digest written the same are not sent", names, want)
	}
	if img := got["site_moved"]; img.Ref != "nginx:1.27@"+digestOf("b") || img.Local {
		t.Errorf("moved = %+v, want the new digest", img)
	}
	if img := got["site_written"]; img.Ref != "nginx:1.24@"+digestOf("e") {
		t.Errorf("written = %+v, want the digest as written", img)
	}
	if img := got["site_local"]; !img.Local || img.Ref != localImageID {
		t.Errorf("local = %+v, want the image ID marked local", img)
	}
	fresh := got["site_fresh"]
	if fresh.Ref != "nginx:1.28@"+digestOf("d") || !slices.Equal(fresh.Constraints, []string{"node.role == worker"}) {
		t.Errorf("fresh = %+v, want a new service carrying its placement constraint", fresh)
	}
	if want := []string{"linux/amd64", "linux/arm64"}; !slices.Equal(fresh.Platforms, want) {
		t.Errorf("fresh platforms = %v, want %v", fresh.Platforms, want)
	}
	if len(fresh.Nodes) != 0 {
		t.Errorf("fresh nodes = %v, want none for a swarm deploy", fresh.Nodes)
	}
}

// scanDone asserts the scan item ended done with the skip code and the job ended done.
func scanDone(t *testing.T, job jobs.Job, skip string) {
	t.Helper()
	scan := itemByID(t, job, stackops.ItemScan)
	if scan.State != jobs.ItemDone || scan.Result["skip"] != skip {
		t.Errorf("scan item = %s %v, want done with skip=%s (never skipped: the job would not read done)", scan.State, scan.Result, skip)
	}
	if job.State != jobs.JobDone {
		t.Errorf("job = %s %v, want done", job.State, itemStates(job))
	}
}

// TestGateExemptSwarmRollback (D-21): a deploy that restores a revision is exempt, whatever changes, and the exemption
// comes from the call path alone.
func TestGateExemptSwarmRollback(t *testing.T) {
	t.Parallel()
	rig := newSwarmRig(t, nil)
	rig.fake.SetDistributionDigest("docker.io/library/nginx:1.27", digestOf("b"))
	_, in := stackInput(t, "site", pinCompose("nginx:1.27"), nil)
	in.Pins, in.RevisionID = &memPins{}, "rev-2"
	if res, job := rig.deploy(t, in); !res.OK() || job.State != jobs.JobDone {
		t.Fatalf("deploy of revision 2 = %+v job %s %v", res, job.State, itemStates(job))
	}
	gate := stackopstest.NewFakeScanGate()
	rig.deps.Scan = gate
	in.RevisionID, in.Rollback = "rev-3", true
	in.Reviewed = map[string]string{"site_web": "nginx:1.27@" + digestOf("a")}

	res, job := rig.deploy(t, in)
	if !res.OK() {
		t.Fatalf("roll back = %+v job %s %v", res, job.State, itemStates(job))
	}
	if n := gate.Judged(); n != 0 {
		t.Errorf("the gate was asked %d times for a roll back, want never", n)
	}
	scanDone(t, job, stackops.SkipRollback)
}

// TestGateExemptSwarmKeepOnly (D-20, GATE-01): a redeploy that keeps every running digest has nothing to check, pulls
// nothing, and still ends done.
func TestGateExemptSwarmKeepOnly(t *testing.T) {
	t.Parallel()
	rig := newSwarmRig(t, nil)
	rig.fake.SetDistributionDigest("docker.io/library/nginx:1.27", digestOf("a"))
	_, in := stackInput(t, "site", pinCompose("nginx:1.27"), nil)
	if res, job := rig.deploy(t, in); !res.OK() || job.State != jobs.JobDone {
		t.Fatalf("first deploy = %+v job %s %v", res, job.State, itemStates(job))
	}
	gate := stackopstest.NewFakeScanGate()
	rig.deps.Scan = gate
	// The tag moves in the registry; nothing in the file changes, so the deploy keeps what runs.
	rig.fake.SetDistributionDigest("docker.io/library/nginx:1.27", digestOf("b"))
	before := len(pulls(rig))

	res, job := rig.deploy(t, in)
	if !res.OK() {
		t.Fatalf("redeploy = %+v job %s %v", res, job.State, itemStates(job))
	}
	if n := gate.Judged(); n != 0 {
		t.Errorf("the gate was asked %d times for a deploy that moves no digest, want never", n)
	}
	if after := len(pulls(rig)); after != before {
		t.Errorf("pulls went from %d to %d, want none", before, after)
	}
	scanDone(t, job, stackops.SkipNoImageChanges)
}

// TestGateSwarmSkipsWhenNotGated (D-02, D-03): an environment that is not gated, or a server with no gate, shows the step
// as done with the reason, and the deploy goes on.
func TestGateSwarmSkipsWhenNotGated(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		gate func() stackops.ScanGate
		skip string
	}{
		{"scanning off", func() stackops.ScanGate {
			g := stackopstest.NewFakeScanGate()
			g.PolicyAnswer = stackops.GatePolicy{Skip: stackops.SkipScanningOff}
			return g
		}, stackops.SkipScanningOff},
		{"agent needed", func() stackops.ScanGate {
			g := stackopstest.NewFakeScanGate()
			g.PolicyAnswer = stackops.GatePolicy{Skip: stackops.SkipAgentNeeded}
			return g
		}, stackops.SkipAgentNeeded},
		{"no gate", func() stackops.ScanGate { return nil }, stackops.SkipGateOff},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rig := newSwarmRig(t, nil)
			rig.fake.SetDistributionDigest("docker.io/library/nginx:1.27", digestOf("a"))
			rig.deps.Scan = tc.gate()
			_, in := stackInput(t, "site", pinCompose("nginx:1.27"), nil)

			res, job := rig.deploy(t, in)
			if !res.OK() {
				t.Fatalf("deploy = %+v job %s %v", res, job.State, itemStates(job))
			}
			if g, ok := rig.deps.Scan.(*stackopstest.FakeScanGate); ok && g.Judged() != 0 {
				t.Errorf("the gate was asked %d times, want never", g.Judged())
			}
			scanDone(t, job, tc.skip)
		})
	}
}

// What the gate pulls (D-13) and what is removed again when the deploy stops before it switches (GATE-06, D-18).

const (
	gateAppCompose = "services:\n  app:\n    image: " + appImage + "\n  web:\n    image: nginx:1.27\n"
	// gateAppExternal is a stack whose external network does not exist, so the deploy stops at its networks step, before
	// anything is written.
	gateAppExternal = "services:\n  app:\n    image: " + appImage + "\n    networks: [shared]\nnetworks:\n  shared:\n    external: true\n    name: org_shared\n"
)

// gatePulls pulls every image of the request on the node the way the gate does, and records the ones the node lacked as the
// ledger the verdict carries. A request that carries no Pull is a failure of the seam.
func gatePulls(t *testing.T, ctx context.Context, rig *swarmRig, g *stackopstest.FakeScanGate, req stackops.GateRequest) {
	t.Helper()
	if req.Pull == nil {
		t.Error("the request carries no Pull for the gate to pull with")
		return
	}
	for _, img := range req.Images {
		pulled, err := req.Pull(ctx, rig.envID, img.Ref)
		if err != nil {
			t.Errorf("Pull(%s) = %v", img.Ref, err)
			continue
		}
		if pulled {
			g.Verdict.Pulled = append(g.Verdict.Pulled, stackops.PulledImage{NodeID: rig.envID, Ref: img.Ref})
		}
	}
}

// imageRemovals are the removals of an image the fake engine received, as they were sent.
func imageRemovals(rig *swarmRig) []string {
	var out []string
	for _, w := range rig.fake.Writes() {
		if strings.HasPrefix(w, "DELETE /images/") {
			out = append(out, w)
		}
	}
	return out
}

// deployUnder runs DeploySwarm as a job on a context the test owns, so the test can cancel it from inside the gate.
func (r *swarmRig) deployUnder(t *testing.T, ctx context.Context, in stackops.SwarmDeployInput) (stackops.DeployResult, jobs.Job) {
	t.Helper()
	in = r.asCaller(t, in)
	var res stackops.DeployResult
	done := make(chan struct{})
	job, err := r.hub.Start(jobs.Spec{Kind: "stack_deploy", EnvID: r.envID, Owner: "user:test", Items: deployItems()},
		func(_ context.Context, rep *jobs.Reporter) {
			defer close(done)
			res = r.deps.DeploySwarm(ctx, in, rep)
		})
	if err != nil {
		t.Fatal(err)
	}
	ended, err := r.hub.Wait(testsupport.Context(t), job.ID)
	if err != nil {
		t.Fatal(err)
	}
	testsupport.Await(t, "the deploy function to return", done)
	return res, ended
}

// gateRig is a swarm rig whose registry knows both images of gateAppCompose, with a stored credential for acme/ and a
// scripted gate that pulls what it is asked to.
func gateRig(t *testing.T, tune func(*dockertest.FakeConfig)) (*swarmRig, *stackopstest.FakeScanGate) {
	t.Helper()
	rig := newSwarmRig(t, tune)
	withCredential(t, rig)
	rig.fake.SetDistributionDigest("ghcr.io/acme/app:1", digestOf("b"))
	rig.fake.SetDistributionDigest("docker.io/library/nginx:1.27", digestOf("c"))
	gate := stackopstest.NewFakeScanGate()
	rig.deps.Scan = gate
	return rig, gate
}

// gateAppRef is the reference the deploy pins the app image to.
func gateAppRef() string { return appImage + "@" + digestOf("b") }

// gateImageID is the ID the fake engine gives an image the gate pulled by that digest reference: the fake derives it from
// the full name it stores.
func gateImageID(name, digest string) string {
	sum := sha256.Sum256([]byte("image:" + name + "@" + digest))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func TestGateSwarmPullUsesDeployCredential(t *testing.T) {
	t.Parallel()
	rig, gate := gateRig(t, nil)
	ctx := testsupport.Context(t)
	var again bool
	var againErr error
	gate.OnJudge = func(req stackops.GateRequest) {
		gatePulls(t, ctx, rig, gate, req)
		if req.Pull != nil {
			again, againErr = req.Pull(ctx, rig.envID, gateAppRef())
		}
	}
	_, in := stackInput(t, "site", gateAppCompose, nil)

	res, job := rig.deploy(t, in)
	if !res.OK() || job.State != jobs.JobDone {
		t.Fatalf("deploy = %+v job %s %v", res, job.State, itemStates(job))
	}
	headers := rig.fake.PullAuth()
	// Both images are pulled once, the private one with the stored credential and the public one anonymously; the second
	// ask for an image the node now has pulls nothing.
	if len(headers) != 2 {
		t.Fatalf("pulls carried %d headers, want 2 (one per image, none for the repeat): %q", len(headers), headers)
	}
	var withAuth, anonymous int
	for _, header := range headers {
		if header == "" {
			anonymous++
			continue
		}
		raw, err := base64.URLEncoding.DecodeString(header)
		var got struct{ Username, Password string }
		if err != nil || json.Unmarshal(raw, &got) != nil || got.Username != "bot" || got.Password != prePullSecret {
			t.Errorf("a pull was sent %q, want the ghcr credential", header)
		}
		withAuth++
	}
	if withAuth != 1 || anonymous != 1 {
		t.Errorf("pulls with a credential %d, anonymous %d, want one of each", withAuth, anonymous)
	}
	if againErr != nil || again {
		t.Errorf("a second Pull of an image the node has = (%v, %v), want (false, nil)", again, againErr)
	}
	if got := len(gate.Verdict.Pulled); got != 2 {
		t.Errorf("the gate's ledger holds %d images, want both it pulled", got)
	}
	// The credential is in no item and no line of the job.
	raw, _ := json.Marshal(job)
	out, _ := rig.hub.Output(job.ID)
	for _, header := range headers {
		if header != "" && (strings.Contains(string(raw), header) || strings.Contains(outputText(out), header)) {
			t.Error("the job holds the registry header")
		}
	}
	if strings.Contains(string(raw), prePullSecret) || strings.Contains(outputText(out), prePullSecret) {
		t.Error("the job holds the secret of the credential")
	}
}

func TestGateCleanupSwarmOnCancel(t *testing.T) {
	t.Parallel()
	rig, gate := gateRig(t, nil)
	ctx, cancel := context.WithCancel(testsupport.Context(t))
	gate.Verdict.Outcome = stackops.GateCancelled
	gate.OnJudge = func(req stackops.GateRequest) {
		gatePulls(t, context.Background(), rig, gate, req)
		cancel()
	}
	_, in := stackInput(t, "site", pinCompose(appImage), nil)

	res, job := rig.deployUnder(t, ctx, in)
	if res.Code != stackops.CodeCancelled || res.Wrote {
		t.Fatalf("result = %+v, want cancelled with nothing written", res)
	}
	if got := itemStates(job); got[stackops.ItemScan] != "cancelled:cancelled" || got[stackops.ItemNetworks] != "cancelled:not_run" && got[stackops.ItemNetworks] != "cancelled:cancelled" {
		t.Errorf("items = %v, want the scan step cancelled and the rest not run", got)
	}
	removals := imageRemovals(rig)
	if len(removals) != 1 || !strings.Contains(removals[0], digestOf("b")) || strings.Contains(removals[0], "force") {
		t.Fatalf("image removals = %v, want exactly one, for the app image, without force", removals)
	}
	if got := itemByID(t, job, stackops.ItemCleanup).Result["scanPulledRemoved"]; got != "1" {
		t.Errorf("cleanup result = %v, want scanPulledRemoved=1", itemByID(t, job, stackops.ItemCleanup).Result)
	}
}

func TestGateCleanupSwarmFailureBeforeWrite(t *testing.T) {
	t.Parallel()
	rig, gate := gateRig(t, func(c *dockertest.FakeConfig) {
		c.Images = []dockertest.FakeImage{{ID: localImageID, RepoTags: []string{"keepme:1"}}}
	})
	ctx := testsupport.Context(t)
	gate.OnJudge = func(req stackops.GateRequest) { gatePulls(t, ctx, rig, gate, req) }
	_, in := stackInput(t, "site", gateAppExternal, nil)

	res, job := rig.deploy(t, in)
	if res.Code != stackops.CodeExternalMissing || res.Wrote {
		t.Fatalf("result = %+v, want the network failure's code with nothing written", res)
	}
	if got := itemStates(job); got[stackops.ItemNetworks] != "failed:"+stackops.CodeExternalMissing {
		t.Errorf("items = %v, want the networks step to stop the deploy", got)
	}
	removals := imageRemovals(rig)
	if len(removals) != 1 || !strings.Contains(removals[0], digestOf("b")) || strings.Contains(removals[0], "force") {
		t.Fatalf("image removals = %v, want exactly one, for the app image the gate pulled, never forced, never another image", removals)
	}
	cleanup := itemByID(t, job, stackops.ItemCleanup)
	if cleanup.Result["scanPulledRemoved"] != "1" || cleanup.Result["scanPulledLeft"] != "" {
		t.Errorf("cleanup result = %v, want one image removed and none left", cleanup.Result)
	}
}

func TestGateNoCleanupWhenDeployProceeds(t *testing.T) {
	t.Parallel()
	rig, gate := gateRig(t, nil)
	ctx := testsupport.Context(t)
	gate.OnJudge = func(req stackops.GateRequest) { gatePulls(t, ctx, rig, gate, req) }
	_, in := stackInput(t, "site", gateAppCompose, nil)

	res, job := rig.deploy(t, in)
	if !res.OK() || job.State != jobs.JobDone {
		t.Fatalf("deploy = %+v job %s %v", res, job.State, itemStates(job))
	}
	if len(gate.Verdict.Pulled) == 0 {
		t.Fatal("the gate pulled nothing, so the test proves nothing")
	}
	if got := imageRemovals(rig); len(got) != 0 {
		t.Errorf("image removals = %v, want none: the deploy switched to what the gate pulled", got)
	}
	if got := itemByID(t, job, stackops.ItemCleanup).Result; got["scanPulledRemoved"] != "" {
		t.Errorf("cleanup result = %v, want nothing about gate pulls", got)
	}
}

func TestGateCleanupKeepsUsedImage(t *testing.T) {
	t.Parallel()
	busy := gateImageID("ghcr.io/acme/app", digestOf("b"))
	rig, gate := gateRig(t, func(c *dockertest.FakeConfig) { c.BusyImages = []string{busy} })
	ctx := testsupport.Context(t)
	gate.OnJudge = func(req stackops.GateRequest) { gatePulls(t, ctx, rig, gate, req) }
	_, in := stackInput(t, "site", gateAppExternal, nil)

	res, job := rig.deploy(t, in)
	if res.Code != stackops.CodeExternalMissing || res.Wrote {
		t.Fatalf("result = %+v, want the original failure, unchanged by the cleanup", res)
	}
	if got := itemStates(job); got[stackops.ItemNetworks] != "failed:"+stackops.CodeExternalMissing || got[stackops.ItemCleanup] != "skipped:not_run" {
		t.Errorf("items = %v, want the same states as without a cleanup problem", got)
	}
	cleanup := itemByID(t, job, stackops.ItemCleanup)
	if cleanup.Result["scanPulledRemoved"] != "0" {
		t.Errorf("cleanup result = %v, want scanPulledRemoved=0", cleanup.Result)
	}
	var left []struct{ Image, Node string }
	if err := json.Unmarshal([]byte(cleanup.Result["scanPulledLeft"]), &left); err != nil || len(left) != 1 || left[0].Image != appImage || left[0].Node == "" {
		t.Errorf("scanPulledLeft = %q, want the app image and the node it stayed on", cleanup.Result["scanPulledLeft"])
	}
}
