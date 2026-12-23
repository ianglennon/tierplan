// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dockerx

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"

	"github.com/ianglennon/tierplan/internal/ingress"
)

// quorumLossMarker is in the message of the 500 a manager answers every cluster
// question with when the swarm has no leader (RESEARCH Pitfall 11).
const quorumLossMarker = "The swarm does not have a leader"

// IsQuorumLoss reports whether err is a manager saying the swarm has no leader.
// Node-local calls to the same manager still work.
func IsQuorumLoss(err error) bool {
	return err != nil && strings.Contains(err.Error(), quorumLossMarker)
}

// agentServiceName is the name the install command gives the swarm service.
// Its tasks are the agents, one per node. A service installed from the stack file
// is named <stack>_tierplan-agent and the stack name is the user's, so the name
// alone cannot find it; agentServiceLabel does.
const agentServiceName = "tierplan-agent"

// agentServiceLabel and agentServiceLabelValue are the label both installs put on
// the service (--label of the command, deploy.labels of the stack file). It is
// how TierPlan recognises its agent service. A service the install command created
// before the label existed is still found by agentServiceName.
const (
	agentServiceLabel      = "tierplan.agent"
	agentServiceLabelValue = "true"
)

// isAgentService reports whether s is a TierPlan agent service: it carries the
// label, or it has the exact name the install command gives it. The image is
// never looked at; anyone can run it under any name.
func isAgentService(s swarm.Service) bool {
	return s.Spec.Name == agentServiceName || s.Spec.Labels[agentServiceLabel] == agentServiceLabelValue
}

// isIngressService reports whether s is one of TierPlan's own ingress services, the proxy or the
// virtual IP's keepalived: the component label and that component's exact reserved name, both (D-41,
// D-14). Unlike the agent rule, a label alone does not make a service TierPlan's, because the label is
// user-controlled and this flag backs refusals.
func isIngressService(s swarm.Service) bool {
	return ingress.OwnsAnyService(s.Spec.Name, s.Spec.Labels)
}

// NodeRow is one swarm node as the cluster view shows it.
type NodeRow struct {
	ID, Hostname, Role, Availability, State, EngineVersion, OS string
	// Leader is true for the one manager that leads the swarm.
	Leader bool
	// Reachability is the manager's reachability (reachable, unreachable or
	// unknown), empty for a worker.
	Reachability string
	// Address is Status.Addr exactly as Docker reports it, the one the node.ip constraint
	// is matched against. It can be unspecified (0.0.0.0) on a manager: HostAddress is the
	// address to show or compare.
	Address string
	// Arch is the platform architecture the engine reports (x86_64, aarch64).
	Arch string
	// NanoCPUs and MemoryBytes are the node's resources, zero when not reported.
	NanoCPUs, MemoryBytes int64
	// Labels are the labels of the node's spec (node.labels.*), EngineLabels those of
	// its engine (engine.labels.*). Never nil.
	Labels, EngineLabels map[string]string
	// ManagerAddr is the address a manager listens on for the swarm, empty for a worker.
	ManagerAddr string
	// ObservedRole is the role the node holds now, which is what the scheduler matches a node.role constraint
	// against (swarmkit's Node.Role), where Role is the one the spec asks for and differs during a promotion or a
	// demotion. The API carries no observed role of its own, so it is read from the manager status: manager when
	// the node has one, worker otherwise. A manager status appears a moment after a promotion, so for that moment
	// this still says worker. Empty on a row that did not come from SwarmNodes; see EffectiveRole.
	ObservedRole string
}

// EffectiveRole is the role a node.role constraint is judged against: ObservedRole, or Role on a row that has none.
func (n NodeRow) EffectiveRole() string {
	if n.ObservedRole != "" {
		return n.ObservedRole
	}
	return n.Role
}

