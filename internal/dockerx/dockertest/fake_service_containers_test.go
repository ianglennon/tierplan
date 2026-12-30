// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dockertest_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
)

// The rules of a followed service, each with the row of the spike record it comes from: what swarm did on Engines 24.0.9
// and 29.10.0 (53-RESEARCH.md, the tables of SU2 and SU9). A case is named after its row.
const (
	rowOneWrite   = "SU2: one write with image plus stop-first and pause"
	rowLock       = "SU9: the old task releases the data before the next one takes it"
	rowStartFirst = "Stack deploy: with start-first the new task cannot take the lock"
	rowVersion    = "SU2: version index"
	rowSettings   = "SU2: put user settings back"
	rowScaleZero  = "SU2: scale to 0"
	rowZeroToOne  = "SU2: 0 to 1 with the old image"
	rowCondition  = "SU2: restart condition none or on-failure (C4)"
	rowExitAtOnce = "SU2: failing image, exit at once"
	rowReadyExit  = "SU2: failing image, ready then exit"
	rowUnhealthy  = "SU2: failing image, exit before healthy; health check kill"
	rowRejected   = "SU2: registry stopped, image absent"
	rowPending    = "SU2: node paused, drained or constraint not satisfied"
	rowReboot     = "SU2: engine restart"
	rowRoundTrip  = "SU2: round trip"
	rowQuorum     = "SU2: quorum loss"
)

const (
	oldImage = "registry.test/tierplan:0.5.0@sha256:1111111111111111111111111111111111111111111111111111111111111111"
	newImage = "registry.test/tierplan:0.5.1@sha256:2222222222222222222222222222222222222222222222222222222222222222"
	svcName  = "tp_tp"
	svcID    = "svc1"
)

// followed is a service of one replica whose tasks and containers the fake follows, and what was seen of them.
type followed struct {
	t *testing.T
	f *dockertest.Fake
	c *dockerx.Client
	// events are the starts and stops of task containers, as "start 0.5.1".
	events []string
}

// tag is the tag of an image reference.
func tag(image string) string {
	name, _, _ := strings.Cut(image, "@")
	return name[strings.LastIndex(name, ":")+1:]
}

// newFollowed makes the service, on the old image. alter, when set, changes the spec and the engine before the start.
func newFollowed(t *testing.T, options dockertest.ServiceContainers, alter func(*swarm.ServiceSpec, *dockertest.FakeConfig)) *followed {
	t.Helper()
	replicas := uint64(1)
	spec := swarm.ServiceSpec{
		Annotations: swarm.Annotations{Name: svcName, Labels: map[string]string{"com.docker.stack.namespace": "tp"}},
		TaskTemplate: swarm.TaskSpec{
			ContainerSpec: &swarm.ContainerSpec{
				Image: oldImage, Labels: map[string]string{"com.docker.stack.namespace": "tp"}, Env: []string{"A=1"},
				Mounts: []mount.Mount{{Type: mount.TypeVolume, Source: "tp_data", Target: "/data"}},
			},
			Networks: []swarm.NetworkAttachmentConfig{{Target: "tp_net"}},
		},
		Mode:         swarm.ServiceMode{Replicated: &swarm.ReplicatedService{Replicas: &replicas}},
		UpdateConfig: &swarm.UpdateConfig{Parallelism: 1, Order: "stop-first", FailureAction: "pause"},
	}
	cfg := dockertest.FakeConfig{
		SwarmState: "active", SwarmControl: true, SwarmNodeID: "node-a",
		Networks: []dockertest.FakeNetwork{{ID: strings.Repeat("e", 64), Name: "tp_net", Driver: "overlay", Scope: "swarm"}},
	}
	if alter != nil {
		alter(&spec, &cfg)
	}
	cfg.ServiceRows = []dockertest.FakeService{{ID: svcID, Name: svcName, Version: 5, Spec: &spec}}
	s := &followed{t: t, f: dockertest.NewFake(t, cfg)}
	options.OnStart = func(c dockertest.ServiceContainer) { s.events = append(s.events, "start "+tag(c.Image)) }
	options.OnStop = func(c dockertest.ServiceContainer) { s.events = append(s.events, "stop "+tag(c.Image)) }
	s.f.RunServiceContainers(svcName, options)
	c, err := dockerx.New(s.f)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	s.c = c
	return s
}

