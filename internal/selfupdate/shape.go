// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"strings"

	cerrdefs "github.com/containerd/errdefs"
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
	// Capability says whether this install can be updated in one click, or why not.
	Capability Capability
	// FileImage is what the compose or stack file named when it was last applied, nil for an install that has none.
	FileImage *FileImage
	// Manual is how to update this install by hand. While no release can be named it is nil and NoCommand says why:
	// one of the two is set, never both (D-10).
	Manual    *Manual
	NoCommand NoCommand

	// serviceID is the ID of the swarm service, to read it by, and taskID that of the task the server's container is.
	serviceID, taskID string
	// configFiles is what compose says it read the project from: paths on the host it was started on, comma-separated.
	configFiles string
	// doc is the container's inspect document, for what else is read from it. It holds the values of the environment
	// variables, so it is not exported, and nothing prints or logs it.
	doc *container.InspectResponse
	// raw is the same document as the engine sent it, with the fields this build does not know. It is as secret.
	raw []byte
	// data is what the data directory is mounted from.
	data dataMount
	// image is what the container's own image gives it, read when a command is written from it. Its variables are the
	// image's, and it is not exported either.
	image dockerx.ImageConfig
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
	labelSwarmTaskID          = "com.docker.swarm.task.id"
	labelComposeProject       = "com.docker.compose.project"
	labelComposeService       = "com.docker.compose.service"
	labelComposeNumber        = "com.docker.compose.container-number"
	labelComposeConfigHash    = "com.docker.compose.config-hash"
	labelComposeOneoff        = "com.docker.compose.oneoff"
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

// read is Install within its time limit. It asks its questions in an order in which only what says something about the
// install answers Unmanaged; what an engine does or fails to do is Unreadable (D-03).
func (s *Service) read(ctx context.Context) Install {
	// An ID says that this is a container, whether or not anything else does.
	if !s.o.InContainer && s.o.SelfID == "" {
		return s.unmanaged(NotInContainer)
	}
	// A folder that may not be entered hides whether there is a socket: that is a refusal, not an absence.
	switch fi, err := os.Stat(s.o.SocketPath); {
	case errors.Is(err, fs.ErrPermission):
		return s.unreadable(SocketRefused, "look for the socket", err)
	case err != nil || fi.Mode()&os.ModeSocket == 0:
		return s.unmanaged(NoSocket)
	}
	// Podman and Kubernetes leave no ID to find (D-46).
	if s.o.SelfID == "" {
		return s.unmanaged(ContainerUnknown)
	}
	// Whether this user may open the socket is asked of a dial of its own: the client's error for it wraps no
	// os.ErrPermission.
	conn, err := engine.LocalSocketTransport{Path: s.o.SocketPath}.DialContext(ctx, "", "")
	switch {
	case errors.Is(err, os.ErrPermission):
		return s.unreadable(SocketRefused, "open the socket", err)
	case err != nil:
		return s.unreadable(EngineUnreachable, "open the socket", err)
	}
	_ = conn.Close()
	cli, err := s.dialSelf()
	if err != nil {
		return s.unreadable(ReadFailed, "inspect the own container", err)
	}
	defer func() { _ = cli.Close() }()
	doc, raw, err := cli.SelfInspect(ctx, s.o.SelfID)
	if err != nil {
		return s.inspectFailed(err)
	}
	data, match := s.ownContainer(ctx, cli, doc)
	if !match.same {
		return Install{Shape: Unmanaged, Reason: ContainerUnknown, SocketPath: s.o.SocketPath}
	}
	in, err := shapeOf(doc)
	if err != nil {
		return s.unreadable(ReadFailed, "recognise the shape", err)
	}
	in.SocketPath, in.raw = s.o.SocketPath, raw
	if in.Shape == SwarmStack || in.Shape == SwarmService {
		in.Node = s.swarmNode(ctx, cli)
	}
	in.data = data
	in.data.Inside = match.inside
	service := s.ownService(ctx, cli, in)
	in.Capability = s.capability(ctx, cli, in, service)
	in.FileImage = s.fileImage(in, service)
	return in
}

// ownService is the server's swarm service, which what the install can do and what its stack file named are both read
// from. It is nil outside a swarm, and when it cannot be read: only a manager is asked, since a worker cannot read it
// (D-50).
func (s *Service) ownService(ctx context.Context, cli *dockerx.Client, in Install) *dockerx.ServiceDetail {
	if in.Node == nil || in.Node.Role != RoleManager {
		return nil
	}
	service, _, err := cli.ServiceInspect(ctx, in.serviceID)
	if err != nil {
		s.warn("the swarm service could not be read", err, "step", "read the service")
		return nil
	}
	return &service
}

// inspectFailed is the answer for an inspect of the own container that the engine did not answer with a document.
func (s *Service) inspectFailed(err error) Install {
	const step = "inspect the own container"
	switch {
	case dockerx.IsNotFound(err):
		return s.unmanaged(ContainerUnknown)
	case cerrdefs.IsPermissionDenied(err):
		return s.unreadable(SocketRefused, step, err)
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, io.ErrUnexpectedEOF), dockerx.IsConnectionFailed(err):
		return s.unreadable(EngineUnreachable, step, err)
	default:
		return s.unreadable(ReadFailed, step, err)
	}
}

// unmanaged is the answer for an install that TierPlan knows it cannot update through this engine. It is no fault of
// the server's: a development server must not warn each time the About page opens.
func (s *Service) unmanaged(reason Reason) Install {
	s.o.Log.Debug("the install is not one this engine manages", "reason", reason, "socket", s.o.SocketPath)
	return Install{Shape: Unmanaged, Reason: reason, SocketPath: s.o.SocketPath}
}

// unreadable logs the step that failed and is the answer for it.
func (s *Service) unreadable(reason Reason, step string, err error) Install {
	s.warn("the install shape could not be read", err, "reason", reason, "step", step)
	return Install{Shape: Unreadable, Reason: reason, SocketPath: s.o.SocketPath}
}

// shapeOf maps the inspect of the server's container to its install, by its labels (D-02). A swarm service comes first:
// its task can carry compose labels too, which were then put on it by hand or by an image. What is neither a swarm
// service nor a container of a compose service was started with docker run. The node is not in the document.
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
		in.taskID = labels[labelSwarmTaskID]
		if stack := labels[stacks.LabelSwarmNamespace]; stack != "" {
			in.Shape, in.Stack = SwarmStack, stack
		}
	case composeService(labels):
		in.Shape = Compose
		in.Project, in.Service = labels[labelComposeProject], labels[labelComposeService]
		in.ProjectDir, in.configFiles = labels[labelComposeWorkingDir], labels[labelComposeProjectConfig]
	}
	return in, nil
}

// composeService reports whether compose made the container for a service of a project. The project and service labels
// alone do not say so, because an image that compose built carries them to every container made from it, and a one-off
// of docker compose run is not a container of the service.
func composeService(labels map[string]string) bool {
	return labels[labelComposeProject] != "" &&
		(labels[labelComposeNumber] != "" || labels[labelComposeConfigHash] != "") &&
		!strings.EqualFold(labels[labelComposeOneoff], "True")
}

// swarmNode is the node the server's swarm task runs on, or nil when the engine does not say: the shape stands without
// it.
func (s *Service) swarmNode(ctx context.Context, cli *dockerx.Client) *Node {
	host, err := cli.SelfHost(ctx)
	if err != nil {
		s.warn("the swarm node could not be read", err)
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