// ServiceRow is one swarm service with its task counts.
type ServiceRow struct {
	ID, Name string
	// Mode is replicated, global, replicated-job or global-job.
	Mode             string
	Running, Desired uint64
	// UpdateState is the state of the service's last update, empty when it has none.
	UpdateState string
	UpdatedAt   time.Time
	// Image is the image the service's spec names, as written; empty for a spec with no
	// container spec.
	Image string
	// Stack is the stack the service belongs to (the com.docker.stack.namespace label of
	// its spec), empty for a service made on its own.
	Stack string
	// Agent is true for a TierPlan agent service (see isAgentService).
	Agent bool
	// Ingress is true for the TierPlan ingress proxy and keepalived services (see isIngressService).
	Ingress bool
	// Ports are the ports the service publishes, sorted by published port, then target
	// port, then protocol. Never nil.
	Ports []ServicePort
	// UpdateMessage is the message of the service's last update (UpdateStatus.Message),
	// empty when it has none.
	UpdateMessage string
	// HasPreviousSpec is true when the swarm still holds the spec before the last update,
	// which is what a rollback goes back to.
	HasPreviousSpec bool
	// CreatedAt is when the service was created, in UTC.
	CreatedAt time.Time
	// Labels are the labels of the service's spec. They stay on the server, where the
	// list search reads them; no response carries them.
	Labels map[string]string
	// Constraints are the placement constraints of the service's spec, as written. Never
	// nil.
	Constraints []string
	// Preferences are the spread descriptors of the service's placement preferences (the
	// label each Spread preference spreads tasks over), in the spec's order. Never nil.
	Preferences []string
	// MaxReplicas is the most tasks of the service one node may run; 0 when unset.
	MaxReplicas uint64
}

// ServicePort is one port a swarm service publishes.
type ServicePort struct {
	// Published is the port on the swarm (or on the node, for host mode), Target the port
	// in the container.
	Published, Target uint32
	// Protocol is tcp, udp or sctp.
	Protocol string
	// Mode is ingress (the routing mesh) or host (only the node that runs the task).
	Mode string
}

// stackLabel is the label docker stack deploy puts on every service of a stack (E19).
const stackLabel = "com.docker.stack.namespace"

// servicePorts converts an endpoint's ports, sorted so a row reads the same on every
// refresh. The result is never nil.
func servicePorts(in []swarm.PortConfig) []ServicePort {
	out := make([]ServicePort, 0, len(in))
	for _, p := range in {
		out = append(out, ServicePort{
			Published: p.PublishedPort, Target: p.TargetPort,
			Protocol: string(p.Protocol), Mode: string(p.PublishMode),
		})
	}
	slices.SortStableFunc(out, func(a, b ServicePort) int {
		return cmp.Or(cmp.Compare(a.Published, b.Published), cmp.Compare(a.Target, b.Target), cmp.Compare(a.Protocol, b.Protocol))
	})
	return out
}

// AgentTaskRow is the state of the agent service's current task on one node.
type AgentTaskRow struct{ NodeID, State, Error string }

// ServiceRef is what one swarm service's spec mentions, whatever its tasks are doing:
// the networks it attaches to, by network ID, the volumes it mounts, by name, and the
// secrets and configs it references. A service scaled to zero still mentions them, which is
// why the rules for deleting a network, a volume, a secret or a config read specs and not
// tasks (D-41, RESEARCH Pitfall 7).
type ServiceRef struct {
	ID, Name string
	// Networks are network IDs. A spec that names a swarm network by name is resolved
	// to its ID; a target that is neither is kept as the spec wrote it. Never nil.
	Networks []string
	// PreviousNetworks are the networks the service's previous spec (its rollback target)
	// names, resolved as Networks are. Never nil.
	PreviousNetworks []string
	// VIPNetworks are the IDs of the networks the service's endpoint has a virtual IP on,
	// once each. A spec updated away from a network can still hold its virtual IP for a
	// while. Never nil.
	VIPNetworks []string
	// Volumes are the sources of the service's volume mounts. Bind, tmpfs and other
	// mounts are not volumes. Never nil.
	Volumes []string
	// VolumeMounts are those volume mounts with where and how each is mounted. Never nil.
	VolumeMounts []ServiceVolumeMount
	// Image is the image the service's spec names, as written: a tag, and a digest too once
	// the swarm has pinned it. Empty for a spec with no container spec.
	Image string
	// PreviousImage is the image the service's previous spec (its rollback target) names, as written; empty when there
	// is no previous spec or it runs no container. It is read only by the rule for unused images, and deliberately not
	// by the used-by counts or the janitor, which keep counting current specs.
	PreviousImage string
	// Secrets and Configs are the secrets and configs the service's container spec references,
	// whatever its tasks are doing. Never nil.
	Secrets, Configs []ServiceObjectRef
}