// service is the service as the engine answers it.
func (s *followed) service() swarm.Service {
	s.t.Helper()
	_, raw, err := s.c.ServiceInspect(context.Background(), svcID)
	if err != nil {
		s.t.Fatal(err)
	}
	var out swarm.Service
	if err := json.Unmarshal(raw, &out); err != nil {
		s.t.Fatal(err)
	}
	return out
}

// status is the state of the service's UpdateStatus, "" when it has none.
func (s *followed) status() string {
	s.t.Helper()
	if u := s.service().UpdateStatus; u != nil {
		return string(u.State)
	}
	return ""
}

// write changes the spec as it is now and sends it against the version it was read at.
func (s *followed) write(alter func(*swarm.ServiceSpec)) {
	s.t.Helper()
	svc := s.service()
	alter(&svc.Spec)
	raw, err := json.Marshal(svc.Spec)
	if err != nil {
		s.t.Fatal(err)
	}
	if err := s.c.ServiceSpecUpdate(context.Background(), svcID, svc.Version.Index, raw); err != nil {
		s.t.Fatal(err)
	}
}

func image(ref string) func(*swarm.ServiceSpec) {
	return func(spec *swarm.ServiceSpec) { spec.TaskTemplate.ContainerSpec.Image = ref }
}

func replicas(n uint64) func(*swarm.ServiceSpec) {
	return func(spec *swarm.ServiceSpec) { spec.Mode.Replicated.Replicas = &n }
}

func condition(c swarm.RestartPolicyCondition) func(*swarm.ServiceSpec, *dockertest.FakeConfig) {
	return func(spec *swarm.ServiceSpec, _ *dockertest.FakeConfig) {
		if c != "" {
			spec.TaskTemplate.RestartPolicy = &swarm.RestartPolicy{Condition: c}
		}
	}
}

// tasks are the service's tasks, the oldest first.
func (s *followed) tasks() []dockerx.TaskRow {
	s.t.Helper()
	rows, err := s.c.Tasks(context.Background(), dockerx.TaskFilter{ServiceIDs: []string{svcID}})
	if err != nil {
		s.t.Fatal(err)
	}
	slices.Reverse(rows)
	return rows
}

// containers are the service's containers on the node, in the order they were made.
func (s *followed) containers() []dockerx.ContainerRow {
	s.t.Helper()
	rows, err := s.c.ContainersWithLabel(context.Background(), "com.docker.swarm.service.id", svcID)
	if err != nil {
		s.t.Fatal(err)
	}
	return rows
}

// newest is the task swarm made last.
func (s *followed) newest() dockerx.TaskRow {
	s.t.Helper()
	rows := s.tasks()
	if len(rows) == 0 {
		s.t.Fatal("the service has no task")
	}
	return rows[len(rows)-1]
}

// inspect is one container.
func (s *followed) inspect(id string) container.InspectResponse {
	s.t.Helper()
	in, err := s.c.ContainerInspectFull(context.Background(), id)
	if err != nil {
		s.t.Fatal(err)
	}
	return in
}

// running is the ID of the service's one running container.
func (s *followed) running() string {
	s.t.Helper()
	var ids []string
	for _, c := range s.containers() {
		if c.State == "running" {
			ids = append(ids, c.ID)
		}
	}
	if len(ids) != 1 {
		s.t.Fatalf("running containers %v, want one", ids)
	}
	return ids[0]
}

// want asks that the tasks are these, each as "tag desired/state", and the containers those, each as "tag:state".
func (s *followed) want(when string, tasks, containers []string) {
	s.t.Helper()
	got := []string{}
	for _, t := range s.tasks() {
		got = append(got, tag(t.Image)+" "+t.DesiredState+"/"+t.State)
	}
	if !slices.Equal(got, tasks) {
		s.t.Errorf("%s: tasks %q, want %q", when, got, tasks)
	}
	got = []string{}
	for _, c := range s.containers() {
		got = append(got, tag(c.Image)+":"+c.State)
	}
	if !slices.Equal(got, containers) {
		s.t.Errorf("%s: containers %q, want %q", when, got, containers)
	}
	// What follows reads the tasks by their place in the list.
	if s.t.Failed() {
		s.t.FailNow()
	}
}

