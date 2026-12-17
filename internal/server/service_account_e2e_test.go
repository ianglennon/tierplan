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
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/server/servertest"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/internal/store/storetest"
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

// TestServiceAccountLifecycleStopsItsTokens: disable stops the token at once, enable brings it back with its row
// unchanged, delete revokes every token (SVC-04, D-13, D-14, success criterion 4).
func TestServiceAccountLifecycleStopsItsTokens(t *testing.T) {
	s := newBearerServer(t, nil, nil)
	admin := s.saSessionOf(servertest.ArchetypeInstanceAdmin)

	id := s.saCreate(admin, "lifecycle-bot")
	s.saGrant(admin, id, envA, "viewer")
	secret, tokenID := s.saToken(admin, id, "ci")
	path := saEnvStacks(envA)

	if rec := s.call(bearerCall{Path: path, Token: secret}); rec.Code != http.StatusOK {
		t.Fatalf("before: status = %d, want 200; body %s", rec.Code, rec.Body)
	}

	if rec := s.as(admin, http.MethodPost, "/api/service-accounts/"+id+"/disable", ""); rec.Code != http.StatusOK {
		t.Fatalf("disable = %d, want 200; body %s", rec.Code, rec.Body)
	}
	rec := s.call(bearerCall{Path: path, Token: secret})
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Header().Get("WWW-Authenticate"), "invalid_token") {
		t.Fatalf("disabled: status = %d, challenge %q, want 401 invalid_token; body %s", rec.Code, rec.Header().Get("WWW-Authenticate"), rec.Body)
	}
	if row := s.refusalRow(); row.reason != auth.ReasonOwnerDisabled {
		t.Fatalf("the refusal was audited with reason %q, want %q", row.reason, auth.ReasonOwnerDisabled)
	}

	// A token for a disabled account is not minted.
	rec = s.as(admin, http.MethodPost, "/api/service-accounts/"+id+"/tokens", `{"name":"second"}`)
	if rec.Code != http.StatusConflict || problemTypeOf(rec.Body.Bytes()) != "service_account_disabled" {
		t.Fatalf("create token for a disabled account = %d %q, want 409 service_account_disabled; body %s",
			rec.Code, problemTypeOf(rec.Body.Bytes()), rec.Body)
	}

	if rec := s.as(admin, http.MethodPost, "/api/service-accounts/"+id+"/enable", ""); rec.Code != http.StatusOK {
		t.Fatalf("enable = %d, want 200; body %s", rec.Code, rec.Body)
	}
	if rec := s.call(bearerCall{Path: path, Token: secret}); rec.Code != http.StatusOK {
		t.Fatalf("enabled again: status = %d, want 200 with the same token; body %s", rec.Code, rec.Body)
	}
	var revoked *int64
	if err := s.srv.Store().Read.QueryRow(`SELECT revoked_at FROM api_tokens WHERE id = ?`, tokenID).Scan(&revoked); err != nil {
		t.Fatal(err)
	}
	if revoked != nil {
		t.Fatal("disabling the account revoked its token; only deleting it does (D-13)")
	}

	if rec := s.as(admin, http.MethodDelete, "/api/service-accounts/"+id, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d, want 204; body %s", rec.Code, rec.Body)
	}
	if rec := s.call(bearerCall{Path: path, Token: secret}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("deleted: status = %d, want 401; body %s", rec.Code, rec.Body)
	}
	var live int
	if err := s.srv.Store().Read.QueryRow(`SELECT count(*) FROM api_tokens WHERE owner_id = ? AND revoked_at IS NULL`, id).Scan(&live); err != nil {
		t.Fatal(err)
	}
	if live != 0 {
		t.Fatalf("%d tokens of the deleted account are still unrevoked (D-14)", live)
	}
	var found bool
	for _, r := range s.auditRows("token.revoked") {
		if r.details["credential_id"] == tokenID && (r.reason == "owner_deleted" || r.details["reason"] == "owner_deleted") &&
			r.details["owner_kind"] == "service" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no token.revoked row with reason owner_deleted and owner_kind service for %s: %v", tokenID, s.auditRows("token.revoked"))
	}
}

