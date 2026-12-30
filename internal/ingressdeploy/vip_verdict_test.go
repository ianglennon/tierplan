// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package ingressdeploy_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/ingress"
	"github.com/ianglennon/tierplan/internal/ingressdeploy"
	"github.com/ianglennon/tierplan/internal/ingresshub"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/proto/ingressbundle"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// verdictEngine is the reader's engine with a manager beside the nodes, or err instead of one.
type verdictEngine struct {
	*vipNodeEngine
	manager *dockerx.Client
	err     error
}

func (e *verdictEngine) ClusterRead(_ context.Context, _ string, fn func(*dockerx.Client) error) error {
	if e.err != nil {
		return e.err
	}
	return fn(e.manager)
}

// verdictRig is the reader's two-node swarm with a manager that lists the nodes and the keepalived tasks.
type verdictRig struct {
	*vipRig
	cluster *dockertest.Fake
	engine  *verdictEngine
	proxies *factNodes
	svc     *ingressdeploy.Service
}

// swarmRows are the two nodes as the manager lists them, the second as b changes it.
func swarmRows(b dockertest.FakeNode) []dockertest.FakeNode {
	b.ID, b.Hostname = vipNodeB, "node-b"
	return []dockertest.FakeNode{{ID: vipNodeA, Hostname: "node-a", Role: "manager", Leader: true}, b}
}

// verdictTask is the keepalived task of a node, meant to run.
func verdictTask(node string) swarm.Task {
	return swarm.Task{
		ID: "task-" + node, ServiceID: ingress.ServiceNameKeepalived, NodeID: node, DesiredState: swarm.TaskStateRunning,
		Status: swarm.TaskStatus{State: swarm.TaskStateRunning},
	}
}

func (r *verdictRig) manage(b dockertest.FakeNode, tasks ...swarm.Task) {
	r.cluster.Reconfigure(dockertest.FakeConfig{SwarmState: "active", SwarmControl: true, NodeRows: swarmRows(b), Tasks: tasks})
}

