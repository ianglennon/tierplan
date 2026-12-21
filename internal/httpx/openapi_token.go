// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package httpx

import (
	"fmt"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/rbac"
)

// The published contract says, for every operation, which credentials it accepts
// (the standard security list) and the least token access it accepts (the
// x-tierplan-token extension). Register is the one place that sets them, and it
// computes them from the function the request gate itself uses, so a route cannot
// state its own and a change of a route's class changes what is published.
//
// The extension and its five values are read by scripts and client generators.
// Renaming it or changing a value breaks them without any error. The first four
// were fixed in v0.4.0; never was split out of session-only in 0.5.0, so a
// script that read session-only as "no token" must accept both. The five values
// are fixed from 0.5.0 on.

// TokenExtension is the operation key that states the least token access a route
// accepts.
const TokenExtension = "x-tierplan-token" //nolint:gosec // G101: the name of a document key, not a credential

// The values of TokenExtension.
const (
	// TokenAccessRead means a read-only token works.
	TokenAccessRead = "read"
	// TokenAccessWrite means only a read-and-write token works. A route that only
	// reads but is called with a method other than GET or HEAD (a preview or a
	// check) is write, because a read-only token is refused there.
	TokenAccessWrite = "write"
	// TokenAccessNever means no token works: the route's permission is closed to
	// tokens, so any token is refused with token_not_permitted. Before 0.5.0 these
	// routes were published as session-only.
	TokenAccessNever = "never"
	// TokenAccessSessionOnly means no token works: the route acts on the signed-in
	// person's own account or session, so any token is refused with
	// session_required.
	TokenAccessSessionOnly = "session-only"
	// TokenAccessPublic means no credential is needed.
	TokenAccessPublic = "public"
)

// The names of the two security schemes of the document.
const (
	// SchemeBearer is the API token in the Authorization header.
	SchemeBearer = "bearerAuth"
	// SchemeSession is the session cookie of the browser sign-in.
	SchemeSession = "sessionCookie"
)

// sessionCookieName is the cookie a session lives in at the root. Under a subpath
// the server uses the __Secure- prefix instead, because __Host- forbids a Path.
const sessionCookieName = "__Host-tierplan_session"

// securitySchemes returns the two schemes the document declares (D-01), keyed by
// name.
func securitySchemes() map[string]*huma.SecurityScheme {
	return map[string]*huma.SecurityScheme{
		SchemeBearer: {
			Type:   "http",
			Scheme: "bearer",
			// No bearerFormat: the token is opaque, not a JWT.
			Description: "An API token of a person or of a service account, sent in the Authorization " +
				"header as `Authorization: Bearer <token>`. Never put it in a URL: a request with a " +
				"token in the query string is refused.",
		},
		SchemeSession: {
			Type: "apiKey",
			In:   "cookie",
			Name: sessionCookieName,
			Description: "The session cookie the browser sign-in sets. It is called `" + sessionCookieName +
				"`, and under a subpath it is called `__Secure-tierplan_session`. A call that changes " +
				"state also needs the `X-CSRF-Token` header and an `Origin` header that matches the " +
				"server's public URL.",
		},
	}
}

// tokenAccess is the value of TokenExtension for a route with requirement req
// called with method. It asks the registry for the route's class once and the
// token verdict function twice, with a read scope and then a write scope, the
// same two questions docs/token-routes.md asks: a Public route is public; one a
// read scope passes is read; one only a write scope passes is write; every other
// route refuses both, and is never when the write scope is refused with
// token_not_permitted and session-only when it is refused with session_required.
// An error is a requirement the registry cannot class.
func tokenAccess(req rbac.Requirement, method string) (string, error) {
	if req.Public {
		return TokenAccessPublic, nil
	}
	class, err := rbac.DefaultRegistry().TokenRouteClass(req)
	if err != nil {
		return "", err
	}
	readSafe := req.Token == rbac.RouteTokenReadSafe
	readScope := &rbac.TokenScope{ID: "doc", Mode: rbac.TokenModeRead, EnvScope: rbac.TokenEnvsAll}
	writeScope := &rbac.TokenScope{ID: "doc", Mode: rbac.TokenModeWrite, EnvScope: rbac.TokenEnvsAll}
	if rbac.TokenVerdict(class, readSafe, method, readScope) == "" {
		return TokenAccessRead, nil
	}
	switch rbac.TokenVerdict(class, readSafe, method, writeScope) {
	case "":
		return TokenAccessWrite, nil
	case rbac.TokenNotPermitted:
		return TokenAccessNever, nil
	}
	return TokenAccessSessionOnly, nil
}

// securityFor is the security list of an operation of the given access (D-02):
// bearer first, then session, for a route a token can use; the session alone for
// a never or session-only route; and a non-nil empty list for a public one, because a nil
// list is left out of the JSON and an empty one says "no credential".
func securityFor(access string) []map[string][]string {
	// Each requirement's value is a non-nil empty slice: a nil one is written as null.
	bearer := map[string][]string{SchemeBearer: {}}
	session := map[string][]string{SchemeSession: {}}
	switch access {
	case TokenAccessRead, TokenAccessWrite:
		return []map[string][]string{bearer, session}
	case TokenAccessNever, TokenAccessSessionOnly:
		return []map[string][]string{session}
	}
	return []map[string][]string{}
}

// describeTokenAccess sets op.Security and op.Extensions[TokenExtension] from
// req. It only writes documentation fields: the gate reads the Requirement, never
// these. A route that states either value itself panics at registration, like a
// requirement that checkRoute refuses.
func describeTokenAccess(op *huma.Operation, req rbac.Requirement) {
	access, err := tokenAccess(req, op.Method)
	if err != nil {
		panic(fmt.Sprintf("httpx: %s %s: no token class: %v", op.Method, op.Path, err))
	}
	if op.Security != nil {
		panic(fmt.Sprintf("httpx: %s %s: security is set by Register, not by the route", op.Method, op.Path))
	}
	if _, ok := op.Extensions[TokenExtension]; ok {
		panic(fmt.Sprintf("httpx: %s %s: %s is set by Register, not by the route", op.Method, op.Path, TokenExtension))
	}
	op.Security = securityFor(access)
	// Copy the map so an operation value reused for a second registration is not
	// shared; keep any extension the route has of its own.
	ext := make(map[string]any, len(op.Extensions)+1)
	for k, v := range op.Extensions {
		ext[k] = v
	}
	ext[TokenExtension] = access
	op.Extensions = ext
}
