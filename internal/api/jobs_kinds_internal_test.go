// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/jobstore"
	"github.com/ianglennon/tierplan/internal/rbac"
)

// kindConst is a string constant of the source tree and where it is declared.
type kindConst struct {
	value string
	at    string
}

// dynamicKindFuncs are the functions that start a job with a Kind they take as a parameter, and the constants their callers
// pass. The scan cannot follow a parameter, so the list is written by hand; a function that is not on it fails the test.
// The first key part is the package name, the second the constant's name.
var dynamicKindFuncs = map[string][][2]string{
	"launchStackDeploy": {{"api", "stackDeployJobKind"}, {"api", "stackRemoveJobKind"}, {"api", "stackStopJobKind"}, {"api", "stackStartJobKind"}},
	"startEnable": {
		{"ingressdeploy", "JobKindEnable"}, {"ingressdeploy", "JobKindSelfRouteEnable"},
		{"ingressdeploy", "JobKindVIPEnable"}, {"ingressdeploy", "JobKindVIPDisable"}, {"ingressdeploy", "JobKindVIPChange"},
	},
}

// Every kind of job that a hub is started with must be in the unified route's table, served or not served (D-09, D-32): a new
// kind that nobody added there would otherwise be hidden by deny-by-default and never noticed.
func TestJobKindTableCoversEveryStartedKind(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	var files []*ast.File
	var paths []string
	for _, root := range []string{"../../internal", "../../cmd"} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			f, perr := parser.ParseFile(fset, path, nil, 0)
			if perr != nil {
				return perr
			}
			files, paths = append(files, f), append(paths, path)
			return nil
		})
		if err != nil {
			t.Fatalf("scan %s: %v", root, err)
		}
	}

	// The string constants of every package, by package name and constant name.
	consts := map[[2]string]kindConst{}
	for i, f := range files {
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for j, name := range vs.Names {
					if j >= len(vs.Values) {
						continue
					}
					if lit, ok := vs.Values[j].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						if v, err := strconv.Unquote(lit.Value); err == nil {
							consts[[2]string{f.Name.Name, name.Name}] = kindConst{value: v, at: where(fset, paths[i], name.Pos())}
						}
					}
				}
			}
		}
	}

	known := func(kind string) bool { _, ok := jobRuleFor(kind); return ok }
	literals := 0
	seenDynamic := map[string]bool{}
	for i, f := range files {
		pkg := f.Name.Name
		for _, decl := range f.Decls {
			fn := ""
			if fd, ok := decl.(*ast.FuncDecl); ok {
				fn = fd.Name.Name
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				lit, ok := n.(*ast.CompositeLit)
				if !ok || !isJobsSpec(lit.Type, pkg) {
					return true
				}
				literals++
				for _, el := range lit.Elts {
					kv, ok := el.(*ast.KeyValueExpr)
					if !ok {
						continue
					}
					if k, ok := kv.Key.(*ast.Ident); !ok || k.Name != "Kind" {
						continue
					}
					at := where(fset, paths[i], kv.Pos())
					kind, dynamic := resolveKind(kv.Value, pkg, consts)
					switch {
					case !dynamic:
						if !known(kind) {
							t.Errorf("job kind %q is started at %s but is in neither the served nor the not-served table of internal/api/jobs.go", kind, at)
						}
					case dynamicKindFuncs[fn] == nil:
						t.Errorf("a job is started at %s with a Kind the scan cannot read, in %s, which is not on dynamicKindFuncs: list the constants its callers pass", at, fn)
					default:
						seenDynamic[fn] = true
					}
				}
				return true
			})
		}
	}

	for fn, list := range dynamicKindFuncs {
		if !seenDynamic[fn] {
			t.Errorf("dynamicKindFuncs names %s but no job is started with a parameter Kind in it any more: remove the entry", fn)
		}
		for _, c := range list {
			k, ok := consts[c]
			if !ok {
				t.Errorf("dynamicKindFuncs names the constant %s.%s, which is not in the source tree", c[0], c[1])
				continue
			}
			if !known(k.value) {
				t.Errorf("job kind %q (%s, started through %s) is in neither the served nor the not-served table of internal/api/jobs.go", k.value, k.at, fn)
			}
		}
	}

	// Every constant that names a job kind, started or not yet started, must be in the table too.
	var names [][2]string
	for key := range consts {
		if strings.Contains(key[1], "JobKind") && !strings.HasSuffix(key[1], "Prefix") {
			names = append(names, key)
		}
	}
	sort.Slice(names, func(i, j int) bool { return consts[names[i]].at < consts[names[j]].at })
	for _, key := range names {
		if k := consts[key]; !known(k.value) {
			t.Errorf("job kind %q (the constant %s.%s, %s) is in neither the served nor the not-served table of internal/api/jobs.go", k.value, key[0], key[1], k.at)
		}
	}

	if literals < 15 {
		t.Fatalf("found %d jobs.Spec literals under internal and cmd, want at least 15: the scan found nothing", literals)
	}
	t.Logf("%d jobs.Spec literals, %d kind constants checked", literals, len(names))

	// The job of an update of TierPlan is written into the record directly and never started in a hub. It is about the whole
	// server: a session of an instance admin reads it, and nobody else, its starter's token included (49 D-26).
	update := jobs.Job{ID: "job-update", Kind: jobstore.SelfUpdateJobKind, Owner: "user:root"}
	checkVisibility(t, jobsVisibilityFixture(t), update, map[string][2]bool{
		"the admin who started it":  {true, true},
		"that admin's token":        {false, false},
		"that admin's write token":  {false, false},
		"another user":              {false, false},
		"an environment admin":      {false, false},
		"another user's read token": {false, false},
	}, map[string]*rbac.Principal{
		"the admin who started it":  pullPrincipal("root", nil),
		"that admin's token":        pullPrincipal("root", readToken("t-root-r", rbac.TokenEnvsAll)),
		"that admin's write token":  pullPrincipal("root", writeToken("t-root-w")),
		"another user":              pullPrincipal("outsider", nil),
		"an environment admin":      pullPrincipal("envadmin", nil),
		"another user's read token": pullPrincipal("viewer", readToken("t-viewer", rbac.TokenEnvsAll)),
	})

	// The job of a rollout is written the same way and is a view of the rollout's own tables (54 D-26): the same rule.
	rollout := jobs.Job{ID: "job-rollout", Kind: jobstore.RolloutJobKind, Owner: "user:root"}
	checkVisibility(t, jobsVisibilityFixture(t), rollout, map[string][2]bool{
		"the admin who started it": {true, true},
		"that admin's token":       {false, false},
		"an environment admin":     {false, false},
		"another user":             {false, false},
	}, map[string]*rbac.Principal{
		"the admin who started it": pullPrincipal("root", nil),
		"that admin's token":       pullPrincipal("root", readToken("t-root-r", rbac.TokenEnvsAll)),
		"an environment admin":     pullPrincipal("envadmin", nil),
		"another user":             pullPrincipal("outsider", nil),
	})
}

