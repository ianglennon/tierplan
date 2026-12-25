// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/instance"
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
	Skip *struct {
		Version  string `json:"version"`
		UserName string `json:"userName"`
		At       string `json:"at"`
	} `json:"skip"`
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

	// The row is off and the server has not read it yet: what is asked is judged by the row.
	for _, asked := range []bool{true, false} {
		t.Run(fmt.Sprintf("the row was turned off behind the server, and %v is asked for", asked), func(t *testing.T) {
			t.Parallel()
			f := newAuthFixture(t, config.Config{})
			cookie, csrf := f.signIn(t, "admin", false)
			if err := f.st.Q.UpsertSetting(context.Background(), sqlc.UpsertSettingParams{Key: instance.SettingReleaseCheckEnabled, Value: "off"}); err != nil {
				t.Fatal(err)
			}
			if !f.inst.ReleaseCheckEnabled() {
				t.Fatal("the server knows of the row already")
			}
			rec := f.putReleaseSettings(t, cookie, csrf, fmt.Sprintf(`{"enabled":%v}`, asked))
			var s releaseSettingsResp
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &s) != nil || s.Enabled != asked || s.StoredEnabled != asked {
				t.Fatalf("PUT %v: %d %s, want it in force", asked, rec.Code, rec.Body)
			}
			if _, err := f.inst.Reload(context.Background(), f.st); err != nil {
				t.Fatal(err)
			}
			if f.inst.ReleaseCheckEnabled() != asked {
				t.Errorf("after the next poll the check is on: %v, want %v", f.inst.ReleaseCheckEnabled(), asked)
			}
			var want []map[string]string
			if asked {
				want = []map[string]string{{"release_check_from": "off", "release_check_to": "on"}}
			}
			if got := f.auditDetails(t, "settings.updated"); !slices.EqualFunc(got, want, maps.Equal) {
				t.Errorf("audit details %v, want %v", got, want)
			}
		})
	}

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

// releaseClock is a clock the test sets. Nothing that waits on it is woken. onNow is called once, when
// the time is asked for next.
type releaseClock struct {
	nanos atomic.Int64
	onNow atomic.Pointer[func()]
}

func (c *releaseClock) Now() time.Time {
	if hook := c.onNow.Swap(nil); hook != nil {
		(*hook)()
	}
	return time.Unix(0, c.nanos.Load()).UTC()
}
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

const releaseSkipPath = releaseSettingsPath + "/skip"

func (f *authFixture) skipRelease(t *testing.T, cookie, csrf, version string) *httptest.ResponseRecorder {
	t.Helper()
	return f.call(t, authReq{method: http.MethodPut, path: releaseSkipPath, body: `{"version":"` + version + `"}`, cookie: cookie, csrf: csrf})
}

func (f *authFixture) unskipRelease(t *testing.T, cookie, csrf, version string) *httptest.ResponseRecorder {
	t.Helper()
	return f.call(t, authReq{method: http.MethodDelete, path: releaseSkipPath + "?version=" + version, cookie: cookie, csrf: csrf})
}

// storedSkip is the settings row of the skipped release, "" when there is none.
func (f *authFixture) storedSkip(t *testing.T) string {
	t.Helper()
	value, err := f.st.Q.GetSetting(context.Background(), "release_skip")
	if errors.Is(err, sql.ErrNoRows) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return value
}

