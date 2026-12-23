// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/stacks"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/internal/updates"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// What a bulk remove of containers leaves alone (Phase 48, CLEAN-03, D-05 and D-18 to D-23). A request is a bulk when
// it has more than one target or a bulkId. Docker is a fake daemon behind the real monitor, snapshot cache and
// aggregator; the stacks and the keeps are in a real store, the operation lock is the one the stack routes share, and
// the router, policy, CSRF guard and audit writer are the real ones.

const (
	bulkRemoveID = "0190a0a0-1b2c-7d3e-8f40-5a6b7c8d9e0f"
	// oldShort is the part of the replaced container's ID an image update puts in the two names it uses.
	oldShort = "0123456789ab"
	// stoppedID is the placeholder a test's container labels carry until the stack has an ID.
	stoppedID = "the-stack-id"
)

// exited is a stopped container with a name and labels.
func exited(id, name string, labels map[string]string) dockertest.FakeContainer {
	return dockertest.FakeContainer{ID: id, Names: []string{"/" + name}, Image: "example/app:1", State: "exited", Status: "Exited (0) 3 hours ago", Labels: labels}
}

// projectLabels are the labels of a standalone stack's container; an empty stackID gives none of TierPlan's.
func projectLabels(project, stackID string) map[string]string {
	labels := map[string]string{stacks.LabelComposeProject: project, stacks.LabelComposeService: "web"}
	if stackID != "" {
		labels[stacks.LabelStackID] = stackID
	}
	return labels
}

func hostEngine(containers ...dockertest.FakeContainer) dockertest.FakeConfig {
	return dockertest.FakeConfig{Hostname: "node-1", Version: "29.1.0", Containers: containers}
}

