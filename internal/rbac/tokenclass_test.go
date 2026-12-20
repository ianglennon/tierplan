// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rbac_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/rbac"
)

var tokenMethods = []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}

// wantVerdict is D-03 written out on its own, independently of TokenVerdict: a
// session-only route asks for a session, a Never route refuses every token, a
// public route ignores the token, a read-write scope passes Read and Write, and a
// read scope passes only Read on GET, HEAD or a ReadSafe route.
func wantVerdict(class rbac.RouteClass, readSafe bool, method string, mode rbac.TokenMode) string {
	switch class {
	case rbac.RouteClassSessionOnly:
		return "session_required"
	case rbac.RouteClassPublic:
		return ""
	case rbac.RouteClassRead:
		if mode == rbac.TokenModeWrite || readSafe || method == "GET" || method == "HEAD" {
			return ""
		}
		return "token_read_only"
	case rbac.RouteClassWrite:
		if mode == rbac.TokenModeWrite {
			return ""
		}
		return "token_read_only"
	}
	return "token_not_permitted"
}

func TestTokenVerdict(t *testing.T) {
	classes := []rbac.RouteClass{rbac.RouteClassNever, rbac.RouteClassRead, rbac.RouteClassWrite,
		rbac.RouteClassSessionOnly, rbac.RouteClassPublic, rbac.RouteClass(99)}
	modes := []rbac.TokenMode{rbac.TokenModeRead, rbac.TokenModeWrite}

	t.Run("the D-03 table", func(t *testing.T) {
		for _, class := range classes {
			for _, mode := range modes {
				for _, method := range tokenMethods {
					for _, readSafe := range []bool{false, true} {
						scope := &rbac.TokenScope{Mode: mode, EnvScope: rbac.TokenEnvsAll}
						got := rbac.TokenVerdict(class, readSafe, method, scope)
						if want := wantVerdict(class, readSafe, method, mode); got != want {
							t.Errorf("class %s, %s scope, %s, readSafe %v: verdict %q, want %q", class, mode, method, readSafe, got, want)
						}
					}
				}
			}
		}
	})
	t.Run("a listed scope is judged like an all scope", func(t *testing.T) {
		for _, class := range classes {
			for _, method := range tokenMethods {
				all := rbac.TokenVerdict(class, false, method, &rbac.TokenScope{Mode: rbac.TokenModeRead, EnvScope: rbac.TokenEnvsAll})
				listed := rbac.TokenVerdict(class, false, method, &rbac.TokenScope{Mode: rbac.TokenModeRead, EnvScope: rbac.TokenEnvsListed})
				if all != listed {
					t.Errorf("class %s %s: all %q, listed %q", class, method, all, listed)
				}
			}
		}
	})
	t.Run("no scope is a session and is never refused", func(t *testing.T) {
		for _, class := range classes {
			for _, method := range tokenMethods {
				if got := rbac.TokenVerdict(class, false, method, nil); got != "" {
					t.Errorf("class %s %s with no scope: %q, want empty", class, method, got)
				}
			}
		}
	})
	t.Run("an invalid mode or environment scope is refused everywhere (D-10)", func(t *testing.T) {
		bad := map[string]rbac.TokenScope{
			"mode 0":          {Mode: 0, EnvScope: rbac.TokenEnvsAll},
			"mode 9":          {Mode: 9, EnvScope: rbac.TokenEnvsAll},
			"environments 0":  {Mode: rbac.TokenModeWrite, EnvScope: 0},
			"environments 9":  {Mode: rbac.TokenModeWrite, EnvScope: 9},
			"the zero scope":  {},
			"read, envs zero": {Mode: rbac.TokenModeRead},
		}
		for name, scope := range bad {
			for _, class := range classes {
				for _, method := range tokenMethods {
					s := scope
					if got := rbac.TokenVerdict(class, true, method, &s); got != rbac.TokenNotPermitted {
						t.Errorf("%s, class %s %s: %q, want %q", name, class, method, got, rbac.TokenNotPermitted)
					}
				}
			}
		}
	})
	t.Run("the problem codes", func(t *testing.T) {
		if rbac.TokenSessionRequired != "session_required" || rbac.TokenReadOnly != "token_read_only" || rbac.TokenNotPermitted != "token_not_permitted" {
			t.Fatal("the three problem codes changed; the SPA and the audit log read them")
		}
	})
}

