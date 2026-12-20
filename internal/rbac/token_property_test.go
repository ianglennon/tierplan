// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rbac_test

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/ianglennon/tierplan/internal/rbac"
)

// The D-15 property tests (phase 39): a token's access is its owner's live
// access narrowed, over random token classes, random owner grants and random
// scopes. Every case is built from a fixed seed with math/rand/v2's PCG, runs as
// the subtest "seed=N" in its own store, and so replays exactly from its name.

const propSeeds = 200

// propEnvs are the environments a case grants and lists; propCheckEnvs adds
// AllEnvironments, which every property is also checked on.
var (
	propEnvs      = []string{"env-a", "env-b", "env-c", "env-d"}
	propCheckEnvs = append(slices.Clone(propEnvs), rbac.AllEnvironments)
)

// propGrant is one role_assignments row: to the owner ("user") or to the team
// the owner is in ("team"); env "" is every environment.
type propGrant struct {
	team   bool
	role   string
	env    string
	extras []rbac.Perm
}

// propOwner is a random owner: grants and the instance-admin flag.
type propOwner struct {
	grants        []propGrant
	instanceAdmin bool
}

func propRNG(seed uint64) *rand.Rand {
	return rand.New(rand.NewPCG(seed, 39)) //nolint:gosec // G404: a fixed, replayable test seed, not a secret
}

// randomClasses is a copy of the default registry with a random token class per
// entry, global and Extra permissions included.
func randomClasses(rng *rand.Rand) rbac.Registry {
	reg := rbac.DefaultRegistry()
	for i := range reg {
		reg[i].TokenClass = []rbac.TokenClass{rbac.TokenNever, rbac.TokenRead, rbac.TokenWrite}[rng.IntN(3)]
	}
	return reg
}

// randomOwner draws a role (or none) on env-a, env-b, env-c and every
// environment, random Extras on an Operator grant, an optional team grant and,
// one time in six, the instance-admin flag.
func randomOwner(rng *rand.Rand, reg rbac.Registry) propOwner {
	var extras []rbac.Perm
	for _, r := range reg {
		if r.Extra {
			extras = append(extras, r.Name)
		}
	}
	pickExtras := func() []rbac.Perm {
		var out []rbac.Perm
		for _, x := range extras {
			if rng.IntN(2) == 0 {
				out = append(out, x)
			}
		}
		return out
	}
	roles := []string{"", "viewer", "operator", "admin"}
	var o propOwner
	for _, env := range []string{"env-a", "env-b", "env-c", ""} {
		role := roles[rng.IntN(len(roles))]
		if role == "" {
			continue
		}
		g := propGrant{role: role, env: env}
		if role == "operator" {
			g.extras = pickExtras()
		}
		o.grants = append(o.grants, g)
	}
	if rng.IntN(2) == 0 {
		env := []string{"env-a", "env-b", "env-c", ""}[rng.IntN(4)]
		g := propGrant{team: true, role: roles[1+rng.IntN(3)], env: env}
		if g.role == "operator" {
			g.extras = pickExtras()
		}
		o.grants = append(o.grants, g)
	}
	o.instanceAdmin = rng.IntN(6) == 0
	return o
}

// randomScope draws a mode, an environment scope and, for Listed, a random
// subset of the four environments, the empty subset included.
func randomScope(rng *rand.Rand) rbac.TokenScope {
	s := rbac.TokenScope{ID: "tok", Mode: rbac.TokenModeRead, EnvScope: rbac.TokenEnvsAll}
	if rng.IntN(2) == 0 {
		s.Mode = rbac.TokenModeWrite
	}
	if rng.IntN(2) == 0 {
		s.EnvScope = rbac.TokenEnvsListed
		for _, e := range propEnvs {
			if rng.IntN(2) == 0 {
				s.Envs = append(s.Envs, e)
			}
		}
	}
	return s
}

// propStore is the one store a property test's cases share. storetest.New costs
// about 0.1 s under -race, so a store per seed would cost minutes; each case
// instead owns its rows through an owner ID of its own ("owner-<seed>"), so the
// cases stay independent of each other.
func propStore(t *testing.T) *fx {
	t.Helper()
	return newFx(t)
}

