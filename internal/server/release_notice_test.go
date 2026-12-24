// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/ianglennon/tierplan/internal/release"
)

// wantBell reads GET /api/warnings and wants the release_available item of version, or none when version is empty.
func (r *releaseRig) wantBell(t *testing.T, version, when string) {
	t.Helper()
	code, body := r.Do(http.MethodGet, "/api/warnings", nil)
	var w struct {
		Items []struct {
			ID      string `json:"id"`
			Release *struct {
				Version string `json:"version"`
			} `json:"release"`
		} `json:"items"`
	}
	if code != http.StatusOK || json.Unmarshal(body, &w) != nil {
		t.Fatalf("%s: GET /api/warnings: %d %s", when, code, body)
	}
	var got []string
	for _, it := range w.Items {
		if it.ID != "release_available" {
			continue
		}
		if it.Release == nil {
			t.Fatalf("%s: a release item with no release: %s", when, body)
		}
		got = append(got, it.Release.Version)
	}
	switch {
	case version == "" && len(got) != 0:
		t.Errorf("%s: the bell tells of %v, want nothing", when, got)
	case version != "" && (len(got) != 1 || got[0] != version):
		t.Errorf("%s: the bell tells of %v, want %s once", when, got, version)
	}
}

// TestReleaseNoticeOnServer: the bell tells of a release that a check offered, only while that is true, and reading it
// asks nobody (D-21, D-23, D-24, REL-04, REL-05).
func TestReleaseNoticeOnServer(t *testing.T) {
	t.Run("told, skipped, turned off and installed", func(t *testing.T) {
		r, _ := newSteppedReleaseRig(t)
		r.wantBell(t, "", "before any check")
		if out := r.check(t); out.Offer != "v0.4.0" {
			t.Fatalf("round: %+v", out)
		}
		r.wantBell(t, "v0.4.0", "after the check")

		r.skipCall(t, http.MethodPut, map[string]any{"version": "v0.4.0"})
		r.wantBell(t, "", "skipped")
		r.skipCall(t, http.MethodDelete, nil)
		r.wantBell(t, "v0.4.0", "after the undo")

		r.turn(t, false)
		r.wantBell(t, "", "the check turned off")
		// The clock has not moved, so turning it on starts no second round.
		r.turn(t, true)
		r.wantBell(t, "v0.4.0", "the check turned on again")

		sent := len(r.registry.Requests())
		r.Restart("v0.4.0")
		r.wantBell(t, "", "running v0.4.0")
		r.Restart("v0.3.0")
		r.wantBell(t, "v0.4.0", "back on v0.3.0")
		if n := len(r.registry.Requests()); n != sent {
			t.Errorf("reading the bell and restarting made %d requests", n-sent)
		}
	})

	for name, c := range map[string]struct {
		spoil func(*releaseRig)
		code  string
	}{
		"a failed check":        {func(r *releaseRig) { r.registry.Fail(http.StatusInternalServerError) }, "registry_unreachable"},
		"an incomplete release": {func(r *releaseRig) { r.registry.Omit(release.ServerRepository, "0.4.0") }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			r := newReleaseRig(t, "v0.3.0")
			c.spoil(r)
			if out := r.check(t); out.Offer != "" || out.Code != c.code || out.Cancelled {
				t.Fatalf("round: %+v, want no offer and code %q", out, c.code)
			}
			r.wantBell(t, "", name)
		})
	}
}
