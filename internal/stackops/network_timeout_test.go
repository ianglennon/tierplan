// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package stackops_test

import (
	"slices"
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/stackops"
)

// A loaded swarm manager can answer a network create with its own gRPC timeout after it made the
// network, or without having made it. The deploy reads the network back on the same manager rather
// than failing a deploy that in fact made it, or sending a second create blind.

// managerTimeout is what a loaded manager's create answers with when its own deadline passed.
var managerTimeout = dockertest.FakeCreateFailure{
	Status: 500, Message: "rpc error: code = DeadlineExceeded desc = context deadline exceeded",
}

func TestDeploySwarmNetworkTimedOutButMadeIsTakenAsCreated(t *testing.T) {
	t.Parallel()
	f := managerTimeout
	f.Applied = true
	rig := newSwarmRig(t, func(c *dockertest.FakeConfig) {
		c.NetworkCreateFailures = map[string][]dockertest.FakeCreateFailure{"tracer_default": {f}}
	})
	_, in := starterPlan(t, "tracer")
	res, job := rig.deploy(t, in)

	if !res.OK() {
		t.Fatalf("result = %+v %v, want the deploy to succeed: the manager made the network", res, itemStates(job))
	}
	if n := countWrites(rig.fake.Writes(), "POST /networks/create"); n != 1 {
		t.Errorf("network creates = %d (%v), want 1: a network that exists is not created again", n, rig.fake.Writes())
	}
	if n := countWrites(rig.fake.Writes(), "POST /services/create"); n != 1 {
		t.Errorf("service creates = %d, want 1", n)
	}
	if n := rig.stackNetworks(t, "tracer"); !slices.Equal(n, []string{"tracer_default"}) {
		t.Errorf("networks = %v, want exactly one tracer_default", n)
	}
}

func TestDeploySwarmNetworkTimedOutAndNotMadeIsCreatedOnceMore(t *testing.T) {
	t.Parallel()
	rig := newSwarmRig(t, func(c *dockertest.FakeConfig) {
		c.NetworkCreateFailures = map[string][]dockertest.FakeCreateFailure{"tracer_default": {{
			Status: 503, Message: "rpc error: code = Unavailable desc = connection error",
		}}}
	})
	_, in := starterPlan(t, "tracer")
	res, job := rig.deploy(t, in)

	if !res.OK() {
		t.Fatalf("result = %+v %v, want the deploy to succeed on the second create", res, itemStates(job))
	}
	if n := countWrites(rig.fake.Writes(), "POST /networks/create"); n != 2 {
		t.Errorf("network creates = %d (%v), want 2", n, rig.fake.Writes())
	}
	if n := countWrites(rig.fake.Writes(), "POST /services/create"); n != 1 {
		t.Errorf("service creates = %d, want 1", n)
	}
	if n := rig.stackNetworks(t, "tracer"); !slices.Equal(n, []string{"tracer_default"}) {
		t.Errorf("networks = %v, want exactly one tracer_default", n)
	}
}

func TestDeploySwarmNetworkTimedOutTwiceFails(t *testing.T) {
	t.Parallel()
	rig := newSwarmRig(t, func(c *dockertest.FakeConfig) {
		c.NetworkCreateFailures = map[string][]dockertest.FakeCreateFailure{"tracer_default": {managerTimeout, managerTimeout}}
	})
	_, in := starterPlan(t, "tracer")
	res, job := rig.deploy(t, in)

	if res.OK() || res.Code != stackops.CodeNetworkFailed {
		t.Fatalf("result = %+v, want a failure with code %s", res, stackops.CodeNetworkFailed)
	}
	if got := itemStates(job)[stackops.ItemNetworks]; got != "failed:"+stackops.CodeNetworkFailed {
		t.Errorf("networks item = %q (%v), want failed:%s", got, itemStates(job), stackops.CodeNetworkFailed)
	}
	if n := countWrites(rig.fake.Writes(), "POST /networks/create"); n != 2 {
		t.Errorf("network creates = %d (%v), want 2: the second answer is final", n, rig.fake.Writes())
	}
	if n := countWrites(rig.fake.Writes(), "POST /services/create"); n != 0 {
		t.Errorf("service creates = %d, want none", n)
	}
}

func TestDeploySwarmNetworkOfAnotherStackIDIsNotTakenAsOwn(t *testing.T) {
	t.Parallel()
	f := managerTimeout
	f.Applied = true
	f.Labels = map[string]string{"com.docker.stack.namespace": "tracer", "tierplan.stack.id": "stack-other"}
	rig := newSwarmRig(t, func(c *dockertest.FakeConfig) {
		c.NetworkCreateFailures = map[string][]dockertest.FakeCreateFailure{"tracer_default": {f}}
	})
	_, in := starterPlan(t, "tracer")
	res, job := rig.deploy(t, in)

	if !res.OK() {
		t.Fatalf("result = %+v %v, want the deploy to succeed with its own network", res, itemStates(job))
	}
	if n := countWrites(rig.fake.Writes(), "POST /networks/create"); n != 2 {
		t.Errorf("network creates = %d (%v), want 2: a network of another stack ID is not this stack's", n, rig.fake.Writes())
	}
}

func TestDeploySwarmNetworkTimeoutAfterACancelIsNotFollowedUp(t *testing.T) {
	t.Parallel()
	co := newCancelOn("POST /networks/create")
	rig := newSwarmRig(t, func(c *dockertest.FakeConfig) {
		c.OnWrite = co.hook
		c.NetworkCreateFailures = map[string][]dockertest.FakeCreateFailure{"tracer_default": {managerTimeout}}
	})
	_, in := starterPlan(t, "tracer")
	d := rig.startDeploy(t, in)
	co.arm(rig.hub, d.job.ID)
	res, _ := d.finish(t)

	if res.OK() {
		t.Fatalf("result = %+v, want a failure", res)
	}
	// The create runs on a context the cancel cannot reach, so its answer is the engine's own and ends the
	// deploy as a failed network, as it did before the read-back.
	if res.Code != stackops.CodeNetworkFailed {
		t.Errorf("code = %q, want %q", res.Code, stackops.CodeNetworkFailed)
	}
	if n := countWrites(rig.fake.Writes(), "POST /networks/create"); n != 1 {
		t.Errorf("network creates = %d (%v), want 1: no second create after a cancel", n, rig.fake.Writes())
	}
	if n := countWrites(rig.fake.Writes(), "POST /services/create"); n != 0 {
		t.Errorf("service creates = %d, want none", n)
	}
}
