// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package httpx

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/rbac"
)

// testTokenHeader is the header tokenAuth reads a token mode from. It is this
// file's own: httpx tests cannot import servertest.
const testTokenHeader = "X-Test-Token"

// tokenAuth is fakeAuth that adds a token scope to the principal when the request
// carries testTokenHeader: "read" or "write" give that mode over every
// environment; any other value gives a scope with an invalid mode.
type tokenAuth struct{ fakeAuth }

func (a tokenAuth) Authenticate(r *http.Request) (*rbac.Principal, error) {
	p, err := a.fakeAuth.Authenticate(r)
	mode := r.Header.Get(testTokenHeader)
	if err != nil || p == nil || mode == "" {
		return p, err
	}
	scope := &rbac.TokenScope{ID: "tok", EnvScope: rbac.TokenEnvsAll}
	switch mode {
	case "read":
		scope.Mode = rbac.TokenModeRead
	case "write":
		scope.Mode = rbac.TokenModeWrite
	}
	p.Token = scope
	return p, nil
}

// Recheck implements SessionRechecker: the fake's principals never expire, and a
// token principal needs an Authenticator that can recheck to hold a stream open
// (review WR-03).
func (tokenAuth) Recheck(context.Context, *rbac.Principal) (bool, error) { return true, nil }

func withToken(mode string) func(*http.Request) { return header(testTokenHeader, mode) }

// newTokenFixture is the policy fixture with tokenAuth, a third, enabled
// environment the viewer has no grant on, and a viewer granted environment
// "env-on" only.
func newTokenFixture(t *testing.T, tweak func(*Options)) *fixture {
	t.Helper()
	f := newFixture(t, func(o *Options) {
		o.Authenticator = tokenAuth{}
		o.EnvResolver = fakeEnvs{
			"env-on":    {ID: "env-on", Name: "On", Enabled: true},
			"env-off":   {ID: "env-off", Name: "Off", Enabled: false},
			"env-other": {ID: "env-other", Name: "Other", Enabled: true},
		}
		if tweak != nil {
			tweak(o)
		}
	})
	f.addUser(t, "viewer")
	f.grant(t, "viewer", "viewer", "env-on")
	Register(f.r, huma.Operation{OperationID: "changePassword", Method: http.MethodPost, Path: "/api/me/password"},
		rbac.SelfServiceSessionOnly, echo)
	// The summary again, refused to every token: environments.read is Read, so
	// the placement test needs a route whose class is Never on a permission the
	// viewer holds.
	Register(f.r, huma.Operation{OperationID: "envSummaryNoTokens", Method: http.MethodGet, Path: "/api/env/{envId}/summary-no-tokens"},
		rbac.Require(rbac.PermEnvironmentsRead).NeverForTokens("the D-05 placement test"), echoEnv)
	return f
}

// TestTokenGateComesBeforeEnvironmentVisibility pins D-05's placement: a token
// whose class the route refuses gets the same 403 for an environment it can see,
// one it cannot see and one that does not exist, so the refusal says nothing about
// which environments exist. Without the token the same caller is told 200, 404
// and 404.
func TestTokenGateComesBeforeEnvironmentVisibility(t *testing.T) {
	for _, mode := range []string{"read", "write"} {
		for _, env := range []string{"env-on", "env-other", "env-missing", "env-off"} {
			t.Run(mode+" scope on "+env, func(t *testing.T) {
				f := newTokenFixture(t, nil)
				rec := do(f.r.Handler(), http.MethodGet, "/api/env/"+env+"/summary-no-tokens", as("viewer"), withToken(mode))
				if rec.Code != http.StatusForbidden || problemType(t, rec) != rbac.TokenNotPermitted {
					t.Fatalf("status %d type %q, want 403 %q: %s", rec.Code, problemType(t, rec), rbac.TokenNotPermitted, rec.Body)
				}
				e := one(t, f.audit)
				if e.Reason != rbac.TokenNotPermitted || e.EnvID != env {
					t.Fatalf("audit reason %q env %q, want %q %q", e.Reason, e.EnvID, rbac.TokenNotPermitted, env)
				}
			})
		}
	}
	t.Run("the same caller without a token", func(t *testing.T) {
		f := newTokenFixture(t, nil)
		h := f.r.Handler()
		for env, want := range map[string]int{"env-on": http.StatusOK, "env-other": http.StatusNotFound, "env-missing": http.StatusNotFound} {
			if rec := do(h, http.MethodGet, "/api/env/"+env+"/summary-no-tokens", as("viewer")); rec.Code != want {
				t.Errorf("%s: status %d, want %d: %s", env, rec.Code, want, rec.Body)
			}
		}
	})
	t.Run("the gate comes after the 401", func(t *testing.T) {
		f := newTokenFixture(t, nil)
		// The token header with no principal is ignored: there is nobody to carry it.
		rec := do(f.r.Handler(), http.MethodGet, "/api/env/env-on/summary", withToken("read"))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status %d, want 401", rec.Code)
		}
		if e := one(t, f.audit); e.Reason != rbac.ReasonUnauthenticated {
			t.Fatalf("audit reason %q, want %q", e.Reason, rbac.ReasonUnauthenticated)
		}
	})
}

