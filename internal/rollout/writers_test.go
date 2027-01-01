// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// A rollout updates the proxies, then keepalived, then the agents, one part after another. That holds only while every
// place that writes the image of one of these services asks the gate first. The next feature that writes such a service
// would be one more place, and nobody would notice until a fleet rolled out of order. This test reads the source and
// fails for a write it does not know. It reads text only: it needs no engine, and also sees a package that does not build.

// engineWrites are the calls that send an image to an engine or to an agent, or have an agent remove its service.
var engineWrites = []string{
	"DeployStandalone", "DeploySwarm", "DeploySystem", "SendUninstall", "SendUpdate", "ServiceCreate", "ServiceForceUpdate",
	"ServiceRollback", "ServiceSpecUpdate", "ServiceUpdate", "ServiceUpdateAuthFromSpec",
}

// serverImages are the functions that name the image of this server's version.
var serverImages = []string{"AgentImage", "IngressImage", "KeepalivedImage"}

// gateFuncs are the ways a writer asks: the three functions that say which image is wanted now, and the agent updater's
// two questions.
var gateFuncs = []string{"held", "heldByHand", "wantedKeepalived", "wantedProxy", "wantedStandaloneImage"}

// gatedPackages write the proxy, keepalived and agent services.
var gatedPackages = []string{"internal/agents", "internal/ingressdeploy"}

// reservedNames are the names of those three services, and reservedConsts the constants that hold them.
var (
	reservedNames  = []string{"tierplan-agent", "tierplan-ingress", "tierplan-keepalived"}
	reservedConsts = []string{"agents.ServiceName", "ingress.ProjectName", "ingress.ServiceName", "ingress.ServiceNameKeepalived"}
)

// askLink says that the function at from calls call, or hands it on as a value where call is not one of gateFuncs. A function is named "internal/<path>.go:Func", a method
// "internal/<path>.go:Recv.Func".
type askLink struct{ from, call string }

// imageWriter is one function that writes, with how many writes it holds. It says how it asks the gate, or why it need
// not. asks leads from the function, or from a caller of it, to one of gateFuncs. passes says that the function writes
// what its caller hands it: a call of it is a write of the caller's, so every caller is on the list too. The asks of such
// a function are what it does itself, a claim, and need not reach the gate.
type imageWriter struct {
	site   string
	writes int
	asks   []askLink
	passes bool
	reason string
}

// imageUse is one function that names an image of this server's version, how often, and what for.
type imageUse struct {
	site, image string
	uses        int
	reason      string
}

// The files of the writers, so that the lists stay readable.
const (
	agentsInstall   = "internal/agents/install.go:"
	agentsUninstall = "internal/agents/uninstall.go:"
	agentsUpdater   = "internal/agents/updater.go:"
	agentsHold      = "internal/agents/updater_hold.go:"
	agentsPutBack   = "internal/agents/updater_putback.go:"

	ingressEnable       = "internal/ingressdeploy/enable.go:"
	ingressEnsure       = "internal/ingressdeploy/ensure.go:"
	ingressStandalone   = "internal/ingressdeploy/ensure_standalone.go:"
	ingressHold         = "internal/ingressdeploy/hold.go:"
	ingressHoldSpec     = "internal/ingressdeploy/hold_spec.go:"
	ingressHostEnable   = "internal/ingressdeploy/standalone_enable.go:"
	ingressHostRollback = "internal/ingressdeploy/standalone_rollback.go:"
	ingressVIPChange    = "internal/ingressdeploy/vip_change.go:"
	ingressVIPEnable    = "internal/ingressdeploy/vip_enable.go:"
)

