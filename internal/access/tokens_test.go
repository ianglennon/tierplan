// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package access_test

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/ianglennon/tierplan/internal/access"
	"github.com/ianglennon/tierplan/internal/auth"
)

// Personal API tokens: create, list, revoke and revoke-on-delete (Phase 40, plan
// 40-08, TOK-02 to TOK-04, D-09, D-14, D-16).

func TestCreateToken(t *testing.T) {
	t.Run("created token authenticates", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")

		info, secret, err := f.svc.CreateToken(f.ctx, testAdmin, "alice", access.CreateTokenInput{Name: "build-bot"})
		if err != nil {
			t.Fatal(err)
		}
		if info.Name != "build-bot" || info.Mode != "read" || info.EnvScope != "all" || info.ExpiresAt != nil {
			t.Fatalf("info = %+v, want a read-only all-environments token that never expires", info)
		}
		if err := auth.CheckToken(secret); err != nil || secret[:4] != auth.PrefixPersonal {
			t.Fatalf("secret is not a tpu_ token: %v", err)
		}

		var hash []byte
		var hint, mode, scope, createdBy string
		if err := f.st.Read.QueryRow(`SELECT hash, hint, mode, env_scope, created_by FROM api_tokens WHERE id = ?`, info.ID).
			Scan(&hash, &hint, &mode, &scope, &createdBy); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(hash, auth.HashToken(secret)) || hint != auth.TokenHint(secret) || hint != info.Hint {
			t.Fatalf("stored hash/hint do not match the secret's")
		}
		if bytes.Contains(hash, []byte(secret)) || hint == secret {
			t.Fatal("the secret is stored")
		}
		if mode != "read" || scope != "all" || createdBy != testAdmin.ID {
			t.Fatalf("row = %q %q %q", mode, scope, createdBy)
		}

		if n := f.count(t, `SELECT COUNT(*) FROM audit_log WHERE action = 'token.created'`); n != 1 {
			t.Fatalf("token.created rows = %d, want 1", n)
		}
		var d map[string]string
		if err := json.Unmarshal([]byte(f.auditDetails(t, "token.created")), &d); err != nil {
			t.Fatal(err)
		}
		want := map[string]string{"credential_id": info.ID, "name": "build-bot", "mode": "read", "env_scope": "all", "expires_at": "never"}
		if len(d) != len(want) {
			t.Fatalf("details = %v, want exactly %v", d, want)
		}
		for k, v := range want {
			if d[k] != v {
				t.Fatalf("details[%s] = %q, want %q", k, d[k], v)
			}
		}
		for k, v := range d {
			if v == secret {
				t.Fatalf("details[%s] is the secret", k)
			}
		}
		var tt, tid string
		if err := f.st.Read.QueryRow(`SELECT target_type, target_id FROM audit_log WHERE action = 'token.created'`).Scan(&tt, &tid); err != nil || tt != "user" || tid != "alice" {
			t.Fatalf("target = %q %q (%v), want user alice", tt, tid, err)
		}

		req := httptest.NewRequest("GET", "/api/fleet/summary", nil)
		p, err := auth.NewBearer(f.st, auth.BearerOptions{Now: f.clk.now}).Authenticate(req, secret)
		if err != nil {
			t.Fatalf("the minted secret was refused: %v", err)
		}
		if p.ID != "alice" || p.Token == nil || p.Token.ID != info.ID {
			t.Fatalf("principal = %+v, want alice acting through token %s", p, info.ID)
		}
	})
}
