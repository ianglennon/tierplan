// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"context"
	"errors"
	"fmt"

	"github.com/ianglennon/tierplan/internal/store/sqlc"
)

// statusVerified is the stored status of a release whose four images are signed as that release.
const statusVerified = "verified"

// verifiedRelease is a version a round can offer, with the digest of each of Images that was verified. The
// zero value is that there is none.
type verifiedRelease struct {
	version string
	digests [len(Images)]string
}

// round looks for a release once and stores what it found.
//
// A round during which the check was off, or during which the server stopped, is cancelled and not
// failed: it stores nothing (D-20). Off is told by the guard's count of what it refused and not by
// err, since regclient can answer with an error of its own (its retry limit) after a refused
// request, and by asking once more, since the round may have had nothing left to send.
func (s *Service) round(ctx context.Context) {
	refused := s.guard.OffRefusals()
	found, err := s.find(ctx)
	cancelled := s.guard.OffRefusals() != refused || !s.enabled() || ctx.Err() != nil

	out := Outcome{Cancelled: true, Err: err}
	if !cancelled {
		out = s.record(ctx, found, err)
	}
	// Only now: what State reads once no round runs has to be what this one stored.
	s.mu.Lock()
	s.checking = false
	s.mu.Unlock()
	if s.ended != nil {
		s.ended(out)
	}
}

// record stores what a round that was not cancelled found, and says what the round came to.
func (s *Service) record(ctx context.Context, found verifiedRelease, err error) Outcome {
	code := ""
	if err != nil {
		code = CodeUnexpectedAnswer
		s.log.Warn("release check: the check failed", "reason", code, "error", err)
	}
	if storeErr := s.save(ctx, found, code); storeErr != nil {
		if ctx.Err() != nil {
			return Outcome{Cancelled: true, Err: storeErr}
		}
		s.log.Error("release check: the result was not stored", "error", storeErr)
		return Outcome{Code: CodeUnexpectedAnswer, Err: errors.Join(err, storeErr)}
	}
	if err != nil {
		return Outcome{Code: code, Err: err}
	}
	return Outcome{Offer: found.version}
}

// save writes a round in one transaction, so that it is stored whole or not at all. With code the
// round failed: only its time and the code are written, and the offer stays (D-16). Without it the
// offer is replaced by found, whose verified digests are stored with it (D-13).
func (s *Service) save(ctx context.Context, found verifiedRelease, code string) error {
	tx, err := s.store.Write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	q := s.store.Q.WithTx(tx)
	now := s.clock.Now().UnixNano()

	if code != "" {
		if err := q.SaveReleaseCheckFailure(ctx, sqlc.SaveReleaseCheckFailureParams{CheckedAt: now, Code: code}); err != nil {
			return fmt.Errorf("store the failed check: %w", err)
		}
	} else {
		if found.version != "" {
			// The digests are in the order of Images.
			if err := q.SaveReleaseVersion(ctx, sqlc.SaveReleaseVersionParams{
				Version: found.version, Status: statusVerified, VerifiedAt: now,
				ServerDigest: found.digests[0], AgentDigest: found.digests[1],
				IngressDigest: found.digests[2], KeepalivedDigest: found.digests[3],
			}); err != nil {
				return fmt.Errorf("store the release %s: %w", found.version, err)
			}
		}
		if err := q.SaveReleaseCheck(ctx, sqlc.SaveReleaseCheckParams{CheckedAt: now, OfferedVersion: found.version}); err != nil {
			return fmt.Errorf("store the check: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// find returns the newest release above the running version when all four of its images exist and
// verify, and the zero value when it has none to offer. An error says that it could not tell.
func (s *Service) find(ctx context.Context) (verifiedRelease, error) {
	none := verifiedRelease{}
	source := newGHCR(s.client, s.userAgent, s.log)
	tags, err := source.Tags(ctx, ServerRepository)
	if err != nil {
		return none, err
	}
	candidates := Candidates(tags, s.build.Version, 1)
	if len(candidates) == 0 {
		return none, nil
	}
	found := verifiedRelease{version: candidates[0]}
	// Each tag is resolved once, and what is verified is that digest (D-12).
	for i, image := range Images {
		found.digests[i], err = source.Digest(ctx, image.Repository, TagOf(found.version))
		if errors.Is(err, ErrNoTag) {
			s.log.Info("release check: not every image of the release is published", "version", found.version, "missing", image.Component)
			return none, nil
		}
		if err != nil {
			return none, err
		}
	}
	trust, err := s.trust.Load(ctx)
	if err != nil {
		return none, err
	}
	for i, image := range Images {
		bundles, err := source.Bundles(ctx, image.Repository, found.digests[i])
		if err != nil {
			return none, err
		}
		err = s.verifier.Verify(trust, found.version, found.digests[i], bundles)
		if errors.Is(err, ErrUnverified) {
			s.log.Warn("release check: an image is not signed as this release", "version", found.version, "component", image.Component, "digest", found.digests[i], "error", err)
			return none, nil
		}
		if err != nil {
			return none, fmt.Errorf("verify the %s image of %s: %w", image.Component, found.version, err)
		}
	}
	return found, nil
}