// skipAudits is each entry of action as actor, target and the version of its details.
func (f *authFixture) skipAudits(t *testing.T, action string) []string {
	t.Helper()
	var out []string
	for _, e := range f.audits(t, action) {
		var raw string
		if err := f.st.Read.QueryRow(`SELECT details FROM audit_log WHERE action = ? AND actor_id = ?`, action, e.ActorID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%s %s %s %s", e.ActorID, e.TargetID, e.Result, raw))
	}
	return out
}

// TestReleaseSkipRoutes: one admin passes over the offered version for the whole install and any
// admin takes that back, both audited (D-29, D-30). The running version is v0.3.0.
func TestReleaseSkipRoutes(t *testing.T) {
	t.Parallel()

	// offering is a fixture whose check offered v0.4.0, on a clock at noon of 2026-01-01.
	offering := func(t *testing.T) (*authFixture, *releaseClock) {
		t.Helper()
		f, clock := newAuthFixture(t, config.Config{}), &releaseClock{}
		clock.add(time.Duration(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC).UnixNano()))
		f.releaseOptions = func(o *release.Options) { o.Clock = clock }
		f.h = f.build(t)
		f.storeReleases(t, "v0.4.0", "v0.4.0")
		return f, clock
	}
	answered := func(t *testing.T, rec *httptest.ResponseRecorder, when string) releaseSettingsResp {
		t.Helper()
		var s releaseSettingsResp
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &s) != nil {
			t.Fatalf("%s: %d %s, want 200 and the state", when, rec.Code, rec.Body)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("%s: Cache-Control = %q, want no-store", when, cc)
		}
		return s
	}
	refused := func(t *testing.T, rec *httptest.ResponseRecorder, status int, problem, when string) {
		t.Helper()
		if rec.Code != status || (problem != "" && decodeProblem(t, rec).Type != problem) {
			t.Errorf("%s: %d %s, want %d %s", when, rec.Code, rec.Body, status, problem)
		}
	}

	t.Run("skip and undo, kept with who and when and audited once each", func(t *testing.T) {
		t.Parallel()
		f, clock := offering(t)
		f.addUser(t, "second", true)
		cookie, csrf := f.signIn(t, "admin", false)
		other, otherCSRF := f.signIn(t, "second", false)

		if _, s := f.getReleaseSettings(t, cookie); s.Skip != nil || s.Offer == nil {
			t.Fatalf("before any skip: %+v", s)
		}
		s := answered(t, f.skipRelease(t, cookie, csrf, "v0.4.0"), "the skip")
		if s.Skip == nil || s.Skip.Version != "v0.4.0" || s.Skip.UserName != "admin" || s.Skip.At != "2026-01-01T12:00:00Z" {
			t.Fatalf("skip in the state: %+v, want v0.4.0 by admin at noon", s.Skip)
		}
		if s.Offer == nil || s.Offer.Version != "v0.4.0" {
			t.Errorf("offer in the state: %+v, want the skipped version still named as the latest", s.Offer)
		}
		var row map[string]string
		if err := json.Unmarshal([]byte(f.storedSkip(t)), &row); err != nil {
			t.Fatalf("the setting row: %v", err)
		}
		want := map[string]string{"version": "v0.4.0", "userId": "id-admin", "userName": "admin", "at": "2026-01-01T12:00:00Z"}
		if !maps.Equal(row, want) {
			t.Errorf("the setting row holds %v, want %v", row, want)
		}
		entry := `id-admin settings success {"version":"v0.4.0"}`
		if got := f.skipAudits(t, "release.version_skipped"); !slices.Equal(got, []string{entry}) {
			t.Errorf("audit after the skip: %v, want %q", got, entry)
		}

		clock.add(time.Hour)
		s = answered(t, f.skipRelease(t, other, otherCSRF, "v0.4.0"), "the same again")
		if s.Skip == nil || s.Skip.UserName != "admin" || s.Skip.At != "2026-01-01T12:00:00Z" {
			t.Errorf("after a second skip: %+v, want the first person and time", s.Skip)
		}
		if got := f.audits(t, "release.version_skipped"); len(got) != 1 {
			t.Errorf("%d skip entries after a second skip, want 1", len(got))
		}

		s = answered(t, f.unskipRelease(t, other, otherCSRF, "v0.4.0"), "the undo")
		if s.Skip != nil || s.Offer == nil {
			t.Errorf("after the undo: %+v, want the offer and no skip", s)
		}
		if got := f.storedSkip(t); got != "" {
			t.Errorf("the setting row is left after the undo: %s", got)
		}
		entry = `id-second settings success {"version":"v0.4.0"}`
		if got := f.skipAudits(t, "release.version_unskipped"); !slices.Equal(got, []string{entry}) {
			t.Errorf("audit after the undo: %v, want %q", got, entry)
		}
		answered(t, f.unskipRelease(t, cookie, csrf, "v0.4.0"), "an undo with nothing skipped")
		if got := f.audits(t, "release.version_unskipped"); len(got) != 1 {
			t.Errorf("%d undo entries after an undo of nothing, want 1", len(got))
		}
	})

	t.Run("only the offered version", func(t *testing.T) {
		t.Parallel()
		f, _ := offering(t)
		cookie, csrf := f.signIn(t, "admin", false)
		for _, version := range []string{"v0.3.9", "v0.4.1", "v0.3.0"} {
			refused(t, f.skipRelease(t, cookie, csrf, version), http.StatusConflict, "release_not_offered", version)
		}
		// The page showed v0.4.0, and a check has found v0.4.1 since.
		f.storeReleases(t, "v0.4.1", "v0.4.1")
		refused(t, f.skipRelease(t, cookie, csrf, "v0.4.0"), http.StatusConflict, "release_not_offered", "a version offered a moment ago")
		for _, body := range []string{`{"version":"0.4.1"}`, `{"version":"v0.4"}`, `{"version":"v0.4.1-rc.1"}`, `{"version":""}`, `{}`} {
			rec := f.call(t, authReq{method: http.MethodPut, path: releaseSkipPath, body: body, cookie: cookie, csrf: csrf})
			refused(t, rec, http.StatusUnprocessableEntity, "", body)
		}
		if got := f.storedSkip(t); got != "" {
			t.Errorf("a refused skip stored %s", got)
		}
		if got := f.audits(t, "release.version_skipped"); len(got) != 0 {
			t.Errorf("a refused skip wrote %d audit entries", len(got))
		}
	})

	t.Run("an undo of only the skipped version", func(t *testing.T) {
		t.Parallel()
		f, _ := offering(t)
		f.addUser(t, "second", true)
		cookie, csrf := f.signIn(t, "admin", false)
		other, otherCSRF := f.signIn(t, "second", false)
		answered(t, f.skipRelease(t, cookie, csrf, "v0.4.0"), "the skip")
		// The page of the first admin shows v0.4.0 as skipped. A check has found v0.4.1 since, and the
		// second admin skipped that.
		f.storeReleases(t, "v0.4.1", "v0.4.1")
		answered(t, f.skipRelease(t, other, otherCSRF, "v0.4.1"), "the skip of the higher version")
		held := f.storedSkip(t)
		refused(t, f.unskipRelease(t, cookie, csrf, "v0.4.0"), http.StatusConflict, "release_not_skipped", "an undo of what is not skipped any more")
		for _, query := range []string{"", "?version=", "?version=0.4.1", "?version=v0.4", "?version=v0.4.1-rc.1"} {
			rec := f.call(t, authReq{method: http.MethodDelete, path: releaseSkipPath + query, cookie: cookie, csrf: csrf})
			refused(t, rec, http.StatusUnprocessableEntity, "", "an undo with the query "+query)
		}
		if got := f.storedSkip(t); got != held {
			t.Errorf("after the refused undos the row is %q, want %q", got, held)
		}
		if got := f.audits(t, "release.version_unskipped"); len(got) != 0 {
			t.Errorf("the refused undos wrote %d audit entries", len(got))
		}
		if s := answered(t, f.unskipRelease(t, cookie, csrf, "v0.4.1"), "the undo of the skipped version"); s.Skip != nil {
			t.Errorf("after the undo: %+v, want no skip", s.Skip)
		}
	})

	// The undo is asked for while the skip of a higher version is in its transaction, which is where that
	// one asks for the time: whichever way it waits, what it compares with is what that one stored.
	t.Run("an undo during the skip of another version", func(t *testing.T) {
		t.Parallel()
		f, clock := offering(t)
		cookie, csrf := f.signIn(t, "admin", false)
		answered(t, f.skipRelease(t, cookie, csrf, "v0.4.0"), "the skip")
		f.storeReleases(t, "v0.4.1", "v0.4.1")
		undone := make(chan *httptest.ResponseRecorder, 1)
		undo := func() { go func() { undone <- f.unskipRelease(t, cookie, csrf, "v0.4.0") }() }
		clock.onNow.Store(&undo)
		s := answered(t, f.skipRelease(t, cookie, csrf, "v0.4.1"), "the skip of the higher version")
		if s.Skip == nil || s.Skip.Version != "v0.4.1" {
			t.Errorf("after it: %+v, want v0.4.1 skipped", s.Skip)
		}
		refused(t, testsupport.Await(t, "the undo to be answered", undone), http.StatusConflict, "release_not_skipped", "the undo")
		if got := f.storedSkip(t); !strings.Contains(got, `"v0.4.1"`) {
			t.Errorf("the row is %q, want the skip of v0.4.1", got)
		}
		if got := f.audits(t, "release.version_unskipped"); len(got) != 0 {
			t.Errorf("the refused undo wrote %d audit entries", len(got))
		}
	})

	t.Run("no lower version in place of the skipped one", func(t *testing.T) {
		t.Parallel()
		f, _ := offering(t)
		cookie, csrf := f.signIn(t, "admin", false)
		answered(t, f.skipRelease(t, cookie, csrf, "v0.4.0"), "the skip")
		f.storeReleases(t, "v0.3.1", "v0.3.1")
		if _, s := f.getReleaseSettings(t, cookie); s.Offer != nil || s.Skip == nil || s.Skip.Version != "v0.4.0" {
			t.Errorf("state: %+v, want no offer and the skip of v0.4.0", s)
		}
		f.noNotes(t, cookie, "a lower version than the skipped one")
		refused(t, f.skipRelease(t, cookie, csrf, "v0.3.1"), http.StatusConflict, "release_not_offered", "the lower version")
		// The one that is skipped already stays skipped.
		answered(t, f.skipRelease(t, cookie, csrf, "v0.4.0"), "the skipped version again")
	})

	t.Run("while off", func(t *testing.T) {
		t.Parallel()
		f, _ := offering(t)
		cookie, csrf := f.signIn(t, "admin", false)
		answered(t, f.skipRelease(t, cookie, csrf, "v0.4.0"), "the skip")
		if rec := f.putReleaseSettings(t, cookie, csrf, `{"enabled":false}`); rec.Code != http.StatusOK {
			t.Fatalf("PUT false: %d %s", rec.Code, rec.Body)
		}
		refused(t, f.skipRelease(t, cookie, csrf, "v0.4.0"), http.StatusConflict, "release_check_off", "a skip while off")
		if _, s := f.getReleaseSettings(t, cookie); s.Skip != nil || s.Offer != nil {
			t.Errorf("while off the state tells of the skip or the offer: %+v", s)
		}
		// A choice can still be taken back.
		if s := answered(t, f.unskipRelease(t, cookie, csrf, "v0.4.0"), "an undo while off"); s.Skip != nil || s.Offer != nil {
			t.Errorf("the answer to an undo while off: %+v", s)
		}
		if got := f.storedSkip(t); got != "" {
			t.Errorf("the setting row is left: %s", got)
		}
	})

	t.Run("a build that never checks", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		f.releaseVersion = "dev"
		f.h = f.build(t)
		f.storeReleases(t, "v0.4.0", "v0.4.0")
		cookie, csrf := f.signIn(t, "admin", false)
		refused(t, f.skipRelease(t, cookie, csrf, "v0.4.0"), http.StatusConflict, "release_check_unavailable", "a skip")
		if got := f.storedSkip(t); got != "" {
			t.Errorf("a refused skip stored %s", got)
		}
	})

	t.Run("two at the same moment", func(t *testing.T) {
		t.Parallel()
		f, _ := offering(t)
		f.addUser(t, "second", true)
		cookie, csrf := f.signIn(t, "admin", false)
		other, otherCSRF := f.signIn(t, "second", false)
		begin, codes := make(chan struct{}), make(chan int, 2)
		for _, who := range [][2]string{{cookie, csrf}, {other, otherCSRF}} {
			go func() {
				<-begin
				codes <- f.skipRelease(t, who[0], who[1], "v0.4.0").Code
			}()
		}
		close(begin)
		for range 2 {
			if code := testsupport.Await(t, "a skip to be answered", codes); code != http.StatusOK {
				t.Errorf("a skip answered %d, want 200", code)
			}
		}
		if got := f.audits(t, "release.version_skipped"); len(got) != 1 || f.storedSkip(t) == "" {
			t.Errorf("%d audit entries and the row %q, want one of each", len(got), f.storedSkip(t))
		}
	})

	t.Run("permissions", func(t *testing.T) {
		t.Parallel()
		f, _ := offering(t)
		f.addUser(t, "operator", false)
		f.addEnvRole(t, "operator", "", "operator")
		cookie, csrf := f.signIn(t, "operator", false)
		refused(t, f.skipRelease(t, cookie, csrf, "v0.4.0"), http.StatusForbidden, "", "a skip as an operator")
		refused(t, f.unskipRelease(t, cookie, csrf, "v0.4.0"), http.StatusForbidden, "", "an undo as an operator")
		refused(t, f.skipRelease(t, "", "", "v0.4.0"), http.StatusUnauthorized, "", "a skip anonymously")
		if got := f.storedSkip(t); got != "" {
			t.Errorf("a refused skip stored %s", got)
		}
	})
}
