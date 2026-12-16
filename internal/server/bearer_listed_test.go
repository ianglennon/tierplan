// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/ianglennon/tierplan/internal/server/servertest"
)

// TestBearerListedScope proves narrowing through the real server with real listed
// bearer tokens made by the create route (TSCP-04, D-05 to D-08). It adds no
// visibility check of its own: narrowForToken is the one enforcement path, and each
// subtest asserts what it does on one surface.
func TestBearerListedScope(t *testing.T) {
	s := newBearerServer(t, nil, nil)

	// createListed makes a token through the route as the archetype's session and
	// returns its secret and ID.
	createListed := func(t *testing.T, a servertest.Archetype, name, mode string, envIDs ...string) (secret, id string) {
		t.Helper()
		cookie, csrf := servertest.SessionFor(t, s.srv, s.ids[a])
		body, err := json.Marshal(map[string]any{"name": name, "mode": mode, "envScope": "listed", "envIds": envIDs})
		if err != nil {
			t.Fatal(err)
		}
		rec := s.call(bearerCall{Method: http.MethodPost, Path: "/api/me/tokens", Cookie: cookie, CSRF: csrf, Body: string(body)})
		if rec.Code != http.StatusCreated {
			t.Fatalf("create %q: status = %d, want 201; body %s", name, rec.Code, rec.Body)
		}
		var out struct {
			Token struct {
				ID string `json:"id"`
			} `json:"token"`
			Secret string `json:"secret"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.Secret, out.Token.ID
	}
	status := func(t *testing.T, rec *httptest.ResponseRecorder, want int) {
		t.Helper()
		if rec.Code != want {
			t.Fatalf("status = %d, want %d; body %s", rec.Code, want, rec.Body)
		}
	}
	// sameAsMissing asserts the answer is the 404 of an environment that does not exist,
	// byte for byte: the same status, the same body.
	sameAsMissing := func(t *testing.T, got, missing *httptest.ResponseRecorder) {
		t.Helper()
		if got.Code != http.StatusNotFound || problemTypeOf(got.Body.Bytes()) != "environment_not_found" {
			t.Fatalf("status = %d, body %s; want 404 environment_not_found", got.Code, got.Body)
		}
		if got.Body.String() != missing.Body.String() {
			t.Fatalf("an unlisted environment answers %q, a missing one %q; want the same bytes", got.Body, missing.Body)
		}
	}

	t.Run("created through the route", func(t *testing.T) {
		raw, _ := createListed(t, servertest.ArchetypeViewerAll, "homepage", "read", envA)
		status(t, s.call(bearerCall{Path: "/api/env/" + envA + "/stacks", Token: raw}), http.StatusOK)
		unlisted := s.call(bearerCall{Path: "/api/env/" + envB + "/stacks", Token: raw})
		missing := s.call(bearerCall{Path: "/api/env/" + uuid.Must(uuid.NewV7()).String() + "/stacks", Token: raw})
		sameAsMissing(t, unlisted, missing)
		if strings.Contains(unlisted.Body.String(), envB) {
			t.Fatalf("the 404 for an unlisted environment names it: %s", unlisted.Body)
		}
	})
}