// gateAsks are the links from the functions of gateFuncs, and from the claims, down to the rollout itself.
var gateAsks = []askLink{
	{ingressHoldSpec + "Service.wantedProxy", "wanted"},
	{ingressHoldSpec + "Service.wantedKeepalived", "wanted"},
	{ingressHoldSpec + "Service.wanted", "held"},
	{ingressHold + "Service.held", "ask"},
	{ingressHold + "Service.held", "HeldFor"},
	{ingressHold + "Service.ask", "Held"},
	{ingressHold + "Service.wantedStandaloneImage", "HeldFor"},
	{ingressHoldSpec + "Service.prepareKeepalived", "claimWrite"},
	{ingressHold + "Service.claimStandalone", "claimWrite"},
	{ingressHold + "Service.claimWrite", "Claim"},
	{agentsHold + "Updater.held", "Held"},
	{agentsHold + "Updater.heldByHand", "HeldByHand"},
	{agentsHold + "Updater.allowedByHand", "heldByHand"},
	{agentsHold + "Updater.claimOpened", "Claim"},
}

// The reasons that more than one writer has.
const (
	wayBack = "the way back to the image the part had: it runs after the failure is recorded and the rollout has claimed " +
		"it, so the gate has nothing left to decide"
	removal = "removes the agents of an environment that is being removed; it writes no image"
)

// keepalivedByHand is how a write of keepalived by hand asks: through prepareKeepalived.
func keepalivedByHand(site string) []askLink {
	return []askLink{{site, "prepareKeepalived"}, {ingressHoldSpec + "Service.prepareKeepalived", "wantedKeepalived"}}
}

// imageWriters is every function of gatedPackages that writes.
var imageWriters = []imageWriter{
	// The swarm proxy and keepalived.
	{site: ingressEnable + "Service.ensureService", writes: 2, asks: []askLink{
		{ingressEnable + "Service.ensureService", "wantedProxy"}, {ingressEnable + "Service.ensureService", "claimWrite"},
	}},
	{site: ingressEnsure + "Service.ensureKeepalived", writes: 2, asks: []askLink{
		{ingressEnsure + "Service.ensureKeepalived", "wantedKeepalived"}, {ingressEnsure + "Service.ensureKeepalived", "claimWrite"},
	}},
	{site: ingressVIPEnable + "vipRun.makeService", writes: 2, asks: keepalivedByHand(ingressVIPEnable + "vipRun.makeService")},
	{site: ingressVIPChange + "vipChangeRun.roll", writes: 2, asks: keepalivedByHand(ingressVIPChange + "vipChangeRun.roll")},
	{site: ingressVIPChange + "vipChangeRun.replace", writes: 1, asks: keepalivedByHand(ingressVIPChange + "vipChangeRun.replace")},

	// The proxy of a standalone host.
	{site: ingressStandalone + "Service.runSystemJob", writes: 1, passes: true,
		reason: "brings up the project its caller built"},
	{site: ingressStandalone + "Service.redeployStandalone", writes: 1, passes: true,
		reason: "brings up the image its caller got from wantedStandaloneImage, and claims the write itself",
		asks:   []askLink{{ingressStandalone + "Service.redeployStandalone", "claimStandalone"}}},
	{site: ingressStandalone + "Service.ensureStandalonePass", writes: 1, asks: []askLink{
		{ingressStandalone + "Service.ensureStandalonePass", "redeployStandalone"},
		{ingressStandalone + "Service.ensureStandalonePass", "ask"},
		{ingressStandalone + "Service.ensureStandalonePass", "standaloneSurvey"},
		{ingressStandalone + "Service.standaloneSurvey", "wantedStandaloneImage"},
	}},
	{site: ingressHostEnable + "standaloneEnable.systemStep", writes: 1, passes: true,
		reason: "brings up the image tokenStep of the same job got from wantedStandaloneImage, and claims the write itself",
		asks:   []askLink{{ingressHostEnable + "standaloneEnable.systemStep", "claimStandalone"}}},
	{site: ingressHostEnable + "Service.runStandaloneEnable", writes: 1, asks: []askLink{
		{ingressHostEnable + "Service.runStandaloneEnable", "systemStep"},
		{ingressHostEnable + "Service.runStandaloneEnable", "tokenStep"},
		{ingressHostEnable + "standaloneEnable.tokenStep", "ask"},
		{ingressHostEnable + "standaloneEnable.tokenStep", "wantedStandaloneImage"},
	}},
	{site: ingressHostRollback + "Service.rollBackLocked", writes: 1, passes: true, reason: wayBack},
	{site: ingressHostRollback + "Service.RollBackStandalone", writes: 1, reason: wayBack},

	// The agents.
	{site: agentsUpdater + "hubSource.SendUpdate", writes: 1,
		reason: "the adapter of the hub to the updater; every call of SendUpdate is on this list"},
	{site: agentsUpdater + "Updater.send", writes: 1, passes: true, reason: "writes the message of the update its caller made"},
	{site: agentsUpdater + "Updater.start", writes: 1, passes: true,
		reason: "starts the update to this server's version; its callers ask the gate"},
	{site: agentsUpdater + "Updater.autoSend", writes: 1, asks: []askLink{
		{agentsUpdater + "Updater.autoSend", "held"}, {agentsUpdater + "Updater.autoSend", "claimOpened"},
	}},
	{site: agentsUpdater + "Updater.UpdateAgent", writes: 2,
		asks: []askLink{{agentsUpdater + "Updater.UpdateAgent", "heldByHand"}}},
	{site: agentsUpdater + "Updater.UpdateAll", writes: 2, asks: []askLink{
		{agentsUpdater + "Updater.UpdateAll", "heldByHand"}, {agentsUpdater + "Updater.UpdateAll", "allowedByHand"},
	}},
	{site: agentsPutBack + "Updater.putBack", writes: 1, passes: true, reason: wayBack},
	{site: agentsPutBack + "Updater.PutBack", writes: 1, reason: wayBack},
	{site: agentsUpdater + "hubSource.SendUninstall", writes: 1, reason: removal},
	{site: agentsUninstall + "Updater.uninstallOne", writes: 1, reason: removal},
}