// classedRegistry is a copy of the default registry with the named permissions
// classed; the default registry itself is never edited.
func classedRegistry(classes map[rbac.Perm]rbac.TokenClass) rbac.Registry {
	reg := rbac.DefaultRegistry()
	for i := range reg {
		if c, ok := classes[reg[i].Name]; ok {
			reg[i].TokenClass = c
		}
	}
	return reg
}

func TestTokenRouteClass(t *testing.T) {
	reg := classedRegistry(map[rbac.Perm]rbac.TokenClass{
		rbac.PermContainersRead:    rbac.TokenRead,
		rbac.PermContainersControl: rbac.TokenWrite,
	})
	never, read, write := rbac.Require(rbac.PermContainersExec), rbac.Require(rbac.PermContainersRead), rbac.Require(rbac.PermContainersControl)
	cases := []struct {
		name string
		need rbac.Requirement
		want rbac.RouteClass
	}{
		{"Public", rbac.Public, rbac.RouteClassPublic},
		{"bare SelfService is session-only (D-02)", rbac.SelfService, rbac.RouteClassSessionOnly},
		{"SelfServiceSessionOnly", rbac.SelfServiceSessionOnly, rbac.RouteClassSessionOnly},
		{"SelfServiceRead", rbac.SelfServiceRead, rbac.RouteClassRead},
		{"SelfServiceWrite", rbac.SelfServiceWrite, rbac.RouteClassWrite},
		{"SelfService NeverForTokens", rbac.SelfService.NeverForTokens("why"), rbac.RouteClassNever},
		{"a Never permission", never, rbac.RouteClassNever},
		{"a Read permission", read, rbac.RouteClassRead},
		{"a Write permission", write, rbac.RouteClassWrite},
		{"a Read permission marked ReadSafe keeps Read", read.ReadSafeForTokens("why"), rbac.RouteClassRead},
		{"NeverForTokens on a Write permission", write.NeverForTokens("why"), rbac.RouteClassNever},
		{"SessionOnlyForTokens on a Write permission", write.SessionOnlyForTokens("why"), rbac.RouteClassSessionOnly},
		{"NeverForTokens on a Read permission", read.NeverForTokens("why"), rbac.RouteClassNever},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := reg.TokenRouteClass(c.need)
			if err != nil || got != c.want {
				t.Fatalf("TokenRouteClass = %s, %v; want %s", got, err, c.want)
			}
		})
	}
	t.Run("the default registry's classes decide a bare Perm route", func(t *testing.T) {
		for p, want := range map[rbac.Perm]rbac.RouteClass{
			rbac.PermContainersRead:    rbac.RouteClassRead,
			rbac.PermContainersControl: rbac.RouteClassWrite,
			rbac.PermVolumesDelete:     rbac.RouteClassNever,
		} {
			got, err := rbac.DefaultRegistry().TokenRouteClass(rbac.Require(p))
			if err != nil || got != want {
				t.Errorf("%s in the default registry = %s, %v; want %s", p, got, err, want)
			}
		}
	})
	errs := map[string]rbac.Requirement{
		"an unknown permission":               {Perm: "nope.read", Scope: rbac.ScopeEnvironment},
		"Read on a Perm route (a raise)":      {Perm: rbac.PermContainersExec, Scope: rbac.ScopeEnvironment, Token: rbac.RouteTokenRead},
		"Write on a Perm route (a raise)":     {Perm: rbac.PermContainersRead, Scope: rbac.ScopeEnvironment, Token: rbac.RouteTokenWrite},
		"ReadSafe on a SelfService route":     {SelfService: true, Token: rbac.RouteTokenReadSafe},
		"an unknown annotation (SelfService)": {SelfService: true, Token: rbac.RouteToken(99)},
		"an unknown annotation (Perm)":        {Perm: rbac.PermContainersRead, Scope: rbac.ScopeEnvironment, Token: rbac.RouteToken(99)},
	}
	for name, need := range errs {
		t.Run(name+" is an error", func(t *testing.T) {
			if got, err := reg.TokenRouteClass(need); err == nil || got != rbac.RouteClassNever {
				t.Fatalf("TokenRouteClass = %s, %v; want never and an error", got, err)
			}
		})
	}
	t.Run("an unknown permission class is an error", func(t *testing.T) {
		odd := classedRegistry(map[rbac.Perm]rbac.TokenClass{rbac.PermContainersRead: rbac.TokenClass(7)})
		if got, err := odd.TokenRouteClass(read); err == nil || got != rbac.RouteClassNever {
			t.Fatalf("TokenRouteClass = %s, %v; want never and an error", got, err)
		}
	})
}

