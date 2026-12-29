// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package driver

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/acme/acmetest"
	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/jobstore"
	"github.com/ianglennon/tierplan/internal/release"
	"github.com/ianglennon/tierplan/internal/selfupdate"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/selfupdate/outcome"
	"github.com/ianglennon/tierplan/internal/selfupdate/svcspec"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/internal/vault"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

var (
	selfID     = strings.Repeat("5", 64)
	oldImageID = "sha256:" + strings.Repeat("a", 64)
	newImageID = "sha256:" + strings.Repeat("c", 64)
	oldDigest  = "sha256:" + strings.Repeat("b", 64)
	newDigest  = "sha256:" + strings.Repeat("d", 64)
	alice      = selfupdatewire.Actor{ID: "u-1", Name: "alice"}
	beganAt    = time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)
)

const oldImageName = "ghcr.io/ianglennon/tierplan:0.5.0"

// recorder lists what the parts of a start were asked, in order.
type recorder struct {
	mu    sync.Mutex
	calls []string
}

func (r *recorder) add(call string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, call)
}

func (r *recorder) list() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

type fakeGate struct {
	r    *recorder
	hold *httpx.Hold
	// stuck is that a request that changes something never ends.
	stuck bool
	own   []int
}

func (g *fakeGate) Held() bool { return g.hold.Held() }
func (g *fakeGate) Begin()     { g.r.add("begin"); g.hold.Begin() }
func (g *fakeGate) Lift()      { g.r.add("lift"); g.hold.Lift() }
func (g *fakeGate) Drain(ctx context.Context, own int) error {
	g.r.add("drain")
	g.own = append(g.own, own)
	if g.stuck {
		<-ctx.Done()
		return ctx.Err()
	}
	return g.hold.Drain(ctx, own)
}

type fakeJobs struct {
	r *recorder
	*jobs.Hub
}

func (j fakeJobs) HoldStarts()    { j.r.add("holdstarts"); j.Hub.HoldStarts() }
func (j fakeJobs) ReleaseStarts() { j.r.add("releasestarts"); j.Hub.ReleaseStarts() }

type fakeGit struct {
	r     *recorder
	stuck bool
	// onQuiet runs while the git checks are waited for, with everything held.
	onQuiet func()
}

