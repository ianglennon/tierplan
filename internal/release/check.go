// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/sigstore/sigstore-go/pkg/root"
	"golang.org/x/mod/semver"

	"github.com/ianglennon/tierplan/internal/store/sqlc"
)

// What a round says of one version, as it is stored.
const (
	// statusVerified is a release whose four images are there and are signed as that release.
	statusVerified = "verified"
	// statusIncomplete is a release with an image that is not there (D-11).
	statusIncomplete = "incomplete"
	// statusUnverified is a release with an image that is not signed as that release (D-12).
	statusUnverified = "unverified"
)

// maxCandidates is how many versions a round tries at most, from the highest down (D-10). The one that is
// on offer already is tried beyond them.
const maxCandidates = 3

// verdict is what a round found out about one version, with the digest of each of Images as far as
// it was asked.
type verdict struct {
	version string
	status  string
	digests [len(Images)]string
	// reused says that the verdict is a stored success, which is not written again.
	reused bool
}

// findings is what a round that did not fail found.
type findings struct {
	// offer is the highest version above the running one that verified; empty when none did.
	offer string
	// blocked is the highest version above the offer, or above the running one when there is none,
	// that is not offered, and reason its status (D-24). Empty when there is none.
	blocked, reason string
	// releases are those above the running version up to offer, highest first: empty when there is
	// no offer. A round records each, and reads their notes.
	releases []string
	// judged are the versions the round has a new verdict on.
	judged []verdict
	// tags are the tags of the server image, as the round read them.
	tags []string
}

// errRoundTooLong is why the context of a round that reached its limit ended.
var errRoundTooLong = errors.New("the check took longer than its limit")

// round looks for a release once and stores what it found.
//
// A round during which the check was off or was turned off, or during which the server stopped, is
// cancelled and not failed: it stores nothing (D-20). Off is told by the guard's count of what it
// refused and not by the error, since regclient can answer with an error of its own (its retry limit)
// after a refused request, and by asking once more, since the round may have had nothing left to
// send. It is asked a last time at the commit (commitUnlessOff). A round that ran out of time is
// failed, with timed_out. What a round came to is stored before it reads the release notes, so none of
// this takes back what it found: after the commit, only the notes are cut off.
func (s *Service) round(ctx context.Context) {
	// SwitchChanged ends this one. What the round found is stored under ctx.
	roundCtx, stop := context.WithCancel(ctx)
	defer stop()
	s.mu.Lock()
	s.asked, s.stop, s.stopped = false, stop, false
	s.mu.Unlock()

	// Off before it began: nothing is asked for and nothing read.
	out := Outcome{Cancelled: true, Err: ErrOff}
	if s.enabled() {
		out = s.checkOnce(ctx, roundCtx)
	}

	// Only now: what State reads once no round runs has to be what this one stored.
	s.mu.Lock()
	s.stop = nil
	if !out.Cancelled {
		s.attemptedAt = s.clock.Now().Round(0)
	}
	s.mu.Unlock()
	select {
	case s.rounded <- struct{}{}:
	default: // the scheduler has yet to look at the last one
	}
	if s.ended != nil {
		s.ended(out)
	}
}

// checkOnce is the work of one round, under roundCtx, and the storing of what it came to, under ctx.
// The round's limit spans the looking and the release notes, and not the storing between them.
func (s *Service) checkOnce(ctx, roundCtx context.Context) Outcome {
	refused, limited, failed := s.guard.OffRefusals(), s.guard.LimitAnswers(), s.guard.FailureAnswers()
	timed, done := s.withRoundLimit(roundCtx)
	defer done()
	found, err := s.find(timed)
	// An error that came of the limit says so by late alone: what was cut short can answer with its
	// context's error, or with one of its own.
	late := err != nil && errors.Is(context.Cause(timed), errRoundTooLong)
	cancelled := s.guard.OffRefusals() != refused || !s.enabled() || roundCtx.Err() != nil ||
		(err != nil && !late && reasonOf(err) == "")
	if cancelled {
		return Outcome{Cancelled: true, Err: err}
	}
	if late {
		return s.record(ctx, found, CodeTimedOut, fmt.Errorf("%w: %w", errRoundTooLong, err))
	}
	out := s.record(ctx, found, s.codeOf(err, limited, failed), err)
	if !out.Cancelled && out.Err == nil {
		// The offer is committed, so a slow GitHub can neither hold it back nor lose it (D-28).
		s.fetchNotes(timed, found.releases)
	}
	return out
}

// withRoundLimit is ctx, ended with errRoundTooLong at roundLimit by the service's clock. done ends
// it too and waits for what watched the clock.
func (s *Service) withRoundLimit(ctx context.Context) (limited context.Context, done func()) {
	limited, end := context.WithCancelCause(ctx)
	limit := s.clock.After(roundLimit)
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		select {
		case <-limit:
			end(errRoundTooLong)
		case <-limited.Done():
		}
	}()
	return limited, func() {
		end(nil)
		<-watched
	}
}

