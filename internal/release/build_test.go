// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"testing"

	"github.com/ianglennon/tierplan/internal/agents"
	"github.com/ianglennon/tierplan/internal/buildinfo"
	"github.com/ianglennon/tierplan/internal/ingressdeploy"
)

func TestReleaseBuild(t *testing.T) {
	const upstream = "https://github.com/ianglennon/tierplan"
	const fork = "https://github.com/someone/tierplan"
	// The constant the verifier and this rule share is the one an unchanged build links in.
	if buildinfo.SourceURL != upstream {
		t.Fatalf("buildinfo.SourceURL = %q, want %q", buildinfo.SourceURL, upstream)
	}

	rows := []struct {
		name        string
		version     string
		source      string
		running     string
		unavailable string
	}{
		{"a release", "v0.5.0", upstream, "v0.5.0", ""},
		{"a release built without the v", "0.5.0", upstream, "v0.5.0", ""},
		{"a release candidate", "v0.5.0-rc.1", upstream, "v0.5.0-rc.1", ""},
		{"a plain build", "dev", upstream, "dev", UnavailableNotRelease},
		{"no version", "", upstream, "", UnavailableNotRelease},
		// What an edge build reports: the edge job runs make edge-context, a goreleaser snapshot,
		// and .goreleaser.yaml names it with its version_template.
		{"an edge build", "v0.4.0-snapshot-ef9ac287", upstream, "v0.4.0-snapshot-ef9ac287", UnavailableNotRelease},
		{"a snapshot", "v0.5.0-snapshot-abc1234", upstream, "v0.5.0-snapshot-abc1234", UnavailableNotRelease},
		{"the word edge", "edge", upstream, "edge", UnavailableNotRelease},
		{"a release of a fork", "v0.5.0", fork, "v0.5.0", UnavailableOtherSource},
		{"a plain build of a fork", "dev", fork, "dev", UnavailableOtherSource},
		{"no source", "v0.5.0", "", "v0.5.0", UnavailableOtherSource},
		{"a similar source", "v0.5.0", upstream + "-fork", "v0.5.0", UnavailableOtherSource},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			got := BuildFrom(row.version, row.source)
			want := Build{Version: row.running, Unavailable: row.unavailable}
			if got != want {
				t.Errorf("BuildFrom(%q, %q) = %+v, want %+v", row.version, row.source, got, want)
			}
		})
	}
}

// The repositories are written here and in the packages that install the images. They must stay
// the same names.
func TestReleaseImages(t *testing.T) {
	want := map[string]string{
		"server":     "ghcr.io/ianglennon/tierplan",
		"agent":      agents.ImageRepository,
		"ingress":    ingressdeploy.ImageRepository,
		"keepalived": ingressdeploy.KeepalivedRepository,
	}
	got := map[string]string{}
	for _, image := range Images {
		got[image.Component] = image.Repository
	}
	if len(got) != len(want) {
		t.Fatalf("Images = %v, want %v", got, want)
	}
	for component, repository := range want {
		if got[component] != repository {
			t.Errorf("repository of %s = %q, want %q", component, got[component], repository)
		}
	}
}