func (g *fakeGit) Quiet(ctx context.Context) error {
	g.r.add("quiet")
	if g.onQuiet != nil {
		g.onQuiet()
	}
	if g.stuck {
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}

type fakeReleases struct {
	r                   *recorder
	mu                  sync.Mutex
	target              release.Target
	targetErr           error
	verifyErr, fetchErr error
	verified, fetched   []release.Evidence
	// onFetch runs while the signatures are read from the registry; an error of it is the registry's.
	onFetch func(context.Context) error
}

func (f *fakeReleases) Target(context.Context) (release.Target, error) {
	f.r.add("target")
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.target, f.targetErr
}

func (f *fakeReleases) VerifyEvidence(_ context.Context, e release.Evidence) error {
	f.r.add("verify")
	f.mu.Lock()
	defer f.mu.Unlock()
	f.verified = append(f.verified, e)
	return f.verifyErr
}

func (f *fakeReleases) FetchEvidence(ctx context.Context, version, digest string) (release.Evidence, error) {
	f.r.add("fetch")
	f.mu.Lock()
	on := f.onFetch
	f.mu.Unlock()
	if on != nil {
		if err := on(ctx); err != nil {
			return release.Evidence{}, err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	e := release.Evidence{Version: version, Digest: digest, Bundles: [][]byte{[]byte("fetched")}}
	f.fetched = append(f.fetched, e)
	return e, f.fetchErr
}

type fakeInstall struct {
	r       *recorder
	install selfupdate.Install
	checks  []selfupdate.Check
	// onPreflight runs while the checks are made, with everything held.
	onPreflight func()
}

func (f *fakeInstall) Install(context.Context) selfupdate.Install {
	f.r.add("install")
	return f.install
}

func (f *fakeInstall) Preflight(context.Context) selfupdate.Preflight {
	f.r.add("preflight")
	if f.onPreflight != nil {
		f.onPreflight()
	}
	return selfupdate.Preflight{
		Capability: f.install.Capability, Target: &selfupdate.OfferedRelease{Version: "v0.5.1"}, Checks: slices.Clone(f.checks),
	}
}

// allPassed is the checks of a plain container, which the fake install of these tests is: all but the swarm's.
func allPassed() []selfupdate.Check {
	var checks []selfupdate.Check
	for _, id := range selfupdate.CheckIDs {
		if id == selfupdate.SwarmCheck {
			continue
		}
		checks = append(checks, selfupdate.Check{ID: id, State: selfupdate.Passed})
	}
	return checks
}

// scene is a server that can update itself, with everything a start asks.
type scene struct {
	t        *testing.T
	dir      string
	socket   string
	engine   dockertest.FakeConfig
	fake     *dockertest.Fake
	st       *store.Store
	vault    *vault.Vault
	hub      *jobs.Hub
	r        *recorder
	gate     *fakeGate
	git      *fakeGit
	releases *fakeReleases
	install  *fakeInstall
	clock    *acmetest.Clock

	mu       sync.Mutex
	restarts []func(context.Context) error
	// onRestart runs when the start asks for the restart, and refuseRestart is that another restart waits.
	onRestart     func()
	refuseRestart bool
}

func serverDocument(dataDir, socket string) *container.InspectResponse {
	stop := 90
	// The first address is one somebody chose, the second one the engine derived from the address.
	chosen := network.HardwareAddr{0x02, 0x42, 0xac, 0x11, 0x00, 0x09}
	derived := network.HardwareAddr{0x02, 0x42, 0xac, 0x12, 0x00, 0x02}
	return &container.InspectResponse{
		ID: selfID, Name: "/tierplan", Image: oldImageID,
		Config: &container.Config{Image: oldImageName, StopTimeout: &stop, Env: []string{"TIERPLAN_CANARY=canary-value"}},
		HostConfig: &container.HostConfig{
			Binds:         []string{"tierplan-data:" + dataDir, socket + ":" + socket},
			RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyOnFailure, MaximumRetryCount: 5},
		},
		Mounts: []container.MountPoint{
			{Type: mount.TypeVolume, Name: "tierplan-data", Destination: dataDir, RW: true},
			{Type: mount.TypeBind, Source: socket, Destination: socket, RW: true},
		},
		State: &container.State{Running: true},
		NetworkSettings: &container.NetworkSettings{Networks: map[string]*network.EndpointSettings{
			"web":    {MacAddress: chosen, IPAddress: netip.MustParseAddr("172.17.0.2")},
			"bridge": {MacAddress: derived, IPAddress: netip.MustParseAddr("172.18.0.2")},
		}},
	}
}

func images() []dockertest.FakeImage {
	return []dockertest.FakeImage{
		{ID: oldImageID, RepoTags: []string{oldImageName}, RepoDigests: []string{release.ServerRepository + "@" + oldDigest}},
		{ID: newImageID, RepoDigests: []string{release.ServerRepository + "@" + newDigest}},
	}
}

func newScene(t *testing.T) *scene {
	t.Helper()
	st := storetest.New(t)
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	v, err := vault.LoadOrCreate(key, t.TempDir(), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	hub := jobs.New(jobs.Options{})
	t.Cleanup(hub.Close)
	r := &recorder{}
	s := &scene{
		t: t, dir: filepath.Dir(st.Path), st: st, vault: v, hub: hub, r: r,
		gate: &fakeGate{r: r, hold: httpx.NewHold()},
		git:  &fakeGit{r: r},
		releases: &fakeReleases{r: r, target: release.Target{
			Version: "v0.5.1", Digest: newDigest, Verified: true,
		}},
		install: &fakeInstall{r: r, checks: allPassed(), install: selfupdate.Install{
			Shape: selfupdate.DockerRun, Capability: selfupdate.Capability{Verdict: selfupdate.Yes},
		}},
		clock: acmetest.NewClock(beganAt),
	}
	s.socketAt(t)
	return s
}

// socketAt starts the fake engine, whose socket the server's own document names.
func (s *scene) socketAt(t *testing.T) {
	t.Helper()
	s.engine = dockertest.FakeConfig{Images: images()}
	s.fake = dockertest.NewFake(t, s.engine)
	s.socket = s.fake.SocketPath()
	doc := serverDocument(s.dir, s.socket)
	s.engine.Containers = []dockertest.FakeContainer{{
		ID: selfID, Names: []string{"/tierplan"}, Image: oldImageName, State: "running",
		Inspect: dockertest.FakeInspect{ImageID: oldImageID, Document: doc},
	}}
	s.fake.Reconfigure(s.engine)
}

func (s *scene) options() Options {
	log := slog.New(slog.DiscardHandler)
	return Options{
		Install: s.install, Releases: s.releases, Gate: s.gate, Jobs: fakeJobs{s.r, s.hub}, Git: s.git,
		Store: s.st, Audit: audit.NewWriter(s.st, s.vault, log, s.clock.Now), JobStore: jobstore.New(s.st, s.clock.Now, log),
		DataDir: s.dir, SocketPath: s.socket, SelfID: selfID, RunningVersion: "v0.5.0",
		DatabaseSize: func() (int64, error) { return 200 << 20, nil },
		Restart: func(drive func(context.Context) error) bool {
			s.r.add("restart")
			if s.onRestart != nil {
				s.onRestart()
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.refuseRestart {
				return false
			}
			s.restarts = append(s.restarts, drive)
			return true
		},
		Clock: s.clock, Log: log,
	}
}

func (s *scene) driver() *Driver { return New(s.options()) }

func (s *scene) request() Request {
	return Request{Actor: alice, Confirmation: Confirmation(s.releases.target), IP: "192.0.2.7", UserAgent: "test", Own: 1}
}

func (s *scene) asked() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.restarts)
}

// count is the number of rows the query counts.
func (s *scene) count(query string) int {
	s.t.Helper()
	var n int
	if err := s.st.Read.QueryRowContext(context.Background(), query).Scan(&n); err != nil {
		s.t.Fatalf("%s: %v", query, err)
	}
	return n
}

// files are the files below the exchange folder.
func (s *scene) files() []string {
	s.t.Helper()
	var found []string
	err := filepath.WalkDir(filepath.Join(s.dir, "selfupdate"), func(path string, e fs.DirEntry, err error) error {
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil
		case err != nil:
			return err
		case !e.IsDir():
			found = append(found, filepath.Base(path))
		}
		return nil
	})
	if err != nil {
		s.t.Fatal(err)
	}
	return found
}

// nothingChanged fails unless a refused start left the server as it was.
func (s *scene) nothingChanged(files ...string) {
	s.t.Helper()
	if s.gate.hold.Held() {
		s.t.Error("the gate is still closed")
	}
	done := make(chan struct{})
	if _, err := s.hub.Start(jobs.Spec{Kind: "pull"}, func(context.Context, *jobs.Reporter) { close(done) }); err != nil {
		s.t.Errorf("a job cannot be started: %v", err)
	} else {
		<-done
	}
	if n := s.count(`SELECT count(*) FROM audit_log WHERE action = 'update.started'`); n != 0 {
		s.t.Errorf("%d audit rows", n)
	}
	if n := s.count(`SELECT count(*) FROM jobs`); n != 0 {
		s.t.Errorf("%d job rows", n)
	}
	if _, there, err := outcome.Pending(context.Background(), outcome.Deps{Store: s.st}); there || err != nil {
		s.t.Errorf("a pending note: %t, %v", there, err)
	}
	if got := s.files(); !slices.Equal(got, files) {
		s.t.Errorf("files in the folder: %v, want %v", got, files)
	}
	if s.asked() != 0 {
		s.t.Error("a restart was asked for")
	}
}

// refusedWith fails unless err is the refusal code, and returns the checks it carries.
func refusedWith(t *testing.T, err error, code Code) []selfupdate.Check {
	t.Helper()
	var r *Refusal
	if !errors.As(err, &r) || r.Code != code {
		t.Fatalf("Start = %v, want the refusal %s", err, code)
	}
	return r.Checks
}

// updatableShapes are the shapes of an install that TierPlan can update in one click, when it is capable of it.
var updatableShapes = []selfupdate.Shape{selfupdate.SwarmStack, selfupdate.SwarmService, selfupdate.Compose, selfupdate.DockerRun}

// startRefusal is a start that is refused.
type startRefusal struct {
	name  string
	set   func(*scene)
	code  Code
	files []string
	// held is that the refusal came after everything was held.
	held bool
}

func TestStartRefuses(t *testing.T) {
	shape := func(shape selfupdate.Shape, v selfupdate.Verdict) func(*scene) {
		return func(s *scene) {
			s.install.install = selfupdate.Install{Shape: shape, Capability: selfupdate.Capability{Verdict: v}}
		}
	}
	unreadable := func(reason selfupdate.Reason) func(*scene) {
		return func(s *scene) {
			s.install.install = selfupdate.Install{
				Shape: selfupdate.Unreadable, Reason: reason, Capability: selfupdate.Capability{Verdict: selfupdate.Unknown},
			}
		}
	}
	failing := slices.Clone(allPassed())
	failing[2] = selfupdate.Check{ID: selfupdate.IdleCheck, State: selfupdate.Failed, Reason: selfupdate.CheckBusy}
	cases := []startRefusal{
		{name: "unmanaged", set: shape(selfupdate.Unmanaged, selfupdate.No), code: CodeShapeUnsupported},
		// Docker did not answer: nothing is said of the kind of install (C-WR-03).
		{name: "unreadable", set: unreadable(selfupdate.EngineUnreachable), code: CodeInstallUnreadable},
		{name: "a read that failed", set: unreadable(selfupdate.ReadFailed), code: CodeInstallUnreadable},
		// Access that is refused does not come back by trying again.
		{name: "a socket that is refused", set: unreadable(selfupdate.SocketRefused), code: CodeShapeUnsupported},
		{name: "another offer", code: CodeOfferChanged, set: func(s *scene) { s.releases.target.Digest = oldDigest }},
		{name: "another version", code: CodeOfferChanged, set: func(s *scene) { s.releases.target.Version = "v0.5.2" }},
		{name: "nothing on offer", code: CodeOfferChanged, set: func(s *scene) {
			s.releases.target = release.Target{None: release.NoTargetUpToDate}
		}},
		{name: "no settings of the old image", code: CodeImageSettingsUnreadable, set: func(s *scene) {
			s.engine.Images = images()[1:]
			s.fake.Reconfigure(s.engine)
		}},
		{name: "not verified", code: CodeReleaseNotVerified, set: func(s *scene) { s.releases.target.Verified = false }},
		{name: "not signed", code: CodeReleaseNotVerified, set: func(s *scene) { s.releases.fetchErr = release.ErrUnverified }},
		{name: "signatures out of reach", code: CodeReleaseNotVerified, set: func(s *scene) { s.releases.fetchErr = errors.New("no answer") }},
		{name: "a request that does not end", code: CodeBusy, held: true, set: func(s *scene) { s.gate.stuck = true }},
		{name: "a git check that does not end", code: CodeBusy, held: true, set: func(s *scene) { s.git.stuck = true }},
		{name: "a check that did not pass", code: CodeNotReady, held: true, set: func(s *scene) { s.install.checks = failing }},
		{name: "an offer that changed while held", code: CodeOfferChanged, held: true, set: func(s *scene) {
			s.install.onPreflight = func() {
				s.releases.mu.Lock()
				defer s.releases.mu.Unlock()
				s.releases.target.Digest = oldDigest
			}
		}},
	}
	// The verdict alone decides for every shape that can be updated: with yes the start goes on to the next question, which
	// is what is on offer.
	for _, of := range updatableShapes {
		cases = append(cases, []startRefusal{
			{name: string(of) + " that cannot", set: shape(of, selfupdate.No), code: CodeShapeUnsupported},
			{name: string(of) + " of unknown capability", set: shape(of, selfupdate.Unknown), code: CodeInstallUnreadable},
			{name: string(of) + " that can, with nothing on offer", code: CodeOfferChanged, set: func(s *scene) {
				shape(of, selfupdate.Yes)(s)
				s.releases.target = release.Target{None: release.NoTargetUpToDate}
			}},
		}...)
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newScene(t)
			req := s.request()
			c.set(s)
			o := s.options()
			if c.code == CodeBusy {
				o.DrainLimit = time.Nanosecond
			}
			started, err := New(o).Start(context.Background(), req)
			checks := refusedWith(t, err, c.code)
			if started != (Started{}) {
				t.Errorf("started %+v", started)
			}
			if c.code == CodeNotReady && !reflect.DeepEqual(checks, failing) {
				t.Errorf("checks %+v, want the five of the preflight", checks)
			}
			if got := slices.Contains(s.r.list(), "begin"); got != c.held {
				t.Errorf("held = %t, want %t (%v)", got, c.held, s.r.list())
			}
			s.nothingChanged(c.files...)
		})
	}

	t.Run("a data volume without hard links", func(t *testing.T) {
		s := newScene(t)
		d := s.driver()
		var probed []string
		d.link = func(oldname, newname string) error {
			probed = []string{oldname, newname}
			return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: errors.New("operation not permitted")}
		}
		_, err := d.Start(context.Background(), s.request())
		refusedWith(t, err, CodeDataVolumeUnsupported)
		if len(probed) != 2 || filepath.Dir(probed[0]) != filepath.Join(s.dir, "selfupdate") {
			t.Errorf("the link was tried with %v, want two names in the folder of the update", probed)
		}
		s.nothingChanged()
	})

	t.Run("the gate is closed already", func(t *testing.T) {
		s := newScene(t)
		s.gate.hold.Begin()
		s.hub.HoldStarts()
		_, err := s.driver().Start(context.Background(), s.request())
		refusedWith(t, err, CodeUpdateInProgress)
		if !s.gate.hold.Held() || slices.Contains(s.r.list(), "lift") || slices.Contains(s.r.list(), "releasestarts") {
			t.Errorf("a hold that was not the start's was lifted: %v", s.r.list())
		}
		s.gate.hold.Lift()
		s.hub.ReleaseStarts()
		s.nothingChanged()
	})

	t.Run("a plan without a result", func(t *testing.T) {
		s := newScene(t)
		if err := exchange.Open(s.dir).WritePlan(selfupdatewire.Plan{V: selfupdatewire.Version, UpdateID: "u-old"}); err != nil {
			t.Fatal(err)
		}
		_, err := s.driver().Start(context.Background(), s.request())
		refusedWith(t, err, CodeUpdateInProgress)
		s.nothingChanged(selfupdatewire.PlanFile)
	})
}

