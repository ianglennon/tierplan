// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"net/http"
	"testing"

	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/server/servertest"
)

// TestBearerWriteToken: a read-write token acts exactly as its owner and no further. Where the owner
// is refused it is refused with the owner's own answer, and the routes no token may reach stay shut
// to it (plan 41-17, D-03, TSCP-03, T-41-50, T-41-51).
func TestBearerWriteToken(t *testing.T) {
	s := newBearerServer(t, nil, nil)

	refused := func(t *testing.T, code int, body []byte, want string) {
		t.Helper()
		if code != http.StatusForbidden || problemTypeOf(body) != want {
			t.Fatalf("status = %d, body %s; want 403 %s", code, body, want)
		}
	}

	t.Run("owner may not", func(t *testing.T) {
		// A viewer may not scale a service. Its write token is judged by the same Checker as its
		// session, so it gets the same refusal: not a token code.
		raw, _ := s.mintScoped(servertest.ArchetypeViewerA, "viewer-writer", "write", "all", nil, nil)
		cookie, csrf := servertest.SessionFor(t, s.srv, s.ids[servertest.ArchetypeViewerA])
		as := s.call(bearerCall{Method: http.MethodPost, Path: scalePath(envA), Cookie: cookie, CSRF: csrf, Body: scaleBody})
		got := s.call(bearerCall{Method: http.MethodPost, Path: scalePath(envA), Token: raw, Body: scaleBody})
		if as.Code != http.StatusForbidden {
			t.Fatalf("the viewer's own session on scale = %d, body %s; want 403", as.Code, as.Body)
		}
		refused(t, got.Code, got.Body.Bytes(), problemTypeOf(as.Body.Bytes()))
		if tokenCodes[problemTypeOf(got.Body.Bytes())] {
			t.Fatalf("the write token was refused with a token code %q, want the Checker's answer", problemTypeOf(got.Body.Bytes()))
		}
	})

	t.Run("session only", func(t *testing.T) {
		raw, _ := s.mintScoped(servertest.ArchetypeOperatorA, "operator-writer", "write", "all", nil, nil)
		before := s.tokenCount()
		for _, c := range []bearerCall{
			{Method: http.MethodPost, Path: "/api/me/password", Body: `{"currentPassword":"x","newPassword":"y"}`},
			{Method: http.MethodPost, Path: "/api/me/tokens", Body: `{"name":"minted-by-a-token"}`},
		} {
			c.Token = raw
			rec := s.call(c)
			refused(t, rec.Code, rec.Body.Bytes(), rbac.TokenSessionRequired)
		}
		if n := s.tokenCount(); n != before {
			t.Fatalf("api_tokens holds %d rows, was %d: a token created a token", n, before)
		}
	})

	t.Run("never", func(t *testing.T) {
		// stacks.create is Never even for an env Admin's write token (T-41-51), and the writes
		// switch is Never for the instance administrator's.
		envAdmin, _ := s.mintScoped(servertest.ArchetypeEnvAdminA, "env-admin-writer", "write", "all", nil, nil)
		rec := s.call(bearerCall{Method: http.MethodPost, Path: "/api/env/" + envA + "/stacks", Token: envAdmin, Body: `{"name":"from-a-token"}`})
		refused(t, rec.Code, rec.Body.Bytes(), rbac.TokenNotPermitted)

		admin, _ := s.mintScoped(servertest.ArchetypeInstanceAdmin, "admin-writer", "write", "all", nil, nil)
		rec = s.call(bearerCall{Method: http.MethodPut, Path: "/api/settings/api-token-writes", Token: admin, Body: `{"enabled":false}`})
		refused(t, rec.Code, rec.Body.Bytes(), rbac.TokenNotPermitted)
		if !s.srv.Instance().APITokenWritesEnabled() {
			t.Fatal("a token turned the writes switch off")
		}
	})

	t.Run("no CSRF", func(t *testing.T) {
		// A session's write needs the CSRF token; a bearer's never does, because no ambient
		// credential rides along. The call carries no cookie and no X-CSRF-Token.
		raw, _ := s.mintScoped(servertest.ArchetypeOperatorA, "no-csrf", "write", "all", nil, nil)
		rec := s.call(bearerCall{Method: http.MethodPost, Path: scalePath(envA), Token: raw, Body: scaleBody})
		if rec.Code == http.StatusUnauthorized || rec.Code == http.StatusForbidden || tokenCodes[problemTypeOf(rec.Body.Bytes())] {
			t.Fatalf("status = %d, body %s; want the gate to let a write token through without a CSRF token", rec.Code, rec.Body)
		}
		// The same call as the operator's session without its CSRF token is stopped.
		cookie := s.cookieFor(servertest.ArchetypeOperatorA)
		rec = s.call(bearerCall{Method: http.MethodPost, Path: scalePath(envA), Cookie: cookie, Body: scaleBody})
		if rec.Code != http.StatusForbidden {
			t.Fatalf("a session without a CSRF token = %d, body %s; want 403", rec.Code, rec.Body)
		}
	})
}

// tokenCount is how many rows api_tokens holds.
func (s *bearerServer) tokenCount() int {
	s.t.Helper()
	var n int
	if err := s.srv.Store().Read.QueryRow(`SELECT COUNT(*) FROM api_tokens`).Scan(&n); err != nil {
		s.t.Fatal(err)
	}
	return n
}
