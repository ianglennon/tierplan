// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ianglennon/tierplan/internal/config"
)

// The admin revoke route, DELETE /api/tokens/{id} (plan 44-02, D-06, D-09, AM-02).

func adminTokenPath(id string) string { return "/api/tokens/" + id }

func (f *authFixture) adminRevokeToken(t *testing.T, cookie, csrf, id string) *httptest.ResponseRecorder {
	t.Helper()
	return f.call(t, authReq{method: http.MethodDelete, path: adminTokenPath(id), cookie: cookie, csrf: csrf})
}

func TestAdminTokensRevoke(t *testing.T) {
	t.Parallel()

	t.Run("another person's token stops at once", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		f.addUser(t, "alice", false)
		aliceCookie, aliceCSRF := f.signIn(t, "alice", false)
		rec := f.createToken(t, aliceCookie, aliceCSRF, `{"name":"homepage"}`)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create: %d %s", rec.Code, rec.Body)
		}
		var c tokenCreatedResp
		if err := json.Unmarshal(rec.Body.Bytes(), &c); err != nil {
			t.Fatal(err)
		}
		if got := f.meWithToken(t, c.Secret); got != http.StatusOK {
			t.Fatalf("the token before the revoke answers %d, want 200", got)
		}

		cookie, csrf := f.signIn(t, "admin", false)
		if got := f.adminRevokeToken(t, cookie, csrf, c.Token.ID); got.Code != http.StatusNoContent {
			t.Fatalf("admin revoke: %d %s, want 204", got.Code, got.Body)
		}

		next := f.call(t, authReq{method: http.MethodGet, path: "/api/me", headers: map[string]string{"Authorization": "Bearer " + c.Secret}})
		if next.Code != http.StatusUnauthorized || problemType(t, next) != "invalid_token" {
			t.Errorf("the revoked token's next request: %d %s, want 401 invalid_token", next.Code, next.Body)
		}
		rows := f.audits(t, "token.revoked")
		if len(rows) != 1 || rows[0].ActorID != "id-admin" || rows[0].TargetID != c.Token.ID {
			t.Fatalf("token.revoked rows = %+v, want exactly one by id-admin for the token", rows)
		}
		d := f.auditDetails(t, "token.revoked")
		if len(d) != 1 || d[0]["owner_id"] != "id-alice" || d[0]["reason"] != "admin" {
			t.Errorf("details = %v, want owner id-alice and reason admin", d)
		}
	})
}
