// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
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

	// Review WR-02: the read scope is served on a principal with no session hash,
	// the shape Phase 40's bearer principal has, and is never handed a CSRF token.
	t.Run("GET /api/me is Read", func(t *testing.T) {
		for _, mode := range []rbac.TokenMode{rbac.TokenModeRead, rbac.TokenModeWrite} {
			for _, hashless := range []bool{true, false} {
				scope := scopeOf("me", mode)
				var rec *httptest.ResponseRecorder
				if hashless {
					rec = s.hashlessTokenRequest(servertest.ArchetypeViewerA, scope, "/api/me")
				} else {
					rec = s.tokenRequest(servertest.ArchetypeViewerA, scope, http.MethodGet, "/api/me")
				}
				if rec.Code != http.StatusOK {
					t.Fatalf("GET /api/me with a %s scope (hashless %t): status %d, want 200; body %s", mode, hashless, rec.Code, rec.Body)
				}
				var me struct {
					User      struct{ ID string }
					CSRFToken *string `json:"csrfToken"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil {
					t.Fatal(err)
				}
				if me.User.ID != s.ids[servertest.ArchetypeViewerA] {
					t.Fatalf("GET /api/me with a %s scope (hashless %t): user %q, want the owner %q", mode, hashless, me.User.ID, s.ids[servertest.ArchetypeViewerA])
				}
				if me.CSRFToken == nil || *me.CSRFToken != "" {
					t.Fatalf("GET /api/me with a %s scope (hashless %t): csrfToken %v, want present and empty", mode, hashless, me.CSRFToken)
				}
			}
		}
		// The session alone still gets its CSRF token (D-16).
		rec := s.tokenRequest(servertest.ArchetypeViewerA, nil, http.MethodGet, "/api/me")
		var me struct {
			CSRFToken string `json:"csrfToken"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil || rec.Code != http.StatusOK || me.CSRFToken == "" {
			t.Fatalf("GET /api/me with the session alone: status %d, csrfToken %q, err %v; want 200 and a token", rec.Code, me.CSRFToken, err)
		}
	})

	// Review WR-04: a Listed scope with no environments narrows an Env Admin to
	// nothing, but the token is not a user with nothing, so it is not told the
	// instance admins' usernames; the owner's session is not told them either,
	// and a session that really has nothing still is (D-08).
	t.Run("GET /api/me tells no token whom to ask", func(t *testing.T) {
		admins := func(a servertest.Archetype, scope *rbac.TokenScope) []string {
			t.Helper()
			rec := s.tokenRequest(a, scope, http.MethodGet, "/api/me")
			if rec.Code != http.StatusOK {
				t.Fatalf("GET /api/me as %s (token %t): status %d, want 200; body %s", a, scope != nil, rec.Code, rec.Body)
			}
			var me struct {
				Administrators []string `json:"administrators"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil {
				t.Fatal(err)
			}
			return me.Administrators
		}
		for _, mode := range []rbac.TokenMode{rbac.TokenModeRead, rbac.TokenModeWrite} {
			zero := &rbac.TokenScope{ID: "tok-session-zero-" + mode.String(), Mode: mode, EnvScope: rbac.TokenEnvsListed}
			for _, a := range []servertest.Archetype{servertest.ArchetypeEnvAdminA, servertest.ArchetypeNoGrant} {
				if got := admins(a, zero); len(got) != 0 {
					t.Fatalf("GET /api/me as %s with a zero-environment %s scope: administrators %q, want none", a, mode, got)
				}
			}
		}
		if got := admins(servertest.ArchetypeEnvAdminA, nil); len(got) != 0 {
			t.Fatalf("GET /api/me as the Env Admin's session: administrators %q, want none", got)
		}
		if got := admins(servertest.ArchetypeNoGrant, nil); len(got) == 0 {
			t.Fatal("GET /api/me as a session with no access: no administrators, want the instance admins (D-08)")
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

	// The router is walked, not a list kept here, so a route added under /api/me
	// or /api/auth without an annotation is judged too. Phase 40 adds its
	// token-management routes here, which is why the count is a minimum.
	t.Run("every /api/me and /api/auth route but GET /api/me is session-only", func(t *testing.T) {
		param := regexp.MustCompile(`\{[^}]+\}`)
		fill := func(pattern string) string {
			return param.ReplaceAllStringFunc(pattern, func(p string) string {
				switch p {
				case "{envId}":
					return envA
				case "{publicId}":
					return "p1"
				}
				return "x1"
			})
		}
		judged := 0
		for _, r := range s.srv.Routes() {
			mine := r.Path == "/api/me" || strings.HasPrefix(r.Path, "/api/me/") || strings.HasPrefix(r.Path, "/api/auth/")
			if r.Exempt || !r.Req.SelfService || !mine || (r.Method == http.MethodGet && r.Path == "/api/me") {
				continue
			}
			judged++
			path := fill(r.Path)
			for _, mode := range []rbac.TokenMode{rbac.TokenModeRead, rbac.TokenModeWrite} {
				rec := s.tokenRequest(servertest.ArchetypeViewerA, scopeOf("walk", mode), r.Method, path)
				if rec.Code != http.StatusForbidden {
					t.Errorf("%s %s with a %s scope: status %d, want 403; body %s", r.Method, r.Path, mode, rec.Code, rec.Body)
					continue
				}
				if got := problemTypeOf(rec.Body.Bytes()); got != rbac.TokenSessionRequired {
					t.Errorf("%s %s with a %s scope: problem type %q, want %q", r.Method, r.Path, mode, got, rbac.TokenSessionRequired)
				}
			}
		}
		t.Logf("%d session-only routes judged under /api/me and /api/auth", judged)
		if judged < 10 {
			t.Fatalf("judged %d SelfService routes under /api/me and /api/auth besides GET /api/me, want at least 10", judged)
		}
	})

	// refused sends one token request and expects a 403 with the code; when
	// audited, it also expects one new permission.denied row with that reason on
	// the route. Each audited call is a different route, so the refusal coalescer
	// (D-20) never folds two of them into one row.
	refused := func(t *testing.T, a servertest.Archetype, scope *rbac.TokenScope, method, path, pattern, code string, audited bool) {
		t.Helper()
		before := s.denials()
		rec := s.tokenRequest(a, scope, method, path)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s with a %s scope: status %d, want 403; body %s", method, path, scope.Mode, rec.Code, rec.Body)
		}
		if got := problemTypeOf(rec.Body.Bytes()); got != code {
			t.Fatalf("%s %s with a %s scope: problem type %q, want %q", method, path, scope.Mode, got, code)
		}
		if !audited {
			return
		}
		after := s.denials()
		if after.count != before.count+1 || after.reason != code || after.target != method+" "+pattern {
			t.Fatalf("%s %s: audit rows %d to %d, newest reason %q target %q; want one more with %q on %q",
				method, path, before.count, after.count, after.reason, after.target, code, method+" "+pattern)
		}
	}

	// CP-6: a stream needs Phase 40's token-aware Recheck before a token may hold
	// one open, so the gate refuses it before any stream starts.
	t.Run("the environments stream is session-only", func(t *testing.T) {
		const stream = "/api/environments/stream"
		refused(t, servertest.ArchetypeViewerB, scopeOf("stream", rbac.TokenModeRead), http.MethodGet, stream, stream, rbac.TokenSessionRequired, true)
		// A second refusal of the same user, route and reason would fold into the
		// first row (D-20), so the write scope checks the answer only.
		refused(t, servertest.ArchetypeViewerB, scopeOf("stream", rbac.TokenModeWrite), http.MethodGet, stream, stream, rbac.TokenSessionRequired, false)
	})

	// CP-6: registry configuration and stored-credential lookups are not for
	// tokens. The three paths are looked up in the router so a renamed route fails
	// here instead of passing on a 404.
	t.Run("registry lists are Never", func(t *testing.T) {
		want := map[string]bool{"/api/registries": false, "/api/registries/alerts": false, "/api/registries/{credentialId}": false}
		for _, r := range s.srv.Routes() {
			if _, ok := want[r.Path]; !ok || r.Method != http.MethodGet {
				continue
			}
			want[r.Path] = true
			path := strings.ReplaceAll(r.Path, "{credentialId}", "x1")
			refused(t, servertest.ArchetypeEnvAdminA, scopeOf("registries", rbac.TokenModeWrite), r.Method, path, r.Path, rbac.TokenNotPermitted, true)
			refused(t, servertest.ArchetypeEnvAdminA, scopeOf("registries", rbac.TokenModeRead), r.Method, path, r.Path, rbac.TokenNotPermitted, false)
		}
		for path, seen := range want {
			if !seen {
				t.Errorf("GET %s is not in the router", path)
			}
		}
	})

	// D-07: the audit log is the record of what tokens did, so no token reads or
	// exports it, not even the instance admin's.
	t.Run("audit is Never even for the instance admin", func(t *testing.T) {
		for _, path := range []string{"/api/audit", "/api/audit/actors", "/api/audit/export"} {
			refused(t, servertest.ArchetypeInstanceAdmin, scopeOf("audit", rbac.TokenModeWrite), http.MethodGet, path, path, rbac.TokenNotPermitted, true)
		}
		// Without a token the same session still reads the log.
		if rec := s.tokenRequest(servertest.ArchetypeInstanceAdmin, nil, http.MethodGet, "/api/audit"); rec.Code != http.StatusOK {
			t.Fatalf("GET /api/audit without a token: status %d, want 200; body %s", rec.Code, rec.Body)
		}
	})
}
