// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/verify"
)

// Who signs a release of TierPlan, and what such a signature says. These are constants: nothing
// configures them, and there is no way to offer a release that does not verify (D-12).
const (
	releaseWorkflow = ".github/workflows/release.yml"
	oidcIssuer      = "https://token.actions.githubusercontent.com"
	// cosignSignature is the predicate type of the statement cosign signs for an image. Another
	// attestation by the same workflow is not a signature (D-41).
	cosignSignature = "https://sigstore.dev/cosign/sign/v1"
	// maxBundle is the largest bundle that is read. A real one is about 10 KiB.
	maxBundle = 1 << 20
)

// ErrUnverified says that no bundle shows the image to be the release it claims to be.
var ErrUnverified = errors.New("no valid signature of this release")

var errBundleTooLarge = errors.New("the signature bundle is too large")

// Verifier says whether an image is a release of TierPlan.
type Verifier interface {
	// Verify returns nil when one of bundles is a signature, by the release workflow at the tag
	// version (v0.4.0), of the image index digest (sha256:...), and ErrUnverified when none is.
	// Any other error says that nothing could be judged, not that the release is bad.
	Verify(trust root.TrustedMaterial, version, digest string, bundles [][]byte) error
}

// Sigstore verifies the sigstore bundles cosign attaches to an image. Make it with NewSigstore:
// the zero value accepts nothing.
type Sigstore struct {
	// workflow and predicateType are fields so that the tests can ask for others than the real
	// ones. Nothing outside the package can.
	workflow      string
	predicateType string
}

// NewSigstore is the verifier of TierPlan's releases.
func NewSigstore() Sigstore {
	return Sigstore{workflow: releaseWorkflow, predicateType: cosignSignature}
}

// identity is the name the signing certificate of release version must have, letter for letter.
func (s Sigstore) identity(version string) string {
	return repositoryURL + "/" + s.workflow + "@refs/tags/" + version
}

// Verify is Verifier's. trust is the sigstore trusted root: the keys of the certificate authority,
// the transparency log and the timestamp authority. It asks for one entry of each, the exact
// identity and issuer, and the digest among the statement's subjects. One bundle that passes is
// enough (D-41); the error otherwise carries the number offered and why the last one failed,
// which is for the log only.
func (s Sigstore) Verify(trust root.TrustedMaterial, version, digest string, bundles [][]byte) error {
	sum, ok := sha256Sum(digest)
	if !ok {
		return fmt.Errorf("%w: %q is no sha256 digest", ErrUnverified, digest)
	}
	identity, err := verify.NewShortCertificateIdentity(oidcIssuer, "", s.identity(version), "")
	if err != nil {
		return fmt.Errorf("release identity of %s: %w", version, err)
	}
	verifier, err := verify.NewVerifier(trust,
		verify.WithTransparencyLog(1),
		verify.WithObserverTimestamps(1),
		verify.WithSignedCertificateTimestamps(1))
	if err != nil {
		return fmt.Errorf("release verifier: %w", err)
	}
	policy := verify.NewPolicy(
		verify.WithArtifactDigest("sha256", sum),
		verify.WithCertificateIdentity(identity))

	last := errors.New("no bundle was offered")
	for _, raw := range bundles {
		if last = s.verifyBundle(verifier, policy, raw); last == nil {
			return nil
		}
	}
	return fmt.Errorf("%w (%d offered): %w", ErrUnverified, len(bundles), last)
}

// verifyBundle says why one bundle is no signature of the release, or nil when it is one.
func (s Sigstore) verifyBundle(verifier *verify.Verifier, policy verify.PolicyBuilder, raw []byte) error {
	if len(raw) > maxBundle {
		return errBundleTooLarge
	}
	b := &bundle.Bundle{}
	if err := b.UnmarshalJSON(raw); err != nil {
		return fmt.Errorf("read the bundle: %w", err)
	}
	result, err := verifier.Verify(b, policy)
	if err != nil {
		return err
	}
	// A bundle that signs bytes and no statement has a nil Statement, and so no type.
	if got := result.Statement.GetPredicateType(); got != s.predicateType {
		return fmt.Errorf("a statement of type %q is no signature of an image", got)
	}
	return nil
}

// sha256Sum is the 32 bytes of a digest written sha256:<hex>.
func sha256Sum(digest string) ([]byte, bool) {
	hexed, ok := strings.CutPrefix(digest, "sha256:")
	if !ok {
		return nil, false
	}
	sum, err := hex.DecodeString(hexed)
	return sum, err == nil && len(sum) == sha256.Size
}
