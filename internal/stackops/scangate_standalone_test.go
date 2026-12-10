// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package stackops_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/stackops/stackopstest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The scan-before-switch gate of a standalone deploy (phase 35, GATE-01, GATE-05, GATE-06): a step after the pre-pull and
// before the SDK's up asks the gate about the images the up switches to, on the host that already holds them.

func TestStandaloneItemsIncludeScan(t *testing.T) {
	t.Parallel()
	ids := stackops.StandaloneDeployItems()
	at := slices.Index(ids, stackops.ItemScan)
	if at < 0 || ids[at-1] != stackops.ItemLookup || ids[at+1] != stackops.ItemNetworks {
		t.Fatalf("StandaloneDeployItems = %v, want scan right after lookup and before networks", ids)
	}
	for name, specs := range map[string][]jobs.ItemSpec{"standalone": stackops.StandaloneItemSpecs(), "system": stackops.SystemItemSpecs()} {
		var order []string
		for _, s := range specs {
			order = append(order, s.ID)
			if s.ID == stackops.ItemScan && (s.Label != "Check for vulnerabilities" || s.Kind != stackops.KindStep) {
				t.Errorf("%s scan spec = %+v, want the step labelled Check for vulnerabilities", name, s)
			}
		}
		if at := slices.Index(order, stackops.ItemScan); at < 0 || order[at-1] != stackops.ItemLookup || order[at+1] != stackops.ItemNetworks {
			t.Errorf("%s specs = %v, want scan after lookup and before networks", name, order)
		}
	}
	var specIDs []string
	for _, s := range stackops.StandaloneItemSpecs() {
		specIDs = append(specIDs, s.ID)
	}
	if !slices.Equal(specIDs, ids) {
		t.Errorf("StandaloneItemSpecs order = %v, want the order of StandaloneDeployItems %v", specIDs, ids)
	}
}

// runningWeb is a standalone host that runs web of the compose file webStandalone at the pin A and a gate that passes.
func runningWeb(t *testing.T, pin string, tune func(*dockertest.FakeConfig)) (*swarmRig, *upStandIn, *stackopstest.FakeScanGate) {
	t.Helper()
	hash := preparedHash(t, "demo", webStandalone, map[string]string{"web": pin})["web"]
	rig := newSwarmRig(t, func(c *dockertest.FakeConfig) {
		standalone(c)
		c.TasksFollowWrites = false
		c.Containers = []dockertest.FakeContainer{deployedContainer("demo", "web", hash, "nginx:1.27-alpine", pin)}
		if tune != nil {
			tune(c)
		}
	})
	stand := &upStandIn{}
	rig.deps.Up = stand.up
	gate := stackopstest.NewFakeScanGate()
	rig.deps.Scan = gate
	return rig, stand, gate
}

func (u *upStandIn) callCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.calls
}

func TestGateStandaloneJudgesChangedService(t *testing.T) {
	t.Parallel()
	running := "nginx:1.27-alpine@" + digestOf("a")
	rig, stand, gate := runningWeb(t, running, nil)
	rig.fake.SetDistributionDigest("docker.io/library/nginx:1.27-alpine", digestOf("b"))
	var pullsAtJudge, upsAtJudge int
	var creates []string
	gate.OnJudge = func(stackops.GateRequest) {
		pullsAtJudge, upsAtJudge = len(pulls(rig)), stand.callCount()
		for _, w := range rig.fake.Writes() {
			if strings.Contains(w, "/containers/create") || strings.Contains(w, "/networks/create") || strings.Contains(w, "/volumes/create") {
				creates = append(creates, w)
			}
		}
	}
	in := standaloneInput("demo", webStandalone)
	in.Update = map[string]bool{"web": true}

	res, job := rig.deployStandalone(t, in)

	if !res.OK() || job.State != jobs.JobDone {
		t.Fatalf("deploy = %+v, job = %s %v", res, job.State, itemStates(job))
	}
	want := "nginx:1.27-alpine@" + digestOf("b")
	reqs := gate.Requests()
	if len(reqs) != 1 {
		t.Fatalf("the gate was asked %d times, want once", len(reqs))
	}
	req := reqs[0]
	if req.EnvID != rig.envID || req.SubjectKind != "stack" || req.Subject != "demo" || len(req.Images) != 1 {
		t.Fatalf("request = %+v, want the environment, a stack named demo and one image", req)
	}
	img := req.Images[0]
	if img.Service != "web" || img.Ref != want || !slices.Equal(img.Nodes, []string{rig.envID}) {
		t.Errorf("image = %+v, want web at %s on the host's node %s", img, want, rig.envID)
	}
	// The gate runs after the pre-pull put the image on the host, and before the up or any create.
	if pullsAtJudge != 1 {
		t.Errorf("pulls when the gate was asked = %d, want the pre-pull done (1)", pullsAtJudge)
	}
	if upsAtJudge != 0 || len(creates) != 0 {
		t.Errorf("when the gate was asked the up had run %d times and created %v, want nothing created", upsAtJudge, creates)
	}
	if stand.callCount() != 1 || stand.project == nil || stand.project.Services["web"].Image != want {
		t.Errorf("the up ran %d times with %+v, want once with web at exactly the reference the gate was given", stand.callCount(), stand.project)
	}
	scan := itemByID(t, job, stackops.ItemScan)
	if scan.State != jobs.ItemDone || scan.Result["outcome"] != stackops.GatePassed {
		t.Errorf("scan item = %s %v, want done with outcome passed", scan.State, scan.Result)
	}
	if !res.Wrote {
		t.Error("Wrote = false, want true after the up ran")
	}
}

