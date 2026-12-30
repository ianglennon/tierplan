// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dockertest_test

import (
	"slices"
	"strings"
	"testing"

	cerrdefs "github.com/containerd/errdefs"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// An image pulled by a digest is listed by Engine 29 with its containerd image store under that one name in RepoTags
// and in RepoDigests (measured on 29.10.0). It has one name all the same: removing it deletes the image.
func TestFakePullByDigestHasOneName(t *testing.T) {
	c, _ := lifecycleFake(t, dockertest.FakeConfig{})
	ctx := testsupport.Context(t)
	ref := "registry.example/app@" + dockertest.FakeDigestOf("app")

	if _, err := c.ImagePull(ctx, ref, dockerx.PullOptions{}, func(dockerx.PullEvent) {}); err != nil {
		t.Fatalf("ImagePull: %v", err)
	}
	pulled, _, err := c.ImageDetail(ctx, ref)
	if err != nil {
		t.Fatalf("ImageDetail: %v", err)
	}
	if want := []string{ref}; !slices.Equal(pulled.RepoTags, want) || !slices.Equal(pulled.RepoDigests, want) {
		t.Errorf("RepoTags %v, RepoDigests %v, want both %v", pulled.RepoTags, pulled.RepoDigests, want)
	}
	removed, err := c.ImageUntag(ctx, ref)
	if err != nil || !removed {
		t.Fatalf("ImageUntag = %v, %v, want the image deleted with its one name", removed, err)
	}
	if _, _, err := c.ImageDetail(ctx, pulled.ID); !dockerx.IsNotFound(err) {
		t.Errorf("ImageDetail after the removal = %v, want not found", err)
	}
}

// The fake moves a name as an engine does: it leaves the image that had it, which stays even without a name.
func TestFakeImageTag(t *testing.T) {
	old, next := "sha256:"+strings.Repeat("1", 64), "sha256:"+strings.Repeat("2", 64)
	c, f := lifecycleFake(t, dockertest.FakeConfig{Images: []dockertest.FakeImage{
		{ID: old, RepoTags: []string{"nginx:1.27"}},
		{ID: next, RepoTags: []string{"nginx:1.28"}},
	}})
	ctx := testsupport.Context(t)
	tags := func(id string) []string {
		t.Helper()
		d, _, err := c.ImageDetail(ctx, id)
		if err != nil {
			t.Fatalf("ImageDetail(%.19s): %v", id, err)
		}
		return d.RepoTags
	}

	// The long and the short way to write a name are one name.
	if err := c.ImageTag(ctx, next, "docker.io/library/nginx:1.27"); err != nil {
		t.Fatalf("ImageTag: %v", err)
	}
	if got := tags(old); len(got) != 0 {
		t.Errorf("the image that had the name has %v, want none", got)
	}
	if got, want := tags(next), []string{"nginx:1.28", "nginx:1.27"}; !slices.Equal(got, want) {
		t.Errorf("tags %v, want %v", got, want)
	}

	// Back again.
	if err := c.ImageTag(ctx, old, "nginx:1.27"); err != nil {
		t.Fatalf("ImageTag back: %v", err)
	}
	if got := tags(old); !slices.Equal(got, []string{"nginx:1.27"}) {
		t.Errorf("tags %v, want the name back", got)
	}

	// A removal of the name takes it from the image that has it now, and a tag gives it again.
	if _, err := c.ImageUntag(ctx, "nginx:1.28"); err != nil {
		t.Fatalf("ImageUntag: %v", err)
	}
	if err := c.ImageTag(ctx, next, "nginx:1.28"); !dockerx.IsNotFound(err) {
		t.Errorf("ImageTag of an image removed with its last name = %v, want not found", err)
	}
	if err := c.ImageTag(ctx, old, "nginx:1.28"); err != nil {
		t.Fatalf("ImageTag of the removed name: %v", err)
	}
	if got, want := tags(old), []string{"nginx:1.27", "nginx:1.28"}; !slices.Equal(got, want) {
		t.Errorf("tags %v, want %v", got, want)
	}

	// Each tag is a write the fake records, also the one it refused.
	if got := len(f.Writes()); got != 5 {
		t.Errorf("%d writes %q, want 5", got, f.Writes())
	}
	denied, _ := lifecycleFake(t, dockertest.FakeConfig{PolicyDeny: true, Images: []dockertest.FakeImage{{ID: old, RepoTags: []string{"nginx:1.27"}}}})
	if err := denied.ImageTag(ctx, old, "nginx:1.29"); !cerrdefs.IsPermissionDenied(err) {
		t.Errorf("ImageTag on a refusing agent = %v, want permission denied", err)
	}
}