// serverImageUses is every use of serverImages.
var serverImageUses = []imageUse{
	{ingressEnable + "Service.Preview", "IngressImage", 1, "shown in the preview of an enable"},
	{ingressEnable + "Service.runEnable", "IngressImage", 1, "what the job and its audit entry report"},
	{ingressEnable + "Service.desiredService", "IngressImage", 1, "the wanted spec, which is written through wantedProxy"},
	{ingressHold + "Service.wantedStandaloneImage", "IngressImage", 1, "the answer for a standalone proxy, under the gate"},
	{ingressHostEnable + "Service.previewStandalone", "IngressImage", 1,
		"shown in the preview while the host is not read; then wantedStandaloneImage takes its place"},
	{ingressEnsure + "Service.desiredKeepalived", "KeepalivedImage", 1, "the wanted spec, which is written through wantedKeepalived"},
	{ingressVIPEnable + "Service.runVIPEnable", "KeepalivedImage", 1, "what the job reports"},
	{ingressVIPChange + "Service.runVIPChange", "KeepalivedImage", 1, "what the job reports"},
	{agentsUpdater + "Updater.target", "AgentImage", 1,
		"the image of the update to this server's version, sent only through start, whose callers ask"},
	{agentsInstall + "BuildInstall", "AgentImage", 1, "the install command of a new agent: it makes what is missing"},
	{agentsInstall + "HostRouteMountCommand", "AgentImage", 1, "a command an admin runs; the server writes nothing"},
	{agentsInstall + "UpdateHint", "AgentImage", 1, "a command shown to an admin; the server writes nothing"},
	{"internal/api/agents.go:AgentsDeps.updates", "AgentImage", 1, "a command shown to an admin; the server writes nothing"},
	{"internal/api/settings_selfupdate_rollout.go:manualAgentCommand", "AgentImage", 1,
		"a command shown to an admin; the server writes nothing"},
	{"internal/server/rollout_plan.go:rolloutFleet.Images", "IngressImage", 1, plannedImage},
	{"internal/server/rollout_plan.go:rolloutFleet.Images", "KeepalivedImage", 1, plannedImage},
	{"internal/server/rollout_plan.go:rolloutFleet.Images", "AgentImage", 1, plannedImage},
}

