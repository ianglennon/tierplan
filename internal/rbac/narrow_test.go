// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rbac_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/rbac"
)

// tokenTestRegistry is a copy of the default registry whose token classes are set
// by a rule written here, so these tests do not depend on the classes 39-04
// commits: an environment-scoped ".read" permission is Read, containers.control
// and stacks.deploy are Write, everything else is Never.
func tokenTestRegistry() rbac.Registry {
	reg := rbac.DefaultRegistry()
	for i := range reg {
		p := &reg[i]
		switch {
		case p.Scope == rbac.ScopeEnvironment && strings.HasSuffix(string(p.Name), ".read"):
			p.TokenClass = rbac.TokenRead
		case p.Name == rbac.PermContainersControl || p.Name == rbac.PermStacksDeploy:
			p.TokenClass = rbac.TokenWrite
		default:
			p.TokenClass = rbac.TokenNever
		}
	}
	return reg
}

// withToken is the principal p acting through a token with this scope: the
// owner's own principal with Token set, as the authenticator builds it (D-10).
func withToken(p *rbac.Principal, mode rbac.TokenMode, envScope rbac.TokenEnvScope, envs ...string) *rbac.Principal {
	cp := *p
	cp.Token = &rbac.TokenScope{ID: "tok-" + p.ID, Mode: mode, EnvScope: envScope, Envs: envs}
	return &cp
}

// checkIn asks the Checker with a requirement built from reg, not from the
// default registry.
func checkIn(f *fx, reg rbac.Registry, p *rbac.Principal, perm rbac.Perm, env string) rbac.Decision {
	r, ok := reg.Lookup(perm)
	if !ok {
		panic("not in the registry: " + string(perm))
	}
	return f.c.Check(context.Background(), p, rbac.Requirement{Perm: perm, Scope: r.Scope}, env)
}

// TestTokenNarrowingTracer: an instance admin's read token goes through Access,
// For, Allows, Check and EffectivePermissions on one registry and is a Viewer on
// "*" holding Read-class permissions only, with no global permission (D-05, D-06,
// D-09). The same principal without a token is unchanged (D-16).
func TestTokenNarrowingTracer(t *testing.T) {
	ctx := context.Background()
	reg := tokenTestRegistry()
	f := newFx(t, rbac.WithRegistry(reg))
	owner := f.instanceAdmin(t, "root")
	tok := &rbac.Principal{Type: owner.Type, ID: owner.ID, Name: owner.Name,
		Token: &rbac.TokenScope{ID: "t1", Mode: rbac.TokenModeRead, EnvScope: rbac.TokenEnvsAll}}

	a, err := f.c.Access(ctx, tok)
	if err != nil {
		t.Fatal(err)
	}
	if !a.Active || a.InstanceAdmin {
		t.Fatalf("token Access: Active %v InstanceAdmin %v, want true false", a.Active, a.InstanceAdmin)
	}
	all, ok := a.Envs[rbac.AllEnvironments]
	if !ok || len(a.Envs) != 1 {
		t.Fatalf("token Envs = %+v, want one %q entry", a.Envs, rbac.AllEnvironments)
	}
	if all.Role != rbac.RoleViewer || len(all.Extras) != 0 {
		t.Fatalf("token Envs[*] = %+v, want Viewer with no Extras", all)
	}
	if a.Token() == nil || a.Token().ID != "t1" {
		t.Fatalf("Access.Token() = %+v, want the scope t1", a.Token())
	}
	if ea := a.For("env-a"); ea.Role != rbac.RoleViewer || len(ea.Extras) != 0 || ea.IsEnvAdmin() {
		t.Fatalf("token For(env-a) = %+v (IsEnvAdmin %v), want Viewer, no Extras, not Env Admin", ea, ea.IsEnvAdmin())
	}

	for _, perm := range []rbac.Perm{rbac.PermEnvironmentsRead, rbac.PermContainersRead} {
		if d := checkIn(f, reg, tok, perm, "env-a"); !d.Allowed {
			t.Errorf("token was refused %s on env-a: %+v", perm, d)
		}
	}
	for _, perm := range []rbac.Perm{rbac.PermContainersControl, rbac.PermContainersExec, rbac.PermUsersManage} {
		env := "env-a"
		if r, _ := reg.Lookup(perm); r.Scope == rbac.ScopeGlobal {
			env = ""
		}
		if d := checkIn(f, reg, tok, perm, env); d.Allowed {
			t.Errorf("token was allowed %s", perm)
		}
	}
	for _, r := range reg {
		if r.Scope == rbac.ScopeGlobal {
			if d := checkIn(f, reg, tok, r.Name, ""); d.Allowed {
				t.Errorf("token was allowed the global permission %s", r.Name)
			}
		}
	}

	global, perEnv, err := f.c.EffectivePermissions(ctx, tok)
	if err != nil {
		t.Fatal(err)
	}
	if len(global) != 0 {
		t.Errorf("token global permissions = %v, want none", global)
	}
	var wantRead []rbac.Perm
	for _, r := range reg {
		if r.Scope == rbac.ScopeEnvironment && r.TokenClass == rbac.TokenRead {
			wantRead = append(wantRead, r.Name)
		}
	}
	slices.Sort(wantRead)
	if len(perEnv) != 1 || !slices.Equal(perEnv[rbac.AllEnvironments], wantRead) {
		t.Errorf("token perEnv = %v, want only %q holding %v", perEnv, rbac.AllEnvironments, wantRead)
	}

	// The same principal without a token is the instance admin it always was.
	sa, err := f.c.Access(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	if !sa.Active || !sa.InstanceAdmin || sa.Token() != nil {
		t.Fatalf("session Access: Active %v InstanceAdmin %v Token %v, want true true nil", sa.Active, sa.InstanceAdmin, sa.Token())
	}
	if !sa.For("env-a").IsEnvAdmin() {
		t.Error("the session's For(env-a) is not Env Admin")
	}
	for _, r := range reg {
		env := "env-a"
		if r.Scope == rbac.ScopeGlobal {
			env = ""
		}
		if d := checkIn(f, reg, owner, r.Name, env); !d.Allowed {
			t.Errorf("the session was refused %s: %+v", r.Name, d)
		}
	}
	sGlobal, _, err := f.c.EffectivePermissions(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	var wantGlobal []rbac.Perm
	for _, r := range reg {
		if r.Scope == rbac.ScopeGlobal {
			wantGlobal = append(wantGlobal, r.Name)
		}
	}
	slices.Sort(wantGlobal)
	if !slices.Equal(sGlobal, wantGlobal) {
		t.Errorf("session global = %v, want %v", sGlobal, wantGlobal)
	}
}
