// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"cmp"
	"context"
	"encoding/json"
	"log/slog"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"

	"github.com/ianglennon/tierplan/internal/acme/acmetest"
	"github.com/ianglennon/tierplan/internal/backup"
	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/updatehelper"
)

const (
	updateID = "0199b7c2-2222-7000-8000-000000000002"
	oldRef   = "registry.example/tierplan:0.5.0"
	newRef   = "registry.example/tierplan:0.5.1"
	// fileRef is what a compose file with the floating tag of the running minor names.
	fileRef = "registry.example/tierplan:0.5"
	// composeName is the name compose gives the server's container, and composeDB that of another service's.
	composeName = "proj-tierplan-1"
	composeDB   = "proj-db-1"
	// testPoll is the helper's poll, which the scene's clock lets pass at once.
	testPoll = time.Second
	// testBeat is the helper's beat.
	testBeat = 10 * time.Second
)

var (
	oldID      = strings.Repeat("ab", 32)
	dbID       = strings.Repeat("31", 32)
	helperID   = strings.Repeat("cd", 32)
	oldImageID = "sha256:" + strings.Repeat("1", 64)
	newImageID = "sha256:" + strings.Repeat("2", 64)
	removeOwn  = "DELETE /containers/" + helperID + "?force=1"
	sceneStart = time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)
)

// stepClock is a clock a test moves by hand, but for the helper's polls: such a wait is over at once and the clock moves
// by it, so that a run goes through without the test's help. The limits and the beat stay the test's.
type stepClock struct {
	*acmetest.Clock
	onPoll func()
	// beats is told each time the helper arms the wait for its next beat, which is after it wrote one.
	beats chan struct{}
	// poll, when set, is the wait that is taken for the helper's poll instead of testPoll.
	poll time.Duration
}

func (c *stepClock) After(d time.Duration) <-chan time.Time {
	if d == testBeat {
		ch := c.Quiet().After(d)
		select {
		case c.beats <- struct{}{}:
		default:
		}
		return ch
	}
	// Every other wait is one end of a call or another: nothing waits to be told that it is armed, and a long watch arms
	// more of them than the clock can announce.
	if d != cmp.Or(c.poll, testPoll) {
		return c.Quiet().After(d)
	}
	if c.onPoll != nil {
		c.onPoll()
	}
	ch := c.Quiet().After(d)
	c.Advance(d)
	return ch
}

// scene is a server to update: a fake engine with its container and the helper's, the exchange folder with a plan, and a
// clock.
type scene struct {
	t      *testing.T
	fake   *dockertest.Fake
	client *dockerx.Client
	folder *exchange.Folder
	plan   selfupdatewire.Plan
	clock  *stepClock
	logs   *logBuffer
	// beforeLook, when set, runs right before the helper asks whether its change is still its own.
	beforeLook func()
	// beforeResult, when set, runs between that and the writing of the result updated.
	beforeResult func()
	// onWrite, when set, is told each write of the engine before it takes effect.
	onWrite func(write string)
}

