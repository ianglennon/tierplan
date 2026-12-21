// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ianglennon/tierplan/internal/access"
	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/config"
)

// Rotating a token through POST /api/me/tokens/{id}/rotate (plan 41-14, D-12, TOK-05).

type tokenRotatedResp struct {
	Token         tokenResp `json:"token"`
	Secret        string    `json:"secret"`
	PreviousUntil *string   `json:"previousUntil"`
}

// rotateToken posts a rotate body for the token as the signed-in session.
func (f *authFixture) rotateToken(t *testing.T, cookie, csrf, id, body string) *httptest.ResponseRecorder {
	t.Helper()
	return f.call(t, authReq{method: http.MethodPost, path: "/api/me/tokens/" + id + "/rotate", body: body, cookie: cookie, csrf: csrf})
}

// meWithToken reads GET /api/me with the secret as a bearer: 200 when the secret works, 401 when it does not.
func (f *authFixture) meWithToken(t *testing.T, secret string) int {
	t.Helper()
	return f.call(t, authReq{method: http.MethodGet, path: "/api/me", headers: map[string]string{"Authorization": "Bearer " + secret}}).Code
}

func TestTokenRotateAPI(t *testing.T) {
	t.Parallel()

	// created makes a token of the body and returns it with its secret.
	created := func(t *testing.T, f *authFixture, cookie, csrf, body string) tokenCreatedResp {
		t.Helper()
		rec := f.createToken(t, cookie, csrf, body)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create %s: %d %s", body, rec.Code, rec.Body)
		}
		var out tokenCreatedResp
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	rotated := func(t *testing.T, rec *httptest.ResponseRecorder) tokenRotatedResp {
		t.Helper()
		if rec.Code != http.StatusOK {
			t.Fatalf("rotate: %d %s, want 200", rec.Code, rec.Body)
		}
		var out tokenRotatedResp
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	// listed finds a token in the owner's list.
	listed := func(t *testing.T, f *authFixture, cookie, id string) tokenResp {
		t.Helper()
		list, _ := f.listTokens(t, cookie)
		for _, row := range list.Tokens {
			if row.ID == id {
				return row
			}
		}
		t.Fatalf("token %s is not listed: %+v", id, list.Tokens)
		return tokenResp{}
	}
	refusal := func(t *testing.T, rec *httptest.ResponseRecorder, code int, typ string) {
		t.Helper()
		if rec.Code != code || problemType(t, rec) != typ {
			t.Fatalf("status %d %s, want %d %s", rec.Code, rec.Body, code, typ)
		}
	}
	wrongPassword := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422: %s", rec.Code, rec.Body)
		}
		var p struct {
			Type   string `json:"type"`
			Errors []struct {
				Location string `json:"location"`
				Message  string `json:"message"`
				Value    any    `json:"value"`
			} `json:"errors"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
			t.Fatal(err)
		}
		if p.Type != "validation_failed" || len(p.Errors) != 1 || p.Errors[0].Location != "body.currentPassword" ||
			p.Errors[0].Message != "current_password_incorrect" || p.Errors[0].Value != nil {
			t.Fatalf("problem = %+v, want one current_password_incorrect on body.currentPassword and no value: %s", p, rec.Body)
		}
	}
	newEnv := func(t *testing.T, f *authFixture) string {
		t.Helper()
		id := uuid.Must(uuid.NewV7()).String()
		f.addEnvironmentRow(t, id)
		return id
	}
	// withLimiter gives the fixture a per-user password budget on its own clock and rebuilds the routes.
	withLimiter := func(f *authFixture, burst int) {
		f.pwLimiter = auth.NewIPLimiter(time.Minute, burst, 10*time.Minute, f.clk.now)
		f.h = f.build(t)
	}

	t.Run("read token", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		withLimiter(f, 1)
		cookie, csrf := f.signIn(t, "admin", false)
		env := newEnv(t, f)
		body, _ := json.Marshal(map[string]any{"name": "ro", "envScope": "listed", "envIds": []string{env}})
		old := created(t, f, cookie, csrf, string(body))
		start := f.clk.now()

		rec := f.rotateToken(t, cookie, csrf, old.Token.ID, `{"expiresAt":null,"currentPassword":"never read for a read token"}`)
		got := rotated(t, rec)
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", cc)
		}
		if got.Secret == "" || got.Secret == old.Secret || !strings.HasPrefix(got.Secret, "tpu_") {
			t.Errorf("secret = %q, want a new tpu_ secret", got.Secret)
		}
		tk := got.Token
		if tk.ID != old.Token.ID || tk.Name != "ro" || tk.Mode != "read" || tk.EnvScope != "listed" ||
			!slices.Equal(tk.Envs, old.Token.Envs) || tk.Hint == old.Token.Hint || !strings.HasSuffix(tk.Hint, got.Secret[len(got.Secret)-4:]) {
			t.Errorf("token = %+v, want %+v with a new hint", tk, old.Token)
		}
		want := start.Add(time.Hour).Format(time.RFC3339Nano)
		if got.PreviousUntil == nil || *got.PreviousUntil != want {
			t.Errorf("previousUntil = %v, want %s", got.PreviousUntil, want)
		}
		// A read token never asks for the password, so the budget's one attempt is untouched.
		rows := f.audits(t, "token.rotated")
		if len(rows) != 1 || rows[0].Result != "success" || rows[0].TargetID != old.Token.ID || rows[0].ActorID != "id-admin" {
			t.Errorf("audit rows = %+v, want one success on the token", rows)
		}
		if f.meWithToken(t, old.Secret) != http.StatusOK || f.meWithToken(t, got.Secret) != http.StatusOK {
			t.Error("both secrets must work during the overlap")
		}
		f.clk.t = f.clk.t.Add(time.Hour)
		if f.meWithToken(t, old.Secret) != http.StatusUnauthorized || f.meWithToken(t, got.Secret) != http.StatusOK {
			t.Error("after the hour only the new secret works")
		}
	})

	t.Run("stop now", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		old := created(t, f, cookie, csrf, `{"name":"stop"}`)
		rec := f.rotateToken(t, cookie, csrf, old.Token.ID, `{"expiresAt":null,"stopPrevious":true}`)
		got := rotated(t, rec)
		if got.PreviousUntil != nil || strings.Contains(rec.Body.String(), `"previousUntil"`) {
			t.Errorf("a stop-now rotation carries previousUntil: %s", rec.Body)
		}
		if f.meWithToken(t, old.Secret) != http.StatusUnauthorized {
			t.Error("the old secret still works after a stop-now rotation")
		}
		if f.meWithToken(t, got.Secret) != http.StatusOK {
			t.Error("the new secret does not work")
		}
		if row := listed(t, f, cookie, old.Token.ID); row.PreviousUntil != nil {
			t.Errorf("listed previousUntil = %v, want none", *row.PreviousUntil)
		}
	})

	t.Run("expired token", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		exp := f.clk.now().Add(time.Hour).Format(time.RFC3339)
		old := created(t, f, cookie, csrf, fmt.Sprintf(`{"name":"lapsed","expiresAt":%q}`, exp))
		f.clk.t = f.clk.t.Add(2 * time.Hour)
		cookie, csrf = f.signIn(t, "admin", false)
		if row := listed(t, f, cookie, old.Token.ID); !row.Expired {
			t.Fatalf("token = %+v, want expired", row)
		}
		rec := f.rotateToken(t, cookie, csrf, old.Token.ID, `{"expiresAt":null}`)
		got := rotated(t, rec)
		if got.PreviousUntil != nil || strings.Contains(rec.Body.String(), `"previousUntil"`) {
			t.Errorf("an expired token's rotation carries previousUntil: %s", rec.Body)
		}
		if got.Token.Expired || got.Token.ExpiresAt != nil {
			t.Errorf("token = %+v, want revived with no expiry", got.Token)
		}
		if f.meWithToken(t, old.Secret) != http.StatusUnauthorized || f.meWithToken(t, got.Secret) != http.StatusOK {
			t.Error("only the new secret works after reviving an expired token")
		}
	})

	t.Run("write token", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		old := created(t, f, cookie, csrf, writeBody("ci", goodPassword))

		// A wrong password, and an empty one, are the same 422; the row is not touched.
		for _, body := range []string{`{"expiresAt":null,"currentPassword":"not the password"}`, `{"expiresAt":null,"stopPrevious":true}`, `{"expiresAt":null,"currentPassword":""}`} {
			wrongPassword(t, f.rotateToken(t, cookie, csrf, old.Token.ID, body))
		}
		if row := listed(t, f, cookie, old.Token.ID); row.Hint != old.Token.Hint || row.PreviousUntil != nil {
			t.Errorf("row = %+v after refused rotations, want the hint %q and no previousUntil", row, old.Token.Hint)
		}
		if f.meWithToken(t, old.Secret) != http.StatusOK {
			t.Error("the old secret stopped working after refused rotations")
		}
		fails := f.audits(t, "token.rotated")
		if len(fails) != 3 {
			t.Fatalf("audit rows = %+v, want three failures", fails)
		}
		for _, r := range fails {
			if r.Result != "failure" || r.Reason != "current_password_incorrect" || r.TargetID != "id-admin" {
				t.Errorf("audit row = %+v, want failure current_password_incorrect on the owner", r)
			}
		}

		got := rotated(t, f.rotateToken(t, cookie, csrf, old.Token.ID, `{"expiresAt":null,"currentPassword":"`+goodPassword+`"}`))
		if got.Token.Mode != "write" || got.Token.Hint == old.Token.Hint || got.PreviousUntil == nil {
			t.Errorf("rotated = %+v, want a write token with a new hint and a previousUntil", got)
		}
		rows := f.audits(t, "token.rotated")
		if len(rows) != 4 || rows[3].Result != "success" || rows[3].TargetID != old.Token.ID {
			t.Errorf("audit rows = %+v, want the three failures then one success on the token", rows)
		}
	})

	t.Run("write token shares the password budget", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		old := created(t, f, cookie, csrf, writeBody("ci", goodPassword))
		withLimiter(f, 5)
		for i := range 5 {
			if rec := f.changePassword(t, cookie, csrf, "not the password", newGoodPassword); rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("change %d = %d, want 422: %s", i+1, rec.Code, rec.Body)
			}
		}
		rec := f.rotateToken(t, cookie, csrf, old.Token.ID, `{"expiresAt":null,"currentPassword":"`+goodPassword+`"}`)
		refusal(t, rec, http.StatusTooManyRequests, "rate_limited")
		rows := f.audits(t, "token.rotated")
		if len(rows) != 1 || rows[0].Result != "denied" || rows[0].Reason != "rate_limited" || rows[0].TargetID != "id-admin" {
			t.Errorf("audit rows = %+v, want one denied rate_limited on the owner", rows)
		}
		if f.meWithToken(t, old.Secret) != http.StatusOK {
			t.Error("a limited rotation changed the secret")
		}
		// The budget refills with the clock, never with a sleep.
		f.clk.t = f.clk.t.Add(time.Minute)
		rotated(t, f.rotateToken(t, cookie, csrf, old.Token.ID, `{"expiresAt":null,"currentPassword":"`+goodPassword+`"}`))
	})

	// A rotation that cannot succeed is refused before the password is looked at, so it spends none of
	// the attempts the password change shares (IN-04).
	t.Run("a validation failure spends no password attempt", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		old := created(t, f, cookie, csrf, writeBody("ci", goodPassword))
		withLimiter(f, 2)
		now := f.clk.now()
		for _, at := range []string{now.Add(-time.Hour).Format(time.RFC3339), now.AddDate(100, 1, 0).Format(time.RFC3339)} {
			for range 2 {
				refusal(t, f.rotateToken(t, cookie, csrf, old.Token.ID, fmt.Sprintf(`{"expiresAt":%q,"currentPassword":%q}`, at, goodPassword)),
					http.StatusUnprocessableEntity, "invalid_token_expiry")
			}
		}
		if rows := f.audits(t, "token.rotated"); len(rows) != 0 {
			t.Errorf("audit rows = %+v, want none: a refused request writes no password attempt", rows)
		}
		// The budget is whole: two correct attempts go through and only the third is limited.
		rotated(t, f.rotateToken(t, cookie, csrf, old.Token.ID, `{"expiresAt":null,"currentPassword":"`+goodPassword+`"}`))
		rotated(t, f.rotateToken(t, cookie, csrf, old.Token.ID, `{"expiresAt":null,"currentPassword":"`+goodPassword+`"}`))
		refusal(t, f.rotateToken(t, cookie, csrf, old.Token.ID, `{"expiresAt":null,"currentPassword":"`+goodPassword+`"}`), http.StatusTooManyRequests, "rate_limited")
	})

	// Leaving expiresAt out keeps the stored expiry, and one that has passed is refused. That refusal
	// comes before the password too, so a wrong password on such a request costs nothing (D-16).
	t.Run("an expired token with expiresAt omitted spends no password attempt", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		body, err := json.Marshal(map[string]any{
			"name": "ci", "mode": "write", "currentPassword": goodPassword,
			"expiresAt": f.clk.now().Add(time.Hour).Format(time.RFC3339),
		})
		if err != nil {
			t.Fatal(err)
		}
		old := created(t, f, cookie, csrf, string(body))
		withLimiter(f, 2)
		// Age the row rather than the shared fake clock: the token expired an hour ago.
		if _, err := f.st.Write.Exec(`UPDATE api_tokens SET expires_at = expires_at - ?`, int64(2*time.Hour)); err != nil {
			t.Fatal(err)
		}
		for _, pw := range []string{"wrong-password-1", "wrong-password-2", goodPassword} {
			refusal(t, f.rotateToken(t, cookie, csrf, old.Token.ID, fmt.Sprintf(`{"currentPassword":%q}`, pw)),
				http.StatusUnprocessableEntity, "invalid_token_expiry")
		}
		if rows := f.audits(t, "token.rotated"); len(rows) != 0 {
			t.Errorf("audit rows = %+v, want none: a refused request writes no password attempt", rows)
		}
		// The budget is whole: two correct attempts go through and only the third is limited.
		rotated(t, f.rotateToken(t, cookie, csrf, old.Token.ID, `{"expiresAt":null,"currentPassword":"`+goodPassword+`"}`))
		rotated(t, f.rotateToken(t, cookie, csrf, old.Token.ID, `{"expiresAt":null,"currentPassword":"`+goodPassword+`"}`))
		refusal(t, f.rotateToken(t, cookie, csrf, old.Token.ID, `{"expiresAt":null,"currentPassword":"`+goodPassword+`"}`), http.StatusTooManyRequests, "rate_limited")
	})

	t.Run("writes off", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		w := created(t, f, cookie, csrf, writeBody("w", goodPassword))
		r := created(t, f, cookie, csrf, `{"name":"r"}`)
		withLimiter(f, 1)
		f.inst.ApplyAPITokenWrites(false)

		// The stored mode decides, whatever the body says: no password look, no audit row.
		refusal(t, f.rotateToken(t, cookie, csrf, w.Token.ID, `{"expiresAt":null,"currentPassword":"not the password"}`), http.StatusConflict, "api_writes_disabled")
		if rows := f.audits(t, "token.rotated"); len(rows) != 0 {
			t.Errorf("audit rows = %+v, want none", rows)
		}
		rotated(t, f.rotateToken(t, cookie, csrf, r.Token.ID, `{"expiresAt":null}`))
		// The refused write rotation spent nothing: the budget's one attempt is still there.
		f.inst.ApplyAPITokenWrites(true)
		rotated(t, f.rotateToken(t, cookie, csrf, w.Token.ID, `{"expiresAt":null,"currentPassword":"`+goodPassword+`"}`))
	})

	t.Run("tokens off", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		w := created(t, f, cookie, csrf, writeBody("w", goodPassword))
		r := created(t, f, cookie, csrf, `{"name":"r"}`)
		f.inst.ApplyAPITokens(false)
		for _, id := range []string{w.Token.ID, r.Token.ID, "no-such-token"} {
			refusal(t, f.rotateToken(t, cookie, csrf, id, `{"expiresAt":null,"currentPassword":"`+goodPassword+`"}`), http.StatusConflict, "api_tokens_disabled")
		}
		if rows := f.audits(t, "token.rotated"); len(rows) != 0 {
			t.Errorf("audit rows = %+v, want none", rows)
		}
	})

	t.Run("not found", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		f.addUser(t, "alice", false)
		aliceCookie, aliceCSRF := f.signIn(t, "alice", false)
		theirs := created(t, f, aliceCookie, aliceCSRF, writeBody("theirs", goodPassword))
		revoked := created(t, f, cookie, csrf, `{"name":"gone"}`)
		if rec := f.revokeToken(t, cookie, csrf, revoked.Token.ID); rec.Code != http.StatusNoContent {
			t.Fatalf("revoke: %d %s", rec.Code, rec.Body)
		}
		for name, id := range map[string]string{"unknown": "no-such-token", "revoked": revoked.Token.ID, "another user's": theirs.Token.ID} {
			rec := f.rotateToken(t, cookie, csrf, id, `{"expiresAt":null,"currentPassword":"`+goodPassword+`"}`)
			if rec.Code != http.StatusNotFound || problemType(t, rec) != "token_not_found" {
				t.Errorf("%s token: %d %s, want 404 token_not_found", name, rec.Code, rec.Body)
			}
		}
		if rows := f.audits(t, "token.rotated"); len(rows) != 0 {
			t.Errorf("audit rows = %+v, want none: nothing was written", rows)
		}
		if f.meWithToken(t, theirs.Secret) != http.StatusOK {
			t.Error("another user's token stopped working")
		}
	})

	t.Run("name and cap on revive", func(t *testing.T) {
		t.Parallel()
		t.Run("name taken", func(t *testing.T) {
			t.Parallel()
			f := newAuthFixture(t, config.Config{})
			cookie, csrf := f.signIn(t, "admin", false)
			exp := f.clk.now().Add(time.Hour).Format(time.RFC3339)
			lapsed := created(t, f, cookie, csrf, fmt.Sprintf(`{"name":"same","expiresAt":%q}`, exp))
			f.clk.t = f.clk.t.Add(2 * time.Hour)
			cookie, csrf = f.signIn(t, "admin", false)
			created(t, f, cookie, csrf, `{"name":"same"}`)
			refusal(t, f.rotateToken(t, cookie, csrf, lapsed.Token.ID, `{"expiresAt":null}`), http.StatusConflict, "token_name_taken")
			if rows := f.audits(t, "token.rotated"); len(rows) != 0 {
				t.Errorf("audit rows = %+v, want none", rows)
			}
			if f.meWithToken(t, lapsed.Secret) != http.StatusUnauthorized {
				t.Error("the refused revive made the expired token work")
			}
		})
		t.Run("limit", func(t *testing.T) {
			t.Parallel()
			f := newAuthFixture(t, config.Config{})
			cookie, csrf := f.signIn(t, "admin", false)
			exp := f.clk.now().Add(time.Hour).Format(time.RFC3339)
			lapsed := created(t, f, cookie, csrf, fmt.Sprintf(`{"name":"lapsed","expiresAt":%q}`, exp))
			f.clk.t = f.clk.t.Add(2 * time.Hour)
			cookie, csrf = f.signIn(t, "admin", false)
			for i := range 50 {
				created(t, f, cookie, csrf, fmt.Sprintf(`{"name":"t%d"}`, i))
			}
			refusal(t, f.rotateToken(t, cookie, csrf, lapsed.Token.ID, `{"expiresAt":null}`), http.StatusConflict, "token_limit")
			if rows := f.audits(t, "token.rotated"); len(rows) != 0 {
				t.Errorf("audit rows = %+v, want none", rows)
			}
		})
	})

	t.Run("bad expiry", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		old := created(t, f, cookie, csrf, `{"name":"x"}`)
		now := f.clk.now()
		for _, at := range []string{now.Format(time.RFC3339), now.Add(-time.Hour).Format(time.RFC3339), now.AddDate(100, 1, 0).Format(time.RFC3339)} {
			refusal(t, f.rotateToken(t, cookie, csrf, old.Token.ID, fmt.Sprintf(`{"expiresAt":%q}`, at)), http.StatusUnprocessableEntity, "invalid_token_expiry")
		}
		if rows := f.audits(t, "token.rotated"); len(rows) != 0 {
			t.Errorf("audit rows = %+v, want none", rows)
		}
		if f.meWithToken(t, old.Secret) != http.StatusOK || listed(t, f, cookie, old.Token.ID).Hint != old.Token.Hint {
			t.Error("a refused expiry changed the token")
		}
	})

	t.Run("omitted expiresAt keeps the current expiry", func(t *testing.T) {
		t.Parallel()
		// A body that leaves expiresAt out keeps the token's expiry: a forgotten field never drops one
		// (IN-01). null is the explicit "never". A token whose expiry has passed must be given a new one.
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		exp := f.clk.now().Add(90 * 24 * time.Hour).UTC()
		old := created(t, f, cookie, csrf, fmt.Sprintf(`{"name":"expiring","expiresAt":%q}`, exp.Format(time.RFC3339)))
		for _, body := range []string{`{}`, `{"stopPrevious":true}`} {
			got := rotated(t, f.rotateToken(t, cookie, csrf, old.Token.ID, body))
			if got.Token.ExpiresAt == nil || *got.Token.ExpiresAt != exp.Format(time.RFC3339Nano) {
				t.Fatalf("rotate %s: expiresAt = %v, want the kept %s", body, got.Token.ExpiresAt, exp)
			}
			if row := listed(t, f, cookie, old.Token.ID); row.ExpiresAt == nil || *row.ExpiresAt != exp.Format(time.RFC3339Nano) {
				t.Fatalf("rotate %s: listed expiresAt = %v, want %s", body, row.ExpiresAt, exp)
			}
		}
		var kept int
		if err := f.st.Read.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action = 'token.rotated' AND details LIKE ?`,
			"%"+exp.Format("2006-01-02T15:04:05")+"%").Scan(&kept); err != nil {
			t.Fatal(err)
		}
		if kept != 2 {
			t.Errorf("token.rotated rows recording the kept expiry = %d, want 2", kept)
		}

		// A never-expiring token keeps never.
		never := created(t, f, cookie, csrf, `{"name":"never"}`)
		if got := rotated(t, f.rotateToken(t, cookie, csrf, never.Token.ID, `{}`)); got.Token.ExpiresAt != nil {
			t.Errorf("a never-expiring token kept expiresAt = %v, want none", got.Token.ExpiresAt)
		}

		// An explicit null is accepted and means never.
		got := rotated(t, f.rotateToken(t, cookie, csrf, old.Token.ID, `{"expiresAt":null}`))
		if got.Token.ExpiresAt != nil {
			t.Errorf("expiresAt after an explicit null = %v, want none", got.Token.ExpiresAt)
		}

		// An expired token cannot keep its expiry: 422, nothing changes.
		short := created(t, f, cookie, csrf, fmt.Sprintf(`{"name":"short","expiresAt":%q}`, f.clk.now().Add(time.Hour).Format(time.RFC3339)))
		f.clk.t = f.clk.t.Add(2 * time.Hour)
		before := f.audits(t, "token.rotated")
		rec := f.rotateToken(t, cookie, csrf, short.Token.ID, `{}`)
		if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "invalid_token_expiry") {
			t.Fatalf("rotate an expired token keeping its expiry = %d %s, want 422 invalid_token_expiry", rec.Code, rec.Body)
		}
		if row := listed(t, f, cookie, short.Token.ID); row.Hint != short.Token.Hint {
			t.Error("a refused rotation changed the token")
		}
		if after := f.audits(t, "token.rotated"); len(after) != len(before) {
			t.Errorf("audit rows %d -> %d, want no change", len(before), len(after))
		}
	})

	t.Run("new expiry replaces the old", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		exp := f.clk.now().Add(30 * time.Minute)
		old := created(t, f, cookie, csrf, fmt.Sprintf(`{"name":"short","expiresAt":%q}`, exp.Format(time.RFC3339)))
		next := f.clk.now().Add(48 * time.Hour).UTC()
		got := rotated(t, f.rotateToken(t, cookie, csrf, old.Token.ID, fmt.Sprintf(`{"expiresAt":%q}`, next.Format(time.RFC3339))))
		if got.Token.ExpiresAt == nil || *got.Token.ExpiresAt != next.Format(time.RFC3339Nano) {
			t.Errorf("expiresAt = %v, want %s", got.Token.ExpiresAt, next)
		}
		// The overlap never outlasts the old expiry.
		if got.PreviousUntil == nil || *got.PreviousUntil != exp.UTC().Format(time.RFC3339Nano) {
			t.Errorf("previousUntil = %v, want the old expiry %s", got.PreviousUntil, exp.UTC())
		}
	})

	t.Run("token caller", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		for name, body := range map[string]string{"read": `{"name":"r"}`, "write": writeBody("w", goodPassword)} {
			tok := created(t, f, cookie, csrf, body)
			got := f.call(t, authReq{method: http.MethodPost, path: "/api/me/tokens/" + tok.Token.ID + "/rotate", body: `{"expiresAt":null,"stopPrevious":true}`,
				headers: map[string]string{"Authorization": "Bearer " + tok.Secret}})
			if got.Code != http.StatusForbidden || problemType(t, got) != "session_required" {
				t.Errorf("a %s token rotating itself = %d %s, want 403 session_required", name, got.Code, got.Body)
			}
			if f.meWithToken(t, tok.Secret) != http.StatusOK {
				t.Errorf("the %s token's secret changed", name)
			}
		}
		if rows := f.audits(t, "token.rotated"); len(rows) != 0 {
			t.Errorf("audit rows = %+v, want none", rows)
		}
		// No session at all: 401.
		if rec := f.call(t, authReq{method: http.MethodPost, path: "/api/me/tokens/x/rotate", body: `{"expiresAt":null}`}); rec.Code != http.StatusUnauthorized {
			t.Errorf("no credential = %d, want 401", rec.Code)
		}
	})

	t.Run("no echo", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		withLimiter(f, 3)
		cookie, csrf := f.signIn(t, "admin", false)
		old := created(t, f, cookie, csrf, `{"name":"ro"}`)
		w := created(t, f, cookie, csrf, writeBody("rw", goodPassword))

		long := strings.Repeat("x", 1025)
		for _, id := range []string{old.Token.ID, w.Token.ID} {
			rec := f.rotateToken(t, cookie, csrf, id, `{"expiresAt":null,"currentPassword":"`+long+`"}`)
			if rec.Code != http.StatusUnprocessableEntity || strings.Contains(rec.Body.String(), long[:64]) {
				t.Errorf("a 1025-character password = %d, want a 422 without the value: %s", rec.Code, rec.Body)
			}
		}
		const guess = "Zq9-never-log-this-guess"
		var bodies []string
		for range 4 {
			bodies = append(bodies, f.rotateToken(t, cookie, csrf, w.Token.ID, `{"expiresAt":null,"currentPassword":"`+guess+`"}`).Body.String())
		}
		for i, b := range bodies {
			if strings.Contains(b, guess) {
				t.Errorf("response %d echoes the password: %s", i, b)
			}
		}
		if strings.Contains(f.logs.String(), guess) || strings.Contains(f.logs.String(), long[:64]) {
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
			if strings.Contains(line, guess) || strings.Contains(line, long[:64]) {
				t.Errorf("an audit row contains a submitted password: %s", line)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("list after rotate", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		old := created(t, f, cookie, csrf, `{"name":"ro"}`)
		start := f.clk.now()
		got := rotated(t, f.rotateToken(t, cookie, csrf, old.Token.ID, `{"expiresAt":null}`))

		row := listed(t, f, cookie, old.Token.ID)
		want := start.Add(time.Hour).Format(time.RFC3339Nano)
		if row.PreviousUntil == nil || *row.PreviousUntil != want || row.Hint != got.Token.Hint {
			t.Errorf("listed row = %+v, want previousUntil %s and the new hint %q", row, want, got.Token.Hint)
		}
		_, lrec := f.listTokens(t, cookie)
		if secretShape.MatchString(lrec.Body.String()) || strings.Contains(lrec.Body.String(), got.Secret) || strings.Contains(lrec.Body.String(), old.Secret) {
			t.Errorf("the list carries a secret: %s", lrec.Body)
		}
		// The list tells the client how long the overlap is, from the server's own constant (IN-03).
		if list, _ := f.listTokens(t, cookie); list.RotationOverlapSeconds == nil || *list.RotationOverlapSeconds != int(access.TokenRotationOverlap/time.Second) {
			t.Errorf("rotationOverlapSeconds = %v, want %d", list.RotationOverlapSeconds, int(access.TokenRotationOverlap/time.Second))
		}
		// Once the overlap is over the list stops reporting it: the old secret no longer works (IN-02).
		f.clk.t = start.Add(time.Hour)
		if row := listed(t, f, cookie, old.Token.ID); row.PreviousUntil != nil {
			t.Errorf("listed previousUntil after the overlap = %v, want none", *row.PreviousUntil)
		}
		f.clk.t = start
		// A listed token shows only the rotated one, still with the one overlap.
		if list, _ := f.listTokens(t, cookie); len(list.Tokens) != 1 {
			t.Errorf("%d tokens listed after a rotation, want 1", len(list.Tokens))
		}
	})
}
