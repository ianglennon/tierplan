// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/release/releasetest"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// evidenceRig is a v0.3.0 service that judges with the real verifier, over the fixtures' registry
// and a mirror of sigstore's made here that holds the public root. Its built-in root is unusable, so
// that a signature can be judged with what the mirror gave alone.
type evidenceRig struct {
	*Service
	registry *releasetest.Registry
	mirror   *releasetest.TUF
	recorder *releasetest.Recorder
	// off is the check's switch, turned off.
	off bool
}

// newEvidenceRig is a rig over dir as its data directory. st may be nil: a rig without a database
// stops the test at the first use of one.
func newEvidenceRig(t *testing.T, dir string, st *store.Store) *evidenceRig {
	t.Helper()
	r := &evidenceRig{
		registry: releasetest.NewRegistry(),
		mirror:   releasetest.NewTUF(releasetest.TrustedRoot(), time.Now().Add(time.Hour)),
	}
	r.recorder = releasetest.NewRecorder(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == trustRootHost {
			return r.mirror.RoundTrip(req)
		}
		return r.registry.RoundTrip(req)
	}))
	r.Service = New(Options{
		Store: st, DataDir: dir, Version: "v0.3.0", SourceURL: repositoryURL,
		Enabled: func() bool { return !r.off }, Transport: r.recorder, EmbeddedRoot: []byte("{"),
		Log: slog.New(slog.DiscardHandler),
	})
	trust, ok := r.trust.(*tufTrust)
	if !ok {
		t.Fatalf("the trust of a service is a %T", r.trust)
	}
	trust.anchor = r.mirror.Root()
	return r
}

func (r *evidenceRig) asked() int { return len(r.recorder.Requests()) }

// fetch is the evidence of the server image of v0.4.0.
func (r *evidenceRig) fetch(t *testing.T) Evidence {
	t.Helper()
	digest, _ := releaseDigest(t, ServerRepository)
	e, err := r.FetchEvidence(testsupport.Context(t), "v0.4.0", digest)
	if err != nil {
		t.Fatalf("FetchEvidence: %v", err)
	}
	return e
}

func TestFetchEvidence(t *testing.T) {
	digest, bundles := releaseDigest(t, ServerRepository)

	// Off or on, what a person asked for is read, under the rules of the check.
	for name, off := range map[string]bool{"the check on": false, "the check off": true} {
		t.Run(name, func(t *testing.T) {
			r := newEvidenceRig(t, t.TempDir(), nil)
			r.off = off
			e := r.fetch(t)
			if e.Version != "v0.4.0" || e.Digest != digest || !slices.EqualFunc(e.Bundles, bundles, bytes.Equal) {
				t.Errorf("the evidence of %q %q with %d bundles, want the server image's %d", e.Version, e.Digest, len(e.Bundles), len(bundles))
			}
			r.recorder.Check(t, "v0.3.0")
			if !slices.Contains(r.recorder.Hosts(), trustRootHost) {
				t.Errorf("hosts asked: %v, want the mirror among them: the order is the check's", r.recorder.Hosts())
			}
			for _, req := range r.registry.Requests() {
				if strings.Contains(req.Path, "tierplan-") {
					t.Errorf("%s was asked for, and only the server image matters here", req.Path)
				}
			}
			// The switch still holds what the check itself sends.
			if err := get(t, r.client, "https://ghcr.io/v2/"); off && !errors.Is(err, ErrOff) {
				t.Errorf("a request of the check while it is off: %v, want ErrOff", err)
			}
		})
	}

	for name, tc := range map[string]struct{ version, digest string }{
		"signed as another release": {version: "v0.5.0", digest: digest},
		"an image without a signature": {
			version: "v0.4.0", digest: "sha256:" + strings.Repeat("0", 64),
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newEvidenceRig(t, t.TempDir(), nil)
			e, err := r.FetchEvidence(testsupport.Context(t), tc.version, tc.digest)
			if !errors.Is(err, ErrUnverified) || e.Bundles != nil || e.Digest != "" {
				t.Errorf("FetchEvidence: %d bundles with %v, want none and ErrUnverified", len(e.Bundles), err)
			}
		})
	}

	// Nothing is known then, which is another thing than a signature that does not pass.
	t.Run("the registry does not answer", func(t *testing.T) {
		r := newEvidenceRig(t, t.TempDir(), nil)
		r.registry.Fail(http.StatusServiceUnavailable)
		e, err := r.FetchEvidence(testsupport.Context(t), "v0.4.0", digest)
		if err == nil || errors.Is(err, ErrUnverified) || e.Bundles != nil {
			t.Errorf("FetchEvidence: %d bundles with %v, want none and an error that is not ErrUnverified", len(e.Bundles), err)
		}
	})

	t.Run("a build that does not check", func(t *testing.T) {
		r := newEvidenceRig(t, t.TempDir(), nil)
		r.build = BuildFrom("dev", repositoryURL)
		if _, err := r.FetchEvidence(testsupport.Context(t), "v0.4.0", digest); !errors.Is(err, ErrUnavailable) || r.asked() != 0 {
			t.Errorf("FetchEvidence: %v after %d requests, want ErrUnavailable and none", err, r.asked())
		}
	})
}

