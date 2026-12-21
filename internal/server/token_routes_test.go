// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"cmp"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/server"
	"github.com/ianglennon/tierplan/internal/server/servertest"
)

// updateTokenRoutes reports the -update flag, which rewrites docs/token-routes.md
// from the router: go test ./internal/server -run '^TestDocsTokenRoutesMatchTheRouter$' -args -update
// (make gen does it). Read the diff before committing it: every class change shows up there (D-13).
//
// A dependency of this test binary (gotest.tools/v3) already defines a bool -update flag, and a
// second flag.Bool("update") would panic, so the flag is shared: it is defined here only when no
// imported package has defined it.
var updateTokenRoutes = sharedUpdateFlag()

func sharedUpdateFlag() func() bool {
	if flag.Lookup("update") == nil {
		flag.Bool("update", false, "rewrite docs/token-routes.md")
	}
	return func() bool {
		f := flag.Lookup("update")
		return f != nil && f.Value.String() == "true"
	}
}

// tokenRoutesDoc is the generated table of every route's token class.
const tokenRoutesDoc = "../../docs/token-routes.md" //nolint:gosec // G101: a file path, not a credential

// TestDocsTokenRoutesMatchTheRouter keeps docs/token-routes.md equal to what the
// router registers (D-13): a class change without make gen fails here, in make
// docs-check and in make gen-check.
func TestDocsTokenRoutesMatchTheRouter(t *testing.T) {
	routes := server.NewRouter(server.RouterDeps{}).Routes()
	got, rows := renderTokenRoutes(t, routes, rbac.DefaultRegistry())
	if rows != len(routes) {
		t.Fatalf("the table has %d rows for %d route records", rows, len(routes))
	}
	if updateTokenRoutes() {
		if err := os.WriteFile(tokenRoutesDoc, []byte(got), 0o644); err != nil { //nolint:gosec // a committed doc, world-readable like the rest
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(tokenRoutesDoc) //nolint:gosec // a fixed repository path
	if err != nil {
		t.Fatalf("read docs/token-routes.md: %v (run make gen)", err)
	}
	if got == string(want) {
		return
	}
	gotLines, wantLines := strings.Split(got, "\n"), strings.Split(string(want), "\n")
	for i := range max(len(gotLines), len(wantLines)) {
		var g, w string
		if i < len(gotLines) {
			g = gotLines[i]
		}
		if i < len(wantLines) {
			w = wantLines[i]
		}
		if g != w {
			t.Fatalf("docs/token-routes.md is out of date: run make gen\nfirst difference at line %d:\ncommitted: %s\nrouter:    %s", i+1, w, g)
		}
	}
	t.Fatal("docs/token-routes.md is out of date: run make gen")
}

// renderTokenRoutes is the text of docs/token-routes.md and its number of table rows.
func renderTokenRoutes(t *testing.T, routes []httpx.RouteRecord, reg rbac.Registry) (string, int) {
	t.Helper()
	routes = slices.Clone(routes)
	slices.SortFunc(routes, func(a, b httpx.RouteRecord) int {
		return cmp.Or(cmp.Compare(a.Path, b.Path), cmp.Compare(a.Method, b.Method))
	})

	readScope := &rbac.TokenScope{ID: "doc", Mode: rbac.TokenModeRead, EnvScope: rbac.TokenEnvsAll}
	writeScope := &rbac.TokenScope{ID: "doc", Mode: rbac.TokenModeWrite, EnvScope: rbac.TokenEnvsAll}

	counts := map[string]int{}
	var table strings.Builder
	table.WriteString("| Method | Path | Requirement | Permission class | Annotation | Effective class | ReadSafe | Read scope | Write scope | Reason |\n")
	table.WriteString("|---|---|---|---|---|---|---|---|---|---|\n")
	for _, rec := range routes {
		effective, requirement, permClass, annotation, readSafe := "exempt", "exempt", "-", "-", ""
		readVerdict, writeVerdict := "allow", "allow"
		if !rec.Exempt {
			need := rec.Req
			class, err := reg.TokenRouteClass(need)
			if err != nil {
				t.Fatalf("%s %s: no token class: %v", rec.Method, rec.Path, err)
			}
			effective = class.String()
			switch {
			case need.Public:
				requirement = "public"
			case need.SelfService:
				requirement = "self-service"
			default:
				requirement = fmt.Sprintf("perm %s (%s)", need.Perm, scopeName(need.Scope))
				if p, ok := reg.Lookup(need.Perm); ok {
					permClass = p.TokenClass.String()
				}
			}
			if !need.Public {
				annotation = need.Token.String()
			}
			if need.Token == rbac.RouteTokenReadSafe {
				readSafe = "yes"
			}
			if !need.Public {
				isReadSafe := need.Token == rbac.RouteTokenReadSafe
				readVerdict = verdictName(rbac.TokenVerdict(class, isReadSafe, rec.Method, readScope))
				writeVerdict = verdictName(rbac.TokenVerdict(class, isReadSafe, rec.Method, writeScope))
			}
		}
		counts[effective]++
		cells := []string{rec.Method, rec.Path, requirement, permClass, annotation, effective, readSafe, readVerdict, writeVerdict, rec.Req.TokenReason}
		for i, c := range cells {
			cells[i] = strings.ReplaceAll(c, "|", `\|`)
		}
		table.WriteString(strings.TrimRight("| "+strings.Join(cells, " | ")+" |", " ") + "\n")
	}

	classes := []string{"read", "write", "never", "session-only", "public", "exempt"}
	var countParts []string
	for _, c := range classes {
		countParts = append(countParts, fmt.Sprintf("%s %d", c, counts[c]))
	}

	var b strings.Builder
	b.WriteString("<!-- Code generated by go test ./internal/server -run TestDocsTokenRoutesMatchTheRouter -update; DO NOT EDIT. -->\n")
	b.WriteString("<!-- SPDX-License-Identifier: Apache-2.0 -->\n")
	b.WriteString("<!-- SPDX-FileCopyrightText: 2026 The TierPlan Authors -->\n")
	b.WriteString("\n# Token classes of every route\n\n")
	b.WriteString("This page lists every route the server registers and what an API token scope meets on it. ")
	b.WriteString("A route's permission gives its class, as listed in [permissions.md](permissions.md); ")
	b.WriteString("a route annotation can only make a route stricter than its permission, and on a self-service route, which has no permission, the annotation is the class. ")
	b.WriteString("The method is the second condition: a read scope may call a read-class route only with GET or HEAD, unless the route is marked ReadSafe. ")
	b.WriteString("OpenAPI's `x-tierplan-token` gives the least token a route accepts, so a read-class route called with a method other than GET or HEAD, such as a preview or a check sent with POST, is write there, because a read token is refused on it. ")
	b.WriteString("Read scope and Write scope show what each kind of token gets: allow, or the problem code it is refused with. ")
	b.WriteString("The page is generated from the router by `make gen`; do not edit it by hand.\n\n")
	fmt.Fprintf(&b, "%d routes by effective class: %s.\n\n", len(routes), strings.Join(countParts, ", "))
	b.WriteString(table.String())
	return b.String(), len(routes)
}

// scopeName is a permission scope as the table prints it.
func scopeName(s rbac.Scope) string {
	switch s {
	case rbac.ScopeGlobal:
		return "global"
	case rbac.ScopeEnvironment:
		return "environment"
	}
	return fmt.Sprintf("scope %d", s)
}

// verdictName is a token verdict as the table prints it.
func verdictName(v string) string {
	if v == "" {
		return "allow"
	}
	return v
}

// routeKey is a route record's "METHOD path".
func routeKey(rec httpx.RouteRecord) string { return rec.Method + " " + rec.Path }

// TestTokenRouteClassesCoverEveryRoute walks the router (D-12): every route that
// is not Exempt has a class rbac can compute, that class equals the one
// servertest expects from rules and a hand list written apart from rbac's
// classification code (D-14), and so do the verdicts of a read and a write
// scope. A route rbac cannot class, or one the expectations do not cover, fails
// here by name.
func TestTokenRouteClassesCoverEveryRoute(t *testing.T) {
	reg := rbac.DefaultRegistry()
	routes := server.NewRouter(server.RouterDeps{}).Routes()
	seen := map[string]bool{}
	shapes := map[string]int{}
	judged, exempt := 0, 0
	for _, rec := range routes {
		key := routeKey(rec)
		seen[key] = true
		if rec.Exempt {
			exempt++
			continue
		}
		got, err := reg.TokenRouteClass(rec.Req)
		if err != nil {
			t.Errorf("%s: no token class: %v", key, err)
			continue
		}
		if rec.Req.SelfService && rec.Req.Token == rbac.RouteTokenUnset {
			t.Errorf("%s: a self-service route with no token annotation (D-02)", key)
		}
		want, ok := servertest.ExpectedRouteClass(rec)
		if !ok {
			t.Errorf("%s: no expected class: add it to servertest's hand list after review", key)
			continue
		}
		if got != want {
			t.Errorf("%s: class %s, expected %s", key, got, want)
			continue
		}
		for _, mode := range []rbac.TokenMode{rbac.TokenModeRead, rbac.TokenModeWrite} {
			scope := &rbac.TokenScope{ID: "tok", Mode: mode, EnvScope: rbac.TokenEnvsAll}
			v := rbac.TokenVerdict(got, rec.Req.Token == rbac.RouteTokenReadSafe, rec.Method, scope)
			if rec.Req.Public {
				v = "" // the gate never runs on a Public route
			}
			if exp := servertest.ExpectedTokenVerdict(want, rec.Method, mode, true); v != exp {
				t.Errorf("%s: %s scope verdict %q, expected %q", key, mode, v, exp)
			}
		}
		judged++
		shape := "perm by rule"
		switch {
		case rec.Req.Public:
			shape = "public"
		case rec.Req.SelfService:
			shape = "self-service"
		case rec.Req.Token != rbac.RouteTokenUnset:
			shape = "perm override"
		}
		shapes[shape+" "+got.String()]++
	}
	for _, k := range servertest.ExpectedRouteKeys() {
		if !seen[k] {
			t.Errorf("servertest's hand list has %s, which matches no route: remove it", k)
		}
	}
	keys := make([]string, 0, len(shapes))
	for k := range shapes {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		t.Logf("%-28s %d", k, shapes[k])
	}
	t.Logf("judged %d of %d route records (%d exempt)", judged, len(routes), exempt)
	if judged != len(routes)-exempt {
		t.Errorf("judged %d routes, want every non-Exempt record: %d", judged, len(routes)-exempt)
	}
}

// TestTokenSessionOnlyUnderMeAndAuth pins D-08: a token cannot touch the
// caller's own account or session, so every self-service route under /api/me
// and /api/auth is SessionOnly, except GET /api/me, which is Read (D-07).
func TestTokenSessionOnlyUnderMeAndAuth(t *testing.T) {
	reg := rbac.DefaultRegistry()
	n := 0
	for _, rec := range server.NewRouter(server.RouterDeps{}).Routes() {
		if rec.Exempt || !rec.Req.SelfService {
			continue
		}
		under := func(prefix string) bool { return rec.Path == prefix || strings.HasPrefix(rec.Path, prefix+"/") }
		if !under("/api/me") && !under("/api/auth") {
			continue
		}
		n++
		want := rbac.RouteClassSessionOnly
		if routeKey(rec) == "GET /api/me" {
			want = rbac.RouteClassRead
		}
		if got, err := reg.TokenRouteClass(rec.Req); err != nil || got != want {
			t.Errorf("%s: class %s (err %v), want %s (D-08)", routeKey(rec), got, err, want)
		}
	}
	if n == 0 {
		t.Fatal("no self-service route under /api/me or /api/auth: the walk found nothing")
	}
}

// TestTokenSessionOnlyServiceAccountRoutes pins D-18 and AM-03: every route under /api/service-accounts is
// SessionOnly, so a token never manages a service account and a route added there later cannot default to
// another class.
func TestTokenSessionOnlyServiceAccountRoutes(t *testing.T) {
	reg := rbac.DefaultRegistry()
	n := 0
	for _, rec := range server.NewRouter(server.RouterDeps{}).Routes() {
		if rec.Exempt || (rec.Path != "/api/service-accounts" && !strings.HasPrefix(rec.Path, "/api/service-accounts/")) {
			continue
		}
		n++
		if got, err := reg.TokenRouteClass(rec.Req); err != nil || got != rbac.RouteClassSessionOnly {
			t.Errorf("%s: class %s (err %v), want %s (D-18)", routeKey(rec), got, err, rbac.RouteClassSessionOnly)
		}
	}
	if n == 0 {
		t.Fatal("no route under /api/service-accounts: the walk found nothing")
	}
}

// TestTokenSessionOnlyAdminTokenRoutes pins D-06: every route at /api/tokens or under it is SessionOnly and needs
// users.manage at the instance, so a token never manages another person's token and a route added there later
// cannot default to another class or a weaker permission.
func TestTokenSessionOnlyAdminTokenRoutes(t *testing.T) {
	reg := rbac.DefaultRegistry()
	n := 0
	for _, rec := range server.NewRouter(server.RouterDeps{}).Routes() {
		if rec.Exempt || (rec.Path != "/api/tokens" && !strings.HasPrefix(rec.Path, "/api/tokens/")) {
			continue
		}
		n++
		if got, err := reg.TokenRouteClass(rec.Req); err != nil || got != rbac.RouteClassSessionOnly {
			t.Errorf("%s: class %s (err %v), want %s (D-06)", routeKey(rec), got, err, rbac.RouteClassSessionOnly)
		}
		if rec.Req.Perm != rbac.PermUsersManage || rec.Req.Scope != rbac.ScopeGlobal {
			t.Errorf("%s: needs %q at scope %v, want %q at the instance (D-06)", routeKey(rec), rec.Req.Perm, rec.Req.Scope, rbac.PermUsersManage)
		}
	}
	if n == 0 {
		t.Fatal("no route under /api/tokens: the walk found nothing")
	}
}

// reviewedReadClassWrites are the routes whose class is Read and whose method is
// not GET or HEAD (research table C, less POST .../images/tags/details and PUT
// .../vulns/scan/policy, which are Never): a read scope is refused on them by the
// method rule alone, a write scope gets through (D-03, D-07). A route that joins
// this set is added here after review, never by widening a rule.
var reviewedReadClassWrites = []string{
	"POST /api/env/{envId}/address-space/subnet-check",
	"POST /api/env/{envId}/janitor/preview",
	"POST /api/env/{envId}/janitor/schedule-preview",
	"POST /api/env/{envId}/reconnect",
	"POST /api/env/{envId}/registries/resolve",
	"POST /api/env/{envId}/service-jobs/{jobId}/cancel",
	"POST /api/env/{envId}/stacks/{stackId}/check",
	"POST /api/env/{envId}/stacks/{stackId}/git/check",
	"POST /api/env/{envId}/stacks/{stackId}/render",
	"POST /api/env/{envId}/unmanaged-stacks/{name}/adopt-check",
	"POST /api/env/{envId}/updates/schedule-preview",
	"POST /api/env/{envId}/vulns/scan/schedule-preview",
}

// TestTokenReadClassNonGETRoutesAreReviewed pins D-03 and D-07: the set of
// Read-class routes called with a method other than GET or HEAD is exactly the
// reviewed list, and each refuses a read scope with token_read_only and lets a
// write scope through.
func TestTokenReadClassNonGETRoutesAreReviewed(t *testing.T) {
	reg := rbac.DefaultRegistry()
	readScope := &rbac.TokenScope{ID: "tok", Mode: rbac.TokenModeRead, EnvScope: rbac.TokenEnvsAll}
	writeScope := &rbac.TokenScope{ID: "tok", Mode: rbac.TokenModeWrite, EnvScope: rbac.TokenEnvsAll}
	var found []string
	for _, rec := range server.NewRouter(server.RouterDeps{}).Routes() {
		if rec.Exempt || rec.Method == "GET" || rec.Method == "HEAD" {
			continue
		}
		class, err := reg.TokenRouteClass(rec.Req)
		if err != nil || class != rbac.RouteClassRead {
			continue
		}
		found = append(found, routeKey(rec))
		readSafe := rec.Req.Token == rbac.RouteTokenReadSafe
		if v := rbac.TokenVerdict(class, readSafe, rec.Method, readScope); v != rbac.TokenReadOnly {
			t.Errorf("%s: read scope verdict %q, want %q", routeKey(rec), v, rbac.TokenReadOnly)
		}
		if v := rbac.TokenVerdict(class, readSafe, rec.Method, writeScope); v != "" {
			t.Errorf("%s: write scope verdict %q, want it let through", routeKey(rec), v)
		}
	}
	slices.Sort(found)
	want := slices.Sorted(slices.Values(reviewedReadClassWrites))
	for _, k := range found {
		if !slices.Contains(want, k) {
			t.Errorf("%s is a Read-class route on a non-GET method and is not in the reviewed list: review it", k)
		}
	}
	for _, k := range want {
		if !slices.Contains(found, k) {
			t.Errorf("%s is in the reviewed list but is not a Read-class non-GET route", k)
		}
	}
	for _, k := range []string{"POST /api/env/{envId}/reconnect", "POST /api/env/{envId}/service-jobs/{jobId}/cancel"} {
		if !slices.Contains(want, k) {
			t.Errorf("the reviewed list must name %s (D-07)", k)
		}
	}
}

// TestTokenNoRouteIsReadSafe pins D-04: the ReadSafe list ships empty in Phase
// 39. Marking a route ReadSafe needs a test that its handler writes nothing.
func TestTokenNoRouteIsReadSafe(t *testing.T) {
	for _, rec := range server.NewRouter(server.RouterDeps{}).Routes() {
		if rec.Req.Token == rbac.RouteTokenReadSafe {
			t.Errorf("%s is ReadSafe; D-04 ships none", routeKey(rec))
		}
	}
}