// TestServiceAccountTokenStaysInsideTheTokenClasses: a service account in an Admin team acts as Admin through its
// token on the token-class routes and is still refused on the Never and SessionOnly routes (SVC-02, D-07,
// success criterion 2, T-42-55).
func TestServiceAccountTokenStaysInsideTheTokenClasses(t *testing.T) {
	s := newBearerServer(t, nil, nil)
	admin := s.saSessionOf(servertest.ArchetypeInstanceAdmin)

	id := s.saCreate(admin, "admin-team-bot")
	rec := s.as(admin, http.MethodPost, "/api/teams", `{"name":"envA-admins"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create team = %d, want 201; body %s", rec.Code, rec.Body)
	}
	var team struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &team); err != nil || team.ID == "" {
		t.Fatalf("create team: no id in %s (err %v)", rec.Body, err)
	}
	if rec := s.as(admin, http.MethodPost, "/api/teams/"+team.ID+"/members", fmt.Sprintf(`{"userIds":[%q]}`, id)); rec.Code != http.StatusOK {
		t.Fatalf("add the service account to the team = %d, want 200; body %s", rec.Code, rec.Body)
	}
	if rec := s.as(admin, http.MethodPut, "/api/teams/"+team.ID+"/grants", fmt.Sprintf(`{"scope":"env","envId":%q,"role":"admin"}`, envA)); rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("grant the team Admin on A = %d, want 200 or 201; body %s", rec.Code, rec.Body)
	}
	raw := s.saWriteToken(id, "writer")

	// Through its team the account is Admin on A: the token gate lets a Write-class route through.
	rec = s.call(bearerCall{Method: http.MethodPost, Path: scalePath(envA), Token: raw, Body: scaleBody})
	if rec.Code == http.StatusUnauthorized || rec.Code == http.StatusForbidden || tokenCodes[problemTypeOf(rec.Body.Bytes())] {
		t.Fatalf("a Write-class route with the Admin-team account's write token = %d %q, want the gate to let it through; body %s",
			rec.Code, problemTypeOf(rec.Body.Bytes()), rec.Body)
	}
	if rec := s.call(bearerCall{Path: saEnvStacks(envA), Token: raw}); rec.Code != http.StatusOK {
		t.Fatalf("GET stacks on A = %d, want 200; body %s", rec.Code, rec.Body)
	}

	// No role of any team opens a Never or SessionOnly route to a token.
	for _, c := range []struct{ path, want string }{
		{"/api/audit", rbac.TokenNotPermitted},
		{"/api/me/tokens", rbac.TokenSessionRequired},
		{"/api/service-accounts", rbac.TokenSessionRequired},
		{"/api/service-accounts/" + id + "/tokens", rbac.TokenSessionRequired},
	} {
		rec := s.call(bearerCall{Path: c.path, Token: raw})
		if rec.Code != http.StatusForbidden || problemTypeOf(rec.Body.Bytes()) != c.want {
			t.Fatalf("GET %s with a service account's token = %d %q, want 403 %s; body %s", c.path, rec.Code, problemTypeOf(rec.Body.Bytes()), c.want, rec.Body)
		}
	}
	rec = s.call(bearerCall{Method: http.MethodPost, Path: "/api/service-accounts/" + id + "/tokens", Token: raw, Body: `{"name":"minted-by-itself"}`})
	if rec.Code != http.StatusForbidden || problemTypeOf(rec.Body.Bytes()) != rbac.TokenSessionRequired {
		t.Fatalf("a service account minting its own token = %d %q, want 403 %s", rec.Code, problemTypeOf(rec.Body.Bytes()), rbac.TokenSessionRequired)
	}
}

// TestServiceAccountGrantsFollowTheUserRules: an environment Admin grants a service account a role where they
// are Admin and nowhere else, as for a user, and never touches its tokens (SVC-02, D-04, D-05, T-42-57).
func TestServiceAccountGrantsFollowTheUserRules(t *testing.T) {
	s := newBearerServer(t, nil, nil)
	admin := s.saSessionOf(servertest.ArchetypeInstanceAdmin)
	envAdmin := s.saSessionOf(servertest.ArchetypeEnvAdminA)

	id := s.saCreate(admin, "granted-bot")
	userID := s.ids[servertest.ArchetypeNoGrant]
	grantBody := func(subject string) string {
		return fmt.Sprintf(`{"subjectType":"user","subjectId":%q,"role":"viewer"}`, subject)
	}

	// On A the environment Admin grants the account a role, as for a user.
	for _, subject := range []string{userID, id} {
		rec := s.as(envAdmin, http.MethodPut, "/api/env/"+envA+"/access", grantBody(subject))
		if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
			t.Fatalf("env Admin of A grants %s on A = %d, want 200 or 201; body %s", subject, rec.Code, rec.Body)
		}
	}
	// On B the same Admin is refused, and the account is refused exactly as the user is.
	user := s.as(envAdmin, http.MethodPut, "/api/env/"+envB+"/access", grantBody(userID))
	svc := s.as(envAdmin, http.MethodPut, "/api/env/"+envB+"/access", grantBody(id))
	if user.Code != http.StatusNotFound && user.Code != http.StatusForbidden {
		t.Fatalf("env Admin of A granting a user on B = %d, want a refusal; body %s", user.Code, user.Body)
	}
	if svc.Code != user.Code || problemTypeOf(svc.Body.Bytes()) != problemTypeOf(user.Body.Bytes()) {
		t.Fatalf("env Admin of A granting the service account on B = %d %q, a user = %d %q; they must match",
			svc.Code, problemTypeOf(svc.Body.Bytes()), user.Code, problemTypeOf(user.Body.Bytes()))
	}

	// The grant works: the account's token reads A and not B.
	secret, _ := s.saToken(admin, id, "ci")
	if rec := s.call(bearerCall{Path: saEnvStacks(envA), Token: secret}); rec.Code != http.StatusOK {
		t.Fatalf("the granted account on A = %d, want 200; body %s", rec.Code, rec.Body)
	}
	if rec := s.call(bearerCall{Path: saEnvStacks(envB), Token: secret}); rec.Code != http.StatusNotFound {
		t.Fatalf("the granted account on B = %d, want 404; body %s", rec.Code, rec.Body)
	}

	// users.manage is global: an environment Admin has no way to its tokens.
	tokens := "/api/service-accounts/" + id + "/tokens"
	if rec := s.as(envAdmin, http.MethodGet, tokens, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("env Admin lists the account's tokens = %d, want 403; body %s", rec.Code, rec.Body)
	}
	before := s.tokenCount()
	if rec := s.as(envAdmin, http.MethodPost, tokens, `{"name":"sneaky"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("env Admin creates a token for the account = %d, want 403; body %s", rec.Code, rec.Body)
	}
	if n := s.tokenCount(); n != before {
		t.Fatalf("api_tokens holds %d rows, was %d: an env Admin minted a service account token", n, before)
	}
}

// TestServiceAccountNeverCountsAsLastAdmin: a service row that somehow holds instance_admin is no admin, so the
// only human admin stays the last one (SVC-05, D-08, success criterion 5).
func TestServiceAccountNeverCountsAsLastAdmin(t *testing.T) {
	s := newBearerServer(t, nil, nil)
	admin := s.saSessionOf(servertest.ArchetypeInstanceAdmin)
	adminID := s.ids[servertest.ArchetypeInstanceAdmin]

	svcID := s.saCreate(admin, "would-be-admin")
	storetest.ExecUnchecked(t, s.srv.Store(), `UPDATE users SET instance_admin = 1 WHERE id = ?`, svcID)

	for _, c := range []struct{ name, method, path, body string }{
		{"demote", http.MethodPost, "/api/users/" + adminID + "/instance-admin", `{"enabled":false}`},
		{"disable", http.MethodPost, "/api/users/" + adminID + "/disable", ""},
	} {
		rec := s.as(admin, c.method, c.path, c.body)
		if rec.Code != http.StatusConflict || problemTypeOf(rec.Body.Bytes()) != "last_instance_admin" {
			t.Fatalf("%s the only human admin = %d %q, want 409 last_instance_admin; body %s", c.name, rec.Code, problemTypeOf(rec.Body.Bytes()), rec.Body)
		}
	}

	rec := s.as(admin, http.MethodPost, "/api/users/"+svcID+"/instance-admin", `{"enabled":true}`)
	if rec.Code != http.StatusConflict || problemTypeOf(rec.Body.Bytes()) != "service_account_not_admin" {
		t.Fatalf("make a service account an instance admin = %d %q, want 409 service_account_not_admin; body %s",
			rec.Code, problemTypeOf(rec.Body.Bytes()), rec.Body)
	}
}
