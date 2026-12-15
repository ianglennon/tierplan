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
const tokenRoutesDoc = "../../docs/token-routes.md"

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