// saw asks that these starts and stops were seen since the last time it was asked.
func (s *followed) saw(when string, events ...string) {
	s.t.Helper()
	if !slices.Equal(s.events, events) {
		s.t.Errorf("%s: saw %q, want %q", when, s.events, events)
	}
	s.events = nil
}

// says asks for the UpdateStatus and for how far the version has moved from at.
func (s *followed) says(when, status string, version uint64) {
	s.t.Helper()
	if got := s.status(); got != status {
		s.t.Errorf("%s: UpdateStatus %q, want %q", when, got, status)
	}
	if got := s.service().Version.Index; got != version {
		s.t.Errorf("%s: version %d, want %d", when, got, version)
	}
}

// A new image on a stop-first service: the old task's container is stopped before the new one is started, and stays; the
// new one is the service's in every way.
func TestFakeServiceFollowsAnUpdate(t *testing.T) {
	t.Run(rowOneWrite, func(t *testing.T) {
		s := newFollowed(t, dockertest.ServiceContainers{}, nil)
		s.want("before", []string{"0.5.0 running/running"}, []string{"0.5.0:running"})
		s.says("before", "", 5)
		s.saw("before")
		old := s.running()

		s.write(image(newImage))
		s.saw(rowLock, "stop 0.5.0", "start 0.5.1")
		s.want("updated", []string{"0.5.0 shutdown/shutdown", "0.5.1 running/running"}, []string{"0.5.0:exited", "0.5.1:running"})
		s.says("the monitor runs", "updating", 6)
		if in := s.inspect(old); in.State.ExitCode != 0 {
			t.Errorf("the old server ended with %d, want the clean exit of a stop signal", in.State.ExitCode)
		}

		task := s.newest()
		if task.NodeID != "node-a" || task.ContainerID != s.running() || task.Image != newImage {
			t.Errorf("the new task: %+v", task)
		}
		in := s.inspect(task.ContainerID)
		name := svcName + ".1." + task.ID
		for key, want := range map[string]string{
			"com.docker.swarm.service.id": svcID, "com.docker.swarm.service.name": svcName, "com.docker.swarm.task": "",
			"com.docker.swarm.task.id": task.ID, "com.docker.swarm.task.name": name, "com.docker.swarm.node.id": "node-a",
			"com.docker.stack.namespace": "tp",
		} {
			if got, ok := in.Config.Labels[key]; !ok || got != want {
				t.Errorf("label %s = %q (%v), want %q", key, got, ok, want)
			}
		}
		if in.Name != "/"+name || in.Config.Image != newImage || !slices.Contains(in.Config.Env, "A=1") {
			t.Errorf("the container: name %q image %q env %v", in.Name, in.Config.Image, in.Config.Env)
		}
		if len(in.Mounts) != 1 || in.Mounts[0].Type != mount.TypeVolume || in.Mounts[0].Name != "tp_data" || in.Mounts[0].Destination != "/data" || in.Mounts[0].Source == "" {
			t.Errorf("mounts %+v, want the service's /data", in.Mounts)
		}

		s.f.StepService(svcName)
		s.says(rowVersion+": the status changed", "completed", 7)
		s.saw("completed")
		s.f.StepService(svcName)
		s.says(rowVersion+": nothing left to wait for", "completed", 7)
	})

	t.Run(rowLock+": held", func(t *testing.T) {
		s := newFollowed(t, dockertest.ServiceContainers{}, nil)
		s.f.HoldServiceStops(svcName)
		s.write(image(newImage))
		// The new container is made while the old one still runs, and is not started.
		s.want("held", []string{"0.5.0 shutdown/running", "0.5.1 ready/ready"}, []string{"0.5.0:running", "0.5.1:created"})
		if id := s.newest().ContainerID; id != "" {
			t.Errorf("a task that is ready shows the container %s", id)
		}
		s.saw("held")
		s.f.LetServiceStops(svcName)
		s.saw("released", "stop 0.5.0", "start 0.5.1")
		s.want("released", []string{"0.5.0 shutdown/shutdown", "0.5.1 running/running"}, []string{"0.5.0:exited", "0.5.1:running"})
	})

	t.Run(rowStartFirst, func(t *testing.T) {
		s := newFollowed(t, dockertest.ServiceContainers{}, func(spec *swarm.ServiceSpec, cfg *dockertest.FakeConfig) {
			spec.UpdateConfig.Order = "start-first"
			cfg.HealthOnStart = map[string]string{newImage: "starting"}
		})
		s.write(image(newImage))
		s.saw("the new one is starting", "start 0.5.1")
		s.want("both run", []string{"0.5.0 running/running", "0.5.1 running/starting"}, []string{"0.5.0:running", "0.5.1:running"})
		s.f.SetHealth(s.newest().ContainerID, "healthy", time.Time{})
		s.saw("the new one is healthy", "stop 0.5.0")
		s.want("healthy", []string{"0.5.0 shutdown/shutdown", "0.5.1 running/running"}, []string{"0.5.0:exited", "0.5.1:running"})
	})

	t.Run(rowSettings, func(t *testing.T) {
		s := newFollowed(t, dockertest.ServiceContainers{}, nil)
		s.write(image(newImage))
		s.saw("updated", "stop 0.5.0", "start 0.5.1")
		id := s.running()
		s.write(func(spec *swarm.ServiceSpec) {
			spec.UpdateConfig = &swarm.UpdateConfig{Parallelism: 2, Order: "start-first", FailureAction: "rollback"}
		})
		s.saw("settings")
		s.want("settings", []string{"0.5.0 shutdown/shutdown", "0.5.1 running/running"}, []string{"0.5.0:exited", "0.5.1:running"})
		s.says("settings", "", 7)
		if got := s.running(); got != id {
			t.Errorf("the server was restarted: %s, was %s", got, id)
		}
		if prev := s.service().PreviousSpec; prev == nil || prev.TaskTemplate.ContainerSpec.Image != newImage {
			t.Errorf("PreviousSpec %+v, want the spec before the last write", prev)
		}
	})
}

