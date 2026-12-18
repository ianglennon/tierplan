// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package access_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/access"
	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/rbac"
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
		want := map[string]string{"credential_id": info.ID, "owner_id": "alice", "name": "build-bot", "mode": "read", "env_scope": "all", "env_count": "0", "expires_at": "never"}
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
		if err := f.st.Read.QueryRow(`SELECT target_type, target_id FROM audit_log WHERE action = 'token.created'`).Scan(&tt, &tid); err != nil || tt != "api_token" || tid != info.ID {
			t.Fatalf("target = %q %q (%v), want api_token %s", tt, tid, err, info.ID)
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

	create := func(t *testing.T, f *ownedFixture, owner, name string, exp *time.Time) (access.TokenInfo, error) {
		t.Helper()
		info, _, err := f.svc.CreateToken(f.ctx, testAdmin, owner, access.CreateTokenInput{Name: name, ExpiresAt: exp})
		return info, err
	}
	at := func(d time.Duration) *time.Time { v := testNow.Add(d); return &v }

	t.Run("a name is trimmed", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		info, err := create(t, f, "alice", "  build-bot  ", nil)
		if err != nil || info.Name != "build-bot" {
			t.Fatalf("info = %+v, %v; want the trimmed name", info, err)
		}
		if n := f.count(t, `SELECT COUNT(*) FROM api_tokens WHERE name = 'build-bot'`); n != 1 {
			t.Fatalf("stored rows with the trimmed name = %d, want 1", n)
		}
	})

	t.Run("an empty or blank name is refused", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		for _, name := range []string{"", "   ", "\t\n"} {
			if _, err := create(t, f, "alice", name, nil); !errors.Is(err, access.ErrTokenName) {
				t.Fatalf("name %q: err = %v, want ErrTokenName", name, err)
			}
		}
		if n := f.count(t, `SELECT COUNT(*) FROM api_tokens`); n != 0 {
			t.Fatalf("rows = %d, want 0", n)
		}
	})

	t.Run("a name counts code points, not bytes", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		if _, err := create(t, f, "alice", strings.Repeat("é", 64), nil); err != nil {
			t.Fatalf("64 code points: %v", err)
		}
		if _, err := create(t, f, "alice", strings.Repeat("é", 65), nil); !errors.Is(err, access.ErrTokenName) {
			t.Fatalf("65 code points: err = %v, want ErrTokenName", err)
		}
	})

	t.Run("names are case-sensitive", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		if _, err := create(t, f, "alice", "Bot", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := create(t, f, "alice", "bot", nil); err != nil {
			t.Fatalf("a differently cased name = %v, want it allowed", err)
		}
	})

	t.Run("a live duplicate is refused and another owner may reuse the name", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		f.addUser(t, "bob")
		if _, err := create(t, f, "alice", "ci", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := create(t, f, "alice", " ci ", nil); !errors.Is(err, access.ErrTokenNameTaken) {
			t.Fatalf("duplicate = %v, want ErrTokenNameTaken", err)
		}
		if _, err := create(t, f, "bob", "ci", nil); err != nil {
			t.Fatalf("another owner's same name = %v", err)
		}
	})

	t.Run("an expired or revoked token frees its name", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		if _, err := create(t, f, "alice", "ci", at(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if _, err := create(t, f, "alice", "ci", nil); !errors.Is(err, access.ErrTokenNameTaken) {
			t.Fatalf("before expiry: %v, want ErrTokenNameTaken", err)
		}
		f.clk.t = testNow.Add(time.Hour) // the expiry instant itself: no longer live
		second, err := create(t, f, "alice", "ci", nil)
		if err != nil {
			t.Fatalf("after expiry: %v, want the name free", err)
		}
		if err := f.svc.RevokeToken(f.ctx, testAdmin, "alice", second.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := create(t, f, "alice", "ci", nil); err != nil {
			t.Fatalf("after revoke: %v, want the name free", err)
		}
	})

	t.Run("an expiry must be in the future", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		for _, d := range []time.Duration{0, -time.Second, -24 * time.Hour} {
			if _, err := create(t, f, "alice", "ci", at(d)); !errors.Is(err, access.ErrTokenExpiry) {
				t.Fatalf("expiry %v from now: err = %v, want ErrTokenExpiry", d, err)
			}
		}
		if _, err := create(t, f, "alice", "ci", at(time.Nanosecond)); err != nil {
			t.Fatalf("one nanosecond ahead = %v, want it accepted", err)
		}
	})

	t.Run("an expiry past the storable range is refused", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		for _, year := range []int{3000, 9999} {
			far := time.Date(year, time.January, 1, 0, 0, 0, 0, time.UTC)
			if _, err := create(t, f, "alice", "ci", &far); !errors.Is(err, access.ErrTokenExpiry) {
				t.Fatalf("expiry in %d: err = %v, want ErrTokenExpiry", year, err)
			}
		}
		edge := testNow.AddDate(access.MaxTokenYears, 0, 0)
		if _, err := create(t, f, "alice", "edge", &edge); err != nil {
			t.Fatalf("expiry exactly %d years ahead = %v, want it accepted", access.MaxTokenYears, err)
		}
		over := edge.Add(time.Nanosecond)
		if _, err := create(t, f, "alice", "over", &over); !errors.Is(err, access.ErrTokenExpiry) {
			t.Fatalf("expiry just past %d years: err = %v, want ErrTokenExpiry", access.MaxTokenYears, err)
		}
	})

	t.Run("no expiry stores NULL and an expiry is stored and audited", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		never, err := create(t, f, "alice", "never", nil)
		if err != nil {
			t.Fatal(err)
		}
		soon, err := create(t, f, "alice", "soon", at(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		if n := f.count(t, `SELECT COUNT(*) FROM api_tokens WHERE id = ? AND expires_at IS NULL`, never.ID); n != 1 {
			t.Fatal("a token with no expiry must store NULL")
		}
		if n := f.count(t, `SELECT COUNT(*) FROM api_tokens WHERE id = ? AND expires_at = ?`, soon.ID, testNow.Add(time.Hour).UnixNano()); n != 1 {
			t.Fatal("the expiry is not stored as UTC nanoseconds")
		}
		if n := f.count(t, `SELECT COUNT(*) FROM audit_log WHERE action = 'token.created' AND details LIKE '%"expires_at":"2026-01-01T01:00:00Z"%'`); n != 1 {
			t.Fatal("the expiry is not audited as RFC 3339")
		}
	})

	t.Run("the 51st live token is refused and an expired one does not count", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		if _, err := create(t, f, "alice", "short-lived", at(time.Hour)); err != nil {
			t.Fatal(err)
		}
		for i := 1; i < access.MaxLiveTokens; i++ {
			if _, err := create(t, f, "alice", fmt.Sprintf("t%02d", i), nil); err != nil {
				t.Fatalf("token %d: %v", i, err)
			}
		}
		_, err := create(t, f, "alice", "one-too-many", nil)
		var lim *access.TokenLimitError
		if !errors.Is(err, access.ErrTokenLimit) || !errors.As(err, &lim) || lim.Live != 50 {
			t.Fatalf("51st = %v, want a TokenLimitError with Live 50", err)
		}
		f.clk.t = testNow.Add(2 * time.Hour) // the short-lived one has ended
		if _, err := create(t, f, "alice", "one-too-many", nil); err != nil {
			t.Fatalf("after one expired: %v, want the slot free", err)
		}
	})

	t.Run("the cap is per owner", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		f.addUser(t, "bob")
		for i := 0; i < access.MaxLiveTokens; i++ {
			if _, err := create(t, f, "alice", fmt.Sprintf("t%02d", i), nil); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := create(t, f, "bob", "mine", nil); err != nil {
			t.Fatalf("bob's first token = %v, want it allowed", err)
		}
	})

	t.Run("only a read-only all-environments tpu_ token is minted", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		info, secret, err := f.svc.CreateToken(f.ctx, testAdmin, "alice", access.CreateTokenInput{Name: "ci"})
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode != "read" || info.EnvScope != "all" || !strings.HasPrefix(secret, "tpu_") {
			t.Fatalf("info = %+v, secret prefix %q", info, secret[:4])
		}
		if n := f.count(t, `SELECT COUNT(*) FROM api_token_envs`); n != 0 {
			t.Fatalf("api_token_envs rows = %d, want 0", n)
		}
	})

	t.Run("a disabled, deleted or unknown owner is not found", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "off")
		f.addUser(t, "gone")
		f.exec(t, `UPDATE users SET disabled = 1 WHERE id = 'off'`)
		f.exec(t, `UPDATE users SET deleted_at = 1 WHERE id = 'gone'`)
		for _, id := range []string{"off", "gone", "nobody"} {
			if _, err := create(t, f, id, "ci", nil); !errors.Is(err, access.ErrNotFound) {
				t.Fatalf("owner %q: err = %v, want ErrNotFound", id, err)
			}
		}
		if n := f.count(t, `SELECT COUNT(*) FROM api_tokens`); n != 0 {
			t.Fatalf("rows = %d, want 0", n)
		}
	})
}

