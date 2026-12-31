// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"cmp"
	"context"
	"errors"
	"slices"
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
	// Standalone reports whether the environment is a standalone host, whose proxy is a Compose project and not a service.
	Standalone(ctx context.Context, envID string) (bool, error)
	// LoopState is what the loop of the service of kind says: LoopOff and a pause as they stand now, and else what its last
	// pass ran into, when that pass ended at since or later.
	LoopState(ctx context.Context, envID string, kind Kind, since time.Time) (LoopState, error)
	// Deploying reports whether TierPlan is bringing up the proxy of a standalone host now, the pull of its image
	// included, and when it last ended doing so, zero when it has not since it started.
	Deploying(envID string) (now bool, ended time.Time)
	// VIPVerdict says who holds the environment's virtual IP and whether another node could, and whether every node that
	// could has been heard since since.
	VIPVerdict(ctx context.Context, envID string, since time.Time) (VIPState, error)
	// StandaloneImage is the image of the proxy container of a standalone host: a reference that names exactly it, with
	// its digest, "" for both when there is no container.
	StandaloneImage(ctx context.Context, envID, nodeID string) (reference, digest string, err error)
	// RollBackStandalone brings the proxy project of a standalone host up on previous again, and answers one of the four
	// words. It may be asked any number of times. An error says that nothing was sent (ErrNotSent).
	RollBackStandalone(ctx context.Context, envID, nodeID, previous string) (Rollback, error)
}

// AgentPort is what the coordinator asks of the agent updater, which does the updating (D-02).
type AgentPort interface {
	// Swarm says that the environment's agents are those of a swarm, which are one part; else each host is its own.
	Swarm(ctx context.Context, envID string) (bool, error)
	// AgentFacts is what is known of the environment's agents. ErrRemoved says that the environment is gone.
	AgentFacts(ctx context.Context, envID string) (AgentFacts, error)
	// Outside is why TierPlan cannot bring an agent of version to the version target: ReasonVersionWindow,
	// ReasonTooOld, or "" when it can.
	Outside(target, version string) Reason
	// Sweep has the updater send what the gate lets it send in the environment. What it does not send stays unclaimed.
	Sweep(envID string)
	// PutBack sends the agents of a swarm, or of the standalone host nodeID, the frozen update message with image, on
	// which they ran version. nil says that it was sent or may have been. An error says that nothing was sent
	// (ErrNotSent), and is ErrRefused too when trying again cannot help.
	PutBack(ctx context.Context, envID, nodeID, image, version string) error
}

// ErrRemoved says that the environment a part belongs to is not there any more.
var ErrRemoved = errors.New("rollout: the environment is gone")

// Where the updater's update of an agent stands, and its own words for one that did not finish. Beside those a failed one
// has the code the agent sent.
const (
	AgentIdle     = "idle"
	AgentUpdating = "updating"
	AgentFailed   = "failed"

	AgentNoAnswer     = "no_answer"
	AgentNoNewVersion = "no_new_version"
	// AgentRolledBack says that a standalone host's helper put its agent back.
	AgentRolledBack = "rolled_back"
)

// LoopState is what the ensure loop says of why the service of a part has not been written.
type LoopState string

// What the loop can say.
const (
	LoopQuiet       LoopState = ""             // nothing that stands in the way
	LoopOff         LoopState = "off"          // ingress, or the virtual IP, is switched off or gone
	LoopUnreachable LoopState = "unreachable"  // the engine does not answer
	LoopNotAllowed  LoopState = "not_allowed"  // the host is read-only or forbids what the service needs
	LoopWriteFailed LoopState = "write_failed" // a write did not succeed
	LoopBusy        LoopState = "busy"         // another operation holds the environment, or it is paused
)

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

