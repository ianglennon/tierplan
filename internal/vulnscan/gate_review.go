// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"slices"
	"time"

	"github.com/distribution/reference"

	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/vulns"
)

// The read-only half of the scan-before-switch gate (phase 35, D-25): what the deploy review shows of each image a deploy
// would switch to. It reads the same ImageState the Vulnerabilities page reads, so the review never contradicts the page,
// and it never scans, never pulls and never writes: the gate at deploy time (Judge) is the one that decides.

// The states of an incoming image in a review.
const (
	// ReviewVerdict: a stored result of the image is judged by the environment's policy.
	ReviewVerdict = "verdict"
	// ReviewNotScanned: no holder of the environment has the image, or it has no scanned result. The deploy scans it.
	ReviewNotScanned = "not_scanned"
	// ReviewAgentNeeded: the environment, or the only holder of the image, cannot scan without an agent.
	ReviewAgentNeeded = "agent_needed"
	// ReviewFailed: the last scan of the image failed.
	ReviewFailed = "failed"
	// ReviewUnscannable: the image cannot be scanned, for the reason in its badge.
	ReviewUnscannable = "unscannable"
	// ReviewUnavailable: the stored state could not be read.
	ReviewUnavailable = "unavailable"
)

// ReviewImage is one image a review asks about: the service it is for and the reference the service would then run, which
// carries a digest (a repo@digest pin), or is an image ID for a local image.
type ReviewImage struct {
	Service, Ref string
}

// ReviewAnswer is the gate's answer to a review: the environment's gate settings and the state of each image by service.
type ReviewAnswer struct {
	// Gated, Skip, Blocking, OverrideAllowed and BlockMin are Policy's fields. BlockMin is the environment's effective block
	// threshold as a score, also when the environment is not gated.
	Gated bool
	Skip  string
	// Blocking says a verdict at or above BlockMin refuses the deploy; OverrideAllowed says a person with the permission may
	// deploy it anyway.
	Blocking, OverrideAllowed bool
	BlockMin                  float64
	// Images is the state of each image by service. An environment that is not gated, or whose scanning is off, has none.
	Images map[string]ReviewImageState
}

// ReviewImageState is what the review shows of one incoming image. An image that resolves to several content keys (one for
// each platform) shows the worst state and all the keys.
type ReviewImageState struct {
	// State is one of the Review constants: the worst of the image's keys.
	State string
	// Badge is the badge of the key State was taken from, as the Vulnerabilities page draws it.
	Badge Badge
	// HasVerdict is true when at least one key has a scanned result. Thresholds and Summary are then those of the key with the
	// most findings at or above the block threshold, and ScannedAt is when that result was made.
	HasVerdict bool
	Thresholds vulns.Thresholds
	Summary    vulns.Summary
	ScannedAt  time.Time
	// WouldBlock is true only when the environment's policy is blocking and the highest block count of the keys is above 0.
	WouldBlock bool
	// Keys are the content keys the image resolves to, as the details route takes them, sorted.
	Keys []string
}

// reviewRank orders the states of one image's keys, the worst first to be chosen.
func reviewRank(state string) int {
	switch state {
	case ReviewAgentNeeded:
		return 5
	case ReviewFailed:
		return 4
	case ReviewUnscannable:
		return 3
	case ReviewNotScanned:
		return 2
	}
	return 1
}

// Review answers the stored state of each image of images for envID. It reads the environment's own View once and calls
// no Submit, Pull or engine write, so a review never starts a scan or a pull. When the stored state cannot be read every
// image is unavailable and the rest of the answer stands.
func (g *Gate) Review(ctx context.Context, envID string, images []ReviewImage) ReviewAnswer {
	return g.review(ctx, envID, images, g.Policy(ctx, envID))
}

