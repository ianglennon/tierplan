// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ianglennon/tierplan/internal/access"
	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/config"
)

// The personal-token management routes (plan 40-09, D-15, D-16, TOK-02 to TOK-04).

// secretShape is a whole personal-token secret: the prefix and the 49 characters after it. The hint
// ("tpu_" then an ellipsis and four characters) does not match.
var secretShape = regexp.MustCompile(`tpu_[A-Za-z0-9_-]{20,}`)

type tokenResp struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	Hint       string  `json:"hint"`
	Mode       string  `json:"mode"`
	EnvScope   string  `json:"envScope"`
	CreatedAt  string  `json:"createdAt"`
	ExpiresAt  *string `json:"expiresAt"`
	LastUsedAt *string `json:"lastUsedAt"`
	LastUsedIP *string `json:"lastUsedIp"`
	Expired    bool    `json:"expired"`
	// Envs is nil when the key is absent and non-nil, possibly empty, when it is present.
	Envs          []tokenEnvResp `json:"envs"`
	PreviousUntil *string        `json:"previousUntil"`
}

type tokenEnvResp struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Reachable bool   `json:"reachable"`
}

type tokenListResp struct {
	Tokens                []tokenResp `json:"tokens"`
	APITokensEnabled      bool        `json:"apiTokensEnabled"`
	APITokenWritesEnabled bool        `json:"apiTokenWritesEnabled"`
	// RotationOverlapSeconds is a pointer so an absent key is told from zero.
	RotationOverlapSeconds *int `json:"rotationOverlapSeconds"`
}

type tokenCreatedResp struct {
	Token  tokenResp `json:"token"`
	Secret string    `json:"secret"`
}

func (f *authFixture) createToken(t *testing.T, cookie, csrf, body string) *httptest.ResponseRecorder {
	t.Helper()
	return f.call(t, authReq{method: http.MethodPost, path: "/api/me/tokens", body: body, cookie: cookie, csrf: csrf})
}

func (f *authFixture) listTokens(t *testing.T, cookie string) (tokenListResp, *httptest.ResponseRecorder) {
	t.Helper()
	rec := f.call(t, authReq{method: http.MethodGet, path: "/api/me/tokens", cookie: cookie})
	if rec.Code != http.StatusOK {
		t.Fatalf("list tokens: %d %s", rec.Code, rec.Body)
	}
	var out tokenListResp
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("not a token list: %v: %s", err, rec.Body)
	}
	return out, rec
}

func (f *authFixture) revokeToken(t *testing.T, cookie, csrf, id string) *httptest.ResponseRecorder {
	t.Helper()
	return f.call(t, authReq{method: http.MethodDelete, path: "/api/me/tokens/" + id, cookie: cookie, csrf: csrf})
}

