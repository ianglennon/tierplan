// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package stackops_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/stacks"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// A job's items are stored for a week and shown to everyone who sees the environment (D-46). Here the engine repeats a
// secret of the stack in its words, and no item of the job may hold it. Every value is made up.

const jobTextSecret = "made-up-stack-secret-4c1f9e2a" //nolint:gosec // G101: a made-up value, so a test can prove it never reaches a job

// wantItemsWithout fails when an item of the job holds the secret anywhere, and when no item holds the mask: a job that
// never carried the engine's words would pass the first check for nothing.
func wantItemsWithout(t *testing.T, job jobs.Job, secret string) {
	t.Helper()
	raw, err := json.Marshal(job.Items)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), secret) {
		t.Errorf("an item holds the secret: %s", raw)
	}
	masked := false
	for _, it := range job.Items {
		masked = masked || strings.Contains(it.Detail, "hidden")
	}
	if !masked {
		t.Errorf("no item holds the engine's words with the secret hidden: %s", raw)
	}
}

// wantFailedRow fails unless the item failed with the code and TierPlan's own sentence for it, beside the masked detail.
func wantFailedRow(t *testing.T, job jobs.Job, id, code string) {
	t.Helper()
	it := itemByID(t, job, id)
	if it.State != jobs.ItemFailed || it.Code != code || it.Message != stackops.CodeMessage(code) || !strings.Contains(it.Detail, "<hidden>") {
		t.Errorf("item %s = %+v, want it failed with %s, TierPlan's sentence for the code and the masked words", id, it, code)
	}
}

func TestJobTextHoldsNoSecret(t *testing.T) {
	const compose = "services:\n  api:\n    image: busybox:1.36\n    environment:\n      TOKEN: ${TOKEN}\n"
	vars := []stacks.Var{{Name: "TOKEN", Value: jobTextSecret, Secret: true}}

	t.Run("stack deploy on a swarm, a task's error", func(t *testing.T) {
		t.Parallel()
		rig := newSwarmRig(t, nil)
		clk := newStepClock()
		rig.deps.Clock = clk
		words := "starting container failed: bad TOKEN=" + jobTextSecret
		rig.fake.SetServiceTasks("web_api",
			dockertest.FakeServiceTask{Slot: 1, State: "failed", Desired: "shutdown", Err: words},
			dockertest.FakeServiceTask{Slot: 1, State: "failed", Desired: "shutdown", Err: words},
		)
		_, in := stackInput(t, "web", compose, nil, vars...)
		in.Masker = stacks.NewMasker(vars, nil)
		d := rig.startDeploy(t, in)
		clk.Tick(t, stackops.PollInterval)
		_, job := d.finish(t)

		wantItemsWithout(t, job, jobTextSecret)
		wantFailedRow(t, job, "service:web_api", stackops.CodeTasksFailed)
		tasks := 0
		for _, it := range job.Items {
			if it.Kind == stackops.KindTask && strings.Contains(it.Detail, "TOKEN=<hidden>") {
				tasks++
			}
		}
		if tasks == 0 {
			t.Errorf("no task item holds the masked error: %+v", job.Items)
		}
	})

	t.Run("stack deploy on a standalone host, a container's error", func(t *testing.T) {
		t.Parallel()
		rig := newStandaloneRig(t)
		words := "failed to start: bad TOKEN=" + jobTextSecret
		up := &upStandIn{
			events: []dockerx.ComposeEvent{{
				Kind: dockerx.ComposeKindContainer, Name: "demo-api-1", Container: "demo-api-1", Service: "api",
				Status: "Error", Text: words, Failed: true,
			}},
			err: errors.New(words),
		}
		rig.deps.Up = up.up
		in := standaloneInput("demo", compose)
		in.Copy.Vars = vars
		in.Masker = stacks.NewMasker(vars, nil)

		res, job := rig.deployStandalone(t, in)

		if res.OK() || job.State == jobs.JobDone {
			t.Fatalf("result = %+v, job %s: want a failed deploy", res, job.State)
		}
		wantItemsWithout(t, job, jobTextSecret)
	})

	t.Run("stack remove, the engine's refusal", func(t *testing.T) {
		t.Parallel()
		rig := removeRig(t, func(c *dockertest.FakeConfig) {
			c.RemoveErrors = map[string]string{"rm_back": "rpc error: rm_back is used by TOKEN=" + jobTextSecret}
		})

		// As the route does: the input names the store, and the engine gets the secrets from it.
		_, job := rig.remove(t, stackops.RemoveInput{Store: &removeStore{vars: vars}})

		wantItemsWithout(t, job, jobTextSecret)
		row := itemByID(t, job, stackops.ItemRemoveNetworks)
		if row.State != jobs.ItemFailed || row.Code != stackops.CodeRemoveFailed {
			t.Errorf("networks step = %+v, want it failed with remove_failed", row)
		}
	})

	t.Run("stack remove, a definition that cannot be read", func(t *testing.T) {
		t.Parallel()
		rig := removeRig(t, func(c *dockertest.FakeConfig) {
			c.RemoveErrors = map[string]string{"rm_back": "rpc error: rm_back is used by TOKEN=" + jobTextSecret}
		})

		_, job := rig.remove(t, stackops.RemoveInput{Store: &removeStore{unreadable: true}})

		row := itemByID(t, job, stackops.ItemRemoveNetworks)
		if row.State != jobs.ItemFailed || row.Code != stackops.CodeRemoveFailed || row.Detail != "" {
			t.Errorf("networks step = %+v, want it failed with remove_failed and none of the engine's words", row)
		}
		if raw, _ := json.Marshal(job.Items); strings.Contains(string(raw), jobTextSecret) {
			t.Errorf("an item holds the secret: %s", raw)
		}
	})

	t.Run("swarm stack stop, the engine's refusal", func(t *testing.T) {
		t.Parallel()
		rig := removeRig(t, func(c *dockertest.FakeConfig) {
			c.ServiceRows[0].UpdateError = "rpc error: rm_web still needs TOKEN=" + jobTextSecret
		})
		store := &lifecycleStore{rev: stackops.Snapshot{Copy: stacks.WorkingCopy{Vars: vars}}}
		st := stackops.Stack{ID: rmID, Name: "rm", Target: stacks.TargetSwarm}

		res, job := rig.stop(t, st, store)

		if res.OK() || job.State == jobs.JobDone {
			t.Fatalf("result = %+v, job %s: want a failed stop", res, job.State)
		}
		wantItemsWithout(t, job, jobTextSecret)
	})

	// The system project is what ingress_enable and ingress_ensure deploy on a standalone host: its join token is in the
	// project's environment, and nothing else tells the deploy that it is secret.
	t.Run("system deploy, the join token", func(t *testing.T) {
		t.Parallel()
		rig := newStandaloneRig(t)
		words := "failed to create: TIERPLAN_INGRESS_TOKEN=" + systemToken
		up := &upStandIn{err: errors.New(words)}
		rig.deps.Up = up.up

		res, job := rig.deploySystem(t, stackops.SystemDeployInput{NoWait: true})

		if res.OK() || job.State == jobs.JobDone {
			t.Fatalf("result = %+v, job %s: want a failed deploy", res, job.State)
		}
		wantItemsWithout(t, job, systemToken)
	})
}

