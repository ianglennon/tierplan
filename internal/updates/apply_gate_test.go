// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package updates_test

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/registry"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/stackops/stackopstest"
	"github.com/ianglennon/tierplan/internal/updates"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The scan-before-switch gate in the one-click updates (phase 35, GATE-01, GATE-06, D-09, D-12, D-13, D-18, D-26): an update of a
// service or a container asks the gate after its pull and before its first write, never stops on a verdict but a cancel, and
// removes the images its pull added when it stops before it writes.

func itemOf(t *testing.T, job jobs.Job, id string) jobs.Item {
	t.Helper()
	for _, it := range job.Items {
		if it.ID == id {
			return it
		}
	}
	t.Fatalf("job has no %q item: %+v", id, job.Items)
	return jobs.Item{}
}

// imageRemovals are the image deletes the engine served, as "DELETE /images/<name>?<query>".
func imageRemovals(r *applyRig) []string {
	var out []string
	for _, w := range r.fake.Writes() {
		if strings.HasPrefix(w, "DELETE /images/") {
			out = append(out, w)
		}
	}
	return out
}

func imagePulls(r *applyRig) int {
	n := 0
	for _, w := range r.fake.Writes() {
		if strings.HasPrefix(w, "POST /images/create") {
			n++
		}
	}
	return n
}

// atJudge records what the engine had written when the gate was asked.
type atJudge struct {
	mu     sync.Mutex
	writes []string
}

func (a *atJudge) set(w []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.writes = w
}

func (a *atJudge) get() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.writes)
}

func TestUpdateItemSpecsIncludeScan(t *testing.T) {
	t.Parallel()
	ids := func(job jobs.Job) []string {
		var out []string
		for _, it := range job.Items {
			out = append(out, it.ID)
		}
		return out
	}
	t.Run("service", func(t *testing.T) {
		t.Parallel()
		r := newApplyRig(t, nil, swarmService("web", 'a'))
		r.offer("web", dg('b'))
		job := r.run(t, r.request("web", dg('b')))
		if got, want := ids(job), []string{"check", "pull", "scan", "update", "wait"}; !slices.Equal(got, want) {
			t.Errorf("steps = %v, want %v", got, want)
		}
		if got := itemOf(t, job, stackops.ItemScan).Label; got != "Check for vulnerabilities" {
			t.Errorf("scan label = %q", got)
		}
	})
	t.Run("container", func(t *testing.T) {
		t.Parallel()
		r := containerRig(t, nil, appContainer("running"))
		r.offer("app", dg('b'))
		job := r.run(t, r.containerRequest("app", dg('b')))
		if got, want := ids(job), []string{"check", "pull", "scan", "create", "swap", "start", "remove_old"}; !slices.Equal(got, want) {
			t.Errorf("steps = %v, want %v", got, want)
		}
		if got := itemOf(t, job, stackops.ItemScan).Label; got != "Check for vulnerabilities" {
			t.Errorf("scan label = %q", got)
		}
	})
}

