// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/agents"
	"github.com/ianglennon/tierplan/internal/buildinfo"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/rollout"
)

// What an update of TierPlan would cover beside the server, told before the click (Phase 54, D-08, D-10). Unlike the
// progress of one, it asks the hosts, so it is one of the reads that a held server refuses (internal/httpx/hold.go).

// SelfUpdatePlanEnvironmentBody is what will be updated in one environment.
type SelfUpdatePlanEnvironmentBody struct {
	ID             string `json:"id" doc:"The environment's ID"`
	Name           string `json:"name" doc:"The environment's name"`
	ServesTierPlan bool   `json:"servesTierplan" doc:"True when the environment serves TierPlan itself, whose proxies are updated last"`
	ProxyNodes     int    `json:"proxyNodes" doc:"On how many nodes the ingress proxy will be updated"`
	VIP            bool   `json:"vip" doc:"True when the virtual IP will be updated"`
	VIPSingleNode  bool   `json:"vipSingleNode" doc:"True when only one node can hold the virtual IP, so that the address is away while it is updated"`
	AgentNodes     int    `json:"agentNodes" doc:"On how many nodes the agent will be updated"`
}

// SelfUpdatePlanSkippedBody is what will be left out, and why.
type SelfUpdatePlanSkippedBody struct {
	Environment string `json:"environment" doc:"The environment's name"`
	Node        string `json:"node,omitempty" doc:"The node's or host's name; left out when the reason is the whole environment's"`
	Reason      string `json:"reason" doc:"offline, unreachable or auto_off. A reader must accept words it does not know"`
}

// SelfUpdatePlanManualBody is what needs a command by hand, and why.
type SelfUpdatePlanManualBody struct {
	Environment string `json:"environment" doc:"The environment's name"`
	Node        string `json:"node" doc:"The node's or host's name; empty when the reason is the whole environment's"`
	Reason      string `json:"reason" doc:"version_window, too_old, self_update_off or not_allowed. A reader must accept words it does not know"`
	Command     string `json:"command,omitempty" doc:"A command for a POSIX shell, already quoted, that brings the agent to the release on offer by hand: run it once TierPlan itself is updated. Left out where no command can be built"`
}

// SelfUpdatePlanBody is what an update would cover, as things stand.
type SelfUpdatePlanBody struct {
	Environments []SelfUpdatePlanEnvironmentBody `json:"environments" nullable:"false" doc:"The environments in which something will be updated, in the order of the proxies' work: by name, the one that serves TierPlan last"`
	Skipped      []SelfUpdatePlanSkippedBody     `json:"skipped" nullable:"false" doc:"What will be left out; it is no failure"`
	Manual       []SelfUpdatePlanManualBody      `json:"manual" nullable:"false" doc:"What needs a command by hand; it is no failure"`
}

// SelfUpdatePlanOutput wraps SelfUpdatePlanBody for huma.
type SelfUpdatePlanOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         SelfUpdatePlanBody
}

func registerSelfUpdateRolloutPlan(r *httpx.Router, d SettingsDeps) {
	httpx.Register(r, huma.Operation{
		OperationID: "getSelfUpdateRolloutPlan",
		Method:      http.MethodGet,
		Path:        "/api/settings/self-update/rollout/plan",
		Summary:     "Get what an update of TierPlan would cover",
		Description: "What an update to the release on offer would do beside the server: in which environments the ingress proxy, the virtual IP and the agents will be updated, what will be skipped and what needs a command by hand, each with its reason. " +
			"The hosts are asked at each request, for at most 30 seconds together; one that does not answer is skipped as unreachable. Nothing is changed on any of them, and the update looks again before each step. " +
			"The lists are empty without a release on offer and when there is nothing to update beside the server. " +
			"409 " + problemSelfUpdateUnavailable + " when the server cannot list it. 503 updating while changes are held for an update. " +
			"Needs self_update.manage, an instance admin; no API token holds it.",
		Tags: []string{"settings"},
	}, rbac.Requirement{Perm: rbac.PermSelfUpdateManage, Scope: rbac.ScopeGlobal}, func(ctx context.Context, _ *struct{}) (*SelfUpdatePlanOutput, error) {
		if d.RolloutPlanner == nil {
			return nil, httpx.Problem(http.StatusConflict, problemSelfUpdateUnavailable, "This server cannot list what an update covers.")
		}
		body, err := selfUpdatePlan(ctx, d)
		if err != nil {
			d.Log.Error("settings request failed", "step", "list what an update covers", "error", err)
			return nil, huma.Error500InternalServerError("internal error")
		}
		return &SelfUpdatePlanOutput{CacheControl: "no-store", Body: body}, nil
	})
}

// selfUpdatePlan is the planner's list of an update from the running version to the release on offer.
func selfUpdatePlan(ctx context.Context, d SettingsDeps) (SelfUpdatePlanBody, error) {
	b := SelfUpdatePlanBody{
		Environments: []SelfUpdatePlanEnvironmentBody{}, Skipped: []SelfUpdatePlanSkippedBody{}, Manual: []SelfUpdatePlanManualBody{},
	}
	if d.Releases == nil {
		return b, nil
	}
	target, err := d.Releases.Target(ctx)
	if err != nil || target.Version == "" {
		return b, err
	}
	plan, err := d.RolloutPlanner.Plan(ctx, buildinfo.Get().Version, target.Version)
	if err != nil {
		return b, err
	}
	for _, e := range plan.Environments {
		b.Environments = append(b.Environments, SelfUpdatePlanEnvironmentBody{
			ID: e.ID, Name: e.Name, ServesTierPlan: e.ServesTierPlan, ProxyNodes: e.ProxyNodes,
			VIP: e.VIP, VIPSingleNode: e.VIPSingleNode, AgentNodes: e.AgentNodes,
		})
	}
	for _, e := range plan.Skipped {
		b.Skipped = append(b.Skipped, SelfUpdatePlanSkippedBody{Environment: e.Environment, Node: e.Node, Reason: string(e.Reason)})
	}
	for _, e := range plan.Manual {
		entry := SelfUpdatePlanManualBody{Environment: e.Environment, Node: e.Node, Reason: string(e.Reason)}
		// Only an agent has a command. It is the one that the progress of the update gives for the same host, to the
		// release on offer: an agent of the running version that may not update itself has nothing else to be moved to.
		if e.Kind == rollout.KindAgent {
			envType := agents.EnvTypeStandalone
			if e.Swarm {
				envType = agents.EnvTypeSwarm
			}
			entry.Command = manualAgentCommand(d, envType, target.Version)
		}
		b.Manual = append(b.Manual, entry)
	}
	return b, nil
}
