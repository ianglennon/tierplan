// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package access_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/access"
	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/httpx"
)

// Service-account tokens: the one token service serves both kinds of owner, told apart by ForServiceAccount
// (Phase 42, plan 42-11, SVC-03, SVC-04, D-14, D-19, D-20, D-22, AM-05).

// detailsOf is the decoded details of the only audit row with this action.
func (f *ownedFixture) detailsOf(t *testing.T, action string) map[string]string {
	t.Helper()
	var d map[string]string
	if err := json.Unmarshal([]byte(f.auditDetails(t, action)), &d); err != nil {
		t.Fatal(err)
	}
	return d
}

// tokenRows is the number of api_tokens rows, revoked or not.
func (f *ownedFixture) tokenRows(t *testing.T) int {
	t.Helper()
	return f.count(t, `SELECT COUNT(*) FROM api_tokens`)
}

func TestServiceAccountTokenCreate(t *testing.T) {
	f := newOwnedFixture(t)
	f.addServiceAccount(t, "deploy-bot")
	f.addUser(t, "alice")
	asService := access.ForServiceAccount()

	info, secret, err := f.svc.CreateToken(f.ctx, testAdmin, "deploy-bot", access.CreateTokenInput{Name: "ci"}, asService)
	if err != nil {
		t.Fatal(err)
	}
	if err := auth.CheckToken(secret); err != nil || !strings.HasPrefix(secret, auth.PrefixService) {
		t.Fatalf("secret is not a tps_ token: %v", err)
	}
	if info.Mode != "read" || info.EnvScope != "all" {
		t.Fatalf("info = %+v, want a read-only all-environments token", info)
	}
	var owner, createdBy string
	if err := f.st.Read.QueryRow(`SELECT owner_id, created_by FROM api_tokens WHERE id = ?`, info.ID).Scan(&owner, &createdBy); err != nil {
		t.Fatal(err)
	}
	if owner != "deploy-bot" || createdBy != testAdmin.ID {
		t.Fatalf("owner_id = %q, created_by = %q; want the account and the admin", owner, createdBy)
	}
	var actor string
	if err := f.st.Read.QueryRow(`SELECT actor_id FROM audit_log WHERE action = 'token.created'`).Scan(&actor); err != nil || actor != testAdmin.ID {
		t.Fatalf("token.created actor = %q, %v; want the admin", actor, err)
	}
	d := f.detailsOf(t, "token.created")
	if d["owner_kind"] != "service" || d["owner_id"] != "deploy-bot" || d["credential_id"] != info.ID {
		t.Fatalf("details = %v, want owner_kind=service for the account's token", d)
	}
	for k, v := range d {
		if v == secret {
			t.Fatalf("details[%s] is the secret", k)
		}
	}

	// The same call for a human keeps the Phase 40 shape: tpu_ and no owner_kind.
	hinfo, hsecret, err := f.svc.CreateToken(f.ctx, testAdmin, "alice", access.CreateTokenInput{Name: "mine"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(hsecret, auth.PrefixPersonal) {
		t.Fatalf("a human's secret = %.4s..., want tpu_", hsecret)
	}
	var raw string
	if err := f.st.Read.QueryRow(`SELECT details FROM audit_log WHERE action = 'token.created' AND target_id = ?`, hinfo.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(raw, "owner_kind") {
		t.Fatalf("a human's token.created carries owner_kind: %s", raw)
	}
}

func TestTokenServiceChecksTheOwnerKind(t *testing.T) {
	f := newOwnedFixture(t)
	f.addServiceAccount(t, "deploy-bot")
	f.addUser(t, "alice")
	asService := access.ForServiceAccount()

	mine, _, err := f.svc.CreateToken(f.ctx, testAdmin, "alice", access.CreateTokenInput{Name: "mine"})
	if err != nil {
		t.Fatal(err)
	}
	theirs, _, err := f.svc.CreateToken(f.ctx, testAdmin, "deploy-bot", access.CreateTokenInput{Name: "theirs"}, asService)
	if err != nil {
		t.Fatal(err)
	}
	rows, audits := f.tokenRows(t), f.count(t, `SELECT COUNT(*) FROM audit_log`)
	hashes := f.count(t, `SELECT COUNT(*) FROM api_tokens WHERE revoked_at IS NULL AND prev_hash IS NULL`)

	type call struct {
		name string
		do   func() error
	}
	calls := []call{
		// The service-account route with a human's ID.
		{"create, service route, human ID", func() error {
			_, _, err := f.svc.CreateToken(f.ctx, testAdmin, "alice", access.CreateTokenInput{Name: "x"}, asService)
			return err
		}},
		{"rotate, service route, human ID", func() error {
			_, _, err := f.svc.RotateToken(f.ctx, testAdmin, "alice", mine.ID, access.RotateTokenInput{}, asService)
			return err
		}},
		{"list, service route, human ID", func() error { _, err := f.svc.ListTokens(f.ctx, "alice", asService); return err }},
		{"revoke, service route, human ID", func() error { return f.svc.RevokeToken(f.ctx, testAdmin, "alice", mine.ID, asService) }},
		// The personal route with a service account's ID.
		{"create, personal route, service ID", func() error {
			_, _, err := f.svc.CreateToken(f.ctx, testAdmin, "deploy-bot", access.CreateTokenInput{Name: "x"})
			return err
		}},
		{"rotate, personal route, service ID", func() error {
			_, _, err := f.svc.RotateToken(f.ctx, testAdmin, "deploy-bot", theirs.ID, access.RotateTokenInput{})
			return err
		}},
		{"list, personal route, service ID", func() error { _, err := f.svc.ListTokens(f.ctx, "deploy-bot"); return err }},
		{"revoke, personal route, service ID", func() error { return f.svc.RevokeToken(f.ctx, testAdmin, "deploy-bot", theirs.ID) }},
	}
	for _, c := range calls {
		if err := c.do(); !errors.Is(err, access.ErrNotFound) {
			t.Fatalf("%s = %v, want ErrNotFound", c.name, err)
		}
		if n := f.tokenRows(t); n != rows {
			t.Fatalf("%s: api_tokens rows = %d, want %d", c.name, n, rows)
		}
		if n := f.count(t, `SELECT COUNT(*) FROM audit_log`); n != audits {
			t.Fatalf("%s: audit rows = %d, want %d", c.name, n, audits)
		}
	}
	if n := f.count(t, `SELECT COUNT(*) FROM api_tokens WHERE revoked_at IS NULL AND prev_hash IS NULL`); n != hashes {
		t.Fatalf("a refused call changed a token: %d unrotated live tokens, want %d", n, hashes)
	}
}

func TestServiceAccountTokenDisabled(t *testing.T) {
	f := newOwnedFixture(t)
	f.addServiceAccount(t, "deploy-bot")
	f.addUser(t, "alice")
	asService := access.ForServiceAccount()

	one, _, err := f.svc.CreateToken(f.ctx, testAdmin, "deploy-bot", access.CreateTokenInput{Name: "one"}, asService)
	if err != nil {
		t.Fatal(err)
	}
	two, _, err := f.svc.CreateToken(f.ctx, testAdmin, "deploy-bot", access.CreateTokenInput{Name: "two"}, asService)
	if err != nil {
		t.Fatal(err)
	}
	// Rotation of an enabled account's token: a tps_ secret, and the audit row names the kind.
	_, rot, err := f.svc.RotateToken(f.ctx, testAdmin, "deploy-bot", one.ID, access.RotateTokenInput{}, asService)
	if err != nil || !strings.HasPrefix(rot, auth.PrefixService) {
		t.Fatalf("rotate = %.4s..., %v; want a tps_ secret", rot, err)
	}
	if d := f.detailsOf(t, "token.rotated"); d["owner_kind"] != "service" {
		t.Fatalf("token.rotated details = %v, want owner_kind=service", d)
	}

	if err := f.svc.DisableUser(f.ctx, testAdmin, "deploy-bot", asService); err != nil {
		t.Fatal(err)
	}
	rows, audits := f.tokenRows(t), f.count(t, `SELECT COUNT(*) FROM audit_log`)
	if _, secret, err := f.svc.CreateToken(f.ctx, testAdmin, "deploy-bot", access.CreateTokenInput{Name: "three"}, asService); !errors.Is(err, access.ErrServiceAccountDisabled) || secret != "" {
		t.Fatalf("create on a disabled account = %q, %v; want ErrServiceAccountDisabled", secret, err)
	}
	if _, secret, err := f.svc.RotateToken(f.ctx, testAdmin, "deploy-bot", two.ID, access.RotateTokenInput{}, asService); !errors.Is(err, access.ErrServiceAccountDisabled) || secret != "" {
		t.Fatalf("rotate on a disabled account = %q, %v; want ErrServiceAccountDisabled", secret, err)
	}
	if f.tokenRows(t) != rows || f.count(t, `SELECT COUNT(*) FROM audit_log`) != audits {
		t.Fatal("a refused call on a disabled account wrote something")
	}

	// Listing and revoking still work, so an admin can clear a disabled account's tokens.
	got, err := f.svc.ListTokens(f.ctx, "deploy-bot", asService)
	if err != nil || len(got) != 2 {
		t.Fatalf("list on a disabled account = %d tokens, %v; want 2", len(got), err)
	}
	if err := f.svc.RevokeToken(f.ctx, testAdmin, "deploy-bot", two.ID, asService); err != nil {
		t.Fatalf("revoke on a disabled account = %v", err)
	}
	if d := f.detailsOf(t, "token.revoked"); d["owner_kind"] != "service" || d["reason"] != "owner" {
		t.Fatalf("token.revoked details = %v, want owner_kind=service", d)
	}

	// A disabled human keeps the Phase 40 answer.
	if err := f.svc.DisableUser(f.ctx, testAdmin, "alice"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.svc.CreateToken(f.ctx, testAdmin, "alice", access.CreateTokenInput{Name: "x"}); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("create for a disabled human = %v, want ErrNotFound", err)
	}
}

func TestServiceAccountTokenDeleteRevokesWithOwnerKind(t *testing.T) {
	f := newOwnedFixture(t)
	f.addServiceAccount(t, "deploy-bot")
	f.addAdmin(t, "root")
	asService := access.ForServiceAccount()
	for _, n := range []string{"a", "b"} {
		if _, _, err := f.svc.CreateToken(f.ctx, testAdmin, "deploy-bot", access.CreateTokenInput{Name: n}, asService); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.svc.DeleteUser(f.ctx, testAdmin, "deploy-bot", asService); err != nil {
		t.Fatal(err)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM api_tokens WHERE revoked_at IS NULL`); n != 0 {
		t.Fatalf("%d live tokens after the account was deleted", n)
	}
	rows, err := f.st.Read.Query(`SELECT details FROM audit_log WHERE action = 'token.revoked'`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	n := 0
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var d map[string]string
		if err := json.Unmarshal([]byte(raw), &d); err != nil {
			t.Fatal(err)
		}
		if d["reason"] != "owner_deleted" || d["owner_kind"] != "service" {
			t.Fatalf("token.revoked details = %v, want owner_deleted and owner_kind=service", d)
		}
		n++
	}
	if n != 2 {
		t.Fatalf("token.revoked rows = %d, want 2", n)
	}
}

func TestServiceAccountTokenEdges(t *testing.T) {
	asService := access.ForServiceAccount()
	setup := func(t *testing.T) *ownedFixture {
		f := newOwnedFixture(t)
		f.addServiceAccount(t, "deploy-bot")
		f.addEnv(t, "env-a", "Alpha")
		f.addEnv(t, "env-b", "Bravo")
		f.assign(t, "deploy-bot", "operator", "env-a")
		return f
	}

	t.Run("no tokens lists an empty, non-nil slice", func(t *testing.T) {
		f := setup(t)
		got, err := f.svc.ListTokens(f.ctx, "deploy-bot", asService)
		if err != nil || got == nil || len(got) != 0 {
			t.Fatalf("list = %#v, %v; want an empty non-nil slice", got, err)
		}
	})

	t.Run("a listed token needs an environment and the account must reach it", func(t *testing.T) {
		f := setup(t)
		in := access.CreateTokenInput{Name: "x", EnvScope: "listed"}
		if _, _, err := f.svc.CreateToken(f.ctx, testAdmin, "deploy-bot", in, asService); !errors.Is(err, access.ErrTokenEnvsRequired) {
			t.Fatalf("listed with none = %v, want ErrTokenEnvsRequired", err)
		}
		// env-b exists and the admin reaches it, but the account does not.
		in.EnvIDs = []string{"env-b"}
		if _, _, err := f.svc.CreateToken(f.ctx, testAdmin, "deploy-bot", in, asService); !errors.Is(err, access.ErrTokenEnvNotFound) {
			t.Fatalf("listed on an unreached environment = %v, want ErrTokenEnvNotFound", err)
		}
		in.EnvIDs = []string{"env-a"}
		info, _, err := f.svc.CreateToken(f.ctx, testAdmin, "deploy-bot", in, asService)
		if err != nil || len(info.Envs) != 1 || info.Envs[0].ID != "env-a" || !info.Envs[0].Reachable {
			t.Fatalf("listed on a reached environment = %+v, %v", info, err)
		}
		if n := f.tokenRows(t); n != 1 {
			t.Fatalf("api_tokens rows = %d, want only the accepted one", n)
		}
	})

	t.Run("a revoked token cannot be revoked again", func(t *testing.T) {
		f := setup(t)
		info, _, err := f.svc.CreateToken(f.ctx, testAdmin, "deploy-bot", access.CreateTokenInput{Name: "x"}, asService)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.svc.RevokeToken(f.ctx, testAdmin, "deploy-bot", info.ID, asService); err != nil {
			t.Fatal(err)
		}
		if err := f.svc.RevokeToken(f.ctx, testAdmin, "deploy-bot", info.ID, asService); !errors.Is(err, access.ErrTokenNotFound) {
			t.Fatalf("second revoke = %v, want ErrTokenNotFound", err)
		}
		if n := f.auditCount(t, "token.revoked"); n != 1 {
			t.Fatalf("token.revoked rows = %d, want 1", n)
		}
	})

	t.Run("rotating twice leaves the current secret and one previous, which ends strictly at prev_expires_at", func(t *testing.T) {
		f := setup(t)
		info, a, err := f.svc.CreateToken(f.ctx, testAdmin, "deploy-bot", access.CreateTokenInput{Name: "x"}, asService)
		if err != nil {
			t.Fatal(err)
		}
		var hashA []byte
		if err := f.st.Read.QueryRow(`SELECT hash FROM api_tokens WHERE id = ?`, info.ID).Scan(&hashA); err != nil {
			t.Fatal(err)
		}
		_, b, err := f.svc.RotateToken(f.ctx, testAdmin, "deploy-bot", info.ID, access.RotateTokenInput{}, asService)
		if err != nil {
			t.Fatal(err)
		}
		var hashB, prev []byte
		if err := f.st.Read.QueryRow(`SELECT hash, prev_hash FROM api_tokens WHERE id = ?`, info.ID).Scan(&hashB, &prev); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(prev, hashA) {
			t.Fatal("the first rotation did not keep the original secret as the previous one")
		}
		f.clk.t = testNow.Add(10 * time.Minute)
		_, c, err := f.svc.RotateToken(f.ctx, testAdmin, "deploy-bot", info.ID, access.RotateTokenInput{}, asService)
		if err != nil {
			t.Fatal(err)
		}
		var hashC []byte
		var until int64
		if err := f.st.Read.QueryRow(`SELECT hash, prev_hash, prev_expires_at FROM api_tokens WHERE id = ?`, info.ID).Scan(&hashC, &prev, &until); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(prev, hashB) || bytes.Equal(hashC, hashB) {
			t.Fatal("the second rotation did not leave the first rotation's secret as the only previous one")
		}
		var ref *httpx.AuthRefusal
		if err := f.bearerAt(a); !errors.As(err, &ref) || ref.Reason != auth.ReasonUnknownToken {
			t.Fatalf("the original secret = %v, want an unknown_token refusal", err)
		}
		if err := f.bearerAt(c); err != nil {
			t.Fatalf("the current secret: %v", err)
		}
		f.clk.t = time.Unix(0, until).Add(-time.Nanosecond)
		if err := f.bearerAt(b); err != nil {
			t.Fatalf("the previous secret one nanosecond before prev_expires_at: %v", err)
		}
		f.clk.t = time.Unix(0, until)
		if err := f.bearerAt(b); !errors.As(err, &ref) {
			t.Fatalf("the previous secret at prev_expires_at = %v, want a refusal", err)
		}
	})

	t.Run("the list order is the order of GET /api/me/tokens", func(t *testing.T) {
		f := setup(t)
		for i := range 3 {
			if _, _, err := f.svc.CreateToken(f.ctx, testAdmin, "deploy-bot", access.CreateTokenInput{Name: fmt.Sprintf("t%d", i)}, asService); err != nil {
				t.Fatal(err)
			}
		}
		got, err := f.svc.ListTokens(f.ctx, "deploy-bot", asService)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := f.st.Read.QueryContext(f.ctx, `SELECT id FROM api_tokens WHERE owner_id = 'deploy-bot' AND revoked_at IS NULL ORDER BY created_at DESC, id DESC`)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		i := 0
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			if i >= len(got) || got[i].ID != id {
				t.Fatalf("list position %d is not %s", i, id)
			}
			i++
		}
		if i != 3 {
			t.Fatalf("list = %d tokens, want 3", i)
		}
	})
}

func TestServiceAccountTokenCapUnderConcurrency(t *testing.T) {
	f := newOwnedFixture(t)
	f.addServiceAccount(t, "deploy-bot")
	asService := access.ForServiceAccount()

	const attempts = 60
	var wg sync.WaitGroup
	errs := make([]error, attempts)
	for i := range attempts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, errs[i] = f.svc.CreateToken(f.ctx, testAdmin, "deploy-bot", access.CreateTokenInput{Name: fmt.Sprintf("t%02d", i)}, asService)
		}()
	}
	wg.Wait()

	var ok, limited int
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, access.ErrTokenLimit):
			limited++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if ok != access.MaxLiveTokens || limited != attempts-access.MaxLiveTokens {
		t.Fatalf("%d created and %d limited, want %d and %d", ok, limited, access.MaxLiveTokens, attempts-access.MaxLiveTokens)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM api_tokens WHERE owner_id = 'deploy-bot' AND revoked_at IS NULL`); n != access.MaxLiveTokens {
		t.Fatalf("live tokens = %d, want %d", n, access.MaxLiveTokens)
	}
}
