// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/config"
)

// The admin revoke route, DELETE /api/tokens/{id} (plan 44-02, D-06, D-09, AM-02).

func adminTokenPath(id string) string { return "/api/tokens/" + id }

func (f *authFixture) adminRevokeToken(t *testing.T, cookie, csrf, id string) *httptest.ResponseRecorder {
	t.Helper()
	return f.call(t, authReq{method: http.MethodDelete, path: adminTokenPath(id), cookie: cookie, csrf: csrf})
}

// tokenRevocation is the revoked_at and revoked_by of one token row.
func (f *authFixture) tokenRevocation(t *testing.T, id string) (at sql.NullInt64, by sql.NullString) {
	t.Helper()
	if err := f.st.Read.QueryRow(`SELECT revoked_at, revoked_by FROM api_tokens WHERE id = ?`, id).Scan(&at, &by); err != nil {
		t.Fatal(err)
	}
	return at, by
}

// mustCreateToken creates a token of the body for the signed-in caller and decodes the answer.
func (f *authFixture) mustCreateToken(t *testing.T, cookie, csrf, body string) tokenCreatedResp {
	t.Helper()
	rec := f.createToken(t, cookie, csrf, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create token: %d %s", rec.Code, rec.Body)
	}
	var c tokenCreatedResp
	if err := json.Unmarshal(rec.Body.Bytes(), &c); err != nil {
		t.Fatal(err)
	}
	return c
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

	t.Run("a service account's token stops and the entry keeps owner_kind service", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		id := f.addServiceAccount(t, "deploy-bot", "")
		c := f.mustCreateSAToken(t, cookie, csrf, id, `{"name":"ci"}`)
		if got := f.meWithToken(t, c.Secret); got != http.StatusOK {
			t.Fatalf("the token before the revoke answers %d, want 200", got)
		}

		if rec := f.adminRevokeToken(t, cookie, csrf, c.Token.ID); rec.Code != http.StatusNoContent {
			t.Fatalf("revoke: %d %s, want 204", rec.Code, rec.Body)
		}
		if got := f.meWithToken(t, c.Secret); got != http.StatusUnauthorized {
			t.Errorf("the token after the revoke answers %d, want 401", got)
		}
		rows := f.audits(t, "token.revoked")
		if len(rows) != 1 || rows[0].ActorID != "id-admin" {
			t.Fatalf("token.revoked rows = %+v, want one by the admin", rows)
		}
		d := f.auditDetails(t, "token.revoked")
		if d[0]["reason"] != "admin" || d[0]["owner_kind"] != "service" || d[0]["owner_id"] != id {
			t.Errorf("details = %v, want reason admin, owner_kind service and owner %s", d, id)
		}
	})

	t.Run("an admin revokes their own token and is its owner (AM-02)", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		c := f.mustCreateToken(t, cookie, csrf, `{"name":"mine"}`)

		if rec := f.adminRevokeToken(t, cookie, csrf, c.Token.ID); rec.Code != http.StatusNoContent {
			t.Fatalf("revoke: %d %s, want 204", rec.Code, rec.Body)
		}
		at, by := f.tokenRevocation(t, c.Token.ID)
		if !at.Valid || !by.Valid || by.String != "id-admin" {
			t.Errorf("revoked_at %v, revoked_by %v, want set and id-admin, the owner", at, by)
		}
		d := f.auditDetails(t, "token.revoked")
		if len(d) != 1 || d[0]["reason"] != "admin" || d[0]["owner_id"] != "id-admin" {
			t.Errorf("details = %v, want one entry with reason admin for the admin's own token", d)
		}
		if _, ok := d[0]["owner_kind"]; ok {
			t.Errorf("details = %v, want no owner_kind for a person's token", d)
		}
	})

	t.Run("the revoke works while API tokens are off", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		f.addUser(t, "alice", false)
		aliceCookie, aliceCSRF := f.signIn(t, "alice", false)
		c := f.mustCreateToken(t, aliceCookie, aliceCSRF, `{"name":"homepage"}`)
		cookie, csrf := f.signIn(t, "admin", false)
		f.inst.ApplyAPITokens(false)

		if rec := f.adminRevokeToken(t, cookie, csrf, c.Token.ID); rec.Code != http.StatusNoContent {
			t.Fatalf("revoke while off: %d %s, want 204", rec.Code, rec.Body)
		}
		if at, _ := f.tokenRevocation(t, c.Token.ID); !at.Valid {
			t.Error("the token is not revoked")
		}
		if rows := f.audits(t, "token.revoked"); len(rows) != 1 {
			t.Errorf("token.revoked rows = %+v, want one", rows)
		}
	})

	t.Run("an unknown ID, a non-UUID and a second revoke answer alike and write nothing", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		c := f.mustCreateToken(t, cookie, csrf, `{"name":"once"}`)
		if rec := f.adminRevokeToken(t, cookie, csrf, c.Token.ID); rec.Code != http.StatusNoContent {
			t.Fatalf("first revoke: %d %s, want 204", rec.Code, rec.Body)
		}
		before := len(f.audits(t, "token.revoked"))

		var bodies []string
		for name, id := range map[string]string{
			"unknown":  "0198b2c4-1f3a-7c55-9d10-6a7b8c9d0e1f",
			"not uuid": "not-a-uuid",
			"revoked":  c.Token.ID,
		} {
			rec := f.adminRevokeToken(t, cookie, csrf, id)
			if rec.Code != http.StatusNotFound || problemType(t, rec) != "token_not_found" {
				t.Errorf("%s: %d %s, want 404 token_not_found", name, rec.Code, rec.Body)
			}
			bodies = append(bodies, rec.Body.String())
		}
		for _, b := range bodies[1:] {
			if b != bodies[0] {
				t.Errorf("the 404 bodies differ: %q and %q", bodies[0], b)
			}
		}
		if got := len(f.audits(t, "token.revoked")); got != before {
			t.Errorf("token.revoked rows = %d, want %d: a refused revoke wrote an entry", got, before)
		}
	})

	t.Run("the owner's list shows who revoked it", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		f.addUser(t, "alice", false)
		aliceCookie, aliceCSRF := f.signIn(t, "alice", false)
		live := f.mustCreateToken(t, aliceCookie, aliceCSRF, `{"name":"live"}`)
		gone := f.mustCreateToken(t, aliceCookie, aliceCSRF, `{"name":"gone"}`)
		own := f.mustCreateToken(t, aliceCookie, aliceCSRF, `{"name":"own"}`)
		cookie, csrf := f.signIn(t, "admin", false)
		if rec := f.adminRevokeToken(t, cookie, csrf, gone.Token.ID); rec.Code != http.StatusNoContent {
			t.Fatalf("admin revoke: %d %s, want 204", rec.Code, rec.Body)
		}
		if rec := f.revokeToken(t, aliceCookie, aliceCSRF, own.Token.ID); rec.Code != http.StatusNoContent {
			t.Fatalf("owner revoke: %d %s, want 204", rec.Code, rec.Body)
		}

		rec := f.call(t, authReq{method: http.MethodGet, path: "/api/me/tokens", cookie: aliceCookie})
		if rec.Code != http.StatusOK {
			t.Fatalf("list: %d %s", rec.Code, rec.Body)
		}
		var out struct {
			Tokens []map[string]any `json:"tokens"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if len(out.Tokens) != 2 || out.Tokens[0]["id"] != live.Token.ID || out.Tokens[1]["id"] != gone.Token.ID {
			t.Fatalf("tokens = %v, want the live one and then the one the admin revoked, and not the one alice revoked", out.Tokens)
		}
		if _, ok := out.Tokens[0]["revokedAt"]; ok {
			t.Errorf("the live token has revokedAt: %v", out.Tokens[0])
		}
		if _, ok := out.Tokens[0]["revokedBy"]; ok {
			t.Errorf("the live token has revokedBy: %v", out.Tokens[0])
		}
		row := out.Tokens[1]
		revokedAt, ok := row["revokedAt"].(string)
		if !ok {
			t.Fatalf("revokedAt = %v, want a time", row["revokedAt"])
		}
		at, err := time.Parse(time.RFC3339Nano, revokedAt)
		if err != nil || !at.Equal(f.clk.now()) {
			t.Errorf("revokedAt = %v (%v), want the fixture clock %v", row["revokedAt"], err, f.clk.now())
		}
		if row["revokedBy"] != "admin" {
			t.Errorf("revokedBy = %v, want admin", row["revokedBy"])
		}
		// The owner learns the revoker's username and the time, and nothing else about the revoker.
		for k := range row {
			if strings.Contains(strings.ToLower(k), "revoke") && k != "revokedAt" && k != "revokedBy" {
				t.Errorf("the revoked row has the extra key %q", k)
			}
		}
		if strings.Contains(rec.Body.String(), "id-admin") {
			t.Errorf("the list leaks the revoker's ID: %s", rec.Body)
		}
	})

	t.Run("a service account's list stays as it is", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		id := f.addServiceAccount(t, "deploy-bot", "")
		a := f.mustCreateSAToken(t, cookie, csrf, id, `{"name":"a"}`)
		b := f.mustCreateSAToken(t, cookie, csrf, id, `{"name":"b"}`)
		keep := f.mustCreateSAToken(t, cookie, csrf, id, `{"name":"keep"}`)
		if rec := f.adminRevokeToken(t, cookie, csrf, a.Token.ID); rec.Code != http.StatusNoContent {
			t.Fatalf("revoke from the list of every token: %d %s, want 204", rec.Code, rec.Body)
		}
		if rec := f.revokeSAToken(t, cookie, csrf, id, b.Token.ID); rec.Code != http.StatusNoContent {
			t.Fatalf("revoke on the card: %d %s, want 204", rec.Code, rec.Body)
		}

		list, rec := f.listSATokens(t, cookie, id)
		if len(list.Tokens) != 1 || list.Tokens[0].ID != keep.Token.ID {
			t.Fatalf("tokens = %+v, want only the third", list.Tokens)
		}
		if strings.Contains(rec.Body.String(), "revokedAt") || strings.Contains(rec.Body.String(), "revokedBy") {
			t.Errorf("the card's list carries a revoked field: %s", rec.Body)
		}
	})

	t.Run("only a signed-in instance admin with the CSRF header may revoke, and every refusal leaves the token", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		f.addAllEnvAdmin(t, "envadmin")
		f.addUser(t, "plain", false)
		cookie, csrf := f.signIn(t, "admin", false)
		target := f.mustCreateToken(t, cookie, csrf, `{"name":"target"}`)
		// The instance admin's own tokens, read and write: neither reaches the route.
		read := f.mustCreateToken(t, cookie, csrf, `{"name":"reader"}`)
		write := f.mustCreateToken(t, cookie, csrf, writeBody("writer", goodPassword))
		path := adminTokenPath(target.Token.ID)

		for _, who := range []string{"envadmin", "plain"} {
			c, x := f.signIn(t, who, false)
			if rec := f.adminRevokeToken(t, c, x, target.Token.ID); rec.Code != http.StatusForbidden {
				t.Errorf("%s: %d %s, want 403", who, rec.Code, rec.Body)
			}
		}
		if rec := f.call(t, authReq{method: http.MethodDelete, path: path}); rec.Code != http.StatusUnauthorized {
			t.Errorf("signed out: %d %s, want 401", rec.Code, rec.Body)
		}
		if rec := f.adminRevokeToken(t, cookie, "", target.Token.ID); rec.Code != http.StatusForbidden {
			t.Errorf("no CSRF header: %d %s, want 403", rec.Code, rec.Body)
		}
		for name, secret := range map[string]string{"read": read.Secret, "write": write.Secret} {
			rec := f.call(t, authReq{method: http.MethodDelete, path: path, headers: map[string]string{"Authorization": "Bearer " + secret}})
			if rec.Code != http.StatusForbidden || problemType(t, rec) != "session_required" {
				t.Errorf("a %s token: %d %s, want 403 session_required", name, rec.Code, rec.Body)
			}
		}
		if at, _ := f.tokenRevocation(t, target.Token.ID); at.Valid {
			t.Error("a refused call revoked the target token")
		}
		if got := f.meWithToken(t, target.Secret); got != http.StatusOK {
			t.Errorf("the target token answers %d after the refusals, want 200", got)
		}
		if rows := f.audits(t, "token.revoked"); len(rows) != 0 {
			t.Errorf("token.revoked rows = %+v, want none", rows)
		}
	})

	t.Run("an admin who loses the instance-admin flag is refused on the next list and the next revoke", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		f.addUser(t, "root2", true)
		cookie, csrf := f.signIn(t, "admin", false)
		target := f.mustCreateToken(t, cookie, csrf, `{"name":"target"}`)
		demoted, demotedCSRF := f.signIn(t, "root2", false)
		list := authReq{method: http.MethodGet, path: "/api/tokens", cookie: demoted}
		if rec := f.call(t, list); rec.Code != http.StatusOK {
			t.Fatalf("before the demotion the list answers %d %s, want 200", rec.Code, rec.Body)
		}
		// The flag goes in the database; the same session calls again.
		if _, err := f.st.Write.Exec(`UPDATE users SET instance_admin = 0 WHERE id = 'id-root2'`); err != nil {
			t.Fatal(err)
		}
		if rec := f.call(t, list); rec.Code != http.StatusForbidden {
			t.Errorf("after the demotion the list answers %d %s, want 403", rec.Code, rec.Body)
		}
		if rec := f.adminRevokeToken(t, demoted, demotedCSRF, target.Token.ID); rec.Code != http.StatusForbidden {
			t.Errorf("after the demotion the revoke answers %d %s, want 403", rec.Code, rec.Body)
		}
		if at, _ := f.tokenRevocation(t, target.Token.ID); at.Valid {
			t.Error("the demoted admin revoked the token")
		}
	})
}
