// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/release"
	"github.com/ianglennon/tierplan/internal/release/releasetest"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

const releaseSettingsPath = "/api/settings/releases"

type releaseSettingsResp struct {
	Enabled       bool   `json:"enabled"`
	StoredEnabled bool   `json:"storedEnabled"`
	Locked        bool   `json:"locked"`
	LockVar       string `json:"lockVar"`
	Running       string `json:"running"`
	Offer         *struct {
		Version string `json:"version"`
	} `json:"offer"`
	Blocked *struct {
		Version string `json:"version"`
		Reason  string `json:"reason"`
	} `json:"blocked"`
	LastCheckAt   string `json:"lastCheckAt"`
	LastOkAt      string `json:"lastOkAt"`
	LastErrorCode string `json:"lastErrorCode"`
	Checking      bool   `json:"checking"`
}

func (f *authFixture) getReleaseSettings(t *testing.T, cookie string) (*httptest.ResponseRecorder, releaseSettingsResp) {
	t.Helper()
	rec := f.call(t, authReq{method: http.MethodGet, path: releaseSettingsPath, cookie: cookie})
	var s releaseSettingsResp
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &s); err != nil {
			t.Fatalf("not a release state body: %v: %s", err, rec.Body)
		}
	}
	return rec, s
}

func (f *authFixture) putReleaseSettings(t *testing.T, cookie, csrf, body string) *httptest.ResponseRecorder {
	t.Helper()
	return f.call(t, authReq{method: http.MethodPut, path: releaseSettingsPath, body: body, cookie: cookie, csrf: csrf})
}

func (f *authFixture) checkReleases(t *testing.T, cookie, csrf string) *httptest.ResponseRecorder {
	t.Helper()
	return f.call(t, authReq{method: http.MethodPost, path: releaseSettingsPath + "/check", cookie: cookie, csrf: csrf})
}

// storeFailedCheckWithOffer stores what a round that offered v0.4.0, and would not offer v0.5.0,
// and a later one that failed leave behind.
func (f *authFixture) storeFailedCheckWithOffer(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	if err := f.st.Q.SaveReleaseCheck(ctx, sqlc.SaveReleaseCheckParams{CheckedAt: at.UnixNano(), OfferedVersion: "v0.4.0", BlockedVersion: "v0.5.0", BlockedReason: "unverified"}); err != nil {
		t.Fatal(err)
	}
	if err := f.st.Q.SaveReleaseCheckFailure(ctx, sqlc.SaveReleaseCheckFailureParams{
		CheckedAt: at.Add(time.Hour).UnixNano(), Code: "rate_limited",
	}); err != nil {
		t.Fatal(err)
	}
}

// refusedCheck wants a 409 of the given type.
func refusedCheck(t *testing.T, rec *httptest.ResponseRecorder, problem string) {
	t.Helper()
	if rec.Code != http.StatusConflict || decodeProblem(t, rec).Type != problem {
		t.Fatalf("status %d %s, want 409 %s", rec.Code, rec.Body, problem)
	}
}

