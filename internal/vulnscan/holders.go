// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"cmp"
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/stacks"
)

// Snapshotter reads an environment's lists through its nodes; *envs.Aggregator is one.
type Snapshotter interface {
	Snapshot(ctx context.Context, envID string) (envs.Aggregate, envs.Health, error)
}

// FreshSnapshotter is a Snapshotter that can drop what it has cached and ask the nodes again now; *envs.Aggregator is
// one.
type FreshSnapshotter interface {
	FreshSnapshot(ctx context.Context, envID string) (envs.Aggregate, envs.Health, error)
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

var (
	_ Snapshotter      = (*envs.Aggregator)(nil)
	_ FreshSnapshotter = (*envs.Aggregator)(nil)
	_ EnvInputs        = (*envs.Service)(nil)
)

// Bounds of the identity reads (T-32-20): at most four engines are asked at once, each
// read gets ten seconds, and the cache holds at most 50,000 identities.
const (
	identityReadLimit  = 4
	identityReadTime   = 10 * time.Second
	maxIdentityEntries = 50000
)

// aggIdentity reads an image's identity through the environment aggregator's route to one
// node's engine.
type aggIdentity struct{ agg *envs.Aggregator }

// NewIdentityReader returns the IdentityReader that asks a node's engine through the
// aggregator. The platform it returns is os/arch[/variant] with the architecture named by
// dockerx.OCIArch, so it matches the platform string the scan export carries.
func NewIdentityReader(agg *envs.Aggregator) IdentityReader { return aggIdentity{agg: agg} }

func (r aggIdentity) Identity(ctx context.Context, envID, nodeID, imageID string) (dockerx.ImageIdentity, error) {
	var id dockerx.ImageIdentity
	err := r.agg.OnNode(ctx, envID, nodeID, func(c *dockerx.Client) error {
		var err error
		id, err = c.ImageIdentity(ctx, imageID)
		return err
	})
	return id, err
}

// roleManager is the role of a swarm manager; any other role reads as a worker.
const roleManager = "manager"

// HolderSource computes the holders of an environment's images (D-06, D-04a). It keeps
// nothing that is stored: what exists and where comes from the live snapshots every time.
//
// Reading an image's identity costs a call to the node's engine, and an image ID's content
// never changes, so identities are cached by (environment, node, image ID). An environment's
// entries that its latest Holders call did not see are dropped. A HolderSource must not be
// copied after first use.
type HolderSource struct {
	Snaps    Snapshotter
	Inputs   EnvInputs
	Identity IdentityReader
	Now      func() time.Time
	Log      *slog.Logger

	// cacheMax is the identity cache's bound; zero reads as maxIdentityEntries.
	cacheMax int

	mu    sync.Mutex
	cache map[string]map[nodeImage]dockerx.ImageIdentity
	size  int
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

// swarmServiceLabel is the label that names the swarm service of a container.
const swarmServiceLabel = "com.docker.swarm.service.name"

// Holders returns one Holder per image on each node of the environment, in the order of
// node and then image ID. An environment with no images gives none and no error; an
// environment that cannot be read gives the snapshot's error. It is HoldersComplete
// without the flag.
func (s *HolderSource) Holders(ctx context.Context, envID string) ([]Holder, error) {
	hs, _, err := s.HoldersComplete(ctx, envID)
	return hs, err
}

// HoldersFresh is Holders after the nodes were asked again now, when the snapshotter can, so an image a pull just put on a
// node is listed and not missed because a snapshot a few seconds old was reused. When the nodes cannot be asked it reads as
// Holders does.
func (s *HolderSource) HoldersFresh(ctx context.Context, envID string) ([]Holder, error) {
	if f, ok := s.Snaps.(FreshSnapshotter); ok {
		// Its error is not needed: Holders reads the snapshot again and reports what it cannot read.
		_, _, _ = f.FreshSnapshot(ctx, envID)
	}
	return s.Holders(ctx, envID)
}

// HoldersComplete is Holders and also says whether the holder set is complete: true means
// "an image this set does not hold is not held anywhere in the environment". It is true
// only when the environment's health is online and no expected node is unreachable or not
// reporting; a degraded environment, a missing node or a snapshot error is never complete.
// The ledger relies on it to deactivate identities only (research Pitfall 2), never to decide
// when a baseline closes, which is the first ended pass whatever this flag says (D-16a).
func (s *HolderSource) HoldersComplete(ctx context.Context, envID string) ([]Holder, bool, error) {
	agg, health, err := s.Snaps.Snapshot(ctx, envID)
	if err != nil {
		return nil, false, err
	}
	complete := health.State == envs.StateOnline && len(agg.NotReporting) == 0 && len(agg.Unreachable) == 0
	if len(agg.Images) == 0 {
		return []Holder{}, complete, nil
	}
	in, err := s.Inputs.Input(ctx, envID, s.now())
	if err != nil {
		return nil, false, err
	}

	used := map[nodeImage]bool{}
	stackSets := map[nodeImage]map[string]bool{}
	boxes := map[nodeImage][]HolderContainer{}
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
		boxes[k] = append(boxes[k], HolderContainer{ID: c.ID, Name: c.Name, Service: c.Labels[swarmServiceLabel], Stack: name, NodeID: c.NodeID})
		if name != "" {
			if stackSets[k] == nil {
				stackSets[k] = map[string]bool{}
			}
			stackSets[k][name] = true
		}
	}

	ids, err := s.identities(ctx, envID, agg.Images)
	if err != nil {
		return nil, false, err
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
			switch {
			case h.Local:
				h.AgentID = ""
			case ag.Connected:
				// Copied as the probe reported it, empty included: an unknown store kind
				// is never filled in (D-04, D-04a).
				h.StoreKind = ag.Target.Probe.StoreKind
				h.EngineAPI = ag.Target.Probe.APIVersion
			}
		}
		k := nodeImage{img.NodeID, img.ID}
		h.Used = used[k]
		h.Stacks = sortedKeys(stackSets[k])
		h.Containers = sortedContainers(boxes[k])
		h.Names = namesOf(img)
		if id, ok := ids[k]; ok {
			h.Platform = id.Platform
			h.Hint = HintOf(id.Platform, id.Layers)
		}
		out = append(out, h)
	}
	slices.SortStableFunc(out, func(a, b Holder) int {
		return cmp.Or(cmp.Compare(a.NodeID, b.NodeID), cmp.Compare(a.InspectID, b.InspectID))
	})
	return out, complete, nil
}

