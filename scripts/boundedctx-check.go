// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

//go:build ignore

// boundedctx-check finds the bounded-context flake shape in Go test files (plan 29-05, D-04):
// one context made with a deadline before slow setup, then used again after the setup has spent
// its budget, so every later engine call fails at once. scripts/boundedctx-check.sh runs it; the
// rule, the fixes and the marker are in docs/testing.md "Bounded contexts in slow tests".
//
//	go run scripts/boundedctx-check.go -- FILE...
//
// It reads only files whose //go:build line names the integration or swarm tag. In each function
// it finds bound contexts (a variable assigned from testsupport.Context, context.WithTimeout,
// context.WithDeadline, or a call of a variable assigned from testsupport.Steps) and slow-setup
// calls (slowCalls and slowShell below), and reports a bound context that is used after a slow
// call ended. Scoping follows Go: the parser resolves each identifier to its declaration, so a
// ctx declared again inside a closure is a different variable. A closure assigned to a local
// variable counts where it is called or passed, not where it is written.
//
// Exit 0 when clean, 1 on a finding or an explicit file that does not exist, 2 on a usage or
// parse error. Standard library only.
package main

import (
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"os"
	"sort"
	"strconv"
	"strings"
)

// slowCalls is the one list of slow-setup helpers, matched by the called name (a selector's last
// name or a plain identifier). A new helper that starts a container, pulls, loads or pushes an
// image, creates a service or waits on the engine is added here in the same change that adds it;
// docs/testing.md "Bounded contexts in slow tests" lists the other steps.
var slowCalls = map[string]bool{
	// internal/dockerx/dockertest: image loads onto a node.
	"LoadImage":        true,
	"LoadAgentImage":   true,
	"LoadAgentImageAs": true,
	"LoadScannerImage": true,
	"SeedScannerDB":    true,
	"ImportNoiseImage": true,
	// internal/dockerx/dockertest: Docker-in-Docker starts, swarm and node life cycle.
	"StartSwarm":         true,
	"StartHost":          true,
	"StartHostWith":      true,
	"StartNode":          true,
	"StopNode":           true,
	"StartRegistry":      true,
	"StartSwarmRegistry": true,
	// internal/dockerx/dockertest: pushing an image to a registry.
	"PushVariant":     true,
	"PushVariantCmd":  true,
	"PushVariantWith": true,
	"PushImage":       true,
	// internal/dockerx/dockertest: service creates.
	"CreateCrashLoopService": true,
	"CreateLoggingService":   true,
	"CreateServiceWithAuth":  true,
	// internal/dockerx/dockertest: waits on the engine. Wait counts only with an argument, so
	// sync.WaitGroup.Wait and exec.Cmd.Wait do not.
	"WaitRunningTasks":       true,
	"WaitServiceUpdateState": true,
	"WaitForLeader":          true,
	"WaitForQuorum":          true,
	"Wait":                   true,
	// proto/testsupport: polling a condition outside the test's control.
	"Poll":    true,
	"WaitFor": true,
	// internal/ingressrender/traefiktest: containers and images.
	"NewEnv":        true,
	"BuildSelfStub": true,
	"SelfStubImage": true,
	"StartTraefik":  true,
	"StartWhoami":   true,
	"StartSelfStub": true,
	// internal/acme/acmetest: container starts.
	"StartPebble":       true,
	"StartChallTestSrv": true,
	"StartDNSServer":    true,
	// internal/ingressdeploy harness: a deployer or stack job and the waits for it, which last minutes.
	"waitJob":     true,
	"runDeploy":   true,
	"enable":      true,
	"disable":     true,
	"enableVIP":   true,
	"disableVIP":  true,
	"deployStack": true,
	"redeploy":    true,
	"rollback":    true,
	"remove":      true,
	"lifecycle":   true,
	// internal/stackops tests: a deploy job run on a real engine and waited for.
	"deployStandalone":       true,
	"deployStandaloneWithin": true,
	// Engine API client methods.
	"ServiceCreate": true,
	"ImagePull":     true,
	"ImageLoad":     true,
	"ImagePush":     true,
	"ImageBuild":    true,
	"SwarmInit":     true,
	"SwarmJoin":     true,
}

