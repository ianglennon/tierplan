// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/server/servertest"
)

// TestBearerQuery pins D-05 through the real server: a token in the query string
// is refused 400 token_in_query before authentication, and the same token in an
// Authorization header is accepted.
func TestBearerQuery(t *testing.T) {
	s := newBearerServer(t, nil, nil)
	raw, _ := s.mint(servertest.ArchetypeViewerAll, "ci", nil)

	rec := s.call(bearerCall{Path: "/api/fleet/summary?access_token=" + raw})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body %s", rec.Code, rec.Body)
	}
	var problem struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &problem); err != nil || problem.Type != "token_in_query" {
		t.Fatalf("problem type = %q (err %v), want token_in_query", problem.Type, err)
	}
	if strings.Contains(rec.Body.String(), raw) {
		t.Fatal("the 400 body echoes the token")
	}

	if rec := s.call(bearerCall{Path: "/api/fleet/summary", Token: raw}); rec.Code != http.StatusOK {
		t.Fatalf("header token: status = %d, want 200; body %s", rec.Code, rec.Body)
	}
}