// addStack stores a stack of the environment and marks it stopped or not.
func (f *envFix) addStack(t *testing.T, e envBody, name string, target stacks.Target, stopped bool) string {
	t.Helper()
	repo := stackops.Repo{Store: f.st, Vault: f.v}
	st, _, err := repo.CreateStack(testsupport.Context(t), e.ID, name, target, "ada",
		stacks.WorkingCopy{Files: []stacks.File{{Path: stacks.ComposeFile, Content: []byte("services:\n  web:\n    image: example/app:1\n")}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.SetStopped(testsupport.Context(t), st.ID, stopped); err != nil {
		t.Fatal(err)
	}
	return st.ID
}

// labelWith puts the stack's ID where a container carries the placeholder for it, and has the engine report that.
func (f *envFix) labelWith(cfg dockertest.FakeConfig, stackID string) dockertest.FakeConfig {
	cfg.Containers = slices.Clone(cfg.Containers)
	for i, c := range cfg.Containers {
		if c.Labels[stacks.LabelStackID] != stoppedID {
			continue
		}
		labels := maps.Clone(c.Labels)
		labels[stacks.LabelStackID] = stackID
		cfg.Containers[i].Labels = labels
	}
	f.fake.Reconfigure(cfg)
	return cfg
}

// keepContainer keeps the container as the Janitor page does, stored against the node it is named with.
func (f *envFix) keepContainer(t *testing.T, e envBody, nodeID, containerID string) {
	t.Helper()
	if _, err := f.st.Q.InsertJanitorKeep(testsupport.Context(t), sqlc.InsertJanitorKeepParams{
		EnvID: e.ID, Kind: "container", NodeID: nodeID, Ref: containerID, Name: containerID, KeptBy: "id-admin", KeptAt: f.clk.now().UnixNano(),
	}); err != nil {
		t.Fatal(err)
	}
}

// bulkRemoveBody is the body of a remove of the containers on e; an empty bulkID sends none.
func bulkRemoveBody(e envBody, bulkID string, ids ...string) string {
	targets := make([][2]string, 0, len(ids))
	for _, id := range ids {
		targets = append(targets, [2]string{e.ID, id})
	}
	body := removeJSON(false, false, targets...)
	if bulkID != "" {
		body = strings.Replace(body, `{"force"`, `{"bulkId":"`+bulkID+`","force"`, 1)
	}
	return body
}

// outcomes sends a remove and answers each target's result as "result/code".
func (f *envFix) outcomes(t *testing.T, e envBody, body string) ([]string, []actionResult) {
	t.Helper()
	rec := f.remove(t, e, body)
	if rec.code != http.StatusOK {
		t.Fatalf("status = %d: %s\n%s", rec.code, rec.body, f.logs)
	}
	results := decode[actionBody](t, rec).Results
	out := make([]string, 0, len(results))
	for _, r := range results {
		out = append(out, r.Result+"/"+r.Code)
	}
	return out, results
}

func wantOutcomes(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("results = %v, want %v", got, want)
	}
}

// wantRemoved says the engine was asked to remove exactly these containers, in any order, and nothing else.
func (f *envFix) wantRemoved(t *testing.T, ids ...string) {
	t.Helper()
	want := make([]string, 0, len(ids))
	for _, id := range ids {
		want = append(want, "DELETE /containers/"+id)
	}
	got := f.fake.Writes()
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("writes = %v, want %v", got, want)
	}
}

// skipEngine holds one container of each kind the four first rules hold back, and a plain one. helperID is
// TierPlan's update helper.
func skipEngine() dockertest.FakeConfig {
	helper := exited(helperID, helperName, helperLabels())
	return hostEngine(
		helper,
		exited("kept-label", "labelled", map[string]string{stacks.LabelKeep: "true"}),
		exited("kept-row", "kept-on-the-janitor-page", nil),
		exited("stopped-web", "shop-web-1", projectLabels("shop", stoppedID)),
		exited("plain", "plain", nil),
	)
}

// skipFix is skipEngine with its keep row and its stopped stack.
func skipFix(t *testing.T) (*envFix, envBody) {
	t.Helper()
	f, e := dashEnv(t, skipEngine())
	f.labelWith(skipEngine(), f.addStack(t, e, "shop", stacks.TargetStandalone, true))
	f.keepContainer(t, e, e.ID, "kept-row")
	return f, e
}

func TestBulkRemoveSkips(t *testing.T) {
	t.Parallel()
	all := []string{helperID, "kept-label", "kept-row", "stopped-web", "plain"}
	held := []string{"skipped/own_container", "skipped/kept", "skipped/kept", "skipped/stack_stopped"}

	t.Run("more than one target", func(t *testing.T) {
		t.Parallel()
		f, e := skipFix(t)
		got, results := f.outcomes(t, e, bulkRemoveBody(e, "", all...))
		wantOutcomes(t, got, append(slices.Clone(held), "done/")...)
		f.wantRemoved(t, "plain")
		for i, want := range []string{
			"",
			"Kept by the tierplan.keep label or from the Janitor page. You can still remove it on its own.",
			"Kept by the tierplan.keep label or from the Janitor page. You can still remove it on its own.",
			"Stack shop is stopped and Start needs this container.",
		} {
			if want != "" && results[i].Detail != want {
				t.Errorf("detail of %s = %q, want %q", results[i].ID, results[i].Detail, want)
			}
		}
		// A skip keeps the audit row an own container's skip has.
		rows := f.actionAudits(t)
		if len(rows) != len(all) {
			t.Fatalf("%d audit rows for %d targets: %+v", len(rows), len(all), rows)
		}
		for i, reason := range []string{"own_container", "kept", "kept", "stack_stopped", ""} {
			result := "failure"
			if reason == "" {
				result = "success"
			}
			if rows[i].Result != result || rows[i].Reason != reason {
				t.Errorf("audit row %d = %s/%s, want %s/%s", i, rows[i].Result, rows[i].Reason, result, reason)
			}
		}
	})

	t.Run("one target with a bulkId", func(t *testing.T) {
		t.Parallel()
		f, e := skipFix(t)
		var got []string
		for _, id := range all {
			one, _ := f.outcomes(t, e, bulkRemoveBody(e, bulkRemoveID, id))
			got = append(got, one...)
		}
		wantOutcomes(t, got, append(slices.Clone(held), "done/")...)
		f.wantRemoved(t, "plain")
	})

	t.Run("one target without a bulkId", func(t *testing.T) {
		t.Parallel()
		f, e := skipFix(t)
		rec := f.remove(t, e, bulkRemoveBody(e, "", helperID))
		if rec.code != http.StatusUnprocessableEntity || rec.ptyp != "confirmation_required" {
			t.Errorf("the helper alone: %d %s, want 422 confirmation_required", rec.code, rec.body)
		}
		for _, id := range []string{"kept-label", "kept-row", "stopped-web"} {
			got, _ := f.outcomes(t, e, bulkRemoveBody(e, "", id))
			wantOutcomes(t, got, "done/")
		}
		f.wantRemoved(t, "kept-label", "kept-row", "stopped-web")
	})

	t.Run("a confirm with a bulkId", func(t *testing.T) {
		t.Parallel()
		f, e := skipFix(t)
		body := strings.Replace(bulkRemoveBody(e, bulkRemoveID, helperID), `{"bulkId"`, `{"confirm":"`+helperName+`","bulkId"`, 1)
		rec := f.remove(t, e, body)
		if rec.code != http.StatusUnprocessableEntity || rec.ptyp != "options_single_only" {
			t.Errorf("confirm with a bulkId: %d %s, want 422 options_single_only", rec.code, rec.body)
		}
		f.wantRemoved(t)
	})

	t.Run("a container removed twice", func(t *testing.T) {
		t.Parallel()
		f, e := dashEnv(t, hostEngine(exited("a", "a", nil), exited("b", "b", nil)))
		got, _ := f.outcomes(t, e, bulkRemoveBody(e, bulkRemoveID, "a"))
		wantOutcomes(t, got, "done/")
		got, _ = f.outcomes(t, e, bulkRemoveBody(e, bulkRemoveID, "a", "b"))
		wantOutcomes(t, got, "failed/not_found", "done/")
		f.wantRemoved(t, "a", "b")
	})

	// What is not a standalone TierPlan stack that is marked stopped holds nothing back.
	t.Run("what a stopped stack does not hold", func(t *testing.T) {
		t.Parallel()
		task := projectLabels("shop", stoppedID)
		task["com.docker.swarm.service.id"] = "svc-1"
		task[stacks.LabelSwarmNamespace] = "shop"
		cfg := hostEngine(
			exited("task", "shop_web.1.abc", task),
			exited("no-id", "shop-web-2", projectLabels("shop", "")),
			exited("other-id", "shop-web-3", projectLabels("shop", "another-stacks-id")),
			exited("running-stack", "blog-web-1", projectLabels("blog", stoppedID)),
			exited("swarm-stack", "edge-web-1", projectLabels("edge", stoppedID)),
			exited("foreign", "wiki-web-1", projectLabels("wiki", "")),
		)
		f, e := dashEnv(t, cfg)
		shop := f.addStack(t, e, "shop", stacks.TargetStandalone, true)
		blog := f.addStack(t, e, "blog", stacks.TargetStandalone, false)
		edge := f.addStack(t, e, "edge", stacks.TargetSwarm, true)
		for i, id := range []string{shop, "", "", blog, edge} {
			if id != "" {
				cfg.Containers[i].Labels[stacks.LabelStackID] = id
			}
		}
		f.fake.Reconfigure(cfg)
		ids := []string{"task", "no-id", "other-id", "running-stack", "swarm-stack", "foreign"}
		got, _ := f.outcomes(t, e, bulkRemoveBody(e, bulkRemoveID, ids...))
		wantOutcomes(t, got, "done/", "done/", "done/", "done/", "done/", "done/")
		f.wantRemoved(t, ids...)
	})
}

// The first rule that holds names the skip: TierPlan's own, then kept, then a stopped stack, then an update.
func TestBulkRemoveOrder(t *testing.T) {
	t.Parallel()
	ownKept := helperLabels()
	ownKept[stacks.LabelKeep] = "true"
	keptStopped := projectLabels("shop", stoppedID)
	keptStopped[stacks.LabelKeep] = "true"
	cfg := hostEngine(
		exited(helperID, helperName, ownKept),
		exited("kept-stopped", "shop-web-1", keptStopped),
		exited("row-stopped", "shop-web-2", projectLabels("shop", stoppedID)),
		exited("stopped-updating", "shop-web-tierplan-old-"+oldShort, projectLabels("shop", stoppedID)),
	)
	f, e := dashEnv(t, cfg)
	f.labelWith(cfg, f.addStack(t, e, "shop", stacks.TargetStandalone, true))
	f.keepContainer(t, e, e.ID, "row-stopped")
	f.holdLock(t, e, stackops.Holder{Kind: stackops.HolderKindImageUpdate, Workload: "web"})

	got, _ := f.outcomes(t, e, bulkRemoveBody(e, "", helperID, "kept-stopped", "row-stopped", "stopped-updating"))
	wantOutcomes(t, got, "skipped/own_container", "skipped/kept", "skipped/kept", "skipped/stack_stopped")
	f.wantRemoved(t)
}

// A stack is marked stopped only once its whole stop has ended. What the stop has already stopped is what
// the start needs, so while the lock is held by it a bulk remove leaves the stack's containers alone.
func TestBulkRemoveDuringAStackStop(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, kind, stack, want string
	}{
		{name: "the stop of its stack", kind: stackops.LifecycleStop, stack: "shop", want: "skipped/stack_stopped"},
		{name: "the stop of another stack", kind: stackops.LifecycleStop, stack: "blog", want: "done/"},
		{name: "a deploy of its stack", kind: "deploy", stack: "shop", want: "done/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := hostEngine(exited("web", "shop-web-1", projectLabels("shop", stoppedID)), exited("plain", "plain", nil))
			f, e := dashEnv(t, cfg)
			id := f.addStack(t, e, "shop", stacks.TargetStandalone, false)
			f.labelWith(cfg, id)
			f.holdLock(t, e, stackops.Holder{Kind: tc.kind, StackName: tc.stack})

			got, results := f.outcomes(t, e, bulkRemoveBody(e, bulkRemoveID, "web", "plain"))
			wantOutcomes(t, got, tc.want, "done/")
			if want := "Stack shop is being stopped and Start needs this container."; tc.want != "done/" && results[0].Detail != want {
				t.Errorf("detail = %q, want %q", results[0].Detail, want)
			}
		})
	}
}