// A restore asked for its restart first: the update is recorded already, so its end is recorded too.
// managerOfAService turns the scene's engine into the manager node-a, on which the server is the one task of a swarm
// service that is pinned there, and returns the install as the server's own reader tells it.
func (s *scene) managerOfAService() *selfupdate.Service {
	labels := map[string]string{
		"com.docker.swarm.service.id": "svc1", "com.docker.swarm.service.name": "tierplan", "com.docker.swarm.node.id": "node-a",
		"com.docker.swarm.task.id": "svc1-task-1",
	}
	// Swarm lists the task the server is, which runs the service's template.
	s.engine.TasksFollowWrites = true
	s.engine.SwarmState, s.engine.SwarmControl, s.engine.SwarmNodeID, s.engine.Hostname = "active", true, "node-a", "node-1"
	s.engine.Containers[0].Inspect.Document.Config.Labels = labels
	replicas := uint64(1)
	s.engine.ServiceRows = []dockertest.FakeService{{
		ID: "svc1", Name: "tierplan", Replicas: 1, Desired: 1, Constraints: []string{"node.id == node-a"},
		Spec: &swarm.ServiceSpec{
			Annotations: swarm.Annotations{Name: "tierplan"},
			TaskTemplate: swarm.TaskSpec{
				ContainerSpec: &swarm.ContainerSpec{Image: oldImageName + "@" + oldDigest},
				Placement:     &swarm.Placement{Constraints: []string{"node.id == node-a"}},
			},
			Mode: swarm.ServiceMode{Replicated: &swarm.ReplicatedService{Replicas: &replicas}},
		},
	}}
	s.engine.NodeRows = []dockertest.FakeNode{{ID: "node-a", Hostname: "node-1", Role: "manager"}}
	s.engine.Volumes = []dockertest.FakeVolume{{Name: "tierplan-data", Driver: "local"}}
	s.fake.Reconfigure(s.engine)
	return s.reader()
}