// TestTokenGateAuditsEachRefusalWithItsCode checks the audit row of every token
// refusal: one permission.denied row, reason the problem code, target the method
// and route pattern, the owner as the actor, and the details via bearer and the
// token's credential_id (D-14).
func TestTokenGateAuditsEachRefusalWithItsCode(t *testing.T) {
	cases := []struct {
		name, method, path, mode, code, target string
		mods                                   []func(*http.Request)
	}{
		{"session-only route, read scope", http.MethodPost, "/api/me/password", "read", rbac.TokenSessionRequired, "POST /api/me/password",
			[]func(*http.Request){header("Origin", publicOrigin)}},
		{"session-only route, write scope", http.MethodPost, "/api/me/password", "write", rbac.TokenSessionRequired, "POST /api/me/password",
			[]func(*http.Request){header("Origin", publicOrigin)}},
		{"a session-only self-service GET (D-08)", http.MethodGet, "/api/me", "write", rbac.TokenSessionRequired, "GET /api/me", nil},
		{"a Never permission", http.MethodGet, "/api/audit", "write", rbac.TokenNotPermitted, "GET /api/audit", nil},
		{"an invalid mode (D-10)", http.MethodGet, "/api/me", "bogus", rbac.TokenNotPermitted, "GET /api/me", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newTokenFixture(t, nil)
			mods := append([]func(*http.Request){as("admin-user"), withToken(c.mode)}, c.mods...)
			rec := do(f.r.Handler(), c.method, c.path, mods...)
			if rec.Code != http.StatusForbidden || problemType(t, rec) != c.code {
				t.Fatalf("status %d type %q, want 403 %q: %s", rec.Code, problemType(t, rec), c.code, rec.Body)
			}
			e := one(t, f.audit)
			if e.Action != audit.ActionPermissionDenied || e.Result != audit.ResultDenied || e.Reason != c.code || e.TargetID != c.target {
				t.Fatalf("audit = %+v, want permission.denied reason %q target %q", e, c.code, c.target)
			}
			if e.Actor.Type != audit.ActorUser || e.Actor.ID != "admin-user" {
				t.Fatalf("audit actor = %+v, want the owner admin-user", e.Actor)
			}
			if len(e.Details) != 2 || e.Details["via"] != "bearer" || e.Details["credential_id"] != "tok" {
				t.Fatalf("audit details = %v, want via bearer and credential_id tok", e.Details)
			}
		})
	}
	t.Run("the same requests without a token are not refused by the gate", func(t *testing.T) {
		f := newTokenFixture(t, nil)
		h := f.r.Handler()
		for _, c := range cases {
			mods := append([]func(*http.Request){as("admin-user")}, c.mods...)
			rec := do(h, c.method, c.path, mods...)
			if rec.Code == http.StatusForbidden {
				t.Errorf("%s %s without a token: 403 %s", c.method, c.path, rec.Body)
			}
		}
		if n := len(f.audit.all()); n != 0 {
			t.Fatalf("audited %d refusals, want none", n)
		}
	})
	t.Run("a refusal that cannot be audited answers 500", func(t *testing.T) {
		f := newTokenFixture(t, nil)
		f.audit.err = fmt.Errorf("audit store down")
		rec := do(f.r.Handler(), http.MethodGet, "/api/me", as("admin-user"), withToken("read"))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status %d, want 500", rec.Code)
		}
	})
}