// slowShell are the prefixes of a command run through a call named sh or Sh (the dockertest
// Node.Sh method and the tests' own sh helpers) that is slow setup. The command is the first
// string literal, or the leftmost operand of a + concatenation, among the call's arguments.
var slowShell = []string{
	"docker service create",
	"docker pull",
	"docker image pull",
	"docker load",
	"docker image load",
	"docker push",
	"docker image push",
	"docker build",
	"docker swarm init",
	"docker swarm join",
}

// span is a source range; a use is a span of no length.
type span struct{ pos, end token.Pos }

type finding struct {
	file string
	line int
	text string
}

type binding struct {
	obj *ast.Object
	id  *ast.Ident
	end token.Pos
}

type closure struct {
	lit *ast.FuncLit
	obj *ast.Object
}

type slowEvent struct {
	span
	name string
	line int
}

func main() {
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: go run scripts/boundedctx-check.go -- FILE...")
		os.Exit(2)
	}
	status := 0
	var all []finding
	for _, f := range args {
		if _, err := os.Stat(f); err != nil {
			fmt.Fprintf(os.Stderr, "boundedctx-check: %s: no such file\n", f)
			status = 1
			continue
		}
		if !strings.Contains(f, "_test.go") {
			fmt.Fprintf(os.Stderr, "boundedctx-check: %s: not a Go (_test.go) test file\n", f)
			os.Exit(2)
		}
		found, err := checkFile(f)
		if err != nil {
			fmt.Fprintf(os.Stderr, "boundedctx-check: %s: %v\n", f, err)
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
		fmt.Fprintf(os.Stderr, "boundedctx-check: %s:%d: %s\n", f.file, f.line, f.text)
		status = 1
	}
	os.Exit(status)
}

func checkFile(path string) ([]finding, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
	if err != nil {
		return nil, err
	}
	if !realEngineTagged(file) {
		return nil, nil
	}
	markers := markerLines(fset, file)
	var out []finding
	for _, d := range file.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		out = append(out, checkFunc(fset, path, fn.Body, markers)...)
	}
	return out, nil
}

// realEngineTagged reports whether the file's first //go:build line names the integration or
// swarm tag without negating it.
func realEngineTagged(file *ast.File) bool {
	for _, cg := range file.Comments {
		if cg.Pos() >= file.Package {
			break
		}
		for _, c := range cg.List {
			if !strings.HasPrefix(c.Text, "//go:build ") {
				continue
			}
			expr, err := constraint.Parse(c.Text)
			if err != nil {
				return false
			}
			return namesTag(expr, false)
		}
	}
	return false
}

func namesTag(e constraint.Expr, negated bool) bool {
	switch x := e.(type) {
	case *constraint.TagExpr:
		return !negated && (x.Tag == "integration" || x.Tag == "swarm")
	case *constraint.NotExpr:
		return namesTag(x.X, !negated)
	case *constraint.AndExpr:
		return namesTag(x.X, negated) || namesTag(x.Y, negated)
	case *constraint.OrExpr:
		return namesTag(x.X, negated) || namesTag(x.Y, negated)
	}
	return false
}

// markerLines holds the lines that carry "bounded-context: <reason>" with a non-empty reason.
func markerLines(fset *token.FileSet, file *ast.File) map[int]bool {
	lines := map[int]bool{}
	for _, cg := range file.Comments {
		for _, c := range cg.List {
			text := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(c.Text, "//"), "/*"), "*/")
			rest, ok := strings.CutPrefix(strings.TrimSpace(text), "bounded-context:")
			if ok && strings.TrimSpace(rest) != "" {
				lines[fset.Position(c.Pos()).Line] = true
			}
		}
	}
	return lines
}

func unparen(e ast.Expr) ast.Expr {
	for {
		p, ok := e.(*ast.ParenExpr)
		if !ok {
			return e
		}
		e = p.X
	}
}

// pkgCall reports whether call is pkg.name(...).
func pkgCall(call *ast.CallExpr, pkg, name string) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return false
	}
	x, ok := sel.X.(*ast.Ident)
	return ok && x.Name == pkg
}

