// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"cmp"
	"context"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/stacks"
)

// Snapshotter reads an environment's lists through its nodes; *envs.Aggregator is one.
type Snapshotter interface {
	Snapshot(ctx context.Context, envID string) (envs.Aggregate, envs.Health, error)
}

// EnvInputs reads what an environment's rollup decides from: its agents and the live
// view of each; *envs.Service is one.
type EnvInputs interface {
	Input(ctx context.Context, envID string, now time.Time) (envs.RollupInput, error)
}

// IdentityReader reads one image's identity from the engine of one node.
type IdentityReader interface {
	Identity(ctx context.Context, envID, nodeID, imageID string) (dockerx.ImageIdentity, error)
}

// roleManager is the role of a swarm manager; any other role reads as a worker.
const roleManager = "manager"

// HolderSource computes the holders of an environment's images (D-06, D-04a). It keeps
// nothing that is stored: what exists and where comes from the live snapshots every time.
type HolderSource struct {
	Snaps    Snapshotter
	Inputs   EnvInputs
	Identity IdentityReader
	Now      func() time.Time
	Log      *slog.Logger
}

func (s *HolderSource) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *HolderSource) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

// nodeImage names one image on one node.
type nodeImage struct{ node, image string }

// Holders returns one Holder per image on each node of the environment, in the order of
// node and then image ID. An environment with no images gives none and no error; an
// environment that cannot be read gives the snapshot's error.
func (s *HolderSource) Holders(ctx context.Context, envID string) ([]Holder, error) {
	agg, _, err := s.Snaps.Snapshot(ctx, envID)
	if err != nil {
		return nil, err
	}
	if len(agg.Images) == 0 {
		return []Holder{}, nil
	}
	in, err := s.Inputs.Input(ctx, envID, s.now())
	if err != nil {
		return nil, err
	}

	used := map[nodeImage]bool{}
	stackSets := map[nodeImage]map[string]bool{}
	for _, c := range agg.Containers {
		if strings.EqualFold(c.State, "dead") {
			continue
		}
		k := nodeImage{c.NodeID, c.ImageID}
		used[k] = true
		name := c.Labels[stacks.LabelSwarmNamespace]
		if name == "" {
			name = c.Labels[stacks.LabelComposeProject]
		}
		if name != "" {
			if stackSets[k] == nil {
				stackSets[k] = map[string]bool{}
			}
			stackSets[k][name] = true
		}
	}

	out := make([]Holder, 0, len(agg.Images))
	for _, img := range agg.Images {
		h := Holder{EnvID: envID, NodeID: img.NodeID, InspectID: img.ID, Role: roleOf(agg, in, img.NodeID)}
		if in.Kind == envs.KindLocal {
			h.Local = true
		}
		if ag, ok := agentFor(in, img.NodeID); ok {
			h.AgentID, h.Connected, h.Revoked = ag.ID, ag.Connected, ag.Revoked
			h.Local = h.Local || ag.Socket
			if h.Local {
				h.AgentID = ""
			} else {
				h.StoreKind = ag.Target.Probe.StoreKind
			}
		}
		k := nodeImage{img.NodeID, img.ID}
		h.Used = used[k]
		h.Stacks = sortedKeys(stackSets[k])
		h.Names = namesOf(img)
		if id, err := s.Identity.Identity(ctx, envID, img.NodeID, img.ID); err != nil {
			s.log().Warn("read image identity", "env", envID, "node", img.NodeID, "image", img.ID, "err", err)
		} else {
			h.Platform = id.Platform
			h.Hint = HintOf(id.Platform, id.Layers)
		}
		out = append(out, h)
	}
	slices.SortStableFunc(out, func(a, b Holder) int {
		return cmp.Or(cmp.Compare(a.NodeID, b.NodeID), cmp.Compare(a.InspectID, b.InspectID))
	})
	return out, nil
}

// agentFor finds the agent view that reaches a node: the node ID is the agent's ID (a swarm
// node, a standalone host) or the folded socket's target key. A node named by the
// environment's own ID (the single node of a standalone environment read without a
// matching agent) is reached by the environment's agent that is not revoked, else by its
// first agent.
func agentFor(in envs.RollupInput, nodeID string) (envs.AgentView, bool) {
	for _, a := range in.Agents {
		if a.ID == nodeID {
			return a, true
		}
	}
	if nodeID != in.EnvID || in.Kind == envs.KindLocal {
		return envs.AgentView{}, false
	}
	var first *envs.AgentView
	for i, a := range in.Agents {
		switch {
		case a.Socket:
		case !a.Revoked:
			return a, true
		case first == nil:
			first = &in.Agents[i]
		}
	}
	if first != nil {
		return *first, true
	}
	return envs.AgentView{}, false
}

// roleOf is the node's role: the one its aggregate names, else its agent's.
func roleOf(agg envs.Aggregate, in envs.RollupInput, nodeID string) string {
	role := ""
	for _, n := range agg.Nodes {
		if n.ID == nodeID {
			role = n.Role
			break
		}
	}
	if role == "" {
		if a, ok := agentFor(in, nodeID); ok {
			role = a.Role
		}
	}
	if role == roleManager {
		return roleManager
	}
	return "worker"
}

// namesOf are the names an image goes by, tags first and then digests, without the
// placeholders an engine lists for an image that has none.
func namesOf(img envs.ImageRow) []string {
	names := []string{}
	for _, n := range slices.Concat(img.RepoTags, img.RepoDigests) {
		if n != "" && !strings.HasPrefix(n, "<none>") {
			names = append(names, n)
		}
	}
	return names
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
