// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
)

// The service-account token routes (plan 42-15, D-14, D-18, D-19, D-20, AM-03, AM-05). Negative cases are mandatory.

func saTokensPath(id string) string { return "/api/service-accounts/" + id + "/tokens" }

func (f *authFixture) createSAToken(t *testing.T, cookie, csrf, id, body string) *httptest.ResponseRecorder {
	t.Helper()
	return f.saCall(t, cookie, csrf, http.MethodPost, saTokensPath(id), body)
}

func (f *authFixture) listSATokens(t *testing.T, cookie, id string) (tokenListResp, *httptest.ResponseRecorder) {
	t.Helper()
	rec := f.saCall(t, cookie, "", http.MethodGet, saTokensPath(id), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list service account tokens: %d %s", rec.Code, rec.Body)
	}
	var out tokenListResp
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("not a token list: %v: %s", err, rec.Body)
	}
	return out, rec
}

func (f *authFixture) rotateSAToken(t *testing.T, cookie, csrf, id, tokenID, body string) *httptest.ResponseRecorder {
	t.Helper()
	return f.saCall(t, cookie, csrf, http.MethodPost, saTokensPath(id)+"/"+tokenID+"/rotate", body)
}

func (f *authFixture) revokeSAToken(t *testing.T, cookie, csrf, id, tokenID string) *httptest.ResponseRecorder {
	t.Helper()
	return f.saCall(t, cookie, csrf, http.MethodDelete, saTokensPath(id)+"/"+tokenID, "")
}

// mustCreateSAToken creates a token and decodes the answer.
func (f *authFixture) mustCreateSAToken(t *testing.T, cookie, csrf, id, body string) tokenCreatedResp {
	t.Helper()
	rec := f.createSAToken(t, cookie, csrf, id, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create service account token: %d %s", rec.Code, rec.Body)
	}
	var c tokenCreatedResp
	if err := json.Unmarshal(rec.Body.Bytes(), &c); err != nil {
		t.Fatal(err)
	}
	return c
}

