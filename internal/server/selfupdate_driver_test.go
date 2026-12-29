// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/acme/acmetest"
	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/datadir"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/release"
	"github.com/ianglennon/tierplan/internal/release/releasetest"
	"github.com/ianglennon/tierplan/internal/selfupdate"
	"github.com/ianglennon/tierplan/internal/selfupdate/driver"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/updatehelper"
)

// updatable is a built server that can update itself: a plain container on a fake engine, which holds the image of
// a release the server has found and verified, and an admin who is signed in.
type updatable struct {
	t      *testing.T
	dir    string
	folder *exchange.Folder
	fake   *dockertest.Fake
	srv    *Server
	ts     *httptest.Server
	cookie *http.Cookie
	csrf   string
	// cfg is what the engine was last told to be, and registry the registry of the releases.
	cfg      dockertest.FakeConfig
	registry *releasetest.Registry
	// ctx is the context of the process's stop signal, which stop sends.
	ctx  context.Context
	stop context.CancelFunc
	// ran is what Run returned.
	ran chan error
}

func newUpdatable(t *testing.T, opts ...Option) *updatable {
	t.Helper()
	return newUpdatableLogged(t, slog.New(slog.DiscardHandler), opts...)
}

// newUpdatableLogged is newUpdatable with a server that logs to log.
func newUpdatableLogged(t *testing.T, log *slog.Logger, opts ...Option) *updatable {
	t.Helper()
	return newUpdatableAs(t, log, nil, opts...)
}

// newUpdatableAs is newUpdatableLogged with the server's container and its engine changed before the server is built,
// for an install that is not a plain container.
func newUpdatableAs(t *testing.T, log *slog.Logger, change func(*container.InspectResponse, *dockertest.FakeConfig), opts ...Option) *updatable {
	t.Helper()
	setServerVersion(t, "v0.3.0")
	u := &updatable{t: t, dir: dataDir(t), ran: make(chan error, 1)}
	u.folder = exchange.Open(u.dir)
	digest := releasetest.Refs()[release.ServerRepository]["0.4.0"]
	cfg := dockertest.FakeConfig{
		Hostname: "node-1", Version: "29.1.0",
		Containers: []dockertest.FakeContainer{{
			ID: oldServerID, Names: []string{"/tierplan"}, Image: "registry.example/tierplan:0.3.0", ImageID: oldImage,
			State: "running", Inspect: dockertest.FakeInspect{ImageID: oldImage},
		}},
		Images: []dockertest.FakeImage{
			{ID: oldImage, RepoTags: []string{"registry.example/tierplan:0.3.0"}},
			{ID: newImage, RepoDigests: []string{release.ServerRepository + "@" + digest}},
		},
		Volumes: []dockertest.FakeVolume{{Name: "tierplan-data", Driver: "local"}},
		// The helper that is started takes the update at once.
		OnWrite: func(write string) {
			plan, there, err := u.folder.ReadPlan()
			if err != nil || !there || !strings.HasSuffix(write, "/start") || strings.Contains(write, "readiness-probe") {
				return
			}
			if _, err := u.folder.Claim(selfupdatewire.Claim{
				UpdateID: plan.UpdateID, By: selfupdatewire.PartyHelper, At: updateStartedAt,
			}); err != nil {
				t.Error(err)
			}
		},
	}
	u.fake = dockertest.NewFake(t, cfg)
	doc := ownDocument(oldServerID, "tierplan", oldImage, u.dir, u.fake.SocketPath())
	doc.HostConfig.RestartPolicy.Name = "unless-stopped"
	if change != nil {
		change(doc, &cfg)
	}
	cfg.Containers[0].Inspect.Document = doc
	u.fake.Reconfigure(cfg)
	u.cfg, u.registry = cfg, releasetest.NewRegistry()

	rounds := make(chan release.Outcome, 8)
	all := append([]Option{
		WithSelfContainerID(oldServerID), WithoutReleaseScheduler(),
		WithReleaseCheck(ReleaseCheckOptions{
			Transport: u.registry, EmbeddedRoot: releasetest.TrustedRoot(),
			Ended: func(o release.Outcome) { rounds <- o },
		}),
	}, noSchedules()...)
	u.ctx, u.stop = context.WithCancel(t.Context())
	t.Cleanup(u.stop)
	srv, err := Build(u.ctx, testConfig(t, engineEnv(u.dir, u.fake)), log, append(all, opts...)...)
	check(t, err)
	t.Cleanup(func() { _ = srv.Close() })
	u.srv = srv
	u.ts = serve(t, srv)
	u.cookie, u.csrf = signInAdmin(t, srv, u.ts)

	if code, body := u.post(u.ts, "/api/settings/releases/check", ""); code != http.StatusAccepted {
		t.Fatalf("the release check: %d %s", code, body)
	}
	if o := testsupport.Await(t, "the release check to end", rounds); o.Err != nil || o.Offer != "v0.4.0" {
		t.Fatalf("round: %+v", o)
	}
	return u
}