// reader is the server's own reader of the scene's install.
func (s *scene) reader() *selfupdate.Service {
	return selfupdate.New(selfupdate.Options{
		SocketPath: s.socket, SelfID: selfID, DataDir: s.dir, RunningVersion: "v0.5.0",
		Target:       s.releases.Target,
		DatabaseSize: func() (int64, error) { return 200 << 20, nil },
		FreeBytes:    func(string) (uint64, error) { return 1 << 40, nil },
		Busy:         func(context.Context) ([]selfupdate.Busy, error) { return nil, nil },
		Log:          slog.New(slog.DiscardHandler), Timeout: time.Minute,
	})
}

// The page said that an update could start, and the node is a worker by the time it is asked for: it is refused by what
// the capability says now, and neither the gate is closed nor anything written (D-14).
func TestStartOnADemotedNode(t *testing.T) {
	demoted := func(t *testing.T) (*scene, *selfupdate.Service) {
		t.Helper()
		s := newScene(t)
		install := s.managerOfAService()
		page := install.Preflight(context.Background())
		swarmPassed := slices.ContainsFunc(page.Checks, func(c selfupdate.Check) bool {
			return c.ID == selfupdate.SwarmCheck && c.State == selfupdate.Passed
		})
		if !page.Ready() || !swarmPassed {
			t.Fatalf("the page before the demotion: ready %t, %+v %+v", page.Ready(), page.Capability, page.Checks)
		}
		s.engine.SwarmControl = false
		s.fake.Reconfigure(s.engine)
		return s, install
	}

	t.Run("at the start", func(t *testing.T) {
		s, install := demoted(t)
		written := len(s.fake.Writes())
		o := s.options()
		o.Install = install

		_, err := New(o).Start(context.Background(), s.request())

		refusedWith(t, err, CodeShapeUnsupported)
		want := []selfupdate.CapabilityReason{{Code: selfupdate.CodeSwarmWorker, Node: "node-1"}}
		if got := install.Install(context.Background()).Capability; !reflect.DeepEqual(got.Reasons, want) {
			t.Errorf("capability = %+v, want the reason %+v", got, want)
		}
		if calls := s.r.list(); slices.Contains(calls, "begin") || slices.Contains(calls, "drain") {
			t.Errorf("the changes were held: %q", calls)
		}
		if got := len(s.fake.Writes()); got != written {
			t.Errorf("the engine was written to: %q", s.fake.Writes()[written:])
		}
		s.nothingChanged()
	})

	// A demotion that comes while the work in progress is waited for is found by the checks that are made again, with
	// everything held.
	t.Run("while the changes are held", func(t *testing.T) {
		s := newScene(t)
		install := s.managerOfAService()
		s.git.onQuiet = func() {
			s.engine.SwarmControl = false
			s.fake.Reconfigure(s.engine)
		}
		o := s.options()
		o.Install = install

		_, err := New(o).Start(context.Background(), s.request())

		checks := refusedWith(t, err, CodeNotReady)
		if slices.ContainsFunc(checks, func(c selfupdate.Check) bool { return c.ID == selfupdate.SwarmCheck }) {
			t.Errorf("a worker was asked about the swarm: %+v", checks)
		}
		if !slices.Contains(s.r.list(), "quiet") {
			t.Errorf("the start was refused before anything was held: %q", s.r.list())
		}
		s.nothingChanged()
	})
}

