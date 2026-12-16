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
}

func TestCreateTokenConcurrency(t *testing.T) {
	run := func(t *testing.T, f *ownedFixture, names []string) (ok int, errs []error) {
		t.Helper()
		var mu sync.Mutex
		var wg sync.WaitGroup
		for _, name := range names {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _, err := f.svc.CreateToken(f.ctx, testAdmin, "alice", access.CreateTokenInput{Name: name})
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
		ok, errs := run(t, f, slices.Repeat([]string{"same"}, 8))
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
		ok, errs := run(t, f, names)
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
		if err := f.svc.RevokeToken(f.ctx, testAdmin, "alice", gone.ID); err != nil {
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
