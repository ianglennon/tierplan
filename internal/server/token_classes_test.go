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

// TestTokenClassesThroughTheGate runs the three permission classes through the
// real route gate (D-01, D-03) for an Operator-on-A owner: containers.read is
// Read, so a read scope passes; containers.control is Write, so a read scope is
// refused token_read_only and a write scope passes; volumes.delete is Never, so
// both scopes are refused token_not_permitted. A route that passes may still
// fail in its handler (the request names no container), so a pass is only "not
// refused with a token code".
func TestTokenClassesThroughTheGate(t *testing.T) {
	s := newTokenServer(t)
	const owner = servertest.ArchetypeOperatorA
	scopeOf := func(mode rbac.TokenMode) *rbac.TokenScope {
		return &rbac.TokenScope{ID: "tok-classes-" + mode.String(), Mode: mode, EnvScope: rbac.TokenEnvsAll}
	}

	// The first POST containers.control route under the environment's
	// containers, found in the router so the test does not hard-code a path that
	// may change. Today it is the actions route, which takes the container IDs in
	// its body; the per-container control routes are PUT and DELETE.
	const prefix = "/api/env/{envId}/containers/"
	var control string
	for _, r := range s.srv.Routes() {
		if r.Method == http.MethodPost && r.Req.Perm == rbac.PermContainersControl &&
			r.Req.Token == rbac.RouteTokenUnset && strings.HasPrefix(r.Path, prefix) {
			control = r.Path
			break
		}
	}
	if control == "" {
		t.Fatalf("no POST containers.control route without a token annotation under %s", prefix)
	}
	param := regexp.MustCompile(`\{[^}]+\}`)
	fill := func(pattern string) string {
		return param.ReplaceAllStringFunc(pattern, func(p string) string {
			if p == "{envId}" {
				return envA
			}
			return "c0ffee"
		})
	}
	const volumesDelete = "/api/env/{envId}/volumes/delete"
	for _, r := range s.srv.Routes() {
		if r.Method == http.MethodPost && r.Path == volumesDelete &&
			(r.Req.Perm != rbac.PermVolumesDelete || r.Req.Token != rbac.RouteTokenUnset) {
			t.Fatalf("POST %s is %+v, want volumes.delete with no token annotation", volumesDelete, r.Req)
		}
	}

	refused := func(t *testing.T, mode rbac.TokenMode, method, path, code string, audited bool) {
		t.Helper()
		before := s.denials()
		rec := s.tokenRequest(owner, scopeOf(mode), method, path)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s with a %s scope: status %d, want 403; body %s", method, path, mode, rec.Code, rec.Body)
		}
		if got := problemTypeOf(rec.Body.Bytes()); got != code {
			t.Fatalf("%s %s with a %s scope: problem type %q, want %q", method, path, mode, got, code)
		}
		if !audited {
			return
		}
		after := s.denials()
		if after.count != before.count+1 || after.reason != code {
			t.Fatalf("audit rows %d to %d, newest reason %q; want one more with %q", before.count, after.count, after.reason, code)
		}
	}
	passes := func(t *testing.T, mode rbac.TokenMode, method, path string) {
		t.Helper()
		rec := s.tokenRequest(owner, scopeOf(mode), method, path)
		if got := problemTypeOf(rec.Body.Bytes()); isTokenRefusal(got) {
			t.Fatalf("%s %s with a %s scope: refused %d %q; body %s", method, path, mode, rec.Code, got, rec.Body)
		}
	}

	t.Run("read scope reads containers (containers.read is read)", func(t *testing.T) {
		passes(t, rbac.TokenModeRead, http.MethodGet, "/api/env/"+envA+"/containers")
	})
	t.Run("read scope cannot control a container (containers.control is write)", func(t *testing.T) {
		refused(t, rbac.TokenModeRead, http.MethodPost, fill(control), rbac.TokenReadOnly, true)
	})
	t.Run("write scope controls a container (containers.control is write)", func(t *testing.T) {
		passes(t, rbac.TokenModeWrite, http.MethodPost, fill(control))
	})
	t.Run("no scope deletes volumes (volumes.delete is never)", func(t *testing.T) {
		path := fill(volumesDelete)
		refused(t, rbac.TokenModeRead, http.MethodPost, path, rbac.TokenNotPermitted, true)
		// The coalescer folds a second refusal of one user on one route and
		// reason into a counter (D-20), so the write scope checks the answer only.
		refused(t, rbac.TokenModeWrite, http.MethodPost, path, rbac.TokenNotPermitted, false)
	})
}
