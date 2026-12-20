// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rbac_test

import (
	"context"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/ianglennon/tierplan/internal/rbac"
)

// The write-tokens-off rule (phase 41 D-15): while the injected flag reports off,
// a stored write scope acts as a read scope, and the token gate refuses it with
// api_writes_disabled wherever only a write scope would have passed. The flag is
// an atomic.Bool whose Load is injected and flipped between calls on one Checker,
// never rebuilt, so every row also proves the value is read live.

// writesRoutes are the route classes the verdict is judged on, built from the
// default registry: environments.read is Read, containers.control is Write and
// environments.configure is Never (so no ReadSafe entry is involved, D-04).
func writesRoutes() map[string]rbac.Requirement {
	return map[string]rbac.Requirement{
		"read":         rbac.Require(rbac.PermEnvironmentsRead),
		"write":        rbac.Require(rbac.PermContainersControl),
		"never":        rbac.Require(rbac.PermEnvironmentsConfigure),
		"session-only": rbac.SelfServiceSessionOnly,
		"public":       rbac.Public,
	}
}

var writesMethods = []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodDelete}

func storedScope(mode rbac.TokenMode) *rbac.TokenScope {
	return &rbac.TokenScope{ID: "tok", Mode: mode, EnvScope: rbac.TokenEnvsAll}
}