// shellCommand returns the command text of a string literal argument, or of a + concatenation
// whose leftmost operand is a string literal.
func shellCommand(e ast.Expr) (string, bool) {
	e = unparen(e)
	for {
		b, ok := e.(*ast.BinaryExpr)
		if !ok || b.Op != token.ADD {
			break
		}
		e = unparen(b.X)
	}
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(lit.Value)
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(s), true
}

// slowName returns the name to report when call is slow setup.
func slowName(call *ast.CallExpr) (string, bool) {
	var name string
	switch fn := call.Fun.(type) {
	case *ast.SelectorExpr:
		name = fn.Sel.Name
	case *ast.Ident:
		name = fn.Name
	default:
		return "", false
	}
	if name == "sh" || name == "Sh" {
		for _, a := range call.Args {
			cmd, ok := shellCommand(a)
			if !ok {
				continue
			}
			for _, prefix := range slowShell {
				if strings.HasPrefix(cmd, prefix) {
					return name + "(" + strconv.Quote(prefix) + ")", true
				}
			}
		}
		return "", false
	}
	if !slowCalls[name] {
		return "", false
	}
	if name == "Wait" && len(call.Args) == 0 {
		return "", false
	}
	return name, true
}

func checkFunc(fset *token.FileSet, path string, body *ast.BlockStmt, markers map[int]bool) []finding {
	var (
		bindings []binding
		stepVars = map[*ast.Object]bool{}
		slow     []slowEvent
		idents   = map[*ast.Object][]*ast.Ident{}
		declared = map[*ast.Ident]bool{} // identifiers on the left of an assignment or in a var spec
		callOf   = map[*ast.Ident]*ast.CallExpr{}
		closures []closure
	)

	isBoundCall := func(e ast.Expr) bool {
		call, ok := unparen(e).(*ast.CallExpr)
		if !ok {
			return false
		}
		if pkgCall(call, "testsupport", "Context") || pkgCall(call, "context", "WithTimeout") || pkgCall(call, "context", "WithDeadline") {
			return true
		}
		id, ok := call.Fun.(*ast.Ident)
		return ok && id.Obj != nil && stepVars[id.Obj]
	}
	assign := func(lhs, rhs []ast.Expr, end token.Pos) {
		for _, l := range lhs {
			if id, ok := l.(*ast.Ident); ok {
				declared[id] = true
			}
		}
		for i, l := range lhs {
			id, ok := l.(*ast.Ident)
			if !ok || id.Obj == nil {
				continue
			}
			var r ast.Expr
			switch {
			case len(rhs) == len(lhs):
				r = rhs[i]
			case len(rhs) == 1 && i == 0:
				r = rhs[0] // ctx, cancel := context.WithTimeout(...)
			default:
				continue
			}
			r = unparen(r)
			if lit, ok := r.(*ast.FuncLit); ok {
				closures = append(closures, closure{lit: lit, obj: id.Obj})
			}
			if call, ok := r.(*ast.CallExpr); ok && pkgCall(call, "testsupport", "Steps") {
				stepVars[id.Obj] = true
			}
			if isBoundCall(r) {
				bindings = append(bindings, binding{obj: id.Obj, id: id, end: end})
			}
		}
	}

	ast.Inspect(body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			assign(x.Lhs, x.Rhs, x.End())
		case *ast.ValueSpec:
			names := make([]ast.Expr, len(x.Names))
			for i, id := range x.Names {
				names[i] = id
			}
			assign(names, x.Values, x.End())
		case *ast.Ident:
			if x.Obj != nil {
				idents[x.Obj] = append(idents[x.Obj], x)
			}
		case *ast.CallExpr:
			if id, ok := x.Fun.(*ast.Ident); ok {
				callOf[id] = x
			}
			if name, ok := slowName(x); ok {
				slow = append(slow, slowEvent{span: span{x.Pos(), x.End()}, name: name, line: fset.Position(x.Pos()).Line})
			}
		}
		return true
	})

	// innermost returns the smallest closure assigned to a variable that holds p.
	innermost := func(p token.Pos) *closure {
		var best *closure
		for i := range closures {
			c := &closures[i]
			if c.lit.Pos() <= p && p < c.lit.End() && (best == nil || c.lit.End()-c.lit.Pos() < best.lit.End()-best.lit.Pos()) {
				best = c
			}
		}
		return best
	}
	// expand returns the ways code at p is reached: one empty prefix when p is in no assigned
	// closure, otherwise, for every place such a closure is called or passed, the prefix of that
	// place (outermost first) followed by the place itself.
	var expand func(p token.Pos, visiting map[*ast.Object]bool) [][]span
	expand = func(p token.Pos, visiting map[*ast.Object]bool) [][]span {
		c := innermost(p)
		if c == nil {
			return [][]span{nil}
		}
		if visiting[c.obj] {
			return nil
		}
		visiting[c.obj] = true
		defer delete(visiting, c.obj)
		var out [][]span
		for _, id := range idents[c.obj] {
			if declared[id] || (c.lit.Pos() <= id.Pos() && id.Pos() < c.lit.End()) {
				continue
			}
			site := span{id.Pos(), id.End()}
			if call := callOf[id]; call != nil {
				site.end = call.End()
			}
			for _, pre := range expand(id.Pos(), visiting) {
				out = append(out, append(append([]span{}, pre...), site))
			}
		}
		return out
	}
	// chainsFor is every way leaf runs: the closure call sites on the way, then leaf itself.
	chainsFor := func(leaf span) []chain {
		var out []chain
		for _, pre := range expand(leaf.pos, map[*ast.Object]bool{}) {
			out = append(out, append(append(chain{}, pre...), leaf))
		}
		return out
	}

	type slowChain struct {
		chain
		name string
	}
	var events []slowChain
	for _, s := range slow {
		for _, c := range chainsFor(s.span) {
			events = append(events, slowChain{chain: c, name: s.name})
		}
	}
	sort.SliceStable(events, func(i, j int) bool { return events[i].less(events[j].chain) })

	byObj := map[*ast.Object][]binding{}
	for _, b := range bindings {
		byObj[b.obj] = append(byObj[b.obj], b)
	}
	// A use belongs to the latest binding of its variable that ran before it (a binding inside a
	// closure runs again at each call of the closure), and is a finding when a slow call ran
	// between that binding and the use. Each binding is reported once, at its first such use.
	type bindingChain struct {
		chain
		b binding
	}
	var out []finding
	for obj, list := range byObj {
		var binds []bindingChain
		for _, b := range list {
			for _, c := range chainsFor(span{b.id.Pos(), b.end}) {
				binds = append(binds, bindingChain{chain: c, b: b})
			}
		}
		var uses []chain
		for _, id := range idents[obj] {
			if !declared[id] {
				uses = append(uses, chainsFor(span{id.Pos(), id.Pos()})...)
			}
		}
		sort.SliceStable(uses, func(i, j int) bool { return uses[i].less(uses[j]) })
		reported := map[*ast.Ident]bool{}
		for _, u := range uses {
			var owner *bindingChain
			for i := range binds {
				if binds[i].precedes(u) && (owner == nil || owner.less(binds[i].chain)) {
					owner = &binds[i]
				}
			}
			if owner == nil || reported[owner.b.id] {
				continue
			}
			declLine := fset.Position(owner.b.id.Pos()).Line
			if markers[declLine] || markers[declLine-1] {
				continue
			}
			for _, e := range events {
				if owner.precedes(e.chain) && e.precedes(u) {
					reported[owner.b.id] = true
					out = append(out, finding{
						file: path,
						line: declLine,
						text: fmt.Sprintf("%s is a bounded context made before %s (line %d) and used again at line %d (docs/testing.md \"Bounded contexts in slow tests\")",
							owner.b.id.Name, e.name, fset.Position(e.chain[0].pos).Line, fset.Position(u[0].pos).Line),
					})
					break
				}
			}
		}
	}
	return out
}

// chain is where code runs: the closure call sites that reach it, outermost first, then the
// code itself. Two chains are compared at the first level where they differ.
type chain []span

// precedes reports whether a has ended before b starts.
func (a chain) precedes(b chain) bool {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i].pos != b[i].pos {
			return a[i].end <= b[i].pos
		}
	}
	return false
}

func (a chain) less(b chain) bool {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i].pos != b[i].pos {
			return a[i].pos < b[i].pos
		}
	}
	return len(a) < len(b)
}
