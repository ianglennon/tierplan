// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package stackops_test

import (
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The cleanup of a gate's pull takes off exactly the name the pull added (D-18): an image the node already had under
// another name keeps that name and stays.

// An image that was on the node under its tag (loaded or built there) gets the digest name from the gate's pull. The
// cleanup takes the digest name off and nothing else: not the tag, and not the image.
func TestRemovePulledKeepsNamesThatExistedBefore(t *testing.T) {
	t.Parallel()
	const id = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	rig := newSwarmRig(t, func(c *dockertest.FakeConfig) {
		c.Images = append(c.Images, dockertest.FakeImage{
			ID: id, RepoTags: []string{appImage}, RepoDigests: []string{"ghcr.io/acme/app@" + digestOf("b")},
		})
	})

	removed, left := stackops.RemovePulled(testsupport.Context(t), rig.deps.Aggregator, rig.envID,
		[]stackops.PulledImage{{NodeID: rig.envID, Ref: gateAppRef()}}, nil)

	if removed != 1 || len(left) != 0 {
		t.Fatalf("removed, left = %d, %v, want the pulled name removed and none left", removed, left)
	}
	got := imageRemovals(rig)
	if len(got) != 1 || !strings.Contains(got[0], "ghcr.io/acme/app@"+digestOf("b")) || strings.Contains(got[0], id) || strings.Contains(got[0], "force") {
		t.Fatalf("image removals = %v, want only the digest name taken off, never the tag, the ID or a force", got)
	}
}

// The same image in use by a container is left whole: the cleanup refuses before it takes any name off.
func TestRemovePulledLeavesUsedImageWithOtherNames(t *testing.T) {
	t.Parallel()
	const id = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	rig := newSwarmRig(t, func(c *dockertest.FakeConfig) {
		c.Images = append(c.Images, dockertest.FakeImage{
			ID: id, RepoTags: []string{appImage}, RepoDigests: []string{"ghcr.io/acme/app@" + digestOf("b")},
		})
		c.Containers = append(c.Containers, dockertest.FakeContainer{ID: "c1", Names: []string{"/old"}, Image: appImage, ImageID: id, State: "exited"})
	})

	removed, left := stackops.RemovePulled(testsupport.Context(t), rig.deps.Aggregator, rig.envID,
		[]stackops.PulledImage{{NodeID: rig.envID, Ref: gateAppRef()}}, nil)

	if removed != 0 || len(left) != 1 {
		t.Fatalf("removed, left = %d, %v, want the entry left", removed, left)
	}
	if got := imageRemovals(rig); len(got) != 0 {
		t.Errorf("image removals = %v, want none", got)
	}
}
