// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/stackops"
)

// Where the gate scans an image that is on no node yet (D-11, D-12, D-13): a swarm deploy, or a service update with no
// task to read the image from. The platforms the service can run on come from its placement constraints, one node is
// chosen for each, the image is pulled there with the deploy's own credential when no node of that platform holds it,
// and the scan then goes the way it does for an image the deploy put on a node.

// placement is where one platform of an image is scanned.
type placement struct {
	// platform is os/arch, with no variant: the platform of the nodes it is for.
	platform string
	// node is the chosen node: NodeRef.ID is the ID WriteOnNode and a holder's NodeID use, and the ID of its agent.
	node envs.NodeRef
	// pull says no node of the platform holds the image, so it is pulled on node first.
	pull bool
	// code is why no node can scan the platform, empty when node is set.
	code string
}

// osArch is the os/arch of a platform written os/arch[/variant], lower case, or "" when it does not have both.
func osArch(platform string) string {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(platform)), "/")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return ""
	}
	return parts[0] + "/" + parts[1]
}

// nodePlatform is the os/arch a swarm node runs, or "" when it has not said its architecture. The variant of an ARM
// node is left out, as it is for an image's platforms (arm64 with and without v8 is one platform).
func nodePlatform(row dockerx.NodeRow, ref envs.NodeRef) string {
	osName := strings.ToLower(strings.TrimSpace(row.OS))
	if osName == "" {
		osName = "linux"
	}
	arch := dockerx.OCIArch(row.Arch)
	if arch == "" {
		arch = ref.Arch
	}
	arch, _, _ = strings.Cut(arch, "/")
	if arch == "" {
		return ""
	}
	return osName + "/" + arch
}

// scansInFlight is how many scans each agent runs now, by agent ID.
func (s *Service) scansInFlight() map[string]int {
	s.queue.mu.Lock()
	defer s.queue.mu.Unlock()
	return s.queue.loadLocked().PerAgent
}

// canScan reports whether the node's agent can take a scan now, by the filter the planner places scans with, so the
// two cannot drift.
func (run *gateRun) canScan(nodeID string) bool {
	if run.g.Service == nil {
		return false
	}
	cands, _ := filterHolders([]Holder{{AgentID: nodeID, NodeID: nodeID, Connected: true}}, nil, run.g.Service.factsOf)
	return len(cands) > 0
}

// placed scans an image that is on no node: a local image on the manager, any other where its placement constraints
// let it run.
func (run *gateRun) placed(ctx context.Context, img stackops.GateImage) {
	match, err := holderMatcher(ScanScope{Image: img.Ref})
	if err != nil {
		run.endImage(img, "", CodeInvalidRequest)
		return
	}
	if img.Local {
		// An image built on the manager is on the manager and nowhere else; there is nothing to pull it from (A4).
		id := ""
		if run.g.Nodes != nil {
			id, _ = run.g.Nodes.ManagerNodeID(ctx, run.env)
		}
		if id == "" {
			run.endImage(img, "", ReasonNoCapableHolder)
			return
		}
		run.onNodes(ctx, img, []string{id}, false)
		return
	}

	plan, code := run.place(ctx, img, match)
	if len(plan) == 0 {
		switch {
		case run.parent.Err() != nil:
		case run.timedOut.Load():
			run.endImage(img, "", CodeGateTimeout)
		default:
			run.endImage(img, "", code)
		}
		return
	}
	multi := len(plan) > 1
	for i, pl := range plan {
		if run.parent.Err() != nil {
			return
		}
		if run.timedOut.Load() {
			for _, rest := range plan[i:] {
				run.endRow(img, rest.platform, multi, CodeGateTimeout)
			}
			return
		}
		run.placeOne(ctx, img, match, pl, multi)
	}
}

// placeOne pulls the image on the platform's node when it must be, then finds its content there and gives the platform's
// row its waits. The row names the node before the pull and shows it as pulling. A pull that fails ends the row warned
// with pull_failed and adds nothing to the ledger.
func (run *gateRun) placeOne(ctx context.Context, img stackops.GateImage, match func(Holder) bool, pl placement, multi bool) {
	row := run.newRow(img, pl.platform, multi)
	run.rows = append(run.rows, row)
	if pl.code != "" {
		run.fail(row, pl.code)
		return
	}
	if pl.node.Name != "" {
		row.res[rkNode] = pl.node.Name
	}
	if pl.pull {
		if run.req.Pull == nil {
			run.fail(row, ReasonNoCapableHolder)
			return
		}
		row.res[rkPhase] = gatePhasePulling
		run.addNow(row)
		pulled, err := run.req.Pull(ctx, pl.node.ID, img.Ref)
		if pulled {
			run.pulled = append(run.pulled, stackops.PulledImage{NodeID: pl.node.ID, Ref: img.Ref})
		}
		switch {
		case err == nil:
		case run.parent.Err() != nil:
			return
		case run.timedOut.Load():
			run.fail(row, CodeGateTimeout)
			return
		default:
			run.g.log().Warn("the scan gate could not pull an image to scan it", "environment_id", run.env, "node", pl.node.ID, "image", img.Ref, "err", err)
			run.fail(row, CodePullFailed)
			return
		}
		row.res[rkPhase] = gatePhaseWaiting
		run.push(row)
		// The pull made the node's snapshot stale, so the holders are read again: the key comes from the new holder (or its
		// hint, whose key the outcome names).
		if fresh, err := run.g.Holders.Holders(ctx, run.env); err == nil {
			run.holders = fresh
		}
	}
	groups := run.group(ctx, func(h Holder) bool { return match(h) && osArch(h.Platform) == pl.platform }, []string{pl.node.ID})
	if len(groups) == 0 {
		run.fail(row, ReasonNoCapableHolder)
		return
	}
	// The key's platform is the holder's, with its variant when it has one.
	row.res[rkPlatform] = groups[0].platform
	run.fillRow(ctx, row, groups, img.Ref)
}

