// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"testing"

	"github.com/ianglennon/tierplan/internal/acme"
	"github.com/ianglennon/tierplan/internal/ingresscert"
	"github.com/ianglennon/tierplan/internal/ingressdeploy"
	"github.com/ianglennon/tierplan/internal/janitor"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/internal/updates"
	"github.com/ianglennon/tierplan/internal/vulnscan"
)

// jobsVisibilityFixture is a store with the users and grants of the visibility matrix: owner and other are
// Operators, viewer a Viewer and envadmin an Env Admin on env-a and env-b, and outsider holds no role.
func jobsVisibilityFixture(t *testing.T) JobsDeps {
	t.Helper()
	st := storetest.New(t)
	ctx := context.Background()
	n := 0
	for _, u := range [][2]string{{"owner", "operator"}, {"other", "operator"}, {"viewer", "viewer"}, {"envadmin", "admin"}, {"outsider", ""}} {
		if _, err := st.Write.ExecContext(ctx,
			`INSERT INTO users (id, username, password_hash, created_at, updated_at, password_changed_at) VALUES (?, ?, 'x', 1, 1, 1)`, u[0], u[0]); err != nil {
			t.Fatal(err)
		}
		if u[1] == "" {
			continue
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
	return JobsDeps{Checker: rbac.NewChecker(st)}
}

// servedJobKinds is one kind of every family the route serves, by the Go names the code starts them with, so a renamed
// kind breaks the build and not the meaning.
var servedJobKinds = []string{
	pullJobKind, stackDeployJobKind, stackRemoveJobKind, stackStopJobKind, stackStartJobKind, serviceJobKind,
	updates.JobKind, vulnscan.JobKind, janitor.JobKind,
	ingressdeploy.JobKindEnable, ingressdeploy.JobKindEnsure, ingressdeploy.JobKindVIPChange,
}

func readToken(id string, env rbac.TokenEnvScope, envs ...string) *rbac.TokenScope {
	return &rbac.TokenScope{ID: id, Mode: rbac.TokenModeRead, EnvScope: env, Envs: envs}
}

// Anyone who can see the job's environment reads every served kind there, whoever started it (D-31); a token must still
// reach the environment after narrowing, its owner's jobs included (D-08 step 2); env-less and unserved kinds are shown
// to nobody, owner included (D-08 step 1); a session owner keeps their own job after losing the environment (D-23).
func TestJobVisibilityFollowsEnvironmentAccess(t *testing.T) {
	t.Parallel()
	d := jobsVisibilityFixture(t)
	ctx := context.Background()

	check := func(t *testing.T, job jobs.Job, want map[string][2]bool, callers map[string]*rbac.Principal) {
		t.Helper()
		for name, p := range callers {
			vis, own, _ := jobVisible(ctx, d, p, job)
			w, ok := want[name]
			if !ok {
				t.Fatalf("no expectation for %s", name)
			}
			if vis != w[0] || own != w[1] {
				t.Errorf("%s reading a %s job of %s: visible=%v owner=%v, want visible=%v owner=%v", name, job.Kind, job.Owner, vis, own, w[0], w[1])
			}
		}
	}
	callers := map[string]*rbac.Principal{
		"owner session":             pullPrincipal("owner", nil),
		"owner all-env token":       pullPrincipal("owner", readToken("t-own-all", rbac.TokenEnvsAll)),
		"owner env-a token":         pullPrincipal("owner", readToken("t-own-a", rbac.TokenEnvsListed, "env-a")),
		"other session":             pullPrincipal("other", nil),
		"viewer session":            pullPrincipal("viewer", nil),
		"viewer all-env token":      pullPrincipal("viewer", readToken("t-v-all", rbac.TokenEnvsAll)),
		"viewer env-a token":        pullPrincipal("viewer", readToken("t-v-a", rbac.TokenEnvsListed, "env-a")),
		"envadmin session":          pullPrincipal("envadmin", nil),
		"outsider session":          pullPrincipal("outsider", nil),
		"outsider all-env token":    pullPrincipal("outsider", readToken("t-out-all", rbac.TokenEnvsAll)),
		"owner token with no scope": pullPrincipal("owner", readToken("t-none", rbac.TokenEnvsListed)),
	}

	// A served kind of user:owner in env-b: the owner sees it as owner, every reader of env-b sees it, nobody else does.
	served := map[string][2]bool{
		"owner session":             {true, true},
		"owner all-env token":       {true, true},
		"owner env-a token":         {false, false},
		"other session":             {true, false},
		"viewer session":            {true, false},
		"viewer all-env token":      {true, false},
		"viewer env-a token":        {false, false},
		"envadmin session":          {true, false},
		"outsider session":          {false, false},
		"outsider all-env token":    {false, false},
		"owner token with no scope": {false, false},
	}
	for _, kind := range servedJobKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			check(t, jobs.Job{ID: "job-1", Kind: kind, Owner: "user:owner", EnvID: "env-b"}, served, callers)
		})
	}

	// The certificate manager's run: Owner system:ingress, so nobody sees it as owner, and anyone who reads env-b sees it.
	t.Run(ingresscert.JobKind, func(t *testing.T) {
		t.Parallel()
		cert := map[string][2]bool{}
		for name, w := range served {
			cert[name] = [2]bool{w[0], false}
		}
		check(t, jobs.Job{ID: "job-cert", Kind: ingresscert.JobKind, Owner: ingresscert.JobOwner, EnvID: "env-b"}, cert, callers)
	})

	// Kinds that are not served, a job with no environment and a kind the table does not know: nobody, owner included.
	none := map[string][2]bool{}
	for name := range callers {
		none[name] = [2]bool{false, false}
	}
	for _, job := range []jobs.Job{
		{ID: "job-acme", Kind: acme.JobKind, Owner: "user:owner", EnvID: "env-b"},
		{ID: "job-restore", Kind: jobRestoreKind, Owner: "user:owner", EnvID: "env-b"},
		{ID: "job-noenv", Kind: pullJobKind, Owner: "user:owner", EnvID: ""},
		{ID: "job-unknown", Kind: "something_new", Owner: "user:owner", EnvID: "env-b"},
	} {
		t.Run("hidden "+job.ID, func(t *testing.T) {
			t.Parallel()
			check(t, job, none, callers)
		})
	}

	// D-23: a session owner who holds no role on the environment still reads their own job; a token of that owner does not.
	t.Run("session owner after losing the environment", func(t *testing.T) {
		t.Parallel()
		job := jobs.Job{ID: "job-out", Kind: pullJobKind, Owner: "user:outsider", EnvID: "env-b"}
		check(t, job, map[string][2]bool{
			"outsider session":       {true, true},
			"outsider all-env token": {false, false},
		}, map[string]*rbac.Principal{
			"outsider session":       pullPrincipal("outsider", nil),
			"outsider all-env token": pullPrincipal("outsider", readToken("t-out-all", rbac.TokenEnvsAll)),
		})
	})
}

