// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/acme/acmetest"
	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/selfupdate/svcspec"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

const (
	svcID     = "svc1"
	svcName   = "tp_tp"
	oldPinned = "registry.example/tierplan:0.5.0@sha256:1111111111111111111111111111111111111111111111111111111111111111"
	newPinned = "registry.example/tierplan:0.5.1@sha256:2222222222222222222222222222222222222222222222222222222222222222"
	// svcSecret is a value of the service's environment that no file, log or result may hold, svcPlain one of a
	// variable whose name does not say that it is a secret, and svcOption one of its log driver's options.
	svcSecret = "svc-secret-7f3a9c" //nolint:gosec // G101: made up, to be looked for in what is written
	svcPlain  = "upstream-5b1e0d"
	svcOption = "collector-c40d2a"
)

// serviceScene is scene's counterpart for a server that is the task of a swarm service: a fake swarm of this node whose
// service has tasks and containers, the helper's plain container, and the plan with the service. The data directory has
// a database and the snapshot the plan names, and a new server that is started changes the database's schema.
type serviceScene struct {
	*scene
	// each, when set, is called at every poll of the helper.
	each func()

	mu sync.Mutex
	// health is how the health command ends, and newHealth how it ends in a container of the new image when that is
	// not as in the others.
	health, newHealth int
	// starts is how many containers of the service swarm has started, of either image.
	starts int
	// silent says that the new server never says that it is ready.
	silent bool
	// after, when set, is Options.After of the runs.
	after func(step string) error
	// made are the containers of the new image, in the order they were started.
	made []string
	// onStart, when set, is told of each start of a container of the service, when the fake is not locked.
	onStart func()
	// images says how swarm's containers of an image behave; a test may change it while nothing runs.
	images map[string]dockertest.ServiceImage
}

// serviceSetup alters the scene before the engine starts.
type serviceSetup struct {
	cfg     *dockertest.FakeConfig
	spec    *swarm.ServiceSpec
	plan    *selfupdatewire.Plan
	options *dockertest.ServiceContainers
}

func newServiceScene(t *testing.T, alter func(serviceSetup)) *serviceScene {
	t.Helper()
	s := &serviceScene{scene: &scene{
		t: t, folder: exchange.Open(t.TempDir()), plan: scenePlan(),
		clock: &stepClock{Clock: acmetest.NewClock(sceneStart), beats: make(chan struct{}, 64)}, logs: &logBuffer{},
	}}

	replicas := uint64(1)
	spec := &swarm.ServiceSpec{
		Annotations: swarm.Annotations{Name: svcName, Labels: map[string]string{"com.docker.stack.namespace": "tp"}},
		TaskTemplate: swarm.TaskSpec{
			ContainerSpec: &swarm.ContainerSpec{
				Image: oldPinned, Env: []string{"TIERPLAN_ENCRYPTION_KEY=" + svcSecret, "TIERPLAN_UPSTREAM=" + svcPlain},
				Mounts: []mount.Mount{
					{Type: mount.TypeVolume, Source: "tp_data", Target: "/data"},
					{Type: mount.TypeBind, Source: "/var/run/docker.sock", Target: "/var/run/docker.sock"},
				},
			},
			Networks:  []swarm.NetworkAttachmentConfig{{Target: "tp_net"}},
			LogDriver: &swarm.Driver{Name: "gelf", Options: map[string]string{"gelf-address": svcOption}},
		},
		Mode:         swarm.ServiceMode{Replicated: &swarm.ReplicatedService{Replicas: &replicas}},
		UpdateConfig: &swarm.UpdateConfig{Parallelism: 2, Order: "start-first", FailureAction: "rollback"},
	}
	shared := sceneConfig()
	cfg := dockertest.FakeConfig{
		APIVersion: "1.43", Version: "24.0.9",
		SwarmState: "active", SwarmControl: true, SwarmNodeID: "node-a",
		Images: shared.Images,
		// The helper's own plain container.
		Containers: shared.Containers[1:],
		Networks:   []dockertest.FakeNetwork{{ID: strings.Repeat("e", 64), Name: "tp_net", Driver: "overlay", Scope: "swarm"}},
		ExecResults: func(id string, _ []string) (int, string) {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.newHealth != 0 && slices.Contains(s.made, id) {
				return s.newHealth, ""
			}
			return s.health, ""
		},
	}
	s.plan.From.Image, s.plan.To.Image = oldPinned, newPinned
	s.plan.Server = selfupdatewire.Server{
		ContainerID: oldID, Name: svcName + ".1.old", StopTimeoutSeconds: 60, DataDir: "/data", SocketPath: "/var/run/docker.sock",
		Service: &selfupdatewire.Service{
			ID: svcID, Name: svcName, NodeID: "node-a", Image: oldPinned, Replicas: 1, DataSource: "tp_data",
			UpdateSettings: &selfupdatewire.UpdateSettings{Parallelism: 2, Order: "start-first", FailureAction: "rollback"},
		},
	}
	options := dockertest.ServiceContainers{Images: map[string]dockertest.ServiceImage{}}
	if alter != nil {
		alter(serviceSetup{cfg: &cfg, spec: spec, plan: &s.plan, options: &options})
	}
	options.OnStart = func(c dockertest.ServiceContainer) {
		s.mu.Lock()
		s.starts++
		onStart := s.onStart
		s.mu.Unlock()
		if onStart != nil {
			defer onStart()
		}
		if c.Image != newPinned {
			return
		}
		s.mu.Lock()
		s.made = append(s.made, c.ContainerID)
		silent := s.silent
		s.mu.Unlock()
		// The new server changes the database, writes a line and says that it is up as soon as it is started.
		if len(s.started()) == 1 {
			s.wrote(true)
		}
		s.fake.AppendLogs(c.ContainerID, dockertest.FakeLogLine{Text: "the new server is here"})
		if silent {
			return
		}
		ready := selfupdatewire.Ready{UpdateID: updateID, Version: s.plan.To.Version, ContainerID: c.ContainerID, At: s.clock.Now()}
		if err := s.folder.WriteReady(ready); err != nil {
			t.Error(err)
		}
	}
	s.images = options.Images
	s.withDatabase()
	cfg.ServiceRows = []dockertest.FakeService{{ID: svcID, Name: svcName, Version: 5, Spec: spec}}
	s.fake = dockertest.NewFake(t, cfg)
	s.fake.RunServiceContainers(svcName, options)
	client, err := dockerx.New(s.fake)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	s.client = client

	fingerprint, err := svcspec.Fingerprint(s.spec())
	if err != nil {
		t.Fatal(err)
	}
	if s.plan.Server.Service.Fingerprint == "" {
		s.plan.Server.Service.Fingerprint = fingerprint
	}
	if err := s.folder.WritePlan(s.plan); err != nil {
		t.Fatal(err)
	}
	start := s.clock.Now()
	s.clock.onPoll = func() {
		if s.elapsed(start) > time.Hour {
			t.Fatalf("the helper is still at work after an hour\n%s", s.logs)
		}
		if s.each != nil {
			s.each()
		}
	}
	return s
}

