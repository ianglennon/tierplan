// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"context"
	"errors"
)

// Evidence is the signatures of the server image of one release, as they were read from the
// registry. An update keeps them, so that the image can be judged again when the registry does not
// answer (D-08, D-62).
type Evidence struct {
	// Version is the release, with its v.
	Version string
	// Digest is the index digest (sha256:...) of its server image.
	Digest string
	// Bundles are the sigstore bundles attached to that image.
	Bundles [][]byte
}

// FetchEvidence reads and checks the signatures of a server image.
func (s *Service) FetchEvidence(context.Context, string, string) (Evidence, error) {
	return Evidence{}, errors.New("not implemented")
}

// VerifyEvidence checks kept signatures again.
func (s *Service) VerifyEvidence(context.Context, Evidence) error {
	return errors.New("not implemented")
}