func TestTokenGateWithoutACheckerFailsClosed(t *testing.T) {
	f := newTokenFixture(t, func(o *Options) { o.Checker = nil })
	rec := do(f.r.Handler(), http.MethodGet, "/api/me", as("admin-user"), withToken("write"))
	if rec.Code != http.StatusForbidden || problemType(t, rec) != rbac.TokenNotPermitted {
		t.Fatalf("status %d type %q, want 403 %q", rec.Code, problemType(t, rec), rbac.TokenNotPermitted)
	}
	if e := one(t, f.audit); e.Reason != rbac.TokenNotPermitted {
		t.Fatalf("audit reason %q, want %q", e.Reason, rbac.TokenNotPermitted)
	}
}

// panicOf reports the panic message of fn, or "" when it did not panic.
func panicOf(fn func()) (msg string) {
	defer func() {
		if r := recover(); r != nil {
			msg = fmt.Sprint(r)
		}
	}()
	fn()
	return ""
}

func TestTokenGateRegistrationRefusesAContradictoryMethod(t *testing.T) {
	readSafe := rbac.Require(rbac.PermEnvironmentsRead).ReadSafeForTokens("only reads")
	cases := []struct {
		name, method, path, want string
		need                     rbac.Requirement
	}{
		{"ReadSafe on GET", http.MethodGet, "/api/env/{envId}/safe", "ReadSafe is for a non-GET route", readSafe},
		{"ReadSafe on HEAD", http.MethodHead, "/api/env/{envId}/safe", "ReadSafe is for a non-GET route", readSafe},
		{"SelfServiceRead on POST", http.MethodPost, "/api/me/read", "SelfService Read route", rbac.SelfServiceRead},
		{"SelfServiceRead on DELETE", http.MethodDelete, "/api/me/read", "SelfService Read route", rbac.SelfServiceRead},
	}
	for _, c := range cases {
		t.Run(c.name+" through Guarded", func(t *testing.T) {
			f := newFixture(t, nil)
			msg := panicOf(func() { f.r.Guarded(c.method, c.path, c.need, http.NotFoundHandler()) })
			if !strings.Contains(msg, c.want) {
				t.Fatalf("panic %q, want one containing %q", msg, c.want)
			}
		})
		t.Run(c.name+" through Register", func(t *testing.T) {
			f := newFixture(t, nil)
			msg := panicOf(func() {
				Register(f.r, huma.Operation{OperationID: "x", Method: c.method, Path: c.path}, c.need, echo)
			})
			if !strings.Contains(msg, c.want) {
				t.Fatalf("panic %q, want one containing %q", msg, c.want)
			}
		})
	}
	t.Run("SelfServiceRead on GET and HEAD registers", func(t *testing.T) {
		f := newFixture(t, nil)
		if msg := panicOf(func() {
			f.r.Guarded(http.MethodGet, "/api/me/read", rbac.SelfServiceRead, http.NotFoundHandler())
			f.r.Guarded(http.MethodHead, "/api/me/read", rbac.SelfServiceRead, http.NotFoundHandler())
		}); msg != "" {
			t.Fatalf("panicked: %s", msg)
		}
	})
}