// ServiceObjectRef is one secret or config reference of a service's container spec: which
// object, and the file it appears as in the container. File is empty for a config with a
// runtime target.
type ServiceObjectRef struct {
	ID, Name, File string
	UID, GID       string
	Mode           uint32
}

// ServiceVolumeMount is one volume mount of a service's container spec.
type ServiceVolumeMount struct {
	// Source is the volume's name, Target where it appears in the container.
	Source, Target string
	ReadOnly       bool
}

// FailedTaskRow is one swarm task that ended failed or rejected, from the history Docker
// keeps. A task that was shut down (by an update, a scale-down or a removal) or that
// completed (a job's) is never one, whatever its exit code was (RESEARCH E12).
type FailedTaskRow struct {
	ID, ServiceID, NodeID string
	// Slot is the replica number of a replicated service's task, 0 for a global one.
	Slot int
	// State is failed or rejected, Err the swarm's own text about why.
	State, Err string
	// At is when the task reached State, in UTC.
	At time.Time
}

// ClusterRead is what one manager says about the cluster.
type ClusterRead struct {
	Nodes      []NodeRow
	Services   []ServiceRow
	AgentTasks []AgentTaskRow
	// ServiceRefs are the networks and volumes each service's spec mentions, sorted
	// by service name then ID.
	ServiceRefs []ServiceRef
	// FailedTasks are the failed and rejected tasks in the history Docker keeps, newest
	// first, then by ID. Restart-loop detection counts them (RES-13).
	FailedTasks []FailedTaskRow
	// HistoryLimit is how many tasks per slot Docker keeps (TaskHistoryRetentionLimit),
	// DefaultTaskHistoryLimit when the cluster never set it.
	HistoryLimit int
}

// ListsAnswerer reports whether the node list of r names the manager that answered it, the
// swarm node answeringNodeID. Only such a list is believed to describe the swarm it claims
// (T-02-68): one that leaves out its own answerer, or has no answerer (a read of the local
// socket), is not. The agent reaper counts nothing from a list that fails this, and an
// enrolment is never checked against one (agents.Service via envs.Clusters.SwarmNodeIDs), so
// both apply the same rule through this one function.
func (r ClusterRead) ListsAnswerer(answeringNodeID string) bool {
	if answeringNodeID == "" {
		return false
	}
	for _, n := range r.Nodes {
		if n.ID == answeringNodeID {
			return true
		}
	}
	return false
}

// SwarmNodes lists the swarm's nodes from a manager, sorted by hostname then ID. It is the node half of Cluster and
// reads nothing else, for a caller that needs only who is in the swarm. A worker, and a manager that has lost quorum,
// answer with errors, as Cluster does.
func (c *Client) SwarmNodes(ctx context.Context) ([]NodeRow, error) {
	ns, err := c.cur().NodeList(ctx, client.NodeListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list swarm nodes on %s: %w", c.t.Describe(), err)
	}
	out := make([]NodeRow, 0, len(ns.Items))
	for _, n := range ns.Items {
		row := NodeRow{
			ID: n.ID, Hostname: n.Description.Hostname, Role: string(n.Spec.Role),
			Availability: string(n.Spec.Availability), State: string(n.Status.State),
			EngineVersion: n.Description.Engine.EngineVersion, OS: n.Description.Platform.OS,
			Address: n.Status.Addr, Arch: n.Description.Platform.Architecture,
			NanoCPUs: n.Description.Resources.NanoCPUs, MemoryBytes: n.Description.Resources.MemoryBytes,
			Labels: nonNilLabels(n.Spec.Labels), EngineLabels: nonNilLabels(n.Description.Engine.Labels),
		}
		row.ObservedRole = string(swarm.NodeRoleWorker)
		if n.ManagerStatus != nil {
			row.ObservedRole = string(swarm.NodeRoleManager)
			row.Leader = n.ManagerStatus.Leader
			row.Reachability = string(n.ManagerStatus.Reachability)
			row.ManagerAddr = n.ManagerStatus.Addr
		}
		out = append(out, row)
	}
	slices.SortFunc(out, func(a, b NodeRow) int {
		return cmp.Or(cmp.Compare(a.Hostname, b.Hostname), cmp.Compare(a.ID, b.ID))
	})
	return out, nil
}

