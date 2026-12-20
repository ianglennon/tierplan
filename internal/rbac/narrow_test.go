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

// tokenPermsFor is what a token of mode holds at role on reg, by a rule written
// here independently of narrowForToken: an environment-scoped permission that is
// not an Extra, whose MinRole the role reaches and whose class the mode allows
// (read holds Read; write holds Read and Write).
func tokenPermsFor(reg rbac.Registry, role rbac.Role, mode rbac.TokenMode) []rbac.Perm {
	var out []rbac.Perm
	for _, r := range reg {
		if r.Scope != rbac.ScopeEnvironment || r.Extra || role == rbac.RoleNone || role < r.MinRole {
			continue
		}
		ok := r.TokenClass == rbac.TokenRead || (mode == rbac.TokenModeWrite && r.TokenClass == rbac.TokenWrite)
		if ok {
			out = append(out, r.Name)
		}
	}
	slices.Sort(out)
	return out
}

// TestTokenNarrowing walks every owner shape against every scope shape and
// compares For and EffectivePermissions with a hand-written expectation (D-05,
// D-06, D-09, D-10). Extras are always gone; Listed with no environments and the
// zero Mode and EnvScope hold nothing.
func TestTokenNarrowing(t *testing.T) {
	ctx := context.Background()
	reg := tokenTestRegistry()
	f := newFx(t, rbac.WithRegistry(reg))
	owners := map[string]*rbac.Principal{}
	owners["viewer on A"] = f.addUser(t, "viewer-a")
	f.assign(t, "user", "viewer-a", "viewer", "env-a")
	owners["operator on A with exec"] = f.addUser(t, "op-a")
	f.assign(t, "user", "op-a", "operator", "env-a", string(rbac.PermContainersExec))
	owners["env admin on A"] = f.addUser(t, "admin-a")
	f.assign(t, "user", "admin-a", "admin", "env-a")
	owners["team operator on B"] = f.addUser(t, "team-b")
	f.team(t, "t-b", "ops", "team-b")
	f.assign(t, "team", "t-b", "operator", "env-b", string(rbac.PermContainersExec))
	owners["viewer on all"] = f.addUser(t, "viewer-all")
	f.assign(t, "user", "viewer-all", "viewer", "")
	owners["instance admin"] = f.instanceAdmin(t, "root")

	type scope struct {
		mode rbac.TokenMode
		env  rbac.TokenEnvScope
		envs []string
	}
	scopes := map[string]scope{
		"read all":    {rbac.TokenModeRead, rbac.TokenEnvsAll, nil},
		"write all":   {rbac.TokenModeWrite, rbac.TokenEnvsAll, nil},
		"listed A":    {rbac.TokenModeWrite, rbac.TokenEnvsListed, []string{"env-a"}},
		"listed B":    {rbac.TokenModeWrite, rbac.TokenEnvsListed, []string{"env-b"}},
		"listed none": {rbac.TokenModeWrite, rbac.TokenEnvsListed, nil},
		"mode zero":   {0, rbac.TokenEnvsAll, nil},
		"scope zero":  {rbac.TokenModeWrite, 0, nil},
	}
	const (
		n = rbac.RoleNone
		v = rbac.RoleViewer
		o = rbac.RoleOperator
		a = rbac.RoleAdmin
	)
	// want is the role on env-a, env-b and an unseen environment, and keys the
	// roles EffectivePermissions lists by key.
	type want struct {
		a, b, unseen rbac.Role
		keys         map[string]rbac.Role
	}
	none := want{n, n, n, nil}
	only := func(k string, r rbac.Role) map[string]rbac.Role { return map[string]rbac.Role{k: r} }
	cases := map[[2]string]want{
		{"viewer on A", "read all"}:    {v, n, n, only("env-a", v)},
		{"viewer on A", "write all"}:   {v, n, n, only("env-a", v)},
		{"viewer on A", "listed A"}:    {v, n, n, only("env-a", v)},
		{"viewer on A", "listed B"}:    none,
		{"viewer on A", "listed none"}: none,
		{"viewer on A", "mode zero"}:   none,
		{"viewer on A", "scope zero"}:  none,

		{"operator on A with exec", "read all"}:    {v, n, n, only("env-a", v)},
		{"operator on A with exec", "write all"}:   {o, n, n, only("env-a", o)},
		{"operator on A with exec", "listed A"}:    {o, n, n, only("env-a", o)},
		{"operator on A with exec", "listed B"}:    none,
		{"operator on A with exec", "listed none"}: none,
		{"operator on A with exec", "mode zero"}:   none,
		{"operator on A with exec", "scope zero"}:  none,

		{"env admin on A", "read all"}:    {v, n, n, only("env-a", v)},
		{"env admin on A", "write all"}:   {a, n, n, only("env-a", a)},
		{"env admin on A", "listed A"}:    {a, n, n, only("env-a", a)},
		{"env admin on A", "listed B"}:    none,
		{"env admin on A", "listed none"}: none,
		{"env admin on A", "mode zero"}:   none,
		{"env admin on A", "scope zero"}:  none,

		{"team operator on B", "read all"}:    {n, v, n, only("env-b", v)},
		{"team operator on B", "write all"}:   {n, o, n, only("env-b", o)},
		{"team operator on B", "listed A"}:    none,
		{"team operator on B", "listed B"}:    {n, o, n, only("env-b", o)},
		{"team operator on B", "listed none"}: none,
		{"team operator on B", "mode zero"}:   none,
		{"team operator on B", "scope zero"}:  none,

		{"viewer on all", "read all"}:    {v, v, v, only("*", v)},
		{"viewer on all", "write all"}:   {v, v, v, only("*", v)},
		{"viewer on all", "listed A"}:    {v, n, n, only("env-a", v)},
		{"viewer on all", "listed B"}:    {n, v, n, only("env-b", v)},
		{"viewer on all", "listed none"}: none,
		{"viewer on all", "mode zero"}:   none,
		{"viewer on all", "scope zero"}:  none,

		{"instance admin", "read all"}:    {v, v, v, only("*", v)},
		{"instance admin", "write all"}:   {a, a, a, only("*", a)},
		{"instance admin", "listed A"}:    {a, n, n, only("env-a", a)},
		{"instance admin", "listed B"}:    {n, a, n, only("env-b", a)},
		{"instance admin", "listed none"}: none,
		{"instance admin", "mode zero"}:   none,
		{"instance admin", "scope zero"}:  none,
	}
	if len(cases) != len(owners)*len(scopes) {
		t.Fatalf("%d cases for %d owners x %d scopes", len(cases), len(owners), len(scopes))
	}
	for key, w := range cases {
		owner, sc := owners[key[0]], scopes[key[1]]
		if owner == nil {
			t.Fatalf("no owner %q", key[0])
		}
		t.Run(key[0]+"/"+key[1], func(t *testing.T) {
			p := withToken(owner, sc.mode, sc.env, sc.envs...)
			acc, err := f.c.Access(ctx, p)
			if err != nil {
				t.Fatal(err)
			}
			if !acc.Active || acc.InstanceAdmin {
				t.Errorf("Active %v InstanceAdmin %v, want true false", acc.Active, acc.InstanceAdmin)
			}
			for env, role := range map[string]rbac.Role{"env-a": w.a, "env-b": w.b, "env-unseen": w.unseen} {
				ea := acc.For(env)
				if ea.Role != role {
					t.Errorf("For(%s).Role = %v, want %v", env, ea.Role, role)
				}
				if len(ea.Extras) != 0 || ea.IsEnvAdmin() {
					t.Errorf("For(%s) = %+v, IsEnvAdmin %v: want no Extras and not an Env Admin", env, ea, ea.IsEnvAdmin())
				}
				if ea.Allows(mustLookup(t, reg, rbac.PermContainersExec)) {
					t.Errorf("For(%s) allows the Extra containers.exec", env)
				}
				ok := checkIn(f, reg, p, rbac.PermEnvironmentsRead, env).Allowed
				if ok != (role != rbac.RoleNone) {
					t.Errorf("Check environments.read on %s = %v, want %v", env, ok, role != rbac.RoleNone)
				}
			}
			global, perEnv, err := f.c.EffectivePermissions(ctx, p)
			if err != nil {
				t.Fatal(err)
			}
			if len(global) != 0 {
				t.Errorf("global = %v, want none", global)
			}
			if len(perEnv) != len(w.keys) {
				t.Errorf("perEnv = %v, want keys %v", perEnv, w.keys)
			}
			for k, role := range w.keys {
				if wantPerms := tokenPermsFor(reg, role, sc.mode); !slices.Equal(perEnv[k], wantPerms) {
					t.Errorf("perEnv[%s] = %v, want %v", k, perEnv[k], wantPerms)
				}
			}
		})
	}
}

