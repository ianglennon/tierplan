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

// The service account routes (Phase 42, D-04, D-13, D-18, AM-03). Negative cases are mandatory.

type serviceAccountResp struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	Description      string `json:"description"`
	Status           string `json:"status"`
	TeamCount        int    `json:"teamCount"`
	LiveTokens       int    `json:"liveTokens"`
	CreatedBy        string `json:"createdBy"`
	CreatedByDeleted bool   `json:"createdByDeleted"`
	CreatedAt        string `json:"createdAt"`
	UpdatedAt        string `json:"updatedAt"`
	Teams            []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"teams"`
}

func (f *authFixture) saCall(t *testing.T, cookie, csrf, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	return f.call(t, authReq{method: method, path: path, body: body, cookie: cookie, csrf: csrf})
}

func decodeServiceAccount(t *testing.T, rec *httptest.ResponseRecorder) serviceAccountResp {
	t.Helper()
	var a serviceAccountResp
	if err := json.Unmarshal(rec.Body.Bytes(), &a); err != nil {
		t.Fatalf("not a service account: %v: %s", err, rec.Body)
	}
	return a
}

func (f *authFixture) listServiceAccounts(t *testing.T, cookie string) []serviceAccountResp {
	t.Helper()
	rec := f.saCall(t, cookie, "", http.MethodGet, "/api/service-accounts", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list service accounts: %d %s", rec.Code, rec.Body)
	}
	var body struct {
		Items []serviceAccountResp `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Items == nil {
		t.Fatalf("items is null, want a list: %s", rec.Body)
	}
	return body.Items
}

func fieldProblems(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	p := decodeProblem(t, rec)
	var got []string
	for _, e := range p.Errors {
		got = append(got, e.Location+" "+e.Message)
	}
	return strings.Join(got, ",")
}

