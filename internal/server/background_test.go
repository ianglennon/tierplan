// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// observersOnly builds a server that starts its observers and no worker, as one on probation does (D-13).
func observersOnly() Option { return func(o *buildOptions) { o.observersOnly = true } }

// The functions that may start background work. (*vulnScan).start is the scan service's list of its own loops, which
// startWorkers hands the server's Go to. startHeld is what a server that holds every change runs beside its observers.
const (
	observersFunc = "(*Server).startObservers"
	workersFunc   = "(*Server).startWorkers"
	heldFunc      = "(*Server).startHeld"
	scanFunc      = "(*vulnScan).start"
)

// loopStarts are the method names that start something that goes on.
var loopStarts = []string{"Start", "StartAll", "start", "Run"}

func parseSources(t *testing.T, sources map[string]string) (*token.FileSet, []*ast.File) {
	t.Helper()
	fset := token.NewFileSet()
	var files []*ast.File
	for name, src := range sources {
		f, err := parser.ParseFile(fset, name, src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		files = append(files, f)
	}
	return fset, files
}

// serverSources are the files of this package that are built into the server.
func serverSources(t *testing.T) map[string]string {
	t.Helper()
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	sources := map[string]string{}
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		b, err := os.ReadFile(name) //nolint:gosec // G304: the names are this package's own Go files
		if err != nil {
			t.Fatal(err)
		}
		sources[name] = string(b)
	}
	return sources
}

func render(n ast.Node) string {
	var b bytes.Buffer
	_ = printer.Fprint(&b, token.NewFileSet(), n)
	return b.String()
}

// funcName is Build, or (*Server).startWorkers for a method.
func funcName(d *ast.FuncDecl) string {
	if d.Recv == nil || len(d.Recv.List) == 0 {
		return d.Name.Name
	}
	return "(" + render(d.Recv.List[0].Type) + ")." + d.Name.Name
}

// takesBackground is whether the background context, which Build names bg, is an argument of the call.
func takesBackground(call *ast.CallExpr) bool {
	return slices.ContainsFunc(call.Args, func(a ast.Expr) bool {
		id, ok := a.(*ast.Ident)
		return ok && id.Name == "bg"
	})
}

func mentionsBackground(n ast.Node) bool {
	found := false
	ast.Inspect(n, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && id.Name == "bg" {
			found = true
		}
		return !found
	})
	return found
}

// callee is the name of what a call calls: the method or the function, without what it is called on.
func callee(call *ast.CallExpr) string {
	switch f := call.Fun.(type) {
	case *ast.SelectorExpr:
		return f.Sel.Name
	case *ast.Ident:
		return f.Name
	}
	return ""
}

// waitGroupStart is s.background.Go or s.background.Add, called or handed on.
func waitGroupStart(n ast.Node) bool {
	sel, ok := n.(*ast.SelectorExpr)
	if !ok || (sel.Sel.Name != "Go" && sel.Sel.Name != "Add") {
		return false
	}
	on, ok := sel.X.(*ast.SelectorExpr)
	return ok && on.Sel.Name == "background"
}

// startedElsewhere is every place in files, as file:line: what, that starts background work outside the functions that
// may. In Build, whatever else takes the background context is one too, whatever its name is, and so is any go
// statement.
func startedElsewhere(fset *token.FileSet, files []*ast.File) []string {
	var out []string
	for _, f := range files {
		for _, decl := range f.Decls {
			d, ok := decl.(*ast.FuncDecl)
			if !ok || d.Body == nil {
				continue
			}
			name := funcName(d)
			if name == observersFunc || name == workersFunc || name == heldFunc || name == scanFunc {
				continue
			}
			ast.Inspect(d.Body, func(n ast.Node) bool {
				bad := false
				switch n := n.(type) {
				case *ast.GoStmt:
					bad = name == "Build" || mentionsBackground(n)
				case *ast.SelectorExpr:
					bad = waitGroupStart(n)
				case *ast.CallExpr:
					if takesBackground(n) {
						c := callee(n)
						bad = slices.Contains(loopStarts, c) ||
							(name == "Build" && c != "startObservers" && c != "startWorkers")
					}
				}
				if bad {
					p := fset.Position(n.Pos())
					text, _, _ := strings.Cut(render(n), "\n")
					out = append(out, fmt.Sprintf("%s:%d: %s", p.Filename, p.Line, text))
				}
				return true
			})
		}
	}
	slices.Sort(out)
	return out
}

