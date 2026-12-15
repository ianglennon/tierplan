// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/server/servertest"
)

// TestTokenSelfServiceRoutes runs the fleet, environments and search self-service
// routes through the real server under token scopes (TSCP-02, D-05, D-07, CP-6):
// the read routes pass a read scope and answer only for the environments the
// scope may read, and the bulk update routes need a write scope. It uses the
// shared token harness of token_gate_test.go and declares no helper of its own.
func TestTokenSelfServiceRoutes(t *testing.T) {
	s := newTokenServer(t)
	scope := func(id string, mode rbac.TokenMode, env rbac.TokenEnvScope, envs ...string) *rbac.TokenScope {
		return &rbac.TokenScope{ID: "tok-selfservice-" + id, Mode: mode, EnvScope: env, Envs: envs}
	}
	readAll := func(id string) *rbac.TokenScope {
		return scope(id, rbac.TokenModeRead, rbac.TokenEnvsAll)
	}
	readListed := func(id string, envs ...string) *rbac.TokenScope {
		return scope(id, rbac.TokenModeRead, rbac.TokenEnvsListed, envs...)
	}
	// passes expects the token gate to let the request through: whatever the
	// handler answers, it is none of the three token refusals.
	passes := func(t *testing.T, a servertest.Archetype, sc *rbac.TokenScope, method, path string) {
		t.Helper()
		rec := s.tokenRequest(a, sc, method, path)
		if got := problemTypeOf(rec.Body.Bytes()); isTokenRefusal(got) {
			t.Fatalf("%s %s with a %s scope: refused %q (status %d); body %s", method, path, sc.Mode, got, rec.Code, rec.Body)
		}
	}
	// readOnly expects a read scope to be refused 403 token_read_only.
	readOnly := func(t *testing.T, a servertest.Archetype, sc *rbac.TokenScope, method, path string) {
		t.Helper()
		rec := s.tokenRequest(a, sc, method, path)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s with a read scope: status %d, want 403; body %s", method, path, rec.Code, rec.Body)
		}
		if got := problemTypeOf(rec.Body.Bytes()); got != rbac.TokenReadOnly {
			t.Fatalf("%s %s with a read scope: problem type %q, want %q", method, path, got, rbac.TokenReadOnly)
		}
	}

	t.Run("summary counts what the scope may read", func(t *testing.T) {
		total := func(t *testing.T, sc *rbac.TokenScope) int {
			t.Helper()
			rec := s.tokenRequest(servertest.ArchetypeViewerAll, sc, http.MethodGet, "/api/fleet/summary")
			if rec.Code != http.StatusOK {
				t.Fatalf("GET /api/fleet/summary: status %d, want 200; body %s", rec.Code, rec.Body)
			}
			var body struct {
				Environments struct {
					Total int `json:"total"`
				} `json:"environments"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("GET /api/fleet/summary: decode: %v; body %s", err, rec.Body)
			}
			return body.Environments.Total
		}
		session := total(t, nil)
		if session != 2 {
			t.Fatalf("the session counts %d environments, want 2 (A and B)", session)
		}
		if got := total(t, readAll("summary-all")); got != session {
			t.Fatalf("a read scope over all environments counts %d, want the session's %d", got, session)
		}
		if got := total(t, readListed("summary-a", envA)); got != 1 {
			t.Fatalf("a read scope listing A counts %d, want 1", got)
		}
		if got := total(t, readListed("summary-none")); got != 0 {
			t.Fatalf("a read scope listing no environment counts %d, want 0", got)
		}
	})

	t.Run("bulk updates need a write scope", func(t *testing.T) {
		for _, path := range []string{"/api/fleet/updates/run", "/api/fleet/updates/skip"} {
			readOnly(t, servertest.ArchetypeViewerAll, readAll("bulk-read"), http.MethodPost, path)
			passes(t, servertest.ArchetypeOperatorA, scope("bulk-write", rbac.TokenModeWrite, rbac.TokenEnvsAll), http.MethodPost, path)
		}
	})

	t.Run("fleet reads pass a read scope", func(t *testing.T) {
		for _, path := range []string{"/api/fleet/failing", "/api/fleet/pools", "/api/fleet/updates"} {
			passes(t, servertest.ArchetypeViewerAll, readAll("fleet-read"), http.MethodGet, path)
		}
	})

	t.Run("the update check needs a write scope", func(t *testing.T) {
		readOnly(t, servertest.ArchetypeViewerAll, readAll("check-read"), http.MethodPost, "/api/fleet/updates/check")
		passes(t, servertest.ArchetypeOperatorA, scope("check-write", rbac.TokenModeWrite, rbac.TokenEnvsAll), http.MethodPost, "/api/fleet/updates/check")
	})
}
