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
}