func TestServiceAccountRoutes(t *testing.T) {
	t.Parallel()

	t.Run("an instance admin creates and lists a service account", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		if got := f.listServiceAccounts(t, cookie); len(got) != 0 {
			t.Fatalf("a new instance lists %d service accounts, want none", len(got))
		}

		rec := f.saCall(t, cookie, csrf, http.MethodPost, "/api/service-accounts", `{"name":"Deploy-Bot","description":" nightly deploys "}`)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create: %d %s", rec.Code, rec.Body)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", cc)
		}
		if strings.Contains(rec.Body.String(), "link") || strings.Contains(rec.Body.String(), "token") {
			t.Fatalf("the answer carries a link or a token: %s", rec.Body)
		}
		a := decodeServiceAccount(t, rec)
		if a.ID == "" || a.Name != "deploy-bot" || a.Description != "nightly deploys" || a.Status != "active" ||
			a.TeamCount != 0 || a.LiveTokens != 0 || a.CreatedBy != "admin" || a.CreatedByDeleted || a.CreatedAt == "" {
			t.Fatalf("created = %+v", a)
		}

		got := f.listServiceAccounts(t, cookie)
		if len(got) != 1 || got[0].ID != a.ID || got[0].CreatedBy != "admin" || got[0].Status != "active" {
			t.Fatalf("list = %+v, want the one account", got)
		}
		if rows := f.audits(t, "service_account.created"); len(rows) != 1 || rows[0].TargetID != a.ID {
			t.Fatalf("service_account.created rows = %+v, want one for the account", rows)
		}
	})

	t.Run("the list holds service accounts and never people", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, _ := f.signIn(t, "admin", false)
		f.addUser(t, "alice", false)
		f.addServiceAccount(t, "robot", "")
		got := f.listServiceAccounts(t, cookie)
		if len(got) != 1 || got[0].Name != "robot" {
			t.Fatalf("list = %+v, want only robot", got)
		}
	})

	t.Run("refusals", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		f.addUser(t, "alice", false)

		// An empty name and a long description are one 422 naming each field.
		rec := f.saCall(t, cookie, csrf, http.MethodPost, "/api/service-accounts", `{"name":""}`)
		if rec.Code != http.StatusUnprocessableEntity || fieldProblems(t, rec) != "body.name invalid_username" {
			t.Fatalf("empty name: %d %s", rec.Code, rec.Body)
		}
		rec = f.saCall(t, cookie, csrf, http.MethodPost, "/api/service-accounts", `{"name":"ok-bot","description":"`+strings.Repeat("x", 201)+`"}`)
		if rec.Code != http.StatusUnprocessableEntity || fieldProblems(t, rec) != "body.description description_too_long" {
			t.Fatalf("long description: %d %s", rec.Code, rec.Body)
		}
		rec = f.saCall(t, cookie, csrf, http.MethodPost, "/api/service-accounts", `{"name":"!","description":"`+strings.Repeat("x", 201)+`"}`)
		if rec.Code != http.StatusUnprocessableEntity || fieldProblems(t, rec) != "body.name invalid_username,body.description description_too_long" {
			t.Fatalf("both: %d %s", rec.Code, rec.Body)
		}

		// A taken name (a person's or an account's) is 409 username_taken.
		for _, name := range []string{"alice", "admin"} {
			rec = f.saCall(t, cookie, csrf, http.MethodPost, "/api/service-accounts", `{"name":"`+name+`"}`)
			if rec.Code != http.StatusConflict || problemType(t, rec) != "username_taken" {
				t.Fatalf("name %s: %d %s, want 409 username_taken", name, rec.Code, rec.Body)
			}
		}
		if rec = f.saCall(t, cookie, csrf, http.MethodPost, "/api/service-accounts", `{"name":"bot-a"}`); rec.Code != http.StatusCreated {
			t.Fatalf("create bot-a: %d %s", rec.Code, rec.Body)
		}
		rec = f.saCall(t, cookie, csrf, http.MethodPost, "/api/service-accounts", `{"name":"BOT-A"}`)
		if rec.Code != http.StatusConflict || problemType(t, rec) != "username_taken" {
			t.Fatalf("repeat name: %d %s", rec.Code, rec.Body)
		}

		// A deleted user's name stays reserved.
		if rec = f.saCall(t, cookie, csrf, http.MethodDelete, "/api/users/id-alice", ""); rec.Code != http.StatusNoContent {
			t.Fatalf("delete alice: %d %s", rec.Code, rec.Body)
		}
		rec = f.saCall(t, cookie, csrf, http.MethodPost, "/api/service-accounts", `{"name":"alice"}`)
		if rec.Code != http.StatusConflict || problemType(t, rec) != "username_reserved" {
			t.Fatalf("deleted name: %d %s, want 409 username_reserved", rec.Code, rec.Body)
		}
		if n := len(f.audits(t, "service_account.created")); n != 1 {
			t.Fatalf("service_account.created rows = %d, want one: a refused creation is not a creation", n)
		}
	})
	t.Run("one account is read, edited, disabled, enabled and deleted", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		f.addUser(t, "alice", false)
		id := f.addServiceAccount(t, "deploy-bot", "old")
		team := f.addTeam(t, "ops", "alice", "deploy-bot")
		for i := 0; i < 2; i++ {
			if _, err := f.st.Write.Exec(`INSERT INTO api_tokens (id, owner_id, name, hash, hint, mode, env_scope, created_at, created_by)
				VALUES (?, ?, ?, ?, 'abcd', 'read', 'all', 1, ?)`, "tok-"+string(rune('a'+i)), id, "t"+string(rune('a'+i)), []byte{byte(i + 1)}, id); err != nil {
				t.Fatal(err)
			}
		}
		path := "/api/service-accounts/" + id

		rec := f.saCall(t, cookie, "", http.MethodGet, path, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("get: %d %s", rec.Code, rec.Body)
		}
		a := decodeServiceAccount(t, rec)
		if a.ID != id || a.Description != "old" || a.TeamCount != 1 || a.LiveTokens != 2 || a.CreatedAt == "" || a.UpdatedAt == "" ||
			len(a.Teams) != 1 || a.Teams[0].ID != team || a.Teams[0].Name != "ops" {
			t.Fatalf("get = %+v", a)
		}

		// A save with the current version lands and is audited; a repeat of it with the now-old version is stale.
		rec = f.saCall(t, cookie, csrf, http.MethodPatch, path, `{"description":"new","updatedAt":"`+a.UpdatedAt+`"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("patch: %d %s", rec.Code, rec.Body)
		}
		b := decodeServiceAccount(t, rec)
		if b.Description != "new" || b.UpdatedAt == a.UpdatedAt {
			t.Fatalf("patch = %+v, want the new description and a new version", b)
		}
		if rows := f.audits(t, "service_account.updated"); len(rows) != 1 || rows[0].TargetID != id {
			t.Fatalf("service_account.updated rows = %+v", rows)
		}
		rec = f.saCall(t, cookie, csrf, http.MethodPatch, path, `{"description":"other","updatedAt":"`+a.UpdatedAt+`"}`)
		if rec.Code != http.StatusConflict || problemType(t, rec) != "stale_change" {
			t.Fatalf("stale patch: %d %s, want 409 stale_change", rec.Code, rec.Body)
		}
		rec = f.saCall(t, cookie, csrf, http.MethodPatch, path, `{"description":"`+strings.Repeat("x", 201)+`","updatedAt":"`+b.UpdatedAt+`"}`)
		if rec.Code != http.StatusUnprocessableEntity || fieldProblems(t, rec) != "body.description description_too_long" {
			t.Fatalf("long patch: %d %s", rec.Code, rec.Body)
		}
		if got := f.listServiceAccounts(t, cookie); len(got) != 1 || got[0].Description != "new" {
			t.Fatalf("a refused edit changed the account: %+v", got)
		}

		// Disable answers the account as it now is; a second call changes nothing.
		for i := 0; i < 2; i++ {
			rec = f.saCall(t, cookie, csrf, http.MethodPost, path+"/disable", "")
			if rec.Code != http.StatusOK {
				t.Fatalf("disable #%d: %d %s", i, rec.Code, rec.Body)
			}
			if got := decodeServiceAccount(t, rec); got.Status != "disabled" || got.ID != id {
				t.Fatalf("disable #%d = %+v", i, got)
			}
		}
		if rows := f.audits(t, "service_account.disabled"); len(rows) != 1 {
			t.Fatalf("service_account.disabled rows = %d, want one: a repeat writes nothing", len(rows))
		}
		for i := 0; i < 2; i++ {
			rec = f.saCall(t, cookie, csrf, http.MethodPost, path+"/enable", "")
			if rec.Code != http.StatusOK {
				t.Fatalf("enable #%d: %d %s", i, rec.Code, rec.Body)
			}
			if got := decodeServiceAccount(t, rec); got.Status != "active" {
				t.Fatalf("enable #%d = %+v", i, got)
			}
		}
		if rows := f.audits(t, "service_account.enabled"); len(rows) != 1 {
			t.Fatalf("service_account.enabled rows = %d, want one", len(rows))
		}

		// Delete answers 204, revokes the live tokens and a second delete is 404.
		rec = f.saCall(t, cookie, csrf, http.MethodDelete, path, "")
		if rec.Code != http.StatusNoContent {
			t.Fatalf("delete: %d %s", rec.Code, rec.Body)
		}
		if rows := f.audits(t, "service_account.deleted"); len(rows) != 1 || rows[0].TargetID != id {
			t.Fatalf("service_account.deleted rows = %+v", rows)
		}
		var live int
		if err := f.st.Read.QueryRow(`SELECT COUNT(*) FROM api_tokens WHERE owner_id = ? AND revoked_at IS NULL`, id).Scan(&live); err != nil || live != 0 {
			t.Fatalf("live tokens after delete = %d, %v, want 0", live, err)
		}
		rec = f.saCall(t, cookie, csrf, http.MethodDelete, path, "")
		if rec.Code != http.StatusNotFound || problemType(t, rec) != "service_account_not_found" {
			t.Fatalf("second delete: %d %s, want 404 service_account_not_found", rec.Code, rec.Body)
		}
		if got := f.listServiceAccounts(t, cookie); len(got) != 0 {
			t.Fatalf("a deleted account is still listed: %+v", got)
		}
	})
}

// serviceAccountRoutes lists the seven management routes with a body each, for the tests that walk them all.
func serviceAccountRoutes(id string) []struct{ method, path, body string } {
	p := "/api/service-accounts/" + id
	return []struct{ method, path, body string }{
		{http.MethodGet, "/api/service-accounts", ""},
		{http.MethodPost, "/api/service-accounts", `{"name":"new-bot"}`},
		{http.MethodGet, p, ""},
		{http.MethodPatch, p, `{"description":"x","updatedAt":"2026-01-01T00:00:00Z"}`},
		{http.MethodPost, p + "/disable", ""},
		{http.MethodPost, p + "/enable", ""},
		{http.MethodDelete, p, ""},
	}
}

// A human's ID and an unknown ID are 404 on every {id} route and change nothing (T-42-38).
func TestServiceAccountRoutesRefuseAHumanID(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	cookie, csrf := f.signIn(t, "admin", false)
	human := f.addUser(t, "alice", false)
	for _, id := range []string{human, "id-admin", "no-such-account"} {
		for _, r := range serviceAccountRoutes(id)[2:] {
			rec := f.saCall(t, cookie, csrf, r.method, r.path, r.body)
			if rec.Code != http.StatusNotFound || problemType(t, rec) != "service_account_not_found" {
				t.Errorf("%s %s: %d %s, want 404 service_account_not_found", r.method, r.path, rec.Code, rec.Body)
			}
		}
	}
	var disabled, deleted int
	if err := f.st.Read.QueryRow(`SELECT COALESCE(SUM(disabled), 0), COUNT(deleted_at) FROM users`).Scan(&disabled, &deleted); err != nil || disabled != 0 || deleted != 0 {
		t.Fatalf("users disabled %d, deleted %d, %v: a human's ID changed a person", disabled, deleted, err)
	}
	for _, a := range []string{"service_account.updated", "service_account.disabled", "service_account.enabled", "service_account.deleted"} {
		if rows := f.audits(t, a); len(rows) != 0 {
			t.Errorf("%s rows = %+v, want none", a, rows)
		}
	}
}

// Only an instance admin reaches the routes, and only with the session's CSRF token (T-42-36, T-42-37).
func TestServiceAccountRoutesNeedAnInstanceAdmin(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	id := f.addServiceAccount(t, "deploy-bot", "")
	f.addAllEnvAdmin(t, "envadmin")
	f.addUser(t, "plain", false)
	team := f.addTeam(t, "ops", "plain")
	f.addTeamRole(t, team, "", "admin")

	for _, who := range []string{"envadmin", "plain"} {
		cookie, csrf := f.signIn(t, who, false)
		for _, r := range serviceAccountRoutes(id) {
			rec := f.saCall(t, cookie, csrf, r.method, r.path, r.body)
			if rec.Code != http.StatusForbidden {
				t.Errorf("%s: %s %s: %d %s, want 403", who, r.method, r.path, rec.Code, rec.Body)
			}
		}
	}

	// An anonymous caller is refused.
	for _, r := range serviceAccountRoutes(id) {
		if rec := f.saCall(t, "", "", r.method, r.path, r.body); rec.Code != http.StatusUnauthorized {
			t.Errorf("anonymous: %s %s: %d %s, want 401", r.method, r.path, rec.Code, rec.Body)
		}
	}

	// An instance admin without the CSRF header is refused on every unsafe route, and nothing changes.
	cookie, csrf := f.signIn(t, "admin", false)
	for _, r := range serviceAccountRoutes(id) {
		if r.method == http.MethodGet {
			continue
		}
		if rec := f.saCall(t, cookie, "", r.method, r.path, r.body); rec.Code != http.StatusForbidden {
			t.Errorf("no CSRF: %s %s: %d %s, want 403", r.method, r.path, rec.Code, rec.Body)
		}
	}
	got := f.listServiceAccounts(t, cookie)
	if len(got) != 1 || got[0].Status != "active" {
		t.Fatalf("a refused call changed the accounts: %+v", got)
	}
	if rec := f.saCall(t, cookie, csrf, http.MethodGet, "/api/service-accounts/"+id, ""); rec.Code != http.StatusOK {
		t.Fatalf("an instance admin with the token: %d %s", rec.Code, rec.Body)
	}
}
