// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/acme/acmetest"
	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/selfupdate/launch"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/updatehelper"
)

var (
	oldServerID = strings.Repeat("ab", 32)
	newServerID = strings.Repeat("ce", 32)
)

const helperName = updatehelper.NamePrefix + probationID

// heldScene is a data directory in the middle of the update of startPlan, with the engine of the server's host and an
// admin who signed in before the update began.
type heldScene struct {
	dir    string
	folder *exchange.Folder
	fake   *dockertest.Fake
	cfg    dockertest.FakeConfig
	plan   selfupdatewire.Plan
	selfID string
	cookie *http.Cookie
	csrf   string
	envID  string
	// writesBefore is how many writes the engine had had before the server of the update was built.
	writesBefore int
	// usual is what the server answered the admin's GET routes before the update.
	usual map[string]int
	clock *acmetest.Clock
	// workers is the clock of the certificate refresh, a loop that only a server with its workers runs.
	workers *armedClock
	log     *lockedBuffer
	// arrange, when change set it, runs once the server before the update has been and before the update begins.
	arrange func()
	// unattended, when change set it, leaves the admin's sign-in out: for a test that asks nothing of the HTTP API,
	// which need not pay for the password's hash and check.
	unattended bool
}

// armedClock says when something waits on it, and never fires.
type armedClock struct{ armed chan struct{} }

func (armedClock) Now() time.Time { return time.Now() }

func (c armedClock) After(time.Duration) <-chan time.Time {
	select {
	case c.armed <- struct{}{}:
	default:
	}
	return nil
}

// newScene makes the data directory of a server of version, which is the plan's old one (v0.5.0) or its new one
// (v0.5.1): the database with an admin, the local environment and the start of the update, then the plan with the
// helper's claim. change may set the engine up further.
func newScene(t *testing.T, version string, change func(*heldScene)) *heldScene {
	t.Helper()
	setServerVersion(t, version)
	s := &heldScene{
		dir: dataDir(t), plan: startPlan(), selfID: oldServerID,
		clock: acmetest.NewClock(updateStartedAt), workers: &armedClock{armed: make(chan struct{}, 1)}, log: &lockedBuffer{},
	}
	s.folder = exchange.Open(s.dir)
	s.cfg = dockertest.FakeConfig{
		Hostname: "node-1", Version: "29.1.0",
		Containers: []dockertest.FakeContainer{
			{ID: oldServerID, Names: []string{"/tierplan"}, Image: "registry.example/tierplan:0.5.0", ImageID: oldImage, State: "running",
				Inspect: dockertest.FakeInspect{ImageID: oldImage}},
			{ID: "c-web", Names: []string{"/web"}, Image: "app:1", State: "running"},
			{ID: "c-job", Names: []string{"/job"}, Image: "app:1", State: "exited"},
		},
		Images: []dockertest.FakeImage{
			{ID: oldImage, RepoTags: []string{"registry.example/tierplan:0.5.0"}},
			{ID: newImage, RepoTags: []string{"registry.example/tierplan:0.5.1"}},
		},
		Volumes:  []dockertest.FakeVolume{{Name: "data", Driver: "local"}},
		Networks: []dockertest.FakeNetwork{{ID: "n1", Name: "front", Driver: "bridge", Scope: "local"}},
	}
	if version == s.plan.To.Version {
		s.selfID = newServerID
		s.cfg.Containers[0].Names = []string{"/tierplan-" + probationID}
		s.cfg.Containers[0].State = "exited"
		s.cfg.Containers = append(s.cfg.Containers, dockertest.FakeContainer{
			ID: newServerID, Names: []string{"/tierplan"}, Image: "registry.example/tierplan:0.5.1", ImageID: newImage, State: "running",
			Inspect: dockertest.FakeInspect{ImageID: newImage},
		})
	}
	s.fake = dockertest.NewFake(t, s.cfg)
	for i := range s.cfg.Containers {
		switch c := &s.cfg.Containers[i]; c.ID {
		case oldServerID:
			c.Inspect.Document = ownDocument(c.ID, strings.TrimPrefix(c.Names[0], "/"), oldImage, s.dir, s.fake.SocketPath())
		case newServerID:
			c.Inspect.Document = ownDocument(c.ID, "tierplan", newImage, s.dir, s.fake.SocketPath())
		}
	}
	s.plan.Server = selfupdatewire.Server{
		ContainerID: oldServerID, Name: "tierplan", DataDir: s.dir, SocketPath: s.fake.SocketPath(),
		RestartPolicy: selfupdatewire.RestartPolicy{Name: "unless-stopped"},
	}
	s.plan.Snapshot = "preupdate-v0.5.0-20270102T100000Z.db"
	if change != nil {
		change(s)
	}
	s.fake.Reconfigure(s.cfg)
	s.before(t)
	if s.arrange != nil {
		s.arrange()
	}
	beginUpdate(t, s.dir, s.plan.UpdateID, s.plan.JobID, s.plan.Server.Service != nil)
	check(t, s.folder.WritePlan(s.plan))
	writeClaim(t, s.folder, selfupdatewire.PartyHelper)
	s.writesBefore = len(s.fake.Writes())
	return s
}

