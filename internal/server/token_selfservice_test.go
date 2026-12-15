// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"encoding/json"
	"net/http"
	"slices"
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

	// envIDs sends a GET as viewer-all and returns the environment IDs the answer
	// names, sorted and without repeats, through pick over the decoded body.
	envIDs := func(t *testing.T, sc *rbac.TokenScope, path string, pick func(body []byte) ([]string, error)) []string {
		t.Helper()
		rec := s.tokenRequest(servertest.ArchetypeViewerAll, sc, http.MethodGet, path)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status %d, want 200; body %s", path, rec.Code, rec.Body)
		}
		ids, err := pick(rec.Body.Bytes())
		if err != nil {
			t.Fatalf("GET %s: decode: %v; body %s", path, err, rec.Body)
		}
		slices.Sort(ids)
		return slices.Compact(ids)
	}

	t.Run("the environments list narrows", func(t *testing.T) {
		list := func(body []byte) ([]string, error) {
			var b struct {
				Items []struct {
					ID string `json:"id"`
				} `json:"items"`
			}
			err := json.Unmarshal(body, &b)
			ids := []string{}
			for _, it := range b.Items {
				ids = append(ids, it.ID)
			}
			return ids, err
		}
		session := envIDs(t, nil, "/api/environments", list)
		if want := []string{envA, envB}; !slices.Equal(session, want) {
			t.Fatalf("the session lists %v, want %v", session, want)
		}
		if got := envIDs(t, readAll("envs-all"), "/api/environments", list); !slices.Equal(got, session) {
			t.Fatalf("a read scope over all environments lists %v, want the session's %v", got, session)
		}
		if got := envIDs(t, readListed("envs-a", envA), "/api/environments", list); !slices.Equal(got, []string{envA}) {
			t.Fatalf("a read scope listing A lists %v, want [%s]", got, envA)
		}
		if got := envIDs(t, readListed("envs-none"), "/api/environments", list); len(got) != 0 {
			t.Fatalf("a read scope listing no environment lists %v, want none", got)
		}
	})

	t.Run("warnings and search pass a read scope", func(t *testing.T) {
		warnings := func(body []byte) ([]string, error) {
			var b struct {
				Items []struct {
					EnvID string `json:"envId"`
				} `json:"items"`
			}
			err := json.Unmarshal(body, &b)
			ids := []string{}
			for _, it := range b.Items {
				if it.EnvID != "" {
					ids = append(ids, it.EnvID)
				}
			}
			return ids, err
		}
		search := func(body []byte) ([]string, error) {
			var b struct {
				Results []struct {
					EnvID string `json:"envId"`
				} `json:"results"`
				NotSearched []struct {
					EnvID string `json:"envId"`
				} `json:"notSearched"`
			}
			err := json.Unmarshal(body, &b)
			ids := []string{}
			for _, r := range b.Results {
				ids = append(ids, r.EnvID)
			}
			for _, r := range b.NotSearched {
				ids = append(ids, r.EnvID)
			}
			return ids, err
		}
		// q is at least two characters (SearchInput), so the plan's q=a would be 422.
		const searchPath = "/api/search?q=ab"
		for _, c := range []struct {
			path string
			pick func([]byte) ([]string, error)
		}{
			{"/api/environments/warnings", warnings},
			{searchPath, search},
		} {
			passes(t, servertest.ArchetypeViewerAll, readAll("ws-all"), http.MethodGet, c.path)
			// The listed [A] answer names exactly what the session's answer names
			// of A, so a narrowed scope never sees B and the check is not empty
			// when the session's answer names A.
			session := envIDs(t, nil, c.path, c.pick)
			want := []string{}
			if slices.Contains(session, envA) {
				want = append(want, envA)
			}
			if got := envIDs(t, readListed("ws-a", envA), c.path, c.pick); !slices.Equal(got, want) {
				t.Fatalf("GET %s with a read scope listing A names %v, want %v (the session names %v)", c.path, got, want, session)
			}
			if got := envIDs(t, readListed("ws-none"), c.path, c.pick); len(got) != 0 {
				t.Fatalf("GET %s with a read scope listing no environment names %v, want none", c.path, got)
			}
			t.Logf("GET %s: the session names %v", c.path, session)
		}
		if session := envIDs(t, nil, searchPath, search); !slices.Contains(session, envA) || !slices.Contains(session, envB) {
			t.Fatalf("GET %s: the session names %v, want both A and B, so the listed check is not empty", searchPath, session)
		}
	})
}