// A loop that is started anywhere but in startObservers, startWorkers or startHeld would run on a server that may only
// look, so there is no other place (D-14).
func TestBackgroundStartsInTwoPlaces(t *testing.T) {
	t.Run("a loop elsewhere is seen", func(t *testing.T) {
		const bad = `package server
func Build(ctx context.Context) {
	bg, stop := context.WithCancel(ctx)
	srv.background.Go(func() { a.Run(bg) })
	go b.loop()
	c.StartAll(bg)
	d.Start(bg)
	e.start(bg, nil)
	f.Follow(bg)
	g.hand(srv.background.Go)
	srv.background.Add(1)
	srv.startObservers(bg)
	srv.startWorkers(bg)
}
func (s *Server) later(bg context.Context) {
	go h.Watch(bg)
	i.Run(bg)
	j.Use(bg)
}
func (s *Server) startWorkers(bg context.Context) {
	s.background.Go(func() { k.Run(bg) })
}
`
		fset, files := parseSources(t, map[string]string{"bad.go": bad})
		want := []string{
			"bad.go:4: srv.background.Go", "bad.go:4: a.Run(bg)", "bad.go:5: go b.loop()", "bad.go:6: c.StartAll(bg)",
			"bad.go:7: d.Start(bg)", "bad.go:8: e.start(bg, nil)", "bad.go:9: f.Follow(bg)", "bad.go:10: srv.background.Go",
			"bad.go:11: srv.background.Add", "bad.go:16: go h.Watch(bg)", "bad.go:17: i.Run(bg)",
		}
		slices.Sort(want)
		if got := startedElsewhere(fset, files); !slices.Equal(got, want) {
			t.Errorf("found:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	})

	fset, files := parseSources(t, serverSources(t))
	for _, at := range startedElsewhere(fset, files) {
		t.Errorf("background work started outside startObservers, startWorkers and startHeld: %s", at)
	}

	// The rules above know the background context by its name, so Build has to hand that name to all three, observers
	// first. What startHeld hands on once the hold ends is in the lists.
	var handed []string
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			if d, ok := n.(*ast.FuncDecl); ok && funcName(d) == heldFunc {
				return false
			}
			if call, ok := n.(*ast.CallExpr); ok && takesBackground(call) {
				if c := callee(call); c == "startObservers" || c == "startWorkers" || c == "startHeld" {
					handed = append(handed, c)
				}
			}
			return true
		})
	}
	if want := []string{"startObservers", "startHeld", "startWorkers"}; !slices.Equal(handed, want) {
		t.Errorf("Build hands bg to %v, want %v", handed, want)
	}
}

// loopsOf are the names of what fn starts: every call that is handed the background context, without the s. or d. it is
// reached through.
func loopsOf(t *testing.T, files []*ast.File, fn string) []string {
	t.Helper()
	var out []string
	found := false
	for _, f := range files {
		for _, decl := range f.Decls {
			d, ok := decl.(*ast.FuncDecl)
			if !ok || funcName(d) != fn {
				continue
			}
			found = true
			ast.Inspect(d.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				// A goroutine of the server that is handed nothing to end it by would be in no list.
				if waitGroupStart(call.Fun) && !mentionsBackground(call) {
					t.Errorf("%s starts something without the background context: %s", fn, render(call))
				}
				if takesBackground(call) {
					name := render(call.Fun)
					name = strings.TrimPrefix(strings.TrimPrefix(name, "s."), "d.")
					out = append(out, name)
				}
				return true
			})
		}
	}
	if !found {
		t.Errorf("there is no %s", fn)
	}
	slices.Sort(out)
	return out
}

// The lists, complete: a loop that is in none of them fails this test, and so does one that moved. An observer only
// looks at hosts or writes to TierPlan's own database. A worker reaches a host or an outside service, or removes
// something (D-12, D-67; 52-RESEARCH.md Q2). What is held runs only while the server holds every change: it writes to
// nothing but the helper's container and the restart policy of the server's own, and then starts the workers.
func TestBackgroundLists(t *testing.T) {
	observers := []string{
		"addressSpaces.Run", "agentAudit.Run", "anonAudit.Run", "broker.Run", "clusters.Run", "envs.StartAll",
		"ingressAudit.Run", "refusals.Run", "tokenUsage.Run", "update.follow", "watcher.Run",
	}
	workers := []string{
		"acme.Run", "audit.RunNightly", "auth.RunSessionCleanup", "backups.Run", "drift.Start", "gitSync.RunMirrorGC",
		"gitSync.RunPoller", "hsts.Run", "ingressCerts.Run", "ingressHub.Run", "ingressRecon.Run", "installer.waitIn",
		"janitor.Run", "jobStore.RunPurge", "loop.Run", "releaseSched.Run", "releases.Run", "rollout.Run", "runCertRefresh",
		"scans.start", "updateRecovery.Run", "updates.Run", "vulnDB.sched.Run",
	}
	// The loops of the scan service, which scans.start runs.
	scans := []string{
		"v.holderWatch.Run", "v.periodic.Run", "v.reconciler.Run", "v.rematch.Run", "v.revoker.Run", "v.service.Run",
		"vulnscan.RunAlertSweep", "vulnscan.RunGC",
	}
	held := []string{"startWorkers", "update.await", "update.follow"}
	_, files := parseSources(t, serverSources(t))
	for _, tc := range []struct {
		fn   string
		want []string
	}{{observersFunc, observers}, {workersFunc, workers}, {heldFunc, held}, {scanFunc, scans}} {
		if got := loopsOf(t, files, tc.fn); !slices.Equal(got, tc.want) {
			t.Errorf("%s starts\n%q\nwant\n%q", tc.fn, got, tc.want)
		}
	}
	// loop.Run is one of the loops of the ingress deployer.
	var deployer []string
	for _, l := range ingressDeployLoops(nil) {
		deployer = append(deployer, l.Name)
	}
	if want := []string{"ensure", "wipes", "vip_reader"}; !slices.Equal(deployer, want) {
		t.Errorf("the ingress deployer's loops = %q, want %q", deployer, want)
	}
}