// A deploy that swarm paused leaves the service naming what the server does not run, and the way back of an update
// starts what the service names. The start is refused, with everything held and nothing changed.
func TestStartOnASpecThatDoesNotRun(t *testing.T) {
	s := newScene(t)
	install := s.managerOfAService()
	s.git.onQuiet = func() {
		s.fake.SetServiceTasks("tierplan",
			dockertest.FakeServiceTask{ID: "svc1-task-1", Node: "node-a", State: "running", Old: true})
	}
	o := s.options()
	o.Install = install

	_, err := New(o).Start(context.Background(), s.request())

	checks := refusedWith(t, err, CodeNotReady)
	i := slices.IndexFunc(checks, func(c selfupdate.Check) bool { return c.ID == selfupdate.SwarmCheck })
	want := selfupdate.Check{
		ID: selfupdate.SwarmCheck, State: selfupdate.Failed, Reason: selfupdate.CheckSpecNotRunning, Service: "tierplan",
	}
	if i < 0 || !reflect.DeepEqual(checks[i], want) {
		t.Errorf("checks = %+v, want %+v among them", checks, want)
	}
	s.nothingChanged()
}

func TestStartRestartTaken(t *testing.T) {
	s := newScene(t)
	s.refuseRestart = true
	d := s.driver()
	_, err := d.Start(context.Background(), s.request())
	if err == nil {
		t.Fatal("Start succeeded though no restart follows")
	}
	// The caller writes no second row of the audit log for this failure.
	if !errors.Is(err, ErrRecorded) {
		t.Errorf("Start: %v, want one that says that the start is recorded", err)
	}
	if plan, there := d.Pending(); there {
		t.Errorf("an update is pending though none follows: %s", plan.UpdateID)
	}
	res, there, err := exchange.Open(s.dir).ReadResult()
	if err != nil || !there || res.Outcome != selfupdatewire.OutcomeFailed ||
		res.Reason != selfupdatewire.ReasonServerStopped || !res.NothingChanged {
		t.Errorf("result = %+v, %t, %v", res, there, err)
	}
	if _, there, err := outcome.Pending(context.Background(), outcome.Deps{Store: s.st}); there || err != nil {
		t.Errorf("a pending note: %t, %v", there, err)
	}
	if s.gate.hold.Held() {
		t.Error("the gate is still closed")
	}
}

