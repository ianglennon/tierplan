// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"net/http"
	"testing"

	"github.com/ianglennon/tierplan/internal/server/servertest"
)

// putSwitch sends the instance admin's PUT /api/settings/api-tokens with a session
// cookie and CSRF token, like the settings page does.
func (s *bearerServer) putSwitch(enabled bool) int {
	s.t.Helper()
	cookie, csrf := servertest.SessionFor(s.t, s.srv, s.ids[servertest.ArchetypeInstanceAdmin])
	body := `{"enabled":false}`
	if enabled {
		body = `{"enabled":true}`
	}
	return s.call(bearerCall{Method: http.MethodPut, Path: "/api/settings/api-tokens", Body: body, Cookie: cookie, CSRF: csrf}).Code
}

// TestBearerSwitch pins the server-wide switch (D-11, TADM-02): while it is off
// every token is refused first, with 403 api_tokens_disabled.
func TestBearerSwitch(t *testing.T) {
	s := newBearerServer(t, nil, nil)
	const path = "/api/fleet/summary"

	t.Run("off refuses every token", func(t *testing.T) {
		raw, _ := s.mint(servertest.ArchetypeViewerAll, "ci", nil)
		if rec := s.call(bearerCall{Path: path, Token: raw}); rec.Code != http.StatusOK {
			t.Fatalf("before: status = %d, want 200; body %s", rec.Code, rec.Body)
		}
		if got := s.putSwitch(false); got != http.StatusOK {
			t.Fatalf("PUT off answered %d, want 200", got)
		}
		rec := s.call(bearerCall{Path: path, Token: raw})
		if rec.Code != http.StatusForbidden {
			t.Fatalf("after: status = %d, want 403; body %s", rec.Code, rec.Body)
		}
		if got := problemTypeOf(rec.Body.Bytes()); got != "api_tokens_disabled" {
			t.Fatalf("problem type = %q, want api_tokens_disabled", got)
		}
	})
}
