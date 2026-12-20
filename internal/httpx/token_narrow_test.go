// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package httpx

import (
	"net/http"
	"testing"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/rbac"
)

// readClassedRegistry is a copy of the default registry with environments.read
// classed Read, so a token passes the token gate on a route that requires it and
// what is under test is the narrowing behind the gate, not the class.
func readClassedRegistry() rbac.Registry {
	reg := rbac.DefaultRegistry()
	for i := range reg {
		if reg[i].Name == rbac.PermEnvironmentsRead {
			reg[i].TokenClass = rbac.TokenRead
		}
	}
	return reg
}

// narrowRouter is a router over the token fixture's store whose Checker decides
// against readClassedRegistry, with tokenAuth and the fixture's auditor.
func narrowRouter(f *fixture, auth Authenticator) *Router {
	return New(Options{
		Checker:       rbac.NewChecker(f.s, rbac.WithRegistry(readClassedRegistry())),
		Authenticator: auth,
		EnvResolver:   fakeEnvs{"env-on": {ID: "env-on", Name: "On", Enabled: true}},
		Auditor:       f.audit,
		PublicOrigin:  func() string { return publicOrigin },
	})
}

// TestTokenInstanceAdminGateRefusesAnInstanceAdminsToken: InstanceAdminGate reads
// Checker.Access, which is narrowed, so an instance admin's token is refused with
// the gate's own problem type and audited, while the session passes (D-09).
func TestTokenInstanceAdminGateRefusesAnInstanceAdminsToken(t *testing.T) {
	const ptype = "instance_admin_required"
	f := newTokenFixture(t, nil)
	r := narrowRouter(f, tokenAuth{})
	Register(r, huma.Operation{
		OperationID: "instanceWide", Method: http.MethodGet, Path: "/api/env/{envId}/instance-wide",
		Middlewares: huma.Middlewares{r.InstanceAdminGate(ptype, "Only an instance admin may do this.")},
	}, rbac.Require(rbac.PermEnvironmentsRead), echoEnv)
	h := r.Handler()

	if rec := do(h, http.MethodGet, "/api/env/env-on/instance-wide", as("admin-user")); rec.Code != http.StatusOK {
		t.Fatalf("the session: status %d, want 200: %s", rec.Code, rec.Body)
	}
	for _, mode := range []string{"read", "write"} {
		rec := do(h, http.MethodGet, "/api/env/env-on/instance-wide", as("admin-user"), withToken(mode))
		if rec.Code != http.StatusForbidden || problemType(t, rec) != ptype {
			t.Fatalf("%s token: status %d type %q, want 403 %q: %s", mode, rec.Code, problemType(t, rec), ptype, rec.Body)
		}
	}
	got := f.audit.all()
	if len(got) != 2 {
		t.Fatalf("audit entries = %d (%+v), want one per token refusal", len(got), got)
	}
	for _, e := range got {
		if e.Action != audit.ActionPermissionDenied || e.Reason != ptype || e.Actor.ID != "admin-user" {
			t.Errorf("audit = %+v, want permission.denied reason %q by admin-user", e, ptype)
		}
	}
}

// TestTokenStillAuthorizedNarrowsOnEveryCall: a long-lived route opened by an Env
// Admin's write token re-reads the owner on every recheck, so removing the
// owner's grant or disabling the owner ends it at the next call (D-05, D-15). The
// closure is called directly from the handler; no timer is involved.
func TestTokenStillAuthorizedNarrowsOnEveryCall(t *testing.T) {
	f := newTokenFixture(t, nil)
	f.addUser(t, "envadmin")
	f.grant(t, "envadmin", "admin", "env-on")
	r := narrowRouter(f, tokenAuth{})
	exec := func(q string) {
		if _, err := f.s.Write.Exec(q); err != nil {
			t.Error(q, err)
		}
	}
	var got []bool
	r.Guarded(http.MethodGet, "/api/env/{envId}/stream", rbac.Require(rbac.PermEnvironmentsRead),
		http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			ctx := req.Context()
			if p := PrincipalFrom(ctx); p == nil || p.Token == nil || p.Token.Mode != rbac.TokenModeWrite {
				t.Errorf("principal = %+v, want a write token", p)
			}
			got = append(got, StillAuthorized(ctx))
			exec(`DELETE FROM role_assignments WHERE principal_id = 'envadmin'`)
			got = append(got, StillAuthorized(ctx))
			exec(`INSERT INTO role_assignments (id, principal_type, principal_id, role_id, env_id, created_at)
VALUES ('ra-again', 'user', 'envadmin', 'admin', 'env-on', 2)`)
			got = append(got, StillAuthorized(ctx))
			exec(`UPDATE users SET disabled = 1 WHERE id = 'envadmin'`)
			got = append(got, StillAuthorized(ctx))
			_, _ = w.Write([]byte("stream"))
		}))
	rec := do(r.Handler(), http.MethodGet, "/api/env/env-on/stream", as("envadmin"), withToken("write"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200: %s", rec.Code, rec.Body)
	}
	want := []bool{true, false, true, false}
	if len(got) != len(want) {
		t.Fatalf("StillAuthorized = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("StillAuthorized = %v, want %v (granted, de-granted, re-granted, disabled)", got, want)
		}
	}
}