func mustLookup(t *testing.T, reg rbac.Registry, perm rbac.Perm) rbac.Permission {
	t.Helper()
	r, ok := reg.Lookup(perm)
	if !ok {
		t.Fatalf("%s is not in the registry", perm)
	}
	return r
}

// TestTokenSelfServiceNeedsAnActiveOwner: a SelfService requirement checked for a
// token whose owner is disabled, tombstoned or has no row is denied
// owner_inactive (gap G3); an active owner's token is allowed, and a session is
// unchanged.
func TestTokenSelfServiceNeedsAnActiveOwner(t *testing.T) {
	ctx := context.Background()
	f := newFx(t)
	active := f.addUser(t, "active")
	disabled := f.addUser(t, "disabled")
	f.exec(t, `UPDATE users SET disabled = 1 WHERE id = 'disabled'`)
	tomb := f.addUser(t, "tomb")
	f.exec(t, `UPDATE users SET deleted_at = 3 WHERE id = 'tomb'`)
	ghost := user("ghost")

	for _, sc := range []rbac.TokenMode{rbac.TokenModeRead, rbac.TokenModeWrite} {
		if d := f.c.Check(ctx, withToken(active, sc, rbac.TokenEnvsAll), rbac.SelfService, ""); !d.Allowed {
			t.Errorf("an active owner's %s token was refused SelfService: %+v", sc, d)
		}
		for name, p := range map[string]*rbac.Principal{"disabled": disabled, "tombstoned": tomb, "no row": ghost} {
			d := f.c.Check(ctx, withToken(p, sc, rbac.TokenEnvsAll), rbac.SelfService, "")
			if d.Allowed || d.Reason != rbac.ReasonOwnerInactive || d.Err != nil {
				t.Errorf("%s owner's %s token: %+v, want denied %s", name, sc, d, rbac.ReasonOwnerInactive)
			}
			// The session path is what it was: SelfService asks nothing of the user.
			if d := f.c.Check(ctx, p, rbac.SelfService, ""); !d.Allowed {
				t.Errorf("%s session SelfService = %+v, want allowed as before", name, d)
			}
		}
	}
}

