// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/release"
	"github.com/ianglennon/tierplan/internal/release/releasetest"
	"github.com/ianglennon/tierplan/internal/server/servertest"
	"github.com/ianglennon/tierplan/internal/store"
)

// installAnswer is what these tests read of GET /api/settings/install.
type installAnswer struct {
	Shape     string `json:"shape"`
	Container string `json:"container"`
	Reason    string `json:"reason"`
}

func readInstall(t *testing.T, s *servertest.Server) installAnswer {
	t.Helper()
	const path = "/api/settings/install"
	code, body := s.Do(http.MethodGet, path, nil)
	var got installAnswer
	if code != http.StatusOK || json.Unmarshal(body, &got) != nil {
		t.Fatalf("GET %s: %d %s", path, code, body)
	}
	return got
}

// A server reads the install of the container it is told it runs in, and still does after a restart. One that is told
// of none names no container, although the engine has one.
func TestInstallFromTheOwnProcess(t *testing.T) {
	id := strings.Repeat("cd", 32)
	fake := dockertest.NewFake(t, dockertest.FakeConfig{
		Hostname: "node-1", Version: "29.1.0",
		Containers: []dockertest.FakeContainer{{
			ID: id, Names: []string{"/tierplan"}, Image: "ghcr.io/ianglennon/tierplan:0.3.0", State: "running",
		}},
	})
	options := func(self *envs.SelfProcess) servertest.Options {
		return servertest.Options{Host: "127.0.0.1", Env: map[string]string{"DOCKER_HOST": "unix://" + fake.SocketPath()}, Self: self}
	}
	want := installAnswer{Shape: "docker_run", Container: "tierplan"}

	s := servertest.Start(t, options(&envs.SelfProcess{ContainerID: id, InContainer: true}))
	if got := readInstall(t, s); got != want {
		t.Errorf("the install = %+v, want %+v", got, want)
	}
	s.Restart("")
	if got := readInstall(t, s); got != want {
		t.Errorf("the install after Restart = %+v, want %+v", got, want)
	}

	if got := readInstall(t, servertest.Start(t, options(nil))); got.Container != "" || got.Shape == want.Shape {
		t.Errorf("the install of a server with no container of its own = %+v, want no container", got)
	}
}