// Cluster reads the nodes, the services with their task counts and the tasks of
// the agent service (found by its label, see isAgentService) from a swarm manager. It is read-only and has no
// variant that changes anything. A worker, and a manager that has lost quorum,
// answer with errors whose text carries the daemon's own message, which
// envs.ReasonFor maps to not_a_manager and no_quorum.
//
// Nodes are sorted by hostname then ID and services by name then ID. The agent
// tasks are reduced to the newest task of each node, which is its current one;
// the rows are sorted by node ID.
func (c *Client) Cluster(ctx context.Context) (ClusterRead, error) {
	cli := c.cur()
	var out ClusterRead

	nodes, err := c.SwarmNodes(ctx)
	if err != nil {
		return ClusterRead{}, err
	}
	out.Nodes = nodes

	ss, err := cli.ServiceList(ctx, client.ServiceListOptions{Status: true})
	if err != nil {
		return ClusterRead{}, fmt.Errorf("list swarm services on %s: %w", c.t.Describe(), err)
	}
	out.Services = make([]ServiceRow, 0, len(ss.Items))
	var agentServices []string
	for _, s := range ss.Items {
		if isAgentService(s) {
			agentServices = append(agentServices, s.ID)
		}
		row := ServiceRow{
			ID: s.ID, Name: s.Spec.Name, Mode: serviceMode(s.Spec.Mode), UpdatedAt: s.UpdatedAt.UTC(),
			Stack: s.Spec.Labels[stackLabel], Agent: isAgentService(s), Ingress: isIngressService(s),
		}
		if cs := s.Spec.TaskTemplate.ContainerSpec; cs != nil {
			row.Image = cs.Image
		}
		if s.ServiceStatus != nil {
			row.Running, row.Desired = s.ServiceStatus.RunningTasks, s.ServiceStatus.DesiredTasks
		}
		if s.UpdateStatus != nil {
			row.UpdateState = string(s.UpdateStatus.State)
			row.UpdateMessage = s.UpdateStatus.Message
		}
		row.HasPreviousSpec = s.PreviousSpec != nil
		row.CreatedAt = s.CreatedAt.UTC()
		row.Labels = s.Spec.Labels
		row.Ports = servicePorts(s.Endpoint.Ports)
		row.Constraints, row.Preferences = []string{}, []string{}
		if pl := s.Spec.TaskTemplate.Placement; pl != nil {
			row.Constraints = append(row.Constraints, pl.Constraints...)
			row.MaxReplicas = pl.MaxReplicas
			for _, pref := range pl.Preferences {
				if pref.Spread != nil {
					row.Preferences = append(row.Preferences, pref.Spread.SpreadDescriptor)
				}
			}
		}
		out.Services = append(out.Services, row)
	}
	slices.SortFunc(out.Services, func(a, b ServiceRow) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID))
	})
	if out.ServiceRefs, err = c.serviceRefsOf(ctx, cli, ss.Items); err != nil {
		return ClusterRead{}, err
	}

	if len(agentServices) > 0 {
		// The services are named by ID: a service filter that names none would list
		// every task, and an ID cannot be mistaken for another service's name.
		ts, err := cli.TaskList(ctx, client.TaskListOptions{Filters: make(client.Filters).Add("service", agentServices...)})
		if err != nil {
			return ClusterRead{}, fmt.Errorf("list the agent service's tasks on %s: %w", c.t.Describe(), err)
		}
		out.AgentTasks = currentAgentTasks(ts.Items)
	}

	// The history restart-loop detection counts: every task the swarm has finished with is
	// desired shutdown, so one filtered list holds all the failures Docker still keeps.
	hs, err := cli.TaskList(ctx, client.TaskListOptions{Filters: make(client.Filters).Add("desired-state", string(swarm.TaskStateShutdown))})
	if err != nil {
		return ClusterRead{}, fmt.Errorf("list the task history on %s: %w", c.t.Describe(), err)
	}
	out.FailedTasks = failedTasks(hs.Items)

	// How many tasks per slot Docker keeps says how much of a loop the history can show.
	// It is context for the reader, so an engine that will not say is not a failed read.
	if out.HistoryLimit, err = c.TaskHistoryLimit(ctx); err != nil {
		if ctx.Err() != nil {
			return ClusterRead{}, err
		}
		out.HistoryLimit = DefaultTaskHistoryLimit
	}
	return out, nil
}

