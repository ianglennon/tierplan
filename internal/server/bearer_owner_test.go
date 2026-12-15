// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/ianglennon/tierplan/internal/server/servertest"
)

// TestBearerFollowsOwner: a token never does more than its owner can do right now. The owner's
// grants are read on every request, disabling the owner refuses the token at once, enabling brings
// it back with no change to its row, and deleting the owner revokes it (TSCP-01, D-08, D-09).
func TestBearerFollowsOwner(t *testing.T) {
	// The grant of a user nothing re-adds: the harness puts every archetype's own grants back before
	// each request, so the narrowing tests hang a role on the user who has none of their own.
	grant := func(t *testing.T, s *bearerServer, owner, envID string) {
		t.Helper()
		if _, err := s.srv.Store().Write.Exec(`INSERT INTO role_assignments (id, principal_type, principal_id, role_id, env_id, created_at)
VALUES (?, 'user', ?, 'viewer', ?, 1)`, "ra-owner-"+envID, owner, envID); err != nil {
			t.Fatal(err)
		}
	}
	revoke := func(t *testing.T, s *bearerServer, owner, envID string) {
		t.Helper()
		if _, err := s.srv.Store().Write.Exec(`DELETE FROM role_assignments WHERE principal_id = ? AND env_id = ?`, owner, envID); err != nil {
			t.Fatal(err)
		}
	}
	envPath := func(envID string) string { return "/api/env/" + envID + "/stacks" }

	// admin is a request of the instance admin's session, which can manage users.
	admin := func(t *testing.T, s *bearerServer, method, path string) {
		t.Helper()
		cookie, csrf := servertest.SessionFor(t, s.srv, s.ids[servertest.ArchetypeInstanceAdmin])
		rec := s.call(bearerCall{Method: method, Path: path, Cookie: cookie, CSRF: csrf})
		if rec.Code != http.StatusOK && rec.Code != http.StatusNoContent {
			t.Fatalf("%s %s = %d, want 200 or 204; body %s", method, path, rec.Code, rec.Body)
		}
	}

	t.Run("demote narrows", func(t *testing.T) {
		s := newBearerServer(t, nil, nil)
		owner := s.ids[servertest.ArchetypeNoGrant]
		grant(t, s, owner, envA)
		raw, _ := s.mint(servertest.ArchetypeNoGrant, "demote", nil)
		if rec := s.call(bearerCall{Path: envPath(envA), Token: raw}); rec.Code != http.StatusOK {
			t.Fatalf("with the role: status = %d, want 200; body %s", rec.Code, rec.Body)
		}

		revoke(t, s, owner, envA)
		tok := s.call(bearerCall{Path: envPath(envA), Token: raw})
		cookie, _ := servertest.SessionFor(t, s.srv, owner)
		ses := s.call(bearerCall{Path: envPath(envA), Cookie: cookie})
		if tok.Code != http.StatusNotFound {
			t.Fatalf("after the role was removed: status = %d, want 404; body %s", tok.Code, tok.Body)
		}
		if tok.Code != ses.Code || problemTypeOf(tok.Body.Bytes()) != problemTypeOf(ses.Body.Bytes()) {
			t.Fatalf("the token was answered %d %q, the owner's own session %d %q; they must match",
				tok.Code, problemTypeOf(tok.Body.Bytes()), ses.Code, problemTypeOf(ses.Body.Bytes()))
		}
	})

	t.Run("promote widens", func(t *testing.T) {
		s := newBearerServer(t, nil, nil)
		owner := s.ids[servertest.ArchetypeNoGrant]
		raw, _ := s.mint(servertest.ArchetypeNoGrant, "promote", nil)
		if rec := s.call(bearerCall{Path: envPath(envB), Token: raw}); rec.Code != http.StatusNotFound {
			t.Fatalf("before the grant: status = %d, want 404; body %s", rec.Code, rec.Body)
		}
		grant(t, s, owner, envB)
		if rec := s.call(bearerCall{Path: envPath(envB), Token: raw}); rec.Code != http.StatusOK {
			t.Fatalf("after the grant: status = %d, want 200 on the very next request; body %s", rec.Code, rec.Body)
		}
	})

	t.Run("disable then enable", func(t *testing.T) {
		s := newBearerServer(t, nil, nil)
		owner := s.ids[servertest.ArchetypeViewerAll]
		raw, id := s.mint(servertest.ArchetypeViewerAll, "pause", nil)
		row := func() string {
			var out string
			if err := s.srv.Store().Read.QueryRow(`SELECT id || '|' || owner_id || '|' || name || '|' || hex(hash) || '|' || hint || '|' || mode || '|' ||
env_scope || '|' || created_at || '|' || created_by || '|' || COALESCE(expires_at, 'null') || '|' || COALESCE(revoked_at, 'null') || '|' ||
COALESCE(revoked_by, 'null') FROM api_tokens WHERE id = ?`, id).Scan(&out); err != nil {
				t.Fatal(err)
			}
			return out
		}
		before := row()
		if rec := s.call(bearerCall{Path: "/api/fleet/summary", Token: raw}); rec.Code != http.StatusOK {
			t.Fatalf("before: status = %d, want 200; body %s", rec.Code, rec.Body)
		}

		admin(t, s, http.MethodPost, "/api/users/"+owner+"/disable")
		if rec := s.call(bearerCall{Path: "/api/fleet/summary", Token: raw}); rec.Code != http.StatusUnauthorized {
			t.Fatalf("owner disabled: status = %d, want 401; body %s", rec.Code, rec.Body)
		}
		admin(t, s, http.MethodPost, "/api/users/"+owner+"/enable")
		if rec := s.call(bearerCall{Path: "/api/fleet/summary", Token: raw}); rec.Code != http.StatusOK {
			t.Fatalf("owner enabled again: status = %d, want 200; body %s", rec.Code, rec.Body)
		}

		if after := row(); after != before {
			t.Fatalf("disabling and enabling the owner changed the token row:\nbefore %s\nafter  %s", before, after)
		}
		var revoked *int64
		if err := s.srv.Store().Read.QueryRow(`SELECT revoked_at FROM api_tokens WHERE id = ?`, id).Scan(&revoked); err != nil {
			t.Fatal(err)
		}
		if revoked != nil {
			t.Fatal("disabling the owner revoked the token; only deleting the owner does (D-08)")
		}
	})

	t.Run("delete revokes", func(t *testing.T) {
		s := newBearerServer(t, nil, nil)
		owner := s.ids[servertest.ArchetypeViewerAll]
		raw, id := s.mint(servertest.ArchetypeViewerAll, "doomed", nil)
		if rec := s.call(bearerCall{Path: "/api/fleet/summary", Token: raw}); rec.Code != http.StatusOK {
			t.Fatalf("before: status = %d, want 200; body %s", rec.Code, rec.Body)
		}

		admin(t, s, http.MethodDelete, "/api/users/"+owner)
		if rec := s.call(bearerCall{Path: "/api/fleet/summary", Token: raw}); rec.Code != http.StatusUnauthorized {
			t.Fatalf("owner deleted: status = %d, want 401; body %s", rec.Code, rec.Body)
		}
		var revoked *int64
		if err := s.srv.Store().Read.QueryRow(`SELECT revoked_at FROM api_tokens WHERE id = ?`, id).Scan(&revoked); err != nil {
			t.Fatal(err)
		}
		if revoked == nil {
			t.Fatal("deleting the owner left the token unrevoked (D-09)")
		}
		var found bool
		for _, r := range s.auditRows("token.revoked") {
			if r.details["credential_id"] == id && (r.reason == "owner_deleted" || r.details["reason"] == "owner_deleted") {
				found = true
			}
		}
		if !found {
			t.Fatalf("no token.revoked row with reason owner_deleted for %s: %s", id, fmt.Sprint(s.auditRows("token.revoked")))
		}
	})
}
