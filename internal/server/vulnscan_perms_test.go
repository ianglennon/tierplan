// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/pflag"

	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/server"
)

// vulnPermsRoute is what one vulnerability route must require and write (D-17,
// D-18). It is written by hand: a route, a permission or an audit action added
// later fails the enumeration until this table names it.
type vulnPermsRoute struct {
	perm  rbac.Perm
	scope rbac.Scope
	// selfService marks a route any signed-in user may call: it names no permission, and the route filters what it
	// answers by the caller's own grants.
	selfService bool
	// audit are the vuln.* actions the route writes; its OpenAPI description must
	// name each.
	audit []string
	// fieldPerms are the per-field permissions of a policy route (D-17), each
	// named in the route's description.
	fieldPerms []rbac.Perm
	// unaudited is the reason a write route writes no audit row.
	unaudited string
	// guarded marks a plain route mounted with Router.Guarded (a stream): it is
	// not in openapi.json, so it has no description to check.
	guarded bool
}

const (
	vulnPermsEnv = "/api/env/{envId}/vulns"
)

// vulnPermsRoutes is the table: every route whose path contains /vulns and not
// /vulndb.
var vulnPermsRoutes = map[string]vulnPermsRoute{
	// Phase 32: the scan policy.
	"GET /api/settings/vulns/scan": {perm: rbac.PermSettingsRead, scope: rbac.ScopeGlobal},
	"PUT /api/settings/vulns/scan": {perm: rbac.PermSettingsWrite, scope: rbac.ScopeGlobal,
		audit: []string{"vuln.scan_defaults_changed", "vuln.thresholds_changed"}},
	"GET " + vulnPermsEnv + "/scan/policy": {perm: rbac.PermImagesRead, scope: rbac.ScopeEnvironment},
	"POST " + vulnPermsEnv + "/scan/schedule-preview": {perm: rbac.PermEnvironmentsRead, scope: rbac.ScopeEnvironment,
		unaudited: "a preview parses a cron expression and writes nothing"},
	"PUT " + vulnPermsEnv + "/scan/policy": {perm: rbac.PermImagesRead, scope: rbac.ScopeEnvironment,
		audit: []string{"vuln.scan_policy_changed", "vuln.thresholds_changed"},
		fieldPerms: []rbac.Perm{rbac.PermVulnsToggle, rbac.PermVulnsSchedule, rbac.PermVulnsShare,
			rbac.PermVulnsPolicy}},

	// Phase 32: images, scans and jobs.
	"GET " + vulnPermsEnv + "/images":       {perm: rbac.PermImagesRead, scope: rbac.ScopeEnvironment},
	"GET " + vulnPermsEnv + "/images/{key}": {perm: rbac.PermImagesRead, scope: rbac.ScopeEnvironment},
	"POST " + vulnPermsEnv + "/scan": {perm: rbac.PermVulnsScan, scope: rbac.ScopeEnvironment,
		audit: []string{"vuln.scan_started"}},
	"GET " + vulnPermsEnv + "/scan/jobs/{jobId}": {perm: rbac.PermImagesRead, scope: rbac.ScopeEnvironment},
	"GET " + vulnPermsEnv + "/scan/jobs/{jobId}/stream": {perm: rbac.PermImagesRead, scope: rbac.ScopeEnvironment,
		guarded: true},
	"POST " + vulnPermsEnv + "/scan/jobs/{jobId}/cancel": {perm: rbac.PermVulnsScan, scope: rbac.ScopeEnvironment,
		unaudited: "cancelling stops queued work and stores nothing"},

	// Phase 34: the cross-environment findings; each environment it answers needs images.read, checked inside the route.
	"GET /api/vulns/findings": {selfService: true},

	// Phase 33: the summary.
	"GET " + vulnPermsEnv + "/summary": {perm: rbac.PermImagesRead, scope: rbac.ScopeEnvironment},

	// Phase 33: the ignores of one environment.
	"GET " + vulnPermsEnv + "/ignores": {perm: rbac.PermImagesRead, scope: rbac.ScopeEnvironment},
	"POST " + vulnPermsEnv + "/ignores": {perm: rbac.PermVulnsIgnore, scope: rbac.ScopeEnvironment,
		audit: []string{"vuln.ignore_created"}},
	"PATCH " + vulnPermsEnv + "/ignores/{id}": {perm: rbac.PermVulnsIgnore, scope: rbac.ScopeEnvironment,
		audit: []string{"vuln.ignore_changed"}},
	"DELETE " + vulnPermsEnv + "/ignores/{id}": {perm: rbac.PermVulnsIgnore, scope: rbac.ScopeEnvironment,
		audit: []string{"vuln.ignore_removed"}},

	// Phase 33: the ignores of every environment.
	"GET /api/vulns/ignores": {perm: rbac.PermVulnsIgnoreAll, scope: rbac.ScopeGlobal},
	"POST /api/vulns/ignores": {perm: rbac.PermVulnsIgnoreAll, scope: rbac.ScopeGlobal,
		audit: []string{"vuln.ignore_created"}},
	"PATCH /api/vulns/ignores/{id}": {perm: rbac.PermVulnsIgnoreAll, scope: rbac.ScopeGlobal,
		audit: []string{"vuln.ignore_changed"}},
	"DELETE /api/vulns/ignores/{id}": {perm: rbac.PermVulnsIgnoreAll, scope: rbac.ScopeGlobal,
		audit: []string{"vuln.ignore_removed"}},

	// Phase 33: alert mutes.
	"GET " + vulnPermsEnv + "/alerts/mutes": {perm: rbac.PermImagesRead, scope: rbac.ScopeEnvironment},
	"PUT " + vulnPermsEnv + "/alerts/mutes/{repository}": {perm: rbac.PermVulnsIgnore, scope: rbac.ScopeEnvironment,
		audit: []string{"vuln.alerts_muted"}},
	"DELETE " + vulnPermsEnv + "/alerts/mutes/{repository}": {perm: rbac.PermVulnsIgnore, scope: rbac.ScopeEnvironment,
		audit: []string{"vuln.alerts_unmuted"}},
}