// A keep is matched by the container's ID on any node, as the janitor matches it: an agent that enrols again gets a
// new node ID, and what a person kept stays kept.
func TestBulkRemoveHonoursAKeepStoredAgainstAnotherNodeID(t *testing.T) {
	t.Parallel()
	f, e := dashEnv(t, hostEngine(exited("a", "a", nil), exited("b", "b", nil)))
	f.keepContainer(t, e, "a-node-id-from-before", "a")
	got, _ := f.outcomes(t, e, bulkRemoveBody(e, "", "a", "b"))
	wantOutcomes(t, got, "skipped/kept", "done/")
	f.wantRemoved(t, "b")
}

// A delete of more than 25 goes out in chunks, so the last one can be a single target: it carries the bulkId and is
// judged like the others (D-22).
func TestBulkRemoveLastTargetAloneIsStillABulk(t *testing.T) {
	t.Parallel()
	var containers []dockertest.FakeContainer
	var ids []string
	for i := range 25 {
		id := fmt.Sprintf("c%02d", i)
		containers, ids = append(containers, exited(id, id, nil)), append(ids, id)
	}
	containers = append(containers, exited("c25", "c25", map[string]string{stacks.LabelKeep: "true"}))
	f, e := dashEnv(t, hostEngine(containers...))

	rec := f.remove(t, e, bulkRemoveBody(e, "", ids...))
	first := decode[actionBody](t, rec)
	if rec.code != http.StatusOK || first.BulkID == "" || len(first.Results) != 25 {
		t.Fatalf("first chunk: %d %s", rec.code, rec.body)
	}
	got, _ := f.outcomes(t, e, bulkRemoveBody(e, first.BulkID, "c25"))
	wantOutcomes(t, got, "skipped/kept")
	f.wantRemoved(t, ids...)
}

