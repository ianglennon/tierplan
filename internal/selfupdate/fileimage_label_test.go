// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"maps"
	"strings"
	"testing"
)

func TestFileImageLabel(t *testing.T) {
	const (
		file    = "ghcr.io/ianglennon/tierplan:0.5"
		earlier = "ghcr.io/ianglennon/tierplan:0.4"
	)
	compose := map[string]string{labelComposeProject: "proj", labelComposeService: "tierplan", labelComposeNumber: "1", "com.example.mine": "yes"}
	with := func(k, v string) map[string]string {
		out := maps.Clone(compose)
		out[k] = v
		return out
	}
	digest := "sha256:" + strings.Repeat("ab", 32)
	for name, c := range map[string]struct {
		labels      map[string]string
		image, want string
	}{
		"the reference compose gave":      {compose, file, file},
		"a reference with a digest":       {compose, file + "@" + digest, file + "@" + digest},
		"the label that is there":         {with(FileImageLabel, earlier), file, earlier},
		"the label beside an image ID":    {with(FileImageLabel, earlier), digest, earlier},
		"no compose labels":               {map[string]string{"com.example.mine": "yes"}, file, ""},
		"the label without compose":       {map[string]string{FileImageLabel: earlier}, file, ""},
		"a project label of an image":     {map[string]string{labelComposeProject: "proj", labelComposeService: "tierplan"}, file, ""},
		"a one-off of docker compose run": {with(labelComposeOneoff, "True"), file, ""},
		"no labels":                       {nil, file, ""},
		"no image name":                   {compose, "", ""},
		"an image ID":                     {compose, digest, ""},
		"an image ID without its prefix":  {compose, strings.Repeat("ab", 32), ""},
	} {
		if got := FileImageOf(c.labels, c.image); got != c.want {
			t.Errorf("%s: %s is %q, want %q", name, FileImageLabel, got, c.want)
		}
	}

	// compose's own labels are those of its name space, and only on a container it made.
	labels := with("com.docker.compose.image", digest)
	want := map[string]string{labelComposeProject: "proj", labelComposeService: "tierplan", labelComposeNumber: "1", "com.docker.compose.image": digest}
	got := ComposeLabels(labels)
	if !maps.Equal(got, want) {
		t.Errorf("compose's labels %v, want %v", got, want)
	}
	if got != nil {
		got["com.example.written"] = "1"
		if _, there := labels["com.example.written"]; there {
			t.Error("the labels given are the ones returned")
		}
	}
	if got := ComposeLabels(map[string]string{labelComposeProject: "proj"}); len(got) != 0 {
		t.Errorf("a container compose did not make: %v", got)
	}
}
