// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package access_test

import (
	"errors"
	"testing"

	"github.com/ianglennon/tierplan/internal/access"
)

// The lifecycle of a service account is the lifecycle of a user with its own audit words (Phase 42 D-13, D-22). The
// human routes and the service-account routes share the same methods, told apart by ForServiceAccount, and must
// never act on each other's principals.

// auditTarget returns the target type of the only entry of an action.
func (f *ownedFixture) auditTarget(t *testing.T, action string) string {
	t.Helper()
	var target string
	if err := f.st.Read.QueryRow(`SELECT target_type FROM audit_log WHERE action = ?`, action).Scan(&target); err != nil {
		t.Fatalf("no %s entry: %v", action, err)
	}
	return target
}

func TestServiceAccountLifecycle(t *testing.T) {
	f := newOwnedFixture(t)
	f.addAdmin(t, "root")
	f.addUser(t, "alice")
	f.addServiceAccount(t, "deploy-bot")
	asService := access.ForServiceAccount()

	// Disable (D-13, D-22): the row is switched off and one service_account.disabled entry says so.
	if err := f.svc.DisableUser(f.ctx, testAdmin, "deploy-bot", asService); err != nil {
		t.Fatal(err)
	}
	if n := f.count(t, `SELECT disabled FROM users WHERE id = 'deploy-bot'`); n != 1 {
		t.Fatalf("disabled = %d, want 1", n)
	}
	if n := f.auditCount(t, "service_account.disabled"); n != 1 {
		t.Fatalf("service_account.disabled entries = %d, want 1", n)
	}
	if n := f.auditCount(t, "user.disabled"); n != 0 {
		t.Fatalf("user.disabled entries = %d for a service account, want none", n)
	}
	if got := f.auditTarget(t, "service_account.disabled"); got != "service_account" {
		t.Fatalf("target type = %q, want service_account", got)
	}
	if d := f.auditDetails(t, "service_account.disabled"); d != `{"ended":"0","paused":"0","username":"deploy-bot"}` {
		t.Fatalf("details = %s, want the username, ended and paused keys of a user disable", d)
	}

	// SVC-04 edge: disabling a disabled account changes nothing and writes nothing.
	if err := f.svc.DisableUser(f.ctx, testAdmin, "deploy-bot", asService); err != nil {
		t.Fatal(err)
	}
	if n := f.auditCount(t, "service_account.disabled"); n != 1 {
		t.Fatalf("service_account.disabled entries = %d after a repeat, want still 1", n)
	}

	// The kinds never mix: the human call for the service account's ID, and the service call for a human's ID, are
	// both not found and change nothing (T-42-26).
	if err := f.svc.DisableUser(f.ctx, testAdmin, "deploy-bot"); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("human disable of a service account = %v, want ErrNotFound", err)
	}
	if err := f.svc.DisableUser(f.ctx, testAdmin, "alice", asService); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("service disable of a human = %v, want ErrNotFound", err)
	}
	if n := f.count(t, `SELECT disabled FROM users WHERE id = 'alice'`); n != 0 {
		t.Fatalf("alice disabled = %d after a refused service call, want 0", n)
	}
	if n := f.auditCount(t, "user.disabled"); n != 0 {
		t.Fatalf("user.disabled entries = %d after refused calls, want none", n)
	}
}