type logBuffer struct {
	mu   sync.Mutex
	text strings.Builder
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

// sceneConfig is the engine of a server started as the documented docker run starts it, on one network.
func sceneConfig() dockertest.FakeConfig {
	images := []dockertest.FakeImage{
		{
			ID: oldImageID, RepoTags: []string{oldRef},
			Env: []string{"PATH=/usr/bin", "TIERPLAN_DATA_DIR=/data"}, Entrypoint: []string{"/usr/local/bin/tierplan"}, Cmd: []string{"serve"},
			Labels: map[string]string{"org.opencontainers.image.version": "0.5.0"}, Volumes: []string{"/data"}, ExposedPorts: []string{"7480/tcp"},
		},
		{
			ID: newImageID, RepoTags: []string{newRef},
			Env: []string{"PATH=/usr/bin", "TIERPLAN_DATA_DIR=/data"}, Entrypoint: []string{"/usr/local/bin/tierplan"}, Cmd: []string{"serve"},
			Labels: map[string]string{"org.opencontainers.image.version": "0.5.1"}, Volumes: []string{"/data"}, ExposedPorts: []string{"7480/tcp"},
		},
	}
	port := network.MustParsePort("7480/tcp")
	doc := &container.InspectResponse{
		Config: &container.Config{
			Hostname: oldID[:12], Image: oldRef,
			Env:        []string{"TIERPLAN_PUBLIC_URL=https://tierplan.example", "PATH=/usr/bin", "TIERPLAN_DATA_DIR=/data"},
			Entrypoint: []string{"/usr/local/bin/tierplan"}, Cmd: []string{"serve"},
			Labels:       map[string]string{"org.opencontainers.image.version": "0.5.0", "com.example.mine": "yes"},
			Volumes:      map[string]struct{}{"/data": {}},
			ExposedPorts: network.PortSet{port: {}},
		},
		HostConfig: &container.HostConfig{
			NetworkMode:   "front",
			RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyUnlessStopped},
			Binds:         []string{"tierplan-data:/data", "/var/run/docker.sock:/var/run/docker.sock"},
			PortBindings:  network.PortMap{port: {{HostPort: "7480"}}},
			GroupAdd:      []string{"999"},
		},
		Mounts: []container.MountPoint{
			{Type: mount.TypeVolume, Name: "tierplan-data", Source: "/var/lib/docker/volumes/tierplan-data/_data", Destination: "/data", Driver: "local", Mode: "z", RW: true},
			{Type: mount.TypeBind, Source: "/var/run/docker.sock", Destination: "/var/run/docker.sock", RW: true, Propagation: mount.PropagationRPrivate},
		},
		NetworkSettings: &container.NetworkSettings{Networks: map[string]*network.EndpointSettings{
			"front": {
				IPAMConfig: &network.EndpointIPAMConfig{IPv4Address: netip.MustParseAddr("10.20.0.5")},
				Aliases:    []string{"web", oldID[:12]}, IPAddress: netip.MustParseAddr("10.20.0.5"),
				MacAddress: network.HardwareAddr{0x02, 0xaa, 0, 0, 0, 1},
			},
		}},
	}
	return dockertest.FakeConfig{
		APIVersion: "1.43", Version: "24.0.9",
		Images: images,
		Networks: []dockertest.FakeNetwork{
			{ID: strings.Repeat("f", 64), Name: "front", Driver: "bridge"},
			{ID: strings.Repeat("e", 64), Name: "back", Driver: "bridge"},
			{ID: strings.Repeat("d", 64), Name: "extra", Driver: "bridge"},
		},
		Containers: []dockertest.FakeContainer{
			{
				ID: oldID, Names: []string{"/tierplan"}, Image: oldRef, ImageID: oldImageID, State: "running",
				Labels:  map[string]string{"org.opencontainers.image.version": "0.5.0", "com.example.mine": "yes"},
				Inspect: dockertest.FakeInspect{ImageID: oldImageID, Document: doc},
			},
			{
				ID: helperID, Names: []string{"/" + updatehelper.NamePrefix + updateID}, Image: oldImageID, ImageID: oldImageID, State: "running",
				Labels: map[string]string{scanwire.RoleLabel: updatehelper.Role},
			},
		},
		RestartPolicies: map[string]string{oldID: "unless-stopped"},
	}
}

// composeLabelsOf are the labels compose puts on the container of a service of the project proj.
func composeLabelsOf(service string) map[string]string {
	return map[string]string{
		"com.docker.compose.project": "proj", "com.docker.compose.service": service,
		"com.docker.compose.container-number": "1", "com.docker.compose.config-hash": strings.Repeat("7", 64),
		"com.docker.compose.image": oldImageID, "com.docker.compose.oneoff": "False",
		"com.docker.compose.depends_on": "db:service_started:false", "com.docker.compose.version": "2.40.3",
		"com.docker.compose.project.working_dir": "/srv/proj", "com.docker.compose.project.config_files": "/srv/proj/compose.yaml",
	}
}

// composed makes the server the container of a compose service, made from a file that names fileRef, with another
// service of the same project beside it.
func composed(cfg *dockertest.FakeConfig, plan *selfupdatewire.Plan) {
	server := &cfg.Containers[0]
	doc := server.Inspect.Document
	for k, v := range composeLabelsOf("tierplan") {
		doc.Config.Labels[k], server.Labels[k] = v, v
	}
	doc.Config.Image, server.Image = fileRef, fileRef
	server.Names = []string{"/" + composeName}
	plan.Server.Name = composeName
	cfg.Images[0].RepoTags = append(cfg.Images[0].RepoTags, fileRef)
	cfg.Containers = append(cfg.Containers, dockertest.FakeContainer{
		ID: dbID, Names: []string{"/" + composeDB}, Image: oldRef, ImageID: oldImageID, State: "running",
		Labels: composeLabelsOf("db"),
	})
}

func scenePlan() selfupdatewire.Plan {
	return selfupdatewire.Plan{
		UpdateID: updateID, CreatedAt: sceneStart,
		From: selfupdatewire.Release{Version: "v0.5.0", Image: oldRef, ImageID: oldImageID},
		To:   selfupdatewire.Release{Version: "v0.5.1", Image: newRef, ImageID: newImageID},
		Server: selfupdatewire.Server{
			ContainerID: oldID, Name: "tierplan", StopTimeoutSeconds: 60, DataDir: "/data", SocketPath: "/var/run/docker.sock",
			RestartPolicy: selfupdatewire.RestartPolicy{Name: "unless-stopped"},
			Networks:      []selfupdatewire.Network{{Name: "front", MacAddress: "02:aa:00:00:00:01"}},
		},
		// The last of the snapshots that withData makes, and the one that withDatabase takes.
		Snapshot: backup.PreUpdateName("v0.4.4", sceneStart), ReadyLimitSeconds: 180, SoakSeconds: 30,
	}
}

