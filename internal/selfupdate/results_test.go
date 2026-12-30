// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The pages say what a failed update left behind by the result's word on whether it was of a swarm service, so every
// writer of a result has to give it. A result made without a plan has it from the note of the unfinished update, which
// whoever writes that note has to give too. A writer that is added later and forgets is found here.
func TestEveryResultSaysWhetherItIsOfAService(t *testing.T) {
	t.Parallel()
	const root = "../.."
	found := map[string]int{}
	files := token.NewFileSet()
	for _, dir := range []string{"cmd", "internal", "proto", "agent"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			file, err := parser.ParseFile(files, path, nil, 0)
			if err != nil {
				return err
			}
			ast.Inspect(file, func(n ast.Node) bool {
				lit, ok := n.(*ast.CompositeLit)
				// An empty one is nothing that is written.
				if !ok || len(lit.Elts) == 0 {
					return true
				}
				kind, ok := lit.Type.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				pkg, ok := kind.X.(*ast.Ident)
				if !ok {
					return true
				}
				name := pkg.Name + "." + kind.Sel.Name
				if name != "selfupdatewire.Result" && name != "outcome.Start" {
					return true
				}
				found[name]++
				if !slices.ContainsFunc(lit.Elts, func(e ast.Expr) bool {
					kv, ok := e.(*ast.KeyValueExpr)
					if !ok {
						return false
					}
					key, ok := kv.Key.(*ast.Ident)
					return ok && key.Name == "Service"
				}) {
					t.Errorf("%s: this %s does not set Service", files.Position(lit.Pos()), name)
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	// The helper, the driver, the supervisor, the server's two and the settling of an unfinished start write results.
	if found["selfupdatewire.Result"] < 6 || found["outcome.Start"] < 1 {
		t.Errorf("the walk found %v: it does not see the writers", found)
	}
}
