// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/envs"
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
