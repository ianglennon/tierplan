// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"bytes"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/release/releasetest"
)

// TestSourceReadsReferrersUpToALimit holds the source to maxReferrers referrers of an image, and to
// saying in the log that it stopped: an image whose signature it did not reach reads as unsigned,
// which must not happen without a trace.
func TestSourceReadsReferrersUpToALimit(t *testing.T) {
	const signatures = 2 // what a release has
	index := releasetest.Refs()[ServerRepository]["0.4.0"]
	for _, tc := range []struct {
		name string
		// padding is how many referrers without a bundle come before the signatures.
		padding, bundles int
		logged           bool
	}{
		{"a release as it is", 0, 2, false},
		{"as many as are read", maxReferrers - signatures, 2, false},
		{"one more", maxReferrers - signatures + 1, 1, true},
		{"the signatures past the limit", maxReferrers, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registry := releasetest.NewRegistry()
			registry.Pad(ServerRepository, "v0.4.0", tc.padding)
			var log bytes.Buffer
			source := newGHCR(&http.Client{Transport: registry}, "tierplan/v0.3.0", slog.New(slog.NewTextHandler(&log, nil)))

			bundles, err := source.Bundles(t.Context(), ServerRepository, index)
			if err != nil {
				t.Fatal(err)
			}
			if len(bundles) != tc.bundles {
				t.Errorf("%d bundles, want %d", len(bundles), tc.bundles)
			}
			if logged := strings.Contains(log.String(), "more referrers than are read"); logged != tc.logged {
				t.Errorf("limit logged: %v, want %v; log: %s", logged, tc.logged, log.String())
			}
			manifests := 0
			for _, req := range registry.Requests() {
				if strings.Contains(req.Path, "/manifests/sha256:") {
					manifests++
				}
			}
			if want := min(tc.padding+signatures, maxReferrers); manifests != want {
				t.Errorf("%d referrers were read, want %d", manifests, want)
			}
		})
	}
}
