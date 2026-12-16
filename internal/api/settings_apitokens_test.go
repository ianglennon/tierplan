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

type apiTokenSettingsResp struct {
	Enabled       bool   `json:"enabled"`
	StoredEnabled bool   `json:"storedEnabled"`
	Locked        bool   `json:"locked"`
	LockVar       string `json:"lockVar"`
}

func (f *authFixture) getAPITokenSettings(t *testing.T, cookie string) (int, apiTokenSettingsResp, string) {
	t.Helper()
	rec := f.call(t, authReq{method: http.MethodGet, path: "/api/settings/api-tokens", cookie: cookie})
	var s apiTokenSettingsResp
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &s); err != nil {
			t.Fatalf("not an api token settings body: %v: %s", err, rec.Body)
		}
	}
	return rec.Code, s, rec.Body.String()
}

func (f *authFixture) putAPITokenSettings(t *testing.T, cookie, csrf string, enabled bool) *httptest.ResponseRecorder {
	t.Helper()
	body := `{"enabled":false}`
	if enabled {
		body = `{"enabled":true}`
	}
	return f.call(t, authReq{method: http.MethodPut, path: "/api/settings/api-tokens", body: body, cookie: cookie, csrf: csrf})
}

// apiTokenSettingRows counts the stored rows of the api_tokens_enabled setting.
func (f *authFixture) apiTokenSettingRows(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.st.Read.QueryRow(`SELECT count(*) FROM settings WHERE key = 'api_tokens_enabled'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestAPITokensSettings pins the switch routes (D-11, TADM-02, AM-01).
func TestAPITokensSettings(t *testing.T) {
	t.Parallel()

	t.Run("read, change, audit and no-op", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		code, s, _ := f.getAPITokenSettings(t, cookie)
		if code != http.StatusOK || !s.Enabled || !s.StoredEnabled || s.Locked || s.LockVar != "" {
			t.Fatalf("got %d %+v, want 200, enabled, stored, not locked, no lockVar", code, s)
		}
		rec := f.putAPITokenSettings(t, cookie, csrf, false)
		if rec.Code != http.StatusOK {
			t.Fatalf("PUT false: %d %s", rec.Code, rec.Body)
		}
		var got apiTokenSettingsResp
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.Enabled || got.StoredEnabled {
			t.Fatalf("body = %s (%v), want enabled and storedEnabled false", rec.Body, err)
		}
		if f.inst.APITokensEnabled() {
			t.Fatal("the cache still says on after the change")
		}
		rows := f.auditDetails(t, "settings.updated")
		last := rows[len(rows)-1]
		if len(rows) != 1 || last["api_access_from"] != "on" || last["api_access_to"] != "off" {
			t.Fatalf("details = %v (%d rows), want one row, api_access_from on and api_access_to off", rows, len(rows))
		}
		for k := range last {
			if strings.Contains(strings.ToLower(k), "token") {
				t.Fatalf("audit detail key %q names a token", k)
			}
		}
		// The same value again: 200, no row.
		if rec := f.putAPITokenSettings(t, cookie, csrf, false); rec.Code != http.StatusOK {
			t.Fatalf("PUT false again: %d %s", rec.Code, rec.Body)
		}
		if n := len(f.audits(t, "settings.updated")); n != 1 {
			t.Fatalf("%d settings.updated rows after a no-op, want 1", n)
		}
		// And back on.
		if rec := f.putAPITokenSettings(t, cookie, csrf, true); rec.Code != http.StatusOK || !f.inst.APITokensEnabled() {
			t.Fatalf("PUT true: %d %s, enabled %v", rec.Code, rec.Body, f.inst.APITokensEnabled())
		}
		if rows := f.auditDetails(t, "settings.updated"); len(rows) != 2 || rows[1]["api_access_from"] != "off" || rows[1]["api_access_to"] != "on" {
			t.Fatalf("details = %v, want a second row off to on", rows)
		}
	})

	lockedFixture := func(t *testing.T, on bool) (*authFixture, string, string) {
		t.Helper()
		f := newAuthFixture(t, config.Config{APITokens: &on})
		cookie, csrf := f.signIn(t, "admin", false)
		code, s, body := f.getAPITokenSettings(t, cookie)
		if code != http.StatusOK || !s.Locked || s.LockVar != config.EnvAPITokens || s.Enabled != on || !s.StoredEnabled {
			t.Fatalf("got %d %+v (%s), want locked, lockVar %s, enabled %v, stored on", code, s, body, config.EnvAPITokens, on)
		}
		return f, cookie, csrf
	}
	for _, tc := range []struct {
		name  string
		lock  bool
		write bool
	}{
		{"locked same value", true, true},
		{"locked other value", true, false},
		{"locked off, same value", false, false},
		{"locked off, other value", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, cookie, csrf := lockedFixture(t, tc.lock)
			rec := f.putAPITokenSettings(t, cookie, csrf, tc.write)
			if rec.Code != http.StatusConflict {
				t.Fatalf("PUT %v while locked to %v: %d %s, want 409", tc.write, tc.lock, rec.Code, rec.Body)
			}
			if p := decodeProblem(t, rec); p.Type != "api_tokens_locked" || !strings.Contains(rec.Body.String(), config.EnvAPITokens) {
				t.Fatalf("problem = %+v body %s, want api_tokens_locked naming %s", p, rec.Body, config.EnvAPITokens)
			}
			if n := f.apiTokenSettingRows(t); n != 0 {
				t.Fatalf("%d stored setting rows, want none", n)
			}
			if n := len(f.audits(t, "settings.updated")); n != 0 {
				t.Fatalf("%d settings.updated rows, want none", n)
			}
			if f.inst.APITokensEnabled() != tc.lock || !f.inst.APITokensStored() {
				t.Fatal("a refused write changed the switch")
			}
		})
	}

	t.Run("needs the settings permissions", func(t *testing.T) {
		t.Parallel()
		// No role holds settings.read without settings.write (both are instance-wide), so
		// a user with no role stands for every caller below an instance administrator.
		f := newAuthFixture(t, config.Config{})
		f.addUser(t, "viewer", false)
		cookie, csrf := f.signIn(t, "viewer", false)
		if code, _, _ := f.getAPITokenSettings(t, cookie); code != http.StatusForbidden {
			t.Fatalf("GET without settings.read: %d, want 403", code)
		}
		if rec := f.putAPITokenSettings(t, cookie, csrf, false); rec.Code != http.StatusForbidden {
			t.Fatalf("PUT without settings.write: %d, want 403", rec.Code)
		}
		if !f.inst.APITokensEnabled() {
			t.Fatal("a refused PUT turned the switch off")
		}
		if code, _, _ := f.getAPITokenSettings(t, ""); code != http.StatusUnauthorized {
			t.Fatalf("GET anonymously: %d, want 401", code)
		}
	})
}
