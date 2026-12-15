// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package access_test

import (
	"slices"
	"testing"

	"github.com/ianglennon/tierplan/internal/rbac"
)

// TestEffectiveAccessIsTheUsersOwnNotATokenScope pins phase 39 D-10 for the
// Access card: EffectiveAccess judges the user's own principal, with no token
// scope. With narrowing in place, any scope would change the answer: an instance
// admin's token is not an instance admin (D-09), a token drops every extra
// (D-05) and a zero-valued scope holds nothing (D-10). So the card keeps the flag
// and the extra only while effective.go builds its principal without a scope.
func TestEffectiveAccessIsTheUsersOwnNotATokenScope(t *testing.T) {
	f := newOwnedFixture(t)
	f.addAdmin(t, "root")
	f.addUser(t, "alice")
	f.addEnv(t, "env-a", "Alpha")
	if _, _, err := f.svc.PutGrant(f.ctx, testAdmin, envGrant("alice", "env-a", "operator", "containers.exec")); err != nil {
		t.Fatal(err)
	}

	admin, rows, err := f.svc.EffectiveAccess(f.ctx, "root")
	if err != nil || !admin || rows == nil || len(rows) != 0 {
		t.Fatalf("instance admin: EffectiveAccess = %v, %+v, %v; want the flag and an empty, non-nil list", admin, rows, err)
	}
	admin, rows, err = f.svc.EffectiveAccess(f.ctx, "alice")
	if err != nil || admin {
		t.Fatalf("alice: EffectiveAccess = %v, %v; want a plain user", admin, err)
	}
	if len(rows) != 1 || rows[0].EnvID != "env-a" || rows[0].Role != "operator" ||
		!slices.Contains(rows[0].Extras, string(rbac.PermContainersExec)) {
		t.Fatalf("alice: rows = %+v, want one Operator row on env-a holding containers.exec", rows)
	}

	// The premise: the same Checker, asked with any token scope, answers
	// differently, so the assertions above fail if the card's principal ever
	// carries one.
	for name, scope := range map[string]*rbac.TokenScope{
		"write all": {ID: "t", Mode: rbac.TokenModeWrite, EnvScope: rbac.TokenEnvsAll},
		"zero":      {},
	} {
		a, err := f.svc.Checker.Access(f.ctx, &rbac.Principal{Type: rbac.PrincipalUser, ID: "root", Token: scope})
		if err != nil || a.InstanceAdmin {
			t.Errorf("%s scope on root: InstanceAdmin %v, %v; want false", name, a.InstanceAdmin, err)
		}
		a, err = f.svc.Checker.Access(f.ctx, &rbac.Principal{Type: rbac.PrincipalUser, ID: "alice", Token: scope})
		if err != nil || len(a.For("env-a").Extras) != 0 {
			t.Errorf("%s scope on alice: For(env-a) = %+v, %v; want no extras", name, a.For("env-a"), err)
		}
	}
}