// TestGateStandaloneIncomingSet (D-20, Pitfall 4): a service whose container stays, or whose image is the one it runs, is
// not sent; a service the host does not run yet is.
func TestGateStandaloneIncomingSet(t *testing.T) {
	t.Parallel()
	const compose = "services:\n  web:\n    image: nginx:1.27-alpine\n  fresh:\n    image: nginx:1.28\n"
	running := "nginx:1.27-alpine@" + digestOf("a")
	hash := preparedHash(t, "demo", compose, map[string]string{"web": running, "fresh": "nginx:1.28@" + digestOf("d")})["web"]
	rig := newSwarmRig(t, func(c *dockertest.FakeConfig) {
		standalone(c)
		c.TasksFollowWrites = false
		c.Containers = []dockertest.FakeContainer{deployedContainer("demo", "web", hash, "nginx:1.27-alpine", running)}
	})
	rig.fake.SetDistributionDigest("docker.io/library/nginx:1.27-alpine", digestOf("b")) // the tag moved; web is not updated
	rig.fake.SetDistributionDigest("docker.io/library/nginx:1.28", digestOf("d"))
	rig.deps.Up = (&upStandIn{}).up
	gate := stackopstest.NewFakeScanGate()
	rig.deps.Scan = gate

	res, job := rig.deployStandalone(t, standaloneInput("demo", compose))

	if !res.OK() || job.State != jobs.JobDone {
		t.Fatalf("deploy = %+v, job = %s %v", res, job.State, itemStates(job))
	}
	reqs := gate.Requests()
	if len(reqs) != 1 || len(reqs[0].Images) != 1 || reqs[0].Images[0].Service != "fresh" || reqs[0].Images[0].Ref != "nginx:1.28@"+digestOf("d") {
		t.Fatalf("the gate was asked %+v, want only the service the host does not run yet", reqs)
	}
}

