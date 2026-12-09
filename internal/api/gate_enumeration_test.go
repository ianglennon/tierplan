// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/stackops/stackopstest"
)

// Phase 35, D-22: which paths reach the scan-before-switch gate and which are exempt, and why.

// A swarm stack deploy that changes an image asks the gate the fixture was built with, through StacksDeps.Scan and ops().
func TestGateEnumerationWiring(t *testing.T) {
	t.Parallel()
	gate := stackopstest.NewFakeScanGate()
	f, e := stackEnvTuned(t, func(f *envFix) { f.scanGate = gate })
	admin := f.caller(t, e, "envadmin-1", "admin")
	operator := f.caller(t, e, "operator-1", "operator")
	st := newStack(t, admin, "wired")

	f.deployGood(t, operator, st.ID, composeWeb127)

	if n := gate.Judged(); n != 1 {
		t.Fatalf("Judge was called %d times for one swarm deploy, want 1", n)
	}
}

// gateWriteNames are the calls that write an image to an engine or hand a stack to a deploy path. A function of internal/
// (the engine client in internal/dockerx aside) that makes one is listed below, either as gated or as exempt with its reason.
var gateWriteNames = map[string]bool{
	"ServiceUpdate": true, "ServiceCreate": true, "ContainerCreate": true, "ComposeUp": true,
	"DeploySwarm": true, "DeployStandalone": true, "DeploySystem": true,
}

// gateSite is one row of the enumeration: a function as "internal/<path>.go:Func" (a method as "Recv.Func") and why it is
// in the table.
type gateSite struct{ site, reason string }

// gatedSites are the functions that reach an engine write only after the scan-before-switch gate was asked.
var gatedSites = []gateSite{
	{"internal/stackops/deploy_swarm.go:Deps.DeploySwarm", "the swarm deploy's scan step sits between lookup and the first write (plan 35-01); a Rollback input is exempt (D-21)"},
	{"internal/stackops/stackops.go:Deps.up", "the standalone compose up, reached only from the tail that has the scan step before it (plan 35-04)"},
	{"internal/updates/apply_service.go:Applier.updateService", "a swarm service update asks the gate after the pull and before the ServiceUpdate (plan 35-05)"},
	{"internal/updates/apply_container.go:Applier.updateContainer", "a container update asks the gate after the pull and before the create (plan 35-05)"},
	{"internal/api/stackdeploy.go:deployDraft", "every swarm deploy, git auto-deploy and webhook deploy: calls Deps.DeploySwarm without Rollback"},
	{"internal/api/stackdeploy.go:deployStandaloneStack", "every standalone deploy, git auto-deploy and webhook deploy: calls Deps.DeployStandalone without Rollback"},
	{"internal/api/updates_stack.go:stackUpdate.revise", "a stack update (and so a bulk update's stack items): calls the two deploys without Rollback"},
}

