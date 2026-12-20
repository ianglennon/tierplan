// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rbac

import (
	"fmt"
	"net/http"
)

// TokenClass is what an API token may do with a permission (D-01). The zero
// value is TokenNever, so a permission nobody has classed is not token-eligible.
type TokenClass uint8

const (
	// TokenNever refuses every token scope. It is the zero value: unset means Never (D-01).
	TokenNever TokenClass = iota
	// TokenRead lets a read scope and a read-write scope use the permission.
	TokenRead
	// TokenWrite lets only a read-write scope use the permission.
	TokenWrite
)

// String implements fmt.Stringer.
func (c TokenClass) String() string {
	switch c {
	case TokenNever:
		return "never"
	case TokenRead:
		return "read"
	case TokenWrite:
		return "write"
	}
	return fmt.Sprintf("TokenClass(%d)", uint8(c))
}

// TokenMode is a token's mode. The zero value is invalid, so a scope nobody
// filled in is refused everywhere (D-10).
type TokenMode uint8

const (
	// TokenModeRead is a read-only token.
	TokenModeRead TokenMode = iota + 1
	// TokenModeWrite is a read-write token.
	TokenModeWrite
)

// String implements fmt.Stringer. An invalid mode is the empty string.
func (m TokenMode) String() string {
	switch m {
	case TokenModeRead:
		return "read"
	case TokenModeWrite:
		return "write"
	}
	return ""
}

// TokenEnvScope says which environments a token reaches. The zero value is
// invalid: there is no "unset means all" (D-10).
type TokenEnvScope uint8

const (
	// TokenEnvsAll reaches every environment the owner reaches.
	TokenEnvsAll TokenEnvScope = iota + 1
	// TokenEnvsListed reaches only the listed environments the owner reaches.
	TokenEnvsListed
)

// TokenScope is what a token carries on top of its owner's live access (D-10).
// It is immutable: to change it, mint a new token. Listed with no Envs grants
// nothing.
type TokenScope struct {
	// ID is the token's ID.
	ID string
	// Mode is read or read-write.
	Mode TokenMode
	// EnvScope is All or Listed.
	EnvScope TokenEnvScope
	// Envs are the environment IDs of a Listed scope.
	Envs []string
}

// RouteToken is a route's token annotation on its Requirement (D-02). On a Perm
// route it can only make the route stricter than its permission; on a
// SelfService route, which has no permission to inherit from, it is the class;
// on a Public route it is not allowed.
type RouteToken uint8

const (
	// RouteTokenUnset is no annotation: a Perm route follows its permission and a
	// SelfService route is SessionOnly (D-02).
	RouteTokenUnset RouteToken = iota
	// RouteTokenRead classes a SelfService route Read.
	RouteTokenRead
	// RouteTokenWrite classes a SelfService route Write.
	RouteTokenWrite
	// RouteTokenNever refuses every token scope on the route.
	RouteTokenNever
	// RouteTokenSessionOnly refuses every token scope with session_required.
	RouteTokenSessionOnly
	// RouteTokenReadSafe marks a non-GET Perm route over a Read permission that
	// only reads, so a read scope may use it (D-02, D-04: the list ships empty).
	RouteTokenReadSafe
)

// String implements fmt.Stringer.
func (t RouteToken) String() string {
	switch t {
	case RouteTokenUnset:
		return "unset"
	case RouteTokenRead:
		return "read"
	case RouteTokenWrite:
		return "write"
	case RouteTokenNever:
		return "never"
	case RouteTokenSessionOnly:
		return "session-only"
	case RouteTokenReadSafe:
		return "read-safe"
	}
	return fmt.Sprintf("RouteToken(%d)", uint8(t))
}

// RouteClass is a route's effective token class: the stricter of its
// permission's class and its annotation (D-03). The zero value is Never.
type RouteClass uint8

const (
	// RouteClassNever refuses every token scope with token_not_permitted.
	RouteClassNever RouteClass = iota
	// RouteClassRead lets a read scope use the route on GET, HEAD or ReadSafe,
	// and a read-write scope always.
	RouteClassRead
	// RouteClassWrite lets only a read-write scope use the route.
	RouteClassWrite
	// RouteClassSessionOnly refuses every token scope with session_required.
	RouteClassSessionOnly
	// RouteClassPublic is an anonymous route: a token changes nothing.
	RouteClassPublic
)

// String implements fmt.Stringer.
func (c RouteClass) String() string {
	switch c {
	case RouteClassNever:
		return "never"
	case RouteClassRead:
		return "read"
	case RouteClassWrite:
		return "write"
	case RouteClassSessionOnly:
		return "session-only"
	case RouteClassPublic:
		return "public"
	}
	return fmt.Sprintf("RouteClass(%d)", uint8(c))
}