// unreachable is a release source every call of which fails, and records the call.
func unreachable() *releasetest.Source {
	source := releasetest.NewSource(ErrNoTag)
	source.Before(func(string) error { return errors.New("the registry does not answer") })
	return source
}

func TestVerifyAgain(t *testing.T) {
	dir := t.TempDir()
	first := newEvidenceRig(t, dir, nil)
	e := first.fetch(t)

	// Another server over the same data directory, as after a restart, with the registry and the
	// mirror gone: the root is the one the fetch left in the cache.
	for name, off := range map[string]bool{"the check on": false, "the check off": true} {
		t.Run(name, func(t *testing.T) {
			r := newEvidenceRig(t, dir, nil)
			r.off = off
			r.mirror.SetDown(true)
			r.registry.Fail(http.StatusServiceUnavailable)
			source := unreachable()
			r.source = func(context.Context) Source { return source }
			trust, ok := r.trust.(*tufTrust)
			if !ok {
				t.Fatalf("the trust of a service is a %T", r.trust)
			}
			trust.anchor = first.mirror.Root()
			if err := r.VerifyEvidence(testsupport.Context(t), e); err != nil {
				t.Errorf("VerifyEvidence: %v", err)
			}
			if r.asked() != 0 || len(source.Calls()) != 0 {
				t.Errorf("%d requests and the source calls %v, want none", r.asked(), source.Calls())
			}
		})
	}
}

func TestVerifyAgainWrong(t *testing.T) {
	r := newEvidenceRig(t, t.TempDir(), nil)
	good := r.fetch(t)
	agentDigest, agentBundles := releaseDigest(t, AgentRepository)
	var changed [][]byte
	for _, b := range good.Bundles {
		changed = append(changed, damaged(t, b))
	}
	for name, change := range map[string]func(e *Evidence){
		"another digest":               func(e *Evidence) { e.Digest = agentDigest },
		"another version":              func(e *Evidence) { e.Version = "v0.5.0" },
		"no bundles":                   func(e *Evidence) { e.Bundles = nil },
		"an empty list":                func(e *Evidence) { e.Bundles = [][]byte{} },
		"changed bytes":                func(e *Evidence) { e.Bundles = changed },
		"cut off bytes":                func(e *Evidence) { e.Bundles = [][]byte{e.Bundles[0][:len(e.Bundles[0])/2]} },
		"the bundles of another image": func(e *Evidence) { e.Bundles = agentBundles },
	} {
		t.Run(name, func(t *testing.T) {
			e := good
			change(&e)
			if err := r.VerifyEvidence(testsupport.Context(t), e); !errors.Is(err, ErrUnverified) {
				t.Errorf("VerifyEvidence: %v, want ErrUnverified", err)
			}
		})
	}
	if err := r.VerifyEvidence(testsupport.Context(t), good); err != nil {
		t.Errorf("VerifyEvidence of the unchanged evidence: %v", err)
	}
}

// TestVerifyAgainIgnoresTheStoredVerdict: a row that says verified is what a round found once, and
// no check of the bytes there are now (D-08, 50 D-13).
func TestVerifyAgainIgnoresTheStoredVerdict(t *testing.T) {
	st := newTestStore(t)
	r := newEvidenceRig(t, t.TempDir(), st)
	e := r.fetch(t)
	if err := st.Q.SaveReleaseVersion(testsupport.Context(t), sqlc.SaveReleaseVersionParams{
		Version: e.Version, Status: statusVerified, VerifiedAt: time.Now().UnixNano(),
		ServerDigest: e.Digest, AgentDigest: "sha256:bb", IngressDigest: "sha256:cc", KeepalivedDigest: "sha256:dd",
	}); err != nil {
		t.Fatal(err)
	}
	before := tables(t, st)

	wrong := e
	wrong.Bundles = [][]byte{damaged(t, e.Bundles[0])}
	if err := r.VerifyEvidence(testsupport.Context(t), wrong); !errors.Is(err, ErrUnverified) {
		t.Errorf("VerifyEvidence of a release stored as verified: %v, want ErrUnverified", err)
	}
	if err := r.VerifyEvidence(testsupport.Context(t), e); err != nil {
		t.Errorf("VerifyEvidence: %v", err)
	}
	r.fetch(t)
	if after := tables(t, st); after != before {
		t.Errorf("the database was written:\n%s\nwas\n%s", after, before)
	}
}