// failedTasks keeps the tasks that ended failed or rejected, newest first, then by ID. A
// task's state is what counts and never its exit code: the old tasks of a rolling or forced
// update are shutdown with exit 137, and a job's finished tasks are complete (RESEARCH E12).
func failedTasks(tasks []swarm.Task) []FailedTaskRow {
	out := []FailedTaskRow{}
	for _, t := range tasks {
		if t.Status.State != swarm.TaskStateFailed && t.Status.State != swarm.TaskStateRejected {
			continue
		}
		at := t.Status.Timestamp
		if at.IsZero() {
			at = t.UpdatedAt
		}
		if at.IsZero() {
			at = t.CreatedAt
		}
		out = append(out, FailedTaskRow{
			ID: t.ID, ServiceID: t.ServiceID, NodeID: t.NodeID, Slot: t.Slot,
			State: string(t.Status.State), Err: t.Status.Err, At: at.UTC(),
		})
	}
	slices.SortFunc(out, func(a, b FailedTaskRow) int {
		return cmp.Or(b.At.Compare(a.At), cmp.Compare(a.ID, b.ID))
	})
	return out
}

// nonNilLabels returns the labels as a map that is never nil, so a consumer can range
// over it and encode it as an object.
func nonNilLabels(in map[string]string) map[string]string {
	if in == nil {
		return map[string]string{}
	}
	return maps.Clone(in)
}

// serviceMode names a service's mode.
func serviceMode(m swarm.ServiceMode) string {
	switch {
	case m.Global != nil:
		return "global"
	case m.ReplicatedJob != nil:
		return "replicated-job"
	case m.GlobalJob != nil:
		return "global-job"
	default:
		return "replicated"
	}
}

// currentAgentTasks keeps the newest task of each node: a swarm keeps the history
// of a service's tasks, and only the latest says how the agent is doing there.
func currentAgentTasks(tasks []swarm.Task) []AgentTaskRow {
	newest := map[string]swarm.Task{}
	for _, t := range tasks {
		if t.NodeID == "" {
			continue // not scheduled yet
		}
		if cur, ok := newest[t.NodeID]; !ok || t.CreatedAt.After(cur.CreatedAt) || t.CreatedAt.Equal(cur.CreatedAt) && t.ID > cur.ID {
			newest[t.NodeID] = t
		}
	}
	rows := make([]AgentTaskRow, 0, len(newest))
	for node, t := range newest {
		rows = append(rows, AgentTaskRow{NodeID: node, State: string(t.Status.State), Error: t.Status.Err})
	}
	slices.SortFunc(rows, func(a, b AgentTaskRow) int { return cmp.Compare(a.NodeID, b.NodeID) })
	return rows
}

// RestartPolicy is the restart policy of one container.
type RestartPolicy struct {
	Name     string
	MaxRetry int
}

// RestartPolicies inspects each container and returns only its restart policy.
// The inspect answer also carries the container's environment variables and
// mounts, which can hold secrets, and none of it is kept. A container with no
// policy is reported as "no". An unknown container is an error; the caller asks
// for IDs it has just listed.
func (c *Client) RestartPolicies(ctx context.Context, ids []string) (map[string]RestartPolicy, error) {
	cli := c.cur()
	out := make(map[string]RestartPolicy, len(ids))
	for _, id := range ids {
		res, err := cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
		if err != nil {
			return nil, fmt.Errorf("inspect container %s on %s: %w", id, c.t.Describe(), err)
		}
		p := RestartPolicy{Name: "no"}
		if hc := res.Container.HostConfig; hc != nil && hc.RestartPolicy.Name != "" {
			p = RestartPolicy{Name: string(hc.RestartPolicy.Name), MaxRetry: hc.RestartPolicy.MaximumRetryCount}
		}
		out[id] = p
	}
	return out, nil
}

