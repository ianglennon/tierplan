// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

//go:build selfupdatetest

package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/ianglennon/tierplan/internal/release"
	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// refusingTransport stands for the network: every request is noted and fails, so that nothing leaves the test.
type refusingTransport struct {
	mu    sync.Mutex
	hosts []string
}

func (r *refusingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hosts = append(r.hosts, req.URL.Host)
	return nil, errors.New("no network in this test")
}

func (r *refusingTransport) asked(host string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, h := range r.hosts {
		if h == host {
			return true
		}
	}
	return false
}

// testDigest is a digest of 64 times c.
func testDigest(c string) string { return "sha256:" + strings.Repeat(c, 64) }

// writeReleases writes a release file with the digests of versions: by tag, one letter for each of the four images.
func writeReleases(t *testing.T, path string, versions map[string]string) {
	t.Helper()
	list := map[string]map[string]string{}
	for tag, letters := range versions {
		for i, image := range release.Images {
			if list[image.Repository] == nil {
				list[image.Repository] = map[string]string{}
			}
			list[image.Repository][tag] = testDigest(letters[i : i+1])
		}
	}
	raw, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// checkedService is a v0.5.0 release build whose release file is path, and a check of it that waits for the round.
func checkedService(t *testing.T, path string) (*release.Service, *refusingTransport, func() release.Outcome) {
	t.Helper()
	network := &refusingTransport{}
	ended := make(chan release.Outcome, 1)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := release.New(release.Options{
		Store: storetest.New(t), DataDir: t.TempDir(), Version: "v0.5.0", SourceURL: "https://github.com/ianglennon/tierplan",
		Transport: network, Log: log, Ended: func(o release.Outcome) { ended <- o },
	})
	useTestReleases(s, path, log)
	ctx, cancel := context.WithCancel(testsupport.Context(t))
	ran := make(chan struct{})
	go func() {
		defer close(ran)
		s.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-ran
	})
	return s, network, func() release.Outcome {
		t.Helper()
		if result, _, err := s.CheckNow(ctx); err != nil || result != release.CheckStarted {
			t.Fatalf("CheckNow = %v, %v, want a check that starts", result, err)
		}
		select {
		case o := <-ended:
			return o
		case <-ctx.Done():
			t.Fatal("the round did not end")
			return release.Outcome{}
		}
	}
}

func TestTaggedReleases(t *testing.T) {
	t.Run("the newest release of the file is offered and only its digests are signed", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "releases.json")
		writeReleases(t, path, map[string]string{"0.5.0": "1234", "0.5.1": "abcd"})
		s, network, check := checkedService(t, path)
		ctx := testsupport.Context(t)

		if o := check(); o.Offer != "v0.5.1" || o.Code != "" {
			t.Fatalf("the round came to %+v, want an offer of v0.5.1", o)
		}
		target, err := s.Target(ctx)
		if err != nil || !target.Verified || target.Digest != testDigest("a") {
			t.Fatalf("Target = %+v, %v, want v0.5.1 verified with the digest of the file", target, err)
		}
		e, err := s.FetchEvidence(ctx, "v0.5.1", testDigest("a"))
		if err != nil {
			t.Fatalf("FetchEvidence of a listed digest: %v", err)
		}
		if err := s.VerifyEvidence(ctx, e); err != nil {
			t.Errorf("VerifyEvidence of what was fetched: %v", err)
		}
		for name, digest := range map[string]string{"a digest that is not listed": testDigest("f"), "the digest of another version": testDigest("1")} {
			if _, err := s.FetchEvidence(ctx, "v0.5.1", digest); !errors.Is(err, release.ErrUnverified) {
				t.Errorf("FetchEvidence of %s = %v, want ErrUnverified", name, err)
			}
			kept := release.Evidence{Version: "v0.5.1", Digest: digest, Bundles: e.Bundles}
			if err := s.VerifyEvidence(ctx, kept); !errors.Is(err, release.ErrUnverified) {
				t.Errorf("VerifyEvidence of %s = %v, want ErrUnverified", name, err)
			}
		}
		if network.asked("ghcr.io") {
			t.Error("the registry was asked, although the file names the releases")
		}

		// The file is read at each use, so that a test can offer one more release to a server that runs.
		writeReleases(t, path, map[string]string{"0.5.0": "1234", "0.5.1": "abcd", "0.5.2": "5678"})
		if _, err := s.FetchEvidence(ctx, "v0.5.2", testDigest("5")); err != nil {
			t.Errorf("FetchEvidence of a release that was added to the file: %v", err)
		}
	})

	t.Run("without the file the build is like any other", func(t *testing.T) {
		_, network, check := checkedService(t, filepath.Join(t.TempDir(), "releases.json"))
		if o := check(); o.Offer != "" || o.Code == "" {
			t.Errorf("the round came to %+v, want one that failed for want of a network", o)
		}
		if !network.asked("ghcr.io") {
			t.Errorf("the registry was not asked: %v", network.hosts)
		}
	})
}
