// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"context"
	"errors"
	"strings"
	"time"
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

// ServiceFacts is what is known of a proxy or keepalived service of one environment. For the proxy of a standalone host it
// says the same of the host's container.
type ServiceFacts struct {
	// ID and Name are the service's, empty when there is none. On a standalone host they are the proxy container's.
	ID, Name string
	// Version is the swarm's version index of the service, 0 on a standalone host, which has none.
	Version uint64
	// Image is the image the service names, as written, and Digest the digest of it, empty when none is named.
	Image, Digest string
	Update        UpdateState
	// Tasks are, for each node and image, the newest task that should run, or else the newest that failed. The tasks of a
	// node that is away are not among them.
	Tasks []TaskFact
	Nodes []NodeFact
}

// The classes of a read that failed. The words of the engine are not passed on.
var (
	ErrUnreachable = errors.New("rollout: the engine does not answer")
	ErrNotAllowed  = errors.New("rollout: the manager refuses")
)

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

// TaskState is the word for where a task stands. Which reason each leads to is decided by failedReason alone.
type TaskState string

// The words for a task.
const (
	TaskPullFailed   TaskState = "pull_failed"   // the image could not be fetched
	TaskExited       TaskState = "exited"        // it ended before it was ever healthy
	TaskNeverHealthy TaskState = "never_healthy" // it ran and its health check never passed
	TaskStarting     TaskState = "starting"      // still on its way
	TaskRunning      TaskState = "running"
)

// TaskFact is one task of a service.
type TaskFact struct {
	// NodeID is the swarm's node ID, and the agent's ID on a standalone host.
	NodeID string
	// Image is the image of the task's own spec, which stays when the service's moves on.
	Image string
	State TaskState
	// WantedRunning says that the swarm wants the task to run, and Running that it does.
	WantedRunning, Running bool
	// Started says that a task of this image got as far as a running process on the node.
	Started bool
}

// NodeFact is one node that serves a part of the service, as TierPlan itself sees it over its own connection.
type NodeFact struct {
	// ID names the node to TierPlan, empty for a node without an enrolled proxy. SwarmNodeID names it as a row does: by the
	// swarm's node ID, or by the agent's ID on a standalone host.
	ID, SwarmNodeID, Name string
	// Connected says that the node has a live session now.
	Connected bool
	// Version is what the node last said it runs.
	Version string
	// Ready says that it is connected, healthy and on the current configuration.
	Ready bool
	// LastSeen is when the node was last heard from, the zero time when it never was.
	LastSeen time.Time
	// Away says that the swarm has the node down, drained or paused: it is not counted.
	Away bool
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
