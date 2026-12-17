// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package access_test

import (
	"errors"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/access"
	"github.com/ianglennon/tierplan/internal/store/storetest"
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

	// Enable: the row is switched on again with its own audit entry; a repeat writes nothing.
	if err := f.svc.EnableUser(f.ctx, testAdmin, "deploy-bot", asService); err != nil {
		t.Fatal(err)
	}
	if n := f.count(t, `SELECT disabled FROM users WHERE id = 'deploy-bot'`); n != 0 {
		t.Fatalf("disabled = %d after enable, want 0", n)
	}
	if err := f.svc.EnableUser(f.ctx, testAdmin, "deploy-bot", asService); err != nil {
		t.Fatal(err)
	}
	if n := f.auditCount(t, "service_account.enabled"); n != 1 {
		t.Fatalf("service_account.enabled entries = %d, want 1", n)
	}
	if n := f.auditCount(t, "user.enabled"); n != 0 {
		t.Fatalf("user.enabled entries = %d for a service account, want none", n)
	}
	if got := f.auditTarget(t, "service_account.enabled"); got != "service_account" {
		t.Fatalf("target type = %q, want service_account", got)
	}
	if d := f.auditDetails(t, "service_account.enabled"); d != `{"username":"deploy-bot"}` {
		t.Fatalf("details = %s", d)
	}

	// D-13: disabling a service account ends nothing it does not have and leaves its tokens in place.
	for _, name := range []string{"first", "second"} {
		if _, _, err := f.svc.CreateToken(f.ctx, testAdmin, "deploy-bot", access.CreateTokenInput{Name: name}, asService); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.svc.DisableUser(f.ctx, testAdmin, "deploy-bot", asService); err != nil {
		t.Fatal(err)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM api_tokens WHERE owner_id = 'deploy-bot' AND revoked_at IS NULL`); n != 2 {
		t.Fatalf("live token rows after a disable = %d, want both kept", n)
	}
	if err := f.svc.EnableUser(f.ctx, testAdmin, "deploy-bot", asService); err != nil {
		t.Fatal(err)
	}

	// Delete: a tombstone, every live token revoked with reason owner_deleted in the same transaction, and a
	// service_account.deleted entry with the same detail keys as a user delete.
	if err := f.svc.DeleteUser(f.ctx, testAdmin, "deploy-bot"); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("human delete of a service account = %v, want ErrNotFound", err)
	}
	if err := f.svc.DeleteUser(f.ctx, testAdmin, "deploy-bot", asService); err != nil {
		t.Fatal(err)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM users WHERE id = 'deploy-bot' AND deleted_at IS NOT NULL AND disabled = 1`); n != 1 {
		t.Fatal("the service account is not a tombstone")
	}
	if n := f.count(t, `SELECT COUNT(*) FROM api_tokens WHERE owner_id = 'deploy-bot' AND revoked_at IS NOT NULL`); n != 2 {
		t.Fatalf("revoked tokens = %d, want both", n)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM audit_log WHERE action = 'token.revoked' AND details LIKE '%"reason":"owner_deleted"%'`); n != 2 {
		t.Fatalf("token.revoked owner_deleted entries = %d, want 2", n)
	}
	if n := f.auditCount(t, "service_account.deleted"); n != 1 {
		t.Fatalf("service_account.deleted entries = %d, want 1", n)
	}
	if n := f.auditCount(t, "user.deleted"); n != 0 {
		t.Fatalf("user.deleted entries = %d for a service account, want none", n)
	}
	if got := f.auditTarget(t, "service_account.deleted"); got != "service_account" {
		t.Fatalf("target type = %q, want service_account", got)
	}
	if d := f.auditDetails(t, "service_account.deleted"); d != `{"ended":"0","paused":"0","reassigned":"0","username":"deploy-bot"}` {
		t.Fatalf("details = %s", d)
	}
	if err := f.svc.DeleteUser(f.ctx, testAdmin, "deploy-bot", asService); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("second delete = %v, want ErrNotFound", err)
	}
	if err := f.svc.DeleteUser(f.ctx, testAdmin, "alice", asService); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("service delete of a human = %v, want ErrNotFound", err)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM users WHERE id = 'alice' AND deleted_at IS NULL`); n != 1 {
		t.Fatal("a refused service delete touched a human")
	}
}

// D-06, D-11, D-16: what is for people only is refused for a service account, on the person's routes.
func TestHumanRoutesRefuseAServiceAccount(t *testing.T) {
	f := newOwnedFixture(t)
	f.addAdmin(t, "root")
	f.addServiceAccount(t, "deploy-bot")
	f.exec(t, `UPDATE users SET locked_until = ? WHERE id = 'deploy-bot'`, testNow.Add(time.Hour).UnixNano())

	// D-06: never an instance admin; nothing is written, and the CHECK is the backstop behind this.
	if err := f.svc.SetInstanceAdmin(f.ctx, testAdmin, "deploy-bot", true); !errors.Is(err, access.ErrServiceAccountNotAdmin) {
		t.Fatalf("SetInstanceAdmin(true) = %v, want ErrServiceAccountNotAdmin", err)
	}
	if n := f.count(t, `SELECT instance_admin FROM users WHERE id = 'deploy-bot'`); n != 0 {
		t.Fatalf("instance_admin = %d, want 0", n)
	}
	if n := f.auditCount(t, "user.admin_granted"); n != 0 {
		t.Fatalf("user.admin_granted entries = %d, want none", n)
	}

	// D-11: no profile edit; the description has its own route.
	var ns int64
	if err := f.st.Read.QueryRow(`SELECT updated_at FROM users WHERE id = 'deploy-bot'`).Scan(&ns); err != nil {
		t.Fatal(err)
	}
	version := time.Unix(0, ns).UTC()
	name := "Robot"
	if err := f.svc.UpdateProfile(f.ctx, testAdmin, "deploy-bot", access.ProfileInput{DisplayName: &name, UpdatedAt: version}); !errors.Is(err, access.ErrServiceAccount) {
		t.Fatalf("UpdateProfile = %v, want ErrServiceAccount", err)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM users WHERE id = 'deploy-bot' AND display_name = ''`); n != 1 {
		t.Fatal("the refused profile save changed the row")
	}

	// The person's reads and actions answer not found for it.
	if _, err := f.svc.GetUser(f.ctx, "deploy-bot"); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("GetUser = %v, want ErrNotFound", err)
	}
	if err := f.svc.UnlockUser(f.ctx, testAdmin, "deploy-bot"); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("UnlockUser = %v, want ErrNotFound", err)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM users WHERE id = 'deploy-bot' AND locked_until IS NOT NULL`); n != 1 {
		t.Fatal("UnlockUser cleared the lock of a service account")
	}
	f.exec(t, `UPDATE users SET disabled = 1 WHERE id = 'deploy-bot'`)
	if err := f.svc.EnableUser(f.ctx, testAdmin, "deploy-bot"); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("EnableUser = %v, want ErrNotFound", err)
	}
	if err := f.svc.DisableUser(f.ctx, testAdmin, "deploy-bot"); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("DisableUser = %v, want ErrNotFound", err)
	}
	if err := f.svc.DeleteUser(f.ctx, testAdmin, "deploy-bot"); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("DeleteUser = %v, want ErrNotFound", err)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM audit_log`); n != 0 {
		t.Fatalf("%d audit entries after refused calls, want none", n)
	}
}

// D-08, SVC-05: the last admin is always a human. A service row forced to instance_admin = 1 (the schema refuses
// it, so the test forces it) must not make a human admin look replaceable.
func TestLastAdminCountsHumansOnly(t *testing.T) {
	f := newOwnedFixture(t)
	f.addAdmin(t, "root")
	f.addServiceAccount(t, "deploy-bot")
	storetest.ExecUnchecked(t, f.st, `UPDATE users SET instance_admin = 1 WHERE id = 'deploy-bot'`)

	count := func() int64 {
		n, err := f.st.RQ.CountActiveInstanceAdmins(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count(); n != 1 {
		t.Fatalf("CountActiveInstanceAdmins = %d with one human admin and a forced service admin, want 1", n)
	}
	if err := f.svc.SetInstanceAdmin(f.ctx, testAdmin, "root", false); !errors.Is(err, access.ErrLastInstanceAdmin) {
		t.Fatalf("demote the only human admin = %v, want ErrLastInstanceAdmin", err)
	}
	if err := f.svc.DisableUser(f.ctx, testAdmin, "root"); !errors.Is(err, access.ErrLastInstanceAdmin) {
		t.Fatalf("disable the only human admin = %v, want ErrLastInstanceAdmin", err)
	}
	if err := f.svc.DeleteUser(f.ctx, testAdmin, "root"); !errors.Is(err, access.ErrLastInstanceAdmin) {
		t.Fatalf("delete the only human admin = %v, want ErrLastInstanceAdmin", err)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM users WHERE id = 'root' AND instance_admin = 1 AND disabled = 0 AND deleted_at IS NULL`); n != 1 {
		t.Fatal("a refusal changed the human admin")
	}

	// Removing the forced service admin never trips the guard: it was never an admin that counts.
	if err := f.svc.DisableUser(f.ctx, testAdmin, "deploy-bot", access.ForServiceAccount()); err != nil {
		t.Fatalf("disable the forced service admin = %v", err)
	}

	f.addAdmin(t, "second")
	if n := count(); n != 2 {
		t.Fatalf("CountActiveInstanceAdmins = %d with two human admins, want 2", n)
	}
	if err := f.svc.SetInstanceAdmin(f.ctx, testAdmin, "root", false); err != nil {
		t.Fatalf("demote one of two human admins = %v", err)
	}
	if err := f.svc.DisableUser(f.ctx, testAdmin, "second"); !errors.Is(err, access.ErrLastInstanceAdmin) {
		t.Fatalf("disable the remaining human admin = %v, want ErrLastInstanceAdmin", err)
	}
}

// D-16: the users list never shows a service account, and its last-admin flag ignores a forced admin row.
func TestListUsersIsHumansOnly(t *testing.T) {
	f := newOwnedFixture(t)
	f.addAdmin(t, "root")
	f.addUser(t, "alice")
	f.addServiceAccount(t, "deploy-bot")
	storetest.ExecUnchecked(t, f.st, `UPDATE users SET instance_admin = 1 WHERE id = 'deploy-bot'`)

	list, err := f.svc.ListUsers(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, u := range list {
		ids = append(ids, u.ID)
		if u.ID == "deploy-bot" {
			t.Fatalf("ListUsers returned the service account: %+v", u)
		}
		if u.ID == "root" && !u.LastInstanceAdmin {
			t.Fatal("root is the only human admin and is not marked as the last one")
		}
	}
	if len(ids) != 2 {
		t.Fatalf("ListUsers = %v, want alice and root", ids)
	}
}