func TestStartOrder(t *testing.T) {
	s := newScene(t)
	var scheduled error
	s.install.onPreflight = func() {
		_, scheduled = s.hub.Start(jobs.Spec{Kind: "pull"}, func(context.Context, *jobs.Reporter) {})
	}
	var noted bool
	s.onRestart = func() {
		_, there, err := outcome.Pending(context.Background(), outcome.Deps{Store: s.st})
		noted = there && err == nil
	}
	started, err := s.driver().Start(context.Background(), s.request())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"install", "target", "fetch", "begin", "drain", "quiet", "holdstarts", "preflight", "target", "restart"}
	if got := s.r.list(); !slices.Equal(got, want) {
		t.Errorf("order %v, want %v", got, want)
	}
	if !errors.Is(scheduled, jobs.ErrHeld) {
		t.Errorf("a job started in between: %v, want ErrHeld", scheduled)
	}
	if !noted {
		t.Error("the restart was asked for before the update was recorded")
	}
	if !s.gate.hold.Held() || !slices.Equal(s.gate.own, []int{1}) {
		t.Errorf("held %t, drained with %v", s.gate.hold.Held(), s.gate.own)
	}
	if s.asked() != 1 || started.UpdateID == "" || started.JobID == "" || started.UpdateID == started.JobID {
		t.Errorf("started %+v with %d restarts", started, s.asked())
	}
	if started.GiveUpAfter < 5*time.Minute || started.GiveUpAfter > 45*time.Minute {
		t.Errorf("give up after %s", started.GiveUpAfter)
	}
	if got := s.files(); len(got) != 0 {
		t.Errorf("files before the closing: %v", got)
	}
}

// The plan of a server that is a task of a service says what the switch changes of the service's spec, what the data is
// on, and a fingerprint of the rest of the spec, which holds no value of it (D-06).
func TestStartRecordsTheFingerprint(t *testing.T) {
	s := newScene(t)
	const pinned = oldImageName + "@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	replicas := uint64(1)
	spec := swarm.ServiceSpec{
		Annotations:  swarm.Annotations{Name: "tp_tp"},
		TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{Image: pinned, Env: []string{"TIERPLAN_CANARY=canary-value"}}},
		Mode:         swarm.ServiceMode{Replicated: &swarm.ReplicatedService{Replicas: &replicas}},
		UpdateConfig: &swarm.UpdateConfig{Parallelism: 2, FailureAction: "rollback", Order: "start-first"},
	}
	s.engine.SwarmState, s.engine.SwarmControl, s.engine.SwarmNodeID = "active", true, "node-a"
	s.engine.ServiceRows = []dockertest.FakeService{{ID: "svc1", Name: "tp_tp", Spec: &spec}}
	s.engine.Containers[0].Inspect.Document.Config.Labels = map[string]string{"com.docker.swarm.service.id": "svc1"}
	s.fake.Reconfigure(s.engine)

	plan, err := s.driver().readServer(context.Background(), selfupdate.SwarmStack)
	if err != nil {
		t.Fatal(err)
	}
	got := plan.Server.Service
	if got == nil {
		t.Fatal("the plan has no service")
	}

	cli, err := s.driver().dial()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cli.Close() }()
	_, raw, err := cli.ServiceInspect(context.Background(), "svc1")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct{ Spec json.RawMessage }
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	fingerprint, err := svcspec.Fingerprint(doc.Spec)
	if err != nil {
		t.Fatal(err)
	}
	want := selfupdatewire.Service{
		ID: "svc1", Name: "tp_tp", NodeID: "node-a", Image: pinned, Replicas: 1, DataSource: "tierplan-data",
		UpdateSettings: &selfupdatewire.UpdateSettings{Parallelism: 2, FailureAction: "rollback", Order: "start-first"},
		Fingerprint:    fingerprint,
	}
	if !reflect.DeepEqual(*got, want) {
		t.Errorf("service %+v, settings %+v, want %+v, settings %+v", *got, got.UpdateSettings, want, want.UpdateSettings)
	}

	// The plan is kept on the volume: no environment value of the container or the service goes into it.
	kept, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(kept, []byte("svc1")) || bytes.Contains(kept, []byte("canary-value")) {
		t.Errorf("the plan has no service or holds an environment value: %s", kept)
	}
}

func TestStartOnce(t *testing.T) {
	s := newScene(t)
	d := s.driver()
	req := s.request()
	req.Own = 0
	var wg sync.WaitGroup
	errs := make([]error, 16)
	for i := range errs {
		wg.Go(func() { _, errs[i] = d.Start(context.Background(), req) })
	}
	wg.Wait()
	var started int
	for _, err := range errs {
		if err == nil {
			started++
			continue
		}
		refusedWith(t, err, CodeUpdateInProgress)
	}
	if started != 1 || s.asked() != 1 || s.count(`SELECT count(*) FROM jobs`) != 1 {
		t.Fatalf("%d starts, %d restarts", started, s.asked())
	}
	// Once one has succeeded, every later one is refused, whatever the gate says.
	s.gate.hold.Lift()
	_, err := d.Start(context.Background(), req)
	refusedWith(t, err, CodeUpdateInProgress)

	// A new process finds the plan on the volume.
	if err := exchange.Open(s.dir).WritePlan(selfupdatewire.Plan{V: selfupdatewire.Version, UpdateID: "u-first"}); err != nil {
		t.Fatal(err)
	}
	_, err = s.driver().Start(context.Background(), req)
	refusedWith(t, err, CodeUpdateInProgress)
}

