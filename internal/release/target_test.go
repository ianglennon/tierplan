// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// Index digests as a round stores them, one for each image.
var (
	testServerDigest     = "sha256:" + strings.Repeat("a", 64)
	testAgentDigest      = "sha256:" + strings.Repeat("b", 64)
	testIngressDigest    = "sha256:" + strings.Repeat("c", 64)
	testKeepalivedDigest = "sha256:" + strings.Repeat("d", 64)
)

// verifiedRow is the stored row of a release whose four images verified.
func verifiedRow(version string) sqlc.SaveReleaseVersionParams {
	return sqlc.SaveReleaseVersionParams{
		Version: version, Status: statusVerified, VerifiedAt: 1,
		ServerDigest: testServerDigest, AgentDigest: testAgentDigest,
		IngressDigest: testIngressDigest, KeepalivedDigest: testKeepalivedDigest,
	}
}

// targetRig is a service and the database it reads, with no round and no network.
type targetRig struct {
	*Service
	store *store.Store
	off   bool
}

func newTargetRig(t *testing.T, version, sourceURL string) *targetRig {
	t.Helper()
	r := &targetRig{store: newTestStore(t)}
	r.Service = New(Options{
		Store: r.store, Version: version, SourceURL: sourceURL,
		Enabled: func() bool { return !r.off },
		Log:     slog.New(slog.DiscardHandler),
	})
	return r
}

func (r *targetRig) row(t *testing.T, p sqlc.SaveReleaseVersionParams) {
	t.Helper()
	if err := r.store.Q.SaveReleaseVersion(testsupport.Context(t), p); err != nil {
		t.Fatal(err)
	}
}

// succeeded stores what a round that did not fail leaves.
func (r *targetRig) succeeded(t *testing.T, offered, blocked string) {
	t.Helper()
	p := sqlc.SaveReleaseCheckParams{CheckedAt: time.Now().UnixNano(), OfferedVersion: offered, BlockedVersion: blocked}
	if blocked != "" {
		p.BlockedReason = "unverified"
	}
	if err := r.store.Q.SaveReleaseCheck(testsupport.Context(t), p); err != nil {
		t.Fatal(err)
	}
}

func (r *targetRig) failed(t *testing.T) {
	t.Helper()
	err := r.store.Q.SaveReleaseCheckFailure(testsupport.Context(t),
		sqlc.SaveReleaseCheckFailureParams{CheckedAt: time.Now().UnixNano(), Code: CodeRegistryUnreachable})
	if err != nil {
		t.Fatal(err)
	}
}

