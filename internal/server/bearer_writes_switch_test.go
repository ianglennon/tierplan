// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/server/servertest"
)

// putWritesSwitch sets the write-tokens switch as the instance administrator's session
// and returns the status.
func (s *bearerServer) putWritesSwitch(enabled bool) int {
	s.t.Helper()
	cookie, csrf := servertest.SessionFor(s.t, s.srv, s.ids[servertest.ArchetypeInstanceAdmin])
	body := `{"enabled":false}`
	if enabled {
		body = `{"enabled":true}`
	}
	return s.call(bearerCall{Method: http.MethodPut, Path: "/api/settings/api-token-writes", Body: body, Cookie: cookie, CSRF: csrf}).Code
}

// tokenRowSnapshot is every column of the token's api_tokens row, so a test can show that
// a switch change touched no token (D-16).
func (s *bearerServer) tokenRowSnapshot(id string) string {
	s.t.Helper()
	rows, err := s.srv.Store().Read.Query(`SELECT * FROM api_tokens WHERE id = ?`, id)
	if err != nil {
		s.t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		s.t.Fatal(err)
	}
	var b strings.Builder
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			s.t.Fatal(err)
		}
		for i, c := range cols {
			fmt.Fprintf(&b, "%s=%v|", c, vals[i])
		}
	}
	if err := rows.Err(); err != nil {
		s.t.Fatal(err)
	}
	if b.Len() == 0 {
		s.t.Fatalf("no api_tokens row %s", id)
	}
	return b.String()
}