// UpdateStateOf is the state for the swarm's word about a service's last update or rollback, "" for a service without one.
func UpdateStateOf(swarmState string) UpdateState {
	switch swarmState {
	case "":
		return UpdateNone
	case "updating":
		return UpdateUpdating
	case "paused", "rollback_paused":
		return UpdatePaused
	case "completed":
		return UpdateCompleted
	case "rollback_started":
		return UpdateRollingBack
	case "rollback_completed":
		return UpdateRolledBack
	}
	return UpdateUnknown
}

// BorneOut is the update's state as far as the tasks bear it out. The swarm drops the status when a service is written,
// but that of a roll that was under way can still show after it. A completed or a rolled-back update with a task that
// should run on another image, and a paused one with no task of the image at all, are of an earlier write, and are told as
// none, so that neither counts for this one (D-18).
func BorneOut(u UpdateState, image string, tasks []TaskFact) UpdateState {
	switch u {
	case UpdateCompleted, UpdateRolledBack:
		if slices.ContainsFunc(tasks, func(t TaskFact) bool { return t.WantedRunning && !SameImage(t.Image, image) }) {
			return UpdateNone
		}
	case UpdatePaused:
		if !slices.ContainsFunc(tasks, func(t TaskFact) bool { return SameImage(t.Image, image) }) {
			return UpdateNone
		}
	}
	return u
}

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

// TaskStateOf is the word for a task, from the swarm's word for its state and, for one that ended, the engine's text,
// which is read here and goes no further. "" is a task that the swarm took away, which says nothing.
func TaskStateOf(swarmState, engineText string) TaskState {
	switch swarmState {
	case "running":
		return TaskRunning
	case "rejected":
		if slices.ContainsFunc(fetchTexts, func(t string) bool { return strings.Contains(engineText, t) }) {
			return TaskPullFailed
		}
		return TaskExited
	case "failed":
		if strings.Contains(engineText, "unhealthy container") {
			return TaskNeverHealthy
		}
		return TaskExited
	case "complete":
		// A service here never ends by itself: the engine stopped it for its health and it exited well, with no error.
		return TaskNeverHealthy
	case "shutdown", "remove", "orphaned":
		return ""
	}
	return TaskStarting
}

// fetchTexts are what an engine says of an image that it could not fetch: the first of the classic image store, the others
// of the containerd one.
var fetchTexts = []string{
	"No such image", "failed to resolve reference", "failed to pull", "failed to copy", "no match for platform",
	"no matching manifest",
}

// SwarmTask is the fact of one task of a service, from the swarm's words for its state and the state it wants, the
// engine's text, and whether it has a container. NodeTasks chooses among them.
func SwarmTask(nodeID, image, swarmState, desiredState, engineText string, hasContainer bool) TaskFact {
	return TaskFact{
		NodeID: nodeID, Image: image, State: TaskStateOf(swarmState, engineText),
		// A task that waits for the delay of its restart is desired ready, and is meant to run.
		WantedRunning: desiredState == "running" || desiredState == "ready",
		Started:       swarmState == "running" || swarmState == "complete" || (swarmState == "failed" && hasContainer),
	}
}

