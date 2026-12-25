// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/moby/moby/api/types/container"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/engine"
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
	Name, Role string
}

// Install is what is known of TierPlan's own install. It has no field for the value of an environment variable, and
// gets none (D-12). A field that does not apply to the shape is empty.
type Install struct {
	Shape Shape
	// Reason is set for Unmanaged and Unreadable only.
	Reason Reason
	// SocketPath is the Docker socket the server is configured to read through.
	SocketPath string
	// Stack is the swarm stack, Project the compose project and Service the service of either.
	Stack, Project, Service string
	// Container is the name of the server's container, without the leading slash.
	Container string
	// Node is the swarm node, nil outside a swarm.
	Node *Node
	// ProjectDir is the directory a compose project was started from.
	ProjectDir string
	// Image is the image reference the container was started from, as it was asked for (D-30).
	Image string

	serviceID, configFiles string
	doc                    *container.InspectResponse
}

// The starts of the labels swarm and compose put on their containers.
const (
	swarmLabels   = "com.docker.swarm."
	composeLabels = "com.docker.compose."
)

// inspectSelf reads the server's own container through the local socket, on a client of its own.
func (s *Service) inspectSelf(ctx context.Context) (container.InspectResponse, error) {
	if s.o.SelfID == "" || s.o.SocketPath == "" {
		return container.InspectResponse{}, errors.New("TierPlan's own container or the local socket is not known")
	}
	cli, err := dockerx.New(engine.LocalSocketTransport{Path: s.o.SocketPath})
	if err != nil {
		return container.InspectResponse{}, fmt.Errorf("ask the local engine: %w", err)
	}
	defer func() { _ = cli.Close() }()
	return cli.SelfInspect(ctx, s.o.SelfID)
}

// shapeOf maps the inspect of the server's container to its install. It recognises a plain container only: one that
// carries a swarm or compose label is an error, because a shape is never guessed (D-03).
func shapeOf(doc container.InspectResponse) (Install, error) {
	if doc.Config == nil {
		return Install{}, errors.New("the inspect of the container has no configuration")
	}
	for label := range doc.Config.Labels {
		if strings.HasPrefix(label, swarmLabels) || strings.HasPrefix(label, composeLabels) {
			return Install{}, errors.New("the container belongs to a swarm service or a compose project, which is not recognised")
		}
	}
	return Install{Shape: DockerRun, Container: strings.TrimPrefix(doc.Name, "/"), Image: doc.Config.Image}, nil
}