// TestReleaseSettings pins what the release routes answer around the switch (D-19, D-20, D-25).
func TestReleaseSettings(t *testing.T) {
	t.Parallel()

	t.Run("on by default, and off leaves every result out", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		f.storeFailedCheckWithOffer(t)

		rec, on := f.getReleaseSettings(t, cookie)
		if rec.Code != http.StatusOK || !on.Enabled || !on.StoredEnabled || on.Locked || on.LockVar != "" {
			t.Fatalf("got %d %+v, want 200, enabled, stored, not locked, no lockVar", rec.Code, on)
		}
		if on.Offer == nil || on.LastCheckAt != "2026-01-01T13:00:00Z" || on.LastOkAt != "2026-01-01T12:00:00Z" || on.LastErrorCode != "rate_limited" {
			t.Fatalf("state while on: %+v, want the stored result, the failed check an hour after the last success", on)
		}
		if on.Blocked == nil || on.Blocked.Version != "v0.5.0" || on.Blocked.Reason != "unverified" {
			t.Fatalf("blocked: %+v, want v0.5.0 unverified", on.Blocked)
		}

		rec = f.putReleaseSettings(t, cookie, csrf, `{"enabled":false}`)
		var off releaseSettingsResp
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &off) != nil {
			t.Fatalf("PUT false: %d %s", rec.Code, rec.Body)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", cc)
		}
		_, read := f.getReleaseSettings(t, cookie)
		for name, s := range map[string]releaseSettingsResp{"PUT": off, "GET": read} {
			if s.Enabled || s.StoredEnabled || s.Offer != nil || s.Blocked != nil || s.LastCheckAt != "" || s.LastOkAt != "" || s.LastErrorCode != "" || s.Running != "v0.3.0" {
				t.Errorf("%s while off: %+v, want the switch off, the running version and no result", name, s)
			}
		}
		refusedCheck(t, f.checkReleases(t, cookie, csrf), "release_check_off")

		if rec := f.putReleaseSettings(t, cookie, csrf, `{}`); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("PUT with no value: %d %s, want 422", rec.Code, rec.Body)
		}
	})

	t.Run("a build that never checks is told apart from off", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		f.releaseVersion = "dev"
		f.h = f.build(t)
		cookie, csrf := f.signIn(t, "admin", false)
		refusedCheck(t, f.checkReleases(t, cookie, csrf), "release_check_unavailable")
		if rec := f.putReleaseSettings(t, cookie, csrf, `{"enabled":false}`); rec.Code != http.StatusOK {
			t.Fatalf("PUT false on a dev build: %d %s", rec.Code, rec.Body)
		}
		refusedCheck(t, f.checkReleases(t, cookie, csrf), "release_check_unavailable")
	})

	t.Run("locked off", func(t *testing.T) {
		t.Parallel()
		off := false
		f := newAuthFixture(t, config.Config{ReleaseCheck: &off})
		cookie, csrf := f.signIn(t, "admin", false)
		f.storeFailedCheckWithOffer(t)
		rec, s := f.getReleaseSettings(t, cookie)
		if rec.Code != http.StatusOK || s.Enabled || !s.StoredEnabled || !s.Locked || s.LockVar != config.EnvReleaseCheck ||
			s.Offer != nil || s.LastCheckAt != "" || s.LastErrorCode != "" {
			t.Fatalf("got %d %+v, want locked, lockVar %s, off, stored on and no result", rec.Code, s, config.EnvReleaseCheck)
		}
		for _, body := range []string{`{"enabled":false}`, `{"enabled":true}`} {
			rec := f.putReleaseSettings(t, cookie, csrf, body)
			refusedCheck(t, rec, "release_check_locked")
			if !strings.Contains(rec.Body.String(), config.EnvReleaseCheck) {
				t.Errorf("the detail does not name %s: %s", config.EnvReleaseCheck, rec.Body)
			}
		}
		refusedCheck(t, f.checkReleases(t, cookie, csrf), "release_check_off")
	})

	t.Run("permissions", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		f.addUser(t, "operator", false)
		f.addEnvRole(t, "operator", "", "operator")
		cookie, csrf := f.signIn(t, "operator", false)
		if rec, _ := f.getReleaseSettings(t, cookie); rec.Code != http.StatusForbidden {
			t.Errorf("GET as an operator: %d, want 403", rec.Code)
		}
		if rec := f.putReleaseSettings(t, cookie, csrf, `{"enabled":false}`); rec.Code != http.StatusForbidden {
			t.Errorf("PUT as an operator: %d, want 403", rec.Code)
		}
		if rec := f.checkReleases(t, cookie, csrf); rec.Code != http.StatusForbidden {
			t.Errorf("check as an operator: %d, want 403", rec.Code)
		}
		if !f.inst.ReleaseCheckEnabled() {
			t.Error("a refused PUT turned the check off")
		}
		if rec, _ := f.getReleaseSettings(t, ""); rec.Code != http.StatusUnauthorized {
			t.Errorf("GET anonymously: %d, want 401", rec.Code)
		}
	})
}

