// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package servertest

import (
	"net/http"
	"slices"

	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
)

// This file holds the expected token class of every route (D-12, D-14), written
// from the decisions (D-06, D-07, D-08 and the AK1 record CP-1 to CP-11) and not
// from rbac's classification code: nothing here calls Registry.TokenRouteClass,
// the rbac verdict function or reads a permission's TokenClass, so a bug in that code
// cannot hide itself by agreeing with its own test. When a test built on these
// expectations fails, decide which side is wrong; never copy the code's answer
// into the hand lists below without a review.

// neverPermissions are the environment-scoped permissions the D-06 rules class
// Never by name (access, accountability, environment and agent administration,
// credential-bearing configuration, stacks.create), plus the AK1 answers CP-1
// (ingress.manage) and CP-2 (the four vulns administration permissions).
var neverPermissions = map[rbac.Perm]bool{
	"environments.access":    true,
	"environments.audit":     true,
	"environments.configure": true,
	"environments.revoke":    true,
	"shells.manage":          true,
	"registries.manage":      true,
	"git.manage":             true,
	"stacks.create":          true,
	"ingress.manage":         true, // CP-1
	"vulns.toggle":           true, // CP-2
	"vulns.schedule":         true, // CP-2
	"vulns.policy":           true, // CP-2
	"vulns.ignore":           true, // CP-2
}

// ExpectedPermissionClass is the class D-06 gives permission p, as the class a
// route over it has with no annotation: Never for a global, Extra or Dangerous
// permission and for the named Never set; Read for an environment-scoped
// permission a Viewer holds; Write for every other environment-scoped one
// (including the CP-3 destructive set and vulns.scan).
func ExpectedPermissionClass(p rbac.Permission) rbac.RouteClass {
	switch {
	case p.Scope == rbac.ScopeGlobal, p.Extra, p.Dangerous, neverPermissions[p.Name]:
		return rbac.RouteClassNever
	case p.Scope == rbac.ScopeEnvironment && p.MinRole == rbac.RoleViewer:
		return rbac.RouteClassRead
	}
	return rbac.RouteClassWrite
}

// e is an environment route's path under /api/env/{envId}.
func e(path string) string { return "/api/env/{envId}" + path }