// swarmNetworkIDs lists the swarm-scoped networks by name to turn the names a spec may
// use into IDs. It lists nothing, and answers an empty map, when need is false.
func (c *Client) swarmNetworkIDs(ctx context.Context, cli *client.Client, need bool) (map[string]string, error) {
	idOf := map[string]string{}
	if !need {
		return idOf, nil
	}
	ns, err := cli.NetworkList(ctx, client.NetworkListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list networks on %s: %w", c.t.Describe(), err)
	}
	for _, n := range ns.Items {
		if n.Scope == ScopeSwarm {
			idOf[n.Name] = n.ID
		}
	}
	return idOf, nil
}

// networkTargets turns the network attachments of a spec or a task into network IDs, once
// each: a target that names a swarm network is resolved to its ID, and one that is neither
// is kept as written. Never nil.
func networkTargets(attachments []swarm.NetworkAttachmentConfig, idOf map[string]string) []string {
	out := []string{}
	for _, a := range attachments {
		target := a.Target
		if id, ok := idOf[target]; ok {
			target = id
		}
		if target != "" && !slices.Contains(out, target) {
			out = append(out, target)
		}
	}
	return out
}

// ServiceRefs reads, from a swarm manager, the networks and volumes each service's spec
// mentions. It is read-only, and it is what a delete re-reads live just before it acts,
// so a service created a moment ago counts.
func (c *Client) ServiceRefs(ctx context.Context) ([]ServiceRef, error) {
	cli := c.cur()
	ss, err := cli.ServiceList(ctx, client.ServiceListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list swarm services on %s: %w", c.t.Describe(), err)
	}
	return c.serviceRefsOf(ctx, cli, ss.Items)
}

// serviceRefsOf turns listed services into their references. The networks are listed
// once, and only when some service names one, to turn the names a spec may use into IDs.
func (c *Client) serviceRefsOf(ctx context.Context, cli *client.Client, services []swarm.Service) ([]ServiceRef, error) {
	targets := false
	for _, s := range services {
		if len(s.Spec.TaskTemplate.Networks) > 0 || s.PreviousSpec != nil && len(s.PreviousSpec.TaskTemplate.Networks) > 0 {
			targets = true
			break
		}
	}
	idOf, err := c.swarmNetworkIDs(ctx, cli, targets)
	if err != nil {
		return nil, err
	}
	refs := make([]ServiceRef, 0, len(services))
	for _, s := range services {
		ref := ServiceRef{
			ID: s.ID, Name: s.Spec.Name, Networks: []string{}, PreviousNetworks: []string{}, VIPNetworks: []string{},
			Volumes: []string{}, VolumeMounts: []ServiceVolumeMount{},
			Secrets: []ServiceObjectRef{}, Configs: []ServiceObjectRef{},
		}
		ref.Networks = networkTargets(s.Spec.TaskTemplate.Networks, idOf)
		if s.PreviousSpec != nil {
			ref.PreviousNetworks = networkTargets(s.PreviousSpec.TaskTemplate.Networks, idOf)
			if cs := s.PreviousSpec.TaskTemplate.ContainerSpec; cs != nil {
				ref.PreviousImage = cs.Image
			}
		}
		for _, v := range s.Endpoint.VirtualIPs {
			if v.NetworkID != "" && !slices.Contains(ref.VIPNetworks, v.NetworkID) {
				ref.VIPNetworks = append(ref.VIPNetworks, v.NetworkID)
			}
		}
		if cs := s.Spec.TaskTemplate.ContainerSpec; cs != nil {
			ref.Image = cs.Image
			for _, m := range cs.Mounts {
				if m.Type != mount.TypeVolume || m.Source == "" {
					continue
				}
				if !slices.Contains(ref.Volumes, m.Source) {
					ref.Volumes = append(ref.Volumes, m.Source)
				}
				ref.VolumeMounts = append(ref.VolumeMounts, ServiceVolumeMount{Source: m.Source, Target: m.Target, ReadOnly: m.ReadOnly})
			}
			for _, r := range cs.Secrets {
				if r == nil {
					continue
				}
				o := ServiceObjectRef{ID: r.SecretID, Name: r.SecretName}
				if f := r.File; f != nil {
					o.File, o.UID, o.GID, o.Mode = f.Name, f.UID, f.GID, uint32(f.Mode)
				}
				ref.Secrets = append(ref.Secrets, o)
			}
			for _, r := range cs.Configs {
				if r == nil {
					continue
				}
				o := ServiceObjectRef{ID: r.ConfigID, Name: r.ConfigName}
				if f := r.File; f != nil {
					o.File, o.UID, o.GID, o.Mode = f.Name, f.UID, f.GID, uint32(f.Mode)
				}
				ref.Configs = append(ref.Configs, o)
			}
		}
		refs = append(refs, ref)
	}
	slices.SortFunc(refs, func(a, b ServiceRef) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID))
	})
	return refs, nil
}

