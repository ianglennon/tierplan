// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Every function that writes a swarm service says here what keeps it from the service TierPlan runs in (D-35, D-55). A new
// writer fails TestOwnServicePathsAreListed until it has a row.
//
// No refusal of a change of the own service has an exception: none is asked and then switched off for a caller. The rows of
// the kind narrow are not such an exception. They are the self-update, which takes none of the general paths: its write is a
// path of its own, reached from no route, that asks no refusal because it is the one change of that service that is meant.

// The kinds of a row.
const (
	// ownRefused: the function writes only after a question about the own service.
	ownRefused = "refused"
	// ownStack: the function writes the services of a whole stack, and the routes that lead to it ask about the stack.
	ownStack = "stack"
	// ownNarrow: the self-update.
	ownNarrow = "narrow"
	// ownNew: a create, which makes a service and changes none.
	ownNew = "new"
)

// ownWriteNames are the calls that make, change or remove a swarm service.
var ownWriteNames = []string{
	"ServiceCreate", "ServiceForceUpdate", "ServiceRemove", "ServiceRollback", "ServiceScale", "ServiceSpecUpdate", "ServiceUpdate",
	"ServiceUpdateAuthFromSpec",
}

// ownPath is one row of the table. site is "internal/<path>.go:Func" (a method as "Recv.Func"). A refused row names the
// function that asks, which is site itself or one every way to site goes through, and the call it asks with.
type ownPath struct {
	site, kind    string
	ask, question string
	reason        string
}

var ownPaths = []ownPath{
	{
		site: "internal/api/serviceactions.go:forceUpdateService", kind: ownRefused,
		ask: "internal/api/serviceactions.go:forceUpdateService", question: "refuseOwnService",
		reason: "the force update route asks refuseOwnService before the tag is looked up",
	},
	{
		site: "internal/api/serviceactions.go:rollbackService", kind: ownRefused,
		ask: "internal/api/serviceactions.go:rollbackService", question: "refuseOwnService",
		reason: "the roll back route asks refuseOwnService before the previous spec is judged",
	},
	{
		site: "internal/api/serviceactions.go:removeService", kind: ownRefused,
		ask: "internal/api/serviceactions.go:removeService", question: "refuseOwnService",
		reason: "the remove route asks refuseOwnService before the question about a stack; a typed name does not lift it",
	},
	{
		site: "internal/api/services.go:scaleOne", kind: ownRefused,
		ask: "internal/api/services.go:scaleOne", question: "refuseOwnService",
		reason: "each target of a scale asks refuseOwnService",
	},
	{
		site: "internal/swarmops/apply.go:Apply", kind: ownRefused,
		ask: "internal/swarmops/swarmops.go:prepare", question: "ownService",
		reason: "an edit's review and apply go through prepare, which answers ErrOwnService before any object is made",
	},
	{
		site: "internal/swarmops/rotate.go:rotation.service", kind: ownRefused,
		ask: "internal/swarmops/rotate.go:rotation.service", question: "ownService",
		reason: "a rotation skips the service with the code own_service (CodeOwnService)",
	},
	{
		site: "internal/updates/apply_service.go:Applier.updateService", kind: ownRefused,
		ask: "internal/updates/apply.go:Applier.updatable", question: "OwnsService",
		reason: "an image update, by hand or in bulk, is refused as NotUpdatableOwn before a run is made",
	},
	{
		site: "internal/updates/apply_service.go:Applier.rollbackService", kind: ownRefused,
		ask: "internal/updates/apply.go:Applier.updatable", question: "OwnsService",
		reason: "reached only from updateService, whose service was asked about (NotUpdatableOwn)",
	},
	{
		site: "internal/swarmops/create.go:Create", kind: ownNew,
		reason: "makes a service from a new spec",
	},

	// The question of these rows is about the stack: refuseOwnStack, at the routes named (53-06).
	{
		site: "internal/stackops/deploy_swarm.go:Deps.DeploySwarm", kind: ownStack,
		reason: "stack deploy, roll back and update (stackdeploy.go, updates_stack.go), by hand, git, webhook or bulk: refuseOwnStack",
	},
	{
		site: "internal/stackops/swarm_objects.go:Deps.pruneServices", kind: ownStack,
		reason: "the end of DeploySwarm, with the routes of that row: refuseOwnStack",
	},
	{
		site: "internal/stackops/lifecycle.go:lifecycle.stopSwarm", kind: ownStack,
		reason: "stack stop (stacklifecycle.go): refuseOwnStack",
	},
	{
		site: "internal/stackops/lifecycle.go:lifecycle.startSwarm", kind: ownStack,
		reason: "stack start (stacklifecycle.go): refuseOwnStack",
	},
	{
		site: "internal/stackops/lifecycle.go:lifecycle.recreate", kind: ownStack,
		reason: "part of stack start (stacklifecycle.go): refuseOwnStack",
	},
	{
		site: "internal/stackops/remove.go:removal.removeWorkload", kind: ownStack,
		reason: "stack remove (stackremove.go): refuseOwnStack",
	},

	{
		site: "internal/selfupdate/helper/service.go:run.writeSpecUntil", kind: ownNarrow,
		reason: "the narrow path of D-35, the one function of the helper that writes a service (writeSpec goes through it): reached " +
			"from no route, run in the helper's own process, it writes the service whose ID the plan names (the driver took it from " +
			"TierPlan's own container label), against the version it has just read, and only the fields of the update " +
			"(TestEveryChangeGoesThroughTheGuard, TestServiceForwardSpec)",
	},
	{
		site: "internal/selfupdate/probes.go:askServiceUpdate", kind: ownNarrow,
		reason: "the readiness check's question whether an update is let through: its name can belong to no service, so nothing is changed",
	},
}