// A scale to 0 takes the running task and its container away; what had ended before stays. A scale to 1 makes a task
// whatever the restart condition says, with the image the spec has then.
func TestFakeServiceScaleToZero(t *testing.T) {
	for _, c := range []swarm.RestartPolicyCondition{"", swarm.RestartPolicyConditionAny, swarm.RestartPolicyConditionOnFailure, swarm.RestartPolicyConditionNone} {
		t.Run(rowScaleZero+" and "+rowZeroToOne+", condition "+string(c), func(t *testing.T) {
			s := newFollowed(t, dockertest.ServiceContainers{}, condition(c))
			s.write(image(newImage))
			s.saw("updated", "stop 0.5.0", "start 0.5.1")

			s.write(replicas(0))
			s.saw("scaled to 0", "stop 0.5.1")
			s.want("scaled to 0", []string{"0.5.0 shutdown/shutdown"}, []string{"0.5.0:exited"})
			s.says("scaled to 0", "", 7)

			s.write(func(spec *swarm.ServiceSpec) { image(oldImage)(spec); replicas(1)(spec) })
			s.saw("scaled to 1", "start 0.5.0")
			s.want("scaled to 1", []string{"0.5.0 shutdown/shutdown", "0.5.0 running/running"}, []string{"0.5.0:exited", "0.5.0:running"})
			// Not a rolling update.
			s.says("scaled to 1", "", 8)

			// And again with no change of the image.
			s.write(replicas(0))
			s.write(replicas(1))
			s.want("once more", []string{"0.5.0 shutdown/shutdown", "0.5.0 running/running"}, []string{"0.5.0:exited", "0.5.0:running"})
		})
	}

	t.Run(rowScaleZero+": while the stop takes its time", func(t *testing.T) {
		s := newFollowed(t, dockertest.ServiceContainers{}, nil)
		s.f.HoldServiceStops(svcName)
		s.write(replicas(0))
		s.want("held", []string{"0.5.0 remove/running"}, []string{"0.5.0:running"})
		s.f.LetServiceStops(svcName)
		s.want("gone", []string{}, []string{})
	})

	t.Run(rowScaleZero+": the process ends by itself after it was told to", func(t *testing.T) {
		s := newFollowed(t, dockertest.ServiceContainers{}, nil)
		s.f.HoldServiceStops(svcName)
		s.write(replicas(0))
		s.f.Exit(s.running(), 0)
		s.saw("ended", "stop 0.5.0")
		s.want("gone", []string{}, []string{})
	})

	t.Run(rowScaleZero+": in a crash loop", func(t *testing.T) {
		s := newFollowed(t, dockertest.ServiceContainers{Images: map[string]dockertest.ServiceImage{newImage: {Outcome: dockertest.TaskExits}}}, nil)
		s.write(image(newImage))
		s.write(replicas(0))
		// The task that waits and its container that never ran are gone too.
		s.want("scaled to 0", []string{"0.5.0 shutdown/shutdown", "0.5.1 shutdown/failed"}, []string{"0.5.0:exited", "0.5.1:exited"})
		s.f.StepService(svcName)
		s.want("and nothing comes back", []string{"0.5.0 shutdown/shutdown", "0.5.1 shutdown/failed"}, []string{"0.5.0:exited", "0.5.1:exited"})
	})
}