func TestTokensAPI(t *testing.T) {
	t.Parallel()

	t.Run("create then list", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)

		rec := f.createToken(t, cookie, csrf, `{"name":"Homepage","expiresAt":null}`)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create: %d %s", rec.Code, rec.Body)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("create Cache-Control = %q, want no-store", cc)
		}
		var created tokenCreatedResp
		if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
			t.Fatal(err)
		}
		if len(created.Secret) != 53 || !strings.HasPrefix(created.Secret, "tpu_") {
			t.Fatalf("secret has %d characters and prefix %q, want 53 starting tpu_", len(created.Secret), created.Secret[:min(4, len(created.Secret))])
		}

		list, lrec := f.listTokens(t, cookie)
		if cc := lrec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("list Cache-Control = %q, want no-store", cc)
		}
		if len(list.Tokens) != 1 {
			t.Fatalf("listed %d tokens, want 1: %s", len(list.Tokens), lrec.Body)
		}
		row := list.Tokens[0]
		if row.Name != "Homepage" || row.Mode != "read" || row.EnvScope != "all" || row.ExpiresAt != nil || row.ID != created.Token.ID {
			t.Errorf("row = %+v, want Homepage, read, all, no expiry, id %s", row, created.Token.ID)
		}
		if !strings.HasSuffix(row.Hint, created.Secret[len(created.Secret)-4:]) {
			t.Errorf("hint %q does not end in the secret's last 4 characters", row.Hint)
		}
		if !list.APITokensEnabled {
			t.Error("apiTokensEnabled = false, want true")
		}
		if strings.Contains(lrec.Body.String(), created.Secret) {
			t.Error("the list body contains the secret")
		}
	})

	t.Run("empty list", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, _ := f.signIn(t, "admin", false)
		list, rec := f.listTokens(t, cookie)
		if len(list.Tokens) != 0 || !list.APITokensEnabled {
			t.Errorf("list = %+v, want no tokens and apiTokensEnabled", list)
		}
		if !strings.Contains(rec.Body.String(), `"tokens":[]`) {
			t.Errorf("body %s, want tokens as an empty array, not null", rec.Body)
		}
	})

	t.Run("never used", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		if rec := f.createToken(t, cookie, csrf, `{"name":"Fresh"}`); rec.Code != http.StatusCreated {
			t.Fatalf("create: %d %s", rec.Code, rec.Body)
		}
		_, rec := f.listTokens(t, cookie)
		var raw struct {
			Tokens []map[string]json.RawMessage `json:"tokens"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil || len(raw.Tokens) != 1 {
			t.Fatalf("list: %v %s", err, rec.Body)
		}
		for _, k := range []string{"lastUsedAt", "lastUsedIp", "expiresAt"} {
			if _, ok := raw.Tokens[0][k]; ok {
				t.Errorf("a never-used, never-expiring token has a %s key: %s", k, rec.Body)
			}
		}
	})

	t.Run("name rules", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		for _, name := range []string{"", "   ", strings.Repeat("a", 65), strings.Repeat("é", 65)} {
			rec := f.createToken(t, cookie, csrf, fmt.Sprintf(`{"name":%q}`, name))
			if rec.Code != http.StatusUnprocessableEntity {
				t.Errorf("name %q: %d %s, want 422", name, rec.Code, rec.Body)
			}
			if name != "" && problemType(t, rec) != "invalid_token_name" {
				t.Errorf("name %q: problem %q, want invalid_token_name", name, problemType(t, rec))
			}
		}
		if rec := f.createToken(t, cookie, csrf, fmt.Sprintf(`{"name":%q}`, strings.Repeat("é", 64))); rec.Code != http.StatusCreated {
			t.Errorf("64 code points: %d %s, want 201", rec.Code, rec.Body)
		}
		if rec := f.createToken(t, cookie, csrf, `{"name":"Homepage"}`); rec.Code != http.StatusCreated {
			t.Fatalf("create: %d %s", rec.Code, rec.Body)
		}
		rec := f.createToken(t, cookie, csrf, `{"name":"Homepage"}`)
		if rec.Code != http.StatusConflict || problemType(t, rec) != "token_name_taken" {
			t.Errorf("duplicate: %d %s, want 409 token_name_taken", rec.Code, rec.Body)
		}
		if list, _ := f.listTokens(t, cookie); len(list.Tokens) != 2 {
			t.Errorf("%d tokens after the refusals, want 2", len(list.Tokens))
		}
	})

	t.Run("expiry rules", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		now := f.clk.now()
		far := now.AddDate(100, 1, 0).Format(time.RFC3339)
		for _, at := range []string{now.Format(time.RFC3339), now.Add(-time.Hour).Format(time.RFC3339), far, "3000-01-01T00:00:00Z"} {
			rec := f.createToken(t, cookie, csrf, fmt.Sprintf(`{"name":"Late","expiresAt":%q}`, at))
			if rec.Code != http.StatusUnprocessableEntity || problemType(t, rec) != "invalid_token_expiry" {
				t.Errorf("expiry %s: %d %s, want 422 invalid_token_expiry", at, rec.Code, rec.Body)
			}
		}
		want := now.Add(24 * time.Hour).UTC()
		rec := f.createToken(t, cookie, csrf, fmt.Sprintf(`{"name":"Soon","expiresAt":%q}`, want.Format(time.RFC3339)))
		if rec.Code != http.StatusCreated {
			t.Fatalf("a day ahead: %d %s", rec.Code, rec.Body)
		}
		var created tokenCreatedResp
		if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
			t.Fatal(err)
		}
		if created.Token.ExpiresAt == nil {
			t.Fatalf("no expiresAt in %s", rec.Body)
		}
		if got, err := time.Parse(time.RFC3339, *created.Token.ExpiresAt); err != nil || !got.Equal(want) {
			t.Errorf("expiresAt = %v (%v), want %v", got, err, want)
		}
		list, _ := f.listTokens(t, cookie)
		if len(list.Tokens) != 1 || list.Tokens[0].Expired {
			t.Errorf("list = %+v, want one unexpired token", list)
		}
		f.clk.t = want.Add(time.Second)
		cookie2, _ := f.signIn(t, "admin", false)
		list, _ = f.listTokens(t, cookie2)
		if len(list.Tokens) != 1 || !list.Tokens[0].Expired {
			t.Errorf("after the expiry: %+v, want the token listed as expired", list)
		}
	})

	t.Run("limit", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		for i := range 50 {
			if rec := f.createToken(t, cookie, csrf, fmt.Sprintf(`{"name":"t%d"}`, i)); rec.Code != http.StatusCreated {
				t.Fatalf("create %d: %d %s", i, rec.Code, rec.Body)
			}
		}
		rec := f.createToken(t, cookie, csrf, `{"name":"one-too-many"}`)
		if rec.Code != http.StatusConflict || problemType(t, rec) != "token_limit" || !strings.Contains(rec.Body.String(), "50") {
			t.Errorf("51st: %d %s, want 409 token_limit naming 50", rec.Code, rec.Body)
		}
		if list, _ := f.listTokens(t, cookie); len(list.Tokens) != 50 {
			t.Errorf("%d tokens, want 50", len(list.Tokens))
		}
	})

	t.Run("switch off", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		rec := f.createToken(t, cookie, csrf, `{"name":"Before"}`)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create: %d %s", rec.Code, rec.Body)
		}
		var created tokenCreatedResp
		if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
			t.Fatal(err)
		}
		f.inst.ApplyAPITokens(false)
		rec = f.createToken(t, cookie, csrf, `{"name":"After"}`)
		if rec.Code != http.StatusConflict || problemType(t, rec) != "api_tokens_disabled" {
			t.Errorf("create while off: %d %s, want 409 api_tokens_disabled", rec.Code, rec.Body)
		}
		list, _ := f.listTokens(t, cookie)
		if list.APITokensEnabled || len(list.Tokens) != 1 {
			t.Errorf("list while off = %+v, want the one row and apiTokensEnabled false", list)
		}
		if rec := f.revokeToken(t, cookie, csrf, created.Token.ID); rec.Code != http.StatusNoContent {
			t.Errorf("revoke while off: %d %s, want 204", rec.Code, rec.Body)
		}
	})

	t.Run("revoke", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		f.addUser(t, "alice", false)
		aliceCookie, aliceCSRF := f.signIn(t, "alice", false)
		mine := f.createToken(t, cookie, csrf, `{"name":"Mine"}`)
		theirs := f.createToken(t, aliceCookie, aliceCSRF, `{"name":"Theirs"}`)
		var m, a tokenCreatedResp
		if err := json.Unmarshal(mine.Body.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(theirs.Body.Bytes(), &a); err != nil {
			t.Fatal(err)
		}

		if rec := f.revokeToken(t, cookie, csrf, a.Token.ID); rec.Code != http.StatusNotFound || problemType(t, rec) != "token_not_found" {
			t.Errorf("another user's token: %d %s, want 404 token_not_found", rec.Code, rec.Body)
		}
		if rec := f.revokeToken(t, cookie, csrf, "no-such-token"); rec.Code != http.StatusNotFound || problemType(t, rec) != "token_not_found" {
			t.Errorf("unknown token: %d %s, want 404 token_not_found", rec.Code, rec.Body)
		}
		if n := len(f.audits(t, "token.revoked")); n != 0 {
			t.Fatalf("%d token.revoked rows after refusals, want 0", n)
		}
		if rec := f.revokeToken(t, cookie, csrf, m.Token.ID); rec.Code != http.StatusNoContent {
			t.Fatalf("revoke: %d %s, want 204", rec.Code, rec.Body)
		}
		if n := len(f.audits(t, "token.revoked")); n != 1 {
			t.Errorf("%d token.revoked rows, want 1", n)
		}
		if rec := f.revokeToken(t, cookie, csrf, m.Token.ID); rec.Code != http.StatusNotFound || problemType(t, rec) != "token_not_found" {
			t.Errorf("second revoke: %d %s, want 404 token_not_found", rec.Code, rec.Body)
		}
		if n := len(f.audits(t, "token.revoked")); n != 1 {
			t.Errorf("%d token.revoked rows after the repeat, want still 1", n)
		}
		if list, _ := f.listTokens(t, cookie); len(list.Tokens) != 0 {
			t.Errorf("revoked token still listed: %+v", list.Tokens)
		}
		if list, _ := f.listTokens(t, aliceCookie); len(list.Tokens) != 1 {
			t.Errorf("alice's token was affected: %+v", list.Tokens)
		}
	})

	t.Run("a session is needed", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		for _, r := range []authReq{
			{method: http.MethodGet, path: "/api/me/tokens"},
			{method: http.MethodPost, path: "/api/me/tokens", body: `{"name":"x"}`},
			{method: http.MethodDelete, path: "/api/me/tokens/abc"},
		} {
			if rec := f.call(t, r); rec.Code != http.StatusUnauthorized {
				t.Errorf("%s %s without a session: %d %s, want 401", r.method, r.path, rec.Code, rec.Body)
			}
		}
	})

	t.Run("no secret outside create", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		rec := f.createToken(t, cookie, csrf, `{"name":"Homepage"}`)
		var created tokenCreatedResp
		if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
			t.Fatal(err)
		}
		bodies := map[string]string{}
		_, lrec := f.listTokens(t, cookie)
		bodies["list"] = lrec.Body.String()
		bodies["duplicate name"] = f.createToken(t, cookie, csrf, `{"name":"Homepage"}`).Body.String()
		bodies["empty name"] = f.createToken(t, cookie, csrf, `{"name":" "}`).Body.String()
		bodies["bad expiry"] = f.createToken(t, cookie, csrf, `{"name":"X","expiresAt":"2020-01-01T00:00:00Z"}`).Body.String()
		bodies["not found"] = f.revokeToken(t, cookie, csrf, "nope").Body.String()
		f.inst.ApplyAPITokens(false)
		bodies["disabled"] = f.createToken(t, cookie, csrf, `{"name":"Y"}`).Body.String()
		for where, body := range bodies {
			if strings.Contains(body, created.Secret) || secretShape.MatchString(body) || strings.Contains(body, `"hash"`) {
				t.Errorf("%s body carries a secret or hash: %s", where, body)
			}
		}
		rows, err := f.st.Read.Query(`SELECT details FROM audit_log WHERE action LIKE 'token.%'`)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		n := 0
		for rows.Next() {
			var d string
			if err := rows.Scan(&d); err != nil {
				t.Fatal(err)
			}
			n++
			if strings.Contains(d, created.Secret) || secretShape.MatchString(d) {
				t.Errorf("an audit row carries the secret: %s", d)
			}
		}
		if n == 0 {
			t.Error("no token audit rows were read")
		}
		spec, err := os.ReadFile("../../openapi.json")
		if err != nil {
			t.Fatal(err)
		}
		if secretShape.MatchString(string(spec)) {
			t.Error("the OpenAPI document carries a tpu_ example")
		}
	})

	// newEnv makes an environment row and returns its ID. Its name is "env <id>", so
	// the order of names is the order of IDs.
	newEnv := func(t *testing.T, f *authFixture) string {
		t.Helper()
		id := uuid.Must(uuid.NewV7()).String()
		f.addEnvironmentRow(t, id)
		return id
	}
	rowCounts := func(t *testing.T, f *authFixture) (tokens, envs int) {
		t.Helper()
		if err := f.st.Read.QueryRow(`SELECT COUNT(*) FROM api_tokens`).Scan(&tokens); err != nil {
			t.Fatal(err)
		}
		if err := f.st.Read.QueryRow(`SELECT COUNT(*) FROM api_token_envs`).Scan(&envs); err != nil {
			t.Fatal(err)
		}
		return tokens, envs
	}
	listedBody := func(name string, ids ...string) string {
		b, err := json.Marshal(map[string]any{"name": name, "envScope": "listed", "envIds": ids})
		if err != nil {
			panic(err)
		}
		return string(b)
	}

	t.Run("listed create", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		envA := newEnv(t, f)

		rec := f.createToken(t, cookie, csrf, listedBody("homepage", envA, envA))
		if rec.Code != http.StatusCreated {
			t.Fatalf("create: %d %s", rec.Code, rec.Body)
		}
		var created tokenCreatedResp
		if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
			t.Fatal(err)
		}
		want := []tokenEnvResp{{ID: envA, Name: "env " + envA, Reachable: true}}
		if created.Token.EnvScope != "listed" || !slices.Equal(created.Token.Envs, want) {
			t.Errorf("token = %+v, want envScope listed with envs %+v", created.Token, want)
		}
		if tokens, envs := rowCounts(t, f); tokens != 1 || envs != 1 {
			t.Errorf("%d token rows and %d env rows, want 1 and 1", tokens, envs)
		}

		all := f.createToken(t, cookie, csrf, `{"name":"everything","envScope":"all"}`)
		if all.Code != http.StatusCreated {
			t.Fatalf("create all: %d %s", all.Code, all.Body)
		}
		if strings.Contains(all.Body.String(), `"envs"`) {
			t.Errorf("an all-environments token carries envs: %s", all.Body)
		}
	})

	t.Run("env field problems", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		envA := newEnv(t, f)
		unseen := newEnv(t, f)
		f.addUser(t, "alice", false)
		f.addEnvRole(t, "alice", envA, "viewer")
		aliceCookie, aliceCSRF := f.signIn(t, "alice", false)

		problem := func(t *testing.T, rec *httptest.ResponseRecorder, location, message string) {
			t.Helper()
			if rec.Code != http.StatusUnprocessableEntity || problemType(t, rec) != "validation_failed" {
				t.Fatalf("%d %s, want 422 validation_failed", rec.Code, rec.Body)
			}
			var body struct {
				Errors []struct {
					Location string `json:"location"`
					Message  string `json:"message"`
					Value    any    `json:"value"`
				} `json:"errors"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if len(body.Errors) != 1 || body.Errors[0].Location != location || body.Errors[0].Message != message || body.Errors[0].Value != nil {
				t.Fatalf("errors = %+v, want one %s %s with no value", body.Errors, location, message)
			}
		}
		problem(t, f.createToken(t, cookie, csrf, listedBody("a")), "body.envIds", "envs_required")
		problem(t, f.createToken(t, cookie, csrf, `{"name":"b","envIds":["`+envA+`"]}`), "body.envIds", "envs_not_allowed")
		problem(t, f.createToken(t, cookie, csrf, `{"name":"c","envScope":"all","envIds":["`+envA+`"]}`), "body.envIds", "envs_not_allowed")

		unknown := f.createToken(t, aliceCookie, aliceCSRF, listedBody("d", uuid.Must(uuid.NewV7()).String()))
		notSeen := f.createToken(t, aliceCookie, aliceCSRF, listedBody("d", unseen))
		problem(t, unknown, "body.envIds", "env_not_found")
		problem(t, notSeen, "body.envIds", "env_not_found")
		if unknown.Body.String() != notSeen.Body.String() {
			t.Errorf("an unknown ID answers %s, an unseen one %s; want the same bytes", unknown.Body, notSeen.Body)
		}
		if strings.Contains(notSeen.Body.String(), unseen) {
			t.Errorf("the refusal names the ID: %s", notSeen.Body)
		}
		// One bad ID among good ones refuses the whole create.
		problem(t, f.createToken(t, aliceCookie, aliceCSRF, listedBody("e", envA, unseen)), "body.envIds", "env_not_found")
		// An ID too long for any environment is not found, and the answer does not echo it.
		long := f.createToken(t, aliceCookie, aliceCSRF, listedBody("f", strings.Repeat("x", 80)))
		problem(t, long, "body.envIds", "env_not_found")
		if strings.Contains(long.Body.String(), "xxxx") {
			t.Errorf("the refusal echoes the long ID: %s", long.Body)
		}
		if rec := f.createToken(t, cookie, csrf, `{"name":"g","envScope":"some"}`); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("an unknown envScope: %d %s, want 422", rec.Code, rec.Body)
		}
		if tokens, envs := rowCounts(t, f); tokens != 0 || envs != 0 {
			t.Errorf("%d token rows and %d env rows after the refusals, want none", tokens, envs)
		}
		if n := len(f.audits(t, "token.created")); n != 0 {
			t.Errorf("%d token.created rows after the refusals, want 0", n)
		}
	})

	t.Run("too many IDs", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		ids := make([]string, 101)
		for i := range ids {
			ids[i] = uuid.Must(uuid.NewV7()).String()
		}
		if rec := f.createToken(t, cookie, csrf, listedBody("many", ids...)); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("101 IDs: %d %s, want 422", rec.Code, rec.Body)
		}
		if tokens, _ := rowCounts(t, f); tokens != 0 {
			t.Errorf("%d token rows after the refusal, want 0", tokens)
		}
	})

	t.Run("empty name with environments", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		envA := newEnv(t, f)
		for _, name := range []string{"   ", ""} {
			rec := f.createToken(t, cookie, csrf, listedBody(name, envA))
			if rec.Code != http.StatusUnprocessableEntity || problemType(t, rec) != "invalid_token_name" {
				t.Errorf("name %q: %d %s, want 422 invalid_token_name", name, rec.Code, rec.Body)
			}
		}
		if tokens, envs := rowCounts(t, f); tokens != 0 || envs != 0 {
			t.Errorf("%d token rows and %d env rows after the refusals, want none", tokens, envs)
		}
	})

	t.Run("list body", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		first, second := newEnv(t, f), newEnv(t, f)
		// Created in the other order, listed by name.
		rec := f.createToken(t, cookie, csrf, listedBody("narrow", second, first))
		if rec.Code != http.StatusCreated {
			t.Fatalf("create: %d %s", rec.Code, rec.Body)
		}
		var narrow tokenCreatedResp
		if err := json.Unmarshal(rec.Body.Bytes(), &narrow); err != nil {
			t.Fatal(err)
		}
		if rec := f.createToken(t, cookie, csrf, `{"name":"wide"}`); rec.Code != http.StatusCreated {
			t.Fatalf("create: %d %s", rec.Code, rec.Body)
		}

		list, lrec := f.listTokens(t, cookie)
		if cc := lrec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("list Cache-Control = %q, want no-store", cc)
		}
		byName := map[string]tokenResp{}
		for _, row := range list.Tokens {
			byName[row.Name] = row
		}
		wantEnvs := []tokenEnvResp{{ID: first, Name: "env " + first, Reachable: true}, {ID: second, Name: "env " + second, Reachable: true}}
		if got := byName["narrow"]; got.Mode != "read" || got.EnvScope != "listed" || !slices.Equal(got.Envs, wantEnvs) || got.PreviousUntil != nil {
			t.Errorf("narrow row = %+v, want read, listed, envs %+v and no previousUntil", got, wantEnvs)
		}
		if got := byName["wide"]; got.EnvScope != "all" || got.Envs != nil {
			t.Errorf("wide row = %+v, want all with no envs", got)
		}
		if strings.Contains(lrec.Body.String(), `"previousUntil"`) {
			t.Errorf("a token that was never rotated carries previousUntil: %s", lrec.Body)
		}
		if !list.APITokenWritesEnabled || list.APITokenWritesEnabled != f.inst.APITokenWritesEnabled() {
			t.Errorf("apiTokenWritesEnabled = %v, the instance says %v", list.APITokenWritesEnabled, f.inst.APITokenWritesEnabled())
		}

		// A service rotation leaves a previous secret: the row carries when it ends.
		_, _, err := f.access.RotateToken(t.Context(), audit.Actor{Type: audit.ActorUser, ID: "id-admin", Name: "admin"}, "id-admin", narrow.Token.ID, access.RotateTokenInput{})
		if err != nil {
			t.Fatal(err)
		}
		list, _ = f.listTokens(t, cookie)
		want := f.clk.now().Add(access.TokenRotationOverlap).Format(time.RFC3339Nano)
		for _, row := range list.Tokens {
			switch {
			case row.Name == "narrow" && (row.PreviousUntil == nil || *row.PreviousUntil != want):
				t.Errorf("narrow previousUntil = %v, want %s", row.PreviousUntil, want)
			case row.Name == "wide" && row.PreviousUntil != nil:
				t.Errorf("wide previousUntil = %v, want none", *row.PreviousUntil)
			}
		}

		f.inst.ApplyAPITokenWrites(false)
		list, _ = f.listTokens(t, cookie)
		if list.APITokenWritesEnabled || !list.APITokensEnabled {
			t.Errorf("after the writes switch went off: %+v, want apiTokenWritesEnabled false and apiTokensEnabled true", list)
		}
	})
}