// codeOf is reasonOf, put right where regclient reports an answer of the registry as something else:
// limited and failed are the guard's counts from before the round.
func (s *Service) codeOf(err error, limited, failed uint64) string {
	code := reasonOf(err)
	if code != CodeRegistryRefused && code != CodeUnexpectedAnswer {
		return code
	}
	switch {
	case s.guard.LimitAnswers() != limited:
		return CodeRateLimited
	case s.guard.FailureAnswers() != failed:
		return CodeRegistryUnreachable
	}
	return code
}

// record stores what a round that was not cancelled found, and says what the round came to. err is
// what failed it and code why, both empty when it did not fail. The error's text goes to the log, as
// logText gives it, and nowhere else.
func (s *Service) record(ctx context.Context, found findings, code string, err error) Outcome {
	if err != nil {
		s.log.Warn("release check: the check failed", "reason", code, "error", logText(err))
	}
	if storeErr := s.save(ctx, found, code); storeErr != nil {
		if ctx.Err() != nil || errors.Is(storeErr, ErrOff) {
			return Outcome{Cancelled: true, Err: storeErr}
		}
		s.log.Error("release check: the result was not stored", "error", storeErr)
		return Outcome{Code: CodeUnexpectedAnswer, Err: errors.Join(err, storeErr)}
	}
	if err != nil {
		return Outcome{Code: code, Err: err}
	}
	return Outcome{Offer: found.offer}
}

// save writes a round in one transaction, so that it is stored whole or not at all. With code the
// round failed: only its time and the code are written, and the offer stays (D-16). Without it the
// offer and what is blocked are replaced by found's, each verdict is stored with the digests it was
// made on (D-13), and what is stored of a withdrawn release is taken back.
func (s *Service) save(ctx context.Context, found findings, code string) error {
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
		for _, v := range found.judged {
			var verifiedAt int64
			if v.status == statusVerified {
				verifiedAt = now
			}
			// The digests are in the order of Images.
			if err := q.SaveReleaseVersion(ctx, sqlc.SaveReleaseVersionParams{
				Version: v.version, Status: v.status, VerifiedAt: verifiedAt,
				ServerDigest: v.digests[0], AgentDigest: v.digests[1],
				IngressDigest: v.digests[2], KeepalivedDigest: v.digests[3],
			}); err != nil {
				return fmt.Errorf("store the release %s: %w", v.version, err)
			}
		}
		// After the verdicts, which a row that only says seen never replaces.
		for _, version := range found.releases {
			if err := q.RecordReleaseSeen(ctx, version); err != nil {
				return fmt.Errorf("store the release %s: %w", version, err)
			}
		}
		if err := s.withdraw(ctx, q, found.tags); err != nil {
			return err
		}
		if err := q.SaveReleaseCheck(ctx, sqlc.SaveReleaseCheckParams{
			CheckedAt: now, OfferedVersion: found.offer,
			BlockedVersion: found.blocked, BlockedReason: found.reason,
		}); err != nil {
			return fmt.Errorf("store the check: %w", err)
		}
	}
	return s.commitUnlessOff(tx)
}