// A new image that fails: the task is replaced again and again, and the update is paused, unless the task was running for
// the monitor's time first.
func TestFakeServiceFailingImage(t *testing.T) {
	failing := func(o dockertest.ServiceOutcome) dockertest.ServiceContainers {
		return dockertest.ServiceContainers{Images: map[string]dockertest.ServiceImage{newImage: {Outcome: o}}}
	}

	t.Run(rowExitAtOnce, func(t *testing.T) {
		s := newFollowed(t, failing(dockertest.TaskExits), nil)
		s.write(image(newImage))
		s.saw("first try", "stop 0.5.0", "start 0.5.1", "stop 0.5.1")
		s.want("first try",
			[]string{"0.5.0 shutdown/shutdown", "0.5.1 shutdown/failed", "0.5.1 ready/ready"},
			[]string{"0.5.0:exited", "0.5.1:exited", "0.5.1:created"})
		s.says("paused", "paused", 7)
		failed := s.tasks()[1]
		if failed.Err != "task: non-zero exit (1)" || failed.ExitCode == nil || *failed.ExitCode != 1 || failed.ContainerID == "" {
			t.Errorf("the failed task: %+v", failed)
		}
		if msg := s.service().UpdateStatus.Message; msg != "update paused due to failure or early termination of task "+failed.ID {
			t.Errorf("message %q", msg)
		}

		s.f.StepService(svcName)
		s.saw("second try", "start 0.5.1", "stop 0.5.1")
		s.want("second try",
			[]string{"0.5.0 shutdown/shutdown", "0.5.1 shutdown/failed", "0.5.1 shutdown/failed", "0.5.1 ready/ready"},
			[]string{"0.5.0:exited", "0.5.1:exited", "0.5.1:exited", "0.5.1:created"})
		s.says("still paused", "paused", 7)

		// Swarm keeps five tasks of a slot, and removes the containers of the others.
		for range 10 {
			s.f.StepService(svcName)
		}
		s.want("history",
			[]string{"0.5.1 shutdown/failed", "0.5.1 shutdown/failed", "0.5.1 shutdown/failed", "0.5.1 shutdown/failed", "0.5.1 ready/ready"},
			[]string{"0.5.1:exited", "0.5.1:exited", "0.5.1:exited", "0.5.1:exited", "0.5.1:created"})
	})

	t.Run(rowReadyExit, func(t *testing.T) {
		s := newFollowed(t, failing(dockertest.TaskExitsWhenReady), nil)
		s.write(image(newImage))
		s.says("runs", "updating", 6)
		s.f.StepService(svcName)
		s.says("completed", "completed", 7)
		s.f.StepService(svcName)
		s.want("ended",
			[]string{"0.5.0 shutdown/shutdown", "0.5.1 shutdown/failed", "0.5.1 ready/ready"},
			[]string{"0.5.0:exited", "0.5.1:exited", "0.5.1:created"})
		s.says("stays completed", "completed", 7)
		s.f.StepService(svcName)
		s.f.StepService(svcName)
		s.want("and again",
			[]string{"0.5.0 shutdown/shutdown", "0.5.1 shutdown/failed", "0.5.1 shutdown/failed", "0.5.1 ready/ready"},
			[]string{"0.5.0:exited", "0.5.1:exited", "0.5.1:exited", "0.5.1:created"})
		s.says("stays completed", "completed", 7)
	})

	t.Run(rowUnhealthy, func(t *testing.T) {
		s := newFollowed(t, dockertest.ServiceContainers{}, func(_ *swarm.ServiceSpec, cfg *dockertest.FakeConfig) {
			cfg.HealthOnStart = map[string]string{newImage: "starting"}
		})
		s.write(image(newImage))
		s.want("starting", []string{"0.5.0 shutdown/shutdown", "0.5.1 running/starting"}, []string{"0.5.0:exited", "0.5.1:running"})
		s.f.SetHealth(s.newest().ContainerID, "unhealthy", time.Time{})
		s.want("killed",
			[]string{"0.5.0 shutdown/shutdown", "0.5.1 shutdown/complete", "0.5.1 ready/ready"},
			[]string{"0.5.0:exited", "0.5.1:exited", "0.5.1:created"})
		s.says("paused", "paused", 7)
	})

	for c, again := range map[swarm.RestartPolicyCondition]bool{swarm.RestartPolicyConditionNone: false, swarm.RestartPolicyConditionOnFailure: true} {
		t.Run(rowCondition+", "+string(c), func(t *testing.T) {
			s := newFollowed(t, failing(dockertest.TaskExits), condition(c))
			s.write(image(newImage))
			want := []string{"0.5.0 shutdown/shutdown", "0.5.1 shutdown/failed"}
			if again {
				want = append(want, "0.5.1 ready/ready")
			}
			if got := len(s.tasks()); got != len(want) {
				t.Errorf("%d tasks, want %q", got, want)
			}
		})
	}

	t.Run("what the test scripts", func(t *testing.T) {
		s := newFollowed(t, failing(dockertest.TaskExits), nil)
		s.write(image(newImage))
		s.f.SetUpdateState(svcName, "completed", "as scripted")
		if u := s.service().UpdateStatus; u == nil || u.State != "completed" || u.Message != "as scripted" {
			t.Errorf("UpdateStatus %+v, want what SetUpdateState gave", u)
		}
	})
}