// The problem types of a token refusal (D-05). Each is also the audit reason of
// the permission.denied row the refusal writes.
const (
	// TokenSessionRequired refuses a token on a session-only route.
	TokenSessionRequired = "session_required"
	// TokenReadOnly refuses a read scope on a route that changes state.
	TokenReadOnly = "token_read_only"
	// TokenNotPermitted refuses a token on a route no token may use.
	TokenNotPermitted = "token_not_permitted"
	// TokenWritesDisabled refuses a stored read-write token, which acts as
	// read-only while an admin has turned write tokens off, on a route only a
	// write scope would pass (phase 41 D-15).
	TokenWritesDisabled = "api_writes_disabled" //nolint:gosec // G101: a problem type, not a credential
)

// TokenRouteClass is the effective token class of a route with requirement need,
// over the permissions in r (D-02, D-03). An annotation that would loosen a route,
// or a permission that is not in r, is an error; the caller treats an error as
// Never.
func (r Registry) TokenRouteClass(need Requirement) (RouteClass, error) {
	switch {
	case need.Public:
		return RouteClassPublic, nil
	case need.SelfService:
		switch need.Token {
		case RouteTokenUnset, RouteTokenSessionOnly:
			return RouteClassSessionOnly, nil
		case RouteTokenRead:
			return RouteClassRead, nil
		case RouteTokenWrite:
			return RouteClassWrite, nil
		case RouteTokenNever:
			return RouteClassNever, nil
		}
		return RouteClassNever, fmt.Errorf("rbac: token annotation %s is not allowed on a SelfService route", need.Token)
	}
	reg, ok := r.Lookup(need.Perm)
	if !ok {
		return RouteClassNever, fmt.Errorf("rbac: permission %q is not in the registry", need.Perm)
	}
	class := RouteClassNever
	switch reg.TokenClass {
	case TokenNever:
	case TokenRead:
		class = RouteClassRead
	case TokenWrite:
		class = RouteClassWrite
	default:
		return RouteClassNever, fmt.Errorf("rbac: permission %q has unknown token class %d", need.Perm, reg.TokenClass)
	}
	switch need.Token {
	case RouteTokenUnset, RouteTokenReadSafe:
		return class, nil
	case RouteTokenNever:
		return RouteClassNever, nil
	case RouteTokenSessionOnly:
		return RouteClassSessionOnly, nil
	}
	return RouteClassNever, fmt.Errorf("rbac: token annotation %s on permission %q can only make a route stricter", need.Token, need.Perm)
}

// TokenVerdict is the token gate's answer for a route of effective class class,
// marked ReadSafe or not, called with method under scope (D-03, D-10): the empty
// string lets the request on to the Checker, anything else is the problem code it
// is refused with. A nil scope is a session and is never refused here.
func TokenVerdict(class RouteClass, readSafe bool, method string, scope *TokenScope) string {
	if scope == nil {
		return ""
	}
	if scope.Mode != TokenModeRead && scope.Mode != TokenModeWrite {
		return TokenNotPermitted
	}
	if scope.EnvScope != TokenEnvsAll && scope.EnvScope != TokenEnvsListed {
		return TokenNotPermitted
	}
	switch class {
	case RouteClassSessionOnly:
		return TokenSessionRequired
	case RouteClassNever:
		return TokenNotPermitted
	case RouteClassPublic:
		return ""
	case RouteClassWrite:
		if scope.Mode == TokenModeWrite {
			return ""
		}
		return TokenReadOnly
	case RouteClassRead:
		if scope.Mode == TokenModeWrite {
			return ""
		}
		if method == http.MethodGet || method == http.MethodHead || readSafe {
			return ""
		}
		return TokenReadOnly
	}
	return TokenNotPermitted
}

// TokenVerdict is the token gate's answer for principal p on a route with
// requirement need called with method. It is empty for a nil principal and for a
// principal with no token. A token on anything but a user principal, and a route
// whose class cannot be worked out, are refused token_not_permitted (fail
// closed). It reads no store: the class and the scope are static, and the writes
// flag is read through the injected func.
//
// The scope it judges is the effective one (phase 41 D-15, effectiveScope). When
// the stored write scope would have passed and the downgraded read scope does
// not, the refusal is TokenWritesDisabled instead of TokenReadOnly, so automation
// can tell "this token is read-only" from "write tokens are off".
// session_required and token_not_permitted are never relabelled.
func (c *Checker) TokenVerdict(p *Principal, need Requirement, method string) string {
	if p == nil || p.Token == nil {
		return ""
	}
	if p.Type != PrincipalUser {
		return TokenNotPermitted
	}
	class, err := c.reg.TokenRouteClass(need)
	if err != nil {
		return TokenNotPermitted
	}
	readSafe := need.Token == RouteTokenReadSafe
	eff, downgraded := c.effectiveScope(p.Token)
	code := TokenVerdict(class, readSafe, method, eff)
	if downgraded && code == TokenReadOnly && TokenVerdict(class, readSafe, method, p.Token) == "" {
		return TokenWritesDisabled
	}
	return code
}