func TestGateServiceUpdateJudgesNewImage(t *testing.T) {
	t.Parallel()
	r := newApplyRig(t, nil, swarmService("web", 'a'))
	r.offer("web", dg('b'))
	gate := stackopstest.NewFakeScanGate()
	r.applier.Scan = gate
	var seen atJudge
	gate.OnJudge = func(stackops.GateRequest) { seen.set(r.fake.Writes()) }

	job := r.run(t, r.request("web", dg('b')))

	if job.State != jobs.JobDone {
		t.Fatalf("job = %s %+v, want done", job.State, job.Items)
	}
	reqs := gate.Requests()
	if len(reqs) != 1 {
		t.Fatalf("Judge was asked %d times, want once", len(reqs))
	}
	req := reqs[0]
	if req.EnvID != r.envID || req.SubjectKind != "service" || req.Subject != "web" || len(req.Images) != 1 || req.Caller.Actor != "olive" {
		t.Fatalf("request = %+v", req)
	}
	img := req.Images[0]
	if img.Service != "web" || img.Ref != "registry.test/team/web:1@"+dg('b') || !slices.Equal(img.Nodes, []string{r.envID}) {
		t.Errorf("image = %+v, want web at the pinned new reference on the task node", img)
	}
	// The gate can pull where a snapshot missed the update's own pull, though the nodes are named.
	if req.Pull == nil {
		t.Error("the request carries no Pull, so a node a stale snapshot does not list the image on ends with no holder")
	}
	// The sent write is the one the gate was told about: the digest scanned is the digest deployed.
	if sent := r.fake.ServiceUpdates(); len(sent) != 1 || sent[0].Spec.TaskTemplate.ContainerSpec.Image != img.Ref {
		t.Errorf("service updates = %+v, want one with the reference the gate was given", sent)
	}
	// At Judge time the pull had happened and nothing had been written to the service.
	writes := seen.get()
	if !slices.ContainsFunc(writes, func(w string) bool { return strings.HasPrefix(w, "POST /images/create") }) {
		t.Errorf("writes at Judge = %v, want the pull to have happened", writes)
	}
	if slices.ContainsFunc(writes, func(w string) bool { return strings.Contains(w, "/services/") }) {
		t.Errorf("writes at Judge = %v, want no service update yet", writes)
	}
	scan := itemOf(t, job, stackops.ItemScan)
	if scan.State != jobs.ItemDone || scan.Result["outcome"] != stackops.GatePassed {
		t.Errorf("scan = %s %v, want done with outcome passed", scan.State, scan.Result)
	}
	if run := r.runRow(t, job); run.State != updates.RunDone {
		t.Errorf("run = %s %q, want done", run.State, run.Reason)
	}
}

func TestGateContainerUpdateJudgesNewImage(t *testing.T) {
	t.Parallel()
	r := containerRig(t, nil, appContainer("running"))
	r.offer("app", dg('b'))
	gate := stackopstest.NewFakeScanGate()
	r.applier.Scan = gate
	var seen atJudge
	gate.OnJudge = func(stackops.GateRequest) { seen.set(r.fake.Writes()) }

	job := r.run(t, r.containerRequest("app", dg('b')))

	if job.State != jobs.JobDone {
		t.Fatalf("job = %s %+v, want done", job.State, job.Items)
	}
	reqs := gate.Requests()
	if len(reqs) != 1 {
		t.Fatalf("Judge was asked %d times, want once", len(reqs))
	}
	req := reqs[0]
	if req.SubjectKind != "container" || req.Subject != "app" || len(req.Images) != 1 {
		t.Fatalf("request = %+v", req)
	}
	img := req.Images[0]
	if img.Ref != pinnedApp(dg('b')) || len(img.Nodes) != 1 || img.Nodes[0] == "" {
		t.Errorf("image = %+v, want the pinned new reference on the container's node", img)
	}
	if req.Pull == nil {
		t.Error("the request carries no Pull, so a node a stale snapshot does not list the image on ends with no holder")
	}
	if creates := r.fake.ContainerCreates(); len(creates) != 1 || creates[0].Config.Image != img.Ref {
		t.Errorf("container creates = %+v, want one with the reference the gate was given", creates)
	}
	writes := seen.get()
	if !slices.ContainsFunc(writes, func(w string) bool { return strings.HasPrefix(w, "POST /images/create") }) {
		t.Errorf("writes at Judge = %v, want the pull to have happened", writes)
	}
	if slices.ContainsFunc(writes, func(w string) bool { return strings.HasPrefix(w, "POST /containers/create") }) {
		t.Errorf("writes at Judge = %v, want no container create yet", writes)
	}
	if scan := itemOf(t, job, stackops.ItemScan); scan.State != jobs.ItemDone || scan.Result["outcome"] != stackops.GatePassed {
		t.Errorf("scan = %s %v, want done with outcome passed", scan.State, scan.Result)
	}
	if run := r.runRow(t, job); run.State != updates.RunDone {
		t.Errorf("run = %s %q, want done", run.State, run.Reason)
	}
}

