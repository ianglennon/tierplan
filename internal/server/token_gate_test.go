// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/spf13/pflag"

	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/server"
	"github.com/ianglennon/tierplan/internal/server/servertest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// tokenServer is the one token request harness of package server_test. It is the
// real server built with servertest's token wrap, so a request can carry a token
// scope on top of its session. The wave-4 token tests (39-04 to 39-08) share it by
// name and never define a harness of their own.
type tokenServer struct {
	t   *testing.T
	srv *server.Server
	h   http.Handler
	ids map[servertest.Archetype]string
	// seq gives every request an address of its own, as in enforcement, so the
	// throttle on anonymous refusals never folds one row into a summary.
	seq int
}

// newTokenServer builds the real server the way newEnforcement does, with the
// test-only authenticator wrap that reads servertest.TokenScopeHeader, and seeds
// the archetypes over environments A and B. The wave-4 token tests share it.
func newTokenServer(t *testing.T) *tokenServer {
	t.Helper()
	fl := pflag.NewFlagSet("token-gate", pflag.ContinueOnError)
	config.BindFlags(fl)
	env := map[string]string{"TIERPLAN_DATA_DIR": t.TempDir() + "/data"}
	cfg, err := config.Load(fl, func(k string) string { return env[k] }, os.ReadFile)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := server.Build(context.Background(), cfg, slog.New(slog.DiscardHandler),
		server.WithAuthenticatorWrap(servertest.WrapTokenAuth))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	return &tokenServer{
		t: t, srv: srv, h: srv.Handler(),
		ids: servertest.SeedArchetypes(t, srv.Store(), envA, envB),
	}
}

// tokenSession is one signed-in session: the cookie a browser sends and the CSRF
// token of its mutating requests. The wave-4 token tests share it.
type tokenSession struct {
	cookie *http.Cookie
	csrf   string
}

// session opens a fresh session of the archetype's user. The anonymous archetype
// gets an empty session, which sends no cookie. The wave-4 token tests share it.
func (s *tokenServer) session(a servertest.Archetype) tokenSession {
	s.t.Helper()
	id := s.ids[a]
	if id == "" {
		return tokenSession{}
	}
	cookie, csrf := servertest.SessionFor(s.t, s.srv, id)
	return tokenSession{cookie: cookie, csrf: csrf}
}

// tokenRequestOn is the one request builder of the token tests, the shape of
// enforcement's send: it puts environments A and B and their grants back, sends
// "{}" on every method but GET and DELETE, an Origin on every method but GET, the
// session's cookie and CSRF token, and the scope in servertest.TokenScopeHeader
// when scope is non-nil. A stream ends at its first flush, so no timer decides
// anything. The wave-4 token tests share it.
func (s *tokenServer) tokenRequestOn(sess tokenSession, scope *rbac.TokenScope, method, path string) *httptest.ResponseRecorder {
	s.t.Helper()
	return s.send(sess, scope, false, method, path)
}

// hashlessTokenRequest is tokenRequest with servertest.TokenHashlessHeader, so the
// token's principal has no SessionIDHash: the shape Phase 40's bearer principal
// has. The CSRF guard exempts a token principal without a session hash (D-04), so
// a mutating hashless request is judged by the token gate.
func (s *tokenServer) hashlessTokenRequest(a servertest.Archetype, scope *rbac.TokenScope, path string) *httptest.ResponseRecorder {
	s.t.Helper()
	return s.send(s.session(a), scope, true, http.MethodGet, path)
}

// send builds and serves the request of tokenRequestOn and hashlessTokenRequest.
func (s *tokenServer) send(sess tokenSession, scope *rbac.TokenScope, hashless bool, method, path string) *httptest.ResponseRecorder {
	s.t.Helper()
	servertest.EnsureEnvironments(s.t, s.srv.Store(), envA, envB)
	servertest.EnsureGrants(s.t, s.srv.Store(), envA, envB)
	ctx, cancel := context.WithCancel(testsupport.Context(s.t))
	defer cancel()

	body := ""
	if method != http.MethodGet && method != http.MethodDelete {
		body = "{}"
	}
	req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "token-gate-test")
	s.seq++
	req.RemoteAddr = fmt.Sprintf("[2001:db8:7:%x::1]:40000", s.seq)
	if method != http.MethodGet {
		req.Header.Set("Origin", requestOrigin)
	}
	if sess.cookie != nil {
		req.AddCookie(sess.cookie)
		req.Header.Set("X-CSRF-Token", sess.csrf)
	}
	if scope != nil {
		req.Header.Set(servertest.TokenScopeHeader, servertest.TokenScopeValue(*scope))
		if hashless {
			req.Header.Set(servertest.TokenHashlessHeader, "1")
		}
	}
	rec := &flushEnds{ResponseRecorder: httptest.NewRecorder(), end: cancel}
	s.h.ServeHTTP(rec, req)
	return rec.ResponseRecorder
}

