// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"testing"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/store/storetest"
)

// pullTokenFixture is a store with the users and grants of the pull token tests: owner
// and other are Operators on env-a and env-b, viewer is a Viewer on both.
func pullTokenFixture(t *testing.T) PullsDeps {
	t.Helper()
	st := storetest.New(t)
	ctx := context.Background()
	n := 0
	for _, u := range [][2]string{{"owner", "operator"}, {"other", "operator"}, {"viewer", "viewer"}} {
		if _, err := st.Write.ExecContext(ctx,
			`INSERT INTO users (id, username, password_hash, created_at, updated_at, password_changed_at) VALUES (?, ?, 'x', 1, 1, 1)`, u[0], u[0]); err != nil {
			t.Fatal(err)
		}
		for _, env := range []string{"env-a", "env-b"} {
			n++
			if _, err := st.Write.ExecContext(ctx,
				`INSERT INTO role_assignments (id, principal_type, principal_id, role_id, env_id, created_at) VALUES (?, 'user', ?, ?, ?, ?)`,
				"ra-"+u[0]+"-"+env, u[0], u[1], env, n); err != nil {
				t.Fatal(err)
			}
		}
	}
	return PullsDeps{Checker: rbac.NewChecker(st)}
}

// pullPrincipal is the user id, carrying scope when it is non-nil.
func pullPrincipal(id string, scope *rbac.TokenScope) *rbac.Principal {
	return &rbac.Principal{Type: rbac.PrincipalUser, ID: id, Name: id, Token: scope}
}

// A job remembers who started it, not with which credential, so for a token ownership
// counts only where the token may see the job's environment (phase 39 gap G2). The
// session of the user who started the pull is unchanged.
func TestPullsOwnerSeesOnlyEnvironmentsTheTokenMaySee(t *testing.T) {
	t.Parallel()
	d := pullTokenFixture(t)
	job := jobs.Job{ID: "job-1", Kind: pullJobKind, Owner: "user:owner", EnvID: "env-b"}
	for _, tc := range []struct {
		name string
		p    *rbac.Principal
		want bool
	}{
		{"the owner's session", pullPrincipal("owner", nil), true},
		{"a token over all environments", pullPrincipal("owner", &rbac.TokenScope{ID: "t-all", Mode: rbac.TokenModeRead, EnvScope: rbac.TokenEnvsAll}), true},
		{"a token listing env-a", pullPrincipal("owner", &rbac.TokenScope{ID: "t-a", Mode: rbac.TokenModeRead, EnvScope: rbac.TokenEnvsListed, Envs: []string{"env-a"}}), false},
		{"a token listing no environment", pullPrincipal("owner", &rbac.TokenScope{ID: "t-none", Mode: rbac.TokenModeRead, EnvScope: rbac.TokenEnvsListed}), false},
		{"a token with no mode", pullPrincipal("owner", &rbac.TokenScope{ID: "t-zero", EnvScope: rbac.TokenEnvsAll}), false},
		{"another user's session", pullPrincipal("other", nil), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			if got := d.ownerSees(ctx, tc.p, job); got != tc.want {
				t.Errorf("ownerSees = %v, want %v", got, tc.want)
			}
			if got := d.pullVisible(ctx, tc.p, job); got != tc.want {
				t.Errorf("pullVisible = %v, want %v", got, tc.want)
			}
		})
	}
}

// A token cancels a pull only where it holds images.pull after narrowing, whoever started
// the pull: ownership alone would let a token stop its owner's pulls in environments
// outside its scope (phase 39 gap G2). The session of the user who started it may cancel,
// as before.
func TestPullsTokenCancelNeedsImagesPullOnTheEnvironment(t *testing.T) {
	t.Parallel()
	d := pullTokenFixture(t)
	write := func(id string, env rbac.TokenEnvScope, envs ...string) *rbac.TokenScope {
		return &rbac.TokenScope{ID: id, Mode: rbac.TokenModeWrite, EnvScope: env, Envs: envs}
	}
	for _, tc := range []struct {
		name  string
		owner string
		p     *rbac.Principal
		want  bool
	}{
		{"the owner's session", "owner", pullPrincipal("owner", nil), true},
		{"an Operator owner's write token over all environments", "owner", pullPrincipal("owner", write("t-all", rbac.TokenEnvsAll)), true},
		{"a write token listing env-a", "owner", pullPrincipal("owner", write("t-a", rbac.TokenEnvsListed, "env-a")), false},
		{"a Viewer owner's write token", "viewer", pullPrincipal("viewer", write("t-viewer", rbac.TokenEnvsAll)), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := jobs.Job{ID: "job-1", Kind: pullJobKind, Owner: "user:" + tc.owner, EnvID: "env-b"}
			if got := d.mayCancel(context.Background(), tc.p, job); got != tc.want {
				t.Errorf("mayCancel = %v, want %v", got, tc.want)
			}
		})
	}
}
