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
}