// isJobsSpec reports whether typ is jobs.Spec, or Spec inside package jobs.
func isJobsSpec(typ ast.Expr, pkg string) bool {
	switch x := typ.(type) {
	case *ast.SelectorExpr:
		id, ok := x.X.(*ast.Ident)
		return ok && id.Name == "jobs" && x.Sel.Name == "Spec"
	case *ast.Ident:
		return pkg == "jobs" && x.Name == "Spec"
	}
	return false
}

// resolveKind reads a Kind value: a string literal, a constant of the same package or a constant of another one (pkg.Const).
// Anything else, a parameter or a field, is dynamic.
func resolveKind(e ast.Expr, pkg string, consts map[[2]string]kindConst) (kind string, dynamic bool) {
	switch x := e.(type) {
	case *ast.BasicLit:
		if v, err := strconv.Unquote(x.Value); err == nil && x.Kind == token.STRING {
			return v, false
		}
	case *ast.Ident:
		if c, ok := consts[[2]string{pkg, x.Name}]; ok {
			return c.value, false
		}
	case *ast.SelectorExpr:
		if id, ok := x.X.(*ast.Ident); ok {
			if c, ok := consts[[2]string{id.Name, x.Sel.Name}]; ok {
				return c.value, false
			}
		}
	}
	return "", true
}

func where(fset *token.FileSet, path string, pos token.Pos) string {
	p := fset.Position(pos)
	return filepath.ToSlash(path) + ":" + strconv.Itoa(p.Line)
}
