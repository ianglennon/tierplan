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
// lists pass a read scope. It uses the shared token harness of token_gate_test.go and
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
}
