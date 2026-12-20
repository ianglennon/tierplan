// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package auth

import (
	"database/sql"
	"slices"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/rbac"
)

// TestScopeOf: every stored (mode, env_scope) pair maps to exactly its rbac scope,
// and a string this build does not know is refused (fail closed). The table's CHECK
// constraints forbid unknown strings, so those rows can only be tested here.
func TestScopeOf(t *testing.T) {
	cases := []struct {
		name     string
		mode     string
		envScope string
		envs     []string
		wantOK   bool
		want     rbac.TokenScope
	}{
		{name: "read all", mode: "read", envScope: "all", wantOK: true,
			want: rbac.TokenScope{ID: "tok", Mode: rbac.TokenModeRead, EnvScope: rbac.TokenEnvsAll}},
		{name: "write all", mode: "write", envScope: "all", wantOK: true,
			want: rbac.TokenScope{ID: "tok", Mode: rbac.TokenModeWrite, EnvScope: rbac.TokenEnvsAll}},
		{name: "read listed with envs", mode: "read", envScope: "listed", envs: []string{"a", "b"}, wantOK: true,
			want: rbac.TokenScope{ID: "tok", Mode: rbac.TokenModeRead, EnvScope: rbac.TokenEnvsListed, Envs: []string{"a", "b"}}},
		{name: "write listed with no envs", mode: "write", envScope: "listed", wantOK: true,
			want: rbac.TokenScope{ID: "tok", Mode: rbac.TokenModeWrite, EnvScope: rbac.TokenEnvsListed, Envs: []string{}}},
		{name: "mode admin", mode: "admin", envScope: "all"},
		{name: "mode empty", mode: "", envScope: "all"},
		{name: "env scope some", mode: "read", envScope: "some"},
		{name: "env scope empty", mode: "write", envScope: ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			state := tokenState{ID: "tok", Mode: c.mode, EnvScope: c.envScope}
			got, ok := scopeOf(state, c.envs)
			if ok != c.wantOK {
				t.Fatalf("scopeOf ok = %v, want %v", ok, c.wantOK)
			}
			if !ok {
				if got != nil {
					t.Fatalf("scopeOf = %+v for an unknown scope, want nil", got)
				}
			} else if got.ID != c.want.ID || got.Mode != c.want.Mode || got.EnvScope != c.want.EnvScope ||
				got.Envs == nil != (c.want.Envs == nil) || !slices.Equal(got.Envs, c.want.Envs) {
				t.Fatalf("scopeOf = %+v, want %+v", got, c.want)
			}

			b := NewBearer(nil, BearerOptions{Now: func() time.Time { return time.Unix(1000, 0) }})
			want := ""
			if !c.wantOK {
				want = ReasonUnsupportedScope
			}
			if got := b.refusal(state); got != want {
				t.Fatalf("refusal = %q, want %q", got, want)
			}
		})
	}

	t.Run("a listed scope does not share the caller's slice", func(t *testing.T) {
		envs := []string{"a"}
		got, ok := scopeOf(tokenState{ID: "tok", Mode: "read", EnvScope: "listed"}, envs)
		if !ok {
			t.Fatal("scopeOf refused read/listed")
		}
		envs[0] = "x"
		if got.Envs[0] != "a" {
			t.Fatalf("scope Envs changed with the caller's slice: %v", got.Envs)
		}
	})

	t.Run("refusal order is unchanged", func(t *testing.T) {
		b := NewBearer(nil, BearerOptions{Now: func() time.Time { return time.Unix(1000, 0) }})
		past := int64(time.Unix(500, 0).UnixNano())
		cases := []struct {
			name  string
			state tokenState
			want  string
		}{
			{"revoked beats expired", tokenState{Mode: "bogus", EnvScope: "all", RevokedAt: nullInt(1), ExpiresAt: nullInt(past)}, ReasonTokenRevoked},
			{"expired beats disabled", tokenState{Mode: "bogus", EnvScope: "all", ExpiresAt: nullInt(past), Disabled: 1}, ReasonTokenExpired},
			{"disabled beats scope", tokenState{Mode: "bogus", EnvScope: "all", Disabled: 1}, ReasonOwnerDisabled},
			{"scope last", tokenState{Mode: "bogus", EnvScope: "all"}, ReasonUnsupportedScope},
		}
		for _, c := range cases {
			if got := b.refusal(c.state); got != c.want {
				t.Errorf("%s: refusal = %q, want %q", c.name, got, c.want)
			}
		}
	})
}

func nullInt(v int64) sql.NullInt64 { return sql.NullInt64{Int64: v, Valid: true} }
