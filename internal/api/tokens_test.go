// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/config"
)

// The personal-token management routes (plan 40-09, D-15, D-16, TOK-02 to TOK-04).

// secretShape is a whole personal-token secret: the prefix and the 49 characters after it. The hint
// ("tpu_" then an ellipsis and four characters) does not match.
var secretShape = regexp.MustCompile(`tpu_[A-Za-z0-9_-]{20,}`)

type tokenResp struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	Hint       string  `json:"hint"`
	Mode       string  `json:"mode"`
	EnvScope   string  `json:"envScope"`
	CreatedAt  string  `json:"createdAt"`
	ExpiresAt  *string `json:"expiresAt"`
	LastUsedAt *string `json:"lastUsedAt"`
	LastUsedIP *string `json:"lastUsedIp"`
	Expired    bool    `json:"expired"`
}

type tokenListResp struct {
	Tokens           []tokenResp `json:"tokens"`
	APITokensEnabled bool        `json:"apiTokensEnabled"`
}

type tokenCreatedResp struct {
	Token  tokenResp `json:"token"`
	Secret string    `json:"secret"`
}

func (f *authFixture) createToken(t *testing.T, cookie, csrf, body string) *httptest.ResponseRecorder {
	t.Helper()
	return f.call(t, authReq{method: http.MethodPost, path: "/api/me/tokens", body: body, cookie: cookie, csrf: csrf})
}

func (f *authFixture) listTokens(t *testing.T, cookie string) (tokenListResp, *httptest.ResponseRecorder) {
	t.Helper()
	rec := f.call(t, authReq{method: http.MethodGet, path: "/api/me/tokens", cookie: cookie})
	if rec.Code != http.StatusOK {
		t.Fatalf("list tokens: %d %s", rec.Code, rec.Body)
	}
	var out tokenListResp
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("not a token list: %v: %s", err, rec.Body)
	}
	return out, rec
}

func (f *authFixture) revokeToken(t *testing.T, cookie, csrf, id string) *httptest.ResponseRecorder {
	t.Helper()
	return f.call(t, authReq{method: http.MethodDelete, path: "/api/me/tokens/" + id, cookie: cookie, csrf: csrf})
}