func (r *targetRig) skip(t *testing.T, version string) {
	t.Helper()
	value, err := json.Marshal(Skip{Version: version, UserName: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	err = r.store.Q.UpsertSetting(testsupport.Context(t), sqlc.UpsertSettingParams{Key: SettingSkip, Value: string(value)})
	if err != nil {
		t.Fatal(err)
	}
}

// TestTarget: the release to move to with a reference pinned to its verified digest (D-10, D-17.4),
// and without one exactly one reason, up to date only where TierPlan updates says it (D-22).
func TestTarget(t *testing.T) {
	t.Parallel()
	t.Run("an offered release", testTargetOffered)
	t.Run("an offer that is not verified", testTargetNotVerified)
	t.Run("no release to move to", testTargetNone)
	t.Run("a database that cannot be read", testTargetUnreadable)
}

func testTargetOffered(t *testing.T) {
	t.Parallel()
	r := newTargetRig(t, "v0.3.0", repositoryURL)
	r.row(t, verifiedRow("v0.4.0"))
	r.succeeded(t, "v0.4.0", "")

	for _, skipped := range []bool{false, true} {
		if skipped {
			r.skip(t, "v0.4.0")
		}
		got, err := r.Target(testsupport.Context(t))
		want := Target{Version: "v0.4.0", Digest: testServerDigest, Verified: true, Skipped: skipped}
		if err != nil || got != want {
			t.Fatalf("skipped %v: Target = %+v, %v; want %+v", skipped, got, err, want)
		}
		if image := "ghcr.io/ianglennon/tierplan:0.4.0@" + testServerDigest; got.Image() != image {
			t.Errorf("skipped %v: Image() = %q, want %q", skipped, got.Image(), image)
		}
		if pinned := "ghcr.io/ianglennon/tierplan@" + testServerDigest; got.Pinned() != pinned {
			t.Errorf("skipped %v: Pinned() = %q, want %q", skipped, got.Pinned(), pinned)
		}
	}
}

func testTargetNotVerified(t *testing.T) {
	t.Parallel()
	without := func(change func(*sqlc.SaveReleaseVersionParams)) *sqlc.SaveReleaseVersionParams {
		p := verifiedRow("v0.4.0")
		change(&p)
		return &p
	}
	for _, tc := range []struct {
		name string
		row  *sqlc.SaveReleaseVersionParams
		// digest is the stored server digest wanted, "" for none.
		digest string
	}{
		{name: "no row of the offered version"},
		{name: "a status other than verified", row: without(func(p *sqlc.SaveReleaseVersionParams) { p.Status = "unverified" }), digest: testServerDigest},
		{name: "no server digest", row: without(func(p *sqlc.SaveReleaseVersionParams) { p.ServerDigest = "" })},
		{name: "no agent digest", row: without(func(p *sqlc.SaveReleaseVersionParams) { p.AgentDigest = "" }), digest: testServerDigest},
		{name: "no ingress digest", row: without(func(p *sqlc.SaveReleaseVersionParams) { p.IngressDigest = "" }), digest: testServerDigest},
		{name: "no keepalived digest", row: without(func(p *sqlc.SaveReleaseVersionParams) { p.KeepalivedDigest = "" }), digest: testServerDigest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newTargetRig(t, "v0.3.0", repositoryURL)
			if tc.row != nil {
				r.row(t, *tc.row)
			}
			r.succeeded(t, "v0.4.0", "")

			got, err := r.Target(testsupport.Context(t))
			want := Target{Version: "v0.4.0", Digest: tc.digest}
			if err != nil || got != want {
				t.Fatalf("Target = %+v, %v; want %+v", got, err, want)
			}
			if got.Image() != "" {
				t.Errorf("Image() = %q, want none: the digest was not verified", got.Image())
			}
			pinned := ""
			if tc.digest != "" {
				pinned = ServerRepository + "@" + tc.digest
			}
			if got.Pinned() != pinned {
				t.Errorf("Pinned() = %q, want %q", got.Pinned(), pinned)
			}
		})
	}
}

func testTargetNone(t *testing.T) {
	t.Parallel()
	// offered is a release that would be on offer, so that a build or a switch that hides it is seen.
	offered := func(t *testing.T, r *targetRig) {
		r.row(t, verifiedRow("v0.4.0"))
		r.succeeded(t, "v0.4.0", "")
	}
	for _, tc := range []struct {
		name, version, source string
		setup                 func(*testing.T, *targetRig)
		want                  NoTarget
	}{
		{name: "a build that is no release", version: "dev", setup: offered, want: NoTargetNotRelease},
		{name: "a build of another source", source: "https://example.org/fork", setup: offered, want: NoTargetOtherSource},
		{name: "the check is off", setup: func(t *testing.T, r *targetRig) {
			offered(t, r)
			r.off = true
		}, want: NoTargetCheckOff},
		{name: "no round has ended", want: NoTargetNeverChecked},
		{name: "the first round is running", setup: func(t *testing.T, r *targetRig) {
			// Nothing runs the service, so the round that is asked for stays one that is under way.
			if _, _, err := r.CheckNow(testsupport.Context(t)); err != nil {
				t.Fatal(err)
			}
		}, want: NoTargetNeverChecked},
		{name: "rounds but none that succeeded", setup: func(t *testing.T, r *targetRig) { r.failed(t) }, want: NoTargetNeverSucceeded},
		{name: "a failed round after a success", setup: func(t *testing.T, r *targetRig) {
			r.succeeded(t, "", "")
			r.failed(t)
		}, want: NoTargetNoneOffered},
		{name: "a version that is held back", setup: func(t *testing.T, r *targetRig) { r.succeeded(t, "", "v0.4.0") }, want: NoTargetNoneOffered},
		{name: "a skipped higher version with a lower one stored", setup: func(t *testing.T, r *targetRig) {
			offered(t, r)
			r.skip(t, "v0.5.0")
		}, want: NoTargetNoneOffered},
		{name: "a clean round with nothing newer", setup: func(t *testing.T, r *targetRig) { r.succeeded(t, "", "") }, want: NoTargetUpToDate},
		{name: "a held back version that runs by now", setup: func(t *testing.T, r *targetRig) { r.succeeded(t, "", "v0.3.0") }, want: NoTargetUpToDate},
		{name: "an offer that runs by now", setup: func(t *testing.T, r *targetRig) { r.succeeded(t, "v0.3.0", "") }, want: NoTargetUpToDate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			version, source := tc.version, tc.source
			if version == "" {
				version = "v0.3.0"
			}
			if source == "" {
				source = repositoryURL
			}
			r := newTargetRig(t, version, source)
			if tc.setup != nil {
				tc.setup(t, r)
			}
			got, err := r.Target(testsupport.Context(t))
			if want := (Target{None: tc.want}); err != nil || got != want {
				t.Fatalf("Target = %+v, %v; want %+v", got, err, want)
			}
			if got.Image() != "" || got.Pinned() != "" {
				t.Errorf("Image() = %q, Pinned() = %q; want none", got.Image(), got.Pinned())
			}
		})
	}
}

func testTargetUnreadable(t *testing.T) {
	t.Parallel()
	for _, table := range []string{"release_check_state", "release_versions"} {
		t.Run(table, func(t *testing.T) {
			t.Parallel()
			r := newTargetRig(t, "v0.3.0", repositoryURL)
			r.row(t, verifiedRow("v0.4.0"))
			r.succeeded(t, "v0.4.0", "")
			if _, err := r.store.Write.ExecContext(testsupport.Context(t), "DROP TABLE "+table); err != nil {
				t.Fatal(err)
			}
			got, err := r.Target(testsupport.Context(t))
			if err == nil || got != (Target{}) {
				t.Fatalf("Target = %+v, %v; want an error and no reason", got, err)
			}
		})
	}
}