// writes are the writes the engine has had since the scene was made. The server before the update asks the engine whether
// its socket takes changes, with requests that can change nothing.
func (s *heldScene) writes() []string { return s.fake.Writes()[s.writesBefore:] }

// before is the server as it was before the update: the admin signs in and adds the local environment.
func (s *heldScene) before(t *testing.T) {
	t.Helper()
	srv := buildOn(t, s.dir, s.fake, observersOnly(), WithSelfContainerID(s.selfID))
	if s.unattended {
		env, err := srv.envs.AddLocal(t.Context(), audit.SystemCLI, "", false, "", "")
		check(t, err)
		s.envID = env.ID
		check(t, srv.Close())
		return
	}
	ts := httptest.NewTLSServer(srv.Handler())
	defer ts.Close()
	s.cookie, s.csrf = signInAdmin(t, srv, ts)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/api/environments", strings.NewReader(`{"kind":"local"}`))
	check(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", s.csrf)
	req.AddCookie(s.cookie)
	resp, err := ts.Client().Do(req)
	check(t, err)
	var added struct {
		ID string `json:"id"`
	}
	err = json.NewDecoder(resp.Body).Decode(&added)
	_ = resp.Body.Close()
	if err != nil || added.ID == "" {
		t.Fatalf("POST /api/environments: %d %v", resp.StatusCode, err)
	}
	s.envID = added.ID
	s.usual = s.statuses(t, srv, ts, "")
	ts.Close()
	check(t, srv.Close())
}

// start builds the server of the scene, which finds the update in its folder.
func (s *heldScene) start(t *testing.T, opts ...Option) *Server {
	t.Helper()
	all := append([]Option{WithSelfContainerID(s.selfID), updateClock(s.clock), WithTLSRefreshClock(s.workers)}, opts...)
	srv, err := Build(context.Background(), testConfig(t, engineEnv(s.dir, s.fake)),
		slog.New(slog.NewJSONHandler(s.log, nil)), all...)
	check(t, err)
	t.Cleanup(func() { _ = srv.Close() })
	return srv
}

func serve(t *testing.T, srv *Server) *httptest.Server {
	t.Helper()
	ts := httptest.NewTLSServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts
}

// ask sends one request with the admin's session and returns the status and the headers. The body of a stream does not
// end, so it is read only when into is given.
func (s *heldScene) ask(t *testing.T, ts *httptest.Server, method, path string, into any) (int, http.Header) {
	t.Helper()
	ctx, cancel := context.WithCancel(testsupport.Context(t))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, ts.URL+path, nil)
	check(t, err)
	req.AddCookie(s.cookie)
	req.Header.Set("X-CSRF-Token", s.csrf)
	resp, err := ts.Client().Do(req)
	check(t, err)
	defer func() { _ = resp.Body.Close() }()
	if into != nil {
		raw, err := io.ReadAll(resp.Body)
		check(t, err)
		if err := json.Unmarshal(raw, into); err != nil {
			t.Fatalf("%s %s: %d %v %s", method, path, resp.StatusCode, err, raw)
		}
	}
	return resp.StatusCode, resp.Header
}