// holdLock holds the environment's operation lock until the test ends.
func (f *envFix) holdLock(t *testing.T, e envBody, h stackops.Holder) func() {
	t.Helper()
	release, held, ok := f.stackLocks.TryAcquire(e.ID, h)
	if !ok {
		t.Fatalf("the lock is held by %+v", held)
	}
	t.Cleanup(release)
	return release
}

func TestBulkRemoveDuringAnImageUpdate(t *testing.T) {
	t.Parallel()
	const (
		oldName = "web-tierplan-old-" + oldShort
		newName = "web-tierplan-new-" + oldShort
	)
	engine := func() dockertest.FakeConfig {
		return hostEngine(
			exited("u-old", oldName, nil),
			exited("u-new", newName, nil),
			exited("u-web", "web", nil),
			exited("u-other", "other", nil),
		)
	}
	ids := []string{"u-old", "u-new", "u-web", "u-other"}

	t.Run("an image update holds the lock", func(t *testing.T) {
		t.Parallel()
		f, e := dashEnv(t, engine())
		f.holdLock(t, e, stackops.Holder{Kind: stackops.HolderKindImageUpdate, Workload: "web"})
		got, results := f.outcomes(t, e, bulkRemoveBody(e, "", ids...))
		wantOutcomes(t, got, "skipped/update_in_progress", "skipped/update_in_progress", "skipped/update_in_progress", "done/")
		f.wantRemoved(t, "u-other")
		if want := "It's part of an image update that is running. Try again when the update finishes."; results[0].Detail != want {
			t.Errorf("detail = %q, want %q", results[0].Detail, want)
		}
	})

	t.Run("an update of several workloads names no container", func(t *testing.T) {
		t.Parallel()
		f, e := dashEnv(t, engine())
		f.holdLock(t, e, stackops.Holder{Kind: stackops.HolderKindImageUpdate, Workload: "2 workloads"})
		got, _ := f.outcomes(t, e, bulkRemoveBody(e, "", ids...))
		wantOutcomes(t, got, "skipped/update_in_progress", "skipped/update_in_progress", "done/", "done/")
	})

	for name, holder := range map[string]*stackops.Holder{
		"a deploy holds the lock": {Kind: "deploy", StackName: "web"},
		"nothing holds the lock":  nil,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, e := dashEnv(t, engine())
			if holder != nil {
				f.holdLock(t, e, *holder)
			}
			got, _ := f.outcomes(t, e, bulkRemoveBody(e, "", ids...))
			wantOutcomes(t, got, "done/", "done/", "done/", "done/")
			f.wantRemoved(t, ids...)
		})
	}

	// The update takes the lock after the request has begun, and has already renamed the container it keeps: the
	// engine's inspect of it is where that happens here.
	t.Run("an update that starts during the request", func(t *testing.T) {
		t.Parallel()
		var f *envFix
		var e envBody
		var once sync.Once
		var release func()
		var took atomic.Bool
		cfg := engine()
		cfg.FailRead = func(path string) string {
			if strings.HasSuffix(path, "/containers/u-old/json") {
				once.Do(func() {
					var ok bool
					release, _, ok = f.stackLocks.TryAcquire(e.ID, stackops.Holder{Kind: stackops.HolderKindImageUpdate, Workload: "web"})
					took.Store(ok)
				})
			}
			return ""
		}
		f, e = dashEnv(t, cfg)
		got, _ := f.outcomes(t, e, bulkRemoveBody(e, bulkRemoveID, "u-old"))
		if !took.Load() {
			t.Fatal("the lock was not taken during the inspect")
		}
		t.Cleanup(release)
		wantOutcomes(t, got, "skipped/update_in_progress")
		f.wantRemoved(t)
	})
}

