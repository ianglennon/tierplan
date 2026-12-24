// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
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