// A start waits for the services, and what the swarm says of their tasks is kept with the job: masked with the stack's
// secrets, and not at all when those cannot be read.
func TestStartKeepsNoWordsItCannotMask(t *testing.T) {
	t.Parallel()
	for _, unreadable := range []bool{false, true} {
		t.Run(fmt.Sprintf("unreadable=%t", unreadable), func(t *testing.T) {
			t.Parallel()
			rig := newSwarmRig(t, nil)
			st, store := rig.deployedStack(t, "lifecycle", lifecycleTwo, nil)
			store.rev.Copy.Vars = []stacks.Var{{Name: "TOKEN", Value: jobTextSecret, Secret: true}}
			if res, _ := rig.stop(t, st, store); !res.OK() {
				t.Fatalf("stop = %+v", res)
			}
			store.unreadable = unreadable
			clk := newStepClock()
			rig.deps.Clock = clk
			dead := dockertest.FakeServiceTask{Slot: 1, State: "failed", Desired: "shutdown", Err: "starting container failed: bad TOKEN=" + jobTextSecret}
			rig.fake.SetServiceTasks("lifecycle_api", dead, dead)

			id, res, done := startLifecycleJob(t, rig, stackops.LifecycleStart, st, "", store, stackops.Caller{})
			clk.Tick(t, stackops.PollInterval)
			job, err := rig.hub.Wait(testsupport.Context(t), id)
			if err != nil {
				t.Fatal(err)
			}
			testsupport.Await(t, "the start function to return", done)

			if res.Code != stackops.CodeTasksFailed {
				t.Fatalf("start = %+v, want tasks failed", *res)
			}
			tasks := 0
			for _, it := range job.Items {
				if it.Kind == stackops.KindTask {
					tasks++
				}
				if unreadable && it.Detail != "" {
					t.Errorf("item %s keeps words that could not be masked: %q", it.ID, it.Detail)
				}
			}
			if tasks == 0 {
				t.Errorf("no task item was shown: %+v", job.Items)
			}
			lines, _ := rig.hub.Output(id)
			for _, l := range lines {
				if strings.Contains(l.Text, jobTextSecret) {
					t.Errorf("an output line holds the secret: %q", l.Text)
				}
			}
			if unreadable {
				if raw, _ := json.Marshal(job); strings.Contains(string(raw), jobTextSecret) {
					t.Errorf("the job holds the secret: %s", raw)
				}
				return
			}
			wantItemsWithout(t, job, jobTextSecret)
		})
	}
}
