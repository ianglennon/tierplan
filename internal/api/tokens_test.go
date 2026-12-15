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

// The personal-token management routes (plan 40-09, D-15, D-16, TOK-02 to TOK-04).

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
}