// newScene makes the scene. change, when set, alters the engine before it starts, and the plan.
func newScene(t *testing.T, change func(*dockertest.FakeConfig, *selfupdatewire.Plan)) *scene {
	t.Helper()
	s := &scene{
		t: t, folder: exchange.Open(t.TempDir()), plan: scenePlan(),
		clock: &stepClock{Clock: acmetest.NewClock(sceneStart), beats: make(chan struct{}, 64)}, logs: &logBuffer{},
	}
	cfg := sceneConfig()
	if change != nil {
		change(&cfg, &s.plan)
	}
	cfg.OnWrite = func(write string) {
		// The new server says that it is up as soon as it is started.
		if strings.HasPrefix(write, "POST /containers/") && strings.Contains(write, "/start") && !strings.Contains(write, oldID) {
			ready := selfupdatewire.Ready{UpdateID: s.plan.UpdateID, Version: s.plan.To.Version, At: sceneStart}
			if err := s.folder.WriteReady(ready); err != nil {
				t.Error(err)
			}
		}
		if s.onWrite != nil && !isCheck(write) {
			s.onWrite(write)
		}
	}
	if err := s.folder.WritePlan(s.plan); err != nil {
		t.Fatal(err)
	}
	s.fake = dockertest.NewFake(t, cfg)
	client, err := dockerx.New(s.fake)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	s.client = client
	return s
}

func (s *scene) options() Options {
	return Options{
		Engine: s.client, Folder: s.folder, Clock: s.clock, Log: slog.New(slog.NewTextHandler(s.logs, nil)),
		Timing: Timing{Poll: testPoll}, beforeLook: s.beforeLook, beforeResult: s.beforeResult,
	}
}

func (s *scene) run(ctx context.Context) error { return Run(ctx, s.options()) }

// isCheck says whether the write is half of a health check, which the engine takes as a write and which changes nothing:
// the exec is made in the container, and then started.
func isCheck(write string) bool {
	return strings.HasPrefix(write, "POST /exec/") || strings.HasSuffix(write, "/exec")
}

// writes are the writes of the engine, without the helper's answer to a ping. A health check is one write, the making
// of its exec, so that each write of a run is one call that the helper looked before.
func (s *scene) writes() []string {
	return slices.DeleteFunc(s.fake.Writes(), func(w string) bool { return strings.HasPrefix(w, "POST /exec/") })
}

func (s *scene) result() (selfupdatewire.Result, bool) {
	s.t.Helper()
	res, there, err := s.folder.ReadResult()
	if err != nil {
		s.t.Fatal(err)
	}
	return res, there
}

func (s *scene) journal() selfupdatewire.Journal {
	s.t.Helper()
	j, _, err := s.folder.ReadJournal()
	if err != nil {
		s.t.Fatal(err)
	}
	return j
}

// state is the state of the container with that ID, "" when it is gone.
func (s *scene) state(id string) string {
	s.t.Helper()
	in, err := s.client.ContainerInspectFull(context.Background(), id)
	switch {
	case dockerx.IsNotFound(err):
		return ""
	case err != nil:
		s.t.Fatal(err)
	}
	return string(in.State.Status)
}

// put writes a file of the folder as it is, past the rules of who may write it: it is what another party left there.
func (s *scene) put(name string, content any) {
	s.t.Helper()
	raw, ok := content.([]byte)
	if !ok {
		var err error
		if raw, err = json.Marshal(content); err != nil {
			s.t.Fatal(err)
		}
	}
	if err := os.WriteFile(s.folder.Path(name), raw, 0o600); err != nil {
		s.t.Fatal(err)
	}
}

// files are the files of the folder and what is in them.
func (s *scene) files() []string {
	s.t.Helper()
	dir := s.folder.Path(selfupdatewire.PlanFile)
	dir = dir[:len(dir)-len(selfupdatewire.PlanFile)]
	entries, err := os.ReadDir(dir)
	if err != nil {
		s.t.Fatal(err)
	}
	out := []string{}
	for _, e := range entries {
		raw, err := os.ReadFile(dir + e.Name()) //nolint:gosec // a file of the test's folder
		if err != nil {
			s.t.Fatal(err)
		}
		out = append(out, e.Name()+" "+string(raw))
	}
	slices.Sort(out)
	return out
}
