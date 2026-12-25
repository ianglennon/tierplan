// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"

	"github.com/ianglennon/tierplan/internal/acme"
	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/backup"
	"github.com/ianglennon/tierplan/internal/buildinfo"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/ingresscert"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/internal/tunnel/tunneltest"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/wire"
)

const (
	installPath   = "/api/settings/install"
	readinessPath = "/api/settings/update-readiness"
	installImage  = "ghcr.io/ianglennon/tierplan:0.3.0"
	// installCanary is the value of an environment variable of the server's container. It must not leave the server.
	installCanary = "canary-51-key"
)

// installSelfID is the ID of the container the server of these tests runs in.
var installSelfID = strings.Repeat("ab", 32)

// installServer is a built server whose Docker socket is a fake engine that knows one plain container: the server's own,
// as docker run starts it. An admin is signed in.
func installServer(t *testing.T, log *slog.Logger, opts ...Option) (*Server, *httptest.Server, *http.Cookie) {
	t.Helper()
	fake := dockertest.NewFake(t, dockertest.FakeConfig{
		Hostname: "node-1", Version: "29.1.0",
		Containers: []dockertest.FakeContainer{{
			ID: installSelfID, Names: []string{"/tierplan"}, Image: installImage, State: "running",
			Inspect: dockertest.FakeInspect{Env: []string{"TIERPLAN_ENCRYPTION_KEY=" + installCanary}},
		}},
	})
	cfg := testConfig(t, map[string]string{"TIERPLAN_DATA_DIR": t.TempDir() + "/data", "DOCKER_HOST": "unix://" + fake.SocketPath()})
	srv, err := Build(context.Background(), cfg, log, append([]Option{WithSelfContainerID(installSelfID)}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewTLSServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		_ = srv.Close()
	})
	cookie, _ := signInAdmin(t, srv, ts)
	return srv, ts, cookie
}

// installGet asks GET path with the session cookie, when there is one, or the bearer token, when there is one.
func installGet(t *testing.T, ts *httptest.Server, path string, cookie *http.Cookie, token string) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, b
}

