// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/release"
	"github.com/ianglennon/tierplan/internal/release/releasetest"
	"github.com/ianglennon/tierplan/internal/server"
	"github.com/ianglennon/tierplan/internal/server/servertest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

const (
	releasesPath     = "/api/settings/releases"
	releaseCheckPath = "/api/settings/releases/check"
)

// releaseRig is a server with an admin signed in whose release check reads the offline registry and
// judges signatures against the frozen trusted root.
type releaseRig struct {
	*servertest.Server
	registry *releasetest.Registry
	rounds   chan release.Outcome
}

func newReleaseRig(t *testing.T, version string) *releaseRig {
	t.Helper()
	r := &releaseRig{registry: releasetest.NewRegistry(), rounds: make(chan release.Outcome, 8)}
	r.Server = servertest.Start(t, servertest.Options{Host: "127.0.0.1", Version: version, Release: &server.ReleaseCheckOptions{
		Transport:    r.registry,
		EmbeddedRoot: releasetest.TrustedRoot(),
		Ended:        func(o release.Outcome) { r.rounds <- o },
	}})
	return r
}

// releaseState is the body of the state route.
type releaseState struct {
	Running           string `json:"running"`
	UnavailableReason string `json:"unavailableReason"`
	Offer             *struct {
		Version string `json:"version"`
	} `json:"offer"`
	LastCheckAt   string `json:"lastCheckAt"`
	LastOkAt      string `json:"lastOkAt"`
	LastErrorCode string `json:"lastErrorCode"`
	Checking      bool   `json:"checking"`
}

func (r *releaseRig) state(t *testing.T) releaseState {
	t.Helper()
	code, body := r.Do(http.MethodGet, releasesPath, nil)
	var s releaseState
	if code != http.StatusOK || json.Unmarshal(body, &s) != nil {
		t.Fatalf("GET %s: %d %s", releasesPath, code, body)
	}
	return s
}

// check asks for a check and waits for its round to end.
func (r *releaseRig) check(t *testing.T) release.Outcome {
	t.Helper()
	if code, body := r.Do(http.MethodPost, releaseCheckPath, nil); code != http.StatusAccepted {
		t.Fatalf("POST %s: %d %s", releaseCheckPath, code, body)
	}
	return testsupport.Await(t, "the release check to end", r.rounds)
}

// TestReleaseCheckEndToEnd walks the whole path of a check once: a v0.3.0 server is asked for one,
// reads the registry, verifies the four images of v0.4.0 and then says that v0.4.0 is available.
func TestReleaseCheckEndToEnd(t *testing.T) {
	r := newReleaseRig(t, "v0.3.0")

	before := r.state(t)
	if before.Running != "v0.3.0" || before.UnavailableReason != "" || before.Offer != nil ||
		before.LastCheckAt != "" || before.LastOkAt != "" || before.LastErrorCode != "" || before.Checking {
		t.Fatalf("state before any check: %+v", before)
	}
	if sent := r.registry.Requests(); len(sent) != 0 {
		t.Fatalf("%d requests were made before anyone asked for a check", len(sent))
	}

	if out := r.check(t); out.Err != nil || out.Cancelled || out.Offer != "v0.4.0" {
		t.Fatalf("round: %+v", out)
	}
	after := r.state(t)
	if after.Offer == nil || after.Offer.Version != "v0.4.0" {
		t.Fatalf("no offer of v0.4.0 after the check: %+v", after)
	}
	if after.LastCheckAt == "" || after.LastOkAt != after.LastCheckAt || after.LastErrorCode != "" || after.Checking {
		t.Fatalf("state after a successful check: %+v", after)
	}

	var repositories []string
	for _, image := range release.Images {
		repositories = append(repositories, strings.TrimPrefix(image.Repository, "ghcr.io/"))
	}
	var paths []string
	for _, req := range r.registry.Requests() {
		if ua := req.Header.Get("User-Agent"); ua != "tierplan/v0.3.0" {
			t.Errorf("%s %s%s: User-Agent %q", req.Method, req.Host, req.Path, ua)
		}
		if ref := req.Header.Get("Referer"); ref != "" {
			t.Errorf("%s %s%s: Referer %q", req.Method, req.Host, req.Path, ref)
		}
		switch {
		case req.Host == "pkg-containers.githubusercontent.com":
		case req.Host == "ghcr.io" && req.Path == "/token":
		case req.Host == "ghcr.io" && slices.ContainsFunc(repositories, func(name string) bool {
			return strings.HasPrefix(req.Path, "/v2/"+name+"/")
		}):
			paths = append(paths, req.Path)
		default:
			t.Errorf("a request outside the four repositories: %s %s%s", req.Method, req.Host, req.Path)
		}
	}
	// The referrers of each verified index were read, under its fallback tag.
	refs := releasetest.Refs()
	for _, image := range release.Images {
		index := refs[image.Repository]["0.4.0"]
		want := "/v2/" + strings.TrimPrefix(image.Repository, "ghcr.io/") + "/manifests/" + strings.Replace(index, ":", "-", 1)
		if !slices.Contains(paths, want) {
			t.Errorf("the bundles of %s were not asked for: no request for %s", image.Component, want)
		}
	}
}