// The sign of a container and the mounts that the process read of itself reach the reader of the install, with the data
// directory: a server that found no ID is in a container all the same (D-46), and one whose data mount the container of
// its ID does not have is not that container (D-40).
func TestInstallFromTheOwnMounts(t *testing.T) {
	id := strings.Repeat("cd", 32)
	fake := dockertest.NewFake(t, dockertest.FakeConfig{
		Containers: []dockertest.FakeContainer{{ID: id, Names: []string{"/tierplan"}, Image: "tierplan:0.4", State: "running"}},
	})
	// The folder all temporary directories of this test lie in, the server's data directory among them.
	tmp, err := filepath.EvalSymlinks(filepath.Dir(filepath.Dir(t.TempDir())))
	if err != nil {
		t.Fatal(err)
	}
	mounts := "710 700 8:1 /var/lib/docker/volumes/tierplan-data/_data " + tmp + " rw,relatime - ext4 /dev/sda1 rw\n"
	unknown := installAnswer{Shape: "unmanaged", Reason: "container_unknown"}

	for _, tc := range []struct {
		name string
		self envs.SelfProcess
		want installAnswer
	}{
		{"in a container of which no ID is found", envs.SelfProcess{InContainer: true}, unknown},
		{"the container of the ID has no data mount", envs.SelfProcess{ContainerID: id, InContainer: true, MountInfo: mounts}, unknown},
		{"mounts that were not read", envs.SelfProcess{ContainerID: id, InContainer: true},
			installAnswer{Shape: "docker_run", Container: "tierplan"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := servertest.Start(t, servertest.Options{
				Host: "127.0.0.1", Env: map[string]string{"DOCKER_HOST": "unix://" + fake.SocketPath()}, Self: &tc.self,
			})
			if got := readInstall(t, s); got != tc.want {
				t.Errorf("the install = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// manualAnswer is what these tests read of the manual steps of GET /api/settings/install.
type manualAnswer struct {
	Manual *struct {
		Version string `json:"version"`
		Skipped bool   `json:"skipped"`
		Block   string `json:"block"`
		Steps   []struct {
			Kind    string `json:"kind"`
			Command string `json:"command"`
		} `json:"steps"`
	} `json:"manual"`
	NoCommand string `json:"noCommand"`
}

// recordedInstall is the recorded docker run of a server, on a fake engine: its container, its data volume and the
// image it was made from.
type recordedInstall struct {
	fake   *dockertest.Fake
	config dockertest.FakeConfig
	doc    container.InspectResponse
}

// recordedRun is the recorded docker run, with its data volume where the server of the test has its data.
func recordedRun(t *testing.T) *recordedInstall {
	t.Helper()
	recording, err := os.ReadFile(filepath.Join("..", "selfupdate", "testdata", "docker-run.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc container.InspectResponse
	if err := json.Unmarshal(recording, &doc); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(recording), "canary-51-key") {
		t.Fatal("the recording holds no canary")
	}
	// The data volume is mounted above every temporary directory of this test, the server's data directory among them.
	tmp, err := filepath.EvalSymlinks(filepath.Dir(filepath.Dir(t.TempDir())))
	if err != nil {
		t.Fatal(err)
	}
	for i := range doc.Mounts {
		if doc.Mounts[i].Destination == "/data" {
			doc.Mounts[i].Destination = tmp
		}
	}
	for i := range doc.HostConfig.Binds {
		doc.HostConfig.Binds[i] = strings.Replace(doc.HostConfig.Binds[i], ":/data", ":"+tmp, 1)
	}
	config := dockertest.FakeConfig{
		Hostname: "node-1", Version: "29.1.0",
		Volumes: []dockertest.FakeVolume{{Name: "tp51-rec-run-data", Driver: "local"}},
		Images:  []dockertest.FakeImage{{ID: doc.Image, Volumes: []string{"/data"}}},
		Containers: []dockertest.FakeContainer{{
			ID: doc.ID, Names: []string{doc.Name}, Image: doc.Config.Image, State: "running",
			Inspect: dockertest.FakeInspect{Document: &doc},
		}},
	}
	return &recordedInstall{fake: dockertest.NewFake(t, config), config: config, doc: doc}
}

// options is a v0.3.0 server that runs in the recorded container.
func (r *recordedInstall) options() servertest.Options {
	return servertest.Options{
		Host: "127.0.0.1", Version: "v0.3.0", Env: map[string]string{"DOCKER_HOST": "unix://" + r.fake.SocketPath()},
		Self: &envs.SelfProcess{ContainerID: r.doc.ID, InContainer: true},
	}
}

// The one path of the manual steps: a release build in a plain container has none before it has checked, and then those
// of the release it found, with the digest it verified. A skip leaves them as they are (D-10). No value of a variable
// of the container is in any answer.
func TestInstallManualEndToEnd(t *testing.T) {
	rec := recordedRun(t)
	r := startReleaseRig(t, rec.options())
	read := func() manualAnswer {
		t.Helper()
		code, body := r.Do(http.MethodGet, "/api/settings/install", nil)
		var got manualAnswer
		if code != http.StatusOK || json.Unmarshal(body, &got) != nil {
			t.Fatalf("GET /api/settings/install: %d %s", code, body)
		}
		if strings.Contains(string(body), "canary") {
			t.Errorf("the answer holds the value of a variable of the container: %s", body)
		}
		return got
	}

	if got := read(); got.Manual != nil || got.NoCommand != "never_checked" {
		t.Errorf("before a check: manual %+v, noCommand %q, want none and never_checked", got.Manual, got.NoCommand)
	}

	if out := r.check(t); out.Err != nil || out.Offer != "v0.4.0" {
		t.Fatalf("round: %+v", out)
	}
	offered := read()
	if offered.Manual == nil || offered.NoCommand != "" {
		t.Fatalf("after the check: manual %+v, noCommand %q, want steps", offered.Manual, offered.NoCommand)
	}
	pull := "docker pull " + release.ServerRepository + ":0.4.0@" + releasetest.Refs()[release.ServerRepository]["0.4.0"]
	var kinds []string
	for _, s := range offered.Manual.Steps {
		kinds = append(kinds, s.Kind)
		if s.Kind == "pull" && s.Command != pull {
			t.Errorf("pull = %q, want %q", s.Command, pull)
		}
	}
	want := []string{"backup", "pull", "stop", "restart_off", "rename", "run", "logs"}
	if offered.Manual.Version != "v0.4.0" || offered.Manual.Block != "update" || offered.Manual.Skipped ||
		!slices.Equal(kinds, want) {
		t.Errorf("manual = %+v, want the steps %q to v0.4.0", offered.Manual, want)
	}

	if code, body := r.Do(http.MethodPut, releaseSkipPath, map[string]any{"version": "v0.4.0"}); code >= http.StatusMultipleChoices {
		t.Fatalf("PUT %s: %d %s", releaseSkipPath, code, body)
	}
	skipped := read()
	if skipped.Manual == nil || !skipped.Manual.Skipped || !reflect.DeepEqual(skipped.Manual.Steps, offered.Manual.Steps) {
		t.Errorf("after the skip: %+v, want the same steps, skipped", skipped.Manual)
	}
}

// readinessSummary is what this test reads of GET /api/settings/update-readiness.
type readinessSummary struct {
	Capability string `json:"capability"`
	Target     *struct {
		Version string `json:"version"`
		Skipped bool   `json:"skipped"`
	} `json:"target"`
	NoTarget string `json:"noTarget"`
	Checks   []struct {
		ID      string `json:"id"`
		State   string `json:"state"`
		Reason  string `json:"reason"`
		Free    int64  `json:"free"`
		Needed  int64  `json:"needed"`
		Dir     string `json:"dir"`
		Node    string `json:"node"`
		Command string `json:"command"`
	} `json:"checks"`
}

// states are the checks of the answer as "id state reason", in the order in which they are listed.
func (a readinessSummary) states() []string {
	var out []string
	for _, c := range a.Checks {
		out = append(out, strings.TrimSpace(c.ID+" "+c.State+" "+c.Reason))
	}
	return out
}

// The one path of the readiness: a release build in a plain container is told, by the real server, that the image of
// the release it found is not there yet, with the command that pulls the digest it verified, and that all five checks
// pass once the engine holds it. A volume without room fails one check.
func TestReadinessEndToEnd(t *testing.T) {
	rec := recordedRun(t)
	var full atomic.Bool
	options := rec.options()
	options.FreeBytes = func(dir string) (uint64, error) {
		if full.Load() {
			return 1, nil
		}
		return store.FreeBytes(dir)
	}
	r := startReleaseRig(t, options)
	read := func() readinessSummary {
		t.Helper()
		const path = "/api/settings/update-readiness"
		code, body := r.Do(http.MethodGet, path, nil)
		var got readinessSummary
		if code != http.StatusOK || json.Unmarshal(body, &got) != nil {
			t.Fatalf("GET %s: %d %s", path, code, body)
		}
		if strings.Contains(string(body), "canary") {
			t.Errorf("the answer holds the value of a variable of the container: %s", body)
		}
		return got
	}

	before := read()
	want := []string{"socket passed", "space passed", "idle passed", "verified unknown no_release", "pulled unknown no_release"}
	if got := before.states(); before.Target != nil || before.NoTarget != "never_checked" || !slices.Equal(got, want) {
		t.Errorf("before a check: target %+v, noTarget %q, checks %q, want %q", before.Target, before.NoTarget, got, want)
	}

	if out := r.check(t); out.Err != nil || out.Offer != "v0.4.0" {
		t.Fatalf("round: %+v", out)
	}
	offered := read()
	want = []string{"socket passed", "space passed", "idle passed", "verified passed", "pulled failed not_pulled"}
	if got := offered.states(); !slices.Equal(got, want) {
		t.Fatalf("after the check: checks %q, want %q", got, want)
	}
	if offered.Capability != "yes" || offered.Target == nil || offered.Target.Version != "v0.4.0" || offered.Target.Skipped || offered.NoTarget != "" {
		t.Errorf("after the check: capability %q, target %+v, noTarget %q, want yes and v0.4.0", offered.Capability, offered.Target, offered.NoTarget)
	}
	digest := releasetest.Refs()[release.ServerRepository]["0.4.0"]
	pull := "docker pull " + release.ServerRepository + ":0.4.0@" + digest
	if c := offered.Checks[4]; c.Command != pull || c.Node != "" {
		t.Errorf("pulled: command %q on node %q, want %q", c.Command, c.Node, pull)
	}

	// What docker pull of that reference leaves on the engine.
	rec.config.Images = append(rec.config.Images, dockertest.FakeImage{
		ID: "sha256:" + strings.Repeat("b", 64), RepoDigests: []string{release.ServerRepository + "@" + digest},
	})
	rec.fake.Reconfigure(rec.config)
	want = []string{"socket passed", "space passed", "idle passed", "verified passed", "pulled passed"}
	if got := read().states(); !slices.Equal(got, want) {
		t.Errorf("after the pull: checks %q, want %q", got, want)
	}

	full.Store(true)
	r.Restart("")
	no := read().Checks[1]
	if no.State != "failed" || no.Reason != "not_enough_space" || no.Free != 1 || no.Needed <= 1 || no.Dir != r.DataDir {
		t.Errorf("space on a full volume = %+v, want failed not_enough_space with 1 free and %s", no, r.DataDir)
	}
}

// An update restarts the server, so a change of several steps that holds no lock and is no job is work in progress
// while it runs (D-19): a rotation held in its service update fails the idle check, and passes it once it is done.
func TestReadinessCountsARotation(t *testing.T) {
	rec := recordedRun(t)
	options := rec.options()
	r := startReleaseRig(t, options)
	var env struct {
		ID string `json:"id"`
	}
	code, body := r.Do(http.MethodPost, "/api/environments", map[string]any{"kind": "local"})
	if code != http.StatusCreated || json.Unmarshal(body, &env) != nil {
		t.Fatalf("add the local environment: %d %s", code, body)
	}

	// The host becomes a swarm after it was added: the local environment is not offered on one that is.
	config := rec.config
	config.SwarmState, config.SwarmControl = "active", true
	config.NodeRows = []dockertest.FakeNode{{ID: "node-1", Hostname: "node-1", Role: "manager", Leader: true, EngineVersion: "29.1.0", OS: "linux"}}
	config.Secrets = []dockertest.FakeSecret{{ID: "sec-db", Name: "dbpw"}}
	config.ServiceRows = []dockertest.FakeService{{
		ID: "svc-worker", Name: "worker", Mode: "replicated", Running: 1, Desired: 1, Version: 3, Image: "worker:1",
		Secrets: []dockertest.FakeServiceObject{{ID: "sec-db", Name: "dbpw", File: "/run/secrets/dbpw", UID: "0", GID: "0", Mode: 0o444}},
	}}
	held, release := make(chan struct{}), make(chan struct{})
	config.OnWrite = func(write string) {
		if strings.HasPrefix(write, "POST /services/svc-worker/update") {
			close(held)
			<-release
		}
	}
	rec.fake.Reconfigure(config)
	r.Restart("")
	r.WaitOnline(env.ID, 30*time.Second)

	idle := func() string {
		t.Helper()
		code, body := r.Do(http.MethodGet, "/api/settings/update-readiness", nil)
		var got readinessSummary
		if code != http.StatusOK || json.Unmarshal(body, &got) != nil || len(got.Checks) != 5 {
			t.Fatalf("update-readiness: %d %s", code, body)
		}
		return got.states()[2]
	}

	answer := make(chan string, 1)
	go func() {
		defer close(answer)
		code, body := r.Do(http.MethodPost, "/api/env/"+env.ID+"/secrets/sec-db/rotate", map[string]any{"data": "bmV3"})
		answer <- fmt.Sprintf("%d %s", code, body)
	}()
	var letGo sync.Once
	finish := func() { letGo.Do(func() { close(release) }) }
	defer finish()
	select {
	case <-held:
	case got := <-answer:
		t.Fatalf("the rotate ended before its service update: %s", got)
	case <-time.After(30 * time.Second):
		t.Fatal("the rotate did not reach its service update")
	}

	if got := idle(); got != "idle failed busy" {
		t.Errorf("while the rotation runs: %q, want idle failed busy", got)
	}
	finish()
	if got := <-answer; !strings.HasPrefix(got, "200 ") {
		t.Fatalf("rotate: %s", got)
	}
	if got := idle(); got != "idle passed" {
		t.Errorf("after the rotation: %q, want idle passed", got)
	}
}