func TestGateServiceUpdateWithNoTasksGivesConstraints(t *testing.T) {
	t.Parallel()
	const secret = "s3cret-token-value-0123"
	r := newApplyRig(t, nil, swarmService("web", 'a'))
	// The only task is on a node nothing reaches, so there is no node to pull on.
	r.fake.SetServiceTasks("web", dockertest.FakeServiceTask{Slot: 1, Node: "node-9", State: "running"})
	cred, err := r.reg.Create(testsupport.Context(t), registry.CreateInput{
		Name: "team", Type: registry.TypeGeneric, Host: "registry.test", Prefix: "team", Username: "bot", Secret: secret,
	}, "admin-1", nil)
	if err != nil {
		t.Fatalf("create credential: %v", err)
	}
	r.heads.set("registry.test/team/web:1", answer{digest: dg('b'), credID: cred.ID})
	gate := stackopstest.NewFakeScanGate()
	gate.Verdict.Outcome = stackops.GateCancelled
	r.applier.Scan = gate
	var first, second bool
	var pullErr error
	gate.OnJudge = func(req stackops.GateRequest) {
		ctx := testsupport.Context(t)
		img := req.Images[0]
		first, pullErr = req.Pull(ctx, r.envID, img.Ref)
		if pullErr == nil {
			second, pullErr = req.Pull(ctx, r.envID, img.Ref)
		}
		// As the real gate does, report what it pulled.
		if first {
			gate.Verdict.Pulled = []stackops.PulledImage{{NodeID: r.envID, Ref: img.Ref}}
		}
	}

	job := r.run(t, r.request("web", dg('b')))

	reqs := gate.Requests()
	if len(reqs) != 1 || len(reqs[0].Images) != 1 {
		t.Fatalf("requests = %+v, want one image", reqs)
	}
	img := reqs[0].Images[0]
	if len(img.Nodes) != 0 || !slices.Equal(img.Constraints, []string{"node.role==manager"}) || reqs[0].Pull == nil {
		t.Errorf("image = %+v, want no nodes, the service's constraints and a Pull", img)
	}
	if pullErr != nil || !first || second {
		t.Errorf("Pull answered %v, %v (err %v), want true for an absent image and false for a present one", first, second, pullErr)
	}
	// The gate's pull carried the credential this update resolved, once: the second call found the image there.
	pulls := r.fake.PullAuth()
	if len(pulls) != 1 || pulls[0] == "" {
		t.Errorf("pull headers = %v, want one pull with the update's credential", pulls)
	}
	if n := len(r.fake.ServiceUpdates()); n != 0 {
		t.Errorf("service updates = %d, want none after a cancel", n)
	}
	// The credential is in no item or output (T-35-12).
	if out, _ := r.hub.Output(job.ID); strings.Contains(fmt.Sprint(out), secret) {
		t.Errorf("the job output holds the registry credential")
	}
	for _, it := range job.Items {
		for k, v := range it.Result {
			if strings.Contains(v, secret) {
				t.Errorf("item %s result %s holds the registry credential", it.ID, k)
			}
		}
	}
	// What the gate pulled is removed again with the cancel.
	if got := imageRemovals(r); len(got) != 1 {
		t.Errorf("image removals = %v, want the image the gate pulled removed", got)
	}
}

func TestGateUpdateSkipsWhenNotGated(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		gate func() stackops.ScanGate
		want string
	}{
		{"no gate", func() stackops.ScanGate { return nil }, stackops.SkipGateOff},
		{"scanning off", func() stackops.ScanGate {
			g := stackopstest.NewFakeScanGate()
			g.PolicyAnswer = stackops.GatePolicy{Gated: false, Skip: stackops.SkipScanningOff}
			return g
		}, stackops.SkipScanningOff},
		{"agent needed", func() stackops.ScanGate {
			g := stackopstest.NewFakeScanGate()
			g.PolicyAnswer = stackops.GatePolicy{Gated: false, Skip: stackops.SkipAgentNeeded}
			return g
		}, stackops.SkipAgentNeeded},
	}
	for _, tc := range tests {
		for _, kind := range []string{"service", "container"} {
			t.Run(tc.name+" "+kind, func(t *testing.T) {
				t.Parallel()
				var r *applyRig
				var req updates.Request
				if kind == "service" {
					r = newApplyRig(t, nil, swarmService("web", 'a'))
					r.offer("web", dg('b'))
					req = r.request("web", dg('b'))
				} else {
					r = containerRig(t, nil, appContainer("running"))
					r.offer("app", dg('b'))
					req = r.containerRequest("app", dg('b'))
				}
				if g := tc.gate(); g != nil {
					r.applier.Scan = g
				}

				job := r.run(t, req)

				if job.State != jobs.JobDone {
					t.Fatalf("job = %s %+v, want done", job.State, job.Items)
				}
				scan := itemOf(t, job, stackops.ItemScan)
				if scan.State != jobs.ItemDone || scan.Result["skip"] != tc.want {
					t.Errorf("scan = %s %v, want done with skip=%s", scan.State, scan.Result, tc.want)
				}
				if g, ok := r.applier.Scan.(*stackopstest.FakeScanGate); ok && g.Judged() != 0 {
					t.Errorf("Judge was asked %d times, want none", g.Judged())
				}
			})
		}
	}
}