// TestTokenWrites pins the verdict table and the Access narrowing of the rule.
func TestTokenWrites(t *testing.T) {
	reg := rbac.DefaultRegistry()

	t.Run("verdict", func(t *testing.T) {
		var flag atomic.Bool
		on := rbac.NewChecker(nil, rbac.WithTokenWrites(flag.Load))
		unset := rbac.NewChecker(nil)
		for name, need := range writesRoutes() {
			class, err := reg.TokenRouteClass(need)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			for _, method := range writesMethods {
				for _, mode := range []rbac.TokenMode{rbac.TokenModeRead, rbac.TokenModeWrite} {
					p := tokenOf("owner", *storedScope(mode))
					static := rbac.TokenVerdict(class, false, method, p.Token)

					flag.Store(true)
					if got := on.TokenVerdict(p, need, method); got != static {
						t.Errorf("%s %s %s, flag on: %q, want the static %q", name, method, mode, got, static)
					}
					if got := unset.TokenVerdict(p, need, method); got != static {
						t.Errorf("%s %s %s, flag unset: %q, want the static %q", name, method, mode, got, static)
					}

					flag.Store(false)
					want := static
					if mode == rbac.TokenModeWrite && static == "" &&
						rbac.TokenVerdict(class, false, method, storedScope(rbac.TokenModeRead)) == rbac.TokenReadOnly {
						want = rbac.TokenWritesDisabled
					}
					if got := on.TokenVerdict(p, need, method); got != want {
						t.Errorf("%s %s %s, flag off: %q, want %q", name, method, mode, got, want)
					}
					// The unset Checker has no flag to read: it is unchanged.
					if got := unset.TokenVerdict(p, need, method); got != static {
						t.Errorf("%s %s %s, flag unset: %q, want the static %q", name, method, mode, got, static)
					}
				}
			}
		}
	})

	t.Run("verdict, literal rows with the flag off", func(t *testing.T) {
		var flag atomic.Bool // zero value: off
		c := rbac.NewChecker(nil, rbac.WithTokenWrites(flag.Load))
		rows := []struct {
			route, method, mode, want string
		}{
			{"write", http.MethodPost, "write", rbac.TokenWritesDisabled},
			{"write", http.MethodGet, "write", rbac.TokenWritesDisabled},
			{"write", http.MethodPost, "read", rbac.TokenReadOnly},
			{"read", http.MethodGet, "write", ""},
			{"read", http.MethodHead, "write", ""},
			{"read", http.MethodPost, "write", rbac.TokenWritesDisabled},
			{"read", http.MethodDelete, "write", rbac.TokenWritesDisabled},
			{"read", http.MethodPost, "read", rbac.TokenReadOnly},
			{"session-only", http.MethodPost, "write", rbac.TokenSessionRequired},
			{"never", http.MethodGet, "write", rbac.TokenNotPermitted},
			{"public", http.MethodPost, "write", ""},
		}
		routes := writesRoutes()
		for _, r := range rows {
			mode := rbac.TokenModeRead
			if r.mode == "write" {
				mode = rbac.TokenModeWrite
			}
			if got := c.TokenVerdict(tokenOf("owner", *storedScope(mode)), routes[r.route], r.method); got != r.want {
				t.Errorf("%s %s with a stored %s token: %q, want %q", r.route, r.method, r.mode, got, r.want)
			}
		}
		if got := c.TokenVerdict(user("owner"), routes["write"], http.MethodPost); got != "" {
			t.Errorf("a session: %q, want none", got)
		}
		if got := c.TokenVerdict(nil, routes["write"], http.MethodPost); got != "" {
			t.Errorf("no principal: %q, want none", got)
		}
	})

	t.Run("access is narrowed by the effective scope", func(t *testing.T) {
		ctx := context.Background()
		var flag atomic.Bool
		flag.Store(true)
		f := newFx(t, rbac.WithTokenWrites(flag.Load))
		f.addUser(t, "op")
		f.assign(t, "user", "op", "operator", "env-a")
		f.assign(t, "user", "op", "operator", "env-b")
		tok := tokenOf("op", *storedScope(rbac.TokenModeWrite))

		holds := func(step string, wantWrite bool) {
			t.Helper()
			a, err := f.c.Access(ctx, tok)
			if err != nil {
				t.Fatal(err)
			}
			for _, env := range []string{"env-a", "env-b"} {
				ea := a.For(env)
				anyWrite := false
				for _, p := range reg {
					if ea.Allows(p) && p.TokenClass == rbac.TokenWrite {
						anyWrite = true
					}
					if ea.Allows(p) && p.TokenClass != rbac.TokenRead && p.TokenClass != rbac.TokenWrite {
						t.Errorf("%s: holds %s (class %s) on %s", step, p.Name, p.TokenClass, env)
					}
				}
				if anyWrite != wantWrite {
					t.Errorf("%s: holds a Write-class permission on %s = %v, want %v", step, env, anyWrite, wantWrite)
				}
				if got := f.c.Check(ctx, tok, rbac.Require(rbac.PermContainersControl), env).Allowed; got != wantWrite {
					t.Errorf("%s: Check containers.control on %s = %v, want %v", step, env, got, wantWrite)
				}
				if !f.c.Check(ctx, tok, rbac.Require(rbac.PermContainersRead), env).Allowed {
					t.Errorf("%s: Check containers.read on %s denied, a Read-class permission", step, env)
				}
				ce, err := f.c.EnvAccess(ctx, tok, env)
				if err != nil {
					t.Fatal(err)
				}
				if got := ce.Allows(mustPerm(t, reg, rbac.PermContainersControl)); got != wantWrite {
					t.Errorf("%s: EnvAccess containers.control on %s = %v, want %v", step, env, got, wantWrite)
				}
			}
			_, perEnv, err := f.c.EffectivePermissions(ctx, tok)
			if err != nil {
				t.Fatal(err)
			}
			listed := false
			for _, list := range perEnv {
				for _, name := range list {
					if r, _ := reg.Lookup(name); r.TokenClass == rbac.TokenWrite {
						listed = true
					}
				}
			}
			if listed != wantWrite {
				t.Errorf("%s: EffectivePermissions lists a Write-class permission = %v, want %v", step, listed, wantWrite)
			}
		}

		holds("writes on", true)
		flag.Store(false)
		holds("writes off", false)
		flag.Store(true)
		holds("writes back on", true)
		if tok.Token.Mode != rbac.TokenModeWrite {
			t.Errorf("the principal's stored mode is %s, want write", tok.Token.Mode)
		}
	})

	t.Run("the read class stays reachable with writes off", func(t *testing.T) {
		var flag atomic.Bool // off
		c := rbac.NewChecker(nil, rbac.WithTokenWrites(flag.Load))
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			if got := c.TokenVerdict(tokenOf("o", *storedScope(rbac.TokenModeWrite)), rbac.Require(rbac.PermEnvironmentsRead), method); got != "" {
				t.Errorf("%s on a Read route: %q, want it let through", method, got)
			}
		}
	})

	t.Run("stored scope untouched", func(t *testing.T) {
		ctx := context.Background()
		var flag atomic.Bool
		f := newFx(t, rbac.WithTokenWrites(flag.Load))
		f.addUser(t, "op")
		f.assign(t, "user", "op", "operator", "env-a")
		scope := rbac.TokenScope{ID: "tok", Mode: rbac.TokenModeWrite, EnvScope: rbac.TokenEnvsListed, Envs: []string{"env-a"}}
		tok := tokenOf("op", scope)
		before := *tok.Token
		before.Envs = slices.Clone(tok.Token.Envs)
		for range 2 {
			_, _ = f.c.Access(ctx, tok)
			_ = f.c.TokenVerdict(tok, rbac.Require(rbac.PermContainersControl), http.MethodPost)
			_ = f.c.Check(ctx, tok, rbac.Require(rbac.PermContainersControl), "env-a")
			_, _, _ = f.c.EffectivePermissions(ctx, tok)
			flag.Store(!flag.Load())
		}
		if tok.Token.Mode != before.Mode || tok.Token.EnvScope != before.EnvScope || tok.Token.ID != before.ID ||
			!slices.Equal(tok.Token.Envs, before.Envs) {
			t.Errorf("the stored scope changed: %+v, was %+v", *tok.Token, before)
		}
	})

	t.Run("listed stays listed", func(t *testing.T) {
		ctx := context.Background()
		var flag atomic.Bool // off
		f := newFx(t, rbac.WithTokenWrites(flag.Load))
		f.addUser(t, "op")
		f.assign(t, "user", "op", "operator", "env-a")
		f.assign(t, "user", "op", "operator", "env-b")
		tok := tokenOf("op", rbac.TokenScope{ID: "tok", Mode: rbac.TokenModeWrite, EnvScope: rbac.TokenEnvsListed, Envs: []string{"env-a"}})
		a, err := f.c.Access(ctx, tok)
		if err != nil {
			t.Fatal(err)
		}
		if ea := a.For("env-a"); ea.Role != rbac.RoleViewer {
			t.Errorf("listed env-a with writes off = %v, want Viewer (a read scope)", ea.Role)
		}
		if ea := a.For("env-b"); ea.Role != rbac.RoleNone {
			t.Errorf("unlisted env-b with writes off = %v, want none", ea.Role)
		}
		if got := a.Token(); got == nil || got.Mode != rbac.TokenModeRead || got.EnvScope != rbac.TokenEnvsListed || !slices.Equal(got.Envs, []string{"env-a"}) {
			t.Errorf("Access.Token() = %+v, want a read/listed scope over env-a", got)
		}
	})
}

func mustPerm(t *testing.T, reg rbac.Registry, name rbac.Perm) rbac.Permission {
	t.Helper()
	p, ok := reg.Lookup(name)
	if !ok {
		t.Fatalf("%s is not in the registry", name)
	}
	return p
}