// exemptSites are the functions that write to an engine and are not a gated deploy or update, each with the reason.
var exemptSites = []gateSite{
	{"internal/api/stackdeploy.go:rollbackStack", "a manual roll back restores a revision that ran, so no new image is switched to (D-21, GATE-05); it sets Rollback: true"},
	{"internal/api/updates_stack.go:rollbackFailedUpdate", "the automatic roll back after a failed stack update restores the revision that ran (D-21, GATE-05); it sets Rollback: true"},
	{"internal/updates/apply_service.go:Applier.rollbackService", "puts a service back on the image it ran before a failed update (D-21, GATE-05)"},
	{"internal/stackops/lifecycle.go:lifecycle.recreate", "a stack start recreates a service from its stored spec, with the image the stack ran (GATE-05)"},
	{"internal/stackops/lifecycle.go:lifecycle.startSwarm", "a stack start scales services back up with the images the stack already ran (GATE-05)"},
	{"internal/stackops/lifecycle.go:lifecycle.stopSwarm", "a stack stop scales services to zero and writes no new image (GATE-05)"},
	{"internal/swarmops/create.go:Create", "a service create is not a deploy or update of a compose stack (Open Question 3)"},
	{"internal/swarmops/apply.go:Apply", "a service edit is not a deploy or update of a compose stack (Open Question 3)"},
	{"internal/swarmops/rotate.go:rotation.service", "a secret or config rotation re-writes a service with the image it runs, not a deploy or update of a compose stack (Open Question 3)"},
	{"internal/ingressdeploy/enable.go:Service.ensureService", "TierPlan's own ingress service, not a compose stack (D-21, Open Question 3)"},
	{"internal/ingressdeploy/ensure.go:Service.ensureKeepalived", "TierPlan's own keepalived service, not a compose stack (D-21, Open Question 3)"},
	{"internal/ingressdeploy/ensure_standalone.go:Service.redeployStandalone", "TierPlan's own ingress on a standalone host: DeploySystem sets SkipSystem itself (D-21)"},
	{"internal/ingressdeploy/standalone_enable.go:standaloneEnable.systemStep", "TierPlan's own ingress on a standalone host: DeploySystem sets SkipSystem itself (D-21)"},
	{"internal/ingressdeploy/vip_change.go:vipChangeRun.replace", "TierPlan's own virtual IP service, not a compose stack (Open Question 3)"},
	{"internal/ingressdeploy/vip_change.go:vipChangeRun.roll", "TierPlan's own virtual IP service, not a compose stack (Open Question 3)"},
	{"internal/ingressdeploy/vip_enable.go:vipRun.makeService", "TierPlan's own virtual IP service, not a compose stack (Open Question 3)"},
}

// rollbackSites are the only functions that build a deploy input with Rollback set (D-21): the exemption is the call
// path's, and no request can set it.
var rollbackSites = []string{
	"internal/api/stackdeploy.go:rollbackStack",
	"internal/api/updates_stack.go:rollbackFailedUpdate",
}

// gateFunc is one function of internal/ as the static walk saw it.
type gateFunc struct {
	calls        map[string]bool
	rollbackTrue int
	// literals counts the deploy inputs (stackops.SwarmDeployInput, StandaloneDeployInput) built in the function, and
	// withRollback how many of them set Rollback: true.
	literals, withRollback int
}

// funcName is "Func", or "Recv.Func" for a method.
func funcName(fd *ast.FuncDecl) string {
	name := fd.Name.Name
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return name
	}
	t := fd.Recv.List[0].Type
	if s, ok := t.(*ast.StarExpr); ok {
		t = s.X
	}
	if ix, ok := t.(*ast.IndexExpr); ok {
		t = ix.X
	}
	if id, ok := t.(*ast.Ident); ok {
		return id.Name + "." + name
	}
	return name
}

// isTrue says whether e is the identifier true.
func isTrue(e ast.Expr) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == "true"
}

// isDeployInput says whether t names a stack deploy input type of stackops.
func isDeployInput(t ast.Expr) bool {
	sel, ok := t.(*ast.SelectorExpr)
	return ok && (sel.Sel.Name == "SwarmDeployInput" || sel.Sel.Name == "StandaloneDeployInput")
}