// TestBearerWritesSwitch is the tracer of plan 41-08: an administrator's switch decides,
// on the next request, whether a stored write token may write (D-14, D-15, D-16, TADM-03).
func TestBearerWritesSwitch(t *testing.T) {
	// passedGate is the rule of TestBearerScope: whatever the handler then answers, it is
	// no 401, no 403 and no token refusal.
	passedGate := func(t *testing.T, code int, body []byte) {
		t.Helper()
		if code == http.StatusUnauthorized || code == http.StatusForbidden || tokenCodes[problemTypeOf(body)] {
			t.Fatalf("status = %d, body %s; want the policy to let it through", code, body)
		}
	}
	refused := func(t *testing.T, code int, body []byte, want string) {
		t.Helper()
		if code != http.StatusForbidden || problemTypeOf(body) != want {
			t.Fatalf("status = %d, body %s; want 403 %s", code, body, want)
		}
	}

	t.Run("off then on", func(t *testing.T) {
		s := newBearerServer(t, nil, nil)
		raw, id := s.mintScoped(servertest.ArchetypeOperatorA, "writer", "write", "all", nil, nil)
		scale := func() (int, []byte) {
			rec := s.call(bearerCall{Method: http.MethodPost, Path: scalePath(envA), Token: raw, Body: scaleBody})
			return rec.Code, rec.Body.Bytes()
		}
		fleet := func() int {
			return s.call(bearerCall{Path: "/api/fleet/summary", Token: raw}).Code
		}

		code, body := scale()
		passedGate(t, code, body)
		before := s.tokenRowSnapshot(id)

		if got := s.putWritesSwitch(false); got != http.StatusOK {
			t.Fatalf("PUT off answered %d, want 200", got)
		}
		code, body = scale()
		refused(t, code, body, rbac.TokenWritesDisabled)
		if got := fleet(); got != http.StatusOK {
			t.Fatalf("fleet summary with writes off: %d, want 200", got)
		}

		if got := s.putWritesSwitch(true); got != http.StatusOK {
			t.Fatalf("PUT on answered %d, want 200", got)
		}
		code, body = scale()
		passedGate(t, code, body)
		if after := s.tokenRowSnapshot(id); after != before {
			t.Fatalf("the token row changed with the switch:\nbefore %s\nafter  %s", before, after)
		}
	})

	t.Run("main switch wins", func(t *testing.T) {
		s := newBearerServer(t, nil, nil)
		raw, _ := s.mintScoped(servertest.ArchetypeOperatorA, "writer", "write", "all", nil, nil)
		if got := s.putWritesSwitch(false); got != http.StatusOK {
			t.Fatalf("PUT writes off answered %d, want 200", got)
		}
		if got := s.putSwitch(false); got != http.StatusOK {
			t.Fatalf("PUT tokens off answered %d, want 200", got)
		}
		rec := s.call(bearerCall{Method: http.MethodPost, Path: scalePath(envA), Token: raw, Body: scaleBody})
		refused(t, rec.Code, rec.Body.Bytes(), "api_tokens_disabled")
		rec = s.call(bearerCall{Path: "/api/fleet/summary", Token: raw})
		refused(t, rec.Code, rec.Body.Bytes(), "api_tokens_disabled")
	})

	t.Run("read token unaffected", func(t *testing.T) {
		s := newBearerServer(t, nil, nil)
		raw, _ := s.mintScoped(servertest.ArchetypeOperatorA, "reader", "read", "all", nil, nil)
		if got := s.putWritesSwitch(false); got != http.StatusOK {
			t.Fatalf("PUT writes off answered %d, want 200", got)
		}
		rec := s.call(bearerCall{Method: http.MethodPost, Path: scalePath(envA), Token: raw, Body: scaleBody})
		refused(t, rec.Code, rec.Body.Bytes(), rbac.TokenReadOnly)
		if rec := s.call(bearerCall{Path: "/api/fleet/summary", Token: raw}); rec.Code != http.StatusOK {
			t.Fatalf("fleet summary with a read token and writes off: %d, want 200", rec.Code)
		}
	})

	t.Run("create and rotate while off", func(t *testing.T) {
		s := newBearerServer(t, nil, nil)
		s.setPassword(servertest.ArchetypeOperatorA, switchPassword)
		cookie, csrf := servertest.SessionFor(t, s.srv, s.ids[servertest.ArchetypeOperatorA])
		_, writeID := s.mintScoped(servertest.ArchetypeOperatorA, "stored-write", "write", "all", nil, nil)
		_, readID := s.mintScoped(servertest.ArchetypeOperatorA, "stored-read", "read", "all", nil, nil)
		storedBefore := s.tokenRowSnapshot(writeID)
		rowsBefore := s.tokenCount()
		if got := s.putWritesSwitch(false); got != http.StatusOK {
			t.Fatalf("PUT off answered %d, want 200", got)
		}
		post := func(path, body string) *httptest.ResponseRecorder {
			return s.call(bearerCall{Method: http.MethodPost, Path: path, Cookie: cookie, CSRF: csrf, Body: body})
		}

		// A write create and a write rotation are refused, with the right password, and leave nothing.
		// The routes' own refusal is a 409 conflict, not the gate's 403 on a token's request.
		conflict := func(rec *httptest.ResponseRecorder, what string) {
			t.Helper()
			if rec.Code != http.StatusConflict || problemTypeOf(rec.Body.Bytes()) != rbac.TokenWritesDisabled {
				t.Fatalf("%s with writes off = %d, body %s; want 409 %s", what, rec.Code, rec.Body, rbac.TokenWritesDisabled)
			}
		}
		conflict(post("/api/me/tokens", `{"name":"new-write","mode":"write","currentPassword":"`+switchPassword+`"}`), "a write create")
		conflict(post("/api/me/tokens/"+writeID+"/rotate", `{"expiresAt":null,"currentPassword":"`+switchPassword+`"}`), "a write rotation")
		if n := s.tokenCount(); n != rowsBefore {
			t.Fatalf("api_tokens holds %d rows, was %d: a refused create left a row", n, rowsBefore)
		}
		if after := s.tokenRowSnapshot(writeID); after != storedBefore {
			t.Fatalf("a refused rotation changed the row:\nbefore %s\nafter  %s", storedBefore, after)
		}
		for _, action := range []string{"token.created", "token.rotated"} {
			if rows := s.auditRows(action); len(rows) != 0 {
				t.Fatalf("a refused %s left %d audit rows, want none", action, len(rows))
			}
		}

		// A read create, a read rotation and a revoke of the write token still work.
		rec := post("/api/me/tokens", `{"name":"new-read"}`)
		if rec.Code != http.StatusCreated {
			t.Fatalf("read create with writes off = %d, body %s; want 201", rec.Code, rec.Body)
		}
		rec = post("/api/me/tokens/"+readID+"/rotate", `{"expiresAt":null}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("read rotate with writes off = %d, body %s; want 200", rec.Code, rec.Body)
		}
		rec = s.call(bearerCall{Method: http.MethodDelete, Path: "/api/me/tokens/" + writeID, Cookie: cookie, CSRF: csrf})
		if rec.Code != http.StatusNoContent {
			t.Fatalf("revoking a write token with writes off = %d, body %s; want 204", rec.Code, rec.Body)
		}
	})

	t.Run("back on restores", func(t *testing.T) {
		s := newBearerServer(t, nil, nil)
		s.setPassword(servertest.ArchetypeOperatorA, switchPassword)
		cookie, csrf := servertest.SessionFor(t, s.srv, s.ids[servertest.ArchetypeOperatorA])
		// The token is made through the route, as an owner makes one, before the switch goes off.
		rec := s.call(bearerCall{Method: http.MethodPost, Path: "/api/me/tokens", Cookie: cookie, CSRF: csrf,
			Body: `{"name":"made-on","mode":"write","currentPassword":"` + switchPassword + `"}`})
		if rec.Code != http.StatusCreated {
			t.Fatalf("write create = %d, body %s; want 201", rec.Code, rec.Body)
		}
		var made struct {
			Token  struct{ ID string } `json:"token"`
			Secret string              `json:"secret"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &made); err != nil || made.Secret == "" {
			t.Fatalf("create answer %s (%v)", rec.Body, err)
		}
		scale := func() (int, []byte) {
			r := s.call(bearerCall{Method: http.MethodPost, Path: scalePath(envA), Token: made.Secret, Body: scaleBody})
			return r.Code, r.Body.Bytes()
		}
		before := s.tokenRowSnapshot(made.Token.ID)
		if got := s.putWritesSwitch(false); got != http.StatusOK {
			t.Fatalf("PUT off answered %d, want 200", got)
		}
		code, body := scale()
		refused(t, code, body, rbac.TokenWritesDisabled)
		if got := s.putWritesSwitch(true); got != http.StatusOK {
			t.Fatalf("PUT on answered %d, want 200", got)
		}
		code, body = scale()
		passedGate(t, code, body)
		if after := s.tokenRowSnapshot(made.Token.ID); after != before {
			t.Fatalf("the token row changed with the switch:\nbefore %s\nafter  %s", before, after)
		}
	})

	t.Run("no token reaches the switch", func(t *testing.T) {
		s := newBearerServer(t, nil, nil)
		for _, mode := range []string{"read", "write"} {
			raw, _ := s.mintScoped(servertest.ArchetypeInstanceAdmin, "admin-"+mode, mode, "all", nil, nil)
			for _, c := range []bearerCall{
				{Path: "/api/settings/api-token-writes", Token: raw},
				{Method: http.MethodPut, Path: "/api/settings/api-token-writes", Token: raw, Body: `{"enabled":false}`},
			} {
				rec := s.call(c)
				refused(t, rec.Code, rec.Body.Bytes(), rbac.TokenNotPermitted)
			}
		}
		if got := s.srv.Instance().APITokenWritesEnabled(); !got {
			t.Fatal("a token turned the writes switch off")
		}
	})
}

// switchPassword is the password the write-token tests give their owner, so a create or rotation of a
// write token can re-enter it (D-02). The archetypes' own passwords are random and never known.
const switchPassword = "a password for the writes switch tests"

// setPassword gives the archetype's user a password the test knows. Call it before the user's session
// is opened.
func (s *bearerServer) setPassword(a servertest.Archetype, password string) {
	s.t.Helper()
	hash, err := auth.HashPassword(password)
	if err != nil {
		s.t.Fatal(err)
	}
	if _, err := s.srv.Store().Write.Exec(`UPDATE users SET password_hash = ? WHERE id = ?`, hash, s.ids[a]); err != nil {
		s.t.Fatal(err)
	}
}