// A task that the node refuses, or that no node takes, has an error and no container.
func TestFakeServiceNoContainer(t *testing.T) {
	t.Run(rowPending, func(t *testing.T) {
		const why = "no suitable node (scheduling constraints not satisfied on 1 node)"
		s := newFollowed(t, dockertest.ServiceContainers{Images: map[string]dockertest.ServiceImage{newImage: {Outcome: dockertest.TaskPending, Err: why}}}, nil)
		s.write(image(newImage))
		s.saw("the old one goes", "stop 0.5.0")
		s.want("pending", []string{"0.5.0 shutdown/shutdown", "0.5.1 running/pending"}, []string{"0.5.0:exited"})
		if task := s.newest(); task.ContainerID != "" || task.NodeID != "" || task.Err != why {
			t.Errorf("the pending task: %+v", task)
		}
		s.f.StepService(svcName)
		s.want("for ever", []string{"0.5.0 shutdown/shutdown", "0.5.1 running/pending"}, []string{"0.5.0:exited"})
		s.says("for ever", "updating", 6)
		rows, err := s.c.Tasks(context.Background(), dockerx.TaskFilter{ServiceIDs: []string{svcID}, NodeIDs: []string{"node-a"}})
		if err != nil || len(rows) != 1 {
			t.Errorf("tasks on the node: %+v, %v, want the old one only", rows, err)
		}
	})

	t.Run(rowRejected, func(t *testing.T) {
		const why = "No such image: " + newImage
		s := newFollowed(t, dockertest.ServiceContainers{Images: map[string]dockertest.ServiceImage{newImage: {Outcome: dockertest.TaskRejected, Err: why}}}, nil)
		s.write(image(newImage))
		s.want("rejected",
			[]string{"0.5.0 shutdown/shutdown", "0.5.1 shutdown/rejected", "0.5.1 ready/preparing"},
			[]string{"0.5.0:exited"})
		s.says("paused", "paused", 7)
		if task := s.tasks()[1]; task.Err != why || task.ContainerID != "" || task.ExitCode != nil {
			t.Errorf("the rejected task: %+v", task)
		}
		s.f.StepService(svcName)
		s.want("again",
			[]string{"0.5.0 shutdown/shutdown", "0.5.1 shutdown/rejected", "0.5.1 shutdown/rejected", "0.5.1 ready/preparing"},
			[]string{"0.5.0:exited"})
		// Writing the old image back recovers.
		s.write(image(oldImage))
		if task := s.newest(); tag(task.Image) != "0.5.0" || task.State != "running" {
			t.Errorf("after the old image was written back: %+v", task)
		}
		s.running()
	})
}

