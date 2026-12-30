// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors
//go:build swarm

package agents_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/agents"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/wire"
)

// sharedHostRoutes proves on a real swarm that the generated swarm command starts an agent on every node with
// nothing of /proc mounted (hostNet "unmounted"), and that the command an operator is shown to turn the route
// check on (HostRouteMountCommand) does it in one service update: it takes away what another mount at /host/route
// held, mounts the directory /proc/1/net read-only, and every agent then reads its host's routes (NET-05). A
// worker's routes come back through the server and include its docker_gwbridge subnet. Both commands are run
// exactly as the server generated them.
func sharedHostRoutes(t *testing.T, f *swarmFix) {
	worker := f.sw.Workers[0]
	manager := f.sw.Managers[0]
	f.install(t)
	f.waitSwarmOnline(t, 4)

	tun := f.srv.Core().Tunnel()
	waitHostNet := func(what, want string) {
		t.Helper()
		f.srv.WaitFor(what, installWait, func() (bool, string) {
			views := tun.Views(f.env.ID)
			ok := len(views) == 4
			var seen []string
			for _, v := range views {
				seen = append(seen, fmt.Sprintf("%s=%s,connected=%v", v.AgentID, v.HostNet, v.Connected))
				if !v.Connected || v.HostNet != want {
					ok = false
				}
			}
			return ok, strings.Join(seen, " ")
		})
	}
	mounts := func() []string {
		t.Helper()
		return strings.Split(strings.TrimSpace(sh(t, manager,
			"docker service inspect tierplan-agent -f '{{range .Spec.TaskTemplate.ContainerSpec.Mounts}}{{.Type}} {{.Source}} {{.Target}} ro={{.ReadOnly}}{{println}}{{end}}'")), "\n")
	}

	waitHostNet("every agent installed with the generated command to report hostNet unmounted", wire.HostNetUnmounted)
	for _, line := range mounts() {
		if strings.Contains(line, "/proc") || strings.Contains(line, "/host/") {
			t.Errorf("the installed service mounts %q; it may mount nothing of /proc", line)
		}
	}

	// A service with another mount where an earlier install put the route file. A directory reads as
	// unmounted, so only the fix below can turn the agents to ok.
	sh(t, manager, "docker service update --mount-add type=bind,src=/tmp,dst=/host/route,ro tierplan-agent")
	if got := strings.Join(mounts(), "\n"); !strings.Contains(got, "bind /tmp /host/route ro=true") {
		t.Fatalf("the service lacks the mount the fix has to remove:\n%s", got)
	}

	sh(t, manager, agents.HostRouteMountCommand("swarm", agents.InstallParams{}))
	waitHostNet("every agent to report that it can read its host's routes", wire.HostNetOK)

	// The worker's agent, by the node it reports.
	var workerAgent string
	for _, a := range f.srv.Agents(f.env.ID) {
		if a.Node == worker.Hostname {
			workerAgent = a.ID
		}
	}
	if workerAgent == "" {
		t.Fatalf("no agent row for the worker %s: %+v", worker.Hostname, f.srv.Agents(f.env.ID))
	}

	// The subnet the worker's own docker gives docker_gwbridge: the route table must hold it, on that interface.
	gw := strings.TrimSpace(sh(t, worker, "docker network inspect docker_gwbridge -f '{{(index .IPAM.Config 0).Subnet}}'"))
	if gw == "" {
		t.Fatal("the worker reports no subnet for docker_gwbridge")
	}

	ctx := testsupport.Context(t)
	doc, err := tun.HostNet(ctx, workerAgent)
	if err != nil {
		t.Fatalf("read the worker's routes through the server: %v", err)
	}
	if doc.Error != "" {
		t.Fatalf("the worker's agent answered %q instead of routes", doc.Error)
	}
	found := false
	for _, r := range doc.Routes {
		if r.Iface == "docker_gwbridge" && r.Dst == gw {
			found = true
		}
	}
	if !found {
		t.Errorf("the worker's routes hold no docker_gwbridge route for %s: %+v", gw, doc.Routes)
	}

	// The mount is what the command said it was: the one directory, read-only, and the old mount is gone.
	var proc []string
	for _, line := range mounts() {
		if strings.Contains(line, "/proc") {
			proc = append(proc, line)
		}
		if strings.Contains(line, "/host/route") {
			t.Errorf("the mount at /host/route was not removed: %q", line)
		}
	}
	if len(proc) != 1 || proc[0] != "bind /proc/1/net /host/net ro=true" {
		t.Errorf("the service mounts %q from /proc, want the directory /proc/1/net read-only alone", proc)
	}
}
