// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulndb

import (
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/registry/registrytest"
	"github.com/ianglennon/tierplan/proto/dbwire"
	"github.com/ianglennon/tierplan/proto/dbwire/dbwiretest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// staleRig promotes a first build from the first of three registries, then returns the rig with the registries,
// the build in use and an older build to publish. The 31-02 maintainer condition: a lagging pull-through
// cache (mirror.gcr.io) serves a layer older than the DB in use.
type staleRig struct {
	rg      *rig
	regs    [3]*registrytest.Registry
	inUse   dbwiretest.Blob
	older   dbwiretest.Blob
	newer   dbwiretest.Blob
	builtAt time.Time
}

func newStaleRig(t *testing.T) *staleRig {
	t.Helper()
	now := newClock().Now()
	s := &staleRig{builtAt: now.Add(-24 * time.Hour)}
	s.inUse = dbwiretest.BuildBlob(t, dbwiretest.Options{UpdatedAt: s.builtAt, PadDBTo: baseUnpacked})
	s.older = dbwiretest.BuildBlob(t, dbwiretest.Options{UpdatedAt: s.builtAt.Add(-6 * time.Hour), PadDBTo: baseUnpacked})
	s.newer = dbwiretest.BuildBlob(t, dbwiretest.Options{UpdatedAt: s.builtAt.Add(6 * time.Hour), PadDBTo: baseUnpacked})
	for i := range s.regs {
		s.regs[i] = registrytest.New(t, registrytest.Options{})
		publish(s.regs[i], s.inUse)
	}
	s.rg = newRig(t, ep(s.regs[0]), ep(s.regs[1]), ep(s.regs[2]))
	if out, err := s.rg.m.Refresh(testsupport.Context(t), 2); err != nil || out.State != OutcomePromoted {
		t.Fatalf("the first refresh = %+v, %v", out, err)
	}
	s.rg.clock.Advance(time.Minute)
	return s
}

// requireNotNewer checks the outcome and the row of a refresh that found nothing newer and recorded no failure.
func (s *staleRig) requireNotNewer(t *testing.T, out Outcome, ref string) {
	t.Helper()
	if out.State != OutcomeUnchanged || out.Code != "" || out.Digest != s.inUse.Digest {
		t.Fatalf("outcome = %+v, want unchanged on %s with no code", out, s.inUse.Digest)
	}
	row := mustRow(t, s.rg, 2)
	if row.Digest != s.inUse.Digest || !row.BuiltAt.Equal(s.builtAt) || row.PrevDigest != "" {
		t.Fatalf("row = %+v, want the first DB still in use", row)
	}
	if row.LastErrorCode != "" || row.ConsecutiveFailures != 0 {
		t.Fatalf("a failure was recorded for a layer that was only not newer: %+v", row)
	}
	if !row.LastCheckAt.Equal(s.rg.clock.Now()) || row.UpstreamRef != ref || row.ManifestDigest == "" {
		t.Fatalf("the check was not recorded against %s: %+v", ref, row)
	}
	if got, ok := s.rg.m.Latest(2); !ok || got.Digest != s.inUse.Digest {
		t.Fatalf("Latest = %+v, %v; the DB in use must stay", got, ok)
	}
	if got := blobFiles(t, s.rg, 2); len(got) != 1 || got[0] != fileOf(s.inUse) {
		t.Fatalf("blob directory holds %v, want only the blob in use", got)
	}
}

func TestStaleLayerFromAFallbackIsNotNewer(t *testing.T) {
	s := newStaleRig(t)
	// The first upstream answers 429; the second is a pull-through cache that lags a build; the third
	// answers 500.
	s.regs[0].SetRateLimitAfter(0)
	publish(s.regs[1], s.older)
	s.regs[2].SetRateLimitAfter(0)

	out, err := s.rg.m.Refresh(testsupport.Context(t), 2)
	if err != nil {
		t.Fatal(err)
	}
	s.requireNotNewer(t, out, upstreamRef(ep(s.regs[1])))
	if s.regs[1].BlobGets() != 1 {
		t.Fatalf("blob GETs on the lagging fallback = %d, want 1 (the age is only known after the download)", s.regs[1].BlobGets())
	}
}

func TestStaleLayerFromAFallbackStillTriesTheNextUpstream(t *testing.T) {
	s := newStaleRig(t)
	s.regs[0].SetRateLimitAfter(0)
	publish(s.regs[1], s.older)
	publish(s.regs[2], s.newer)

	out, err := s.rg.m.Refresh(testsupport.Context(t), 2)
	if err != nil {
		t.Fatal(err)
	}
	if out.State != OutcomePromoted || out.Digest != s.newer.Digest || out.Ref != upstreamRef(ep(s.regs[2])) {
		t.Fatalf("outcome = %+v, want the third upstream's newer build promoted", out)
	}
	if row := mustRow(t, s.rg, 2); row.LastErrorCode != "" || row.PrevDigest != s.inUse.Digest {
		t.Fatalf("row = %+v, want a clean promotion over the first build", row)
	}
}

func TestStaleLayerBehindAServerErrorIsStillNotNewer(t *testing.T) {
	s := newStaleRig(t)
	// A 5xx on the first upstream, an older layer on the second: still no failure.
	broken := brokenEndpoint(t)
	s.rg.eps[broken.host] = broken
	s.rg.m.Defaults = []string{broken.host + "/" + trivyRepoPath, ep(s.regs[1]).host + "/" + trivyRepoPath}
	publish(s.regs[1], s.older)

	out, err := s.rg.m.Refresh(testsupport.Context(t), 2)
	if err != nil {
		t.Fatal(err)
	}
	s.requireNotNewer(t, out, upstreamRef(ep(s.regs[1])))
}

func TestOlderLayerFromTheFirstUpstreamStaysOlderBuild(t *testing.T) {
	s := newStaleRig(t)
	publish(s.regs[0], s.older)
	publish(s.regs[1], s.newer)
	heads, gets := s.regs[1].Heads(), s.regs[1].Gets()

	out, err := s.rg.m.Refresh(testsupport.Context(t), 2)
	if err != nil {
		t.Fatal(err)
	}
	if out.State != OutcomeFailed || out.Code != dbwire.ErrOlderBuild {
		t.Fatalf("outcome = %+v, want failed older_build", out)
	}
	if s.regs[1].Heads() != heads || s.regs[1].Gets() != gets {
		t.Fatal("the walk went on to the second upstream after an older build from the first")
	}
	row := mustRow(t, s.rg, 2)
	if row.Digest != s.inUse.Digest || row.LastErrorCode != dbwire.ErrOlderBuild || row.ConsecutiveFailures != 1 {
		t.Fatalf("row = %+v, want older_build recorded and the first DB in use", row)
	}
}

func TestOlderLayerFromTheOverrideStaysOlderBuild(t *testing.T) {
	s := newStaleRig(t)
	// The override is the second registry, which would be a fallback in the default order. It is the only
	// upstream tried, so it counts as the first.
	s.rg.setUpstream(s.regs[1].Host() + "/" + trivyRepoPath)
	publish(s.regs[1], s.older)

	out, err := s.rg.m.Refresh(testsupport.Context(t), 2)
	if err != nil {
		t.Fatal(err)
	}
	if out.State != OutcomeFailed || out.Code != dbwire.ErrOlderBuild {
		t.Fatalf("outcome = %+v, want failed older_build", out)
	}
	row := mustRow(t, s.rg, 2)
	if row.Digest != s.inUse.Digest || row.LastErrorCode != dbwire.ErrOlderBuild {
		t.Fatalf("row = %+v, want older_build recorded and the first DB in use", row)
	}
}

func TestEveryUpstreamFailingStillFailsWithFetchFailed(t *testing.T) {
	s := newStaleRig(t)
	for _, r := range s.regs {
		r.SetRateLimitAfter(0)
	}
	out, err := s.rg.m.Refresh(testsupport.Context(t), 2)
	if err != nil {
		t.Fatal(err)
	}
	if out.State != OutcomeFailed || out.Code != dbwire.ErrFetchFailed {
		t.Fatalf("outcome = %+v, want failed fetch_failed: a 429 or a 5xx is still a registry error", out)
	}
}
