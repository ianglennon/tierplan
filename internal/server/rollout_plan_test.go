// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/ingress"
	"github.com/ianglennon/tierplan/internal/ingress/ingressstore"
	"github.com/ianglennon/tierplan/internal/ingressdeploy"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/internal/stacks"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The adapters on a built server: a local environment whose proxy runs and carries TierPlan's own route, and an
// environment of agents that are on record and not connected. Making the list writes nothing to the engine.
func TestPlanOfThisServer(t *testing.T) {
	setServerVersion(t, "v0.5.0")
	labels := ingress.ObjectLabels()
	labels[stacks.LabelComposeProject] = ingress.ProjectName
	labels[stacks.LabelComposeService] = ingress.ProxyComposeService
	labels[stacks.LabelStackImage] = ingressdeploy.IngressImage("v0.5.0")
	fake := dockertest.NewFake(t, dockertest.FakeConfig{
		Hostname: "node-1", Version: "29.1.0",
		Containers: []dockertest.FakeContainer{{
			ID: "c-proxy", Names: []string{"/tierplan-ingress-proxy-1"}, Image: ingressdeploy.IngressImage("v0.5.0"),
			State: "running", Labels: labels,
		}},
	})
	srv := buildOn(t, dataDir(t), fake)
	ctx := testsupport.Context(t)
	local, err := srv.Environments().AddLocal(ctx, audit.SystemCLI, "Local", false, "", "")
	check(t, err)
	env, err := srv.agents.CreateEnvironment(ctx, audit.SystemCLI, "Production", "", "")
	check(t, err)
	for id, version := range map[string]string{"a1": "0.5.0", "a2": "0.3.0"} {
		_, err = srv.Store().Write.Exec(`INSERT INTO agents (id, env_id, name, role, engine_id, public_key, cert_serial,
			cert_fingerprint, cert_not_after, agent_version, status, created_at)
			VALUES (?, ?, ?, 'standalone', ?, x'00', ?, ?, 1, ?, 'active', 1)`,
			id, env.EnvID, "host-"+id, "ENG:"+id, id, id, version)
		check(t, err)
	}
	ing := ingressstore.New(ingressstore.Deps{St: srv.Store(), Vault: srv.vault, Notifier: ingress.NewNotifier()})
	_, err = ing.SetEnabled(ctx, local.ID, true, "test", nil)
	check(t, err)
	domain, err := ing.CreateDomain(ctx, ingressstore.CreateDomainInput{
		EnvID: local.ID, Suffix: "apps.example.org", Issuer: ingress.IssuerStaging, Actor: "test",
	}, nil)
	check(t, err)
	check(t, ing.SetSystemClaim(ctx, ingressstore.SystemClaimInput{
		EnvID: local.ID, Hostname: "tierplan.apps.example.org", DomainID: domain.ID, Service: "tierplan", Port: 8443,
		Actor: "test",
	}, nil))
	writes := len(fake.Writes())

	var plan rollout.Plan
	// testsupport: external, the server's monitor probes the engine on its own goroutine and signals nothing here
	testsupport.WaitFor(t, "the proxy to be read", func() bool {
		plan, err = srv.rolloutPlanner.Plan(ctx, "v0.5.0", "v0.5.1")
		check(t, err)
		return len(plan.Environments) == 1
	})

	if got := plan.Environments[0]; got != (rollout.PlanEnvironment{ID: local.ID, Name: "Local", ServesTierPlan: true, ProxyNodes: 1}) {
		t.Errorf("the environment is %+v", got)
	}
	text := func(entries []rollout.PlanEntry) []string {
		var out []string
		for _, e := range entries {
			out = append(out, fmt.Sprintf("%s %s %s %s", e.Environment, e.NodeID, e.Node, e.Reason))
		}
		return out
	}
	if got, want := text(plan.Skipped), []string{"Production a1 host-a1 offline"}; !slices.Equal(got, want) {
		t.Errorf("skipped %q, want %q", got, want)
	}
	if got, want := text(plan.Manual), []string{"Production a2 host-a2 version_window"}; !slices.Equal(got, want) {
		t.Errorf("manual %q, want %q", got, want)
	}
	var rows []string
	for _, r := range plan.Rows {
		rows = append(rows, strings.Join(strings.Fields(fmt.Sprintf("%s %s %s %s %s", r.EnvName, r.Kind, r.NodeID, r.State, r.ToImage)), " "))
	}
	want := []string{
		"Local proxy " + local.ID + " queued " + ingressdeploy.IngressImage("v0.5.1"),
		"Production agent a1 skipped ghcr.io/ianglennon/tierplan-agent:0.5.1",
		"Production agent a2 manual ghcr.io/ianglennon/tierplan-agent:0.5.1",
	}
	if !slices.Equal(rows, want) {
		t.Errorf("rows:\n got %q\nwant %q", rows, want)
	}
	if got := fake.Writes()[writes:]; len(got) != 0 {
		t.Errorf("making the list wrote %v", got)
	}
}
