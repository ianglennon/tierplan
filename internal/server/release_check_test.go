// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/buildinfo"
	"github.com/ianglennon/tierplan/internal/rbac"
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

// newReleaseRig starts the server as version. seams adds to what the check is given.
func newReleaseRig(t *testing.T, version string, seams ...func(*server.ReleaseCheckOptions)) *releaseRig {
	t.Helper()
	r := &releaseRig{registry: releasetest.NewRegistry(), rounds: make(chan release.Outcome, 8)}
	o := server.ReleaseCheckOptions{
		Transport:    r.registry,
		EmbeddedRoot: releasetest.TrustedRoot(),
		Ended:        func(out release.Outcome) { r.rounds <- out },
	}
	for _, seam := range seams {
		seam(&o)
	}
	r.Server = servertest.Start(t, servertest.Options{Host: "127.0.0.1", Version: version, Release: &o})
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

// refusedUnavailable wants 409 release_check_unavailable.
func refusedUnavailable(t *testing.T, code int, body []byte) {
	t.Helper()
	if code != http.StatusConflict || problemTypeOf(body) != "release_check_unavailable" {
		t.Fatalf("status %d %s, want 409 release_check_unavailable", code, body)
	}
}

// TestReleaseCheckOnOtherBuilds: a build that is no release of this source contacts nothing and
// says which of the two it is (D-01).
func TestReleaseCheckOnOtherBuilds(t *testing.T) {
	for _, tc := range []struct {
		name, version, source, reason string
	}{
		{"a development build", "dev", "", "not_release"},
		// What an edge build reports. It sorts below v0.4.0, so without the rule it would be
		// offered v0.4.0.
		{"an edge build", "v0.4.0-snapshot-ef9ac287", "", "not_release"},
		{"a build of another source", "v0.3.0", "https://github.com/someone/tierplan", "other_source"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.source != "" {
				// Registered before the server's own cleanup, so it runs after the server has stopped.
				upstream := buildinfo.SourceURL
				buildinfo.SourceURL = tc.source
				t.Cleanup(func() { buildinfo.SourceURL = upstream })
			}
			r := newReleaseRig(t, tc.version)
			if s := r.state(t); s.UnavailableReason != tc.reason || s.Offer != nil || s.Checking {
				t.Fatalf("state: %+v, want unavailableReason %s", s, tc.reason)
			}
			code, body := r.Do(http.MethodPost, releaseCheckPath, nil)
			refusedUnavailable(t, code, body)
			if sent := r.registry.Requests(); len(sent) != 0 {
				t.Fatalf("%d requests were made, the first to %s%s", len(sent), sent[0].Host, sent[0].Path)
			}
		})
	}
}

// TestReleaseCheckNeedsAllFourImages: with any one of the four images not published, or not signed,
// nothing is offered (D-11, D-12).
func TestReleaseCheckNeedsAllFourImages(t *testing.T) {
	for _, image := range release.Images {
		// An image with no referrers under its fallback tag is an unsigned one.
		referrers := strings.Replace(releasetest.Refs()[image.Repository]["0.4.0"], ":", "-", 1)
		for name, tag := range map[string]string{"missing": "0.4.0", "unsigned": referrers} {
			t.Run(image.Component+" "+name, func(t *testing.T) {
				r := newReleaseRig(t, "v0.3.0")
				r.registry.Omit(image.Repository, tag)
				if out := r.check(t); out.Offer != "" || out.Err != nil || out.Cancelled {
					t.Fatalf("round: %+v, want no offer and no error", out)
				}
				if s := r.state(t); s.Offer != nil || s.LastErrorCode != "" || s.LastOkAt == "" {
					t.Fatalf("state: %+v, want a successful check with no offer", s)
				}
			})
		}
	}
}

// caller is who a request is made as: a session, or an API token.
type caller struct {
	cookie *http.Cookie
	csrf   string
	token  string
}