// unfinishedRun records an image update of the environment that has not ended, as the server has one from before it
// touches an engine until it ends, and after a restart until recovery has dealt with it.
func (f *envFix) unfinishedRun(t *testing.T, e envBody, run updates.Run) string {
	t.Helper()
	id, err := uuid.NewV7()
	if err != nil {
		t.Fatal(err)
	}
	run.ID, run.EnvID, run.Actor = id.String(), e.ID, "user:id-admin"
	if run.State == "" {
		run.State = updates.RunRunning
	}
	if err := (updates.RunStore{Q: f.st.Q, W: f.st.Write, Now: f.clk.now}).Insert(testsupport.Context(t), run); err != nil {
		t.Fatal(err)
	}
	return run.ID
}

func (f *envFix) finishRun(t *testing.T, id string, state updates.RunState) {
	t.Helper()
	ok, err := (updates.RunStore{Q: f.st.Q, W: f.st.Write, Now: f.clk.now}).Finish(testsupport.Context(t), id, state, "", 0, 0)
	if err != nil || !ok {
		t.Fatalf("finish run %s: %v, %v", id, ok, err)
	}
}

// An update the store still has as unfinished counts as one that holds the lock: after a restart nothing holds the
// lock until recovery takes the run up, and the replaced container is still its way back.
func TestBulkRemoveWithAnUnfinishedImageUpdate(t *testing.T) {
	t.Parallel()
	// Each container is held by one thing the run says about itself, and by nothing else.
	engine := func() dockertest.FakeConfig {
		return hostEngine(
			exited("u-old", "web-tierplan-old-"+oldShort, nil),
			exited("u-new", "web-tierplan-new-"+oldShort, nil),
			exited("u-named", "web", nil),
			exited("u-replaced", "renamed-by-somebody", nil),
			exited("u-workload", "renamed-too", nil),
			exited("u-other", "other", nil),
		)
	}
	ids := []string{"u-old", "u-new", "u-named", "u-replaced", "u-workload", "u-other"}
	run := updates.Run{Kind: "container", Workload: "web", WorkloadID: "u-workload", OldContainer: "u-replaced"}
	held := []string{
		"skipped/update_in_progress", "skipped/update_in_progress", "skipped/update_in_progress",
		"skipped/update_in_progress", "skipped/update_in_progress", "done/",
	}

	for _, state := range []updates.RunState{updates.RunRunning, updates.RunQueued} {
		t.Run(string(state)+", and nothing holds the lock", func(t *testing.T) {
			t.Parallel()
			f, e := dashEnv(t, engine())
			r := run
			r.State = state
			f.unfinishedRun(t, e, r)
			got, _ := f.outcomes(t, e, removeJSON(false, false, targetsOn(e, ids)...))
			wantOutcomes(t, got, held...)
			f.wantRemoved(t, "u-other")
		})
	}

	// Only a container update's workload ID is a container: a service's or a stack's is not.
	t.Run("the workload ID of another kind of update", func(t *testing.T) {
		t.Parallel()
		f, e := dashEnv(t, hostEngine(exited("an-id", "a", nil), exited("b", "b", nil)))
		f.unfinishedRun(t, e, updates.Run{Kind: "service", Workload: "api", WorkloadID: "an-id"})
		got, _ := f.outcomes(t, e, removeJSON(false, false, targetsOn(e, []string{"an-id", "b"})...))
		wantOutcomes(t, got, "done/", "done/")
	})

	for _, state := range []updates.RunState{updates.RunDone, updates.RunFailed, updates.RunRolledBack, updates.RunRollbackFailed} {
		t.Run("the run once it is "+string(state), func(t *testing.T) {
			t.Parallel()
			f, e := dashEnv(t, engine())
			f.finishRun(t, f.unfinishedRun(t, e, run), state)
			got, _ := f.outcomes(t, e, removeJSON(false, false, targetsOn(e, ids)...))
			wantOutcomes(t, got, "done/", "done/", "done/", "done/", "done/", "done/")
			f.wantRemoved(t, ids...)
		})
	}

	t.Run("on its own", func(t *testing.T) {
		t.Parallel()
		f, e := dashEnv(t, engine())
		f.unfinishedRun(t, e, run)
		got, _ := f.outcomes(t, e, bulkRemoveBody(e, "", "u-old"))
		wantOutcomes(t, got, "done/")
	})

	// An update of several workloads names no container with the lock, and has stopped the original before it renames
	// it. Each workload has its own run, which names it from the moment it is queued.
	t.Run("an update of several workloads, before a rename", func(t *testing.T) {
		t.Parallel()
		f, e := dashEnv(t, hostEngine(exited("u-web", "web", nil), exited("u-db", "db", nil), exited("u-other", "other", nil)))
		f.unfinishedRun(t, e, updates.Run{Kind: "container", Workload: "web", WorkloadID: "u-web", OldContainer: "u-web", BulkID: bulkRemoveID})
		f.unfinishedRun(t, e, updates.Run{Kind: "container", Workload: "db", State: updates.RunQueued, BulkID: bulkRemoveID})
		f.holdLock(t, e, stackops.Holder{Kind: stackops.HolderKindImageUpdate, Workload: "2 workloads"})
		got, _ := f.outcomes(t, e, removeJSON(false, false, targetsOn(e, []string{"u-web", "u-db", "u-other"})...))
		wantOutcomes(t, got, "skipped/update_in_progress", "skipped/update_in_progress", "done/")
		f.wantRemoved(t, "u-other")
	})

	// The run is recorded after the request has begun: the engine's inspect of the container is where that happens here.
	t.Run("an update that starts during the request", func(t *testing.T) {
		t.Parallel()
		var f *envFix
		var e envBody
		var once sync.Once
		var recorded atomic.Bool
		cfg := engine()
		cfg.FailRead = func(path string) string {
			if strings.HasSuffix(path, "/containers/u-old/json") {
				once.Do(func() {
					recorded.Store(f.st.Q.InsertImageUpdateRun(context.Background(), sqlc.InsertImageUpdateRunParams{
						ID: "run-mid-request", EnvID: e.ID, Kind: "container", Workload: "web", Items: "[]",
						State: string(updates.RunRunning), StartedAt: 1,
					}) == nil)
				})
			}
			return ""
		}
		f, e = dashEnv(t, cfg)
		got, _ := f.outcomes(t, e, bulkRemoveBody(e, bulkRemoveID, "u-old"))
		if !recorded.Load() {
			t.Fatal("the run was not recorded during the inspect")
		}
		wantOutcomes(t, got, "skipped/update_in_progress")
		f.wantRemoved(t)
	})

	// What held when the request began still holds: the run ends while the container is being looked at.
	t.Run("an update that ends during the request", func(t *testing.T) {
		t.Parallel()
		var f *envFix
		var id string
		var once sync.Once
		var finished atomic.Bool
		cfg := engine()
		cfg.FailRead = func(path string) string {
			if strings.HasSuffix(path, "/containers/u-old/json") {
				once.Do(func() {
					ok, err := (updates.RunStore{Q: f.st.Q, W: f.st.Write}).Finish(context.Background(), id, updates.RunDone, "", 0, 0)
					finished.Store(ok && err == nil)
				})
			}
			return ""
		}
		var e envBody
		f, e = dashEnv(t, cfg)
		id = f.unfinishedRun(t, e, run)
		got, _ := f.outcomes(t, e, bulkRemoveBody(e, bulkRemoveID, "u-old"))
		if !finished.Load() {
			t.Fatal("the run was not finished during the inspect")
		}
		wantOutcomes(t, got, "skipped/update_in_progress")
		f.wantRemoved(t)
	})

	t.Run("the runs cannot be read", func(t *testing.T) {
		t.Parallel()
		f, e := dashEnv(t, hostEngine(
			exited(helperID, helperName, helperLabels()),
			exited("kept-label", "labelled", map[string]string{stacks.LabelKeep: "true"}),
			exited("u-old", "web-tierplan-old-"+oldShort, nil),
			exited("a", "a", nil),
		))
		f.breakTable(t, "image_update_runs")
		all := []string{helperID, "kept-label", "u-old", "a"}
		got, _ := f.outcomes(t, e, removeJSON(false, false, targetsOn(e, all)...))
		wantOutcomes(t, got, "skipped/own_container", "skipped/kept", "skipped/cannot_tell", "skipped/cannot_tell")
		f.wantRemoved(t)

		// What the lock alone says is still said.
		f.holdLock(t, e, stackops.Holder{Kind: stackops.HolderKindImageUpdate, Workload: "web"})
		got, _ = f.outcomes(t, e, bulkRemoveBody(e, bulkRemoveID, "u-old"))
		wantOutcomes(t, got, "skipped/update_in_progress")

		got, _ = f.outcomes(t, e, bulkRemoveBody(e, "", "a"))
		wantOutcomes(t, got, "done/")
	})
}