// releaseClock is a clock the test sets. Nothing that waits on it is woken.
type releaseClock struct{ nanos atomic.Int64 }

func (c *releaseClock) Now() time.Time                       { return time.Unix(0, c.nanos.Load()).UTC() }
func (c *releaseClock) After(time.Duration) <-chan time.Time { return nil }
func (c *releaseClock) add(d time.Duration)                  { c.nanos.Add(int64(d)) }

// TestReleaseCheckNowLimit: Check now joins the check that is running, and otherwise one a minute is
// started for the whole install, whoever asks (D-03). Turning the check on starts one.
func TestReleaseCheckNowLimit(t *testing.T) {
	t.Parallel()
	registry, clock, rounds := releasetest.NewRegistry(), &releaseClock{}, make(chan release.Outcome, 8)
	clock.add(time.Duration(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC).UnixNano()))
	f := newAuthFixture(t, config.Config{})
	f.releaseOptions = func(o *release.Options) {
		o.Transport, o.Clock, o.EmbeddedRoot = registry, clock, releasetest.TrustedRoot()
		o.Ended = func(out release.Outcome) { rounds <- out }
	}
	f.h = f.build(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.releases.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		testsupport.Await(t, "Run to return", done)
	})
	f.addUser(t, "second", true)
	cookie, csrf := f.signIn(t, "admin", false)
	other, otherCSRF := f.signIn(t, "second", false)

	accepted := func(rec *httptest.ResponseRecorder, when string) {
		t.Helper()
		var s releaseSettingsResp
		if rec.Code != http.StatusAccepted || json.Unmarshal(rec.Body.Bytes(), &s) != nil || !s.Checking {
			t.Fatalf("%s: %d %s, want 202 and checking", when, rec.Code, rec.Body)
		}
	}
	refused := func(rec *httptest.ResponseRecorder, retryAfter string) {
		t.Helper()
		if rec.Code != http.StatusTooManyRequests || decodeProblem(t, rec).Type != "too_many_requests" ||
			rec.Header().Get("Retry-After") != retryAfter {
			t.Fatalf("%d %s with Retry-After %q, want 429 too_many_requests with %s",
				rec.Code, rec.Body, rec.Header().Get("Retry-After"), retryAfter)
		}
	}

	arrived, unhold := registry.Hold(0)
	defer unhold()
	accepted(f.checkReleases(t, cookie, csrf), "the first Check now")
	testsupport.Await(t, "the held request", arrived)
	accepted(f.checkReleases(t, cookie, csrf), "again while it runs")
	accepted(f.checkReleases(t, other, otherCSRF), "another person while it runs")
	unhold()
	testsupport.Await(t, "the round to end", rounds)
	refused(f.checkReleases(t, cookie, csrf), "60")
	refused(f.checkReleases(t, other, otherCSRF), "60")
	// The seconds are rounded up, so that a caller that waits them out is let through.
	clock.add(59*time.Second + time.Millisecond)
	refused(f.checkReleases(t, cookie, csrf), "1")
	clock.add(time.Second)
	accepted(f.checkReleases(t, other, otherCSRF), "a minute later")
	testsupport.Await(t, "the round to end", rounds)
	if len(rounds) != 0 {
		t.Fatalf("%d more rounds than were started", len(rounds))
	}

	// Turning it on starts a check, under the same limit.
	clock.add(time.Minute)
	if rec := f.putReleaseSettings(t, cookie, csrf, `{"enabled":false}`); rec.Code != http.StatusOK {
		t.Fatalf("PUT false: %d %s", rec.Code, rec.Body)
	}
	rec := f.putReleaseSettings(t, cookie, csrf, `{"enabled":true}`)
	var on releaseSettingsResp
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &on) != nil || !on.Checking {
		t.Fatalf("PUT true: %d %s, want 200 and checking", rec.Code, rec.Body)
	}
	testsupport.Await(t, "the round to end", rounds)
	refused(f.checkReleases(t, cookie, csrf), "60")
	for _, body := range []string{`{"enabled":false}`, `{"enabled":true}`} {
		if rec := f.putReleaseSettings(t, cookie, csrf, body); rec.Code != http.StatusOK {
			t.Fatalf("PUT %s: %d %s", body, rec.Code, rec.Body)
		}
	}
	if _, s := f.getReleaseSettings(t, cookie); s.Checking {
		t.Errorf("turning it off and on within the minute started another check: %+v", s)
	}
}

