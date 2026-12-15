// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/server/servertest"
)

// TestTokenRouteOverrides runs the routes whose annotation is stricter than their
// permission through the real server (D-02, D-07, D-08): logs and other reads that
// reveal or act are Never, shells and credential reveal are SessionOnly. Every
// route is refused to an Env Admin's and an instance admin's read and write
// scopes with its code, each refusal is audited, and the owner's session alone is
// not refused by the token policy. It uses the shared token harness of
// token_gate_test.go and declares no helper of its own.
func TestTokenRouteOverrides(t *testing.T) {
	s := newTokenServer(t)
	routes := []struct {
		method, pattern, code string
	}{
		// D-07, D-23: logs are shown unmasked, so no token reads them.
		{http.MethodGet, "/api/env/{envId}/containers/{containerId}/logs", rbac.TokenNotPermitted},
		{http.MethodGet, "/api/env/{envId}/containers/{containerId}/logs/stream", rbac.TokenNotPermitted},
		{http.MethodGet, "/api/env/{envId}/containers/{containerId}/logs/download", rbac.TokenNotPermitted},
		{http.MethodGet, "/api/env/{envId}/services/{serviceId}/logs", rbac.TokenNotPermitted},
		{http.MethodGet, "/api/env/{envId}/services/{serviceId}/logs/stream", rbac.TokenNotPermitted},
		{http.MethodGet, "/api/env/{envId}/services/{serviceId}/logs/download", rbac.TokenNotPermitted},
		// CP-5: stack and unmanaged-stack logs and the janitor's evidence too.
		{http.MethodGet, "/api/env/{envId}/stacks/{stackId}/logs/stream", rbac.TokenNotPermitted},
		{http.MethodGet, "/api/env/{envId}/stacks/{stackId}/logs/download", rbac.TokenNotPermitted},
		{http.MethodGet, "/api/env/{envId}/unmanaged-stacks/{name}/logs/stream", rbac.TokenNotPermitted},
		{http.MethodGet, "/api/env/{envId}/unmanaged-stacks/{name}/logs/download", rbac.TokenNotPermitted},
		{http.MethodGet, "/api/env/{envId}/janitor/runs/{runId}/items/{seq}/evidence", rbac.TokenNotPermitted},
		// D-07: a long engine walk on every node.
		{http.MethodGet, "/api/env/{envId}/volumes/sizes", rbac.TokenNotPermitted},
		// D-07, CP-5, CP-6: outbound registry lookups with stored credentials.
		{http.MethodGet, "/api/env/{envId}/images/tags", rbac.TokenNotPermitted},
		{http.MethodPost, "/api/env/{envId}/images/tags/details", rbac.TokenNotPermitted},
		{http.MethodGet, "/api/registries/tags", rbac.TokenNotPermitted},
		{http.MethodPost, "/api/registries/tags/details", rbac.TokenNotPermitted},
		// CP-2, G5: a policy write gated by images.read today.
		{http.MethodPut, "/api/env/{envId}/vulns/scan/policy", rbac.TokenNotPermitted},
		// Review WR-01: turning on auto-deploy registers an automation that runs
		// with the owner's full, un-narrowed authority after the token is gone.
		{http.MethodPut, "/api/env/{envId}/stacks/{stackId}/git/auto-deploy", rbac.TokenNotPermitted},
		// D-07, D-08: a shell is for a signed-in person: open, attach (the
		// WebSocket upgrade, sent here as a plain GET because the gate refuses
		// before any upgrade), list and end one's own, and the shells.manage
		// administrator's list and end.
		{http.MethodPost, "/api/env/{envId}/containers/{containerId}/shell", rbac.TokenSessionRequired},
		{http.MethodGet, "/api/env/{envId}/shell-sessions/{sessionId}/ws", rbac.TokenSessionRequired},
		{http.MethodGet, "/api/env/{envId}/shells", rbac.TokenSessionRequired},
		{http.MethodDelete, "/api/env/{envId}/shells/{shellId}", rbac.TokenSessionRequired},
		{http.MethodGet, "/api/env/{envId}/active-shells", rbac.TokenSessionRequired},
		{http.MethodDelete, "/api/env/{envId}/active-shells/{shellId}", rbac.TokenSessionRequired},
		// D-07, D-08: credential reveal is for a signed-in person.
		{http.MethodPost, "/api/env/{envId}/stacks/{stackId}/files/reveal", rbac.TokenSessionRequired},
		{http.MethodPost, "/api/env/{envId}/stacks/{stackId}/variables/{name}/reveal", rbac.TokenSessionRequired},
	}

	param := regexp.MustCompile(`\{[^}]+\}`)
	fill := func(pattern string) string {
		return param.ReplaceAllStringFunc(pattern, func(p string) string {
			switch p {
			case "{envId}":
				return envA
			case "{seq}":
				return "1"
			}
			return "x1"
		})
	}
	known := map[string]bool{}
	for _, r := range s.srv.Routes() {
		known[r.Method+" "+r.Path] = true
	}
	owners := []servertest.Archetype{servertest.ArchetypeEnvAdminA, servertest.ArchetypeInstanceAdmin}
	modes := []rbac.TokenMode{rbac.TokenModeRead, rbac.TokenModeWrite}

	for _, rt := range routes {
		target := rt.method + " " + rt.pattern
		t.Run(target, func(t *testing.T) {
			// The route is looked up in the router, so a renamed route fails here
			// instead of passing on a 404.
			if !known[target] {
				t.Fatalf("%s is not in the router", target)
			}
			path := fill(rt.pattern)
			for _, owner := range owners {
				for _, mode := range modes {
					// The refusal coalescer folds a repeat of one user's refusal on
					// one route and reason into a count (D-20). Closing its windows
					// first makes this refusal a row of its own.
					if err := s.srv.Refusals().Flush(t.Context()); err != nil {
						t.Fatal(err)
					}
					before := s.denials()
					scope := &rbac.TokenScope{ID: "tok-override-" + string(owner) + "-" + mode.String(), Mode: mode, EnvScope: rbac.TokenEnvsAll}
					rec := s.tokenRequest(owner, scope, rt.method, path)
					if rec.Code != http.StatusForbidden {
						t.Fatalf("%s as %s with a %s scope: status %d, want 403; body %s", target, owner, mode, rec.Code, rec.Body)
					}
					if got := problemTypeOf(rec.Body.Bytes()); got != rt.code {
						t.Fatalf("%s as %s with a %s scope: problem type %q, want %q", target, owner, mode, got, rt.code)
					}
					after := s.denials()
					if after.count != before.count+1 || after.reason != rt.code || after.target != target {
						t.Fatalf("%s as %s with a %s scope: audit rows %d to %d, newest reason %q target %q; want one more with %q on %q",
							target, owner, mode, before.count, after.count, after.reason, after.target, rt.code, target)
					}
				}
			}
			// The browser path is unchanged: the session alone is not refused by
			// the token policy, whatever the handler then answers.
			rec := s.tokenRequest(servertest.ArchetypeEnvAdminA, nil, rt.method, path)
			if got := problemTypeOf(rec.Body.Bytes()); isTokenRefusal(got) {
				t.Fatalf("%s with the session alone: problem type %q", target, got)
			}
		})
	}

	// T-39-21: the shell attach is refused before the upgrade, so a token never
	// holds a shell's WebSocket: the answer is a plain JSON problem, never a 101.
	t.Run("the shell WebSocket upgrade refuses a token before the upgrade", func(t *testing.T) {
		const ws = "/api/env/{envId}/shell-sessions/{sessionId}/ws"
		if !known[http.MethodGet+" "+ws] {
			t.Fatalf("GET %s is not in the router", ws)
		}
		scope := &rbac.TokenScope{ID: "tok-override-ws", Mode: rbac.TokenModeRead, EnvScope: rbac.TokenEnvsAll}
		rec := s.tokenRequest(servertest.ArchetypeOperatorAExec, scope, http.MethodGet, fill(ws))
		if rec.Code == http.StatusSwitchingProtocols || rec.Header().Get("Upgrade") != "" {
			t.Fatalf("GET %s with a read scope upgraded: status %d, Upgrade %q", ws, rec.Code, rec.Header().Get("Upgrade"))
		}
		if rec.Code != http.StatusForbidden {
			t.Fatalf("GET %s with a read scope: status %d, want 403; body %s", ws, rec.Code, rec.Body)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/problem+json") {
			t.Fatalf("GET %s with a read scope: Content-Type %q, want a JSON problem", ws, ct)
		}
		if got := problemTypeOf(rec.Body.Bytes()); got != rbac.TokenSessionRequired {
			t.Fatalf("GET %s with a read scope: problem type %q, want %q", ws, got, rbac.TokenSessionRequired)
		}
	})
}
