// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"context"
	"strings"
)

// The coordinator asks engines, agents and loops nothing itself. What it wants of them is a port that others implement, and
// what they answer is a plain value without a type of an engine and without a text of one (D-33).

// IngressPort is what the coordinator asks of the ingress deployer.
type IngressPort interface {
	// Facts reads the service of kind, a proxy or keepalived, in the environment.
	Facts(ctx context.Context, envID string, kind Kind) (ServiceFacts, error)
	// Wake asks the environment's loop for a pass soon. It never blocks.
	Wake(envID string)
}

// ServiceFacts is what is known of a proxy or keepalived service of one environment.
type ServiceFacts struct {
	// Name is the service's name, empty when there is none.
	Name string
	// Version is the swarm's version index of the service.
	Version uint64
	// Image is the image the service names, as written.
	Image  string
	Update UpdateState
	Tasks  []TaskFact
	Nodes  []NodeFact
}

// UpdateState is where the swarm's update of a service stands.
type UpdateState string

// The update states. A swarm can show none, or still the one before, right after a write, so the tasks say what runs.
const (
	UpdateNone        UpdateState = "none"
	UpdateUpdating    UpdateState = "updating"
	UpdatePaused      UpdateState = "paused"
	UpdateCompleted   UpdateState = "completed"
	UpdateRollingBack UpdateState = "rolling_back"
	UpdateRolledBack  UpdateState = "rolled_back"
	UpdateUnknown     UpdateState = "unknown"
)

// TaskFact is one task of a service.
type TaskFact struct {
	// NodeID is the swarm's node ID.
	NodeID string
	// Image is the image of the task's own spec, which stays when the service's moves on.
	Image string
	// WantedRunning says that the swarm wants the task to run, and Running that it does.
	WantedRunning, Running bool
}

// NodeFact is one node that serves a part of the service, as TierPlan itself sees it over its own connection.
type NodeFact struct {
	// ID names the node to TierPlan, and SwarmNodeID to the swarm.
	ID, SwarmNodeID, Name string
	// Connected says that the node has a live session now.
	Connected bool
	// Version is what the node last said it runs.
	Version string
	// Ready says that it is connected, healthy and on the current configuration.
	Ready bool
}

// SameImage reports whether the image an engine holds is the wanted one. A digest an engine or a person added to the
// reference that is wanted does not make it another image.
func SameImage(have, want string) bool {
	if have == want {
		return true
	}
	ref, _, pinned := strings.Cut(have, "@")
	return pinned && ref == want
}
