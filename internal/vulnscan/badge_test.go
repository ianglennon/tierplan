// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/vulns"
)

var badgeAt = time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

// badgeImage is an image in state with a verdict of s built against a DB built dbAge before badgeAt; a nil s gives no verdict.
func badgeImage(state string, s *vulns.Summary, dbAge time.Duration) ImageState {
	img := ImageState{State: state, DBBuiltAt: badgeAt.Add(-dbAge), ScannedAt: badgeAt.Add(-time.Hour)}
	if s != nil {
		img.HasResult = true
		img.Verdict = &ImageVerdict{Thresholds: rollThresholds, Summary: *s}
	}
	return img
}

func TestImageBadgePrecedence(t *testing.T) {
	notify2 := &vulns.Summary{High: 2, Notify: 2, WorstTenths: 75}
	notify1 := &vulns.Summary{High: 1, Notify: 1, WorstTenths: 75}
	clean := &vulns.Summary{}
	unscoredOnly := &vulns.Summary{Unscored: 4}

	unscannable := func(reason string) ImageState {
		img := badgeImage(ImageUnscannable, nil, 0)
		img.Reason = reason
		return img
	}
	failed := badgeImage(ImageFailed, nil, 0)
	failed.Code = "export_failed"

	for _, tc := range []struct {
		name      string
		img       ImageState
		local     bool
		state     string
		reason    string
		dbLevel   string
		dbAgeDays int
	}{
		{"local with a scanned clean verdict", badgeImage(ImageScanned, clean, time.Hour), true, BadgeAgentNeeded, ReasonLocalSocketOnly, envs.VulnDBLevelNone, 0},
		{"local with findings", badgeImage(ImageScanned, notify2, time.Hour), true, BadgeAgentNeeded, ReasonLocalSocketOnly, envs.VulnDBLevelNone, 0},
		{"unscannable local socket only", unscannable(ReasonLocalSocketOnly), false, BadgeAgentNeeded, ReasonLocalSocketOnly, envs.VulnDBLevelNone, 0},
		{"unscannable agent needs update", unscannable(ReasonAgentNeedsUpdate), false, BadgeUnscannable, ReasonAgentNeedsUpdate, envs.VulnDBLevelNone, 0},
		{"unscannable beats findings", func() ImageState {
			i := unscannable(ReasonDisabledByHost)
			i.Verdict = &ImageVerdict{Summary: *notify2}
			return i
		}(), false, BadgeUnscannable, ReasonDisabledByHost, envs.VulnDBLevelCurrent, 0},
		{"scanning with a last verdict of notify 2", badgeImage(ImageScanning, notify2, time.Hour), false, BadgeVulnerable, "", envs.VulnDBLevelCurrent, 0},
		{"failed with no verdict", failed, false, BadgeFailed, "", envs.VulnDBLevelNone, 0},
		{"failed with findings", badgeImage(ImageFailed, notify1, time.Hour), false, BadgeVulnerable, "", envs.VulnDBLevelCurrent, 0},
		{"queued with a notify 0 verdict", badgeImage(ImageQueued, clean, time.Hour), false, BadgeQueued, "", envs.VulnDBLevelCurrent, 0},
		{"scanning without a verdict", badgeImage(ImageScanning, nil, 0), false, BadgeScanning, "", envs.VulnDBLevelNone, 0},
		{"scanned notify 0 with an 80 hour old DB", badgeImage(ImageScanned, clean, 80*time.Hour), false, BadgeStaleDB, "", envs.VulnDBLevelStale, 3},
		{"scanned notify 0 with an escalated DB", badgeImage(ImageScanned, clean, 8*24*time.Hour), false, BadgeStaleDB, "", envs.VulnDBLevelEscalated, 8},
		{"scanned notify 1 with a stale DB is vulnerable", badgeImage(ImageScanned, notify1, 80*time.Hour), false, BadgeVulnerable, "", envs.VulnDBLevelStale, 3},
		{"stale_db image state with a current DB", badgeImage(ImageStaleDB, clean, time.Hour), false, BadgeStaleDB, "", envs.VulnDBLevelCurrent, 0},
		{"source revoked with notify 0", badgeImage(ImageSourceRevoked, clean, time.Hour), false, BadgeNotScanned, "", envs.VulnDBLevelCurrent, 0},
		{"source revoked with notify 1", badgeImage(ImageSourceRevoked, notify1, time.Hour), false, BadgeVulnerable, "", envs.VulnDBLevelCurrent, 0},
		{"not scanned", badgeImage(ImageNotScanned, nil, 0), false, BadgeNotScanned, "", envs.VulnDBLevelNone, 0},
		{"scanned with no verdict is never clean", badgeImage(ImageScanned, nil, 0), false, BadgeNotScanned, "", envs.VulnDBLevelNone, 0},
		{"an unknown state is never clean", badgeImage("later", clean, time.Hour), false, BadgeNotScanned, "", envs.VulnDBLevelCurrent, 0},
		{"scanned notify 0 with a current DB", badgeImage(ImageScanned, clean, time.Hour), false, BadgeClean, "", envs.VulnDBLevelCurrent, 0},
		{"unscored only is clean", badgeImage(ImageScanned, unscoredOnly, time.Hour), false, BadgeClean, "", envs.VulnDBLevelCurrent, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ImageBadge(tc.img, tc.local, badgeAt)
			want := Badge{State: tc.state, Reason: tc.reason, DBLevel: tc.dbLevel, DBAgeDays: tc.dbAgeDays}
			if got != want {
				t.Errorf("ImageBadge = %+v, want %+v", got, want)
			}
		})
	}
}
