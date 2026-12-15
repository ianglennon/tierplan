// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

//go:build ignore

// docs-tests-check keeps the docs-only fast path honest (quick task 261214-vb2). On a change that
// touches only prose, CI runs `make docs-check`, which runs the Go tests named TestDocs* and
// nothing else of the Go suite. So a Go test that reads a file under docs/ or README.md must be
// named TestDocs*, or a prose edit could break it unseen until the next code change.
// scripts/docs-tests-check.sh runs this checker; the rule is in docs/testing.md "Changes that
// touch only documentation".
//
//	go run scripts/docs-tests-check.go -- FILE...
//
// The files are grouped by directory (helpers are looked up in the same directory). A doc-path
// literal is a string literal that, after its leading ./ and ../ segments are stripped, is
// "docs", starts with "docs/" or is "README.md". A read call is a call of os.ReadFile, os.Open,
// os.OpenFile, os.DirFS, os.ReadDir, os.Stat, fs.ReadFile, fs.ReadDir, fs.WalkDir or
// ioutil.ReadFile. A file reader is a top-level function whose body, nested function literals
// included, holds a read call. A function reads docs when its body holds
//
//   - a call of a read call, or of a plain identifier naming a file reader of the same
//     directory, whose arguments hold a doc-path literal anywhere in their expression trees (so
//     repoText(t, "docs/a.md"), and "../../" + rel callers, and filepath.Join pieces are seen), or
//   - a call of a plain identifier naming a function of the same directory that reads docs.
//
// The second rule is iterated to a fixpoint. A top-level function with no receiver, named Test*
// but not TestDocs*, that reads docs is reported unless a "// docs-tests: <reason>" comment sits
// on the line above its func line or at the end of that line. A marker with no reason is
// reported.
//
// What it cannot see: a method used as a helper, a path held in a variable or a constant, a
// helper in another package or in a file that is not passed, and a read of docs through a test
// name that is not a top-level Test function. Review catches those.
//
// Exit 0 when clean, 1 on a finding or an explicit file that does not exist, 2 on a usage or
// parse error. Standard library only.
package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// readCalls are the calls that read a file or a directory, as pkg.name.
var readCalls = map[string]bool{
	"os.ReadFile":     true,
	"os.Open":         true,
	"os.OpenFile":     true,
	"os.DirFS":        true,
	"os.ReadDir":      true,
	"os.Stat":         true,
	"fs.ReadFile":     true,
	"fs.ReadDir":      true,
	"fs.WalkDir":      true,
	"ioutil.ReadFile": true,
}

type finding struct {
	file string
	line int
	text string
}

type function struct {
	file   string
	line   int
	decl   *ast.FuncDecl
	reads  bool   // holds a read call
	docs   string // what it reads, when it reads docs ("" when it does not)
	marker int    // 0 none, 1 with a reason, 2 without
}

func main() {
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: go run scripts/docs-tests-check.go -- FILE...")
		os.Exit(2)
	}
	status := 0
	byDir := map[string][]string{}
	for _, f := range args {
		if _, err := os.Stat(f); err != nil {
			fmt.Fprintf(os.Stderr, "docs-tests-check: %s: no such file\n", f)
			status = 1
			continue
		}
		byDir[filepath.Dir(f)] = append(byDir[filepath.Dir(f)], f)
	}
	var all []finding
	dirs := make([]string, 0, len(byDir))
	for d := range byDir {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	for _, d := range dirs {
		found, err := checkDir(byDir[d])
		if err != nil {
			fmt.Fprintf(os.Stderr, "docs-tests-check: %v\n", err)
			os.Exit(2)
		}
		all = append(all, found...)
	}
	sort.SliceStable(all, func(i, j int) bool {
		if all[i].file != all[j].file {
			return all[i].file < all[j].file
		}
		return all[i].line < all[j].line
	})
	for _, f := range all {
		fmt.Fprintf(os.Stderr, "docs-tests-check: %s:%d: %s\n", f.file, f.line, f.text)
		status = 1
	}
	os.Exit(status)
}