// newVerdictRig builds the rig. The logs are empty and nothing has been read.
func newVerdictRig(t *testing.T) *verdictRig {
	t.Helper()
	v := newVIPRig(t)
	cluster := dockertest.NewFake(t, dockertest.FakeConfig{
		SwarmState: "active", SwarmControl: true, NodeRows: swarmRows(dockertest.FakeNode{Role: "manager"}),
		Tasks: []swarm.Task{verdictTask(vipNodeA), verdictTask(vipNodeB)},
	})
	cli, err := dockerx.New(cluster)
	if err != nil {
		t.Fatalf("dockerx.New: %v", err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	nodes, ok := v.deps.Engine.(*vipNodeEngine)
	if !ok {
		t.Fatalf("the reader's engine is a %T", v.deps.Engine)
	}
	r := &verdictRig{
		vipRig: v, cluster: cluster, engine: &verdictEngine{vipNodeEngine: nodes, manager: cli},
		proxies: &factNodes{rows: []ingresshub.Node{
			factNode("proxy-a", vipNodeA, "node-a", "v1.2.3"), factNode("proxy-b", vipNodeB, "node-b", "v1.2.3"),
		}},
	}
	deps := v.deps
	factDeps(r.proxies)(&deps)
	deps.Engine = r.engine
	r.svc = ingressdeploy.New(deps)
	return r
}

// write appends a state line of a node, stamped at, to its log.
func (r *verdictRig) write(node string, at time.Time, seq uint64, state string) {
	f, id := r.a, "ka-a"
	if node == vipNodeB {
		f, id = r.b, "ka-b"
	}
	f.AppendLogs(id, logLine(r.t, at, vipStateEvent(node, seq, state, "")))
}

func (r *verdictRig) read() { r.vipRig.svc = r.svc; r.vipRig.read() }

// elect has node-a hold the address and node-b stand by, read and settled.
func (r *verdictRig) elect() {
	r.write(vipNodeA, vipT0, 1, ingressbundle.VIPStateMaster)
	r.write(vipNodeB, vipT0, 1, ingressbundle.VIPStateBackup)
	r.read()
	r.settle(r.svc)
}

func (r *verdictRig) verdict(since time.Time) rollout.VIPState {
	r.t.Helper()
	got, err := r.svc.VIPVerdict(testsupport.Context(r.t), r.envID, since)
	if err != nil {
		r.t.Fatalf("VIPVerdict: %v", err)
	}
	return got
}

// TestVIPVerdict: whether keepalived may be touched, and whether it came back, is one answer (D-19), and what cannot be
// known is never told as good.
func TestVIPVerdict(t *testing.T) {
	good := rollout.VIPState{
		Known: true, Holder: vipNodeA, HolderSettled: true, Standby: vipNodeB, Possible: 2, Heard: true,
	}
	// elected is the good answer as a case changes it.
	elected := func(change func(*rollout.VIPState)) rollout.VIPState {
		want := good
		change(&want)
		return want
	}
	check := func(t *testing.T, r *verdictRig, since time.Time, want rollout.VIPState) {
		t.Helper()
		if got := r.verdict(since); got != want {
			t.Errorf("verdict =\n %+v\nwant\n %+v", got, want)
		}
	}
	// past is a time before every read of a test.
	past := vipT0

	t.Run("one settled holder and a ready standby, before a write and after it", func(t *testing.T) {
		r := newVerdictRig(t)
		r.elect()
		check(t, r, past, good)

		written := r.clock.Now()
		check(t, r, written, elected(func(v *rollout.VIPState) { v.Heard = false }))
		r.settle(r.svc)
		check(t, r, written, good)
	})

	t.Run("no other node is in BACKUP", func(t *testing.T) {
		r := newVerdictRig(t)
		r.elect()
		r.write(vipNodeB, vipT0.Add(time.Second), 2, ingressbundle.VIPStateFault)
		r.read()
		check(t, r, past, elected(func(v *rollout.VIPState) { v.Standby = "" }))
	})

	t.Run("the proxy of the node in BACKUP is not ready", func(t *testing.T) {
		r := newVerdictRig(t)
		r.proxies.rows[1].Health = "unhealthy"
		r.elect()
		check(t, r, past, elected(func(v *rollout.VIPState) { v.Standby = "" }))
	})

	t.Run("two claim to hold it", func(t *testing.T) {
		r := newVerdictRig(t)
		r.elect()
		r.write(vipNodeB, vipT0.Add(time.Second), 2, ingressbundle.VIPStateMaster)
		r.read()
		r.settle(r.svc)
		check(t, r, past, elected(func(v *rollout.VIPState) { v.Holder, v.HolderSettled, v.Standby = "", false, "" }))
	})

	t.Run("none holds it", func(t *testing.T) {
		r := newVerdictRig(t)
		r.elect()
		r.write(vipNodeA, vipT0.Add(time.Second), 2, ingressbundle.VIPStateBackup)
		r.read()
		r.settle(r.svc)
		got := r.verdict(past)
		if got.Holder != "" || got.HolderSettled || !got.Known {
			t.Errorf("verdict = %+v, want known, with no holder", got)
		}
	})

	t.Run("a claim is still open", func(t *testing.T) {
		r := newVerdictRig(t)
		r.elect()
		now := r.clock.Now()
		r.write(vipNodeA, now, 2, ingressbundle.VIPStateBackup)
		r.write(vipNodeB, now, 2, ingressbundle.VIPStateMaster)
		r.read()
		check(t, r, past, elected(func(v *rollout.VIPState) { v.Holder, v.HolderSettled, v.Standby = vipNodeB, false, vipNodeA }))
		r.settle(r.svc)
		check(t, r, past, elected(func(v *rollout.VIPState) { v.Holder, v.Standby = vipNodeB, vipNodeA }))
	})

	t.Run("nothing has been read", func(t *testing.T) {
		r := newVerdictRig(t)
		check(t, r, past, rollout.VIPState{Possible: 2})
	})

	t.Run("not every node has been read to its end", func(t *testing.T) {
		r := newVerdictRig(t)
		r.envs.set(func(i *ingressdeploy.EnvInfo) { i.Nodes[1].Connected = false })
		r.write(vipNodeA, vipT0, 1, ingressbundle.VIPStateMaster)
		r.read()
		r.settle(r.svc)
		check(t, r, past, rollout.VIPState{Possible: 2})
	})

	t.Run("a reading older than 30 seconds", func(t *testing.T) {
		r := newVerdictRig(t)
		r.elect()
		r.clock.set(r.clock.Now().Add(31 * time.Second))
		check(t, r, past, elected(func(v *rollout.VIPState) { v.HolderSettled, v.Standby, v.Heard = false, "", false }))
	})

	t.Run("a node whose keepalived is gone", func(t *testing.T) {
		r := newVerdictRig(t)
		r.elect()
		r.setKeepalivedState(r.b, "ka-b", "exited")
		r.settle(r.svc)
		check(t, r, past, elected(func(v *rollout.VIPState) { v.Standby, v.Heard = "", false }))
	})

	t.Run("a holder that was superseded", func(t *testing.T) {
		r := newVerdictRig(t)
		r.elect()
		r.envs.set(func(i *ingressdeploy.EnvInfo) { i.Nodes[0].Connected = false })
		r.write(vipNodeB, r.clock.Now(), 2, ingressbundle.VIPStateMaster)
		r.read()
		r.clock.set(r.clock.Now().Add(31 * time.Second))
		r.read()
		check(t, r, past, elected(func(v *rollout.VIPState) { v.Holder, v.Standby, v.Heard = vipNodeB, "", false }))
	})

	for name, c := range map[string]struct {
		node  dockertest.FakeNode
		tasks []swarm.Task
	}{
		"the other node is drained": {dockertest.FakeNode{Availability: "drain"}, []swarm.Task{verdictTask(vipNodeA)}},
		"the other node is paused": {
			dockertest.FakeNode{Availability: "pause"}, []swarm.Task{verdictTask(vipNodeA), verdictTask(vipNodeB)},
		},
		"the other node is down": {
			dockertest.FakeNode{State: "down"}, []swarm.Task{verdictTask(vipNodeA), verdictTask(vipNodeB)},
		},
		"the other node runs no keepalived": {dockertest.FakeNode{}, []swarm.Task{verdictTask(vipNodeA)}},
	} {
		t.Run("one possible node: "+name, func(t *testing.T) {
			r := newVerdictRig(t)
			r.elect()
			r.manage(c.node, c.tasks...)
			check(t, r, past, elected(func(v *rollout.VIPState) { v.Standby, v.Possible = "", 1 }))
		})
	}

	t.Run("no keepalived task at all", func(t *testing.T) {
		r := newVerdictRig(t)
		r.elect()
		r.manage(dockertest.FakeNode{})
		check(t, r, past, elected(func(v *rollout.VIPState) { v.Standby, v.Possible, v.Heard = "", 0, false }))
	})

	t.Run("no virtual IP", func(t *testing.T) {
		r := newVerdictRig(t)
		r.elect()
		got, err := r.svc.VIPVerdict(testsupport.Context(t), "another-environment", past)
		if err != nil || got != (rollout.VIPState{}) {
			t.Errorf("an environment without one: %+v, %v; want nothing known", got, err)
		}
		row, err := r.istore.GetVIP(testsupport.Context(t), r.envID)
		if err != nil {
			t.Fatalf("GetVIP: %v", err)
		}
		row.Enabled = false
		if err := r.istore.PutVIP(testsupport.Context(t), row); err != nil {
			t.Fatalf("PutVIP: %v", err)
		}
		check(t, r, past, rollout.VIPState{})
	})

	t.Run("the swarm cannot be read", func(t *testing.T) {
		r := newVerdictRig(t)
		r.elect()
		r.engine.err = envs.ErrNoManager
		got, err := r.svc.VIPVerdict(testsupport.Context(t), r.envID, past)
		if !errors.Is(err, rollout.ErrUnreachable) || got != (rollout.VIPState{}) {
			t.Errorf("verdict = %+v, %v; want nothing and unreachable", got, err)
		}
	})
}