// sortedContainers returns the containers by name and then ID, never nil.
func sortedContainers(cs []HolderContainer) []HolderContainer {
	out := slices.Clone(cs)
	if out == nil {
		out = []HolderContainer{}
	}
	slices.SortFunc(out, func(a, b HolderContainer) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID))
	})
	return out
}

// identities returns the identity of every image row that could be read, from the cache or
// from the node's engine. A read that fails is logged, left out of the answer and not cached,
// so the next call asks again. The environment's cache entries that these rows do not name
// are dropped. It fails only when ctx is done.
func (s *HolderSource) identities(ctx context.Context, envID string, rows []envs.ImageRow) (map[nodeImage]dockerx.ImageIdentity, error) {
	seen := make(map[nodeImage]bool, len(rows))
	var missing []nodeImage
	got := make(map[nodeImage]dockerx.ImageIdentity, len(rows))

	s.mu.Lock()
	for _, r := range rows {
		k := nodeImage{r.NodeID, r.ID}
		if seen[k] {
			continue
		}
		seen[k] = true
		if id, ok := s.cache[envID][k]; ok {
			got[k] = id
		} else {
			missing = append(missing, k)
		}
	}
	s.mu.Unlock()

	reads := make([]*dockerx.ImageIdentity, len(missing))
	var g errgroup.Group
	g.SetLimit(identityReadLimit)
	for i, k := range missing {
		g.Go(func() error {
			rctx, cancel := context.WithTimeout(ctx, identityReadTime)
			defer cancel()
			id, err := s.Identity.Identity(rctx, envID, k.node, k.image)
			if err != nil {
				s.log().Warn("read image identity", "env", envID, "node", k.node, "image", k.image, "err", err)
				return nil
			}
			reads[i] = &id
			return nil
		})
	}
	_ = g.Wait() // no read returns an error: each outcome is in its slot
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	limit := s.cacheMax
	if limit <= 0 {
		limit = maxIdentityEntries
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cache == nil {
		s.cache = map[string]map[nodeImage]dockerx.ImageIdentity{}
	}
	env := s.cache[envID]
	for k := range env {
		if !seen[k] {
			delete(env, k)
			s.size--
		}
	}
	if env == nil {
		env = map[nodeImage]dockerx.ImageIdentity{}
		s.cache[envID] = env
	}
	for i, k := range missing {
		if reads[i] == nil {
			continue
		}
		got[k] = *reads[i]
		// A concurrent Holders call may have stored this entry while it was being read: it is counted once.
		if _, had := env[k]; !had && s.size < limit {
			env[k] = *reads[i]
			s.size++
		}
	}
	if len(env) == 0 {
		delete(s.cache, envID)
	}
	return got, nil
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
