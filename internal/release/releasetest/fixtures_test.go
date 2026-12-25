// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package releasetest

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"path"
	"strings"
	"testing"
)

// Each registry object is stored under its own sha256, so a changed or damaged file shows itself.
// The walk from refs.json must reach two bundles for each of the four images, which is what stands
// on GHCR for v0.4.0.
func TestFixturesMatchTheirNames(t *testing.T) {
	objects := 0
	err := fs.WalkDir(testdata, "testdata", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || path.Base(path.Dir(name)) != "objects" {
			return err
		}
		objects++
		sum := sha256.Sum256(mustRead(name))
		if got := hex.EncodeToString(sum[:]); got != path.Base(name) {
			t.Errorf("%s holds content with sha256 %s", name, got)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// Four images, each an index, a referrer index, two referrer manifests and two bundles.
	if objects != 24 {
		t.Errorf("objects = %d, want 24", objects)
	}

	refs := Refs()
	if len(refs) != 4 {
		t.Fatalf("refs.json names %d repositories, want 4", len(refs))
	}
	for repository, tags := range refs {
		for tag, digest := range tags {
			if _, ok := Object(digest); !ok {
				t.Errorf("%s:%s names %s, which is not stored", repository, tag, digest)
			}
		}
		if !strings.HasPrefix(repository, "ghcr.io/ianglennon/tierplan") {
			t.Errorf("unexpected repository %s", repository)
		}
		if n := len(Bundles(repository, "v0.4.0")); n != 2 {
			t.Errorf("Bundles(%s) = %d, want 2", repository, n)
		}
	}
	if len(TrustedRoot()) == 0 || Notes("v0.4.0") == "" {
		t.Error("the trusted root or the release notes are empty")
	}
}
