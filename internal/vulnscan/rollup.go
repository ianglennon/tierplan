// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/vulns"
)

// The roll-ups of an environment's verdicts by stack, swarm service and container (D-19), and of the environment itself: what
// Phase 34's badges draw. Each sums the verdict summaries of the distinct images its group uses, so an image three containers of a
// service share counts once for that service, and says the badge state of the group (research G1): the server decides it, the
// browser never recomputes it.

// The kinds of a Rollup.
const (
	RollupStack       = "stack"
	RollupService     = "service"
	RollupContainer   = "container"
	RollupEnvironment = "environment"
)

// Rollup is the verdicts of the images one stack, service or container uses, or of the images the containers of the whole
// environment use.
type Rollup struct {
	// Kind is one of the Rollup constants.
	Kind string
	// Name is the stack or service name, or the container's name.
	Name string
	// ID is the container ID, empty for a stack or a service.
	ID string
	// NodeID is the node of a container, empty for a stack or a service.
	NodeID string
	// Summary sums the summaries of the group's images that have a verdict, including those whose source was revoked, as the
	// image list shows them; WorstTenths is the highest of them.
	Summary vulns.Summary
	// Images is how many distinct images the group uses, Unscanned how many of them have no verdict at all.
	Images, Unscanned int
	// State is the group's badge state (one of the Badge constants) in the UI-SPEC row precedence: agent_needed when any image is,
	// then unscannable, then vulnerable when the summed notify is above 0, then failed, scanning, queued, stale_db and
	// not_scanned when any image is in that state, else clean. A group with an uncovered image never answers clean, and a local
	// environment's groups are all agent_needed.
	State string
	// Reason is why the host cannot be scanned, for agent_needed and unscannable: the first such image's reason.
	Reason string
	// Coverage counts the images by what keeps them from a clean answer; it is what the tooltip lines are made of.
	Coverage Coverage
	// FailCode is the failure code of the first failed image, NextRetry the earliest next attempt among the failed images, the zero
	// time when the next pass tries them.
	FailCode  string
	NextRetry time.Time
	// DBLevel is the worst staleness level of the DBs the group's results were matched against (envs.VulnDBLevel*), DBAgeDays the
	// largest age in whole days. Both read none and 0 in a local environment or with no verdict.
	DBLevel   string
	DBAgeDays int
	// ScannedAt is the oldest scan time among the images that have a verdict, the zero time with none.
	ScannedAt time.Time
}

// EnvRollups are the roll-ups of one environment, each list ordered by name and then ID and never nil.
type EnvRollups struct {
	Thresholds                   vulns.Thresholds
	Stacks, Services, Containers []Rollup
	// Environment is one roll-up over the distinct images at least one container uses, so its Summary.Notify is the bell's count.
	// It is always present: an environment no container uses an image of is not_scanned, a local one agent_needed.
	Environment Rollup
	// LastScanAt is the newest scan time among all the images the environment holds, the zero time when none was scanned.
	LastScanAt time.Time
}

// groupKey identifies one group of a kind.
type groupKey struct{ name, id, node string }

// rollGroup is one roll-up under construction with the images it has seen.
type rollGroup struct {
	Rollup
	seen map[int]bool
	// agentReason and unscannableReason are the first reasons seen for those two gaps.
	agentReason, unscannableReason string
}

// rollGrouper collects the groups of one kind.
type rollGrouper struct {
	kind   string
	local  bool
	at     time.Time
	groups map[groupKey]*rollGroup
}

func newRollGrouper(kind string, local bool, at time.Time) *rollGrouper {
	return &rollGrouper{kind: kind, local: local, at: at, groups: map[groupKey]*rollGroup{}}
}

// group returns the group of k, made when it is the first use.
func (g *rollGrouper) group(k groupKey) *rollGroup {
	gr := g.groups[k]
	if gr == nil {
		gr = &rollGroup{Rollup: Rollup{Kind: g.kind, Name: k.name, ID: k.id, NodeID: k.node, DBLevel: envs.VulnDBLevelNone}, seen: map[int]bool{}}
		g.groups[k] = gr
	}
	return gr
}

// add counts the image at index i, whose state is img, once for the group of k.
func (g *rollGrouper) add(k groupKey, i int, img ImageState) {
	gr := g.group(k)
	if gr.seen[i] {
		return
	}
	gr.seen[i] = true
	gr.Images++
	gap, reason := imageGap(img, g.local, g.at)
	gr.cover(img, gap, reason)
	if img.Verdict == nil {
		gr.Unscanned++
		return
	}
	// An image that has a verdict is summed whatever its state, a revoked source included, as the image list shows it (G7).
	gr.Summary.Add(img.Verdict.Summary)
	if !img.ScannedAt.IsZero() && (gr.ScannedAt.IsZero() || img.ScannedAt.Before(gr.ScannedAt)) {
		gr.ScannedAt = img.ScannedAt
	}
	if !g.local {
		level, days := dbOf(img, g.at)
		if dbRank(level) > dbRank(gr.DBLevel) {
			gr.DBLevel = level
		}
		gr.DBAgeDays = max(gr.DBAgeDays, days)
	}
}

