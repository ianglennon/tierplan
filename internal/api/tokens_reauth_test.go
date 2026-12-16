// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
)

// Creating a read-write token behind a password re-entry (plan 41-10, D-01, D-02, D-16, TOK-01, TOK-06).

// writeBody is a create body for a write token.
func writeBody(name, password string) string {
	b, _ := json.Marshal(map[string]any{"name": name, "mode": "write", "currentPassword": password})
	return string(b)
}

// bearerCancel is a Write-class route a token may reach: cancelling a pull that does not exist. A
// scope the token gate lets through answers 404 pull_not_found; a read scope never gets past it.
func (f *authFixture) bearerCancel(t *testing.T, secret string) *httpRec {
	t.Helper()
	rec := f.call(t, authReq{method: http.MethodPost, path: "/api/pulls/nope/cancel", headers: map[string]string{"Authorization": "Bearer " + secret}})
	return &httpRec{code: rec.Code, typ: problemType(t, rec), body: rec.Body.String()}
}

type httpRec struct {
	code      int
	typ, body string
}

func TestTokenPasswordReentry(t *testing.T) {
	t.Parallel()

	t.Run("write with the right password", func(t *testing.T) {
		t.Parallel()
		f, _ := dashEnv(t, dockertest.FakeConfig{Hostname: "node-1"})
		cookie, csrf := f.signIn(t, "admin", false)

		rec := f.createToken(t, cookie, csrf, writeBody("ci", goodPassword))
		if rec.Code != http.StatusCreated {
			t.Fatalf("write create: %d %s", rec.Code, rec.Body)
		}
		var created tokenCreatedResp
		if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
			t.Fatal(err)
		}
		if created.Token.Mode != "write" {
			t.Fatalf("token mode = %q, want write", created.Token.Mode)
		}

		// The write token passes the token gate on a Write route (the route itself finds no such pull) ...
		if got := f.bearerCancel(t, created.Secret); got.code != http.StatusNotFound || got.typ != "pull_not_found" {
			t.Errorf("write token on a Write route = %d %s, want 404 pull_not_found: %s", got.code, got.typ, got.body)
		}

		// ... and a read token from the same owner does not.
		rd := f.createToken(t, cookie, csrf, `{"name":"ro"}`)
		if rd.Code != http.StatusCreated {
			t.Fatalf("read create: %d %s", rd.Code, rd.Body)
		}
		var read tokenCreatedResp
		if err := json.Unmarshal(rd.Body.Bytes(), &read); err != nil {
			t.Fatal(err)
		}
		if read.Token.Mode != "read" {
			t.Fatalf("a create with no mode made a %q token, want read", read.Token.Mode)
		}
		if got := f.bearerCancel(t, read.Secret); got.code != http.StatusForbidden || got.typ != "token_read_only" {
			t.Errorf("read token on a Write route = %d %s, want 403 token_read_only: %s", got.code, got.typ, got.body)
		}
	})
}