// TestTokenGateRecheckRefusesATokenTheRouteRefuses checks that StillAuthorized
// applies the same token verdict as authorize: the handler gives the principal
// that came through the gate a token, and the long-lived route's next recheck is
// false, while the same principal without one is still authorised.
func TestTokenGateRecheckRefusesATokenTheRouteRefuses(t *testing.T) {
	cases := []struct {
		name, path, url string
		need            rbac.Requirement
	}{
		{"a SelfServiceSessionOnly route", "/api/me/stream", "/api/me/stream", rbac.SelfServiceSessionOnly},
		{"a Perm route whose permission is Never", "/api/env/{envId}/stream", "/api/env/env-on/stream", rbac.Require(rbac.PermEnvironmentsConfigure)},
	}
	for _, c := range cases {
		for _, mode := range []rbac.TokenMode{rbac.TokenModeRead, rbac.TokenModeWrite} {
			t.Run(c.name+", "+mode.String()+" scope", func(t *testing.T) {
				ra := &recheckAuth{}
				f := newTokenFixture(t, func(o *Options) { o.Authenticator = ra })
				var got []bool
				f.r.Guarded(http.MethodGet, c.path, c.need, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					got = append(got, StillAuthorized(r.Context()))
					p := PrincipalFrom(r.Context())
					p.Token = &rbac.TokenScope{ID: "tok", Mode: mode, EnvScope: rbac.TokenEnvsAll}
					got = append(got, StillAuthorized(r.Context()))
					p.Token = nil
					got = append(got, StillAuthorized(r.Context()))
					_, _ = w.Write([]byte("ok"))
				}))
				if rec := do(f.r.Handler(), http.MethodGet, c.url, as("admin-user")); rec.Code != http.StatusOK {
					t.Fatalf("status %d, want 200: %s", rec.Code, rec.Body)
				}
				if len(got) != 3 || !got[0] || got[1] || !got[2] {
					t.Fatalf("StillAuthorized = %v, want true, false with the token, true without it", got)
				}
				if n := len(f.audit.all()); n != 0 {
					t.Fatalf("re-checking audited %d entries, want none", n)
				}
			})
		}
	}
	t.Run("the recheck judges the route's own method", func(t *testing.T) {
		// A registry copy with containers.read classed Read: a read scope may hold
		// a GET open, but the same requirement on a POST refuses it (D-03).
		reg := rbac.DefaultRegistry()
		for i := range reg {
			if reg[i].Name == rbac.PermContainersRead {
				reg[i].TokenClass = rbac.TokenRead
			}
		}
		f := newTokenFixture(t, nil)
		r := New(Options{
			Checker:       rbac.NewChecker(f.s, rbac.WithRegistry(reg)),
			Authenticator: tokenAuth{},
			EnvResolver:   fakeEnvs{"env-on": {ID: "env-on", Name: "On", Enabled: true}},
		})
		need := rbac.Require(rbac.PermContainersRead)
		p := &rbac.Principal{Type: rbac.PrincipalUser, ID: "admin-user", Name: "admin-user",
			Token: &rbac.TokenScope{ID: "tok", Mode: rbac.TokenModeRead, EnvScope: rbac.TokenEnvsAll}}
		ctx := context.Background()
		if !recheckBool(r.recheck("GET /api/env/{envId}/x", http.MethodGet, p, need, "env-on"))(ctx) {
			t.Fatal("a read scope on a Read GET route is refused at recheck")
		}
		if recheckBool(r.recheck("POST /api/env/{envId}/x", http.MethodPost, p, need, "env-on"))(ctx) {
			t.Fatal("a read scope on a Read POST route is still authorised at recheck")
		}
		p.Token.Mode = rbac.TokenModeWrite
		if !recheckBool(r.recheck("POST /api/env/{envId}/x", http.MethodPost, p, need, "env-on"))(ctx) {
			t.Fatal("a read-write scope on a Read POST route is refused at recheck")
		}
	})
}

// recheckBool reads a recheck closure the way StillAuthorized does: false on a denial and on a failed lookup.
func recheckBool(fn func(context.Context) (bool, error)) func(context.Context) bool {
	return func(ctx context.Context) bool {
		ok, err := fn(ctx)
		return ok && err == nil
	}
}

// TestTokenRecheckFailsClosedWithoutARechecker (review WR-03): a token's
// revocation and expiry are seen only through SessionRechecker, so on an
// Authenticator that cannot recheck, StillAuthorized refuses a principal carrying
// a token, while the same principal without one is still authorised as before
// (D-16) and an Authenticator that can recheck keeps the token's stream.
func TestTokenRecheckFailsClosedWithoutARechecker(t *testing.T) {
	f := newTokenFixture(t, nil)
	need := rbac.Require(rbac.PermEnvironmentsRead)
	opts := func(auth Authenticator) Options {
		return Options{
			Checker:       rbac.NewChecker(f.s, rbac.WithRegistry(readClassedRegistry())),
			Authenticator: auth,
			EnvResolver:   fakeEnvs{"env-on": {ID: "env-on", Name: "On", Enabled: true}},
		}
	}
	ctx := context.Background()
	for _, mode := range []rbac.TokenMode{rbac.TokenModeRead, rbac.TokenModeWrite} {
		t.Run(mode.String()+" scope", func(t *testing.T) {
			p := &rbac.Principal{Type: rbac.PrincipalUser, ID: "admin-user", Name: "admin-user",
				Token: &rbac.TokenScope{ID: "tok", Mode: mode, EnvScope: rbac.TokenEnvsAll}}
			if recheckBool(New(opts(fakeAuth{})).recheck("GET /api/env/{envId}/stream", http.MethodGet, p, need, "env-on"))(ctx) {
				t.Fatal("a token is still authorised on an Authenticator that cannot recheck")
			}
			if !recheckBool(New(opts(&recheckAuth{})).recheck("GET /api/env/{envId}/stream", http.MethodGet, p, need, "env-on"))(ctx) {
				t.Fatal("a token is refused on an Authenticator that can recheck")
			}
			p.Token = nil
			if !recheckBool(New(opts(fakeAuth{})).recheck("GET /api/env/{envId}/stream", http.MethodGet, p, need, "env-on"))(ctx) {
				t.Fatal("a session is refused on an Authenticator that cannot recheck")
			}
		})
	}
}