// ownNarrowSites are the only rows of the kind narrow.
var ownNarrowSites = []string{
	"internal/selfupdate/helper/service.go:run.writeSpecUntil",
	"internal/selfupdate/probes.go:askServiceUpdate",
}

// ownWritesOf are the service writes a function of the walk makes.
func ownWritesOf(fn *gateFunc) []string {
	var hit []string
	for _, name := range ownWriteNames {
		if fn.calls[name] {
			hit = append(hit, name)
		}
	}
	return hit
}

// The walk is the one of TestGateEnumerationStatic. internal/dockerx, which it leaves out, is the engine client itself, and
// internal/ingressdeploy writes TierPlan's ingress services, never the server's own.
func TestOwnServicePathsAreListed(t *testing.T) {
	t.Parallel()
	funcs := walkInternal(t)

	listed := map[string]ownPath{}
	var narrow []string
	for _, row := range ownPaths {
		if _, dup := listed[row.site]; dup {
			t.Errorf("%s has two rows", row.site)
		}
		listed[row.site] = row
		if row.reason == "" {
			t.Errorf("%s has no reason", row.site)
		}
		switch row.kind {
		case ownRefused:
			switch asker, there := funcs[row.ask]; {
			case !there:
				t.Errorf("%s: the function that asks, %q, is not found", row.site, row.ask)
			case !asker.calls[row.question]:
				t.Errorf("%s: %s no longer calls %s, so nothing keeps it from TierPlan's own service", row.site, row.ask, row.question)
			}
		case ownStack:
			if !strings.HasPrefix(row.site, "internal/stackops/") {
				t.Errorf("%s is of the kind %s and not of internal/stackops", row.site, row.kind)
			}
		case ownNarrow:
			narrow = append(narrow, row.site)
			if !strings.HasPrefix(row.site, "internal/selfupdate/") {
				t.Errorf("%s is of the kind %s, which only the self-update is", row.site, row.kind)
			}
		case ownNew:
			if fn, there := funcs[row.site]; there && !slices.Equal(ownWritesOf(fn), []string{"ServiceCreate"}) {
				t.Errorf("%s is of the kind %s and writes %v: only a create changes no service", row.site, row.kind, ownWritesOf(fn))
			}
		default:
			t.Errorf("%s has the kind %q, which is none of refused, stack, narrow and new", row.site, row.kind)
		}
	}
	slices.Sort(narrow)
	if !slices.Equal(narrow, ownNarrowSites) {
		t.Errorf("rows of the kind narrow = %v, want %v", narrow, ownNarrowSites)
	}

	found := map[string]bool{}
	for site, fn := range funcs {
		hit := ownWritesOf(fn)
		if len(hit) == 0 || strings.HasPrefix(site, "internal/ingressdeploy/") {
			continue
		}
		found[site] = true
		if _, ok := listed[site]; !ok {
			t.Errorf("%s calls %s and has no row in ownPaths of own_paths_test.go: keep it from the service TierPlan runs in, and say how in a row", site, strings.Join(hit, ", "))
		}
	}
	for site := range listed {
		if !found[site] {
			t.Errorf("%s has a row in ownPaths, but no function of that name writes a service any more: remove the row", site)
		}
	}
}

// A refusal asks what the server was handed: routes built without the identity would refuse nothing, and no test of the
// routes would see it.
func TestOwnServiceIdentityIsHandedOver(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob(filepath.Join("..", "server", "*.go"))
	if err != nil || len(files) == 0 {
		t.Fatalf("list internal/server: %v", err)
	}
	// The dependencies of the routes and of the updates that ask about the own service.
	want := []string{"api.ConfigsDeps", "api.SecretsDeps", "api.ServicesDeps", "updates.Service"}
	handed := map[string]bool{}
	fset := token.NewFileSet()
	for _, p := range files {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, p, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok {
				return true
			}
			sel, ok := lit.Type.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if !ok || !slices.Contains(want, pkg.Name+"."+sel.Sel.Name) {
				return true
			}
			name := pkg.Name + "." + sel.Sel.Name
			has := slices.ContainsFunc(lit.Elts, func(el ast.Expr) bool {
				kv, ok := el.(*ast.KeyValueExpr)
				if !ok {
					return false
				}
				key, ok := kv.Key.(*ast.Ident)
				return ok && key.Name == "Self"
			})
			if !has {
				t.Errorf("%s: %s is built without Self", fset.Position(lit.Pos()), name)
			}
			handed[name] = true
			return true
		})
	}
	for _, name := range want {
		if !handed[name] {
			t.Errorf("internal/server builds no %s: update this test", name)
		}
	}
}