// plannedImage is why the list of an update names the images.
const plannedImage = "the image a row of an update is to get, which the server writes nothing with"

// reservedWriters are files outside gatedPackages that name a reserved service and write, each with why that is safe.
var reservedWriters = map[string]string{}

// advice ends the message for a write that is not accounted for.
const advice = "A rollout holds this image until the part's turn, and the gate belongs at every place that decides a " +
	"live service's image, standalone proxies included. Ask it through wantedProxy, wantedKeepalived, " +
	"wantedStandaloneImage or the updater's gate, or add the function to the list in internal/rollout/writers_test.go " +
	"with the reason."

// sourceFunc is what this test reads of one function.
type sourceFunc struct {
	calls   map[string]bool // the functions and methods it calls
	selects map[string]int  // the x.Name it names, called or handed on
	idents  map[string]int  // every name it uses
}

// sourceTree is what this test reads of the source.
type sourceTree struct {
	funcs    map[string]*sourceFunc // by site
	reserved map[string]bool        // files that name a reserved service
}

// readSource parses files, a path from the repository root for each source text.
func readSource(files map[string]string) (sourceTree, error) {
	out := sourceTree{funcs: map[string]*sourceFunc{}, reserved: map[string]bool{}}
	fset := token.NewFileSet()
	for name, src := range files {
		file, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			return out, err
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.BasicLit:
				if s, err := strconv.Unquote(x.Value); err == nil && slices.Contains(reservedNames, s) {
					out.reserved[name] = true
				}
			case *ast.SelectorExpr:
				if pkg, ok := x.X.(*ast.Ident); ok && slices.Contains(reservedConsts, pkg.Name+"."+x.Sel.Name) {
					out.reserved[name] = true
				}
			}
			return true
		})
		for _, decl := range file.Decls {
			site, body := name+":(package level)", ast.Node(decl)
			if fd, ok := decl.(*ast.FuncDecl); ok {
				if fd.Body == nil {
					continue
				}
				site, body = name+":"+funcName(fd), fd.Body
			}
			fn := out.funcs[site]
			if fn == nil {
				fn = &sourceFunc{calls: map[string]bool{}, selects: map[string]int{}, idents: map[string]int{}}
				out.funcs[site] = fn
			}
			ast.Inspect(body, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.CallExpr:
					switch f := x.Fun.(type) {
					case *ast.SelectorExpr:
						fn.calls[f.Sel.Name] = true
					case *ast.Ident:
						fn.calls[f.Name] = true
					}
				case *ast.SelectorExpr:
					fn.selects[x.Sel.Name]++
				case *ast.Ident:
					fn.idents[x.Name]++
				}
				return true
			})
		}
	}
	return out, nil
}

// funcName is "Func", or "Recv.Func" for a method.
func funcName(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return fd.Name.Name
	}
	t := fd.Recv.List[0].Type
	if p, ok := t.(*ast.StarExpr); ok {
		t = p.X
	}
	if id, ok := t.(*ast.Ident); ok {
		return id.Name + "." + fd.Name.Name
	}
	return fd.Name.Name
}

// fileOf and bareName are the two ends of a site.
func fileOf(site string) string { f, _, _ := strings.Cut(site, ":"); return f }

func bareName(site string) string {
	_, name, _ := strings.Cut(site, ":")
	return name[strings.LastIndex(name, ".")+1:]
}

// writesOf are the calls of names that fn holds, each as often as it is there.
func writesOf(fn *sourceFunc, names map[string]bool) (n int, which []string) {
	for name := range names {
		if fn.selects[name] > 0 {
			n += fn.selects[name]
			which = append(which, name)
		}
	}
	slices.Sort(which)
	return n, which
}

