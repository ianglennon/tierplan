// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/config"
)

// The person routes answer clearly when handed a service account's ID (Phase 42, D-06, D-10, D-11). Where a
// route could not apply to a service account at all it is 404 user_not_found, as for an unknown user; where
// it could be mistaken for one that does, it is a 409 that says what the account is.
func TestHumanRoutesAnswerForAServiceAccount(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	cookie, csrf := f.signIn(t, "admin", false)
	f.addUser(t, "alice", false)
	id := f.addServiceAccount(t, "deploy-bot", "nightly deploys")
	base := "/api/users/" + id

	cases := []struct {
		name, method, path, body string
		status                   int
		problem                  string
	}{
		{"instance admin on", http.MethodPost, base + "/instance-admin", `{"enabled":true}`, http.StatusConflict, "service_account_not_admin"},
		{"instance admin off", http.MethodPost, base + "/instance-admin", `{"enabled":false}`, http.StatusConflict, "service_account_not_admin"},
		{"regenerate invite", http.MethodPost, base + "/invite", "", http.StatusConflict, "service_account"},
		{"reset password", http.MethodPost, base + "/reset-password", "", http.StatusConflict, "service_account"},
		{"edit profile", http.MethodPatch, base, `{"displayName":"Bot","updatedAt":"2026-01-01T00:00:00Z"}`, http.StatusConflict, "service_account"},
		{"read", http.MethodGet, base, "", http.StatusNotFound, "user_not_found"},
		{"delete", http.MethodDelete, base, "", http.StatusNotFound, "user_not_found"},
		{"disable", http.MethodPost, base + "/disable", "", http.StatusNotFound, "user_not_found"},
		{"enable", http.MethodPost, base + "/enable", "", http.StatusNotFound, "user_not_found"},
		{"unlock", http.MethodPost, base + "/unlock", "", http.StatusNotFound, "user_not_found"},
	}
	for _, c := range cases {
		rec := f.saCall(t, cookie, csrf, c.method, c.path, c.body)
		if rec.Code != c.status || problemType(t, rec) != c.problem {
			t.Errorf("%s: %d %s, want %d %s", c.name, rec.Code, rec.Body, c.status, c.problem)
		}
	}

	// Nothing was written: no audit row of any kind for the account, and the row is as it was.
	var rows int
	if err := f.st.Read.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE target_id = ?`, id).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("audit rows for the account = %d, %v, want none", rows, err)
	}
	var disabled, admin int
	var deleted *int64
	var kind string
	if err := f.st.Read.QueryRow(`SELECT disabled, instance_admin, deleted_at, kind FROM users WHERE id = ?`, id).Scan(&disabled, &admin, &deleted, &kind); err != nil ||
		disabled != 0 || admin != 0 || deleted != nil || kind != "service" {
		t.Fatalf("account row = disabled %d admin %d deleted %v kind %s, %v: a human route changed it", disabled, admin, deleted, kind, err)
	}
	var links int
	if err := f.st.Read.QueryRow(`SELECT COUNT(*) FROM user_links WHERE user_id = ?`, id).Scan(&links); err != nil || links != 0 {
		t.Fatalf("links for the account = %d, %v, want none", links, err)
	}

	// The users list is people only.
	rec := f.saCall(t, cookie, csrf, http.MethodGet, "/api/users", "")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "deploy-bot") {
		t.Fatalf("GET /api/users: %d %s, want a list without the service account", rec.Code, rec.Body)
	}
}
