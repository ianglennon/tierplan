// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package updates_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/selfid"
	"github.com/ianglennon/tierplan/internal/stacks"
	"github.com/ianglennon/tierplan/internal/updates"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// No image update touches what TierPlan runs in (SELF-06, D-35, D-55): an update from a page or a bulk run would replace the
// server in the middle of its own job, with an image that was not verified as a release and without a snapshot. The server's
// identity is scripted; everything else is the rig of the other update tests.

// knows gives the rig's server the identity an engine would have answered at start.
func (r *applyRig) knows(t *testing.T, id selfid.Identity) {
	t.Helper()
	r.applier.Service.Self = selfid.NewSource(testsupport.Context(t),
		func(context.Context) (selfid.Identity, error) { return id, nil }, func() time.Time { return t0 })
}

// storedRuns is how many runs are on record, whatever their state.
func (r *applyRig) storedRuns(t *testing.T) int {
	t.Helper()
	var n int
	if err := r.st.Read.QueryRow(`SELECT COUNT(*) FROM image_update_runs`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// untouched asserts that a refused update left nothing behind: no pull and no write at the engine, no request to a registry,
// no run on record and the lock free.
func (r *applyRig) untouched(t *testing.T) {
	t.Helper()
	if w := r.fake.Writes(); len(w) != 0 {
		t.Errorf("the engine was written: %v, want nothing pulled and nothing written", w)
	}
	if n := r.heads.requests(); n != 0 {
		t.Errorf("the registry was asked %d times, want none before the refusal", n)
	}
	if n := r.storedRuns(t); n != 0 {
		t.Errorf("runs on record = %d, want none", n)
	}
	if _, held := r.locks.Held(r.envID); held {
		t.Errorf("the lock is held after the refusal")
	}
}

func isOwnRefusal(err error) bool {
	var nu *updates.NotUpdatableError
	return errors.As(err, &nu) && nu.Code == updates.NotUpdatableOwn
}

// inStack puts a fake service in a swarm stack, managed by TierPlan when stackID is not empty.
func inStack(s dockertest.FakeService, namespace, stackID string) dockertest.FakeService {
	s.Spec.Labels = map[string]string{stacks.LabelSwarmNamespace: namespace}
	if stackID != "" {
		s.Spec.Labels[stacks.LabelStackID] = stackID
	}
	s.Labels = s.Spec.Labels
	return s
}

func TestOwnServiceUpdateRefused(t *testing.T) {
	t.Parallel()
	own := selfid.Identity{ServiceID: "svc-web", ServiceName: "web"}

	t.Run("single", func(t *testing.T) {
		t.Parallel()
		r := newApplyRig(t, nil, swarmService("web", 'a'))
		r.knows(t, own)
		r.offer("web", dg('b'))

		_, err := r.applier.Start(testsupport.Context(t), r.request("web", dg('b')))
		if !isOwnRefusal(err) {
			t.Fatalf("Start(own service) = %v, want not updatable: own_service", err)
		}
		if updates.NotUpdatableOwn != "own_service" {
			t.Errorf("NotUpdatableOwn = %q, want own_service", updates.NotUpdatableOwn)
		}
		forced := r.request("web", dg('b'))
		forced.Force = true
		if _, err := r.applier.Start(testsupport.Context(t), forced); !isOwnRefusal(err) {
			t.Errorf("Start(own service, force) = %v, want own_service: nothing overrides it", err)
		}
		r.untouched(t)
	})

	t.Run("preview", func(t *testing.T) {
		t.Parallel()
		r := newApplyRig(t, nil, swarmService("web", 'a'))
		r.knows(t, own)

		p, err := r.applier.Preview(testsupport.Context(t), r.envID, "service", "web")
		if err != nil || p.Offered || p.Refusal != updates.NotUpdatableOwn || len(p.Items) != 0 {
			t.Errorf("Preview(own service) = %+v, %v, want offered false with own_service", p, err)
		}
		r.untouched(t)
	})

	t.Run("bulk", func(t *testing.T) {
		t.Parallel()
		r := newApplyRig(t, nil, swarmService("web", 'a'), swarmService("api", 'a'))
		r.knows(t, own)
		r.bulkThree()

		job, skipped := r.runBulk(t, r.bulkRequest(dg('b'), "web", "api"))
		want := []updates.BulkSkip{{Kind: "service", Name: "web", Reason: updates.BulkNotUpdatable, Code: updates.NotUpdatableOwn}}
		if !slices.Equal(skipped, want) {
			t.Errorf("skipped = %+v, want %+v", skipped, want)
		}
		if job.State != jobs.JobDone {
			t.Errorf("job = %s %+v, want done", job.State, job.Items)
		}
		sent := r.fake.ServiceUpdates()
		if len(sent) != 1 || sent[0].Spec.Name != "api" {
			t.Errorf("service updates = %+v, want api alone", sent)
		}
		for _, w := range r.fake.Writes() {
			if strings.Contains(w, "svc-web") || strings.Contains(w, "team%2Fweb") || strings.Contains(w, "team/web") {
				t.Errorf("the own service was written: %s", w)
			}
		}
		if n := r.storedRuns(t); n != 1 {
			t.Errorf("runs on record = %d, want only that of api", n)
		}
	})

	t.Run("bulk, in a managed stack", func(t *testing.T) {
		t.Parallel()
		for _, deploy := range []bool{true, false} {
			r := newApplyRig(t, nil, inStack(swarmService("web", 'a'), "tp", "stack-1"), inStack(swarmService("db", 'a'), "tp", "stack-1"))
			r.applier.ManagedStack = func(context.Context, string, string) (bool, error) { return true, nil }
			r.knows(t, own)
			req := r.bulkRequest("", "web", "db")
			req.StackDeploy = deploy
			req.StackItem = func(context.Context, *jobs.Reporter, updates.StackItemInput) error {
				t.Error("the own stack was handed to the deploy")
				return nil
			}

			id, skipped, err := r.applier.StartBulk(testsupport.Context(t), req)
			if err != nil || id != "" {
				t.Fatalf("deploy %v: StartBulk = %q %v, want no job: the whole selection is in the own stack", deploy, id, err)
			}
			want := []updates.BulkSkip{
				{Kind: "service", Name: "web", Reason: updates.BulkNotUpdatable, Code: updates.NotUpdatableOwn},
				{Kind: "service", Name: "db", Reason: updates.BulkNotUpdatable, Code: updates.NotUpdatableOwn},
			}
			if !slices.Equal(skipped, want) {
				t.Errorf("deploy %v: skipped = %+v, want %+v", deploy, skipped, want)
			}
			r.untouched(t)
		}
	})

	t.Run("same labels", func(t *testing.T) {
		t.Parallel()
		// Another TierPlan, or a service that copies the name and the labels of this one, has another ID (T-53-16).
		r := newApplyRig(t, nil, inStack(swarmService("web", 'a'), "tp", ""), inStack(swarmService("db", 'a'), "tp", ""))
		r.knows(t, selfid.Identity{ServiceID: "svc-elsewhere", ServiceName: "web", StackNamespace: "tp"})
		for _, name := range []string{"web", "db"} {
			r.offer(name, dg('b'))
			if job := r.run(t, r.request(name, dg('b'))); job.State != jobs.JobDone {
				t.Errorf("update of %s = %s %+v, want done", name, job.State, job.Items)
			}
		}
		if n := len(r.fake.ServiceUpdates()); n != 2 {
			t.Errorf("service updates = %d, want 2", n)
		}
	})

	t.Run("a neighbour in a stack that is not managed", func(t *testing.T) {
		t.Parallel()
		r := newApplyRig(t, nil, inStack(swarmService("web", 'a'), "tp", ""), inStack(swarmService("db", 'a'), "tp", ""))
		r.knows(t, own)
		r.offer("db", dg('b'))
		if job := r.run(t, r.request("db", dg('b'))); job.State != jobs.JobDone {
			t.Errorf("update of db = %s %+v, want done: it is written alone", job.State, job.Items)
		}
		if sent := r.fake.ServiceUpdates(); len(sent) != 1 || sent[0].Spec.Name != "db" {
			t.Errorf("service updates = %+v, want db alone", sent)
		}
	})

	t.Run("an unknown identity", func(t *testing.T) {
		t.Parallel()
		r := newApplyRig(t, nil, swarmService("web", 'a'))
		r.applier.Service.Self = selfid.NewSource(testsupport.Context(t), func(context.Context) (selfid.Identity, error) {
			return selfid.Identity{}, errors.New("not in a container")
		}, func() time.Time { return t0 })
		r.offer("web", dg('b'))
		if job := r.run(t, r.request("web", dg('b'))); job.State != jobs.JobDone {
			t.Errorf("update = %s %+v, want done: nothing is refused where the own container is not known", job.State, job.Items)
		}
	})
}

// hostIdentity is TierPlan as the compose service "server" of the project "tp" on a standalone host.
func hostIdentity() selfid.Identity {
	return selfid.Identity{ContainerID: strings.Repeat("f", 64), ComposeProject: "tp", ComposeService: "server"}
}

// composeContainer is a container of a compose service that runs the rig's image.
func composeContainer(id, name, project, service string) dockertest.FakeContainer {
	labels := map[string]string{stacks.LabelComposeProject: project, stacks.LabelComposeService: service}
	return dockertest.FakeContainer{
		ID: strings.Repeat(id, 64), Names: []string{"/" + name}, Image: appImage, ImageID: imgID('1'), State: "running",
		Status: "Up 1 hour", Labels: labels,
	}
}

// ownHost is a standalone host that runs TierPlan in the project "tp". The compose service "server" has a second container,
// listed before the own one, so that the own one is not the container that stands for the service.
func ownHost(t *testing.T) *applyRig {
	t.Helper()
	r := containerRig(t, func(c *dockertest.FakeConfig) {
		c.SwarmState, c.SwarmControl, c.SwarmNodeID, c.NodeRows = "inactive", false, "", nil
	},
		composeContainer("d", "tp-server-2", "tp", "server"),
		composeContainer("f", "tp-server-1", "tp", "server"),
		composeContainer("e", "tp-proxy-1", "tp", "proxy"),
		composeContainer("9", "other-web-1", "other", "web"),
	)
	r.knows(t, hostIdentity())
	return r
}

func TestOwnStackImagesRefused(t *testing.T) {
	t.Parallel()

	refused := func(t *testing.T, r *applyRig, stack string, services []string) {
		t.Helper()
		for _, recheck := range []bool{false, true} {
			for _, force := range []bool{false, true} {
				plan, err := r.applier.PlanStack(testsupport.Context(t), updates.StackRequest{
					EnvID: r.envID, Stack: stack, Services: services, Recheck: recheck, Force: force,
				})
				if !isOwnRefusal(err) || len(plan.Targets) != 0 {
					t.Errorf("PlanStack(%s %v, recheck %v, force %v) = %+v, %v, want own_service", stack, services, recheck, force, plan, err)
				}
			}
		}
		p, err := r.applier.PreviewStack(testsupport.Context(t), r.envID, stack, services)
		if err != nil || p.Offered || p.Refusal != updates.NotUpdatableOwn {
			t.Errorf("PreviewStack(%s %v) = %+v, %v, want offered false with own_service", stack, services, p, err)
		}
		r.untouched(t)
	}
	planned := func(t *testing.T, r *applyRig, stack, key string) {
		t.Helper()
		plan, err := r.applier.PlanStack(testsupport.Context(t), updates.StackRequest{EnvID: r.envID, Stack: stack, Recheck: true})
		if err != nil || len(plan.Targets) != 1 || plan.Targets[0].Key != key {
			t.Errorf("PlanStack(%s) = %+v, %v, want %s planned as before", stack, plan, err, key)
		}
	}

	t.Run("swarm", func(t *testing.T) {
		t.Parallel()
		r := newApplyRig(t, nil,
			inStack(swarmService("tp_server", 'a'), "tp", "stack-1"),
			inStack(swarmService("tp_db", 'a'), "tp", "stack-1"),
			inStack(swarmService("other_web", 'a'), "other", "stack-2"),
		)
		r.applier.ManagedStack = func(context.Context, string, string) (bool, error) { return true, nil }
		r.knows(t, selfid.Identity{ServiceID: "svc-tp_server", ServiceName: "tp_server", StackNamespace: "tp"})
		r.offer("tp_db", dg('b'))
		r.offer("other_web", dg('b'))

		for _, services := range [][]string{nil, {"tp_server"}, {"tp_db"}, {"db"}} {
			refused(t, r, "tp", services)
		}
		// The preview of one service of a managed stack is the stack's.
		p, err := r.applier.Preview(testsupport.Context(t), r.envID, "service", "tp_db")
		if err != nil || p.Offered || p.Refusal != updates.NotUpdatableOwn {
			t.Errorf("Preview(tp_db) = %+v, %v, want offered false with own_service", p, err)
		}
		r.untouched(t)
		planned(t, r, "other", "other_web")
	})

	t.Run("standalone host", func(t *testing.T) {
		t.Parallel()
		r := ownHost(t)
		r.offer("app", dg('b'))

		for _, services := range [][]string{nil, {"server"}, {"proxy"}} {
			refused(t, r, "tp", services)
		}
		planned(t, r, "other", "web")
	})
}

// On a swarm a container that is no task belongs to a Compose project, which is no stack of the swarm, whatever its name. A
// TierPlan that Compose runs on a node of a swarm it manages does not make the swarm stack of its project's name its own, and
// that container is no part of an update of the stack.
func TestOwnProjectNamedLikeASwarmStack(t *testing.T) {
	t.Parallel()
	rig := func(t *testing.T) *applyRig {
		t.Helper()
		r := containerRig(t, func(c *dockertest.FakeConfig) {
			c.ServiceRows = []dockertest.FakeService{inStack(swarmService("monitoring_web", 'a'), "monitoring", "stack-1")}
		}, composeContainer("f", "monitoring-tierplan-1", "monitoring", "tierplan"))
		r.applier.ManagedStack = func(context.Context, string, string) (bool, error) { return true, nil }
		r.knows(t, selfid.Identity{ContainerID: strings.Repeat("f", 64), ComposeProject: "monitoring", ComposeService: "tierplan"})
		r.offer("monitoring_web", dg('b'))
		r.offer("app", dg('b'))
		return r
	}

	t.Run("update the stack", func(t *testing.T) {
		t.Parallel()
		r := rig(t)
		// The check of the first plan is what the second one reads.
		for _, recheck := range []bool{true, false} {
			plan, err := r.applier.PlanStack(testsupport.Context(t), updates.StackRequest{EnvID: r.envID, Stack: "monitoring", Recheck: recheck})
			if err != nil || len(plan.Targets) != 1 || plan.Targets[0].Key != "monitoring_web" {
				t.Errorf("PlanStack(recheck %v) = %+v, %v, want monitoring_web alone", recheck, plan, err)
			}
		}
		p, err := r.applier.Preview(testsupport.Context(t), r.envID, "service", "monitoring_web")
		if err != nil || !p.Offered || len(p.Items) != 1 || p.Items[0].Name != "monitoring_web" {
			t.Errorf("Preview(monitoring_web) = %+v, %v, want it offered alone", p, err)
		}
	})

	t.Run("bulk", func(t *testing.T) {
		t.Parallel()
		r := rig(t)
		req := r.bulkRequest("", "monitoring_web")
		req.StackDeploy = true
		var handed []string
		req.StackItem = func(_ context.Context, _ *jobs.Reporter, in updates.StackItemInput) error {
			handed = append(handed, in.Stack)
			return nil
		}
		_, skipped := r.runBulk(t, req)
		if len(skipped) != 0 || !slices.Equal(handed, []string{"monitoring"}) {
			t.Errorf("skipped = %+v, handed to the deploy = %v, want the stack handed over", skipped, handed)
		}
	})

	t.Run("recovery", func(t *testing.T) {
		t.Parallel()
		r := rig(t)
		run := updates.Run{
			ID: "run-m", EnvID: r.envID, Kind: "stack", Workload: "monitoring", WorkloadID: "stack-1", StackID: "stack-1",
			Items: []updates.RunItem{{Service: "monitoring_web", Image: "registry.test/team/monitoring_web:1", FromDigest: dg('a'), ToDigest: dg('b')}},
			State: updates.RunRunning, Actor: "user-1", RevisionSeq: 2, StartedAt: t0,
		}
		if err := r.runs.Insert(context.Background(), run); err != nil {
			t.Fatal(err)
		}
		called := false
		r.recoverNow(t, func(context.Context, updates.Run) error { called = true; return nil })
		if !called {
			t.Errorf("run = %+v: recovery left the stack as TierPlan's own", r.runOf(t, run.ID))
		}
	})
}

func TestOwnServiceRecoveryLeavesIt(t *testing.T) {
	t.Parallel()
	own := selfid.Identity{ServiceID: "svc-web", ServiceName: "web"}

	// left asserts that the run ended failed with own_service named, that nothing says a rollback was tried, and that the engine
	// was not written.
	left := func(t *testing.T, r *applyRig, run updates.Run) {
		t.Helper()
		got := r.runOf(t, run.ID)
		if got.State != updates.RunFailed || got.Reason != updates.NotUpdatableOwn || got.FinishedAt.IsZero() {
			t.Errorf("run = %s %q, want failed with own_service", got.State, got.Reason)
		}
		if w := r.fake.Writes(); len(w) != 0 {
			t.Errorf("the engine was written: %v, want the own service left as it is", w)
		}
		if rows := r.audits(t, "image.update_failed"); len(rows) != 1 || rows[0]["_result"] != "failure" || rows[0]["_reason"] != updates.NotUpdatableOwn {
			t.Errorf("update audit rows = %+v, want one failure naming own_service", rows)
		}
		if rows := r.audits(t, "image.update_rolled_back"); len(rows) != 0 {
			t.Errorf("rollback audit rows = %+v, want none: no rollback was tried", rows)
		}
		var remembered int
		if err := r.st.Read.QueryRow(`SELECT COUNT(*) FROM image_update_failures`).Scan(&remembered); err != nil {
			t.Fatal(err)
		}
		if remembered != 0 {
			t.Errorf("remembered failures = %d, want none: the version did not fail", remembered)
		}
		if _, held := r.locks.Held(r.envID); held {
			t.Errorf("the lock is held after recovery")
		}
	}
	stackRun := func(t *testing.T, r *applyRig) updates.Run {
		t.Helper()
		run := updates.Run{
			ID: "run-tp", EnvID: r.envID, Kind: "stack", Workload: "tp", WorkloadID: "stack-1", StackID: "stack-1",
			Items: []updates.RunItem{{Service: "db", Image: "registry.test/team/db:1", FromDigest: dg('a'), ToDigest: dg('b')}},
			State: updates.RunRunning, Actor: "user-1", RevisionSeq: 2, StartedAt: t0,
		}
		if err := r.runs.Insert(context.Background(), run); err != nil {
			t.Fatal(err)
		}
		return run
	}
	noSeam := func(t *testing.T) func(context.Context, updates.Run) error {
		return func(context.Context, updates.Run) error {
			t.Error("the stack seam was called for the own stack")
			return nil
		}
	}

	t.Run("service", func(t *testing.T) {
		t.Parallel()
		r := newApplyRig(t, nil, swarmService("web", 'b'))
		r.knows(t, own)
		run := r.interrupted(t, "service", "web", "svc-web", "registry.test/team/web:1", dg('a'), dg('b'))

		r.recoverNow(t, nil)

		left(t, r, run)
	})

	t.Run("swarm stack", func(t *testing.T) {
		t.Parallel()
		r := newApplyRig(t, nil, inStack(swarmService("web", 'a'), "tp", "stack-1"), inStack(swarmService("db", 'b'), "tp", "stack-1"))
		r.knows(t, own)
		run := stackRun(t, r)

		r.recoverNow(t, noSeam(t))

		left(t, r, run)
	})

	t.Run("compose project", func(t *testing.T) {
		t.Parallel()
		r := ownHost(t)
		run := stackRun(t, r)

		r.recoverNow(t, noSeam(t))

		left(t, r, run)
	})

	// An engine that does not answer says nothing about the run: it is tried again and given up as before.
	for _, kind := range []string{"service", "stack"} {
		t.Run("the engine does not answer, "+kind, func(t *testing.T) {
			t.Parallel()
			r := newApplyRig(t, nil, inStack(swarmService("web", 'b'), "tp", "stack-1"))
			r.knows(t, own)
			var run updates.Run
			if kind == "service" {
				run = r.interrupted(t, "service", "web", "svc-web", "registry.test/team/web:1", dg('a'), dg('b'))
			} else {
				run = stackRun(t, r)
			}
			r.fake.Stop()
			clk := &recordingClock{waitClock: r.clock}

			(&updates.Recovery{Runs: &r.runs, Applier: r.applier, Stack: noSeam(t), Clock: clk}).Run(testsupport.Context(t))

			if len(clk.asked()) == 0 {
				t.Errorf("recovery did not wait for the engine")
			}
			if got := r.runOf(t, run.ID); got.State != updates.RunRollbackFailed || got.Reason != updates.ReasonEnvironmentOffline {
				t.Errorf("run = %s %q, want rollback_failed with environment_offline after the tries", got.State, got.Reason)
			}
		})
	}
}