var routeParam = regexp.MustCompile(`\{[^}]*\}|\*`)

// changingReads restates the GET routes that change something, which the gate holds by name (internal/httpx/hold.go).
var changingReads = []string{
	httpx.AgentConnectPath, httpx.IngressConnectPath, "/api/env/{envId}/shell-sessions/{sessionId}/ws",
	"/api/env/{envId}/git/repos/{repoId}/refs", "/api/env/{envId}/git/repos/{repoId}/tree",
	"/api/settings/update-readiness", "/api/settings/self-update/rollout/plan",
}

// letThrough asks every registered route that can change something, and every named read, and returns those that did
// not answer 503 updating.
func (s *heldScene) letThrough(t *testing.T, srv *Server, ts *httptest.Server, reads []string) (through []string, asked int) {
	t.Helper()
	for _, route := range srv.router.Routes() {
		switch route.Method {
		case http.MethodHead, http.MethodOptions:
			continue
		case http.MethodGet:
			if !slices.Contains(reads, route.Path) {
				continue
			}
		}
		asked++
		var problem struct {
			Type string `json:"type"`
		}
		ctx, cancel := context.WithCancel(testsupport.Context(t))
		req, err := http.NewRequestWithContext(ctx, route.Method, ts.URL+routeParam.ReplaceAllString(route.Path, "x"), nil)
		check(t, err)
		req.AddCookie(s.cookie)
		req.Header.Set("X-CSRF-Token", s.csrf)
		resp, err := ts.Client().Do(req)
		check(t, err)
		if resp.StatusCode == http.StatusServiceUnavailable {
			check(t, json.NewDecoder(resp.Body).Decode(&problem))
		}
		_ = resp.Body.Close()
		cancel()
		if resp.StatusCode != http.StatusServiceUnavailable || problem.Type != httpx.ProblemUpdating ||
			resp.Header.Get(httpx.UpdatingHeader) != "1" {
			through = append(through, route.Method+" "+route.Path+" "+strconv.Itoa(resp.StatusCode))
		}
	}
	return through, asked
}

// undecided are the GET routes that nobody has said of whether they change something: they are in neither list.
func undecided(srv *Server) []string {
	var out []string
	for _, route := range srv.router.Routes() {
		if route.Method == http.MethodGet && !slices.Contains(changingReads, route.Path) && !slices.Contains(plainReads, route.Path) {
			out = append(out, route.Path)
		}
	}
	return out
}

// Every route that can change something is refused by a held server, one that is added later included (D-10, D-14). The
// gate goes by the method, so of a new GET route somebody has to say what it does (B-IN-05).
func TestHoldCoversEveryRoute(t *testing.T) {
	s := newScene(t, "v0.5.1", nil)
	srv := s.start(t)
	ts := serve(t, srv)

	var gets []string
	for _, route := range srv.router.Routes() {
		if route.Method == http.MethodGet {
			gets = append(gets, route.Path)
		}
	}
	for _, read := range slices.Concat(changingReads, plainReads) {
		if !slices.Contains(gets, read) {
			t.Errorf("%s is no registered GET route", read)
		}
	}
	if got := undecided(srv); len(got) != 0 {
		t.Errorf("these GET routes are neither in changingReads nor in plainReads; look at what each does and decide:\n%s", strings.Join(got, "\n"))
	}

	through, asked := s.letThrough(t, srv, ts, changingReads)
	if len(through) != 0 {
		t.Errorf("a held server let through:\n%s", strings.Join(through, "\n"))
	}
	if asked < 100 {
		t.Errorf("only %d routes were asked: the walk does not see the router", asked)
	}

	// A route that changes something and that the gate does not know is seen.
	const unnamed = "/x-test-changes"
	srv.router.Exempt(http.MethodGet, unnamed, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusAccepted) })
	if got := undecided(srv); !slices.Equal(got, []string{unnamed}) {
		t.Errorf("undecided = %q, want the new route", got)
	}
	through, _ = s.letThrough(t, srv, ts, append([]string{unnamed}, changingReads...))
	if want := []string{"GET " + unnamed + " 202"}; !slices.Equal(through, want) {
		t.Errorf("with a route the gate does not know, the walk found %q, want %q", through, want)
	}
}

