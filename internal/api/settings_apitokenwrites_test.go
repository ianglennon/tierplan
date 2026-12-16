// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/config"
)

type apiTokenWriteSettingsResp struct {
	Enabled       bool   `json:"enabled"`
	StoredEnabled bool   `json:"storedEnabled"`
	Locked        bool   `json:"locked"`
	LockVar       string `json:"lockVar"`
}

func (f *authFixture) getAPITokenWriteSettings(t *testing.T, cookie string) (*httptest.ResponseRecorder, apiTokenWriteSettingsResp) {
	t.Helper()
	rec := f.call(t, authReq{method: http.MethodGet, path: "/api/settings/api-token-writes", cookie: cookie})
	var s apiTokenWriteSettingsResp
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &s); err != nil {
			t.Fatalf("not a write tokens settings body: %v: %s", err, rec.Body)
		}
	}
	return rec, s
}

func (f *authFixture) putAPITokenWriteSettings(t *testing.T, cookie, csrf string, enabled bool) *httptest.ResponseRecorder {
	t.Helper()
	body := `{"enabled":false}`
	if enabled {
		body = `{"enabled":true}`
	}
	return f.call(t, authReq{method: http.MethodPut, path: "/api/settings/api-token-writes", body: body, cookie: cookie, csrf: csrf})
}

