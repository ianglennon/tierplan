// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package envs

import (
	"context"
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
)

// Each node's image store kind reaches the planner with no hello change (D-04a, research A2): the
// server probes every connected agent's engine over the agent's own tunnel, and Service.Input
// copies that monitor status into AgentView.Target while the agent is connected. A holder reads
// its store kind from there, and an unknown one is empty, never classic.
func TestAgentViewCarriesStoreKind(t *testing.T) {
	r := newTunRig(t, nil)
	r.pastGrace()
	// One environment per host: an environment is one host, or one swarm, and these engines
	// are three unrelated hosts.
	cdEnv := r.srv.NewEnvironment(t, "Containerd")
	classicEnv := r.srv.NewEnvironment(t, "Classic")
	brokenEnv := r.srv.NewEnvironment(t, "Broken")
	cd := r.connect(t, cdEnv, dockertest.FakeConfig{
		Hostname: "cd-1", DriverStatus: [][2]string{{"driver-type", "io.containerd.snapshotter.v1"}},
	}, nil)
	classic := r.connect(t, classicEnv, dockertest.FakeConfig{Hostname: "classic-1"}, nil)
	broken := r.connect(t, brokenEnv, dockertest.FakeConfig{
		Hostname: "broken-1", FailInfo: true, DriverStatus: [][2]string{{"driver-type", "io.containerd.snapshotter.v1"}},
	}, nil)
	r.awaitSessions(t, cd.id, classic.id, broken.id)

	// kindOf is the store kind AgentView carries for one agent, and whether the view was found.
	kindOf := func(envID, agentID string) (AgentView, string) {
		t.Helper()
		in, err := r.svc.Input(context.Background(), envID, r.clk.Now())
		if err != nil {
			t.Fatal(err)
		}
		for _, ag := range in.Agents {
			if ag.ID == agentID {
				return ag, ag.Target.Probe.StoreKind
			}
		}
		t.Fatalf("environment %s has no agent view for %s", envID, agentID)
		return AgentView{}, ""
	}

	if _, k := kindOf(cdEnv.ID, cd.id); k != dockerx.StoreKindContainerd {
		t.Errorf("the containerd agent reads store kind %q, want %q", k, dockerx.StoreKindContainerd)
	}
	if _, k := kindOf(classicEnv.ID, classic.id); k != dockerx.StoreKindClassic {
		t.Errorf("the graphdriver agent reads store kind %q, want %q", k, dockerx.StoreKindClassic)
	}
	if _, k := kindOf(brokenEnv.ID, broken.id); k != "" {
		t.Errorf("the agent whose info read fails reads store kind %q, want empty (unknown)", k)
	}

	_ = cd.conn.WS.CloseNow()
	r.awaitDisconnected(t, cdEnv.ID, cd.id)
	ag, k := kindOf(cdEnv.ID, cd.id)
	if ag.Connected {
		t.Fatal("the disconnected agent still reads as connected")
	}
	if ag.Target.State != "" || !ag.Target.Probe.ProbedAt.IsZero() || k != "" {
		t.Errorf("a disconnected agent's target is %+v, want the empty Status with an unknown store kind", ag.Target)
	}
}