// handRouteClasses is the hand list, keyed "METHOD path": every SelfService
// route (48, which have no permission to inherit a class from: D-07, D-08, CP-6
// and the D-06 analogy for audit) and every Perm route an annotation makes
// stricter (D-07, D-08, CP-2, CP-5 and the shells.manage routes).
var handRouteClasses = map[string]rbac.RouteClass{
	// SelfService, Read (20): the lists and lookups D-07 names, and CP-6's thirteen.
	"GET /api/environments":                   rbac.RouteClassRead,
	"GET /api/environments/warnings":          rbac.RouteClassRead,
	"GET /api/fleet/failing":                  rbac.RouteClassRead,
	"GET /api/fleet/pools":                    rbac.RouteClassRead,
	"GET /api/fleet/summary":                  rbac.RouteClassRead,
	"GET /api/fleet/updates":                  rbac.RouteClassRead,
	"GET /api/git/credentials":                rbac.RouteClassRead,
	"GET /api/git/credentials/{credentialId}": rbac.RouteClassRead,
	"GET /api/git/repos":                      rbac.RouteClassRead,
	"GET /api/git/repos/{repoId}":             rbac.RouteClassRead,
	"GET /api/janitor-jobs":                   rbac.RouteClassRead,
	"GET /api/jobs/{jobId}":                   rbac.RouteClassRead, // D-07 (Phase 43)
	"GET /api/me":                             rbac.RouteClassRead,
	"GET /api/pulls":                          rbac.RouteClassRead,
	"GET /api/pulls/{jobId}":                  rbac.RouteClassRead,
	"GET /api/search":                         rbac.RouteClassRead,
	"GET /api/stack-jobs":                     rbac.RouteClassRead,
	"GET /api/stacks":                         rbac.RouteClassRead,
	"GET /api/update-jobs":                    rbac.RouteClassRead,
	"GET /api/vulns/findings":                 rbac.RouteClassRead,
	"POST /api/fleet/updates/check":           rbac.RouteClassWrite, // SelfService, Write (4): D-07
	"POST /api/fleet/updates/run":             rbac.RouteClassWrite,
	"POST /api/fleet/updates/skip":            rbac.RouteClassWrite,
	"POST /api/pulls/{jobId}/cancel":          rbac.RouteClassWrite, // CP-8
	"GET /api/audit":                          rbac.RouteClassNever, // SelfService, Never (8): audit by analogy with D-06
	"GET /api/audit/actors":                   rbac.RouteClassNever,
	"GET /api/audit/export":                   rbac.RouteClassNever,
	"GET /api/registries":                     rbac.RouteClassNever, // CP-6: credential metadata
	"GET /api/registries/alerts":              rbac.RouteClassNever,
	"GET /api/registries/{credentialId}":      rbac.RouteClassNever,
	"GET /api/registries/tags":                rbac.RouteClassNever,       // D-07: outbound lookup with stored credentials
	"POST /api/registries/tags/details":       rbac.RouteClassNever,       // CP-5, CP-6
	"POST /api/auth/logout":                   rbac.RouteClassSessionOnly, // SelfService, SessionOnly (17): D-08
	"POST /api/me/password":                   rbac.RouteClassSessionOnly,
	"GET /api/me/profile":                     rbac.RouteClassSessionOnly,
	"PATCH /api/me/profile":                   rbac.RouteClassSessionOnly,
	"GET /api/me/recent-environments":         rbac.RouteClassSessionOnly,
	"PUT /api/me/recent-environments/{envId}": rbac.RouteClassSessionOnly,
	"GET /api/me/sessions":                    rbac.RouteClassSessionOnly,
	"POST /api/me/sessions/revoke-others":     rbac.RouteClassSessionOnly,
	"DELETE /api/me/sessions/{publicId}":      rbac.RouteClassSessionOnly,
	"GET /api/me/tokens":                      rbac.RouteClassSessionOnly,
	"POST /api/me/tokens":                     rbac.RouteClassSessionOnly,
	"DELETE /api/me/tokens/{id}":              rbac.RouteClassSessionOnly,
	"POST /api/me/tokens/{id}/rotate":         rbac.RouteClassSessionOnly,
	"GET /api/me/warnings":                    rbac.RouteClassSessionOnly,
	"GET /api/me/shell-preferences":           rbac.RouteClassSessionOnly,
	"GET /api/environments/stream":            rbac.RouteClassSessionOnly, // CP-6: long-lived stream
	"GET /api/pulls/{jobId}/stream":           rbac.RouteClassSessionOnly, // CP-6: long-lived stream

	// Perm overrides, SessionOnly: service accounts (D-18, AM-03). Managing them is for a signed-in instance
	// admin, so no token reaches them, read or write.
	"GET /api/service-accounts":                               rbac.RouteClassSessionOnly,
	"POST /api/service-accounts":                              rbac.RouteClassSessionOnly,
	"GET /api/service-accounts/{id}":                          rbac.RouteClassSessionOnly,
	"PATCH /api/service-accounts/{id}":                        rbac.RouteClassSessionOnly,
	"DELETE /api/service-accounts/{id}":                       rbac.RouteClassSessionOnly,
	"POST /api/service-accounts/{id}/disable":                 rbac.RouteClassSessionOnly,
	"POST /api/service-accounts/{id}/enable":                  rbac.RouteClassSessionOnly,
	"GET /api/service-accounts/{id}/tokens":                   rbac.RouteClassSessionOnly,
	"POST /api/service-accounts/{id}/tokens":                  rbac.RouteClassSessionOnly,
	"DELETE /api/service-accounts/{id}/tokens/{tokenId}":      rbac.RouteClassSessionOnly,
	"POST /api/service-accounts/{id}/tokens/{tokenId}/rotate": rbac.RouteClassSessionOnly,

	// Perm overrides, SessionOnly: every token on the server (Phase 44 D-06). Listing and stopping the tokens of
	// somebody else is for a signed-in instance admin, so no token reaches it, read or write.
	"GET /api/tokens":         rbac.RouteClassSessionOnly,
	"DELETE /api/tokens/{id}": rbac.RouteClassSessionOnly,

	// Perm overrides, Never (16): logs are unmasked (D-07, CP-5), janitor
	// evidence carries log lines (CP-5), volume sizes walk every node (D-07),
	// tag lookups use stored credentials (D-07, CP-5), the scan-policy PUT
	// changes policy under images.read (CP-2), and turning on git auto-deploy
	// registers an automation that runs with the owner's full authority after
	// the token is gone (review WR-01).
	"GET " + e("/containers/{containerId}/logs"):             rbac.RouteClassNever,
	"GET " + e("/containers/{containerId}/logs/download"):    rbac.RouteClassNever,
	"GET " + e("/containers/{containerId}/logs/stream"):      rbac.RouteClassNever,
	"GET " + e("/services/{serviceId}/logs"):                 rbac.RouteClassNever,
	"GET " + e("/services/{serviceId}/logs/download"):        rbac.RouteClassNever,
	"GET " + e("/services/{serviceId}/logs/stream"):          rbac.RouteClassNever,
	"GET " + e("/stacks/{stackId}/logs/download"):            rbac.RouteClassNever,
	"GET " + e("/stacks/{stackId}/logs/stream"):              rbac.RouteClassNever,
	"GET " + e("/unmanaged-stacks/{name}/logs/download"):     rbac.RouteClassNever,
	"GET " + e("/unmanaged-stacks/{name}/logs/stream"):       rbac.RouteClassNever,
	"GET " + e("/janitor/runs/{runId}/items/{seq}/evidence"): rbac.RouteClassNever,
	"GET " + e("/volumes/sizes"):                             rbac.RouteClassNever,
	"GET " + e("/images/tags"):                               rbac.RouteClassNever,
	"POST " + e("/images/tags/details"):                      rbac.RouteClassNever,
	"PUT " + e("/vulns/scan/policy"):                         rbac.RouteClassNever,
	"PUT " + e("/stacks/{stackId}/git/auto-deploy"):          rbac.RouteClassNever,

	// Perm overrides, SessionOnly (8): shells, the shell WebSocket and shell
	// administration, and the two credential reveals (D-07, D-08).
	"POST " + e("/containers/{containerId}/shell"):           rbac.RouteClassSessionOnly,
	"GET " + e("/shell-sessions/{sessionId}/ws"):             rbac.RouteClassSessionOnly,
	"GET " + e("/shells"):                                    rbac.RouteClassSessionOnly,
	"DELETE " + e("/shells/{shellId}"):                       rbac.RouteClassSessionOnly,
	"GET " + e("/active-shells"):                             rbac.RouteClassSessionOnly,
	"DELETE " + e("/active-shells/{shellId}"):                rbac.RouteClassSessionOnly,
	"POST " + e("/stacks/{stackId}/files/reveal"):            rbac.RouteClassSessionOnly,
	"POST " + e("/stacks/{stackId}/variables/{name}/reveal"): rbac.RouteClassSessionOnly,
}