func (s *serviceScene) elapsed(since time.Time) time.Duration { return s.clock.Now().Sub(since) }

// spec is the spec of the service as the engine answers it.
func (s *serviceScene) spec() json.RawMessage {
	s.t.Helper()
	_, raw, err := s.client.ServiceInspect(context.Background(), svcID)
	if err != nil {
		s.t.Fatal(err)
	}
	var doc struct{ Spec json.RawMessage }
	if err := json.Unmarshal(raw, &doc); err != nil {
		s.t.Fatal(err)
	}
	return doc.Spec
}

// started are the containers of the new image, in the order they were started.
func (s *serviceScene) started() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.made...)
}

// running is the ID of the service's one running container.
func (s *serviceScene) running() string {
	s.t.Helper()
	rows, err := s.client.ContainersWithLabel(context.Background(), "com.docker.swarm.service.id", svcID)
	if err != nil {
		s.t.Fatal(err)
	}
	for _, row := range rows {
		if row.State == "running" {
			return row.ID
		}
	}
	s.t.Fatal("the service has no running container")
	return ""
}

func (s *serviceScene) healthEnds(code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.health = code
}

func (s *serviceScene) options() Options {
	o := s.scene.options()
	// A test may set the hook while the helper runs.
	o.After = func(step string) error {
		if s.after != nil {
			return s.after(step)
		}
		return nil
	}
	return o
}

func (s *serviceScene) run(ctx context.Context) error { return Run(ctx, s.options()) }

// restartDelay is how many polls of the helper swarm takes before it does what it does by itself: it starts a
// replacement of a task that ended, and says of an update that it is completed.
const restartDelay = 5

// swarmActs has the swarm get on with what it does by itself while the helper polls, as a real one does with time: the
// scenes that do not call it have a swarm that waits.
func (s *serviceScene) swarmActs() {
	polls, before := 0, s.each
	s.each = func() {
		if polls++; polls%restartDelay == 0 {
			s.fake.StepService(svcName)
		}
		if before != nil {
			before()
		}
	}
}

var errCut = errors.New("the helper is cut off here")

// cut runs the helper on the host's boot until at says that it ends there, as a helper that is killed.
func (s *serviceScene) cut(boot string, at func(step string) bool) {
	s.t.Helper()
	o := s.options()
	o.BootID = boot
	o.After = func(step string) error {
		if at(step) {
			return errCut
		}
		return nil
	}
	if err := Run(testsupport.Context(s.t), o); !errors.Is(err, errCut) {
		s.t.Fatalf("the helper was not cut off: %v\n%s", err, s.logs)
	}
}

// runOn runs the helper on the host's boot to its end.
func (s *serviceScene) runOn(boot string) error {
	s.t.Helper()
	o := s.options()
	o.BootID = boot
	return Run(testsupport.Context(s.t), o)
}

// ended is the result of a run that has one.
func (s *serviceScene) ended(outcome selfupdatewire.Outcome, reason selfupdatewire.Reason) selfupdatewire.Result {
	s.t.Helper()
	res, there := s.result()
	if !there || res.Outcome != outcome || res.Reason != reason || !res.Service {
		s.t.Fatalf("result %+v, want %s %s\n%s", res, outcome, reason, s.logs)
	}
	s.holdsNoSecret()
	return res
}

// updated runs the helper to its end and asks that the update worked.
func (s *serviceScene) updated() {
	s.t.Helper()
	if err := s.run(testsupport.Context(s.t)); err != nil {
		s.t.Fatalf("%v\n%s", err, s.logs)
	}
	s.ended(selfupdatewire.OutcomeUpdated, "")
}

func (s *serviceScene) holdsNoSecret() {
	s.t.Helper()
	for _, value := range []string{svcSecret, svcPlain, svcOption} {
		if strings.Contains(s.logs.String(), value) {
			s.t.Errorf("the log holds a value of the service's spec")
		}
		for _, file := range s.files() {
			if strings.Contains(file, value) {
				name, _, _ := strings.Cut(file, " ")
				s.t.Errorf("%s holds a value of the service's spec", name)
			}
		}
	}
}
