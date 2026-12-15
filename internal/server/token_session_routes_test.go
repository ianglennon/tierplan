// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"net/http"
	"testing"

	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/server/servertest"
)

// TestTokenSessionRoutes runs the self-service routes no token may use through
// the real server (TSCP-05, D-07, D-08): GET /api/me is Read, every other route
// under /api/me and /api/auth is SessionOnly, and a refused token request leaves
// the session it rode on untouched. It uses the shared token harness of
// token_gate_test.go and declares no helper of its own.
func TestTokenSessionRoutes(t *testing.T) {
	s := newTokenServer(t)
	scopeOf := func(id string, mode rbac.TokenMode) *rbac.TokenScope {
		return &rbac.TokenScope{ID: "tok-session-" + id + "-" + mode.String(), Mode: mode, EnvScope: rbac.TokenEnvsAll}
	}

	t.Run("GET /api/me is Read", func(t *testing.T) {
		rec := s.tokenRequest(servertest.ArchetypeViewerA, scopeOf("me", rbac.TokenModeRead), http.MethodGet, "/api/me")
		if rec.Code == http.StatusForbidden {
			t.Fatalf("status = 403 with a read scope; body %s", rec.Body)
		}
		if got := problemTypeOf(rec.Body.Bytes()); isTokenRefusal(got) {
			t.Fatalf("problem type = %q with a read scope", got)
		}
	})

	t.Run("logout is session-only and leaves the session", func(t *testing.T) {
		for _, mode := range []rbac.TokenMode{rbac.TokenModeRead, rbac.TokenModeWrite} {
			sess := s.session(servertest.ArchetypeViewerA)
			rec := s.tokenRequestOn(sess, scopeOf("logout", mode), http.MethodPost, "/api/auth/logout")
			if rec.Code != http.StatusForbidden {
				t.Fatalf("POST /api/auth/logout with a %s scope: status %d, want 403; body %s", mode, rec.Code, rec.Body)
			}
			if got := problemTypeOf(rec.Body.Bytes()); got != rbac.TokenSessionRequired {
				t.Fatalf("POST /api/auth/logout with a %s scope: problem type %q, want %q", mode, got, rbac.TokenSessionRequired)
			}
			if rec.Header().Get("Set-Cookie") != "" {
				t.Fatalf("POST /api/auth/logout with a %s scope set a cookie: %q", mode, rec.Header().Get("Set-Cookie"))
			}
			// The refused logout ran no handler, so the same session still works.
			if again := s.tokenRequestOn(sess, nil, http.MethodGet, "/api/me"); again.Code != http.StatusOK {
				t.Fatalf("GET /api/me after a refused %s-scope logout: status %d, want 200; body %s", mode, again.Code, again.Body)
			}
		}
	})
}
