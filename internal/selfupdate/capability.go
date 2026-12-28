// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"context"
	"slices"
	"strings"

	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/envs"
)

// Verdict says whether an install can be updated in one click.
type Verdict string

// The verdicts. Unknown means that no reason against it is known, but that not everything could be read.
const (
	Yes     Verdict = "yes"
	No      Verdict = "no"
	Unknown Verdict = "unknown"
)

// CapabilityCode names one reason why an install cannot be updated in one click.
type CapabilityCode string

// The codes, a closed list (D-07, D-08). The caller words them.
const (
	CodeUnmanaged      CapabilityCode = "unmanaged"
	CodeSwarmWorker    CapabilityCode = "swarm_worker"
	CodeSwarmReplicas  CapabilityCode = "swarm_replicas"
	CodeSwarmNotPinned CapabilityCode = "swarm_not_pinned"
	CodeOtherUser      CapabilityCode = "other_user"
	CodeAutoRemove     CapabilityCode = "auto_remove"
	CodeDataNotMounted CapabilityCode = "data_not_mounted"
	CodeDataTmpfs      CapabilityCode = "data_tmpfs"
	CodeDataAnonymous  CapabilityCode = "data_anonymous"
	CodeDataNotLocal   CapabilityCode = "data_not_local"
)

// CapabilityCodes are all the codes, in the order in which reasons are given.
var CapabilityCodes = []CapabilityCode{
	CodeUnmanaged, CodeSwarmWorker, CodeSwarmReplicas, CodeSwarmNotPinned, CodeOtherUser, CodeAutoRemove,
	CodeDataNotMounted, CodeDataTmpfs, CodeDataAnonymous, CodeDataNotLocal,
}

// CapabilityReason is one reason, with the values its sentence needs. A value the code does not use is empty.
type CapabilityReason struct {
	Code CapabilityCode
	// Node is the swarm node's name, Dir the configured data directory and Path the Docker socket.
	Node, Dir, Path string
}

// Capability says whether an install can be updated in one click, and why not.
type Capability struct {
	Verdict Verdict
	// Reasons is every reason that applies, never nil.
	Reasons []CapabilityReason
	// Partial is true when something could not be read, so that there may be more reasons.
	Partial bool
}

// labelSwarmNodeID is the label swarm puts on a task's container with the ID of the node it runs on.
const labelSwarmNodeID = "com.docker.swarm.node.id"

// capabilityFacts is what the rules read beyond the install itself.
type capabilityFacts struct {
	// dataDir is the configured data directory, and data what it is mounted from.
	dataDir string
	data    dataMount
	// otherUser is that the server runs as another user than the helper does.
	otherUser bool
	// service is the server's swarm service and nodes are the swarm's nodes, as a manager tells them. Each is nil when
	// it was not read.
	service *dockerx.ServiceDetail
	nodes   []dockerx.NodeRow
}

// capability reads what the rules need of an install with a known shape, and applies them. Only a manager is asked for
// the service and the nodes: a worker cannot read them (D-50).
func (s *Service) capability(ctx context.Context, cli *dockerx.Client, in Install) Capability {
	f := capabilityFacts{dataDir: s.o.DataDir, data: in.data, otherUser: s.o.OtherUser}
	if in.Node != nil && in.Node.Role == RoleManager {
		if service, _, err := cli.ServiceInspect(ctx, in.serviceID); err != nil {
			s.warn("the swarm service could not be read", err, "step", "read the service")
		} else {
			f.service = &service
		}
		nodes, err := cli.SwarmNodes(ctx)
		if err != nil {
			s.warn("the swarm nodes could not be read", err, "step", "list the nodes")
		}
		f.nodes = nodes
	}
	return capabilityOf(in, f)
}

// capabilityOf applies the rules of D-07 in the order of CapabilityCodes and gives every reason that applies (D-08).
// What was not read makes the answer partial, and a partial answer is never yes.
//
// The verdict is about the install and says nothing about this moment, which the readiness checks do (D-06). It
// describes what the design of the update can do: a compose project and a swarm service read as capable although their
// update does not exist yet, so the update itself must refuse every shape that it does not handle (D-09).
func capabilityOf(in Install, f capabilityFacts) Capability {
	c := Capability{Reasons: []CapabilityReason{}}
	switch in.Shape {
	case Unreadable:
		c.Partial = true
	case Unmanaged:
		r := CapabilityReason{Code: CodeUnmanaged}
		if in.Reason == NoSocket {
			r.Path = in.SocketPath
		}
		c.add(r)
	case SwarmStack, SwarmService:
		c.judgeService(in, f)
		c.judgeContainer(in, f)
		// Last, as its reason is the last of CapabilityCodes.
		c.judgeServiceData(f)
	case Compose, DockerRun:
		c.judgeContainer(in, f)
	}
	switch {
	case len(c.Reasons) > 0:
		c.Verdict = No
	case c.Partial:
		c.Verdict = Unknown
	default:
		c.Verdict = Yes
	}
	return c
}