func (r *releaseRig) as(t *testing.T, c caller, method, path, body string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(testsupport.Context(t), method, r.URL+path, bytes.NewBufferString(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.cookie != nil {
		req.AddCookie(c.cookie)
		req.Header.Set("X-CSRF-Token", c.csrf)
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	res, err := r.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	out, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, out
}

// TestReleaseCheckPermissions: reading needs settings.read and Check now needs settings.write, which
// only an instance admin holds, and no API token reaches either (D-25).
func TestReleaseCheckPermissions(t *testing.T) {
	r := newReleaseRig(t, "v0.3.0")
	ids := servertest.SeedArchetypes(t, r.Core().Store(), envA, envB)
	session := func(a servertest.Archetype) caller {
		cookie, csrf := servertest.SessionFor(t, r.Core(), ids[a])
		return caller{cookie: cookie, csrf: csrf}
	}

	want := map[string]rbac.Perm{
		"GET " + releasesPath:      rbac.PermSettingsRead,
		"POST " + releaseCheckPath: rbac.PermSettingsWrite,
	}
	for _, rec := range server.NewRouter(server.RouterDeps{}).Routes() {
		if perm, ok := want[rec.Method+" "+rec.Path]; ok {
			if rec.Req.Perm != perm || rec.Req.Scope != rbac.ScopeGlobal {
				t.Errorf("%s %s needs %+v, want %s", rec.Method, rec.Path, rec.Req, perm)
			}
			delete(want, rec.Method+" "+rec.Path)
		}
	}
	if len(want) != 0 {
		t.Fatalf("not registered: %v", want)
	}

	for _, a := range []servertest.Archetype{
		servertest.ArchetypeEnvAdminA, servertest.ArchetypeOperatorA, servertest.ArchetypeViewerAll, servertest.ArchetypeNoGrant,
	} {
		c := session(a)
		for _, route := range [][2]string{{http.MethodGet, releasesPath}, {http.MethodPost, releaseCheckPath}} {
			if code, body := r.as(t, c, route[0], route[1], ""); code != http.StatusForbidden {
				t.Errorf("%s: %s %s: %d %s, want 403", a, route[0], route[1], code, body)
			}
		}
	}

	code, body := r.Do(http.MethodPost, "/api/me/tokens", map[string]any{"name": "release", "mode": "read", "envScope": "all"})
	var created struct {
		Secret string `json:"secret"`
	}
	if code != http.StatusCreated || json.Unmarshal(body, &created) != nil || created.Secret == "" {
		t.Fatalf("create a token: status %d", code) // the body holds the secret
	}
	for _, route := range [][2]string{{http.MethodGet, releasesPath}, {http.MethodPost, releaseCheckPath}} {
		code, body := r.as(t, caller{token: created.Secret}, route[0], route[1], "")
		if code != http.StatusForbidden || problemTypeOf(body) != rbac.TokenNotPermitted {
			t.Errorf("an API token: %s %s: %d %s, want 403 %s", route[0], route[1], code, body, rbac.TokenNotPermitted)
		}
	}
	if sent := r.registry.Requests(); len(sent) != 0 {
		t.Fatalf("a refused caller made the server send %d requests", len(sent))
	}

	admin := session(servertest.ArchetypeInstanceAdmin)
	if code, body := r.as(t, admin, http.MethodGet, releasesPath, ""); code != http.StatusOK {
		t.Fatalf("the instance admin reads the state: %d %s", code, body)
	}
	if code, body := r.as(t, admin, http.MethodPost, releaseCheckPath, ""); code != http.StatusAccepted {
		t.Fatalf("the instance admin checks: %d %s", code, body)
	}
	testsupport.Await(t, "the release check to end", r.rounds)
}

// roundsSent is how many rounds have read the tags at the registry: each does so once, signed in.
func (r *releaseRig) roundsSent() int {
	n := 0
	for _, req := range r.registry.Requests() {
		if strings.HasSuffix(req.Path, "/tags/list") && req.Header.Get("Authorization") != "" {
			n++
		}
	}
	return n
}

// TestReleaseCheckJoinsARunningRound: Check now during a round starts no other.
func TestReleaseCheckJoinsARunningRound(t *testing.T) {
	r := newReleaseRig(t, "v0.3.0")
	arrived, release := r.registry.Hold(0)
	defer release()
	for range 2 {
		if code, body := r.Do(http.MethodPost, releaseCheckPath, nil); code != http.StatusAccepted {
			t.Fatalf("POST %s: %d %s", releaseCheckPath, code, body)
		}
		testsupport.Await(t, "a request of the round", arrived)
		if s := r.state(t); !s.Checking {
			t.Fatalf("state during a round: %+v", s)
		}
	}
	release()
	testsupport.Await(t, "the release check to end", r.rounds)

	// Rounds are made one after another, so when a second one has ended, a round that the second
	// Check now had asked for would have run before it.
	r.check(t)
	if n := r.roundsSent(); n != 2 || len(r.rounds) != 0 {
		t.Fatalf("%d rounds reached the registry and %d are unread, want the first and the one asked for after it", n, len(r.rounds))
	}
}

// setClock is a clock the test sets. Nothing waits on it.
type setClock struct{ now atomic.Pointer[time.Time] }

func (c *setClock) set(t time.Time)                      { c.now.Store(&t) }
func (c *setClock) Now() time.Time                       { return *c.now.Load() }
func (c *setClock) After(time.Duration) <-chan time.Time { return nil }

// TestReleaseCheckTurnedOff: a round that is under way when the check is turned off sends nothing
// more and is not a failed check: what the last one found stays as it was (D-20).
func TestReleaseCheckTurnedOff(t *testing.T) {
	const (
		stays  = iota // the check is turned off and stays off
		blinks        // it is off for one request and on again
	)
	for _, tc := range []struct {
		name string
		kind int
		// last holds the last request of the round in place of the first: nothing is left to refuse.
		last bool
	}{
		{"at its first request", stays, false},
		{"at its last request", stays, true},
		{"for a moment", blinks, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var off, blink atomic.Bool
			clock := &setClock{}
			start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
			clock.set(start)
			r := newReleaseRig(t, "v0.3.0", func(o *server.ReleaseCheckOptions) {
				o.Clock = clock
				o.Enabled = func() bool { return !off.Load() && !blink.CompareAndSwap(true, false) }
			})
			r.check(t)
			before := r.state(t)
			if before.Offer == nil || before.LastCheckAt == "" {
				t.Fatalf("the first check found nothing: %+v", before)
			}
			round := len(r.registry.Requests())
			clock.set(start.Add(time.Hour))

			skip := 0
			if tc.last {
				skip = round - 1
			}
			arrived, release := r.registry.Hold(skip)
			defer release()
			if code, body := r.Do(http.MethodPost, releaseCheckPath, nil); code != http.StatusAccepted {
				t.Fatalf("POST %s: %d %s", releaseCheckPath, code, body)
			}
			testsupport.Await(t, "the held request", arrived)
			held := len(r.registry.Requests())
			if tc.kind == blinks {
				blink.Store(true)
			} else {
				off.Store(true)
			}
			release()
			out := testsupport.Await(t, "the release check to end", r.rounds)
			if !out.Cancelled || out.Code != "" {
				t.Fatalf("round: %+v, want it cancelled", out)
			}
			if sent := len(r.registry.Requests()); tc.kind == stays && sent != held {
				t.Errorf("%d requests were sent after the check was turned off", sent-held)
			}
			off.Store(false)
			after := r.state(t)
			if after.Offer == nil || after.Offer.Version != before.Offer.Version || after.LastCheckAt != before.LastCheckAt ||
				after.LastOkAt != before.LastOkAt || after.LastErrorCode != before.LastErrorCode || after.Checking {
				t.Fatalf("state after the cancelled round: %+v, want it as before: %+v", after, before)
			}
		})
	}
}

// TestServertestReachesNoReleaseHost: a server of servertest that was given nothing for its release
// check cannot reach a release host, whatever version it reports (D-04).
func TestServertestReachesNoReleaseHost(t *testing.T) {
	s := servertest.Start(t, servertest.Options{Host: "127.0.0.1", Version: "v0.3.0"})
	if code, body := s.Do(http.MethodPost, releaseCheckPath, nil); code != http.StatusAccepted {
		t.Fatalf("POST %s: %d %s", releaseCheckPath, code, body)
	}
	out := testsupport.Await(t, "the release check to end", s.ReleaseRounds())
	if out.Err == nil || out.Offer != "" {
		t.Fatalf("round: %+v, want an error", out)
	}
	for _, want := range []string{"a test reaches no release host", "ghcr.io"} {
		if !strings.Contains(out.Err.Error(), want) {
			t.Errorf("the error does not say %q: %v", want, out.Err)
		}
	}
}
