// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dockertest_test

import (
	"slices"
	"testing"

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
