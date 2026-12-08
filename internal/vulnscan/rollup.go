// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"cmp"
	"context"
	"slices"

	"github.com/ianglennon/tierplan/internal/vulns"
)

// The roll-ups of an environment's verdicts by stack, swarm service and container (D-19): what Phase 34's badges draw.
// Each sums the verdict summaries of the distinct images its group uses, so an image three containers of a service
// share counts once for that service.

// The kinds of a Rollup.
const (
	RollupStack     = "stack"
	RollupService   = "service"
	RollupContainer = "container"
)

// Rollup is the verdicts of the images one stack, service or container uses.
type Rollup struct {
	// Kind is one of the Rollup constants.
	Kind string
	// Name is the stack or service name, or the container's name.
	Name string
	// ID is the container ID, empty for a stack or a service.
	ID string
	// NodeID is the node of a container, empty for a stack or a service.
	NodeID string
	// Summary sums the summaries of the group's images that have a usable result; WorstTenths is the highest of them.
	Summary vulns.Summary
	// Images is how many distinct images the group uses, Unscanned how many of them have no usable result: no scanned
	// result, or one whose source was revoked.
	Images, Unscanned int
}

// EnvRollups are the roll-ups of one environment, each list ordered by name and then ID and never nil.
type EnvRollups struct {
	Thresholds                   vulns.Thresholds
	Stacks, Services, Containers []Rollup
}

// groupKey identifies one group of a kind.
type groupKey struct{ name, id, node string }

// rollGroup is one roll-up under construction with the images it has seen.
type rollGroup struct {
	Rollup
	seen map[int]bool
}

// rollGrouper collects the groups of one kind.
type rollGrouper struct {
	kind   string
	groups map[groupKey]*rollGroup
}

func newRollGrouper(kind string) *rollGrouper {
	return &rollGrouper{kind: kind, groups: map[groupKey]*rollGroup{}}
}

// add counts the image at index i, whose state is img, once for the group of k.
func (g *rollGrouper) add(k groupKey, i int, img ImageState) {
	gr := g.groups[k]
	if gr == nil {
		gr = &rollGroup{Rollup: Rollup{Kind: g.kind, Name: k.name, ID: k.id, NodeID: k.node}, seen: map[int]bool{}}
		g.groups[k] = gr
	}
	if gr.seen[i] {
		return
	}
	gr.seen[i] = true
	gr.Images++
	if !usable(img) {
		gr.Unscanned++
		return
	}
	gr.Summary.Add(img.Verdict.Summary)
}

// list is the groups ordered by name, then ID, then node; never nil.
func (g *rollGrouper) list() []Rollup {
	out := make([]Rollup, 0, len(g.groups))
	for _, gr := range g.groups {
		out = append(out, gr.Rollup)
	}
	slices.SortFunc(out, func(a, b Rollup) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID), cmp.Compare(a.NodeID, b.NodeID))
	})
	return out
}

// usable is true when the image has a verdict and its result's source is not revoked.
func usable(img ImageState) bool {
	return img.Verdict != nil && img.State != ImageSourceRevoked
}

// RollUp groups the images of one environment by the stacks that use them, the swarm services whose containers use them
// and the containers that use them, and sums each group's verdicts (D-19). An image with no usable result adds to
// Unscanned and nothing else.
func RollUp(images []ImageState, t vulns.Thresholds) EnvRollups {
	stacks, services, containers := newRollGrouper(RollupStack), newRollGrouper(RollupService), newRollGrouper(RollupContainer)
	for i, img := range images {
		for _, name := range img.Stacks {
			stacks.add(groupKey{name: name}, i, img)
		}
		for _, c := range img.Containers {
			if c.Service != "" {
				services.add(groupKey{name: c.Service}, i, img)
			}
			containers.add(groupKey{name: c.Name, id: c.ID, node: c.NodeID}, i, img)
		}
	}
	return EnvRollups{Thresholds: t, Stacks: stacks.list(), Services: services.list(), Containers: containers.list()}
}

// Rollups are the roll-ups of envID's images under its thresholds and active ignores, from one view of the images and one
// read of the rules.
func (v *Viewer) Rollups(ctx context.Context, envID string) (EnvRollups, error) {
	rules, err := v.Rules(ctx, envID)
	if err != nil {
		return EnvRollups{}, err
	}
	images, err := v.viewUnder(ctx, envID, rules)
	if err != nil {
		return EnvRollups{}, err
	}
	return RollUp(images, rules.Thresholds), nil
}