// targetsOn names the containers of e as removeJSON takes them.
func targetsOn(e envBody, ids []string) [][2]string {
	out := make([][2]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, [2]string{e.ID, id})
	}
	return out
}

func TestBulkRemoveWhenNothingCanBeRead(t *testing.T) {
	t.Parallel()
	for _, table := range []string{"stacks", "janitor_keeps"} {
		t.Run(table, func(t *testing.T) {
			t.Parallel()
			f, e := dashEnv(t, hostEngine(
				exited(helperID, helperName, helperLabels()),
				exited("a", "a", nil),
				exited("b", "shop-web-1", projectLabels("shop", "an-id")),
				exited("kept-label", "labelled", map[string]string{stacks.LabelKeep: "true"}),
			))
			f.breakTable(t, table)
			got, results := f.outcomes(t, e, bulkRemoveBody(e, "", helperID, "a", "b", "kept-label"))
			// The label is on the container itself, so it is read before anything the store would say.
			wantOutcomes(t, got, "skipped/own_container", "skipped/cannot_tell", "skipped/cannot_tell", "skipped/kept")
			f.wantRemoved(t)
			if want := "TierPlan couldn't check whether it can go, so it was kept. Try again."; results[1].Detail != want {
				t.Errorf("detail = %q, want %q", results[1].Detail, want)
			}
			// The last chunk of a bulk, alone, is held the same way.
			got, _ = f.outcomes(t, e, bulkRemoveBody(e, bulkRemoveID, "a"))
			wantOutcomes(t, got, "skipped/cannot_tell")
			// On its own a container is removed: nothing is judged for it.
			got, _ = f.outcomes(t, e, bulkRemoveBody(e, "", "a"))
			wantOutcomes(t, got, "done/")
			f.wantRemoved(t, "a")
		})
	}
}

