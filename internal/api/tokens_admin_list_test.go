// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ianglennon/tierplan/internal/config"
)

// The admin token list, GET /api/tokens (plan 44-05, TADM-01, D-06 to D-08, AM-01, AM-10).

type adminTokenOwnerResp struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	Disabled bool   `json:"disabled"`
	Deleted  bool   `json:"deleted"`
}

type adminTokenResp struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	Hint       string  `json:"hint"`
	Mode       string  `json:"mode"`
	EnvScope   string  `json:"envScope"`
	CreatedAt  string  `json:"createdAt"`
	ExpiresAt  *string `json:"expiresAt"`
	LastUsedAt *string `json:"lastUsedAt"`
	LastUsedIP *string `json:"lastUsedIp"`
	Status     string  `json:"status"`
	RevokedAt  *string `json:"revokedAt"`
	RevokedBy  *string `json:"revokedBy"`
	// Envs is nil when the key is absent and non-nil, possibly empty, when it is present.
	Envs  []adminTokenEnvResp `json:"envs"`
	Owner adminTokenOwnerResp `json:"owner"`
}

type adminTokenEnvResp struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type adminTokenListResp struct {
	Items            []adminTokenResp `json:"items"`
	NextCursor       *string          `json:"nextCursor"`
	APITokensEnabled bool             `json:"apiTokensEnabled"`
}

// adminListTokens reads GET /api/tokens with the query ("" or "status=revoked&kind=service") as the signed-in caller.
func (f *authFixture) adminListTokens(t *testing.T, cookie, query string) *httptest.ResponseRecorder {
	t.Helper()
	path := "/api/tokens"
	if query != "" {
		path += "?" + query
	}
	return f.call(t, authReq{method: http.MethodGet, path: path, cookie: cookie})
}

// mustAdminListTokens is adminListTokens for a read that must answer 200.
func (f *authFixture) mustAdminListTokens(t *testing.T, cookie, query string) (adminTokenListResp, *httptest.ResponseRecorder) {
	t.Helper()
	rec := f.adminListTokens(t, cookie, query)
	if rec.Code != http.StatusOK {
		t.Fatalf("list tokens (%q): %d %s", query, rec.Code, rec.Body)
	}
	var out adminTokenListResp
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("not an admin token list: %v: %s", err, rec.Body)
	}
	return out, rec
}