// commitUnlessOff commits what the round under way has written, or answers ErrOff when the check is off or
// was turned off during the round, on again or not: the caller then rolls back. It decides under the lock
// that SwitchChanged takes, so once that has returned nothing more of the round is stored, however long
// the round waited for the one write connection, which the switch's own route holds first (D-20). That
// lock is only ever taken after the connection and never before it: nothing that holds it asks for one.
func (s *Service) commitUnlessOff(tx *sql.Tx) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped || !s.enabled() {
		return ErrOff
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// withdraw takes back the success stored of a release above the running one that tags, the complete
// list, no longer holds: later readers of the rows must not take it for one that can be installed.
func (s *Service) withdraw(ctx context.Context, q *sqlc.Queries, tags []string) error {
	rows, err := q.ListReleaseVersions(ctx)
	if err != nil {
		return fmt.Errorf("list the stored releases: %w", err)
	}
	for _, row := range rows {
		if row.Status != statusVerified || semver.Compare(row.Version, s.build.Version) <= 0 || slices.Contains(tags, TagOf(row.Version)) {
			continue
		}
		// The server image of it is not there: it is incomplete, and there is no digest of it.
		if err := q.SaveReleaseVersion(ctx, sqlc.SaveReleaseVersionParams{Version: row.Version, Status: statusIncomplete}); err != nil {
			return fmt.Errorf("store the withdrawn release %s: %w", row.Version, err)
		}
	}
	return nil
}

// find tries the releases above the running version, highest first and at most maxCandidates of them,
// until one verifies (D-10), and then the one that is on offer already. An error says that it could not tell: nothing it saw on the way is then a
// verdict, and a lower version is not tried in place of one that could not be judged.
func (s *Service) find(ctx context.Context) (findings, error) {
	var found findings
	source := s.source(ctx)
	tags, err := source.Tags(ctx, ServerRepository)
	if err != nil {
		return found, err
	}
	// TierPlan's versions are never deleted, so a list without one, or one that stops at the limit,
	// is not the list of them. To take it at its word would withdraw the offer (REL-03).
	if len(tags) >= tagLimit || !slices.ContainsFunc(tags, plainVersionTag.MatchString) {
		return found, fmt.Errorf("the %d tags of %s are no list of its releases", len(tags), ServerRepository)
	}
	found.tags = tags
	// Read on first need, and once.
	trust := sync.OnceValues(func() (root.TrustedMaterial, error) { return s.trust.Load(ctx) })
	tries, err := s.tries(ctx, tags)
	if err != nil {
		return found, err
	}
	for _, version := range tries {
		v, err := s.judge(ctx, source, trust, version)
		if err != nil {
			return found, err
		}
		if !v.reused {
			found.judged = append(found.judged, v)
		}
		if v.status == statusVerified {
			found.offer = version
			break
		}
		if found.blocked == "" {
			found.blocked, found.reason = version, v.status
		}
	}
	found.releases = inBetween(tags, s.build.Version, found.offer)
	return found, nil
}

// tries are the versions a round judges, in this order: the highest maxCandidates of tags, and the one on
// offer when it is among tags below them. Without it, whoever can write to the server package alone could
// push that many tags of versions that do not exist and have a verified release taken off offer.
func (s *Service) tries(ctx context.Context, tags []string) ([]string, error) {
	out := Candidates(tags, s.build.Version, maxCandidates)
	row, err := s.store.RQ.GetReleaseCheckState(ctx)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("read the stored offer: %w", err)
	}
	if offer := row.OfferedVersion; !slices.Contains(out, offer) && slices.Contains(Candidates(tags, s.build.Version, 0), offer) {
		out = append(out, offer)
	}
	return out, nil
}

// judge says of version whether its four images are there and signed as that release. An error says
// that it could not be judged.
func (s *Service) judge(ctx context.Context, source Source, trust func() (root.TrustedMaterial, error), version string) (verdict, error) {
	v := verdict{version: version}
	// Each tag is resolved once, and what is verified is that digest (D-12).
	for i, image := range Images {
		digest, err := source.Digest(ctx, image.Repository, TagOf(version))
		if errors.Is(err, ErrNoTag) {
			s.log.Info("release check: not every image of the release is published", "version", version, "missing", image.Component)
			v.status = statusIncomplete
			return v, nil
		}
		if err != nil {
			return v, err
		}
		v.digests[i] = digest
	}
	// A cosign signature covers a digest and says nothing about the repository or the component: its
	// statement has a subject with a digest and no name, and an empty predicate, so there is nothing in
	// it to compare a repository with. A genuine image of the same release under another image's tag
	// would pass every signature check. So the four have to be four different ones, and this is asked
	// before any signature is. What is left is two genuine images of one release swapped with each
	// other, which are still four different signed digests: risk 113 of docs/threat-model.md.
	if different := slices.Compact(slices.Sorted(slices.Values(v.digests[:]))); len(different) != len(Images) {
		s.log.Warn("release check: two images of the release are one and the same", "version", version, "digests", v.digests)
		v.status = statusUnverified
		return v, nil
	}
	reused, err := s.verifiedBefore(ctx, v)
	if err != nil {
		return v, err
	}
	if reused {
		v.status, v.reused = statusVerified, true
		return v, nil
	}
	material, err := trust()
	if err != nil {
		return v, err
	}
	for i, image := range Images {
		bundles, err := source.Bundles(ctx, image.Repository, v.digests[i])
		if err != nil {
			return v, err
		}
		err = s.verifier.Verify(material, version, v.digests[i], bundles)
		if errors.Is(err, ErrUnverified) {
			s.log.Warn("release check: an image is not signed as this release", "version", version, "component", image.Component, "digest", v.digests[i], "error", logText(err))
			v.status = statusUnverified
			return v, nil
		}
		if err != nil {
			return v, fmt.Errorf("verify the %s image of %s: %w", image.Component, version, err)
		}
	}
	v.status = statusVerified
	return v, nil
}

// verifiedBefore says whether v's version was verified with exactly these four digests (D-13). A tag
// that moved since makes it false, and all four are verified again. The stored success saves a round
// the signature checks and no more: what installs a release (Phase 52) verifies again and does not
// rely on this row.
func (s *Service) verifiedBefore(ctx context.Context, v verdict) (bool, error) {
	row, err := s.store.RQ.GetReleaseVersion(ctx, v.version)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read the stored release %s: %w", v.version, err)
	}
	// In the order of Images.
	stored := [len(Images)]string{row.ServerDigest, row.AgentDigest, row.IngressDigest, row.KeepalivedDigest}
	return row.Status == statusVerified && stored == v.digests, nil
}