// cover tallies the image under the gap that keeps it from clean. A revoked source is counted in Revoked and, for the state, as
// not scanned.
func (gr *rollGroup) cover(img ImageState, gap, reason string) {
	c := &gr.Coverage
	if img.State == ImageSourceRevoked {
		c.Revoked++
	}
	switch gap {
	case BadgeAgentNeeded:
		c.AgentNeeded++
		gr.keepReason(reason, &gr.agentReason)
	case BadgeUnscannable:
		c.Unscannable++
		gr.keepReason(reason, &gr.unscannableReason)
	case BadgeFailed:
		c.Failed++
		if gr.FailCode == "" {
			gr.FailCode = img.Code
		}
		if !img.NextRetry.IsZero() && (gr.NextRetry.IsZero() || img.NextRetry.Before(gr.NextRetry)) {
			gr.NextRetry = img.NextRetry
		}
	case BadgeScanning:
		c.Scanning++
	case BadgeQueued:
		c.Queued++
	case BadgeStaleDB:
		c.Stale++
	case BadgeNotScanned:
		if img.State != ImageSourceRevoked {
			c.NotScanned++
		}
	}
}

// keepReason keeps the first reason seen.
func (gr *rollGroup) keepReason(reason string, into *string) {
	if *into == "" {
		*into = reason
	}
}

// finish gives the group its state, once every image is in.
func (gr *rollGroup) finish(local bool) Rollup {
	r := gr.Rollup
	r.State = groupState(r.Coverage, r.Images, r.Summary.Notify)
	if local {
		r.State = BadgeAgentNeeded
	}
	switch r.State {
	case BadgeAgentNeeded:
		r.Reason = gr.agentReason
		if r.Reason == "" {
			r.Reason = ReasonLocalSocketOnly
		}
	case BadgeUnscannable:
		r.Reason = gr.unscannableReason
	}
	return r
}

// list is the groups ordered by name, then ID, then node; never nil.
func (g *rollGrouper) list() []Rollup {
	out := make([]Rollup, 0, len(g.groups))
	for _, gr := range g.groups {
		out = append(out, gr.finish(g.local))
	}
	slices.SortFunc(out, func(a, b Rollup) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID), cmp.Compare(a.NodeID, b.NodeID))
	})
	return out
}

// RollUp groups the images of one environment by the stacks that use them, the swarm services whose containers use them
// and the containers that use them, and sums each group's verdicts (D-19). An image with no verdict adds to Unscanned and
// nothing else; one whose source was revoked keeps its findings in the sums and is counted in Coverage.Revoked, as the image
// list shows it. Every group says its badge state at the moment at; local is true for an environment of kind local, whose groups
// are all agent_needed whatever shared result the images have (D-10).
func RollUp(images []ImageState, t vulns.Thresholds, local bool, at time.Time) EnvRollups {
	stacks := newRollGrouper(RollupStack, local, at)
	services := newRollGrouper(RollupService, local, at)
	containers := newRollGrouper(RollupContainer, local, at)
	environment := newRollGrouper(RollupEnvironment, local, at)
	var last time.Time
	for i, img := range images {
		if img.ScannedAt.After(last) {
			last = img.ScannedAt
		}
		for _, name := range img.Stacks {
			stacks.add(groupKey{name: name}, i, img)
		}
		for _, c := range img.Containers {
			if c.Service != "" {
				services.add(groupKey{name: c.Service}, i, img)
			}
			containers.add(groupKey{name: c.Name, id: c.ID, node: c.NodeID}, i, img)
			environment.add(groupKey{}, i, img)
		}
	}
	// The environment's own group exists even when no container uses an image.
	environment.group(groupKey{})
	return EnvRollups{
		Thresholds: t, Stacks: stacks.list(), Services: services.list(), Containers: containers.list(),
		Environment: environment.list()[0], LastScanAt: last,
	}
}

// Rollups are the roll-ups of envID's images under its thresholds and active ignores, from one view of the images and one
// read of the rules, with the badge states judged at the viewer's clock. local is true for an environment of kind local.
func (v *Viewer) Rollups(ctx context.Context, envID string, local bool) (EnvRollups, error) {
	rules, err := v.Rules(ctx, envID)
	if err != nil {
		return EnvRollups{}, err
	}
	images, err := v.viewUnder(ctx, envID, rules)
	if err != nil {
		return EnvRollups{}, err
	}
	return RollUp(images, rules.Thresholds, local, v.now()), nil
}
