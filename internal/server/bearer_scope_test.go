// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/server/servertest"
)

// scalePath and scaleBody are the write route the scope tests call: a Write-class
// route the Operator role may use on its own environment.
const scaleBody = `{"targets":[{"serviceId":"svc-x","replicas":1}]}`

func scalePath(envID string) string { return "/api/env/" + envID + "/services/scale" }

// TestBearerScope: the bearer builds the scope the token row stores, so a write
// token reaches write routes and a listed token sees only its environments
// (TSCP-03, TSCP-04, D-03, D-05, D-06).
func TestBearerScope(t *testing.T) {
	s := newBearerServer(t, nil, nil)

	// passedGate is the tokenNotRefused rule of enforcement_test.go: whatever the
	// handler then answers, it is no 401, no 403 and no token refusal.
	passedGate := func(t *testing.T, code int, body []byte) {
		t.Helper()
		if code == http.StatusUnauthorized || code == http.StatusForbidden || tokenCodes[problemTypeOf(body)] {
			t.Fatalf("status = %d, body %s; want the policy to let it through", code, body)
		}
	}

	t.Run("write passes the gate on a write route", func(t *testing.T) {
		raw, _ := s.mintScoped(servertest.ArchetypeOperatorA, "writer", "write", "all", nil, nil)
		rec := s.call(bearerCall{Method: http.MethodPost, Path: scalePath(envA), Token: raw, Body: scaleBody})
		passedGate(t, rec.Code, rec.Body.Bytes())

		readRaw, _ := s.mintScoped(servertest.ArchetypeOperatorA, "reader", "read", "all", nil, nil)
		rec = s.call(bearerCall{Method: http.MethodPost, Path: scalePath(envA), Token: readRaw, Body: scaleBody})
		if rec.Code != http.StatusForbidden || problemTypeOf(rec.Body.Bytes()) != rbac.TokenReadOnly {
			t.Fatalf("read token: status = %d, body %s; want 403 %s", rec.Code, rec.Body, rbac.TokenReadOnly)
		}
	})
	statusIs := func(t *testing.T, rec *httptest.ResponseRecorder, want int) {
		t.Helper()
		if rec.Code != want {
			t.Fatalf("status = %d, want %d; body %s", rec.Code, want, rec.Body)
		}
	}
	notFoundEnv := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		if rec.Code != http.StatusNotFound || problemTypeOf(rec.Body.Bytes()) != "environment_not_found" {
			t.Fatalf("status = %d, body %s; want 404 environment_not_found", rec.Code, rec.Body)
		}
	}
	envIDsOf := func(t *testing.T, rec *httptest.ResponseRecorder) []string {
		t.Helper()
		statusIs(t, rec, http.StatusOK)
		var list struct {
			Items []struct {
				ID string `json:"id"`
			} `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
			t.Fatal(err)
		}
		ids := make([]string, 0, len(list.Items))
		for _, it := range list.Items {
			ids = append(ids, it.ID)
		}
		slices.Sort(ids)
		return ids
	}

	t.Run("read all", func(t *testing.T) {
		raw, _ := s.mintScoped(servertest.ArchetypeViewerAll, "read-all", "read", "all", nil, nil)
		statusIs(t, s.call(bearerCall{Path: "/api/fleet/summary", Token: raw}), http.StatusOK)
		rec := s.call(bearerCall{Method: http.MethodPost, Path: scalePath(envA), Token: raw, Body: scaleBody})
		if rec.Code != http.StatusForbidden || problemTypeOf(rec.Body.Bytes()) != rbac.TokenReadOnly {
			t.Fatalf("status = %d, body %s; want 403 %s", rec.Code, rec.Body, rbac.TokenReadOnly)
		}
	})

	t.Run("write all, owner limits", func(t *testing.T) {
		raw, _ := s.mintScoped(servertest.ArchetypeOperatorA, "write-all", "write", "all", nil, nil)
		notFoundEnv(t, s.call(bearerCall{Path: "/api/env/" + envB + "/stacks", Token: raw}))
		// The owner's own session answers the same, so the token holds no more than the owner.
		cookie := s.cookieFor(servertest.ArchetypeOperatorA)
		notFoundEnv(t, s.call(bearerCall{Path: "/api/env/" + envB + "/stacks", Cookie: cookie}))
	})

	t.Run("read listed", func(t *testing.T) {
		raw, _ := s.mintScoped(servertest.ArchetypeViewerAll, "read-listed", "read", "listed", []string{envA}, nil)
		statusIs(t, s.call(bearerCall{Path: "/api/env/" + envA + "/stacks", Token: raw}), http.StatusOK)
		unseen := s.call(bearerCall{Path: "/api/env/" + envB + "/stacks", Token: raw})
		notFoundEnv(t, unseen)
		missing := s.call(bearerCall{Path: "/api/env/" + envMissing + "/stacks", Token: raw})
		notFoundEnv(t, missing)
		if unseen.Body.String() != missing.Body.String() {
			t.Fatalf("an unlisted environment answers %q, a missing one %q; want the same body", unseen.Body, missing.Body)
		}
		if got := envIDsOf(t, s.call(bearerCall{Path: "/api/environments", Token: raw})); !slices.Equal(got, []string{envA}) {
			t.Fatalf("environments = %v, want [%s]", got, envA)
		}
	})

	t.Run("write listed outside the owner", func(t *testing.T) {
		raw, _ := s.mintScoped(servertest.ArchetypeOperatorA, "write-listed-b", "write", "listed", []string{envB}, nil)
		notFoundEnv(t, s.call(bearerCall{Method: http.MethodPost, Path: scalePath(envA), Token: raw, Body: scaleBody}))
		notFoundEnv(t, s.call(bearerCall{Method: http.MethodPost, Path: scalePath(envB), Token: raw, Body: scaleBody}))
	})

	t.Run("listed with zero rows", func(t *testing.T) {
		raw, _ := s.mintScoped(servertest.ArchetypeOperatorA, "listed-none", "write", "listed", nil, nil)
		me := s.call(bearerCall{Path: "/api/me", Token: raw})
		statusIs(t, me, http.StatusOK)
		if got := meUserID(t, me); got != s.ids[servertest.ArchetypeOperatorA] {
			t.Fatalf("answered as %q, want the owner %q", got, s.ids[servertest.ArchetypeOperatorA])
		}
		if got := envIDsOf(t, s.call(bearerCall{Path: "/api/environments", Token: raw})); len(got) != 0 {
			t.Fatalf("environments = %v, want none", got)
		}
		notFoundEnv(t, s.call(bearerCall{Path: "/api/env/" + envA + "/stacks", Token: raw}))
	})

	t.Run("env rows are read per request", func(t *testing.T) {
		const throwaway = "01980000-0000-7000-8000-0000000000c1"
		servertest.EnsureEnvironments(t, s.srv.Store(), throwaway)
		raw, _ := s.mintScoped(servertest.ArchetypeViewerAll, "per-request", "read", "listed", []string{throwaway}, nil)
		path := "/api/env/" + throwaway + "/stacks"
		statusIs(t, s.call(bearerCall{Path: path, Token: raw}), http.StatusOK)
		if _, err := s.srv.Store().Write.Exec(`DELETE FROM environments WHERE id = ?`, throwaway); err != nil {
			t.Fatal(err)
		}
		notFoundEnv(t, s.call(bearerCall{Path: path, Token: raw}))
		// The token still authenticates and now holds nothing: it was never widened to All.
		statusIs(t, s.call(bearerCall{Path: "/api/me", Token: raw}), http.StatusOK)
		if got := envIDsOf(t, s.call(bearerCall{Path: "/api/environments", Token: raw})); len(got) != 0 {
			t.Fatalf("environments = %v after the listed one was deleted, want none", got)
		}
	})
}
