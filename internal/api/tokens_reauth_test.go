// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
)

// Creating a read-write token behind a password re-entry (plan 41-10, D-01, D-02, D-16, TOK-01, TOK-06).

// writeBody is a create body for a write token.
func writeBody(name, password string) string {
	b, _ := json.Marshal(map[string]any{"name": name, "mode": "write", "currentPassword": password})
	return string(b)
}

// bearerCancel is a Write-class route a token may reach: cancelling a pull that does not exist. A
// scope the token gate lets through answers 404 pull_not_found; a read scope never gets past it.
func (f *authFixture) bearerCancel(t *testing.T, secret string) *httpRec {
	t.Helper()
	rec := f.call(t, authReq{method: http.MethodPost, path: "/api/pulls/nope/cancel", headers: map[string]string{"Authorization": "Bearer " + secret}})
	return &httpRec{code: rec.Code, typ: problemType(t, rec), body: rec.Body.String()}
}

type httpRec struct {
	code      int
	typ, body string
}

func TestTokenPasswordReentry(t *testing.T) {
	t.Parallel()

	t.Run("write with the right password", func(t *testing.T) {
		t.Parallel()
		f, _ := dashEnv(t, dockertest.FakeConfig{Hostname: "node-1"})
		cookie, csrf := f.signIn(t, "admin", false)

		rec := f.createToken(t, cookie, csrf, writeBody("ci", goodPassword))
		if rec.Code != http.StatusCreated {
			t.Fatalf("write create: %d %s", rec.Code, rec.Body)
		}
		var created tokenCreatedResp
		if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
			t.Fatal(err)
		}
		if created.Token.Mode != "write" {
			t.Fatalf("token mode = %q, want write", created.Token.Mode)
		}

		// The write token passes the token gate on a Write route (the route itself finds no such pull) ...
		if got := f.bearerCancel(t, created.Secret); got.code != http.StatusNotFound || got.typ != "pull_not_found" {
			t.Errorf("write token on a Write route = %d %s, want 404 pull_not_found: %s", got.code, got.typ, got.body)
		}

		// ... and a read token from the same owner does not.
		rd := f.createToken(t, cookie, csrf, `{"name":"ro"}`)
		if rd.Code != http.StatusCreated {
			t.Fatalf("read create: %d %s", rd.Code, rd.Body)
		}
		var read tokenCreatedResp
		if err := json.Unmarshal(rd.Body.Bytes(), &read); err != nil {
			t.Fatal(err)
		}
		if read.Token.Mode != "read" {
			t.Fatalf("a create with no mode made a %q token, want read", read.Token.Mode)
		}
		if got := f.bearerCancel(t, read.Secret); got.code != http.StatusForbidden || got.typ != "token_read_only" {
			t.Errorf("read token on a Write route = %d %s, want 403 token_read_only: %s", got.code, got.typ, got.body)
		}
	})

	// problemErrors reads the 422's per-field errors without ever decoding a value.
	type fieldErr struct {
		Location string `json:"location"`
		Message  string `json:"message"`
		Value    any    `json:"value"`
	}
	type problem struct {
		Type   string     `json:"type"`
		Errors []fieldErr `json:"errors"`
	}
	decodeProblem := func(t *testing.T, rec *httptest.ResponseRecorder) problem {
		t.Helper()
		var p problem
		if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
			t.Fatalf("not a problem body: %v: %s", err, rec.Body)
		}
		return p
	}
	tokenRows := func(t *testing.T, f *authFixture) int {
		t.Helper()
		var n int
		if err := f.st.Read.QueryRow(`SELECT COUNT(*) FROM api_tokens`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// withLimiter gives the fixture a per-user password budget on its own clock and rebuilds the routes.
	withLimiter := func(f *authFixture, burst int) {
		f.pwLimiter = auth.NewIPLimiter(time.Minute, burst, 10*time.Minute, f.clk.now)
		f.h = f.build(t)
	}
	// wrongPasswordRefusal requires the 422 a refused password is, and returns its body.
	wrongPasswordRefusal := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422: %s", rec.Code, rec.Body)
		}
		p := decodeProblem(t, rec)
		if p.Type != "validation_failed" || len(p.Errors) != 1 || p.Errors[0].Location != "body.currentPassword" ||
			p.Errors[0].Message != "current_password_incorrect" || p.Errors[0].Value != nil {
			t.Fatalf("problem = %+v, want validation_failed with one current_password_incorrect error on body.currentPassword and no value: %s", p, rec.Body)
		}
	}

	t.Run("missing mode is read", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		rec := f.createToken(t, cookie, csrf, `{"name":"plain"}`)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create: %d %s", rec.Code, rec.Body)
		}
		var created tokenCreatedResp
		if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
			t.Fatal(err)
		}
		if created.Token.Mode != "read" {
			t.Errorf("mode = %q, want read", created.Token.Mode)
		}
		if got := f.audits(t, "token.created"); len(got) != 1 || got[0].Result != "success" {
			t.Errorf("audit rows = %+v, want one success", got)
		}
	})

	t.Run("bad mode", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		for _, mode := range []string{"admin", "WRITE", "read-write", ""} {
			body := `{"name":"x","mode":"` + mode + `","currentPassword":"` + goodPassword + `"}`
			if rec := f.createToken(t, cookie, csrf, body); rec.Code != http.StatusUnprocessableEntity {
				t.Errorf("mode %q = %d, want 422: %s", mode, rec.Code, rec.Body)
			}
		}
		if n := tokenRows(t, f); n != 0 {
			t.Errorf("%d token rows after refused modes, want 0", n)
		}
		if got := f.audits(t, "token.created"); len(got) != 0 {
			t.Errorf("audit rows = %+v, want none", got)
		}
	})

	t.Run("read ignores the password field", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		withLimiter(f, 1)
		cookie, csrf := f.signIn(t, "admin", false)
		for i, body := range []string{
			`{"name":"a","mode":"read","currentPassword":"definitely not the password"}`,
			`{"name":"b","mode":"read","currentPassword":""}`,
			`{"name":"c","mode":"read","currentPassword":"` + goodPassword + `"}`,
		} {
			if rec := f.createToken(t, cookie, csrf, body); rec.Code != http.StatusCreated {
				t.Errorf("read create %d = %d, want 201: %s", i, rec.Code, rec.Body)
			}
		}
		// A read create neither checks the password nor spends the budget: the one attempt it holds is still there.
		if rec := f.createToken(t, cookie, csrf, writeBody("w", goodPassword)); rec.Code != http.StatusCreated {
			t.Errorf("write create after three read creates = %d, want 201 (budget untouched): %s", rec.Code, rec.Body)
		}
	})

	t.Run("wrong password", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		rec := f.createToken(t, cookie, csrf, writeBody("ci", "not the password"))
		wrongPasswordRefusal(t, rec)
		if n := tokenRows(t, f); n != 0 {
			t.Errorf("%d token rows after a refused password, want 0", n)
		}
		got := f.audits(t, "token.created")
		if len(got) != 1 || got[0].Result != "failure" || got[0].Reason != "current_password_incorrect" || got[0].TargetID != "id-admin" || got[0].ActorID != "id-admin" {
			t.Errorf("audit rows = %+v, want one failure current_password_incorrect on the owner", got)
		}
	})

	t.Run("empty password", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		for _, body := range []string{`{"name":"ci","mode":"write"}`, writeBody("ci", "")} {
			wrongPasswordRefusal(t, f.createToken(t, cookie, csrf, body))
		}
		if n := tokenRows(t, f); n != 0 {
			t.Errorf("%d token rows after an empty password, want 0", n)
		}
	})

	t.Run("shared budget", func(t *testing.T) {
		t.Parallel()
		t.Run("password changes then a write create", func(t *testing.T) {
			t.Parallel()
			f := newAuthFixture(t, config.Config{})
			withLimiter(f, 5)
			cookie, csrf := f.signIn(t, "admin", false)
			for i := range 5 {
				if rec := f.changePassword(t, cookie, csrf, "not the password", newGoodPassword); rec.Code != http.StatusUnprocessableEntity {
					t.Fatalf("change %d = %d, want 422: %s", i+1, rec.Code, rec.Body)
				}
			}
			rec := f.createToken(t, cookie, csrf, writeBody("ci", goodPassword))
			if rec.Code != http.StatusTooManyRequests || problemType(t, rec) != "rate_limited" {
				t.Fatalf("write create = %d %s, want 429 rate_limited", rec.Code, rec.Body)
			}
			if !strings.Contains(rec.Body.String(), "Too many attempts. Wait a minute and try again.") {
				t.Errorf("429 body = %s, want the wait message", rec.Body)
			}
			got := f.audits(t, "token.created")
			if len(got) != 1 || got[0].Result != "denied" || got[0].Reason != "rate_limited" || got[0].TargetID != "id-admin" {
				t.Errorf("audit rows = %+v, want one denied rate_limited on the owner", got)
			}
			if n := tokenRows(t, f); n != 0 {
				t.Errorf("%d token rows after a limited attempt, want 0", n)
			}
			// The budget refills with the clock, never with a sleep.
			f.clk.t = f.clk.t.Add(time.Minute)
			if rec := f.createToken(t, cookie, csrf, writeBody("ci", goodPassword)); rec.Code != http.StatusCreated {
				t.Errorf("write create after the clock moved a minute = %d, want 201: %s", rec.Code, rec.Body)
			}
		})
		t.Run("write creates then a password change", func(t *testing.T) {
			t.Parallel()
			f := newAuthFixture(t, config.Config{})
			withLimiter(f, 5)
			cookie, csrf := f.signIn(t, "admin", false)
			for range 5 {
				wrongPasswordRefusal(t, f.createToken(t, cookie, csrf, writeBody("ci", "not the password")))
			}
			rec := f.changePassword(t, cookie, csrf, goodPassword, newGoodPassword)
			if rec.Code != http.StatusTooManyRequests || problemType(t, rec) != "rate_limited" {
				t.Fatalf("password change = %d %s, want 429 rate_limited", rec.Code, rec.Body)
			}
		})
	})

	t.Run("writes off", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		withLimiter(f, 1)
		cookie, csrf := f.signIn(t, "admin", false)
		f.inst.ApplyAPITokenWrites(false)

		rec := f.createToken(t, cookie, csrf, writeBody("ci", "not the password"))
		if rec.Code != http.StatusConflict || problemType(t, rec) != "api_writes_disabled" {
			t.Fatalf("write create while writes are off = %d %s, want 409 api_writes_disabled before the password is looked at", rec.Code, rec.Body)
		}
		if got := f.audits(t, "token.created"); len(got) != 0 {
			t.Errorf("audit rows = %+v, want none", got)
		}
		if rec := f.createToken(t, cookie, csrf, `{"name":"ro"}`); rec.Code != http.StatusCreated {
			t.Errorf("read create while writes are off = %d, want 201: %s", rec.Code, rec.Body)
		}
		// The refused write create spent nothing: the budget's one attempt is still there.
		f.inst.ApplyAPITokenWrites(true)
		if rec := f.createToken(t, cookie, csrf, writeBody("ci", goodPassword)); rec.Code != http.StatusCreated {
			t.Errorf("write create once writes are on = %d, want 201 (budget untouched): %s", rec.Code, rec.Body)
		}
	})

	// A request that cannot succeed is refused before the password is looked at, so it spends none of the
	// attempts the password change shares (IN-04). The correct password is sent every time: if it were
	// checked first, the budget of two would be gone by the third request.
	t.Run("a validation failure spends no password attempt", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		withLimiter(f, 2)
		cookie, csrf := f.signIn(t, "admin", false)
		now := f.clk.now()
		bad := map[string]struct{ body, typ string }{
			"empty name":     {`{"name":"   ","mode":"write","currentPassword":"` + goodPassword + `"}`, "invalid_token_name"},
			"name too long":  {`{"name":"` + strings.Repeat("n", 65) + `","mode":"write","currentPassword":"` + goodPassword + `"}`, "invalid_token_name"},
			"expiry in past": {`{"name":"ci","mode":"write","expiresAt":"` + now.Add(-time.Hour).Format(time.RFC3339) + `","currentPassword":"` + goodPassword + `"}`, "invalid_token_expiry"},
			"expiry too far": {`{"name":"ci","mode":"write","expiresAt":"` + now.AddDate(100, 1, 0).Format(time.RFC3339) + `","currentPassword":"` + goodPassword + `"}`, "invalid_token_expiry"},
			"listed no envs": {`{"name":"ci","mode":"write","envScope":"listed","currentPassword":"` + goodPassword + `"}`, "validation_failed"},
			"all with envs":  {`{"name":"ci","mode":"write","envScope":"all","envIds":["x"],"currentPassword":"` + goodPassword + `"}`, "validation_failed"},
		}
		for range 2 {
			for name, tc := range bad {
				rec := f.createToken(t, cookie, csrf, tc.body)
				if rec.Code != http.StatusUnprocessableEntity || problemType(t, rec) != tc.typ {
					t.Fatalf("%s = %d %s, want 422 %s and no 429", name, rec.Code, rec.Body, tc.typ)
				}
			}
		}
		for _, action := range []string{"token.created"} {
			if rows := f.audits(t, action); len(rows) != 0 {
				t.Errorf("%s audit rows = %+v, want none: a refused request writes no password attempt", action, rows)
			}
		}
		// The budget is whole: two correct attempts still go through, and only a third is limited.
		if rec := f.createToken(t, cookie, csrf, writeBody("one", goodPassword)); rec.Code != http.StatusCreated {
			t.Fatalf("first valid write create = %d, want 201 (budget untouched): %s", rec.Code, rec.Body)
		}
		if rec := f.createToken(t, cookie, csrf, writeBody("two", goodPassword)); rec.Code != http.StatusCreated {
			t.Fatalf("second valid write create = %d, want 201 (budget untouched): %s", rec.Code, rec.Body)
		}
		if rec := f.createToken(t, cookie, csrf, writeBody("three", goodPassword)); rec.Code != http.StatusTooManyRequests {
			t.Fatalf("third valid write create = %d, want 429: %s", rec.Code, rec.Body)
		}
	})

	t.Run("tokens off", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		f.inst.ApplyAPITokens(false)
		f.inst.ApplyAPITokenWrites(false)
		rec := f.createToken(t, cookie, csrf, writeBody("ci", goodPassword))
		if rec.Code != http.StatusConflict || problemType(t, rec) != "api_tokens_disabled" {
			t.Errorf("write create with tokens off = %d %s, want 409 api_tokens_disabled first", rec.Code, rec.Body)
		}
	})

	t.Run("no echo", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		withLimiter(f, 3)
		cookie, csrf := f.signIn(t, "admin", false)

		long := strings.Repeat("x", 1025)
		rec := f.createToken(t, cookie, csrf, writeBody("ci", long))
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("a 1025-character password = %d, want 422: %s", rec.Code, rec.Body)
		}
		if strings.Contains(rec.Body.String(), long[:64]) {
			t.Errorf("the 422 echoes the submitted password: %s", rec.Body)
		}
		// The same refusal for a read create: the field is bounded on every create.
		if rec := f.createToken(t, cookie, csrf, `{"name":"ro","currentPassword":"`+long+`"}`); rec.Code != http.StatusUnprocessableEntity || strings.Contains(rec.Body.String(), long[:64]) {
			t.Errorf("a read create with a 1025-character password = %d, want a 422 without the value: %s", rec.Code, rec.Body)
		}

		const secret = "Zq9-never-log-this-guess" //nolint:gosec // a fixed fake password the test looks for in every output
		var bodies []string
		for range 3 {
			bodies = append(bodies, f.createToken(t, cookie, csrf, writeBody("ci", secret)).Body.String())
		}
		bodies = append(bodies, f.createToken(t, cookie, csrf, writeBody("ci", secret)).Body.String()) // limited
		for i, b := range bodies {
			if strings.Contains(b, secret) {
				t.Errorf("response %d echoes the password: %s", i, b)
			}
		}
		if strings.Contains(f.logs.String(), secret) || strings.Contains(f.logs.String(), long[:64]) {
			t.Error("the log contains a submitted password")
		}
		rows, err := f.st.Read.Query(`SELECT action || ' ' || reason || ' ' || target_id || ' ' || details || ' ' || user_agent FROM audit_log`)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(line, secret) || strings.Contains(line, long[:64]) {
				t.Errorf("an audit row contains a submitted password: %s", line)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a token cannot create", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		rec := f.createToken(t, cookie, csrf, writeBody("ci", goodPassword))
		if rec.Code != http.StatusCreated {
			t.Fatalf("create: %d %s", rec.Code, rec.Body)
		}
		var created tokenCreatedResp
		if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
			t.Fatal(err)
		}
		for _, body := range []string{`{"name":"again"}`, writeBody("again", goodPassword)} {
			got := f.call(t, authReq{method: http.MethodPost, path: "/api/me/tokens", body: body,
				headers: map[string]string{"Authorization": "Bearer " + created.Secret}})
			if got.Code != http.StatusForbidden || problemType(t, got) != "session_required" {
				t.Errorf("a write token creating a token = %d %s, want 403 session_required", got.Code, got.Body)
			}
		}
		if n := tokenRows(t, f); n != 1 {
			t.Errorf("%d token rows, want only the first", n)
		}
	})
}
