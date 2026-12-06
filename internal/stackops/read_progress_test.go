// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package stackops_test

import (
	"strings"
	"testing"

	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// readFake is a swarm manager with one service, web, whose tasks the test scripts.
func readFake(t *testing.T) *dockertest.Fake {
	t.Helper()
	return dockertest.NewFake(t, dockertest.FakeConfig{
		SwarmState: "active", SwarmControl: true, SwarmClusterID: "cluster-1", TasksFollowWrites: true,
		NodeRows: []dockertest.FakeNode{{ID: "node-1", Hostname: "alpha", Role: "manager", Leader: true}},
		ServiceRows: []dockertest.FakeService{{
			ID: "web-id", Name: "web", Mode: "replicated", Desired: 1,
			Spec: &swarm.ServiceSpec{
				Annotations:  swarm.Annotations{Name: "web"},
				TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{Image: "img:2"}},
				Mode:         swarm.ServiceMode{Replicated: &swarm.ReplicatedService{Replicas: new(uint64(1))}},
			},
		}},
	})
}

func nodeCalls(f *dockertest.Fake) int {
	n := 0
	for _, p := range f.Requests() {
		if strings.HasSuffix(p, "/nodes") {
			n++
		}
	}
	return n
}

// An ordinary read makes no node call, and a read that finds a task the swarm kept through a placement-only
// change makes one and returns the nodes, so no caller of ReadForProgress can forget them.
func TestReadForProgressReadsNodesOnlyForATaskKeptThroughAPlacementOnlyChange(t *testing.T) {
	t.Parallel()
	t.Run("an ordinary read makes no node call", func(t *testing.T) {
		t.Parallel()
		f := readFake(t)
		f.SetServiceTasks("web", dockertest.FakeServiceTask{Slot: 1, State: "running"})
		detail, rows, nodes, err := stackops.ReadForProgress(testsupport.Context(t), newClientOver(t, f), "web-id")
		if err != nil {
			t.Fatalf("ReadForProgress: %v", err)
		}
		if len(rows) != 1 || detail.ID != "web-id" || nodes != nil || nodeCalls(f) != 0 {
			t.Errorf("rows = %d, nodes = %v, node calls = %d; want 1 row, no nodes and no node call", len(rows), nodes, nodeCalls(f))
		}
	})

	t.Run("a placement-only task makes one node call and the nodes come back", func(t *testing.T) {
		t.Parallel()
		f := readFake(t)
		f.SetServiceTasks("web", dockertest.FakeServiceTask{Slot: 1, State: "running",
			Placement: &swarm.Placement{Constraints: []string{"node.hostname==alpha"}}})
		detail, rows, nodes, err := stackops.ReadForProgress(testsupport.Context(t), newClientOver(t, f), "web-id")
		if err != nil {
			t.Fatalf("ReadForProgress: %v", err)
		}
		if len(nodes) != 1 || nodeCalls(f) != 1 {
			t.Fatalf("nodes = %v, node calls = %d; want the one node from one call", nodes, nodeCalls(f))
		}
		if c := stackops.Progress(detail, rows, nodes); c.Running != 1 || !c.Settled() {
			t.Errorf("Running = %d, Settled = %v, want the kept task counted", c.Running, c.Settled())
		}
	})
}

func newClientOver(t *testing.T, f *dockertest.Fake) *dockerx.Client {
	t.Helper()
	c, err := dockerx.New(f)
	if err != nil {
		t.Fatalf("dockerx.New: %v", err)
	}
	return c
}