// The images an update's pull added are removed when it stops before it writes (GATE-06, D-18).

func cancelGate(r *applyRig) *stackopstest.FakeScanGate {
	gate := stackopstest.NewFakeScanGate()
	gate.Verdict.Outcome = stackops.GateCancelled
	r.applier.Scan = gate
	return gate
}

func TestGateCleanupServiceUpdateOnCancel(t *testing.T) {
	t.Parallel()
	r := newApplyRig(t, nil, swarmService("web", 'a'))
	r.offer("web", dg('b'))
	cancelGate(r)

	job := r.run(t, r.request("web", dg('b')))

	if n := len(r.fake.ServiceUpdates()); n != 0 {
		t.Fatalf("service updates = %d, want none after a cancel at the gate", n)
	}
	removals := imageRemovals(r)
	if len(removals) != 1 || strings.Contains(removals[0], "force") {
		t.Fatalf("image removals = %v, want the pulled image removed once, without force", removals)
	}
	scan := itemOf(t, job, stackops.ItemScan)
	if scan.Result["scanPulledRemoved"] != "1" {
		t.Errorf("scan = %s %v, want scanPulledRemoved=1", scan.State, scan.Result)
	}
	run := r.runRow(t, job)
	if run.State != updates.RunFailed || run.Reason != updates.ReasonCancelled {
		t.Errorf("run = %s %q, want cancelled and not rolled back", run.State, run.Reason)
	}
	if st := stepStates(job); st["update"] != jobs.ItemSkipped || st["wait"] != jobs.ItemSkipped {
		t.Errorf("steps = %v, want the update and the wait skipped", st)
	}
}

func TestGateCleanupContainerUpdateOnCancel(t *testing.T) {
	t.Parallel()
	r := containerRig(t, nil, appContainer("running"))
	r.offer("app", dg('b'))
	cancelGate(r)

	job := r.run(t, r.containerRequest("app", dg('b')))

	if creates := r.fake.ContainerCreates(); len(creates) != 0 {
		t.Fatalf("container creates = %+v, want none after a cancel at the gate", creates)
	}
	removals := imageRemovals(r)
	if len(removals) != 1 || strings.Contains(removals[0], "force") {
		t.Fatalf("image removals = %v, want the pulled image removed once, without force", removals)
	}
	if got := itemOf(t, job, stackops.ItemScan).Result["scanPulledRemoved"]; got != "1" {
		t.Errorf("scan result = %v, want scanPulledRemoved=1", itemOf(t, job, stackops.ItemScan).Result)
	}
	if run := r.runRow(t, job); run.State != updates.RunFailed || run.Reason != updates.ReasonCancelled {
		t.Errorf("run = %s %q, want cancelled", run.State, run.Reason)
	}
}