// place chooses the platforms an image is scanned for and the node of each (D-11, D-12). It returns no placement and a
// reason when the nodes cannot be read or no node can run the service at all.
func (run *gateRun) place(ctx context.Context, img stackops.GateImage, match func(Holder) bool) ([]placement, string) {
	g := run.g
	if g.Nodes == nil || g.Clusters == nil {
		return nil, ReasonNoCapableHolder
	}
	targets, err := g.Nodes.SwarmNodeTargets(ctx, run.env)
	if err != nil {
		if ctx.Err() == nil {
			g.log().Warn("the scan gate could not list the nodes it reaches", "environment_id", run.env, "err", err)
		}
		return nil, ReasonNoCapableHolder
	}
	var rows []dockerx.NodeRow
	if err := g.Clusters.ClusterRead(ctx, run.env, func(c *dockerx.Client) error {
		var err error
		rows, err = c.SwarmNodes(ctx)
		return err
	}); err != nil {
		if ctx.Err() == nil {
			g.log().Warn("the scan gate could not read the swarm's nodes", "environment_id", run.env, "err", err)
		}
		return nil, ReasonNoCapableHolder
	}

	// Only the platforms the pin has, when they are known.
	var only map[string]bool
	for _, p := range img.Platforms {
		if oa := osArch(p); oa != "" {
			if only == nil {
				only = map[string]bool{}
			}
			only[oa] = true
		}
	}

	// The nodes the service may run on and TierPlan reaches now, by platform.
	byPlatform := map[string][]envs.NodeRef{}
	for _, row := range rows {
		if row.State != "ready" || row.Availability != "active" {
			continue
		}
		ref, reachable := targets[row.ID]
		if !reachable {
			continue
		}
		allowed, err := envs.MatchesAll(img.Constraints, envs.NodeFactsOf(row))
		if err != nil {
			return nil, CodeInvalidRequest
		}
		platform := nodePlatform(row, ref)
		if !allowed || platform == "" || (only != nil && !only[platform]) {
			continue
		}
		byPlatform[platform] = append(byPlatform[platform], ref)
	}
	if len(byPlatform) == 0 {
		return nil, ReasonNoCapableHolder
	}

	inFlight := map[string]int{}
	if g.Service != nil {
		inFlight = g.Service.scansInFlight()
	}
	if run.placedOn == nil {
		run.placedOn = map[string]int{}
	}
	least := func(nodes []envs.NodeRef) envs.NodeRef {
		return slices.MinFunc(nodes, func(a, b envs.NodeRef) int {
			return cmp.Or(
				cmp.Compare(inFlight[a.ID]+run.placedOn[a.ID], inFlight[b.ID]+run.placedOn[b.ID]),
				cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID))
		})
	}
	managerID, managerRead := "", false

	platforms := make([]string, 0, len(byPlatform))
	for p := range byPlatform {
		platforms = append(platforms, p)
	}
	slices.Sort(platforms)
	plan := make([]placement, 0, len(platforms))
	for _, platform := range platforms {
		var capable []envs.NodeRef
		for _, n := range byPlatform[platform] {
			if run.canScan(n.ID) {
				capable = append(capable, n)
			}
		}
		if len(capable) == 0 {
			plan = append(plan, placement{platform: platform, code: ReasonNoCapableHolder})
			continue
		}

		// Rule 1: a node that already holds the reference, so nothing is pulled.
		var holding []envs.NodeRef
		for _, n := range capable {
			if slices.ContainsFunc(run.holders, func(h Holder) bool {
				return h.NodeID == n.ID && match(h) && osArch(h.Platform) == platform
			}) {
				holding = append(holding, n)
			}
		}
		if len(holding) > 0 {
			n := least(holding)
			run.placedOn[n.ID]++
			plan = append(plan, placement{platform: platform, node: n})
			continue
		}

		// A pull writes to the node, which a read-only host does not allow.
		var pullable []envs.NodeRef
		for _, n := range capable {
			if !n.ReadOnly {
				pullable = append(pullable, n)
			}
		}
		if len(pullable) == 0 {
			plan = append(plan, placement{platform: platform, code: ReasonNoCapableHolder})
			continue
		}
		// Rule 2: the node writes to a swarm go through, when it is of the platform and can scan.
		if !managerRead {
			managerRead = true
			managerID, _ = g.Nodes.ManagerNodeID(ctx, run.env)
		}
		chosen := envs.NodeRef{}
		for _, n := range pullable {
			if managerID != "" && n.ID == managerID {
				chosen = n
				break
			}
		}
		// Rule 3: the node with the fewest scans in flight, then by name and ID.
		if chosen.ID == "" {
			chosen = least(pullable)
		}
		run.placedOn[chosen.ID]++
		plan = append(plan, placement{platform: platform, node: chosen, pull: true})
	}
	return plan, ""
}