// A token's mode and environment scope, and the environments a listed token names
// (Phase 41 plan 41-06, TOK-01, TSCP-04, D-01, D-05, D-08).
func TestCreateTokenScope(t *testing.T) {
	t.Run("listed write round-trips through the bearer", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		f.addEnv(t, "env-a", "Alpha")
		f.assign(t, "alice", "operator", "env-a")

		info, secret, err := f.svc.CreateToken(f.ctx, testAdmin, "alice", access.CreateTokenInput{
			Name: "deployer", Mode: "write", EnvScope: "listed", EnvIDs: []string{"env-a"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode != "write" || info.EnvScope != "listed" {
			t.Fatalf("info = %+v, want a write token with a listed scope", info)
		}
		req := httptest.NewRequest("GET", "/api/fleet/summary", nil)
		p, err := auth.NewBearer(f.st, auth.BearerOptions{Now: f.clk.now, Enabled: func() bool { return true }}).Authenticate(req, secret)
		if err != nil {
			t.Fatalf("the minted secret was refused: %v", err)
		}
		if p.ID != "alice" || p.Token == nil || p.Token.ID != info.ID {
			t.Fatalf("principal = %+v, want alice acting through token %s", p, info.ID)
		}
		if p.Token.Mode != rbac.TokenModeWrite || p.Token.EnvScope != rbac.TokenEnvsListed || !slices.Equal(p.Token.Envs, []string{"env-a"}) {
			t.Fatalf("scope = %+v, want write, listed, [env-a]", *p.Token)
		}
	})

	// state counts what a refused create must leave untouched.
	state := func(t *testing.T, f *ownedFixture) (tokens, envs, audits int) {
		t.Helper()
		return f.count(t, `SELECT COUNT(*) FROM api_tokens`), f.count(t, `SELECT COUNT(*) FROM api_token_envs`),
			f.count(t, `SELECT COUNT(*) FROM audit_log WHERE action = 'token.created'`)
	}
	refused := func(t *testing.T, f *ownedFixture, in access.CreateTokenInput, want error) {
		t.Helper()
		bt, be, ba := state(t, f)
		if _, secret, err := f.svc.CreateToken(f.ctx, testAdmin, "alice", in); !errors.Is(err, want) || secret != "" {
			t.Fatalf("input %+v: err = %v, secret %q; want %v and no secret", in, err, secret, want)
		}
		if at, ae, aa := state(t, f); at != bt || ae != be || aa != ba {
			t.Fatalf("a refused create wrote rows: tokens %d->%d, envs %d->%d, audit %d->%d", bt, at, be, ae, ba, aa)
		}
	}
	setup := func(t *testing.T) *ownedFixture {
		t.Helper()
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		f.addEnv(t, "env-a", "Alpha")
		f.addEnv(t, "env-b", "Bravo")
		f.addEnv(t, "env-c", "Charlie")
		f.assign(t, "alice", "operator", "env-a")
		f.assign(t, "alice", "viewer", "env-b")
		return f
	}

	t.Run("an empty mode and scope store read and all", func(t *testing.T) {
		f := setup(t)
		info, _, err := f.svc.CreateToken(f.ctx, testAdmin, "alice", access.CreateTokenInput{Name: "plain"})
		if err != nil || info.Mode != "read" || info.EnvScope != "all" || info.Envs != nil {
			t.Fatalf("info = %+v, %v; want read, all and no environments", info, err)
		}
		if n := f.count(t, `SELECT COUNT(*) FROM api_tokens WHERE id = ? AND mode = 'read' AND env_scope = 'all'`, info.ID); n != 1 {
			t.Fatal("the stored mode and scope are not read and all")
		}
	})

	t.Run("a write mode is stored and audited", func(t *testing.T) {
		f := setup(t)
		info, _, err := f.svc.CreateToken(f.ctx, testAdmin, "alice", access.CreateTokenInput{Name: "w", Mode: "write"})
		if err != nil || info.Mode != "write" || info.EnvScope != "all" {
			t.Fatalf("info = %+v, %v; want a write, all-environments token", info, err)
		}
		if n := f.count(t, `SELECT COUNT(*) FROM api_tokens WHERE id = ? AND mode = 'write' AND env_scope = 'all'`, info.ID); n != 1 {
			t.Fatal("the stored mode is not write")
		}
		d := f.detailsMap(t, "token.created")
		if d["mode"] != "write" || d["env_scope"] != "all" || d["env_count"] != "0" {
			t.Fatalf("details = %v", d)
		}
	})

	t.Run("a mode other than read or write is refused and writes nothing", func(t *testing.T) {
		f := setup(t)
		for _, m := range []string{"admin", "WRITE", "Read", " write", "rw"} {
			refused(t, f, access.CreateTokenInput{Name: "x", Mode: m}, access.ErrTokenMode)
		}
	})

	t.Run("a scope other than all or listed is refused and writes nothing", func(t *testing.T) {
		f := setup(t)
		for _, sc := range []string{"some", "LISTED", "none", " all"} {
			refused(t, f, access.CreateTokenInput{Name: "x", EnvScope: sc}, access.ErrTokenEnvScope)
		}
	})

	t.Run("a listed token needs environments and an all token takes none", func(t *testing.T) {
		f := setup(t)
		refused(t, f, access.CreateTokenInput{Name: "x", EnvScope: "listed"}, access.ErrTokenEnvsRequired)
		refused(t, f, access.CreateTokenInput{Name: "x", EnvScope: "listed", EnvIDs: []string{}}, access.ErrTokenEnvsRequired)
		refused(t, f, access.CreateTokenInput{Name: "x", EnvScope: "all", EnvIDs: []string{"env-a"}}, access.ErrTokenEnvsUnexpected)
		refused(t, f, access.CreateTokenInput{Name: "x", EnvIDs: []string{"env-a"}}, access.ErrTokenEnvsUnexpected)
	})

	t.Run("repeated environment IDs are stored once", func(t *testing.T) {
		f := setup(t)
		info, _, err := f.svc.CreateToken(f.ctx, testAdmin, "alice", access.CreateTokenInput{
			Name: "dup", EnvScope: "listed", EnvIDs: []string{"env-a", "env-a", " env-a "},
		})
		if err != nil {
			t.Fatal(err)
		}
		if n := f.count(t, `SELECT COUNT(*) FROM api_token_envs WHERE token_id = ?`, info.ID); n != 1 {
			t.Fatalf("api_token_envs rows = %d, want 1", n)
		}
		if len(info.Envs) != 1 || info.Envs[0].ID != "env-a" || info.Envs[0].Name != "Alpha" {
			t.Fatalf("envs = %+v, want only Alpha", info.Envs)
		}
		if d := f.detailsMap(t, "token.created"); d["env_count"] != "1" || d["env_ids"] != "env-a" {
			t.Fatalf("details = %v, want env_count 1 and env_ids env-a", d)
		}
	})

	t.Run("an unknown and an unseen environment look alike and write nothing", func(t *testing.T) {
		f := setup(t)
		// env-c exists but alice has no role there; "env-nope" does not exist.
		refused(t, f, access.CreateTokenInput{Name: "x", EnvScope: "listed", EnvIDs: []string{"env-c"}}, access.ErrTokenEnvNotFound)
		refused(t, f, access.CreateTokenInput{Name: "x", EnvScope: "listed", EnvIDs: []string{"env-nope"}}, access.ErrTokenEnvNotFound)
		refused(t, f, access.CreateTokenInput{Name: "x", EnvScope: "listed", EnvIDs: []string{""}}, access.ErrTokenEnvNotFound)
		// One bad ID among good ones refuses the whole create, after the name and cap checks.
		refused(t, f, access.CreateTokenInput{Name: "x", EnvScope: "listed", EnvIDs: []string{"env-a", "env-b", "env-c"}}, access.ErrTokenEnvNotFound)
		_, _, e1 := f.svc.CreateToken(f.ctx, testAdmin, "alice", access.CreateTokenInput{Name: "x", EnvScope: "listed", EnvIDs: []string{"env-c"}})
		_, _, e2 := f.svc.CreateToken(f.ctx, testAdmin, "alice", access.CreateTokenInput{Name: "x", EnvScope: "listed", EnvIDs: []string{"env-nope"}})
		if e1 == nil || e2 == nil || e1.Error() != e2.Error() {
			t.Fatalf("the two refusals differ: %v vs %v", e1, e2)
		}
	})

	t.Run("a viewer role is enough to list an environment", func(t *testing.T) {
		f := setup(t)
		if _, _, err := f.svc.CreateToken(f.ctx, testAdmin, "alice", access.CreateTokenInput{Name: "v", EnvScope: "listed", EnvIDs: []string{"env-b"}}); err != nil {
			t.Fatalf("listing a viewer environment = %v, want it accepted", err)
		}
	})

	t.Run("an instance admin may list any existing environment but not an unknown one", func(t *testing.T) {
		f := setup(t)
		f.addAdmin(t, "root")
		if _, _, err := f.svc.CreateToken(f.ctx, testAdmin, "root", access.CreateTokenInput{Name: "all-envs", EnvScope: "listed", EnvIDs: []string{"env-c", "env-a"}}); err != nil {
			t.Fatalf("admin listing existing environments = %v", err)
		}
		_, _, err := f.svc.CreateToken(f.ctx, testAdmin, "root", access.CreateTokenInput{Name: "ghost", EnvScope: "listed", EnvIDs: []string{"env-nope"}})
		if !errors.Is(err, access.ErrTokenEnvNotFound) {
			t.Fatalf("admin listing an unknown environment = %v, want ErrTokenEnvNotFound", err)
		}
		if n := f.count(t, `SELECT COUNT(*) FROM api_tokens`); n != 1 {
			t.Fatalf("api_tokens rows = %d, want 1", n)
		}
	})

	t.Run("an environment the owner lost the role on is refused at the next create", func(t *testing.T) {
		f := setup(t)
		f.unassign(t, "alice")
		refused(t, f, access.CreateTokenInput{Name: "x", EnvScope: "listed", EnvIDs: []string{"env-a"}}, access.ErrTokenEnvNotFound)
	})

	t.Run("token.created carries the sorted environment IDs and their count", func(t *testing.T) {
		f := setup(t)
		info, _, err := f.svc.CreateToken(f.ctx, testAdmin, "alice", access.CreateTokenInput{
			Name: "two", Mode: "write", EnvScope: "listed", EnvIDs: []string{"env-b", "env-a"},
		})
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]string{
			"credential_id": info.ID, "owner_id": "alice", "name": "two", "mode": "write",
			"env_scope": "listed", "env_count": "2", "env_ids": "env-a,env-b", "expires_at": "never",
		}
		d := f.detailsMap(t, "token.created")
		if len(d) != len(want) {
			t.Fatalf("details = %v, want exactly %v", d, want)
		}
		for k, v := range want {
			if d[k] != v {
				t.Fatalf("details[%s] = %q, want %q", k, d[k], v)
			}
		}
		if n := f.count(t, `SELECT COUNT(*) FROM api_token_envs WHERE token_id = ?`, info.ID); n != 2 {
			t.Fatalf("api_token_envs rows = %d, want 2", n)
		}
	})

	t.Run("an all token carries env_count 0 and no env_ids", func(t *testing.T) {
		f := setup(t)
		if _, _, err := f.svc.CreateToken(f.ctx, testAdmin, "alice", access.CreateTokenInput{Name: "plain"}); err != nil {
			t.Fatal(err)
		}
		d := f.detailsMap(t, "token.created")
		if _, has := d["env_ids"]; has || d["env_count"] != "0" {
			t.Fatalf("details = %v, want env_count 0 and no env_ids key", d)
		}
	})
}

func TestCreateTokenConcurrency(t *testing.T) {
	plain := func(name string) access.CreateTokenInput { return access.CreateTokenInput{Name: name} }
	run := func(t *testing.T, f *ownedFixture, names []string, in func(string) access.CreateTokenInput) (ok int, errs []error) {
		t.Helper()
		var mu sync.Mutex
		var wg sync.WaitGroup
		for _, name := range names {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _, err := f.svc.CreateToken(f.ctx, testAdmin, "alice", in(name))
				mu.Lock()
				defer mu.Unlock()
				if err == nil {
					ok++
				} else {
					errs = append(errs, err)
				}
			}()
		}
		wg.Wait()
		return ok, errs
	}

	t.Run("eight creates of one name leave one live token", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		ok, errs := run(t, f, slices.Repeat([]string{"same"}, 8), plain)
		if ok != 1 || len(errs) != 7 {
			t.Fatalf("ok = %d, errs = %v; want 1 success and 7 refusals", ok, errs)
		}
		for _, err := range errs {
			if !errors.Is(err, access.ErrTokenNameTaken) {
				t.Fatalf("err = %v, want ErrTokenNameTaken", err)
			}
		}
		if n := f.count(t, `SELECT COUNT(*) FROM api_tokens WHERE name = 'same' AND revoked_at IS NULL`); n != 1 {
			t.Fatalf("live tokens named same = %d, want 1", n)
		}
	})

	t.Run("sixty creates of distinct names leave exactly fifty", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		names := make([]string, 60)
		for i := range names {
			names[i] = fmt.Sprintf("t%02d", i)
		}
		ok, errs := run(t, f, names, plain)
		if ok != 50 || len(errs) != 10 {
			t.Fatalf("ok = %d, errs = %d; want 50 and 10", ok, len(errs))
		}
		for _, err := range errs {
			if !errors.Is(err, access.ErrTokenLimit) {
				t.Fatalf("err = %v, want ErrTokenLimit", err)
			}
		}
		if n := f.count(t, `SELECT COUNT(*) FROM api_tokens WHERE revoked_at IS NULL`); n != 50 {
			t.Fatalf("live tokens = %d, want 50", n)
		}
	})

	listed := func(name string) access.CreateTokenInput {
		return access.CreateTokenInput{Name: name, Mode: "write", EnvScope: "listed", EnvIDs: []string{"env-a", "env-b"}}
	}

	t.Run("sixty listed write creates leave exactly fifty tokens and their environment rows", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		f.addEnv(t, "env-a", "Alpha")
		f.addEnv(t, "env-b", "Bravo")
		f.assign(t, "alice", "operator", "env-a")
		f.assign(t, "alice", "operator", "env-b")
		names := make([]string, 60)
		for i := range names {
			names[i] = fmt.Sprintf("t%02d", i)
		}
		ok, errs := run(t, f, names, listed)
		if ok != 50 || len(errs) != 10 {
			t.Fatalf("ok = %d, errs = %d; want 50 and 10", ok, len(errs))
		}
		for _, err := range errs {
			if !errors.Is(err, access.ErrTokenLimit) {
				t.Fatalf("err = %v, want ErrTokenLimit", err)
			}
		}
		if n := f.count(t, `SELECT COUNT(*) FROM api_tokens WHERE revoked_at IS NULL`); n != 50 {
			t.Fatalf("live tokens = %d, want 50", n)
		}
		if n := f.count(t, `SELECT COUNT(*) FROM api_token_envs`); n != 100 {
			t.Fatalf("api_token_envs rows = %d, want 100 (50 tokens x 2)", n)
		}
	})

	t.Run("two listed creates of one name store one token and its rows", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		f.addEnv(t, "env-a", "Alpha")
		f.addEnv(t, "env-b", "Bravo")
		f.assign(t, "alice", "operator", "env-a")
		f.assign(t, "alice", "operator", "env-b")
		ok, errs := run(t, f, []string{"same", "same"}, listed)
		if ok != 1 || len(errs) != 1 || !errors.Is(errs[0], access.ErrTokenNameTaken) {
			t.Fatalf("ok = %d, errs = %v; want 1 success and ErrTokenNameTaken", ok, errs)
		}
		if n := f.count(t, `SELECT COUNT(*) FROM api_tokens`); n != 1 {
			t.Fatalf("api_tokens rows = %d, want 1", n)
		}
		if n := f.count(t, `SELECT COUNT(*) FROM api_token_envs`); n != 2 {
			t.Fatalf("api_token_envs rows = %d, want 2", n)
		}
	})
}