func TestAdminTokensList(t *testing.T) {
	t.Parallel()

	t.Run("personal and service-account tokens with their owners", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		f.addUser(t, "alice", false)
		f.addUser(t, "bob", false)
		saID := f.addServiceAccount(t, "deploy-bot", "")
		envA, envB, envC := uuid.Must(uuid.NewV7()).String(), uuid.Must(uuid.NewV7()).String(), uuid.Must(uuid.NewV7()).String()
		for _, id := range []string{envA, envB, envC} {
			f.addEnvironmentRow(t, id)
		}
		f.addEnvRole(t, "deploy-bot", envA, "viewer")
		f.addEnvRole(t, "deploy-bot", envC, "viewer")
		aliceCookie, aliceCSRF := f.signIn(t, "alice", false)
		bobCookie, bobCSRF := f.signIn(t, "bob", false)
		adminCookie, adminCSRF := f.signIn(t, "admin", false)

		// Alice's token is the oldest, Bob's is next and the service account's is the newest.
		alice := f.mustCreateToken(t, aliceCookie, aliceCSRF, `{"name":"alice-read"}`)
		f.clk.t = f.clk.t.Add(time.Minute)
		bob := f.mustCreateToken(t, bobCookie, bobCSRF, `{"name":"bob-read"}`)
		if _, err := f.st.Write.Exec(`UPDATE users SET disabled = 1 WHERE id = 'id-bob'`); err != nil {
			t.Fatal(err)
		}
		f.clk.t = f.clk.t.Add(time.Minute)
		sa := f.mustCreateSAToken(t, adminCookie, adminCSRF, saID,
			`{"name":"ci","mode":"write","currentPassword":"`+goodPassword+`","envScope":"listed","envIds":["`+envC+`","`+envA+`"]}`)

		out, rec := f.mustAdminListTokens(t, adminCookie, "")
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", cc)
		}
		if !out.APITokensEnabled {
			t.Error("apiTokensEnabled = false, want true")
		}
		if out.NextCursor != nil {
			t.Errorf("nextCursor = %q on a single page, want absent", *out.NextCursor)
		}
		if len(out.Items) != 3 {
			t.Fatalf("%d items, want 3: %s", len(out.Items), rec.Body)
		}
		if out.Items[0].ID != sa.Token.ID || out.Items[1].ID != bob.Token.ID || out.Items[2].ID != alice.Token.ID {
			t.Fatalf("order = %s %s %s, want newest first: ci, bob-read, alice-read", out.Items[0].Name, out.Items[1].Name, out.Items[2].Name)
		}

		svc, disabled, person := out.Items[0], out.Items[1], out.Items[2]
		if svc.Owner != (adminTokenOwnerResp{ID: saID, Name: "deploy-bot", Kind: "service"}) {
			t.Errorf("service account owner = %+v", svc.Owner)
		}
		if svc.Mode != "write" || svc.EnvScope != "listed" || svc.Status != "active" || svc.Hint == "" || svc.CreatedAt == "" {
			t.Errorf("service account token = %+v", svc)
		}
		wantEnvs := []adminTokenEnvResp{{ID: envA, Name: "env " + envA}, {ID: envC, Name: "env " + envC}}
		slices.SortFunc(wantEnvs, func(a, b adminTokenEnvResp) int { return strings.Compare(a.Name, b.Name) })
		if !slices.Equal(svc.Envs, wantEnvs) {
			t.Errorf("environments = %+v, want %+v in name order", svc.Envs, wantEnvs)
		}
		if disabled.Owner != (adminTokenOwnerResp{ID: "id-bob", Name: "bob", Kind: "user", Disabled: true}) {
			t.Errorf("disabled owner = %+v", disabled.Owner)
		}
		if person.Owner != (adminTokenOwnerResp{ID: "id-alice", Name: "alice", Kind: "user"}) || person.Mode != "read" || person.EnvScope != "all" {
			t.Errorf("alice's token = %+v", person)
		}
		if person.Envs != nil {
			t.Errorf("an all-environments token carries envs %+v", person.Envs)
		}
		if person.RevokedAt != nil || person.RevokedBy != nil || person.ExpiresAt != nil || person.LastUsedAt != nil {
			t.Errorf("a fresh token carries revoke, expiry or use fields: %+v", person)
		}
	})

	t.Run("only a signed-in instance admin reads the list", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		f.addAllEnvAdmin(t, "envadmin")
		f.addUser(t, "plain", false)
		f.addUser(t, "watcher", false)
		envID := uuid.Must(uuid.NewV7()).String()
		f.addEnvironmentRow(t, envID)
		f.addEnvRole(t, "watcher", envID, "viewer")
		saID := f.addServiceAccount(t, "deploy-bot", "")
		cookie, csrf := f.signIn(t, "admin", false)
		read := f.mustCreateToken(t, cookie, csrf, `{"name":"reader"}`)
		write := f.mustCreateToken(t, cookie, csrf, writeBody("writer", goodPassword))
		sa := f.mustCreateSAToken(t, cookie, csrf, saID, `{"name":"ci"}`)

		sessionOf := func(who string) string { c, _ := f.signIn(t, who, false); return c }
		bearer := func(secret string) map[string]string { return map[string]string{"Authorization": "Bearer " + secret} }
		for _, c := range []struct {
			name        string
			req         authReq
			status      int
			problemType string
		}{
			{"signed out", authReq{method: http.MethodGet, path: "/api/tokens"}, http.StatusUnauthorized, ""},
			{"a user with no grant", authReq{method: http.MethodGet, path: "/api/tokens", cookie: sessionOf("plain")}, http.StatusForbidden, ""},
			{"a viewer", authReq{method: http.MethodGet, path: "/api/tokens", cookie: sessionOf("watcher")}, http.StatusForbidden, ""},
			{"an Admin of every environment", authReq{method: http.MethodGet, path: "/api/tokens", cookie: sessionOf("envadmin")}, http.StatusForbidden, ""},
			{"the instance admin's read token", authReq{method: http.MethodGet, path: "/api/tokens", headers: bearer(read.Secret)}, http.StatusForbidden, "session_required"},
			{"the instance admin's write token", authReq{method: http.MethodGet, path: "/api/tokens", headers: bearer(write.Secret)}, http.StatusForbidden, "session_required"},
			{"a service account's token", authReq{method: http.MethodGet, path: "/api/tokens", headers: bearer(sa.Secret)}, http.StatusForbidden, "session_required"},
		} {
			rec := f.call(t, c.req)
			if rec.Code != c.status {
				t.Errorf("%s: %d %s, want %d", c.name, rec.Code, rec.Body, c.status)
				continue
			}
			if c.problemType != "" && problemType(t, rec) != c.problemType {
				t.Errorf("%s: problem %q, want %q", c.name, problemType(t, rec), c.problemType)
			}
			if strings.Contains(rec.Body.String(), `"items"`) || strings.Contains(rec.Body.String(), "reader") {
				t.Errorf("%s: a refusal carries token data: %s", c.name, rec.Body)
			}
		}
		if out, _ := f.mustAdminListTokens(t, cookie, ""); len(out.Items) != 3 {
			t.Errorf("the instance admin reads %d tokens, want 3", len(out.Items))
		}
	})

	t.Run("no answer or log line holds a secret, a hash or a previous hint", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		f.addUser(t, "alice", false)
		saID := f.addServiceAccount(t, "deploy-bot", "")
		aliceCookie, aliceCSRF := f.signIn(t, "alice", false)
		cookie, csrf := f.signIn(t, "admin", false)

		rotated := f.mustCreateToken(t, aliceCookie, aliceCSRF, `{"name":"rotated"}`)
		revoked := f.mustCreateToken(t, aliceCookie, aliceCSRF, `{"name":"revoked"}`)
		sa := f.mustCreateSAToken(t, cookie, csrf, saID, `{"name":"ci"}`)
		rot := f.rotateToken(t, aliceCookie, aliceCSRF, rotated.Token.ID, `{"expiresAt":null}`)
		if rot.Code != http.StatusOK {
			t.Fatalf("rotate: %d %s", rot.Code, rot.Body)
		}
		var rotatedAgain tokenCreatedResp
		if err := json.Unmarshal(rot.Body.Bytes(), &rotatedAgain); err != nil {
			t.Fatal(err)
		}
		if rec := f.revokeToken(t, aliceCookie, aliceCSRF, revoked.Token.ID); rec.Code != http.StatusNoContent {
			t.Fatalf("revoke: %d %s", rec.Code, rec.Body)
		}

		// The stored values a leak would show: the hash, the previous hash and the previous hint.
		var hash, prevHash []byte
		var prevHint string
		if err := f.st.Read.QueryRow(`SELECT hash, prev_hash, prev_hint FROM api_tokens WHERE id = ?`, rotated.Token.ID).Scan(&hash, &prevHash, &prevHint); err != nil {
			t.Fatal(err)
		}
		if len(prevHash) == 0 || prevHint == "" {
			t.Fatal("the rotation left no previous hash or hint to look for")
		}
		var needles []string
		for _, b := range [][]byte{hash, prevHash} {
			needles = append(needles, hex.EncodeToString(b), base64.StdEncoding.EncodeToString(b), base64.RawStdEncoding.EncodeToString(b),
				base64.URLEncoding.EncodeToString(b), base64.RawURLEncoding.EncodeToString(b))
		}
		needles = append(needles, rotated.Secret, rotatedAgain.Secret, revoked.Secret, sa.Secret)
		if prevHint != rotatedAgain.Token.Hint {
			needles = append(needles, prevHint)
		}
		serviceShape := regexp.MustCompile(`tps_[A-Za-z0-9_-]{20,}`)
		keys := regexp.MustCompile(`"(hash|prev[A-Za-z]*|secret|previousHint)"\s*:`)

		for _, query := range []string{"", "status=all", "status=revoked", "kind=service", "q=rot"} {
			_, rec := f.mustAdminListTokens(t, cookie, query)
			body := rec.Body.String()
			if secretShape.MatchString(body) || serviceShape.MatchString(body) || keys.MatchString(body) {
				t.Errorf("%q: the body carries a secret shape or a hash key: %s", query, body)
			}
			for _, n := range needles {
				if strings.Contains(body, n) {
					t.Errorf("%q: the body contains a stored secret value %q", query, n)
				}
			}
		}
		logs := f.logs.String()
		for _, n := range needles {
			if strings.Contains(logs, n) {
				t.Errorf("the server log contains a stored secret value %q", n)
			}
		}
		if secretShape.MatchString(logs) || serviceShape.MatchString(logs) {
			t.Error("the server log carries a secret shape")
		}
	})

	t.Run("limits: 50 by default, 100 at most, clamped, and two pages for 101 tokens", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		f.addUser(t, "alice", false)
		cookie, _ := f.signIn(t, "admin", false)
		base := f.clk.now().UnixNano()
		for i := range 101 {
			// One row each, with its own created time, so the order is the order of i.
			if _, err := f.st.Write.Exec(`INSERT INTO api_tokens (id, owner_id, name, hash, hint, mode, env_scope, created_at, created_by)
				VALUES (?, 'id-alice', ?, ?, 'tpu_…abcd', 'read', 'all', ?, 'id-alice')`,
				fmt.Sprintf("tok-%03d", i), fmt.Sprintf("t%03d", i), []byte(fmt.Sprintf("hash-%03d", i)), base+int64(i)); err != nil {
				t.Fatal(err)
			}
		}
		for query, want := range map[string]int{"": 50, "limit=100": 100, "limit=1000": 100, "limit=7": 7} {
			out, _ := f.mustAdminListTokens(t, cookie, query)
			if len(out.Items) != want {
				t.Errorf("%q: %d items, want %d", query, len(out.Items), want)
			}
			if out.NextCursor == nil {
				t.Errorf("%q: no cursor with 101 tokens", query)
			}
		}
		first, _ := f.mustAdminListTokens(t, cookie, "limit=100")
		second, _ := f.mustAdminListTokens(t, cookie, "limit=100&cursor="+*first.NextCursor)
		if len(second.Items) != 1 || second.NextCursor != nil || second.Items[0].Name != "t000" {
			t.Errorf("second page = %d items, cursor %v; want the oldest token alone", len(second.Items), second.NextCursor)
		}
		if rec := f.adminListTokens(t, cookie, "limit=0"); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("limit=0: %d, want 422", rec.Code)
		}
	})

	t.Run("bad input is a 422 and never logged as a server error", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, _ := f.signIn(t, "admin", false)
		for _, c := range []struct{ name, query, location string }{
			{"status", "status=bogus", "query.status"},
			{"kind", "kind=bogus", "query.kind"},
			{"q of 101 characters", "q=" + strings.Repeat("a", 101), "query.q"},
			{"cursor of garbage", "cursor=%21%21garbage%21%21", "query.cursor"},
			{"cursor of the wrong shape", "cursor=" + base64.RawURLEncoding.EncodeToString([]byte("no-colon")), "query.cursor"},
			{"cursor over 200 characters", "cursor=" + strings.Repeat("a", 201), "query.cursor"},
		} {
			rec := f.adminListTokens(t, cookie, c.query)
			if rec.Code != http.StatusUnprocessableEntity {
				t.Errorf("%s: %d %s, want 422", c.name, rec.Code, rec.Body)
				continue
			}
			// A schema refusal has no problem type of its own; the cursor of the wrong shape is the service's.
			if !strings.Contains(rec.Body.String(), `"location":"`+c.location+`"`) {
				t.Errorf("%s: %s, want a refusal at %s", c.name, rec.Body, c.location)
			}
			if c.name == "cursor of garbage" || c.name == "cursor of the wrong shape" {
				if problemType(t, rec) != "validation_failed" || !strings.Contains(rec.Body.String(), "invalid_cursor") {
					t.Errorf("%s: %s, want validation_failed invalid_cursor", c.name, rec.Body)
				}
			}
		}
		if strings.Contains(f.logs.String(), `"level":"ERROR"`) {
			t.Errorf("a refused input was logged as an error: %s", f.logs)
		}
	})

	t.Run("filters work over HTTP and while API tokens are off", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		f.addUser(t, "alice", false)
		saID := f.addServiceAccount(t, "deploy-bot", "")
		aliceCookie, aliceCSRF := f.signIn(t, "alice", false)
		cookie, csrf := f.signIn(t, "admin", false)
		f.mustCreateToken(t, aliceCookie, aliceCSRF, `{"name":"homepage"}`)
		sa := f.mustCreateSAToken(t, cookie, csrf, saID, `{"name":"ci"}`)
		if rec := f.adminRevokeToken(t, cookie, csrf, sa.Token.ID); rec.Code != http.StatusNoContent {
			t.Fatalf("revoke: %d %s", rec.Code, rec.Body)
		}

		if out, _ := f.mustAdminListTokens(t, cookie, ""); len(out.Items) != 1 || out.Items[0].Name != "homepage" {
			t.Errorf("default list = %+v, want the live token only", out.Items)
		}
		out, _ := f.mustAdminListTokens(t, cookie, "status=revoked&kind=service&q=CI")
		if len(out.Items) != 1 || out.Items[0].ID != sa.Token.ID || out.Items[0].Status != "revoked" ||
			out.Items[0].RevokedAt == nil || out.Items[0].RevokedBy == nil || *out.Items[0].RevokedBy != "admin" {
			t.Errorf("revoked service account token = %+v, want it revoked by admin", out.Items)
		}
		if out, _ := f.mustAdminListTokens(t, cookie, "status=revoked&kind=user"); len(out.Items) != 0 {
			t.Errorf("revoked user tokens = %+v, want none", out.Items)
		}

		f.inst.ApplyAPITokens(false)
		off, _ := f.mustAdminListTokens(t, cookie, "status=all")
		if off.APITokensEnabled || len(off.Items) != 2 {
			t.Errorf("with tokens off: enabled %v, %d items; want false and 2", off.APITokensEnabled, len(off.Items))
		}
	})

	t.Run("an empty server and a filter that matches none give items [] and no cursor", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		cookie, csrf := f.signIn(t, "admin", false)
		_, rec := f.mustAdminListTokens(t, cookie, "")
		if !strings.Contains(rec.Body.String(), `"items":[]`) || strings.Contains(rec.Body.String(), "nextCursor") {
			t.Errorf("empty server body = %s, want items [] and no nextCursor", rec.Body)
		}
		f.mustCreateToken(t, cookie, csrf, `{"name":"mine"}`)
		_, rec = f.mustAdminListTokens(t, cookie, "q=nothing-like-this")
		if !strings.Contains(rec.Body.String(), `"items":[]`) || strings.Contains(rec.Body.String(), "nextCursor") {
			t.Errorf("no-match body = %s, want items [] and no nextCursor", rec.Body)
		}
	})

	t.Run("a token or owner name that looks like markup or SQL comes back as the same text", func(t *testing.T) {
		t.Parallel()
		f := newAuthFixture(t, config.Config{})
		const owner = `o'brien"; DROP TABLE users;--`
		const name = `<img src=x onerror=alert(1)> ' OR 1=1 --`
		ownerID := f.addUser(t, owner, false)
		if _, err := f.st.Write.Exec(`INSERT INTO api_tokens (id, owner_id, name, hash, hint, mode, env_scope, created_at, created_by)
			VALUES ('tok-markup', ?, ?, ?, 'tpu_…abcd', 'read', 'all', ?, ?)`,
			ownerID, name, []byte("markup-hash"), f.clk.now().UnixNano(), ownerID); err != nil {
			t.Fatal(err)
		}
		cookie, _ := f.signIn(t, "admin", false)
		out, _ := f.mustAdminListTokens(t, cookie, "")
		if len(out.Items) != 1 || out.Items[0].Name != name || out.Items[0].Owner.Name != owner {
			t.Fatalf("items = %+v, want the name and owner back unchanged", out.Items)
		}
		if found, _ := f.mustAdminListTokens(t, cookie, "q="+"%27+OR+1%3D1"); len(found.Items) != 1 {
			t.Errorf("a search for the SQL text found %d items, want 1 literal match", len(found.Items))
		}
		if other, _ := f.mustAdminListTokens(t, cookie, "q=%25"); len(other.Items) != 0 {
			t.Errorf("a search for %% found %d items, want none", len(other.Items))
		}
	})
}