// After an engine restart swarm makes a new task, as the restart condition says.
func TestFakeServiceEngineRestart(t *testing.T) {
	t.Run(rowReboot+": killed", func(t *testing.T) {
		s := newFollowed(t, dockertest.ServiceContainers{}, nil)
		s.f.RestartEngine()
		s.want("back", []string{"0.5.0 shutdown/failed", "0.5.0 ready/ready"}, []string{"0.5.0:exited", "0.5.0:created"})
		if err := s.tasks()[0].Err; err != "task: non-zero exit (255)" {
			t.Errorf("err %q", err)
		}
		s.f.StepService(svcName)
		s.want("started", []string{"0.5.0 shutdown/failed", "0.5.0 running/running"}, []string{"0.5.0:exited", "0.5.0:running"})
	})

	t.Run(rowReboot+": graceful", func(t *testing.T) {
		s := newFollowed(t, dockertest.ServiceContainers{GracefulRestart: true}, nil)
		old := s.newest()
		s.f.RestartEngine()
		s.want("back", []string{"0.5.0 shutdown/failed", "0.5.0 ready/ready"}, []string{"0.5.0:created"})
		if err := s.tasks()[0].Err; err != "No such container: "+svcName+".1."+old.ID {
			t.Errorf("err %q", err)
		}
		if _, err := s.c.ContainerInspectFull(context.Background(), old.ContainerID); !dockerx.IsNotFound(err) {
			t.Errorf("the old container after a graceful restart: %v", err)
		}
	})

	t.Run(rowReboot+": while the new task is starting", func(t *testing.T) {
		s := newFollowed(t, dockertest.ServiceContainers{}, func(_ *swarm.ServiceSpec, cfg *dockertest.FakeConfig) {
			cfg.HealthOnStart = map[string]string{newImage: "starting"}
		})
		s.write(image(newImage))
		s.f.RestartEngine()
		// It reads completed although the task failed.
		s.says("back", "completed", 7)
		if rows := s.tasks(); len(rows) < 2 || rows[len(rows)-2].State != "failed" || rows[len(rows)-1].State != "ready" {
			t.Errorf("tasks %+v", rows)
		}
	})

	t.Run(rowReboot+": at replicas 0", func(t *testing.T) {
		s := newFollowed(t, dockertest.ServiceContainers{}, nil)
		s.write(image(newImage))
		s.write(replicas(0))
		s.f.RestartEngine()
		s.want("back", []string{}, []string{})
		s.f.StepService(svcName)
		s.want("and stays so", []string{}, []string{})
	})

	t.Run(rowCondition+", none", func(t *testing.T) {
		s := newFollowed(t, dockertest.ServiceContainers{}, condition(swarm.RestartPolicyConditionNone))
		s.f.RestartEngine()
		s.f.StepService(svcName)
		s.want("back", []string{"0.5.0 shutdown/failed"}, []string{"0.5.0:exited"})
		s.write(replicas(0))
		s.write(replicas(1))
		s.running()
	})

	t.Run(rowCondition+", on-failure", func(t *testing.T) {
		s := newFollowed(t, dockertest.ServiceContainers{}, condition(swarm.RestartPolicyConditionOnFailure))
		s.f.RestartEngine()
		s.f.StepService(svcName)
		s.want("a task that was running", []string{"0.5.0 shutdown/failed", "0.5.0 running/running"}, []string{"0.5.0:exited", "0.5.0:running"})

		s.f.Exit(s.running(), 0)
		s.want("after a clean exit", []string{"0.5.0 shutdown/failed", "0.5.0 shutdown/complete"}, []string{"0.5.0:exited", "0.5.0:exited"})
		s.f.RestartEngine()
		s.f.StepService(svcName)
		s.want("and after a restart", []string{"0.5.0 shutdown/failed", "0.5.0 shutdown/complete"}, []string{"0.5.0:exited", "0.5.0:exited"})
	})
}

