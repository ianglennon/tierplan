// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/sigstore/sigstore-go/pkg/root"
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

// FetchEvidence reads the signatures of the server image with digest from the registry and checks
// that they are those of release version, with the trust root in the order of a check. An error that
// is ErrUnverified says that the image is not signed as that release; any other says that nothing is
// known about it, the registry not having answered for example. A person asked for it, so its
// requests are not held by the release check's switch (D-62), and ctx bounds them. With the check
// off nothing is offered (Target), so no update and no download gets here; this tells only when the
// switch is turned off while the request runs, which then goes on. It does not touch the database.
// A build that does not check for releases answers ErrUnavailable.
func (s *Service) FetchEvidence(ctx context.Context, version, digest string) (Evidence, error) {
	if !s.Checks() {
		return Evidence{}, ErrUnavailable
	}
	ctx = askedByPerson(ctx)
	bundles, err := s.source(ctx).Bundles(ctx, ServerRepository, digest)
	if err != nil {
		return Evidence{}, fmt.Errorf("read the signatures of %s: %w", version, err)
	}
	e := Evidence{Version: version, Digest: digest, Bundles: bundles}
	if err := s.verifyEvidence(ctx, s.trust.Load, e); err != nil {
		return Evidence{}, err
	}
	return e, nil
}

// VerifyEvidence checks kept signatures again, for an update that is about to start (D-08, D-62): the
// bytes are verified, and no stored verdict is looked at. It asks the registry nothing, and sigstore's
// mirror only when neither the cached nor the built-in trust root is usable; the switch does not hold
// that request either, as for FetchEvidence. It takes the version and the digest from e: the caller
// has compared them with what it is about to run. The errors are FetchEvidence's.
func (s *Service) VerifyEvidence(ctx context.Context, e Evidence) error {
	return s.verifyEvidence(askedByPerson(ctx), s.trust.LoadLocal, e)
}

// verifyEvidence judges e against the trust root that load gives.
func (s *Service) verifyEvidence(ctx context.Context, load func(context.Context) (root.TrustedMaterial, error), e Evidence) error {
	material, err := load(ctx)
	if err != nil {
		return fmt.Errorf("verify the server image of %s: %w", e.Version, err)
	}
	err = s.verifier.Verify(material, e.Version, e.Digest, e.Bundles)
	if errors.Is(err, ErrUnverified) {
		s.log.Warn("self-update: the server image is not signed as this release", "version", e.Version, "digest", e.Digest, "error", logText(err))
	}
	if err != nil {
		return fmt.Errorf("verify the server image of %s: %w", e.Version, err)
	}
	return nil
}

// personKey marks the context of work that a person asked for.
type personKey struct{}

func askedByPerson(ctx context.Context) context.Context {
	return context.WithValue(ctx, personKey{}, true)
}

// clientFor is the client that the requests of ctx go through: asked when a person asked for them
// and there is one, and the check's otherwise.
func clientFor(ctx context.Context, check, asked *http.Client) *http.Client {
	if ctx.Value(personKey{}) != nil && asked != nil {
		return asked
	}
	return check
}