// The per-kind routes keep their own, narrower rules (D-06), so the unified route shows a Viewer a pull and a service change that
// the per-kind routes hide from that Viewer. D-31 accepts the difference (threat T-43-31); this pins it so a change to either side
// is noticed. It is the only place this plan calls a per-kind visibility function.
func TestJobVisibilityShowsWhatAKindRouteHides(t *testing.T) {
	t.Parallel()
	d := jobsVisibilityFixture(t)
	ctx := context.Background()
	viewer := pullPrincipal("viewer", nil)

	pull := jobs.Job{ID: "job-pull", Kind: pullJobKind, Owner: "user:owner", EnvID: "env-b"}
	if vis, _, _ := jobVisible(ctx, d, viewer, pull); !vis {
		t.Error("the unified route hides another user's pull from a Viewer of its environment, want it shown (D-31)")
	}
	if (PullsDeps{Checker: d.Checker}).pullVisible(ctx, viewer, pull) {
		t.Error("the pull route shows another user's pull to a Viewer, want it hidden (D-06)")
	}

	svc := jobs.Job{ID: "job-svc", Kind: serviceJobKind, Owner: "user:owner", EnvID: "env-b"}
	if vis, _, _ := jobVisible(ctx, d, viewer, svc); !vis {
		t.Error("the unified route hides another user's service change from a Viewer of its environment, want it shown (D-31)")
	}
	if serviceJobVisible(ctx, ServicesDeps{Checker: d.Checker}, viewer, "env-b", svc) {
		t.Error("the service route shows another user's service change to a Viewer, want it hidden (D-06)")
	}
}