// panics reports the panic message of fn, or "" when it did not panic.
func panics(fn func()) (msg string) {
	defer func() {
		if r := recover(); r != nil {
			msg = fmt.Sprint(r)
			if msg == "" {
				msg = "panic"
			}
		}
	}()
	fn()
	return ""
}

func TestRequirementTokenAnnotationsAreValidated(t *testing.T) {
	read := rbac.Require(rbac.PermContainersRead)
	bad := map[string]rbac.Requirement{
		"Public with Read":                    {Public: true, Token: rbac.RouteTokenRead},
		"Public with Never":                   rbac.Public.NeverForTokens("why"),
		"Public with SessionOnly":             rbac.Public.SessionOnlyForTokens("why"),
		"Public with ReadSafe":                rbac.Public.ReadSafeForTokens("why"),
		"SelfService with ReadSafe":           rbac.SelfService.ReadSafeForTokens("why"),
		"a Perm route raised to Read":         {Perm: rbac.PermContainersExec, Scope: rbac.ScopeEnvironment, Token: rbac.RouteTokenRead},
		"a Perm route raised to Write":        {Perm: rbac.PermContainersRead, Scope: rbac.ScopeEnvironment, Token: rbac.RouteTokenWrite},
		"ReadSafe on a permission not Read":   rbac.Require(rbac.PermContainersControl).ReadSafeForTokens("only reads"),
		"NeverForTokens without a reason":     read.NeverForTokens(""),
		"SessionOnlyForTokens without reason": read.SessionOnlyForTokens(""),
		"ReadSafeForTokens without a reason":  read.ReadSafeForTokens(""),
		"an unknown annotation (SelfService)": {SelfService: true, Token: rbac.RouteToken(99)},
		"an unknown annotation (Perm)":        {Perm: rbac.PermContainersRead, Scope: rbac.ScopeEnvironment, Token: rbac.RouteToken(99), TokenReason: "why"},
	}
	for name, need := range bad {
		t.Run(name+" panics", func(t *testing.T) {
			if msg := panics(need.MustBeValid); msg == "" {
				t.Fatalf("MustBeValid(%+v) did not panic", need)
			} else if !strings.HasPrefix(msg, "rbac: ") {
				t.Fatalf("panic %q does not name the package", msg)
			}
		})
	}
	good := map[string]rbac.Requirement{
		"Public":                           rbac.Public,
		"SelfService":                      rbac.SelfService,
		"SelfServiceRead":                  rbac.SelfServiceRead,
		"SelfServiceWrite":                 rbac.SelfServiceWrite,
		"SelfServiceSessionOnly":           rbac.SelfServiceSessionOnly,
		"SelfService NeverForTokens":       rbac.SelfService.NeverForTokens("an outbound lookup"),
		"a bare Perm route":                read,
		"Perm NeverForTokens":              read.NeverForTokens("logs are unmasked"),
		"Perm SessionOnlyForTokens":        read.SessionOnlyForTokens("reveals a credential"),
		"Perm ReadSafeForTokens on a Read": read.ReadSafeForTokens("only reads"),
		"a global Perm NeverForTokens":     rbac.Require(rbac.PermAuditRead).NeverForTokens("why"),
		"a global Perm with no annotation": rbac.Require(rbac.PermAuditRead),
	}
	for name, need := range good {
		t.Run(name+" is valid", func(t *testing.T) {
			if msg := panics(need.MustBeValid); msg != "" {
				t.Fatalf("MustBeValid(%+v) panicked: %s", need, msg)
			}
		})
	}
	t.Run("the helpers return a copy", func(t *testing.T) {
		_ = rbac.SelfService.NeverForTokens("x")
		if rbac.SelfService.Token != rbac.RouteTokenUnset || rbac.SelfService.TokenReason != "" {
			t.Fatalf("SelfService was changed: %+v", rbac.SelfService)
		}
	})
}