// docPath reports whether s names docs/ or README.md once its leading ./ and ../ are stripped.
func docPath(s string) bool {
	for {
		switch {
		case strings.HasPrefix(s, "./"):
			s = s[2:]
		case strings.HasPrefix(s, "../"):
			s = s[3:]
		default:
			return s == "docs" || strings.HasPrefix(s, "docs/") || s == "README.md"
		}
	}
}

// docLiteral returns the first doc-path string literal in the expression tree.
func docLiteral(e ast.Node) string {
	found := ""
	ast.Inspect(e, func(n ast.Node) bool {
		if found != "" {
			return false
		}
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		if s, err := strconv.Unquote(lit.Value); err == nil && docPath(s) {
			found = s
		}
		return true
	})
	return found
}

func isReadCall(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	x, ok := sel.X.(*ast.Ident)
	return ok && readCalls[x.Name+"."+sel.Sel.Name]
}

func checkDir(files []string) ([]finding, error) {
	fset := token.NewFileSet()
	var funcs []*function
	byName := map[string]*function{}
	// markers: file -> line -> true when the comment carries a reason, false when it does not.
	markers := map[string]map[int]bool{}
	for _, path := range files {
		file, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if err != nil {
			return nil, fmt.Errorf("%s: %v", path, err)
		}
		markers[path] = markerLines(fset, file)
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil || fn.Recv != nil {
				continue
			}
			f := &function{file: path, line: fset.Position(fn.Pos()).Line, decl: fn}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok && isReadCall(call) {
					f.reads = true
				}
				return true
			})
			funcs = append(funcs, f)
			byName[fn.Name.Name] = f
		}
	}

	// reads docs, to a fixpoint: a direct read of a doc path, or a call of a helper that does.
	for changed := true; changed; {
		changed = false
		for _, f := range funcs {
			if f.docs != "" {
				continue
			}
			ast.Inspect(f.decl.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || f.docs != "" {
					return f.docs == ""
				}
				if isReadCall(call) {
					if lit := docLiteral(argsNode(call)); lit != "" {
						f.docs = strconv.Quote(lit)
					}
					return true
				}
				id, ok := call.Fun.(*ast.Ident)
				if !ok {
					return true
				}
				callee := byName[id.Name]
				if callee == nil {
					return true
				}
				if callee.reads {
					if lit := docLiteral(argsNode(call)); lit != "" {
						f.docs = strconv.Quote(lit) + " through " + id.Name
						return true
					}
				}
				if callee.docs != "" {
					f.docs = "helper " + id.Name
				}
				return true
			})
			if f.docs != "" {
				changed = true
			}
		}
	}

	var out []finding
	for _, f := range funcs {
		name := f.decl.Name.Name
		if !strings.HasPrefix(name, "Test") || strings.HasPrefix(name, "TestDocs") || f.docs == "" {
			continue
		}
		mk := markers[f.file]
		var withReason, anyMarker bool
		for _, line := range []int{f.line - 1, f.line} {
			if reason, ok := mk[line]; ok {
				anyMarker = true
				withReason = withReason || reason
			}
		}
		switch {
		case anyMarker && withReason:
			continue
		case anyMarker:
			out = append(out, finding{f.file, f.line, fmt.Sprintf("%s reads docs (%s) and its docs-tests marker has no reason; write \"// docs-tests: <reason>\"", name, f.docs)})
		default:
			out = append(out, finding{f.file, f.line, fmt.Sprintf("%s reads docs (%s) but is not named TestDocs* (docs/testing.md \"Changes that touch only documentation\")", name, f.docs)})
		}
	}
	return out, nil
}

// argsNode wraps a call's arguments so docLiteral can walk them without the callee.
func argsNode(call *ast.CallExpr) ast.Node {
	return &ast.CompositeLit{Elts: call.Args}
}

// markerLines holds the lines that carry "docs-tests:", true when it has a non-empty reason.
func markerLines(fset *token.FileSet, file *ast.File) map[int]bool {
	lines := map[int]bool{}
	for _, cg := range file.Comments {
		for _, c := range cg.List {
			text := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(c.Text, "//"), "/*"), "*/")
			rest, ok := strings.CutPrefix(strings.TrimSpace(text), "docs-tests:")
			if ok {
				lines[fset.Position(c.Pos()).Line] = strings.TrimSpace(rest) != ""
			}
		}
	}
	return lines
}