// TestTokenOnANonUserPrincipalIsDenied: a token is only ever carried by a user
// principal, so a system principal (on behalf of an owner or not) with one holds
// nothing.
func TestTokenOnANonUserPrincipalIsDenied(t *testing.T) {
	ctx := context.Background()
	f := newFx(t)
	f.addUser(t, "owner")
	f.assign(t, "user", "owner", "admin", "")
	for name, p := range map[string]*rbac.Principal{
		"system":           rbac.System("system:janitor"),
		"system on behalf": rbac.OnBehalf("system:gitsync", "owner"),
	} {
		p.Token = &rbac.TokenScope{ID: "t", Mode: rbac.TokenModeWrite, EnvScope: rbac.TokenEnvsAll}
		a, err := f.c.Access(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		if a.Active || a.InstanceAdmin || len(a.Envs) != 0 {
			t.Errorf("%s: Access = %+v, want the zero Access", name, a)
		}
		if d := f.c.Check(ctx, p, rbac.Require(rbac.PermEnvironmentsRead), "env-a"); d.Allowed {
			t.Errorf("%s: allowed environments.read", name)
		}
		if d := f.c.Check(ctx, p, rbac.SelfService, ""); d.Allowed {
			t.Errorf("%s: allowed SelfService", name)
		}
		global, perEnv, err := f.c.EffectivePermissions(ctx, p)
		if err != nil || len(global) != 0 || len(perEnv) != 0 {
			t.Errorf("%s: EffectivePermissions = %v, %v, %v; want nothing", name, global, perEnv, err)
		}
	}
	// Without the token the on-behalf principal holds what its owner holds.
	if d := f.c.Check(ctx, rbac.OnBehalf("system:gitsync", "owner"), rbac.Require(rbac.PermEnvironmentsRead), "env-a"); !d.Allowed {
		t.Errorf("on behalf without a token = %+v, want allowed", d)
	}
}
