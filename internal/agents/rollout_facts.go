// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package agents

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/distribution/reference"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/proto/wire"
)

const (
	// factsReadLimit is how long the reads of one environment's engines for a rollout may take together. An engine that
	// accepts a call and never answers would else hold the rollout's pass, and with it every time limit.
	factsReadLimit = 10 * time.Second
	// The labels of the agent's container and service, and of the helper that replaces a standalone agent's container.
	labelAgent  = "tierplan.agent"
	labelHelper = "tierplan.agent.helper"
)

// EngineReader is the way to an environment's engines for reading what the agents run.
type EngineReader interface {
	// ClusterRead runs a read-only fn on a manager, and may repeat it on another.
	ClusterRead(ctx context.Context, envID string, fn func(*dockerx.Client) error) error
	// OnNode runs a read-only fn on one node, named by its agent ID.
	OnNode(ctx context.Context, envID, nodeID string, fn func(*dockerx.Client) error) error
}

// WithEngine sets the way to the engines. Without one the agents' service and containers are not known. Call it before
// use.
func (u *Updater) WithEngine(e EngineReader) *Updater {
	u.engine = e
	return u
}

// AgentFacts is what a rollout reads of the agents of an environment: every agent on record as active, with what its
// connection says, and for a swarm the agent service, read through a connected manager, or for a standalone host the
// agent's container. It writes nothing. An engine that cannot be read leaves its part unknown and is no error; an
// environment that is not an agent environment is ErrEnvironmentNotFound, which is rollout.ErrRemoved too.
func (u *Updater) AgentFacts(ctx context.Context, envID string) (rollout.AgentFacts, error) {
	var none rollout.AgentFacts
	auto, err := u.svc.AutoUpdate(ctx, envID)
	if errors.Is(err, ErrEnvironmentNotFound) {
		return none, fmt.Errorf("%w: %w", rollout.ErrRemoved, err)
	}
	if err != nil {
		return none, err
	}
	rows, err := u.svc.st.RQ.ListAgentsByEnv(ctx, envID)
	if err != nil {
		return none, fmt.Errorf("list the agents: %w", err)
	}
	connected := u.hub.Connected(envID)
	swarm, err := u.swarmEnvironment(ctx, envID, connected)
	if err != nil {
		return none, err
	}
	f := rollout.AgentFacts{Swarm: swarm, AutoUpdateOff: !auto, Service: rollout.ServiceFacts{Update: rollout.UpdateNone}}
	seen := map[string]time.Time{} // by agent ID
	for _, r := range rows {
		if r.Status != "active" {
			continue
		}
		a := rollout.AgentFact{ID: r.ID, Name: r.Name, SwarmNodeID: r.SwarmNodeID.String, Version: r.AgentVersion}
		if i := slices.IndexFunc(connected, func(c Agent) bool { return c.ID == r.ID }); i >= 0 {
			c := connected[i]
			a.Connected, a.Version, a.SelfUpdate, a.ScannerDigest = true, c.Version, c.SelfUpdate, c.ScannerDigest
		}
		st := u.State(r.ID)
		a.Update, a.UpdateReason = st.State, st.Reason
		if r.LastSeenAt.Valid {
			seen[r.ID] = time.Unix(0, r.LastSeenAt.Int64).UTC()
		}
		f.Agents = append(f.Agents, a)
	}
	if u.engine == nil {
		return f, nil
	}
	read, cancel := context.WithTimeout(ctx, factsReadLimit)
	defer cancel()
	if swarm {
		if _, ok := u.pickManager(envID, connected); ok {
			u.readService(read, envID, seen, &f)
		}
	} else {
		for i := range f.Agents {
			if f.Agents[i].Connected {
				u.readContainer(read, envID, &f.Agents[i])
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return none, err
	}
	return f, nil
}

// readContainer fills the image of a standalone host's agent container.
func (u *Updater) readContainer(ctx context.Context, envID string, a *rollout.AgentFact) {
	var image, digest string
	err := u.engine.OnNode(ctx, envID, a.ID, func(c *dockerx.Client) error {
		rows, err := c.ContainersWithLabel(ctx, labelAgent, "true")
		if err != nil {
			return err
		}
		row, ok := agentContainer(rows)
		if !ok {
			return nil
		}
		image, digest, err = containerImage(ctx, c, row.ID)
		return err
	})
	if err != nil {
		u.log.Debug("could not read the image of an agent's container", "environment_id", envID, "agent_id", a.ID, "error", err)
		return
	}
	a.Image, a.Digest = image, digest
}

// agentContainer is the agent's container among those with its label: the one that runs, or the only one. A helper is
// not an agent. Two that could each be it answer none, so that no other image is recorded as the agent's.
func agentContainer(rows []dockerx.ContainerRow) (dockerx.ContainerRow, bool) {
	rows = slices.DeleteFunc(slices.Clone(rows), func(r dockerx.ContainerRow) bool { return r.Labels[labelHelper] == "true" })
	if len(rows) > 1 {
		rows = slices.DeleteFunc(rows, func(r dockerx.ContainerRow) bool { return r.State != "running" })
	}
	if len(rows) != 1 {
		return dockerx.ContainerRow{}, false
	}
	return rows[0], true
}

// containerImage is the image a container was made from, as written, and the digest of it: the one the reference names,
// else the one its image has in the reference's repository, "" when it has none.
func containerImage(ctx context.Context, c *dockerx.Client, id string) (image, digest string, err error) {
	det, err := c.ContainerInspectFull(ctx, id)
	if err != nil || det.Config == nil {
		return "", "", err
	}
	image = det.Config.Image
	named, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		return image, "", nil // an image ID, which names no repository to look a digest up in
	}
	if canonical, ok := named.(reference.Canonical); ok {
		return image, canonical.Digest().String(), nil
	}
	img, _, err := c.ImageDetail(ctx, det.Image)
	if dockerx.IsNotFound(err) {
		return image, "", nil
	}
	if err != nil {
		return "", "", err
	}
	for _, rd := range img.RepoDigests {
		repository, d, ok := strings.Cut(rd, "@")
		if other, err := reference.ParseNormalizedNamed(repository); ok && err == nil && other.Name() == named.Name() {
			return image, d, nil
		}
	}
	return image, "", nil
}

// readService fills the swarm's agent service, found by its label. None, or more than one, leaves it unknown.
func (u *Updater) readService(ctx context.Context, envID string, seen map[string]time.Time, f *rollout.AgentFacts) {
	var (
		svc   rollout.ServiceFacts
		tasks []dockerx.TaskRow
		found bool
	)
	err := u.engine.ClusterRead(ctx, envID, func(c *dockerx.Client) error {
		found = false // the read may be repeated on another manager
		services, err := c.ServicesWithLabel(ctx, labelAgent, "true")
		if err != nil || len(services) != 1 {
			return err
		}
		d := services[0]
		if tasks, err = c.Tasks(ctx, dockerx.TaskFilter{ServiceIDs: []string{d.ID}}); err != nil {
			return err
		}
		nodes, err := c.SwarmNodes(ctx)
		if err != nil {
			return err
		}
		svc = rollout.ServiceFacts{ID: d.ID, Name: d.Name, Version: d.Version, Image: d.Image, Update: rollout.UpdateNone}
		_, svc.Digest, _ = strings.Cut(d.Image, "@")
		var away []dockerx.NodeRow
		out := map[string]bool{}
		for _, n := range nodes {
			if n.State != "ready" || n.Availability != "active" {
				away, out[n.ID] = append(away, n), true
			}
		}
		var facts []rollout.TaskFact
		for _, t := range tasks { // newest first
			if !out[t.NodeID] {
				facts = append(facts, rollout.SwarmTask(t.NodeID, t.Image, t.State, t.DesiredState, t.Err, t.ContainerID != ""))
			}
		}
		svc.Tasks = rollout.NodeTasks(facts)
		if s := d.UpdateStatus; s != nil {
			svc.Update = rollout.BorneOut(rollout.UpdateStateOf(s.State), d.Image, svc.Tasks)
		}
		svc.Nodes = agentNodes(f.Agents, seen, away)
		found = true
		return nil
	})
	if err != nil || !found {
		if err != nil {
			u.log.Debug("could not read the agent service", "environment_id", envID, "error", err)
		}
		return
	}
	if svc.Digest == "" {
		svc.Digest = u.runningDigest(ctx, envID, svc.Image, tasks, f.Agents)
	}
	f.ServiceKnown, f.Service = true, svc
}

// runningDigest is the digest of the image that a running task of image has, asked of the agent on its node, "" when no
// such node can be asked. A spec that names no digest says no more about what runs.
func (u *Updater) runningDigest(ctx context.Context, envID, image string, tasks []dockerx.TaskRow, agents []rollout.AgentFact) string {
	for _, t := range tasks {
		if t.State != "running" || t.ContainerID == "" || t.Image != image {
			continue
		}
		i := slices.IndexFunc(agents, func(a rollout.AgentFact) bool { return a.Connected && a.SwarmNodeID == t.NodeID })
		if i < 0 {
			continue
		}
		var digest string
		err := u.engine.OnNode(ctx, envID, agents[i].ID, func(c *dockerx.Client) (err error) {
			_, digest, err = containerImage(ctx, c, t.ContainerID)
			return err
		})
		if err != nil {
			u.log.Debug("could not read the image of an agent's task", "environment_id", envID, "agent_id", agents[i].ID, "error", err)
			continue
		}
		return digest
	}
	return ""
}

// agentNodes are the nodes of the agent service: one for each agent on record, which is healthy when it is connected
// (D-41), and each node that is away without one.
func agentNodes(agents []rollout.AgentFact, seen map[string]time.Time, away []dockerx.NodeRow) []rollout.NodeFact {
	left := map[string]bool{} // the swarm node IDs that are away
	for _, n := range away {
		left[n.ID] = true
	}
	var out []rollout.NodeFact
	for _, a := range agents {
		out = append(out, rollout.NodeFact{
			ID: a.ID, SwarmNodeID: a.SwarmNodeID, Name: a.Name, Connected: a.Connected, Version: a.Version,
			Ready: a.Connected, LastSeen: seen[a.ID], Away: left[a.SwarmNodeID],
		})
		delete(left, a.SwarmNodeID)
	}
	for _, n := range away {
		if left[n.ID] {
			out = append(out, rollout.NodeFact{SwarmNodeID: n.ID, Name: n.Hostname, Away: true})
		}
	}
	return out
}

// Swarm says whether the environment's agents are those of a swarm, which a rollout takes as one part. An environment
// that is gone is taken as one part too, whose facts then say so.
func (u *Updater) Swarm(ctx context.Context, envID string) (bool, error) {
	swarm, err := u.swarmEnvironment(ctx, envID, u.hub.Connected(envID))
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	return swarm, err
}

// Outside is why a server of target cannot bring an agent of version up to it: the version is outside its window, or it
// cannot be compared, or it is not behind the target, so that the updater would send it nothing, or the agent is too old to
// understand the update message. "" says that it can, or that it has target already, and also that target is no release,
// which nothing is compared with.
func (u *Updater) Outside(target, version string) rollout.Reason {
	if _, ok := tunnel.ParseVersion(target); !ok {
		return ""
	}
	v, ok := tunnel.ParseVersion(version)
	if !ok {
		return rollout.ReasonVersionWindow
	}
	other := strings.TrimPrefix(version, "v") != strings.TrimPrefix(target, "v")
	if inWindow, _, _ := tunnel.Compatible(target, version, wire.ProtoVersion); !inWindow || (other && !tunnel.Behind(target, version)) {
		return rollout.ReasonVersionWindow
	}
	if versionLess(v, minSelfUpdate) {
		return rollout.ReasonTooOld
	}
	return ""
}

var _ rollout.AgentPort = (*Updater)(nil)