func TestListTokens(t *testing.T) {
	mk := func(t *testing.T, f *ownedFixture, owner, name string, exp *time.Time) access.TokenInfo {
		t.Helper()
		info, _, err := f.svc.CreateToken(f.ctx, testAdmin, owner, access.CreateTokenInput{Name: name, ExpiresAt: exp})
		if err != nil {
			t.Fatal(err)
		}
		return info
	}

	t.Run("an owner with none gets an empty, non-nil slice", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		got, err := f.svc.ListTokens(f.ctx, "alice")
		if err != nil || got == nil || len(got) != 0 {
			t.Fatalf("got = %#v, %v; want an empty non-nil slice", got, err)
		}
	})

	t.Run("newest first, then ID descending at the same instant", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		oldest := mk(t, f, "alice", "oldest", nil)
		f.clk.t = testNow.Add(time.Minute)
		a := mk(t, f, "alice", "a", nil)
		b := mk(t, f, "alice", "b", nil)
		got, err := f.svc.ListTokens(f.ctx, "alice")
		if err != nil || len(got) != 3 {
			t.Fatalf("got = %+v, %v", got, err)
		}
		hi, lo := a, b
		if b.ID > a.ID {
			hi, lo = b, a
		}
		if got[0].ID != hi.ID || got[1].ID != lo.ID || got[2].ID != oldest.ID {
			t.Fatalf("order = %s %s %s, want %s %s %s", got[0].Name, got[1].Name, got[2].Name, hi.Name, lo.Name, oldest.Name)
		}
		if !got[0].CreatedAt.Equal(testNow.Add(time.Minute)) || got[0].Hint == "" || got[0].Mode != "read" || got[0].EnvScope != "all" {
			t.Fatalf("first = %+v", got[0])
		}
	})

	t.Run("an expired token stays listed and one at its expiry instant is expired", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		exp := testNow.Add(time.Hour)
		mk(t, f, "alice", "ends", &exp)
		mk(t, f, "alice", "forever", nil)
		check := func(want bool) {
			t.Helper()
			got, err := f.svc.ListTokens(f.ctx, "alice")
			if err != nil || len(got) != 2 {
				t.Fatalf("got = %+v, %v", got, err)
			}
			for _, g := range got {
				switch g.Name {
				case "ends":
					if g.Expired != want || g.ExpiresAt == nil || !g.ExpiresAt.Equal(exp) {
						t.Fatalf("ends = %+v, want Expired %v with its expiry", g, want)
					}
				case "forever":
					if g.Expired || g.ExpiresAt != nil {
						t.Fatalf("forever = %+v, want never expired", g)
					}
				}
			}
		}
		f.clk.t = exp.Add(-time.Nanosecond)
		check(false)
		f.clk.t = exp
		check(true)
		f.clk.t = exp.Add(24 * time.Hour)
		check(true)
	})

	t.Run("revoked tokens and other owners' tokens are absent", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		f.addUser(t, "bob")
		gone := mk(t, f, "alice", "gone", nil)
		mk(t, f, "alice", "kept", nil)
		mk(t, f, "bob", "bobs", nil)
		// The owner revokes it, as DELETE /api/me/tokens/{id} does: a token somebody else revoked stays listed (D-10).
		alice := audit.Actor{Type: audit.ActorUser, ID: "alice", Name: "alice"}
		if err := f.svc.RevokeToken(f.ctx, alice, "alice", gone.ID); err != nil {
			t.Fatal(err)
		}
		got, err := f.svc.ListTokens(f.ctx, "alice")
		if err != nil || len(got) != 1 || got[0].Name != "kept" {
			t.Fatalf("got = %+v, %v; want only kept", got, err)
		}
		bobs, err := f.svc.ListTokens(f.ctx, "bob")
		if err != nil || len(bobs) != 1 || bobs[0].Name != "bobs" {
			t.Fatalf("bob = %+v, %v", bobs, err)
		}
	})

	adminActor := audit.Actor{Type: audit.ActorUser, ID: "boss", Name: "boss"}
	ids := func(list []access.TokenInfo) []string {
		out := make([]string, len(list))
		for i, l := range list {
			out[i] = l.ID
		}
		return out
	}
	sameIDs := func(t *testing.T, got []access.TokenInfo, want ...string) {
		t.Helper()
		if g := ids(got); !slices.Equal(g, want) {
			t.Fatalf("ids = %v, want %v", g, want)
		}
	}

	t.Run("tokens an admin revoked follow the live ones, latest revocation first, with who and when", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		f.addAdmin(t, "boss")
		old := mk(t, f, "alice", "old", nil)
		f.clk.t = testNow.Add(time.Minute)
		first := mk(t, f, "alice", "first", nil)
		f.clk.t = testNow.Add(2 * time.Minute)
		live1 := mk(t, f, "alice", "live1", nil)
		f.clk.t = testNow.Add(3 * time.Minute)
		live2 := mk(t, f, "alice", "live2", nil)
		f.clk.t = testNow.Add(10 * time.Minute)
		if err := f.svc.AdminRevokeToken(f.ctx, adminActor, first.ID); err != nil {
			t.Fatal(err)
		}
		f.clk.t = testNow.Add(20 * time.Minute)
		if err := f.svc.AdminRevokeToken(f.ctx, adminActor, old.ID); err != nil {
			t.Fatal(err)
		}
		f.clk.t = testNow.Add(30 * time.Minute)
		got, err := f.svc.ListTokens(f.ctx, "alice")
		if err != nil {
			t.Fatal(err)
		}
		// Live newest first, then the latest revocation first: old (20 min) before first (10 min).
		sameIDs(t, got, live2.ID, live1.ID, old.ID, first.ID)
		for _, g := range got[:2] {
			if g.RevokedAt != nil || g.RevokedByName != "" {
				t.Fatalf("a live token %s carries a revocation: %+v", g.Name, g)
			}
		}
		if g := got[2]; g.RevokedAt == nil || !g.RevokedAt.Equal(testNow.Add(20*time.Minute)) || g.RevokedByName != "boss" {
			t.Fatalf("old = %+v, want revoked at +20m by boss", g)
		}
		if g := got[3]; g.RevokedAt == nil || !g.RevokedAt.Equal(testNow.Add(10*time.Minute)) || g.RevokedByName != "boss" {
			t.Fatalf("first = %+v, want revoked at +10m by boss", g)
		}
		again, err := f.svc.ListTokens(f.ctx, "alice")
		if err != nil || !slices.Equal(ids(again), ids(got)) {
			t.Fatalf("the second read = %v, %v; want the same order", ids(again), err)
		}
	})

	t.Run("tokens revoked at one instant come back by ID descending, on every read", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		f.addAdmin(t, "boss")
		a := mk(t, f, "alice", "a", nil)
		b := mk(t, f, "alice", "b", nil)
		f.clk.t = testNow.Add(time.Hour)
		for _, id := range []string{a.ID, b.ID} {
			if err := f.svc.AdminRevokeToken(f.ctx, adminActor, id); err != nil {
				t.Fatal(err)
			}
		}
		want := []string{a.ID, b.ID}
		slices.Sort(want)
		slices.Reverse(want)
		for range 3 {
			got, err := f.svc.ListTokens(f.ctx, "alice")
			if err != nil {
				t.Fatal(err)
			}
			sameIDs(t, got, want...)
		}
	})

	t.Run("a token its owner revoked is absent, and so is a revoked row with no revoker", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		f.addAdmin(t, "boss")
		own := mk(t, f, "alice", "own", nil)
		orphan := mk(t, f, "alice", "orphan", nil)
		kept := mk(t, f, "alice", "kept", nil)
		alice := audit.Actor{Type: audit.ActorUser, ID: "alice", Name: "alice"}
		if err := f.svc.RevokeToken(f.ctx, alice, "alice", own.ID); err != nil {
			t.Fatal(err)
		}
		f.exec(t, `UPDATE api_tokens SET revoked_at = ?, revoked_by = NULL WHERE id = ?`, testNow.UnixNano(), orphan.ID)
		got, err := f.svc.ListTokens(f.ctx, "alice")
		if err != nil {
			t.Fatal(err)
		}
		sameIDs(t, got, kept.ID)
	})

	t.Run("an admin's own token revoked through the admin route leaves their list (AM-02)", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addAdmin(t, "boss")
		mine := mk(t, f, "boss", "mine", nil)
		kept := mk(t, f, "boss", "kept", nil)
		if err := f.svc.AdminRevokeToken(f.ctx, adminActor, mine.ID); err != nil {
			t.Fatal(err)
		}
		got, err := f.svc.ListTokens(f.ctx, "boss")
		if err != nil {
			t.Fatal(err)
		}
		sameIDs(t, got, kept.ID)
	})

	t.Run("a service account's list never shows a revoked token", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addServiceAccount(t, "deploy-bot")
		f.addAdmin(t, "boss")
		asService := access.ForServiceAccount()
		mkSA := func(name string) access.TokenInfo {
			t.Helper()
			info, _, err := f.svc.CreateToken(f.ctx, adminActor, "deploy-bot", access.CreateTokenInput{Name: name}, asService)
			if err != nil {
				t.Fatal(err)
			}
			return info
		}
		a := mkSA("a")
		f.clk.t = testNow.Add(time.Minute)
		b := mkSA("b")
		f.clk.t = testNow.Add(2 * time.Minute)
		live1 := mkSA("live1")
		f.clk.t = testNow.Add(3 * time.Minute)
		live2 := mkSA("live2")
		if err := f.svc.RevokeToken(f.ctx, adminActor, "deploy-bot", a.ID, asService); err != nil {
			t.Fatal(err)
		}
		if err := f.svc.AdminRevokeToken(f.ctx, adminActor, b.ID); err != nil {
			t.Fatal(err)
		}
		got, err := f.svc.ListTokens(f.ctx, "deploy-bot", asService)
		if err != nil {
			t.Fatal(err)
		}
		sameIDs(t, got, live2.ID, live1.ID)
		for _, g := range got {
			if g.RevokedAt != nil || g.RevokedByName != "" {
				t.Fatalf("%s carries a revocation: %+v", g.Name, g)
			}
		}
	})

	t.Run("a listed token an admin revoked still names its environments", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		f.addAdmin(t, "boss")
		f.addEnv(t, "env-a", "Alpha")
		f.assign(t, "alice", "operator", "env-a")
		info, _, err := f.svc.CreateToken(f.ctx, testAdmin, "alice", access.CreateTokenInput{Name: "scoped", EnvScope: "listed", EnvIDs: []string{"env-a"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.svc.AdminRevokeToken(f.ctx, adminActor, info.ID); err != nil {
			t.Fatal(err)
		}
		got, err := f.svc.ListTokens(f.ctx, "alice")
		if err != nil || len(got) != 1 {
			t.Fatalf("got = %+v, %v", got, err)
		}
		if len(got[0].Envs) != 1 || got[0].Envs[0].ID != "env-a" || got[0].Envs[0].Name != "Alpha" {
			t.Fatalf("envs = %+v, want Alpha", got[0].Envs)
		}
	})

	t.Run("a token revoked by an admin is never expired and has no overlap", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		f.addAdmin(t, "boss")
		exp := testNow.Add(time.Hour)
		ends := mk(t, f, "alice", "ends", &exp)
		rotating := mk(t, f, "alice", "rotating", nil)
		if _, _, err := f.svc.RotateToken(f.ctx, testAdmin, "alice", rotating.ID, access.RotateTokenInput{KeepExpiry: true}); err != nil {
			t.Fatal(err)
		}
		live, err := f.svc.ListTokens(f.ctx, "alice")
		if err != nil {
			t.Fatal(err)
		}
		for _, g := range live {
			if g.Name == "rotating" && g.PreviousUntil == nil {
				t.Fatalf("rotating = %+v, want an overlap before the revoke", g)
			}
		}
		for _, id := range []string{ends.ID, rotating.ID} {
			if err := f.svc.AdminRevokeToken(f.ctx, adminActor, id); err != nil {
				t.Fatal(err)
			}
		}
		f.clk.t = exp.Add(time.Hour)
		got, err := f.svc.ListTokens(f.ctx, "alice")
		if err != nil || len(got) != 2 {
			t.Fatalf("got = %+v, %v", got, err)
		}
		for _, g := range got {
			if g.RevokedAt == nil || g.Expired || g.PreviousUntil != nil {
				t.Fatalf("%s = %+v, want revoked, not expired and with no overlap", g.Name, g)
			}
		}
	})

	t.Run("revoked rows hold no slot and no name", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		f.addAdmin(t, "boss")
		ci := mk(t, f, "alice", "ci", nil)
		var revoked []string
		revoked = append(revoked, ci.ID)
		for i := range 2 {
			revoked = append(revoked, mk(t, f, "alice", fmt.Sprintf("r%d", i), nil).ID)
		}
		for _, id := range revoked {
			if err := f.svc.AdminRevokeToken(f.ctx, adminActor, id); err != nil {
				t.Fatal(err)
			}
		}
		for i := range access.MaxLiveTokens {
			mk(t, f, "alice", fmt.Sprintf("t%02d", i), nil)
		}
		_, _, err := f.svc.CreateToken(f.ctx, testAdmin, "alice", access.CreateTokenInput{Name: "one-too-many"})
		var lim *access.TokenLimitError
		if !errors.Is(err, access.ErrTokenLimit) || !errors.As(err, &lim) || lim.Live != access.MaxLiveTokens {
			t.Fatalf("51st = %v, want a TokenLimitError with Live 50", err)
		}
		f.exec(t, `DELETE FROM api_tokens WHERE name = 't00'`)
		if _, _, err := f.svc.CreateToken(f.ctx, testAdmin, "alice", access.CreateTokenInput{Name: "ci"}); err != nil {
			t.Fatalf("a new token named like the revoked ci: %v, want it accepted", err)
		}
	})

	t.Run("a revoker who was deleted still gives a name, and an unknown one gives none", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		f.addAdmin(t, "boss")
		deleted := mk(t, f, "alice", "deleted", nil)
		unknown := mk(t, f, "alice", "unknown", nil)
		if err := f.svc.AdminRevokeToken(f.ctx, adminActor, deleted.ID); err != nil {
			t.Fatal(err)
		}
		f.exec(t, `UPDATE users SET deleted_at = ? WHERE id = 'boss'`, testNow.UnixNano())
		f.exec(t, `UPDATE api_tokens SET revoked_at = ?, revoked_by = 'nobody' WHERE id = ?`, testNow.UnixNano(), unknown.ID)
		got, err := f.svc.ListTokens(f.ctx, "alice")
		if err != nil || len(got) != 2 {
			t.Fatalf("got = %+v, %v", got, err)
		}
		byName := map[string]string{}
		for _, g := range got {
			if g.RevokedAt == nil {
				t.Fatalf("%s has no RevokedAt", g.Name)
			}
			byName[g.Name] = g.RevokedByName
		}
		if byName["deleted"] != "boss" || byName["unknown"] != "" {
			t.Fatalf("names = %v, want boss for the deleted revoker and none for the unknown one", byName)
		}
	})

	t.Run("a listed token's environments come with names, ordered by name, and a live reachable flag", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		f.addEnv(t, "env-1", "Zulu")
		f.addEnv(t, "env-2", "Alpha")
		f.addEnv(t, "env-3", "Mike")
		for _, e := range []string{"env-1", "env-2", "env-3"} {
			f.assign(t, "alice", "operator", e)
		}
		listed, _, err := f.svc.CreateToken(f.ctx, testAdmin, "alice", access.CreateTokenInput{Name: "l", Mode: "write", EnvScope: "listed", EnvIDs: []string{"env-1", "env-2", "env-3"}})
		if err != nil {
			t.Fatal(err)
		}
		mk(t, f, "alice", "everything", nil)

		find := func(t *testing.T, name string) access.TokenInfo {
			t.Helper()
			got, err := f.svc.ListTokens(f.ctx, "alice")
			if err != nil {
				t.Fatal(err)
			}
			for _, g := range got {
				if g.Name == name {
					return g
				}
			}
			t.Fatalf("token %q not listed in %+v", name, got)
			return access.TokenInfo{}
		}
		want := func(t *testing.T, got []access.TokenEnv, w ...access.TokenEnv) {
			t.Helper()
			if got == nil || !slices.Equal(got, w) {
				t.Fatalf("envs = %+v, want %+v", got, w)
			}
		}

		l := find(t, "l")
		if l.ID != listed.ID || l.Mode != "write" || l.EnvScope != "listed" {
			t.Fatalf("listed = %+v", l)
		}
		want(t, l.Envs,
			access.TokenEnv{ID: "env-2", Name: "Alpha", Reachable: true},
			access.TokenEnv{ID: "env-3", Name: "Mike", Reachable: true},
			access.TokenEnv{ID: "env-1", Name: "Zulu", Reachable: true})
		if e := find(t, "everything"); e.Envs != nil {
			t.Fatalf("an all token's envs = %+v, want nil", e.Envs)
		}

		// D-08: the owner loses env-3; it stays listed, marked not reachable.
		f.exec(t, `DELETE FROM role_assignments WHERE principal_id = 'alice' AND env_id = 'env-3'`)
		want(t, find(t, "l").Envs,
			access.TokenEnv{ID: "env-2", Name: "Alpha", Reachable: true},
			access.TokenEnv{ID: "env-3", Name: "Mike", Reachable: false},
			access.TokenEnv{ID: "env-1", Name: "Zulu", Reachable: true})

		// The environment itself is deleted: it leaves the list through the foreign key.
		f.exec(t, `DELETE FROM environments WHERE id = 'env-3'`)
		want(t, find(t, "l").Envs,
			access.TokenEnv{ID: "env-2", Name: "Alpha", Reachable: true},
			access.TokenEnv{ID: "env-1", Name: "Zulu", Reachable: true})
	})

	t.Run("a listed token whose environments were all deleted lists an empty, non-nil slice", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		f.addEnv(t, "env-1", "Alpha")
		f.assign(t, "alice", "operator", "env-1")
		if _, _, err := f.svc.CreateToken(f.ctx, testAdmin, "alice", access.CreateTokenInput{Name: "l", EnvScope: "listed", EnvIDs: []string{"env-1"}}); err != nil {
			t.Fatal(err)
		}
		f.exec(t, `DELETE FROM role_assignments WHERE env_id = 'env-1'`)
		f.exec(t, `DELETE FROM environments WHERE id = 'env-1'`)
		got, err := f.svc.ListTokens(f.ctx, "alice")
		if err != nil || len(got) != 1 || got[0].EnvScope != "listed" || got[0].Envs == nil || len(got[0].Envs) != 0 {
			t.Fatalf("got = %#v, %v; want one listed token with an empty, non-nil Envs", got, err)
		}
	})

	t.Run("each token lists only its own environments, and another owner's are absent", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		f.addUser(t, "bob")
		f.addEnv(t, "env-1", "Alpha")
		f.addEnv(t, "env-2", "Bravo")
		f.assign(t, "alice", "operator", "env-1")
		f.assign(t, "alice", "operator", "env-2")
		f.assign(t, "bob", "operator", "env-1")
		for _, c := range []struct{ owner, name, env string }{{"alice", "a1", "env-1"}, {"alice", "a2", "env-2"}, {"bob", "b1", "env-1"}} {
			if _, _, err := f.svc.CreateToken(f.ctx, testAdmin, c.owner, access.CreateTokenInput{Name: c.name, EnvScope: "listed", EnvIDs: []string{c.env}}); err != nil {
				t.Fatal(err)
			}
		}
		got, err := f.svc.ListTokens(f.ctx, "alice")
		if err != nil || len(got) != 2 {
			t.Fatalf("got = %+v, %v", got, err)
		}
		for _, g := range got {
			if len(g.Envs) != 1 || (g.Name == "a1") != (g.Envs[0].ID == "env-1") {
				t.Fatalf("token %s envs = %+v", g.Name, g.Envs)
			}
		}
	})

	t.Run("last use is reported", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		info := mk(t, f, "alice", "ci", nil)
		f.exec(t, `UPDATE api_tokens SET last_used_at = ?, last_used_ip = '203.0.113.9' WHERE id = ?`, testNow.Add(time.Minute).UnixNano(), info.ID)
		got, err := f.svc.ListTokens(f.ctx, "alice")
		if err != nil || len(got) != 1 || got[0].LastUsedAt == nil || !got[0].LastUsedAt.Equal(testNow.Add(time.Minute)) || got[0].LastUsedIP != "203.0.113.9" {
			t.Fatalf("got = %+v, %v", got, err)
		}
	})
}