// NodeTasks are, for each node and image, the newest task that should run, or else the newest that failed, from every task
// of a service with the newest first. A task that should run and does not yet carries the word of the newest that failed
// before it, since the swarm makes the next one while the reason is in the last. A node and image with neither is left out.
func NodeTasks(tasks []TaskFact) []TaskFact {
	type key struct{ node, image string }
	type found struct {
		wanted, failed *TaskFact
		started        bool
	}
	var order []key
	by := map[key]*found{}
	for i := range tasks {
		t := &tasks[i]
		k := key{t.NodeID, t.Image}
		f, ok := by[k]
		if !ok {
			f = &found{}
			by[k] = f
			order = append(order, k)
		}
		f.started = f.started || t.Started
		if t.WantedRunning && f.wanted == nil {
			f.wanted = t
		}
		failed := t.State == TaskPullFailed || t.State == TaskExited || t.State == TaskNeverHealthy
		if failed && f.failed == nil {
			f.failed = t
		}
	}
	var out []TaskFact
	for _, k := range order {
		f := by[k]
		var t TaskFact
		switch {
		case f.wanted != nil:
			t = *f.wanted
			t.State = cmp.Or(t.State, TaskStarting)
			if t.State != TaskRunning && f.failed != nil {
				t.State = f.failed.State
			}
		case f.failed != nil:
			t = *f.failed
		default:
			continue
		}
		t.Running, t.Started = t.State == TaskRunning, f.started
		out = append(out, t)
	}
	return out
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

// VIPState is what can be said of a virtual IP now, from its helpers' own lines. What cannot be known is left empty or
// false, and never told as good.
type VIPState struct {
	// Known says that the helpers' logs have been read far enough for the rest to mean something.
	Known bool
	// Holder is the swarm node ID of the one node that holds the address, empty when none or more than one says it does.
	Holder string
	// HolderSettled says that the holder has been the only claimant long enough, and was read lately.
	HolderSettled bool
	// Standby is the swarm node ID of another node that could take the address now, empty when there is none.
	Standby string
	// Possible is how many nodes could hold the address: with one there is no standby to wait for.
	Possible int
	// Heard says that every possible node has been read since the time that was asked about.
	Heard bool
}

// AgentFacts is what is known of the agents of one environment.
type AgentFacts struct {
	// Swarm says that the agents are one service of a swarm.
	Swarm bool
	// AutoUpdateOff says that an admin switched automatic agent updates off for the environment (D-46).
	AutoUpdateOff bool
	// Agents are those on record as active, oldest first.
	Agents []AgentFact
	// ServiceKnown says that the swarm's agent service was read. It stays false on standalone hosts, without a connected
	// manager, when the read fails and when not exactly one service is the agents'.
	ServiceKnown bool
	// Service is the swarm's agent service. Digest is the one the spec names, else that of the image a running task has,
	// and empty when neither can be had. Nodes are the nodes of the agents on record, and those that are away without one.
	Service ServiceFacts
}

// AgentFact is one agent.
type AgentFact struct {
	// ID is the agent's and Name the host name it enrolled with. SwarmNodeID is empty on a standalone host.
	ID, Name, SwarmNodeID string
	Connected             bool
	// Version is what the agent said it runs, now or when it was last connected.
	Version string
	// SelfUpdate and ScannerDigest are what a connected agent says, and false and empty while it is not connected:
	// whether its host lets it update itself, and the digest of the scanner image it is pinned to, if it names one.
	SelfUpdate    bool
	ScannerDigest string
	// Update is where the updater's last update of the agent stands, AgentIdle, AgentUpdating or AgentFailed, and
	// UpdateReason why it failed.
	Update, UpdateReason string
	// Image is the image of the agent's container on a standalone host, as written, and Digest the digest of it. Both are
	// empty for a swarm, whose service says it, and while the host cannot be read.
	Image, Digest string
}

// PinnedImage is the reference that names exactly the image: image as written, with digest added when it names none. It
// is what a row records as the image something had, so that the way back gets that image and no other (D-28).
func PinnedImage(image, digest string) string {
	if digest == "" || strings.Contains(image, "@") {
		return image
	}
	return image + "@" + digest
}

// FleetPort is what the planner asks of the install beside the ports of the drivers.
type FleetPort interface {
	// Environments are the environments of the install.
	Environments(ctx context.Context) ([]FleetEnvironment, error)
	// ReadOnly says that the host which a write of the environment's services goes to refuses every write. It is false
	// while no such host can be reached.
	ReadOnly(ctx context.Context, envID string) (bool, error)
	// Images are the images that a server of version installs.
	Images(version string) Images
}

// FleetEnvironment is one environment as the planner is told of it.
type FleetEnvironment struct {
	ID, Name string
	// Agents says that the environment is one of agents: the local socket has none.
	Agents bool
	// ServesTierPlan says that TierPlan's own route runs through the environment.
	ServesTierPlan bool
}

// Images are the references of the images of one version, as rows hold them.
type Images struct {
	Proxy, Keepalived, Agent string
}