// TestTokenAuditDetails: a token principal's refusal names the credential, a token with
// no ID names only the transport, and any other principal adds nothing (D-14).
func TestTokenAuditDetails(t *testing.T) {
	if d := tokenAuditDetails(nil); d != nil {
		t.Errorf("nil principal: %v, want none", d)
	}
	if d := tokenAuditDetails(&rbac.Principal{ID: "u"}); d != nil {
		t.Errorf("session principal: %v, want none", d)
	}
	d := tokenAuditDetails(&rbac.Principal{ID: "u", Token: &rbac.TokenScope{ID: "tok-1"}})
	if len(d) != 2 || d["via"] != "bearer" || d["credential_id"] != "tok-1" {
		t.Errorf("token principal: %v, want via bearer and credential_id tok-1", d)
	}
	d = tokenAuditDetails(&rbac.Principal{ID: "u", Token: &rbac.TokenScope{}})
	if _, has := d["credential_id"]; has || d["via"] != "bearer" {
		t.Errorf("token with no ID: %v, want only via bearer", d)
	}
}

// writesOffRouter is a router whose Checker reads writes live from flag, over the
// token fixture's store and the default registry, where containers.control is a
// Write-class permission and environments.read a Read-class one (phase 41 D-15).
func writesOffRouter(f *fixture, flag *atomic.Bool) *Router {
	return New(Options{
		Checker:       rbac.NewChecker(f.s, rbac.WithTokenWrites(flag.Load)),
		Authenticator: tokenAuth{},
		EnvResolver:   fakeEnvs{"env-on": {ID: "env-on", Name: "On", Enabled: true}},
		Auditor:       f.audit,
		PublicOrigin:  func() string { return publicOrigin },
	})
}

