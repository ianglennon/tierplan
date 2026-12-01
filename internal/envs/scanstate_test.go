// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package envs

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/proto/wire"
)

// The environment rollup carries each agent's scan state for later phases (plan
// 30-18, D-19): the same strings the live view holds, known only while connected.

// TestScanFactsAbsentMeansAgentTooOld: a rollup over a live agent that sent no scan
// facts reads agent_too_old, one that reported running reads running, and the socket
// view of a folded host has neither.
func TestScanFactsAbsentMeansAgentTooOld(t *testing.T) {
	r := newTunRig(t, nil)
	r.pastGrace()
	env := r.srv.NewEnvironment(t, "Scan")
	facts := func(i int, sc *wire.ScanFacts) *wire.Facts {
		// Three nodes of one swarm: a standalone environment holds one host only.
		host := fmt.Sprintf("host-%d", i)
		return &wire.Facts{
			EngineID: "ENG:scan" + host, Hostname: host, EngineReachable: true, Scan: sc,
			Swarm: &wire.SwarmFacts{State: "active", NodeID: "node-" + host, ClusterID: "cluster-1", Control: true},
		}
	}
	old := r.connect(t, env, dockertest.FakeConfig{Hostname: "host-1", Containers: webContainers()}, facts(1, nil))
	running := r.connect(t, env, dockertest.FakeConfig{Hostname: "host-2", Containers: webContainers()}, facts(2,
		&wire.ScanFacts{V: wire.ScanProtoVersion, Scanner: "trivy", ScannerVersion: "0.76.2", DB: wire.ScanDBUnknown, State: wire.ScanStateRunning}))
	small := r.connect(t, env, dockertest.FakeConfig{Hostname: "host-3", Containers: webContainers()}, facts(3,
		&wire.ScanFacts{V: wire.ScanProtoVersion, State: wire.ScanStateUnavailable, Reason: wire.ScanReasonHostTooSmall}))
	r.whenOnline(t, env.ID)

	in, err := r.svc.Input(context.Background(), env.ID, r.clk.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name         string
		id           string
		scan, reason string
	}{
		{"no scan facts", old.id, tunnel.ScanAgentTooOld, ""},
		{"running", running.id, wire.ScanStateRunning, ""},
		{"unavailable with a reason", small.id, wire.ScanStateUnavailable, wire.ScanReasonHostTooSmall},
	} {
		var found bool
		for _, v := range in.Agents {
			if v.ID != c.id {
				continue
			}
			found = true
			if v.Scan != c.scan || v.ScanReason != c.reason {
				t.Errorf("%s: Scan = %q, ScanReason = %q, want %q and %q", c.name, v.Scan, v.ScanReason, c.scan, c.reason)
			}
		}
		if !found {
			t.Errorf("%s: agent %s is not in the rollup input %+v", c.name, c.id, in.Agents)
		}
	}

	// The folded host is reached through its socket, which is no agent and has no
	// hello: it carries no scan state at all.
	sv := r.svc.socketView(sqlc.Environment{ID: "e1"}, r.clk.Now().Add(time.Second))
	if !sv.Socket || sv.Scan != "" || sv.ScanReason != "" {
		t.Errorf("socket view = %+v, want a socket view with no scan state", sv)
	}
}
