// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"errors"

	"github.com/sigstore/sigstore-go/pkg/root"
)

// ErrUnverified says that no bundle shows the image to be the release it claims to be.
var ErrUnverified = errors.New("no valid signature of this release")

var errBundleTooLarge = errors.New("the signature bundle is too large")

// Verifier says whether an image is a release of TierPlan.
type Verifier interface {
	Verify(trust root.TrustedMaterial, version, digest string, bundles [][]byte) error
}

// Sigstore is not written yet.
type Sigstore struct {
	workflow      string
	predicateType string
}

// NewSigstore is not written yet.
func NewSigstore() Sigstore { return Sigstore{} }

func (s Sigstore) identity(string) string { return "" }

// Verify is not written yet.
func (s Sigstore) Verify(root.TrustedMaterial, string, string, [][]byte) error { return nil }