// TestTokenWritesOff: with write tokens off, a stored write token acts as read
// (phase 41 D-15). The flag is flipped between requests on one router, never
// rebuilt, so it is read live.
func TestTokenWritesOff(t *testing.T) {
	const writePath = "/api/env/env-on/control"
	t.Run("write route", func(t *testing.T) {
		f := newTokenFixture(t, nil)
		f.addUser(t, "operator")
		f.grant(t, "operator", "operator", "env-on")
		var flag atomic.Bool
		flag.Store(true)
		r := writesOffRouter(f, &flag)
		Register(r, huma.Operation{OperationID: "control", Method: http.MethodPost, Path: "/api/env/{envId}/control"},
			rbac.Require(rbac.PermContainersControl), echoEnv)
		h := r.Handler()

		if rec := do(h, http.MethodPost, writePath, as("operator"), withToken("write"), header("Origin", publicOrigin)); rec.Code != http.StatusOK {
			t.Fatalf("writes on: status %d, want 200: %s", rec.Code, rec.Body)
		}
		if n := len(f.audit.all()); n != 0 {
			t.Fatalf("writes on: audited %d entries, want none", n)
		}

		flag.Store(false)
		rec := do(h, http.MethodPost, writePath, as("operator"), withToken("write"), header("Origin", publicOrigin))
		if rec.Code != http.StatusForbidden || problemType(t, rec) != rbac.TokenWritesDisabled {
			t.Fatalf("writes off: status %d type %q, want 403 %q: %s", rec.Code, problemType(t, rec), rbac.TokenWritesDisabled, rec.Body)
		}
		if !strings.Contains(rec.Body.String(), tokenDetails[rbac.TokenWritesDisabled]) {
			t.Fatalf("writes off: body %s lacks the detail %q", rec.Body, tokenDetails[rbac.TokenWritesDisabled])
		}
		e := one(t, f.audit)
		if e.Action != audit.ActionPermissionDenied || e.Reason != rbac.TokenWritesDisabled || e.Actor.ID != "operator" {
			t.Fatalf("audit = %+v, want permission.denied reason %q by operator", e, rbac.TokenWritesDisabled)
		}

		flag.Store(true)
		if rec := do(h, http.MethodPost, writePath, as("operator"), withToken("write"), header("Origin", publicOrigin)); rec.Code != http.StatusOK {
			t.Fatalf("writes back on: status %d, want 200: %s", rec.Code, rec.Body)
		}
	})

	t.Run("stream recheck", func(t *testing.T) {
		f := newTokenFixture(t, nil)
		f.addUser(t, "operator")
		f.grant(t, "operator", "operator", "env-on")
		var flag atomic.Bool
		flag.Store(true)
		r := writesOffRouter(f, &flag)
		p := &rbac.Principal{Type: rbac.PrincipalUser, ID: "operator", Name: "operator",
			Token: &rbac.TokenScope{ID: "tok", Mode: rbac.TokenModeWrite, EnvScope: rbac.TokenEnvsAll}}
		ctx := context.Background()
		write := recheckBool(r.recheck("POST /api/env/{envId}/control", http.MethodPost, p, rbac.Require(rbac.PermContainersControl), "env-on"))
		read := recheckBool(r.recheck("GET /api/env/{envId}/stream", http.MethodGet, p, rbac.Require(rbac.PermEnvironmentsRead), "env-on"))
		for _, step := range []struct {
			name       string
			writes     bool
			wantWrite  bool
			wantStream bool
		}{
			{"writes on", true, true, true},
			{"writes off", false, false, true},
			{"writes back on", true, true, true},
		} {
			flag.Store(step.writes)
			if got := write(ctx); got != step.wantWrite {
				t.Errorf("%s: recheck of a Write-class route = %v, want %v", step.name, got, step.wantWrite)
			}
			if got := read(ctx); got != step.wantStream {
				t.Errorf("%s: recheck of a Read-class GET route = %v, want %v", step.name, got, step.wantStream)
			}
		}
		if p.Token.Mode != rbac.TokenModeWrite {
			t.Errorf("the principal's stored mode became %s", p.Token.Mode)
		}
		if n := len(f.audit.all()); n != 0 {
			t.Fatalf("re-checking audited %d entries, want none", n)
		}
	})

	t.Run("codes kept", func(t *testing.T) {
		f := newTokenFixture(t, nil)
		f.addUser(t, "operator")
		f.grant(t, "operator", "operator", "env-on")
		var flag atomic.Bool // off
		r := writesOffRouter(f, &flag)
		Register(r, huma.Operation{OperationID: "control", Method: http.MethodPost, Path: "/api/env/{envId}/control"},
			rbac.Require(rbac.PermContainersControl), echoEnv)
		Register(r, huma.Operation{OperationID: "changePassword", Method: http.MethodPost, Path: "/api/me/password"},
			rbac.SelfServiceSessionOnly, echo)
		h := r.Handler()

		rec := do(h, http.MethodPost, writePath, as("operator"), withToken("read"), header("Origin", publicOrigin))
		if rec.Code != http.StatusForbidden || problemType(t, rec) != rbac.TokenReadOnly {
			t.Fatalf("a stored read token: status %d type %q, want 403 %q: %s", rec.Code, problemType(t, rec), rbac.TokenReadOnly, rec.Body)
		}
		rec = do(h, http.MethodPost, "/api/me/password", as("operator"), withToken("write"), header("Origin", publicOrigin))
		if rec.Code != http.StatusForbidden || problemType(t, rec) != rbac.TokenSessionRequired {
			t.Fatalf("a stored write token on a session-only route: status %d type %q, want 403 %q: %s", rec.Code, problemType(t, rec), rbac.TokenSessionRequired, rec.Body)
		}
		rec = do(h, http.MethodPost, writePath, as("operator"), header("Origin", publicOrigin))
		if rec.Code != http.StatusOK {
			t.Fatalf("a session with writes off: status %d, want 200: %s", rec.Code, rec.Body)
		}
		got := f.audit.all()
		if len(got) != 2 || got[0].Reason != rbac.TokenReadOnly || got[1].Reason != rbac.TokenSessionRequired {
			t.Fatalf("audit = %+v, want token_read_only then session_required", got)
		}
	})
}