// With the observers alone, a server sends its engine nothing but reads, and the lists and the dashboard of the local
// host show what is there (D-13, D-67).
func TestObserversOnlySendReads(t *testing.T) {
	fake := dockertest.NewFake(t, dockertest.FakeConfig{
		Hostname: "node-1", Version: "29.1.0",
		Containers: []dockertest.FakeContainer{
			{ID: "c-web", Names: []string{"/web"}, Image: "app:1", State: "running"},
			{ID: "c-job", Names: []string{"/job"}, Image: "app:1", State: "exited"},
		},
		Images:   []dockertest.FakeImage{{ID: "sha256:" + strings.Repeat("a", 64), RepoTags: []string{"app:1"}}},
		Volumes:  []dockertest.FakeVolume{{Name: "data", Driver: "local"}},
		Networks: []dockertest.FakeNetwork{{ID: "n1", Name: "front", Driver: "bridge", Scope: "local"}},
	})
	cfg := testConfig(t, map[string]string{"TIERPLAN_DATA_DIR": t.TempDir() + "/data", "DOCKER_HOST": "unix://" + fake.SocketPath()})
	build := func() (*Server, *httptest.Server) {
		t.Helper()
		srv, err := Build(context.Background(), cfg, slog.New(slog.DiscardHandler), observersOnly())
		if err != nil {
			t.Fatal(err)
		}
		ts := httptest.NewTLSServer(srv.Handler())
		t.Cleanup(func() {
			ts.Close()
			_ = srv.Close()
		})
		return srv, ts
	}

	// The environment is added by the first server, so that the second one starts its monitor itself.
	first, ts := build()
	cookie, csrf := signInAdmin(t, first, ts)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/api/environments", strings.NewReader(`{"kind":"local"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", csrf)
	req.AddCookie(cookie)
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var added struct {
		ID string `json:"id"`
	}
	err = json.NewDecoder(resp.Body).Decode(&added)
	_ = resp.Body.Close()
	if err != nil || added.ID == "" {
		t.Fatalf("POST /api/environments: %d %v", resp.StatusCode, err)
	}
	ts.Close()
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	srv, ts := build()
	ctx := testsupport.Context(t)
	if _, err := srv.monitor.AwaitStatus(ctx, added.ID, func(st envs.Status) bool { return st.State == envs.StateOnline }); err != nil {
		t.Fatalf("the environment was not monitored: %v", err)
	}
	if err := fake.Await(ctx, func() bool { return slices.Contains(fake.RequestLines(), "GET /events") }); err != nil {
		t.Fatalf("no event stream was opened: %v", err)
	}

	var list struct {
		Items []struct {
			Name string `json:"name"`
		} `json:"items"`
	}
	code, _, body := installGet(t, ts, "/api/env/"+added.ID+"/containers", cookie, "")
	if err := json.Unmarshal(body, &list); code != http.StatusOK || err != nil {
		t.Fatalf("GET containers: %d %v %s", code, err, body)
	}
	var names []string
	for _, c := range list.Items {
		names = append(names, c.Name)
	}
	if want := []string{"job", "web"}; !slices.Equal(names, want) {
		t.Errorf("containers = %q, want %q", names, want)
	}
	var summary struct {
		Counts struct {
			Running  int `json:"containersRunning"`
			Stopped  int `json:"containersStopped"`
			Images   int `json:"images"`
			Volumes  int `json:"volumes"`
			Networks int `json:"networks"`
		} `json:"counts"`
	}
	code, _, body = installGet(t, ts, "/api/env/"+added.ID+"/summary", cookie, "")
	if err := json.Unmarshal(body, &summary); code != http.StatusOK || err != nil {
		t.Fatalf("GET summary: %d %v %s", code, err, body)
	}
	if c := summary.Counts; c.Running != 1 || c.Stopped != 1 || c.Images != 1 || c.Volumes != 1 || c.Networks != 1 {
		t.Errorf("summary counts = %+v, want one of each of running, stopped, image, volume and network", c)
	}

	for _, line := range fake.RequestLines() {
		if method, _, _ := strings.Cut(line, " "); method != http.MethodGet && method != http.MethodHead {
			t.Errorf("an observer sent %q", line)
		}
	}
}