// apiTokenWriteSettingRows counts the stored rows of the api_token_writes_enabled setting.
func (f *authFixture) apiTokenWriteSettingRows(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.st.Read.QueryRow(`SELECT count(*) FROM settings WHERE key = 'api_token_writes_enabled'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestAPITokenWriteSettings pins the write-tokens switch routes (D-14, TADM-03).
func TestAPITokenWriteSettings(t *testing.T) {
	t.Parallel()

	t.Run("read, change, audit and no-op", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		rec, s := f.getAPITokenWriteSettings(t, cookie)
		if rec.Code != http.StatusOK || !s.Enabled || !s.StoredEnabled || s.Locked || s.LockVar != "" {
			t.Fatalf("got %d %+v, want 200, enabled, stored, not locked, no lockVar", rec.Code, s)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", cc)
		}
		rec = f.putAPITokenWriteSettings(t, cookie, csrf, false)
		if rec.Code != http.StatusOK {
			t.Fatalf("PUT false: %d %s", rec.Code, rec.Body)
		}
		var got apiTokenWriteSettingsResp
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.Enabled || got.StoredEnabled {
			t.Fatalf("body = %s (%v), want enabled and storedEnabled false", rec.Body, err)
		}
		if f.inst.APITokenWritesEnabled() {
			t.Fatal("the cache still says on after the change")
		}
		rows := f.auditDetails(t, "settings.updated")
		if len(rows) != 1 || rows[0]["api_writes_from"] != "on" || rows[0]["api_writes_to"] != "off" {
			t.Fatalf("details = %v (%d rows), want one row, api_writes_from on and api_writes_to off", rows, len(rows))
		}
		for k := range rows[0] {
			if strings.Contains(strings.ToLower(k), "token") {
				t.Fatalf("audit detail key %q names a token", k)
			}
		}
		// The same value again: 200, no row.
		if rec := f.putAPITokenWriteSettings(t, cookie, csrf, false); rec.Code != http.StatusOK {
			t.Fatalf("PUT false again: %d %s", rec.Code, rec.Body)
		}
		if n := len(f.audits(t, "settings.updated")); n != 1 {
			t.Fatalf("%d settings.updated rows after a no-op, want 1", n)
		}
		// And back on.
		if rec := f.putAPITokenWriteSettings(t, cookie, csrf, true); rec.Code != http.StatusOK || !f.inst.APITokenWritesEnabled() {
			t.Fatalf("PUT true: %d %s, enabled %v", rec.Code, rec.Body, f.inst.APITokenWritesEnabled())
		}
		if rows := f.auditDetails(t, "settings.updated"); len(rows) != 2 || rows[1]["api_writes_from"] != "off" || rows[1]["api_writes_to"] != "on" {
			t.Fatalf("details = %v, want a second row off to on", rows)
		}
	})

	t.Run("locked", func(t *testing.T) {
		t.Parallel()
		off := false
		f := newAuthFixture(t, config.Config{APITokenWrites: &off})
		cookie, csrf := f.signIn(t, "admin", false)
		rec, s := f.getAPITokenWriteSettings(t, cookie)
		if rec.Code != http.StatusOK || s.Enabled || !s.StoredEnabled || !s.Locked || s.LockVar != config.EnvAPITokenWrites {
			t.Fatalf("got %d %+v (%s), want locked, lockVar %s, enabled false, stored on", rec.Code, s, rec.Body, config.EnvAPITokenWrites)
		}
		for _, write := range []bool{false, true} {
			rec := f.putAPITokenWriteSettings(t, cookie, csrf, write)
			if rec.Code != http.StatusConflict {
				t.Fatalf("PUT %v while locked off: %d %s, want 409", write, rec.Code, rec.Body)
			}
			if p := decodeProblem(t, rec); p.Type != "api_token_writes_locked" || !strings.Contains(rec.Body.String(), config.EnvAPITokenWrites) {
				t.Fatalf("problem = %+v body %s, want api_token_writes_locked naming %s", p, rec.Body, config.EnvAPITokenWrites)
			}
		}
		if n := f.apiTokenWriteSettingRows(t); n != 0 {
			t.Fatalf("%d stored setting rows, want none", n)
		}
		if n := len(f.audits(t, "settings.updated")); n != 0 {
			t.Fatalf("%d settings.updated rows, want none", n)
		}
		if f.inst.APITokenWritesEnabled() || !f.inst.APITokenWritesStored() {
			t.Fatal("a refused write changed the switch")
		}
	})

	t.Run("permissions", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		f.addUser(t, "operator", false)
		f.addEnvRole(t, "operator", "", "operator")
		cookie, csrf := f.signIn(t, "operator", false)
		if rec, _ := f.getAPITokenWriteSettings(t, cookie); rec.Code != http.StatusForbidden {
			t.Fatalf("GET as an operator: %d, want 403", rec.Code)
		}
		if rec := f.putAPITokenWriteSettings(t, cookie, csrf, false); rec.Code != http.StatusForbidden {
			t.Fatalf("PUT as an operator: %d, want 403", rec.Code)
		}
		if !f.inst.APITokenWritesEnabled() {
			t.Fatal("a refused PUT turned the switch off")
		}
		if rec, _ := f.getAPITokenWriteSettings(t, ""); rec.Code != http.StatusUnauthorized {
			t.Fatalf("GET anonymously: %d, want 401", rec.Code)
		}
	})

	t.Run("independent of the tokens switch", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		if rec := f.putAPITokenSettings(t, cookie, csrf, false); rec.Code != http.StatusOK {
			t.Fatalf("PUT tokens off: %d %s", rec.Code, rec.Body)
		}
		if !f.inst.APITokenWritesEnabled() || !f.inst.APITokenWritesStored() {
			t.Fatal("turning API tokens off changed the writes switch")
		}
		if rec := f.putAPITokenSettings(t, cookie, csrf, true); rec.Code != http.StatusOK {
			t.Fatalf("PUT tokens on: %d %s", rec.Code, rec.Body)
		}
		if rec := f.putAPITokenWriteSettings(t, cookie, csrf, false); rec.Code != http.StatusOK {
			t.Fatalf("PUT writes off: %d %s", rec.Code, rec.Body)
		}
		if !f.inst.APITokensEnabled() || !f.inst.APITokensStored() {
			t.Fatal("turning write tokens off changed the API tokens switch")
		}
		if n := f.apiTokenSettingRows(t); n != 1 {
			t.Fatalf("%d api_tokens_enabled rows, want the 1 its own PUTs wrote", n)
		}
	})
}