// TaskNetworkRef is one task of a swarm that is still alive and the networks it is attached
// to, as IDs once each. A task keeps its attachments until the swarm has stopped it, even
// after an update dropped the network from its service's spec, so it is a user of the network
// when the spec is not. Never a nil Networks.
type TaskNetworkRef struct {
	ID, ServiceID, ServiceName string
	// NodeID is the swarm node the task is on, empty while it is not scheduled.
	NodeID string
	// State is the state the swarm last saw the task in.
	State    string
	Networks []string
}

// liveTaskStates are the states in which a task holds its network attachments: from the
// moment the allocator gave it addresses until the swarm has finished with it.
var liveTaskStates = []swarm.TaskState{
	swarm.TaskStateNew, swarm.TaskStateAllocated, swarm.TaskStatePending, swarm.TaskStateAssigned,
	swarm.TaskStateAccepted, swarm.TaskStatePreparing, swarm.TaskStateReady, swarm.TaskStateStarting,
	swarm.TaskStateRunning,
}

// TaskNetworkRefs reads, from a swarm manager, every task that is still alive with the
// networks it is attached to: one whose desired state is running or ready, or whose state is
// not final (a task told to shut down is alive until it has). It is read-only. The tasks are
// listed once, and the services and networks only when a live task needs a name resolved.
func (c *Client) TaskNetworkRefs(ctx context.Context) ([]TaskNetworkRef, error) {
	cli := c.cur()
	// Every task is desired running, ready or shutdown, so this lists them all; the history a
	// swarm keeps is bounded by its task history limit.
	ts, err := cli.TaskList(ctx, client.TaskListOptions{Filters: make(client.Filters).Add("desired-state",
		string(swarm.TaskStateRunning), string(swarm.TaskStateReady), string(swarm.TaskStateShutdown))})
	if err != nil {
		return nil, fmt.Errorf("list tasks on %s: %w", c.t.Describe(), err)
	}
	var live []swarm.Task
	targets := false
	for _, t := range ts.Items {
		if t.DesiredState != swarm.TaskStateRunning && t.DesiredState != swarm.TaskStateReady && !slices.Contains(liveTaskStates, t.Status.State) {
			continue
		}
		live = append(live, t)
		targets = targets || len(t.Spec.Networks) > 0
	}
	refs := make([]TaskNetworkRef, 0, len(live))
	if len(live) == 0 {
		return refs, nil
	}
	idOf, err := c.swarmNetworkIDs(ctx, cli, targets)
	if err != nil {
		return nil, err
	}
	ss, err := cli.ServiceList(ctx, client.ServiceListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list swarm services on %s: %w", c.t.Describe(), err)
	}
	names := make(map[string]string, len(ss.Items))
	for _, s := range ss.Items {
		names[s.ID] = s.Spec.Name
	}
	for _, t := range live {
		ref := TaskNetworkRef{ID: t.ID, ServiceID: t.ServiceID, ServiceName: names[t.ServiceID], NodeID: t.NodeID, State: string(t.Status.State), Networks: []string{}}
		for _, a := range t.NetworksAttachments {
			if id := a.Network.ID; id != "" && !slices.Contains(ref.Networks, id) {
				ref.Networks = append(ref.Networks, id)
			}
		}
		for _, id := range networkTargets(t.Spec.Networks, idOf) {
			if !slices.Contains(ref.Networks, id) {
				ref.Networks = append(ref.Networks, id)
			}
		}
		refs = append(refs, ref)
	}
	slices.SortFunc(refs, func(a, b TaskNetworkRef) int { return cmp.Compare(a.ID, b.ID) })
	return refs, nil
}
