// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"context"
	"log/slog"
	"time"
)

// The list of what an update covers is made from fresh facts before anything starts, so that a person sees before the
// click what will follow (D-08), and made again when a stage opens (D-10, D-29): see openStage. Both go by the rules here.
// Making the list only reads.

const (
	// planAtOnce is how many environments are asked at once.
	planAtOnce = 8
	// planReadLimit is how long the hosts of one environment may take to answer, together. One that does not is skipped as
	// unreachable, and the others are not kept waiting.
	planReadLimit = 10 * time.Second
)

// Planner makes the list.
type Planner struct {
	Fleet   FleetPort
	Ingress IngressPort
	Agents  AgentPort
	// Clock times the limit of an environment's hosts; nil is the time as it is.
	Clock Clock
	Log   *slog.Logger
}

// Plan is what an update from one version to another covers beside the server.
type Plan struct {
	From, To string
	// Environments are those in which something will be updated, in the order of the proxies' work: by name, the one that
	// carries TierPlan's own route last. The agents are worked on by name alone, which is the order of their rows.
	Environments []PlanEnvironment
	// Skipped are what will be left out, and Manual what needs a command by hand. Neither is a failure.
	Skipped, Manual []PlanEntry
	// Rows are what Store.Begin writes, in the order of the work.
	Rows []Row
}

// PlanEnvironment is what will be updated in one environment: how many nodes get a new proxy and a new agent, and
// whether the virtual IP is updated.
type PlanEnvironment struct {
	ID, Name       string
	ServesTierPlan bool
	ProxyNodes     int
	VIP            bool
	// VIPSingleNode says that only one node can hold the virtual IP, so the address is away while it is updated (D-19).
	VIPSingleNode bool
	AgentNodes    int
}

// PlanEntry is what will not be updated, and why.
type PlanEntry struct {
	EnvID, Environment string
	// Swarm says that the environment is a swarm, which is what the command for an agent goes by.
	Swarm bool
	// NodeID and Node are empty where the reason is the whole environment's. Kind is that of the first row it stands for.
	NodeID, Node string
	Kind         Kind
	Reason       Reason
}

// Plan makes the list of an update from the version from to the version to.
func (p *Planner) Plan(_ context.Context, from, to string) (Plan, error) {
	return Plan{From: from, To: to}, nil
}