func (c *Capability) add(r CapabilityReason) { c.Reasons = append(c.Reasons, r) }

// judgeService is the rules of a swarm service: one replica, on a manager that it is pinned to.
func (c *Capability) judgeService(in Install, f capabilityFacts) {
	if in.Node == nil {
		c.Partial = true
		return
	}
	switch in.Node.Role {
	case RoleWorker:
		c.add(CapabilityReason{Code: CodeSwarmWorker, Node: in.Node.Name})
	case RoleManager:
		if f.service == nil {
			c.Partial = true
			return
		}
		// Only a replicated service has a number of replicas.
		if f.service.Mode != "replicated" || f.service.Replicas != 1 {
			c.add(CapabilityReason{Code: CodeSwarmReplicas})
		}
		switch self := in.doc.Config.Labels[labelSwarmNodeID]; {
		case f.nodes == nil || self == "":
			c.Partial = true
		case !pinnedTo(f.service.Constraints, f.nodes, self):
			c.add(CapabilityReason{Code: CodeSwarmNotPinned, Node: in.Node.Name})
		}
	default:
		c.Partial = true
	}
}

// judgeServiceData is the rule of a swarm service's data: it has to stay on one node, which a volume of the node and a
// bind mount do (D-12). Compose and docker run start on the host they are on, so they are not asked.
func (c *Capability) judgeServiceData(f capabilityFacts) {
	if f.data.Kind != mountVolume {
		return
	}
	switch {
	case !f.data.LocalKnown:
		c.Partial = true
	case f.data.NotLocal:
		c.add(CapabilityReason{Code: CodeDataNotLocal, Dir: f.dataDir})
	}
}

// judgeContainer is the rules of every shape: the helper can read what the server writes, the old container stays when it
// stops, and a new one finds the data.
func (c *Capability) judgeContainer(in Install, f capabilityFacts) {
	if f.otherUser {
		c.add(CapabilityReason{Code: CodeOtherUser})
	}
	switch hc := in.doc.HostConfig; {
	case hc == nil:
		c.Partial = true
	case hc.AutoRemove:
		c.add(CapabilityReason{Code: CodeAutoRemove, Dir: f.dataDir})
	}
	switch f.data.Kind {
	case mountNone:
		c.add(CapabilityReason{Code: CodeDataNotMounted, Dir: f.dataDir})
	case mountTmpfs:
		c.add(CapabilityReason{Code: CodeDataTmpfs, Dir: f.dataDir})
	case mountVolume:
		switch {
		case !f.data.AnonymousKnown:
			c.Partial = true
		case f.data.Anonymous:
			c.add(CapabilityReason{Code: CodeDataAnonymous, Dir: f.dataDir})
		}
	case mountBind:
		// A folder of the host is there for the new container too.
	}
}

// pinnedTo reports whether the constraints keep a service on the node with the ID self: one of them is an == constraint
// on the node's ID, host name or labels that holds for that node and for no other (D-45). The evaluator that follows
// the swarm's own judges them.
func pinnedTo(constraints []string, nodes []dockerx.NodeRow, self string) bool {
	parsed := make([]envs.Constraint, 0, len(constraints))
	for _, text := range constraints {
		constraint, err := envs.ParseConstraint(text)
		// The swarm places a service with a constraint that does not parse as though it had none at all.
		if err != nil {
			return false
		}
		parsed = append(parsed, constraint)
	}
	return slices.ContainsFunc(parsed, func(c envs.Constraint) bool { return namesOnly(c, nodes, self) })
}

// namesOnly reports whether c is a constraint that can pin and holds for the node self alone.
func namesOnly(c envs.Constraint, nodes []dockerx.NodeRow, self string) bool {
	_, byLabel := c.NodeLabel()
	byName := strings.EqualFold(c.Key, "node.hostname")
	if !c.Equal || !byLabel && !byName && !strings.EqualFold(c.Key, "node.id") {
		return false
	}
	found := false
	for _, n := range nodes {
		switch {
		case !c.Matches(envs.NodeFactsOf(n)):
		case n.ID == self:
			found = true
		case byName && n.State == string(swarm.NodeStateDown):
			// An entry of the same name that is down is what is left of this node after it joined the swarm again.
		default:
			return false
		}
	}
	return found
}