// tokenRequest is tokenRequestOn with a fresh session of the archetype. The
// wave-4 token tests share it.
func (s *tokenServer) tokenRequest(a servertest.Archetype, scope *rbac.TokenScope, method, path string) *httptest.ResponseRecorder {
	s.t.Helper()
	return s.tokenRequestOn(s.session(a), scope, method, path)
}

// denials is the permission.denied count and the newest row, the same query as
// enforcement's. The refusal coalescer folds a repeat of one user's refusal on one
// route, reason and environment inside a minute into a counter (D-20), so a test
// that expects a new row must change one of those between two refusals. The
// wave-4 token tests share it.
func (s *tokenServer) denials() denial {
	s.t.Helper()
	e := enforcement{t: s.t, srv: s.srv}
	return e.denials()
}

// isTokenRefusal reports whether a problem type is one of the four the token
// gate answers with. The wave-4 token tests share it.
func isTokenRefusal(problemType string) bool {
	switch problemType {
	case rbac.TokenSessionRequired, rbac.TokenReadOnly, rbac.TokenNotPermitted, rbac.TokenWritesDisabled:
		return true
	}
	return false
}

// TestTokenGateRefusesASessionOnlyRouteWithSessionRequired is the tracer of the
// token gate: POST /api/me/password is SessionOnly (D-08), so a token scope is
// refused 403 session_required and audited to its owner, while the session alone
// reaches the handler. Each refusing subtest is a different archetype, because the
// refusal coalescer folds a repeat of one user's refusal on one route and reason
// into a counter instead of a new row (D-20).
func TestTokenGateRefusesASessionOnlyRouteWithSessionRequired(t *testing.T) {
	s := newTokenServer(t)
	const target = "POST /api/me/password"

	refused := func(t *testing.T, a servertest.Archetype, mode rbac.TokenMode) denial {
		t.Helper()
		before := s.denials()
		scope := &rbac.TokenScope{ID: "tok-" + string(a), Mode: mode, EnvScope: rbac.TokenEnvsAll}
		rec := s.tokenRequest(a, scope, http.MethodPost, "/api/me/password")
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403; body %s", rec.Code, rec.Body)
		}
		if got := problemTypeOf(rec.Body.Bytes()); got != rbac.TokenSessionRequired {
			t.Fatalf("problem type = %q, want %q", got, rbac.TokenSessionRequired)
		}
		after := s.denials()
		if after.count != before.count+1 {
			t.Fatalf("permission.denied rows went from %d to %d, want one more", before.count, after.count)
		}
		if after.reason != rbac.TokenSessionRequired || after.target != target {
			t.Fatalf("audit row reason %q target %q, want %q %q", after.reason, after.target, rbac.TokenSessionRequired, target)
		}
		return after
	}

	t.Run("write scope", func(t *testing.T) { refused(t, servertest.ArchetypeViewerA, rbac.TokenModeWrite) })
	t.Run("read scope", func(t *testing.T) { refused(t, servertest.ArchetypeViewerB, rbac.TokenModeRead) })
	t.Run("the refusal is attributed to the owner", func(t *testing.T) {
		d := refused(t, servertest.ArchetypeViewerAll, rbac.TokenModeRead)
		if want := servertest.UserID(servertest.ArchetypeViewerAll); d.actorType != "user" || d.actorID != want {
			t.Fatalf("audit actor = %s %q, want user %q", d.actorType, d.actorID, want)
		}
	})
	t.Run("session only", func(t *testing.T) {
		rec := s.tokenRequest(servertest.ArchetypeViewerA, nil, http.MethodPost, "/api/me/password")
		if rec.Code == http.StatusForbidden {
			t.Fatalf("status = 403 without a token; body %s", rec.Body)
		}
		if got := problemTypeOf(rec.Body.Bytes()); isTokenRefusal(got) {
			t.Fatalf("problem type = %q without a token", got)
		}
	})
}