// linkProblems are the links that no longer hold.
func linkProblems(tree sourceTree, links []askLink) []string {
	var out []string
	for _, l := range links {
		switch fn := tree.funcs[l.from]; {
		case fn == nil:
			out = append(out, fmt.Sprintf("%s: the function that is to call %s is not found. %s", l.from, l.call, advice))
		case !fn.calls[l.call] && (fn.selects[l.call] == 0 || slices.Contains(gateFuncs, l.call)):
			out = append(out, fmt.Sprintf("%s no longer calls %s, so the gate is not asked on this way. %s", l.from, l.call, advice))
		}
	}
	return out
}

// writerProblems holds the list of writers against the source, in both directions.
func writerProblems(tree sourceTree, writers []imageWriter) []string {
	var out []string
	// What counts as a write in each package: the engine's calls, and the functions that pass a write on.
	names := map[string]map[string]bool{}
	for _, pkg := range gatedPackages {
		names[pkg] = map[string]bool{}
		for _, w := range engineWrites {
			names[pkg][w] = true
		}
	}
	listed := map[string]bool{}
	for _, w := range writers {
		if listed[w.site] {
			out = append(out, w.site+" is on the list twice")
		}
		listed[w.site] = true
		if pkg := path.Dir(fileOf(w.site)); w.passes && names[pkg] != nil {
			names[pkg][bareName(w.site)] = true
		}
	}
	for site, fn := range tree.funcs {
		of := names[path.Dir(fileOf(site))]
		if of == nil || listed[site] {
			continue
		}
		if n, which := writesOf(fn, of); n > 0 {
			out = append(out, fmt.Sprintf("%s writes with %s and is not on the list. %s", site, strings.Join(which, ", "), advice))
		}
	}
	for _, w := range writers {
		fn, of := tree.funcs[w.site], names[path.Dir(fileOf(w.site))]
		if fn == nil || of == nil {
			out = append(out, w.site+" is on the list and no function of that name is in the packages that write: remove or "+
				"rename the entry in internal/rollout/writers_test.go")
			continue
		}
		if n, which := writesOf(fn, of); n != w.writes {
			out = append(out, fmt.Sprintf("%s holds %d writes (%s) and the list says %d. %s", w.site, n, strings.Join(which, ", "), w.writes, advice))
		}
		if w.reason == "" && (w.passes || len(w.asks) == 0) {
			out = append(out, w.site+" has no reason")
		}
		if len(w.asks) == 0 {
			continue
		}
		out = append(out, linkProblems(tree, w.asks)...)
		if !w.passes && !slices.ContainsFunc(w.asks, func(l askLink) bool { return slices.Contains(gateFuncs, l.call) }) {
			out = append(out, fmt.Sprintf("%s: its way of asking reaches none of %s", w.site, strings.Join(gateFuncs, ", ")))
		}
		// Every link has to lead to the function, or the entry would be satisfied by a question asked somewhere else.
		reached, joined := map[string]bool{bareName(w.site): true}, make([]bool, len(w.asks))
		for range w.asks {
			for i, l := range w.asks {
				if reached[bareName(l.from)] || reached[l.call] {
					reached[bareName(l.from)], reached[l.call], joined[i] = true, true, true
				}
			}
		}
		for i, l := range w.asks {
			if !joined[i] {
				out = append(out, fmt.Sprintf("%s: the call of %s in %s does not lead to it", w.site, l.call, l.from))
			}
		}
	}
	slices.Sort(out)
	return out
}

// imageProblems holds the list of the uses of the server's image against the source, in both directions.
func imageProblems(tree sourceTree, uses []imageUse) []string {
	var out []string
	listed := map[string]bool{}
	for _, u := range uses {
		key := u.site + " " + u.image
		if listed[key] {
			out = append(out, key+" is on the list twice")
		}
		listed[key] = true
		if u.reason == "" {
			out = append(out, key+" has no reason")
		}
		n := 0
		if fn := tree.funcs[u.site]; fn != nil {
			n = fn.idents[u.image]
		}
		if n != u.uses {
			out = append(out, fmt.Sprintf("%s names %s %d times and the list says %d. %s", u.site, u.image, n, u.uses, advice))
		}
	}
	for site, fn := range tree.funcs {
		for _, image := range serverImages {
			if fn.idents[image] > 0 && !listed[site+" "+image] {
				out = append(out, fmt.Sprintf("%s names %s and is not on the list. %s", site, image, advice))
			}
		}
	}
	slices.Sort(out)
	return out
}

