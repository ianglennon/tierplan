// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
}