// statuses are what every GET route without a parameter answers the admin.
func (s *heldScene) statuses(t *testing.T, srv *Server, ts *httptest.Server, header string) map[string]int {
	t.Helper()
	out := map[string]int{}
	for _, route := range srv.router.Routes() {
		if route.Method != http.MethodGet || routeParam.MatchString(route.Path) || slices.Contains(changingReads, route.Path) {
			continue
		}
		code, h := s.ask(t, ts, http.MethodGet, route.Path, nil)
		out[route.Path] = code
		if got := h.Get(httpx.UpdatingHeader); got != header {
			t.Errorf("GET %s: %s = %q, want %q", route.Path, httpx.UpdatingHeader, got, header)
		}
	}
	return out
}

// A held server answers reads as any server does, and a session that began before the update goes on (D-12, D-13).
func TestHeldServerServesReads(t *testing.T) {
	s := newScene(t, "v0.5.1", nil)

	srv := s.start(t)
	ts := serve(t, srv)
	if !srv.hold.Held() {
		t.Fatal("the server holds nothing")
	}
	got := s.statuses(t, srv, ts, "1")
	if len(got) < 15 || got["/api/me"] != http.StatusOK || got["/readyz"] != http.StatusOK {
		t.Fatalf("the routes asked: %v", got)
	}
	for path, code := range s.usual {
		if got[path] != code {
			t.Errorf("GET %s: %d while held, %d as usual", path, got[path], code)
		}
	}

	ctx := testsupport.Context(t)
	if _, err := srv.monitor.AwaitStatus(ctx, s.envID, func(st envs.Status) bool { return st.State == envs.StateOnline }); err != nil {
		t.Fatalf("the environment was not monitored: %v", err)
	}
	var list struct {
		Items []struct {
			Name string `json:"name"`
		} `json:"items"`
	}
	s.ask(t, ts, http.MethodGet, "/api/env/"+s.envID+"/containers", &list)
	var names []string
	for _, c := range list.Items {
		names = append(names, c.Name)
	}
	if !slices.Contains(names, "web") || !slices.Contains(names, "job") {
		t.Errorf("containers = %q, want the engine's", names)
	}
	var summary struct {
		Counts struct {
			Volumes  int `json:"volumes"`
			Networks int `json:"networks"`
		} `json:"counts"`
	}
	s.ask(t, ts, http.MethodGet, "/api/env/"+s.envID+"/summary", &summary)
	if summary.Counts.Volumes != 1 || summary.Counts.Networks != 1 {
		t.Errorf("summary counts = %+v, want the engine's", summary.Counts)
	}
	var trail struct {
		Items []struct {
			Action string `json:"action"`
		} `json:"items"`
	}
	s.ask(t, ts, http.MethodGet, "/api/audit", &trail)
	var actions []string
	for _, e := range trail.Items {
		actions = append(actions, e.Action)
	}
	if !slices.Contains(actions, "update.started") {
		t.Errorf("the audit log shows %q, want the start of the update", actions)
	}
}