// review is Review under the policy answer pol, which Review reads from Policy.
func (g *Gate) review(ctx context.Context, envID string, images []ReviewImage, pol stackops.GatePolicy) ReviewAnswer {
	ans := ReviewAnswer{
		Gated: pol.Gated, Skip: pol.Skip, Blocking: pol.Blocking, OverrideAllowed: pol.OverrideAllowed, BlockMin: pol.BlockMin,
		Images: map[string]ReviewImageState{},
	}
	if !pol.Gated {
		ans.BlockMin = float64(g.policy(envID).Thresholds.BlockMin) / 10
	}
	switch {
	case pol.Skip == stackops.SkipScanningOff:
		return ans
	case !pol.Gated:
		for _, im := range images {
			ans.Images[im.Service] = ReviewImageState{
				State: ReviewAgentNeeded, Badge: Badge{State: BadgeAgentNeeded, Reason: ReasonLocalSocketOnly, DBLevel: envs.VulnDBLevelNone},
				Keys: []string{},
			}
		}
		return ans
	}
	if g.Viewer == nil {
		return unavailableReview(ans, images)
	}
	states, err := g.Viewer.View(ctx, envID)
	if err != nil {
		g.log().Warn("the stored scan state of an environment could not be read for a review", "environment_id", envID, "err", err)
		return unavailableReview(ans, images)
	}
	held := make([]heldNames, 0, len(states))
	for _, st := range states {
		held = append(held, heldNames{state: st, refs: canonicalNames(st.Names)})
	}
	now := g.clock().Now()
	for _, im := range images {
		ans.Images[im.Service] = reviewImage(im, held, ans.Blocking, now)
	}
	return ans
}

func unavailableReview(ans ReviewAnswer, images []ReviewImage) ReviewAnswer {
	for _, im := range images {
		ans.Images[im.Service] = ReviewImageState{State: ReviewUnavailable, Keys: []string{}}
	}
	return ans
}

// heldNames is an image the environment holds with the canonical form of its names.
type heldNames struct {
	state ImageState
	refs  []string
}

// canonicalNames is the canonical form of each name that parses, so a tag matches a tag and a digest a digest.
func canonicalNames(names []string) []string {
	var out []string
	for _, n := range names {
		if r, err := reference.ParseNormalizedNamed(n); err == nil {
			out = append(out, canonicalRef(r))
		}
	}
	return out
}

// reviewImage matches one incoming image to what the environment holds and folds its keys into one state.
func reviewImage(im ReviewImage, held []heldNames, blocking bool, at time.Time) ReviewImageState {
	var matched []ImageState
	if idPattern.MatchString(im.Ref) {
		for _, h := range held {
			if slices.Contains(h.state.ImageIDs, im.Ref) {
				matched = append(matched, h.state)
			}
		}
	} else if r, err := reference.ParseNormalizedNamed(im.Ref); err == nil {
		want := canonicalRef(r)
		for _, h := range held {
			if slices.Contains(h.refs, want) {
				matched = append(matched, h.state)
			}
		}
	}
	if len(matched) == 0 {
		return ReviewImageState{State: ReviewNotScanned, Badge: Badge{State: BadgeNotScanned, DBLevel: envs.VulnDBLevelNone}, Keys: []string{}}
	}

	out := ReviewImageState{Keys: []string{}}
	worst := -1
	var top *ImageState
	for i := range matched {
		st := matched[i]
		state, badge := reviewStateOf(st, at)
		if rank := reviewRank(state); rank > worst {
			worst, out.State, out.Badge = rank, state, badge
		}
		if st.Key != nil {
			out.Keys = append(out.Keys, st.Key.Token())
		}
		if st.Verdict != nil && st.State != ImageSourceRevoked && (top == nil || st.Verdict.Summary.Block > top.Verdict.Summary.Block) {
			top = &matched[i]
		}
	}
	slices.Sort(out.Keys)
	out.Keys = slices.Compact(out.Keys)
	if top != nil {
		out.HasVerdict = true
		out.Thresholds, out.Summary, out.ScannedAt = top.Verdict.Thresholds, top.Verdict.Summary, top.ScannedAt
		out.WouldBlock = blocking && top.Verdict.Summary.Block > 0
	}
	return out
}

// reviewStateOf is the state of one held image in a review and its badge, from the same ImageBadge the page uses.
func reviewStateOf(st ImageState, at time.Time) (string, Badge) {
	badge := ImageBadge(st, false, at)
	switch {
	case badge.State == BadgeAgentNeeded:
		return ReviewAgentNeeded, badge
	case badge.State == BadgeUnscannable:
		return ReviewUnscannable, badge
	case st.State == ImageFailed:
		return ReviewFailed, badge
	case st.Verdict != nil && st.State != ImageSourceRevoked:
		return ReviewVerdict, badge
	}
	return ReviewNotScanned, badge
}
