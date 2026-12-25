// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/sigstore/sigstore-go/pkg/root"

	"github.com/ianglennon/tierplan/internal/release/releasetest"
	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// TestPublishedRelease is the check of a published release with the code that will judge it: a person
// runs it after the release workflow has finished (docs/release-checklist.md), with the new version:
//
//	TIERPLAN_VERIFY_RELEASE=X.Y.Z go test ./internal/release -run '^TestPublishedRelease$' -count=1 -v
//
// It is the one test of the release check that can contact public hosts (ghcr.io, the host it sends a
// blob to and sigstore's mirror), only when that variable is set, and never in CI (D-33). No workflow,
// make target or script sets it. The other tests here run without it and contact nothing.

// envVerifyRelease holds the version to verify, as its image tag is written: 0.5.0.
const envVerifyRelease = "TIERPLAN_VERIFY_RELEASE"

// publishedBase makes the transport that the requests go through, behind the guard. It is called once a
// version has been read and not before.
type publishedBase func(userAgent string) http.RoundTripper

// productionBase is the transport of a server.
func productionBase(userAgent string) http.RoundTripper { return newBase(userAgent) }

func TestPublishedRelease(t *testing.T) {
	publishedRelease(t, os.Getenv(envVerifyRelease), productionBase)
}

// publishedRelease is the whole of TestPublishedRelease, for the value of its variable.
func publishedRelease(t *testing.T, value string, base publishedBase) {
	t.Helper()
	if value == "" {
		t.Skipf("set %s=X.Y.Z to verify a published release; it contacts ghcr.io and sigstore's mirror", envVerifyRelease)
	}
	ctx, cancel := context.WithTimeout(testsupport.Context(t), roundLimit)
	defer cancel()
	// Production order: the mirror, then the copy a run keeps, here an empty directory, then the built-in root.
	lines, err := verifyPublished(ctx, t, value, base, nil)
	for _, line := range lines {
		t.Log(line)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// verifyPublished judges the release value names as a round of a server does, from the server image's
// tags to the four signatures, over a database and a data directory of its own. It returns what to tell:
// the four digests and which trusted root was used. embedded is the root of the last step; nil is the
// built-in one.
func verifyPublished(ctx context.Context, t *testing.T, value string, base publishedBase, embedded []byte) ([]string, error) {
	t.Helper()
	if !plainVersionTag.MatchString(value) {
		return nil, fmt.Errorf("%s is %q, want a version written X.Y.Z, without a v", envVerifyRelease, value)
	}
	version := "v" + value
	var logged strings.Builder
	s := New(Options{
		Store: storetest.New(t), DataDir: t.TempDir(), Version: version, SourceURL: repositoryURL,
		Transport: base(userAgentOf(version)), EmbeddedRoot: embedded,
		Log: slog.New(slog.NewTextHandler(&logged, nil)),
	})
	source := s.source(ctx)
	tags, err := source.Tags(ctx, ServerRepository)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(tags, value) {
		return nil, fmt.Errorf("%s has no tag %s", ServerRepository, value)
	}
	trust := sync.OnceValues(func() (root.TrustedMaterial, error) { return s.trust.Load(ctx) })
	v, err := s.judge(ctx, source, trust, version)
	if err != nil {
		return nil, fmt.Errorf("%s could not be judged: %w\n%s", version, err, logged.String())
	}
	if v.status != statusVerified {
		return nil, fmt.Errorf("%s is %s, so no TierPlan offers it\n%s", version, v.status, logged.String())
	}

	// The loader says in the log which steps gave no root.
	used := "as sigstore's mirror has it now"
	switch log := logged.String(); {
	case strings.Contains(log, "was not read from the cache"):
		used = "the one built in: the mirror was not read\n" + log
	case strings.Contains(log, "was not read from the mirror"):
		used = "not the one on the mirror, which was not read\n" + log
	}
	lines := []string{version + " verifies as a TierPlan server judges it", "trusted root: " + used}
	for i, image := range Images {
		lines = append(lines, image.Repository+"@"+v.digests[i])
	}
	return lines, nil
}

// TestPublishedReleaseIsGated: without the variable TestPublishedRelease is skipped and no transport is
// made, and a value that is not X.Y.Z fails before one is.
func TestPublishedReleaseIsGated(t *testing.T) {
	t.Parallel()
	made := 0
	counting := func(string) http.RoundTripper {
		made++
		return roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("no request may be made")
		})
	}
	var skipped bool
	t.Run("unset", func(t *testing.T) {
		defer func() { skipped = t.Skipped() }()
		publishedRelease(t, "", counting)
	})
	if !skipped {
		t.Error("without the variable the test was not skipped")
	}
	for _, value := range []string{"v0.5.0", "0.5", "0.5.0-rc.1", "latest", " 0.5.0", "01.0.0"} {
		if _, err := verifyPublished(testsupport.Context(t), t, value, counting, nil); err == nil {
			t.Errorf("%q was taken for a version", value)
		}
	}
	if made != 0 {
		t.Errorf("%d transports were made, want none", made)
	}
}

// TestPublishedReleaseOnFixtures runs what TestPublishedRelease runs over the v0.4.0 registry objects
// kept here, so that the person who sets the variable does not meet a check that never ran. It contacts
// nothing.
func TestPublishedReleaseOnFixtures(t *testing.T) {
	t.Parallel()
	offline := func(string) http.RoundTripper { return releasetest.NewRegistry() }
	lines, err := verifyPublished(testsupport.Context(t), t, "0.4.0", offline, releasetest.TrustedRoot())
	if err != nil {
		t.Fatal(err)
	}
	told := strings.Join(lines, "\n")
	for _, image := range Images {
		digest := releasetest.Refs()[image.Repository]["0.4.0"]
		if want := image.Repository + "@" + digest; digest == "" || !strings.Contains(told, want) {
			t.Errorf("the report does not hold %q:\n%s", want, told)
		}
	}
	// The registry of the tests is no mirror of sigstore.
	if !strings.Contains(told, "trusted root: the one built in") {
		t.Errorf("the report does not say which root was used:\n%s", told)
	}
	if _, err := verifyPublished(testsupport.Context(t), t, "0.4.1", offline, releasetest.TrustedRoot()); err == nil {
		t.Error("a version that is not published verified")
	}
}