// A held server sends its engine reads, and what brings the helper back, to the helper's container only (D-12).
func TestHeldServerOnlyReadsTheEngine(t *testing.T) {
	s := newScene(t, "v0.5.0", nil)
	before := len(s.fake.RequestLines())
	srv := s.start(t)
	ts := serve(t, srv)

	ctx := testsupport.Context(t)
	if _, err := srv.monitor.AwaitStatus(ctx, s.envID, func(st envs.Status) bool { return st.State == envs.StateOnline }); err != nil {
		t.Fatalf("the environment was not monitored: %v", err)
	}
	s.ask(t, ts, http.MethodGet, "/api/env/"+s.envID+"/containers", nil)
	s.ask(t, ts, http.MethodPost, "/api/env/"+s.envID+"/containers/c-web/stop", nil)
	// The helper is made at the first look, and restarted once it has run a minute without a sign.
	for range 9 {
		s.clock.AwaitTimer(t, updatePass)
		s.clock.Advance(launch.SuperviseEvery)
	}
	s.clock.AwaitTimer(t, updatePass)

	creates := s.fake.ContainerCreates()
	if len(creates) != 1 || creates[0].Name != helperName {
		t.Fatalf("containers created: %+v, want the helper alone", creates)
	}
	own := []string{
		"POST /containers/create?name=" + helperName,
		"POST /containers/" + creates[0].ID + "/start", "POST /containers/" + creates[0].ID + "/restart",
	}
	writes := s.writes()
	for _, write := range writes {
		if !slices.Contains(own, write) {
			t.Errorf("a held server sent %q", write)
		}
	}
	if !slices.Equal(writes, own) {
		t.Errorf("the writes are %q, want the helper made, started and restarted", writes)
	}
	for _, line := range s.fake.RequestLines()[before:] {
		method, path, _ := strings.Cut(line, " ")
		if method != http.MethodGet && method != http.MethodHead && !strings.HasPrefix(path, "/containers/create") &&
			!strings.HasPrefix(path, "/containers/"+creates[0].ID+"/") {
			t.Errorf("a held server sent %q", line)
		}
	}
}

// dataFiles is every file of dir with the sum of what it holds.
func dataFiles(t *testing.T, dir string) map[string][32]byte {
	t.Helper()
	out := map[string][32]byte{}
	root := os.DirFS(dir)
	check(t, fs.WalkDir(root, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		raw, err := fs.ReadFile(root, path)
		out[path] = sha256.Sum256(raw)
		return err
	}))
	return out
}

// On probation the data directory changes only in the database, the database's snapshot and the update's own files, so
// that the old version finds everything else as it left it (D-12, D-64).
func TestHeldServerWritesNothingElse(t *testing.T) {
	s := newScene(t, "v0.5.1", nil)
	before := dataFiles(t, s.dir)
	srv := s.start(t)

	ctx, cancel := context.WithCancel(testsupport.Context(t))
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	testsupport.Await(t, "ready.json", srv.probation.reported)
	for range 9 {
		s.clock.AwaitTimer(t, updatePass)
		s.clock.Advance(launch.SuperviseEvery)
	}
	s.clock.AwaitTimer(t, updatePass)
	cancel()
	check(t, <-done)

	after := dataFiles(t, s.dir)
	may := func(path string) bool {
		return strings.HasPrefix(path, "tierplan.db") || strings.HasPrefix(path, "backups/tierplan") ||
			strings.HasPrefix(path, selfupdatewire.Dir+"/")
	}
	for path, sum := range after {
		if old, there := before[path]; (!there || old != sum) && !may(path) {
			t.Errorf("a held server wrote %s", path)
		}
	}
	for path := range before {
		if _, there := after[path]; !there && !may(path) {
			t.Errorf("a held server removed %s", path)
		}
	}
	if _, there := after[selfupdatewire.Dir+"/"+selfupdatewire.ReadyFile]; !there {
		t.Error("there is no ready.json, so the server did not serve")
	}
}
