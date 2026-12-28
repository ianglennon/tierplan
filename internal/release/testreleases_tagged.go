// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

//go:build selfupdatetest

package release

// The releases of a test build, for the runs of TierPlan's own update on real engines
// (scripts/self-update-route-smoke.sh): a list takes the place of the registry and of the signatures. No published binary
// is built with the tag selfupdatetest: scripts/release-tags-check.sh holds a release to that.

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/sigstore/sigstore-go/pkg/root"
)

// TestReleases reads the list of a test's releases: the digest of each image, by repository and then by tag.
type TestReleases func() (map[string]map[string]string, error)

// testBundle is what a listed image has for a signature.
var testBundle = []byte("a test release")

// UseTestReleases makes the service take its releases from read, which is asked at each use, and take exactly what it
// lists for signed. It is for the start of a test build, before the service runs.
func (s *Service) UseTestReleases(read TestReleases) {
	s.source = func(context.Context) Source { return testSource{read} }
	s.verifier = testVerifier{read}
}

// testSource is the Source of a list.
type testSource struct{ read TestReleases }

func (s testSource) Tags(_ context.Context, repository string) ([]string, error) {
	list, err := s.read()
	if err != nil {
		return nil, err
	}
	return slices.Sorted(maps.Keys(list[repository])), nil
}

func (s testSource) Digest(_ context.Context, repository, tag string) (string, error) {
	list, err := s.read()
	if err != nil {
		return "", err
	}
	digest := list[repository][tag]
	if digest == "" {
		return "", fmt.Errorf("%w: %s:%s", ErrNoTag, repository, tag)
	}
	return digest, nil
}

func (s testSource) Bundles(_ context.Context, repository, digest string) ([][]byte, error) {
	list, err := s.read()
	if err != nil {
		return nil, err
	}
	for _, listed := range list[repository] {
		if listed == digest {
			return [][]byte{testBundle}, nil
		}
	}
	return nil, nil
}

// testVerifier accepts an image that the list has under the tag of the release, and no other.
type testVerifier struct{ read TestReleases }

func (v testVerifier) Verify(_ root.TrustedMaterial, version, digest string, bundles [][]byte) error {
	list, err := v.read()
	if err != nil {
		return err
	}
	tag := TagOf(version)
	for _, tags := range list {
		if len(bundles) > 0 && digest != "" && tags[tag] == digest {
			return nil
		}
	}
	return fmt.Errorf("%w: the list of test releases has no %s of %s", ErrUnverified, digest, version)
}
