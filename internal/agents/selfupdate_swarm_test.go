// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors
//go:build swarm

package agents_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/agents"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/server/servertest"
)

// storedSpec is the service's Spec as the engine stores it, as generic JSON, so that a
// field this code has never heard of is compared too. It is read from the engine's API:
// `docker service inspect` fills in defaults for settings the service does not have.
func storedSpec(t *testing.T, n *dockertest.Node, name string) map[string]any {
	t.Helper()
	url := "http://" + strings.TrimPrefix(n.Host(), "tcp://") + "/services/" + name
	req, err := http.NewRequestWithContext(execCtx(t, time.Minute), http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("ask for service %s: %v", name, err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("read service %s: %v", name, err)
	}
	defer func() { _ = resp.Body.Close() }()
	var svc struct{ Spec map[string]any }
	if err := json.NewDecoder(resp.Body).Decode(&svc); err != nil || resp.StatusCode != http.StatusOK || svc.Spec == nil {
		t.Fatalf("read service %s: %s, %v", name, resp.Status, err)
	}
	return svc.Spec
}

// takeImage takes the image out of a spec and returns it, leaving "" in its place.
func takeImage(t *testing.T, spec map[string]any) string {
	t.Helper()
	tt, _ := spec["TaskTemplate"].(map[string]any)
	cs, _ := tt["ContainerSpec"].(map[string]any)
	img, ok := cs["Image"].(string)
	if !ok {
		t.Fatalf("the spec has no TaskTemplate.ContainerSpec.Image: %v", spec)
	}
	cs["Image"] = ""
	return img
}

// flatten lists every leaf of a JSON value by its path, as path=value lines.
func flatten(prefix string, v any, out map[string]string) {
	switch x := v.(type) {
	case map[string]any:
		for k, c := range x {
			flatten(prefix+"."+k, c, out)
		}
		if len(x) == 0 {
			out[prefix] = "{}"
		}
	case []any:
		for i, c := range x {
			flatten(fmt.Sprintf("%s[%d]", prefix, i), c, out)
		}
		if len(x) == 0 {
			out[prefix] = "[]"
		}
	default:
		b, _ := json.Marshal(x)
		out[prefix] = string(b)
	}
}

// specDiff is every path whose value differs between two specs, one per line.
func specDiff(a, b map[string]any) []string {
	fa, fb := map[string]string{}, map[string]string{}
	flatten("", a, fa)
	flatten("", b, fb)
	var out []string
	for k, va := range fa {
		if vb, ok := fb[k]; !ok {
			out = append(out, fmt.Sprintf("%s: %s -> (gone)", k, va))
		} else if va != vb {
			out = append(out, fmt.Sprintf("%s: %s -> %s", k, va, vb))
		}
	}
	for k, vb := range fb {
		if _, ok := fa[k]; !ok {
			out = append(out, fmt.Sprintf("%s: (absent) -> %s", k, vb))
		}
	}
	sort.Strings(out)
	return out
}

// TestSwarmSelfUpdate upgrades a server from v0.2.0 to v0.2.1 while a real swarm runs
// the v0.2.0 agent as a global service (D-24, RESEARCH Pitfall 19): the server sends one
// update, through a manager, the agent rolls its own service, and every node's agent
// comes back as v0.2.1.
//
// The stored service spec after the update is the spec before it in every field but what
// the update is meant to write, which is the guarantee that the agent's raw-JSON patch drops
// and invents nothing. The install command sets the rollback itself, so for its service
// that is the image alone. A service made with no update configuration, as an older one
// made by hand is, also gets the failure action and a parallelism of 1, without which
// swarm would replace every agent at once (D-42); the engine then prints the zero failure
// ratio and the default order of any update configuration it stores.
func TestSwarmSelfUpdate(t *testing.T) {
	t.Run("installed by the command", func(t *testing.T) {
		swarmSelfUpdate(t, 3, 1, (*swarmFix).install, nil)
	})
	t.Run("made without an update configuration", func(t *testing.T) {
		swarmSelfUpdate(t, 1, 1, (*swarmFix).installWithoutUpdateConfig, []string{
			`.UpdateConfig.FailureAction: (absent) -> "rollback"`,
			`.UpdateConfig.MaxFailureRatio: (absent) -> 0`,
			`.UpdateConfig.Order: (absent) -> "stop-first"`,
			`.UpdateConfig.Parallelism: (absent) -> 1`,
		})
	})
}

// installWithoutUpdateConfig runs the generated swarm command without its update flags,
// which leaves the service with no UpdateConfig at all.
func (f *swarmFix) installWithoutUpdateConfig(t *testing.T) {
	t.Helper()
	const flags = " --update-parallelism 1 --update-delay 10s --update-failure-action rollback"
	cmd := f.env.Install.Swarm.Command
	if !strings.Contains(cmd, flags) {
		t.Fatalf("the generated swarm command has no %q to leave out", flags)
	}
	sh(t, f.sw.Managers[0], strings.Replace(cmd, flags, "", 1))
	if _, ok := storedSpec(t, f.sw.Managers[0], agentName)["UpdateConfig"]; ok {
		t.Fatal("a service made without update flags has an UpdateConfig, so this case would prove nothing")
	}
}

// swarmSelfUpdate installs the old agent on a fresh swarm, upgrades the server and
// compares the service spec before and after: wantDiff is everything but the image that
// may differ.
func swarmSelfUpdate(t *testing.T, managers, workers int, install func(*swarmFix, *testing.T), wantDiff []string) {
	sw := dockertest.StartSwarm(t, "", managers, workers)
	nodes := managers + workers
	loadReleases(t, sw.Nodes()...)
	dumpOnFailure(t, sw.Nodes()...)
	srv := servertest.Start(t, servertest.Options{Host: sw.Gateway, Version: oldRelease})
	f := &swarmFix{sw: sw, srv: srv, env: srv.CreateAgentEnvironment("")}
	mgr := sw.Managers[0]

	if want := agents.AgentImage(oldRelease); f.env.Install.Image != want {
		t.Fatalf("install image = %q, want %q", f.env.Install.Image, want)
	}
	install(f, t)
	f.waitSwarmOnline(t, nodes)
	before := storedSpec(t, mgr, agentName)
	imageBefore := takeImage(t, before)
	if !strings.HasPrefix(imageBefore, agents.AgentImage(oldRelease)) {
		t.Fatalf("the service runs %q, want %s", imageBefore, agents.AgentImage(oldRelease))
	}
	var idsBefore []string
	for _, a := range srv.Agents(f.env.ID) {
		if a.AgentVersion != oldRelease {
			t.Fatalf("agent %s runs %s before the upgrade, want %s", a.Node, a.AgentVersion, oldRelease)
		}
		idsBefore = append(idsBefore, a.ID)
	}
	slices.Sort(idsBefore)

	// The server is upgraded. Nobody asks for an update.
	srv.Restart(newRelease)
	srv.WaitFor("every agent to report "+newRelease, 3*time.Minute, func() (bool, string) {
		rows := srv.Agents(f.env.ID)
		if len(rows) != nodes {
			return false, summariseAgents(rows)
		}
		// The updater clears an agent's update state only after the agent opens its control stream, a moment after it
		// shows as connected, so idle is part of what is waited for.
		for _, a := range rows {
			if !a.Connected || a.AgentVersion != newRelease || a.UpdateState.State != "idle" {
				return false, fmt.Sprintf("%s; %s update state %+v", summariseAgents(rows), a.Node, a.UpdateState)
			}
		}
		return true, ""
	})
	f.waitSwarmOnline(t, nodes)

	after := storedSpec(t, mgr, agentName)
	imageAfter := takeImage(t, after)
	if !strings.HasPrefix(imageAfter, agents.AgentImage(newRelease)) {
		t.Errorf("after the update the service runs %q, want %s", imageAfter, agents.AgentImage(newRelease))
	}
	if diff := specDiff(before, after); !slices.Equal(diff, wantDiff) {
		t.Errorf("besides the image the service spec changed in (Pitfall 19):\n%s\nwant:\n%s",
			strings.Join(diff, "\n"), strings.Join(wantDiff, "\n"))
	}

	var idsAfter []string
	for _, a := range srv.Agents(f.env.ID) {
		idsAfter = append(idsAfter, a.ID)
	}
	slices.Sort(idsAfter)
	if !slices.Equal(idsBefore, idsAfter) {
		t.Errorf("agent IDs before %v, after %v: the update enrolled someone anew", idsBefore, idsAfter)
	}

	// One message rolled the whole service, and it is recorded once, under the updater.
	updated := srv.AuditRows("agent.updated")
	if len(updated) != 1 || updated[0].ActorID != "system:agent-update" || updated[0].Details["image"] != agents.AgentImage(newRelease) || updated[0].Details["mode"] != "auto" {
		t.Errorf("agent.updated rows = %+v, want exactly one by system:agent-update", updated)
	}
	if failed := srv.AuditRows("agent.update_failed"); len(failed) != 0 {
		t.Errorf("agent.update_failed rows = %+v, want none", failed)
	}
}