func TestStartVerifiesAgain(t *testing.T) {
	kept := [][]byte{[]byte("kept")}
	run := func(t *testing.T, set func(*scene)) (*scene, error) {
		t.Helper()
		s := newScene(t)
		set(s)
		_, err := s.driver().Start(context.Background(), s.request())
		return s, err
	}
	save := func(t *testing.T, version, digest string) func(*scene) {
		return func(s *scene) {
			if err := exchange.Open(s.dir).SaveSignatures(version, digest, kept, exchange.RunningImage{}); err != nil {
				t.Fatal(err)
			}
		}
	}

	t.Run("kept signatures are used without the registry", func(t *testing.T) {
		s, err := run(t, save(t, "v0.5.1", newDigest))
		if err != nil {
			t.Fatal(err)
		}
		want := []release.Evidence{{Version: "v0.5.1", Digest: newDigest, Bundles: kept}}
		if !reflect.DeepEqual(s.releases.verified, want) || len(s.releases.fetched) != 0 {
			t.Errorf("verified %+v, fetched %+v", s.releases.verified, s.releases.fetched)
		}
	})
	t.Run("without them they are fetched", func(t *testing.T) {
		s, err := run(t, func(*scene) {})
		if err != nil {
			t.Fatal(err)
		}
		if len(s.releases.verified) != 0 || len(s.releases.fetched) != 1 || s.releases.fetched[0].Digest != newDigest {
			t.Errorf("verified %+v, fetched %+v", s.releases.verified, s.releases.fetched)
		}
	})
	t.Run("kept ones that do not verify are fetched again", func(t *testing.T) {
		s, err := run(t, func(s *scene) {
			save(t, "v0.5.1", newDigest)(s)
			s.releases.verifyErr = release.ErrUnverified
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(s.releases.verified) != 1 || len(s.releases.fetched) != 1 {
			t.Errorf("verified %+v, fetched %+v", s.releases.verified, s.releases.fetched)
		}
	})
	t.Run("a changed digest is refused though the database says verified", func(t *testing.T) {
		s, err := run(t, func(s *scene) {
			save(t, "v0.5.1", oldDigest)(s)
			s.releases.fetchErr = release.ErrUnverified
		})
		refusedWith(t, err, CodeReleaseNotVerified)
		if len(s.releases.verified) != 0 || len(s.releases.fetched) != 1 || s.releases.fetched[0].Digest != newDigest {
			t.Errorf("verified %+v, fetched %+v", s.releases.verified, s.releases.fetched)
		}
		s.nothingChanged(exchange.SignaturesFile)
	})
}

// An engine can drop the digest of the running image when its tag moves to a newer one. The download recorded it
// before it pulled anything, and the start takes it from there.
func TestStartUsesTheRecordedDigest(t *testing.T) {
	for _, c := range []struct {
		name, recordedFor, want string
	}{
		{"of the running image", oldImageID, oldDigest},
		{"of another image", newImageID, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newScene(t)
			s.engine.Images = images()
			s.engine.Images[0].RepoDigests = nil
			s.fake.Reconfigure(s.engine)
			running := exchange.RunningImage{ID: c.recordedFor, Digest: oldDigest}
			if err := exchange.Open(s.dir).SaveSignatures("v0.5.1", newDigest, [][]byte{[]byte("kept")}, running); err != nil {
				t.Fatal(err)
			}
			if _, err := s.driver().Start(context.Background(), s.request()); err != nil {
				t.Fatal(err)
			}
			note, there, err := outcome.Pending(context.Background(), outcome.Deps{Store: s.st})
			if err != nil || !there || note.From.Digest != c.want {
				t.Errorf("the note's old digest is %q (%t, %v), want %q", note.From.Digest, there, err, c.want)
			}
		})
	}
}

func TestStartRequestNamesNoImage(t *testing.T) {
	var fields []string
	for f := range reflect.TypeFor[Request]().Fields() {
		fields = append(fields, f.Name)
	}
	want := []string{"Actor", "Confirmation", "IP", "UserAgent", "Own"}
	if !slices.Equal(fields, want) {
		t.Fatalf("a start takes %v, want %v: it must not name a version, a tag, a digest, an image or a registry", fields, want)
	}
	s := newScene(t)
	for _, c := range []string{"", "v0.5.1", newDigest, release.ServerRepository + "@" + newDigest} {
		req := s.request()
		req.Confirmation = c
		_, err := s.driver().Start(context.Background(), req)
		refusedWith(t, err, CodeOfferChanged)
	}
	a, b := release.Target{Version: "v0.5.1", Digest: newDigest}, release.Target{Version: "v0.5.1", Digest: oldDigest}
	if Confirmation(a) == Confirmation(b) || Confirmation(a) == "" || Confirmation(release.Target{}) != "" ||
		Confirmation(a) == Confirmation(release.Target{Version: "v0.5.2", Digest: newDigest}) {
		t.Error("the confirmation does not stand for one version and one digest")
	}
}

func TestStartTakesAnActor(t *testing.T) {
	s := newScene(t)
	req := Request{Actor: alice, Confirmation: Confirmation(s.releases.target)}
	started, err := s.driver().Start(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	note, there, err := outcome.Pending(context.Background(), outcome.Deps{Store: s.st})
	if err != nil || !there {
		t.Fatalf("Pending = %t, %v", there, err)
	}
	if note.Actor != alice || note.UpdateID != started.UpdateID || note.JobID != started.JobID ||
		note.From.Version != "v0.5.0" || note.From.ImageID != oldImageID || note.From.Digest != oldDigest ||
		note.From.Image != oldImageName || note.To.Version != "v0.5.1" || note.To.ImageID != newImageID ||
		note.To.Digest != newDigest || note.To.Image != release.ServerRepository+":0.5.1@"+newDigest ||
		!note.StartedAt.Equal(beganAt) {
		t.Errorf("note = %+v", note)
	}
	if n := s.count(`SELECT count(*) FROM audit_log WHERE action = 'update.started' AND actor_id = 'u-1'
		AND actor_name = 'alice' AND result = 'success'`); n != 1 {
		t.Errorf("%d rows of the start by alice", n)
	}
}

func TestStartRowsFail(t *testing.T) {
	exec := func(t *testing.T, s *scene, query string) {
		t.Helper()
		if _, err := s.st.Write.ExecContext(context.Background(), query); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	cases := []struct {
		name       string
		fail, mend string
	}{
		{"the database cannot be written", `PRAGMA query_only = ON`, `PRAGMA query_only = OFF`},
		{
			"the last of the three writes fails",
			`CREATE TRIGGER refuse_note BEFORE INSERT ON app_meta WHEN NEW.key = 'selfupdate_pending'
				BEGIN SELECT RAISE(ABORT, 'forced'); END`,
			`DROP TRIGGER refuse_note`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newScene(t)
			s.st.Write.SetMaxOpenConns(1)
			d := s.driver()
			// The last thing before the records is the second look at the offer.
			s.install.onPreflight = func() { exec(t, s, c.fail) }
			started, err := d.Start(context.Background(), s.request())
			var refusal *Refusal
			if err == nil || errors.As(err, &refusal) || started != (Started{}) {
				t.Fatalf("Start = %+v, %v, want an error that is no refusal", started, err)
			}
			exec(t, s, c.mend)
			s.nothingChanged()

			s.install.onPreflight = nil
			if _, err := d.Start(context.Background(), s.request()); err != nil {
				t.Fatalf("the second start: %v", err)
			}
			if s.asked() != 1 {
				t.Errorf("%d restarts", s.asked())
			}
		})
	}
}

func TestGiveUpAfter(t *testing.T) {
	plan := func(stop, ready, soak int) selfupdatewire.Plan {
		return selfupdatewire.Plan{
			Server: selfupdatewire.Server{StopTimeoutSeconds: stop}, ReadyLimitSeconds: ready, SoakSeconds: soak,
		}
	}
	cases := []struct {
		plan selfupdatewire.Plan
		want time.Duration
	}{
		// The claim, the stop, the new server's limit and soak, the watch of the old server and a margin.
		{plan(0, 180, 30), 60*time.Second + 60*time.Second + 180*time.Second + 30*time.Second + 3*time.Minute + 5*time.Minute},
		{plan(120, 600, 30), 60*time.Second + 120*time.Second + 600*time.Second + 30*time.Second + 3*time.Minute + 5*time.Minute},
		{plan(10, 1800, 30), 60*time.Second + 60*time.Second + 1800*time.Second + 30*time.Second + 3*time.Minute + 5*time.Minute},
		{plan(3600, 1800, 30), 45 * time.Minute},
	}
	for _, c := range cases {
		if got := giveUpAfter(c.plan, time.Minute); got != c.want {
			t.Errorf("giveUpAfter(stop %d, ready %d) = %s, want %s",
				c.plan.Server.StopTimeoutSeconds, c.plan.ReadyLimitSeconds, got, c.want)
		}
	}
}

// Engine 29 lists an image that swarm pulled by tag and digest as repo:tag@digest, so that the running server of a
// service has its digest under that name only. Without it the plan of its update names no digest of the old release.
func TestServerDigest(t *testing.T) {
	digest, other := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
	repo := release.ServerRepository
	for name, c := range map[string]struct {
		refs []string
		want string
	}{
		"by the digest":                    {[]string{repo + "@" + digest}, digest},
		"by tag and digest":                {[]string{repo + ":0.5.0@" + digest}, digest},
		"after another repository":         {[]string{"mirror.example/tierplan@" + other, repo + ":0.5.0@" + digest}, digest},
		"a repository that only begins so": {[]string{repo + "-agent@" + digest, repo + "-agent:0.5.0@" + digest}, ""},
		"a tag without a digest":           {[]string{repo + ":0.5.0"}, ""},
		"what is no reference":             {[]string{"", "<none>@<none>", repo + "@sha256:short"}, ""},
		"built or loaded on the host":      {nil, ""},
	} {
		if got := serverDigest(c.refs); got != c.want {
			t.Errorf("%s: %q gives %q, want %q", name, c.refs, got, c.want)
		}
	}
}
