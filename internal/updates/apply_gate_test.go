// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package updates_test

import (
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/stackops/stackopstest"
	"github.com/ianglennon/tierplan/internal/updates"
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