// The one path of the install shape, end to end: a server in a plain container reads its own container through its own
// socket and says how it was started, and no value of a variable of that container is in the answer or the log.
func TestInstallEndToEnd(t *testing.T) {
	logs := &lockedBuffer{}
	_, ts, cookie := installServer(t, slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))

	code, header, body := installGet(t, ts, installPath, cookie, "")
	if code != http.StatusOK {
		t.Fatalf("GET %s: %d %s, want 200", installPath, code, body)
	}
	var got struct {
		Shape     string `json:"shape"`
		Container string `json:"container"`
		Image     string `json:"image"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("GET %s: %v in %s", installPath, err, body)
	}
	if got.Shape != "docker_run" || got.Container != "tierplan" || got.Image != installImage {
		t.Errorf("GET %s = shape %q, container %q, image %q, want docker_run, tierplan, %s",
			installPath, got.Shape, got.Container, got.Image, installImage)
	}
	if cc := header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	if strings.Contains(string(body), installCanary) {
		t.Errorf("the answer holds the value of a variable of the container: %s", body)
	}
	if strings.Contains(logs.String(), installCanary) {
		t.Error("the log holds the value of a variable of the container")
	}
}

// The same answer says whether the install can be updated in one click, read for a compose project: here it can, and
// still no value of a variable of the container is in the answer or the log.
func TestInstallCapability(t *testing.T) {
	// The fake engine says where the data volume is mounted, so the test names the data directory itself.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(dir, "data")
	fake := dockertest.NewFake(t, dockertest.FakeConfig{
		Hostname: "node-1", Version: "29.1.0",
		Volumes: []dockertest.FakeVolume{{Name: "ops_tierplan-data"}},
		Containers: []dockertest.FakeContainer{{
			ID: installSelfID, Names: []string{"/ops-tierplan-1"}, Image: installImage, State: "running",
			Inspect: dockertest.FakeInspect{Document: &container.InspectResponse{
				ID: installSelfID, Name: "/ops-tierplan-1",
				Config: &container.Config{
					Image:  installImage,
					Env:    []string{"TIERPLAN_ENCRYPTION_KEY=" + installCanary},
					Labels: map[string]string{
						"com.docker.compose.project": "ops", "com.docker.compose.service": "tierplan",
						"com.docker.compose.container-number": "1",
					},
				},
				HostConfig: &container.HostConfig{},
				Mounts:     []container.MountPoint{{Type: mount.TypeVolume, Name: "ops_tierplan-data", Destination: dataDir, RW: true}},
			}},
		}},
	})
	logs := &lockedBuffer{}
	cfg := testConfig(t, map[string]string{"TIERPLAN_DATA_DIR": dataDir, "DOCKER_HOST": "unix://" + fake.SocketPath()})
	srv, err := Build(context.Background(), cfg, slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		WithSelfContainerID(installSelfID))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewTLSServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		_ = srv.Close()
	})
	cookie, _ := signInAdmin(t, srv, ts)

	code, _, body := installGet(t, ts, installPath, cookie, "")
	var got struct {
		Shape      string `json:"shape"`
		Capability struct {
			Verdict string     `json:"verdict"`
			Reasons []struct{} `json:"reasons"`
			Partial bool       `json:"partial"`
		} `json:"capability"`
	}
	if err := json.Unmarshal(body, &got); code != http.StatusOK || err != nil {
		t.Fatalf("GET %s: %d %v %s", installPath, code, err, body)
	}
	if got.Shape != "compose" || got.Capability.Verdict != "yes" || got.Capability.Reasons == nil ||
		len(got.Capability.Reasons) != 0 || got.Capability.Partial {
		t.Errorf("GET %s = %s, want a compose install that can be updated, with an empty list of reasons", installPath, body)
	}
	if strings.Contains(string(body), installCanary) || strings.Contains(logs.String(), installCanary) {
		t.Error("the value of a variable of the container is in the answer or the log")
	}
}

// Only a signed-in person who may read settings is told how the server was installed: no other user, nobody without a
// session, and no API token, not even one of an instance admin (D-28).
func TestInstallRoutePermissions(t *testing.T) {
	onlyASessionThatReadsSettings(t, installPath)
}

// Whether an update could start is told to the same people, and to no others (D-28).
func TestReadinessRoutePermissions(t *testing.T) {
	onlyASessionThatReadsSettings(t, readinessPath)
}

// onlyASessionThatReadsSettings asks GET path as everybody who may and may not have it.
func onlyASessionThatReadsSettings(t *testing.T, path string) {
	t.Helper()
	srv, ts, admin := installServer(t, slog.New(slog.DiscardHandler))
	ctx := context.Background()
	q := srv.Store().Q
	now := time.Now().UnixNano()

	if code, _, body := installGet(t, ts, path, admin, ""); code != http.StatusOK {
		t.Fatalf("an admin's session: %d %s, want 200", code, body)
	}
	if code, _, body := installGet(t, ts, path, nil, ""); code != http.StatusUnauthorized {
		t.Errorf("no session: %d %s, want 401", code, body)
	}

	// A user with no grant at all, so without settings.read.
	const password = "correct horse battery"
	hash, err := auth.HashPassword(password)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.InsertUser(ctx, sqlc.InsertUserParams{
		ID: "u2", Username: "nobody", PasswordHash: hash, CreatedAt: now, UpdatedAt: now, PasswordChangedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	resp, err := ts.Client().Post(ts.URL+"/api/auth/login", "application/json",
		strings.NewReader(`{"username":"nobody","password":"`+password+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(resp.Cookies()) != 1 {
		t.Fatalf("login: %d", resp.StatusCode)
	}
	if code, _, body := installGet(t, ts, path, resp.Cookies()[0], ""); code != http.StatusForbidden {
		t.Errorf("a user without settings.read: %d %s, want 403", code, body)
	}

	// Tokens of the instance admin signInAdmin made. Each one works on a route that takes tokens, so the refusal is
	// the route's and not a token that works nowhere.
	for _, mode := range []string{"read", "write"} {
		raw, err := auth.NewToken(auth.PrefixPersonal, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		if err := q.InsertAPIToken(ctx, sqlc.InsertAPITokenParams{
			ID: uuid.Must(uuid.NewV7()).String(), OwnerID: "u1", Name: mode, Hash: auth.HashToken(raw),
			Hint: auth.TokenHint(raw), Mode: mode, EnvScope: "all", CreatedAt: now, CreatedBy: "u1",
		}); err != nil {
			t.Fatal(err)
		}
		if code, _, body := installGet(t, ts, "/api/environments", nil, raw); code != http.StatusOK {
			t.Fatalf("a %s token on GET /api/environments: %d %s, want 200", mode, code, body)
		}
		code, _, body := installGet(t, ts, path, nil, raw)
		if code != http.StatusForbidden || !strings.Contains(string(body), "token_not_permitted") {
			t.Errorf("a %s token: %d %s, want 403 token_not_permitted", mode, code, body)
		}
	}
}

// readinessAnswer is what these tests read of GET /api/settings/update-readiness.
type readinessAnswer struct {
	Capability string `json:"capability"`
	Target     *struct {
		Version string `json:"version"`
	} `json:"target"`
	NoTarget string           `json:"noTarget"`
	Checks   []readinessCheck `json:"checks"`
}

type readinessCheck struct {
	ID     string `json:"id"`
	State  string `json:"state"`
	Reason string `json:"reason"`
	Busy   []struct {
		Kind  string `json:"kind"`
		Count int    `json:"count"`
	} `json:"busy"`
}

// check is the check of id, which every answer has.
func (a readinessAnswer) check(t *testing.T, id string) readinessCheck {
	t.Helper()
	for _, c := range a.Checks {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("there is no check %q in %+v", id, a.Checks)
	return readinessCheck{}
}

// noSchedules keeps the scheduled janitor runs and update checks from starting a job at the hour a test runs at.
func noSchedules() []Option {
	return []Option{WithoutJanitorScheduler(), WithoutUpdateScheduler()}
}

// readReadiness asks for the readiness with the session and returns it with the body it came in.
func readReadiness(t *testing.T, ts *httptest.Server, cookie *http.Cookie) (readinessAnswer, string) {
	t.Helper()
	code, header, body := installGet(t, ts, readinessPath, cookie, "")
	var got readinessAnswer
	if code != http.StatusOK {
		t.Fatalf("GET %s: %d %s, want 200", readinessPath, code, body)
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("GET %s: %v in %s", readinessPath, err, body)
	}
	if cc := header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	return got, string(body)
}

// wantBusy checks the check on work in progress: passed with nothing when want is empty, else failed with exactly the
// kinds and counts of want. The answer names nothing of the fixtures, which all have "canary" in their names.
func wantBusy(t *testing.T, ts *httptest.Server, cookie *http.Cookie, when string, want map[string]int) {
	t.Helper()
	answer, body := readReadiness(t, ts, cookie)
	c := answer.check(t, "idle")
	got := map[string]int{}
	for _, b := range c.Busy {
		got[b.Kind] += b.Count
	}
	state, reason := "failed", "busy"
	if len(want) == 0 {
		state, reason = "passed", ""
		want = map[string]int{}
	}
	if c.State != state || c.Reason != reason || !reflect.DeepEqual(got, want) || len(c.Busy) != len(want) {
		t.Errorf("%s: idle = %s %q %v, want %s %q %v", when, c.State, c.Reason, c.Busy, state, reason, want)
	}
	if strings.Contains(body, "canary") {
		t.Errorf("%s: the answer names something of the work in progress: %s", when, body)
	}
}

// runningJob starts a job of kind on the server's hub that runs until the returned function is called, which returns
// once the hub has ended it.
func runningJob(t *testing.T, srv *Server, kind string) (finish func()) {
	t.Helper()
	release := make(chan struct{})
	job, err := srv.jobs.Start(jobs.Spec{
		Kind: kind, EnvID: "env-canary", Owner: "user:owner-canary",
		Items: []jobs.ItemSpec{{ID: "one", Label: "stack-canary", Kind: "step"}},
	}, func(ctx context.Context, _ *jobs.Reporter) {
		select {
		case <-release:
		case <-ctx.Done():
		}
	})
	if err != nil {
		t.Fatalf("start a %s job: %v", kind, err)
	}
	return func() {
		t.Helper()
		ctx := testsupport.Context(t)
		_, events, cancel, err := srv.jobs.Subscribe(ctx, job.ID, 0)
		if err != nil {
			t.Fatalf("watch the %s job: %v", kind, err)
		}
		defer cancel()
		close(release)
		for range events { // the channel is closed after the done event
		}
		if j, ok := srv.jobs.Get(job.ID); !ok || !j.Finished() {
			t.Fatalf("the %s job did not end: %+v", kind, j)
		}
	}
}

// pendingAgentUpdate connects an agent of an older release to the server, which sends it an update that it never
// answers. It returns once the update has reached the agent.
func pendingAgentUpdate(t *testing.T, srv *Server, ts *httptest.Server) {
	t.Helper()
	env, err := srv.agents.CreateEnvironment(t.Context(), audit.SystemCLI, "env-name-canary", "203.0.113.9", "test")
	if err != nil {
		t.Fatalf("create an agent environment: %v", err)
	}
	agent := &tunneltest.Server{HTTP: ts, Clock: tunneltest.NewClock(time.Now())}
	conn := agent.Dial(t, tunneltest.Agent{
		Token: env.JoinToken, Version: "0.2.0", LongLived: true,
		Facts: &wire.Facts{
			EngineID: "ENG:canary", Hostname: "node-canary", EngineReachable: true,
			Policy: wire.PolicyFacts{SelfUpdate: true},
		},
	})
	if conn.Welcome == nil {
		t.Fatalf("the agent was refused: %+v (%v)", conn.Refuse, conn.Err)
	}
	control := conn.OpenControl(t)
	sent := make(chan struct{})
	go func() {
		lines := bufio.NewScanner(control)
		for lines.Scan() {
			var msg wire.Update
			if json.Unmarshal(lines.Bytes(), &msg) == nil && msg.T == wire.TypeUpdate {
				close(sent)
				return
			}
		}
	}()
	testsupport.Await(t, "the update to reach the agent", sent)
}

// Every kind of work in progress makes its check fail, asked of where it really is: the job hub, the operation locks,
// the updater of the agents, the restart and the restore marker. It is told as kinds and counts only (D-19, D-20).
func TestReadinessBusy(t *testing.T) {
	prev := buildinfo.Version
	buildinfo.Version = "v0.3.0" // a release server, so that it updates an older agent
	t.Cleanup(func() { buildinfo.Version = prev })

	fake := dockertest.NewFake(t, dockertest.FakeConfig{Hostname: "node-1", Version: "29.1.0"})
	// The listener exists before the server is built, so that the address the agent is to dial is known.
	ts := httptest.NewUnstartedServer(nil)
	cfg := testConfig(t, map[string]string{
		"TIERPLAN_DATA_DIR": t.TempDir() + "/data", "DOCKER_HOST": "unix://" + fake.SocketPath(),
		"TIERPLAN_PUBLIC_URL": "https://" + ts.Listener.Addr().String(),
	})
	srv, err := Build(context.Background(), cfg, slog.New(slog.DiscardHandler), noSchedules()...)
	if err != nil {
		t.Fatal(err)
	}
	ts.Config.Handler = srv.Handler()
	ts.StartTLS()
	t.Cleanup(func() {
		ts.Close()
		_ = srv.Close()
	})
	cookie, _ := signInAdmin(t, srv, ts)
	dataDir := srv.DataDir().Path

	job := func(kinds ...string) func(*testing.T) func() {
		return func(t *testing.T) func() {
			var finish []func()
			for _, kind := range kinds {
				finish = append(finish, runningJob(t, srv, kind))
			}
			return func() {
				for _, f := range finish {
					f()
				}
			}
		}
	}
	marker := func(t *testing.T) func() {
		if err := backup.WriteMarker(dataDir, "", time.Now(), "job-canary"); err != nil {
			t.Fatal(err)
		}
		return func() {
			if err := backup.RemoveMarker(dataDir); err != nil {
				t.Fatal(err)
			}
		}
	}

	wantBusy(t, ts, cookie, "at the start", nil)
	for _, tc := range []struct {
		name  string
		start func(*testing.T) func()
		want  map[string]int
	}{
		{"a running job", job("pull"), map[string]int{"job": 1}},
		{"a certificate order of TierPlan", job(acme.JobKind), map[string]int{"acme_order": 1}},
		{"a certificate order of the ingress", job(ingresscert.JobKind), map[string]int{"acme_order": 1}},
		{"several", job("pull", "stack_deploy", acme.JobKind, ingresscert.JobKind), map[string]int{"job": 2, "acme_order": 2}},
		{"a running restore", job(api.RestoreJobKind), map[string]int{"restore": 1}},
		{"a restore marker", marker, map[string]int{"restore": 1}},
		{"a restore job with its marker", func(t *testing.T) func() {
			finish, remove := job(api.RestoreJobKind)(t), marker(t)
			return func() { finish(); remove() }
		}, map[string]int{"restore": 1}},
		{"a held lock", func(t *testing.T) func() {
			release, _, ok := srv.opLocks.TryAcquire("env-canary", stackops.Holder{
				StackID: "stack-id-canary", StackName: "stack-canary", Kind: "deploy", By: "user-canary", Started: time.Now(),
			})
			if !ok {
				t.Fatal("the lock is held already")
			}
			return release
		}, map[string]int{"operation_lock": 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stop := tc.start(t)
			wantBusy(t, ts, cookie, "while it runs", tc.want)
			stop()
			wantBusy(t, ts, cookie, "after it ended", nil)
		})
	}

	// The last two cannot be undone.
	pendingAgentUpdate(t, srv, ts)
	wantBusy(t, ts, cookie, "with an agent update that is not answered", map[string]int{"agent_update": 1})
	if !srv.RequestRestart(RestartRequest{}) {
		t.Fatal("the restart was not accepted")
	}
	wantBusy(t, ts, cookie, "with a restart requested as well", map[string]int{"agent_update": 1, "restore": 1})
}

// warnings is how many warnings of the log name step in their step.
func warnings(log, step string) int {
	n := 0
	for line := range strings.Lines(log) {
		var entry struct {
			Level string `json:"level"`
			Step  string `json:"step"`
		}
		if json.Unmarshal([]byte(line), &entry) == nil && entry.Level == slog.LevelWarn.String() && strings.Contains(entry.Step, step) {
			n++
		}
	}
	return n
}

// What could not be read is said once in the log, with the step, and no value of a variable of the container is in it.
// A restore marker that cannot be read is a restore that is still pending.
func TestReadinessLogs(t *testing.T) {
	logs := &lockedBuffer{}
	srv, ts, cookie := installServer(t, slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		append(noSchedules(), WithFreeBytes(func(string) (uint64, error) { return 0, errors.New("the volume cannot be asked") }))...)
	if err := os.WriteFile(filepath.Join(srv.DataDir().Path, backup.PendingMarker), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	answer, _ := readReadiness(t, ts, cookie)
	if c := answer.check(t, "space"); c.State != "unknown" || c.Reason != "unreadable" {
		t.Errorf("space = %s %q, want unknown unreadable", c.State, c.Reason)
	}
	if c := answer.check(t, "idle"); c.State != "failed" || len(c.Busy) != 1 || c.Busy[0].Kind != "restore" || c.Busy[0].Count != 1 {
		t.Errorf("idle = %s %v, want failed with one restore", c.State, c.Busy)
	}
	for _, step := range []string{"free space", "work in progress"} {
		if n := warnings(logs.String(), step); n != 1 {
			t.Errorf("%d warnings name the step %q, want 1:\n%s", n, step, logs.String())
		}
	}
	if strings.Contains(logs.String(), installCanary) {
		t.Error("the log holds the value of a variable of the container")
	}
}

// What the release tables say and what the engine says fail on their own: without the one, the other is still answered
// (D-26).
func TestInstallAndReadinessFailApart(t *testing.T) {
	t.Run("the release tables cannot be read", func(t *testing.T) {
		prev := buildinfo.Version
		buildinfo.Version = "v0.3.0" // a release server, which reads the release tables to name a version
		t.Cleanup(func() { buildinfo.Version = prev })
		srv, ts, cookie := installServer(t, slog.New(slog.DiscardHandler), noSchedules()...)
		if _, err := srv.Store().Write.ExecContext(t.Context(), `ALTER TABLE release_check_state RENAME TO release_check_gone`); err != nil {
			t.Fatal(err)
		}

		code, _, body := installGet(t, ts, installPath, cookie, "")
		var install struct {
			Shape     string `json:"shape"`
			NoCommand string `json:"noCommand"`
		}
		if err := json.Unmarshal(body, &install); code != http.StatusOK || err != nil ||
			install.Shape != "docker_run" || install.NoCommand != "release_unreadable" {
			t.Errorf("GET %s: %d %s, want the shape docker_run and release_unreadable", installPath, code, body)
		}
		answer, _ := readReadiness(t, ts, cookie)
		if answer.Target != nil || answer.NoTarget != "" {
			t.Errorf("target %+v, noTarget %q, want neither", answer.Target, answer.NoTarget)
		}
		for _, id := range []string{"socket", "space", "idle"} {
			if c := answer.check(t, id); c.State != "passed" {
				t.Errorf("%s = %s %q, want passed", id, c.State, c.Reason)
			}
		}
		for _, id := range []string{"verified", "pulled"} {
			if c := answer.check(t, id); c.State != "unknown" || c.Reason != "release_unreadable" {
				t.Errorf("%s = %s %q, want unknown release_unreadable", id, c.State, c.Reason)
			}
		}
	})

	t.Run("there is no engine", func(t *testing.T) {
		// A socket path has a short limit, which a folder named after this test is over.
		dir, err := os.MkdirTemp("", "tp")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		cfg := testConfig(t, map[string]string{
			"TIERPLAN_DATA_DIR": t.TempDir() + "/data", "DOCKER_HOST": "unix://" + dir + "/none.sock",
		})
		srv, err := Build(context.Background(), cfg, slog.New(slog.DiscardHandler),
			append(noSchedules(), WithSelfContainerID(installSelfID))...)
		if err != nil {
			t.Fatal(err)
		}
		ts := httptest.NewTLSServer(srv.Handler())
		t.Cleanup(func() {
			ts.Close()
			_ = srv.Close()
		})
		cookie, _ := signInAdmin(t, srv, ts)

		answer, _ := readReadiness(t, ts, cookie)
		if c := answer.check(t, "socket"); c.State != "failed" || c.Reason != "socket_missing" {
			t.Errorf("socket = %s %q, want failed socket_missing", c.State, c.Reason)
		}
		// A development build is offered no release, which the release tables and the version say, not the engine.
		if c := answer.check(t, "verified"); c.Reason != "no_release" || answer.NoTarget != "not_release" {
			t.Errorf("verified = %s %q with noTarget %q, want no_release and not_release", c.State, c.Reason, answer.NoTarget)
		}
		for _, id := range []string{"space", "idle"} {
			if c := answer.check(t, id); c.State != "passed" {
				t.Errorf("%s = %s %q, want passed", id, c.State, c.Reason)
			}
		}
	})
}