func TestRevokeToken(t *testing.T) {
	t.Run("revoke sets the columns and writes one token.revoked", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		info, secret, err := f.svc.CreateToken(f.ctx, testAdmin, "alice", access.CreateTokenInput{Name: "ci"})
		if err != nil {
			t.Fatal(err)
		}
		f.clk.t = testNow.Add(time.Minute)
		if err := f.svc.RevokeToken(f.ctx, testAdmin, "alice", info.ID); err != nil {
			t.Fatal(err)
		}
		var at int64
		var by string
		if err := f.st.Read.QueryRow(`SELECT revoked_at, revoked_by FROM api_tokens WHERE id = ?`, info.ID).Scan(&at, &by); err != nil {
			t.Fatal(err)
		}
		if at != testNow.Add(time.Minute).UnixNano() || by != testAdmin.ID {
			t.Fatalf("revoked_at = %d, revoked_by = %q", at, by)
		}
		var d map[string]string
		if err := json.Unmarshal([]byte(f.auditDetails(t, "token.revoked")), &d); err != nil {
			t.Fatal(err)
		}
		if len(d) != 4 || d["credential_id"] != info.ID || d["owner_id"] != "alice" || d["name"] != "ci" || d["reason"] != "owner" {
			t.Fatalf("details = %v", d)
		}
		var tt, tid string
		if err := f.st.Read.QueryRow(`SELECT target_type, target_id FROM audit_log WHERE action = 'token.revoked'`).Scan(&tt, &tid); err != nil || tt != "api_token" || tid != info.ID {
			t.Fatalf("target = %q %q (%v), want api_token %s", tt, tid, err, info.ID)
		}
		// The revoked secret no longer authenticates.
		req := httptest.NewRequest("GET", "/api/fleet/summary", nil)
		if _, err := auth.NewBearer(f.st, auth.BearerOptions{Now: f.clk.now}).Authenticate(req, secret); err == nil {
			t.Fatal("a revoked token still authenticates")
		}
	})

	t.Run("a second revoke, an unknown id and another owner's id are not found and write nothing", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		f.addUser(t, "bob")
		info, _, err := f.svc.CreateToken(f.ctx, testAdmin, "alice", access.CreateTokenInput{Name: "ci"})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.svc.RevokeToken(f.ctx, testAdmin, "bob", info.ID); !errors.Is(err, access.ErrTokenNotFound) {
			t.Fatalf("another owner's token = %v, want ErrTokenNotFound", err)
		}
		if n := f.count(t, `SELECT COUNT(*) FROM api_tokens WHERE revoked_at IS NULL`); n != 1 {
			t.Fatal("another owner's revoke took effect")
		}
		if err := f.svc.RevokeToken(f.ctx, testAdmin, "alice", "no-such-id"); !errors.Is(err, access.ErrTokenNotFound) {
			t.Fatalf("unknown id = %v, want ErrTokenNotFound", err)
		}
		if err := f.svc.RevokeToken(f.ctx, testAdmin, "alice", info.ID); err != nil {
			t.Fatal(err)
		}
		if err := f.svc.RevokeToken(f.ctx, testAdmin, "alice", info.ID); !errors.Is(err, access.ErrTokenNotFound) {
			t.Fatalf("second revoke = %v, want ErrTokenNotFound", err)
		}
		if n := f.count(t, `SELECT COUNT(*) FROM audit_log WHERE action = 'token.revoked'`); n != 1 {
			t.Fatalf("token.revoked rows = %d, want exactly 1", n)
		}
	})
}

