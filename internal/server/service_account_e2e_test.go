// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/server/servertest"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
)

// The five Phase 42 success criteria on the real server, from the admin's session to the service account's
// token (plan 42-20, SVC-01 to SVC-05, D-05, D-07, D-08, D-13, D-14, D-19). Every test goes through
// server.Build, the bearer authenticator, the Checker and the routes.

// saSession is one signed-in session of an archetype: the cookie and the CSRF token of its writes.
type saSession struct {
	cookie *http.Cookie
	csrf   string
}

func (s *bearerServer) saSessionOf(a servertest.Archetype) saSession {
	s.t.Helper()
	cookie, csrf := servertest.SessionFor(s.t, s.srv, s.ids[a])
	return saSession{cookie: cookie, csrf: csrf}
}

// as serves a request in the session's name.
func (s *bearerServer) as(sess saSession, method, path, body string) *httptest.ResponseRecorder {
	s.t.Helper()
	return s.call(bearerCall{Method: method, Path: path, Body: body, Cookie: sess.cookie, CSRF: sess.csrf})
}

// saCreate has the session create a service account and returns its ID.
func (s *bearerServer) saCreate(sess saSession, name string) string {
	s.t.Helper()
	rec := s.as(sess, http.MethodPost, "/api/service-accounts", fmt.Sprintf(`{"name":%q}`, name))
	if rec.Code != http.StatusCreated {
		s.t.Fatalf("create service account %q = %d, want 201; body %s", name, rec.Code, rec.Body)
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.ID == "" {
		s.t.Fatalf("create service account %q: no id in %s (err %v)", name, rec.Body, err)
	}
	return out.ID
}

// saGrant has the session give the account a role on one environment through the user grants route.
func (s *bearerServer) saGrant(sess saSession, id, envID, role string) {
	s.t.Helper()
	rec := s.as(sess, http.MethodPut, "/api/users/"+id+"/grants", fmt.Sprintf(`{"scope":"env","envId":%q,"role":%q}`, envID, role))
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		s.t.Fatalf("grant %s on %s = %d, want 200 or 201; body %s", role, envID, rec.Code, rec.Body)
	}
}

// saToken has the session mint a read token for the account and returns the secret and the token's ID.
func (s *bearerServer) saToken(sess saSession, id, name string) (secret, tokenID string) {
	s.t.Helper()
	rec := s.as(sess, http.MethodPost, "/api/service-accounts/"+id+"/tokens", fmt.Sprintf(`{"name":%q}`, name))
	if rec.Code != http.StatusCreated {
		s.t.Fatalf("create token = %d, want 201; body %s", rec.Code, rec.Body)
	}
	var out struct {
		Secret string `json:"secret"`
		Token  struct {
			ID string `json:"id"`
		} `json:"token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Secret == "" || out.Token.ID == "" {
		s.t.Fatalf("create token: no secret in the answer (err %v)", err)
	}
	if !strings.HasPrefix(out.Secret, auth.PrefixService) {
		s.t.Fatalf("the secret starts with %q, want %q", out.Secret[:4], auth.PrefixService)
	}
	return out.Secret, out.Token.ID
}

// saWriteToken stores a write token, all environments, for the account. The route asks for the admin's own
// password, which the seeded archetypes never have, so the row goes in the way mintScoped puts one in.
func (s *bearerServer) saWriteToken(id, name string) string {
	s.t.Helper()
	raw, err := auth.NewToken(auth.PrefixService, rand.Reader)
	if err != nil {
		s.t.Fatal(err)
	}
	err = s.srv.Store().Q.InsertAPIToken(s.t.Context(), sqlc.InsertAPITokenParams{
		ID: uuid.Must(uuid.NewV7()).String(), OwnerID: id, Name: name, Hash: auth.HashToken(raw), Hint: auth.TokenHint(raw),
		Mode: "write", EnvScope: "all", CreatedAt: s.clk.now().UnixNano(), CreatedBy: s.ids[servertest.ArchetypeInstanceAdmin],
	})
	if err != nil {
		s.t.Fatal(err)
	}
	return raw
}

func saEnvStacks(envID string) string { return "/api/env/" + envID + "/stacks" }

// TestServiceAccountEndToEnd is the tracer: an instance admin creates a service account, grants it Operator on
// environment A and mints a token; a script uses it like a personal token of a user with the same grant
// (SVC-01, SVC-03, success criteria 1 and 3).
func TestServiceAccountEndToEnd(t *testing.T) {
	s := newBearerServer(t, nil, nil)
	admin := s.saSessionOf(servertest.ArchetypeInstanceAdmin)

	id := s.saCreate(admin, "deploy-bot")
	s.saGrant(admin, id, envA, "operator")
	secret, _ := s.saToken(admin, id, "ci")

	me := s.call(bearerCall{Path: "/api/me", Token: secret})
	if me.Code != http.StatusOK {
		t.Fatalf("GET /api/me with the service account's token = %d, want 200; body %s", me.Code, me.Body)
	}
	if got := meUserID(t, me); got != id {
		t.Fatalf("/api/me answered as %q, want the service account %q", got, id)
	}

	// A personal token of a user holding the same grant is the yardstick.
	personal, _ := s.mint(servertest.ArchetypeOperatorA, "same-grant", nil)
	for _, env := range []struct {
		id   string
		want int
	}{{envA, http.StatusOK}, {envB, http.StatusNotFound}} {
		got := s.call(bearerCall{Path: saEnvStacks(env.id), Token: secret})
		ref := s.call(bearerCall{Path: saEnvStacks(env.id), Token: personal})
		if got.Code != env.want {
			t.Fatalf("the service account's token on %s = %d, want %d; body %s", saEnvStacks(env.id), got.Code, env.want, got.Body)
		}
		if got.Code != ref.Code || problemTypeOf(got.Body.Bytes()) != problemTypeOf(ref.Body.Bytes()) {
			t.Fatalf("on %s the service account's token was answered %d %q, a personal token with the same grant %d %q",
				saEnvStacks(env.id), got.Code, problemTypeOf(got.Body.Bytes()), ref.Code, problemTypeOf(ref.Body.Bytes()))
		}
	}
}
