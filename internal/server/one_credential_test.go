// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"crypto/rand"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/server/servertest"
)

// TestOneCredentialPerRequest proves one credential per request across cookie,
// bearer, Basic and foreign headers, and that the CSRF exemption belongs to the
// bearer principal and never to a header (D-04, TSCP-06).
func TestOneCredentialPerRequest(t *testing.T) {
	s := newBearerServer(t, nil, nil)
	const write = "/api/fleet/updates/check"

	wantProblem := func(t *testing.T, code int, status int, typ, body string, got string) {
		t.Helper()
		if code != status {
			t.Fatalf("status = %d, want %d; body %s", code, status, body)
		}
		if got != typ {
			t.Fatalf("problem type = %q, want %q; body %s", got, typ, body)
		}
	}

	t.Run("bearer POST without CSRF reaches the token gate", func(t *testing.T) {
		raw, _ := s.mint(servertest.ArchetypeInstanceAdmin, "gate", nil)
		rec := s.call(bearerCall{Method: http.MethodPost, Path: write, Token: raw})
		wantProblem(t, rec.Code, http.StatusForbidden, rbac.TokenReadOnly, rec.Body.String(), problemTypeOf(rec.Body.Bytes()))
	})

	t.Run("cookie plus bearer, POST without CSRF", func(t *testing.T) {
		raw, _ := s.mint(servertest.ArchetypeViewerAll, "mixed", nil)
		rec := s.call(bearerCall{Method: http.MethodPost, Path: write, Token: raw, Cookie: s.cookieFor(servertest.ArchetypeInstanceAdmin)})
		wantProblem(t, rec.Code, http.StatusForbidden, rbac.TokenReadOnly, rec.Body.String(), problemTypeOf(rec.Body.Bytes()))
	})

	t.Run("bearer with a foreign Origin", func(t *testing.T) {
		raw, _ := s.mint(servertest.ArchetypeInstanceAdmin, "origin", nil)
		rec := s.call(bearerCall{Method: http.MethodPost, Path: write, Token: raw, Origin: "https://evil.example"})
		wantProblem(t, rec.Code, http.StatusForbidden, "origin_mismatch", rec.Body.String(), problemTypeOf(rec.Body.Bytes()))
	})

	t.Run("cookie plus foreign bearer without CSRF", func(t *testing.T) {
		rec := s.call(bearerCall{
			Method: http.MethodPost, Path: write,
			Auth:   []string{"Bearer eyJhbGciOiJIUzI1NiJ9.e30.x"},
			Cookie: s.cookieFor(servertest.ArchetypeInstanceAdmin),
		})
		wantProblem(t, rec.Code, http.StatusForbidden, "csrf_failed", rec.Body.String(), problemTypeOf(rec.Body.Bytes()))
	})

	t.Run("cookie plus Basic with CSRF", func(t *testing.T) {
		cookie, csrf := servertest.SessionFor(t, s.srv, s.ids[servertest.ArchetypeInstanceAdmin])
		rec := s.call(bearerCall{
			Method: http.MethodPost, Path: "/api/me/sessions/revoke-others",
			Auth: []string{"Basic dXNlcjpwYXNz"}, Cookie: cookie, CSRF: csrf,
		})
		if rec.Code == http.StatusUnauthorized || problemTypeOf(rec.Body.Bytes()) == "csrf_failed" {
			t.Fatalf("status = %d, problem %q; a session with its CSRF token must be served", rec.Code, problemTypeOf(rec.Body.Bytes()))
		}
	})

	t.Run("bad bearer with a foreign Origin", func(t *testing.T) {
		unknown, err := auth.NewToken(auth.PrefixPersonal, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		rec := s.call(bearerCall{
			Method: http.MethodPost, Path: write,
			Token:  unknown,
			Origin: "https://evil.example",
		})
		wantProblem(t, rec.Code, http.StatusUnauthorized, "invalid_token", rec.Body.String(), problemTypeOf(rec.Body.Bytes()))
	})

	t.Run("bearer on /api/me", func(t *testing.T) {
		raw, _ := s.mint(servertest.ArchetypeViewerAll, "me", nil)
		rec := s.call(bearerCall{Path: "/api/me", Token: raw})
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body)
		}
		if got := meUserID(t, rec); got != s.ids[servertest.ArchetypeViewerAll] {
			t.Fatalf("answered as %q, want the token's owner", got)
		}
		var body struct {
			CSRFToken string `json:"csrfToken"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode /api/me: %v", err)
		}
		if body.CSRFToken != "" {
			t.Fatal("a token has no session, so csrfToken must be empty")
		}
	})
}