func TestBulkRemoveOfAContainerThatJustStarted(t *testing.T) {
	t.Parallel()

	// engineThatRefuses answers the remove of "a" 409, and at that moment has it running or not.
	engineThatRefuses := func(t *testing.T, running bool) (*envFix, envBody) {
		t.Helper()
		var fake atomic.Pointer[dockertest.Fake]
		cfg := hostEngine(exited("a", "a", nil), exited("b", "b", nil))
		cfg.RefuseRemove = map[string]dockertest.FakeRefusal{"a": {Status: http.StatusConflict, Message: "cannot remove container \"a\": conflict"}}
		cfg.OnWrite = func(write string) {
			if write != "DELETE /containers/a" || !running {
				return
			}
			next := cfg
			next.Containers = slices.Clone(cfg.Containers)
			next.Containers[0].State, next.Containers[0].Status = "running", "Up 1 second"
			fake.Load().Reconfigure(next)
		}
		f, e := dashEnv(t, cfg)
		fake.Store(f.fake)
		return f, e
	}

	for name, bulkID := range map[string]string{"in a bulk": bulkRemoveID, "on its own": ""} {
		t.Run("started after the check, "+name, func(t *testing.T) {
			t.Parallel()
			f, e := engineThatRefuses(t, true)
			got, _ := f.outcomes(t, e, bulkRemoveBody(e, bulkID, "a"))
			wantOutcomes(t, got, "failed/container_running")
			// Sent once, and never with force.
			f.wantRemoved(t, "a")
		})
	}

	t.Run("a conflict of another kind", func(t *testing.T) {
		t.Parallel()
		f, e := engineThatRefuses(t, false)
		got, _ := f.outcomes(t, e, bulkRemoveBody(e, "", "a", "b"))
		wantOutcomes(t, got, "failed/action_failed", "done/")
		f.wantRemoved(t, "a", "b")
	})

	t.Run("running at the check", func(t *testing.T) {
		t.Parallel()
		running := exited("a", "a", nil)
		running.State, running.Status = "running", "Up 1 hour"
		f, e := dashEnv(t, hostEngine(running))
		got, _ := f.outcomes(t, e, bulkRemoveBody(e, bulkRemoveID, "a"))
		wantOutcomes(t, got, "failed/container_running")
		f.wantRemoved(t)
	})
}

