// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"net/http"
	"testing"

	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/server/servertest"
)

// TestTokenSelfServiceLists runs the job, git, stack and findings self-service lists
// through the real server under token scopes (TSCP-02, TSCP-05, D-07, CP-6, CP-8): the
// lists pass a read scope, a pull cancel needs a write scope and the pull stream is
// session only. It uses the shared token harness of token_gate_test.go and
// declares no helper of its own.
func TestTokenSelfServiceLists(t *testing.T) {
	s := newTokenServer(t)
	scope := func(id string, mode rbac.TokenMode, env rbac.TokenEnvScope, envs ...string) *rbac.TokenScope {
		return &rbac.TokenScope{ID: "tok-lists-" + id, Mode: mode, EnvScope: env, Envs: envs}
	}
	readAll := func(id string) *rbac.TokenScope {
		return scope(id, rbac.TokenModeRead, rbac.TokenEnvsAll)
	}

	t.Run("the pull list passes a read scope", func(t *testing.T) {
		rec := s.tokenRequest(servertest.ArchetypeViewerAll, readAll("pulls"), http.MethodGet, "/api/pulls")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/pulls with a read scope: status %d, want 200; body %s", rec.Code, rec.Body)
		}
		if got := problemTypeOf(rec.Body.Bytes()); isTokenRefusal(got) {
			t.Fatalf("GET /api/pulls with a read scope: refused %q", got)
		}
	})

	// refused expects the token gate to answer 403 with the problem type want.
	refused := func(t *testing.T, a servertest.Archetype, sc *rbac.TokenScope, method, path, want string) {
		t.Helper()
		rec := s.tokenRequest(a, sc, method, path)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s with a %s scope: status %d, want 403; body %s", method, path, sc.Mode, rec.Code, rec.Body)
		}
		if got := problemTypeOf(rec.Body.Bytes()); got != want {
			t.Fatalf("%s %s with a %s scope: problem type %q, want %q", method, path, sc.Mode, got, want)
		}
	}
	// passes expects the token gate to let the request through: whatever the
	// handler answers, it is none of the three token refusals.
	passes := func(t *testing.T, a servertest.Archetype, sc *rbac.TokenScope, method, path string) int {
		t.Helper()
		rec := s.tokenRequest(a, sc, method, path)
		if got := problemTypeOf(rec.Body.Bytes()); isTokenRefusal(got) {
			t.Fatalf("%s %s with a %s scope: refused %q (status %d); body %s", method, path, sc.Mode, got, rec.Code, rec.Body)
		}
		return rec.Code
	}

	t.Run("a pull cancel needs a write scope", func(t *testing.T) {
		refused(t, servertest.ArchetypeViewerAll, readAll("cancel-read"), http.MethodPost, "/api/pulls/job-missing/cancel", rbac.TokenReadOnly)
	})

	t.Run("the pull stream is session only", func(t *testing.T) {
		refused(t, servertest.ArchetypeViewerAll, readAll("stream-read"), http.MethodGet, "/api/pulls/job-missing/stream", rbac.TokenSessionRequired)
		refused(t, servertest.ArchetypeOperatorA, scope("stream-write", rbac.TokenModeWrite, rbac.TokenEnvsAll),
			http.MethodGet, "/api/pulls/job-missing/stream", rbac.TokenSessionRequired)
	})

	t.Run("the pull detail and job lists pass a read scope", func(t *testing.T) {
		// A pull that does not exist is the handler's own 404, not a token code.
		if code := passes(t, servertest.ArchetypeViewerAll, readAll("pull-detail"), http.MethodGet, "/api/pulls/job-missing"); code != http.StatusNotFound {
			t.Fatalf("GET /api/pulls/job-missing with a read scope: status %d, want 404", code)
		}
		for _, path := range []string{"/api/update-jobs", "/api/janitor-jobs"} {
			if code := passes(t, servertest.ArchetypeViewerAll, readAll("jobs"), http.MethodGet, path); code != http.StatusOK {
				t.Fatalf("GET %s with a read scope: status %d, want 200", path, code)
			}
		}
	})
}
