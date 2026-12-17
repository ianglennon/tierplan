// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rbac_test

import (
	"context"
	"testing"

	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/store/storetest"
)

// addServiceAccount inserts a users row of kind 'service': no password, not an instance admin.
func (f *fx) addServiceAccount(t *testing.T, id string) *rbac.Principal {
	t.Helper()
	f.exec(t, `INSERT INTO users (id, username, password_hash, kind, created_at, updated_at, password_changed_at) VALUES (?, ?, '', 'service', 1, 1, 1)`, id, id)
	return user(id)
}

// TestCheckerNeverMakesAServiceAccountAnInstanceAdmin proves D-06 and D-08 as defence in depth: the 00056 CHECK refuses
// a service row with instance_admin = 1, and the Checker still does not honour the flag if a row is forced past it.
func TestCheckerNeverMakesAServiceAccountAnInstanceAdmin(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()

	svc := f.addServiceAccount(t, "svc-1")
	storetest.ExecUnchecked(t, f.s, `UPDATE users SET instance_admin = 1 WHERE id = ?`, "svc-1")

	// The forced row really is flagged, so the test would notice the clamp being removed.
	var flag int
	if err := f.s.Write.QueryRowContext(ctx, `SELECT instance_admin FROM users WHERE id = 'svc-1'`).Scan(&flag); err != nil {
		t.Fatal(err)
	}
	if flag != 1 {
		t.Fatalf("forced instance_admin = %d, want 1", flag)
	}

	a, err := f.c.Access(ctx, svc)
	if err != nil {
		t.Fatal(err)
	}
	if !a.Active {
		t.Error("an enabled service account must still be active")
	}
	if a.InstanceAdmin {
		t.Error("a forced-admin service account reports InstanceAdmin")
	}
	for _, perm := range []rbac.Perm{rbac.PermEnvironmentsCreate, rbac.PermUsersManage} {
		if allowed(f, svc, perm, "") {
			t.Errorf("a forced-admin service account was allowed the global permission %s", perm)
		}
	}
	if allowed(f, svc, rbac.PermEnvironmentsAccess, "env-1") {
		t.Error("a forced-admin service account with no grant was allowed an environment permission")
	}

	// D-07: an environment Admin role held through a team still applies, on that environment only.
	f.team(t, "team-1", "deployers", "svc-1")
	f.assign(t, "team", "team-1", "admin", "env-1")
	if !allowed(f, svc, rbac.PermContainersExec, "env-1") {
		t.Error("the service account lost the Admin role its team grants on env-1")
	}
	if allowed(f, svc, rbac.PermContainersExec, "env-2") {
		t.Error("the Admin role on env-1 reached env-2")
	}
	if allowed(f, svc, rbac.PermUsersManage, "") {
		t.Error("an environment Admin role became a global permission")
	}
	a, err = f.c.Access(ctx, svc)
	if err != nil {
		t.Fatal(err)
	}
	if a.InstanceAdmin {
		t.Error("InstanceAdmin appeared after a grant")
	}

	// A human with instance_admin = 1 is still an instance admin.
	human := f.instanceAdmin(t, "human-admin")
	ha, err := f.c.Access(ctx, human)
	if err != nil {
		t.Fatal(err)
	}
	if !ha.InstanceAdmin {
		t.Error("a human instance admin is no longer an instance admin")
	}
	if !allowed(f, human, rbac.PermUsersManage, "") {
		t.Error("a human instance admin was refused users.manage")
	}
}