func TestDeleteUserRevokesTokens(t *testing.T) {
	mk := func(t *testing.T, f *ownedFixture, owner, name string) access.TokenInfo {
		t.Helper()
		info, _, err := f.svc.CreateToken(f.ctx, testAdmin, owner, access.CreateTokenInput{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		return info
	}

	t.Run("deleting a user revokes their live tokens with reason owner_deleted", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addAdmin(t, "root")
		f.addUser(t, "alice")
		f.addUser(t, "bob")
		a1 := mk(t, f, "alice", "one")
		a2 := mk(t, f, "alice", "two")
		a3 := mk(t, f, "alice", "three")
		mk(t, f, "bob", "bobs")
		if err := f.svc.RevokeToken(f.ctx, testAdmin, "alice", a3.ID); err != nil {
			t.Fatal(err)
		}

		if err := f.svc.DeleteUser(f.ctx, testAdmin, "alice"); err != nil {
			t.Fatal(err)
		}
		if n := f.count(t, `SELECT COUNT(*) FROM api_tokens WHERE owner_id = 'alice' AND revoked_at IS NULL`); n != 0 {
			t.Fatalf("alice has %d unrevoked tokens, want 0", n)
		}
		if n := f.count(t, `SELECT COUNT(*) FROM api_tokens WHERE owner_id = 'bob' AND revoked_at IS NULL`); n != 1 {
			t.Fatal("bob's token was touched")
		}
		if n := f.count(t, `SELECT COUNT(*) FROM audit_log WHERE action = 'token.revoked' AND details LIKE '%"reason":"owner_deleted"%'`); n != 2 {
			t.Fatalf("owner_deleted rows = %d, want 2", n)
		}
		if n := f.count(t, `SELECT COUNT(*) FROM audit_log WHERE action = 'token.revoked'`); n != 3 {
			t.Fatalf("token.revoked rows = %d, want 3 (one manual, two on delete)", n)
		}
		for _, id := range []string{a1.ID, a2.ID} {
			if n := f.count(t, `SELECT COUNT(*) FROM audit_log WHERE action = 'token.revoked' AND target_type = 'api_token' AND target_id = ? AND details LIKE '%"owner_id":"alice"%'`, id); n != 1 {
				t.Fatalf("token %s: %d token.revoked rows, want 1", id, n)
			}
		}
		if n := f.count(t, `SELECT COUNT(*) FROM api_tokens WHERE id = ? AND revoked_by = ?`, a1.ID, testAdmin.ID); n != 1 {
			t.Fatal("revoked_by is not the deleting actor")
		}
	})

	t.Run("a refused deletion revokes nothing", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addAdmin(t, "root")
		mk(t, f, "root", "one")
		mk(t, f, "root", "two")
		if err := f.svc.DeleteUser(f.ctx, testAdmin, "root"); !errors.Is(err, access.ErrLastInstanceAdmin) {
			t.Fatalf("delete the last admin = %v, want ErrLastInstanceAdmin", err)
		}
		if n := f.count(t, `SELECT COUNT(*) FROM api_tokens WHERE owner_id = 'root' AND revoked_at IS NULL`); n != 2 {
			t.Fatalf("unrevoked tokens = %d, want 2", n)
		}
		if n := f.count(t, `SELECT COUNT(*) FROM audit_log WHERE action = 'token.revoked'`); n != 0 {
			t.Fatalf("token.revoked rows = %d, want 0", n)
		}
	})

	t.Run("disabling a user leaves their tokens unrevoked", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addAdmin(t, "root")
		f.addUser(t, "alice")
		mk(t, f, "alice", "one")
		if err := f.svc.DisableUser(f.ctx, testAdmin, "alice"); err != nil {
			t.Fatal(err)
		}
		if n := f.count(t, `SELECT COUNT(*) FROM api_tokens WHERE owner_id = 'alice' AND revoked_at IS NULL`); n != 1 {
			t.Fatalf("unrevoked tokens = %d, want 1 (D-08)", n)
		}
	})
}