// run lets the server serve, as the process does, until it is stopped or asked to restart.
func (u *updatable) run() *updatable {
	go func() { u.ran <- u.srv.Run(u.ctx) }()
	testsupport.Await(u.t, "the server to listen", u.srv.Listening())
	return u
}

func (u *updatable) post(ts *httptest.Server, path, body string) (int, string) {
	u.t.Helper()
	req, err := http.NewRequestWithContext(u.t.Context(), http.MethodPost, ts.URL+path, strings.NewReader(body))
	check(u.t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", u.csrf)
	req.AddCookie(u.cookie)
	resp, err := ts.Client().Do(req)
	check(u.t, err)
	defer func() { _ = resp.Body.Close() }()
	var answer json.RawMessage
	_ = json.NewDecoder(resp.Body).Decode(&answer)
	return resp.StatusCode, string(answer)
}

// start starts the update as a route will.
func (u *updatable) start() (driver.Started, error) {
	u.t.Helper()
	if u.srv.updateDriver == nil {
		u.t.Fatal("the server has nothing that starts an update")
	}
	target, err := u.srv.releases.Target(u.ctx)
	check(u.t, err)
	return u.srv.updateDriver.Start(u.ctx, driver.Request{
		Actor: selfupdatewire.Actor{ID: "u1", Name: "admin"}, Confirmation: driver.Confirmation(target),
	})
}

// closed waits for Run to return the restart an update asked for.
func (u *updatable) closed() RestartRequest {
	u.t.Helper()
	err := testsupport.Await(u.t, "Run to return", u.ran)
	var re *RestartError
	if !errors.As(err, &re) || re.Request.Drive == nil || re.Request.Swap != nil {
		u.t.Fatalf("Run returned %v, want the restart of an update", err)
	}
	u.wantLocked()
	return re.Request
}

func (u *updatable) wantLocked() {
	u.t.Helper()
	if _, err := datadir.Lock(u.dir); !errors.Is(err, datadir.ErrLocked) {
		u.t.Errorf("the data directory lock = %v, want it still held", err)
	}
}

func (u *updatable) snapshots() []string {
	matches, err := filepath.Glob(filepath.Join(u.dir, "backups", "preupdate-*.db"))
	check(u.t, err)
	return matches
}

// The whole of the old server's part, on a built server of every shape that can be updated: the start as a call, the
// closing, the snapshot, the plan and the helper, and then the stop signal that the helper sends. The plan of a task of a
// swarm service names that service, and that of a container does not.
func TestUpdateStartToHelper(t *testing.T) {
	serviceImage := "registry.example/tierplan:0.3.0@" + oldImage
	ofAService := func(labels map[string]string) func(*container.InspectResponse, *dockertest.FakeConfig) {
		return func(doc *container.InspectResponse, cfg *dockertest.FakeConfig) {
			doc.Config.Labels = map[string]string{
				"com.docker.swarm.service.id": "svc1", "com.docker.swarm.service.name": "tierplan", "com.docker.swarm.node.id": "node-a",
				"com.docker.swarm.task.id": "svc1-task-1",
			}
			maps.Copy(doc.Config.Labels, labels)
			// Swarm lists the task the server is, which runs the service's template.
			cfg.TasksFollowWrites = true
			cfg.SwarmState, cfg.SwarmControl, cfg.SwarmNodeID = "active", true, "node-a"
			replicas := uint64(1)
			cfg.ServiceRows = []dockertest.FakeService{{
				ID: "svc1", Name: "tierplan", Replicas: 1, Desired: 1, Constraints: []string{"node.id == node-a"},
				Spec: &swarm.ServiceSpec{
					Annotations: swarm.Annotations{Name: "tierplan"},
					TaskTemplate: swarm.TaskSpec{
						ContainerSpec: &swarm.ContainerSpec{Image: serviceImage},
						Placement:     &swarm.Placement{Constraints: []string{"node.id == node-a"}},
					},
					Mode: swarm.ServiceMode{Replicated: &swarm.ReplicatedService{Replicas: &replicas}},
				},
			}}
			cfg.NodeRows = []dockertest.FakeNode{{ID: "node-a", Hostname: "node-1", Role: "manager"}}
		}
	}
	for _, c := range []struct {
		shape   selfupdate.Shape
		service bool
		change  func(*container.InspectResponse, *dockertest.FakeConfig)
	}{
		{shape: selfupdate.DockerRun},
		{shape: selfupdate.Compose, change: func(doc *container.InspectResponse, _ *dockertest.FakeConfig) {
			doc.Config.Labels = map[string]string{
				"com.docker.compose.project": "tp", "com.docker.compose.service": "tierplan", "com.docker.compose.container-number": "1",
			}
		}},
		{shape: selfupdate.SwarmStack, service: true, change: ofAService(map[string]string{"com.docker.stack.namespace": "tp"})},
		{shape: selfupdate.SwarmService, service: true, change: ofAService(nil)},
	} {
		t.Run(string(c.shape), func(t *testing.T) {
			clock := acmetest.NewClock(updateStartedAt)
			u := newUpdatableAs(t, slog.New(slog.DiscardHandler), c.change, updateClock(clock)).run()
			started, err := u.start()
			if err != nil {
				t.Fatal(err)
			}
			req := u.closed()
			if len(u.snapshots()) != 0 {
				t.Fatal("a snapshot exists while the server could still write")
			}

			execs := stubExec(t, func() error { return nil })
			ended := make(chan error, 1)
			go func() { ended <- Restart(u.ctx, RestartExec, req) }()
			// The helper has the update and the server waits for its end.
			clock.AwaitTimer(t, time.Second)

			u.wantLocked()
			plan, there, err := u.folder.ReadPlan()
			if err != nil || !there || plan.UpdateID != started.UpdateID || plan.Server.ContainerID != oldServerID {
				t.Fatalf("plan = %+v, %t, %v", plan, there, err)
			}
			switch service := plan.Server.Service; {
			case !c.service && service != nil:
				t.Errorf("the plan of a container names the service %+v", service)
			case c.service && (service == nil || service.ID != "svc1" || service.Image != serviceImage):
				t.Errorf("the plan names the service %+v, want svc1 with %s", service, serviceImage)
			}
			if got := u.snapshots(); len(got) != 1 || filepath.Base(got[0]) != plan.Snapshot {
				t.Errorf("snapshots %v, want %s", got, plan.Snapshot)
			}
			creates := u.fake.ContainerCreates()
			if len(creates) != 1 || creates[0].Name != updatehelper.NamePrefix+started.UpdateID || creates[0].Config.Image != oldImage {
				t.Errorf("the creates are %+v, want the helper", creates)
			}

			u.stop()
			if err := testsupport.Await(t, "the process to end", ended); err != nil {
				t.Fatalf("Restart = %v", err)
			}
			if *execs != 0 {
				t.Error("a process that was told to stop started another one")
			}
		})
	}
}

// walkingClock is a clock whose waits are over at once, moving it by their length.
type walkingClock struct{ *acmetest.Clock }

func (c walkingClock) After(d time.Duration) <-chan time.Time {
	ch := c.Quiet().After(d)
	c.Advance(d)
	return ch
}

// An update that comes to nothing after the closing starts the server again, also where a restore would exit: the new
// process tells what happened and accepts changes.
func TestUpdateFailureStartsAgain(t *testing.T) {
	cases := []struct {
		name   string
		reason selfupdatewire.Reason
		// after breaks something once the server has closed.
		after func(*updatable)
		walk  bool
	}{
		{name: "the snapshot fails", reason: selfupdatewire.ReasonSnapshotFailed, after: func(u *updatable) {
			check(u.t, os.RemoveAll(filepath.Join(u.dir, "backups")))
			check(u.t, os.WriteFile(filepath.Join(u.dir, "backups"), nil, 0o600))
		}},
		{name: "no helper takes the update", reason: selfupdatewire.ReasonHelperUnclaimed, walk: true, after: func(u *updatable) {
			// The helper is made and started, and nobody takes the claim: the fake's hook is gone.
			u.fake.Reconfigure(dockertest.FakeConfig{Hostname: "node-1", Version: "29.1.0"})
		}},
	}
	for _, c := range cases {
		for _, mode := range []string{RestartExec, RestartExit} {
			t.Run(c.name+" in mode "+mode, func(t *testing.T) {
				var opts []Option
				if c.walk {
					opts = append(opts, func(o *buildOptions) {
						o.updateClock = walkingClock{acmetest.NewClock(updateStartedAt)}
					})
				}
				u := newUpdatable(t, opts...).run()
				if _, err := u.start(); err != nil {
					t.Fatal(err)
				}
				req := u.closed()
				c.after(u)
				execs := stubExec(t, func() error { u.wantLocked(); return nil })
				if err := Restart(u.ctx, mode, req); err != nil {
					t.Fatalf("Restart = %v", err)
				}
				if *execs != 1 {
					t.Fatalf("exec called %d times, want 1", *execs)
				}
				// The exec closes the lock's descriptor; the test does it by hand. Then what the new process does.
				check(t, u.srv.unlock())
				if c.walk {
					u.fake.Reconfigure(dockertest.FakeConfig{Hostname: "node-1", Version: "29.1.0"})
				}
				srv := buildOn(t, u.dir, u.fake, append(noSchedules(), WithSelfContainerID(oldServerID), observersOnly())...)
				if got, want := updateRows(t, srv), []string{audit.ActionUpdateStarted, audit.ActionUpdateFailed}; !slices.Equal(got, want) {
					t.Errorf("the audit log holds %q, want %q", got, want)
				}
				res, there := readResult(t, u.folder)
				if !there || res.Reason != c.reason || !res.NothingChanged || res.DeliveredAt.IsZero() {
					t.Errorf("result = %+v, %t, want %s, told", res, there, c.reason)
				}
				var state string
				check(t, srv.Store().Read.QueryRow(`SELECT state FROM jobs WHERE id = ?`, res.JobID).Scan(&state))
				if state != jobs.JobFailed {
					t.Errorf("the job is %s, want failed", state)
				}
				if srv.hold.Held() {
					t.Error("the new server holds changes")
				}
				if code, body := u.post(serve(t, srv), "/api/environments", `{"kind":"local"}`); code >= http.StatusMultipleChoices {
					t.Errorf("a change after the start: %d %s", code, body)
				}
			})
		}
	}
}

// A restore and an update each need the server to close. The first one wins: the other is refused.
func TestRestartFirstWins(t *testing.T) {
	t.Run("the restore asked first", func(t *testing.T) {
		u := newUpdatable(t)
		if !u.srv.RequestRestart(RestartRequest{}) {
			t.Fatal("the restore was refused")
		}
		_, err := u.start()
		var refused *driver.Refusal
		if !errors.As(err, &refused) || refused.Code != driver.CodeNotReady {
			t.Fatalf("Start = %v, want the refusal not_ready", err)
		}
		idle := refused.Checks[2]
		if want := []selfupdate.Busy{{Kind: selfupdate.BusyRestore, Count: 1}}; !slices.Equal(idle.Busy, want) {
			t.Errorf("the idle check says %+v, want the restore", idle)
		}
		if got := updateRows(t, u.srv); len(got) != 0 {
			t.Errorf("the audit log holds %q, want nothing of an update", got)
		}
		if u.srv.hold.Held() {
			t.Error("changes are held after the refusal")
		}
	})
	t.Run("the update asked first", func(t *testing.T) {
		u := newUpdatable(t).run()
		if _, err := u.start(); err != nil {
			t.Fatal(err)
		}
		if u.srv.RequestRestart(RestartRequest{}) {
			t.Error("a restore was accepted while an update restarts the server")
		}
		u.closed()
	})
}
