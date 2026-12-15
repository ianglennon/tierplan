// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package rbac holds the policy model: permissions, scopes and the
// Requirement every route must declare when it is registered (D-44).
package rbac

import "fmt"

// Perm is a "resource.action" permission name.
type Perm string

// Scope says whether a permission is checked globally or per environment.
type Scope int

const (
	// ScopeGlobal permissions apply to the whole installation.
	ScopeGlobal Scope = iota + 1
	// ScopeEnvironment permissions are checked against one environment.
	ScopeEnvironment
)

// Requirement is what a route needs from its caller. Exactly one of Public,
// SelfService or Perm must be set.
type Requirement struct {
	Perm        Perm
	Scope       Scope
	Public      bool
	SelfService bool
	// Token is the route's token annotation (D-02). On a Perm route it can only
	// make the route stricter than its permission; on a SelfService route it is
	// the route's class, and unset reads as SessionOnly; a Public route has none.
	Token RouteToken
	// TokenReason says why a Perm route is overridden (Never, SessionOnly or
	// ReadSafe). The generated table of route classes prints it.
	TokenReason string
}

var (
	// Public marks a route reachable without authentication.
	Public = Requirement{Public: true}
	// SelfService marks a route any signed-in user may call about themselves.
	// With no token annotation it is SessionOnly for tokens (D-02).
	SelfService = Requirement{SelfService: true}
	// SelfServiceRead is a SelfService route a read scope may call (on GET or
	// HEAD) and a read-write scope may call.
	SelfServiceRead = Requirement{SelfService: true, Token: RouteTokenRead}
	// SelfServiceWrite is a SelfService route only a read-write scope may call.
	SelfServiceWrite = Requirement{SelfService: true, Token: RouteTokenWrite}
	// SelfServiceSessionOnly is a SelfService route no token scope may call: it
	// answers a token with session_required (D-08).
	SelfServiceSessionOnly = Requirement{SelfService: true, Token: RouteTokenSessionOnly}
)

// NeverForTokens returns a copy of the requirement that refuses every token
// scope, with the reason the generated table prints.
func (r Requirement) NeverForTokens(reason string) Requirement {
	r.Token, r.TokenReason = RouteTokenNever, reason
	return r
}

// SessionOnlyForTokens returns a copy of the requirement that answers every
// token scope with session_required, with the reason the generated table prints.
func (r Requirement) SessionOnlyForTokens(reason string) Requirement {
	r.Token, r.TokenReason = RouteTokenSessionOnly, reason
	return r
}

// ReadSafeForTokens returns a copy of the requirement marked ReadSafe: a non-GET
// route over a Read permission that only reads, so a read scope may call it. D-04
// ships no such route; adding one needs a test that the handler writes nothing.
func (r Requirement) ReadSafeForTokens(reason string) Requirement {
	r.Token, r.TokenReason = RouteTokenReadSafe, reason
	return r
}

// MustBeValid panics at startup when a route declares no requirement, a
// contradictory one, a permission that is not in the registry, or a scope that
// differs from the registered one. A route that forgot to say who may call it must never run.
func (r Requirement) MustBeValid() {
	switch {
	case r.Public && r.Perm != "":
		panic("rbac: requirement is both Public and a permission (" + string(r.Perm) + ")")
	case r.Public && r.SelfService, r.SelfService && r.Perm != "":
		panic("rbac: requirement sets more than one of Public, SelfService and Perm")
	case !r.Public && !r.SelfService && r.Perm == "":
		panic("rbac: route registered without a requirement: set Public, SelfService or a Perm")
	case r.Perm != "" && r.Scope != ScopeGlobal && r.Scope != ScopeEnvironment:
		panic(fmt.Sprintf("rbac: permission %q has no scope", r.Perm))
	}
	r.mustHaveValidToken()
	if r.Perm == "" {
		return
	}
	reg, ok := Lookup(r.Perm)
	switch {
	case !ok:
		panic(fmt.Sprintf("rbac: permission %q is not in the registry", r.Perm))
	case reg.Scope != r.Scope:
		panic(fmt.Sprintf("rbac: permission %q is registered with scope %d, not %d", r.Perm, reg.Scope, r.Scope))
	case r.Token == RouteTokenReadSafe && reg.TokenClass != TokenRead:
		panic(fmt.Sprintf("rbac: requirement %s: ReadSafe needs a permission of token class read, and %q is %s",
			r.describe(), r.Perm, reg.TokenClass))
	}
}

// mustHaveValidToken panics on a token annotation that contradicts the rest of
// the requirement (D-02): an unknown value, any annotation on a Public route,
// ReadSafe on a SelfService route, an annotation that would raise a Perm route
// above its permission, and a Perm override without a reason.
func (r Requirement) mustHaveValidToken() {
	switch {
	case r.Token > RouteTokenReadSafe:
		panic(fmt.Sprintf("rbac: requirement %s has an unknown token annotation", r.describe()))
	case r.Public && r.Token != RouteTokenUnset:
		panic(fmt.Sprintf("rbac: requirement %s: a Public route takes no token annotation", r.describe()))
	case r.SelfService && r.Token == RouteTokenReadSafe:
		panic(fmt.Sprintf("rbac: requirement %s: ReadSafe is for a Perm route over a read permission", r.describe()))
	case r.Perm != "" && (r.Token == RouteTokenRead || r.Token == RouteTokenWrite):
		panic(fmt.Sprintf("rbac: requirement %s: an annotation can only make a route stricter, never raise it to %s",
			r.describe(), r.Token))
	case r.Perm != "" && r.Token != RouteTokenUnset && r.TokenReason == "":
		panic(fmt.Sprintf("rbac: requirement %s: a token override on a Perm route needs a reason", r.describe()))
	}
}

// describe names the requirement in a panic message.
func (r Requirement) describe() string {
	switch {
	case r.Public:
		return "Public"
	case r.SelfService:
		return "SelfService(" + r.Token.String() + ")"
	}
	return string(r.Perm) + "(" + r.Token.String() + ")"
}