func TestGateCleanupKeepsPresentImageOnUpdate(t *testing.T) {
	t.Parallel()
	t.Run("service", func(t *testing.T) {
		t.Parallel()
		r := newApplyRig(t, func(c *dockertest.FakeConfig) {
			c.Images = []dockertest.FakeImage{{ID: imgID('2'), RepoTags: []string{"registry.test/team/web:1@" + dg('b')}}}
		}, swarmService("web", 'a'))
		r.offer("web", dg('b'))
		cancelGate(r)

		job := r.run(t, r.request("web", dg('b')))

		if run := r.runRow(t, job); run.Reason != updates.ReasonCancelled {
			t.Fatalf("run = %s %q, want cancelled", run.State, run.Reason)
		}
		if got := imageRemovals(r); len(got) != 0 {
			t.Errorf("image removals = %v, want none: the node had the image before", got)
		}
		if got := itemOf(t, job, stackops.ItemScan).Result; got["scanPulledRemoved"] != "" {
			t.Errorf("scan result = %v, want nothing about pulls", got)
		}
	})
	t.Run("container", func(t *testing.T) {
		t.Parallel()
		r := containerRig(t, func(c *dockertest.FakeConfig) {
			c.Images = append(c.Images, dockertest.FakeImage{ID: imgID('2'), RepoTags: []string{pinnedApp(dg('b'))}})
		}, appContainer("running"))
		r.offer("app", dg('b'))
		cancelGate(r)

		job := r.run(t, r.containerRequest("app", dg('b')))

		if run := r.runRow(t, job); run.Reason != updates.ReasonCancelled {
			t.Fatalf("run = %s %q, want cancelled", run.State, run.Reason)
		}
		if got := imageRemovals(r); len(got) != 0 {
			t.Errorf("image removals = %v, want none: the node had the image before", got)
		}
	})
}

func TestGateNoCleanupAfterServiceWrite(t *testing.T) {
	t.Parallel()
	r := newApplyRig(t, nil, swarmService("web", 'a'))
	r.offer("web", dg('b'))
	r.applier.Scan = stackopstest.NewFakeScanGate()
	// The new tasks are rejected: the update wrote, then rolls back.
	var script []dockertest.FakeServiceTask
	for slot := 1; slot <= 3; slot++ {
		script = append(script, dockertest.FakeServiceTask{Slot: slot, State: "rejected", Desired: "shutdown", Err: "No such image"})
	}
	r.fake.SetServiceTasksWhileImage("web", dg('b'), script...)

	job := r.run(t, r.request("web", dg('b')))

	if run := r.runRow(t, job); run.State != updates.RunRolledBack {
		t.Fatalf("run = %s %q, want rolled_back", run.State, run.Reason)
	}
	if imagePulls(r) != 1 {
		t.Fatalf("image pulls = %d, want the update's own", imagePulls(r))
	}
	if got := imageRemovals(r); len(got) != 0 {
		t.Errorf("image removals = %v, want none: the update wrote", got)
	}
}

// A refused update (phase 35, GATE-02, GATE-03, GATE-06, D-17, D-18): it ends at the scan step, writes nothing, takes its pulls
// back, and is not remembered as a broken version.

// refuseGate is a gate that refuses what it is asked with the code, the sentence and the keys.
func refuseGate(r *applyRig, code, message string, keys ...string) *stackopstest.FakeScanGate {
	gate := stackopstest.NewFakeScanGate()
	gate.Verdict = stackops.GateVerdict{
		Outcome: stackops.GateRefused, Code: code, Image: "registry.test/team/web:1", Message: message, Keys: keys,
		Blocking: true, OverrideAllowed: true,
	}
	r.applier.Scan = gate
	return gate
}

func TestGateServiceUpdateRefused(t *testing.T) {
	t.Parallel()
	r := newApplyRig(t, nil, swarmService("web", 'a'))
	r.offer("web", dg('b'))
	const sentence = "registry.test/team/web:1 has 2 findings at or above 9.0."
	refuseGate(r, stackops.CodeVulnBlocked, sentence, "sha256:k1 linux/amd64")

	job := r.run(t, r.request("web", dg('b')))

	if job.State == jobs.JobDone {
		t.Fatalf("job = %s %+v, want it not done", job.State, job.Items)
	}
	scan := itemOf(t, job, stackops.ItemScan)
	if scan.State != jobs.ItemFailed || scan.Code != "vuln_blocked" || scan.Message != sentence {
		t.Errorf("scan = %s %q %q, want failed vuln_blocked with the gate's sentence", scan.State, scan.Code, scan.Message)
	}
	if scan.Result["keys"] != `["sha256:k1 linux/amd64"]` || scan.Result["blocking"] != "true" || scan.Result["overrideAllowed"] != "true" || scan.Result["automatic"] != "false" {
		t.Errorf("scan result = %v, want the keys and the policy flags for the override", scan.Result)
	}
	if st := stepStates(job); st["update"] != jobs.ItemSkipped || st["wait"] != jobs.ItemSkipped {
		t.Errorf("steps = %v, want the update and the wait not run", st)
	}
	if n := len(r.fake.ServiceUpdates()); n != 0 {
		t.Errorf("service updates = %d, want none: a refused update never changes the service", n)
	}
	run := r.runRow(t, job)
	if run.State != updates.RunFailed || run.Reason != updates.ReasonVulnBlocked {
		t.Errorf("run = %s %q, want failed with reason vuln_blocked", run.State, run.Reason)
	}
	// It is not a broken version: the badge keeps offering it, so a person may override the refusal.
	if all, err := r.failures.ForEnv(testsupport.Context(t), r.envID); err != nil || len(all) != 0 {
		t.Errorf("remembered failures = %+v (err %v), want none", all, err)
	}
}

