// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"time"

	"github.com/ianglennon/tierplan/internal/envs"
)

// The badge states of an image, a stack, a service, a container and an environment (Phase 34, D-07, research G1). They are the
// strings the API carries and the UI-SPEC "Badge states" table draws. The server decides every one of them; the browser maps a state
// to an icon and words and never recomputes it.
const (
	BadgeAgentNeeded = "agent_needed"
	BadgeUnscannable = "unscannable"
	BadgeVulnerable  = "vulnerable"
	BadgeFailed      = "failed"
	BadgeScanning    = "scanning"
	BadgeQueued      = "queued"
	BadgeStaleDB     = "stale_db"
	BadgeNotScanned  = "not_scanned"
	BadgeClean       = "clean"
)

// Badge is the state of one image with what its tooltip needs.
type Badge struct {
	// State is one of the Badge constants.
	State string
	// Reason is why a host cannot be scanned: for agent_needed and unscannable, the planner's reason. Empty otherwise.
	Reason string
	// DBLevel is the staleness level of the DB the image's result was matched against (envs.VulnDBLevel*), none when the image
	// has no verdict or its environment is a local one. DBAgeDays is that DB's age in whole days, 0 with level none.
	DBLevel   string
	DBAgeDays int
}

// ImageBadge is the badge state of one image at the moment at, in the UI-SPEC precedence (the browser never recomputes it):
//
//  1. agent_needed, then unscannable: the host cannot be scanned at all. A local environment (local true) and an image only the
//     local socket holds are agent_needed whatever shared result the image has (D-10, SCAN-06); any other unscannable image is
//     unscannable with its reason.
//  2. vulnerable: a verdict with at least one finding that counts for notify, whatever else is wrong with the image.
//  3. failed, scanning, queued, stale_db, not_scanned, for an image with nothing at or above the threshold. stale_db is the image
//     state of that name or a scanned result whose DB level is stale or escalated; a result whose source was revoked, or a
//     scanned one with no verdict, is not_scanned.
//  4. clean: only a scanned result, with a current DB, and nothing that counts for notify. Unscored findings never make it
//     vulnerable.
func ImageBadge(img ImageState, local bool, at time.Time) Badge {
	gap, reason := imageGap(img, local, at)
	b := Badge{State: gap, Reason: reason, DBLevel: envs.VulnDBLevelNone}
	if !local && img.Verdict != nil {
		b.DBLevel, b.DBAgeDays = dbOf(img, at)
	}
	if gap != BadgeAgentNeeded && gap != BadgeUnscannable && img.Verdict != nil && img.Verdict.Summary.Notify > 0 {
		b.State = BadgeVulnerable
	}
	return b
}

// imageGap is what keeps an image from being clean, whatever its findings: its badge state when it counts nothing for notify.
// It is BadgeClean when nothing does, and carries the planner's reason for agent_needed and unscannable.
func imageGap(img ImageState, local bool, at time.Time) (gap, reason string) {
	switch {
	case local:
		return BadgeAgentNeeded, ReasonLocalSocketOnly
	case img.State == ImageUnscannable && img.Reason == ReasonLocalSocketOnly:
		return BadgeAgentNeeded, img.Reason
	case img.State == ImageUnscannable:
		return BadgeUnscannable, img.Reason
	}
	switch img.State {
	case ImageFailed:
		return BadgeFailed, ""
	case ImageScanning:
		return BadgeScanning, ""
	case ImageQueued:
		return BadgeQueued, ""
	case ImageStaleDB:
		return BadgeStaleDB, ""
	case ImageScanned:
		if img.Verdict == nil {
			return BadgeNotScanned, ""
		}
		if level, _ := dbOf(img, at); level == envs.VulnDBLevelStale || level == envs.VulnDBLevelEscalated {
			return BadgeStaleDB, ""
		}
		return BadgeClean, ""
	}
	// not_scanned, source_revoked and anything the view may add later are not covered.
	return BadgeNotScanned, ""
}

// dbOf is the staleness level and the whole days of age of the DB an image's result was matched against.
func dbOf(img ImageState, at time.Time) (level string, days int) {
	level = envs.VulnDBLevel(img.DBBuiltAt, at)
	if img.DBBuiltAt.IsZero() {
		return level, 0
	}
	if age := at.Sub(img.DBBuiltAt); age > 0 {
		days = int(age / (24 * time.Hour))
	}
	return level, days
}

// dbRank orders the DB levels from the best to the worst.
func dbRank(level string) int {
	switch level {
	case envs.VulnDBLevelCurrent:
		return 1
	case envs.VulnDBLevelStale:
		return 2
	case envs.VulnDBLevelEscalated:
		return 3
	}
	return 0
}

// Coverage counts the images of a group by what keeps them from a clean answer (Phase 34, G7). An image is counted by its gap
// whatever its findings, so a group with findings still says that an image is scanning or failed. An image whose source was
// revoked is in Revoked and nowhere else.
type Coverage struct {
	AgentNeeded, Unscannable, Failed, Scanning, Queued, Stale, NotScanned, Revoked int
}

// groupState is the badge state of a group of images in the UI-SPEC row precedence: agent_needed when any image is, then
// unscannable when any is, then vulnerable when the summed notify count is above 0, then failed, scanning, queued, stale_db and
// not_scanned when any image is in that state (a revoked source counts as not_scanned here), else clean. A group with no image
// is not_scanned: nothing was scanned. A group is never clean while any image is uncovered.
func groupState(c Coverage, images, notify int) string {
	switch {
	case c.AgentNeeded > 0:
		return BadgeAgentNeeded
	case c.Unscannable > 0:
		return BadgeUnscannable
	case notify > 0:
		return BadgeVulnerable
	case c.Failed > 0:
		return BadgeFailed
	case c.Scanning > 0:
		return BadgeScanning
	case c.Queued > 0:
		return BadgeQueued
	case c.Stale > 0:
		return BadgeStaleDB
	case c.NotScanned > 0 || c.Revoked > 0 || images == 0:
		return BadgeNotScanned
	}
	return BadgeClean
}