func TestCheckerTokenVerdictFailsClosed(t *testing.T) {
	c := rbac.NewChecker(nil)
	scope := &rbac.TokenScope{ID: "t", Mode: rbac.TokenModeWrite, EnvScope: rbac.TokenEnvsAll}
	t.Run("a token on a system principal", func(t *testing.T) {
		p := rbac.System("system:janitor")
		p.Token = scope
		if got := c.TokenVerdict(p, rbac.SelfServiceWrite, http.MethodPost); got != rbac.TokenNotPermitted {
			t.Fatalf("verdict = %q, want %q", got, rbac.TokenNotPermitted)
		}
	})
	t.Run("a nil principal", func(t *testing.T) {
		if got := c.TokenVerdict(nil, rbac.SelfServiceSessionOnly, http.MethodPost); got != "" {
			t.Fatalf("verdict = %q, want empty", got)
		}
	})
	t.Run("a user principal without a token", func(t *testing.T) {
		p := &rbac.Principal{Type: rbac.PrincipalUser, ID: "u"}
		if p.IsToken() {
			t.Fatal("IsToken without a token")
		}
		if got := c.TokenVerdict(p, rbac.SelfServiceSessionOnly, http.MethodPost); got != "" {
			t.Fatalf("verdict = %q, want empty", got)
		}
	})
	t.Run("a user principal with a token", func(t *testing.T) {
		p := &rbac.Principal{Type: rbac.PrincipalUser, ID: "u", Token: scope}
		if !p.IsToken() {
			t.Fatal("IsToken is false with a token")
		}
		for need, want := range map[*rbac.Requirement]string{
			&rbac.SelfServiceSessionOnly: rbac.TokenSessionRequired,
			&rbac.SelfService:            rbac.TokenSessionRequired,
			&rbac.SelfServiceWrite:       "",
		} {
			if got := c.TokenVerdict(p, *need, http.MethodPost); got != want {
				t.Errorf("verdict on %+v = %q, want %q", *need, got, want)
			}
		}
		// The registry's class decides a bare Perm route (D-01): Read passes
		// the gate, Never refuses whatever the owner holds.
		if got := c.TokenVerdict(p, rbac.Require(rbac.PermContainersRead), http.MethodGet); got != "" {
			t.Errorf("verdict on containers.read = %q, want empty", got)
		}
		if got := c.TokenVerdict(p, rbac.Require(rbac.PermVolumesDelete), http.MethodPost); got != rbac.TokenNotPermitted {
			t.Errorf("verdict on volumes.delete = %q, want %q", got, rbac.TokenNotPermitted)
		}
	})
	t.Run("a route whose class cannot be worked out", func(t *testing.T) {
		p := &rbac.Principal{Type: rbac.PrincipalUser, ID: "u", Token: scope}
		need := rbac.Requirement{Perm: "nope.read", Scope: rbac.ScopeEnvironment}
		if got := c.TokenVerdict(p, need, http.MethodGet); got != rbac.TokenNotPermitted {
			t.Fatalf("verdict = %q, want %q", got, rbac.TokenNotPermitted)
		}
	})
	t.Run("the Checker's own registry decides", func(t *testing.T) {
		reg := classedRegistry(map[rbac.Perm]rbac.TokenClass{rbac.PermContainersRead: rbac.TokenRead})
		c := rbac.NewChecker(nil, rbac.WithRegistry(reg))
		p := &rbac.Principal{Type: rbac.PrincipalUser, ID: "u", Token: &rbac.TokenScope{Mode: rbac.TokenModeRead, EnvScope: rbac.TokenEnvsListed}}
		need := rbac.Require(rbac.PermContainersRead)
		if got := c.TokenVerdict(p, need, http.MethodGet); got != "" {
			t.Errorf("read scope GET on a Read permission = %q, want empty", got)
		}
		if got := c.TokenVerdict(p, need, http.MethodPost); got != rbac.TokenReadOnly {
			t.Errorf("read scope POST on a Read permission = %q, want %q", got, rbac.TokenReadOnly)
		}
	})
}