// ValidateCreateToken and ValidateRotateToken report what CreateToken and RotateToken would report for the
// input alone, and touch nothing (IN-04).
func TestValidateTokenInput(t *testing.T) {
	f := newOwnedFixture(t)
	past := testNow.Add(-time.Hour)
	far := testNow.AddDate(access.MaxTokenYears, 0, 1)
	ok := testNow.AddDate(access.MaxTokenYears, 0, 0)
	for name, tc := range map[string]struct {
		in   access.CreateTokenInput
		want error
	}{
		"a plain input":                   {access.CreateTokenInput{Name: "ci"}, nil},
		"the far edge":                    {access.CreateTokenInput{Name: "ci", ExpiresAt: &ok}, nil},
		"empty name":                      {access.CreateTokenInput{Name: "  "}, access.ErrTokenName},
		"bad mode":                        {access.CreateTokenInput{Name: "ci", Mode: "admin"}, access.ErrTokenMode},
		"bad scope":                       {access.CreateTokenInput{Name: "ci", EnvScope: "some"}, access.ErrTokenEnvScope},
		"listed, no envs":                 {access.CreateTokenInput{Name: "ci", EnvScope: "listed"}, access.ErrTokenEnvsRequired},
		"all, with envs":                  {access.CreateTokenInput{Name: "ci", EnvIDs: []string{"e"}}, access.ErrTokenEnvsUnexpected},
		"expiry in past":                  {access.CreateTokenInput{Name: "ci", ExpiresAt: &past}, access.ErrTokenExpiry},
		"expiry too far":                  {access.CreateTokenInput{Name: "ci", ExpiresAt: &far}, access.ErrTokenExpiry},
		"unknown env is not its business": {access.CreateTokenInput{Name: "ci", EnvScope: "listed", EnvIDs: []string{"no-such-env"}}, nil},
	} {
		if err := f.svc.ValidateCreateToken(tc.in); !errors.Is(err, tc.want) && (tc.want != nil || err != nil) {
			t.Errorf("%s: ValidateCreateToken = %v, want %v", name, err, tc.want)
		}
	}
	if n := f.count(t, `SELECT COUNT(*) FROM api_tokens`); n != 0 {
		t.Fatalf("api_tokens rows = %d, want 0: validating writes nothing", n)
	}
	if err := f.svc.ValidateRotateToken(access.RotateTokenInput{}); err != nil {
		t.Errorf("ValidateRotateToken(never) = %v, want nil", err)
	}
	for name, at := range map[string]*time.Time{"past": &past, "too far": &far} {
		if err := f.svc.ValidateRotateToken(access.RotateTokenInput{ExpiresAt: at}); !errors.Is(err, access.ErrTokenExpiry) {
			t.Errorf("ValidateRotateToken(%s) = %v, want ErrTokenExpiry", name, err)
		}
	}
}