func TestBulkRemoveLeavesNamedVolumes(t *testing.T) {
	t.Parallel()
	for _, anonymous := range []bool{false, true} {
		t.Run(fmt.Sprintf("removeVolumes %t", anonymous), func(t *testing.T) {
			t.Parallel()
			db := exited("db", "db", nil)
			db.Mounts = []string{"data"}
			cfg := hostEngine(db, exited("a", "a", nil))
			cfg.Volumes = []dockertest.FakeVolume{{Name: "data", Driver: "local"}}
			f, e := dashEnv(t, cfg)
			body := removeJSON(false, anonymous, [2]string{e.ID, "db"}, [2]string{e.ID, "a"})
			got, _ := f.outcomes(t, e, body)
			wantOutcomes(t, got, "done/", "done/")
			query := ""
			if anonymous {
				query = "?v=1"
			}
			// Only the containers are removed; v asks the engine for the anonymous volumes, and no volume is
			// removed by a call of its own.
			writes := f.fake.Writes()
			slices.Sort(writes)
			if want := []string{"DELETE /containers/a" + query, "DELETE /containers/db" + query}; !slices.Equal(writes, want) {
				t.Errorf("writes = %v, want %v", writes, want)
			}
		})
	}
}

// The actions route judges by the number of targets, as before: a bulkId alone does not make a bulk of one, and
// nothing a bulk remove skips is held back from being stopped or started.
func TestBulkActionsAreUnchanged(t *testing.T) {
	t.Parallel()
	cfg := hostEngine(
		dockertest.FakeContainer{
			ID: "scanner", Names: []string{"/tierplan-scanner"}, State: "running", Status: "Up 1 hour",
			Labels: map[string]string{scanwire.RoleLabel: scanwire.RoleScanner},
		},
		exited("kept-label", "labelled", map[string]string{stacks.LabelKeep: "true"}),
		exited("stopped-web", "shop-web-1", projectLabels("shop", stoppedID)),
		exited("u-old", "web-tierplan-old-"+oldShort, nil),
	)
	f, e := dashEnv(t, cfg)
	f.labelWith(cfg, f.addStack(t, e, "shop", stacks.TargetStandalone, true))
	f.holdLock(t, e, stackops.Holder{Kind: stackops.HolderKindImageUpdate, Workload: "web"})

	body := fmt.Sprintf(`{"action":"stop","bulkId":%q,"confirm":"tierplan-scanner","targets":[{"nodeId":%q,"id":"scanner"}]}`, bulkRemoveID, e.ID)
	rec := f.act(t, e, body)
	if rec.code != http.StatusOK || decode[actionBody](t, rec).Results[0].Result != "done" {
		t.Errorf("one target with a bulkId and a confirm: %d %s", rec.code, rec.body)
	}
	rec = f.act(t, e, actionJSON("start", [2]string{e.ID, "kept-label"}, [2]string{e.ID, "stopped-web"}, [2]string{e.ID, "u-old"}))
	if rec.code != http.StatusOK {
		t.Fatalf("start: %d %s", rec.code, rec.body)
	}
	for _, r := range decode[actionBody](t, rec).Results {
		if r.Result != "done" {
			t.Errorf("start of %s = %s/%s, want done", r.ID, r.Result, r.Code)
		}
	}
}
