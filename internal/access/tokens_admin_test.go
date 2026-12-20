// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package access_test

import (
	"encoding/json"
	"errors"
	"maps"
	"testing"

	"github.com/ianglennon/tierplan/internal/access"
	"github.com/ianglennon/tierplan/internal/audit"
)

// The admin revoke by token ID: what it must survive when it is used in an incident (D-09, AM-02, TADM-01).

// adminRevokeDetails is the decoded details of the only token.revoked row.
func (f *ownedFixture) adminRevokeDetails(t *testing.T) map[string]string {
	t.Helper()
	var d map[string]string
	if err := json.Unmarshal([]byte(f.auditDetails(t, "token.revoked")), &d); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestAdminRevoke(t *testing.T) {
	asService := access.ForServiceAccount()

	t.Run("a service account's token carries owner_kind service and the exact keys", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addServiceAccount(t, "deploy-bot")
		info, _, err := f.svc.CreateToken(f.ctx, testAdmin, "deploy-bot", access.CreateTokenInput{Name: "ci"}, asService)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.svc.AdminRevokeToken(f.ctx, testAdmin, info.ID); err != nil {
			t.Fatal(err)
		}
		want := map[string]string{"credential_id": info.ID, "owner_id": "deploy-bot", "name": "ci", "reason": "admin", "owner_kind": "service"}
		if got := f.adminRevokeDetails(t); !maps.Equal(got, want) {
			t.Fatalf("details = %v, want %v", got, want)
		}
	})

	t.Run("a person's token has the same keys without owner_kind", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		info, _, err := f.svc.CreateToken(f.ctx, testAdmin, "alice", access.CreateTokenInput{Name: "ci"})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.svc.AdminRevokeToken(f.ctx, testAdmin, info.ID); err != nil {
			t.Fatal(err)
		}
		want := map[string]string{"credential_id": info.ID, "owner_id": "alice", "name": "ci", "reason": "admin"}
		if got := f.adminRevokeDetails(t); !maps.Equal(got, want) {
			t.Fatalf("details = %v, want %v", got, want)
		}
		var by string
		if err := f.st.Read.QueryRow(`SELECT revoked_by FROM api_tokens WHERE id = ?`, info.ID).Scan(&by); err != nil || by != testAdmin.ID {
			t.Fatalf("revoked_by = %q (%v), want the admin", by, err)
		}
	})

	t.Run("a disabled person's token is revoked", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		info, _, err := f.svc.CreateToken(f.ctx, testAdmin, "alice", access.CreateTokenInput{Name: "ci"})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.svc.DisableUser(f.ctx, testAdmin, "alice"); err != nil {
			t.Fatal(err)
		}
		if err := f.svc.AdminRevokeToken(f.ctx, testAdmin, info.ID); err != nil {
			t.Fatalf("revoke of a disabled owner's token = %v, want nil", err)
		}
		if n := f.count(t, `SELECT COUNT(*) FROM api_tokens WHERE id = ? AND revoked_at IS NOT NULL`, info.ID); n != 1 {
			t.Fatal("the token is not revoked")
		}
		if n := f.count(t, `SELECT COUNT(*) FROM audit_log WHERE action = 'token.revoked'`); n != 1 {
			t.Fatalf("token.revoked rows = %d, want 1", n)
		}
	})

	t.Run("a disabled service account's token is revoked", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addServiceAccount(t, "deploy-bot")
		info, _, err := f.svc.CreateToken(f.ctx, testAdmin, "deploy-bot", access.CreateTokenInput{Name: "ci"}, asService)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.svc.DisableUser(f.ctx, testAdmin, "deploy-bot", asService); err != nil {
			t.Fatal(err)
		}
		// Disabling keeps the token, so the admin route has something to stop.
		if n := f.count(t, `SELECT COUNT(*) FROM api_tokens WHERE id = ? AND revoked_at IS NULL`, info.ID); n != 1 {
			t.Fatal("disabling the service account revoked its token")
		}
		if err := f.svc.AdminRevokeToken(f.ctx, testAdmin, info.ID); err != nil {
			t.Fatalf("revoke of a disabled service account's token = %v, want nil", err)
		}
		if got := f.adminRevokeDetails(t); got["owner_kind"] != "service" || got["reason"] != "admin" {
			t.Fatalf("details = %v", got)
		}
	})

	t.Run("a deleted owner's token, revoked at the deletion, is not found and writes nothing", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		info, _, err := f.svc.CreateToken(f.ctx, testAdmin, "alice", access.CreateTokenInput{Name: "ci"})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.svc.DeleteUser(f.ctx, testAdmin, "alice"); err != nil {
			t.Fatal(err)
		}
		before := f.count(t, `SELECT COUNT(*) FROM audit_log WHERE action = 'token.revoked'`)
		if before != 1 {
			t.Fatalf("token.revoked rows after the deletion = %d, want 1 (owner_deleted)", before)
		}
		if err := f.svc.AdminRevokeToken(f.ctx, testAdmin, info.ID); !errors.Is(err, access.ErrTokenNotFound) {
			t.Fatalf("err = %v, want ErrTokenNotFound", err)
		}
		if n := f.count(t, `SELECT COUNT(*) FROM audit_log WHERE action = 'token.revoked'`); n != before {
			t.Fatalf("token.revoked rows = %d, want %d", n, before)
		}
	})

	t.Run("the actor's own token gives reason admin and revoked_by equal to owner_id", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addAdmin(t, "root")
		self := audit.Actor{Type: audit.ActorUser, ID: "root", Name: "root"}
		info, _, err := f.svc.CreateToken(f.ctx, self, "root", access.CreateTokenInput{Name: "mine"})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.svc.AdminRevokeToken(f.ctx, self, info.ID); err != nil {
			t.Fatal(err)
		}
		var owner, by string
		if err := f.st.Read.QueryRow(`SELECT owner_id, revoked_by FROM api_tokens WHERE id = ?`, info.ID).Scan(&owner, &by); err != nil {
			t.Fatal(err)
		}
		if by != owner || by != "root" {
			t.Fatalf("revoked_by = %q, owner_id = %q, want both root", by, owner)
		}
		if got := f.adminRevokeDetails(t); got["reason"] != "admin" || got["owner_id"] != "root" {
			t.Fatalf("details = %v, want reason admin", got)
		}
	})

	t.Run("an unknown ID, an empty ID and an already revoked token are not found and add no audit row", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		info, _, err := f.svc.CreateToken(f.ctx, testAdmin, "alice", access.CreateTokenInput{Name: "ci"})
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"no-such-id", ""} {
			if err := f.svc.AdminRevokeToken(f.ctx, testAdmin, id); !errors.Is(err, access.ErrTokenNotFound) {
				t.Fatalf("id %q = %v, want ErrTokenNotFound", id, err)
			}
		}
		if n := f.count(t, `SELECT COUNT(*) FROM audit_log WHERE action = 'token.revoked'`); n != 0 {
			t.Fatalf("token.revoked rows after the refusals = %d, want 0", n)
		}
		if err := f.svc.AdminRevokeToken(f.ctx, testAdmin, info.ID); err != nil {
			t.Fatal(err)
		}
		if err := f.svc.AdminRevokeToken(f.ctx, testAdmin, info.ID); !errors.Is(err, access.ErrTokenNotFound) {
			t.Fatalf("second revoke = %v, want ErrTokenNotFound", err)
		}
		if n := f.count(t, `SELECT COUNT(*) FROM audit_log WHERE action = 'token.revoked'`); n != 1 {
			t.Fatalf("token.revoked rows = %d, want exactly 1", n)
		}
	})

	t.Run("eight concurrent revokes of one token give one success, seven not found and one audit row", func(t *testing.T) {
		f := newOwnedFixture(t)
		f.addUser(t, "alice")
		info, _, err := f.svc.CreateToken(f.ctx, testAdmin, "alice", access.CreateTokenInput{Name: "ci"})
		if err != nil {
			t.Fatal(err)
		}
		const n = 8
		start := make(chan struct{})
		results := make(chan error, n)
		for range n {
			go func() {
				<-start
				results <- f.svc.AdminRevokeToken(f.ctx, testAdmin, info.ID)
			}()
		}
		close(start)
		var ok int
		var notFound []error
		var other []error
		for range n {
			switch err := <-results; {
			case err == nil:
				ok++
			case errors.Is(err, access.ErrTokenNotFound):
				notFound = append(notFound, err)
			default:
				other = append(other, err)
			}
		}
		if ok != 1 || len(notFound) != n-1 || len(other) != 0 {
			t.Fatalf("ok = %d, not found = %d, other = %v; want 1, %d and none", ok, len(notFound), other, n-1)
		}
		if got := f.count(t, `SELECT COUNT(*) FROM audit_log WHERE action = 'token.revoked'`); got != 1 {
			t.Fatalf("token.revoked rows = %d, want 1", got)
		}
	})
}