func TestGateContainerUpdateRefused(t *testing.T) {
	t.Parallel()
	r := containerRig(t, nil, appContainer("running"))
	r.offer("app", dg('b'))
	const sentence = "registry.test/team/app:1 could not be checked."
	refuseGate(r, stackops.CodeVulnUnverified, sentence, "sha256:k2 linux/amd64")

	job := r.run(t, r.containerRequest("app", dg('b')))

	if job.State == jobs.JobDone {
		t.Fatalf("job = %s %+v, want it not done", job.State, job.Items)
	}
	scan := itemOf(t, job, stackops.ItemScan)
	if scan.State != jobs.ItemFailed || scan.Code != "vuln_unverified" || scan.Message != sentence {
		t.Errorf("scan = %s %q %q, want failed vuln_unverified with the gate's sentence", scan.State, scan.Code, scan.Message)
	}
	if scan.Result["keys"] != `["sha256:k2 linux/amd64"]` {
		t.Errorf("scan result = %v, want the refused keys", scan.Result)
	}
	if st := stepStates(job); st["create"] != jobs.ItemSkipped || st["swap"] != jobs.ItemSkipped || st["start"] != jobs.ItemSkipped {
		t.Errorf("steps = %v, want create, swap and start not run", st)
	}
	if creates := r.fake.ContainerCreates(); len(creates) != 0 {
		t.Errorf("container creates = %+v, want none: a refused update never changes the container", creates)
	}
	run := r.runRow(t, job)
	if run.State != updates.RunFailed || run.Reason != updates.ReasonVulnUnverified {
		t.Errorf("run = %s %q, want failed with reason vuln_unverified", run.State, run.Reason)
	}
	if _, ok := r.containerFailureOf(t, "app"); ok {
		t.Errorf("a failure was remembered for a refused update, want none")
	}
}

func TestGateRefusedUpdateCleansPull(t *testing.T) {
	t.Parallel()
	t.Run("service", func(t *testing.T) {
		t.Parallel()
		r := newApplyRig(t, nil, swarmService("web", 'a'))
		r.offer("web", dg('b'))
		refuseGate(r, stackops.CodeVulnBlocked, "blocked", "k")

		job := r.run(t, r.request("web", dg('b')))

		removals := imageRemovals(r)
		if len(removals) != 1 || strings.Contains(removals[0], "force") {
			t.Fatalf("image removals = %v, want the pulled image removed once, without force", removals)
		}
		scan := itemOf(t, job, stackops.ItemScan)
		if scan.Result["scanPulledRemoved"] != "1" || scan.Result["keys"] == "" {
			t.Errorf("scan result = %v, want scanPulledRemoved=1 next to the refused keys", scan.Result)
		}
	})
	t.Run("container", func(t *testing.T) {
		t.Parallel()
		r := containerRig(t, nil, appContainer("running"))
		r.offer("app", dg('b'))
		refuseGate(r, stackops.CodeVulnBlocked, "blocked", "k")

		job := r.run(t, r.containerRequest("app", dg('b')))

		if removals := imageRemovals(r); len(removals) != 1 {
			t.Fatalf("image removals = %v, want the pulled image removed once", removals)
		}
		if got := itemOf(t, job, stackops.ItemScan).Result["scanPulledRemoved"]; got != "1" {
			t.Errorf("scan result = %v, want scanPulledRemoved=1", itemOf(t, job, stackops.ItemScan).Result)
		}
	})
}