// vulnPermsSystemActions are written by the system, not by a route.
var vulnPermsSystemActions = []string{
	"vuln.ignore_expired", "vuln.report_refused", "vuln.result_source_revoked",
	// Written by the scan-before-switch gate (phase 35, GATE-04), one row per refused or overridden image.
	"vuln.block_recorded", "vuln.override_used",
}

// vulnPermsBodyFieldRoutes are the routes outside /vulns whose body field asks for a vulnerability permission of its own
// (phase 35, D-15): the route's own requirement is the first, and the field is refused before anything starts for a caller
// without the second. The route's OpenAPI description must name the permission.
var vulnPermsBodyFieldRoutes = map[string]struct {
	perm  rbac.Perm
	field rbac.Perm
}{
	"POST /api/env/{envId}/stacks/{stackId}/deploys": {perm: rbac.PermStacksDeploy, field: rbac.PermVulnsOverride},
}

func vulnPermsServer(t *testing.T) *server.Server {
	t.Helper()
	fl := pflag.NewFlagSet("vulnperms", pflag.ContinueOnError)
	config.BindFlags(fl)
	env := map[string]string{"TIERPLAN_DATA_DIR": t.TempDir() + "/data"}
	cfg, err := config.Load(fl, func(k string) string { return env[k] }, os.ReadFile)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := server.Build(context.Background(), cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	return srv
}

// vulnPermsOpenAPI reads the committed contract: path, lower-case method, description.
func vulnPermsOpenAPI(t *testing.T) map[string]map[string]struct {
	Description string `json:"description"`
} {
	t.Helper()
	raw, err := os.ReadFile("../../openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Paths map[string]map[string]struct {
			Description string `json:"description"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Paths
}

// vulnPermsAuditActions parses the vuln.* string values of the ActionVuln*
// constants of internal/audit/audit.go.
func vulnPermsAuditActions(t *testing.T) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "../../internal/audit/audit.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	ast.Inspect(f, func(n ast.Node) bool {
		vs, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for i, name := range vs.Names {
			if !strings.HasPrefix(name.Name, "ActionVuln") || i >= len(vs.Values) {
				continue
			}
			lit, ok := vs.Values[i].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				continue
			}
			v, err := strconv.Unquote(lit.Value)
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(v, "vuln.") {
				out = append(out, v)
			}
		}
		return true
	})
	return out
}

func vulnPermsSortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// vulnPermsIsDB reports a route of the vulnerability database (Phase 31), which
// is not a findings route: /api/settings/vulns/db and /api/env/{envId}/vulns/db.
func vulnPermsIsDB(path string) bool {
	return strings.Contains(path, "/vulndb") || strings.HasSuffix(path, "/vulns/db") || strings.Contains(path, "/vulns/db/")
}

func vulnPermsIsWrite(method string) bool {
	return method != "GET" && method != "HEAD"
}

func TestVulnPermissionAuditEnumeration(t *testing.T) {
	srv := vulnPermsServer(t)

	t.Run("routes", func(t *testing.T) {
		registered := map[string]bool{}
		for _, rec := range srv.Routes() {
			if vulnPermsIsDB(rec.Path) || !strings.Contains(rec.Path, "/vulns") {
				continue
			}
			key := rec.Method + " " + rec.Path
			registered[key] = true
			want, ok := vulnPermsRoutes[key]
			if !ok {
				t.Errorf("route %s is registered (needs %q on %v) but is not in the vulnPermsRoutes table: decide its permission and audit row", key, rec.Req.Perm, rec.Req.Scope)
				continue
			}
			if rec.Req.Perm != want.perm || rec.Req.Scope != want.scope || rec.Req.SelfService != want.selfService {
				t.Errorf("route %s requires %q at %v (self-service %v), the table says %q at %v (self-service %v)", key, rec.Req.Perm, rec.Req.Scope, rec.Req.SelfService, want.perm, want.scope, want.selfService)
			}
		}
		for _, key := range vulnPermsSortedKeys(vulnPermsRoutes) {
			if !registered[key] {
				t.Errorf("the table names %s, which is not a registered vulnerability route", key)
			}
		}
	})

	t.Run("body field permissions", func(t *testing.T) {
		paths := vulnPermsOpenAPI(t)
		found := map[string]bool{}
		for _, rec := range srv.Routes() {
			key := rec.Method + " " + rec.Path
			want, ok := vulnPermsBodyFieldRoutes[key]
			if !ok {
				continue
			}
			found[key] = true
			if rec.Req.Perm != want.perm {
				t.Errorf("route %s requires %q, the table says %q", key, rec.Req.Perm, want.perm)
			}
			method, path, _ := strings.Cut(key, " ")
			op, ok := paths[path][strings.ToLower(method)]
			if !ok {
				t.Errorf("%s is not in openapi.json", key)
			} else if !strings.Contains(op.Description, string(want.field)) {
				t.Errorf("%s: the description does not name the field permission %s", key, want.field)
			}
		}
		for _, key := range vulnPermsSortedKeys(vulnPermsBodyFieldRoutes) {
			if !found[key] {
				t.Errorf("the table names %s, which is not a registered route", key)
			}
		}
	})

	t.Run("audit rows and field permissions", func(t *testing.T) {
		paths := vulnPermsOpenAPI(t)
		for _, key := range vulnPermsSortedKeys(vulnPermsRoutes) {
			row := vulnPermsRoutes[key]
			method, path, _ := strings.Cut(key, " ")
			if row.guarded {
				if vulnPermsIsWrite(method) {
					t.Errorf("%s is a guarded route and writes: it needs a description and an audit row in the contract", key)
				}
				continue
			}
			op, ok := paths[path][strings.ToLower(method)]
			if !ok {
				t.Errorf("%s is not in openapi.json", key)
				continue
			}
			for _, action := range row.audit {
				if !strings.Contains(op.Description, action) {
					t.Errorf("%s: the description does not name the audit action %s", key, action)
				}
			}
			switch {
			case vulnPermsIsWrite(method) && len(row.audit) == 0 && strings.TrimSpace(row.unaudited) == "":
				t.Errorf("%s is a write route with no audit action and no reason it writes none", key)
			case len(row.audit) > 0 && row.unaudited != "":
				t.Errorf("%s lists audit actions and an unaudited reason", key)
			}
			for _, p := range row.fieldPerms {
				if !strings.Contains(op.Description, string(p)) {
					t.Errorf("%s: the description does not name the field permission %s", key, p)
				}
			}
		}
	})

	t.Run("every permission and action is accounted for", func(t *testing.T) {
		perms := map[string]bool{}
		for _, row := range vulnPermsRoutes {
			perms[string(row.perm)] = true
			for _, p := range row.fieldPerms {
				perms[string(p)] = true
			}
		}
		for _, row := range vulnPermsBodyFieldRoutes {
			perms[string(row.field)] = true
		}
		registry := map[string]bool{}
		for _, p := range rbac.All() {
			if strings.HasPrefix(string(p.Name), "vulns.") {
				registry[string(p.Name)] = true
			}
		}
		for _, p := range vulnPermsSortedKeys(registry) {
			if !perms[p] {
				t.Errorf("permission %s is in the registry but is no route requirement, field permission or reserved permission", p)
			}
		}
		for _, p := range vulnPermsSortedKeys(perms) {
			if strings.HasPrefix(p, "vulns.") && !registry[p] {
				t.Errorf("the table names %s, which is not in the permission registry", p)
			}
		}

		actions := map[string]bool{}
		for _, row := range vulnPermsRoutes {
			for _, a := range row.audit {
				actions[a] = true
			}
		}
		for _, a := range vulnPermsSystemActions {
			actions[a] = true
		}
		declared := map[string]bool{}
		for _, a := range vulnPermsAuditActions(t) {
			declared[a] = true
		}
		if len(declared) == 0 {
			t.Fatal("no ActionVuln* constants were parsed from internal/audit/audit.go")
		}
		for _, a := range vulnPermsSortedKeys(declared) {
			if !actions[a] {
				t.Errorf("audit action %s is declared but no route writes it and it is not listed as written by the system or reserved", a)
			}
		}
		for _, a := range vulnPermsSortedKeys(actions) {
			if !declared[a] {
				t.Errorf("the table names the audit action %s, which internal/audit does not declare", a)
			}
		}
	})
}
