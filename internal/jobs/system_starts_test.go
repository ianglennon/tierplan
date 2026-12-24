// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package jobs_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// systemStarts are the only production files that may start a job for the system, through Hub.Start, each with the reason
// no person or token is behind it (D-08, D-22). Such a job runs although its start could not be written and counts against
// no token's cap, so a request must never reach the hub that way.
var systemStarts = map[string]string{
	"internal/api/updates_recover.go":             "recovery of a stack update after a restart",
	"internal/api/updates_stack.go":               "the private hub without a store that puts a stack back",
	"internal/updates/recover.go":                 "recovery of an image update after a restart",
	"internal/ingresscert/schedule.go":            "the certificate schedule",
	"internal/ingressdeploy/ensure_standalone.go": "the ensure loop",
}

// hubEntry is the file that defines Hub.Start, which is StartFor without a request.
const hubEntry = "internal/jobs/jobs.go"

// Every start of a job without a request is on systemStarts, so that a route that used the system's entry by mistake is a
// failing test instead of a job that runs unrecorded and outside its token's cap.
func TestSystemStartsAreListed(t *testing.T) {
	t.Parallel()
	found := map[string][]string{}
	fset := token.NewFileSet()
	parsed := 0
	for _, root := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join("..", "..", root), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			parsed++
			name := strings.TrimPrefix(filepath.ToSlash(path), "../../")
			ast.Inspect(f, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok && isSystemStart(call, name) {
					found[name] = append(found[name], strconv.Itoa(fset.Position(call.Pos()).Line))
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatalf("scan %s: %v", root, err)
		}
	}
	if parsed == 0 {
		t.Fatal("no source file was read: the scan found nothing")
	}

	for _, file := range slices.Sorted(maps.Keys(found)) {
		if _, ok := systemStarts[file]; !ok {
			t.Errorf("%s (line %s) starts a job for the system and is not on systemStarts. Where a person or a token asked "+
				"for the job, use StartFor with the request's context. Add the file, with its reason, only when no request "+
				"is behind the start.", file, strings.Join(found[file], ", "))
		}
	}
	for _, file := range slices.Sorted(maps.Keys(systemStarts)) {
		if len(found[file]) == 0 {
			t.Errorf("systemStarts names %s (%s), which no longer starts a job for the system: remove the entry", file, systemStarts[file])
		}
	}
}

// isSystemStart reports whether call, in file, starts a job without a request. That is a call of a method named Start with
// two arguments of which the first is not a context, neither an identifier that is ctx or ends in Ctx nor a call: in this
// tree exactly Hub.Start(spec, run), as every other two-argument Start takes a context first. StartFor with a context made
// on the spot carries no request either, and counts too, apart from the one in Hub.Start itself.
func isSystemStart(call *ast.CallExpr, file string) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	switch {
	case sel.Sel.Name == "Start" && len(call.Args) == 2:
		switch first := call.Args[0].(type) {
		case *ast.CallExpr:
			return false
		case *ast.Ident:
			return first.Name != "ctx" && !strings.HasSuffix(first.Name, "Ctx")
		}
		return true
	case sel.Sel.Name == "StartFor" && len(call.Args) == 3 && file != hubEntry:
		made, ok := call.Args[0].(*ast.CallExpr)
		if !ok {
			return false
		}
		fn, ok := made.Fun.(*ast.SelectorExpr)
		if !ok {
			return false
		}
		pkg, ok := fn.X.(*ast.Ident)
		return ok && pkg.Name == "context" && (fn.Sel.Name == "Background" || fn.Sel.Name == "TODO")
	}
	return false
}