// tokenRowCount is every api_tokens row, whoever owns it.
func (f *authFixture) tokenRowCount(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.st.Read.QueryRow(`SELECT COUNT(*) FROM api_tokens`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestServiceAccountTokenRoutes(t *testing.T) {
	t.Parallel()

	t.Run("an instance admin creates a read token for a service account", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		id := f.addServiceAccount(t, "deploy-bot", "")

		rec := f.createSAToken(t, cookie, csrf, id, `{"name":"ci"}`)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create: %d %s", rec.Code, rec.Body)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", cc)
		}
		var c tokenCreatedResp
		if err := json.Unmarshal(rec.Body.Bytes(), &c); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(c.Secret, "tps_") || len(c.Secret) < 30 {
			t.Errorf("secret = %q, want a tps_ secret", c.Secret)
		}
		if c.Token.Name != "ci" || c.Token.Mode != "read" || c.Token.EnvScope != "all" || !strings.HasPrefix(c.Token.Hint, "tps_") {
			t.Errorf("token = %+v, want read, all, a tps_ hint", c.Token)
		}
		var owner, createdBy string
		if err := f.st.Read.QueryRow(`SELECT owner_id, created_by FROM api_tokens WHERE id = ?`, c.Token.ID).Scan(&owner, &createdBy); err != nil {
			t.Fatal(err)
		}
		if owner != id || createdBy != "id-admin" {
			t.Errorf("owner_id %q created_by %q, want the account %q and the admin", owner, createdBy, "id-admin")
		}
		rows := f.audits(t, "token.created")
		if len(rows) != 1 || rows[0].Result != "success" || rows[0].ActorID != "id-admin" {
			t.Fatalf("token.created rows = %+v, want one success by the admin", rows)
		}
		if d := f.auditDetails(t, "token.created"); len(d) != 1 || d[0]["owner_kind"] != "service" || d[0]["owner_id"] != id {
			t.Errorf("details = %v, want owner_kind service on the account", d)
		}
		for _, r := range f.auditDetails(t, "token.created") {
			for _, v := range r {
				if strings.Contains(v, c.Secret) {
					t.Errorf("an audit detail carries the secret: %v", r)
				}
			}
		}
	})

	t.Run("list shows the account's tokens and never a secret", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		id := f.addServiceAccount(t, "deploy-bot", "")
		other := f.addServiceAccount(t, "other-bot", "")

		empty, rec := f.listSATokens(t, cookie, id)
		if empty.Tokens == nil || len(empty.Tokens) != 0 || !strings.Contains(rec.Body.String(), `"tokens":[]`) {
			t.Fatalf("an account with no tokens lists %s, want an empty list", rec.Body)
		}
		first := f.mustCreateSAToken(t, cookie, csrf, id, `{"name":"first"}`)
		f.clk.t = f.clk.t.Add(time.Minute)
		second := f.mustCreateSAToken(t, cookie, csrf, id, `{"name":"second"}`)
		f.mustCreateSAToken(t, cookie, csrf, other, `{"name":"theirs"}`)
		// The admin's own personal list is not the account's.
		f.createToken(t, cookie, csrf, `{"name":"mine"}`)

		list, rec := f.listSATokens(t, cookie, id)
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", cc)
		}
		if len(list.Tokens) != 2 || list.Tokens[0].ID != second.Token.ID || list.Tokens[1].ID != first.Token.ID {
			t.Fatalf("list = %+v, want the two tokens of the account, newest first", list.Tokens)
		}
		if !list.APITokensEnabled || !list.APITokenWritesEnabled || list.RotationOverlapSeconds == nil || *list.RotationOverlapSeconds != 3600 {
			t.Errorf("list flags = %+v, want tokens and writes on and a 3600 second overlap", list)
		}
		if strings.Contains(rec.Body.String(), "secret") || strings.Contains(rec.Body.String(), first.Secret) {
			t.Errorf("the list carries a secret: %s", rec.Body)
		}
		// The same ordering rule as the personal list: newest first.
		mine, _ := f.listTokens(t, cookie)
		if len(mine.Tokens) != 1 || mine.Tokens[0].Name != "mine" {
			t.Errorf("personal list = %+v, want only the admin's own token", mine.Tokens)
		}
	})

	t.Run("rotate answers a new secret and keeps the old one for the overlap", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		id := f.addServiceAccount(t, "deploy-bot", "")
		c := f.mustCreateSAToken(t, cookie, csrf, id, `{"name":"ci"}`)
		var before []byte
		if err := f.st.Read.QueryRow(`SELECT hash FROM api_tokens WHERE id = ?`, c.Token.ID).Scan(&before); err != nil {
			t.Fatal(err)
		}

		rec := f.rotateSAToken(t, cookie, csrf, id, c.Token.ID, `{}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("rotate: %d %s", rec.Code, rec.Body)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", cc)
		}
		var r tokenRotatedResp
		if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(r.Secret, "tps_") || r.Secret == c.Secret || r.PreviousUntil == nil || r.Token.ID != c.Token.ID {
			t.Errorf("rotated = %+v, want a new tps_ secret, the same token and previousUntil", r)
		}
		var hash, prev []byte
		if err := f.st.Read.QueryRow(`SELECT hash, prev_hash FROM api_tokens WHERE id = ?`, c.Token.ID).Scan(&hash, &prev); err != nil {
			t.Fatal(err)
		}
		if bytes.Equal(hash, before) || !bytes.Equal(prev, before) {
			t.Errorf("hash %x prev_hash %x, want the old hash %x kept as prev_hash", hash, prev, before)
		}
		rows := f.audits(t, "token.rotated")
		if len(rows) != 1 || rows[0].ActorID != "id-admin" {
			t.Fatalf("token.rotated rows = %+v, want one by the admin", rows)
		}
		if d := f.auditDetails(t, "token.rotated"); d[0]["owner_kind"] != "service" {
			t.Errorf("details = %v, want owner_kind service", d)
		}
	})

	t.Run("revoke answers 204 once and 404 after, with one audit row", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		id := f.addServiceAccount(t, "deploy-bot", "")
		c := f.mustCreateSAToken(t, cookie, csrf, id, `{"name":"ci"}`)

		if rec := f.revokeSAToken(t, cookie, csrf, id, c.Token.ID); rec.Code != http.StatusNoContent {
			t.Fatalf("revoke: %d %s, want 204", rec.Code, rec.Body)
		}
		rec := f.revokeSAToken(t, cookie, csrf, id, c.Token.ID)
		if rec.Code != http.StatusNotFound || problemType(t, rec) != "token_not_found" {
			t.Errorf("second revoke: %d %s, want 404 token_not_found", rec.Code, rec.Body)
		}
		rows := f.audits(t, "token.revoked")
		if len(rows) != 1 || rows[0].ActorID != "id-admin" {
			t.Fatalf("token.revoked rows = %+v, want exactly one by the admin", rows)
		}
		if d := f.auditDetails(t, "token.revoked"); d[0]["owner_kind"] != "service" {
			t.Errorf("details = %v, want owner_kind service", d)
		}
		if list, _ := f.listSATokens(t, cookie, id); len(list.Tokens) != 0 {
			t.Errorf("list after revoke = %+v, want none", list.Tokens)
		}
	})
}

// saTokenRoutes are the four routes for one account and one token.
func saTokenRoutes(id, tokenID string) []struct{ method, path, body string } {
	return []struct{ method, path, body string }{
		{http.MethodGet, saTokensPath(id), ""},
		{http.MethodPost, saTokensPath(id), `{"name":"x"}`},
		{http.MethodPost, saTokensPath(id) + "/" + tokenID + "/rotate", `{}`},
		{http.MethodDelete, saTokensPath(id) + "/" + tokenID, ""},
	}
}

func TestServiceAccountTokenRoutesRefuse(t *testing.T) {
	t.Parallel()

	t.Run("a person's ID and an unknown ID are 404 on all four routes and mint nothing", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		human := f.addUser(t, "alice", false)
		// A token of the person's own, so a token ID is real but its owner is the wrong kind.
		aliceCookie, aliceCSRF := f.signIn(t, "alice", false)
		own := f.createToken(t, aliceCookie, aliceCSRF, `{"name":"mine"}`)
		var theirs tokenCreatedResp
		if err := json.Unmarshal(own.Body.Bytes(), &theirs); err != nil {
			t.Fatal(err)
		}
		before := f.tokenRowCount(t)
		for _, id := range []string{human, "id-admin", "no-such-account"} {
			for _, r := range saTokenRoutes(id, theirs.Token.ID) {
				rec := f.saCall(t, cookie, csrf, r.method, r.path, r.body)
				if rec.Code != http.StatusNotFound || problemType(t, rec) != "service_account_not_found" {
					t.Errorf("%s %s: %d %s, want 404 service_account_not_found", r.method, r.path, rec.Code, rec.Body)
				}
			}
		}
		// A write create and rotate for a person spend no password attempt and mint nothing.
		for _, id := range []string{human, "no-such-account"} {
			rec := f.createSAToken(t, cookie, csrf, id, writeBody("w", goodPassword))
			if rec.Code != http.StatusNotFound || problemType(t, rec) != "service_account_not_found" {
				t.Errorf("write create for %s: %d %s, want 404 service_account_not_found", id, rec.Code, rec.Body)
			}
		}
		if n := f.tokenRowCount(t); n != before {
			t.Errorf("%d token rows, want %d: a refused route changed the tokens", n, before)
		}
		if rows := f.audits(t, "token.created"); len(rows) != 1 {
			t.Errorf("token.created rows = %+v, want only the person's own", rows)
		}
		if rows := f.audits(t, "token.revoked"); len(rows) != 0 {
			t.Errorf("token.revoked rows = %+v, want none: the person's token survived", rows)
		}
		if list, _ := f.listTokens(t, aliceCookie); len(list.Tokens) != 1 {
			t.Errorf("the person's list = %+v, want the one token still there", list.Tokens)
		}
	})

	t.Run("another owner's token is 404 token_not_found", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		id := f.addServiceAccount(t, "deploy-bot", "")
		other := f.addServiceAccount(t, "other-bot", "")
		theirs := f.mustCreateSAToken(t, cookie, csrf, other, `{"name":"theirs"}`)
		mine := f.createToken(t, cookie, csrf, `{"name":"personal"}`)
		var own tokenCreatedResp
		if err := json.Unmarshal(mine.Body.Bytes(), &own); err != nil {
			t.Fatal(err)
		}
		for _, tok := range []string{theirs.Token.ID, own.Token.ID, "no-such-token"} {
			for _, rec := range []*httptest.ResponseRecorder{
				f.rotateSAToken(t, cookie, csrf, id, tok, `{}`),
				f.revokeSAToken(t, cookie, csrf, id, tok),
			} {
				if rec.Code != http.StatusNotFound || problemType(t, rec) != "token_not_found" {
					t.Errorf("token %s: %d %s, want 404 token_not_found", tok, rec.Code, rec.Body)
				}
			}
		}
		if rows := f.audits(t, "token.rotated"); len(rows) != 0 {
			t.Errorf("token.rotated rows = %+v, want none", rows)
		}
		if rows := f.audits(t, "token.revoked"); len(rows) != 0 {
			t.Errorf("token.revoked rows = %+v, want none", rows)
		}
	})

	t.Run("a disabled account refuses create and rotate and still lists and revokes", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		id := f.addServiceAccount(t, "deploy-bot", "")
		c := f.mustCreateSAToken(t, cookie, csrf, id, `{"name":"ci"}`)
		if rec := f.saCall(t, cookie, csrf, http.MethodPost, "/api/service-accounts/"+id+"/disable", ""); rec.Code != http.StatusOK {
			t.Fatalf("disable: %d %s", rec.Code, rec.Body)
		}
		before := f.tokenRowCount(t)
		for name, rec := range map[string]*httptest.ResponseRecorder{
			"create":       f.createSAToken(t, cookie, csrf, id, `{"name":"two"}`),
			"write create": f.createSAToken(t, cookie, csrf, id, writeBody("w", "not the password")),
			"rotate":       f.rotateSAToken(t, cookie, csrf, id, c.Token.ID, `{}`),
		} {
			if rec.Code != http.StatusConflict || problemType(t, rec) != "service_account_disabled" {
				t.Errorf("%s: %d %s, want 409 service_account_disabled", name, rec.Code, rec.Body)
			}
		}
		if n := f.tokenRowCount(t); n != before {
			t.Errorf("%d token rows, want %d", n, before)
		}
		if list, _ := f.listSATokens(t, cookie, id); len(list.Tokens) != 1 {
			t.Errorf("list = %+v, want the one token", list.Tokens)
		}
		if rec := f.revokeSAToken(t, cookie, csrf, id, c.Token.ID); rec.Code != http.StatusNoContent {
			t.Errorf("revoke on a disabled account: %d %s, want 204", rec.Code, rec.Body)
		}
	})

	t.Run("tokens off refuses create and rotate and still revokes", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		id := f.addServiceAccount(t, "deploy-bot", "")
		c := f.mustCreateSAToken(t, cookie, csrf, id, `{"name":"ci"}`)
		f.inst.ApplyAPITokens(false)
		for name, rec := range map[string]*httptest.ResponseRecorder{
			"create": f.createSAToken(t, cookie, csrf, id, `{"name":"two"}`),
			"rotate": f.rotateSAToken(t, cookie, csrf, id, c.Token.ID, `{}`),
		} {
			if rec.Code != http.StatusConflict || problemType(t, rec) != "api_tokens_disabled" {
				t.Errorf("%s while off: %d %s, want 409 api_tokens_disabled", name, rec.Code, rec.Body)
			}
		}
		if list, _ := f.listSATokens(t, cookie, id); list.APITokensEnabled || len(list.Tokens) != 1 {
			t.Errorf("list while off = %+v, want the one row and apiTokensEnabled false", list)
		}
		if rec := f.revokeSAToken(t, cookie, csrf, id, c.Token.ID); rec.Code != http.StatusNoContent {
			t.Errorf("revoke while off: %d %s, want 204", rec.Code, rec.Body)
		}
	})

	t.Run("only an instance admin with the CSRF header reaches the routes", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		id := f.addServiceAccount(t, "deploy-bot", "")
		f.addAllEnvAdmin(t, "envadmin")
		f.addUser(t, "plain", false)
		adminCookie, adminCSRF := f.signIn(t, "admin", false)
		c := f.mustCreateSAToken(t, adminCookie, adminCSRF, id, `{"name":"ci"}`)
		before := f.tokenRowCount(t)

		for _, who := range []string{"envadmin", "plain"} {
			cookie, csrf := f.signIn(t, who, false)
			for _, r := range saTokenRoutes(id, c.Token.ID) {
				if rec := f.saCall(t, cookie, csrf, r.method, r.path, r.body); rec.Code != http.StatusForbidden {
					t.Errorf("%s: %s %s: %d %s, want 403", who, r.method, r.path, rec.Code, rec.Body)
				}
			}
		}
		for _, r := range saTokenRoutes(id, c.Token.ID) {
			if rec := f.saCall(t, "", "", r.method, r.path, r.body); rec.Code != http.StatusUnauthorized {
				t.Errorf("anonymous: %s %s: %d %s, want 401", r.method, r.path, rec.Code, rec.Body)
			}
			if r.method == http.MethodGet {
				continue
			}
			if rec := f.saCall(t, adminCookie, "", r.method, r.path, r.body); rec.Code != http.StatusForbidden {
				t.Errorf("no CSRF: %s %s: %d %s, want 403", r.method, r.path, rec.Code, rec.Body)
			}
		}
		if n := f.tokenRowCount(t); n != before {
			t.Errorf("%d token rows, want %d: a refused call changed the tokens", n, before)
		}
		if list, _ := f.listSATokens(t, adminCookie, id); len(list.Tokens) != 1 {
			t.Errorf("list = %+v, want the one token untouched", list.Tokens)
		}
	})

	t.Run("a bearer token gets 403 session_required on every route", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		id := f.addServiceAccount(t, "deploy-bot", "")
		c := f.mustCreateSAToken(t, cookie, csrf, id, `{"name":"ci"}`)
		mine := f.createToken(t, cookie, csrf, writeBody("admin-write", goodPassword))
		var own tokenCreatedResp
		if err := json.Unmarshal(mine.Body.Bytes(), &own); err != nil {
			t.Fatal(err)
		}
		before := f.tokenRowCount(t)
		// The admin's own read-write token and the service account's token alike.
		for _, secret := range []string{own.Secret, c.Secret} {
			for _, r := range saTokenRoutes(id, c.Token.ID) {
				rec := f.call(t, authReq{method: r.method, path: r.path, body: r.body, headers: map[string]string{"Authorization": "Bearer " + secret}})
				if rec.Code != http.StatusForbidden || problemType(t, rec) != "session_required" {
					t.Errorf("bearer on %s %s: %d %s, want 403 session_required", r.method, r.path, rec.Code, rec.Body)
				}
			}
		}
		if n := f.tokenRowCount(t); n != before {
			t.Errorf("%d token rows, want %d: a bearer minted or revoked a token", n, before)
		}
	})
}

func TestServiceAccountWriteTokenAsksTheAdminsPassword(t *testing.T) {
	t.Parallel()

	withLimiter := func(f *authFixture, burst int) {
		f.pwLimiter = auth.NewIPLimiter(time.Minute, burst, 10*time.Minute, f.clk.now)
		f.h = f.build(t)
	}
	wrongPassword := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		if rec.Code != http.StatusUnprocessableEntity || problemType(t, rec) != "validation_failed" ||
			fieldProblems(t, rec) != "body.currentPassword current_password_incorrect" {
			t.Fatalf("answer = %d %s, want 422 current_password_incorrect on body.currentPassword", rec.Code, rec.Body)
		}
	}

	t.Run("the right password makes a write token that acts as the account", func(t *testing.T) {
		t.Parallel()
		f, _ := dashEnv(t, dockertest.FakeConfig{Hostname: "node-1"})
		cookie, csrf := f.signIn(t, "admin", false)
		id := f.addServiceAccount(t, "deploy-bot", "")
		c := f.mustCreateSAToken(t, cookie, csrf, id, writeBody("ci", goodPassword))
		if c.Token.Mode != "write" || !strings.HasPrefix(c.Secret, "tps_") {
			t.Fatalf("token = %+v, want a write tps_ token", c)
		}
		if got := f.bearerCancel(t, c.Secret); got.code != http.StatusNotFound || got.typ != "pull_not_found" {
			t.Errorf("write token on a Write route = %d %s, want 404 pull_not_found: %s", got.code, got.typ, got.body)
		}
	})

	t.Run("a wrong or empty password is 422 and mints nothing", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		id := f.addServiceAccount(t, "deploy-bot", "")
		wrongPassword(t, f.createSAToken(t, cookie, csrf, id, writeBody("ci", "not the password")))
		wrongPassword(t, f.createSAToken(t, cookie, csrf, id, writeBody("ci", "")))
		wrongPassword(t, f.createSAToken(t, cookie, csrf, id, `{"name":"ci","mode":"write"}`))
		if n := f.tokenRowCount(t); n != 0 {
			t.Errorf("%d token rows after refused passwords, want 0", n)
		}
		rows := f.audits(t, "token.created")
		if len(rows) != 3 || rows[0].Result != "failure" || rows[0].Reason != "current_password_incorrect" || rows[0].ActorID != "id-admin" {
			t.Errorf("audit rows = %+v, want failures current_password_incorrect by the admin", rows)
		}
		// Each refused attempt says whose token it was for, and holds nothing secret.
		for _, d := range f.auditDetailsOf(t, "token.created") {
			if d != `{"owner_id":"`+id+`","owner_kind":"service"}` {
				t.Errorf("token.created failure details = %s, want owner_id and owner_kind service only", d)
			}
		}
		// The account's own ID is no password owner: it has none, so the admin's password is the only one that works.
		if rec := f.createSAToken(t, cookie, csrf, id, writeBody("ci", goodPassword)); rec.Code != http.StatusCreated {
			t.Errorf("the admin's password = %d %s, want 201", rec.Code, rec.Body)
		}
	})

	t.Run("a read create and a read rotate never ask", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		withLimiter(f, 1)
		cookie, csrf := f.signIn(t, "admin", false)
		id := f.addServiceAccount(t, "deploy-bot", "")
		c := f.mustCreateSAToken(t, cookie, csrf, id, `{"name":"a","mode":"read","currentPassword":"definitely not the password"}`)
		if rec := f.rotateSAToken(t, cookie, csrf, id, c.Token.ID, `{"currentPassword":"nope"}`); rec.Code != http.StatusOK {
			t.Errorf("read rotate = %d %s, want 200", rec.Code, rec.Body)
		}
		// The budget of one attempt is untouched.
		if rec := f.createSAToken(t, cookie, csrf, id, writeBody("w", goodPassword)); rec.Code != http.StatusCreated {
			t.Errorf("write create after read calls = %d %s, want 201 (budget untouched)", rec.Code, rec.Body)
		}
	})

	t.Run("a validation failure spends no password attempt", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		withLimiter(f, 2)
		cookie, csrf := f.signIn(t, "admin", false)
		id := f.addServiceAccount(t, "deploy-bot", "")
		past := f.clk.now().Add(-time.Hour).Format(time.RFC3339)
		// The correct password is sent every time: were it checked first, the budget of two would be gone.
		for range 3 {
			for name, body := range map[string]string{
				"empty name":     `{"name":"   ","mode":"write","currentPassword":"` + goodPassword + `"}`,
				"expiry in past": `{"name":"ci","mode":"write","expiresAt":"` + past + `","currentPassword":"` + goodPassword + `"}`,
			} {
				if rec := f.createSAToken(t, cookie, csrf, id, body); rec.Code != http.StatusUnprocessableEntity || strings.Contains(rec.Body.String(), "current_password") {
					t.Fatalf("%s = %d %s, want 422 for the field and no 429", name, rec.Code, rec.Body)
				}
			}
		}
		if rows := f.audits(t, "token.created"); len(rows) != 0 {
			t.Errorf("token.created rows = %+v, want none: a refused request writes no password attempt", rows)
		}
		for _, name := range []string{"one", "two"} {
			if rec := f.createSAToken(t, cookie, csrf, id, writeBody(name, goodPassword)); rec.Code != http.StatusCreated {
				t.Fatalf("valid write create %s = %d %s, want 201 (budget untouched)", name, rec.Code, rec.Body)
			}
		}
		if rec := f.createSAToken(t, cookie, csrf, id, writeBody("three", goodPassword)); rec.Code != http.StatusTooManyRequests {
			t.Fatalf("third valid write create = %d %s, want 429", rec.Code, rec.Body)
		}
	})

	// Leaving expiresAt out keeps the stored expiry, and one that has passed is refused before the
	// password is looked at, so the admin's wrong password costs nothing (D-16).
	t.Run("an expired token with expiresAt omitted spends no password attempt", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		id := f.addServiceAccount(t, "deploy-bot", "")
		body, err := json.Marshal(map[string]any{
			"name": "ci", "mode": "write", "currentPassword": goodPassword,
			"expiresAt": f.clk.now().Add(time.Hour).Format(time.RFC3339),
		})
		if err != nil {
			t.Fatal(err)
		}
		live := f.mustCreateSAToken(t, cookie, csrf, id, string(body))
		withLimiter(f, 2)
		// Age the row rather than the shared fake clock: the token expired an hour ago.
		if _, err := f.st.Write.Exec(`UPDATE api_tokens SET expires_at = expires_at - ?`, int64(2*time.Hour)); err != nil {
			t.Fatal(err)
		}
		for _, pw := range []string{"wrong-password-1", "wrong-password-2", goodPassword} {
			rec := f.rotateSAToken(t, cookie, csrf, id, live.Token.ID, fmt.Sprintf(`{"currentPassword":%q}`, pw))
			if rec.Code != http.StatusUnprocessableEntity || problemType(t, rec) != "invalid_token_expiry" {
				t.Fatalf("expired keep-expiry rotation with %q = %d %s, want 422 invalid_token_expiry", pw, rec.Code, rec.Body)
			}
		}
		if rows := f.audits(t, "token.rotated"); len(rows) != 0 {
			t.Errorf("token.rotated rows = %+v, want none: a refused request writes no password attempt", rows)
		}
		// The budget is whole: two correct attempts go through and only the third is limited.
		for i := range 2 {
			if rec := f.rotateSAToken(t, cookie, csrf, id, live.Token.ID, `{"expiresAt":null,"currentPassword":"`+goodPassword+`"}`); rec.Code != http.StatusOK {
				t.Fatalf("correct rotation %d = %d %s, want 200 (budget untouched)", i+1, rec.Code, rec.Body)
			}
		}
		if rec := f.rotateSAToken(t, cookie, csrf, id, live.Token.ID, `{"expiresAt":null,"currentPassword":"`+goodPassword+`"}`); rec.Code != http.StatusTooManyRequests {
			t.Fatalf("third correct rotation = %d %s, want 429", rec.Code, rec.Body)
		}
	})

	t.Run("a live token with expiresAt omitted rotates and keeps its expiry", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		id := f.addServiceAccount(t, "deploy-bot", "")
		body, err := json.Marshal(map[string]any{
			"name": "ci", "mode": "write", "currentPassword": goodPassword,
			"expiresAt": f.clk.now().Add(time.Hour).Format(time.RFC3339),
		})
		if err != nil {
			t.Fatal(err)
		}
		live := f.mustCreateSAToken(t, cookie, csrf, id, string(body))
		rec := f.rotateSAToken(t, cookie, csrf, id, live.Token.ID, `{"currentPassword":"`+goodPassword+`"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("live keep-expiry rotation = %d %s, want 200", rec.Code, rec.Body)
		}
		var out tokenRotatedResp
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if live.Token.ExpiresAt == nil || out.Token.ExpiresAt == nil || *out.Token.ExpiresAt != *live.Token.ExpiresAt {
			t.Errorf("kept expiry = %v, want %v", out.Token.ExpiresAt, live.Token.ExpiresAt)
		}
	})

	t.Run("the limiter is shared with the admin's password change", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		withLimiter(f, 5)
		cookie, csrf := f.signIn(t, "admin", false)
		id := f.addServiceAccount(t, "deploy-bot", "")
		for i := range 5 {
			if rec := f.changePassword(t, cookie, csrf, "not the password", newGoodPassword); rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("change %d = %d, want 422: %s", i+1, rec.Code, rec.Body)
			}
		}
		rec := f.createSAToken(t, cookie, csrf, id, writeBody("ci", goodPassword))
		if rec.Code != http.StatusTooManyRequests || problemType(t, rec) != "rate_limited" {
			t.Fatalf("write create = %d %s, want 429 rate_limited", rec.Code, rec.Body)
		}
		rows := f.audits(t, "token.created")
		if len(rows) != 1 || rows[0].Result != "denied" || rows[0].Reason != "rate_limited" || rows[0].ActorID != "id-admin" {
			t.Errorf("audit rows = %+v, want one denied rate_limited by the admin", rows)
		}
		if n := f.tokenRowCount(t); n != 0 {
			t.Errorf("%d token rows after a limited attempt, want 0", n)
		}
		// And the other way round: write creates spend the budget a password change needs.
		f2 := newAuthFixture(t, config.Config{})
		withLimiter(f2, 3)
		cookie2, csrf2 := f2.signIn(t, "admin", false)
		id2 := f2.addServiceAccount(t, "deploy-bot", "")
		for range 3 {
			wrongPassword(t, f2.createSAToken(t, cookie2, csrf2, id2, writeBody("ci", "not the password")))
		}
		if rec := f2.changePassword(t, cookie2, csrf2, goodPassword, newGoodPassword); rec.Code != http.StatusTooManyRequests {
			t.Errorf("password change after three wrong write creates = %d %s, want 429", rec.Code, rec.Body)
		}
	})

	t.Run("writes off is 409 before any password check", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		withLimiter(f, 1)
		cookie, csrf := f.signIn(t, "admin", false)
		id := f.addServiceAccount(t, "deploy-bot", "")
		read := f.mustCreateSAToken(t, cookie, csrf, id, `{"name":"ro"}`)
		f.inst.ApplyAPITokenWrites(false)
		rec := f.createSAToken(t, cookie, csrf, id, writeBody("w", "not the password"))
		if rec.Code != http.StatusConflict || problemType(t, rec) != "api_writes_disabled" {
			t.Fatalf("write create while writes are off = %d %s, want 409 api_writes_disabled", rec.Code, rec.Body)
		}
		if rows := f.audits(t, "token.created"); len(rows) != 1 {
			t.Errorf("token.created rows = %+v, want only the read create", rows)
		}
		if rec := f.rotateSAToken(t, cookie, csrf, id, read.Token.ID, `{}`); rec.Code != http.StatusOK {
			t.Errorf("read rotate while writes are off = %d %s, want 200", rec.Code, rec.Body)
		}
		// Nothing spent the budget of one attempt.
		f.inst.ApplyAPITokenWrites(true)
		if rec := f.createSAToken(t, cookie, csrf, id, writeBody("w", goodPassword)); rec.Code != http.StatusCreated {
			t.Errorf("write create once writes are on = %d %s, want 201", rec.Code, rec.Body)
		}
	})

	t.Run("a write rotate follows the same rules", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		withLimiter(f, 3)
		cookie, csrf := f.signIn(t, "admin", false)
		id := f.addServiceAccount(t, "deploy-bot", "")
		c := f.mustCreateSAToken(t, cookie, csrf, id, writeBody("ci", goodPassword))

		// The mode comes from the stored token, so a body that claims nothing still asks.
		wrongPassword(t, f.rotateSAToken(t, cookie, csrf, id, c.Token.ID, `{}`))
		wrongPassword(t, f.rotateSAToken(t, cookie, csrf, id, c.Token.ID, `{"currentPassword":"not the password"}`))
		rows := f.audits(t, "token.rotated")
		if len(rows) != 2 || rows[0].Result != "failure" || rows[0].Reason != "current_password_incorrect" {
			t.Fatalf("token.rotated rows = %+v, want two failures", rows)
		}
		// The budget of three is spent by the create and two wrong rotates; the next is limited, never silently allowed.
		if rec := f.rotateSAToken(t, cookie, csrf, id, c.Token.ID, `{"currentPassword":"`+goodPassword+`"}`); rec.Code != http.StatusTooManyRequests || problemType(t, rec) != "rate_limited" {
			t.Fatalf("rotate over the budget = %d %s, want 429 rate_limited", rec.Code, rec.Body)
		}
		// The failures and the limited attempt all name the account, and nothing else.
		details := f.auditDetailsOf(t, "token.rotated")
		if len(details) != 3 {
			t.Fatalf("token.rotated rows = %d, want 3 (two failures and one limited)", len(details))
		}
		for _, d := range details {
			if d != `{"owner_id":"`+id+`","owner_kind":"service"}` {
				t.Errorf("token.rotated refusal details = %s, want owner_id and owner_kind service only", d)
			}
		}
		f.clk.t = f.clk.t.Add(time.Minute)
		rec := f.rotateSAToken(t, cookie, csrf, id, c.Token.ID, `{"currentPassword":"`+goodPassword+`"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("rotate with the admin's password = %d %s, want 200", rec.Code, rec.Body)
		}
		var r tokenRotatedResp
		if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil || !strings.HasPrefix(r.Secret, "tps_") {
			t.Fatalf("rotated = %+v %v, want a tps_ secret", r, err)
		}

		// Writes off: 409 before the password, an expiry in the past: 422 before the password.
		past := f.clk.now().Add(-time.Hour).Format(time.RFC3339)
		spent := len(f.audits(t, "token.rotated"))
		if rec := f.rotateSAToken(t, cookie, csrf, id, c.Token.ID, `{"expiresAt":"`+past+`","currentPassword":"`+goodPassword+`"}`); rec.Code != http.StatusUnprocessableEntity || problemType(t, rec) != "invalid_token_expiry" {
			t.Errorf("rotate with a past expiry = %d %s, want 422 invalid_token_expiry", rec.Code, rec.Body)
		}
		f.inst.ApplyAPITokenWrites(false)
		if rec := f.rotateSAToken(t, cookie, csrf, id, c.Token.ID, `{"currentPassword":"not the password"}`); rec.Code != http.StatusConflict || problemType(t, rec) != "api_writes_disabled" {
			t.Errorf("rotate while writes are off = %d %s, want 409 api_writes_disabled", rec.Code, rec.Body)
		}
		if got := len(f.audits(t, "token.rotated")); got != spent {
			t.Errorf("token.rotated rows = %d, want %d: a refused request is no password attempt", got, spent)
		}
	})
}

// auditDetailsOf is the details JSON of every entry of one action, oldest first.
func (f *authFixture) auditDetailsOf(t *testing.T, action string) []string {
	t.Helper()
	rows, err := f.st.Read.Query(`SELECT details FROM audit_log WHERE action = ? ORDER BY seq`, action)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}
