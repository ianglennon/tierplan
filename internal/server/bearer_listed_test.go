// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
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

	// get is a GET with the token.
	get := func(raw, path string) *httptest.ResponseRecorder {
		return s.call(bearerCall{Path: path, Token: raw})
	}
	// mustNotMention fails when a body of a surface holds the ID or the name of the unlisted environment.
	mustNotMention := func(t *testing.T, what string, rec *httptest.ResponseRecorder, envID string) {
		t.Helper()
		if strings.Contains(rec.Body.String(), envID) {
			t.Fatalf("%s names the unlisted environment %s: %s", what, envID, rec.Body)
		}
	}
	idsOf := func(t *testing.T, rec *httptest.ResponseRecorder) []string {
		t.Helper()
		status(t, rec, http.StatusOK)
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

	t.Run("fleet summary counts only the list", func(t *testing.T) {
		all, _ := s.mint(servertest.ArchetypeViewerAll, "summary-all", nil)
		narrow, _ := createListed(t, servertest.ArchetypeViewerAll, "summary-narrow", "read", envA)
		total := func(raw string) (int, *httptest.ResponseRecorder) {
			rec := get(raw, "/api/fleet/summary")
			status(t, rec, http.StatusOK)
			var body struct {
				Environments struct {
					Total int `json:"total"`
				} `json:"environments"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			return body.Environments.Total, rec
		}
		if got, _ := total(all); got != 2 {
			t.Fatalf("a token over every environment counts %d, want 2", got)
		}
		got, rec := total(narrow)
		if got != 1 {
			t.Fatalf("a token listing envA counts %d, want 1; body %s", got, rec.Body)
		}
		mustNotMention(t, "the fleet summary", rec, envB)
	})

	t.Run("lists carry nothing outside the list", func(t *testing.T) {
		all, _ := s.mint(servertest.ArchetypeViewerAll, "lists-all", nil)
		narrow, _ := createListed(t, servertest.ArchetypeViewerAll, "lists-narrow", "read", envA)

		if got := idsOf(t, get(all, "/api/environments")); !slices.Equal(got, []string{envA, envB}) {
			t.Fatalf("a token over every environment lists %v, want A and B", got)
		}
		if got := idsOf(t, get(narrow, "/api/environments")); !slices.Equal(got, []string{envA}) {
			t.Fatalf("environments = %v, want [%s]", got, envA)
		}
		// With no agent connected, every environment the caller may read is named as not searched: B is named
		// for the wide token and never for the narrow one.
		wide := get(all, "/api/search?q=env")
		status(t, wide, http.StatusOK)
		if !strings.Contains(wide.Body.String(), envB) {
			t.Fatalf("the unnarrowed search does not name environment B, so the check below proves nothing: %s", wide.Body)
		}
		for _, path := range []string{
			"/api/search?q=env", "/api/search?q=" + envB, "/api/search?q=env&env=" + envB,
			"/api/stacks", "/api/stack-jobs", "/api/update-jobs", "/api/janitor-jobs",
		} {
			rec := get(narrow, path)
			status(t, rec, http.StatusOK)
			mustNotMention(t, "GET "+path, rec, envB)
			mustNotMention(t, "GET "+path, rec, "env "+envB)
		}
	})

	t.Run("an unlisted environment answers like a missing one", func(t *testing.T) {
		narrow, _ := createListed(t, servertest.ArchetypeViewerAll, "resources-narrow", "read", envA)
		missingID := uuid.Must(uuid.NewV7()).String()
		const job = "01980000-0000-7000-8000-0000000000e1"
		for _, suffix := range []string{
			"/stacks", "/stacks/some-stack", "/update-jobs/" + job, "/update-jobs/" + job + "/stream",
			"/summary", "/containers", "/events", "/events/stream", "/address-space",
		} {
			unlisted := get(narrow, "/api/env/"+envB+suffix)
			missing := get(narrow, "/api/env/"+missingID+suffix)
			sameAsMissing(t, unlisted, missing)
			mustNotMention(t, "GET "+suffix, unlisted, envB)
		}
		// The same suffix on the listed environment is not the environment 404, so the rows above compare something.
		if rec := get(narrow, "/api/env/"+envA+"/stacks"); rec.Code != http.StatusOK {
			t.Fatalf("the listed environment's stacks answer %d, want 200; body %s", rec.Code, rec.Body)
		}
	})

	t.Run("a write token is narrowed the same way", func(t *testing.T) {
		raw, _ := s.mintScoped(servertest.ArchetypeOperatorA, "writer-listed", "write", "listed", []string{envA}, nil)
		status(t, get(raw, "/api/env/"+envA+"/stacks"), http.StatusOK)
		unlisted := s.call(bearerCall{Method: http.MethodPost, Path: scalePath(envB), Token: raw, Body: scaleBody})
		missing := s.call(bearerCall{Method: http.MethodPost, Path: scalePath(envMissing), Token: raw, Body: scaleBody})
		sameAsMissing(t, unlisted, missing)
	})

	t.Run("the environments stream is session only", func(t *testing.T) {
		raw, _ := createListed(t, servertest.ArchetypeViewerAll, "stream-narrow", "read", envA)
		rec := get(raw, "/api/environments/stream")
		if rec.Code != http.StatusForbidden || problemTypeOf(rec.Body.Bytes()) != "session_required" {
			t.Fatalf("status = %d, body %s; want 403 session_required", rec.Code, rec.Body)
		}
	})

	// snapshot reads every column of the owner's token rows and their environments except
	// the last-used pair, which each request moves.
	snapshot := func(t *testing.T) string {
		t.Helper()
		var out strings.Builder
		rows, err := s.srv.Store().Read.Query(`SELECT id, owner_id, name, hex(hash), hint, mode, env_scope, created_at, created_by,
 expires_at, revoked_at, revoked_by, hex(prev_hash), prev_hint, prev_expires_at FROM api_tokens ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(&out, "%v\n", vals)
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		erows, err := s.srv.Store().Read.Query(`SELECT token_id, env_id FROM api_token_envs ORDER BY token_id, env_id`)
		if err != nil {
			t.Fatal(err)
		}
		for erows.Next() {
			var tid, eid string
			if err := erows.Scan(&tid, &eid); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(&out, "%s %s\n", tid, eid)
		}
		if err := erows.Close(); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}

	// listRow reads the owner's own list through a session and returns the row of the token.
	type listedEnv struct {
		ID        string `json:"id"`
		Reachable bool   `json:"reachable"`
	}
	listRow := func(t *testing.T, a servertest.Archetype, tokenID string) (envs []listedEnv, raw string) {
		t.Helper()
		rec := s.call(bearerCall{Path: "/api/me/tokens", Cookie: s.cookieFor(a)})
		status(t, rec, http.StatusOK)
		var body struct {
			Tokens []struct {
				ID   string      `json:"id"`
				Envs []listedEnv `json:"envs"`
			} `json:"tokens"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		for _, tok := range body.Tokens {
			if tok.ID == tokenID {
				return tok.Envs, rec.Body.String()
			}
		}
		t.Fatalf("token %s is not in the list: %s", tokenID, rec.Body)
		return nil, ""
	}

	t.Run("the owner loses and regains the role", func(t *testing.T) {
		owner := s.ids[servertest.ArchetypeNoGrant]
		// The harness puts every archetype's own grants back before each request and has none for this
		// user, so the role below is the only one.
		if _, err := s.srv.Store().Write.Exec(`INSERT INTO role_assignments (id, principal_type, principal_id, role_id, env_id, created_at)
VALUES ('ra-listed-regain', 'user', ?, 'viewer', ?, 1)`, owner, envA); err != nil {
			t.Fatal(err)
		}
		raw, id := createListed(t, servertest.ArchetypeNoGrant, "regain", "read", envA)
		path := "/api/env/" + envA + "/stacks"
		status(t, get(raw, path), http.StatusOK)
		before := snapshot(t)
		if envs, _ := listRow(t, servertest.ArchetypeNoGrant, id); len(envs) != 1 || !envs[0].Reachable {
			t.Fatalf("envs = %+v, want envA reachable", envs)
		}

		if _, err := s.srv.Store().Write.Exec(`DELETE FROM role_assignments WHERE id = 'ra-listed-regain'`); err != nil {
			t.Fatal(err)
		}
		lost := get(raw, path)
		if lost.Code != http.StatusNotFound || problemTypeOf(lost.Body.Bytes()) != "environment_not_found" {
			t.Fatalf("after the role went: status = %d, body %s; want 404 environment_not_found", lost.Code, lost.Body)
		}
		if envs, _ := listRow(t, servertest.ArchetypeNoGrant, id); len(envs) != 1 || envs[0].ID != envA || envs[0].Reachable {
			t.Fatalf("envs = %+v, want envA listed and not reachable", envs)
		}
		if got := snapshot(t); got != before {
			t.Fatalf("a token row changed when the owner lost the role:\nbefore %s\nafter  %s", before, got)
		}

		if _, err := s.srv.Store().Write.Exec(`INSERT INTO role_assignments (id, principal_type, principal_id, role_id, env_id, created_at)
VALUES ('ra-listed-regain', 'user', ?, 'viewer', ?, 1)`, owner, envA); err != nil {
			t.Fatal(err)
		}
		status(t, get(raw, path), http.StatusOK)
		if envs, _ := listRow(t, servertest.ArchetypeNoGrant, id); len(envs) != 1 || !envs[0].Reachable {
			t.Fatalf("envs = %+v, want envA reachable again", envs)
		}
		if got := snapshot(t); got != before {
			t.Fatalf("a token row changed when the owner regained the role:\nbefore %s\nafter  %s", before, got)
		}
	})

	t.Run("a deleted environment leaves the list empty", func(t *testing.T) {
		const throwaway = "01980000-0000-7000-8000-0000000000c2"
		servertest.EnsureEnvironments(t, s.srv.Store(), throwaway)
		raw, id := createListed(t, servertest.ArchetypeViewerAll, "gone", "read", throwaway)
		path := "/api/env/" + throwaway + "/stacks"
		status(t, get(raw, path), http.StatusOK)

		if _, err := s.srv.Store().Write.Exec(`DELETE FROM environments WHERE id = ?`, throwaway); err != nil {
			t.Fatal(err)
		}
		rec := get(raw, path)
		if rec.Code != http.StatusNotFound || problemTypeOf(rec.Body.Bytes()) != "environment_not_found" {
			t.Fatalf("status = %d, body %s; want 404 environment_not_found", rec.Code, rec.Body)
		}
		status(t, get(raw, "/api/me"), http.StatusOK)
		if got := idsOf(t, get(raw, "/api/environments")); len(got) != 0 {
			t.Fatalf("environments = %v, want none: the token was not widened", got)
		}
		envs, body := listRow(t, servertest.ArchetypeViewerAll, id)
		if len(envs) != 0 || !strings.Contains(body, `"envs":[]`) {
			t.Fatalf("the list shows envs %+v in %s; want an empty array", envs, body)
		}
	})
}