// reservedProblems are the writes outside the gated packages, in a file that names one of their services.
func reservedProblems(tree sourceTree, allowed map[string]string) []string {
	var out []string
	engine := map[string]bool{}
	for _, w := range engineWrites {
		engine[w] = true
	}
	hit := map[string]bool{}
	for site, fn := range tree.funcs {
		file := fileOf(site)
		if !tree.reserved[file] || slices.Contains(gatedPackages, path.Dir(file)) {
			continue
		}
		if n, which := writesOf(fn, engine); n > 0 {
			hit[file] = true
			if allowed[file] == "" {
				out = append(out, fmt.Sprintf("%s writes with %s in a file that names a reserved service. %s", site, strings.Join(which, ", "), advice))
			}
		}
	}
	for file := range allowed {
		if !hit[file] {
			out = append(out, file+" is allowed to write beside a reserved name and no longer does: remove it")
		}
	}
	slices.Sort(out)
	return out
}

// sourceFiles are the source texts of the server and the commands. internal/dockerx is left out: it is the engine client.
func sourceFiles(t *testing.T) map[string]string {
	t.Helper()
	root := filepath.Join("..", "..") // internal/rollout -> the repository root
	out := map[string]string{}
	for _, dir := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			if d.IsDir() {
				if rel == "internal/dockerx" || d.Name() == "testdata" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") {
				return nil
			}
			src, err := os.ReadFile(p) //nolint:gosec // G304: a file of this repository, found by the walk above
			out[rel] = string(src)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func TestEveryImageWriterAsks(t *testing.T) {
	t.Parallel()

	t.Run("source", func(t *testing.T) {
		t.Parallel()
		tree, err := readSource(sourceFiles(t))
		if err != nil {
			t.Fatal(err)
		}
		problems := slices.Concat(linkProblems(tree, gateAsks), writerProblems(tree, imageWriters),
			imageProblems(tree, serverImageUses), reservedProblems(tree, reservedWriters))
		for _, p := range problems {
			t.Error(p)
		}
	})

	// The guard itself, on a made-up source: a list that is satisfied by anything would guard nothing.
	const (
		file   = "internal/ingressdeploy/made.go"
		asking = `package ingressdeploy

func (s *Service) ensureService() {
	s.wantedProxy()
	s.c.ServiceUpdate()
}

func (s *Service) send(w want) { s.system.DeploySystem(w) }

func (s *Service) ensureProject() {
	s.send(s.wantedStandaloneImage())
}
`
	)
	listed := []imageWriter{
		{site: file + ":Service.ensureService", writes: 1, asks: []askLink{{file + ":Service.ensureService", "wantedProxy"}}},
		{site: file + ":Service.send", writes: 1, passes: true, reason: "sends what its caller built"},
		{site: file + ":Service.ensureProject", writes: 1, asks: []askLink{
			{file + ":Service.ensureProject", "send"}, {file + ":Service.ensureProject", "wantedStandaloneImage"},
		}},
	}
	read := func(t *testing.T, files map[string]string) sourceTree {
		t.Helper()
		tree, err := readSource(files)
		if err != nil {
			t.Fatal(err)
		}
		return tree
	}
	// wants checks that there is exactly one problem, and that it says where and what.
	wants := func(t *testing.T, problems []string, says ...string) {
		t.Helper()
		if len(problems) != 1 {
			t.Fatalf("problems = %q, want one", problems)
		}
		for _, s := range says {
			if !strings.Contains(problems[0], s) {
				t.Errorf("the message does not say %q: %s", s, problems[0])
			}
		}
	}

	t.Run("a list that holds", func(t *testing.T) {
		t.Parallel()
		if problems := writerProblems(read(t, map[string]string{file: asking}), listed); len(problems) != 0 {
			t.Errorf("problems = %q", problems)
		}
	})
	t.Run("a writer that is not listed", func(t *testing.T) {
		t.Parallel()
		tree := read(t, map[string]string{file: asking + "\nfunc (s *Service) repair() { s.c.ServiceUpdate() }\n"})
		wants(t, writerProblems(tree, listed), file, "Service.repair", "ServiceUpdate", "Ask it through", "writers_test.go")
	})
	t.Run("a writer handed on as a value", func(t *testing.T) {
		t.Parallel()
		tree := read(t, map[string]string{file: asking + "\nfunc (s *Service) later() { run(s.c.ServiceCreate) }\n"})
		wants(t, writerProblems(tree, listed), file, "Service.later", "ServiceCreate")
	})
	t.Run("a second write in a listed function", func(t *testing.T) {
		t.Parallel()
		src := strings.Replace(asking, "s.c.ServiceUpdate()", "s.c.ServiceUpdate()\n\ts.c.ServiceCreate()", 1)
		wants(t, writerProblems(read(t, map[string]string{file: src}), listed), file, "Service.ensureService", "2 writes")
	})
	t.Run("a new caller of a function that passes a write on", func(t *testing.T) {
		t.Parallel()
		tree := read(t, map[string]string{file: asking + "\nfunc (s *Service) repair() { s.send(want{}) }\n"})
		wants(t, writerProblems(tree, listed), file, "Service.repair", "send", "Ask it through")
	})
	t.Run("an entry without its function", func(t *testing.T) {
		t.Parallel()
		gone := append(slices.Clone(listed), imageWriter{site: file + ":Service.gone", writes: 1, reason: "made up"})
		wants(t, writerProblems(read(t, map[string]string{file: asking}), gone), file, "Service.gone", "remove or rename")
	})
	t.Run("an entry that no longer asks", func(t *testing.T) {
		t.Parallel()
		src := strings.Replace(asking, "s.wantedProxy()", "s.desiredService()", 1)
		wants(t, writerProblems(read(t, map[string]string{file: src}), listed), file, "Service.ensureService",
			"no longer calls wantedProxy", "writers_test.go")
	})
	t.Run("a question that does not lead to the writer", func(t *testing.T) {
		t.Parallel()
		apart := slices.Clone(listed)
		apart[0].asks = []askLink{{file + ":Service.ensureProject", "wantedStandaloneImage"}}
		wants(t, writerProblems(read(t, map[string]string{file: asking}), apart), "Service.ensureService", "does not lead to it")
	})
	t.Run("an entry that neither asks nor says why", func(t *testing.T) {
		t.Parallel()
		silent := slices.Clone(listed)
		silent[0].asks = nil
		wants(t, writerProblems(read(t, map[string]string{file: asking}), silent), "Service.ensureService", "no reason")
	})
	t.Run("a new use of the server's image", func(t *testing.T) {
		t.Parallel()
		src := "package api\n\nfunc repair() { write(ingressdeploy.IngressImage(v)) }\n"
		tree := read(t, map[string]string{"internal/api/made.go": src})
		wants(t, imageProblems(tree, nil), "internal/api/made.go", "repair", "IngressImage", "writers_test.go")
		wants(t, imageProblems(tree, []imageUse{{site: "internal/api/made.go:repair", image: "IngressImage", uses: 2, reason: "made up"}}),
			"1 times and the list says 2")
	})
	t.Run("a write of a reserved service elsewhere", func(t *testing.T) {
		t.Parallel()
		for _, name := range []string{`"tierplan-keepalived"`, "ingress.ServiceName"} {
			src := "package api\n\nfunc repair() { c.ServiceUpdate(" + name + ") }\n"
			tree := read(t, map[string]string{"internal/api/made.go": src})
			wants(t, reservedProblems(tree, map[string]string{}), "internal/api/made.go", "repair", "reserved service")
		}
	})
}