// What was sent is kept as it was sent; what the fake's types do not know is dropped from the spec, as swarm drops it.
func TestFakeServiceRawBody(t *testing.T) {
	t.Run(rowRoundTrip, func(t *testing.T) {
		s := newFollowed(t, dockertest.ServiceContainers{}, nil)
		sent := []byte(`{ "SomethingNew":{"a":1}, "Name":"tp_tp", "Mode":{"Replicated":{"Replicas":1}}, "TaskTemplate":{"ContainerSpec":{"Image":"` + newImage + `"}} }`)
		if err := s.c.ServiceSpecUpdate(context.Background(), svcID, s.service().Version.Index, sent); err != nil {
			t.Fatal(err)
		}
		updates := s.f.ServiceUpdates()
		if len(updates) != 1 || !bytes.Equal(updates[0].Raw, sent) {
			t.Fatalf("updates %+v, want the bytes %s", updates, sent)
		}
		if got := updates[0].Spec.TaskTemplate.ContainerSpec.Image; got != newImage {
			t.Errorf("decoded image %s", got)
		}
		_, raw, err := s.c.ServiceInspect(context.Background(), svcID)
		if err != nil || bytes.Contains(raw, []byte("SomethingNew")) {
			t.Errorf("read back %s, %v", raw, err)
		}
	})
}

// Without a leader nothing of the cluster can be read or written, and nothing is scheduled; the containers go on.
func TestFakeServiceNoQuorum(t *testing.T) {
	t.Run(rowQuorum, func(t *testing.T) {
		s := newFollowed(t, dockertest.ServiceContainers{}, nil)
		id := s.running()
		s.f.LoseQuorum()

		ctx := context.Background()
		if _, _, err := s.c.ServiceInspect(ctx, svcID); !errors.Is(err, dockerx.ErrNoLeader) {
			t.Errorf("inspect: %v", err)
		}
		if _, err := s.c.Tasks(ctx, dockerx.TaskFilter{ServiceIDs: []string{svcID}}); !errors.Is(err, dockerx.ErrNoLeader) {
			t.Errorf("tasks: %v", err)
		}
		if err := s.c.ServiceSpecUpdate(ctx, svcID, 5, []byte(`{}`)); !errors.Is(err, dockerx.ErrNoLeader) {
			t.Errorf("update: %v", err)
		}
		if got := s.running(); got != id {
			t.Errorf("running %s, want %s", got, id)
		}

		s.f.Exit(id, 137)
		s.f.StepService(svcName)
		if rows := s.containers(); len(rows) != 1 || rows[0].State != "exited" {
			t.Errorf("containers without a leader %+v, want the ended one only", rows)
		}

		s.f.RegainQuorum()
		s.want("the leader is back", []string{"0.5.0 shutdown/failed", "0.5.0 ready/ready"}, []string{"0.5.0:exited", "0.5.0:created"})
		if err := s.tasks()[0].Err; err != "task: non-zero exit (137)" {
			t.Errorf("err %q", err)
		}
		s.f.StepService(svcName)
		s.running()
	})
}