// ExpectedRouteClass is the class route rec should have: Public for a Public
// route, the hand list's class for a route in it, and ExpectedPermissionClass of
// its permission for any other Perm route. It is false for an Exempt record, a
// SelfService route missing from the hand list, and a permission rbac does not
// know: each of those is a route nobody has classed.
func ExpectedRouteClass(rec httpx.RouteRecord) (rbac.RouteClass, bool) {
	if rec.Exempt {
		return rbac.RouteClassNever, false
	}
	if rec.Req.Public {
		return rbac.RouteClassPublic, true
	}
	if class, ok := handRouteClasses[rec.Method+" "+rec.Path]; ok {
		return class, true
	}
	if rec.Req.SelfService || rec.Req.Perm == "" {
		return rbac.RouteClassNever, false
	}
	p, ok := rbac.Lookup(rec.Req.Perm)
	if !ok {
		return rbac.RouteClassNever, false
	}
	return ExpectedPermissionClass(p), true
}

// ExpectedTokenVerdict is the problem code D-03 refuses a token of mode with on
// a route of class called with method, or "" when the token gets through to the
// Checker. No route is ReadSafe (D-04), so there is no ReadSafe input.
//
// writesOn is whether write tokens are switched on (D-15). With writes off a
// stored write scope acts as a read scope, so where the write scope would pass
// and a read scope is refused token_read_only the answer is api_writes_disabled
// instead; every other expectation is unchanged, and session_required and
// token_not_permitted are never relabelled. It is written from the rules, never
// from the rbac verdict function or the Checker, so the code under test cannot vouch for
// itself.
func ExpectedTokenVerdict(class rbac.RouteClass, method string, mode rbac.TokenMode, writesOn bool) string {
	verdict := expectedModeVerdict(class, method, mode)
	if mode == rbac.TokenModeWrite && !writesOn && verdict == "" &&
		expectedModeVerdict(class, method, rbac.TokenModeRead) == rbac.TokenReadOnly {
		return rbac.TokenWritesDisabled
	}
	return verdict
}

// expectedModeVerdict is the D-03 verdict with write tokens on.
func expectedModeVerdict(class rbac.RouteClass, method string, mode rbac.TokenMode) string {
	if mode != rbac.TokenModeRead && mode != rbac.TokenModeWrite {
		return rbac.TokenNotPermitted
	}
	isRead := method == http.MethodGet || method == http.MethodHead
	switch class {
	case rbac.RouteClassPublic:
		return ""
	case rbac.RouteClassSessionOnly:
		return rbac.TokenSessionRequired
	case rbac.RouteClassRead:
		if mode == rbac.TokenModeRead && !isRead {
			return rbac.TokenReadOnly
		}
		return ""
	case rbac.RouteClassWrite:
		if mode == rbac.TokenModeRead {
			return rbac.TokenReadOnly
		}
		return ""
	}
	return rbac.TokenNotPermitted
}

// ExpectedRouteKeys are the "METHOD path" keys of the hand list, sorted, so a
// test can fail on an entry that no longer matches a route.
func ExpectedRouteKeys() []string {
	keys := make([]string, 0, len(handRouteClasses))
	for k := range handRouteClasses {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