// deployStandaloneUnder runs DeployStandalone as a job on a context the test owns, so the test can cancel it from inside
// the gate.
func (r *swarmRig) deployStandaloneUnder(t *testing.T, ctx context.Context, in stackops.StandaloneDeployInput) (stackops.DeployResult, jobs.Job) {
	t.Helper()
	in.EnvID, in.NodeID = r.envID, r.envID
	if in.Caller.Principal == nil {
		in.Caller = stackops.Caller{Principal: r.principal(t, "root", ""), Actor: "root"}
	}
	var res stackops.DeployResult
	done := make(chan struct{})
	job, err := r.hub.Start(jobs.Spec{Kind: "stack_deploy", EnvID: r.envID, Owner: "user:test", Items: stackops.StandaloneItemSpecs()},
		func(_ context.Context, rep *jobs.Reporter) {
			defer close(done)
			res = r.deps.DeployStandalone(ctx, in, rep)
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

// scanSkipRig is a standalone host that runs nothing, so a deploy of webStandalone has an incoming image, whose tag the
// registry knows.
func scanSkipRig(t *testing.T) *swarmRig {
	t.Helper()
	rig := newStandaloneRig(t)
	rig.fake.SetDistributionDigest("docker.io/library/nginx:1.27-alpine", digestOf("a"))
	rig.deps.Up = (&upStandIn{}).up
	return rig
}

func TestGateExemptStandaloneRollback(t *testing.T) {
	t.Parallel()
	older := "nginx:1.27-alpine@" + digestOf("a")
	newer := "nginx:1.27-alpine@" + digestOf("b")
	rig, stand, gate := runningWeb(t, newer, nil)
	in := standaloneInput("demo", webStandalone)
	in.Pins, in.RevisionID, in.Reviewed, in.Rollback = &memPins{}, "rev-3", map[string]string{"web": older}, true

	res, job := rig.deployStandalone(t, in)

	if !res.OK() || stand.callCount() != 1 || res.Updated != 1 {
		t.Fatalf("roll back = %+v after %d runs, want the container recreated from the older image", res, stand.callCount())
	}
	if n := gate.Judged(); n != 0 {
		t.Errorf("the gate was asked %d times for a roll back, want never", n)
	}
	scanDone(t, job, stackops.SkipRollback)
}

func TestGateExemptDeploySystem(t *testing.T) {
	t.Parallel()
	rig := newStandaloneRig(t)
	rig.deps.Up = (&upStandIn{}).up
	gate := stackopstest.NewFakeScanGate()
	rig.deps.Scan = gate

	res, job := rig.deploySystem(t, stackops.SystemDeployInput{NoWait: true})

	if !res.OK() || !res.Wrote {
		t.Fatalf("system deploy = %+v job %s %v, want a new image deployed", res, job.State, itemStates(job))
	}
	if n := gate.Judged(); n != 0 {
		t.Errorf("the gate was asked %d times for TierPlan's own deploy, want never", n)
	}
	scanDone(t, job, stackops.SkipSystem)
}

func TestGateExemptStandaloneKeepOnly(t *testing.T) {
	t.Parallel()
	pin := "nginx:1.27-alpine@" + digestOf("a")
	rig, stand, gate := runningWeb(t, pin, nil)
	// The tag moves in the registry; nothing in the file changes, so the deploy keeps what runs.
	rig.fake.SetDistributionDigest("docker.io/library/nginx:1.27-alpine", digestOf("b"))

	res, job := rig.deployStandalone(t, standaloneInput("demo", webStandalone))

	if !res.OK() || stand.callCount() != 1 {
		t.Fatalf("redeploy = %+v after %d runs", res, stand.callCount())
	}
	if n := gate.Judged(); n != 0 {
		t.Errorf("the gate was asked %d times for a redeploy that keeps every image, want never", n)
	}
	scanDone(t, job, stackops.SkipNoImageChanges)
}

func TestGateStandaloneSkipsWhenNotGated(t *testing.T) {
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
			rig := scanSkipRig(t)
			rig.deps.Scan = tc.gate()

			res, job := rig.deployStandalone(t, standaloneInput("demo", webStandalone))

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

// What the pre-pull puts on the host is removed again when the deploy stops before its up (GATE-06, D-18).

const gateStandaloneApp = "services:\n  app:\n    image: " + appImage + "\n"

func appPins() map[string]string { return map[string]string{"app": appImage + "@" + digestOf("b")} }

func TestGateCleanupStandaloneOnCancel(t *testing.T) {
	t.Parallel()
	rig := newStandaloneRig(t)
	stand := &upStandIn{}
	rig.deps.Up = stand.up
	gate := stackopstest.NewFakeScanGate()
	rig.deps.Scan = gate
	ctx, cancel := context.WithCancel(testsupport.Context(t))
	gate.Verdict.Outcome = stackops.GateCancelled
	gate.OnJudge = func(stackops.GateRequest) { cancel() }
	in := standaloneInput("demo", gateStandaloneApp)
	in.Reviewed = appPins()

	res, job := rig.deployStandaloneUnder(t, ctx, in)

	if res.Code != stackops.CodeCancelled || res.Wrote || stand.callCount() != 0 {
		t.Fatalf("result = %+v after %d runs, want cancelled with nothing written", res, stand.callCount())
	}
	if got := itemStates(job); got[stackops.ItemScan] != "cancelled:cancelled" {
		t.Errorf("items = %v, want the scan step cancelled", got)
	}
	removals := imageRemovals(rig)
	if len(removals) != 1 || !strings.Contains(removals[0], digestOf("b")) || strings.Contains(removals[0], "force") {
		t.Fatalf("image removals = %v, want exactly one, for the app image the pre-pull put there, without force", removals)
	}
	if got := itemByID(t, job, stackops.ItemCleanup).Result["scanPulledRemoved"]; got != "1" {
		t.Errorf("cleanup result = %v, want scanPulledRemoved=1", itemByID(t, job, stackops.ItemCleanup).Result)
	}
}

func TestGateCleanupStandalonePrePullPartialFailure(t *testing.T) {
	t.Parallel()
	rig := newSwarmRig(t, func(c *dockertest.FakeConfig) {
		standalone(c)
		c.TasksFollowWrites = false
		// The services pull in name order, app first. The second image is refused.
		c.PullStatusFor = map[string]dockertest.FakePullStatus{"nginx": {Code: 403, Message: "denied: x"}}
	})
	stand := &upStandIn{}
	rig.deps.Up = stand.up
	in := standaloneInput("demo", "services:\n  app:\n    image: "+appImage+"\n  web:\n    image: nginx:1.27-alpine\n")
	in.Reviewed = map[string]string{"app": appImage + "@" + digestOf("b"), "web": "nginx:1.27-alpine@" + digestOf("c")}

	res, job := rig.deployStandalone(t, in)

	if res.OK() || res.Code != "pull_denied" || res.FailedService != "web" || res.Wrote || stand.callCount() != 0 {
		t.Fatalf("result = %+v after %d runs, want the second pull refused before anything was written", res, stand.callCount())
	}
	removals := imageRemovals(rig)
	if len(removals) != 1 || !strings.Contains(removals[0], digestOf("b")) || strings.Contains(removals[0], "force") {
		t.Fatalf("image removals = %v, want the first image, which pulled, removed again and nothing else", removals)
	}
	if got := itemByID(t, job, stackops.ItemCleanup).Result["scanPulledRemoved"]; got != "1" {
		t.Errorf("cleanup result = %v, want scanPulledRemoved=1", itemByID(t, job, stackops.ItemCleanup).Result)
	}
	if got := itemStates(job); got[stackops.ItemScan] != "skipped:not_run" {
		t.Errorf("items = %v, want the scan step not run after a failed pull", got)
	}
}

func TestGateCleanupNeverRemovesPresentImage(t *testing.T) {
	t.Parallel()
	pin := appImage + "@" + digestOf("b")
	rig := newSwarmRig(t, func(c *dockertest.FakeConfig) {
		standalone(c)
		c.TasksFollowWrites = false
		c.Images = []dockertest.FakeImage{{ID: digestOf("c"), RepoTags: []string{pin}}}
	})
	rig.deps.Up = (&upStandIn{}).up
	gate := stackopstest.NewFakeScanGate()
	rig.deps.Scan = gate
	ctx, cancel := context.WithCancel(testsupport.Context(t))
	gate.Verdict.Outcome = stackops.GateCancelled
	gate.OnJudge = func(stackops.GateRequest) { cancel() }
	in := standaloneInput("demo", gateStandaloneApp)
	in.Reviewed = appPins()

	res, job := rig.deployStandaloneUnder(t, ctx, in)

	if res.Code != stackops.CodeCancelled || res.Wrote {
		t.Fatalf("result = %+v, want cancelled with nothing written", res)
	}
	if got := pulls(rig); len(got) != 0 {
		t.Fatalf("pulls = %v, want none: the host had the image", got)
	}
	if got := imageRemovals(rig); len(got) != 0 {
		t.Errorf("image removals = %v, want none: the host had the image before the deploy", got)
	}
	if got := itemByID(t, job, stackops.ItemCleanup).Result; got["scanPulledRemoved"] != "" {
		t.Errorf("cleanup result = %v, want nothing about pulls", got)
	}
}

func TestGateNoCleanupStandaloneAfterUp(t *testing.T) {
	t.Parallel()
	for name, upErr := range map[string]error{"success": nil, "failure after the up started": errors.New("start failed")} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rig := newStandaloneRig(t)
			stand := &upStandIn{err: upErr}
			rig.deps.Up = stand.up
			rig.deps.Scan = stackopstest.NewFakeScanGate()
			in := standaloneInput("demo", gateStandaloneApp)
			in.Reviewed = appPins()

			res, _ := rig.deployStandalone(t, in)

			if stand.callCount() != 1 || !res.Wrote || res.OK() != (upErr == nil) {
				t.Fatalf("result = %+v after %d runs, want the up to have run", res, stand.callCount())
			}
			if len(pulls(rig)) != 1 {
				t.Fatalf("pulls = %v, want the pre-pull to have pulled the image", pulls(rig))
			}
			if got := imageRemovals(rig); len(got) != 0 {
				t.Errorf("image removals = %v, want none: the up ran", got)
			}
		})
	}
}