// propOwnerIn writes owner o into base's store under the user ID id (with the
// team "team-<id>" when a grant needs one) and returns an fx over the same store
// whose Checker decides against reg (the default registry when reg is nil).
func propOwnerIn(t *testing.T, base *fx, reg rbac.Registry, id string, o propOwner) *fx {
	t.Helper()
	f := &fx{s: base.s, c: rbac.NewChecker(base.s)}
	if reg != nil {
		f.c = rbac.NewChecker(base.s, rbac.WithRegistry(reg))
	}
	if o.instanceAdmin {
		f.instanceAdmin(t, id)
	} else {
		f.addUser(t, id)
	}
	team := "team-" + id
	teamMade := false
	for i, g := range o.grants {
		ptype, pid := "user", id
		if g.team {
			ptype, pid = "team", team
			if !teamMade {
				f.team(t, team, team, id)
				teamMade = true
			}
		}
		var env any
		if g.env != "" {
			env = g.env
		}
		aid := fmt.Sprintf("pa-%s-%d", id, i)
		f.exec(t, `INSERT INTO role_assignments (id, principal_type, principal_id, role_id, env_id, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
			aid, ptype, pid, g.role, env, i+1)
		for _, x := range g.extras {
			f.exec(t, `INSERT INTO assignment_extras (assignment_id, permission) VALUES (?, ?)`, aid, string(x))
		}
	}
	return f
}

// tokenOf is the principal of owner id with scope s.
func tokenOf(id string, s rbac.TokenScope) *rbac.Principal {
	p := user(id)
	s.Envs = slices.Clone(s.Envs)
	p.Token = &s
	return p
}

// seedOwner is the owner ID of a seed's case.
func seedOwner(seed uint64) string { return fmt.Sprintf("owner-%d", seed) }

func access(t *testing.T, f *fx, p *rbac.Principal) rbac.Access {
	t.Helper()
	a, err := f.c.Access(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// checkSubset asserts the token holds nothing its owner does not hold now, on
// every environment, through For, Check and EffectivePermissions, and no global
// permission at all. It returns how many (permission, environment) pairs the
// token holds.
func checkSubset(t *testing.T, f *fx, reg rbac.Registry, tok *rbac.Principal) int {
	t.Helper()
	ctx := context.Background()
	owner := access(t, f, user(tok.ID))
	got := access(t, f, tok)
	if got.InstanceAdmin {
		t.Error("the token's Access is an instance admin")
	}
	held := 0
	for _, e := range propCheckEnvs {
		te, oe := got.For(e), owner.For(e)
		// Check decides through EnvAccess and Allows; one EnvAccess call per
		// environment shows the hot path agrees with Access, without a store
		// read per permission.
		ce, err := f.c.EnvAccess(ctx, tok, e)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range reg {
			if p.Scope == rbac.ScopeGlobal {
				continue
			}
			allowed := te.Allows(p)
			if allowed && !oe.Allows(p) {
				t.Errorf("the token holds %s on %s, which its owner does not", p.Name, e)
			}
			if allowed {
				held++
			}
			if ce.Allows(p) != allowed {
				t.Errorf("EnvAccess(%s).Allows(%s) = %v, For says %v", e, p.Name, ce.Allows(p), allowed)
			}
		}
	}
	for _, p := range reg {
		if p.Scope == rbac.ScopeGlobal {
			if d := f.c.Check(ctx, tok, rbac.Requirement{Perm: p.Name, Scope: p.Scope}, ""); d.Allowed {
				t.Errorf("the token holds the global permission %s", p.Name)
			}
		}
	}
	global, perEnv, err := f.c.EffectivePermissions(ctx, tok)
	if err != nil {
		t.Fatal(err)
	}
	if len(global) != 0 {
		t.Errorf("EffectivePermissions global = %v, want none", global)
	}
	for k, list := range perEnv {
		oe := owner.For(k)
		for _, name := range list {
			if r, _ := reg.Lookup(name); !oe.Allows(r) {
				t.Errorf("EffectivePermissions lists %s on %s, which the owner does not hold", name, k)
			}
		}
	}
	return held
}

// checkReadOnly asserts a read token holds only Read-class permissions.
func checkReadOnly(t *testing.T, f *fx, reg rbac.Registry, tok *rbac.Principal) {
	t.Helper()
	got := access(t, f, tok)
	for _, e := range propCheckEnvs {
		ea := got.For(e)
		if ea.Role > rbac.RoleViewer {
			t.Errorf("a read token is %v on %s, above Viewer", ea.Role, e)
		}
		for _, p := range reg {
			if ea.Allows(p) && p.TokenClass != rbac.TokenRead {
				t.Errorf("a read token holds %s (class %s) on %s", p.Name, p.TokenClass, e)
			}
		}
	}
	_, perEnv, err := f.c.EffectivePermissions(context.Background(), tok)
	if err != nil {
		t.Fatal(err)
	}
	for k, list := range perEnv {
		for _, name := range list {
			if r, _ := reg.Lookup(name); r.TokenClass != rbac.TokenRead {
				t.Errorf("EffectivePermissions of a read token lists %s (class %s) on %s", name, r.TokenClass, k)
			}
		}
	}
}

// checkNothing asserts the principal holds nothing anywhere.
func checkNothing(t *testing.T, f *fx, reg rbac.Registry, tok *rbac.Principal) {
	t.Helper()
	got := access(t, f, tok)
	if got.InstanceAdmin {
		t.Error("InstanceAdmin is true")
	}
	for _, e := range propCheckEnvs {
		if ea := got.For(e); ea.Role != rbac.RoleNone {
			t.Errorf("For(%s) = %+v, want no access", e, ea)
		}
	}
	for _, p := range reg {
		if p.Scope == rbac.ScopeGlobal {
			if d := f.c.Check(context.Background(), tok, rbac.Requirement{Perm: p.Name, Scope: p.Scope}, ""); d.Allowed {
				t.Errorf("Check allowed the global permission %s", p.Name)
			}
		}
	}
	for _, e := range propCheckEnvs {
		if ea, err := f.c.EnvAccess(context.Background(), tok, e); err != nil || ea.Role != rbac.RoleNone {
			t.Errorf("EnvAccess(%s) = %+v, %v; want no access", e, ea, err)
		}
	}
	if d := f.c.Check(context.Background(), tok, rbac.Require(rbac.PermEnvironmentsRead), "env-a"); d.Allowed {
		t.Error("Check allowed environments.read on env-a")
	}
	global, perEnv, err := f.c.EffectivePermissions(context.Background(), tok)
	if err != nil || len(global) != 0 || len(perEnv) != 0 {
		t.Errorf("EffectivePermissions = %v, %v, %v; want nothing", global, perEnv, err)
	}
}

// expectedHolds is what the token should hold on env e given the owner's live
// access there now, by a rule written here: the environment is in the scope, the
// permission is environment-scoped and not an Extra, its class is one the mode
// allows, the owner holds it, and a read scope only reaches what a Viewer may.
func expectedHolds(owner rbac.EnvAccess, p rbac.Permission, s rbac.TokenScope, e string) bool {
	if s.EnvScope == rbac.TokenEnvsListed && (e == rbac.AllEnvironments || !slices.Contains(s.Envs, e)) {
		return false
	}
	if p.Scope != rbac.ScopeEnvironment || p.Extra || !owner.Allows(p) {
		return false
	}
	switch s.Mode {
	case rbac.TokenModeRead:
		return p.TokenClass == rbac.TokenRead && p.MinRole <= rbac.RoleViewer
	case rbac.TokenModeWrite:
		return p.TokenClass == rbac.TokenRead || p.TokenClass == rbac.TokenWrite
	}
	return false
}

// checkExact asserts the token holds exactly what expectedHolds says over the
// owner's access read now.
func checkExact(t *testing.T, f *fx, reg rbac.Registry, s rbac.TokenScope, tok *rbac.Principal, step string) {
	t.Helper()
	owner := access(t, f, user(tok.ID))
	got := access(t, f, tok)
	for _, e := range propCheckEnvs {
		te, oe := got.For(e), owner.For(e)
		for _, p := range reg {
			if want := expectedHolds(oe, p, s, e); te.Allows(p) != want {
				t.Errorf("%s: the token holds %s on %s = %v, want %v", step, p.Name, e, te.Allows(p), want)
			}
		}
	}
}

// requireSomeHeld fails the test when, over every seed, the token never held a
// thing: the subset property would then hold vacuously.
func requireSomeHeld(t *testing.T, held int) {
	t.Helper()
	if held == 0 {
		t.Error("no seed gave the token any permission: the property was checked vacuously")
	}
}

func TestTokenPropertyAccessIsASubsetOfTheOwners(t *testing.T) {
	base, held := propStore(t), 0
	for seed := uint64(1); seed <= propSeeds; seed++ {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			rng := propRNG(seed)
			reg := randomClasses(rng)
			owner := randomOwner(rng, reg)
			scope := randomScope(rng)
			f := propOwnerIn(t, base, reg, seedOwner(seed), owner)
			held += checkSubset(t, f, reg, tokenOf(seedOwner(seed), scope))
		})
	}
	requireSomeHeld(t, held)
}

func TestTokenPropertyReadScopeHoldsOnlyReadClass(t *testing.T) {
	base, held := propStore(t), 0
	for seed := uint64(1); seed <= propSeeds; seed++ {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			rng := propRNG(seed)
			reg := randomClasses(rng)
			owner := randomOwner(rng, reg)
			scope := randomScope(rng)
			scope.Mode = rbac.TokenModeRead
			f := propOwnerIn(t, base, reg, seedOwner(seed), owner)
			tok := tokenOf(seedOwner(seed), scope)
			checkReadOnly(t, f, reg, tok)
			held += checkSubset(t, f, reg, tok)
		})
	}
	requireSomeHeld(t, held)
}

// TestTokenPropertyWritesOffHoldsOnlyReadClass (phase 41 D-15): any write scope
// with write tokens off holds only Read-class permissions, and a subset of what
// the same scope in read mode holds with writes on.
func TestTokenPropertyWritesOffHoldsOnlyReadClass(t *testing.T) {
	base, held := propStore(t), 0
	for seed := uint64(1); seed <= propSeeds; seed++ {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			rng := propRNG(seed)
			reg := randomClasses(rng)
			owner := randomOwner(rng, reg)
			scope := randomScope(rng)
			scope.Mode = rbac.TokenModeWrite
			f := propOwnerIn(t, base, reg, seedOwner(seed), owner)
			var writes atomic.Bool // off
			off := &fx{s: f.s, c: rbac.NewChecker(f.s, rbac.WithRegistry(reg), rbac.WithTokenWrites(writes.Load))}

			tok := tokenOf(seedOwner(seed), scope)
			checkReadOnly(t, off, reg, tok)
			held += checkSubset(t, off, reg, tok)

			readScope := scope
			readScope.Mode = rbac.TokenModeRead
			readTok := tokenOf(seedOwner(seed), readScope)
			got, want := access(t, off, tok), access(t, f, readTok)
			for _, e := range propCheckEnvs {
				ge, we := got.For(e), want.For(e)
				for _, p := range reg {
					if ge.Allows(p) && !we.Allows(p) {
						t.Errorf("a write scope with writes off holds %s on %s, which the same scope in read mode does not", p.Name, e)
					}
				}
			}
			if tok.Token.Mode != rbac.TokenModeWrite {
				t.Errorf("the stored mode became %s", tok.Token.Mode)
			}
		})
	}
	requireSomeHeld(t, held)
}

func TestTokenPropertyEmptyListGrantsNothing(t *testing.T) {
	base := propStore(t)
	shapes := map[string]propOwner{
		"viewer on A": {grants: []propGrant{{role: "viewer", env: "env-a"}}},
		"operator on A with all extras": {grants: []propGrant{{role: "operator", env: "env-a",
			extras: []rbac.Perm{rbac.PermContainersExec, rbac.PermSecretsReveal, rbac.PermVolumesDelete}}}},
		"env admin on A":     {grants: []propGrant{{role: "admin", env: "env-a"}}},
		"team admin on B":    {grants: []propGrant{{team: true, role: "admin", env: "env-b"}}},
		"admin on every env": {grants: []propGrant{{role: "admin"}}},
		"instance admin":     {instanceAdmin: true},
	}
	n := 0
	for name, o := range shapes {
		n++
		id := fmt.Sprintf("shape-%d", n)
		t.Run(name, func(t *testing.T) {
			reg := tokenTestRegistry()
			f := propOwnerIn(t, base, reg, id, o)
			for _, mode := range []rbac.TokenMode{rbac.TokenModeRead, rbac.TokenModeWrite} {
				checkNothing(t, f, reg, tokenOf(id, rbac.TokenScope{ID: "tok", Mode: mode, EnvScope: rbac.TokenEnvsListed}))
				checkNothing(t, f, reg, tokenOf(id, rbac.TokenScope{ID: "tok", Mode: mode, EnvScope: rbac.TokenEnvsListed, Envs: []string{}}))
			}
		})
	}
	for seed := uint64(1); seed <= propSeeds; seed++ {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			rng := propRNG(seed)
			reg := randomClasses(rng)
			owner := randomOwner(rng, reg)
			scope := randomScope(rng)
			scope.EnvScope, scope.Envs = rbac.TokenEnvsListed, nil
			checkNothing(t, propOwnerIn(t, base, reg, seedOwner(seed), owner), reg, tokenOf(seedOwner(seed), scope))
		})
	}
}

func TestTokenPropertyMissingRowsFailClosed(t *testing.T) {
	ctx := context.Background()
	reg := tokenTestRegistry()
	write := func(envs ...string) rbac.TokenScope {
		s := rbac.TokenScope{ID: "tok", Mode: rbac.TokenModeWrite, EnvScope: rbac.TokenEnvsAll}
		if envs != nil {
			s.EnvScope, s.Envs = rbac.TokenEnvsListed, envs
		}
		return s
	}

	t.Run("an unknown owner", func(t *testing.T) {
		f := newFx(t, rbac.WithRegistry(reg))
		p := tokenOf("ghost", write())
		if a := access(t, f, p); a.Active {
			t.Error("a token whose owner has no row is active")
		}
		checkNothing(t, f, reg, p)
	})
	for name, stmt := range map[string]string{
		"a disabled owner":   `UPDATE users SET disabled = 1 WHERE id = ?`,
		"a tombstoned owner": `UPDATE users SET deleted_at = 5 WHERE id = ?`,
	} {
		t.Run(name, func(t *testing.T) {
			base := propStore(t)
			for _, ia := range []bool{false, true} {
				id := fmt.Sprintf("owner-%v", ia)
				f := propOwnerIn(t, base, reg, id, propOwner{instanceAdmin: ia, grants: []propGrant{{role: "admin"}}})
				f.exec(t, stmt, id)
				checkNothing(t, f, reg, tokenOf(id, write()))
				checkNothing(t, f, reg, tokenOf(id, write("env-a")))
			}
		})
	}
	t.Run("a listed environment the owner holds nothing on", func(t *testing.T) {
		f := propOwnerIn(t, propStore(t), reg, "owner", propOwner{grants: []propGrant{{role: "operator", env: "env-a"}}})
		checkNothing(t, f, reg, tokenOf("owner", write("env-b")))
	})
	t.Run("the only listed environment is deleted", func(t *testing.T) {
		f := propOwnerIn(t, propStore(t), reg, "owner", propOwner{grants: []propGrant{
			{role: "operator", env: "env-c", extras: []rbac.Perm{rbac.PermContainersExec}},
			{role: "viewer", env: "env-a"},
		}})
		tok := tokenOf("owner", write("env-c"))
		if r := access(t, f, tok).For("env-c").Role; r != rbac.RoleOperator {
			t.Fatalf("before the delete: For(env-c) = %v, want Operator", r)
		}
		// Environment removal removes the environment's grants (their extras
		// cascade); the api_token_envs cascade is 39-09's test.
		if _, err := f.s.Q.DeleteEnvironmentAssignments(ctx, sql.NullString{String: "env-c", Valid: true}); err != nil {
			t.Fatal(err)
		}
		checkNothing(t, f, reg, tok)
		// The owner still holds env-a: the list did not widen to it.
		if r := access(t, f, user("owner")).For("env-a").Role; r != rbac.RoleViewer {
			t.Fatalf("the owner's own access on env-a = %v, want Viewer", r)
		}
	})
}

func TestTokenPropertyNarrowsAtOnce(t *testing.T) {
	base := propStore(t)
	for seed := uint64(1); seed <= propSeeds; seed++ {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			rng := propRNG(seed)
			reg := randomClasses(rng)
			o := randomOwner(rng, reg)
			s := randomScope(rng)
			id := seedOwner(seed)
			f := propOwnerIn(t, base, reg, id, o)
			tok := tokenOf(id, s) // one principal value for every call

			checkExact(t, f, reg, s, tok, "as granted")
			f.exec(t, `UPDATE role_assignments SET role_id = 'viewer' WHERE principal_type = 'user' AND principal_id = ?`, id)
			f.exec(t, `UPDATE users SET instance_admin = 0 WHERE id = ?`, id)
			checkExact(t, f, reg, s, tok, "demoted")
			f.exec(t, `DELETE FROM role_assignments WHERE principal_type = 'user' AND principal_id = ?`, id)
			checkExact(t, f, reg, s, tok, "de-granted")
			f.exec(t, `UPDATE users SET disabled = 1 WHERE id = ?`, id)
			checkNothing(t, f, reg, tok)
			f.exec(t, `UPDATE users SET disabled = 0 WHERE id = ?`, id)
			checkExact(t, f, reg, s, tok, "re-enabled")
			f.exec(t, `UPDATE users SET deleted_at = 9 WHERE id = ?`, id)
			checkNothing(t, f, reg, tok)
		})
	}
}

func TestTokenPropertyDefaultRegistry(t *testing.T) {
	base := propStore(t)
	reg := rbac.DefaultRegistry()
	for seed := uint64(1); seed <= propSeeds; seed++ {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			rng := propRNG(seed)
			owner := randomOwner(rng, reg)
			scope := randomScope(rng)
			id := seedOwner(seed)
			f := propOwnerIn(t, base, nil, id, owner)
			checkSubset(t, f, reg, tokenOf(id, scope))
			scope.Mode = rbac.TokenModeRead
			checkReadOnly(t, f, reg, tokenOf(id, scope))
		})
	}
}