// walkInternal parses every non-test Go file under internal/ except internal/dockerx, and answers what each function calls
// and where it sets Rollback to true, keyed "internal/<path>.go:Func".
func walkInternal(t *testing.T) map[string]*gateFunc {
	t.Helper()
	root := filepath.Join("..", "..") // internal/api -> the repository root
	out := map[string]*gateFunc{}
	fset := token.NewFileSet()
	err := filepath.WalkDir(filepath.Join(root, "internal"), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil {
			return rerr
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel == "internal/dockerx" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") {
			return nil
		}
		file, perr := parser.ParseFile(fset, p, nil, 0)
		if perr != nil {
			return perr
		}
		for _, decl := range file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			fn := &gateFunc{calls: map[string]bool{}}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.CallExpr:
					switch f := x.Fun.(type) {
					case *ast.SelectorExpr:
						fn.calls[f.Sel.Name] = true
					case *ast.Ident:
						fn.calls[f.Name] = true
					}
				case *ast.CompositeLit:
					rb := false
					for _, el := range x.Elts {
						if kv, ok := el.(*ast.KeyValueExpr); ok {
							if k, ok := kv.Key.(*ast.Ident); ok && k.Name == "Rollback" && isTrue(kv.Value) {
								rb = true
								fn.rollbackTrue++
							}
						}
					}
					if x.Type != nil && isDeployInput(x.Type) {
						fn.literals++
						if rb {
							fn.withRollback++
						}
					}
				case *ast.AssignStmt:
					for i, l := range x.Lhs {
						if sel, ok := l.(*ast.SelectorExpr); ok && sel.Sel.Name == "Rollback" && i < len(x.Rhs) && isTrue(x.Rhs[i]) {
							fn.rollbackTrue++
						}
					}
				}
				return true
			})
			out[rel+":"+funcName(fd)] = fn
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk internal/: %v", err)
	}
	return out
}

// D-22, static half: every function that writes an image to an engine or hands a stack to a deploy path is in the gated
// table or the exempt table with its reason, no table row is stale, and the exemption of a roll back is only ever set by the
// two call paths that are one (D-21). A new caller fails here, naming the table it belongs in.
func TestGateEnumerationStatic(t *testing.T) {
	t.Parallel()
	funcs := walkInternal(t)

	listed := map[string]string{}
	for _, tbl := range []struct {
		name string
		rows []gateSite
	}{{"gated", gatedSites}, {"exempt", exemptSites}} {
		for _, r := range tbl.rows {
			if r.reason == "" {
				t.Errorf("%s row %s has no reason", tbl.name, r.site)
			}
			if prev, dup := listed[r.site]; dup {
				t.Errorf("%s is in both the %s table and the %s table", r.site, prev, tbl.name)
			}
			listed[r.site] = tbl.name
		}
	}

	found := map[string]bool{}
	for site, fn := range funcs {
		var hit []string
		for name := range gateWriteNames {
			if fn.calls[name] {
				hit = append(hit, name)
			}
		}
		if len(hit) == 0 {
			continue
		}
		slices.Sort(hit)
		found[site] = true
		if _, ok := listed[site]; !ok {
			t.Errorf("%s calls %s and is in neither gatedSites nor exemptSites of gate_enumeration_test.go: gate it (and add it to gatedSites) or add it to exemptSites with the reason it is not a deploy or update of a compose stack", site, strings.Join(hit, ", "))
		}
	}
	for site, tbl := range listed {
		if !found[site] {
			t.Errorf("%s is in the %s table but no function of that name calls an engine write or a deploy any more: remove the row", site, tbl)
		}
	}

	// D-21 by call path: the roll backs set Rollback in every deploy input they build, and nobody else sets it.
	for _, site := range rollbackSites {
		fn, ok := funcs[site]
		switch {
		case !ok:
			t.Errorf("%s is not found: a roll back call path was renamed or removed, update rollbackSites", site)
		case fn.literals == 0:
			t.Errorf("%s builds no deploy input literal, so the check of its Rollback has nothing to look at", site)
		case fn.withRollback != fn.literals:
			t.Errorf("%s builds %d deploy inputs and only %d set Rollback: true: a roll back that does not set it would be gated (D-21)", site, fn.literals, fn.withRollback)
		}
	}
	for site, fn := range funcs {
		if fn.rollbackTrue > 0 && !slices.Contains(rollbackSites, site) {
			t.Errorf("%s sets Rollback to true: only rollbackStack and rollbackFailedUpdate may exempt a deploy from the gate (D-21)", site)
		}
	}
}