type releaseNotesResp struct {
	Releases []struct {
		Version   string `json:"version"`
		Body      string `json:"body"`
		Truncated bool   `json:"truncated"`
		Missing   bool   `json:"missing"`
	} `json:"releases"`
	OlderOmitted bool `json:"olderOmitted"`
}

func (f *authFixture) getReleaseNotes(t *testing.T, cookie string) (*httptest.ResponseRecorder, releaseNotesResp) {
	t.Helper()
	rec := f.call(t, authReq{method: http.MethodGet, path: releaseSettingsPath + "/notes", cookie: cookie})
	var n releaseNotesResp
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &n); err != nil {
			t.Fatalf("not a release notes body: %v: %s", err, rec.Body)
		}
	}
	return rec, n
}

// noNotes wants a 200 that lists no release, as an array and not as null.
func (f *authFixture) noNotes(t *testing.T, cookie, when string) {
	t.Helper()
	rec, n := f.getReleaseNotes(t, cookie)
	if rec.Code != http.StatusOK || len(n.Releases) != 0 || n.OlderOmitted || !strings.Contains(rec.Body.String(), `"releases":[]`) {
		t.Errorf("%s: %d %s, want 200 with an empty list", when, rec.Code, rec.Body)
	}
}

// storeReleases stores what a round that offered offer left of the releases versions, none of them
// with notes.
func (f *authFixture) storeReleases(t *testing.T, offer string, versions ...string) {
	t.Helper()
	ctx := context.Background()
	for _, v := range versions {
		if err := f.st.Q.RecordReleaseSeen(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	if err := f.st.Q.SaveReleaseCheck(ctx, sqlc.SaveReleaseCheckParams{CheckedAt: at.UnixNano(), OfferedVersion: offer}); err != nil {
		t.Fatal(err)
	}
}

// storeNotes stores the notes of a version there is a row of.
func (f *authFixture) storeNotes(t *testing.T, version, text string, truncated int64) {
	t.Helper()
	if err := f.st.Q.SaveReleaseNotes(context.Background(), sqlc.SaveReleaseNotesParams{
		Version: version, Notes: text, NotesTruncated: truncated, NotesFetchedAt: 1,
	}); err != nil {
		t.Fatal(err)
	}
}

// TestReleaseNotesRoute: what About shows of the releases between the running version and the offer,
// from the stored rows alone (D-27, D-28). The running version is v0.3.0.
func TestReleaseNotesRoute(t *testing.T) {
	t.Parallel()

	// listed is each release of the answer as version, body, truncated and missing.
	listed := func(n releaseNotesResp) []string {
		var out []string
		for _, r := range n.Releases {
			out = append(out, fmt.Sprintf("%s %q %v %v", r.Version, r.Body, r.Truncated, r.Missing))
		}
		return out
	}

	t.Run("newest first, from the offer down to the running version", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		registry := releasetest.NewRegistry()
		f.releaseOptions = func(o *release.Options) { o.Transport = registry }
		f.h = f.build(t)
		cookie, _ := f.signIn(t, "admin", false)
		f.noNotes(t, cookie, "before any check")

		// v0.11.0 is above the offer, and the two lowest are not above the running version.
		f.storeReleases(t, "v0.10.0", "v0.2.0", "v0.3.0", "v0.3.1", "v0.9.0", "v0.10.0", "v0.11.0")
		f.storeNotes(t, "v0.10.0", "## Ten", 0)
		f.storeNotes(t, "v0.9.0", "long", 1)
		f.storeNotes(t, "v0.11.0", "not offered", 0)
		f.storeNotes(t, "v0.2.0", "installed long ago", 0)

		rec, n := f.getReleaseNotes(t, cookie)
		if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("status %d, Cache-Control %q: %s", rec.Code, rec.Header().Get("Cache-Control"), rec.Body)
		}
		want := []string{`v0.10.0 "## Ten" false false`, `v0.9.0 "long" true false`, `v0.3.1 "" false true`}
		if got := listed(n); !slices.Equal(got, want) || n.OlderOmitted {
			t.Errorf("listed %v, older omitted %v; want %v and false", got, n.OlderOmitted, want)
		}
		// A release with empty notes is not one whose notes are missing.
		f.storeNotes(t, "v0.3.1", "", 0)
		if _, n := f.getReleaseNotes(t, cookie); len(n.Releases) != 3 || n.Releases[2].Missing {
			t.Errorf("empty notes: %v", listed(n))
		}
		if sent := registry.Requests(); len(sent) != 0 {
			t.Errorf("reading the notes made %d requests", len(sent))
		}
	})

	t.Run("ten at most", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, _ := f.signIn(t, "admin", false)
		var versions []string
		for minor := 4; minor <= 13; minor++ {
			versions = append(versions, fmt.Sprintf("v0.%d.0", minor))
		}
		f.storeReleases(t, "v0.13.0", versions...)
		if _, n := f.getReleaseNotes(t, cookie); len(n.Releases) != 10 || n.OlderOmitted {
			t.Errorf("10 releases: %d listed, older omitted %v", len(n.Releases), n.OlderOmitted)
		}
		f.storeReleases(t, "v0.14.0", "v0.14.0")
		_, n := f.getReleaseNotes(t, cookie)
		if len(n.Releases) != 10 || !n.OlderOmitted || n.Releases[0].Version != "v0.14.0" || n.Releases[9].Version != "v0.5.0" {
			t.Errorf("11 releases: %v, older omitted %v; want v0.14.0 down to v0.5.0 and true", listed(n), n.OlderOmitted)
		}
	})

	for _, tc := range []struct {
		name  string
		setup func(*authFixture)
		cfg   config.Config
	}{
		{"locked off", func(*authFixture) {}, config.Config{ReleaseCheck: new(bool)}},
		{"a development build", func(f *authFixture) { f.releaseVersion = "dev" }, config.Config{}},
		{"a build of another source", func(f *authFixture) {
			f.releaseOptions = func(o *release.Options) { o.SourceURL = "https://github.com/someone/tierplan" }
		}, config.Config{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newAuthFixture(t, tc.cfg)
			tc.setup(f)
			f.h = f.build(t)
			cookie, _ := f.signIn(t, "admin", false)
			f.storeReleases(t, "v0.4.0", "v0.4.0")
			f.storeNotes(t, "v0.4.0", "not to be shown", 0)
			f.noNotes(t, cookie, tc.name)
		})
	}

	t.Run("turned off", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		f.storeReleases(t, "v0.4.0", "v0.4.0")
		f.storeNotes(t, "v0.4.0", "shown while on", 0)
		if _, n := f.getReleaseNotes(t, cookie); len(n.Releases) != 1 {
			t.Fatalf("while on: %v", listed(n))
		}
		if rec := f.putReleaseSettings(t, cookie, csrf, `{"enabled":false}`); rec.Code != http.StatusOK {
			t.Fatalf("PUT false: %d %s", rec.Code, rec.Body)
		}
		f.noNotes(t, cookie, "while off")
	})

	t.Run("permissions", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		f.addUser(t, "operator", false)
		f.addEnvRole(t, "operator", "", "operator")
		cookie, _ := f.signIn(t, "operator", false)
		if rec, _ := f.getReleaseNotes(t, cookie); rec.Code != http.StatusForbidden {
			t.Errorf("as an operator: %d, want 403", rec.Code)
		}
		if rec, _ := f.getReleaseNotes(t, ""); rec.Code != http.StatusUnauthorized {
			t.Errorf("anonymously: %d, want 401", rec.Code)
		}
	})
}
