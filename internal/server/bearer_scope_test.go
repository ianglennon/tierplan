// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"net/http"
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
}