func TestTokensAPI(t *testing.T) {
	t.Parallel()

	t.Run("create then list", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)

		rec := f.createToken(t, cookie, csrf, `{"name":"Homepage","expiresAt":null}`)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create: %d %s", rec.Code, rec.Body)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("create Cache-Control = %q, want no-store", cc)
		}
		var created tokenCreatedResp
		if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
			t.Fatal(err)
		}
		if len(created.Secret) != 53 || !strings.HasPrefix(created.Secret, "tpu_") {
			t.Fatalf("secret has %d characters and prefix %q, want 53 starting tpu_", len(created.Secret), created.Secret[:min(4, len(created.Secret))])
		}

		list, lrec := f.listTokens(t, cookie)
		if cc := lrec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("list Cache-Control = %q, want no-store", cc)
		}
		if len(list.Tokens) != 1 {
			t.Fatalf("listed %d tokens, want 1: %s", len(list.Tokens), lrec.Body)
		}
		row := list.Tokens[0]
		if row.Name != "Homepage" || row.Mode != "read" || row.EnvScope != "all" || row.ExpiresAt != nil || row.ID != created.Token.ID {
			t.Errorf("row = %+v, want Homepage, read, all, no expiry, id %s", row, created.Token.ID)
		}
		if !strings.HasSuffix(row.Hint, created.Secret[len(created.Secret)-4:]) {
			t.Errorf("hint %q does not end in the secret's last 4 characters", row.Hint)
		}
		if !list.APITokensEnabled {
			t.Error("apiTokensEnabled = false, want true")
		}
		if strings.Contains(lrec.Body.String(), created.Secret) {
			t.Error("the list body contains the secret")
		}
	})

	t.Run("empty list", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, _ := f.signIn(t, "admin", false)
		list, rec := f.listTokens(t, cookie)
		if len(list.Tokens) != 0 || !list.APITokensEnabled {
			t.Errorf("list = %+v, want no tokens and apiTokensEnabled", list)
		}
		if !strings.Contains(rec.Body.String(), `"tokens":[]`) {
			t.Errorf("body %s, want tokens as an empty array, not null", rec.Body)
		}
	})

	t.Run("never used", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		if rec := f.createToken(t, cookie, csrf, `{"name":"Fresh"}`); rec.Code != http.StatusCreated {
			t.Fatalf("create: %d %s", rec.Code, rec.Body)
		}
		_, rec := f.listTokens(t, cookie)
		var raw struct {
			Tokens []map[string]json.RawMessage `json:"tokens"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil || len(raw.Tokens) != 1 {
			t.Fatalf("list: %v %s", err, rec.Body)
		}
		for _, k := range []string{"lastUsedAt", "lastUsedIp", "expiresAt"} {
			if _, ok := raw.Tokens[0][k]; ok {
				t.Errorf("a never-used, never-expiring token has a %s key: %s", k, rec.Body)
			}
		}
	})

	t.Run("name rules", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		for _, name := range []string{"", "   ", strings.Repeat("a", 65), strings.Repeat("é", 65)} {
			rec := f.createToken(t, cookie, csrf, fmt.Sprintf(`{"name":%q}`, name))
			if rec.Code != http.StatusUnprocessableEntity {
				t.Errorf("name %q: %d %s, want 422", name, rec.Code, rec.Body)
			}
			if name != "" && problemType(t, rec) != "invalid_token_name" {
				t.Errorf("name %q: problem %q, want invalid_token_name", name, problemType(t, rec))
			}
		}
		if rec := f.createToken(t, cookie, csrf, fmt.Sprintf(`{"name":%q}`, strings.Repeat("é", 64))); rec.Code != http.StatusCreated {
			t.Errorf("64 code points: %d %s, want 201", rec.Code, rec.Body)
		}
		if rec := f.createToken(t, cookie, csrf, `{"name":"Homepage"}`); rec.Code != http.StatusCreated {
			t.Fatalf("create: %d %s", rec.Code, rec.Body)
		}
		rec := f.createToken(t, cookie, csrf, `{"name":"Homepage"}`)
		if rec.Code != http.StatusConflict || problemType(t, rec) != "token_name_taken" {
			t.Errorf("duplicate: %d %s, want 409 token_name_taken", rec.Code, rec.Body)
		}
		if list, _ := f.listTokens(t, cookie); len(list.Tokens) != 2 {
			t.Errorf("%d tokens after the refusals, want 2", len(list.Tokens))
		}
	})

	t.Run("expiry rules", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		now := f.clk.now()
		far := now.AddDate(100, 1, 0).Format(time.RFC3339)
		for _, at := range []string{now.Format(time.RFC3339), now.Add(-time.Hour).Format(time.RFC3339), far, "3000-01-01T00:00:00Z"} {
			rec := f.createToken(t, cookie, csrf, fmt.Sprintf(`{"name":"Late","expiresAt":%q}`, at))
			if rec.Code != http.StatusUnprocessableEntity || problemType(t, rec) != "invalid_token_expiry" {
				t.Errorf("expiry %s: %d %s, want 422 invalid_token_expiry", at, rec.Code, rec.Body)
			}
		}
		want := now.Add(24 * time.Hour).UTC()
		rec := f.createToken(t, cookie, csrf, fmt.Sprintf(`{"name":"Soon","expiresAt":%q}`, want.Format(time.RFC3339)))
		if rec.Code != http.StatusCreated {
			t.Fatalf("a day ahead: %d %s", rec.Code, rec.Body)
		}
		var created tokenCreatedResp
		if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
			t.Fatal(err)
		}
		if created.Token.ExpiresAt == nil {
			t.Fatalf("no expiresAt in %s", rec.Body)
		}
		if got, err := time.Parse(time.RFC3339, *created.Token.ExpiresAt); err != nil || !got.Equal(want) {
			t.Errorf("expiresAt = %v (%v), want %v", got, err, want)
		}
		list, _ := f.listTokens(t, cookie)
		if len(list.Tokens) != 1 || list.Tokens[0].Expired {
			t.Errorf("list = %+v, want one unexpired token", list)
		}
		f.clk.t = want.Add(time.Second)
		cookie2, _ := f.signIn(t, "admin", false)
		list, _ = f.listTokens(t, cookie2)
		if len(list.Tokens) != 1 || !list.Tokens[0].Expired {
			t.Errorf("after the expiry: %+v, want the token listed as expired", list)
		}
	})

	t.Run("limit", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		for i := range 50 {
			if rec := f.createToken(t, cookie, csrf, fmt.Sprintf(`{"name":"t%d"}`, i)); rec.Code != http.StatusCreated {
				t.Fatalf("create %d: %d %s", i, rec.Code, rec.Body)
			}
		}
		rec := f.createToken(t, cookie, csrf, `{"name":"one-too-many"}`)
		if rec.Code != http.StatusConflict || problemType(t, rec) != "token_limit" || !strings.Contains(rec.Body.String(), "50") {
			t.Errorf("51st: %d %s, want 409 token_limit naming 50", rec.Code, rec.Body)
		}
		if list, _ := f.listTokens(t, cookie); len(list.Tokens) != 50 {
			t.Errorf("%d tokens, want 50", len(list.Tokens))
		}
	})

	t.Run("switch off", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		rec := f.createToken(t, cookie, csrf, `{"name":"Before"}`)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create: %d %s", rec.Code, rec.Body)
		}
		var created tokenCreatedResp
		if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
			t.Fatal(err)
		}
		f.inst.ApplyAPITokens(false)
		rec = f.createToken(t, cookie, csrf, `{"name":"After"}`)
		if rec.Code != http.StatusConflict || problemType(t, rec) != "api_tokens_disabled" {
			t.Errorf("create while off: %d %s, want 409 api_tokens_disabled", rec.Code, rec.Body)
		}
		list, _ := f.listTokens(t, cookie)
		if list.APITokensEnabled || len(list.Tokens) != 1 {
			t.Errorf("list while off = %+v, want the one row and apiTokensEnabled false", list)
		}
		if rec := f.revokeToken(t, cookie, csrf, created.Token.ID); rec.Code != http.StatusNoContent {
			t.Errorf("revoke while off: %d %s, want 204", rec.Code, rec.Body)
		}
	})

	t.Run("revoke", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		f.addUser(t, "alice", false)
		aliceCookie, aliceCSRF := f.signIn(t, "alice", false)
		mine := f.createToken(t, cookie, csrf, `{"name":"Mine"}`)
		theirs := f.createToken(t, aliceCookie, aliceCSRF, `{"name":"Theirs"}`)
		var m, a tokenCreatedResp
		if err := json.Unmarshal(mine.Body.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(theirs.Body.Bytes(), &a); err != nil {
			t.Fatal(err)
		}

		if rec := f.revokeToken(t, cookie, csrf, a.Token.ID); rec.Code != http.StatusNotFound || problemType(t, rec) != "token_not_found" {
			t.Errorf("another user's token: %d %s, want 404 token_not_found", rec.Code, rec.Body)
		}
		if rec := f.revokeToken(t, cookie, csrf, "no-such-token"); rec.Code != http.StatusNotFound || problemType(t, rec) != "token_not_found" {
			t.Errorf("unknown token: %d %s, want 404 token_not_found", rec.Code, rec.Body)
		}
		if n := len(f.audits(t, "token.revoked")); n != 0 {
			t.Fatalf("%d token.revoked rows after refusals, want 0", n)
		}
		if rec := f.revokeToken(t, cookie, csrf, m.Token.ID); rec.Code != http.StatusNoContent {
			t.Fatalf("revoke: %d %s, want 204", rec.Code, rec.Body)
		}
		if n := len(f.audits(t, "token.revoked")); n != 1 {
			t.Errorf("%d token.revoked rows, want 1", n)
		}
		if rec := f.revokeToken(t, cookie, csrf, m.Token.ID); rec.Code != http.StatusNotFound || problemType(t, rec) != "token_not_found" {
			t.Errorf("second revoke: %d %s, want 404 token_not_found", rec.Code, rec.Body)
		}
		if n := len(f.audits(t, "token.revoked")); n != 1 {
			t.Errorf("%d token.revoked rows after the repeat, want still 1", n)
		}
		if list, _ := f.listTokens(t, cookie); len(list.Tokens) != 0 {
			t.Errorf("revoked token still listed: %+v", list.Tokens)
		}
		if list, _ := f.listTokens(t, aliceCookie); len(list.Tokens) != 1 {
			t.Errorf("alice's token was affected: %+v", list.Tokens)
		}
	})

	t.Run("a session is needed", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		for _, r := range []authReq{
			{method: http.MethodGet, path: "/api/me/tokens"},
			{method: http.MethodPost, path: "/api/me/tokens", body: `{"name":"x"}`},
			{method: http.MethodDelete, path: "/api/me/tokens/abc"},
		} {
			if rec := f.call(t, r); rec.Code != http.StatusUnauthorized {
				t.Errorf("%s %s without a session: %d %s, want 401", r.method, r.path, rec.Code, rec.Body)
			}
		}
	})

	t.Run("no secret outside create", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		rec := f.createToken(t, cookie, csrf, `{"name":"Homepage"}`)
		var created tokenCreatedResp
		if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
			t.Fatal(err)
		}
		bodies := map[string]string{}
		_, lrec := f.listTokens(t, cookie)
		bodies["list"] = lrec.Body.String()
		bodies["duplicate name"] = f.createToken(t, cookie, csrf, `{"name":"Homepage"}`).Body.String()
		bodies["empty name"] = f.createToken(t, cookie, csrf, `{"name":" "}`).Body.String()
		bodies["bad expiry"] = f.createToken(t, cookie, csrf, `{"name":"X","expiresAt":"2020-01-01T00:00:00Z"}`).Body.String()
		bodies["not found"] = f.revokeToken(t, cookie, csrf, "nope").Body.String()
		f.inst.ApplyAPITokens(false)
		bodies["disabled"] = f.createToken(t, cookie, csrf, `{"name":"Y"}`).Body.String()
		for where, body := range bodies {
			if strings.Contains(body, created.Secret) || secretShape.MatchString(body) || strings.Contains(body, `"hash"`) {
				t.Errorf("%s body carries a secret or hash: %s", where, body)
			}
		}
		rows, err := f.st.Read.Query(`SELECT details FROM audit_log WHERE action LIKE 'token.%'`)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		n := 0
		for rows.Next() {
			var d string
			if err := rows.Scan(&d); err != nil {
				t.Fatal(err)
			}
			n++
			if strings.Contains(d, created.Secret) || secretShape.MatchString(d) {
				t.Errorf("an audit row carries the secret: %s", d)
			}
		}
		if n == 0 {
			t.Error("no token audit rows were read")
		}
		spec, err := os.ReadFile("../../openapi.json")
		if err != nil {
			t.Fatal(err)
		}
		if secretShape.MatchString(string(spec)) {
			t.Error("the OpenAPI document carries a tpu_ example")
		}
	})
}
