// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/engine"
	"github.com/ianglennon/tierplan/internal/stacks"
)

// Shape is how TierPlan was installed (D-02).
type Shape string

// The shapes. Unmanaged means that TierPlan is known not to be a container this engine can update, and Unreadable
// that the shape could not be read, which says nothing about how it was installed (D-03).
const (
	SwarmStack   Shape = "swarm_stack"
	SwarmService Shape = "swarm_service"
	Compose      Shape = "compose"
	DockerRun    Shape = "docker_run"
	Unmanaged    Shape = "unmanaged"
	Unreadable   Shape = "unreadable"
)

// Reason says why a shape is Unmanaged or Unreadable. Every other shape has none.
type Reason string

// The reasons, a closed list (D-03). The first three go with Unmanaged and the others with Unreadable.
const (
	NotInContainer    Reason = "not_in_container"
	NoSocket          Reason = "no_socket"
	ContainerUnknown  Reason = "container_unknown"
	EngineUnreachable Reason = "engine_unreachable"
	SocketRefused     Reason = "socket_refused"
	ReadFailed        Reason = "read_failed"
)

// Node is the swarm node TierPlan runs on.
type Node struct {
	// Name is the node's host name and Role one of RoleManager, RoleWorker and RoleUnknown.
	Name, Role string
}

// The roles of a Node. The role is unknown when the node is not an active member of its swarm: a locked manager controls
// nothing, and would otherwise read as a worker.
const (
	RoleManager = "manager"
	RoleWorker  = "worker"
	RoleUnknown = "unknown"
)

// Install is what is known of TierPlan's own install. It has no exported field for the value of an environment
// variable, and gets none (D-12). A field that does not apply to the shape is empty.
type Install struct {
	Shape Shape
	// Reason is set for Unmanaged and Unreadable only.
	Reason Reason
	// SocketPath is the Docker socket the server is configured to read through.
	SocketPath string
	// Stack is the swarm stack, Project the compose project and Service the service of either. A swarm service has its
	// full name, the stack's name included, as docker service ls shows it.
	Stack, Project, Service string
	// Container is the name of the server's container, without the leading slash.
	Container string
	// Node is the swarm node, nil outside a swarm and when it could not be read.
	Node *Node
	// ProjectDir is the directory a compose project was started from.
	ProjectDir string
	// Image is the image reference the container was started from, as it was asked for (D-30). A swarm service that
	// was given a tag adds the digest it resolved it to by itself, so it is not always what a person typed.
	Image string

	// serviceID is the ID of the swarm service, to read it by.
	serviceID string
	// configFiles is what compose says it read the project from: paths on the host it was started on, comma-separated.
	configFiles string
	// doc is the container's inspect document, for what else is read from it. It holds the values of the environment
	// variables, so it is not exported, and nothing prints or logs it.
	doc *container.InspectResponse
}

// String is the shape and, when there is one, the reason. It keeps a caller that prints an Install from printing the
// inspect document it carries.
func (in Install) String() string {
	if in.Reason == "" {
		return string(in.Shape)
	}
	return string(in.Shape) + " (" + string(in.Reason) + ")"
}

// LogValue is String for a log: the shape and the reason, and nothing else.
func (in Install) LogValue() slog.Value {
	return slog.GroupValue(slog.String("shape", string(in.Shape)), slog.String("reason", string(in.Reason)))
}

// The labels swarm and compose put on their containers that name the install. The stack's is stacks.LabelSwarmNamespace.
const (
	labelSwarmServiceName     = "com.docker.swarm.service.name"
	labelSwarmServiceID       = "com.docker.swarm.service.id"
	labelComposeProject       = "com.docker.compose.project"
	labelComposeService       = "com.docker.compose.service"
	labelComposeWorkingDir    = "com.docker.compose.project.working_dir"
	labelComposeProjectConfig = "com.docker.compose.project.config_files"
)

// dialSelf is a client of its own on the local socket, for the reads of one answer.
func (s *Service) dialSelf() (*dockerx.Client, error) {
	if s.o.SelfID == "" || s.o.SocketPath == "" {
		return nil, errors.New("TierPlan's own container or the local socket is not known")
	}
	cli, err := dockerx.New(engine.LocalSocketTransport{Path: s.o.SocketPath})
	if err != nil {
		return nil, fmt.Errorf("ask the local engine: %w", err)
	}
	return cli, nil
}

// shapeOf maps the inspect of the server's container to its install, by its labels (D-02). A swarm service comes first:
// its task can carry compose labels too, which were then put on it by hand or by an image. What is neither a swarm
// service nor a compose project was started with docker run. The node is not in the document.
func shapeOf(doc container.InspectResponse) (Install, error) {
	if doc.Config == nil {
		return Install{}, errors.New("the inspect of the container has no configuration")
	}
	in := Install{Shape: DockerRun, Container: strings.TrimPrefix(doc.Name, "/"), Image: doc.Config.Image, doc: &doc}
	labels := doc.Config.Labels
	switch {
	case labels[labelSwarmServiceName] != "" || labels[labelSwarmServiceID] != "":
		in.Shape = SwarmService
		in.Service, in.serviceID = labels[labelSwarmServiceName], labels[labelSwarmServiceID]
		if stack := labels[stacks.LabelSwarmNamespace]; stack != "" {
			in.Shape, in.Stack = SwarmStack, stack
		}
	case labels[labelComposeProject] != "":
		in.Shape = Compose
		in.Project, in.Service = labels[labelComposeProject], labels[labelComposeService]
		in.ProjectDir, in.configFiles = labels[labelComposeWorkingDir], labels[labelComposeProjectConfig]
	}
	return in, nil
}

// swarmNode is the node the server's swarm task runs on, or nil when the engine does not say: the shape stands without
// it.
func (s *Service) swarmNode(ctx context.Context, cli *dockerx.Client) *Node {
	host, err := cli.SelfHost(ctx)
	if err != nil {
		s.o.Log.Warn("the swarm node could not be read", "error", err)
		return nil
	}
	role := RoleUnknown
	if host.SwarmState == string(swarm.LocalNodeStateActive) {
		role = RoleWorker
		if host.Control {
			role = RoleManager
		}
	}
	return &Node{Name: host.Name, Role: role}
}
