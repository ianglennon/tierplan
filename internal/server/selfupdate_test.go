// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/release"
	"github.com/ianglennon/tierplan/internal/release/releasetest"
	"github.com/ianglennon/tierplan/internal/server/servertest"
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

// The one path of the manual steps: a release build in a plain container has none before it has checked, and then those
// of the release it found, with the digest it verified. A skip leaves them as they are (D-10). No value of a variable
// of the container is in any answer.
func TestInstallManualEndToEnd(t *testing.T) {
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
	fake := dockertest.NewFake(t, dockertest.FakeConfig{
		Hostname: "node-1", Version: "29.1.0",
		Volumes: []dockertest.FakeVolume{{Name: "tp51-rec-run-data", Driver: "local"}},
		Images:  []dockertest.FakeImage{{ID: doc.Image, Volumes: []string{"/data"}}},
		Containers: []dockertest.FakeContainer{{
			ID: doc.ID, Names: []string{doc.Name}, Image: doc.Config.Image, State: "running",
			Inspect: dockertest.FakeInspect{Document: &doc},
		}},
	})
	r := startReleaseRig(t, servertest.Options{
		Host: "127.0.0.1", Version: "v0.3.0", Env: map[string]string{"DOCKER_HOST": "unix://" + fake.SocketPath()},
		Self: &envs.SelfProcess{ContainerID: doc.ID, InContainer: true},
	})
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
